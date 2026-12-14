// Drives the generated opencode plugin through both adapters with fake hosts
// and prints what each scenario left in the assembled system context.
// Usage: bun run opencode_plugin_driver.ts <plugin.ts> <graft calls log>
import { readFileSync } from "node:fs";

const plugin = (await import(process.argv[2])).default;
const calls = () => readFileSync(process.argv[3], "utf8").split("\n").filter(Boolean);
const text = (system: any[]) => system.map((s) => (typeof s === "string" ? s : `part:${s.text}`));
const out: Record<string, unknown> = {};

// opencode 1.x: string system prompts through the transform hook.
const v1 = await plugin.server({ directory: "/repo" });
out.v1Startup = calls();
const transform = v1["experimental.chat.system.transform"];
const v1Empty = ["host prompt"];
await transform({ sessionID: "a" }, { system: v1Empty });
await transform({ sessionID: "a" }, { system: v1Empty });
out.v1Repeated = text(v1Empty);
await v1.event({ event: { type: "session.created", properties: { info: { id: "a" } } } });
const v1Rebuilt = ["host prompt"];
await transform({ sessionID: "a" }, { system: v1Rebuilt });
out.v1Facts = text(v1Rebuilt);
const v1Parallel = [];
await transform({ sessionID: "b" }, { system: v1Parallel });
out.v1Parallel = text(v1Parallel);
await v1["tool.execute.after"]({ sessionID: "a", callID: "c1", tool: "bash", args: { command: "ls" } }, { output: "x", metadata: { exit: 0 } });
await v1.event({ event: { type: "session.idle", properties: { sessionID: "a" } } });
out.v1Calls = calls();

// opencode 2.x: text parts through the session context hook.
const before = calls().length;
const hooks: Record<string, Function> = {};
let emit: (ev: any) => void = () => {};
const events = (async function* () {
  for (;;) yield await new Promise((resolve) => (emit = resolve));
})();
await plugin.setup({
  location: { directory: "/repo" },
  session: { hook: async (name: string, fn: Function) => void (hooks[name] = fn) },
  tool: { hook: async (name: string, fn: Function) => void (hooks[`tool.${name}`] = fn) },
  event: { subscribe: () => events },
});
out.v2Startup = calls().slice(before);
out.v2Hooks = Object.keys(hooks).sort();
const context = async (sessionID: string, tools?: Record<string, unknown>) => {
  const e: any = { sessionID, system: [{ type: "text", text: "host prompt" }], tools };
  await hooks.context(e);
  await hooks.context(e);
  return text(e.system);
};
out.v2CodeMode = await context("x", { execute: {}, read: {} });
out.v2Native = await context("x", { graft_graft_read_symbol: {}, read: {} });
out.v2NoGraft = await context("x", { read: {}, bash: {} });
out.v2UnknownTools = await context("x");
await hooks.prompt({ sessionID: "x" });
out.v2Facts = await context("x", { execute: {} });
out.v2Parallel = await context("y", { execute: {} });
await hooks["tool.execute.after"]({ sessionID: "x", id: "c2", tool: "shell", input: { command: "ls" }, status: "completed", result: { output: "x", metadata: { exit: 0 } } });
emit({ type: "session.execution.succeeded", properties: { sessionID: "x" } });
await new Promise((resolve) => setTimeout(resolve, 50));
out.v2Calls = calls().slice(before);

console.log(JSON.stringify(out));
process.exit(0);
