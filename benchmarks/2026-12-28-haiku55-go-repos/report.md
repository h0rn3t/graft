# Claude Haiku 5.5 on Go repositories: cold Claude Code versus graft 0.9.0

96 `claude -p` sessions on 2026-12-28: two Go repositories, 8 questions each, 2 arms, 3 trials. Every session finished and all are counted.

## Results (means over both repositories)

| Metric | Cold | Graft | Change |
| --- | ---: | ---: | ---: |
| Cost, USD | 0.0049 | 0.0034 | -29.7% |
| Total tokens | 63,684 | 49,988 | -21.5% |
| Tokens without cache reads | 18,325 | 12,503 | -31.8% |
| Tool calls | 5.69 | 3.50 | -38.5% |
| Seconds | 12.7 | 9.7 | -23.8% |
| Correct | 47/48 | 48/48 | one answer |

Medians: cost 0.0045 against 0.0034, total tokens 57,209 against 47,251, seconds 12.2 against 9.6.

| Subset | Cost | Total tokens | Tool calls | Seconds |
| --- | ---: | ---: | ---: | ---: |
| PocketBase | -22.5% | -18.8% | -38.0% | -26.9% |
| graft | -35.7% | -24.0% | -39.0% | -20.8% |
| Single-file questions | -18.7% | -2.2% | -31.0% | -12.3% |
| Multi-file questions | -37.5% | -34.2% | -43.8% | -32.0% |

| Repository | Task | Cost, cold → graft | Total tokens, cold → graft | Seconds, cold → graft |
| --- | --- | ---: | ---: | ---: |
| pocketbase | realtime-timeouts | 0.0030 → 0.0031 | 47,641 → 27,058 | 11.2 → 5.9 |
| pocketbase | search-limits | 0.0029 → 0.0029 | 39,574 → 36,532 | 7.1 → 6.7 |
| pocketbase | lock-retries | 0.0045 → 0.0029 | 56,079 → 51,886 | 12.8 → 10.1 |
| pocketbase | expand-depth | 0.0040 → 0.0037 | 62,253 → 49,258 | 11.8 → 10.1 |
| pocketbase | password-change | 0.0063 → 0.0041 | 78,429 → 57,640 | 16.4 → 10.9 |
| pocketbase | delete-references | 0.0046 → 0.0028 | 56,935 → 48,037 | 11.7 → 7.5 |
| pocketbase | rate-limit-rule | 0.0048 → 0.0036 | 64,792 → 65,730 | 16.8 → 12.2 |
| pocketbase | mfa-flow | 0.0053 → 0.0042 | 83,347 → 60,837 | 14.8 → 11.5 |
| graft | dependency-limits | 0.0055 → 0.0030 | 53,184 → 38,021 | 10.2 → 6.7 |
| graft | query-lock-wait | 0.0035 → 0.0026 | 38,970 → 41,275 | 8.0 → 8.9 |
| graft | tool-hiding | 0.0047 → 0.0052 | 68,011 → 95,311 | 11.8 → 15.8 |
| graft | push-reaudit | 0.0042 → 0.0028 | 38,769 → 56,088 | 11.2 → 9.5 |
| graft | dependency-read-flow | 0.0088 → 0.0048 | 97,813 → 59,800 | 25.1 → 15.2 |
| graft | query-refresh-flow | 0.0095 → 0.0039 | 160,173 → 41,697 | 17.3 → 11.8 |
| graft | ledger-writers | 0.0044 → 0.0036 | 48,873 → 49,620 | 11.2 → 9.0 |
| graft | lock-holders | 0.0019 → 0.0014 | 24,104 → 21,024 | 6.2 → 3.1 |

Graft was worse on `tool-hiding` in cost, tokens and time, and used more tokens on `push-reaudit`.

## Method

- Agent `claude-haiku-5-5`, judge `claude-opus-4-8` without tools and without the arm name. Four sessions at a time per repository, both repositories in parallel, arms alternating.
- PocketBase at `7f2773ec234b62d0b80ca47c508397cb3d0da3ea` and graft at `7dbb186`, without agent instructions and settings. Their documentation stayed in place for both arms.
- The graft arm is a copy after `graft init --no-global --no-agents -y` with graft built from `7dbb186`; the graph was built with gopls available. Each session gets a fresh copy.
- Both arms have `Read`, `Grep`, `Glob` and `ToolSearch`, without Bash, user settings or other MCP servers.
- Questions and reference answers were written for this run from the source, before any session. Half are answered by one file and half need several.
- An answer is correct when the judge accepts it and it contains the required keywords. After the run one keyword was dropped: `query-refresh-flow` demanded the function name `EnsureFreshGraph`, which the question does not ask for. This turned one cold answer from wrong to correct.
- The remaining wrong answer is cold, on `rate-limit-rule`: it says record list and create routes use only path rules, but `apis/record_crud.go` calls `checkCollectionRateLimit`.

## Limits

Sixteen questions and three trials, no confidence intervals. The questions do not include edits. The author of the questions knew graft, and one of the repositories is graft itself. One wrong answer in 48 does not show a difference in correctness. The time to build the graph is not included.

## Rerun

The runner and summary script are in [the Sonnet 5 benchmark](../2026-12-27-sonnet5-cold-vs-graft/). For each repository, put its task file as `tasks.json`, `bin/graft` and the fixtures `cold/` and `graft/` in one directory:

```bash
BENCH_MODEL=claude-haiku-5-5 python3 run.py <bench-dir> 3
```
