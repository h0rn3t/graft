package main

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/h0rn3t/Graft/internal/graph"
	"github.com/h0rn3t/Graft/internal/savings"
)

const traceLimitNote = "trace work limit reached; narrow scope or split the batch"

// A selector can match many definitions. Limit total walks across all
// selectors and workspace children, including ambiguous matches.
type traceWork struct {
	ctx       context.Context
	remaining int // Negative for an unbatched trace.
	paths     map[string]struct{}
	exhausted bool
}

func (work *traceWork) take() bool {
	if work == nil {
		return true
	}
	if work.remaining == 0 || work.ctx.Err() != nil {
		work.exhausted = true
		return false
	}
	if work.remaining > 0 {
		work.remaining--
	}
	return true
}

// Keep one immutable graph per child for the whole request. Reserve every
// selector's outcome before spending the remaining budget on detail.
func mcpStructure(ctx context.Context, dir, name string, args map[string]any, opts callersOptions, selectors []string, cache *queryCache) mcpResult {
	budget, _ := validateAskOptions(opts) // mcpAskOptions already validated the budget.
	limit := 4 * budget
	if len(selectors) == 1 && opts.budget == "" {
		limit = mcpResultCeiling
	}
	if opts.queryNote != "" {
		limit -= savings.Length(opts.queryNote) + 1
	}
	_, multi := graph.ReadWorkspaceChildren(dir)
	var ws graph.WorkspaceGraphs
	if multi {
		ws = graph.LoadWorkspaceGraphs(opts.root, dir, cache.loadGraph)
	} else {
		g, err := cache.loadGraph(dir)
		if err != nil {
			return mcpResult{isError: true, text: "cannot load graph; run graft build"}
		}
		ws.Loaded = []graph.WorkspaceChild{{Graph: *g}}
	}
	singleTrace := name == "graft_trace_calls" && len(selectors) == 1
	coverage := mcpWorkspaceCoverage(ws)
	if coverage != "" {
		if singleTrace {
			coverage = "\n\n" + coverage
		} else {
			coverage += "\n"
		}
	}
	left := limit - savings.Length(coverage)
	parts := make([]string, len(selectors))
	for i, key := range selectors {
		parts[i] = key + " — omitted\n"
		left -= savings.Length(parts[i])
	}
	if left < 0 {
		return mcpResult{isError: true, text: "metadata exceeds budget; shorten selectors or increase budget"}
	}
	// Only projection options affect identity. Budget and seen do not.
	projection, _ := json.Marshal([]any{name, args["view"], args["direction"], args["depth"], args["in"], args["to"]})
	work := &traceWork{ctx: ctx, remaining: -1}
	if len(selectors) > 1 && name == "graft_trace_calls" {
		work.remaining = 64
	}
	covered := make(map[string]struct{})
	for i, key := range selectors {
		if work.exhausted {
			break
		}
		if ctx.Err() != nil {
			return mcpResult{isError: true, text: context.Cause(ctx).Error()}
		}
		room := left + savings.Length(parts[i])
		if room < 64 {
			continue
		}
		work.paths = make(map[string]struct{})
		var r mcpResult
		switch {
		case name == "graft_file_api":
			result := structureFile(ws, key, args["view"] == "compact")
			if len(selectors) == 1 && opts.budget == "" && !opts.references {
				text := coverage + fitSkeletonText(result, room)
				if result.Saved != nil {
					recordQuerySavings(dir, len(text), result.Saved.BaselineChars)
				}
				return mcpResult{text: text}
			}
			if result.Saved != nil {
				work.paths[result.File] = struct{}{}
			}
			var out strings.Builder
			writeSkeletonHuman(&out, result)
			r = mcpResult{text: out.String(), missing: result.Note != ""}
		case mcpString(args["to"]) != "":
			if multi {
				return mcpResult{isError: true, text: "graft_trace_calls with to: walks one repository's graph — start the server inside the repository that holds both symbols"}
			}
			r = tracePathSnapshot(&ws.Loaded[0].Graph, key, mcpString(args["to"]), args, work.paths)
		case multi:
			direction := graph.DirectionIn
			if args["direction"] == "out" {
				direction = graph.DirectionOut
			}
			snapshot := ws
			snapshot.Missing = nil // Report coverage once, even on unchanged results.
			text, found, err := traceWorkspaceSnapshot(snapshot, key, direction, mcpDepthValue(args["depth"]), mcpString(args["in"]), work)
			if err != nil {
				return mcpResult{text: err.Error(), isError: true}
			}
			r = mcpResult{text: text, missing: !found, incomplete: work.exhausted}
		default:
			r = traceSnapshot(key, args, &ws.Loaded[0].Graph, work)
		}
		if ctx.Err() != nil {
			return mcpResult{isError: true, text: context.Cause(ctx).Error()}
		}
		if r.isError {
			return r
		}
		body, complete := structureBody(r, key, string(projection), room, opts, singleTrace)
		if size := savings.Length(body); size <= room {
			if complete {
				maps.Copy(covered, work.paths)
			}
			parts[i] = body
			left = room - size
		}
	}
	text := coverage + strings.Join(parts, "")
	if singleTrace {
		text = strings.TrimSuffix(parts[0], "\n") + coverage
	}
	recordStructureSavings(dir, text, ws, covered)
	return mcpResult{text: text}
}

func workspacePath(child, file string) string {
	if child == "" {
		return file
	}
	return child + "/" + file
}

func (work *traceWork) cover(child string, results []callersResult) {
	for _, result := range results {
		work.paths[workspacePath(child, result.symbol.Path)] = struct{}{}
		for _, hit := range result.hits {
			if hit.Node != nil {
				work.paths[workspacePath(child, hit.Node.Path)] = struct{}{}
			}
		}
	}
}

func structureFile(ws graph.WorkspaceGraphs, key string, compact bool) graph.SkeletonResult {
	result := workspaceSkeleton(ws, key)
	if compact {
		compactSkeleton(&result)
	}
	return result
}

func compactSkeleton(result *graph.SkeletonResult) {
	result.Entries = slices.DeleteFunc(result.Entries, func(e graph.SkeletonEntry) bool { return e.Kind == "field" })
	for i := range result.Entries {
		result.Entries[i].Summary = nil
	}
}

func workspaceSkeleton(ws graph.WorkspaceGraphs, key string) graph.SkeletonResult {
	scope, file, qualified := strings.Cut(key, "/")
	for _, child := range ws.Loaded {
		if child.Name == "" {
			return graph.Skeleton(child.Graph, key)
		}
		if qualified && scope == child.Name {
			result := graph.Skeleton(child.Graph, file)
			result.File = workspacePath(scope, result.File)
			return result
		}
	}
	if qualified && slices.Contains(ws.Missing, scope) {
		return graph.SkeletonResult{File: key, Note: "workspace child graph unavailable"}
	}
	// Qualify only matching nodes so Skeleton can resolve ambiguity across
	// children without copying entire graphs or changing cached paths.
	var matches graph.GraphV1
	for _, child := range ws.Loaded {
		for _, node := range child.Graph.Nodes {
			if node.Path == key || strings.HasSuffix(node.Path, "/"+key) {
				node.Path = workspacePath(child.Name, node.Path)
				matches.Nodes = append(matches.Nodes, node)
			}
		}
	}
	return graph.Skeleton(matches, key)
}

func structureBody(r mcpResult, key, projection string, room int, opts callersOptions, singleTrace bool) (string, bool) {
	body := strings.TrimSpace(r.text) + "\n"
	switch {
	case r.missing:
		if !singleTrace {
			body = key + " — missing: " + body
		}
	case r.incomplete:
		body = key + " — incomplete\n" + body
	case opts.references:
		ref := contentRef(opts.root, key, projection, body)
		if slices.Contains(opts.seen, ref) {
			first, _, _ := strings.Cut(body, "\n")
			if strings.HasPrefix(first, "## ") {
				first += " " + key
			}
			body = first + " — unchanged\n"
		}
		if candidate := body + "ref: " + ref + "\n"; savings.Length(candidate) <= room {
			body = candidate
		}
	}
	if savings.Length(body) > room {
		header := key + " — incomplete\n"
		if r.missing {
			header = key + " — missing\n"
		}
		if r.incomplete {
			body = strings.TrimPrefix(body, header)
		}
		return header + fitMCPText(body, room-savings.Length(header)-1) + "\n", false
	}
	return body, !r.incomplete && !r.missing
}

// A batch may visit the same file through several roots. Charge the final
// response once against the union of the files covered by returned items.
func recordStructureSavings(dir, text string, ws graph.WorkspaceGraphs, covered map[string]struct{}) {
	if len(covered) == 0 {
		return
	}
	baseline := 0
	for _, child := range ws.Loaded {
		for _, n := range child.Graph.Nodes {
			if n.Kind == "file" && n.Chars != nil {
				if _, ok := covered[workspacePath(child.Name, n.Path)]; ok {
					baseline += *n.Chars
				}
			}
		}
	}
	if baseline > 0 {
		recordQuerySavings(dir, len(text), baseline)
	}
}
