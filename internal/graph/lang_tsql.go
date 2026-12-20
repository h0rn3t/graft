package graph

import (
	"iter"
	"path"
	"strings"
)

func isSQLFile(file string) bool {
	ext := path.Ext(file)
	return strings.EqualFold(ext, ".sql") || strings.EqualFold(ext, ".tsql")
}

// sqlBatches recognizes GO [count] only on a line of its own. The lexer
// has already removed comments and protected quoted text. Repetition does
// not introduce new definitions in a static graph.
func sqlBatches(source string, tokens []sqlToken) iter.Seq[[]sqlToken] {
	return func(yield func([]sqlToken) bool) {
		start := 0
		for i := 0; i < len(tokens); i++ {
			t := tokens[i]
			if t.later || !strings.EqualFold(t.text, "GO") {
				continue
			}
			if i > 0 && !strings.Contains(source[tokens[i-1].end:t.start], "\n") {
				continue
			}
			end := i + 1
			for end < len(tokens) && !strings.Contains(source[tokens[end-1].end:tokens[end].start], "\n") {
				if len(tokens[end].text) != 1 || tokens[end].text[0] < '0' || tokens[end].text[0] > '9' {
					break
				}
				end++
			}
			if end < len(tokens) && !strings.Contains(source[tokens[end-1].end:tokens[end].start], "\n") {
				continue
			}
			if start < i && !yield(tokens[start:i]) {
				return
			}
			start = end
			i = end - 1
		}
		if start < len(tokens) {
			yield(tokens[start:])
		}
	}
}

func sqlKeyword(tokens []sqlToken, i int, word string) bool {
	return i < len(tokens) && strings.EqualFold(tokens[i].text, word)
}

// SQL Server module bodies own the rest of the batch. A PostgreSQL
// routine with a quoted body still ends at the outer semicolon.
func sqlModule(tokens []sqlToken) (kind string, nameAt int) {
	if tokens[0].later || !sqlKeyword(tokens, 0, "CREATE") && !sqlKeyword(tokens, 0, "ALTER") {
		return "", 0
	}
	i := 1
	if sqlKeyword(tokens, i, "OR") && sqlKeyword(tokens, i+1, "ALTER") && !tokens[i].later && !tokens[i+1].later {
		i += 2
	}
	if i >= len(tokens) || tokens[i].later {
		return "", 0
	}
	kind = strings.ToUpper(tokens[i].text)
	switch kind {
	case "PROC":
		return kind, i + 1
	case "VIEW":
		if i > 1 || sqlKeyword(tokens, 0, "ALTER") && hasTSQLBody(tokens[i+1:]) {
			return kind, i + 1
		}
	case "TRIGGER":
		_, next := sqlName(tokens, i+1)
		if sqlKeyword(tokens, next, "ON") {
			return kind, i + 1
		}
	case "FUNCTION", "PROCEDURE":
		if hasTSQLBody(tokens[i+1:]) {
			return kind, i + 1
		}
	}
	return "", 0
}

func hasTSQLBody(tokens []sqlToken) bool {
	for i, t := range tokens {
		if t.text == ";" || t.kind == 'd' {
			return false
		}
		if strings.EqualFold(t.text, "AS") && i+1 < len(tokens) && tokens[i+1].kind != 'd' && tokens[i+1].kind != 's' {
			return true
		}
		if strings.EqualFold(t.text, "BEGIN") {
			return !sqlKeyword(tokens, i+1, "ATOMIC")
		}
	}
	return false
}

// sqlDependency returns the name position for a static dependency.
// Variables and parenthesized dynamic calls cannot pass sqlName.
func sqlDependency(tokens []sqlToken, i int) (Relation, int) {
	if tokens[i].kind != 'i' {
		return "", 0
	}
	at := i + 1
	switch strings.ToUpper(tokens[i].text) {
	case "FROM", "JOIN", "REFERENCES":
		return "references", at
	case "EXEC", "EXECUTE":
		if sqlKeyword(tokens, at, "@") && sqlKeyword(tokens, at+2, "=") {
			at += 3
		}
		if !sqlKeyword(tokens, at, "AS") {
			return "calls", at
		}
	case "INSERT", "MERGE", "UPDATE", "DELETE":
		if sqlKeyword(tokens, at, "INTO") {
			at++
		}
		if at < len(tokens) {
			switch strings.ToUpper(tokens[at].text) {
			case "SET", "FROM", "TOP", "ON", "AS", "THEN", "WHEN", "WHERE", "VALUES", "OUTPUT", "SELECT", "DEFAULT", "EXEC", "EXECUTE":
				return "", 0
			}
			return "references", at
		}
	}
	return "", 0
}
