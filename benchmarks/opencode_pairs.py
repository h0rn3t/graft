"""Paired OpenCode sessions with and without the graft routing guide.

Run from the repo root with Python 3.11+ (stdlib only):

    go build -o /tmp/graft-eval ./cmd/graft
    python3 benchmarks/opencode_pairs.py /tmp/graft-eval --out /tmp/opencode-pairs
    python3 benchmarks/opencode_pairs.py --self-test

Each session gets a fresh copy of one prepared fixture. The two variants share
the fixture, MCP binary and registration, isolated OpenCode config, model,
permission policy and prompt; only .opencode/plugins/graft.ts differs: the
template at the fixture revision (no guide) or the working-tree template.
Rows are appended to results.jsonl and raw event streams kept in sessions/, so an interrupted run resumes the
missing sessions; summary.md is rewritten from all rows after every session.
"""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import time

REV = "2935b9c6025e486a92fd0d44829a983d7c4152f2"
OPENCODE_VERSION = "2.5.1"
MODEL = "opencode/muse-ember-1.1-free"
GUIDE_MARK = "Graft tools, when present"
PLUGIN = Path("internal/hosts/templates/opencode-plugin.ts")

# Prompts carry no routing hints. Signature spans are pinned to REV.
TASKS = [
    dict(id="wrapper", prompt="In cmd/graft, what value does hookContextTokens pass to savings.Tokens? Answer in one or two sentences.",
         evidence=["savings.Length", "hookContextClip"]),
    dict(id="refresh", prompt="For a single repository (not a workspace), in which cases does refreshBeforeQuery return without refreshing the graph? Answer briefly.",
         evidence=["noRefresh", "fingerprint"]),
    dict(id="signature", prompt="List the exported functions in internal/savings/savings.go with their start and end lines.",
         evidence={
             "SetInputRate": [28, 34], "ContextDir": [38, 47], "SessionDir": [50, 52],
             "LatestSession": [56, 84], "SessionInputRate": [88, 106], "DollarsSaved": [110, 119],
             "FormatDollars": [122, 127], "Tokens": [130, 132], "Length": [135, 141],
             "Group": [144, 154], "TurnNudge": [158, 166], "Line": [171, 181],
             "With": [185, 190], "AskLine": [193, 203],
         }),
    dict(id="dependency", prompt="Which function does newMCPServer delegate to, and which functions supply the version and the instructions it passes?",
         evidence=["newMCPServerWith", "currentVersion", "mcpStartupInstructions"]),
    dict(id="batch", prompt="How do hookContextTokens, savings.Tokens and savings.Length fit together, and what unit does Length count?",
         evidence=["hookContextClip", "UTF-16"]),
    dict(id="no-tool", prompt="What is 17 times 3? Reply with just the number.", evidence=["51"]),
]

CAPTURE_PLUGIN = """// Eval-only: records each assembled primary context after every hook ran.
import { appendFileSync } from "node:fs";
const out = process.env.GRAFT_EVAL_CAPTURE;
const setup = async (ctx: any) => {
  await ctx.session.hook("context", (e: any) => {
    if (!out) return;
    setTimeout(() => {
      const system = (e?.system ?? []).map((s: any) => (typeof s === "string" ? s : s?.text ?? ""));
      appendFileSync(out, JSON.stringify({ sessionID: e?.sessionID, tools: Object.keys(e?.tools ?? {}), system }) + "\\n");
    }, 0);
  });
};
export default { id: "graft-eval-capture", setup };
"""

SEARCH_CALL = re.compile(r"\bsearch\s*\(")
QUOTA = re.compile(r"rate.?limit|quota|429|too many requests|insufficient", re.I)


def answer_matches(answer, task_id, evidence):
    if task_id == "no-tool":
        return answer.strip() == evidence[0]
    if task_id == "signature":
        # Accept Markdown lists and tables, with or without Go signatures.
        entries = re.findall(
            r"^[ |*\t\d.\-]*(?:func\s+)?([A-Z]\w*)(?:\([^\n]*?\)[^|\n]*?)?[ |:\t()–—-]+L?(\d+)\s*[-–—|:]\s*L?(\d+)\b",
            answer.replace(chr(96), ""), re.MULTILINE)
        return len(entries) == len(evidence) and {
            name: [int(lo), int(hi)] for name, lo, hi in entries
        } == evidence
    return all(s.lower() in answer.lower() for s in evidence)


def session_metrics(events, evidence, task_id=None):
    """Metrics of one session from `opencode run --format json` events.

    A step is one completed model response (step_finish), however many tools
    one execute block calls. A session is ok only with a final answer and no
    error event; it is correct only when the answer passes the task checks.
    """
    m = dict(steps=0, host_tool_calls=0, graft_calls=0, discovery=0, errors=0, retries=0, redundant=0,
             input=0, output=0, reasoning=0, cache_read=0, cache_write=0, error_events=0, quota=False)
    seen, last_failed, answer = set(), set(), []
    for e in events:
        kind, part = e.get("type"), e.get("part") or {}
        if kind == "error" or part.get("type") == "error":
            m["error_events"] += 1
            m["quota"] = m["quota"] or bool(QUOTA.search(json.dumps(e)))
        elif kind == "step_finish":
            m["steps"] += 1
            t = part.get("tokens") or {}
            for key in ("input", "output", "reasoning"):
                m[key] += t.get(key, 0)
            m["cache_read"] += (t.get("cache") or {}).get("read", 0)
            m["cache_write"] += (t.get("cache") or {}).get("write", 0)
        elif kind == "tool_use":
            answer = []
            m["host_tool_calls"] += 1
            state = part.get("state") or {}
            if state.get("status") == "error":
                m["errors"] += 1
            code = (state.get("input") or {}).get("code", "") if isinstance(state.get("input"), dict) else ""
            m["discovery"] += len(SEARCH_CALL.findall(code))
            calls = ((state.get("metadata") or {}).get("metadata") or {}).get("toolCalls")
            if calls is None:
                calls = [dict(tool=part.get("tool", ""), status=state.get("status"), input=state.get("input"))]
            for call in calls:
                tool = call.get("tool", "")
                if "graft_" not in tool:
                    continue
                m["graft_calls"] += 1
                key = (tool, json.dumps(call.get("input"), sort_keys=True))
                m["redundant"] += key in seen
                seen.add(key)
                m["retries"] += tool in last_failed
                if call.get("status") != "completed":
                    m["errors"] += call.get("status") is not None
                    last_failed.add(tool)
                else:
                    last_failed.discard(tool)
        elif kind == "text":
            answer.append(part.get("text", ""))
    m["answer"] = "\n".join(answer).strip()
    m["total_tokens"] = m["input"] + m["output"] + m["reasoning"] + m["cache_read"] + m["cache_write"]
    m["uncached_tokens"] = m["total_tokens"] - m["cache_read"]
    m["ok"] = bool(m["answer"]) and m["error_events"] == 0 and m["steps"] > 0
    m["correct"] = m["ok"] and answer_matches(m["answer"], task_id, evidence)
    return m


def self_test():
    step = lambda inp, read: dict(type="step_finish", part=dict(tokens=dict(input=inp, output=5, reasoning=1, cache=dict(read=read, write=0))))
    execute = dict(type="tool_use", part=dict(tool="execute", state=dict(status="completed", input=dict(code="a(); b()"), metadata=dict(metadata=dict(toolCalls=[
        dict(tool="graft.graft_read_symbol", status="completed", input=dict(symbol="A")),
        dict(tool="graft.graft_file_api", status="completed", input=dict(file="a.go")),
        dict(tool="graft.graft_trace_calls", status="completed", input=dict(symbol="A"))])))))
    m = session_metrics([step(100, 10), execute, step(20, 110), dict(type="text", part=dict(text="A uses a.go"))], ["a.go"])
    assert (m["steps"], m["graft_calls"], m["host_tool_calls"], m["correct"]) == (2, 3, 1, True), m
    assert (m["total_tokens"], m["uncached_tokens"]) == (100 + 20 + 12 + 120, 132), m
    search = dict(type="tool_use", part=dict(tool="execute", state=dict(status="completed", input=dict(code="return await search('graft read')"), metadata=dict(metadata=dict(toolCalls=[])))))
    failed = dict(type="tool_use", part=dict(tool="execute", state=dict(status="completed", input=dict(code="x"), metadata=dict(metadata=dict(toolCalls=[
        dict(tool="graft.graft_read_symbol", status="error", input=dict(name="A")),
        dict(tool="graft.graft_read_symbol", status="completed", input=dict(symbol="A"))])))))
    m = session_metrics([step(1, 0), search, failed, step(1, 0), dict(type="text", part=dict(text="done"))], ["done"])
    assert (m["discovery"], m["errors"], m["retries"], m["graft_calls"]) == (1, 1, 1, 2), m
    m = session_metrics([step(1, 0), dict(type="text", part=dict(text="51")), dict(type="error", error=dict(message="429 rate limit"))], ["51"])
    assert not m["ok"] and not m["correct"] and m["quota"], m
    m = session_metrics([step(1, 0)], [])
    assert not m["ok"] and not m["correct"], "a missing answer must not count"
    task = TASKS[0]
    rows = [dict(round=0, task=task["id"], variant=v, ok=True, correct=True, quota=False,
                 answer="savings.Length hookContextClip", prompt=task["prompt"], evidence=task["evidence"],
                 pins={"model": MODEL}, contexts=2, guide_copies=[i], code_mode=True)
            for i, v in enumerate(("old", "new"))]
    assert len(complete_pairs(rows)) == 1
    for change in (dict(correct=False), dict(quota=True), dict(guide_copies=[]), dict(guide_copies=[2]),
                   dict(guide_copies=[0, 1]), dict(guide_copies=[0]), dict(contexts=0), dict(code_mode=False),
                   dict(prompt="other"), dict(evidence=["other"]), dict(pins={"model": "other"})):
        assert not complete_pairs([rows[0], rows[1] | change]), change
    assert not complete_pairs([rows[0] | dict(guide_copies=[1]), rows[1]])
    assert not answer_matches("151", "no-tool", ["51"])
    assert answer_matches("51", "no-tool", ["51"])
    spans = next(t["evidence"] for t in TASKS if t["id"] == "signature")
    answer = "\n".join(f"| {name} | L{lo}–L{hi} |" for name, (lo, hi) in spans.items())
    assert answer_matches(answer, "signature", spans)
    assert answer_matches(answer + "\nThe only unexported function, percent (205–207), is excluded.", "signature", spans)
    for invalid in ("Tokens Length 130 135", answer.replace("130", "131"), answer.split("\n", 1)[1],
                    answer + "\nExtra 204-210"):
        assert not answer_matches(invalid, "signature", spans)
    print("self-test ok")


def eligible(row):
    task = next((t for t in TASKS if t["id"] == row["task"]), None)
    copies = {"old": [0], "new": [1]}
    return (task is not None and row.get("ok") and row.get("correct") and not row.get("quota", True)
            and row.get("contexts", 0) > 0 and row.get("code_mode") and row["variant"] in copies
            and row.get("guide_copies") == copies[row["variant"]] and row.get("pins")
            and row.get("prompt") == task["prompt"] and row.get("evidence") == task["evidence"]
            and answer_matches(row.get("answer", ""), task["id"], task["evidence"]))


def complete_pairs(rows):
    """Pairs whose two variants both have a correct session in the same round."""
    best = {}
    for r in rows:
        if eligible(r):
            best[(r["round"], r["task"], r["variant"])] = r
    return [(best[(rnd, task, "old")], best[(rnd, task, "new")])
            for (rnd, task, variant) in sorted(best) if variant == "old" and (rnd, task, "new") in best
            and best[(rnd, task, "old")]["pins"] == best[(rnd, task, "new")]["pins"]]


def summarize(rows, rounds):
    pairs = complete_pairs(rows)
    keys = ["discovery", "steps", "graft_calls", "errors", "retries", "redundant", "cache_read", "uncached_tokens", "total_tokens"]
    lines = ["| Task | Pairs | " + " | ".join(f"{k} old→new" for k in keys) + " |", "|" + " --- |" * (len(keys) + 2)]
    totals = {k: [0, 0] for k in keys}
    regressions = []
    for task in [t["id"] for t in TASKS]:
        mine = [p for p in pairs if p[0]["task"] == task]
        if not mine:
            lines.append(f"| {task} | 0 |" + " – |" * len(keys))
            continue
        cells = []
        for k in keys:
            old, new = sum(p[0][k] for p in mine), sum(p[1][k] for p in mine)
            totals[k][0] += old
            totals[k][1] += new
            cells.append(f"{old}→{new}")
        lines.append(f"| {task} | {len(mine)} | " + " | ".join(cells) + " |")
        for k in ("steps", "uncached_tokens", "total_tokens", "errors"):
            old, new = sum(p[0][k] for p in mine), sum(p[1][k] for p in mine)
            if new > old:
                regressions.append(f"{task}: {k} {old}→{new}")
    lines.append(f"| **all** | {len(pairs)} | " + " | ".join(f"{o}→{n}" for o, n in totals.values()) + " |")
    expected = {(rnd, t["id"]) for rnd in range(rounds) for t in TASKS}
    missing = sorted(expected - {(p[0]["round"], p[0]["task"]) for p in pairs})
    attempts = [r for r in rows if not eligible(r)]
    t = totals
    accepted = not missing and all(t[k][1] < t[k][0] for k in ("discovery", "steps", "total_tokens", "uncached_tokens"))
    lines += ["", f"Missing or interrupted pairs: {', '.join(f'round {r} {task}' for r, task in missing) or 'none'}",
              f"Failed, quota-limited or incorrect attempts: {len(attempts)}"
              + "".join(f"\n- round {r['round']} {r['task']} {r['variant']}: ok={r.get('ok')} quota={r.get('quota')} answer={r.get('answer', '')[:120]!r}" for r in attempts),
              f"Regressions: {'; '.join(regressions) or 'none'}",
              f"Acceptance (complete coverage, fewer discovery calls and steps, lower total and uncached tokens): {'met' if accepted else 'not met'}"]
    return "\n".join(lines) + "\n"


def run(cmd, **kw):
    return subprocess.run(cmd, check=True, capture_output=True, text=True, **kw)


def prepare(args, work):
    """Builds the shared fixture and the two plugin variants; returns their hashes."""
    version = run(["opencode", "--version"]).stdout.strip().removeprefix("opencode v")
    if version != OPENCODE_VERSION and not args.any_version:
        raise SystemExit(f"OpenCode {version} found, {OPENCODE_VERSION} pinned (pass --any-version to override)")
    fixture, cfg = work / "fixture", work / "config"
    if not (fixture / "graft").is_dir():
        shutil.rmtree(fixture, ignore_errors=True)
        fixture.mkdir(parents=True)
        archive = subprocess.run(["git", "archive", REV], check=True, capture_output=True).stdout
        subprocess.run(["tar", "-x", "-C", str(fixture)], input=archive, check=True)
        for cmd in (["git", "init", "-q"], ["git", "add", "-A"], ["git", "-c", "user.email=eval@example.invalid", "-c", "user.name=eval", "commit", "-qm", "fixture"]):
            run(cmd, cwd=fixture)
        run([str(args.binary), "build", "."], cwd=fixture)
    registration = {"mcp": {"graft": {"type": "local", "command": [str(args.binary), "mcp"], "enabled": True}}}
    (fixture / "opencode.json").write_text(json.dumps(registration, indent=2) + "\n")
    (cfg / "opencode" / "plugins").mkdir(parents=True, exist_ok=True)
    (cfg / "opencode" / "plugins" / "capture.ts").write_text(CAPTURE_PLUGIN)
    plugins = {"old": run(["git", "show", f"{REV}:{PLUGIN}"]).stdout, "new": args.plugin.read_text()}
    if GUIDE_MARK in plugins["old"] or GUIDE_MARK not in plugins["new"]:
        raise SystemExit("the old plugin must lack the guide and the new one must carry it")
    sha = lambda b: hashlib.sha256(b).hexdigest()[:16]
    pins = dict(tasks=sha(json.dumps(TASKS, sort_keys=True).encode()), rev=REV, opencode=version, model=args.model, binary=sha(args.binary.read_bytes()),
                registration=sha(json.dumps(registration).encode()), config=sha(CAPTURE_PLUGIN.encode()),
                plugin_old=sha(plugins["old"].encode()), plugin_new=sha(plugins["new"].encode()))
    return fixture, cfg, plugins, pins


def session(args, fixture, cfg, plugin, task, raw):
    with tempfile.TemporaryDirectory(prefix="opencode-pair-") as tmp:
        repo, capture = Path(tmp) / "repo", Path(tmp) / "capture.jsonl"
        shutil.copytree(fixture, repo, symlinks=True)
        (repo / ".opencode" / "plugins").mkdir(parents=True, exist_ok=True)
        (repo / ".opencode" / "plugins" / "graft.ts").write_text(plugin)
        env = {k: v for k, v in os.environ.items() if not k.startswith("GRAFT_")}
        env.update(PATH=f"{args.binary.parent}:{os.environ['PATH']}", XDG_CONFIG_HOME=str(cfg),
                   GRAFT_NO_MICROSKILLS="1", GRAFT_EVAL_CAPTURE=str(capture))
        start = time.monotonic()
        try:
            proc = subprocess.run(["opencode", "run", "--standalone", "--archived", "--auto", "--format", "json", "-m", args.model, task["prompt"]],
                                  cwd=repo, env=env, capture_output=True, text=True, timeout=args.timeout)
            stdout, stderr, code = proc.stdout, proc.stderr, proc.returncode
        except subprocess.TimeoutExpired as e:
            stdout, stderr, code = (e.stdout or b"").decode() if isinstance(e.stdout, bytes) else (e.stdout or ""), "timeout", -1
        raw.write_text(stdout)
        events = [json.loads(line) for line in stdout.splitlines() if line.startswith("{")]
        m = session_metrics(events, task["evidence"], task["id"])
        contexts = [json.loads(line) for line in capture.read_text().splitlines()] if capture.exists() else []
        copies = [sum(s.count(GUIDE_MARK) for s in c["system"]) for c in contexts]
        m.update(exit=code, seconds=round(time.monotonic() - start, 1), contexts=len(contexts),
                 guide_copies=sorted(set(copies)), code_mode=any("execute" in c["tools"] for c in contexts),
                 quota=m["quota"] or bool(QUOTA.search(stderr)), stderr_tail=stderr[-300:])
        m["ok"] = m["ok"] and code == 0 and not m["quota"]
        m["correct"] = m["correct"] and m["ok"]
        return m


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("binary", type=Path, nargs="?")
    parser.add_argument("--out", type=Path, default=Path("/tmp/opencode-pairs"))
    parser.add_argument("--rounds", type=int, default=2)
    parser.add_argument("--model", default=MODEL)
    parser.add_argument("--plugin", type=Path, default=PLUGIN)
    parser.add_argument("--timeout", type=int, default=600)
    parser.add_argument("--tasks", default=",".join(t["id"] for t in TASKS))
    parser.add_argument("--any-version", action="store_true")
    parser.add_argument("--self-test", action="store_true")
    args = parser.parse_args()
    if args.self_test:
        return self_test()
    if args.binary is None:
        parser.error("binary is required")
    args.binary = args.binary.resolve()
    args.out.mkdir(parents=True, exist_ok=True)
    fixture, cfg, plugins, pins = prepare(args, args.out)
    (args.out / "pins.json").write_text(json.dumps(pins, indent=2) + "\n")
    results = args.out / "results.jsonl"
    rows = [json.loads(line) for line in results.read_text().splitlines()] if results.exists() else []
    done = {(r["round"], r["task"], r["variant"]) for r in rows if eligible(r) and r.get("pins") == pins}
    wanted = args.tasks.split(",")
    for rnd in range(args.rounds):
        for i, task in enumerate(t for t in TASKS if t["id"] in wanted):
            # Alternate which variant goes first across tasks and rounds.
            order = ("old", "new") if (rnd + i) % 2 == 0 else ("new", "old")
            for variant in order:
                if (rnd, task["id"], variant) in done:
                    continue
                (args.out / "sessions").mkdir(exist_ok=True)
                m = session(args, fixture, cfg, plugins[variant], task, args.out / "sessions" / f"{rnd}-{task['id']}-{variant}.jsonl")
                row = dict(round=rnd, task=task["id"], variant=variant, prompt=task["prompt"], evidence=task["evidence"], pins=pins, **m)
                rows.append(row)
                with results.open("a") as f:
                    f.write(json.dumps(row) + "\n")
                print(f"round {rnd} {task['id']:<10} {variant}: ok={m['ok']} correct={m['correct']} steps={m['steps']} "
                      f"discovery={m['discovery']} graft={m['graft_calls']} guide={m['guide_copies']} uncached={m['uncached_tokens']}", flush=True)
                current = [r for r in rows if r.get("pins") == pins]
                (args.out / "summary.md").write_text(summarize(current, args.rounds))


if __name__ == "__main__":
    sys.exit(main())
