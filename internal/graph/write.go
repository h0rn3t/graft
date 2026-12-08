package graph

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/h0rn3t/Graft/internal/fsutil"
)

const (
	// GraphDir is the hidden graph directory under a context directory.
	GraphDir = ".graph"
	// GraphFile is the persisted wiring graph filename.
	GraphFile = "wiring.json"
)

// WiringPath returns the persisted wiring graph path for a context directory.
func WiringPath(outDir string) string {
	return filepath.Join(outDir, GraphDir, GraphFile)
}

// Read loads a wiring graph from path.
func Read(path string) (*GraphV1, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }() // read-only: nothing to flush
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	// The file streams through the reader and the hash at once; only a file
	// the reader declines is read whole, from the same open file, so the
	// revision names the bytes decoded even if path is replaced meanwhile.
	hash := sha256.New()
	if graph, ok := readGraph(io.TeeReader(file, hash), info.Size()); ok {
		graph.revision = hex.EncodeToString(hash.Sum(nil))
		return graph, nil
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return nil, err
	}
	graph, err := decodeGraph(data)
	if err != nil {
		return nil, err
	}
	if graph == nil {
		return nil, errors.New("null graph")
	}
	graph.revision = graphRevision(data)
	return graph, nil
}

// graphRevision names the content of a persisted graph file.
func graphRevision(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// Write sorts and atomically persists graph under outDir. The serialized copy
// omits body_text, which is stored separately for query-time indexing.
func Write(graph GraphV1, outDir string) (string, error) {
	if _, err := writeSortedGraph(sortedGraph(graph), outDir); err != nil {
		return "", err
	}
	return WiringPath(outDir), nil
}

// sortedGraph returns graph as Write persists it.
func sortedGraph(graph GraphV1) GraphV1 {
	sorted := graph
	sorted.Nodes = sortNodesByID(graph.Nodes)
	for i := range sorted.Nodes {
		sorted.Nodes[i].BodyText = nil
	}
	// Edge endpoints repeat, so each distinct text gets one collation key.
	texts := make([]string, 0, len(graph.Nodes)+2)
	textIndex := make(map[string]int, len(graph.Nodes)+2)
	indexOf := func(text string) int {
		index, ok := textIndex[text]
		if !ok {
			index = len(texts)
			textIndex[text] = index
			texts = append(texts, text)
		}
		return index
	}
	type edgeTexts struct{ source, relation, target int }
	edgeRefs := make([]edgeTexts, len(graph.Edges))
	for i, edge := range graph.Edges {
		edgeRefs[i] = edgeTexts{indexOf(edge.Source), indexOf(string(edge.Relation)), indexOf(edge.Target)}
	}
	keys := localeSortKeys(texts)
	order := localeOrder(len(graph.Edges), func(a, b int) int {
		left, right := edgeRefs[a], edgeRefs[b]
		return cmp.Or(
			bytes.Compare(keys[left.source], keys[right.source]),
			bytes.Compare(keys[left.relation], keys[right.relation]),
			bytes.Compare(keys[left.target], keys[right.target]),
		)
	})
	sorted.Edges = make([]EdgeV1, len(graph.Edges))
	for i, index := range order {
		sorted.Edges[i] = graph.Edges[index]
	}
	return sorted
}

// writeSortedGraph persists a graph sortedGraph returned.
func writeSortedGraph(sorted GraphV1, outDir string) (revision string, err error) {
	// The graph streams into the file and the hash at once, never whole in memory.
	hash := sha256.New()
	var encodeErr error
	err = fsutil.WriteAtomic(WiringPath(outDir), 0o644, func(file io.Writer) error {
		buffered := bufio.NewWriterSize(file, 1<<16) // the encoder flushes in pieces too small for a write each
		w := io.MultiWriter(buffered, hash)
		// json/v2 escapes neither HTML characters nor U+2028/U+2029, matching the
		// JSON.stringify output TypeScript builds write.
		encodeErr = jsonv2.MarshalWrite(w, &sorted, jsontext.WithIndent("  "), jsonv2.Deterministic(true))
		if encodeErr != nil {
			return encodeErr
		}
		if _, err := w.Write([]byte{'\n'}); err != nil {
			return err
		}
		return buffered.Flush()
	})
	if encodeErr != nil {
		return "", fmt.Errorf("encode graph: %w", encodeErr)
	}
	if err != nil {
		return "", fmt.Errorf("write graph: %w", err)
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// sortNodesByID returns a copy of nodes in localeCompare order of their ids;
// nodes with equal ids keep their input order.
func sortNodesByID(nodes []NodeV1) []NodeV1 {
	ids := make([]string, len(nodes))
	for i, node := range nodes {
		ids[i] = node.ID
	}
	keys := localeSortKeys(ids)
	order := localeOrder(len(nodes), func(a, b int) int { return bytes.Compare(keys[a], keys[b]) })
	sorted := make([]NodeV1, len(nodes))
	for i, index := range order {
		sorted[i] = nodes[index]
	}
	return sorted
}
