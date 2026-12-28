# Claude Sonnet 5: cold Claude Code versus graft 0.9.0

48 `claude -p` sessions on 2026-12-27: 8 questions, 2 arms, 3 trials. Every session finished and all are counted.

## Results (means)

| Metric | Cold | Graft | Change |
| --- | ---: | ---: | ---: |
| Cost, USD | 0.0747 | 0.0682 | -8.7% |
| Total tokens | 75,747 | 67,859 | -10.4% |
| Tokens without cache reads | 14,080 | 13,064 | -7.2% |
| Output tokens | 1,017 | 836 | -17.8% |
| Tool calls | 4.13 | 2.88 | -30.3% |
| Seconds | 11.8 | 10.0 | -15.8% |
| Correct | 24/24 | 24/24 | equal |

Medians differ less on cost (0.0607 against 0.0590) and reverse on total tokens (62,360 against 64,026).

| Questions | Cost | Total tokens | Tool calls | Seconds |
| --- | ---: | ---: | ---: | ---: |
| Single-file (5) | +6.1% | -0.9% | -24.0% | -13.8% |
| Multi-file (3) | -21.2% | -20.0% | -36.7% | -17.1% |

| Task | Cost, cold → graft | Total tokens, cold → graft | Seconds, cold → graft |
| --- | ---: | ---: | ---: |
| orientation-budget | 0.0796 → 0.0782 | 91,133 → 79,192 | 9.0 → 9.6 |
| lock-freshness | 0.0487 → 0.0522 | 51,767 → 52,942 | 6.4 → 4.5 |
| span-cap | 0.0552 → 0.0582 | 74,756 → 61,984 | 9.1 → 6.3 |
| link-verbs | 0.0521 → 0.0638 | 47,350 → 74,115 | 6.4 → 7.7 |
| cache-multipliers | 0.0375 → 0.0374 | 39,205 → 33,311 | 4.9 → 2.8 |
| post-edit-flow | 0.0983 → 0.0865 | 103,076 → 109,014 | 20.8 → 17.4 |
| sidecar-consistency | 0.1565 → 0.1181 | 146,735 → 96,352 | 27.4 → 24.2 |
| tier2-recompute | 0.0698 → 0.0512 | 51,955 → 35,961 | 10.7 → 7.2 |

## Method

- Agent `claude-sonnet-5`, judge `claude-opus-4-8` without tools and without the arm name. Claude Code 2.1.358, default effort, four sessions at a time, arm order alternating.
- Fixture: `git archive 821b12f^`, the last revision with the original TypeScript benchmark. Its graft questions and reference answers are reused in `tasks.json`. The file with the answers (`bench/tasks.ts`), agent instructions and prebuilt graph were removed.
- The graft arm is a copy of the fixture after `graft init --no-global --no-agents -y`, using graft built from `7dbb186`. Each session gets a fresh copy, so no push ledger or session state carries over.
- Both arms have `Read`, `Grep`, `Glob` and `ToolSearch`; user settings and other MCP servers are off. Without Bash, the graft CLI is unavailable and graft is used through MCP and hooks.
- An answer is correct when the judge accepts it and it contains the required keywords. The first check rejected `300,000` for the keyword `300000` in one cold session that the judge had accepted. The check now ignores thousands separators, and that session was regraded.

## Limits

One small repository, eight questions and three trials; no confidence intervals. The questions ask about code and do not include edits. The earlier README table came from 162 runs of a custom agent loop on two repositories, one of which was unavailable here, so the two sets of numbers are not comparable.

## Rerun

Put `tasks.json`, `bin/graft` and the two fixtures `cold/` and `graft/` in one directory outside the repository:

```bash
python3 run.py <bench-dir> 3
python3 summary.py <bench-dir>/results.jsonl
```
