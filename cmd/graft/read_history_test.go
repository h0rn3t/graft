package main

import (
	"bytes"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestReadHistory(t *testing.T) {
	root, dir := buildFillFixture(t, map[string]string{"a.go": "package a\nfunc Alpha() int {return 42}\nfunc Beta() int {return Alpha()}\nfunc Gamma() int {return 99}\n"})
	cache := new(queryCache)
	defer cache.memo.Wait()
	handle := regexp.MustCompile("(?m)^history: ([A-Z2-7]+)$")
	read := func(args map[string]any) string {
		t.Helper()
		res := mcpCallWithCache(t.Context(), root, dir, "", "graft_read_symbol", args, cache)
		if res.isError {
			t.Fatal(res.text)
		}
		return res.text
	}
	next := func(text string) string {
		t.Helper()
		match := handle.FindStringSubmatch(text)
		if match == nil || strings.Contains(text, "ref: ") {
			t.Fatal(text)
		}
		return match[1]
	}
	start := read(map[string]any{"symbol": "Beta", "history": "new", "include_callees": "source"})
	if !strings.Contains(start, "return 42") {
		t.Fatal(start)
	}
	first := next(start)
	args := map[string]any{"symbol": "Alpha", "history": first, "also": []any{"Gamma"}}
	batch := read(args)
	if !strings.Contains(batch, "unchanged") || strings.Contains(batch, "return 42") || !strings.Contains(batch, "return 99") {
		t.Fatal(batch)
	}
	if got := read(map[string]any{"symbol": "Gamma", "history": next(batch)}); !strings.Contains(got, "unchanged") {
		t.Fatal(got)
	}
	if got := read(args); !strings.Contains(got, "return 99") {
		t.Fatal(got)
	}
	for _, a := range []map[string]any{{"symbol": "Alpha"}, {"symbol": "Alpha", "history": "expired"}, {"symbol": "Alpha", "history": "new"}} {
		if got := read(a); !strings.Contains(got, "return 42") {
			t.Fatal(got)
		}
	}
	writeFixtureFile(t, root, "a.go", "package a\nfunc Alpha() int {return 43}\nfunc Beta() int {return Alpha()}\nfunc Gamma() int {return 99}\n")
	if got := read(args); !strings.Contains(got, "return 43") {
		t.Fatal(got)
	}
	args["seen"] = []any{}
	if !mcpCallWithCache(t.Context(), root, dir, "", "graft_read_symbol", args, cache).isError {
		t.Fatal("accepted mixed reuse modes")
	}
}

func TestReadHistoryPartial(t *testing.T) {
	root, dir := buildFillFixture(t, map[string]string{"a.go": "package a\nfunc Large() int {\n x:=0\n" + strings.Repeat(" x++\n", 250) + " return x\n}\n"})
	cache := new(queryCache)
	defer cache.memo.Wait()
	args := map[string]any{"symbol": "Large", "history": "new", "budget": float64(128)}
	call := func() string {
		return mcpCallWithCache(t.Context(), root, dir, "", "graft_read_symbol", args, cache).text
	}
	partial := call()
	fields := strings.Fields(partial)
	if len(fields) < 2 || fields[0] != "history:" || strings.Contains(partial, "return x") {
		t.Fatal(partial)
	}
	args["history"] = fields[1]
	delete(args, "budget")
	if got := call(); !strings.Contains(got, "return x") {
		t.Fatal(got)
	}
}

func TestCLIRetrievalDetail(t *testing.T) {
	root, _ := buildFillFixture(t, map[string]string{"a.go": "package a\n// Alpha calculates an answer.\nfunc Alpha() int {return Beta()}\nfunc Beta() int {return 42}\n"})
	for _, tc := range []struct {
		args         []string
		status       int
		want, absent string
	}{
		{[]string{"read", "Alpha", root, "--callees", "none"}, 0, "return Beta()", "Direct callees"},
		{[]string{"read", "Alpha", root, "--callees", "signatures"}, 0, "Direct callees", "return 42"},
		{[]string{"read", "Alpha", root, "--callees", "auto"}, 0, "return 42", ""},
		{[]string{"read", "Alpha", root, "--callees", "invalid"}, 1, "--callees", ""},
		{[]string{"read", "Alpha", root, "--callees", "none", "--also", "Beta"}, 1, "--callees", ""},
		{[]string{"skeleton", "a.go", root}, 0, "calculates", ""},
		{[]string{"skeleton", "a.go", root, "--compact"}, 0, "Alpha", "calculates"},
	} {
		var out bytes.Buffer
		status := run(tc.args, &out, &out)
		if status != tc.status || !strings.Contains(out.String(), tc.want) || tc.absent != "" && strings.Contains(out.String(), tc.absent) {
			t.Errorf("%v: %d %s", tc.args, status, out.String())
		}
	}
}

func TestReadHistoryBranches(t *testing.T) {
	var store readHistories
	seed := store.fork("new")
	seed.record(readResult{Code: "body", historyRef: "seed"})
	store.save(seed)
	var workers sync.WaitGroup
	for i := range 8 {
		workers.Go(func() {
			ref := strconv.Itoa(i)
			child := store.fork(seed.handle)
			child.record(readResult{Code: "body", historyRef: ref})
			store.save(child)
			if got := store.fork(child.handle).refs; !slices.Equal(got, []string{"seed", ref}) {
				t.Errorf("branch %d inherited %v", i, got)
			}
		})
	}
	workers.Wait()
	for range 64 {
		store.save(store.fork("new"))
	}
	if got := store.fork(seed.handle).refs; len(got) != 0 {
		t.Fatalf("expired history retained %v", got)
	}
}
