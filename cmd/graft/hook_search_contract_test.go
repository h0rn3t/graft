package main

import (
	"bytes"
	jsonv2 "encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/h0rn3t/Graft/internal/graph"
)

// runToolSavingsHook runs the Claude Code PostToolUse hook for one tool call
// and returns the context it adds for the model, or "" when it adds none.
func runToolSavingsHook(t *testing.T, root, session, tool string, toolInput map[string]any) string {
	t.Helper()
	stdin, err := jsonv2.Marshal(map[string]any{"session_id": session, "cwd": root, "tool_name": tool, "tool_input": toolInput, "tool_response": "ok"})
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if status := runWithInput([]string{"_hook", "tool-savings"}, bytes.NewReader(stdin), &stdout, &stderr); status != 0 {
		t.Fatalf("runWithInput(tool-savings, %s %v) status = %d, want 0; stderr = %q", tool, toolInput, status, stderr.String())
	}
	if stdout.Len() == 0 {
		return ""
	}
	var output struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := jsonv2.Unmarshal(stdout.Bytes(), &output); err != nil || output.HookSpecificOutput.HookEventName != "PostToolUse" {
		t.Fatalf("tool-savings(%s %v) stdout = %q, want PostToolUse context (%v)", tool, toolInput, stdout.String(), err)
	}
	return output.HookSpecificOutput.AdditionalContext
}

func indexedHookRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	wiring := graph.WiringPath(filepath.Join(root, "graft"))
	if err := os.MkdirAll(filepath.Dir(wiring), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wiring, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "internal", "graph"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_PROJECT_DIR", root)
	t.Setenv("GRAFT_DIR", "")
	return root
}

func TestHookSearchNudgeContract(t *testing.T) {
	root := indexedHookRepo(t)
	cases := []struct {
		name, tool string
		input      map[string]any
		want       string
	}{
		{"recursive grep", "Bash", map[string]any{"command": `grep -rn "fooBar" --include='*.go' .`}, `graft_find_all {"pattern":"fooBar"}`},
		{"ripgrep in a subtree", "Bash", map[string]any{"command": `rg -i 'a\.b' internal/graph`}, `graft_find_all {"pattern":"a\\.b","ignore_case":true,"in":"internal/graph"}`},
		{"basic regex alternation", "Bash", map[string]any{"command": `grep -rn 'Foo\|Bar' .`}, `graft_find_all {"pattern":"Foo|Bar"}`},
		{"fixed string cluster", "Bash", map[string]any{"command": `grep -rnF 'a.b' .`}, `graft_find_all {"pattern":"a.b","fixed":true}`},
		{"pattern after -e", "Bash", map[string]any{"command": `grep -r -e needle -- internal`}, `graft_find_all {"pattern":"needle","in":"internal"}`},
		{"after cd", "Bash", map[string]any{"command": `cd internal && grep -rn foo graph`}, `graft_find_all {"pattern":"foo","in":"internal/graph"}`},
		{"glob in a subtree", "Bash", map[string]any{"command": `grep -rn foo internal/graph/*.go`}, `graft_find_all {"pattern":"foo","in":"internal/graph"}`},
		{"glob at the root", "Bash", map[string]any{"command": `grep -rn foo *.go`}, `graft_find_all {"pattern":"foo"}`},
		{"shell variable path", "Bash", map[string]any{"command": `grep -rn foo $R/internal`}, ""},
		{"home path", "Bash", map[string]any{"command": `grep -rn foo ~/internal`}, ""},
		{"git grep", "Bash", map[string]any{"command": `git grep -n Handler`}, `graft_find_all {"pattern":"Handler"}`},
		{"grep tool", "Grep", map[string]any{"pattern": "Foo", "path": filepath.Join(root, "internal"), "-i": true}, `graft_find_all {"pattern":"Foo","ignore_case":true,"in":"internal"}`},
		{"pipeline filter", "Bash", map[string]any{"command": `git log --oneline | grep fix`}, ""},
		{"one file", "Bash", map[string]any{"command": `grep -n foo internal/graph/x.go`}, ""},
		{"outside the repo", "Bash", map[string]any{"command": `grep -rn foo /usr/include`}, ""},
		{"graft cards", "Bash", map[string]any{"command": `grep -rn foo graft/`}, ""},
		{"graft itself", "Bash", map[string]any{"command": `graft grep foo`}, ""},
		{"not a search", "Bash", map[string]any{"command": `go test ./...`}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := runToolSavingsHook(t, root, "case-"+strings.ReplaceAll(tc.name, " ", "-"), tc.tool, tc.input)
			if tc.want == "" && got != "" || !strings.Contains(got, tc.want) {
				t.Errorf("tool-savings(%s %v) context = %q, want %q", tc.tool, tc.input, got, tc.want)
			}
		})
	}
}

func TestHookSearchNudgeIsCappedPerSession(t *testing.T) {
	root := indexedHookRepo(t)
	input := map[string]any{"command": "grep -rn foo ."}
	for call := 1; call <= hookSearchNudgeLimit+1; call++ {
		got := runToolSavingsHook(t, root, "capped", "Bash", input)
		if want := call <= hookSearchNudgeLimit; (got != "") != want {
			t.Errorf("tool-savings(call %d of one session) context = %q, want context %t", call, got, want)
		}
	}
}

func TestCursorPostToolSearchNudge(t *testing.T) {
	root := indexedHookRepo(t)
	stdin, err := jsonv2.Marshal(map[string]any{
		"conversation_id": "cursor-search",
		"cwd":             root,
		"tool_name":       "Shell",
		"tool_input":      map[string]any{"command": `grep -rn "fooBar" .`},
		"tool_output":     "foo",
	})
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if status := runWithInput([]string{"_hook", "cursor-post-tool"}, bytes.NewReader(stdin), &stdout, &stderr); status != 0 {
		t.Fatalf("runWithInput(cursor-post-tool) status = %d, want 0; stderr = %q", status, stderr.String())
	}
	var output struct {
		AdditionalContext string `json:"additional_context"`
	}
	if err := jsonv2.Unmarshal(stdout.Bytes(), &output); err != nil {
		t.Fatalf("cursor-post-tool stdout = %q, want additional_context (%v)", stdout.String(), err)
	}
	if !strings.Contains(output.AdditionalContext, `graft_find_all {"pattern":"fooBar"}`) {
		t.Errorf("cursor-post-tool context = %q, want the graft_find_all replacement", output.AdditionalContext)
	}
	stdout.Reset()
	if status := runWithInput([]string{"_hook", "cursor-post-tool"}, bytes.NewReader(stdin), &stdout, &stderr); status != 0 {
		t.Fatalf("runWithInput(cursor-post-tool second) status = %d, want 0; stderr = %q", status, stderr.String())
	}
	if stdout.Len() != 0 {
		t.Errorf("cursor-post-tool second context = %q, want none after the session cap", stdout.String())
	}
}

func TestHookSearchNudgeNeedsAGraph(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CLAUDE_PROJECT_DIR", root)
	t.Setenv("GRAFT_DIR", "")
	if got := runToolSavingsHook(t, root, "bare", "Bash", map[string]any{"command": "grep -rn foo ."}); got != "" {
		t.Errorf("tool-savings(grep in a repo without a graph) context = %q, want none", got)
	}
}

// indexFiles records files as indexed source of root.
func indexFiles(t *testing.T, root string, files ...string) {
	t.Helper()
	fingerprint := graph.Fingerprint{Version: 1, Extractor: graph.ExtractorID, Files: map[string]graph.FingerprintFile{}}
	for _, file := range files {
		fingerprint.Files[file] = graph.FingerprintFile{Size: 1, MTimeMS: 1, Hash: "h"}
	}
	data, err := jsonv2.Marshal(fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	path, err := graph.FingerprintPath(filepath.Join(root, "graft"), graph.ExtractorID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if graph.ReadFingerprintScope(filepath.Join(root, "graft")) == nil {
		t.Fatalf("fingerprint %s is not readable back", data)
	}
}

func TestHookReadNudgeContract(t *testing.T) {
	root := indexedHookRepo(t)
	indexFiles(t, root, "internal/graph/x.go", "main.go")
	for _, tc := range []struct{ name, command, want string }{
		{"cat", "cat internal/graph/x.go", "internal/graph/x.go"},
		{"sed range", "sed -n '1,40p' main.go", "main.go"},
		{"head with a count", "head -n 20 main.go", "main.go"},
		{"rtk proxy", "rtk proxy cat main.go", "main.go"},
		{"later in a chain", "git status; cd internal && cat graph/x.go | head", "internal/graph/x.go"},
		{"absolute path", "cat '" + filepath.Join(root, "main.go") + "'", "main.go"},
		{"second operand", "cat README.md main.go", "main.go"},
		{"unindexed file", "cat README.md", ""},
		{"outside the repo", "cat /etc/hosts", ""},
		{"in-place edit", "sed -i '' s/a/b/ main.go", ""},
		{"pipeline filter", "git log | head main.go", ""},
		{"heredoc body", "cat > notes.txt <<'E'\ncat main.go\nE", ""},
		{"not a read", "go vet main.go", ""},
		{"single-file grep", "grep -n foo main.go", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := runToolSavingsHook(t, root, "read-"+strings.ReplaceAll(tc.name, " ", "-"), "Bash", map[string]any{"command": tc.command})
			if tc.want == "" {
				if got != "" {
					t.Errorf("tool-savings(%q) context = %q, want none", tc.command, got)
				}
				return
			}
			for _, want := range []string{"graft skeleton \"" + tc.want + "\"", "graft read"} {
				if !strings.Contains(got, want) {
					t.Errorf("tool-savings(%q) context = %q, want it to contain %q", tc.command, got, want)
				}
			}
		})
	}
}

func TestHookReadNudgeHasItsOwnAllowanceAndChannel(t *testing.T) {
	root := indexedHookRepo(t)
	indexFiles(t, root, "main.go")
	contradictChannel(t, root, hookHostClaude, pushNudge)
	read := map[string]any{"command": "cat main.go"}
	if got := runToolSavingsHook(t, root, "s", "Bash", map[string]any{"command": "grep -rn foo ."}); got != "" {
		t.Errorf("tool-savings(raw search, nudge off) context = %q, want none", got)
	}
	if got := runToolSavingsHook(t, root, "s", "Bash", read); got == "" {
		t.Error("tool-savings(first cat, search nudge off) context is empty, want a read nudge")
	}
	if got := runToolSavingsHook(t, root, "s", "Bash", read); got != "" {
		t.Errorf("tool-savings(second cat) context = %q, want none", got)
	}
	if got := readHookSession(root, "s").PendingInjections; len(got) != 1 || got[0].Channel != pushReadNudge {
		t.Errorf("pending = %+v, want one %s injection", got, pushReadNudge)
	}
	contradictChannel(t, root, hookHostClaude, pushReadNudge)
	if got := runToolSavingsHook(t, root, "off", "Bash", read); got != "" {
		t.Errorf("tool-savings(cat, read nudge off) context = %q, want none", got)
	}
}

func TestHookStopCountsShellSourceReads(t *testing.T) {
	bash := func(id, command string) toolCall {
		return toolCall{id, "Bash", map[string]any{"command": command}}
	}
	graftCall := toolCall{"g", "mcp__graft__graft_find_code", map[string]any{"query": "x"}}
	for _, tc := range []struct {
		name        string
		channel     string
		calls       []toolCall
		sourceReads int
		want        pushTally
	}{
		{"cat before graft contradicts the orientation", pushOrientation, []toolCall{bash("a", "cat main.go"), graftCall}, 1, pushTally{Contradicted: 1}},
		{"raw search before graft contradicts the orientation", pushOrientation, []toolCall{bash("a", "grep -rn foo ."), graftCall}, 1, pushTally{Contradicted: 1}},
		{"single-file grep is a source read", pushOrientation, []toolCall{bash("a", "grep -n foo main.go"), graftCall}, 1, pushTally{Contradicted: 1}},
		{"unindexed reads are no evidence", pushOrientation, []toolCall{bash("a", "cat README.md"), graftCall}, 0, pushTally{Confirmed: 1}},
		{"read nudge confirmed after another read", pushReadNudge, []toolCall{bash("a", "cat main.go"), graftCall}, 1, pushTally{Confirmed: 1}},
		{"read nudge ignored", pushReadNudge, []toolCall{bash("a", "cat main.go")}, 1, pushTally{Contradicted: 1}},
		{"read nudge without evidence", pushReadNudge, []toolCall{bash("a", "ls")}, 0, pushTally{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := indexedHookRepo(t)
			indexFiles(t, root, "main.go")
			if err := writeHookSession(root, "s", sessionState{PerAgentQuery: map[string]string{}, PendingInjections: []hookPendingInjection{{Channel: tc.channel}}}); err != nil {
				t.Fatal(err)
			}
			transcript := filepath.Join(t.TempDir(), "t.jsonl")
			appendToolCalls(t, transcript, tc.calls...)
			got := stopSession(root, transcript)
			if got.SourceReads != tc.sourceReads || got.PushTally[tc.channel] != tc.want {
				t.Errorf("after %v source reads = %d, %s tally = %+v; want %d and %+v", tc.calls, got.SourceReads, tc.channel, got.PushTally[tc.channel], tc.sourceReads, tc.want)
			}
		})
	}
}
