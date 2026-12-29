package main

import (
	"bytes"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/h0rn3t/Graft/internal/hosts"
)

// readTypeFixture has a struct and a server field that share a name, methods
// split over two files, and a type with more methods than one answer lists.
func readTypeFixture(t *testing.T) (root, dir string) {
	t.Helper()
	t.Setenv("GRAFT_NO_REFRESH", "1")
	var wide strings.Builder
	wide.WriteString("package app\n\ntype Wide struct{ n int }\n")
	for i := range 30 {
		fmt.Fprintf(&wide, "\nfunc (w *Wide) Step%02d() int { return w.n }\n", i)
	}
	return buildFillFixture(t, map[string]string{
		"go.mod":       "module example.com/app\n\ngo 1.27\n",
		"processor.go": "package app\n\ntype processor struct {\n\tlimit int\n}\n\nfunc (p *processor) start(n int) error {\n\tp.limit = n\n\treturn nil\n}\n",
		"stop.go":      "package app\n\nfunc (p *processor) stop() { p.limit = 0 }\n",
		"stop_test.go": "package app\n\nfunc (p *processor) onlyInTests() {}\n",
		"server.go": "package app\n\ntype Server struct {\n\tprocessor *processor\n\tretry int\n}\n\ntype Stats struct{ retry int }\n\n" +
			"func (s *Server) run() error { return s.processor.start(1) }\n\nfunc (s *Server) halt() { s.processor.stop() }\n\nfunc (s *Server) idle() bool { return s.processor == nil }\n",
		"wide.go": wide.String(),
		"internal/rdb/rdb.go": "package rdb\n\ntype RDB struct{ n int }\n\nfunc (r *RDB) Done() int { return r.n }\n\n" +
			"type Closer interface {\n\tClose() error\n}\n",
		"other/rdb/rdb.go": "package rdb\n\ntype RDB struct{ n int }\n\nfunc (r *RDB) Done() int { return r.n }\n",
	})
}

func TestReadSymbolPrefersDefinitionsToFields(t *testing.T) {
	root, _ := readTypeFixture(t)
	for _, tc := range []struct{ selector, wantID, wantNote, wantErr string }{
		{selector: "processor", wantID: "processor.go#processor", wantNote: "server.go#Server.processor"},
		{selector: "Server.processor", wantID: "server.go#Server.processor"},
		{selector: "server.go::processor", wantID: "server.go#Server.processor"},
		{selector: "retry", wantErr: "ambiguous"},
		{selector: "processor.go#start", wantID: "processor.go#processor.start"},
		{selector: "server.go#start", wantID: "processor.go#processor.start", wantNote: "not in server.go"},
		{selector: "internal/rdb.RDB.Done", wantID: "internal/rdb/rdb.go#RDB.Done"},
		{selector: "db.RDB.Done", wantErr: "no exact symbol"},
	} {
		t.Run(strings.ReplaceAll(tc.selector, "/", "_"), func(t *testing.T) {
			result, status, diagnostic := readContext(t, root, tc.selector)
			if tc.wantErr != "" {
				if status == 0 || !strings.Contains(diagnostic, tc.wantErr) {
					t.Errorf("read(%q) = (%d, %q, %q), want error %q", tc.selector, status, result.ID, diagnostic, tc.wantErr)
				}
				return
			}
			if status != 0 || result.ID != tc.wantID {
				t.Fatalf("read(%q) = (%d, %q, %q), want %q", tc.selector, status, result.ID, diagnostic, tc.wantID)
			}
			if (tc.wantNote == "") != (result.Note == "") || !strings.Contains(result.Note, tc.wantNote) {
				t.Errorf("read(%q) note = %q, want %q", tc.selector, result.Note, tc.wantNote)
			}
		})
	}
}

func TestReadTypeListsItsMethods(t *testing.T) {
	root, dir := readTypeFixture(t)
	read := func(t *testing.T, symbol string, args ...string) string {
		t.Helper()
		var out, diagnostic bytes.Buffer
		if status := run(append([]string{"read", symbol, root}, args...), &out, &diagnostic); status != 0 {
			t.Fatalf("read %s %v = (%d, %q)", symbol, args, status, diagnostic.String())
		}
		return out.String()
	}
	want := []string{"Methods:\n", "func (p *processor) start(n int) error · processor.go:L7-L10", "func (p *processor) stop() · stop.go:L3-L3"}
	for name, got := range map[string]string{
		"single": read(t, "processor"),
		"batch":  read(t, "processor", "--also", "Server"),
		"json":   strings.ReplaceAll(read(t, "processor", "--json"), `"methods":[`, "Methods:\n"),
		"mcp":    mcpCall(t.Context(), root, dir, "", "graft_read_symbol", map[string]any{"symbol": "processor"}).text,
	} {
		if !containsAll(got, want) || strings.Contains(got, "onlyInTests") {
			t.Errorf("%s read of processor = %q, want %q and no test method", name, got, want)
		}
	}
	for _, selector := range []string{"processor.start", "Closer", "Stats"} {
		if got := read(t, selector); strings.Contains(got, "Methods:") {
			t.Errorf("read(%s) = %q, want no method list", selector, got)
		}
	}
	if got := read(t, "processor", "--callees", "none"); strings.Contains(got, "Methods:") {
		t.Errorf("read(processor --callees none) = %q, want the definition alone", got)
	}
	wide := read(t, "Wide")
	if !containsAll(wide, []string{"Step00() int", "Step23() int", "+6 more: Step24, Step25, Step26, Step27, Step28, Step29"}) || strings.Contains(wide, "Step24() int") {
		t.Errorf("read(Wide) = %q, want 24 signatures and the names of the other 6", wide)
	}
	if tight := read(t, "Wide", "--budget", "128"); strings.Contains(tight, "Methods:") {
		t.Errorf("read(Wide --budget 128) = %q, want the method list left out", tight)
	}
}

func TestOpencodeGuideStartsWithTheQuestion(t *testing.T) {
	guide := regexp.MustCompile("(?s)const GUIDE = `(.*?)`;").FindStringSubmatch(hosts.OpencodePlugin())[1]
	lines := strings.Split(guide, "\n")
	first := slices.IndexFunc(lines, func(line string) bool { return strings.HasPrefix(line, "- ") })
	if first < 0 || !strings.HasPrefix(lines[first], "- graft_find_code") || !strings.Contains(lines[first], "start here") {
		t.Errorf("guide opens with %q, want graft_find_code as the place to start", lines[max(first, 0)])
	}
	// Without the literal value, models passed intent "editing" and got an error.
	if strings.Contains(guide, `"lookup"`) || !strings.Contains(guide, "omit intent") || !strings.Contains(guide, `"edit"`) {
		t.Errorf("guide = %q, want intent omitted for questions and its one other value quoted", guide)
	}
}
