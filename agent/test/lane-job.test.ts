// PRD #1976: a profile-bound job end to end on the isolated lane. A claim carrying a job block
// AND an `isolated_fetch` grant is dispatched by the Worker to the JobRunner's lane mode, which
// downloads the input file, runs a scripted session that fetches through the REAL in-process fetch
// tool against a fake uzi-fetcher over real TLS (one allowed URL, one the fetcher refuses as
// off_list), writes an output, submits a result, uploads the output, posts the result and reports
// completed. The scripted session stands in for the CLI: it emits the lane surface as its init frame
// (which the production init check verifies) and calls the MCP tool handlers directly, so the
// PreToolUse tool gate is built into the options but NOT consulted here; that gate's allow/deny
// behaviour is covered in job-runner.test.ts (the lane tool gate test).
//
// PRD #4322 M3: the same path with a Claude provider binding in place of the OAuth token (the
// operator-listed model channel). Those cases observe more (every posted message, every upload attempt
// with its bytes, the fake fetcher's received URLs and TCP connections) through an opt-in Capture, so the
// base case above is unchanged.

import { after, before, describe, it } from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { createHash, randomUUID } from "node:crypto";
import fs from "node:fs";
import https from "node:https";
import type { AddressInfo } from "node:net";
import os from "node:os";
import path from "node:path";
import { Readable } from "node:stream";
import type { Options as SdkOptions } from "@anthropic-ai/claude-agent-sdk";

import type { WorkerClient } from "../src/client.js";
import type { Config } from "../src/config.js";
import type { ChatRunner } from "../src/chat-runner.js";
import { ISOLATED_TOOLS } from "../src/isolated-executor.js";
import { JobRunner, laneJobSurface } from "../src/job-runner.js";
import type { JudgeRunner } from "../src/judge-runner.js";
import { createLogger, type Logger } from "../src/log.js";
import { Outbox } from "../src/outbox.js";
import type { ChatClaimResponse, ClaimResponse, JobFileUploadMeta, JobResultRequest, OutgoingMessage, StateRequest } from "../src/protocol.js";
import { providerKeyForms } from "../src/redact.js";
import type { ReviewRunner } from "../src/review-runner.js";
import type { RunRunner } from "../src/runner.js";
import type { SdkQueryFn } from "../src/sdk-executor.js";
import { Worker } from "../src/worker.js";
import { nullLogger, recordingLogger } from "./helpers.js";

// Assembled at runtime so no complete token-shaped literal sits in the source.
const CRED = "lane-e2e-cred-" + "0123456789abcdef";
const SUBMIT = "mcp__job__submit_job_result";
const sha = (b: Buffer | string): string => createHash("sha256").update(b).digest("hex");

let pkiDir: string;
let pki: { ca: string; key: string; cert: string };

function openssl(args: string[]): void {
  execFileSync("openssl", args, { cwd: pkiDir, stdio: ["ignore", "ignore", "pipe"] });
}

before(() => {
  pkiDir = fs.mkdtempSync(path.join(os.tmpdir(), "uzi-lane-pki-"));
  const ec = ["-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:prime256v1", "-nodes"];
  openssl(["req", "-x509", ...ec, "-keyout", "ca.key", "-out", "ca.crt", "-days", "2", "-subj", "/CN=lane-test-ca",
    "-addext", "basicConstraints=critical,CA:TRUE", "-addext", "keyUsage=critical,keyCertSign,cRLSign"]);
  openssl(["req", ...ec, "-keyout", "srv.key", "-out", "srv.csr", "-subj", "/CN=localhost"]);
  fs.writeFileSync(path.join(pkiDir, "ext.cnf"), "subjectAltName=DNS:localhost,IP:127.0.0.1\nbasicConstraints=CA:FALSE\nextendedKeyUsage=serverAuth\n");
  openssl(["x509", "-req", "-in", "srv.csr", "-CA", "ca.crt", "-CAkey", "ca.key", "-CAcreateserial", "-out", "srv.crt", "-days", "2", "-extfile", "ext.cnf"]);
  const read = (f: string): string => fs.readFileSync(path.join(pkiDir, f), "utf8");
  pki = { ca: read("ca.crt"), key: read("srv.key"), cert: read("srv.crt") };
});
after(() => fs.rmSync(pkiDir, { recursive: true, force: true }));

/** What the fake fetcher saw, for the cases that opt in: each received URL and each TCP connection. */
interface FetcherProbe {
  urls: string[];
  connections: number;
}

/** A fake uzi-fetcher over real TLS: serves docs.example.com, refuses every other host as off_list.
 *  With a `probe` it also records each received URL and counts every TCP connection (the server's
 *  `connection` event fires before the TLS handshake, so a socket the tool opened and dropped counts). */
async function fakeFetcher(
  onRequest: (outcome: "allowed" | "refused", url: string, auth: string | undefined) => void,
  page: Buffer,
  probe?: FetcherProbe,
): Promise<{ url: string; close: () => Promise<void> }> {
  const server = https.createServer({ key: pki.key, cert: pki.cert }, (req, res) => {
    let body = "";
    req.on("data", (c: Buffer) => (body += c.toString("utf8")));
    req.on("end", () => {
      const target = (JSON.parse(body) as { url: string }).url;
      probe?.urls.push(target);
      if (new URL(target).hostname === "docs.example.com") {
        onRequest("allowed", target, req.headers.authorization);
        res.writeHead(200, { "Content-Type": "text/html", "X-Uzi-Final-Url": target, "X-Uzi-Sha256": sha(page), "X-Uzi-Bytes": String(page.length) });
        res.end(page);
      } else {
        onRequest("refused", target, req.headers.authorization);
        res.writeHead(403, { "Content-Type": "application/json" });
        res.end(JSON.stringify({ error: "host is not on the site list", reason: "off_list" }));
      }
    });
  });
  server.on("tlsClientError", () => undefined);
  if (probe) server.on("connection", () => void probe.connections++);
  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
  return {
    url: `https://localhost:${(server.address() as AddressInfo).port}`,
    close: () =>
      new Promise((resolve) => {
        server.closeAllConnections();
        server.close(() => resolve());
      }),
  };
}

type Handler = (args: unknown, extra: unknown) => Promise<{ isError?: boolean; content: Array<{ text?: string }> }>;
function toolHandler(options: SdkOptions, server: string, tool: string): Handler {
  const servers = options.mcpServers as unknown as Record<string, { instance: { _registeredTools: Record<string, { handler: Handler }> } }>;
  return servers[server]!.instance._registeredTools[tool]!.handler;
}

interface Harness {
  order: string[];
  states: StateRequest[];
  results: JobResultRequest[];
  uploads: JobFileUploadMeta[];
  capabilities: string[] | undefined;
  workspace: { cwd?: string };
  fetcherAuth: Array<string | undefined>;
}

/** The extra observations the provider cases opt into. Kept apart from the Harness so the base case's
 *  own `JSON.stringify(h)` scan never walks SDK options or secrets this adds. */
interface Capture {
  /** Every message the run posted to the api, in order. */
  messages: OutgoingMessage[];
  /** Every upload attempt, with the bytes it streamed. */
  attempts: Array<{ meta: JobFileUploadMeta; bytes: Buffer }>;
  fetcher: FetcherProbe;
  /** The name of every WorkerClient member the process read, in order. A method call reads its member first, so
   *  this includes every call, and also a member the fake client does not define. */
  clientCalls: string[];
  /** The SDK session's env and tool list. */
  env?: Record<string, string | undefined>;
  tools?: readonly string[];
}
const newCapture = (): Capture => ({ messages: [], attempts: [], fetcher: { urls: [], connections: 0 }, clientCalls: [] });

/** A Claude provider binding as the claim decoder delivers it. */
const PROVIDER_BASE_URL = "https://gw.example.test/anthropic";
function providerBinding(key: string): Record<string, unknown> {
  return {
    provider_id: "p-1", revision: 3, engine: "claude", protocol: "anthropic_messages", base_url: PROVIDER_BASE_URL,
    auth_style: "bearer", credential: key, model_map: { haiku: { model: "corp-haiku" }, sonnet: { model: "corp-sonnet" } },
  };
}

interface LaneOpts {
  fetcher?: boolean;
  /** Run the claim on a Claude provider binding with this gateway key, in place of the OAuth token. */
  providerKey?: string;
  capture?: Capture;
  /** The logger the JobRunner writes to (default: a no-op one). */
  logger?: Logger;
  /** A terminal outbox for the JobRunner: each terminal report is journaled before it is sent. */
  outbox?: Outbox;
  /** Fail the input download with this message. */
  downloadError?: string;
  /** The api is unreachable for the terminal report: it is journaled (when an outbox is wired) and stays pending. */
  terminalDeliveryFails?: boolean;
}

/** Drive one claim through Worker dispatch with the given scripted session; resolves on the first
 *  terminal state report (observed event, not a sleep). */
async function runOnLane(script: (ctx: { options: SdkOptions; order: string[]; h: Harness }) => AsyncGenerator<unknown>, opts: LaneOpts = {}): Promise<Harness> {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "uzi-lane-job-"));
  const page = Buffer.from("<html>official datasheet: rated 5V</html>");
  const input = Buffer.from("the caller's input document");
  const cap = opts.capture;
  const h: Harness = { order: [], states: [], results: [], uploads: [], capabilities: undefined, workspace: {}, fetcherAuth: [] };
  const fetcher = await fakeFetcher((outcome, _url, auth) => {
    h.order.push(`fetch:${outcome}`);
    h.fetcherAuth.push(auth);
  }, page, cap?.fetcher);
  const caFile = path.join(dir, "fetcher-ca.pem");
  fs.writeFileSync(caFile, pki.ca);

  const inputFile = { id: randomUUID(), name: `${sha(input)}.txt`, display_name: "brief.txt", size: input.length, sha256: sha(input), content_type: "text/plain" };
  const claim = {
    run_id: randomUUID(),
    kind: "job",
    issue_iid: null,
    issue_title: "",
    issue_description: "",
    repo: undefined,
    secrets: opts.providerKey !== undefined
      ? { forge_pat: "", anthropic_oauth_token: "", provider: providerBinding(opts.providerKey) }
      : { forge_pat: "", anthropic_oauth_token: "sk-lane-fixture-model-credential" },
    last_seq: 0,
    agents: [],
    claim_generation: 4,
    budget_wall_seconds: 60,
    config: opts.providerKey !== undefined ? { default_model: "sonnet" } : {},
    isolated_fetch: { credential: CRED, profile: "vendor-docs", hosts: ["docs.example.com"] },
    job: { type: "research", title: "Check the datasheet", prompt: "Find the rated voltage.", inputs: [], files: [inputFile] },
  } as unknown as ClaimResponse;

  const controller = new AbortController();
  let finished!: () => void;
  const terminal = new Promise<void>((resolve) => (finished = resolve));
  let gave = false;
  const rawClient = {
    register: async (_n: string, _t: string, _m: number, _c?: string[], protocolCapabilities?: string[]) => {
      h.capabilities = protocolCapabilities;
      return {};
    },
    heartbeat: async () => {},
    claimRun: async (): Promise<ClaimResponse | null> => {
      if (gave) return null;
      gave = true;
      h.order.push("claim");
      return claim;
    },
    claimChat: async (): Promise<ChatClaimResponse | null> => null,
    reportState: async (_id: string, body: StateRequest) => {
      h.states.push(body);
      h.order.push(`state:${body.status}`);
      if (body.status === "completed" || body.status === "failed") {
        finished();
        if (opts.terminalDeliveryFails) throw new Error("connect ECONNRESET: api unreachable");
      }
      return { applied: true, status: body.status };
    },
    postMessages: async (_id: string, messages: OutgoingMessage[]) => {
      cap?.messages.push(...messages);
      return {};
    },
    getInputs: async () => ({ inputs: [], receipts: false }),
    ackInputs: async () => ({ active: true, inputs: [] }),
    applyInputs: async () => ({ active: true, inputs: [] }),
    downloadJobFile: async (_id: string, fileId: string, _g: number, sink: (body: Readable) => Promise<void>) => {
      h.order.push(`download:${fileId === inputFile.id ? "input" : fileId}`);
      if (opts.downloadError !== undefined) throw new Error(opts.downloadError);
      await sink(Readable.from([input]));
    },
    uploadJobFile: async (_id: string, meta: JobFileUploadMeta, body: Buffer | (() => Readable | Promise<Readable>)) => {
      const parts: Buffer[] = [];
      if (Buffer.isBuffer(body)) parts.push(body);
      else for await (const c of await body()) parts.push(Buffer.from(c as Uint8Array));
      cap?.attempts.push({ meta, bytes: Buffer.concat(parts) });
      h.uploads.push(meta);
      h.order.push(`upload:${meta.display_name}`);
      return { status: 201, file: { id: "f", display_name: meta.display_name, storage_name: `${meta.sha256}.txt`, content_type: "text/plain", byte_size: meta.size, sha256: meta.sha256, state: "attached", expires_at: null } };
    },
    postJobResult: async (_id: string, body: JobResultRequest) => {
      h.order.push("result");
      h.results.push(body);
    },
    hasFeature: () => false,
  };
  // With a capture, every member the process reads off the client is recorded by name, whether or not rawClient
  // defines it: rawClient has no credential-switch or fallback method, so recording only the members it defines
  // would let a call to one of those pass unseen.
  const client = (cap
    ? new Proxy(rawClient, {
        get(target, prop, receiver) {
          if (typeof prop === "string") cap.clientCalls.push(prop);
          return Reflect.get(target, prop, receiver);
        },
      })
    : rawClient) as unknown as WorkerClient;

  const queryFn = (({ options }: { options: SdkOptions }) => {
    h.workspace.cwd = options.cwd;
    if (cap) {
      cap.env = options.env as Record<string, string | undefined>;
      cap.tools = options.tools as readonly string[];
    }
    return script({ options, order: h.order, h });
  }) as unknown as SdkQueryFn;
  const jobRunner = new JobRunner(client, opts.logger ?? nullLogger(), {
    queryFn,
    jobsRoot: path.join(dir, "jobs"),
    batchMs: 5,
    cancelPollMs: 10,
    outputRetryDelaysMs: [1, 1],
    ...(opts.fetcher === false ? {} : { fetcherUrl: fetcher.url, fetcherCaFile: caFile }),
    ...(opts.outbox ? { outbox: opts.outbox, outboxTerminalMaxBytes: 1 << 20, gapFillMax: 100 } : {}),
    splitActive: false,
  });
  const config = {
    workerName: "w1",
    workerTemplate: "base",
    pollIntervalMs: 1,
    heartbeatIntervalMs: 5,
    chatPollMs: 1,
    chatSessions: 1,
    maxConcurrentRuns: 1,
    dockerWiring: {},
    fetcherUrl: fetcher.url,
    fetcherCaFile: caFile,
  } as unknown as Config;
  const runRunner = { resumePendingRecoveries: async () => {}, execute: async () => void h.order.push("RUN-RUNNER") } as unknown as RunRunner;
  const worker = new Worker(
    config, client, runRunner, {} as unknown as ChatRunner,
    { execute: async () => void h.order.push("JUDGE") } as unknown as JudgeRunner,
    { execute: async () => void h.order.push("REVIEW") } as unknown as ReviewRunner,
    recordingLogger().logger, () => ({ ok: true as const, missing: [] }),
    undefined, undefined, undefined, undefined, undefined, undefined, undefined, undefined,
    { execute: async () => void h.order.push("ISOLATED-RUNNER") } as never,
    jobRunner,
  );
  const done = worker.run(controller.signal);
  try {
    await terminal;
  } finally {
    controller.abort();
    await done;
    await fetcher.close();
    fs.rmSync(dir, { recursive: true, force: true });
  }
  return h;
}

const LANE_INIT = {
  type: "system",
  subtype: "init",
  tools: [...ISOLATED_TOOLS, SUBMIT],
  mcp_servers: [{ name: "uzi_fetch" }, { name: "job" }],
  plugins: [],
  agents: ["claude", "general-purpose", "statusline-setup"],
  skills: ["doctor"],
};
const RESULT_OK = { type: "result", subtype: "success", is_error: false, result: "done", usage: { input_tokens: 1, output_tokens: 1 }, modelUsage: {} };

describe("lane job end to end (PRD #1976)", { skip: process.platform !== "linux" ? "requires Linux descriptor-relative output opens" : false }, () => {
  it("claim, input download, an allowed fetch, a refused off-list fetch, output upload, result post, completed", async () => {
    let allowedPath = "";
    let sourceBytes = "";
    const h = await runOnLane(async function* ({ options }) {
      yield LANE_INIT;
      const fetchTool = toolHandler(options, "uzi_fetch", "fetch_url");
      const ok = await fetchTool({ url: "https://docs.example.com/datasheet.html" }, {});
      assert.notEqual(ok.isError, true, JSON.stringify(ok));
      const meta = JSON.parse(ok.content[0]!.text!) as { ok: boolean; path: string };
      allowedPath = meta.path;
      sourceBytes = fs.readFileSync(path.join(options.cwd!, meta.path), "utf8");
      const refused = await fetchTool({ url: "https://evil.example.net/x" }, {});
      assert.equal(refused.isError, true);
      assert.match(refused.content[0]!.text!, /off_list/);
      fs.writeFileSync(path.join(options.cwd!, "outputs", "findings.csv"), "voltage,5V\n");
      const res = await toolHandler(options, "job", "submit_job_result")(
        { status: "completed", report_md: "# Done\nRated 5V.", findings: [{ severity: "info", message_md: "5V", url: "https://docs.example.com/datasheet.html" }], output_files: ["outputs/findings.csv", meta.path] },
        {},
      );
      assert.notEqual(res.isError, true, JSON.stringify(res));
      yield RESULT_OK;
    });

    const pageSha = sha(sourceBytes);
    assert.equal(allowedPath, `sources/${pageSha}`, "the fetched page is saved under sources/<sha256>");
    assert.deepEqual(h.order, [
      "claim",
      "state:running",
      "download:input",
      "fetch:allowed",
      "fetch:refused",
      "upload:findings.csv",
      `upload:${pageSha}`,
      "result",
      "state:completed",
    ]);
    assert.ok(h.fetcherAuth.every((a) => a === `Bearer ${CRED}`), "the fetch credential rode only the fetcher requests");
    assert.equal(h.states.at(-1)!.claim_generation, 4);
    assert.equal(h.results.length, 1);
    assert.equal(h.results[0]!.claim_generation, 4);
    assert.match(h.results[0]!.report_md, /Rated 5V/);
    assert.ok(!JSON.stringify({ ...h, fetcherAuth: [] }).includes(CRED), "the credential is in no report, result or upload");
    assert.ok(h.capabilities?.includes("isolated_job_v1"), "the worker advertised isolated_job_v1 for this lane config");
    assert.ok(!h.order.includes("ISOLATED-RUNNER") && !h.order.includes("RUN-RUNNER"), "dispatched to the JobRunner only");
  });

  it("without the lane config on the worker the job is reported failed and nothing runs", async () => {
    let ran = false;
    const h = await runOnLane(
      async function* () {
        ran = true;
        yield RESULT_OK;
      },
      { fetcher: false },
    );
    assert.equal(ran, false);
    assert.deepEqual(h.order, ["claim", "state:failed"]);
    assert.match(h.states.at(-1)!.failure_reason ?? "", /UZI_FETCHER_URL/);
  });
});

// ── PRD #4322 M3: a Claude provider binding on the lane ─────────────────────────────────────────

// Assembled at runtime and prefixless: no complete provider-token-shaped literal in source. Every
// character is URL-safe, so the key can sit in a fetch URL's path or query.
const GW_KEY = ["gw", "lane", "test", "fixture", "value"].join("-");
const MASK = "***REDACTED***";

/** Every form of the key (and its JSON-escaped spelling) must be absent from `text`. */
function assertNoKey(key: string, text: string, what: string): void {
  for (const f of providerKeyForms(key)) {
    assert.ok(!text.includes(f), `${what}: a form of the key is present: ${f}`);
    assert.ok(!text.includes(JSON.stringify(f).slice(1, -1)), `${what}: a JSON-escaped form of the key is present: ${f}`);
  }
}

/**
 * Capture what the production logger writes (JSON lines that open with the `ts` member) to stdout and stderr while
 * `work` runs, and pass every other write on untouched: the test runner's own events travel over this process's
 * stdout, and a mock that swallowed all of it would lose the events of whatever test began or finished in the window.
 */
async function withLogCapture<T>(work: () => Promise<T>): Promise<{ value: T; lines: Array<Record<string, unknown>>; text: string }> {
  const chunks: string[] = [];
  const originals = [process.stdout.write, process.stderr.write] as const;
  const intercept = (original: typeof process.stdout.write, stream: NodeJS.WriteStream): typeof process.stdout.write =>
    ((chunk: unknown, ...rest: unknown[]): boolean => {
      if (typeof chunk === "string" && chunk.startsWith('{"ts":"')) { chunks.push(chunk); return true; }
      return (original as (...a: unknown[]) => boolean).call(stream, chunk, ...rest);
    }) as typeof process.stdout.write;
  process.stdout.write = intercept(originals[0], process.stdout);
  process.stderr.write = intercept(originals[1], process.stderr);
  let value: T;
  try { value = await work(); } finally { process.stdout.write = originals[0]; process.stderr.write = originals[1]; }
  const lines = chunks.flatMap((c) => c.split("\n").filter(Boolean)).map((l) => JSON.parse(l) as Record<string, unknown>);
  return { value, lines, text: chunks.join("") };
}

describe("provider lane job end to end (PRD #4322 M3)", { skip: process.platform !== "linux" ? "requires Linux descriptor-relative output opens" : false }, () => {
  const CLEAN_URL = "https://docs.example.com/datasheet.html";
  const KEYED_URL = `https://docs.example.com/search?q=${GW_KEY}`;
  const PRICED = {
    ...RESULT_OK, total_cost_usd: 1.25,
    usage: { input_tokens: 123, output_tokens: 45, cache_read_input_tokens: 678, cache_creation_input_tokens: 91 },
    modelUsage: { "corp-sonnet": { inputTokens: 123, outputTokens: 45, cacheReadInputTokens: 678, cacheCreationInputTokens: 91, webSearchRequests: 3, costUSD: 0.5 } },
  };

  it("runs on the gateway env, fetches a clean page, refuses a key-bearing fetch before any socket, and publishes no key anywhere", async () => {
    const cap = newCapture();
    // What the scripted session saw. It records and never asserts: a failed assertion inside the generator would fail
    // the job instead of the test, and the checks below run on the finished run.
    const fetchOutcomes: Array<{ isError: boolean; text: string }> = [];
    let sourceBytes: string | undefined;
    let submit: { isError: boolean; text: string } | undefined;
    const h = await runOnLane(async function* ({ options }) {
      yield LANE_INIT;
      const fetchTool = toolHandler(options, "uzi_fetch", "fetch_url");
      const clean = await fetchTool({ url: CLEAN_URL }, {});
      fetchOutcomes.push({ isError: clean.isError === true, text: clean.content[0]?.text ?? "" });
      try {
        const meta = JSON.parse(clean.content[0]?.text ?? "{}") as { path?: string };
        sourceBytes = meta.path ? fs.readFileSync(path.join(options.cwd!, meta.path), "utf8") : undefined;
      } catch { /* the fetch outcome above already says what went wrong */ }
      const keyed = await fetchTool({ url: KEYED_URL }, {});
      fetchOutcomes.push({ isError: keyed.isError === true, text: keyed.content[0]?.text ?? "" });
      yield { type: "assistant", message: { role: "assistant", content: [{ type: "text", text: `the gateway echoed ${GW_KEY}` }] } };
      fs.writeFileSync(path.join(options.cwd!, "outputs", "clean.txt"), "clean sibling");
      fs.writeFileSync(path.join(options.cwd!, "outputs", "leak.txt"), `x ${GW_KEY} y`);
      const res = await toolHandler(options, "job", "submit_job_result")({
        status: "completed",
        report_md: `report ${GW_KEY}`,
        findings: [{ severity: "info", message_md: `finding ${GW_KEY}`, url: CLEAN_URL }],
        output_files: ["outputs/leak.txt", "outputs/clean.txt"],
      }, {});
      submit = { isError: res.isError === true, text: res.content[0]?.text ?? "" };
      yield PRICED;
    }, { providerKey: GW_KEY, capture: cap });

    // 1. The expected records were emitted, so the absence checks below are not vacuous.
    assert.equal(fetchOutcomes.length, 2, "both fetch outcomes were recorded");
    assert.equal(submit?.isError, false, JSON.stringify(submit));
    assert.equal(h.states.at(-1)!.status, "completed", JSON.stringify(h.states.at(-1)));
    assert.equal(h.results.length, 1, "the result was posted");
    assert.ok(cap.messages.some((m) => JSON.stringify(m.payload).includes(`the gateway echoed ${MASK}`)), "the assistant text was posted, scrubbed");
    assert.equal(cap.messages.filter((m) => "usage" in (m.payload as Record<string, unknown>)).length, 1, "the usage frame was posted once");
    assert.deepEqual(cap.attempts.map((a) => a.meta.display_name), ["clean.txt"], "only the clean sibling was uploaded");
    assert.deepEqual(cap.attempts[0]!.bytes, Buffer.from("clean sibling"));

    // 2. The fetch sequence: a clean on-list URL went through; the key-bearing one was refused before any socket.
    const [clean, keyed] = fetchOutcomes as [{ isError: boolean; text: string }, { isError: boolean; text: string }];
    assert.equal(clean.isError, false, clean.text);
    const cleanMeta = JSON.parse(clean.text) as { ok: boolean; path: string };
    assert.equal(cleanMeta.ok, true);
    assert.ok(sourceBytes !== undefined, "the saved source was readable");
    assert.equal(cleanMeta.path, `sources/${sha(sourceBytes)}`, "the page is saved under sources/<sha256>");
    // What reached the fetcher first: a key-bearing request that got through shows here as a second fetch, connection and URL.
    assert.deepEqual(h.order.filter((e) => e.startsWith("fetch:")), ["fetch:allowed"], "exactly one fetch reached the fetcher");
    assert.equal(cap.fetcher.connections, 1, "exactly one TCP connection: the refused fetch opened none");
    assert.deepEqual(cap.fetcher.urls, [CLEAN_URL], "the fetcher received the clean URL and nothing else");
    assert.equal(keyed.isError, true);
    assert.equal((JSON.parse(keyed.text) as { reason?: string }).reason, "provider_key_in_url");
    assert.ok(!keyed.text.includes(GW_KEY), "the refusal never echoes the key");
    assert.deepEqual(h.order, ["claim", "state:running", "download:input", "fetch:allowed", "upload:clean.txt", "result", "state:completed"]);
    assert.ok(h.fetcherAuth.every((a) => a === `Bearer ${CRED}`), "only the lane fetch credential rode the fetcher request");

    // 3. The key is in no body the run sent anywhere.
    assert.match(h.results[0]!.report_md, /^report \*\*\*REDACTED\*\*\*$/);
    assert.deepEqual(h.results[0]!.refused_outputs, [{ display_name: "leak.txt", reason: "worker_unreadable" }]);
    const bodies = JSON.stringify([h.states, cap.messages, h.results, cap.attempts.map((a) => [a.meta, a.bytes.toString("latin1")]), cap.fetcher.urls, h.fetcherAuth]);
    assertNoKey(GW_KEY, bodies, "a posted body");

    // 4. The posted usage reports tokens, never a provider cost.
    const usage = cap.messages.find((m) => "usage" in (m.payload as Record<string, unknown>))!.payload as Record<string, unknown>;
    assert.ok(!Object.hasOwn(usage, "total_cost_usd"), "no top-level cost");
    assert.equal((usage["usage"] as Record<string, unknown>)["input_tokens"], 123, "the token counters survive");
    const perModel = (usage["modelUsage"] as Record<string, Record<string, unknown>>)["corp-sonnet"]!;
    assert.equal(perModel["inputTokens"], 123);
    assert.ok(!Object.hasOwn(perModel, "costUSD"), "no per-model cost");

    // 5. The session ran on the gateway: provider env, no vendor token, the closed lane surface.
    const env = cap.env!;
    assert.equal(env.ANTHROPIC_BASE_URL, PROVIDER_BASE_URL);
    assert.equal(env.ANTHROPIC_AUTH_TOKEN, GW_KEY);
    assert.equal(env.CLAUDE_CODE_OAUTH_TOKEN, undefined);
    for (const knob of ["CLAUDE_CODE_DISABLE_BUNDLED_SKILLS", "CLAUDE_CODE_DISABLE_EXPLORE_PLAN_AGENTS", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC"]) {
      assert.equal(env[knob], "1", knob);
    }
    assert.deepEqual(cap.tools, [...laneJobSurface().tools]);
    assert.ok(!h.order.includes("ISOLATED-RUNNER") && !h.order.includes("RUN-RUNNER"), "dispatched to the JobRunner only");
  });

  // PRD #4320 D11 on the lane: a gateway 429 or 529 is the provider gateway limit, a plain terminal failure with no
  // reset time. It never parks the run and never reads as a vendor limit.
  for (const status of [429, 529]) {
    it(`a gateway ${status} ends the job as the provider gateway limit: failed, no reset, no vendor limit, no park or switch`, async () => {
      const cap = newCapture();
      const h = await runOnLane(async function* () {
        yield LANE_INIT;
        yield { type: "result", subtype: "success", is_error: true, result: "gateway error", api_error_status: status };
      }, { providerKey: GW_KEY, capture: cap });
      assert.deepEqual(h.states.map((s) => s.status), ["running", "failed"], "the run reported running, then failed, and nothing else");
      const last = h.states.at(-1)!;
      assert.equal(last.rate_limit_type, "provider_gateway_limit");
      assert.equal(last.limit_resets_at, undefined);
      assert.deepEqual(h.states.filter((s) => s.rate_limit_type !== undefined && s.rate_limit_type !== "provider_gateway_limit"), [], "no report carries a vendor limit type");
      assert.ok(!h.states.some((s) => (s.status as string) === "limit_wait"));
      assert.ok(cap.clientCalls.includes("reportState"), "the recorder saw the run's own client calls, so the absence below is not vacuous");
      assert.deepEqual(cap.clientCalls.filter((c) => /switch|fallback/i.test(c)), [], "no credential-switch or fallback call");
      assert.ok(!h.order.includes("result"), "no result was posted");
    });
  }
});

describe("provider lane job: the production log scrubs the key (PRD #4322 M3)", () => {
  it("an input-download failure that echoes the key is logged scrubbed: the key is registered for the whole claim", async () => {
    const cap = newCapture();
    const { value: h, lines, text } = await withLogCapture(() =>
      runOnLane(async function* () { yield RESULT_OK; }, {
        providerKey: GW_KEY, capture: cap, logger: createLogger("info"), downloadError: `the gateway said ${GW_KEY} is not allowed`,
      }));
    // The records were written: the setup-failure line reached the log and the failed report was sent.
    const setup = lines.filter((l) => l["msg"] === "job workspace setup failed");
    assert.equal(setup.length, 1, "the setup-failure record was logged once");
    assert.ok(String(setup[0]!["error"]).includes(MASK), "the record carries the error, scrubbed");
    assert.equal(h.states.at(-1)!.status, "failed");
    assert.ok((h.states.at(-1)!.failure_reason ?? "").includes(MASK), "the failed reason carries the error, scrubbed");
    assertNoKey(GW_KEY, text, "the production log");
    assertNoKey(GW_KEY, JSON.stringify([h.states, cap.messages]), "a posted body");
  });

  // PRD #4322 D33: the plain logger scrubs a record once and never rescans, so the mask one registered secret leaves, followed by
  // a suffix, can spell another secret. Here the key is the mask plus a suffix and the error text is the lane fetch credential
  // plus that suffix: the scrub turns the text into the key itself. Every sink of the provider-bound lane claim checks what its scrub
  // left: the guarded run logger writes the fixed withheld line, the batcher drops the message (a fixed warn line says so), and the
  // text redactor gives the failed report and its journaled terminal the fixed withheld text. None of them fails the job.
  it("an input-download failure whose scrubbed text spells the key (the mask plus a suffix) reaches no log line, posted message, failure reason or outbox record", async () => {
    const suffix = ["-rebuilt", "0123456789"].join("-");
    const key = MASK + suffix;
    const root = fs.mkdtempSync(path.join(os.tmpdir(), "uzi-lane-rebuilt-"));
    try {
      const outbox = new Outbox({ root: path.join(root, "outbox"), log: nullLogger(), runMaxBytes: 1e6, maxBytes: 1e6, retentionMs: 86_400_000 });
      await outbox.init();
      const cap = newCapture();
      const { value: h, lines, text } = await withLogCapture(() =>
        runOnLane(async function* () { yield RESULT_OK; }, {
          providerKey: key, capture: cap, logger: createLogger("info"), downloadError: `the gateway said ${CRED}${suffix}`, outbox, terminalDeliveryFails: true,
        }));
      // The records were emitted, so the absence checks below are not vacuous: the job failed at its setup, the log holds the fixed
      // withheld line in place of that record, the batcher refused the error message it was handed, and the terminal is journaled.
      const failed = h.states.filter((s) => s.status === "failed");
      assert.equal(failed.length, 1, "one failed report was sent");
      const withheld = lines.filter((l) => l["msg"] === "log record withheld: provider key form");
      assert.equal(withheld.length, 1, "exactly one log record was replaced by the fixed withheld line");
      assert.equal(withheld[0]!["level"], "warn", "it replaced the setup-failure warning");
      assert.deepEqual(Object.keys(withheld[0]!).sort(), ["level", "msg", "ts"], "the withheld line holds only logger-generated values");
      assert.deepEqual(lines.filter((l) => l["msg"] === "job workspace setup failed"), [], "the setup-failure record itself was not written");
      const refused = lines.filter((l) => l["msg"] === "provider-bound run message refused; not delivered");
      assert.equal(refused.length, 1, "the batcher refused one message");
      assert.equal(refused[0]!["reason"], "key_form");
      const pending = outbox.listPendingTerminals();
      assert.equal(pending.length, 1, "the terminal is journaled and pending");
      const journal = await outbox.readTerminalJournal(pending[0]!.run_id, pending[0]!.claim_generation);
      assert.ok(journal, "the journal is readable");

      assert.equal(failed[0]!.failure_reason, "the text was withheld: it carried a form of the run's provider key");
      assertNoKey(key, text, "the production log");
      assertNoKey(key, JSON.stringify([h.states, cap.messages]), "a posted body");
      assert.deepEqual(cap.messages.filter((m) => m.kind === "error"), [], "the error message was dropped, not posted in any spelling");
      assertNoKey(key, JSON.stringify(journal), "the outbox record");
      assert.ok(JSON.stringify(journal).includes("the text was withheld"), "the journaled terminal carries the fixed text");
    } finally {
      fs.rmSync(root, { recursive: true, force: true });
    }
  });
});

describe("provider lane job: the result fields are checked after the scrub (PRD #4322 M3)", { skip: process.platform !== "linux" ? "requires Linux descriptor-relative output opens" : false }, () => {
  const submitReport = (report: string) => async function* ({ options }: { options: SdkOptions }): AsyncGenerator<unknown> {
    yield LANE_INIT;
    await toolHandler(options, "job", "submit_job_result")({ status: "completed", report_md: report, findings: [], output_files: [] }, {});
    yield RESULT_OK;
  };
  it("a report whose scrubbed text spells the key (the lane credential plus a suffix) is posted as the fixed withheld text", async () => {
    const suffix = ["-report", "0123456789"].join("-");
    const key = MASK + suffix;
    const cap = newCapture();
    // The suffix twice: the report is scrubbed at submit and again when posted, and a single suffix would be masked by the
    // second plain scrub; with two, the plain scrubs still spell the key, so the no-key check below bites without the wrapper.
    const h = await runOnLane(submitReport(`report ${CRED}${suffix}${suffix}`), { providerKey: key, capture: cap });
    assert.equal(h.results.length, 1, "the result was posted");
    assert.equal(h.results[0]!.report_md, "the text was withheld: it carried a form of the run's provider key");
    assertNoKey(key, JSON.stringify([h.states, h.results, cap.messages]), "a posted body");
  });
  // Submits one finding and records what the tool answered, so a rejection is visible next to the posted result.
  const submitFinding = (finding: Record<string, unknown>, replies: string[]) => async function* ({ options }: { options: SdkOptions }): AsyncGenerator<unknown> {
    yield LANE_INIT;
    const r = await toolHandler(options, "job", "submit_job_result")({ status: "completed", report_md: "report", findings: [finding], output_files: [] }, {});
    replies.push(`${r.isError === true ? "error" : "ok"}: ${r.content.map((c) => c.text ?? "").join(" ")}`);
    yield RESULT_OK;
  };
  const findingSuffix = ["-finding", "plain", "words"].join("-");
  it("a finding url whose scrubbed text spells the key is posted without the url, not rejected", async () => {
    const key = MASK + findingSuffix;
    const cap = newCapture();
    const replies: string[] = [];
    const url = "https://docs.example.com/p?q=" + CRED + findingSuffix + findingSuffix;
    const h = await runOnLane(submitFinding({ severity: "warning", message_md: "a finding", url }, replies), { providerKey: key, capture: cap });
    assert.equal(h.results.length, 1, `the result was posted; the tool said ${replies.join(" | ")}`);
    assert.equal(h.results[0]!.findings.length, 1);
    const posted = h.results[0]!.findings[0]!;
    assert.equal(posted.severity, "warning");
    assert.equal(posted.message_md, "a finding");
    assert.ok(!("url" in posted), "the finding carries no url");
    assert.equal(h.states.at(-1)!.status, "completed", JSON.stringify(h.states.at(-1)));
    assertNoKey(key, JSON.stringify([h.states, h.results, cap.messages, replies]), "a posted body");
  });
  it("a finding url that is the withheld marker text itself, with no key involved, is still rejected as not a URL", async () => {
    const cap = newCapture();
    const replies: string[] = [];
    const marker = "the text was withheld: it carried a form of the run's provider key";
    const h = await runOnLane(submitFinding({ severity: "info", message_md: "m", url: marker }, replies), { providerKey: GW_KEY, capture: cap });
    assert.equal(h.results.length, 0, "nothing was posted");
    assert.ok(replies[0]!.startsWith("error: ") && replies[0]!.includes("url is not a valid URL"), replies.join(" | "));
  });
  it("a key-carrying url together with a file is still rejected as naming both", async () => {
    const key = MASK + findingSuffix;
    const cap = newCapture();
    const replies: string[] = [];
    const url = "https://docs.example.com/p?q=" + CRED + findingSuffix + findingSuffix;
    const h = await runOnLane(submitFinding({ severity: "info", message_md: "m", url, file: "a.txt" }, replies), { providerKey: key, capture: cap });
    assert.equal(h.results.length, 0, "nothing was posted");
    assert.ok(replies[0]!.startsWith("error: ") && replies[0]!.includes("a finding names a url or a file, not both"), replies.join(" | "));
  });
  it("a key-carrying url with a disallowed scheme is still rejected", async () => {
    const key = MASK + findingSuffix;
    const cap = newCapture();
    const replies: string[] = [];
    const url = "ftp://docs.example.com/p?q=" + CRED + findingSuffix + findingSuffix;
    const h = await runOnLane(submitFinding({ severity: "info", message_md: "m", url }, replies), { providerKey: key, capture: cap });
    assert.equal(h.results.length, 0, "nothing was posted");
    assert.ok(replies[0]!.startsWith("error: ") && replies[0]!.includes("url must be an http or https URL"), replies.join(" | "));
    assertNoKey(key, JSON.stringify([h.states, h.results, cap.messages, replies]), "a posted body");
  });
  it("a key-carrying url with userinfo is still rejected", async () => {
    const key = MASK + findingSuffix;
    const cap = newCapture();
    const replies: string[] = [];
    const url = "https://someone@docs.example.com/p?q=" + CRED + findingSuffix + findingSuffix;
    const h = await runOnLane(submitFinding({ severity: "info", message_md: "m", url }, replies), { providerKey: key, capture: cap });
    assert.equal(h.results.length, 0, "nothing was posted");
    assert.ok(replies[0]!.startsWith("error: ") && replies[0]!.includes("url must not carry credentials"), replies.join(" | "));
    assertNoKey(key, JSON.stringify([h.states, h.results, cap.messages, replies]), "a posted body");
  });
  it("a report whose scrub runs out of its work budget is posted as the budget marker, not as a key form", async () => {
    // A long periodic key against a long periodic text that holds no form of it: the plain scrub gives up and returns its
    // budget marker. The marker holds no key form, so the lane must not claim one.
    const key = "ab".repeat(2047) + "ac";
    const report = ("ab".repeat(2047) + "ad").repeat(25);
    const cap = newCapture();
    const h = await runOnLane(submitReport(report), { providerKey: key, capture: cap });
    assert.equal(h.results.length, 1, "the result was posted");
    assert.equal(h.results[0]!.report_md, "[withheld: redaction work budget exceeded]");
  });
});

describe("provider lane job: a session refused at init publishes only the fixed code (PRD #4322 M3)", () => {
  const SUFFIX = ["-reconstructed", "0123456789"].join("-");
  // (a) an extra tool named as the key; (b) an extra tool named as the lane fetch credential plus a suffix, where the
  // key is the redaction marker plus that suffix: masking the credential in the old message would write the key itself.
  for (const [name, key, extraTool] of [
    ["an extra tool named as the key", GW_KEY, GW_KEY],
    ["an extra tool named as the lane credential plus a suffix, where the redaction of the credential spells the key", MASK + SUFFIX, CRED + SUFFIX],
  ] as const) {
    it(`${name}: the failed reason is the fixed code, and the key is in no log, report or outbox record`, async () => {
      const root = fs.mkdtempSync(path.join(os.tmpdir(), "uzi-lane-refused-"));
      try {
        const outbox = new Outbox({ root: path.join(root, "outbox"), log: nullLogger(), runMaxBytes: 1e6, maxBytes: 1e6, retentionMs: 86_400_000 });
        await outbox.init();
        const cap = newCapture();
        const { value: h, lines, text } = await withLogCapture(() =>
          runOnLane(async function* () { yield { ...LANE_INIT, tools: [...LANE_INIT.tools, extraTool] }; }, {
            providerKey: key, capture: cap, logger: createLogger("info"), outbox, terminalDeliveryFails: true,
          }));
        // The records were emitted: the refusal line, the failed report, and the journaled terminal.
        const refusal = lines.filter((l) => l["msg"] === "job lane session refused; aborting");
        assert.equal(refusal.length, 1, "the refusal was logged once");
        assert.equal(refusal[0]!["code"], "init_tools");
        assert.ok(!("reason" in refusal[0]!), "the log record carries the code, not the message");
        const failed = h.states.filter((s) => s.status === "failed");
        assert.equal(failed.length, 1, "one failed report was sent");
        const pending = outbox.listPendingTerminals();
        assert.equal(pending.length, 1, "the terminal is journaled and pending");
        const journal = await outbox.readTerminalJournal(pending[0]!.run_id, pending[0]!.claim_generation);
        assert.ok(journal, "the journal is readable");

        assert.equal(failed[0]!.failure_reason, "the isolated job session was refused: init_tools");
        assertNoKey(key, text, "the production log");
        assertNoKey(key, JSON.stringify(h.states), "the failed-state payload");
        assertNoKey(key, JSON.stringify(journal), "the outbox record");
        assertNoKey(key, JSON.stringify(cap.messages), "a posted message");
      } finally {
        fs.rmSync(root, { recursive: true, force: true });
      }
    });
  }
});
