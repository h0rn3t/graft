# Claude Haiku 5.5 on three Go repositories: cold Claude Code versus graft with source in the prompt hook

144 `claude -p` sessions on 2026-12-28: three Go repositories, 8 questions each, 2 arms, 3 trials. Every session finished and all are counted. The graft build is 0.9.0 plus the changes listed under "Unreleased" in the changelog.

## Results (means over all 24 questions)

| Metric | Cold | Graft | Change |
| --- | ---: | ---: | ---: |
| Cost, USD | 0.0044 | 0.0030 | -32.3% |
| Total tokens | 59,533 | 40,519 | -31.9% |
| Tokens without cache reads | 16,549 | 11,128 | -32.8% |
| Tool calls | 5.21 | 2.44 | -53.1% |
| Seconds | 12.3 | 8.9 | -28.1% |
| Correct | 69/72 | 72/72 | one question |

Medians: cost 0.0042 against 0.0028, total tokens 48,709 against 38,484, seconds 11.0 against 8.3.

| Subset | Cost | Total tokens | Tool calls | Seconds |
| --- | ---: | ---: | ---: | ---: |
| PocketBase | -32.4% | -33.2% | -62.0% | -28.9% |
| graft | -41.2% | -45.5% | -52.7% | -31.8% |
| pgx, not used while tuning | -18.2% | -6.6% | -39.6% | -22.1% |
| Single-file questions | -30.0% | -33.0% | -53.0% | -30.0% |
| Multi-file questions | -34.0% | -31.1% | -53.1% | -26.5% |

**pgx is the fairest estimate for an unseen repository.** The changes were tuned while looking at the PocketBase and graft questions.

### Against the 0.9.0 run

The PocketBase and graft questions are those of [the 0.9.0 run](../2026-12-28-haiku55-go-repos/report.md). Savings over the cold arm of the same run:

| Metric | 0.9.0 | This build |
| --- | ---: | ---: |
| Cost | -29.7% | -37.3% |
| Total tokens | -21.5% | -40.0% |
| Tool calls | -38.5% | -57.7% |
| Seconds | -23.8% | -30.4% |

The runs were hours apart and the cold arm itself moved (cost 0.0049 in both, total tokens 63,684 then 67,676), so small differences mean little. 0.9.0 was not run on pgx.

### Per question

| Repository | Task | Cost, cold → graft | Total tokens, cold → graft | Seconds, cold → graft |
| --- | --- | ---: | ---: | ---: |
| PocketBase | realtime-timeouts | 0.0028 → 0.0017 | 37,484 → 12,958 | 10.0 → 3.4 |
| PocketBase | lock-retries | 0.0034 → 0.0027 | 40,706 → 37,745 | 11.4 → 11.0 |
| PocketBase | search-limits | 0.0038 → 0.0028 | 42,721 → 40,102 | 8.1 → 6.5 |
| PocketBase | password-change | 0.0067 → 0.0050 | 98,935 → 70,731 | 18.0 → 12.4 |
| PocketBase | expand-depth | 0.0047 → 0.0033 | 89,341 → 46,041 | 14.5 → 9.5 |
| PocketBase | delete-references | 0.0039 → 0.0025 | 51,420 → 37,895 | 10.0 → 8.8 |
| PocketBase | mfa-flow | 0.0056 → 0.0033 | 69,776 → 45,015 | 13.7 → 9.7 |
| PocketBase | rate-limit-rule | 0.0042 → 0.0024 | 53,153 → 32,419 | 14.6 → 10.1 |
| graft | query-lock-wait | 0.0045 → 0.0019 | 69,662 → 19,669 | 8.6 → 6.3 |
| graft | dependency-limits | 0.0030 → 0.0025 | 31,112 → 37,326 | 8.1 → 6.8 |
| graft | tool-hiding | 0.0064 → 0.0036 | 108,907 → 53,366 | 14.6 → 10.3 |
| graft | push-reaudit | 0.0052 → 0.0030 | 60,060 → 35,587 | 18.1 → 9.3 |
| graft | dependency-read-flow | 0.0094 → 0.0055 | 119,926 → 72,051 | 27.3 → 17.8 |
| graft | query-refresh-flow | 0.0088 → 0.0033 | 133,515 → 28,264 | 16.4 → 9.8 |
| graft | lock-holders | 0.0021 → 0.0019 | 28,047 → 23,900 | 5.9 → 4.5 |
| graft | ledger-writers | 0.0043 → 0.0041 | 48,056 → 56,237 | 11.5 → 10.5 |
| pgx | pool-defaults | 0.0026 → 0.0034 | 34,661 → 42,547 | 6.0 → 5.5 |
| pgx | abandoned-close | 0.0043 → 0.0026 | 54,296 → 27,897 | 9.5 → 6.7 |
| pgx | nested-transactions | 0.0016 → 0.0024 | 8,187 → 39,582 | 8.4 → 7.6 |
| pgx | host-fallback | 0.0037 → 0.0023 | 45,730 → 24,457 | 11.9 → 7.5 |
| pgx | return-to-pool | 0.0039 → 0.0025 | 50,620 → 36,900 | 12.1 → 7.7 |
| pgx | borrow-checks | 0.0032 → 0.0032 | 42,192 → 52,711 | 10.8 → 8.5 |
| pgx | statement-cache | 0.0047 → 0.0037 | 66,218 → 52,232 | 16.9 → 13.9 |
| pgx | failed-rollback | 0.0040 → 0.0026 | 44,069 → 46,823 | 9.0 → 8.4 |

Graft cost more on `pool-defaults` and `nested-transactions`, about the same on `borrow-checks`, and used more tokens on those three and on `dependency-limits`, `ledger-writers` and `failed-rollback`.

All three wrong answers are cold, on `nested-transactions`. The question does not say it is about this repository, and the cold agent answered from general knowledge without opening a file: cheap and wrong. Without that question pgx shows -22.4% cost, -16.1% tokens, -46.9% calls and -23.5% time, and all three repositories -33.6%, -34.3%, -54.9% and -28.6%. It stays in the main tables.

## Method

As in [the 0.9.0 run](../2026-12-28-haiku55-go-repos/report.md#method), with these differences:

- pgx is the v5.11.0 module source, without its `CLAUDE.md`. Its questions and reference answers were written from the source before any counted session; two trial sessions on Sonnet were discarded, and keywords the questions do not ask for were removed before the Haiku run.
- The graft binary was built from the working tree on top of `7dbb186`. A later refactoring moved the code that adds constants to batch reads into its own function, with no intended change in behavior.
- All three repositories ran in parallel, four sessions at a time each. Lint and test runs on the same machine overlapped some sessions and may have affected the seconds of both arms.
- The PocketBase and graft questions are in the 0.9.0 directory. This run still required the keyword `EnsureFreshGraph` in `query-refresh-flow`; every answer had it.

## Limits

24 questions and three trials, no confidence intervals. The questions do not include edits. The author of the questions knew graft, and one of the repositories is graft itself. The time to build the graph and the cost of the judge are not included.

## Rerun

See [the 0.9.0 run](../2026-12-28-haiku55-go-repos/report.md#rerun).
