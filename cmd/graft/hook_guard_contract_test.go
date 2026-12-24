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

// runPreToolHook runs the Claude Code PreToolUse hook for one tool call and
// returns the reason it gives for holding the call back, or "" when it runs.
func runPreToolHook(t *testing.T, root, session, tool string, toolInput map[string]any) string {
	t.Helper()
	stdin, err := jsonv2.Marshal(map[string]any{"session_id": session, "cwd": root, "hook_event_name": "PreToolUse", "tool_name": tool, "tool_input": toolInput})
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if status := runWithInput([]string{"_hook", "pre-tool"}, bytes.NewReader(stdin), &stdout, &stderr); status != 0 {
		t.Fatalf("runWithInput(pre-tool, %s %v) status = %d, want 0; stderr = %q", tool, toolInput, status, stderr.String())
	}
	if stdout.Len() == 0 {
		return ""
	}
	var output struct {
		HookSpecificOutput struct {
			HookEventName            string `json:"hookEventName"`
			PermissionDecision       string `json:"permissionDecision"`
			PermissionDecisionReason string `json:"permissionDecisionReason"`
		} `json:"hookSpecificOutput"`
	}
	if err := jsonv2.Unmarshal(stdout.Bytes(), &output); err != nil ||
		output.HookSpecificOutput.HookEventName != "PreToolUse" || output.HookSpecificOutput.PermissionDecision != "deny" {
		t.Fatalf("pre-tool(%s %v) stdout = %q, want a PreToolUse denial (%v)", tool, toolInput, stdout.String(), err)
	}
	return output.HookSpecificOutput.PermissionDecisionReason
}

// indexSizedFiles writes large.go at the guard's size limit and small.go one
// byte below it, and indexes both.
func indexSizedFiles(t *testing.T, root string) {
	t.Helper()
	indexFiles(t, root, "internal/large.go", "small.go")
	fingerprint := graph.ReadFingerprintScope(filepath.Join(root, "graft"))
	fingerprint.Files["internal/large.go"] = graph.FingerprintFile{Size: 32768, MTimeMS: 1, Hash: "h"}
	fingerprint.Files["small.go"] = graph.FingerprintFile{Size: 32767, MTimeMS: 1, Hash: "h"}
	data, err := jsonv2.Marshal(fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	path, err := graph.FingerprintPath(filepath.Join(root, "graft"), graph.ExtractorID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestHookGuardContract(t *testing.T) {
	root := indexedHookRepo(t)
	indexSizedFiles(t, root)
	for _, tc := range []struct {
		name, command string
		held          bool
	}{
		{"cat", "cat internal/large.go", true},
		{"cat with line numbers", "cat -n internal/large.go", true},
		{"after cd", "cd internal && cat large.go", true},
		{"after a small file", "cat small.go internal/large.go", true},

		{"chained after other work", "git status; cat internal/large.go", false},
		{"chained before other work", "cat internal/large.go; ls", false},
		{"small file", "cat small.go", false},
		{"unindexed file", "cat README.md", false},
		{"filtered", "cat internal/large.go | wc -l", false},
		{"copied", "cat internal/large.go > copy.txt", false},
		{"line range", "sed -n '1,40p' internal/large.go", false},
		{"head", "head -30 internal/large.go", false},
		{"single-file grep", "grep -n foo internal/large.go", false},
		{"recursive grep", "grep -rn foo .", false},
		{"not a read", "go vet internal/large.go", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := runPreToolHook(t, root, "guard-"+strings.ReplaceAll(tc.name, " ", "-"), "Bash", map[string]any{"command": tc.command})
			if held := strings.Contains(got, `graft_file_api {"file":"internal/large.go"}`); held != tc.held || !tc.held && got != "" {
				t.Errorf("pre-tool(%q) reason = %q, want held back %t", tc.command, got, tc.held)
			}
			// A denial must not teach micro-skills that the command is broken.
			if line, _ := shellErrorLine(got); line != "" {
				t.Errorf("shellErrorLine(reason) = %q, want none", line)
			}
		})
	}
}

func TestHookGuardLetsARepeatedCallRun(t *testing.T) {
	root := indexedHookRepo(t)
	indexSizedFiles(t, root)
	read := map[string]any{"command": "cat internal/large.go", "description": "Read main"}
	if got := runPreToolHook(t, root, "s", "Bash", read); got == "" {
		t.Fatal("pre-tool(first cat) let the call run, want a denial")
	}
	if got := readHookSession(root, "s"); got.InjectedTokens == 0 || got.ReadNudges != 0 {
		t.Errorf("after a denial injected tokens = %d, read nudges = %d; want the reason charged and no nudge spent", got.InjectedTokens, got.ReadNudges)
	}
	read["description"] = "Read main again"
	if got := runPreToolHook(t, root, "s", "Bash", read); got != "" {
		t.Errorf("pre-tool(same command again) reason = %q, want the call to run", got)
	}
	if got := runPreToolHook(t, root, "s", "Bash", map[string]any{"command": "cat -n internal/large.go"}); got == "" {
		t.Error("pre-tool(another read) let the call run, want a denial")
	}
	if got := runPreToolHook(t, root, "other", "Bash", read); got == "" {
		t.Error("pre-tool(same command, another session) let the call run, want a denial")
	}
}

func TestHookGuardNeedsAGraph(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CLAUDE_PROJECT_DIR", root)
	t.Setenv("GRAFT_DIR", "")
	if got := runPreToolHook(t, root, "bare", "Bash", map[string]any{"command": "cat main.go"}); got != "" {
		t.Errorf("pre-tool(cat in a repo without a graph) reason = %q, want none", got)
	}
}
