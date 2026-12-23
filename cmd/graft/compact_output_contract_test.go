package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/h0rn3t/Graft/internal/graph"
)

func compactOutputRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeFixtureFile(t, root, "src/a.ts", "export function alpha() {\n  return beta();\n}\n\nexport function beta() {\n  return 2;\n}\n")
	writeFixtureFile(t, root, "src/b.ts", "import { beta } from './a';\n\nexport function gamma() {\n  return beta() + beta();\n}\n")
	var stdout, stderr bytes.Buffer
	if status := run([]string{"build", root, "--no-lsp"}, &stdout, &stderr); status != 0 {
		t.Fatalf("run(build) status = %d, stderr = %q", status, stderr.String())
	}
	return root
}

func TestFormatGrepResultNamesEachFileOnce(t *testing.T) {
	symbol := func(name, span string) *graph.GrepSymbolRef {
		return &graph.GrepSymbolRef{Name: name, Kind: "function", Path: "a.go", Span: span}
	}
	result := graph.GrepResult{Pattern: "beta", TotalHits: 5, FilesSearched: 9, Groups: []graph.GrepGroup{
		{Symbol: symbol("alpha", "L1-L9"), Path: "a.go", Hits: []graph.GrepHit{{Line: 2, Text: "beta()"}, {Line: 3, Text: "beta(1)"}}},
		{Path: "b.go", Hits: []graph.GrepHit{{Line: 1, Text: "// beta"}}},
		{Symbol: symbol("beta", "L10-L12"), Path: "a.go", Hits: []graph.GrepHit{{Line: 10, Text: "func beta() {"}}},
		{Path: "a.go", Hits: []graph.GrepHit{{Line: 14, Text: "var _ = beta"}}},
	}}
	const want = "5 hits in 2 files\n" +
		"a.go\n alpha\n  L2: beta()\n  L3: beta(1)\n beta\n  L10: func beta() {\n (module level)\n  L14: var _ = beta\n" +
		"b.go\n  L1: // beta\n"
	if got := formatGrepResult(result); got != want {
		t.Errorf("formatGrepResult() = %q, want %q", got, want)
	}
}

func TestMCPFindAllWithoutSource(t *testing.T) {
	root := compactOutputRepo(t)
	call := func(args map[string]any) string {
		t.Helper()
		got := mcpCall(t.Context(), root, filepath.Join(root, "graft"), "", "graft_find_all", args)
		if got.isError {
			t.Fatalf("mcpCall(graft_find_all, %v) = %q, want hits", args, got.text)
		}
		return got.text
	}
	if got := call(map[string]any{"pattern": "return 2"}); !strings.Contains(got, "export function beta()") {
		t.Errorf("graft_find_all by default = %q, want the enclosing definition", got)
	}
	got := call(map[string]any{"pattern": "return 2", "source": false})
	if want := "1 hit in 1 file\nsrc/a.ts\n beta\n  L6: return 2;"; strings.TrimSpace(got) != want {
		t.Errorf("graft_find_all with source false = %q, want %q", got, want)
	}
}

func TestReadLinesContract(t *testing.T) {
	root := compactOutputRepo(t)
	for _, tc := range []struct{ name, selector, pointer, code string }{
		{"range", "src/a.ts:2-3", "src/a.ts:L2-L3", "  return beta();\n}"},
		{"pointer form", "src/a.ts:L5-L7", "src/a.ts:L5-L7", "export function beta() {\n  return 2;\n}"},
		{"one line", "./src/a.ts:6", "src/a.ts:L6-L6", "  return 2;"},
		{"past the end", "src/a.ts:6-900", "src/a.ts:L6-L8", "  return 2;\n}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if status := run([]string{"read", tc.selector, root}, &stdout, &stderr); status != 0 {
				t.Fatalf("run(read %s) status = %d, stderr = %q", tc.selector, status, stderr.String())
			}
			if got := stdout.String(); !strings.Contains(got, tc.pointer+"\n") || !strings.Contains(got, "```\n"+tc.code+"\n```") {
				t.Errorf("run(read %s) = %q, want %s with %q", tc.selector, got, tc.pointer, tc.code)
			}
		})
	}
	for _, selector := range []string{"src/a.ts:900", "src/a.ts:3-2", "src/a.ts:0-2", "src/missing.ts:1-2", "../secret:1-2"} {
		var stdout, stderr bytes.Buffer
		if status := run([]string{"read", selector, root}, &stdout, &stderr); status != 1 || stdout.Len() != 0 {
			t.Errorf("run(read %s) = (%d, %q), want status 1 and no source", selector, status, stdout.String())
		}
	}
	got := mcpCall(t.Context(), root, filepath.Join(root, "graft"), "", "graft_read_symbol", map[string]any{"symbol": "src/a.ts:1-3", "also": []any{"src/b.ts:3-5"}})
	if got.isError || !strings.Contains(got.text, "return beta();") || !strings.Contains(got.text, "return beta() + beta();") {
		t.Errorf("graft_read_symbol of two ranges = %#v, want both", got)
	}
}

func TestCallersNameEveryLine(t *testing.T) {
	root := t.TempDir()
	writeFixtureFile(t, root, "go.mod", "module example.com/m\n\ngo 1.27\n")
	writeFixtureFile(t, root, "a.go", "package m\n\nfunc strip(s string) string { return s }\n\nfunc build(a, b, c string) string {\n\ta = strip(a)\n\tb = strip(b) + strip(b)\n\n\treturn a + b + strip(c)\n}\n\nfunc once() string { return strip(\"\") }\n")
	var stdout, stderr bytes.Buffer
	if status := run([]string{"build", root, "--no-lsp"}, &stdout, &stderr); status != 0 {
		t.Fatalf("run(build) status = %d, stderr = %q", status, stderr.String())
	}
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"text", nil, "      6: a = strip(a)\n      also at L7, L9\n"},
		{"json", []string{"--json"}, "\"line\": 6,\n          \"moreLines\": [\n            7,\n            9\n          ]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if status := run(append([]string{"callers", "strip", root}, tc.args...), &stdout, &stderr); status != 0 {
				t.Fatalf("run(callers strip) status = %d, stderr = %q", status, stderr.String())
			}
			if got := stdout.String(); !strings.Contains(got, tc.want) || strings.Count(got, "also at")+strings.Count(got, "moreLines") != 1 {
				t.Errorf("run(callers strip) = %q, want %q for build alone", got, tc.want)
			}
		})
	}
	for _, args := range []map[string]any{{"symbol": "strip"}, {"symbol": "strip", "depth": float64(2)}} {
		got := mcpCall(t.Context(), root, filepath.Join(root, "graft"), "", "graft_trace_calls", args)
		if got.isError || !strings.Contains(got.text, "at L6, L7, L9") || !strings.Contains(got.text, "at L12") {
			t.Errorf("graft_trace_calls(%v) = %#v, want build at L6, L7, L9 and once at L12", args, got)
		}
	}
}
