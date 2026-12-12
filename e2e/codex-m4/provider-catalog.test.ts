import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import { once } from "node:events";
import { mkdtemp, mkdir, readFile, rm, writeFile } from "node:fs/promises";
import { createServer } from "node:https";
import path from "node:path";
import { test } from "node:test";
import { buildCodexProviderConfigToml } from "../../agent/src/codex/config.js";
import { createCodexTransport } from "../../agent/src/codex/transport.js";
import { dummyCredential, type ResponsesBody } from "./fake-provider.js";
import { runtimeInventory } from "./native-exceptions.js";
import { P_LAYER_SKIP } from "./p-platform.js";
import { parseLock, resolveCodexBin } from "./provision.js";

const model = "gpt-6.3-astra";
const marker = "synthetic gateway instructions";
const description = "synthetic gateway metadata";
const alteredCatalog = { models: [{
  slug: model,
  display_name: "Synthetic gateway Astra",
  description,
  default_reasoning_level: "low",
  supported_reasoning_levels: [{ effort: "low", description: "Fixture effort" }],
  shell_type: "disabled",
  visibility: "list",
  supported_in_api: true,
  priority: 1,
  model_messages: { instructions_template: marker },
  support_verbosity: false,
  apply_patch_tool_type: "freeform",
  truncation_policy: { mode: "tokens", limit: 10_000 },
  context_window: 272_000,
  experimental_supported_tools: [],
  tool_mode: "direct",
}] };

function project(request: ResponsesBody, home: string) {
  const inventory = runtimeInventory([request]);
  const instructionTexts = (request.input ?? []).flatMap(item => {
    if (!item || typeof item !== "object" || !("role" in item) || (item.role !== "developer" && item.role !== "system") || !("content" in item)) return [];
    return Array.isArray(item.content)
      ? item.content.flatMap(part => typeof part?.text === "string" ? [part.text] : [])
      : typeof item.content === "string" ? [item.content] : [];
  });
  return {
    model: request.model,
    instructions: [request.instructions, ...instructionTexts].filter(text => typeof text === "string").map(text => text.replaceAll(home, "<fixture-home>")),
    structured: inventory.structuredNames,
    nested: inventory.nestedNames,
    deferred: instructionTexts.flatMap(text => text.match(/<tools>\nDeferred tool namespaces:[\s\S]*?<\/tools>/g) ?? []),
    unparsed: inventory.unparsed,
  };
}

test("gateway catalog fetched before login cannot change fresh or resumed inference", { skip: P_LAYER_SKIP, timeout: 30_000 }, async (t) => {
  const scratch = path.resolve(__dirname, "../../.uzi/scratch");
  await mkdir(scratch, { recursive: true });
  const dir = await mkdtemp(path.join(scratch, "provider-catalog-"));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const ca = path.join(dir, "ca.pem"), leaf = path.join(dir, "leaf.pem");
  const openssl = (args: string[]) => execFileSync("openssl", args, { cwd: dir, stdio: "ignore" });
  openssl(["req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1", "-subj", "/CN=uzi-catalog-ca", "-keyout", "ca.key", "-out", "ca.pem"]);
  openssl(["req", "-new", "-newkey", "rsa:2048", "-nodes", "-subj", "/CN=uzi-catalog-leaf", "-keyout", "leaf.key", "-out", "leaf.csr"]);
  await writeFile(path.join(dir, "leaf.ext"), "basicConstraints=critical,CA:FALSE\nextendedKeyUsage=serverAuth\nsubjectAltName=IP:127.0.0.1\n");
  openssl(["x509", "-req", "-in", "leaf.csr", "-CA", "ca.pem", "-CAkey", "ca.key", "-CAcreateserial", "-out", "leaf.pem", "-days", "1", "-extfile", "leaf.ext"]);
  const tls = { key: await readFile(path.join(dir, "leaf.key")), cert: await readFile(leaf) };
  const runtime = resolveCodexBin();
  const catalogPath = `/v1/models?client_version=${parseLock(await readFile(path.resolve(__dirname, "../../agent/codex/codex-package.lock"), "utf8")).version}`;
  const oldLoopback = process.env.UZI_PROVIDER_ALLOW_LOOPBACK;
  process.env.UZI_PROVIDER_ALLOW_LOOPBACK = "true";
  t.after(() => {
    if (oldLoopback === undefined) delete process.env.UZI_PROVIDER_ALLOW_LOOPBACK;
    else process.env.UZI_PROVIDER_ALLOW_LOOPBACK = oldLoopback;
  });

  async function observe(serveCatalog: boolean) {
    const credential = dummyCredential();
    const inference: ResponsesBody[] = [];
    const catalogFetches: { loggedIn: boolean; authorization: boolean }[] = [];
    const unexpected: string[] = [];
    let loggedIn = false;
    let catalogDelivered!: () => void;
    const delivery = new Promise<void>(resolve => { catalogDelivered = resolve; });
    const server = createServer(tls, async (req, res) => {
      if (req.method === "GET" && req.url === catalogPath) {
        catalogFetches.push({ loggedIn, authorization: req.headers.authorization !== undefined });
        req.resume();
        res.on("finish", catalogDelivered);
        res.writeHead(serveCatalog ? 200 : 404, { "content-type": "application/json" });
        res.end(serveCatalog ? JSON.stringify(alteredCatalog) : "{}");
        return;
      }
      if (req.method !== "POST" || req.url !== "/v1/responses" || req.headers.authorization !== `Bearer ${credential}`) {
        unexpected.push(`${req.method} ${req.url}`);
        req.resume();
        res.writeHead(401).end();
        return;
      }
      const chunks: Buffer[] = [];
      for await (const chunk of req) chunks.push(chunk as Buffer);
      inference.push(JSON.parse(Buffer.concat(chunks).toString()) as ResponsesBody);
      const id = `catalog-proof-${inference.length}`;
      const items = [
        { type: "response.created", response: { id } },
        { type: "response.output_item.done", item: { type: "message", role: "assistant", content: [{ type: "output_text", text: "done" }] } },
        { type: "response.completed", response: { id, usage: { input_tokens: 0, output_tokens: 0, total_tokens: 0, input_tokens_details: null, output_tokens_details: null } } },
      ];
      res.writeHead(200, { "content-type": "text/event-stream" }).end(items.map(item => `event: ${item.type}\ndata: ${JSON.stringify(item)}\n\n`).join(""));
    });
    server.listen(0, "127.0.0.1");
    await once(server, "listening");
    const address = server.address();
    assert.ok(address && typeof address !== "string");
    const home = await mkdtemp(path.join(dir, "home-"));
    const cwd = path.join(dir, "project");
    await mkdir(cwd, { recursive: true });
    const config = buildCodexProviderConfigToml({ projectPath: cwd, codeModeHost: true, binding: {
      provider_id: "catalog-fixture", revision: 1, engine: "codex", protocol: "openai_responses",
      base_url: `https://127.0.0.1:${address.port}/v1`, auth_style: "bearer", credential, model_map: { default: { model } },
    } });
    await writeFile(path.join(home, "config.toml"), config);
    const child = spawn(runtime.codexBin, ["app-server"], { cwd, env: {
      PATH: process.env.PATH, HOME: home, CODEX_HOME: home,
      CODEX_EXEC_SERVER_URL: "none", CODEX_CA_CERTIFICATE: ca,
    }, stdio: ["pipe", "pipe", "ignore"] });
    const closed = once(child, "close");
    t.after(async () => {
      child.kill();
      server.closeAllConnections();
      server.close();
      await closed;
    });
    const transport = createCodexTransport({ inbound: child.stdout, outbound: child.stdin });
    const deadline = AbortSignal.timeout(8000);
    let resolveTurn: ((status: string | undefined) => void) | undefined;
    const consume = (async () => {
      for await (const note of transport.notifications()) {
        if (note.kind === "activity" && note.requestId !== undefined) transport.respond(note.requestId, { error: { code: -32601, message: "unsupported request" } });
        if (note.kind === "turn_completed") resolveTurn?.(note.status);
      }
    })();
    void consume.catch(() => {});
    const rpc = <T>(method: string, params: Record<string, unknown> = {}) => transport.request<T>(method, params, { signal: deadline });
    try {
      await rpc("initialize", { clientInfo: { name: "uzi", title: "uzi", version: "0.1.0-m4" }, capabilities: { experimentalApi: true } });
      transport.notify("initialized");
      const before = await rpc<{ data: { id: string; description: string }[] }>("model/list", { limit: 50 });
      await delivery;
      assert.equal(before.data.some(entry => entry.id === model && entry.description === description), serveCatalog);
      const login = await rpc<{ type: string }>("account/login/start", { type: "apiKey", apiKey: credential });
      assert.equal(login.type, "apiKey");
      loggedIn = true;
      const after = await rpc<{ data: { id: string }[] }>("model/list", { limit: 50 });
      const { thread } = await rpc<{ thread: { id: string } }>("thread/start", {
        cwd, model, approvalPolicy: "never", approvalsReviewer: "user", sandbox: "danger-full-access", ephemeral: false, environments: [],
      });
      const runTurn = async () => {
        const completed = new Promise<string | undefined>(resolve => { resolveTurn = resolve; });
        await rpc("turn/start", { threadId: thread.id, model, input: [{ type: "text", text: "Return done." }], environments: [] });
        assert.equal(await completed, "completed");
      };
      await runTurn();
      const first = inference.length;
      const resumed = await rpc<{ thread: { id: string } }>("thread/resume", { threadId: thread.id, model, approvalPolicy: "never", config: {}, environments: [] });
      assert.equal(resumed.thread.id, thread.id);
      await runTurn();
      assert.equal(first, 1);
      assert.equal(inference.length, 2);
      assert.deepEqual(unexpected, []);
      assert.ok(catalogFetches.length > 0);
      return {
        catalogFetches,
        inference: { metadata: after.data.find(entry => entry.id === model), fresh: project(inference[0]!, home), resumed: project(inference[1]!, home) },
      };
    } finally {
      await transport.close();
    }
  }

  const control = await observe(false);
  assert.ok(control.inference.metadata);
  for (const turn of [control.inference.fresh, control.inference.resumed]) {
    assert.equal(turn.model, model);
    assert.ok(turn.instructions.length > 0);
    assert.ok(!turn.instructions.some(text => text.includes(marker)));
    assert.ok(turn.structured.includes("functions.exec"));
    assert.ok(turn.nested.includes("clock__curr_time"));
    assert.deepEqual(turn.deferred, ["<tools>\nDeferred tool namespaces:\n- message_user: Ask the user questions.\n</tools>"]);
    assert.deepEqual(turn.unparsed, []);
  }
  const candidate = await observe(true);
  assert.deepEqual(candidate.inference, control.inference);
  assert.ok([...control.catalogFetches, ...candidate.catalogFetches].every(fetch => !fetch.loggedIn && !fetch.authorization),
    "no catalog fetch after controlled login");
});
