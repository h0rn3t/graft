package graph

import (
	"fmt"
	"strings"
	"testing"
)

// TestAskWeightsQuestionCoverage pins that the share of the question a symbol
// matches decides between symbols, whether or not the graph has scopes.
func TestAskWeightsQuestionCoverage(t *testing.T) {
	symbol := func(path, name, body string) NodeV1 {
		return NodeV1{ID: path + "#" + name, Name: name, Kind: "function", Path: path, Span: "L1-L3", BodyText: &body}
	}
	long := strings.Repeat("value count item buffer ", 60)
	tests := []struct {
		name, query, want string
		nodes             []NodeV1
	}{
		{
			name:  "several matched words beat one repeated in a short name and path",
			query: "refresh detect changed inputs",
			want:  "refreshGraph",
			nodes: []NodeV1{
				symbol("app/detect/detect.go", "detect", "return host"),
				symbol("app/graph.go", "refreshGraph", long+"detect changed"),
			},
		},
		{
			name:  "long function matching the whole question beats a short one",
			query: "merge overlapping intervals",
			want:  "mergeAll",
			nodes: []NodeV1{
				symbol("app/one.go", "mergeOne", "merge merge merge"),
				symbol("app/all.go", "mergeAll", long+"overlapping intervals"),
			},
		},
		{
			name:  "one-word question keeps the named symbol first",
			query: "merge",
			want:  "mergeAll",
			nodes: []NodeV1{
				symbol("app/other.go", "combine", "merge merge merge merge"),
				symbol("app/all.go", "mergeAll", long),
			},
		},
		{
			name:  "test copy with the same words stays behind production code",
			query: "merge overlapping intervals",
			want:  "mergeIntervals",
			nodes: []NodeV1{
				symbol("app/all_test.go", "mergeIntervalsCopy", "overlapping overlapping"),
				symbol("app/all.go", "mergeIntervals", long+"overlapping"),
			},
		},
	}
	for _, scoped := range []bool{false, true} {
		for _, test := range tests {
			t.Run(fmt.Sprintf("%s scoped=%v", test.name, scoped), func(t *testing.T) {
				wiring := GraphV1{Nodes: test.nodes}
				for i := range 20 {
					wiring.Nodes = append(wiring.Nodes, symbol(fmt.Sprintf("lib/util%d.go", i), fmt.Sprintf("util%d", i), "return nothing"))
				}
				if scoped {
					wiring.Meta.Scopes = &[]ScopeV1{{Prefix: "app", Label: "app"}, {Prefix: "lib", Label: "lib"}}
				}
				result, err := Ask(wiring, test.query, AskOptions{})
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				for _, hit := range result.Hits {
					got = append(got, hit.Title)
				}
				if len(got) == 0 || got[0] != test.want+" · function" {
					t.Errorf("Ask(%q) = %q, want %s first", test.query, got, test.want)
				}
			})
		}
	}
}
