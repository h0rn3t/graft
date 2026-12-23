package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/h0rn3t/Graft/internal/jsonjs"
	"github.com/h0rn3t/Graft/internal/savings"
)

func runStats(opts callersOptions, stdout, stderr io.Writer) int {
	root := opts.root
	if root == "" {
		cwd, err := os.Getwd()
		if err != nil {
			writeDiagnostic(stderr, "✗ failed to resolve working directory: %v\n", err)
			return 1
		}
		root = nearestGraftRoot(cwd, opts.contextDir)
		if root != cwd {
			writeDiagnostic(stderr, "[graft] no graft/ here — answering from %s/graft\n", root)
		}
	}
	id, data, found := savings.LatestSession(root)
	if !found {
		var err error
		if opts.jsonOutput {
			_, err = io.WriteString(stdout, "null\n")
		} else {
			_, err = io.WriteString(stdout, "graft stats: no session recorded yet — use graft in an agent session, then look again.\n")
		}
		if err != nil {
			return 1
		}
		return 0
	}
	raw := data
	if !json.Valid(data) || len(bytes.TrimSpace(data)) == 0 || bytes.TrimSpace(data)[0] != '{' {
		data = []byte(emptySessionJSON)
	}
	var values map[string]json.RawMessage
	if err := json.Unmarshal(data, &values); err != nil {
		return 1
	}
	if opts.jsonOutput {
		// { id, ...session }: a parse failure or a literal null reads as the
		// empty session, as the TypeScript readSession does.
		session, err := jsonjs.Parse(raw)
		if err != nil || session == nil {
			session, _ = jsonjs.Parse([]byte(emptySessionJSON))
		}
		merged := jsonjs.NewObject()
		merged.Set("id", id)
		spread := jsonjs.Spread(session, true)
		for _, key := range spread.Keys() {
			value, _ := spread.Get(key)
			merged.Set(key, value)
		}
		ledger := readPushLedger(root, statsSessionHost(values))
		push := jsonjs.NewObject()
		for _, channel := range pushChannels {
			state, support, untilReaudit := statsPushState(ledger, channel, id)
			entry := jsonjs.NewObject()
			entry.Set("state", state)
			entry.Set("support", support)
			entry.Set("untilReaudit", float64(untilReaudit))
			push.Set(channel, entry)
		}
		merged.Set("push", push)
		hidden, untilReaudit := statsToolCatalog(ledger)
		tools := jsonjs.NewObject()
		tools.Set("hidden", hidden)
		tools.Set("untilReaudit", float64(untilReaudit))
		merged.Set("tools", tools)
		validated, injectable, candidates := statsMicroskills(root)
		facts := jsonjs.NewObject()
		facts.Set("validated", float64(validated))
		facts.Set("injectable", float64(injectable))
		facts.Set("candidates", float64(candidates))
		merged.Set("microskills", facts)
		if _, err := fmt.Fprintln(stdout, jsonjs.Stringify(merged, 2)); err != nil {
			return 1
		}
		return 0
	}
	readNumber := func(key string) float64 {
		var value float64
		_ = json.Unmarshal(values[key], &value)
		return value
	}
	graft, source, saved, injected := readNumber("graftReads"), readNumber("sourceReads"), readNumber("savedTokens"), readNumber("injectedTokens")
	mix := "no retrieval yet"
	if total := graft + source; total != 0 {
		mix = fmt.Sprintf("%.0f%% graft", math.Round(graft/total*100))
	}
	lines := []string{
		"graft stats — session " + id,
		fmt.Sprintf("  graft reads:   %g", graft),
		fmt.Sprintf("  source reads:  %g   (Read / Grep / Glob / shell)", source),
		"  mix:           " + mix,
		"  tokens saved:  ~" + groupedNumber(saved),
		"  injected:      ~" + groupedNumber(injected) + "   (context graft's hooks added)",
		"  net saved:     ~" + groupedNumber(saved-injected),
	}
	if usd, ok := savings.DollarsSaved(saved-injected, readNumber("inputCostMicros"), readNumber("inputTokensBilled")); ok && saved > injected {
		lines = append(lines, "  value saved:   ~"+savings.FormatDollars(usd))
	}
	ledger := readPushLedger(root, statsSessionHost(values))
	labels := map[string]string{
		pushRetrieval: "retrieval", pushOrientation: "orientation", pushSubagentOrientation: "subagents",
		pushNudge: "nudge", pushReadNudge: "read nudge", pushBlast: "blast", pushLoop: "loop", pushMicroskills: "microskills",
	}
	for _, channel := range pushChannels {
		state, support, untilReaudit := statsPushState(ledger, channel, id)
		value := fmt.Sprintf("%s (support %s)", state, jsonjs.FormatNumber(support))
		if state == "off" {
			value = fmt.Sprintf("off (support %s, re-audit in %d new sessions)", jsonjs.FormatNumber(support), untilReaudit)
		}
		lines = append(lines, fmt.Sprintf("  %-18s%s", "push "+labels[channel]+":", value))
	}
	tools := "all listed"
	if hidden, untilReaudit := statsToolCatalog(ledger); len(hidden) > 0 {
		tools = fmt.Sprintf("hidden %s (re-audit in %d starts)", strings.Join(hidden, ", "), untilReaudit)
	}
	lines = append(lines, fmt.Sprintf("  %-18s%s", "tools:", tools))
	validated, injectable, candidates := statsMicroskills(root)
	lines = append(lines, fmt.Sprintf("  %-18s%d validated (%d injectable), %d candidates", "microskills:", validated, injectable, candidates))
	var lastQuery string
	if json.Unmarshal(values["lastQuery"], &lastQuery) == nil && lastQuery != "" {
		lines = append(lines, "  last query:    "+lastQuery)
	}
	if _, err := fmt.Fprintln(stdout, strings.Join(lines, "\n")); err != nil {
		return 1
	}
	return 0
}

// statsSessionHost is the agent host a session recorded, Claude Code when it
// recorded none.
func statsSessionHost(values map[string]json.RawMessage) string {
	var host string
	if json.Unmarshal(values["host"], &host) != nil || host == "" {
		return hookHostClaude
	}
	return host
}

// statsPushState reports whether the ledger's channel is pushed for session
// id: "on", "off", or "re-audit" for a session pushed while support is
// negative, with the support rounded for display and, when off, the new
// sessions left until the next re-audit.
func statsPushState(ledger pushLedger, channel, id string) (state string, support float64, untilReaudit int) {
	counts := ledger.channel(channel)
	support = math.Round(counts.support()*1000) / 1000
	switch {
	case counts.support() >= 0:
		return "on", support, 0
	case slices.Contains(counts.Audit, id):
		return "re-audit", support, 0
	default:
		return "off", support, counts.sessionsUntilReaudit()
	}
}

// statsToolCatalog reports the graft tools the ledger's tool record hides
// from tools/list and, when it hides any, the MCP server starts left until
// the next re-audit start, counting that one.
func statsToolCatalog(ledger pushLedger) (hidden []string, untilReaudit int) {
	hidden = ledger.hidden(mcpToolNames())
	if len(hidden) == 0 {
		return []string{}, 0
	}
	return hidden, pushReauditEvery - ledger.Tools.Starts%pushReauditEvery
}

// emptySessionJSON is the state of a session nothing has been recorded for.
const emptySessionJSON = `{"lastQuery":null,"perAgentQuery":{},"graftReads":0,"sourceReads":0,"savedTokens":0,"injectedPointers":[],"nudges":0}`

func groupedNumber(value float64) string {
	plain := strconv.FormatFloat(math.Abs(value), 'f', 0, 64)
	for i := len(plain) - 3; i > 0; i -= 3 {
		plain = plain[:i] + "," + plain[i:]
	}
	if value <= -0.5 {
		return "-" + plain
	}
	return plain
}

// statsMicroskills counts the repository's validated facts, those of them
// that may be injected, and the candidates.
func statsMicroskills(root string) (validated, injectable, candidates int) {
	for _, fact := range readMicroskills(root) {
		switch fact.Status {
		case microskillValidated:
			validated++
			if fact.injectable() {
				injectable++
			}
		case microskillCandidate:
			candidates++
		}
	}
	return validated, injectable, candidates
}
