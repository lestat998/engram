import assert from "node:assert/strict";
import { mkdir, rm, writeFile } from "node:fs/promises";
import { dirname, join } from "node:path";
import { test } from "node:test";
import { fileURLToPath, pathToFileURL } from "node:url";

const ROOT = dirname(dirname(fileURLToPath(import.meta.url)));
const NODE_MODULES = join(ROOT, "node_modules");

async function installRuntimeStubs() {
  await mkdir(join(NODE_MODULES, "@earendil-works", "pi-tui"), { recursive: true });
  await writeFile(
    join(NODE_MODULES, "@earendil-works", "pi-tui", "package.json"),
    JSON.stringify({ type: "module", exports: "./index.js" }),
  );
  await writeFile(
    join(NODE_MODULES, "@earendil-works", "pi-tui", "index.js"),
    "export class Text { constructor(text) { this.text = text; } }\n",
  );

  await mkdir(join(NODE_MODULES, "typebox"), { recursive: true });
  await writeFile(
    join(NODE_MODULES, "typebox", "package.json"),
    JSON.stringify({ type: "module", exports: "./index.js" }),
  );
  await writeFile(
    join(NODE_MODULES, "typebox", "index.js"),
    `const schema = (kind) => (...args) => ({ kind, args });
export const Type = new Proxy({}, { get: (_target, prop) => schema(String(prop)) });
`,
  );
}

test("registered Pi-native mem_search reports native provider transport failure", async () => {
  const originalFetch = globalThis.fetch;
  const originalUrl = process.env.ENGRAM_URL;
  process.env.ENGRAM_URL = "http://127.0.0.1:17437";
  globalThis.fetch = async () => {
    throw new Error("connection refused");
  };

  try {
    await installRuntimeStubs();
    const registeredTools = new Map();
    const pluginUrl = pathToFileURL(join(ROOT, "index.ts"));
    pluginUrl.search = `?contract=${Date.now()}`;
    const { default: registerEngram } = await import(pluginUrl.href);
    registerEngram({
      registerTool(tool) {
        registeredTools.set(tool.name, tool);
      },
      on() {},
    });

    const memSearch = registeredTools.get("mem_search");
    assert.ok(memSearch, "mem_search tool should be registered");

    const result = await memSearch.execute(
      "tool-call-1",
      { query: "state markers", project: "gentle-agent-state" },
      undefined,
      undefined,
      {
        cwd: ROOT,
        sessionManager: { getSessionId: () => "test-session" },
        ui: { setStatus() {} },
      },
    );

    assert.equal(result.isError, true);
    assert.match(result.content[0].text, /gentle-engram could not reach the Engram HTTP server/);
    assert.match(result.content[0].text, /Pi-native mem_\* tools are registered/);
    assert.match(result.details.error, /native memory provider is not currently responding/);
  } finally {
    globalThis.fetch = originalFetch;
    if (originalUrl === undefined) delete process.env.ENGRAM_URL;
    else process.env.ENGRAM_URL = originalUrl;
    await rm(NODE_MODULES, { recursive: true, force: true });
  }
});

async function capturePrompt(prompt) {
  const originalFetch = globalThis.fetch;
  const originalUrl = process.env.ENGRAM_URL;
  const prompts = [];
  process.env.ENGRAM_URL = "http://127.0.0.1:17437";
  globalThis.fetch = async (url, init = {}) => {
    const { pathname } = new URL(url);
    if (pathname === "/prompts") prompts.push(JSON.parse(init.body));
    return {
      ok: true,
      async json() {
        return pathname === "/project/current" ? { project: "engram" } : {};
      },
    };
  };

  try {
    await installRuntimeStubs();
    const handlers = new Map();
    const pluginUrl = pathToFileURL(join(ROOT, "index.ts"));
    pluginUrl.search = `?prompt=${Date.now()}-${Math.random()}`;
    const { default: registerEngram } = await import(pluginUrl.href);
    registerEngram({
      registerTool() {},
      on(name, handler) {
        handlers.set(name, handler);
      },
    });
    await handlers.get("before_agent_start")(
      { systemPrompt: "base", prompt },
      { cwd: ROOT, sessionManager: { getSessionId: () => "prompt-session" }, ui: { setStatus() {} } },
    );
    return prompts;
  } finally {
    globalThis.fetch = originalFetch;
    if (originalUrl === undefined) delete process.env.ENGRAM_URL;
    else process.env.ENGRAM_URL = originalUrl;
    await rm(NODE_MODULES, { recursive: true, force: true });
  }
}

test("prompt capture sends a prompt over 2000 characters whole", async () => {
  const prompt = `${"a".repeat(44980)} the final decision.`;
  const prompts = await capturePrompt(prompt);
  assert.equal(prompts.length, 1);
  assert.equal(prompts[0].content, prompt);
});

test("prompt capture redacts a private block that crosses character 2000", async () => {
  const prompts = await capturePrompt(`${"a".repeat(1980)}<private>PIN=42 ${"s".repeat(100)}</private> ${"b".repeat(3000)} end`);
  assert.equal(prompts.length, 1);
  assert.equal(prompts[0].content, `${"a".repeat(1980)}[REDACTED] ${"b".repeat(3000)} end`);
});
