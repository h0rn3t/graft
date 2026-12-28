package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/h0rn3t/Graft/internal/graph"
	"github.com/h0rn3t/Graft/internal/hosts"
	"github.com/h0rn3t/Graft/internal/jsonjs"
	"github.com/h0rn3t/Graft/internal/savings"
	"github.com/h0rn3t/Graft/internal/upkeep"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type mcpToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	// AlwaysLoad asks Claude Code to keep the tool in context from the first
	// turn instead of behind a tool search, since the search step is what
	// makes a model settle for the grep it already has.
	AlwaysLoad bool `json:"-"`
}

func (definition mcpToolDefinition) tool() *mcp.Tool {
	tool := &mcp.Tool{Name: definition.Name, Description: definition.Description, InputSchema: definition.InputSchema}
	if definition.AlwaysLoad {
		tool.Meta = mcp.Meta{"anthropic/alwaysLoad": true}
	}
	return tool
}

var mcpAliases = map[string]string{
	"graft_ask":      "graft_find_code",
	"graft_grep":     "graft_find_all",
	"graft_callers":  "graft_trace_calls",
	"graft_skeleton": "graft_file_api",
	"graft_map":      "graft_repo_map",
	"graft_check":    "graft_check_freshness",
}

var mcpSeenSchema = map[string]any{"type": "array", "maxItems": 256, "items": map[string]any{"type": "string"}, "description": "[] gets refs, reuse to omit unchanged"}
var mcpAlsoSchema = map[string]any{"type": "array", "maxItems": 7, "items": map[string]any{"type": "string"}}
var mcpBudgetSchema = map[string]any{"type": "integer", "minimum": 128, "maximum": mcpBudgetCeiling, "description": "estimated tokens, default 2000"}

var mcpTools = []mcpToolDefinition{
	{
		Name:        "graft_find_code",
		Description: "Discover unknown code by question. Expand truncated hits with graft_read_symbol.",
		AlwaysLoad:  true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query":  map[string]any{"type": "string", "description": "question"},
				"limit":  map[string]any{"type": "number", "description": "max ranked matches (default 5)"},
				"full":   map[string]any{"type": "boolean", "description": "inline every hit whole, cutting the lowest-ranked to fit the budget"},
				"budget": mcpBudgetSchema,
				"intent": map[string]any{"type": "string", "enum": []string{"lookup", "edit"}, "description": "omit for questions; edit, before changing the code, adds callers, dependencies and tests"},
				"seen":   mcpSeenSchema,
				"in":     map[string]any{"type": "string", "description": "only nodes under this path prefix"},
			},
			"required": []string{"query"},
		},
	},
	{
		Name:        "graft_file_api",
		Description: "File signatures and spans. Use also for related files, compact to skip fields and docs.",
		AlwaysLoad:  true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"also":   mcpAlsoSchema,
				"budget": mcpBudgetSchema,
				"seen":   mcpSeenSchema,
				"view":   map[string]any{"type": "string", "enum": []string{"compact", "full"}},
				"file":   map[string]any{"type": "string", "description": "relative path or unique basename"},
			},
			"required": []string{"file"},
		},
	},
	{
		Name:        "graft_check_freshness",
		Description: "Report whether the committed graph is in sync with the code (drift check).",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
	},
	{
		Name:        "graft_trace_calls",
		Description: "Trace callers or callees. Use depth all before multi-file refactors. Batch related roots with also, or use to for a single shortest path.",
		AlwaysLoad:  true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"symbol":    map[string]any{"type": "string", "description": "name, Class.method or pkg.Fn; a file path works too"},
				"also":      mcpAlsoSchema,
				"budget":    mcpBudgetSchema,
				"seen":      mcpSeenSchema,
				"direction": map[string]any{"type": "string", "enum": []string{"in", "out"}, "description": "\"in\" (default) callers, \"out\" callees"},
				"depth":     map[string]any{"description": "default 1 or 10 with to; all for full closure"},
				"in":        map[string]any{"type": "string", "description": "path prefix"},
				"to":        map[string]any{"type": "string", "description": "shortest path target"},
			},
			"required": []string{"symbol"},
		},
	},
	{
		Name:        "graft_find_all",
		Description: "Use instead of grep or rg on this repo's code: regex over the indexed files, hits grouped by enclosing symbol and ranked by coupling (incoming edges). Answers stop near 2000 tokens and name the files holding the rest, tests and copies included; narrow with in: one of them rather than widening the pattern.",
		AlwaysLoad:  true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pattern":     map[string]any{"type": "string", "description": "regex pattern (or literal string with fixed: true)"},
				"in":          map[string]any{"type": "string", "description": "only files under this path prefix, e.g. server/src"},
				"ignore_case": map[string]any{"type": "boolean", "description": "case-insensitive match"},
				"fixed":       map[string]any{"type": "boolean", "description": "treat pattern as a literal string, not a regex"},
				"source":      map[string]any{"type": "boolean", "description": "default true inlines the definitions around few hits; false lists matching lines only, far fewer tokens"},
			},
			"required": []string{"pattern"},
		},
	},
	{
		Name:        "graft_repo_map",
		Description: "Token-budgeted repo orientation — directory clusters, per-directory hubs, and global hotspots computed purely from the wiring graph ($0, no LLM). Use this to get oriented in an unfamiliar repo before diving into files.",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"max_dirs": map[string]any{"type": "number", "description": "max directory entries shown, rest counted into dropped (default 16)"}},
		},
	},
	{
		Name:        "graft_read_symbol",
		Description: "Read known symbols directly with source, span and hash. Use also for up to 8 related definitions sharing one budget without callees. Large definitions return an outline or head.",
		AlwaysLoad:  true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"symbol":          map[string]any{"type": "string", "description": "exact name, node ID, path::name, path:20-60 for lines, or pkg.Name of an imported Go package (child prefix in a workspace)"},
				"also":            mcpAlsoSchema,
				"seen":            mcpSeenSchema,
				"history":         map[string]any{"type": "string", "maxLength": 64, "description": "Start with new, then pass the latest history handle to skip retained source. Restart after compaction. Excludes seen."},
				"include_callees": map[string]any{"type": "string", "enum": []string{"none", "signatures", "auto", "source"}, "description": "single reads only, default signatures; auto limits helper bodies to 25%"},
				"budget":          mcpBudgetSchema,
			},
			"required": []string{"symbol"},
		},
	},
}

const mcpInstructionsText = `This repo is indexed by graft: a prebuilt graph of every symbol, its file:line
span, and who calls what. Use these tools instead of grep, rg, find or reading
source files; one call usually replaces several.

**If these tools are deferred (names shown, schemas withheld), load them all in ONE lookup:** ToolSearch "select:mcp__graft__graft_read_symbol,mcp__graft__graft_find_code,mcp__graft__graft_find_all,mcp__graft__graft_trace_calls,mcp__graft__graft_file_api,mcp__graft__graft_repo_map".

- Known symbols: graft_read_symbol, several in one call with also: [...]. Do not search for them first.
- Unknown location: graft_find_code; in: when the path is known.
- Known file: graft_file_api, view: compact if large. Every occurrence: graft_find_all, source: false for a plain list of matches. Callers, callees, blast radius: graft_trace_calls. Orientation: graft_repo_map.

Use returned source as evidence without re-reading it; read truncated hits together in one graft_read_symbol call (also: [...]). Results reflect uncommitted edits.`

// runMCP serves the retrieval tools over newline-delimited JSON-RPC 2.0 until
// stdin ends or ctx is done.
func runMCP(ctx context.Context, opts callersOptions, stdin io.Reader, stdout, stderr io.Writer) int {
	root, contextDir, err := resolvePaths(opts, queryPathRules, stderr)
	if err != nil {
		writeDiagnostic(stderr, "✗ %v\n", err)
		return 1
	}

	version := currentVersion()
	lines := mcpUpkeepLines(ctx, root, contextDir, version)
	for _, line := range lines {
		writeDiagnostic(stderr, "%s\n", line)
	}
	cache := new(queryCache)
	// GOMEMLIMIT is the user's own choice of limit, which the runtime has applied.
	if os.Getenv("GOMEMLIMIT") == "" {
		cache.memoryLimit = mcpMemoryLimit
	}
	server := newMCPServerWith(opts, root, contextDir, version, mcpInstructionsFrom(lines), cache)
	err = server.Run(ctx, &mcpTransport{reader: stdin, writer: stdout})
	// A refresh writes the graph's files after answering; finish them first.
	cache.memo.Wait()
	if err != nil && !errors.Is(err, io.EOF) && ctx.Err() == nil {
		writeDiagnostic(stderr, "✗ %v\n", err)
		return 1
	}
	return 0
}

func newMCPServer(ctx context.Context, opts callersOptions, root, contextDir string) *mcp.Server {
	version := currentVersion()
	return newMCPServerWith(opts, root, contextDir, version, mcpStartupInstructions(ctx, root, contextDir, version), new(queryCache))
}

func newMCPServerWith(opts callersOptions, root, contextDir, version, instructions string, cache *queryCache) *mcp.Server {
	server := mcp.NewServer(
		&mcp.Implementation{Name: "graft", Version: version},
		&mcp.ServerOptions{
			Instructions: instructions,
			Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
		},
	)
	for _, definition := range mcpTools {
		server.AddTool(
			definition.tool(),
			func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				args := mcpToolArguments(request.Params.Arguments)
				result := mcpCallWithCache(ctx, root, contextDir, opts.contextDir, request.Params.Name, args, cache)
				return mcpSDKResult(result), nil
			},
		)
	}
	// The client's host, from initialize, picks the tool record that decides
	// which tools the first tools/list hides; later lists repeat that set.
	var clientHost atomic.Pointer[string]
	var decideHidden sync.Once
	var hidden []string
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
			switch method {
			case "initialize":
				if params, ok := request.GetParams().(*mcp.InitializeParams); ok && params.ClientInfo != nil &&
					strings.Contains(strings.ToLower(params.ClientInfo.Name), "claude") {
					clientHost.Store(new(hookHostClaude))
				}
				result, err := next(ctx, method, request)
				if err != nil {
					return result, err
				}
				if initialized, ok := result.(*mcp.InitializeResult); ok {
					protocol := "2024-11-05"
					if params, ok := request.GetParams().(*mcp.InitializeParams); ok && params.ProtocolVersion != "" {
						protocol = params.ProtocolVersion
					}
					initialized.ProtocolVersion = protocol
					initialized.Capabilities = &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}}
					initialized.Instructions = instructions
					initialized.ServerInfo = &mcp.Implementation{Name: "graft", Version: version}
				}
				return result, nil
			case "tools/list":
				if opts.contextDir == "" && !mcpGraphAvailable(contextDir) {
					return &mcp.ListToolsResult{Tools: []*mcp.Tool{}}, nil
				}
				decideHidden.Do(func() {
					if host := clientHost.Load(); host != nil {
						hidden = mcpHiddenTools(root, *host)
					}
				})
				tools := make([]*mcp.Tool, 0, len(mcpTools))
				for _, definition := range mcpTools {
					if !slices.Contains(hidden, definition.Name) {
						tools = append(tools, definition.tool())
					}
				}
				return &mcp.ListToolsResult{Tools: tools}, nil
			case "tools/call":
				call, ok := request.(*mcp.CallToolRequest)
				if !ok {
					return next(ctx, method, request)
				}
				args := mcpToolArguments(call.Params.Arguments)
				result := mcpCallWithCache(ctx, root, contextDir, opts.contextDir, call.Params.Name, args, cache)
				return mcpSDKResult(result), nil
			default:
				return next(ctx, method, request)
			}
		}
	})
	return server
}

// mcpToolNames lists the catalog's tool names in tools/list order.
func mcpToolNames() []string {
	names := make([]string, 0, len(mcpTools))
	for _, definition := range mcpTools {
		names = append(names, definition.Name)
	}
	return names
}

// mcpHiddenTools decides, for one MCP server start of host, which tools its
// tools/list omits: those the repository's tool record hides, except at every
// pushReauditEvery-th start while something is hidden, which lists them all.
// Any ledger failure lists every tool.
func mcpHiddenTools(root, host string) []string {
	var hidden []string
	err := updatePushLedger(root, host, func(ledger *pushLedger) bool {
		hidden = ledger.hidden(mcpToolNames())
		if len(hidden) == 0 {
			if ledger.Tools == nil || ledger.Tools.Starts == 0 {
				return false
			}
			ledger.Tools.Starts = 0
			return true
		}
		ledger.Tools.Starts++
		if ledger.Tools.Starts%pushReauditEvery == 0 {
			hidden = nil
		}
		return true
	})
	if err != nil {
		return nil
	}
	return hidden
}

func mcpStartupInstructions(ctx context.Context, root, contextDir, current string) string {
	return mcpInstructionsFrom(mcpUpkeepLines(ctx, root, contextDir, current))
}

func mcpInstructionsFrom(lines []string) string {
	if len(lines) == 0 {
		return mcpInstructionsText
	}
	return strings.Join(lines, "\n") + "\n\n" + mcpInstructionsText
}

// mcpUpkeepLines runs the boot-time upkeep and returns the lines worth showing.
// The stamp lives under GRAFT_DIR or <root>/graft, as the TypeScript cacheDir
// resolves it, whatever --dir the server was given.
func mcpUpkeepLines(ctx context.Context, root, _, current string) []string {
	now := time.Now()
	home := homeDir()
	env := hosts.Env{Home: home, Binary: executablePath(), Launch: hosts.ServerEntry()}
	lines := make([]string, 0, 2)
	if note := upkeep.ReconcileWiring(root, "", current, now,
		func(repo string) ([]string, error) { return upkeep.WiredHostIDs(repo), nil },
		func(repo string, ids []string, options upkeep.WiringOptions) error {
			return upkeep.RewriteWiring(ctx, repo, ids, options, env)
		},
	); note != "" {
		lines = append(lines, note)
	}
	return lines
}

func mcpToolArguments(raw json.RawMessage) map[string]any {
	args := make(map[string]any)
	if len(bytes.TrimSpace(raw)) == 0 {
		return args
	}
	if err := json.Unmarshal(raw, &args); err != nil || args == nil {
		return make(map[string]any)
	}
	return args
}

func mcpSDKResult(result mcpResult) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: result.text}},
		IsError: result.isError,
	}
}

func normalizeMCPResponse(data []byte) []byte {
	original := data
	var response map[string]json.RawMessage
	if err := json.Unmarshal(data, &response); err != nil {
		return data
	}
	resultData, ok := response["result"]
	if !ok {
		return data
	}
	var result map[string]json.RawMessage
	if err := json.Unmarshal(resultData, &result); err != nil {
		return data
	}
	if _, ok := result["content"]; ok {
		if _, ok := result["isError"]; !ok {
			result["isError"] = json.RawMessage("false")
		}
	}
	delete(result, "ttlMs")
	delete(result, "cacheScope")
	resultData, err := jsonjs.Marshal(result, "")
	if err != nil {
		return data
	}
	response["result"] = resultData
	data, err = jsonjs.Marshal(response, "")
	if err != nil {
		return original
	}
	return data
}

// mcpMaxLine caps one NDJSON message. No client request comes near it, so a
// longer line is answered with a parse error and skipped instead of ending
// the session.
const mcpMaxLine = 64 << 20

type mcpTransport struct {
	reader io.Reader
	writer io.Writer
	// maxLine overrides mcpMaxLine when positive.
	maxLine int
}

// Connect opens the NDJSON connection used by the MCP server.
func (t *mcpTransport) Connect(context.Context) (mcp.Connection, error) {
	maxLine := t.maxLine
	if maxLine <= 0 {
		maxLine = mcpMaxLine
	}
	return &mcpConnection{lines: bufio.NewReader(t.reader), maxLine: maxLine, reader: t.reader, writer: t.writer}, nil
}

type mcpConnection struct {
	lines        *bufio.Reader
	maxLine      int
	reader       io.Reader
	writer       io.Writer
	mu           sync.Mutex
	outstanding  sync.WaitGroup
	pending      jsonrpc.Message
	bootstrapped bool
}

// SessionID is empty because this transport does not support resumable sessions.
func (c *mcpConnection) SessionID() string { return "" }

// Read decodes the next JSON-RPC message from the NDJSON stream.
//
// Malformed lines and unsupported requests are answered through the writer and skipped.
func (c *mcpConnection) Read(ctx context.Context) (jsonrpc.Message, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}
	if c.pending != nil {
		message := c.pending
		c.pending = nil
		c.trackRequest(message)
		return message, nil
	}
	for {
		raw, oversize, err := c.readLine()
		if errors.Is(err, io.EOF) {
			c.outstanding.Wait()
			return nil, io.EOF
		}
		if err != nil {
			return nil, err
		}
		line := bytes.TrimSpace(raw)
		if len(line) == 0 && !oversize {
			continue
		}
		message, err := jsonrpc.DecodeMessage(line)
		if oversize || err != nil {
			_ = c.writeValue(map[string]any{
				"jsonrpc": "2.0",
				"id":      nil,
				"error":   map[string]any{"code": -32700, "message": "parse error"},
			})
			continue
		}
		if request, ok := message.(*jsonrpc.Request); ok {
			switch request.Method {
			case "initialize", "notifications/initialized", "notifications/cancelled", "ping", "tools/list", "tools/call":
			default:
				if request.ID.IsValid() {
					_ = c.writeValue(map[string]any{
						"jsonrpc": "2.0",
						"id":      request.ID.Raw(),
						"error":   map[string]any{"code": -32601, "message": "method not found: " + request.Method},
					})
				}
				continue
			}
			if !c.bootstrapped && (request.Method == "notifications/initialized" || request.Method == "notifications/cancelled") {
				continue
			}
			if !c.bootstrapped && request.Method != "initialize" {
				c.bootstrapped = true
				c.pending = message
				bootstrapID, err := jsonrpc.MakeID("graft-bootstrap")
				if err != nil {
					return nil, err
				}
				message = &jsonrpc.Request{
					ID:     bootstrapID,
					Method: "initialize",
					Params: json.RawMessage(`{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"graft","version":"0"}}`),
				}
				c.trackRequest(message)
				return message, nil
			}
		}
		c.trackRequest(message)
		return message, nil
	}
}

// readLine returns the next line, newline included, reporting oversize for a
// line longer than maxLine, whose bytes are skipped rather than buffered. A
// last line without a newline is returned before io.EOF.
func (c *mcpConnection) readLine() (line []byte, oversize bool, err error) {
	for {
		chunk, err := c.lines.ReadSlice('\n')
		if !oversize && len(line)+len(chunk) > c.maxLine+1 {
			oversize, line = true, nil
		}
		if !oversize {
			line = append(line, chunk...)
		}
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF) && (len(line) > 0 || oversize):
			return line, oversize, nil
		default:
			return line, oversize, err
		}
	}
}

// Write encodes a normalized JSON-RPC message as one NDJSON line.
func (c *mcpConnection) Write(ctx context.Context, message jsonrpc.Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if response, ok := message.(*jsonrpc.Response); ok {
		if response.ID.IsValid() {
			defer c.outstanding.Done()
		}
		if id, ok := response.ID.Raw().(string); ok && id == "graft-bootstrap" {
			return nil
		}
	}
	data, err := jsonrpc.EncodeMessage(message)
	if err != nil {
		return fmt.Errorf("encode MCP message: %w", err)
	}
	data = normalizeMCPResponse(data)
	data = append(data, '\n')
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err = c.writer.Write(data)
	return err
}

func (c *mcpConnection) trackRequest(message jsonrpc.Message) {
	request, ok := message.(*jsonrpc.Request)
	if ok && request.ID.IsValid() {
		c.outstanding.Add(1)
	}
}

// Close closes the input reader when it supports io.Closer.
func (c *mcpConnection) Close() error {
	if closer, ok := c.reader.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

func (c *mcpConnection) writeValue(value any) error {
	data, err := jsonjs.Marshal(value, "")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err = c.writer.Write(data)
	return err
}

// mcpResultCeiling caps the characters, in UTF-16 code units, of one tool
// answer. Past a threshold Claude Code writes a result to a file and shows a
// 2,000-character preview, and the agent spends a round reading it back: 50,000
// characters in 2.1.296, lowered per tool by a remote setting, and codegraph saw
// a 35,000-character answer go to a file.
const mcpResultCeiling = 25_000

// mcpBudgetCeiling is the largest budget graft_find_code and graft_read_symbol
// spend, in estimated tokens of four characters: an answer at it stays under
// mcpResultCeiling with room for the notes around it.
const mcpBudgetCeiling = 6_000

// mcpGrepBudget caps the bytes of hit groups in one graft_find_all answer,
// about the 2000 tokens the other tools default to. A result stays in the
// agent's context for every later round, so a broad pattern's tail costs far
// more than one narrower follow-up; grepRemainderNote says where that tail is.
const mcpGrepBudget = 8_000

// mcpGrepSourceBudget caps a narrow graft_find_all answer that shows the
// source around its hits. Two definitions an agent reads together, such as a
// 149-line function and the 57-line one it calls, fit in it where they do not
// in mcpGrepBudget, and the agent's next round would read the one left out.
const mcpGrepSourceBudget = 10_000

type mcpResult struct {
	incomplete bool
	missing    bool
	text       string
	// isError marks a malformed request or a fault. An expected miss — no
	// graph yet, a name the graph does not hold, a budget too small — is an
	// answer that says what to try next: after one or two error results an
	// agent stops calling the server for the rest of its session.
	isError bool
	// thrown marks a failure the TypeScript tool raises as an exception; its
	// catch answers with the message alone, dropping any refresh note.
	thrown bool
}

// mcpCall answers one tools/call without retaining query snapshots.
// The server uses mcpCallWithCache with its own synchronized cache.
// mcpPanicTraceBytes is how much of the stack a contained panic reports: the
// frames that raised it come first.
const mcpPanicTraceBytes = 3000

func mcpCall(ctx context.Context, root, contextDir, dirOverride, requestedName string, args map[string]any) mcpResult {
	return mcpCallWithCache(ctx, root, contextDir, dirOverride, requestedName, args, nil)
}

func mcpCallWithCache(ctx context.Context, root, contextDir, dirOverride, requestedName string, args map[string]any, cache *queryCache) (result mcpResult) {
	// Deferred first, so it runs last and also bounds the refresh note.
	defer func() { result.text = fitMCPText(result.text, mcpResultCeiling) }()
	// A bug under one call must not end the server, and with it every graft
	// tool of the session; the trace is what a report of the bug needs.
	defer func() {
		if value := recover(); value != nil {
			trace := debug.Stack()
			result = mcpResult{
				text: fmt.Sprintf("%s failed inside graft: %v\nThis is a bug in graft; the server keeps running. Trace:\n%s",
					requestedName, value, trace[:min(len(trace), mcpPanicTraceBytes)]),
				isError: true, thrown: true,
			}
		}
	}()
	name := mcpAliases[requestedName]
	if name == "" {
		name = requestedName
	}
	known := name == "graft_find_code" || name == "graft_file_api" || name == "graft_check_freshness" ||
		name == "graft_trace_calls" || name == "graft_find_all" || name == "graft_repo_map" || name == "graft_read_symbol"
	if !known {
		return mcpResult{text: "unknown tool: " + requestedName, isError: true}
	}
	cache.tuneMemoryLimit()
	var askOpts callersOptions
	var readSymbols []string
	if name == "graft_find_code" || name == "graft_read_symbol" || name == "graft_file_api" || name == "graft_trace_calls" {
		var err error
		askOpts, err = mcpAskOptions(args)
		if err != nil {
			return mcpResult{isError: true, text: err.Error()}
		}
		askOpts.root = root
		if name == "graft_find_code" {
			if mcpString(args["query"]) == "" {
				return mcpResult{text: "graft_find_code requires a query", isError: true}
			}
		} else {
			key := "symbol"
			if name == "graft_file_api" || (name == "graft_trace_calls" && mcpString(args["symbol"]) == "") {
				key = "file"
			}
			primary, ok := args[key].(string)
			if !ok || strings.TrimSpace(primary) == "" {
				if name == "graft_trace_calls" {
					key = "symbol"
				}
				return mcpResult{text: name + " requires a " + key, isError: true}
			}
			if value, exists := args["also"]; exists {
				also, ok := value.([]any)
				if !ok {
					return mcpResult{text: "also must be an array of symbol names or file paths", isError: true}
				}
				if len(also) > 7 {
					return mcpResult{text: "request between 1 and 8 selectors", isError: true}
				}
				if len(also) > 0 {
					readSymbols = []string{primary}
				}
				for _, v := range also {
					selector, ok := v.(string)
					if !ok || strings.TrimSpace(selector) == "" {
						return mcpResult{text: "also must be an array of symbol names or file paths without empty strings", isError: true}
					}
					readSymbols = append(readSymbols, selector)
				}
			}
			if value, exists := args["history"]; exists {
				handle, ok := value.(string)
				if name != "graft_read_symbol" || !ok || handle == "" || len(handle) > 64 || askOpts.references || cache == nil {
					return mcpResult{text: "history requires a read with a nonempty handle up to 64 bytes and no seen", isError: true}
				}
				askOpts.history = cache.reads.fork(handle)
				askOpts.seen = askOpts.history.refs
			}
			if value, exists := args["include_callees"]; exists {
				mode, _ := value.(string)
				if name != "graft_read_symbol" || !validCalleeMode(mode) {
					return mcpResult{text: "include_callees requires a read and none, signatures, auto or source", isError: true}
				}
				// A batch never carries callees. Refusing the combination cost
				// agents a whole round, so the mode is ignored instead.
				if len(readSymbols) == 0 {
					askOpts.calleeMode = mode
				}
			}
			if name == "graft_file_api" {
				if view, ok := args["view"]; ok && view != "compact" && view != "full" {
					return mcpResult{text: "view must be compact or full", isError: true}
				}
			}
			if name == "graft_trace_calls" && len(readSymbols) > 0 && (args["to"] != nil || args["cursor"] != nil) {
				return mcpResult{text: "also cannot be combined with to or cursor", isError: true}
			}
		}
	}
	if ctx.Err() != nil {
		return mcpResult{text: context.Cause(ctx).Error(), isError: true, thrown: true}
	}
	if name != "graft_check_freshness" {
		children, workspace := graph.ReadWorkspaceChildren(contextDir)
		var refresh graph.RefreshResult
		if workspace {
			eligible := make([]string, 0, len(children))
			for _, child := range children {
				if refreshableGraph(filepath.Join(root, child, "graft")) {
					eligible = append(eligible, child)
				}
			}
			refresh = graph.EnsureFreshChildren(root, eligible)
		} else if refreshableGraph(contextDir) {
			options := graph.RefreshOptions{}
			if dirOverride != "" {
				options.Source.OutDir = contextDir
			}
			if cache != nil {
				options.Memo = &cache.memo
			}
			refresh = graph.EnsureFreshGraph(root, options)
		}
		if note := graph.RefreshNote(refresh); note != "" {
			askOpts.queryNote = note
			if name != "graft_find_code" && name != "graft_read_symbol" {
				defer func() {
					if !result.thrown {
						result.text = note + "\n" + result.text
					}
				}()
			}
		}
	}
	if ctx.Err() != nil {
		return mcpResult{text: context.Cause(ctx).Error(), isError: true, thrown: true}
	}
	if name != "graft_check_freshness" && !mcpGraphAvailable(contextDir) {
		return mcpResult{text: "no graph found — run `graft build` first"}
	}

	if name == "graft_file_api" || name == "graft_trace_calls" {
		if len(readSymbols) == 0 {
			key := mcpString(args["symbol"])
			if name == "graft_file_api" || key == "" {
				key = mcpString(args["file"])
			}
			readSymbols = []string{key}
		}
		return mcpStructure(ctx, contextDir, name, args, askOpts, readSymbols, cache)
	}
	switch name {
	case "graft_read_symbol":
		var stdout, stderr bytes.Buffer
		if askOpts.history != nil {
			askOpts.queryNote = strings.TrimSpace(askOpts.queryNote + "\nhistory: " + askOpts.history.handle)
		}
		status := runRead(callersOptions{
			history: askOpts.history,
			command: "read", query: mcpString(args["symbol"]), symbols: readSymbols, calleeMode: askOpts.calleeMode, references: askOpts.references, seen: askOpts.seen, root: root, rootSet: true,
			contextDir: dirOverride, budget: askOpts.budget, queryNote: askOpts.queryNote,
			queryCache: cache, mcp: true, noRefresh: true,
		}, &stdout, &stderr)
		text := strings.TrimRight(stderr.String()+stdout.String(), "\n")
		if status == 0 && askOpts.history != nil && ctx.Err() == nil && savings.Length(text) <= mcpResultCeiling {
			cache.reads.save(askOpts.history)
		}
		return mcpResult{text: text, isError: status != 0}
	case "graft_find_code":
		query := mcpString(args["query"])
		limit := "" // the default, which also names the runners-up
		if value, ok := mcpNumber(args["limit"]); ok {
			limit = strconv.Itoa(int(value))
		}
		in, scopeNote := mcpScope(contextDir, mcpString(args["in"]), cache)
		if scopeNote != "" {
			askOpts.queryNote = strings.TrimSpace(askOpts.queryNote + "\n" + scopeNote)
		}
		// Typed options, never argv: a query such as "--dir=/x" stays a query.
		return mcpRunCommand(runAsk, callersOptions{
			command: "ask", query: query, root: root, rootSet: true, contextDir: dirOverride,
			budget: askOpts.budget, intent: askOpts.intent, seen: askOpts.seen, references: askOpts.references,
			queryNote: askOpts.queryNote,
			limit:     limit, source: true, full: args["full"] == true, in: in, noRefresh: true,
			queryCache: cache, mcp: true,
		})
	case "graft_find_all":
		return mcpFindAll(root, contextDir, dirOverride, args, cache)
	case "graft_repo_map":
		return mcpRepoMap(root, contextDir, args, cache)
	case "graft_check_freshness":
		// It checks the files on disk, so the last refresh must have written them.
		if cache != nil {
			cache.memo.Wait()
		}
		if _, workspace := graph.ReadWorkspaceChildren(contextDir); workspace {
			return mcpWorkspaceCheckFreshness(root, contextDir)
		}
		return mcpResult{text: mcpCheckFreshness(root, contextDir), isError: false}
	default:
		return mcpResult{text: "unknown tool: " + requestedName, isError: true}
	}
}

// mcpFindAll answers graft_find_all: every hit of a pattern, with the source
// of the definitions that hold them while the budget lasts.
func mcpFindAll(root, contextDir, dirOverride string, args map[string]any, cache *queryCache) mcpResult {
	pattern := mcpString(args["pattern"])
	if pattern == "" {
		return mcpResult{text: "graft_find_all requires a pattern", isError: true}
	}
	if _, workspace := graph.ReadWorkspaceChildren(contextDir); workspace {
		return mcpWorkspaceGrep(root, contextDir, pattern, args, cache)
	}
	in, scopeNote := mcpScope(contextDir, mcpString(args["in"]), cache)
	if scopeNote != "" {
		scopeNote += "\n"
	}
	// Typed options, never argv: a pattern such as "-i" stays a pattern,
	// and the graph is the one this server was started on.
	output := mcpRunCommand(runGrep, callersOptions{
		command: "grep", query: pattern, root: root, rootSet: true, contextDir: dirOverride, jsonOutput: true,
		ignoreCase: args["ignore_case"] == true, fixed: args["fixed"] == true, in: in, noRefresh: true,
		queryCache: cache,
	})
	if output.isError {
		return output
	}
	var result graph.GrepResult
	if err := json.Unmarshal([]byte(output.text), &result); err != nil {
		return mcpResult{text: err.Error(), isError: true, thrown: true}
	}
	if result.TotalHits == 0 {
		var graphs []graph.GraphV1
		if wiring, err := cache.loadGraph(contextDir); err == nil {
			graphs = append(graphs, *wiring)
		}
		return mcpResult{text: scopeNote + grepZeroHitNote(result, graphs...), isError: false}
	}
	fitted := fitGrepResult(result, mcpGrepBudget)
	text := scopeNote + formatGrepResult(fitted)
	budget := mcpGrepSourceBudget
	if fitted.Truncated.Hits > 0 {
		budget = mcpGrepBudget // hits past the cap make no narrow search
	}
	if args["source"] != false {
		if inlined := inlineGrepSource(root, fitted, budget); inlined != "" {
			text = scopeNote + inlined
		}
	}
	if note := grepRemainderNote(result, fitted); note != "" {
		text += note + "\n"
	}
	if result.Saved != nil {
		recordQuerySavings(contextDir, len(text), result.Saved.BaselineChars)
	}
	return mcpResult{text: text, isError: false}
}

// mcpRepoMap answers graft_repo_map, listing fewer directories when the whole
// map would not fit one answer.
func mcpRepoMap(root, contextDir string, args map[string]any, cache *queryCache) mcpResult {
	maxDirs := 0
	if value, ok := mcpNumber(args["max_dirs"]); ok && value > 0 {
		maxDirs = int(value)
	}
	if _, ok := graph.ReadWorkspaceChildren(contextDir); ok {
		return mcpResult{text: graph.FederateMap(root, contextDir, graph.RepoMapOptions{MaxDirs: maxDirs}, cache.loadGraph), isError: false}
	}
	loaded, err := cache.loadGraph(contextDir)
	if err != nil {
		return mcpResult{text: "no graph found — run `graft build` first", isError: true}
	}
	repoMap := graph.BuildRepoMap(*loaded, graph.RepoMapOptions{MaxDirs: maxDirs})
	text := graph.FormatRepoMap(repoMap)
	// Past the ceiling the map lists fewer directories, keeping its
	// hotspots; the dropped ones are counted. 64 characters are left for
	// the line that says so.
	if limit := mcpResultCeiling - 64; savings.Length(text) > limit {
		shown := len(repoMap.Dirs)
		for _, scope := range repoMap.Scopes {
			shown = max(shown, len(scope.Dirs))
		}
		for savings.Length(text) > limit && shown > 1 {
			shown = max(shown*limit/savings.Length(text), 1)
			repoMap = graph.BuildRepoMap(*loaded, graph.RepoMapOptions{MaxDirs: shown})
			text = graph.FormatRepoMap(repoMap)
		}
		text += fmt.Sprintf("max_dirs %d is what one answer holds\n", shown)
	}
	if repoMap.Saved != nil {
		recordQuerySavings(contextDir, len(text), repoMap.Saved.BaselineChars)
	}
	return mcpResult{text: text, isError: false}
}

// mcpRunCommand runs a CLI command with options built from tool arguments; a
// failure answers with the command's diagnostic, as a thrown error.
// fitMCPText cuts text past ceiling characters at a line end and counts the
// lines it left out. The tools shape their own answers to fit; this bounds the
// rest, such as a long drift report or a workspace's federated answer.
func fitMCPText(text string, ceiling int) string {
	if savings.Length(text) <= ceiling {
		return text
	}
	lines := strings.Split(text, "\n")
	cut := func(kept int) string {
		return strings.Join(lines[:kept], "\n") + fmt.Sprintf("\n⋮ +%d more lines past the %d characters one answer holds", len(lines)-kept, ceiling)
	}
	kept := sort.Search(len(lines), func(i int) bool { return savings.Length(cut(i+1)) > ceiling })
	return cut(kept)
}

func mcpRunCommand(command func(callersOptions, io.Writer, io.Writer) int, opts callersOptions) mcpResult {
	var stdout, stderr bytes.Buffer
	if status := command(opts, &stdout, &stderr); status != 0 {
		return mcpResult{text: mcpErrorText(stderr.String()), isError: true, thrown: true}
	}
	return mcpResult{text: stdout.String(), isError: false}
}

func traceSnapshot(symbol string, args map[string]any, loaded *graph.GraphV1, work *traceWork) mcpResult {
	direction := graph.DirectionIn
	if mcpString(args["direction"]) == "out" {
		direction = graph.DirectionOut
	}
	matches, err := graph.ResolveSymbol(*loaded, symbol, graph.ResolveSymbolOptions{In: mcpString(args["in"])})
	if err != nil {
		return mcpResult{missing: true, text: err.Error()}
	}
	if len(matches) == 0 {
		return mcpResult{missing: true, text: "no symbol \"" + symbol + "\" in the graph — check spelling or run `graft build`" + similarSymbols(symbol, *loaded)}
	}
	// Production first, definitions and edges alike, and only as many edges
	// as mcpGrepBudget holds: a type most of the code takes has hundreds of
	// users, past what a host shows inline. The rest are counted per file.
	copied := func(node *graph.NodeV1) int {
		if node != nil && (node.Generated || graph.IsCopyPath(node.Path)) {
			return 1
		}
		return 0
	}
	slices.SortStableFunc(matches, func(a, b graph.NodeV1) int { return cmp.Compare(copied(&a), copied(&b)) })
	depth := mcpDepthValue(args["depth"])
	results := make([]callersResult, len(matches))
	for index, match := range matches {
		if !work.take() {
			results = results[:index]
			break
		}
		results[index] = callersResult{symbol: match, hits: graph.EdgeWalk(*loaded, match, direction, depth)}
	}

	var body strings.Builder
	dropped := make(map[string]int)
	for _, result := range results {
		fmt.Fprintf(&body, "%s · %s · %s:%s\n", result.symbol.Name, result.symbol.Kind, result.symbol.Path, result.symbol.Span)
		body.WriteString(boundLine(*loaded, result.symbol, direction))
		if len(result.hits) == 0 {
			body.WriteString(looseNote(direction, result.symbol.Name, len(results)))
			body.WriteByte('\n')
		}
		hits := slices.Clone(result.hits)
		slices.SortStableFunc(hits, func(a, b graph.EdgeHit) int { return cmp.Compare(copied(a.Node), copied(b.Node)) })
		production := len(hits)
		if i := slices.IndexFunc(hits, func(hit graph.EdgeHit) bool { return copied(hit.Node) == 1 }); i >= 0 {
			production = i
		}
		lines := slices.Concat(edgeHitLines(hits[:production], direction, depth), edgeHitLines(hits[production:], direction, depth))
		for i, hit := range hits {
			// Past the first edge that does not fit none is listed: a later
			// one could stand under another file's header.
			if len(dropped) > 0 || body.Len()+len(lines[i])+1 > mcpGrepBudget {
				path := hit.ID
				if hit.Node != nil {
					path = hit.Node.Path
				}
				dropped[path]++
				continue
			}
			body.WriteString(lines[i] + "\n")
		}
		body.WriteByte('\n')
	}
	text := strings.TrimRight(body.String(), "\n")
	if len(dropped) > 0 {
		const shown = 8
		total := 0
		for _, count := range dropped {
			total += count
		}
		paths := slices.SortedFunc(maps.Keys(dropped), func(a, b string) int {
			return cmp.Or(cmp.Compare(copied(&graph.NodeV1{Path: a}), copied(&graph.NodeV1{Path: b})), cmp.Compare(dropped[b], dropped[a]), strings.Compare(a, b))
		})
		parts := make([]string, 0, shown+1)
		for _, path := range paths[:min(shown, len(paths))] {
			parts = append(parts, fmt.Sprintf("%s (%d)", path, dropped[path]))
		}
		if len(paths) > shown {
			parts = append(parts, fmt.Sprintf("%d more files", len(paths)-shown))
		}
		text += fmt.Sprintf("\n\nand %d more: %s — graft_find_all on the name lists every use", total, strings.Join(parts, ", "))
	}
	if work.exhausted {
		text = traceLimitNote + "\n" + text
	}
	work.cover("", results)
	return mcpResult{text: text, incomplete: work.exhausted || len(dropped) > 0}
}

func mcpWorkspaceGrep(root, contextDir, pattern string, args map[string]any, cache *queryCache) mcpResult {
	result, workspace, err := federateGrep(root, contextDir, pattern, args["ignore_case"] == true, args["fixed"] == true, mcpString(args["in"]), cache)
	if err != nil {
		// The TypeScript tool reports a thrown error by its bare message.
		text := err.Error()
		if message, ok := grepSyntaxMessage(err, pattern, args["ignore_case"] == true); ok {
			text = message
		}
		return mcpResult{text: text, isError: true, thrown: true}
	}
	var text string
	if result.TotalHits == 0 {
		text = grepZeroHitNote(result, workspace.Graphs()...)
	} else {
		fitted := fitGrepResult(result, mcpGrepBudget)
		text = formatGrepResult(fitted)
		if note := grepRemainderNote(result, fitted); note != "" {
			text += note + "\n"
		}
	}
	if coverage := mcpWorkspaceCoverage(workspace); coverage != "" {
		text += "\n" + coverage
	}
	return mcpResult{text: text, isError: false}
}

func tracePathSnapshot(loaded *graph.GraphV1, symbol, to string, args map[string]any, paths map[string]struct{}) mcpResult {
	depth := pathDefaultDepth
	if raw, ok := args["depth"]; ok {
		depth = mcpDepthValue(raw)
	}
	result, err := findPath(*loaded, symbol, to, mcpString(args["in"]), depth)
	if err != nil {
		return mcpResult{missing: true, text: err.Error()}
	}
	for _, step := range result.steps {
		for _, id := range []string{step.From, step.To} {
			if n, ok := result.node(id); ok {
				paths[n.Path] = struct{}{}
			}
		}
	}
	return mcpResult{text: result.text()}
}

func mcpDepthValue(value any) int {
	raw := ""
	switch typed := value.(type) {
	case string:
		raw = typed
	case float64:
		raw = jsonjs.FormatNumber(typed)
	}
	depth, err := resolveDepth(raw)
	if err != nil {
		return 1
	}
	return depth
}

func mcpGraphAvailable(contextDir string) bool {
	if _, err := os.Stat(graph.WiringPath(contextDir)); err == nil {
		return true
	}
	_, err := os.Stat(filepath.Join(contextDir, "workspace.json"))
	return err == nil
}

// mcpCheckFreshness reports graph freshness without refreshing first.
func mcpCheckFreshness(root, contextDir string) string {
	graphResult, err := graph.CheckGraph(root, contextDir)
	if err != nil {
		return err.Error()
	}
	return graph.FormatGraphCheckReport(graphResult)
}

func mcpWorkspaceCheckFreshness(root, contextDir string) mcpResult {
	workspace := graph.LoadWorkspaceGraphs(root, contextDir, nil)
	lines := []string{fmt.Sprintf("workspace check — %d repo(s)", len(workspace.Loaded)+len(workspace.Missing)), ""}
	for _, child := range workspace.Loaded {
		childRoot := filepath.Join(root, child.Name)
		report := mcpCheckFreshness(childRoot, filepath.Join(childRoot, "graft"))
		if strings.Contains(report, "graph check: OK") {
			lines = append(lines, child.Name+"/: OK")
			continue
		}
		bits := make([]string, 0, 4)
		for _, group := range []struct {
			heading string
			label   string
		}{
			{heading: "added", label: "added"},
			{heading: "removed", label: "removed"},
			{heading: "changed", label: "changed"},
		} {
			for line := range strings.SplitSeq(report, "\n") {
				prefix := group.heading + " ("
				if !strings.HasPrefix(line, prefix) {
					continue
				}
				countText, _, ok := strings.Cut(strings.TrimPrefix(line, prefix), ")")
				count, err := strconv.Atoi(countText)
				if ok && err == nil && count > 0 {
					bits = append(bits, fmt.Sprintf("%d %s", count, group.label))
				}
				break
			}
		}
		if len(bits) == 0 {
			if strings.Contains(report, "graph check: UNKNOWN") {
				bits = append(bits, "freshness unknown")
			} else {
				bits = append(bits, "stale")
			}
		}
		lines = append(lines, child.Name+"/: STALE ("+strings.Join(bits, ", ")+")")
	}
	for _, child := range workspace.Missing {
		lines = append(lines, child+"/: not built (run graft build)")
	}
	if coverage := mcpWorkspaceCoverage(workspace); coverage != "" {
		lines = append(lines, "", coverage)
	}
	return mcpResult{text: strings.Join(lines, "\n") + "\n", isError: false}
}

func mcpWorkspaceCoverage(workspace graph.WorkspaceGraphs) string {
	if len(workspace.Missing) == 0 {
		return ""
	}
	return fmt.Sprintf("%d of %d workspace repos have graphs; run graft build to cover %s", len(workspace.Loaded), len(workspace.Loaded)+len(workspace.Missing), strings.Join(workspace.Missing, ", "))
}

// mcpScope keeps an in prefix that covers an indexed file. One that covers
// none — often graft/ itself, the graph's own directory — would cost the
// agent a round for an error, so the search widens to every indexed file and
// the note says so. A workspace, whose children own the paths, or a graph
// that cannot be loaded keeps in for the query to judge.
func mcpScope(contextDir, in string, cache *queryCache) (scope, note string) {
	if _, workspace := graph.ReadWorkspaceChildren(contextDir); in == "" || workspace {
		return in, ""
	}
	wiring, err := cache.loadGraph(contextDir)
	if err != nil || graph.PrefixIndexed(*wiring, in) {
		return in, ""
	}
	return "", fmt.Sprintf("[graft] nothing indexed under %q — searched every indexed file instead", in)
}

func mcpString(value any) string {
	if value == nil {
		return ""
	}
	if text, ok := value.(string); ok {
		return text
	}
	return fmt.Sprint(value)
}

func mcpNumber(value any) (float64, bool) {
	number, ok := value.(float64)
	return number, ok && !math.IsNaN(number) && !math.IsInf(number, 0)
}

func mcpErrorText(text string) string {
	text = strings.TrimSpace(text)
	return strings.TrimPrefix(text, "✗ ")
}
