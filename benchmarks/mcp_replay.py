"""Run from repo root with Python 3.11+ and tiktoken==0.14.0."""
import argparse
import collections
import hashlib
import importlib.metadata
import json
import math
from pathlib import Path
import re
import statistics
import subprocess
import tempfile
import time

import tiktoken

REV = "2935b9c6025e486a92fd0d44829a983d7c4152f2"
parser = argparse.ArgumentParser()
parser.add_argument("binary", type=Path)
parser.add_argument("--compact", action="store_true")
parser.add_argument("--batch-known", action="store_true", help="request both known dependency selectors together")
parser.add_argument("--negative", action="store_true")
args = parser.parse_args()
if importlib.metadata.version("tiktoken") != "0.14.0":
    raise SystemExit("Install tiktoken==0.14.0")
enc = tiktoken.get_encoding("o200k_base")


def tokens(value):
    if not isinstance(value, str):
        value = json.dumps(value, separators=(",", ":"), ensure_ascii=False)
    return len(enc.encode_ordinary(value))


def normalized(value):
    # Repository-scoped references depend on the random temporary directory.
    # Keep the actual wire counts too. Never alter the request sent to MCP.
    if not isinstance(value, str):
        value = json.dumps(value, separators=(",", ":"), ensure_ascii=False)

    def stable(match):
        ref = match[0]
        if ref not in references:
            references[ref] = hashlib.sha256(str(len(references)).encode()).hexdigest()[:24]
        return references[ref]

    return tokens(re.sub(r"\b[0-9a-f]{24}\b", stable, value))


def rpc(method, **params):
    msg = dict(jsonrpc="2.0", method=method, params=params)
    if not method.startswith("notifications/"):
        msg["id"] = 1
    start = time.perf_counter()
    print(json.dumps(msg), file=server.stdin, flush=True)
    if "id" in msg:
        reply = json.loads(server.stdout.readline())
        elapsed.append(1000 * (time.perf_counter() - start))
        return reply["result"]


def task(name, tool, evidence, fallback=None, **fields):
    start = len(elapsed)
    cost = 0
    delivered = ""
    while True:
        result = rpc("tools/call", name="graft_" + tool, arguments=fields)
        text = result["content"][0]["text"]
        if result.get("isError"):
            raise ValueError(text)
        totals["actual"] += tokens(fields) + tokens(text)
        cost += normalized(fields) + normalized(text)
        delivered += text
        if all(needle in delivered for needle in evidence) or not fallback:
            break
        tool, fields, fallback = "read_symbol", dict(symbol=fallback, **detail), None
    missing = [needle for needle in evidence if needle not in delivered]
    if missing:
        failures.append((name, missing))
    totals.update(tokens=cost, calls=len(elapsed)-start, first=int(
        not missing and len(elapsed) == start+1))
    answers.append(delivered)
    bodies.extend(re.findall(r"^" + chr(96)*3 + r"\n(.*?)\n" + chr(96)*3,
                             delivered, re.S | re.M))
    print(name, cost, len(elapsed)-start, missing)
    return re.findall(r"ref: ([0-9a-f]{24})", delivered)


detail = {"include_callees": "auto"} if args.compact else {}
references = {}
totals = collections.Counter()
elapsed, failures, bodies, answers = [], [], [], []
with tempfile.TemporaryDirectory() as tmp:
    root = Path(tmp)
    for file in ("mcp.go", "read.go", "ask_context.go", "main.go", "ask.go"):
        path = Path("cmd/graft") / file
        (root / path).parent.mkdir(parents=True, exist_ok=True)
        (root / path).write_bytes(subprocess.check_output(["git", "show", f"{REV}:{path}"]))
    binary = args.binary.resolve()
    subprocess.run([binary, "build", root, "--no-lsp"], check=True, stdout=subprocess.DEVNULL)
    with subprocess.Popen([binary, "mcp", root], stdin=-1, stdout=-1, text=True) as server:
        init = rpc("initialize", protocolVersion="2025-06-18", capabilities={},
                   clientInfo=dict(name="replay", version="1"))
        rpc("notifications/initialized")
        catalog = rpc("tools/list")
        read = next(t for t in catalog["tools"] if t["name"] == "graft_read_symbol")
        schema = read["inputSchema"]
        if schema["required"] != ["symbol"] or schema["properties"]["also"]["maxItems"] != 7:
            raise ValueError(schema)
        print("instructions/catalog tokens, catalog bytes", tokens(init["instructions"]),
              tokens(catalog), len(json.dumps(catalog, ensure_ascii=False).encode()))
        elapsed.clear()
        expected = ["mcp.go:L618-L620", "return mcpCallWithCache("]
        if args.negative:
            expected.append("missing evidence")
        task("wrapper", "read_symbol", expected, symbol="mcpCall", **detail)
        task("dependencies", "read_symbol", ["func runMCP(", "func newMCPServer("],
             "newMCPServer", symbol="runMCP",
             **({"also": ["newMCPServer"]} if args.batch_known else detail))
        query = "how does MCP refresh the graph before a query"
        refs = task("discovery", "find_code", ["mcp.go:L622-L800",
                    "refresh = graph.EnsureFreshGraph("], "mcpCallWithCache",
                    query=query, seen=[])
        task("repeat", "find_code", ["unchanged", "mcpCallWithCache"], query=query, seen=refs)
        task("compaction", "find_code", ["func mcpCallWithCache("], query=query)
        task("edit", "find_code", ["mcpAskOptions", "ask_context.go"], query="mcpAskOptions",
             intent="edit")
        task("batch", "read_symbol", ["func mcpSDKResult(", "func mcpCall("],
             symbol="mcpCall", also=["mcpSDKResult"])
        task("api", "file_api", ["mcpCallWithCache", "L622-L800"], file="cmd/graft/mcp.go",
             **({"view": "compact"} if args.compact else {}))
        task("trace", "trace_calls", ["mcpCallWithCache", "mcpCall ("], symbol="mcpCallWithCache")
        path = root / "cmd/graft/mcp.go"
        path.write_text(path.read_text().replace("args, nil)", "args, nil) // updated"))
        task("post-edit", "read_symbol", ["// updated"], symbol="mcpCall", **detail)
        timings = elapsed.copy()
        if args.compact:
            def check(tool, fields, expected, error=False):
                result = rpc("tools/call", name="graft_"+tool, arguments=fields)
                text = result["content"][0]["text"]
                if bool(result.get("isError")) != error or not all(x in text for x in expected):
                    raise ValueError((tool, fields, text))
                return text

            # History is opt-in. Exercise retention and reset outside the timed tasks.
            fields = dict(symbol="mcpCall", include_callees="none", history="new")
            first = check("read_symbol", fields, ["// updated"])
            fields["history"] = re.search(r"^history: (\S+)$", first, re.M)[1]
            retained = check("read_symbol", fields, ["unchanged"])
            if "// updated" in retained:
                raise ValueError("retained source repeated")
            fields["history"] = "new"
            check("read_symbol", fields, ["// updated"])

            for scope in ("left", "right"):
                (root / scope).mkdir()
                (root / scope / "same.go").write_text(
                    f"package {scope}\ntype Owner struct {{}}\nfunc (Owner) Compute() int {{\n"
                    + " x:=1\n" + " x++\n"*200 + " return x\n}\n")
            hit = check("find_code", dict(query="Compute", budget=256, limit=1),
                        ["graft_read_symbol", "same.go::Owner.Compute"])
            selector = re.search(r"graft_read_symbol ([^)\n]+)", hit)[1]
            others = [selector, "mcpCall", "mcpSDKResult", "mcpScope", "mcpNumber",
                      "mcpString", "mcpErrorText"]
            check("read_symbol", dict(symbol=selector, also=others, budget=6000),
                  ["return x", "covered by", "func mcpErrorText"])
            check("read_symbol", dict(symbol=selector, also=others+["extra"]), ["8"], True)
            check("file_api", dict(file="left/same.go", also=["absent.go", "right/same.go"],
                                   view="compact"), ["left/", "missing", "right/"])
            check("trace_calls", dict(symbol="mcpCall", also=["mcpSDKResult"], direction="out"),
                  ["mcpCallWithCache", "mcpSDKResult"])
            check("trace_calls", dict(symbol="mcpCall", also=["mcpSDKResult"], to="mcpScope"),
                  ["cannot be combined"], True)
        server.stdin.close()
elapsed = timings
print(dict(totals), "duplicate body tokens", sum(map(tokens, bodies))-sum(map(tokens, set(bodies))))
print("cold, warm p50/p95, post-edit ms", round(elapsed[0], 2),
      round(statistics.median(elapsed[1:-1]), 2),
      round(statistics.quantiles(elapsed[1:-1], n=100, method="inclusive")[94], 2),
      round(elapsed[-1], 2))
if failures:
    raise SystemExit(str(failures))

# Compare the documented estimator with a lexical approximation, outside the server.
for label, samples in [("answers", answers), ("json", [json.dumps(catalog)]),
                       ("unicode", ["перевірка графа 東京 🔎\n"*30])]:
    chars = lexical = actual = 0
    for text in samples:
        real = tokens(text)
        actual += real
        chars += abs(round(len(text.encode("utf-16-le"))/8)-real)
        words = re.findall(r"\w+|[^\w\s]|\n", text)
        lexical += abs(sum(math.ceil(len(w.encode())/6) for w in words)-real)
    print(label, "absolute error / tokens, chars vs lexical", chars, lexical, actual)
