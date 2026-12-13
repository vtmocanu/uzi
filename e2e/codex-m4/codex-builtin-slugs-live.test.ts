// Issue #5115 (O1): which Codex model names get a runtime-injected default reasoning effort? The
// api refuses `effort: "off"` for a gateway model whose name matches the pinned built-in slug set
// (providers.CodexBuiltinEffortSlugs; agent/src/codex/builtin-effort-slugs.ts). This test drives the
// REAL pinned app-server with `model/list {includeHidden: true}` paged to the end, with no catalog
// file and no login, and asserts the set of slugs carrying a default reasoning level equals the
// committed fixture. A runtime bump that changes the catalog fails here, naming the fixture to
// re-capture. It never rewrites the fixture.
import assert from "node:assert/strict";
import { test } from "node:test";
import { spawn } from "node:child_process";
import { promises as fs, mkdirSync, readFileSync } from "node:fs";
import path from "node:path";
import { createInterface } from "node:readline";
import { assertBinaryVersion, parseLock, resolveCodexBin } from "./provision.js";
import { recordEvidence } from "./evidence.js";
import { CODEX_BUILTIN_SLUGS_LIVE_TITLE } from "./titles-provider.js";
import { P_LAYER_SKIP } from "./p-platform.js";

const RECAPTURE = "re-capture fixtures/provider-effort-wire/codex-builtin-slugs.json from this live enumeration and "
  + "update both the Go (providers.CodexBuiltinEffortSlugs) and the agent (src/codex/builtin-effort-slugs.ts) sets";
const MAX_PAGES = 50;
const CALL_TIMEOUT_MS = 20_000;

interface SlugFixture { codex_version: string; slugs: string[] }

test(CODEX_BUILTIN_SLUGS_LIVE_TITLE, { skip: P_LAYER_SKIP }, async (t) => {
  recordEvidence(CODEX_BUILTIN_SLUGS_LIVE_TITLE, "fail");
  const fixture = JSON.parse(readFileSync(path.resolve(__dirname, "../../fixtures/provider-effort-wire/codex-builtin-slugs.json"), "utf8")) as SlugFixture;
  const lock = parseLock(readFileSync(path.resolve(__dirname, "../../agent/codex/codex-package.lock"), "utf8"));
  assert.equal(fixture.codex_version, lock.version, `the fixture was captured with a different Codex runtime than the pin: ${RECAPTURE}`);
  const resolved = resolveCodexBin();
  assertBinaryVersion(resolved.codexBin, lock.version);

  const scratch = path.resolve(__dirname, "../../.uzi/scratch");
  mkdirSync(scratch, { recursive: true });
  const home = await fs.mkdtemp(path.join(scratch, "codex-builtin-slugs-"));
  t.after(() => fs.rm(home, { recursive: true, force: true }));

  // No -c overrides, so no model_catalog_json: the runtime's own bundled catalog.
  const child = spawn(resolved.codexBin, ["app-server"], {
    cwd: home, env: { HOME: home, CODEX_HOME: home, PATH: process.env.PATH }, stdio: ["pipe", "pipe", "pipe"],
  });
  child.stderr.resume();
  t.after(() => { child.kill("SIGKILL"); });

  const pending = new Map<number, (message: Record<string, unknown>) => void>();
  const lines = createInterface({ input: child.stdout });
  lines.on("line", (line) => {
    let message: Record<string, unknown>;
    try { message = JSON.parse(line) as Record<string, unknown>; } catch { return; }
    if (typeof message.id === "number" && !("method" in message)) pending.get(message.id)?.(message);
  });
  let nextId = 0;
  const request = (method: string, params: unknown): Promise<unknown> => new Promise((resolve, reject) => {
    const id = ++nextId;
    const timer = setTimeout(() => { pending.delete(id); reject(new Error(`${method} timed out`)); }, CALL_TIMEOUT_MS);
    pending.set(id, (message) => {
      clearTimeout(timer);
      pending.delete(id);
      if (message.error !== undefined) reject(new Error(`${method} returned an error`));
      else resolve(message.result);
    });
    child.stdin.write(`${JSON.stringify({ jsonrpc: "2.0", id, method, params })}\n`);
  });

  await request("initialize", { clientInfo: { name: "uzi-builtin-slugs", version: "1" }, capabilities: { experimentalApi: true } });
  child.stdin.write(`${JSON.stringify({ jsonrpc: "2.0", method: "initialized" })}\n`);

  const withDefaultEffort = new Set<string>();
  let rows = 0;
  let cursor: string | null | undefined;
  let pages = 0;
  do {
    const page = await request("model/list", { includeHidden: true, limit: 100, ...(cursor ? { cursor } : {}) }) as
      { data?: unknown; nextCursor?: unknown };
    assert.ok(Array.isArray(page.data), "model/list returned a data array");
    for (const row of page.data) {
      assert.ok(row !== null && typeof row === "object", "model/list row is an object");
      const rec = row as Record<string, unknown>;
      rows += 1;
      const slug = typeof rec.model === "string" ? rec.model : rec.id;
      assert.equal(typeof slug, "string", "model/list row names a model");
      if (typeof rec.defaultReasoningEffort === "string" && rec.defaultReasoningEffort !== "") withDefaultEffort.add(slug as string);
    }
    cursor = typeof page.nextCursor === "string" && page.nextCursor !== "" ? page.nextCursor : null;
    pages += 1;
    assert.ok(pages <= MAX_PAGES, "model/list paging did not end");
  } while (cursor);

  t.diagnostic(`enumerated ${rows} catalog rows over ${pages} page(s); ${withDefaultEffort.size} carry a default reasoning level`);
  assert.deepEqual([...withDefaultEffort].sort(), [...fixture.slugs].sort(),
    `the live catalog's default-effort slugs differ from the fixture: ${RECAPTURE}`);
  recordEvidence(CODEX_BUILTIN_SLUGS_LIVE_TITLE, "pass");
});
