package graph

import (
	"reflect"
	"slices"
)

// containsEdge reports whether edges holds want, whatever other lines the
// edge stands for: a check that an edge is absent must not pass on those.
func containsEdge(edges []EdgeV1, want EdgeV1) bool {
	want.MoreLines = nil
	return slices.ContainsFunc(edges, func(edge EdgeV1) bool {
		edge.MoreLines = nil
		return reflect.DeepEqual(edge, want)
	})
}
