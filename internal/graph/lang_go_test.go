package graph

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/h0rn3t/Graft/internal/sourcefiles"
)

func TestGoGenericReceiverOwnsMethod(t *testing.T) {
	const source = "package stack\n\n" +
		"type Stack[T any] struct{ items []T }\n\n" +
		"func (s *Stack[T]) Push(v T) { s.items = append(s.items, v) }\n\n" +
		"func (s Stack[T]) Get() T { return s.items[0] }\n\n" +
		"type Pair[K comparable, V any] struct{}\n\n" +
		"func (p *Pair[K, V]) Get() K { var zero K; return zero }\n\n" +
		"func (s *Stack[T]) Twice(v T) { s.Push(v); s.Push(v) }\n\n" +
		"func build() { s := &Stack[int]{}; s.Push(1) }\n"
	got, err := extractFile("stack.go", source)
	if err != nil {
		t.Fatalf("extractFile(%q, source) error = %v, want nil", "stack.go", err)
	}
	for _, want := range []struct{ id, owner string }{
		{"stack.go#Stack.Push", "Stack"},
		{"stack.go#Stack.Get", "Stack"},
		{"stack.go#Pair.Get", "Pair"},
	} {
		index := slices.IndexFunc(got.nodes, func(node NodeV1) bool { return node.ID == want.id })
		if index < 0 {
			t.Errorf("extractFile(%q) nodes = %#v, want %q", "stack.go", got.nodes, want.id)
			continue
		}
		if owner := got.nodes[index].Owner; owner == nil || *owner != want.owner {
			t.Errorf("extractFile(%q) %s owner = %v, want %q", "stack.go", want.id, owner, want.owner)
		}
	}
	edges, _, _ := resolveEdges(got.nodes, got.rawEdges, nil)
	for _, want := range []EdgeV1{
		{Source: "stack.go#Stack.Twice", Target: "stack.go#Stack.Push", Relation: "calls", Confidence: "extracted", Line: 13},
		{Source: "stack.go#build", Target: "stack.go#Stack.Push", Relation: "calls", Confidence: "extracted", Line: 15},
	} {
		if !containsEdge(edges, want) {
			t.Errorf("resolveEdges(extractFile(%q)) = %#v, want %#v", "stack.go", edges, want)
		}
	}
}

func TestGoValueNodes(t *testing.T) {
	const source = "package app\n\n" +
		"const Limit = 3\n\n" +
		"const (\n\tKindA Kind = iota\n\tKindB\n)\n\n" +
		"var hits, misses int\n\n" +
		"var _ = setup()\n\n" +
		"type Box struct {\n\tName, note string `json:\"name\"`\n\tBase\n\tsub struct{ inner int }\n}\n\n" +
		"func (b *Box) Fill() {\n\tconst local = 1\n\tvar count int\n\t_, _ = local, count\n}\n"
	got, err := extractFile("app.go", source)
	if err != nil {
		t.Fatalf("extractFile(%q, source) error = %v, want nil", "app.go", err)
	}
	type value struct {
		id, kind, owner, span, signature string
		exported                         bool
	}
	var values []value
	for _, node := range got.nodes {
		if !askValueKind(node.Kind) {
			continue
		}
		owner, signature := "", ""
		if node.Owner != nil {
			owner = *node.Owner
		}
		if node.Signature != nil {
			signature = *node.Signature
		}
		values = append(values, value{node.ID, string(node.Kind), owner, node.Span, signature, node.Exported})
	}
	want := []value{
		{"app.go#Limit", "constant", "", "L3-L3", "const Limit = 3", true},
		{"app.go#KindA", "constant", "", "L6-L6", "const KindA Kind = iota", true},
		{"app.go#KindB", "constant", "", "L7-L7", "const KindB", true},
		{"app.go#hits", "variable", "", "L10-L10", "var hits, misses int", false},
		{"app.go#misses", "variable", "", "L10-L10", "var hits, misses int", false},
		{"app.go#Box.Name", "field", "Box", "L15-L15", "Name, note string `json:\"name\"`", true},
		{"app.go#Box.note", "field", "Box", "L15-L15", "Name, note string `json:\"name\"`", false},
		{"app.go#Box.sub", "field", "Box", "L17-L17", "sub struct{ inner int }", false},
	}
	if !slices.Equal(values, want) {
		t.Errorf("extractFile(%q) value nodes = %+v, want %+v (no blank, embedded, nested or local ones)", "app.go", values, want)
	}
	contains := func(source, target string) bool {
		return slices.ContainsFunc(got.rawEdges, func(edge rawEdge) bool {
			return edge.relation == "contains" && edge.source == source && edge.targetID == target
		})
	}
	if !contains("app.go#Box", "app.go#Box.Name") || !contains("app.go", "app.go#Limit") {
		t.Errorf("extractFile(%q) raw edges = %+v, want Box to contain Box.Name and the file Limit", "app.go", got.rawEdges)
	}
}

func TestGoNewExpression(t *testing.T) {
	const prefix = "package app\n\nimport \"example.com/kit\"\n\n" +
		"type T struct{ n, sub int }\n\nfunc (t T) M(n int) int { return n }\n\n" +
		"func f(n ...int) int { return 0 }\n\nfunc g[V any](v V) V { return v }\n\n" +
		"func use(t T, x int, list []int, any interface{}) {\n"
	const suffix = "\n}\n\n// after follows the expression.\nfunc after(x int) int {\n\treturn f(x)\n}\n"
	const useLine = 14
	for _, tt := range []struct {
		name, argument string
		calls          []string // IDs use calls on the line of new
		references     []string // IDs use references there
	}{
		{name: "call", argument: "f(x)", calls: []string{"f"}},
		{name: "method", argument: "t.M(1)", calls: []string{"T.M"}},
		{name: "generic", argument: "g[int](x)", calls: []string{"g"}},
		{name: "inferred generic", argument: "g(x)", calls: []string{"g"}},
		{name: "binary", argument: "f(x) + 1", calls: []string{"f"}},
		{name: "nested", argument: "f(g(x))", calls: []string{"f", "g"}},
		{name: "no arguments", argument: "f()", calls: []string{"f"}},
		{name: "several arguments", argument: "f(x, 2, x)", calls: []string{"f"}},
		{name: "nested new", argument: "f(*new(g(x)))", calls: []string{"f", "g"}},
		{name: "parenthesized", argument: "(f(x))", calls: []string{"f"}},
		{name: "unary", argument: "-f(x)", calls: []string{"f"}},
		{name: "selected field", argument: "g(t).n", calls: []string{"g"}},
		{name: "index", argument: "list[f(x)]", calls: []string{"f"}},
		{name: "slice", argument: "list[f(x):]", calls: []string{"f"}},
		{name: "literal", argument: "1"},
		{name: "field of an element", argument: "list[x].n"},
		{name: "field of a field", argument: "t.sub.n", references: []string{"T.sub"}},
		{name: "element of an element", argument: "list[x][x]"},
		{name: "ambiguous name", argument: "x"},
		{name: "composite literal", argument: "T{n: f(x)}", calls: []string{"f"}, references: []string{"T"}},
		{name: "function literal", argument: "func() int { return f(x) }", calls: []string{"f"}},
		{name: "type assertion", argument: "any.(T)", references: []string{"T"}},
		{name: "type", argument: "T", references: []string{"T"}},
		{name: "pointer type", argument: "*T", references: []string{"T"}},
		{name: "slice type", argument: "[]T", references: []string{"T"}},
		{name: "array type", argument: "[2 + 1]T", references: []string{"T"}},
		{name: "map type", argument: "map[string]T", references: []string{"T"}},
		{name: "function type", argument: "func(int) T", references: []string{"T"}},
		{name: "imported type", argument: "kit.T"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			source := prefix + "\t_ = new(" + tt.argument + ")" + suffix
			got, err := extractFile("app.go", source)
			if err != nil {
				t.Fatalf("extractFile(new(%s)) error = %v, want nil", tt.argument, err)
			}
			edges, _, _ := resolveEdges(got.nodes, got.rawEdges, nil)
			targets := map[Relation][]string{}
			for _, edge := range edges {
				if edge.Source == "app.go#use" && (edge.Line == useLine || slices.Contains(edge.MoreLines, useLine)) {
					targets[edge.Relation] = append(targets[edge.Relation], strings.TrimPrefix(edge.Target, "app.go#"))
				}
			}
			for relation, want := range map[Relation][]string{"calls": tt.calls, "references": tt.references} {
				slices.Sort(targets[relation])
				if !slices.Equal(targets[relation], want) {
					t.Errorf("new(%s) %s = %v, want %v", tt.argument, relation, targets[relation], want)
				}
			}

			body := "func use(t T, x int, list []int, any interface{}) {\n\t_ = new(" + tt.argument + ")\n}"
			for _, want := range []NodeV1{
				{ID: "app.go#use", Span: "L13-L15", Signature: new("func use(t T, x int, list []int, any interface{})"), BodyHash: sourcefiles.Hash(body), BodyText: new(searchBody(body, maxBodyChars))},
				{ID: "app.go#after", Span: "L18-L20", Signature: new("func after(x int) int"), BodyHash: sourcefiles.Hash("func after(x int) int {\n\treturn f(x)\n}"), BodyText: new(searchBody("func after(x int) int {\n\treturn f(x)\n}", maxBodyChars))},
			} {
				index := slices.IndexFunc(got.nodes, func(node NodeV1) bool { return node.ID == want.ID })
				if index < 0 {
					t.Errorf("extractFile(new(%s)) has no node %s", tt.argument, want.ID)
					continue
				}
				node := got.nodes[index]
				if node.Span != want.Span || node.Signature == nil || *node.Signature != *want.Signature || node.BodyHash != want.BodyHash || node.BodyText == nil || *node.BodyText != *want.BodyText {
					t.Errorf("extractFile(new(%s)) %s = %s %v, want %s %q with the hash and text of the source", tt.argument, want.ID, node.Span, node.Signature, want.Span, *want.Signature)
				}
			}
		})
	}
}

func TestGoGenericCall(t *testing.T) {
	files := map[string]string{
		"kit/kit.go": "package kit\n\nfunc G[V any](v V) V { return v }\n\nfunc Pair[V any](a, b V) {}\n\ntype Box[V any] []V\n",
		"app.go": "package app\n\nimport \"example.com/m/kit\"\n\n" +
			"type List[V any] []V\n\n" +
			"type Set struct{ runs []func(int) }\n\n" +
			"var hooks []func(int)\n\n" +
			"func g[V any](v V) V { return v }\n\n" +
			"func local(int) {}\n\n" +
			"func use(s *Set, x, i int, list []int, local []func(int)) {\n" + // 15
			"\t_ = g[int](x)\n" +
			"\t_ = kit.G[int](x)\n" +
			"\t_ = List[int](list)\n" +
			"\t_ = kit.Box[int](list)\n" +
			"\thooks[i](x)\n" + // 20
			"\ts.runs[i](x)\n" +
			"\tlocal[i](x)\n" +
			"\t_ = []int(list)\n" +
			"\tpair[*Set, int](s, x)\n" +
			"\tpair[int](x, x)\n" + // 25
			"\tkit.G[*Set](s)\n" +
			"\tkit.Pair[*Set](s, s)\n" +
			"\ts.runs[0](x)\n" +
			"\tlocal[0](x)\n" +
			"\thooks[0](x)\n}\n\n" + // 30
			"func pair[A, B any](a A, b B) {}\n",
	}
	var nodes []NodeV1
	var raw []rawEdge
	for _, rel := range slices.Sorted(maps.Keys(files)) {
		got, err := extractFile(rel, files[rel])
		if err != nil {
			t.Fatalf("extractFile(%q) error = %v, want nil", rel, err)
		}
		nodes = append(nodes, got.nodes...)
		raw = append(raw, got.rawEdges...)
	}
	edges, _, _ := resolveEdges(nodes, raw, []goModule{{module: "example.com/m", dir: "."}})
	type use struct {
		line     int
		relation Relation
		target   string
	}
	var got []use
	for _, edge := range edges {
		if edge.Source != "app.go#use" || edge.Target == "app.go#Set" {
			continue
		}
		for _, line := range append([]int{edge.Line}, edge.MoreLines...) {
			got = append(got, use{line, edge.Relation, edge.Target})
		}
	}
	slices.SortFunc(got, func(a, b use) int { return a.line - b.line })
	want := []use{
		{16, "calls", "app.go#g"},
		{17, "calls", "kit/kit.go#G"},
		{18, "references", "app.go#List"},
		{19, "references", "kit/kit.go#Box"},
		{20, "references", "app.go#hooks"},
		{21, "references", "app.go#Set.runs"},
		{24, "calls", "app.go#pair"},
		{25, "calls", "app.go#pair"},
		{26, "calls", "kit/kit.go#G"},
		{27, "calls", "kit/kit.go#Pair"},
		{28, "references", "app.go#Set.runs"},
		{30, "references", "app.go#hooks"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("uses of f[T](x) = %v, want %v (a local slice of functions is no package function)", got, want)
	}
}
