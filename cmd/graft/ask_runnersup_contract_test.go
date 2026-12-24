package main

import (
	"bytes"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/h0rn3t/Graft/internal/graph"
	"github.com/h0rn3t/Graft/internal/savings"
	"github.com/h0rn3t/Graft/internal/sourcefiles"
)

// runnerUpRepo builds a repository of count functions named parcel*, one per
// file, each long enough to be shown as an excerpt first.
func runnerUpRepo(t *testing.T, root string, count int) {
	t.Helper()
	for i := range count {
		name := "parcel" + string(rune('A'+i))
		writeFixtureFile(t, root, fmt.Sprintf("src/%s.go", strings.ToLower(name)),
			"package src\n\nfunc "+name+"() int {\n\ttotal := 0\n"+strings.Repeat("\ttotal += 1\n", 12)+"\treturn total\n}\n")
	}
	outDir := filepath.Join(root, "graft")
	built, err := graph.BuildGraph(root, sourcefiles.Options{OutDir: outDir})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := graph.Write(built.Graph, outDir); err != nil {
		t.Fatal(err)
	}
}

func runnerUpCLI(t *testing.T, root string, flags ...string) string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	args := append([]string{"ask", "parcel", root, "--no-refresh"}, flags...)
	if status := run(args, &stdout, &stderr); status != 0 {
		t.Fatalf("run(%v) = %d, stderr %q", args, status, stderr.String())
	}
	return stdout.String()
}

func runnerUpMCP(t *testing.T, root string, args map[string]any) string {
	t.Helper()
	if args["query"] == nil {
		args["query"] = "parcel"
	}
	got := mcpCall(t.Context(), root, filepath.Join(root, "graft"), "", "graft_find_code", args)
	if got.isError {
		t.Fatalf("graft_find_code(%v) error: %s", args, got.text)
	}
	return got.text
}

// splitRunnerUps cuts an answer into its ranked part and its runner-up lines.
func splitRunnerUps(text string) (string, []string) {
	ranked, list, found := strings.Cut(text, "also ranked:\n")
	if !found {
		return text, nil
	}
	list, _, _ = strings.Cut(list, "\n\n")
	return ranked, strings.Split(strings.TrimSpace(list), "\n")
}

func TestAskRunnerUpsContract(t *testing.T) {
	t.Setenv("GRAFT_NO_REFRESH", "1")
	root := t.TempDir()
	runnerUpRepo(t, root, 20)

	var order []string // all fifteen ranked pointers
	for _, hit := range runAskEditJSON(t, root, "parcel", "--limit", "15").Hits {
		name, _, _ := strings.Cut(hit.Title, " · ")
		order = append(order, "- "+name+"  "+hit.Pointer)
	}
	if len(order) != 15 {
		t.Fatalf("ranked hits = %d, want 15", len(order))
	}
	for _, tc := range []struct {
		name, text, limited string
		want                []string
	}{
		{"cli", runnerUpCLI(t, root), runnerUpCLI(t, root, "--limit", "8"), order[8:]},
		{"cli source", runnerUpCLI(t, root, "--source"), runnerUpCLI(t, root, "--source", "--limit", "8"), order[8:]},
		{"mcp", runnerUpMCP(t, root, map[string]any{}), runnerUpMCP(t, root, map[string]any{"limit": 5.0}), order[5:]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ranked, list := splitRunnerUps(tc.text)
			if fmt.Sprint(list) != fmt.Sprint(tc.want) {
				t.Errorf("runner-ups = %q, want %q", list, tc.want)
			}
			if strings.Contains(tc.limited, "also ranked") {
				t.Errorf("answer with an explicit limit carries runner-ups:\n%s", tc.limited)
			}
			if got, want := strings.TrimSpace(ranked), strings.TrimSpace(tc.limited); got != want {
				t.Errorf("ranked part = %q, want that of the default limit %q", got, want)
			}
		})
	}
}

func TestAskRunnerUpsStayOutOfOtherAnswers(t *testing.T) {
	t.Setenv("GRAFT_NO_REFRESH", "1")
	root := t.TempDir()
	runnerUpRepo(t, root, 20)
	calls := t.TempDir()
	source := "package src\n\nfunc parcel() {}\n"
	for i := range 20 {
		source += fmt.Sprintf("\nfunc use%d() { parcel() }\n", i)
	}
	writeFixtureFile(t, calls, "src/calls.go", source)
	runnerUpRepo(t, calls, 0)
	few := t.TempDir()
	runnerUpRepo(t, few, 3)

	if hits := runAskEditJSON(t, root, "parcel").Hits; len(hits) != 8 {
		t.Errorf("JSON hits = %d, want the default 8", len(hits))
	}
	structural := runnerUpMCP(t, calls, map[string]any{"query": "who calls parcel"})
	if got := strings.Count(structural, "\n- use"); got != 5 {
		t.Errorf("structural answer lists %d callers, want the default 5:\n%s", got, structural)
	}
	hook, ok := askHookGraph(t.Context(), root, filepath.Join(root, "graft"), "parcel", "", io.Discard)
	if !ok {
		t.Fatal("askHookGraph found nothing")
	}
	for name, text := range map[string]string{
		"json":        runnerUpCLI(t, root, "--json"),
		"structural":  structural,
		"cli edit":    runnerUpCLI(t, root, "--intent", "edit"),
		"mcp edit":    runnerUpMCP(t, root, map[string]any{"intent": "edit"}),
		"hook":        relevantHookRetrieval(&hook, new(sessionState), 3, ""),
		"few matches": runnerUpCLI(t, few),
	} {
		if text == "" || strings.Contains(text, "also ranked") {
			t.Errorf("%s answer = %q, want one without runner-ups", name, text)
		}
	}
}

func TestAskRunnerUpsWorkspace(t *testing.T) {
	t.Setenv("GRAFT_NO_REFRESH", "1")
	root := t.TempDir()
	runnerUpRepo(t, filepath.Join(root, "api"), 10)
	runnerUpRepo(t, filepath.Join(root, "web"), 10)
	writeFixtureFile(t, root, "graft/workspace.json", `{"version":1,"children":["api","web"]}`)

	ranked, list := splitRunnerUps(runnerUpMCP(t, root, map[string]any{}))
	if len(list) != 10 {
		t.Fatalf("workspace runner-ups = %q, want 10", list)
	}
	for _, line := range list {
		if !strings.Contains(line, "  api/src/") && !strings.Contains(line, "  web/src/") {
			t.Errorf("workspace runner-up %q lacks its child prefix", line)
		}
	}
	limited := runnerUpMCP(t, root, map[string]any{"limit": 5.0})
	for number := 1; number <= 5; number++ {
		_, after, found := strings.Cut(limited, fmt.Sprintf("\n%d. ", number))
		if number == 1 {
			after, found = strings.CutPrefix(limited, "1. ")
		}
		title, _, _ := strings.Cut(after, "\n")
		if !found || !strings.Contains(ranked, fmt.Sprintf("%d. %s\n", number, title)) {
			t.Errorf("hit %d %q of the limited answer is missing from %q", number, title, ranked)
		}
	}
}

func TestAskRunnerUpsOmitShownSymbols(t *testing.T) {
	result := graph.AskResult{Mode: "lexical", Hits: []graph.AskHit{
		{Kind: "symbol", Title: "Store · struct", Pointer: "store.go:L1-L30", Code: "L1: type Store struct {\n… (excerpt; full definition at store.go:L1-L30; rerun with --full)", Methods: "Get L40-L42 · Put other.go:L5-L9"},
		{Kind: "symbol", Title: "whole · function", Pointer: "small.go:L3-L5", Code: "L1: package small\n… (whole file small.go, 9 lines)"},
		{Kind: "symbol", Title: "outer · function", Pointer: "outer.go:L10-L20", Code: "func outer() {\n}"},
	}, RunnersUp: []graph.AskHit{
		{Title: "Get · method", Pointer: "store.go:L40-L42"},
		{Title: "Put · method", Pointer: "other.go:L5-L9"},
		{Title: "helper · function", Pointer: "small.go:L7-L8"},
		{Title: "inner · function", Pointer: "outer.go:L12-L14"},
		{Title: "store.go · file", Pointer: "store.go"},
		{Title: "field · function", Pointer: "store.go:L4-L6"},
		{Title: "fresh · function", Pointer: "fresh.go:L1-L2"},
	}}
	_, list := splitRunnerUps(formatAskText(result, true))
	if want := []string{"- field  store.go:L4-L6", "- fresh  fresh.go:L1-L2"}; fmt.Sprint(list) != fmt.Sprint(want) {
		t.Errorf("runner-ups = %q, want %q", list, want)
	}
}

func TestAskRunnerUpsRespectBudget(t *testing.T) {
	t.Setenv("GRAFT_NO_REFRESH", "1")
	root := t.TempDir()
	runnerUpRepo(t, root, 20)
	for _, tc := range []struct {
		budget float64
		list   bool
	}{{128, false}, {500, true}, {2000, true}} {
		text := runnerUpMCP(t, root, map[string]any{"budget": tc.budget})
		if got := savings.Tokens(savings.Length(text)); got > int(tc.budget) {
			t.Errorf("budget %v: answer is %d tokens", tc.budget, got)
		}
		ranked, list := splitRunnerUps(text)
		if (len(list) > 0) != tc.list {
			t.Errorf("budget %v: runner-ups = %q, want present = %t:\n%s", tc.budget, list, tc.list, text)
		}
		if len(list) > 0 && (!strings.Contains(ranked, "5. parcel") || strings.Contains(text, "not shown")) {
			t.Errorf("budget %v: a ranked hit was omitted while the list is present:\n%s", tc.budget, text)
		}
	}

	// Lower-ranked source goes first, then the list, then the top hit's source.
	result := graph.AskResult{Mode: "lexical", Hits: []graph.AskHit{
		{Kind: "symbol", Title: "a · function", Pointer: "a.go:L1-L40", Code: strings.Repeat("first()\n", 40)},
		{Kind: "symbol", Title: "b · function", Pointer: "b.go:L1-L40", Code: strings.Repeat("second()\n", 40)},
	}, RunnersUp: []graph.AskHit{{Title: "c · function", Pointer: "c.go:L1-L40"}}}
	sawTrimmed := false
	for budget := 240; budget >= 60; budget -= 10 {
		got, err := fitAskBudget(result, budget, false, true)
		if err != nil {
			t.Fatal(err)
		}
		text := formatAskText(got, true)
		if strings.Contains(text, "also ranked") {
			sawTrimmed = sawTrimmed || !strings.Contains(text, "second()")
			if !strings.Contains(text, strings.Repeat("first()\n", 40)) || len(got.Hits) != 2 {
				t.Errorf("budget %d: the top hit was cut while the list is present:\n%s", budget, text)
			}
		} else if strings.Contains(text, "second()") {
			t.Errorf("budget %d: the list went before the second hit's source:\n%s", budget, text)
		}
	}
	if !sawTrimmed {
		t.Error("no budget kept the list with the second hit's source trimmed")
	}

	// Long paths stop the list at 300 tokens.
	result = graph.AskResult{Mode: "lexical", Hits: result.Hits[:1]}
	for i := range 10 {
		result.RunnersUp = append(result.RunnersUp, graph.AskHit{Title: "name · function", Pointer: fmt.Sprintf("%s/f%d.go:L1-L2", strings.Repeat("directory/", 20), i)})
	}
	text := formatAskText(result, true)
	if _, list := splitRunnerUps(text); len(list) == 0 || len(list) >= 10 {
		t.Errorf("long runner-ups list has %d lines, want some but not all 10", len(list))
	}
	if at := strings.Index(text, "also ranked:"); at < 0 || savings.Tokens(savings.Length(text[at:])) > askRunnerUpTokens {
		t.Errorf("runner-up list exceeds %d tokens:\n%s", askRunnerUpTokens, text)
	}
}
