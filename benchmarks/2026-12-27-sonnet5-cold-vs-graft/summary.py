"""Summarize results.jsonl: summary.py <results.jsonl>."""
import json, sys
from statistics import mean, median
rows = [json.loads(l) for l in open(sys.argv[1])]
M = {"Cost ($)": lambda r: r["cost_usd"], "Total tokens": lambda r: r["input"] + r["cache_write"] + r["cache_read"] + r["output"],
     "Tokens excl. cache reads": lambda r: r["input"] + r["cache_write"] + r["output"], "Output tokens": lambda r: r["output"],
     "Tool calls": lambda r: r["tool_calls"], "Latency (s)": lambda r: r["seconds"], "Correct": lambda r: r["correct"],
     "Judge correct": lambda r: r["judge_correct"]}
def table(name, sub):
    c, g = ([r for r in sub if r["arm"] == a] for a in ("cold", "graft"))
    print(f"\n{name} (n={len(c)}/{len(g)})")
    for k, f in M.items():
        a, b = mean(map(f, c)), mean(map(f, g))
        print(f"  {k:26}{a:12.4f}{b:12.4f}  {(b/a-1)*100 if a else 0:+.1f}%   median {median(map(f, c)):.4f} / {median(map(f, g)):.4f}")
table("ALL", rows)
for l in sorted({r["locality"] for r in rows}): table(l, [r for r in rows if r["locality"] == l])
for t in dict.fromkeys(r["task"] for r in rows): table(t, [r for r in rows if r["task"] == t])
