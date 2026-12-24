package main

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	jsonv2 "encoding/json/v2"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/h0rn3t/Graft/internal/graph"
)

const (
	// hookGuardMinBytes is the file size from which a denial pays for itself:
	// below it the extra turn costs more than the signatures save.
	hookGuardMinBytes = 32 << 10
	// hookGuardLimit caps the held-back commands one session remembers.
	hookGuardLimit = 64
)

// hookWholeFileReaders print every line of the files they name. head, tail and
// sed print a part, which graft does not answer in fewer tokens.
var hookWholeFileReaders = []string{"cat", "nl", "bat", "less"}

// handleHookPreTool runs before a Bash call in Claude Code and holds back one
// that prints a large indexed file whole, naming the graft calls that answer
// it. The same command sent again runs, so the full text stays in reach.
func handleHookPreTool(input hookInput, root string, stdout io.Writer) {
	command, _ := input.object("tool_input")["command"].(string)
	// A pipe or redirection means the text goes somewhere other than the agent.
	if strings.ContainsAny(command, "|>") || !mcpGraphAvailable(hookContextDir(root)) {
		return
	}
	// Denying a chain would also hold back its other commands, whose output
	// then costs a turn of its own.
	for _, words := range hookPipelineHeads(root, command) {
		if !slices.Contains(hookWholeFileReaders, filepath.Base(words[0])) {
			return
		}
	}
	file := hookShellRead(root, cmp.Or(input.string("cwd"), root), command, hookWholeFileReaders, sync.OnceValue(func() map[string]graph.FingerprintFile {
		files := hookIndexedFiles(root)
		maps.DeleteFunc(files, func(_ string, file graph.FingerprintFile) bool { return file.Size < hookGuardMinBytes })
		return files
	}))
	if file == "" {
		return
	}
	reason := fmt.Sprintf("[graft] Held back: %[1]q is large and graft has it indexed. Call graft_file_api {\"file\":%[1]q} for its signatures and spans "+
		"(CLI: graft skeleton), then graft_read_symbol for the definitions you need, several at once with also (CLI: graft read <symbol> --also <symbol>). "+
		"If you need the whole text, send the same command again and it will run.", file)
	sum := sha256.Sum256([]byte(command))
	hash := hex.EncodeToString(sum[:8])
	held := false
	// A denial that cannot be recorded would repeat forever, so it is not sent.
	if err := updateHookSession(root, hookSessionID(input), func(session *sessionState) bool {
		if slices.Contains(session.GuardedCalls, hash) {
			return false
		}
		session.GuardedCalls = keepLast(append(session.GuardedCalls, hash), hookGuardLimit)
		session.InjectedTokens += hookContextTokens(reason)
		held = true
		return true
	}); err != nil || !held {
		return
	}
	output := map[string]any{"hookSpecificOutput": map[string]string{
		"hookEventName":            "PreToolUse",
		"permissionDecision":       "deny",
		"permissionDecisionReason": reason,
	}}
	if data, err := jsonv2.Marshal(output, jsonv2.Deterministic(true)); err == nil {
		_, _ = stdout.Write(data)
	}
}
