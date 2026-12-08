package graph

import (
	"cmp"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/h0rn3t/Graft/internal/fsutil"
	"github.com/h0rn3t/Graft/internal/parallel"
	"github.com/h0rn3t/Graft/internal/sourcefiles"
)

// ExtractorID names the native extractor in its cache and fingerprint sidecars.
// Bump it whenever extraction output or a grammar version changes, so a graph
// built by an older extractor is never trusted as fresh.
const ExtractorID = "go-v20"

var goModuleLine = regexp.MustCompile(`(?m)^\s*module\s+(\S+)`)

var selectedSourceExtensions = []string{
	".c", ".cc", ".cjs", ".cpp", ".cts", ".cxx", ".go", ".h", ".hh", ".hpp",
	".java", ".js", ".jsx", ".mjs", ".mts", ".py", ".pyi", ".rs", ".sql", ".ts", ".tsx",
}

// SourceExtensions lists the selected native non-deep source extensions.
func SourceExtensions() []string {
	return slices.Clone(selectedSourceExtensions)
}

// BuildResult contains a graph and its known coverage limitations.
type BuildResult struct {
	Graph GraphV1
	// SeededFrom is the main checkout copied into a new linked worktree.
	SeededFrom string
	// OnlyDirs is the effective persisted source scope used by this build.
	OnlyDirs []string
	// Parsed is the number of supported source files parsed during this build.
	Parsed int
	// Reused is the number of supported source files replayed from the extraction cache.
	Reused int
	// Fingerprints maps repository-relative paths to stats and decoded-content hashes.
	// Hash is empty when the source could not be read or decoded.
	Fingerprints map[string]FingerprintFile
	// Unsupported lists files with an unimplemented language adapter or encoding.
	Unsupported []string
	// Errors lists files that could not be read or parsed.
	Errors []string
	// Limitations lists graph features not covered by this native extraction slice.
	Limitations []string
}

type cachedEdge struct {
	Source       string   `json:"source"`
	Relation     Relation `json:"relation"`
	TargetID     string   `json:"targetId,omitempty"`
	Specifier    string   `json:"specifier,omitempty"`
	Name         string   `json:"name,omitempty"`
	ViaMember    bool     `json:"viaMember,omitempty"`
	RecvType     string   `json:"recvType,omitempty"`
	RecvPackage  string   `json:"recvPackage,omitempty"`
	RecvFields   []string `json:"recvFields,omitempty"`
	Kinds        []Kind   `json:"kinds,omitempty"`
	ArgCount     *int     `json:"argCount,omitempty"`
	ImplicitSelf bool     `json:"implicitSelf,omitempty"`
	LiteralKey   bool     `json:"literalKey,omitempty"`
	File         string   `json:"file"`
	Line         int      `json:"line,omitempty"`
}

type cachedFile struct {
	Size     int64        `json:"size"`
	MTimeMS  float64      `json:"mtimeMs"`
	Hash     string       `json:"hash"`
	Nodes    []NodeV1     `json:"nodes"`
	RawEdges []cachedEdge `json:"rawEdges"`
	Error    string       `json:"error,omitempty"`
	// Limitation replays extractResult.limitation on a cache hit.
	Limitation string `json:"limitation,omitempty"`
}

type extractCache struct {
	Version   int    `json:"version"`
	Extractor string `json:"extractor"`
	// Generation names this file, so a delta written against an earlier one
	// is ignored. Empty in a cache written before deltas existed.
	Generation string                `json:"generation,omitempty"`
	Files      map[string]cachedFile `json:"files"`
}

// extractDelta holds the entries that differ from the extraction cache whose
// Generation is Base, so a refresh after a small edit rewrites only them.
type extractDelta struct {
	Version   int                   `json:"version"`
	Extractor string                `json:"extractor"`
	Base      string                `json:"base"`
	Files     map[string]cachedFile `json:"files"`
	Removed   []string              `json:"removed"`
}

// extractDeltaShare is the share of a build's files a delta may hold before
// the whole extraction cache is rewritten and the delta dropped.
const extractDeltaShare = 4

// extractCacheVersion changes with the on-disk shape of extractCache.
const extractCacheVersion = 2

// sidecarsKept is how many extraction caches, and how many fingerprints, a
// context directory keeps: the one just written and the newest other, so two
// graft versions sharing a checkout do not parse it cold in turn.
const sidecarsKept = 2

// pruneSidecars removes all but the sidecarsKept newest "<prefix>.*.json"
// files of cacheDir (extract-cache.ts pruneSidecars), so an upgrade does not
// leave a file per extractor version behind.
func pruneSidecars(cacheDir, prefix string) {
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return
	}
	type sidecar struct {
		name     string
		modified time.Time
	}
	var sidecars []sidecar
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, prefix+".") || !strings.HasSuffix(name, ".json") {
			continue
		}
		if info, err := entry.Info(); err == nil && info.Mode().IsRegular() {
			sidecars = append(sidecars, sidecar{name: name, modified: info.ModTime()})
		}
	}
	slices.SortFunc(sidecars, func(a, b sidecar) int {
		return cmp.Or(b.modified.Compare(a.modified), strings.Compare(a.name, b.name))
	})
	for _, stale := range sidecars[min(len(sidecars), sidecarsKept):] {
		_ = os.Remove(filepath.Join(cacheDir, stale.name)) // A file left behind only costs disk.
	}
}

// BuildGraph walks root and builds a GraphV1 (graph/build.ts buildGraph).
// opts controls source visibility; an empty Extensions slice uses
// SourceExtensions, so files without a native adapter are reported in
// Unsupported. The graph is partial when Unsupported or Errors is non-empty.
// When opts.OutDir is set, an extractor-specific parse cache is stored in its
// `.cache` directory unless opts.NoCacheWrite is set. Every node starts with a
// pending meaning layer; nothing is carried over from the prior graph.
// A SQL file whose statements cannot be parsed contributes its file node only.
// Persist the returned fingerprints only after Write succeeds.
func BuildGraph(root string, opts sourcefiles.Options) (BuildResult, error) {
	result, _, err := buildGraph(root, opts, nil)
	return result, err
}

// builtFile is what reading one source file gives a build.
type builtFile struct {
	fingerprint FingerprintFile
	unsupported bool  // no native extractor, or an encoding it does not read
	readErr     error // otherwise, why the file could not be read
	reused      bool  // otherwise, prior holds its extraction
	extracted   extractResult
	extractErr  error
}

// buildFile reads file and, unless prior holds the extraction of the same
// content, extracts it. It only reads prior, so files build concurrently.
func buildFile(file sourcefiles.File, prior map[string]cachedFile) builtFile {
	source, readable, readErr := sourcefiles.Read(file.Abs)
	built := builtFile{fingerprint: FingerprintFile{Size: file.Size, MTimeMS: file.MTimeMS}}
	if readErr == nil && readable {
		built.fingerprint.Hash = sourcefiles.Hash(source)
	}
	if !nativeSupported(file.Rel) {
		built.unsupported = true
		return built
	}
	if readErr != nil {
		built.readErr = readErr
		return built
	}
	if !readable {
		built.unsupported = true
		return built
	}
	hash := built.fingerprint.Hash
	cached, ok := prior[file.Rel]
	built.reused = ok && cached.Hash == hash &&
		((cached.Error != "" && len(cached.Nodes) == 0) ||
			(cached.Error == "" && len(cached.Nodes) > 0 &&
				cached.Nodes[0].ID == file.Rel && cached.Nodes[0].Path == file.Rel &&
				cached.Nodes[0].BodyHash == hash && cached.Nodes[0].Kind == Kind("file")))
	if !built.reused {
		built.extracted, built.extractErr = extractFile(file.Rel, source)
	}
	return built
}

// buildGraph is BuildGraph with the parse cache in memory: a nil prior is
// read from disk, and the cache of the files it built is returned.
func buildGraph(root string, opts sourcefiles.Options, prior map[string]cachedFile) (BuildResult, map[string]cachedFile, error) {
	if opts.OnlyDirs == nil && opts.OutDir != "" {
		fingerprintDir := opts.OutDir
		if !filepath.IsAbs(fingerprintDir) {
			fingerprintDir = filepath.Join(root, fingerprintDir)
		}
		fingerprint, err := ReadFingerprint(fingerprintDir, ExtractorID)
		if err != nil {
			if _, graphErr := os.Stat(WiringPath(fingerprintDir)); graphErr == nil {
				return BuildResult{}, nil, fmt.Errorf("read source scope: %w", err)
			}
		}
		if err == nil && fingerprint != nil {
			opts.OnlyDirs = slices.Clone(fingerprint.OnlyDirs)
		}
	}
	extensions := make(map[string]struct{})
	wanted := opts.Extensions
	if len(wanted) == 0 {
		wanted = SourceExtensions()
	}
	for _, extension := range wanted {
		extension = strings.ToLower(strings.TrimSpace(extension))
		if !strings.HasPrefix(extension, ".") {
			extension = "." + extension
		}
		extensions[extension] = struct{}{}
	}
	walk := opts
	walk.Extensions = nil
	repoFiles, err := sourcefiles.Walk(root, walk)
	if err != nil {
		return BuildResult{}, nil, fmt.Errorf("walk source files: %w", err)
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return BuildResult{}, nil, fmt.Errorf("resolve source root: %w", err)
	}
	relFiles := make([]string, 0, len(repoFiles))
	var files []sourcefiles.File
	var modules []goModule
	for _, file := range repoFiles {
		relFiles = append(relFiles, file.Rel)
		if _, ok := extensions[strings.ToLower(path.Ext(file.Rel))]; ok {
			files = append(files, file)
		}
		if path.Base(file.Rel) != "go.mod" {
			continue
		}
		if data, err := os.ReadFile(file.Abs); err == nil {
			if match := goModuleLine.FindSubmatch(data); match != nil {
				modules = append(modules, goModule{module: string(match[1]), dir: path.Dir(file.Rel)})
			}
		}
	}

	seededFrom := ""
	outDir := opts.OutDir
	cachePath := ""
	if outDir != "" {
		if !filepath.IsAbs(outDir) {
			outDir = filepath.Join(root, outDir)
		}
		if !opts.NoReuse && !opts.NoSeed && filepath.Clean(outDir) == filepath.Join(absRoot, "graft") {
			if main, busy, err := seedGraphFromWorktree(absRoot, outDir); err == nil && !busy {
				seededFrom = main
			}
		}
		cachePath = filepath.Join(outDir, ".cache", "extract."+ExtractorID+".json")
	}
	// base is the extraction cache on disk that a delta write is measured against.
	var base extractCache
	if opts.NoReuse {
		prior = nil
	} else if prior == nil && cachePath != "" {
		base = readExtractCache(cachePath)
		prior = base.Files
		if delta, ok := readExtractDelta(extractDeltaPath(cachePath), base.Generation); ok {
			prior = maps.Clone(base.Files)
			maps.Copy(prior, delta.Files)
			for _, rel := range delta.Removed {
				delete(prior, rel)
			}
		}
	}
	current := extractCache{Version: extractCacheVersion, Extractor: ExtractorID, Files: make(map[string]cachedFile, len(files))}
	result := BuildResult{
		SeededFrom:   seededFrom,
		OnlyDirs:     slices.Clone(opts.OnlyDirs),
		Fingerprints: make(map[string]FingerprintFile, len(files)),
		Unsupported:  make([]string, 0),
		Errors:       make([]string, 0),
		Limitations:  make([]string, 0),
	}
	// A cached file usually comes back unchanged, so its counts size the build.
	nodeCount, edgeCount := len(files), 0
	for _, cached := range prior {
		nodeCount += len(cached.Nodes)
		edgeCount += len(cached.RawEdges)
	}
	nodes := make([]NodeV1, 0, nodeCount)
	rawEdges := make([]rawEdge, 0, edgeCount)
	languageSet := make(map[string]struct{})

	// Files are read and parsed independently, so that takes every CPU; the
	// merge below, like OnProgress, keeps the order of the walk.
	builtFiles := make([]builtFile, len(files))
	var progress sync.Mutex
	finished := make([]bool, len(files))
	told := 0 // every file before it is finished and told to OnProgress
	parallel.Do(len(files), func(index int) {
		builtFiles[index] = buildFile(files[index], prior)
		if opts.OnProgress == nil {
			return
		}
		progress.Lock()
		defer progress.Unlock()
		finished[index] = true
		for ; told < len(files) && finished[told]; told++ {
			opts.OnProgress(told, len(files), files[told].Rel)
		}
	})
	for index, file := range files {
		built := builtFiles[index]
		_, label, _ := languageOf(file.Rel)
		if label == "" {
			label, _ = genericLanguageOf(file.Rel)
		}
		if strings.EqualFold(path.Ext(file.Rel), ".sql") {
			label = "sql"
		}
		result.Fingerprints[file.Rel] = built.fingerprint
		if built.unsupported {
			result.Unsupported = append(result.Unsupported, file.Rel)
			continue
		}
		if built.readErr != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("%s: %v", file.Rel, built.readErr))
			continue
		}
		hash := built.fingerprint.Hash
		if built.reused {
			cached := prior[file.Rel]
			cached.Size = file.Size
			cached.MTimeMS = file.MTimeMS
			current.Files[file.Rel] = cached
			result.Reused++
			if cached.Error != "" {
				result.Errors = append(result.Errors, fmt.Sprintf("%s: %s", file.Rel, cached.Error))
				continue
			}
			if cached.Limitation != "" {
				result.Limitations = append(result.Limitations, cached.Limitation)
			}
			nodes = append(nodes, cached.Nodes...)
			for _, edge := range cached.RawEdges {
				rawEdges = append(rawEdges, rawEdge{
					source: edge.Source, relation: edge.Relation, targetID: edge.TargetID,
					specifier: edge.Specifier, name: edge.Name, viaMember: edge.ViaMember,
					recvType: edge.RecvType, recvPackage: edge.RecvPackage, recvFields: edge.RecvFields,
					kinds: edge.Kinds, argCount: edge.ArgCount,
					implicitSelf: edge.ImplicitSelf, literalKey: edge.LiteralKey, file: edge.File, line: edge.Line,
				})
			}
			languageSet[label] = struct{}{}
			continue
		}
		result.Parsed++
		extracted, err := built.extracted, built.extractErr
		entry := cachedFile{
			Size: file.Size, MTimeMS: file.MTimeMS, Hash: hash,
			Nodes: make([]NodeV1, 0), RawEdges: make([]cachedEdge, 0),
		}
		if err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("%s: %v", file.Rel, err))
			entry.Error = err.Error()
			current.Files[file.Rel] = entry
			continue
		}
		entry.Nodes = extracted.nodes
		entry.Limitation = extracted.limitation
		if extracted.limitation != "" {
			result.Limitations = append(result.Limitations, extracted.limitation)
		}
		for _, edge := range extracted.rawEdges {
			entry.RawEdges = append(entry.RawEdges, cachedEdge{
				Source: edge.source, Relation: edge.relation, TargetID: edge.targetID,
				Specifier: edge.specifier, Name: edge.name, ViaMember: edge.viaMember,
				RecvType: edge.recvType, RecvPackage: edge.recvPackage, RecvFields: edge.recvFields,
				Kinds: edge.kinds, ArgCount: edge.argCount,
				ImplicitSelf: edge.implicitSelf, LiteralKey: edge.literalKey, File: edge.file, Line: edge.line,
			})
		}
		current.Files[file.Rel] = entry
		nodes = append(nodes, extracted.nodes...)
		rawEdges = append(rawEdges, extracted.rawEdges...)
		languageSet[extracted.language] = struct{}{}
	}
	if cachePath != "" && !opts.NoCacheWrite {
		if err := writeExtractCache(cachePath, current, base); err != nil {
			return BuildResult{}, nil, err
		}
	}

	edges, unresolved, unresolvedNames := resolveEdges(nodes, rawEdges, modules)
	scopes := applyMinSubstanceGuard(discoverScopes(absRoot, relFiles), nodes)
	result.Graph = GraphV1{
		Meta: GraphMeta{
			Version: 1, NodeCount: len(nodes), EdgeCount: len(edges), Languages: slices.Sorted(maps.Keys(languageSet)),
			Scopes: &scopes, UnresolvedCalls: &unresolved, UnresolvedNames: unresolvedNames,
		},
		Nodes: nodes,
		Edges: edges,
	}
	slices.Sort(result.Unsupported)
	slices.Sort(result.Errors)
	return result, current.Files, nil
}

// extractDeltaPath names the delta beside the extraction cache at cachePath.
func extractDeltaPath(cachePath string) string {
	return filepath.Join(filepath.Dir(cachePath), "extract-delta."+ExtractorID+".json")
}

// readExtractCache reads the extraction cache at cachePath; one that is
// missing, malformed, or from another extractor reads as empty.
func readExtractCache(cachePath string) extractCache {
	var disk extractCache
	data, err := os.ReadFile(cachePath)
	if err != nil || json.Unmarshal(data, &disk) != nil ||
		disk.Version != extractCacheVersion || disk.Extractor != ExtractorID {
		return extractCache{}
	}
	return disk
}

// readExtractDelta reads the delta at deltaPath when it was written against
// the extraction cache of the given generation.
func readExtractDelta(deltaPath, generation string) (extractDelta, bool) {
	if generation == "" {
		return extractDelta{}, false
	}
	var delta extractDelta
	data, err := os.ReadFile(deltaPath)
	if err != nil || json.Unmarshal(data, &delta) != nil || delta.Version != extractCacheVersion ||
		delta.Extractor != ExtractorID || delta.Base != generation {
		return extractDelta{}, false
	}
	return delta, true
}

// writeExtractCache saves current: as a delta against base, the extraction
// cache it was read from, while few entries differ from it, else as a whole
// new cache. A write that fails only costs reuse on the next build.
func writeExtractCache(cachePath string, current, base extractCache) error {
	deltaPath := extractDeltaPath(cachePath)
	if base.Generation != "" {
		delta := extractDelta{
			Version: extractCacheVersion, Extractor: ExtractorID, Base: base.Generation,
			Files: make(map[string]cachedFile), Removed: make([]string, 0),
		}
		for rel, entry := range current.Files {
			// One source hash always extracts the same way, so the stamps decide.
			old, ok := base.Files[rel]
			if !ok || old.Hash != entry.Hash || old.Size != entry.Size || old.MTimeMS != entry.MTimeMS ||
				old.Error != entry.Error || old.Limitation != entry.Limitation {
				delta.Files[rel] = entry
			}
		}
		for rel := range base.Files {
			if _, ok := current.Files[rel]; !ok {
				delta.Removed = append(delta.Removed, rel)
			}
		}
		if (len(delta.Files)+len(delta.Removed))*extractDeltaShare <= len(current.Files) {
			slices.Sort(delta.Removed)
			data, err := json.Marshal(&delta)
			if err != nil {
				return fmt.Errorf("encode graph extraction cache delta: %w", err)
			}
			_ = fsutil.WriteFileAtomic(deltaPath, data, 0o644)
			return nil
		}
	}
	current.Generation = rand.Text()
	data, err := json.Marshal(&current)
	if err != nil {
		return fmt.Errorf("encode graph extraction cache: %w", err)
	}
	if fsutil.WriteFileAtomic(cachePath, data, 0o644) == nil {
		_ = os.Remove(deltaPath) // A delta left behind names the old generation and is ignored.
	}
	pruneSidecars(filepath.Dir(cachePath), "extract")
	pruneSidecars(filepath.Dir(cachePath), "extract-delta")
	return nil
}

// nativeSupported reports whether a native Go adapter extracts file.
func nativeSupported(file string) bool {
	if !slices.Contains(selectedSourceExtensions, strings.ToLower(path.Ext(file))) {
		return false
	}
	if strings.EqualFold(path.Ext(file), ".sql") {
		return true
	}
	if generic, ok := genericLanguageOf(file); ok {
		if _, native := genericNativeGrammars[generic]; native {
			return true
		}
	}
	lang, _, ok := languageOf(file)
	_, native := grammars[lang]
	return ok && native
}
