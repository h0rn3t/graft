package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/h0rn3t/Graft/internal/graph"
	"github.com/h0rn3t/Graft/internal/sourcefiles"
)

const (
	goListTimeout = 10 * time.Second
	// dependencyPackageLimit caps the imported packages one selector is looked
	// up in; more than a few share a name only by accident.
	dependencyPackageLimit = 4
)

// goImport is one package the repository's Go files import.
type goImport struct {
	path  string
	names []string // names files import it under
	dir   string   // directory of a file importing it, whose module resolves it
	files int      // how many files import it
}

type goListPackage struct {
	Dir      string
	Name     string
	Standard bool
	GoFiles  []string
	CgoFiles []string
	Module   *struct {
		Path, Version string
		Main          bool
	}
}

// resolveRead resolves selector in workspace and, when nothing there has the
// name, in the Go packages the repository imports. The returned workspace is
// the one the match belongs to.
func resolveRead(root string, workspace graph.WorkspaceGraphs, selector string, budget int, mcp bool, sources map[string]string) (graph.WorkspaceGraphs, readMatch, string, error) {
	match, note, err := resolveReadSelector(workspace, selector, budget, mcp)
	if err == nil || !errors.Is(err, errNoExactSymbol) {
		return workspace, match, note, err
	}
	var reasons []string
	for _, candidate := range importedPackages(root, workspace, selector) {
		dependency, match, note, dependencyErr := readGoDependency(candidate.goImport, candidate.symbol, sources)
		if dependencyErr == nil {
			return dependency, match, note, nil
		}
		reasons = append(reasons, "\n"+dependencyErr.Error())
	}
	if len(reasons) > 0 {
		err = fmt.Errorf("%w%s", err, strings.Join(reasons, ""))
	}
	return workspace, readMatch{}, "", err
}

type goSelector struct {
	goImport
	symbol string
}

// importedPackages lists the imports selector may name, as package.Symbol or
// import/path.Symbol, the most imported first.
func importedPackages(root string, workspace graph.WorkspaceGraphs, selector string) []goSelector {
	pkg, symbol, ok := strings.Cut(selector, ".")
	if !ok || strings.ContainsAny(selector, "#: ") {
		return nil
	}
	var found []goSelector
	for _, imported := range goImports(root, workspace) {
		if name, ok := strings.CutPrefix(selector, imported.path+"."); ok {
			return []goSelector{{imported, name}}
		}
		// A package may be named unlike its path, as tree_sitter is under
		// go-tree-sitter, so go list has the last word on a path that only
		// contains the name.
		if slices.Contains(imported.names, pkg) || strings.Contains(strings.ReplaceAll(imported.path, "-", "_"), pkg) || strings.Contains(strings.ReplaceAll(imported.path, "-", ""), pkg) {
			found = append(found, goSelector{imported, symbol})
		}
	}
	rank := func(candidate goSelector) int {
		if slices.Contains(candidate.names, pkg) || path.Base(candidate.path) == pkg {
			return 0
		}
		return 1
	}
	slices.SortStableFunc(found, func(a, b goSelector) int {
		return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(b.files, a.files), strings.Compare(a.path, b.path))
	})
	found = found[:min(len(found), dependencyPackageLimit)]
	return slices.DeleteFunc(found, func(candidate goSelector) bool {
		if rank(candidate) == 0 {
			return false
		}
		listed, err := listGoPackage(candidate.dir, candidate.path)
		return err != nil || listed.Name != pkg
	})
}

// goImports reads the import declarations of every indexed Go file outside testdata.
func goImports(root string, workspace graph.WorkspaceGraphs) []goImport {
	imports := make(map[string]*goImport)
	for _, child := range workspace.Loaded {
		for _, node := range child.Graph.Nodes {
			if node.Kind != "file" || path.Ext(node.Path) != ".go" || strings.Contains("/"+node.Path, "/testdata/") {
				continue
			}
			file := filepath.Join(root, child.Name, filepath.FromSlash(node.Path))
			parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.ImportsOnly)
			if parsed == nil || (err != nil && len(parsed.Imports) == 0) {
				continue
			}
			for _, spec := range parsed.Imports {
				name, err := strconv.Unquote(spec.Path.Value)
				if err != nil || name == "C" || strings.HasPrefix(name, ".") {
					continue
				}
				entry := imports[name]
				if entry == nil {
					entry = &goImport{path: name, dir: filepath.Dir(file)}
					imports[name] = entry
				}
				entry.files++
				if spec.Name != nil && !slices.Contains(entry.names, spec.Name.Name) {
					entry.names = append(entry.names, spec.Name.Name)
				}
			}
		}
	}
	list := make([]goImport, 0, len(imports))
	for _, name := range slices.Sorted(maps.Keys(imports)) {
		list = append(list, *imports[name])
	}
	return list
}

// listGoPackage asks the go command where the module of dir finds a package.
// It answers from this machine only: no module or toolchain is downloaded.
func listGoPackage(dir, importPath string) (goListPackage, error) {
	ctx, cancel := context.WithTimeout(context.Background(), goListTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "list", "-find", "-buildvcs=false", "-json=Dir,Name,Standard,GoFiles,CgoFiles,Module", "--", importPath) //nolint:gosec // G204: argv, no shell; options end before the path
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOPROXY=off", "GOTOOLCHAIN=local")
	cmd.WaitDelay = time.Second
	output, err := cmd.Output()
	if err != nil {
		return goListPackage{}, fmt.Errorf("%s is imported, but go list finds no source for it on this machine", importPath)
	}
	var listed goListPackage
	if err := json.Unmarshal(output, &listed); err != nil {
		return goListPackage{}, fmt.Errorf("decode go list output for %s: %w", importPath, err)
	}
	return listed, nil
}

// readGoDependency finds symbol in an imported package outside the repository.
// It indexes the files the package builds from here, in memory, and puts their
// text in sources, so the read itself opens nothing outside the root.
func readGoDependency(imported goImport, symbol string, sources map[string]string) (graph.WorkspaceGraphs, readMatch, string, error) {
	none := graph.WorkspaceGraphs{}
	listed, err := listGoPackage(imported.dir, imported.path)
	if err != nil {
		return none, readMatch{}, "", err
	}
	if listed.Module != nil && listed.Module.Main {
		return none, readMatch{}, "", fmt.Errorf("%s is part of this repository and has no %s", imported.path, symbol)
	}
	files := slices.Concat(listed.GoFiles, listed.CgoFiles)
	if len(files) == 0 {
		return none, readMatch{}, "", fmt.Errorf("%s has no Go files for this platform", imported.path)
	}
	// Go itself may sit in a Git repository that ignores it, as under Homebrew.
	built, err := graph.BuildGraph(listed.Dir, sourcefiles.Options{Extensions: []string{".go"}, OnlyDirs: files, NoReuse: true, NoSeed: true, NoCacheWrite: true, NoGit: true})
	if err != nil {
		return none, readMatch{}, "", fmt.Errorf("index %s: %w", imported.path, err)
	}
	child := graph.WorkspaceChild{Name: filepath.ToSlash(listed.Dir), Graph: built.Graph}
	for _, node := range built.Graph.Nodes {
		if _, qualified, _ := strings.Cut(node.ID, "#"); qualified != symbol {
			continue
		}
		for _, file := range files {
			if text, ok, err := sourcefiles.Read(filepath.Join(listed.Dir, file)); err == nil && ok {
				sources[filepath.Join(child.Name, file)] = text
			}
		}
		origin := "standard library"
		if listed.Module != nil {
			origin = strings.TrimSuffix(listed.Module.Path+"@"+listed.Module.Version, "@")
		}
		note := fmt.Sprintf("from %s (%s), outside this repository; its other symbols read as %s.Name", imported.path, origin, listed.Name)
		return graph.WorkspaceGraphs{Loaded: []graph.WorkspaceChild{child}}, readMatch{node, 0, child.Name + "/" + node.ID}, note, nil
	}
	return none, readMatch{}, "", fmt.Errorf("%s has no %s%s", imported.path, symbol, similarSymbols(symbol, built.Graph))
}
