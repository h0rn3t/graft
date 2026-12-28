"""Paired Claude Code sessions, cold vs graft-wired: run.py <bench-dir> <trials> [task-limit].

<bench-dir> holds tasks.json, bin/graft and the two fixtures cold/ and graft/.
Rows append to results.jsonl; finished sessions are skipped on a rerun.
"""
import json, os, re, shutil, subprocess, sys, tempfile, threading
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

B, TRIALS = Path(sys.argv[1]).resolve(), int(sys.argv[2])
TASKS = json.loads((B / "tasks.json").read_text())[: int(sys.argv[3]) if len(sys.argv) > 3 else None]
OUT, LOGS = B / "results.jsonl", B / "logs"
LOGS.mkdir(exist_ok=True)
LOCK = threading.Lock()
ENV = {**{k: v for k, v in os.environ.items() if not k.startswith(("CLAUDE", "GRAFT"))}, "PATH": f"{B/'bin'}:{os.environ['PATH']}"}
AGENT, JUDGE = os.environ.get("BENCH_MODEL", "claude-sonnet-5"), "claude-opus-4-8"


def claude(prompt, cwd, *args):
    p = subprocess.run(["claude", "-p", "--output-format", "stream-json", "--verbose", "--no-session-persistence",
                        "--strict-mcp-config", *args], input=prompt, cwd=cwd, env=ENV, capture_output=True, text=True, timeout=900)
    ev = [json.loads(l) for l in p.stdout.splitlines() if l.startswith("{")]
    res = next((e for e in ev if e["type"] == "result"), None)
    if not res or res.get("is_error"):
        raise RuntimeError(f"claude failed ({p.returncode}): {(res or {}).get('result')} {p.stderr[-500:]}")
    return p.stdout, ev, res


def judge(t, answer):
    prompt = ("You are grading an AI agent's answer to a factual question about a codebase. Respond with ONLY a JSON object "
              '{"correct": boolean, "score": number, "reasoning": string}, score from 0.0 to 1.0. No code fences.\n\n'
              f"Question:\n{t['question']}\n\nReference answer (ground truth):\n{t['referenceAnswer']}\n\nAgent's answer:\n{answer}\n\n"
              "Grade whether the agent's answer is factually correct and responsive, judged against the reference. Extra correct "
              "detail is fine; contradicting the reference or missing the core fact is not.")
    _, _, res = claude(prompt, tempfile.gettempdir(), "--model", JUDGE, "--safe-mode", "--tools", "")
    return json.loads(re.search(r"\{.*\}", res["result"], re.S)[0])


def session(job):
    t, arm, trial = job
    sid = f"{t['id']}-{arm}-{trial}"
    with tempfile.TemporaryDirectory() as d:
        repo = Path(d) / "repo"
        shutil.copytree(B / arm, repo, symlinks=True)
        args = ["--model", AGENT, "--setting-sources", "project", "--tools", "Read,Grep,Glob,ToolSearch",
                "--allowedTools", "Read,Grep,Glob,ToolSearch,mcp__graft"]
        if arm == "graft":
            args += ["--mcp-config", str(repo / ".mcp.json")]
        try:
            raw, ev, res = claude(t["question"], repo, *args)
            (LOGS / f"{sid}.jsonl").write_text(raw)
            v = judge(t, res["result"])
        except Exception as e:
            print("FAILED", sid, e, flush=True)
            return
    calls = {c["id"]: c["name"] for e in ev if e["type"] == "assistant" for c in e["message"]["content"] if c["type"] == "tool_use"}
    init = next(e for e in ev if e["type"] == "system" and e.get("subtype") == "init")
    u, kw = res["usage"], all(k.lower() in re.sub(r"(?<=\d),(?=\d{3})", "", res["result"].lower()) for k in t["requiredKeywords"])
    row = {"task": t["id"], "locality": t["locality"], "arm": arm, "trial": trial, "cost_usd": res["total_cost_usd"],
           "input": u["input_tokens"], "cache_write": u["cache_creation_input_tokens"], "cache_read": u["cache_read_input_tokens"],
           "output": u["output_tokens"], "tool_calls": len(calls), "tools": sorted(calls.values()), "turns": res["num_turns"],
           "seconds": res["duration_ms"] / 1000, "keyword_pass": kw, "judge_correct": bool(v["correct"]), "judge_score": v["score"],
           "correct": kw and bool(v["correct"]), "judge_reasoning": v["reasoning"], "answer": res["result"],
           "models": sorted(res.get("modelUsage", {})), "mcp": init.get("mcp_servers"), "cli": init.get("claude_code_version"),
           "denials": len(res.get("permission_denials", []))}
    with LOCK, OUT.open("a") as f:
        f.write(json.dumps(row) + "\n")
    print(sid, f"${row['cost_usd']:.4f} {row['seconds']:.0f}s calls={row['tool_calls']} correct={row['correct']}", flush=True)


done = {(r["task"], r["arm"], r["trial"]) for r in map(json.loads, OUT.read_text().splitlines())} if OUT.exists() else set()
# Arms alternate so both see the same serving conditions.
jobs = [(t, a, n) for n in range(TRIALS) for i, t in enumerate(TASKS) for a in (("cold", "graft") if (i + n) % 2 else ("graft", "cold"))]
with ThreadPoolExecutor(4) as ex:
    list(ex.map(session, [j for j in jobs if (j[0]["id"], j[1], j[2]) not in done]))
