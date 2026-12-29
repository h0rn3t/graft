package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/h0rn3t/Graft/internal/graph"
	"github.com/h0rn3t/Graft/internal/savings"
	"github.com/h0rn3t/Graft/internal/sourcefiles"
)

type readResult struct {
	historyRef string
	Ref        string     `json:"ref,omitempty"`
	Unchanged  bool       `json:"unchanged,omitempty"`
	Signature  string     `json:"signature,omitempty"`
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Kind       graph.Kind `json:"kind"`
	Pointer    string     `json:"pointer"`
	SourceHash string     `json:"sourceHash"`
	Code       string     `json:"code"`
	// Note explains how an inexact selector was resolved.
	Note string `json:"note,omitempty"`
	// Callees of a single read have empty Code when only their pointer fit.
	Callees []readResult `json:"callees,omitempty"`
	// Constants are the declarations, with their values, of the package-level
	// constants and variables the code names.
	Constants []string `json:"constants,omitempty"`
	// Methods are the signatures and spans of a Go type's methods, which its
	// own source leaves out.
	Methods []string `json:"methods,omitempty"`
}

func validCalleeMode(mode string) bool {
	return slices.Contains([]string{"none", "signatures", "auto", "source"}, mode)
}

func runRead(opts callersOptions, stdout, stderr io.Writer) int {
	if opts.calleeMode != "" && (opts.symbols != nil || !validCalleeMode(opts.calleeMode)) {
		writeDiagnostic(stderr, "--callees requires a single read and none, signatures, auto or source\n")
		return 1
	}
	budget, err := validateAskOptions(opts)
	if err != nil {
		writeDiagnostic(stderr, "%v\n", err)
		return 1
	}
	if opts.symbols == nil && strings.TrimSpace(opts.query) == "" {
		writeDiagnostic(stderr, "read requires a symbol\n")
		return 1
	}
	if opts.symbols != nil {
		if err := validateReadSymbols(opts.symbols); err != nil {
			writeDiagnostic(stderr, "%v\n", err)
			return 1
		}
	}
	var diagnostics bytes.Buffer
	if opts.queryNote != "" {
		diagnostics.WriteString(opts.queryNote + "\n")
	}
	root, contextDir, err := resolvePaths(opts, queryPathRules, &diagnostics)
	if err != nil {
		writeDiagnostic(stderr, "%v\n", err)
		return 1
	}
	noteQueryRoot(opts)
	refreshBeforeQuery(root, contextDir, opts, &diagnostics)
	workspace := graph.WorkspaceGraphs{}
	if _, ok := graph.ReadWorkspaceChildren(contextDir); ok {
		workspace = graph.LoadWorkspaceGraphs(root, contextDir, opts.queryCache.loadGraph)
	} else {
		wiring, err := opts.queryCache.loadGraph(contextDir)
		if err != nil {
			writeDiagnostic(stderr, "cannot read graph; run graft build: %v\n", err)
			return 1
		}
		workspace.Loaded = []graph.WorkspaceChild{{Graph: *wiring}}
	}
	if len(workspace.Missing) > 0 {
		diagnostics.WriteString("Some workspace graphs are unavailable; run graft build for complete coverage.\n")
	}
	sources := make(map[string]string)
	if opts.symbols != nil {
		return writeReadBatch(root, workspace, opts, budget, sources, diagnostics.String(), stdout, stderr)
	}
	workspace, match, note, err := resolveRead(root, workspace, opts.query, budget, opts.mcp, sources)
	if err != nil {
		writeDiagnostic(stderr, "%v\n", err)
		return readMissStatus(opts)
	}
	result, err := readMatchSource(root, workspace, match, note, sources)
	if err != nil {
		writeDiagnostic(stderr, "%v\n", err)
		return 1
	}
	result.useReference(opts)
	text := renderReadResult(result, opts.jsonOutput)
	if required := savings.Tokens(savings.Length(text + diagnostics.String())); required > budget {
		result.Ref, result.historyRef = "", ""
		fitted, ok := fitReadResult(workspace.Loaded[match.child].Graph, match.node, result, required, opts.mcp, func(candidate readResult) bool {
			return savings.Tokens(savings.Length(renderReadResult(candidate, opts.jsonOutput)+diagnostics.String())) <= budget
		})
		if !ok {
			flag, maximum := "--budget", 64000
			if opts.mcp {
				flag, maximum = "budget", mcpBudgetCeiling
			}
			writeDiagnostic(stderr, "complete definition needs %d estimated tokens and not even its declaration fits; retry once with %s %d or higher (maximum %d)\n", required, flag, min(required, maximum), maximum)
			return readMissStatus(opts)
		}
		result = fitted
	} else if opts.calleeMode = cmp.Or(opts.calleeMode, "signatures"); opts.calleeMode != "none" {
		if !result.Unchanged {
			fits := func() bool {
				return savings.Tokens(savings.Length(renderReadResult(result, opts.jsonOutput)+diagnostics.String())) <= budget
			}
			result.Methods = typeMethods(workspace.Loaded[match.child].Graph, match.node)
			if !fits() {
				result.Methods = nil
			}
			result.Constants = usedConstants(workspace.Loaded[match.child].Graph, match.node.Path, result.Code)
			if !fits() {
				result.Constants = nil
			}
		}
		addReadCallees(root, workspace, match, &result, budget, diagnostics.String(), opts, sources)
	}
	if _, err := io.WriteString(stderr, diagnostics.String()); err != nil {
		return 1
	}
	text = renderReadResult(result, opts.jsonOutput)
	if _, err := io.WriteString(stdout, text); err != nil {
		return 1
	}
	opts.history.record(result)
	for _, callee := range result.Callees {
		opts.history.record(callee)
	}
	// The baseline is the definition's own file; inlined callees add nothing.
	for _, node := range workspace.Loaded[match.child].Graph.Nodes {
		if node.Kind == graph.Kind("file") && node.Path == match.node.Path && node.Chars != nil {
			recordQuerySavings(contextDir, len(text), *node.Chars)
			break
		}
	}
	return 0
}

// readMissStatus is the status of a read that resolved no single definition or
// would not fit its budget. The CLI fails; over MCP the guidance is the answer,
// since an agent that gets errors for names it guessed stops calling graft.
func readMissStatus(opts callersOptions) int {
	if opts.mcp {
		return 0
	}
	return 1
}

type readMatch struct {
	node  graph.NodeV1
	child int
	id    string
}

func matchReadSelector(workspace graph.WorkspaceGraphs, selector string) []readMatch {
	if match, ok := matchReadLines(workspace, selector); ok {
		return []readMatch{match}
	}
	var matches []readMatch
	for i, child := range workspace.Loaded {
		prefix := ""
		if child.Name != "" {
			prefix = child.Name + "/"
		}
		for _, node := range child.Graph.Nodes {
			if node.Kind == "file" || node.Span == "" {
				continue
			}
			_, qualified, _ := strings.Cut(node.ID, "#")
			if selector == prefix+node.ID || selector == node.Name || selector == qualified ||
				selector == prefix+node.Path+"::"+node.Name || selector == prefix+node.Path+"::"+qualified ||
				selector == prefix+node.Path+":"+node.Name || selector == prefix+node.Path+":"+qualified {
				matches = append(matches, readMatch{node, i, prefix + node.ID})
			}
		}
	}
	return matches
}

// matchPackageSelector resolves pkg.Name and pkg.Type.Method, as calling code
// writes them, to the definitions in a directory named pkg, which may carry
// parent directories.
func matchPackageSelector(workspace graph.WorkspaceGraphs, selector string) []readMatch {
	pkg, name, ok := strings.Cut(selector, ".")
	if !ok {
		return nil
	}
	return slices.DeleteFunc(matchReadSelector(workspace, name), func(match readMatch) bool {
		return !strings.HasSuffix("/"+path.Dir(match.node.Path), "/"+pkg)
	})
}

// errNoExactSymbol reports a selector that names nothing in the graph.
var errNoExactSymbol = errors.New("no exact symbol")

// resolveReadSelector finds the one definition a selector names. Each failure
// here costs the agent another round, so four recoveries are tried before
// giving up: a path#name that is no ID, as when the receiver is left out, is
// read as path::name, a path::name whose path holds no such name is retried by
// name, a package-qualified name is looked up in the directory of that name,
// and a name shared by one production definition and only copies (testdata,
// fixtures, tests) reads the production one. The note says which applied.
func resolveReadSelector(workspace graph.WorkspaceGraphs, selector string, budget int, mcp bool) (readMatch, string, error) {
	matches := matchReadSelector(workspace, selector)
	if len(matches) == 0 && strings.Contains(selector, "#") {
		selector = strings.Replace(selector, "#", "::", 1)
		matches = matchReadSelector(workspace, selector)
	}
	var notes []string
	if file, name, qualified := strings.CutLast(selector, "::"); len(matches) == 0 && qualified && name != "" {
		matches = matchReadSelector(workspace, name)
		if len(matches) > 0 {
			notes = append(notes, fmt.Sprintf("%s is not in %s; resolved by name", name, file))
		}
	}
	if len(matches) == 0 {
		matches = matchPackageSelector(workspace, selector)
	}
	slices.SortFunc(matches, func(a, b readMatch) int { return strings.Compare(a.id, b.id) })
	if len(matches) > 1 {
		production := slices.DeleteFunc(slices.Clone(matches), func(m readMatch) bool { return graph.IsCopy(m.node) })
		if len(production) == 1 {
			var copies []string
			for _, m := range matches {
				if m.id != production[0].id {
					copies = append(copies, m.id)
				}
			}
			if len(copies) > 3 {
				copies = append(copies[:3], fmt.Sprintf("%d more", len(copies)-3))
			}
			notes = append(notes, "also matches copies: "+strings.Join(copies, ", "))
			matches = production
		} else if len(production) > 1 {
			// Several definitions share the name: the one most used answers,
			// naming the rest, instead of costing a round to pick an ID. A
			// field comes last, since a field holding a type often shares its
			// name and says little. A tie gives no reason to prefer one and
			// still lists them.
			uses := make(map[int]map[string]int)
			used := func(m readMatch) int {
				if uses[m.child] == nil {
					uses[m.child] = graph.InDegree(workspace.Loaded[m.child].Graph.Edges)
				}
				return uses[m.child][m.node.ID]
			}
			field := func(m readMatch) int {
				if m.node.Kind == "field" {
					return 1
				}
				return 0
			}
			slices.SortStableFunc(production, func(a, b readMatch) int {
				return cmp.Or(cmp.Compare(field(a), field(b)), cmp.Compare(used(b), used(a)))
			})
			reason := "this is the most used"
			onlyDefinition := field(production[0]) < field(production[1])
			if onlyDefinition {
				reason = "the others are fields"
			}
			if onlyDefinition || used(production[0]) > used(production[1]) {
				var others []string
				for _, m := range production[1:] {
					others = append(others, m.id)
				}
				if len(others) > 5 {
					others = append(others[:5], fmt.Sprintf("%d more", len(others)-5))
				}
				notes = append(notes, fmt.Sprintf("%d definitions match %s; %s, also: %s", len(production), production[0].node.Name, reason, strings.Join(others, ", ")))
				matches = production[:1]
			}
		}
	}
	if len(matches) == 1 {
		return matches[0], strings.Join(notes, "; "), nil
	}
	message := "no exact symbol; use graft grep or graft skeleton to find its name"
	if mcp {
		message = "no exact symbol; use graft_find_all or graft_file_api to find its name"
	}
	if len(matches) == 0 {
		return readMatch{}, "", fmt.Errorf("%w%s%s", errNoExactSymbol, strings.TrimPrefix(message, errNoExactSymbol.Error()), similarSymbols(selector, workspace.Graphs()...))
	}
	if len(matches) > 1 {
		message = fmt.Sprintf("ambiguous symbol (%d matches); select an exact node ID:", len(matches))
		shown := 0
		for _, match := range matches {
			line := "\n  " + match.id
			if shown == 8 || savings.Tokens(savings.Length(message+line)) > budget-32 {
				break
			}
			message += line
			shown++
		}
		if shown < len(matches) {
			message += "\nMore matches omitted; qualify with path::name."
		}
	}
	return readMatch{}, "", errors.New(message)
}

var readLinesPattern = regexp.MustCompile(`^(.+):L?(\d+)(?:-L?(\d+))?$`)

// matchReadLines resolves path:20-60, or path:20 for one line, to those lines
// of an indexed file, ending at its last line.
func matchReadLines(workspace graph.WorkspaceGraphs, selector string) (readMatch, bool) {
	parts := readLinesPattern.FindStringSubmatch(selector)
	if parts == nil {
		return readMatch{}, false
	}
	from, err := strconv.Atoi(parts[2])
	if err != nil {
		return readMatch{}, false
	}
	to, err := strconv.Atoi(cmp.Or(parts[3], parts[2]))
	if err != nil || from < 1 || to < from {
		return readMatch{}, false
	}
	file := strings.TrimPrefix(filepath.ToSlash(parts[1]), "./")
	for i, child := range workspace.Loaded {
		prefix := ""
		if child.Name != "" {
			prefix = child.Name + "/"
		}
		for _, node := range child.Graph.Nodes {
			if node.Kind != "file" || file != prefix+node.Path {
				continue
			}
			_, last, ok := spanLines(node.Span)
			if !ok || from > last {
				return readMatch{}, false
			}
			span := fmt.Sprintf("L%d-L%d", from, min(to, last))
			lines := graph.NodeV1{ID: node.ID + ":" + span, Name: node.Name, Kind: "lines", Path: node.Path, Span: span}
			return readMatch{lines, i, prefix + lines.ID}, true
		}
	}
	return readMatch{}, false
}

func readExactSymbol(root string, workspace graph.WorkspaceGraphs, selector string, budget int, mcp bool, sources map[string]string) (readResult, error) {
	workspace, match, note, err := resolveRead(root, workspace, selector, budget, mcp, sources)
	if err != nil {
		return readResult{}, err
	}
	return readMatchSource(root, workspace, match, note, sources)
}

func readMatchSource(root string, workspace graph.WorkspaceGraphs, match readMatch, note string, sources map[string]string) (readResult, error) {
	child := workspace.Loaded[match.child]
	code, err := readSymbolSource(root, filepath.Join(child.Name, match.node.Path), child.Graph, match.node, sources)
	if err != nil {
		return readResult{}, err
	}
	pointer := match.node.Path + ":" + match.node.Span
	if child.Name != "" {
		pointer = child.Name + "/" + pointer
	}
	return readResult{ID: match.id, Name: match.node.Name, Kind: match.node.Kind,
		Pointer: pointer, SourceHash: sourcefiles.Hash(code), Code: code, Note: note}, nil
}

// readCalleeLimit bounds how many direct callees a single read reports.
const readCalleeLimit = 8

// addReadCallees appends the definition's direct callees that are production
// definitions in its directory, in edge order: a lone definition usually
// needs its helpers next, and each follow-up read costs a model round. A
// callee is inlined when it fits the remaining budget and otherwise listed as
// a pointer; one whose source fails the freshness check is a pointer too.
func addReadCallees(root string, workspace graph.WorkspaceGraphs, match readMatch, result *readResult, budget int, diagnostics string, opts callersOptions, sources map[string]string) {
	const unitsPerToken, helperBudgetDivisor = 4, 4
	helperLimit := budget * unitsPerToken / helperBudgetDivisor
	helperChars := 0
	child := workspace.Loaded[match.child]
	prefix := ""
	if child.Name != "" {
		prefix = child.Name + "/"
	}
	nodes := make(map[string]*graph.NodeV1, len(child.Graph.Nodes))
	for i := range child.Graph.Nodes {
		n := &child.Graph.Nodes[i]
		nodes[n.ID] = n
	}
	from, to, _ := spanLines(match.node.Span)
	dir := path.Dir(match.node.Path)
	seen := map[string]bool{match.node.ID: true}
	// Text entries are additive. JSON escaping and separators still need
	// the complete encoded candidate.
	used := savings.Length(diagnostics)
	if !opts.jsonOutput {
		used += savings.Length(renderReadResult(*result, false)) + len(calleeHeading)
	}
	appendIfFits := func(candidate readResult) bool {
		if opts.jsonOutput {
			result.Callees = append(result.Callees, candidate)
			if savings.Tokens(used+savings.Length(renderReadResult(*result, true))) <= budget {
				return true
			}
			result.Callees = result.Callees[:len(result.Callees)-1]
			return false
		}
		size := savings.Length(renderCallee(candidate))
		if savings.Tokens(used+size) > budget {
			return false
		}
		used += size
		result.Callees = append(result.Callees, candidate)
		return true
	}
	for _, edge := range child.Graph.Edges {
		if len(result.Callees) == readCalleeLimit {
			return
		}
		if edge.Source != match.node.ID || edge.Relation != "calls" || seen[edge.Target] {
			continue
		}
		seen[edge.Target] = true
		callee, ok := nodes[edge.Target]
		if !ok || callee.Kind == "file" || callee.Span == "" || path.Dir(callee.Path) != dir || graph.IsCopy(*callee) {
			continue
		}
		if start, end, ok := spanLines(callee.Span); ok && callee.Path == match.node.Path && start >= from && end <= to {
			continue
		}
		pointerOnly := readResult{ID: prefix + callee.ID, Name: callee.Name, Kind: callee.Kind, Pointer: prefix + callee.Path + ":" + callee.Span}
		if opts.calleeMode != "signatures" {
			if code, err := readSymbolSource(root, filepath.Join(child.Name, callee.Path), child.Graph, *callee, sources); err == nil {
				inlined := pointerOnly
				inlined.Code, inlined.SourceHash = code, sourcefiles.Hash(code)
				inlined.useReference(opts)
				cost := savings.Length(inlined.Code)

				if (opts.calleeMode != "auto" || helperChars+cost <= helperLimit) && appendIfFits(inlined) {
					helperChars += cost
					continue
				}
			}
		}
		if (opts.calleeMode == "auto" || opts.calleeMode == "signatures") && callee.Signature != nil {
			signed := pointerOnly
			signed.Signature = *callee.Signature
			if appendIfFits(signed) {
				continue
			}
		}
		if !appendIfFits(pointerOnly) {
			return
		}
	}
}

// usedConstants returns the declarations of the package-level constants and
// variables that code, from file, names: a definition that compares against
// maxDepth answers little without the value, and looking it up costs a model
// round. Only Go is covered, where a directory is one namespace.
func usedConstants(wiring graph.GraphV1, file, code string) []string {
	const limit, maxLength = 8, 160
	if path.Ext(file) != ".go" {
		return nil
	}
	words := make(map[string]bool)
	for _, word := range goWordPattern.FindAllString(code, -1) {
		words[word] = true
	}
	var found []string
	for _, node := range wiring.Nodes {
		if (node.Kind != "constant" && node.Kind != "variable") || !words[node.Name] || node.Signature == nil ||
			path.Dir(node.Path) != path.Dir(file) || path.Ext(node.Path) != ".go" || graph.IsCopy(node) {
			continue
		}
		signature := *node.Signature
		if !strings.Contains(signature, "=") || strings.Contains(signature, "\n") || len(signature) > maxLength || strings.Contains(code, signature) {
			continue
		}
		found = append(found, signature+" · "+node.Path+":"+node.Span)
		if len(found) == limit {
			break
		}
	}
	return found
}

// typeMethods lists the production methods of a Go type by signature and span,
// the ones past the limit by name: an agent that reads a type asks next what it
// does, and a Go type's methods lie outside its source.
func typeMethods(wiring graph.GraphV1, node graph.NodeV1) []string {
	const limit = 24
	if path.Ext(node.Path) != ".go" || (node.Kind != "struct" && node.Kind != "type") {
		return nil
	}
	var methods, rest []string
	for _, method := range wiring.Nodes {
		_, qualified, _ := strings.Cut(method.ID, "#")
		if method.Kind != "method" || method.Signature == nil || qualified != node.Name+"."+method.Name ||
			path.Dir(method.Path) != path.Dir(node.Path) || graph.IsCopy(method) {
			continue
		}
		if len(methods) == limit {
			rest = append(rest, method.Name)
			continue
		}
		methods = append(methods, strings.Join(strings.Fields(*method.Signature), " ")+" · "+method.Path+":"+method.Span)
	}
	if len(rest) > 0 {
		methods = append(methods, fmt.Sprintf("+%d more: %s", len(rest), strings.Join(rest, ", ")))
	}
	return methods
}

var goWordPattern = regexp.MustCompile(`[\pL_][\pL\pN_]*`)

func writeConstants(out *strings.Builder, constants []string) {
	if len(constants) > 0 {
		out.WriteString("Values it uses:\n" + strings.Join(constants, "\n") + "\n")
	}
}

const calleeHeading = "\nDirect callees in this directory:\n"

func renderCallee(callee readResult) string {
	if callee.Signature != "" {
		return fmt.Sprintf("%s · %s\n", callee.Signature, callee.Pointer)
	}
	if callee.Code == "" && !callee.Unchanged {
		return fmt.Sprintf("%s · %s · %s — not inlined; read it by name\n", callee.Name, callee.Kind, callee.Pointer)
	}
	return renderReadResult(callee, false)
}

func (result *readResult) useReference(opts callersOptions) {
	if !opts.references && opts.history == nil {
		return
	}
	ref := contentRef(opts.root, result.Pointer, result.SourceHash, result.Code)
	if opts.history != nil {
		result.historyRef = ref
	} else {
		result.Ref = ref
	}
	if slices.Contains(opts.seen, ref) {
		result.Unchanged = true
		result.Code = ""
	}
}

// shortHash is enough of a hash to tell revisions apart in text output; JSON
// keeps the whole one.
func shortHash(hash string) string { return hash[:min(12, len(hash))] }

func renderReadResult(result readResult, asJSON bool) string {
	if asJSON {
		data, _ := json.Marshal(result) // readResult contains only JSON-safe values.
		return string(data) + "\n"
	}
	var out strings.Builder
	fmt.Fprintf(&out, "%s · %s · %s\n", result.Name, result.Kind, result.Pointer)
	if result.Ref != "" {
		fmt.Fprintf(&out, "ref: %s\n", result.Ref)
	}
	if result.Unchanged {
		out.WriteString("unchanged; source already supplied\n")
	} else {
		fmt.Fprintf(&out, "sourceHash: %s\n", shortHash(result.SourceHash))
	}
	if result.Note != "" {
		fmt.Fprintf(&out, "note: %s\n", result.Note)
	}
	if !result.Unchanged {
		fmt.Fprintf(&out, "\n```\n%s\n```\n", result.Code)
	}
	if len(result.Methods) > 0 {
		out.WriteString("Methods:\n" + strings.Join(result.Methods, "\n") + "\n")
	}
	writeConstants(&out, result.Constants)
	if len(result.Callees) > 0 {
		out.WriteString(calleeHeading)
	}
	for _, callee := range result.Callees {
		out.WriteString(renderCallee(callee))
	}
	return out.String()
}

func readSymbolSource(root, sourcePath string, wiring graph.GraphV1, node graph.NodeV1, sources map[string]string) (string, error) {
	text, cached := sources[sourcePath]
	if !cached {
		rootFS, err := os.OpenRoot(root)
		if err != nil {
			return "", fmt.Errorf("open source root: %w", err)
		}
		defer func() { _ = rootFS.Close() }() // Read-only handles have no buffered state.
		file, err := rootFS.Open(filepath.FromSlash(sourcePath))
		if err != nil {
			return "", fmt.Errorf("read source %q: %w", node.Path, err)
		}
		defer func() { _ = file.Close() }()
		const maxSourceBytes = 1_000_000
		data, err := io.ReadAll(io.LimitReader(file, maxSourceBytes+1))
		if err != nil {
			return "", fmt.Errorf("read source %q: %w", node.Path, err)
		}
		if len(data) > maxSourceBytes {
			return "", fmt.Errorf("source exceeds %d bytes", maxSourceBytes)
		}
		var ok bool
		text, ok = sourcefiles.Decode(data)
		if !ok {
			return "", fmt.Errorf("unsupported source encoding")
		}
		sources[sourcePath] = text
	}
	fileHash := ""
	for _, candidate := range wiring.Nodes {
		if candidate.Kind == "file" && candidate.Path == node.Path {
			fileHash = candidate.BodyHash
			break
		}
	}
	if fileHash == "" || fileHash != sourcefiles.Hash(text) {
		return "", fmt.Errorf("source changed or its indexed hash is unavailable; run graft build and retry")
	}
	from, to, ok := spanLines(node.Span)
	lines := strings.Split(text, "\n")
	if !ok || from < 1 || to < from || to > len(lines) {
		return "", fmt.Errorf("invalid indexed span; run graft build and retry")
	}
	return strings.Join(lines[from-1:to], "\n"), nil
}
