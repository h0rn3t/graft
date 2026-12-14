package main

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/h0rn3t/Graft/internal/hosts"
	"github.com/h0rn3t/Graft/internal/savings"
)

// TestOpencodeGuideMatchesCatalog checks the OpenCode routing guide against
// the tool catalog tools/list serves: every tool, its required keys, the
// optional keys and enum values the guide names, the example call and the
// batch limit, under a 300 estimated-token ceiling.
func TestOpencodeGuideMatchesCatalog(t *testing.T) {
	m := regexp.MustCompile("(?s)const GUIDE = `(.*?)`;").FindStringSubmatch(hosts.OpencodePlugin())
	if m == nil {
		t.Fatal("OpencodePlugin() has no GUIDE template literal")
	}
	guide := m[1]
	if got := savings.Tokens(savings.Length(guide)); got > 300 {
		t.Errorf("guide estimate = %d tokens, want <= 300", got)
	}

	shape := regexp.MustCompile(`(graft_\w+) \{([^}]*)\}`)
	quoted := regexp.MustCompile(`"(\w+)"`)
	shapes := map[string]bool{}
	for line := range strings.SplitSeq(guide, "\n") {
		for _, at := range shape.FindAllStringSubmatchIndex(line, -1) {
			name, keys := line[at[2]:at[3]], line[at[4]:at[5]]
			shapes[name] = true
			i := slices.IndexFunc(mcpTools, func(d mcpToolDefinition) bool { return d.Name == name })
			if i < 0 {
				t.Errorf("guide names %s, which tools/list lacks", name)
				continue
			}
			props, _ := mcpTools[i].InputSchema["properties"].(map[string]any)
			required, _ := mcpTools[i].InputSchema["required"].([]string)
			var gotRequired, optional []string
			for key := range strings.SplitSeq(keys, ",") {
				key = strings.TrimSpace(key)
				if key == "" {
					continue
				}
				if bare, ok := strings.CutSuffix(key, "?"); ok {
					optional = append(optional, bare)
				} else {
					gotRequired = append(gotRequired, key)
				}
			}
			if !slices.Equal(gotRequired, required) {
				t.Errorf("guide %s required keys = %q, want %q", name, gotRequired, required)
			}
			var enums []string
			for _, key := range optional {
				prop, ok := props[key].(map[string]any)
				if !ok {
					t.Errorf("guide %s names option %q, which its schema lacks", name, key)
					continue
				}
				values, _ := prop["enum"].([]string)
				enums = append(enums, values...)
			}
			// Quoted values after this shape belong to it, up to the next shape.
			rest := line[at[1]:]
			if next := shape.FindStringIndex(rest); next != nil {
				rest = rest[:next[0]]
			}
			for _, v := range quoted.FindAllStringSubmatch(rest, -1) {
				if !slices.Contains(enums, v[1]) {
					t.Errorf("guide %s suggests %q, outside the enums of its options %q", name, v[1], optional)
				}
			}
		}
	}
	for _, d := range mcpTools {
		if !shapes[d.Name] {
			t.Errorf("guide lacks a shape for %s", d.Name)
		}
	}

	example := regexp.MustCompile(`tools\.graft\.(graft_\w+)\(\{([^}]*)\}\)`).FindStringSubmatch(guide)
	if example == nil {
		t.Fatal("guide lacks a tools.graft Code Mode example")
	}
	args := map[string]any{}
	for kv := range strings.SplitSeq(example[2], ",") {
		key, value, _ := strings.Cut(kv, ":")
		args[key] = strings.Trim(value, `"`)
	}
	i := slices.IndexFunc(mcpTools, func(d mcpToolDefinition) bool { return d.Name == example[1] })
	if i < 0 {
		t.Fatalf("example calls %s, which tools/list lacks", example[1])
	}
	for _, key := range mcpTools[i].InputSchema["required"].([]string) {
		if _, ok := args[key]; !ok {
			t.Errorf("example %s lacks required key %q", example[1], key)
		}
	}
	props := mcpTools[i].InputSchema["properties"].(map[string]any)
	for key, value := range args {
		prop, ok := props[key].(map[string]any)
		if !ok {
			t.Errorf("example %s passes %q, which its schema lacks", example[1], key)
			continue
		}
		if values, ok := prop["enum"].([]string); ok && !slices.Contains(values, value.(string)) {
			t.Errorf("example %s %s = %q, want one of %q", example[1], key, value, values)
		}
	}

	batch := fmt.Sprintf("up to %d also, without include_callees", mcpAlsoSchema["maxItems"])
	for _, want := range []string{batch, "path::name", "scope/", "without search()", "search once", "drop that route"} {
		if !strings.Contains(guide, want) {
			t.Errorf("guide lacks %q", want)
		}
	}
}
