# MCP replay

From the repository root build the revision under test with `go build -o /tmp/graft-eval ./cmd/graft`.
Use Python 3.11+ with `tiktoken==0.14.0` and run
`python3 benchmarks/mcp_replay.py /tmp/graft-eval`. Add `--compact` for opt-in modes
or `--negative` to verify a missing evidence assertion exits nonzero.
The fixture uses five files via git show at 2935b9c. Fetch this revision in shallow clones.
Each task requires explicit evidence strings, with at most one predefined follow-up.
The replay chooses follow-ups from evidence checks. It cannot measure how
shorter tool descriptions affect a model’s decision to make another call.
That requires paired agent sessions with only the descriptions changed.
Counts include argument JSON and response text. Duplicate tokens count repeated identical
fenced bodies. Catalog JSON and instructions are separate from task totals.
Timing samples are local smoke measurements, including stdio and refresh.

Baseline 2935b9c on two runs returned 17,451 tokens, 7,453 repeated body tokens,
12 calls and 8 first responses with all evidence for 10 tasks. No failures.
Catalog and instructions cost 1,126 and 240 tokens. Cold 19.6–21.6 ms,
warm median 22.3–22.5 ms, p95 30.8–32.6 ms, post-edit 99–109 ms.

## Results on the pinned fixture

The replay prints actual task totals and a second count with stable surrogate
24-hex refs. Temporary absolute repository paths affect the real hashes. Only
the counting pass substitutes refs. Requests and assertions use the real values.
The table uses stable counts, including any follow-up read.

| Task | Baseline | New defaults | Compact |
| --- | ---: | ---: | ---: |
| Wrapper | 2208 | 2208 | 187 |
| Dependency required | 2925 | 2925 | 1361 |
| Discovery | 4444 | 2129 | 2129 |
| Repeat | 528 | 372 | 372 |
| Omit refs after compaction | 2040 | 2032 | 2032 |
| Edit | 953 | 953 | 953 |
| Batch | 251 | 251 | 251 |
| File API | 1810 | 1810 | 1187 |
| Trace | 82 | 82 | 82 |
| Post-edit | 2228 | 2228 | 207 |
| Total | 17469 | 14990 | 8761 |

All three runs supplied the required evidence. First responses succeeded on
8, 9 and 9 tasks, using 12, 11 and 11 calls respectively. Discovery now
includes the dispatcher's refresh call. The dependency task still needs
one follow-up in either mode. Compact mode opts into auto callees and
compact file views. It also exercises the eight-selector limit, duplicate
methods in separate packages, file misses and trace conflicts outside the totals.

Actual counts were 17,451, 14,981 and 8,757–8,773 tokens. This fixture favors
wrappers and repeats. It measures retrieval, not billed agent sessions.
The reference lexical estimate reduced aggregate absolute error on compact
answers from about 1,300 to 862 tokens, but increased JSON error from 76 to
525. The server keeps the documented UTF-16 estimate and hard ceiling.

Catalog JSON measured 5,167 → 5,070 bytes with the replay serializer and
1,126 → 1,115 tokens with compact JSON. Instructions remained 240 tokens.
Local Codex 0.177.3 discovered the schema and executed a read with no callees.
Claude Code 2.1.346 connected through stream-json and listed the tools.
OpenCode 2.5.1 requested the schema through an ACP session with a stdio server.
These checks cover discovery. Model routing and model-visible catalog cost
in Claude Code and OpenCode were not measured.

## Local performance checks

Run `go test ./cmd/graft -run '^$' -bench 'BenchmarkMCP' -benchmem -count=2`.
Use `-cpuprofile` for sampling. Measurements below are short runs on
Darwin arm64, Go 1.27.5. Heap deltas after forced GC include runtime noise.
Cold means an empty query cache in a running process. Post-edit includes
the write and waiting for refresh persistence.

| Scenario | Time per operation | Allocated | Heap delta |
| --- | ---: | ---: | ---: |
| Cold | 16.1–16.7 ms | 113–117 KB | 60–67 KB |
| Warm | 15.9–16.3 ms | 105–108 KB | 21–64 KB |
| Post-edit | 63.2–64.2 ms | 470–488 KB | 30–135 KB |
| Two workspace children | 32.7–32.9 ms | 232–242 KB | 10–14 KB |

The combined CPU profile sampled 1.67 s in 4.94 s. System calls, memory
management and event waits dominated. No refresh was skipped.
Reading eight spans from one file took 187–194 µs and allocated 335 KB
with separate reads, versus 21–22 µs and 42 KB with request-local reuse.
Incremental text sizing for eight helpers took 14–15 µs and 41 KB versus
51–53 µs and 166 KB for repeated full formatting. JSON keeps full encoding.
The experimental adjacency index retained about 213 KB per 2,000-node
snapshot. Building it took 195–200 µs. Its lookup microbenchmark excludes
construction and eviction. The server keeps the existing bounded graph cache
without retaining an additional index.

## OpenCode routing guide

`benchmarks/opencode_pairs.py` compares OpenCode sessions with and without the
routing guide that `.opencode/plugins/graft.ts` adds. Python 3.11+, stdlib only.

```bash
go build -o /tmp/graft-eval ./cmd/graft
python3 benchmarks/opencode_pairs.py --self-test
python3 benchmarks/opencode_pairs.py /tmp/graft-eval --out /tmp/opencode-pairs --rounds 2
```

Pins: fixture revision 2935b9c (a `git archive` snapshot committed into a fresh
repository and indexed with the binary under test), OpenCode 2.5.1 (the script
refuses another version without `--any-version`), `opencode/muse-ember-1.1-free`,
`opencode run --standalone --archived --auto --format json`, and an isolated
`XDG_CONFIG_HOME` holding only an eval capture plugin, so global MCP servers,
plugins and skills stay out. Every session runs in a fresh copy of the same
fixture with the same `opencode.json` registration of the binary under test and
`GRAFT_NO_MICROSKILLS=1`. The variants differ only in the plugin: the template
at 2935b9c (no guide) or the working-tree template. `pins.json` records the
hashes of the task definitions (including prompts and evidence), binary,
registration, capture plugin and both plugin variants;
rows from a run with other pins are ignored. The order of the two variants
alternates across tasks and rounds.

Tasks carry no routing hints: a wrapper argument (`hookContextTokens`), the
refresh branches of `refreshBeforeQuery` (needs a direct helper), exported
functions and spans of `internal/savings/savings.go`, constructor delegation
(`newMCPServer`), a related batch of three definitions, and a no-tool control.
The signature answer must list all 14 exported functions with the correct
line ranges, one per list or table row. The control must be exactly `51`.
Other answers must include the task's evidence strings.

Metrics come from the JSON event stream. A step is one `step_finish`, so an
`execute` block that calls several tools is one step. Graft calls, errors,
retries (a call of a tool right after its failed call) and redundant identical
calls come from Code Mode's per-call metadata; discovery counts `search(` calls
in `execute` code. Input, output, reasoning, cache reads and cache writes are
summed separately; totals are reported with and without cache reads. A session
with an error event, a nonzero exit, a quota message or no final answer is not
eligible. A pair requires matching pins, prompts and evidence in the same
round, correct answers, Code Mode and captured contexts with zero copies of
the guide in every old context and exactly one in every new context.
Resume applies the same checks before skipping a session.
`--self-test` checks these rules on synthetic streams.

The capture plugin records each assembled primary context after all hooks ran.
In OpenCode 2.5.1 the generated plugin delivered exactly one copy of the guide
per context, every context of a session included, with `execute` (Code Mode)
in the tool map; the old template delivered none. The 1.x adapter
(`experimental.chat.system.transform`) is verified only with the fixture host
in `internal/hosts/testdata/opencode_plugin_driver.ts`.

### Results, 2026-12-14

Two alternating rounds, 24 sessions, binary built from the working tree
(`pins.json`: binary `926efc5b1e3c3071`, plugins `b2c6a5d91c7dcfc3` without and
`d8149fce1cc32fef` with the guide). All 12 pairs passed the evidence checks.
The 24 saved answers and context counts were rechecked offline with the full
signature ranges and exact numeric control. This recheck used the original
prompts and binary, with the expanded signature expectations applied in memory.
There were no quota or failed attempts. Sums over both rounds, without → with the guide:

| Task | Discovery | Steps | Graft calls | Errors | Cache reads | Uncached | Total |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Wrapper | 1→0 | 8→9 | 1→8 | 0→0 | 129,440→144,788 | 19,532→17,527 | 148,972→162,315 |
| Refresh | 1→0 | 15→14 | 0→13 | 0→0 | 281,292→239,320 | 37,369→25,005 | 318,661→264,325 |
| Signature | 1→0 | 5→4 | 1→2 | 0→0 | 74,180→44,112 | 18,817→26,130 | 92,997→70,242 |
| Dependency | 2→0 | 8→6 | 8→4 | 0→0 | 125,216→93,240 | 39,104→19,203 | 164,320→112,443 |
| Batch | 2→0 | 14→14 | 18→22 | 0→0 | 314,072→277,464 | 60,789→33,252 | 374,861→310,716 |
| No tool | 0→0 | 2→2 | 0→0 | 0→0 | 21,736→21,736 | 11,617→12,220 | 33,353→33,956 |
| All | 7→0 | 52→49 | 28→49 | 0→0 | 945,936→820,660 | 187,228→133,337 | 1,133,164→953,997 |

The design's acceptance criteria hold in aggregate: complete paired coverage,
correct answers, fewer discovery calls and steps, and lower totals with and
without cache reads (−16% total, −29% uncached). Without the guide the model
called `search()` in 7 of 10 tool sessions or used the built-in grep and read;
with it, no session searched, and every tool session used graft directly.
No graft call failed with the guide.

Regressions per task: the wrapper took one more step and 9% more total tokens.
The model called `graft_find_all` for a symbol it could read directly and read
related definitions one at a time instead of batching them with `also`; its
`graft_find_code` call passed `intent: "lookup"`, a valid value. The signature
task's uncached tokens grew while its total fell by a quarter, and the no-tool
control differs by under 2%: cache artifacts. The first-step input with the
guide was 289–299 tokens larger, in line with the 300-token estimate. Two
rounds of a free model are a small sample.

A first run on 2026-12-13, with a guide that named `intent` without its values,
met the same criteria (discovery 8→1, steps 53→46, total −16%) but had one
rejected free-text `intent`; the guide now lists `"lookup"` and `"edit"`.

Checks on the same tree: `go build ./...`, `go vet ./...`, `golangci-lint run ./...`
(0 issues), `gofmt -l .`, `go fix -diff ./...` and
`openspec validate optimize-opencode-mcp-routing --strict` passed. `go test -race ./...`
passed except `internal/jsmath` `TestLogMatchesNode`, which also fails on
the unmodified 2935b9c tree: on this machine `node` is the Bun shim (1.4.5),
whose `Math.log` differs from Node's on 2,158 inputs.

## Separating response size from call count

Run the same ten tasks with each combination of flags below. Counts include
arguments and answer text with stable surrogate references. The MCP catalog
costs 1,153 tokens separately. History checks run outside the totals.

| Flags | Tokens | Calls | First responses with all evidence | Repeated body tokens |
| --- | ---: | ---: | ---: | ---: |
| Neither | 14,990 | 11 | 9 | 5,429 |
| `--compact` | 8,761 | 11 | 9 | 1,881 |
| `--batch-known` | 12,533 | 10 | 10 | 3,897 |
| `--compact --batch-known` | 7,868 | 10 | 10 | 1,881 |

The batch experiment assumes the caller already knows both selectors.
The fixture's runMCP calls newMCPServerWith. The evidence check also requires
newMCPServer, a different function. Requesting both in one read saves the
fallback and omits automatic helpers. These numbers measure existing MCP
options on scripted tasks. They cannot establish how often an agent knows
both names or whether it finishes faster.

### Choosing a request

- For one definition, use `graft read Handler --callees none`. Use
  `signatures` for helper declarations, `auto` to limit helper bodies to
  a quarter of the budget or `source` for the original behavior.
  MCP uses `include_callees`.
- For related definitions, use `graft read Handler --also Validate` or
  `{"symbol":"Handler","also":["Validate"]}` with graft_read_symbol.
  Omit the callee mode for batches. Check partial and omitted results.
- For an API overview, use `graft skeleton file.go --compact` or
  `view: "compact"` with graft_file_api. Request full detail for fields or docs.
- When a location is unknown and the task involves edits, use
  `graft ask "task" --source --intent edit` for related callers and tests.

### Reusing exact reads

Start graft_read_symbol with `{"symbol":"Handler","history":"new"}`. Pass the
returned history handle in the next call, for example
`{"symbol":"Validate","also":["Handler"],"history":"<handle>"}`.
The server skips unchanged complete bodies already supplied in this chain.
Each response returns a fresh handle. Concurrent requests using the same
parent handle form independent branches. Keep the handle only while the
client retains all prior answers in that branch. After compaction, truncation
or a context switch, omit history or start with new. For cross-tool reuse
use explicit seen references separately.

Each server retains up to 64 snapshots with up to 256 content references each.
Snapshots store identifiers only. Unknown or evicted handles start empty.
Changes in source or location invalidate the affected reference. Partial
definitions and omitted items remain eligible for delivery. History reduces
repeated text and still requires a request.
