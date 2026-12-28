package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/h0rn3t/Graft/internal/graph"
	"github.com/h0rn3t/Graft/internal/hosts"
	"github.com/h0rn3t/Graft/internal/savings"
	"github.com/h0rn3t/Graft/internal/sourcefiles"
	"github.com/h0rn3t/Graft/internal/upkeep"
)

const (
	hookMinPromptChars  = 12
	hookTimeoutDefault  = 8 * time.Second
	hookTimeoutOverhead = 2 * time.Second
	hookTimeoutFloor    = 4 * time.Second
	// hookTimeoutCeiling is the prompt budget graft's own 15 s hook allows. It
	// also bounds a millisecond timeout written by older graft releases, which
	// the host reads as seconds.
	hookTimeoutCeiling = 13 * time.Second
	// hookInputLimit caps the payload a hook reads. Hosts inline whole tool
	// results, so the cap is generous; a payload past it is dropped whole
	// rather than cut into invalid JSON.
	hookInputLimit = 64 << 20
	// hookContextMaxChars keeps hook output inside the 10,000 characters
	// Claude Code shows the model inline; past that it shows a 2 KB preview of
	// a file the model has to read back.
	hookContextMaxChars = 9000
	hookInlineChars     = 6000 // source the prompt hook puts in front of one prompt
)

// hookEnvelopePattern matches a prompt Claude Code writes itself: a background
// task's notification, or a subagent's report handed back to its parent, under
// at most a one-line preamble such as "Another Claude session sent a message:".
// A question that mentions or quotes one of these tags is still the user's.
var hookEnvelopePattern = regexp.MustCompile(`(?s)\A(?:[^<\n][^\n]*:\n)?<(?:task-notification|agent-message)[\s>].*</(?:task-notification|agent-message)>`)

// hookEditorContextPattern matches the notes an editor extension puts into a
// prompt, the open file and the selection. Their words are not the user's, and
// searched with the question they push its matches under the weak-match limit.
var hookEditorContextPattern = regexp.MustCompile(`(?s)<ide_opened_file>.*?</ide_opened_file>|<ide_selection>.*?</ide_selection>`)

var hookPatchFilePattern = regexp.MustCompile(`(?m)^\*\*\*\s+(?:Add|Update)\s+File:\s+(.+?)\s*$`)

var (
	hookHomeDir = homeDir
	hookAsk     = askHookGraph
	// hookCheck counts the files that drifted from the last build's
	// fingerprint: a walk plus a hash of files whose size or mtime changed,
	// never a re-extraction.
	hookCheck = func(root, contextDir string) int {
		drift, err := graph.ProbeDrift(root, contextDir, graph.ExtractorID, sourcefiles.Options{})
		if err != nil || drift == nil {
			return 0
		}
		return len(drift.Added) + len(drift.Changed) + len(drift.Removed)
	}
	hookStartSync = startHookSync
	hookSyncBuild = buildHookSync
)

type hookInput map[string]any

func readHookInput(stdin io.Reader) hookInput {
	input := hookInput{}
	if stdin == nil {
		return input
	}
	data, err := io.ReadAll(io.LimitReader(stdin, hookInputLimit+1))
	if err != nil || len(data) > hookInputLimit || jsonv2.Unmarshal(data, &input, hookLenientJSON) != nil {
		return hookInput{}
	}
	return input
}

func (input hookInput) string(key string) string {
	value, _ := input[key].(string)
	return value
}

func (input hookInput) object(key string) map[string]any {
	value, _ := input[key].(map[string]any)
	return value
}

func hookProjectDir(input hookInput) string {
	if dir := os.Getenv("CLAUDE_PROJECT_DIR"); dir != "" {
		return dir
	}
	if dir := input.string("cwd"); dir != "" {
		return dir
	}
	dir, _ := os.Getwd()
	return dir
}

func hookSessionID(input hookInput) string {
	if id := input.string("session_id"); id != "" {
		return id
	}
	if id := input.string("conversation_id"); id != "" {
		return id
	}
	return "default"
}

// hookContextClip cuts context to the hook output limit, as hosts receive it.
func hookContextClip(context string) string {
	const cut = "\n… (cut at the hook output limit)"
	if savings.Length(context) > hookContextMaxChars {
		return hookTruncateUTF16(context, hookContextMaxChars-savings.Length(cut)) + cut
	}
	return context
}

// hookContextTokens estimates what context costs the agent once emitted.
func hookContextTokens(context string) int {
	return savings.Tokens(savings.Length(hookContextClip(context)))
}

// emitChargedHookContext charges context to session id's injected tokens,
// queues pending for resolution when it is not nil, and emits context. A peer
// holding the session lock costs the charge, not the output.
func emitChargedHookContext(stdout io.Writer, root, id, event, context string, pending *hookPendingInjection) {
	_ = updateHookSession(root, id, func(session *sessionState) bool {
		session.InjectedTokens += hookContextTokens(context)
		if pending != nil {
			addPendingInjection(session, *pending)
		}
		return true
	})
	emitHookContext(stdout, event, context)
}

func emitHookContext(stdout io.Writer, event, context string) {
	payload := struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}{}
	payload.HookSpecificOutput.HookEventName = event
	payload.HookSpecificOutput.AdditionalContext = hookContextClip(context)
	data, err := jsonv2.Marshal(payload, nil)
	if err == nil {
		_, _ = stdout.Write(data)
	}
}

func hookUnderContext(root, file string) bool {
	contextDir := hookContextDir(root)
	rel, err := filepath.Rel(contextDir, file)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func hookEditedFile(input hookInput, root string) string {
	toolInput := input.object("tool_input")
	if file, _ := toolInput["file_path"].(string); strings.TrimSpace(file) != "" {
		return file
	}
	command, _ := toolInput["command"].(string)
	match := hookPatchFilePattern.FindStringSubmatch(command)
	if len(match) != 2 {
		return ""
	}
	if filepath.IsAbs(match[1]) {
		return match[1]
	}
	return filepath.Join(root, match[1])
}

func hookCheckStaleCount(ctx context.Context, root, contextDir string) int {
	select {
	case <-ctx.Done():
		return 0
	default:
		return hookCheck(root, contextDir)
	}
}

func handleHookPostEdit(ctx context.Context, input hookInput, root string, stdout, stderr io.Writer) {
	file := hookEditedFile(input, root)
	if file == "" || hookUnderContext(root, file) {
		return
	}
	contextDir := hookContextDir(root)
	// Repo-relative, so a scope hint can tell backend/auth.go from
	// frontend/auth.go; a file outside the repository keeps its base name.
	lastFile := filepath.Base(file)
	if rel, err := filepath.Rel(root, file); err == nil && filepath.IsLocal(rel) {
		lastFile = filepath.ToSlash(rel)
	}
	_, _ = patchHookStats(root, hookStatsPatch{
		Dirty:       new(true),
		StaleCount:  new(hookCheckStaleCount(ctx, root, contextDir)),
		LastFileSet: true,
		LastFile:    &lastFile,
	})
	wiring, err := graph.Read(graph.WiringPath(contextDir))
	if err != nil {
		return
	}
	blast, dependents := formatHookBlastRadius(*wiring, file, 8)
	if blast == "" {
		return
	}
	key := hookAgentContext(input) + "\x00" + lastFile
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(blast)))
	shown := false
	if err := updateHookSession(root, hookSessionID(input), func(session *sessionState) bool {
		shown = hookBlastSeen(session, key, hash)
		return !shown
	}); err != nil {
		// Without the session lock, repeating a blast radius beats hiding it.
		shown = false
	}
	if shown || !hookPushAllowed(root, hookHost(input), hookSessionID(input), pushBlast) {
		return
	}
	pending := hookPendingInjection{Channel: pushBlast, Agent: input.string("agent_id"), After: input.string("tool_use_id")}
	for _, node := range dependents {
		pending.Files = append(pending.Files, filepath.Base(node.Path))
		pending.Symbols = append(pending.Symbols, hookRetrievalSymbols(node.Name)...)
	}
	emitChargedHookContext(stdout, root, hookSessionID(input), "PostToolUse", blast, &pending)
}

// hookBlastShownLimit bounds how many blast radii a session remembers.
const hookBlastShownLimit = 256

// hookBlastSeen reports whether the blast radius hash was already shown for key
// (agent context and file), and records it when it was not.
func hookBlastSeen(session *sessionState, key, hash string) bool {
	entry := key + "\x00" + hash
	index := slices.IndexFunc(session.BlastShown, func(shown string) bool { return strings.HasPrefix(shown, key+"\x00") })
	if index >= 0 && session.BlastShown[index] == entry {
		return true
	}
	if index >= 0 {
		session.BlastShown = slices.Delete(session.BlastShown, index, index+1)
	}
	session.BlastShown = append(session.BlastShown, entry)
	if extra := len(session.BlastShown) - hookBlastShownLimit; extra > 0 {
		session.BlastShown = session.BlastShown[extra:]
	}
	return false
}

// hookAgentContext names the agent a hook event comes from, so injected context
// is deduplicated per agent: a subagent by id, the main agent by name.
func hookAgentContext(input hookInput) string {
	if id := input.string("agent_id"); id != "" {
		return "id:" + id
	}
	agent, _ := input.object("agent")["name"].(string)
	return "name:" + agent
}

func classifyAndScoreHookUse(toolName, command string, payload any) hookToolUse {
	kind := classifyHookToolUse(toolName, command)
	if kind == hookToolSource {
		return hookToolUse{Kind: kind}
	}
	data, err := jsonv2.Marshal(payload, nil)
	saved := 0
	if err == nil {
		saved = parseHookSavings(string(data))
	}
	if saved > 0 {
		kind = hookToolGraft
	}
	return hookToolUse{Kind: kind, SavedTokens: saved}
}

// handleHookToolUse runs after a search or graft tool call in Claude Code. It
// credits what graft queries saved to the session that made the call, and
// nudges a raw search or shell read of indexed code toward graft. Tool counts are not kept
// here: they come from the transcript when the turn or subagent stops.
func handleHookToolUse(input hookInput, root string, stdout io.Writer) {
	// Codex and opencode report every shell result, failures included, here;
	// Claude Code's failures reach graft only through its transcript.
	if hookHost(input) != hookHostClaude {
		observeHookShell(input, root)
		return
	}
	creditHookPendingSavings(root, hookSessionID(input))
	channel, note := pushNudge, hookSearchNudge(input, root, hookHost(input))
	if note == "" {
		channel, note = pushReadNudge, hookReadNudge(input, root, hookHost(input))
	}
	if note != "" {
		pending := hookPendingInjection{Channel: channel, Agent: input.string("agent_id"), After: input.string("tool_use_id")}
		emitChargedHookContext(stdout, root, hookSessionID(input), "PostToolUse", note, &pending)
	}
	hookLoopGuard(input, root, stdout, note == "")
}

func handleHookCursorPostTool(input hookInput, root string, stdout io.Writer) {
	toolName := input.string("tool_name")
	if isMCPToolName(toolName) || isGraftMCPTool(toolName) {
		return
	}
	toolInput := input.object("tool_input")
	command, _ := toolInput["command"].(string)
	if command == "" {
		command, _ = toolInput["cmd"].(string)
	}
	payload := input["tool_output"]
	if payload == nil {
		payload = input["tool_response"]
	}
	if payload == nil {
		payload = input
	}
	use := classifyAndScoreHookUse(toolName, command, payload)
	use.Host = "cursor"
	_ = recordHookToolUse(root, hookSessionID(input), use)
	// Cursor reads additional_context; Claude's hookSpecificOutput is ignored
	// here. Cursor transcripts give no evidence, so the nudge is not queued.
	if note := hookSearchNudge(input, root, hookHostCursor); note != "" {
		data, err := jsonv2.Marshal(struct {
			AdditionalContext string `json:"additional_context"`
		}{AdditionalContext: note}, nil)
		if err == nil {
			_ = updateHookSession(root, hookSessionID(input), func(session *sessionState) bool {
				session.InjectedTokens += savings.Tokens(savings.Length(note))
				return true
			})
			_, _ = stdout.Write(data)
		}
	}
}

func handleHookCursorMCP(input hookInput, root string) {
	if !isGraftMCPTool(input.string("tool_name")) {
		return
	}
	payload := input["result_json"]
	if payload == nil {
		payload = input["result"]
	}
	if payload == nil {
		payload = input
	}
	data, _ := jsonv2.Marshal(payload, nil)
	_ = recordHookToolUse(root, hookSessionID(input), hookToolUse{
		Kind: hookToolGraft, SavedTokens: parseHookSavings(string(data)), Host: "cursor",
	})
}

func sampleHookTurnCost(root, id string, entries []hookTranscriptEntry) {
	billing := lastHookTurnBilling(entries)
	if billing == nil {
		return
	}
	_ = updateHookSession(root, id, func(session *sessionState) bool {
		if session.LastBillingUUID != nil && *session.LastBillingUUID == billing.UUID {
			return false
		}
		cost := billing.CostMicros
		if session.InputCostMicros != nil {
			cost += *session.InputCostMicros
		}
		tokens := billing.Tokens
		if session.InputTokensBilled != nil {
			tokens += *session.InputTokensBilled
		}
		uuid := billing.UUID
		session.InputCostMicros = &cost
		session.InputTokensBilled = &tokens
		session.LastBillingUUID = &uuid
		return true
	})
}

func countHookTallyTurn(root, id string, entries []hookTranscriptEntry) {
	_ = updateHookSession(root, id, func(session *sessionState) bool {
		if session.TurnUsedGraft == nil || !*session.TurnUsedGraft {
			return false
		}
		session.TurnUsedGraft = new(false)
		turn := lastHookAssistantTurn(entries)
		if turn == nil || (session.LastTallyUUID != nil && *session.LastTallyUUID == turn.UUID) {
			return true
		}
		graftTurns := 1
		if session.GraftTurns != nil {
			graftTurns += *session.GraftTurns
		}
		session.GraftTurns = &graftTurns
		if hasSavingsTally(turn.Text) {
			reported := 1
			if session.ReportedTurns != nil {
				reported += *session.ReportedTurns
			}
			session.ReportedTurns = &reported
		}
		uuid := turn.UUID
		session.LastTallyUUID = &uuid
		return true
	})
}

func buildHookSync(root string) error {
	var stdout, stderr bytes.Buffer
	opts := callersOptions{command: "build", root: root, rootSet: true}
	if os.Getenv("GRAFT_DIR") != "" {
		opts.contextDir = hookContextDir(root)
	}
	if status := runBuild(opts, &stdout, &stderr); status != 0 {
		if message := strings.TrimSpace(stderr.String()); message != "" {
			return fmt.Errorf("%s", message)
		}
		return fmt.Errorf("build failed")
	}
	return nil
}

func startHookSync(root string) bool {
	executable, err := os.Executable()
	if err != nil || strings.HasSuffix(strings.TrimSuffix(filepath.Base(executable), ".exe"), ".test") {
		return false
	}
	command := exec.Command(executable, "_sync-run", root)
	command.Stdin = strings.NewReader("")
	command.Stdout = io.Discard
	command.Stderr = io.Discard
	command.SysProcAttr = detachedProcAttr()
	if err := command.Start(); err != nil {
		return false
	}
	_ = command.Process.Release()
	return true
}

// creditHookPendingSavings moves the savings graft queries left in the pending
// ledger into session id. The ledger is shared by every session in the repo,
// so it is drained right after each tool call rather than only at Stop.
func creditHookPendingSavings(root, id string) {
	if saved := savings.DrainPending(hookCacheDir(root)); saved > 0 {
		_ = updateHookSession(root, id, func(session *sessionState) bool {
			session.SavedTokens += saved
			return true
		})
	}
}

// resolveHookTurnInjections settles the pending injections decides selects
// and records the session's outcome per channel in the push ledger.
func resolveHookTurnInjections(root, id, host, reply string, withTools bool, decides func(hookPendingInjection) bool) {
	var tally map[string]pushTally
	var tools []string
	_ = updateHookSession(root, id, func(session *sessionState) bool {
		if withTools {
			tools = slices.Clone(session.GraftTools)
		}
		if !resolveHookInjections(session, reply, decides) {
			return false
		}
		tally = maps.Clone(session.PushTally)
		return true
	})
	if tally != nil || len(tools) > 0 {
		recordPushOutcomes(root, host, id, tally, tools)
	}
}

// hookMainTurnDecides selects what the main agent's turn end can settle:
// everything but subagent orientation, which its subagent's stop settles,
// and session orientation still waiting for a first exploration call.
func hookMainTurnDecides(pending hookPendingInjection) bool {
	switch pending.Channel {
	case pushSubagentOrientation:
		return false
	case pushOrientation:
		return pending.First != ""
	}
	return true
}

func handleHookStop(input hookInput, root string) {
	id := hookSessionID(input)
	creditHookPendingSavings(root, id)
	// A subagent's own transcript is counted when it stops; the main
	// transcript waits for the main agent's turn to end.
	if input.string("hook_event_name") == "SubagentStop" {
		if transcript := input.string("agent_transcript_path"); transcript != input.string("transcript_path") {
			agent := input.string("agent_id")
			countHookTranscriptTools(root, id, transcript, agent)
			foldMicroskills(root, id)
			resolveHookTurnInjections(root, id, hookHost(input), "", false, func(pending hookPendingInjection) bool {
				return pending.Channel == pushSubagentOrientation && pending.Agent == agent
			})
		}
		return
	}
	countHookTranscriptTools(root, id, input.string("transcript_path"), "")
	foldMicroskills(root, id)
	entries := hookTranscriptEntries(input.string("transcript_path"))
	sampleHookTurnCost(root, id, entries)
	countHookTallyTurn(root, id, entries)
	reply := ""
	if turn := lastHookAssistantTurn(entries); turn != nil {
		reply = turn.Text
	}
	resolveHookTurnInjections(root, id, hookHost(input), reply, true, hookMainTurnDecides)
	stats := readHookStats(root)
	if stats == nil || !stats.Dirty {
		return
	}
	acquired, err := graph.AcquireLock(hookCacheDir(root))
	if err != nil || !acquired {
		return
	}
	if _, err := patchHookStats(root, hookStatsPatch{Syncing: new(true)}); err != nil {
		graph.ReleaseLock(hookCacheDir(root))
		return
	}
	if !hookStartSync(root) {
		_, _ = patchHookStats(root, hookStatsPatch{Syncing: new(false)})
		graph.ReleaseLock(hookCacheDir(root))
	}
}

func runHookSync(root string, stdout, stderr io.Writer) {
	// Claim the pending edits before building: an edit that lands while the
	// build runs sets Dirty again, and the final update below keeps it.
	_, _ = patchHookStats(root, hookStatsPatch{Dirty: new(false)})
	if err := hookSyncBuild(root); err != nil {
		_, _ = patchHookStats(root, hookStatsPatch{Syncing: new(false), Dirty: new(true)})
		graph.ReleaseLock(hookCacheDir(root))
		return
	}
	// A workspace root has no graph of its own; the statusline sums its
	// repositories' graphs instead of these counts.
	var built *hookStats
	if _, workspace := graph.ReadWorkspaceChildren(hookContextDir(root)); !workspace {
		wiring, err := graph.Read(graph.WiringPath(hookContextDir(root)))
		if err != nil {
			_, _ = patchHookStats(root, hookStatsPatch{Syncing: new(false), Dirty: new(true)})
			graph.ReleaseLock(hookCacheDir(root))
			return
		}
		built = new(computeHookStats(*wiring))
	}
	synced := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	_, _ = updateHookStats(root, func(stats *hookStats) {
		if built != nil {
			stats.NodeCount, stats.EdgeCount, stats.Languages = built.NodeCount, built.EdgeCount, built.Languages
			stats.TotalCount, stats.ReadyCount = built.TotalCount, built.ReadyCount
		}
		stats.Syncing, stats.SyncedAt = false, &synced
		if !stats.Dirty {
			stats.StaleCount = 0
		}
	})
	graph.ReleaseLock(hookCacheDir(root))
}

func computeHookStats(wiring graph.GraphV1) hookStats {
	stats := emptyHookStats()
	if wiring.Meta.Version != 0 {
		stats.NodeCount = wiring.Meta.NodeCount
		stats.EdgeCount = wiring.Meta.EdgeCount
	} else {
		stats.NodeCount = len(wiring.Nodes)
		stats.EdgeCount = len(wiring.Edges)
	}
	if wiring.Meta.Languages != nil {
		stats.Languages = wiring.Meta.Languages
	}
	stats.TotalCount = len(wiring.Nodes)
	for _, node := range wiring.Nodes {
		if node.SummaryState == "ready" {
			stats.ReadyCount++
		}
	}
	return stats
}

// claudeUserDir is Claude Code's user-level configuration directory.
func claudeUserDir() string {
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return dir
	}
	return filepath.Join(homeDir(), ".claude")
}

type claudeHookCommand struct {
	Command string   `json:"command"`
	Timeout *float64 `json:"timeout"`
}

// graftHookCommands lists graft's hook commands for event in one Claude Code
// settings file; a missing or unreadable file has none.
func graftHookCommands(file, event string) []claudeHookCommand {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	var settings struct {
		Hooks map[string][]struct {
			Hooks []claudeHookCommand `json:"hooks"`
		} `json:"hooks"`
	}
	if jsonv2.Unmarshal(data, &settings) != nil {
		return nil
	}
	var commands []claudeHookCommand
	for _, block := range settings.Hooks[event] {
		for _, hook := range block.Hooks {
			if hosts.IsGraftHookCommand(hook.Command) {
				commands = append(commands, hook)
			}
		}
	}
	return commands
}

// hookInstalledTimeout is the smallest timeout the Claude Code settings give
// graft's hook for event. Claude Code reads the value in seconds.
func hookInstalledTimeout(root, event string) (time.Duration, bool) {
	var smallest time.Duration
	for _, file := range []string{
		filepath.Join(root, ".claude", "settings.json"),
		filepath.Join(root, ".claude", "settings.local.json"),
		filepath.Join(claudeUserDir(), "settings.json"),
	} {
		for _, hook := range graftHookCommands(file, event) {
			if hook.Timeout == nil || !(*hook.Timeout > 0) {
				continue
			}
			// Capped at a million seconds so the conversion cannot overflow.
			timeout := time.Duration(min(*hook.Timeout, 1e6) * float64(time.Second))
			if smallest == 0 || timeout < smallest {
				smallest = timeout
			}
		}
	}
	return smallest, smallest > 0
}

// hookYieldsToProject reports whether a hook started by the user-level Claude
// Code registration should stay silent because the project registers graft's
// own hook for the same event. Claude Code runs both registrations, so without
// this every injection and counter update would happen twice. The user-level
// run is marked by user (the --user option) or, for a legacy Node shim, by
// shim being the user-level shim. A payload without an event name or a run
// that is not marked keeps running: a duplicate beats a lost hook.
func hookYieldsToProject(user bool, shim, root string, input hookInput) bool {
	event := input.string("hook_event_name")
	if event == "" || !user && !isUserLevelShim(shim) {
		return false
	}
	return len(graftHookCommands(filepath.Join(root, ".claude", "settings.json"), event)) > 0 ||
		len(graftHookCommands(filepath.Join(root, ".claude", "settings.local.json"), event)) > 0
}

func isUserLevelShim(shim string) bool {
	if shim == "" {
		return false
	}
	shimInfo, err := os.Stat(shim)
	if err != nil {
		return false
	}
	userInfo, err := os.Stat(filepath.Join(claudeUserDir(), "helpers", "graft-hooks.cjs"))
	return err == nil && os.SameFile(shimInfo, userInfo)
}

// hookPromptAskTimeout is graft's own budget inside the host's prompt-hook
// timeout: hookTimeoutOverhead is left for process start and output, and the
// budget stays below the host timeout however small that is.
func hookPromptAskTimeout(root string) time.Duration {
	host, ok := hookInstalledTimeout(root, "UserPromptSubmit")
	if !ok {
		return hookTimeoutDefault - hookTimeoutOverhead
	}
	budget := host - hookTimeoutOverhead
	if budget < hookTimeoutFloor {
		budget = min(hookTimeoutFloor, host/2)
	}
	return min(budget, hookTimeoutCeiling)
}

func lastHookFileScope(wiring graph.GraphV1, lastFile string, stderr io.Writer) string {
	scopes := wiring.Meta.Scopes
	if lastFile == "" || scopes == nil || len(*scopes) <= 1 {
		return ""
	}
	// A repo-relative lastFile names one file; a bare base name, as older
	// releases stored it, matches that name in any directory.
	matches := func(path string) bool {
		return path == lastFile || !strings.Contains(lastFile, "/") && strings.HasSuffix(path, "/"+lastFile)
	}
	prefix := ""
	found := 0
	ambiguous := false
	for _, node := range wiring.Nodes {
		if node.Kind != "file" || !matches(node.Path) {
			continue
		}
		found++
		for _, scope := range *scopes {
			if scope.Prefix == "" || node.Path != scope.Prefix && !strings.HasPrefix(node.Path, scope.Prefix+"/") {
				continue
			}
			if found == 1 {
				prefix = scope.Prefix
			} else if prefix != scope.Prefix {
				ambiguous = true
			}
			break
		}
	}
	if found == 0 {
		writeDiagnostic(stderr, "[graft] prompt hook: lastFile %q not found in the graph — skipping scope hint\n", lastFile)
		return ""
	}
	if ambiguous {
		writeDiagnostic(stderr, "[graft] prompt hook: lastFile %q matches more than one scope — skipping scope hint\n", lastFile)
		return ""
	}
	return prefix
}

// askHookGraph answers prompt from the repository's graph, within the scope
// of lastFile, the file the agent last edited. The graph is read once and
// serves both the scope and the answer.
func askHookGraph(ctx context.Context, root, contextDir, prompt, lastFile string, stderr io.Writer) (graph.AskResult, bool) {
	_ = graph.EnsureFreshGraph(root, graph.RefreshOptions{Source: sourcefiles.Options{OutDir: contextDir}})
	select {
	case <-ctx.Done():
		return graph.AskResult{}, false
	default:
	}
	loaded, err := graph.Read(graph.WiringPath(contextDir))
	if err != nil {
		return graph.AskResult{}, false
	}
	limit := 3.0
	result, err := graph.Ask(*loaded, prompt, graph.AskOptions{
		Limit: &limit, In: lastHookFileScope(*loaded, lastFile, stderr),
		Index: graph.ReadAskIndex(filepath.Join(contextDir, ".cache", "ask-index.json")),
	})
	if err != nil {
		return graph.AskResult{}, false
	}
	setAskSourceHashes(*loaded, result.Hits)
	inlineAskHits(root, askCruxByPointer(*loaded), result.Hits, false, prompt)
	inlineNamedHits(root, *loaded, prompt, result.Hits)
	select {
	case <-ctx.Done():
		return graph.AskResult{}, false
	default:
		return result, true
	}
}

// inlineNamedHits gives the hits the prompt names their whole definition and
// the values it uses, up to hookInlineChars together. An excerpt, or a bare
// pointer, sends the agent to read the same definition in its next round.
func inlineNamedHits(root string, wiring graph.GraphV1, prompt string, hits []graph.AskHit) {
	left := hookInlineChars
	for i := range hits {
		file, _, _, ok := parseAskPointer(hits[i].Pointer)
		if !ok || !hookNamesHit(prompt, hits[i]) {
			continue
		}
		whole := []graph.AskHit{hits[i]}
		inlineAskHits(root, nil, whole, true)
		var code strings.Builder
		code.WriteString(whole[0].Code)
		if constants := usedConstants(wiring, file, whole[0].Code); len(constants) > 0 {
			code.WriteString("\n\n")
			writeConstants(&code, constants)
		}
		text := strings.TrimSuffix(code.String(), "\n")
		if size := savings.Length(text); size <= left {
			left -= size
			hits[i].Code = text
		} else if i > 0 {
			hits[i].Code = "" // an excerpt is worth its tokens only for the best hit
		}
	}
}

// hookNamesHit reports whether the prompt uses at least two different words of
// the hit's name. Prose questions rarely reach askStrongCoverage, which weighs
// every word of the prompt; two words of realtimeConnect or baseLockRetry are
// as good a sign that the hit is the code meant. Test copies never qualify.
func hookNamesHit(prompt string, hit graph.AskHit) bool {
	file, _, _, ok := parseAskPointer(hit.Pointer)
	if !ok || graph.IsCopyPath(file) {
		return false
	}
	name, _, _ := strings.Cut(hit.Title, " · ")
	prompted := graph.AskTerms(prompt)
	shared := make(map[string]bool)
	for _, term := range graph.AskTerms(name) {
		if len(term) >= 3 && slices.ContainsFunc(prompted, func(word string) bool {
			// "connection" names realtimeConnect too.
			return word == term || len(term) >= 5 && strings.HasPrefix(word, term)
		}) {
			shared[term] = true
		}
	}
	return len(shared) >= 2
}

func handleHookPrompt(ctx context.Context, input hookInput, root string, stdout, stderr io.Writer) {
	prompt := strings.TrimSpace(hookEditorContextPattern.ReplaceAllString(input.string("prompt"), ""))
	if savings.Length(prompt) < hookMinPromptChars || hookEnvelopePattern.MatchString(prompt) {
		return
	}
	host := hookHost(input)
	if !hookPushAllowed(root, host, hookSessionID(input), pushRetrieval) {
		return
	}
	contextDir := hookContextDir(root)
	lastFile := ""
	if stats := readHookStats(root); stats != nil && stats.LastFile != nil {
		lastFile = *stats.LastFile
	}
	result, ok := hookAsk(ctx, root, contextDir, prompt, lastFile, stderr)
	if !ok {
		return
	}
	agent, _ := input.object("agent")["name"].(string)
	agentContext := hookAgentContext(input)
	var facts []microskill
	if !microskillsDisabled() {
		facts = readMicroskills(root)
	}
	if !slices.ContainsFunc(facts, microskill.injectable) || !hookPushAllowed(root, host, hookSessionID(input), pushMicroskills) {
		facts = nil
	}
	text := ""
	remember := func(session *sessionState) bool {
		session.LastQuery = &prompt
		if session.Host == nil {
			session.Host = &host
		}
		if agent != "" {
			session.PerAgentQuery[agent] = prompt
		}
		text = relevantHookRetrieval(&result, session, 3, agentContext)
		if text != "" && facts != nil {
			// Facts join the retrieval when it reaches a directory they are
			// scoped to.
			retrieval := session.PendingInjections[len(session.PendingInjections)-1]
			inScope := func(scope string) bool {
				return slices.ContainsFunc(retrieval.Files, func(file string) bool { return scopeHolds(scope, file) })
			}
			if block := claimMicroskills(session, facts, inScope); block != "" {
				text += "\n\n" + block
				session.InjectedTokens += hookContextTokens(block)
			}
		}
		return true
	}
	id := hookSessionID(input)
	if err := updateHookSession(root, id, remember); errors.Is(err, context.DeadlineExceeded) {
		// A peer holds the session lock: still answer the prompt, just
		// without recording it.
		session := readHookSession(root, id)
		remember(&session)
	}
	if text != "" {
		emitHookContext(stdout, "UserPromptSubmit", text)
	}
}

func hookSessionStartLines(ctx context.Context, root string) []string {
	now := time.Now()
	home := hookHomeDir()
	env := hosts.Env{Home: home, Binary: executablePath(), Launch: hosts.ServerEntry()}
	lines := make([]string, 0, 2)
	if note := upkeep.ReconcileWiring(root, "", currentVersion(), now,
		func(repo string) ([]string, error) { return upkeep.WiredHostIDs(repo), nil },
		func(repo string, ids []string, options upkeep.WiringOptions) error {
			return upkeep.RewriteWiring(ctx, repo, ids, options, env)
		},
	); note != "" {
		lines = append(lines, note)
	}
	return lines
}

// runHook handles one host hook event started by the shim at path shim, which
// is empty for shims older than the path argument. ctx ends when the process
// is told to stop; each event's own budget is derived from it.
func runHook(ctx context.Context, event string, user bool, shim string, stdin io.Reader, stdout, stderr io.Writer) {
	input := readHookInput(stdin)
	root := hookProjectDir(input)
	if hookYieldsToProject(user, shim, root, input) {
		return
	}
	if hookHost(input) == hookHostOpencode {
		runOpencodeHook(event, input, root, stdout)
		return
	}

	switch event {
	case "session-start":
		id := hookSessionID(input)
		seedHookTranscriptOffset(root, id, input.string("transcript_path"))
		if _, err := os.Stat(hookSessionPath(root, id)); err == nil {
			_ = updateHookSession(root, id, func(session *sessionState) bool {
				if len(session.InjectedPointers) == 0 && len(session.InjectedRevisions) == 0 {
					return false
				}
				session.InjectedPointers = nil
				session.InjectedRevisions = nil
				return true
			})
		}
		note := strings.Join(hookSessionStartLines(ctx, root), "\n")
		var pending *hookPendingInjection
		banner, orientation := hookOrientation(root)
		if orientation != "" && hookPushAllowed(root, hookHost(input), id, pushOrientation) {
			pending = &hookPendingInjection{Channel: pushOrientation}
		} else {
			orientation = banner
		}
		for _, part := range []string{orientation, hookMicroskillsForSession(root, hookHost(input), id, input.string("cwd"))} {
			if part != "" && note != "" {
				note += "\n\n"
			}
			note += part
		}
		if note != "" {
			emitChargedHookContext(stdout, root, id, "SessionStart", note, pending)
		}
	case "subagent-start":
		// A subagent gets neither SessionStart's note nor, as Explore,
		// CLAUDE.md; without this an Explore subagent started with Grep in 9
		// of 24 delegated questions, with it in none.
		id := hookSessionID(input)
		var pending *hookPendingInjection
		banner, orientation := hookOrientation(root)
		if orientation != "" && hookPushAllowed(root, hookHost(input), id, pushSubagentOrientation) {
			// Without an agent_id its stop cannot be told apart, so nothing
			// is queued.
			if agent := input.string("agent_id"); agent != "" {
				pending = &hookPendingInjection{Channel: pushSubagentOrientation, Agent: agent}
			}
		} else {
			orientation = banner
		}
		if orientation != "" {
			emitChargedHookContext(stdout, root, id, "SubagentStart", orientation, pending)
		}
	case "prompt":
		ctx, cancel := context.WithTimeout(ctx, hookPromptAskTimeout(root))
		defer cancel()
		handleHookPrompt(ctx, input, root, stdout, stderr)
	case "post-edit":
		ctx, cancel := context.WithTimeout(ctx, hookTimeoutDefault)
		defer cancel()
		handleHookPostEdit(ctx, input, root, stdout, stderr)
	case "pre-tool":
		handleHookPreTool(input, root, stdout)
	case "tool-savings":
		handleHookToolUse(input, root, stdout)
	case "cursor-post-tool":
		handleHookCursorPostTool(input, root, stdout)
	case "cursor-mcp":
		handleHookCursorMCP(input, root)
	case "cursor-session-end":
		// Cursor configs written by graft init still call this event; it has
		// nothing to do now that session summaries are gone.
	case "stop":
		handleHookStop(input, root)
	case "post-edit-sync":
		ctx, cancel := context.WithTimeout(ctx, hookTimeoutDefault)
		defer cancel()
		handleHookPostEdit(ctx, input, root, stdout, stderr)
		handleHookStop(input, root)
	}
}

func runHookStatusline(stdin io.Reader, stdout io.Writer) {
	input := readHookInput(stdin)
	root := hookProjectDir(input)
	session := readHookSession(root, hookSessionID(input))
	if agent := input.object("agent")["name"]; agent != nil {
		if name, ok := agent.(string); ok && name != "" {
			_, _ = io.WriteString(stdout, renderHookSubagent(name, &session))
			return
		}
	}
	var contextPercent *int
	if window := input.object("context_window"); window != nil {
		if value, ok := window["used_percentage"].(float64); ok {
			rounded := int(value + 0.5)
			contextPercent = &rounded
		}
	}
	stats, repos := resolveHookStats(root)
	_, _ = io.WriteString(stdout, strings.Join(renderHookStatusline(stats, repos, &session, contextPercent), "\n"))
}

// runOpencodeHook handles the events the opencode plugin forwards, which
// carry micro-skills only: facts at session start, shell outcomes from the
// tool hook, and the fold and resolution at turn end.
func runOpencodeHook(event string, input hookInput, root string, stdout io.Writer) {
	id := hookSessionID(input)
	switch event {
	case "session-start":
		if text := hookMicroskillsForSession(root, hookHostOpencode, id, input.string("cwd")); text != "" {
			emitChargedHookContext(stdout, root, id, "SessionStart", text, nil)
		}
	case "tool-savings":
		observeHookShell(input, root)
	case "stop":
		foldMicroskills(root, id)
		resolveHookTurnInjections(root, id, hookHostOpencode, "", false, func(pending hookPendingInjection) bool {
			return pending.Channel == pushMicroskills
		})
	}
}

// observeHookShell records a tool hook's Bash call and its result as a shell
// observation of the session.
func observeHookShell(input hookInput, root string) {
	if microskillsDisabled() || !slices.Contains(hookShellTools, strings.ToLower(input.string("tool_name"))) {
		return
	}
	toolInput := input.object("tool_input")
	command := hookShellCommand(toolInput["command"])
	if command == "" {
		command = hookShellCommand(toolInput["cmd"])
	}
	workdir, _ := toolInput["workdir"].(string)
	text, failed := shellResponseOutcome(input["tool_response"])
	observation, ok := newShellObservation(root, input.string("agent_id"), input.string("tool_use_id"), command,
		cmp.Or(workdir, input.string("cwd")), text, failed)
	if !ok {
		return
	}
	facts := readMicroskills(root)
	_ = updateHookSession(root, hookSessionID(input), func(session *sessionState) bool {
		recordShellObservation(session, observation, facts)
		return true
	})
}

// hookShellTools are the names a host's shell tool reaches the tool hook
// under: Codex reports its exec tools under several (TokenEconomizer's list).
var hookShellTools = []string{"bash", "shell", "exec_command", "local_shell", "unified_exec", "container.exec"}

// hookShellCommand is a tool input's command, given as a string or argv.
func hookShellCommand(value any) string {
	switch value := value.(type) {
	case string:
		return value
	case []any:
		words := make([]string, 0, len(value))
		for _, word := range value {
			text := fmt.Sprint(word)
			if strings.ContainsAny(text, " \t'\"") {
				text = "'" + strings.ReplaceAll(text, "'", `'\''`) + "'"
			}
			words = append(words, text)
		}
		return strings.Join(words, " ")
	}
	return ""
}
