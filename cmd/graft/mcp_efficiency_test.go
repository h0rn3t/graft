package main

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/h0rn3t/Graft/internal/graph"
	"github.com/h0rn3t/Graft/internal/savings"
)

func TestMCPDetailModes(t *testing.T) {
	root, dir := buildFillFixture(t, map[string]string{"a.go": "package a\nfunc Caller() int {return Helper()}\nfunc Helper() int {\n x:=42\n" + strings.Repeat(" x++\n", 140) + " return x\n}\n"})
	for _, tc := range []struct {
		mode              string
		body, helper, bad bool
	}{
		{"source", true, true, false}, {"auto", false, true, false}, {"none", false, false, false}, {"signatures", false, true, false}, {"invalid", false, false, true},
	} {
		args := map[string]any{"symbol": "Caller", "include_callees": tc.mode, "budget": float64(512)}
		res := mcpCall(t.Context(), root, dir, "", "graft_read_symbol", args)
		if res.isError != tc.bad || strings.Contains(res.text, "x:=42") != tc.body || strings.Contains(res.text, "Direct callees") != tc.helper {
			t.Errorf("%s: %s", tc.mode, res.text)
		}
	}
}

func TestMCPReuse(t *testing.T) {
	root, dir := buildFillFixture(t, map[string]string{"a.go": "package a\nfunc Alpha() int { return 42 }\nfunc Beta() int { return Alpha() }\n"})
	call := func(tool string, args map[string]any) string {
		r := mcpCall(t.Context(), root, dir, "", "graft_"+tool, args)
		if r.isError {
			t.Fatal(r.text)
		}
		return r.text
	}
	for _, tc := range []struct{ tool, key, value string }{
		{"find_code", "query", "Alpha"}, {"read_symbol", "symbol", "Alpha"}, {"file_api", "file", "a.go"}, {"trace_calls", "symbol", "Alpha"},
	} {
		args := map[string]any{tc.key: tc.value, "seen": []any{}}
		if tc.tool == "find_code" {
			args["limit"] = float64(1)
			args["full"] = true
		}
		s := call(tc.tool, args)
		ref := regexp.MustCompile("ref: ([0-9a-f]{24})").FindStringSubmatch(s)
		if ref == nil {
			t.Errorf("%s: %s", tc.tool, s)
			continue
		}
		args["seen"] = []any{ref[1]}
		if got := call(tc.tool, args); !strings.Contains(got, "unchanged") || strings.Contains(got, "return 42") {
			t.Errorf("%s: %s", tc.tool, got)
		}
		if tc.tool == "find_code" {
			got := call("read_symbol", map[string]any{"symbol": "Alpha", "also": []any{"Beta"}, "seen": args["seen"]})
			if !strings.Contains(got, "unchanged") || strings.Contains(got, "return 42") || !strings.Contains(got, "return Alpha") {
				t.Error(got)
			}
		}
	}
}

func TestMCPQuestionWindows(t *testing.T) {
	code := "func Dispatcher() {\n queryCache := mcpQuery(args)\n _ = queryCache\n" + strings.Repeat(" step()\n", 24) + " if valid {\n refresh = graph.EnsureFreshGraph(\n root, options,\n )\n }\n" + strings.Repeat(" step()\n", 35) + " persistSnapshot()\n}\n"
	lines := strings.Split(code, "\n")
	got := questionWindow(lines, 10, "refresh graph persist snapshot", "dispatcher.go:L10-L80")
	for _, part := range []string{"L37:  if valid", "L38:  refresh = graph.EnsureFreshGraph(", "root, options", "persistSnapshot()", "…\n"} {
		if !strings.Contains(got, part) {
			t.Errorf("missing %s in %s", part, got)
		}
	}
	root, dir := buildFillFixture(t, map[string]string{"dispatcher.go": "package dispatcher\n" + code})
	r := mcpCall(t.Context(), root, dir, "", "graft_find_code", map[string]any{"query": "how does MCP refresh the graph before a query", "budget": float64(138)})
	if !strings.Contains(r.text, "EnsureFreshGraph(") {
		t.Error(r.text)
	}
}

func TestMCPStructuralBatches(t *testing.T) {
	root, dir := buildFillFixture(t, map[string]string{"a.go": "package a\n// Record stores private information.\ntype Record struct {\n Private int\n}\nfunc Alpha() {Beta()}\n", "b.go": "package a\nfunc Beta() {}\n"})
	for _, tc := range []struct {
		tool string
		args map[string]any
		bad  bool
		want []string
	}{
		{"file_api", map[string]any{"file": "a.go", "also": []any{"absent.go", "b.go"}, "view": "compact"}, false, []string{"Record", "Alpha", "Beta", "missing"}},
		{"trace_calls", map[string]any{"symbol": "Alpha", "also": []any{"Beta", "absent"}, "direction": "out"}, false, []string{"Alpha", "Beta", "missing"}},
		{"trace_calls", map[string]any{"symbol": "Alpha", "also": []any{"Beta"}, "to": "Beta"}, true, nil},
		{"file_api", map[string]any{"file": "a.go", "also": []any{""}}, true, nil},
		{"file_api", map[string]any{"file": "a.go", "seen": []any{"bad"}}, true, nil},
		{"read_symbol", map[string]any{"symbol": "Alpha", "also": []any{"Beta"}, "include_callees": "none"}, false, []string{"func Alpha", "func Beta"}},
		{"read_symbol", map[string]any{"symbol": "Alpha", "also": []any{"Beta"}, "include_callees": "signatures"}, false, []string{"func Alpha", "func Beta"}},
		{"read_symbol", map[string]any{"symbol": "Alpha", "also": []any{"Beta"}, "include_callees": "bogus"}, true, nil},
		{"read_symbol", map[string]any{"symbol": "a.go:Alpha"}, false, []string{"func Alpha"}},
		{"read_symbol", map[string]any{"symbol": "b.go:Alpha"}, false, []string{"no exact symbol"}},
		{"read_symbol", map[string]any{"symbol": "Alpha", "include_callees": []any{}}, true, nil},
		{"read_symbol", map[string]any{"symbol": "Alpha", "seen": []any{"xyz"}}, true, nil},
		{"file_api", map[string]any{"file": "a.go", "also": []any{"a.go", "a.go", "a.go", "a.go", "a.go", "a.go", "a.go"}, "budget": float64(128)}, false, []string{"omitted"}},
	} {
		r := mcpCall(t.Context(), root, dir, "", "graft_"+tc.tool, tc.args)
		if r.isError != tc.bad || !containsAll(r.text, tc.want) || tc.args["view"] == "compact" && (strings.Contains(r.text, "Private") || strings.Contains(r.text, "private information")) || tc.args["budget"] != nil && savings.Length(r.text) > 512 {
			t.Errorf("%v: %+v", tc.args, r)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if !mcpCall(ctx, root, dir, "", "graft_trace_calls", map[string]any{"symbol": "Alpha", "also": []any{"Beta"}}).isError {
		t.Error("accepted canceled batch")
	}
}

func TestMCPScopedReferences(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"api", "web"} {
		writeReadFixture(t, filepath.Join(root, name))
	}
	dir := filepath.Join(root, "graft")
	if err := graph.WriteWorkspace(dir, []string{"api", "web", "offline"}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ tool, key, path string }{{"file_api", "file", "src/one.ts"}, {"read_symbol", "symbol", "src/one.ts::alpha"}} {
		args := map[string]any{tc.key: "api/" + tc.path, "seen": []any{}}
		first := mcpCall(t.Context(), root, dir, "", "graft_"+tc.tool, args)
		ref := regexp.MustCompile("ref: ([0-9a-f]{24})").FindStringSubmatch(first.text)
		if len(ref) != 2 {
			t.Fatal(first.text)
		}
		args["seen"] = []any{ref[1]}
		args["also"] = []any{"web/" + tc.path}
		got := mcpCall(t.Context(), root, dir, "", "graft_"+tc.tool, args)
		if strings.Count(got.text, "unchanged") != 1 || !containsAll(got.text, []string{"api/", "web/", "workspace"}) {
			t.Error(got.text)
		}
	}
}

func TestMCPReferenceFreshness(t *testing.T) {
	root, dir := buildFillFixture(t, map[string]string{"a.go": "package a\nfunc Alpha() int {return 42}\nfunc Beta() int {return Alpha()}\n"})
	cache := new(queryCache)
	defer cache.memo.Wait()
	for _, tool := range []string{"read_symbol", "trace_calls"} {
		args := map[string]any{"symbol": "Alpha", "seen": []any{}}
		call := func() string { return mcpCallWithCache(t.Context(), root, dir, "", "graft_"+tool, args, cache).text }
		first := call()
		ref := regexp.MustCompile("ref: ([0-9a-f]{24})").FindStringSubmatch(first)
		if ref == nil {
			t.Fatal(first)
		}
		args["seen"] = []any{ref[1]}
		if !strings.Contains(call(), "unchanged") {
			t.Fatal(first)
		}
		code := "package a\nfunc Alpha() int {return 43}\nfunc Beta() int {return Alpha()}\n"
		if tool == "trace_calls" {
			code += "func Gamma() int {return Alpha()}\n"
		}
		writeFixtureFile(t, root, "a.go", code)
		if got := call(); strings.Contains(got, "unchanged") || tool == "read_symbol" && !strings.Contains(got, "43") || tool == "trace_calls" && !strings.Contains(got, "Gamma") {
			t.Error(got)
		}
	}
}

func TestMCPIndependentReaders(t *testing.T) {
	root, dir := buildFillFixture(t, map[string]string{"a.go": "package a\nfunc Alpha() int {return 42}\nfunc Beta() int {return Alpha()}\n"})
	cache := new(queryCache)
	defer cache.memo.Wait()
	initial := mcpCallWithCache(t.Context(), root, dir, "", "graft_read_symbol", map[string]any{"symbol": "Alpha", "seen": []any{}}, cache)
	match := regexp.MustCompile("ref: ([0-9a-f]{24})").FindStringSubmatch(initial.text)
	if match == nil {
		t.Fatal(initial.text)
	}
	var group sync.WaitGroup
	for i := range 8 {
		group.Go(func() {
			args := map[string]any{"symbol": "Beta", "include_callees": "source"}
			reuse := i%2 == 0
			if reuse {
				args["seen"] = []any{match[1]}
			}
			got := mcpCallWithCache(t.Context(), root, dir, "", "graft_read_symbol", args, cache)
			if got.isError || strings.Contains(got.text, "unchanged") != reuse || strings.Contains(got.text, "return 42") == reuse {
				t.Errorf("reuse=%t: %s", reuse, got.text)
			}
		})
	}
	group.Wait()
}

func TestMCPTraceWorkBound(t *testing.T) {
	t.Setenv("GRAFT_NO_REFRESH", "1")
	dir := t.TempDir()
	writeQueryCacheFixture(t, dir, 90)
	r := mcpCall(t.Context(), filepath.Dir(dir), dir, "", "graft_trace_calls", map[string]any{"symbol": "alpha", "also": []any{"other"}, "seen": []any{}})
	if r.isError || !containsAll(r.text, []string{"incomplete", "work limit", "alpha · function", "other — omitted"}) || strings.Contains(r.text, "ref:") {
		t.Error(r.text)
	}
}

func TestMCPWorkspaceStructureScope(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"api", "web"} {
		writeReadFixture(t, filepath.Join(root, name))
	}
	dir := filepath.Join(root, "graft")
	if err := graph.WriteWorkspace(dir, []string{"api", "web"}); err != nil {
		t.Fatal(err)
	}
	for _, args := range []map[string]any{
		{"symbol": "alpha", "to": "shared"},
		{"symbol": "alpha", "to": "shared", "budget": float64(512)},
	} {
		r := mcpCall(t.Context(), root, dir, "", "graft_trace_calls", args)
		if !r.isError || !strings.Contains(r.text, "start the server inside the repository") {
			t.Errorf("workspace path %v: %s", args, r.text)
		}
	}
	for _, view := range []string{"full", "compact"} {
		r := mcpCall(t.Context(), root, dir, "", "graft_file_api", map[string]any{"file": "api/src/one.ts", "view": view})
		if r.isError || !containsAll(r.text, []string{"api/src/one.ts", "alpha()", "shared()"}) {
			t.Errorf("view %q: %s", view, r.text)
		}
	}
	for _, scope := range []string{"api/", "api/src"} {
		args := map[string]any{"symbol": "alpha", "in": scope}
		for _, batch := range []bool{false, true} {
			if batch {
				args["also"] = []any{"shared"}
			}
			r := mcpCall(t.Context(), root, dir, "", "graft_trace_calls", args)
			if r.isError || !containsAll(r.text, []string{"## api/", "alpha · function"}) || strings.Contains(r.text, "## web/") ||
				(batch && !strings.Contains(r.text, "shared · function")) {
				t.Errorf("scope %q, batch %t: %s", scope, batch, r.text)
			}
		}
	}
}

func TestGoEvidenceStatementBounds(t *testing.T) {
	lines := strings.Split("func f() {\n if ok {\n call(\n arg,\n )\n }\n}", "\n")
	if lo, hi := goEvidence(lines, 3, 3, 4); lo != 1 || hi != 6 {
		t.Errorf("statement bounds = [%d,%d), want [1,6)", lo, hi)
	}
	for _, invalid := range [][]string{lines[:4], append(lines, make([]string, 500)...)} {
		if lo, hi := goEvidence(invalid, 3, 3, 4); lo != 3 || hi != 4 {
			t.Errorf("fallback bounds = [%d,%d), want [3,4)", lo, hi)
		}
	}
}

func TestCallersWorkspaceChildAndDirectory(t *testing.T) {
	root := t.TempDir()
	children := []string{"src", "web"}
	for _, name := range children {
		writeReadFixture(t, filepath.Join(root, name))
	}
	if err := graph.WriteWorkspace(filepath.Join(root, "graft"), children); err != nil {
		t.Fatal(err)
	}
	for _, scope := range []string{"src", "src/", "src/src"} {
		var out, diag bytes.Buffer
		status := run([]string{"callers", "alpha", root, "--in", scope}, &out, &diag)
		if status != 0 || !containsAll(out.String(), []string{"## src/", "alpha · function"}) || strings.Contains(out.String(), "## web/") != (scope == "src") {
			t.Errorf("--in %s: exit %d, %s%s", scope, status, out.String(), diag.String())
		}
	}
}

func TestWorkspaceFileAPIResolution(t *testing.T) {
	root := t.TempDir()
	for _, child := range []string{"api", "web"} {
		writeReadFixture(t, filepath.Join(root, child))
	}
	writeFixtureFile(t, root, "api/src/unique.ts", "export function unique() { return 3; }\n")
	dir := filepath.Join(root, "graft")
	if err := graph.WriteWorkspace(dir, []string{"api", "web"}); err != nil {
		t.Fatal(err)
	}
	for _, args := range []map[string]any{{}, {"view": "compact"}, {"view": "full"}, {"seen": []any{}}, {"budget": float64(512)}, {"also": []any{"web/src/two.ts"}}} {
		for file, want := range map[string][]string{
			"unique.ts":      {"api/src/unique.ts", "unique()"},
			"one.ts":         {"ambiguous", "api/src/one.ts", "web/src/one.ts"},
			"api/src/one.ts": {"api/src/one.ts", "alpha()"},
		} {
			args["file"] = file
			got := mcpCall(t.Context(), root, dir, "", "graft_file_api", args)
			if got.isError || !containsAll(got.text, want) {
				t.Errorf("%v: %s", args, got.text)
			}
		}
	}
}

func TestStructuralSavingsCountFilesOnce(t *testing.T) {
	code := "package a\nfunc Alpha() { Beta() }\nfunc Beta() {}\n" + strings.Repeat("// padding\n", 400)
	root, dir := buildFillFixture(t, map[string]string{"a.go": code})
	for tool, args := range map[string]map[string]any{
		"graft_file_api":    {"file": "a.go", "also": []any{"a.go"}, "view": "compact", "seen": []any{}},
		"graft_trace_calls": {"symbol": "Alpha", "also": []any{"Beta"}, "budget": float64(512), "seen": []any{}},
	} {
		got := mcpCall(t.Context(), root, dir, "", tool, args)
		saved := savings.DrainPending(filepath.Join(dir, ".cache"))
		if want := savings.Tokens(len(code)) - savings.Tokens(len(got.text)); got.isError || saved != want {
			t.Errorf("%s: saved %d, want %d for %s", tool, saved, want, got.text)
		}
	}
}

func TestMCPSeenParentCoversMember(t *testing.T) {
	root, dir := buildFillFixture(t, map[string]string{"one.ts": "export class Service {\n  run() { return 42; }\n}\n"})
	args := map[string]any{"symbol": "Service", "seen": []any{}}
	first := mcpCall(t.Context(), root, dir, "", "graft_read_symbol", args)
	ref := regexp.MustCompile("ref: ([0-9a-f]{24})").FindStringSubmatch(first.text)
	if ref == nil || !strings.Contains(first.text, "return 42") {
		t.Fatal(first.text)
	}
	args["seen"] = []any{ref[1]}
	args["also"] = []any{"Service.run"}
	got := mcpCall(t.Context(), root, dir, "", "graft_read_symbol", args)
	if got.isError || !containsAll(got.text, []string{"unchanged", "covered by"}) || strings.Contains(got.text, "return 42") {
		t.Error(got.text)
	}
}

func TestWorkspaceTracePartial(t *testing.T) {
	ws := graph.WorkspaceGraphs{}
	for _, name := range []string{"api", "web", "other"} {
		ws.Loaded = append(ws.Loaded, graph.WorkspaceChild{Name: name, Graph: graph.GraphV1{Nodes: []graph.NodeV1{{ID: "a.go#Alpha", Name: "Alpha", Kind: "function", Path: "a.go", Span: "L1-L2"}}}})
	}
	work := &traceWork{ctx: t.Context(), remaining: 2, paths: make(map[string]struct{})}
	got, found, err := traceWorkspaceSnapshot(ws, "Alpha", graph.DirectionIn, 1, "", work)
	if err != nil || !found || !work.exhausted || !containsAll(got, []string{"## api/", "## web/", "work limit"}) || strings.Contains(got, "## other/") {
		t.Fatalf("partial trace = %q, %v", got, err)
	}
}

func TestWorkspaceFileHit(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "api")
	writeFixtureFile(t, child, "ledger.go", "package api\n"+strings.Repeat("// account detail\n", 40))
	if status := run([]string{"build", child, "--no-lsp"}, &bytes.Buffer{}, &bytes.Buffer{}); status != 0 {
		t.Fatal("build failed")
	}
	dir := filepath.Join(root, "graft")
	if err := graph.WriteWorkspace(dir, []string{"api"}); err != nil {
		t.Fatal(err)
	}
	got := mcpCall(t.Context(), root, dir, "", "graft_find_code", map[string]any{"query": "ledger.go"})
	if got.isError || !strings.Contains(got.text, "api/ledger.go") || strings.Contains(got.text, "ledger.go::ledger.go") {
		t.Error(got.text)
	}
}

func TestTruncatedStructureSavings(t *testing.T) {
	var code strings.Builder
	code.WriteString("package a\n")
	for i := range 50 {
		fmt.Fprintf(&code, "func Operation%d() {}\n", i)
	}
	root, dir := buildFillFixture(t, map[string]string{"a.go": code.String()})
	got := mcpCall(t.Context(), root, dir, "", "graft_file_api", map[string]any{"file": "a.go", "budget": float64(128)})
	if saved := savings.DrainPending(filepath.Join(dir, ".cache")); got.isError || !strings.Contains(got.text, "incomplete") || saved != 0 {
		t.Errorf("saved %d for %s", saved, got.text)
	}
}

func TestWorkspaceExcerptWithoutSelector(t *testing.T) {
	hit := graph.AskHit{Title: "Overview", Pointer: "docs.md:L1-L30", Code: "L1: Overview\n… (excerpt; full definition at docs.md:L1-L30; rerun with --full)"}
	hit = qualifyWorkspaceHit("api", hit, 1, "api")
	if got := askExcerptText(hit.Code, true, hit.Selector); !strings.Contains(got, "full: true") {
		t.Error(got)
	}
}
