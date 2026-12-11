import { after, describe, it } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import http from "node:http";
import type { AddressInfo } from "node:net";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { query } from "@anthropic-ai/claude-agent-sdk";
import type { Options } from "@anthropic-ai/claude-agent-sdk";
import { buildSdkEnv, type SdkCredential } from "../src/sdk-env.js";
import {
  LEVELS, bodyKeys, findControlRequest, harnessDiagnostic, noControlFailure, projectRequest, readWireFixture,
  type CapturedRequest, type Level, type LevelProjection,
} from "./provider-effort-wire-capture.js";

// Issue #5112: which effort fields does the REAL pinned Claude CLI send to a provider gateway?
// The provider Test effort check builds its request from fixtures/provider-effort-wire/wire.json;
// this capture drives the real bundled CLI through `query()` with the provider-mode env uzi builds
// (buildSdkEnv) and `options.effort` set to each level, against a loopback gateway that answers 400
// so the CLI stops quickly, and asserts the allowlisted projection of the first matching request
// equals the committed fixture. It never rewrites the fixture: a pin bump that changes the wire turns
// this red and the fixture is then updated by hand.
//
// Positive control: for each level the test needs a request that hit the messages path with the
// synthetic key in the credential header of the auth style, a JSON content-type, the haiku slot's
// mapped model and a unique per-level marker in the prompt. No such request fails the test.
// CLAUDE_CODE_MAX_RETRIES=0 is test-only: the first request is the one that is projected.
//
// The harness error and stderr are kept as a bounded, sanitised diagnostic (never the key). When no
// request meets the positive control, a diagnostic that names effort fails the level as a harness
// refusal before sending (the plan's Decision 9 contingency); any other diagnostic fails it as a
// missing request. Both are fail-closed: no fixture entry is ever produced.

const DRIVE_BUDGET_MS = 60_000;
const GATEWAY_PREFIX = "/gw";
const HAIKU_MODEL = "corp-haiku";
// Assembled at runtime from plain words: no provider-token-shaped literal in source.
const KEY = ["gw", "effort", "fixture", "words"].join("-");
const STDERR_KEEP_CHARS = 4_000;

class Gateway {
  readonly seen: CapturedRequest[] = [];
  private readonly server: http.Server;
  constructor() {
    this.server = http.createServer((req, res) => {
      req.socket.on("error", () => {});
      const chunks: Buffer[] = [];
      req.on("data", (c: Buffer) => chunks.push(c));
      req.on("end", () => {
        this.seen.push({ url: req.url ?? "", headers: req.headers, body: Buffer.concat(chunks).toString("utf8") });
        res.writeHead(400, { "content-type": "application/json" });
        res.end(JSON.stringify({ type: "error", error: { type: "invalid_request_error", message: "the capture gateway refuses every request" } }));
      });
    });
  }
  async listen(): Promise<string> {
    await new Promise<void>((r) => this.server.listen(0, "127.0.0.1", r));
    this.server.unref();
    return `http://127.0.0.1:${(this.server.address() as AddressInfo).port}`;
  }
  async close(): Promise<void> {
    this.server.closeAllConnections();
    await new Promise<void>((resolve, reject) => this.server.close((e) => (e ? reject(e) : resolve())));
  }
}

function credential(baseUrl: string, authStyle: "bearer" | "x_api_key"): SdkCredential {
  return { kind: "provider", baseUrl, authStyle, key: KEY, modelMap: { sonnet: { model: "corp-sonnet" }, haiku: { model: HAIKU_MODEL } } };
}

const marker = (authStyle: string, level: Level): string => `EFFORT-WIRE-${authStyle}-${level}-marker`;

describe("provider effort wire capture: the pinned Claude CLI (issue #5112)", () => {
  const fixture = readWireFixture();
  const roots: string[] = [];
  const observed: Record<string, Partial<Record<Level, LevelProjection>>> = {};
  const clis = new Set<string>();
  after(() => { for (const r of roots) fs.rmSync(r, { recursive: true, force: true }); });

  /** Drive the real CLI once at `level` and return what the gateway recorded plus the harness diagnostic. */
  async function drive(authStyle: "bearer" | "x_api_key", level: Level): Promise<{ requests: CapturedRequest[]; diagnostic: string }> {
    const gw = new Gateway();
    const origin = await gw.listen();
    const root = fs.mkdtempSync(path.join(os.tmpdir(), "uzi-wire-it-"));
    roots.push(root);
    const home = path.join(root, "home");
    const worktree = path.join(root, "worktree");
    const tmp = path.join(root, "tmp");
    for (const d of [path.join(home, ".claude"), worktree, tmp]) fs.mkdirSync(d, { recursive: true });
    fs.writeFileSync(path.join(home, ".claude", "settings.json"), "{}\n");
    const env = {
      ...buildSdkEnv(credential(`${origin}${GATEWAY_PREFIX}`, authStyle), home),
      TMPDIR: tmp,
      NO_PROXY: "127.0.0.1",
      no_proxy: "127.0.0.1",
      CLAUDE_CODE_MAX_RETRIES: "0",
    } as Record<string, string | undefined>;
    let stderr = "";
    let caught: unknown;
    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(), DRIVE_BUDGET_MS);
    const options: Options = {
      cwd: worktree,
      env,
      model: "haiku",
      effort: level,
      permissionMode: "bypassPermissions",
      allowDangerouslySkipPermissions: true,
      settingSources: [],
      stderr: (data: string) => { stderr = (stderr + data).slice(-STDERR_KEEP_CHARS); },
      abortController: controller,
    };
    try {
      for await (const m of query({ prompt: `${marker(authStyle, level)} say ok`, options })) void m;
    } catch (e) {
      // The gateway refuses every request, so an error is expected; the recorded requests are the
      // evidence and the error is kept only as a diagnostic for a missing positive control.
      caught = e;
    } finally {
      clearTimeout(timer);
      await gw.close();
    }
    const diagnostic = harnessDiagnostic({ error: caught, stderr, redact: [KEY, marker(authStyle, level), root] });
    assert.ok(!diagnostic.includes(KEY), "the harness diagnostic never carries the key");
    return { requests: gw.seen, diagnostic };
  }

  for (const authStyle of ["bearer", "x_api_key"] as const) {
    // Five levels at DRIVE_BUDGET_MS each (300 s worst case) plus slack, kept under the hung-file
    // window the agent-report timeout guard enforces (DEFAULT_STALL_MS - 120 s).
    it(`${authStyle}: the effort projection of every level equals the fixture`, { timeout: 7 * 60_000 }, async (t) => {
      observed[authStyle] = {};
      for (const level of LEVELS) {
        const { requests, diagnostic } = await drive(authStyle, level);
        let request: CapturedRequest;
        try {
          request = findControlRequest(requests, {
            pathname: `${GATEWAY_PREFIX}/v1/messages`, authStyle, key: KEY, model: HAIKU_MODEL,
            marker: marker(authStyle, level), promptField: "messages",
          });
        } catch (e) {
          throw noControlFailure(level, diagnostic, e as Error);
        }
        const projection = projectRequest("anthropic_messages", request);
        t.diagnostic(`${level}: top-level keys ${JSON.stringify(bodyKeys(request))}`);
        const cli = /^claude-cli\/(\S+)/.exec(String(request.headers["user-agent"] ?? ""))?.[1];
        assert.ok(cli, "the request names the CLI version in its user-agent");
        clis.add(cli);
        observed[authStyle][level] = projection;
        assert.deepEqual(projection, fixture.protocols.anthropic_messages.levels[level],
          `${authStyle} ${level}: the captured projection differs from the fixture; observed ${JSON.stringify(projection)}`);
      }
    });
  }

  it("the projection is identical across both auth styles", () => {
    assert.deepEqual(observed.bearer, observed.x_api_key);
    assert.equal(Object.keys(observed.bearer ?? {}).length, LEVELS.length, "every level was captured");
  });

  it("the fixture records the SDK and CLI versions that were captured", () => {
    const sdk = JSON.parse(fs.readFileSync(
      fileURLToPath(new URL("../node_modules/@anthropic-ai/claude-agent-sdk/package.json", import.meta.url)), "utf8")) as { version: string };
    assert.equal(fixture.captured_with.claude_agent_sdk, sdk.version);
    assert.deepEqual([...clis], [fixture.captured_with.claude_cli]);
  });
});
