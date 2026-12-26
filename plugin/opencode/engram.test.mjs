// Minimal harness: Node strips the plugin's types, Bun and fetch are stubbed.
// Run with: node --test plugin/opencode/engram.test.mjs
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";

async function capturePrompt(t, text) {
  const originalFetch = globalThis.fetch;
  const originalBun = globalThis.Bun;
  t.after(() => {
    globalThis.fetch = originalFetch;
    globalThis.Bun = originalBun;
  });

  const prompts = [];
  globalThis.Bun = {
    spawnSync: () => ({ exitCode: 1 }),
    spawn() {},
    file: () => ({ exists: async () => false }),
  };
  globalThis.fetch = async (url, init = {}) => {
    if (new URL(url).pathname === "/prompts") prompts.push(JSON.parse(init.body));
    return { ok: true, async json() { return {}; } };
  };

  const { Engram } = await import("./engram.ts");
  const hooks = await Engram({ directory: "/tmp/engram" });
  await hooks["chat.message"](
    { sessionID: "prompt-session" },
    { message: {}, parts: [{ type: "text", text }] },
  );
  return prompts;
}

test("chat.message sends a prompt over 2000 characters whole", async (t) => {
  const text = `${"a".repeat(44980)} the final decision.`;
  const prompts = await capturePrompt(t, text);
  assert.equal(prompts.length, 1);
  assert.equal(prompts[0].content, text);
});

test("chat.message redacts a private block that crosses character 2000", async (t) => {
  const prompts = await capturePrompt(t, `${"a".repeat(1980)}<private>PIN=42 ${"s".repeat(100)}</private> ${"b".repeat(3000)} end`);
  assert.equal(prompts.length, 1);
  assert.equal(prompts[0].content, `${"a".repeat(1980)}[REDACTED] ${"b".repeat(3000)} end`);
});

// Shared with the Go store and Pi tests.
const sharedCases = JSON.parse(readFileSync(new URL("../pi/test/private-redaction-cases.json", import.meta.url), "utf8"));

for (const { name, input, want } of sharedCases) {
  test(`chat.message redaction: ${name}`, async (t) => {
    const prompts = await capturePrompt(t, input);
    assert.equal(prompts.length, 1);
    assert.equal(prompts[0].content, want);
  });
}
