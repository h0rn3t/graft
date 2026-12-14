package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"unicode"

	"github.com/h0rn3t/Graft/internal/graph"
)

// Pick evidence in source order after scoring distinct terms. Repetition in
// argument lists contributes once per window. The second window must explain
// an operation absent from the first.
func questionWindow(lines []string, from int, query, pointer string) string {
	if len(lines) <= 8 {
		return strings.Join(lines, "\n")
	}
	matches, weights := questionTerms(lines, query)
	type window struct{ lo, hi int }
	var chosen []window
	used := map[string]bool{}
	for pass := range 2 {
		best, score := 1, 0
		for i := 1; i < len(lines); i++ {
			if len(matches[i]) == 0 || strings.HasPrefix(strings.TrimSpace(lines[i]), "//") {
				continue
			}
			points := windowScore(lines, matches, weights, used, i)
			if points > score {
				score, best = points, i
			}
		}
		if pass == 0 && score == 0 {
			return compactAskSource(lines, from, query, pointer)
		}
		if pass == 1 && (score < 6 || !strings.Contains(lines[best], "(")) {
			break
		}
		lo := max(1, min(best-2, len(lines)-7))
		hi := min(lo+7, len(lines))
		if strings.Contains(pointer, ".go:L") {
			lo, hi = goEvidence(lines, best, lo, hi)
		}
		chosen = append(chosen, window{lo, hi})
		for _, group := range matches[lo:hi] {
			for _, term := range group {
				used[term] = true
			}
		}
		if len(used) == len(weights) {
			break
		}
	}
	if len(chosen) == 2 && chosen[0].lo > chosen[1].lo {
		slices.Reverse(chosen)
	}
	var out strings.Builder
	fmt.Fprintf(&out, "L%d: %s\n", from, lines[0])
	next := 1
	for _, w := range chosen {
		if w.lo > next {
			out.WriteString("…\n")
		}
		for i := max(next, w.lo); i < w.hi; i++ {
			fmt.Fprintf(&out, "L%d: %s\n", from+i, lines[i])
		}
		next = max(next, w.hi)
	}
	fmt.Fprintf(&out, "… (excerpt; full definition at %s; rerun with --full)", pointer)
	return out.String()
}

func questionTerms(lines []string, query string) ([][]string, map[string]int) {
	terms := strings.FieldsFunc(strings.ToLower(query), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' })
	weights := map[string]int{}
	for _, term := range terms {
		term = graph.AskFold(term)
		if len(term) >= 3 && !slices.Contains([]string{"how", "does", "the", "before", "after", "what", "where", "and", "with", "for"}, term) {
			weights[term] = 0
			if len(weights) == 24 {
				break
			}
		}
	}
	matches := make([][]string, len(lines))
	for i, line := range lines {
		if i == 0 {
			continue
		}
		lower, _, _ := strings.Cut(strings.ToLower(line), `"`)
		for term := range weights {
			if strings.Contains(lower, term) {
				matches[i] = append(matches[i], term)
				weights[term]++
			}
		}
	}
	return matches, weights
}

func windowScore(lines []string, matches [][]string, weights map[string]int, used map[string]bool, i int) int {
	points := 0
	centerTerms := 0
	found := map[string]bool{}
	for j := max(1, i-2); j < min(i+3, len(lines)); j++ {
		for _, term := range matches[j] {
			if used[term] {
				continue
			}
			weight := 1 + 12/(1+weights[term])
			if !found[term] {
				points += weight
				found[term] = true
			}
			if j == i {
				centerTerms++
				points += weight
				if head, _, call := strings.Cut(strings.ToLower(lines[i]), "("); call && strings.Contains(head, term) {
					points += weight
					if strings.HasSuffix(head, term) {
						points += 10
					}
				}
			}
		}
	}
	// Prefer one statement connecting several query concepts.
	if centerTerms > 1 && strings.Contains(lines[i], "(") && strings.Contains(lines[i], "=") {
		points += 12
	}
	return points
}

// Include a complete short Go statement and its guard when possible.
// Oversized or incomplete fragments keep their lexical window.
func goEvidence(lines []string, best, lo, hi int) (int, int) {
	if len(lines) > 500 {
		return lo, hi
	}
	fs := token.NewFileSet()
	file, err := parser.ParseFile(fs, "", "package p\n"+strings.Join(lines, "\n"), parser.SkipObjectResolution)
	if err != nil {
		return lo, hi
	}
	ast.Inspect(file, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		a, b := fs.Position(n.Pos()).Line-2, fs.Position(n.End()).Line-1
		if best < a || best >= b {
			return false
		}
		if _, ok := n.(ast.Stmt); ok && a > 0 && b-a <= 12 {
			lo, hi = min(lo, a), max(hi, b)
			return false
		}
		return true
	})
	return lo, hi
}
