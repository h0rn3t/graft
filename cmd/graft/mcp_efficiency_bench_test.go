package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/h0rn3t/Graft/internal/graph"
	"github.com/h0rn3t/Graft/internal/savings"
	"github.com/h0rn3t/Graft/internal/sourcefiles"
)

func BenchmarkMCPRetrieval(b *testing.B) {
	for _, mode := range []string{"cold", "warm", "post-edit", "workspace"} {
		b.Run(mode, func(b *testing.B) {
			root := b.TempDir()
			dir := filepath.Join(root, "graft")
			children := []string{""}
			if mode == "workspace" {
				children = []string{"api", "web"}
				if err := graph.WriteWorkspace(dir, children); err != nil {
					b.Fatal(err)
				}
			}
			var file string
			source := func(i int) string {
				return fmt.Sprintf("package a\nfunc Alpha() int {return %d}\n", i) + strings.Repeat("// padding\n", 100)
			}
			for _, child := range children {
				path := filepath.Join(root, child)
				file = filepath.Join(path, "a.go")
				if err := os.MkdirAll(path, 0755); err != nil {
					b.Fatal(err)
				}
				if err := os.WriteFile(file, []byte(source(0)), 0600); err != nil {
					b.Fatal(err)
				}
				out := filepath.Join(path, "graft")
				built, err := graph.BuildGraph(path, sourcefiles.Options{OutDir: out})
				if err != nil {
					b.Fatal(err)
				}
				if _, err := graph.Write(built.Graph, out); err != nil {
					b.Fatal(err)
				}
				if err := graph.WriteFingerprint(out, graph.ExtractorID, built.Fingerprints, nil); err != nil {
					b.Fatal(err)
				}
			}
			cache := new(queryCache)
			run := func() {
				r := mcpCallWithCache(b.Context(), root, dir, "", "graft_find_code", map[string]any{"query": "Alpha", "limit": float64(1)}, cache)
				if r.isError || !strings.Contains(r.text, "Alpha") {
					b.Fatal(r.text)
				}
				cache.memo.Wait()
			}
			runtime.GC()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			run()
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				i++
				switch mode {
				case "cold":
					cache = new(queryCache)
				case "post-edit":
					if err := os.WriteFile(file, []byte(source(i)), 0600); err != nil {
						b.Fatal(err)
					}
				}
				run()
			}
			runtime.GC()
			runtime.ReadMemStats(&after)
			runtime.KeepAlive(cache)
			b.ReportMetric(float64(int64(after.HeapAlloc)-int64(before.HeapAlloc)), "heap-delta-B")
		})
	}
}

func BenchmarkMCPSourceReuse(b *testing.B) {
	file := filepath.Join(b.TempDir(), "a.go")
	if err := os.WriteFile(file, []byte(strings.Repeat("func Alpha() int {return 42}\n", 500)), 0600); err != nil {
		b.Fatal(err)
	}
	for _, reuse := range []bool{false, true} {
		b.Run(fmt.Sprintf("reuse=%v", reuse), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				sources := make(askSources)
				for i := 1; i <= 8; i++ {
					if !reuse {
						sources = make(askSources)
					}
					if _, _, ok := sources.span(file, i, i, "a.go", true, "", false); !ok {
						b.Fatal("missing span")
					}
				}
			}
		})
	}
}

// Compare the cost of constructing the lookup for each request against
// retaining a node and adjacency index for a whole snapshot.
func BenchmarkMCPIndex(b *testing.B) {
	dir := b.TempDir()
	writeQueryCacheFixture(b, dir, 2000)
	g, err := graph.Read(graph.WiringPath(dir))
	if err != nil {
		b.Fatal(err)
	}
	build := func() map[string][]*graph.NodeV1 {
		nodes := make(map[string]*graph.NodeV1, len(g.Nodes))
		for i := range g.Nodes {
			nodes[g.Nodes[i].ID] = &g.Nodes[i]
		}
		bySource := make(map[string][]*graph.NodeV1)
		for _, edge := range g.Edges {
			bySource[edge.Source] = append(bySource[edge.Source], nodes[edge.Target])
		}
		return bySource
	}
	for _, reuse := range []bool{false, true} {
		b.Run(fmt.Sprintf("retain=%v", reuse), func(b *testing.B) {
			runtime.GC()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			index := build()
			runtime.GC()
			runtime.ReadMemStats(&after)
			b.ReportAllocs()
			for b.Loop() {
				if !reuse {
					index = build()
				}
				if len(index["symbol:50"]) != 1 {
					b.Fatal("missing target")
				}
			}
			if reuse {
				b.ReportMetric(float64(int64(after.HeapAlloc)-int64(before.HeapAlloc)), "heap-delta-B")
			}
			runtime.KeepAlive(index)
		})
	}
}

func BenchmarkMCPRender(b *testing.B) {
	item := readResult{Name: "helper", Code: strings.Repeat("return value\n", 45)}
	for _, incremental := range []bool{false, true} {
		b.Run(fmt.Sprintf("incremental=%v", incremental), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				r := item
				size := savings.Length(renderReadResult(r, false))
				for i := range readCalleeLimit {
					r.Callees = append(r.Callees, item)
					if incremental {
						if i == 0 {
							size += len(calleeHeading)
						}
						size += savings.Length(renderCallee(item))
					} else {
						size = savings.Length(renderReadResult(r, false))
					}
				}
				if size != savings.Length(renderReadResult(r, false)) {
					b.Fatal("different rendered size")
				}
			}
		})
	}
}
