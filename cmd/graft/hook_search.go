package main

import (
	"cmp"
	jsonv2 "encoding/json/v2"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/h0rn3t/Graft/internal/graph"
)

// hookSearchNudgeLimit caps how often one session is told that a raw search,
// and separately a shell read, had a graft equivalent: the first note carries
// the replacement call, later ones would only repeat it.
const hookSearchNudgeLimit = 1

// hookSearch is a raw code search restated as graft_find_all arguments.
type hookSearch struct {
	Pattern    string `json:"pattern"`
	IgnoreCase bool   `json:"ignore_case,omitzero"`
	Fixed      bool   `json:"fixed,omitzero"`
	In         string `json:"in,omitempty"`
}

// hookSearchNudge returns the note pointing a raw recursive search over this
// repo's indexed code at the graft_find_all call that answers it, or "" when
// the call was no such search, the session has had its share of notes, or the
// host's nudge channel is off.
func hookSearchNudge(input hookInput, root, host string) string {
	if !mcpGraphAvailable(hookContextDir(root)) {
		return ""
	}
	search, ok := hookRawSearch(root, cmp.Or(input.string("cwd"), root), input.string("tool_name"), input.object("tool_input"))
	if !ok {
		return ""
	}
	args, err := jsonv2.Marshal(search)
	if err != nil || !claimHookNudge(root, host, hookSessionID(input), pushNudge, func(session *sessionState) *int { return &session.SearchNudges }) {
		return ""
	}
	return fmt.Sprintf("[graft] That search ran over code graft has indexed. Next time call graft_find_all %s (CLI: graft grep): "+
		"the same regex over every indexed file, each hit under its enclosing symbol. By default it adds the definitions around few hits, "+
		"which saves the next read; source: false lists only the matching lines. For how or where something works, use graft_find_code; for who calls a symbol, "+
		"graft_trace_calls. Raw grep stays right for files graft does not index.", args)
}

// claimHookNudge takes one nudge of channel from the session's allowance,
// which count selects. The allowance is spent only on a nudge that is shown,
// so an off channel leaves it for a later re-audit.
func claimHookNudge(root, host, id, channel string, count func(*sessionState) *int) bool {
	session := readHookSession(root, id)
	if *count(&session) >= hookSearchNudgeLimit || !hookPushAllowed(root, host, id, channel) {
		return false
	}
	allowed := false
	_ = updateHookSession(root, id, func(session *sessionState) bool {
		if *count(session) >= hookSearchNudgeLimit {
			return false
		}
		*count(session)++
		allowed = true
		return true
	})
	return allowed
}

// hookReadNudge returns the note pointing a shell read of an indexed file at
// the graft commands that answer it, or "" when the call was no such read,
// the session has had its share of notes, or the host's channel is off.
func hookReadNudge(input hookInput, root, host string) string {
	command, _ := input.object("tool_input")["command"].(string)
	file := hookShellRead(root, cmp.Or(input.string("cwd"), root), command, hookFileReaders, func() map[string]graph.FingerprintFile { return hookIndexedFiles(root) })
	if file == "" || !claimHookNudge(root, host, hookSessionID(input), pushReadNudge, func(session *sessionState) *int { return &session.ReadNudges }) {
		return ""
	}
	return fmt.Sprintf("[graft] That command read %[1]q, which graft has indexed. Next time run graft skeleton %[1]q for its signatures and spans, "+
		"or graft read <symbol> [--also <symbol>] for whole definitions with their file:line: fewer tokens than the file, and both chain with other "+
		"shell commands in one call. The MCP tools graft_file_api and graft_read_symbol answer the same. Raw reads stay right for files graft does not index.", file)
}

// hookFileReaders are the shell commands that print the files they name;
// grep without recursion searches them, which counts as reading source.
var (
	hookFileReaders  = []string{"cat", "head", "tail", "sed", "nl", "bat", "less"}
	hookSourceShells = append([]string{"grep", "egrep", "fgrep", "rg"}, hookFileReaders...)
)

// hookIndexedFiles is the indexed source of root, keyed by slash-separated
// path, or nil without a graph.
func hookIndexedFiles(root string) map[string]graph.FingerprintFile {
	if fingerprint := graph.ReadFingerprintScope(hookContextDir(root)); fingerprint != nil {
		return fingerprint.Files
	}
	return nil
}

// hookShellRead returns the first file of indexed that one of programs reads
// at the start of one of command's pipelines, or "". indexed is asked for only
// once such a program is found.
func hookShellRead(root, cwd, command string, programs []string, indexed func() map[string]graph.FingerprintFile) string {
	// What follows a heredoc marker is text, not commands.
	command, _, _ = strings.Cut(command, "<<")
	for dir, words := range hookPipelineHeads(cwd, command) {
		if len(words) < 2 || !slices.Contains(programs, filepath.Base(words[0])) {
			continue
		}
		if filepath.Base(words[0]) == "sed" && slices.ContainsFunc(words[1:], func(word string) bool {
			return strings.HasPrefix(word, "-i") || strings.HasPrefix(word, "--in-place")
		}) {
			continue
		}
		for _, word := range words[1:] {
			if !shellAbs(word) {
				word = filepath.Join(dir, word)
			}
			rel, err := filepath.Rel(root, word)
			if err != nil {
				continue
			}
			if _, ok := indexed()[filepath.ToSlash(rel)]; ok {
				return filepath.ToSlash(rel)
			}
		}
	}
	return ""
}

// hookRawSearch restates a Grep call or a shell search over this repo's
// indexed code as graft_find_all arguments.
func hookRawSearch(root, cwd, toolName string, toolInput map[string]any) (hookSearch, bool) {
	var search hookSearch
	ok := false
	switch toolName {
	case "Grep":
		pattern, _ := toolInput["pattern"].(string)
		path, _ := toolInput["path"].(string)
		var paths []string
		if path != "" {
			paths = []string{path}
		}
		search, ok = hookSearchScope(root, cwd, hookSearch{Pattern: pattern, IgnoreCase: toolInput["-i"] == true}, paths)
	case "Bash", "Shell":
		command, _ := toolInput["command"].(string)
		if command == "" {
			command, _ = toolInput["cmd"].(string)
		}
		search, ok = parseHookSearchCommand(root, cwd, command)
	}
	return search, ok && search.Pattern != ""
}

// shellAbs reports whether a path in a shell command is absolute. The shell on
// Windows is a POSIX one, where `/usr` is absolute although it names no drive.
func shellAbs(path string) bool {
	return filepath.IsAbs(path) || strings.HasPrefix(path, "/")
}

// hookSearchScope narrows search to the one directory paths name, resolved
// against cwd, and refuses a search that reaches outside root, into graft's
// own cards, or into a single file.
func hookSearchScope(root, cwd string, search hookSearch, paths []string) (hookSearch, bool) {
	if len(paths) == 0 {
		paths = []string{"."}
	}
	for _, path := range paths {
		// The shell had already expanded the path the search ran on: a
		// variable or a home directory names a place this hook cannot know,
		// and a glob names files of the directory before its first wildcard.
		if strings.HasPrefix(path, "~") || strings.ContainsAny(path, "$`") {
			return hookSearch{}, false
		}
		if wildcard := strings.IndexAny(path, "*?["); wildcard >= 0 {
			path = filepath.Dir(path[:wildcard] + "x")
		}
		if !shellAbs(path) {
			path = filepath.Join(cwd, path)
		}
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return hookSearch{}, false
		}
		if cards, err := filepath.Rel(hookContextDir(root), path); err == nil && cards != ".." && !strings.HasPrefix(cards, ".."+string(filepath.Separator)) {
			return hookSearch{}, false
		}
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			return hookSearch{}, false
		}
		if len(paths) == 1 && rel != "." {
			search.In = filepath.ToSlash(rel)
		}
	}
	return search, true
}

// parseHookSearchCommand finds the recursive grep, git grep, rg, ag or ack
// that starts one of command's pipelines and restates it, following cd
// between commands; a search fed by a pipe filters output rather than code.
func parseHookSearchCommand(root, cwd, command string) (hookSearch, bool) {
	for dir, words := range hookPipelineHeads(cwd, command) {
		if search, ok := parseHookSearchWords(root, dir, words); ok {
			return search, true
		}
	}
	return hookSearch{}, false
}

// hookPipelineHeads yields the words of the first stage of each of command's
// pipelines, without leading assignments and rtk launcher, and the directory
// it runs in, following cd between commands.
func hookPipelineHeads(cwd, command string) iter.Seq2[string, []string] {
	return func(yield func(string, []string) bool) {
		dir := cwd
		var words []string
		piped := false
		// finish ends the words of one pipeline stage; only a first stage
		// reads files rather than another command's output.
		finish := func() bool {
			stage, first := words, !piped
			words = nil
			if !first {
				return true
			}
			if len(stage) == 2 && stage[0] == "cd" {
				if shellAbs(stage[1]) {
					dir = stage[1]
				} else {
					dir = filepath.Join(dir, stage[1])
				}
				return true
			}
			for len(stage) > 0 && shellAssignmentPattern.MatchString(stage[0]) {
				stage = stage[1:]
			}
			stage = stage[rtkPrefixLen(stage):]
			return len(stage) == 0 || yield(dir, stage)
		}
		for _, token := range hookShellTokens(command) {
			if !token.op {
				words = append(words, token.text)
				continue
			}
			if !finish() {
				return
			}
			piped = token.text == "|"
		}
		finish()
	}
}

func parseHookSearchWords(root, dir string, words []string) (hookSearch, bool) {
	program, args := filepath.Base(words[0]), words[1:]
	if program == "git" {
		if len(args) == 0 || args[0] != "grep" {
			return hookSearch{}, false
		}
		program, args = "git grep", args[1:]
	}
	switch program {
	case "grep", "egrep", "fgrep", "git grep", "rg", "ag", "ack":
	default:
		return hookSearch{}, false
	}
	// grep searches its operands alone unless told to recurse; the others
	// walk the tree by default.
	recursive := program != "grep" && program != "egrep" && program != "fgrep"
	basic := program == "grep" || program == "git grep"
	search := hookSearch{Fixed: program == "fgrep"}
	var positional []string
	patternSet := false
	for index := 0; index < len(args); index++ {
		arg := args[index]
		next := func() string {
			if index+1 < len(args) {
				index++
				return args[index]
			}
			return ""
		}
		switch {
		case arg == "--":
			positional = append(positional, args[index+1:]...)
			index = len(args)
		case strings.HasPrefix(arg, "--"):
			name, value, hasValue := strings.Cut(arg[2:], "=")
			switch name {
			case "recursive", "dereference-recursive":
				recursive = true
			case "ignore-case":
				search.IgnoreCase = true
			case "fixed-strings", "literal":
				search.Fixed = true
			case "extended-regexp", "perl-regexp":
				basic = false
			case "regexp":
				if !hasValue {
					value = next()
				}
				search.Pattern, patternSet = value, true
			case "file":
				return hookSearch{}, false
			case "include", "exclude", "exclude-dir", "glob", "type", "type-not", "max-count", "context",
				"after-context", "before-context", "max-depth", "threads", "max-columns":
				if !hasValue {
					next()
				}
			}
		case strings.HasPrefix(arg, "-") && len(arg) > 1:
			for at := 1; at < len(arg); at++ {
				switch flag := arg[at]; {
				case flag == 'r' || flag == 'R':
					recursive = true
				case flag == 'i' || flag == 'y':
					search.IgnoreCase = true
				case flag == 'F' || flag == 'Q':
					search.Fixed = true
				case flag == 'E' || flag == 'P':
					basic = false
				case strings.IndexByte("ABCmefgtTjMdD", flag) >= 0:
					// The flag takes the rest of the cluster or the next word.
					value := arg[at+1:]
					if value == "" {
						value = next()
					}
					switch flag {
					case 'e':
						search.Pattern, patternSet = value, true
					case 'f':
						return hookSearch{}, false
					}
					at = len(arg)
				}
			}
		default:
			positional = append(positional, arg)
		}
	}
	if !patternSet {
		if len(positional) == 0 {
			return hookSearch{}, false
		}
		search.Pattern, positional = positional[0], positional[1:]
	}
	if !recursive {
		return hookSearch{}, false
	}
	if basic && !search.Fixed {
		search.Pattern = hookBasicRegexp(search.Pattern)
	}
	return hookSearchScope(root, dir, search, positional)
}

// hookBasicRegexp rewrites a POSIX basic regular expression, where \| \( \)
// \{ \} \+ \? are operators and the bare characters are literal, in the
// extended syntax graft_find_all reads.
func hookBasicRegexp(pattern string) string {
	const swapped = "|(){}+?"
	var out strings.Builder
	for index := 0; index < len(pattern); index++ {
		char := pattern[index]
		switch {
		case char == '\\' && index+1 < len(pattern):
			index++
			if strings.IndexByte(swapped, pattern[index]) < 0 {
				out.WriteByte(char)
			}
			out.WriteByte(pattern[index])
		case strings.IndexByte(swapped, char) >= 0:
			out.WriteByte('\\')
			out.WriteByte(char)
		default:
			out.WriteByte(char)
		}
	}
	return out.String()
}

type hookShellToken struct {
	text string
	op   bool
}

// hookShellTokens splits a shell command into words and the control
// operators between them (| || && ; & and newlines), honoring quotes and
// backslashes and dropping redirections.
func hookShellTokens(command string) []hookShellToken {
	var tokens []hookShellToken
	var word strings.Builder
	inWord, quoted, skipTarget := false, false, false
	end := func() {
		if !inWord {
			return
		}
		text, wasQuoted := word.String(), quoted
		word.Reset()
		inWord, quoted = false, false
		operator := strings.TrimLeft(text, "0123456789&")
		switch {
		case skipTarget:
			skipTarget = false
		case !wasQuoted && (operator == ">" || operator == ">>" || operator == "<" || operator == ">&"):
			skipTarget = true
		case !wasQuoted && (strings.HasPrefix(operator, ">") || strings.HasPrefix(operator, "<")):
			// A redirection with its target attached, such as 2>/dev/null.
		default:
			tokens = append(tokens, hookShellToken{text: text})
		}
	}
	for index := 0; index < len(command); index++ {
		char := command[index]
		switch {
		case char == '\'':
			inWord, quoted = true, true
			closeAt := strings.IndexByte(command[index+1:], '\'')
			if closeAt < 0 {
				closeAt = len(command) - index - 1
			}
			word.WriteString(command[index+1 : index+1+closeAt])
			index += closeAt + 1
		case char == '"':
			inWord, quoted = true, true
			for index++; index < len(command) && command[index] != '"'; index++ {
				if command[index] == '\\' && index+1 < len(command) && strings.IndexByte("\"\\$`", command[index+1]) >= 0 {
					index++
				}
				word.WriteByte(command[index])
			}
		case char == '\\' && index+1 < len(command):
			inWord = true
			index++
			if command[index] != '\n' {
				word.WriteByte(command[index])
			}
		case char == ' ' || char == '\t':
			end()
		case char == '&' && inWord && strings.HasSuffix(word.String(), ">"):
			word.WriteByte(char)
		case char == '|' || char == '&' || char == ';' || char == '\n':
			end()
			op := string(char)
			if (char == '|' || char == '&') && index+1 < len(command) && command[index+1] == char {
				op += string(char)
				index++
			}
			tokens = append(tokens, hookShellToken{text: op, op: true})
		default:
			inWord = true
			word.WriteByte(char)
		}
	}
	end()
	return tokens
}
