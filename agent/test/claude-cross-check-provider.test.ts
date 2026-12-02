// PRD #4322 M2b (D33, D34): the provider-bound path of the Claude checker engine, driven through
// ClaudeCrossCheck.run with an injected queryFn, at both stages (plan and code).
//
//   D34: a provider-bound check sets no outputFormat, so its verdict is the raw `result` text, and the
//        StructuredOutput carrier leaves every surface (the SDK options, the init check, the read budget).
//   D33: an init or result frame is walked (FRAME_WALK_LIMITS) before anything projects it, and the verdict
//        text goes through guardedProviderVerdict before any validator parses it.
//
// The final sinks of a verdict (pin (e)) belong to CrossCheckRunner and are not exercised here. Every key
// and token below is assembled from fragments at run time.
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import type { HookInput, HookJSONOutput, Options as SdkOptions } from "@anthropic-ai/claude-agent-sdk";
import { ClaudeCrossCheck } from "../src/claude-cross-check.js";
import { boundedWalk, FRAME_WALK_LIMITS } from "../src/bounded-json.js";
import { CheckActivityRecorder } from "../src/cross-check-activity.js";
import { CrossCheckConfinementError } from "../src/cross-check-confinement.js";
import { crossCheckDiagnostic } from "../src/cross-check-diagnostic.js";
import { CODE_VERDICT_SCHEMA, CrossCheckMalformedError, PLAN_VERDICT_SCHEMA, validateCodeFindings, validateVerdict } from "../src/codex/cross-check.js";
import { CrossCheckCheckerUnavailableError } from "../src/codex/model-rejection.js";
import { CODE_COVERAGE_LIMITS } from "../src/code-cross-check-coverage.js";
import { InvalidEvalGradeResult } from "../src/eval-grade-contract.js";
import { PROVIDER_LANE_UNSUPPORTED } from "../src/provider-binding.js";
import { providerKeyForms } from "../src/redact.js";
import type { ClaimClaudeProviderBinding, ClaimResponse } from "../src/protocol.js";
import type { SdkQueryFn } from "../src/sdk-executor.js";
import type { Logger } from "../src/log.js";
import { nullLogger } from "./helpers.js";

const SCRATCH = path.resolve(import.meta.dirname, "../../.uzi/scratch");
fs.mkdirSync(SCRATCH, { recursive: true });

// The gateway key carries a "/" so its JSON-slash and percent forms differ from the raw one.
const KEY = ["gw", "k".repeat(20), "9f3a1c7e/x"].join("-");
const FORMS = providerKeyForms(KEY);
const SLASH = FORMS.find((f) => f.includes("\\/"))!;
const PCT = FORMS.find((f) => f.includes("%2F"))!;
const MASK = "***REDACTED***";
const PAT = ["forge", "pat", "fixture", "0001"].join("-");
const OAUTH = ["oauth", "fixture", "0002"].join("-");
const CODEX = ["codex", "fixture", "0003"].join("-");
const escaped = (s: string): string => [...s].map((c) => "\\u" + c.charCodeAt(0).toString(16).padStart(4, "0")).join("");

type Stage = "plan" | "code";
const STAGES: readonly Stage[] = ["plan", "code"];

const binding = (): ClaimClaudeProviderBinding => ({
  provider_id: "p-1", revision: 2, engine: "claude", protocol: "anthropic_messages", base_url: "https://gw.example.test/anthropic",
  auth_style: "bearer", credential: KEY,
  model_map: { opus: { model: "corp-opus" }, sonnet: { model: "corp-sonnet" }, haiku: { model: "corp-haiku" } },
});

function claim(stage: Stage, vendor = false, over: Partial<ClaimResponse> = {}): ClaimResponse {
  const cross = stage === "plan"
    ? { stage: "plan", lead_run_id: "lead", round: 1, candidate_digest: "digest", deadline_at: "2099-01-01T00:00:00Z", plan_md: "Plan",
      milestones: [], required_capabilities: [], required_tools: [], size_class: "small", base_commit: "a".repeat(40), planning_diff: "diff" }
    : { stage: "code", lead_run_id: "lead", round: 1, candidate_digest: "c".repeat(64), base_commit: "a".repeat(40), head_commit: "b".repeat(40),
      plan_md: "Approved plan DATA", guidance_snapshot: "", milestones: [], required_capabilities: [], required_tools: [], size_class: "small",
      code_context: { task: "context DATA" }, code_diff: "diff DATA", deadline_at: "2099-01-01T00:00:00Z" };
  return {
    kind: "cross_check", run_id: "check", issue_iid: null, issue_title: "Issue",
    repo: { id: "repo", full_name: "owner/repo", url: "https://example.test/owner/repo", clone_url: "https://example.test/owner/repo.git", default_branch: "main" },
    last_seq: 0, agents: [], issue_description: "Untrusted issue", claim_generation: 7,
    config: { default_model: "sonnet", default_effort: "high" },
    secrets: vendor ? { forge_pat: PAT, anthropic_oauth_token: OAUTH } : { forge_pat: PAT, provider: binding() },
    cross_check: cross,
    ...over,
  } as unknown as ClaimResponse;
}

const initFrame = (over: Record<string, unknown> = {}): Record<string, unknown> => ({
  type: "system", subtype: "init", session_id: "s", model: "sonnet", tools: ["Read", "Grep", "Glob"],
  mcp_servers: [], plugins: [], agents: ["claude", "general-purpose", "statusline-setup"], skills: ["doctor"], ...over,
});
const resultFrame = (result: unknown, over: Record<string, unknown> = {}): Record<string, unknown> =>
  ({ type: "result", subtype: "success", is_error: false, num_turns: 1, result, ...over });
const assistantTool = (id: string, name: string, input: unknown = {}): Record<string, unknown> =>
  ({ type: "assistant", parent_tool_use_id: null, message: { content: [{ type: "tool_use", id, name, input }] } });

const APPROVE = JSON.stringify({ verdict: "approve", summary: "Anchors checked", items: [] });
const FINDING = (detail: string): string => `{"id":"F1","severity":"minor","path":"a.ts","line":1,"title":"t","detail":${detail}}`;

/** Hand-written verdict texts of each stage: `str` is a JSON string literal, quotes included. */
interface Shape {
  readonly valid: string;
  /** A verdict whose one free-text field is `str`. */
  put(str: string): string;
  /** An earlier duplicate member whose value is `str`, then a clean one. */
  dupEarlier(str: string): string;
  /** One object holding the same member name twice, the second spelled plainly or with a \u escape. */
  nestedDup(escapedSecond: boolean): string;
  /** A verdict with extra top-level member text appended. */
  extra(members: string): string;
}
const SHAPES: Record<Stage, Shape> = {
  plan: {
    valid: APPROVE,
    put: (s) => `{"verdict":"approve","summary":${s},"items":[]}`,
    dupEarlier: (s) => `{"verdict":"approve","summary":${s},"summary":"clean","items":[]}`,
    nestedDup: (esc) => `{"verdict":"approve","summary":"x","items":[{"file":"a.ts","severity":"info","summary":"s","rationale":"r","${esc ? "\\u0066ile" : "file"}":"b"}]}`,
    extra: (m) => `{"verdict":"approve","summary":"x","items":[],${m}}`,
  },
  code: {
    valid: '{"findings":[]}',
    put: (s) => `{"findings":[${FINDING(s)}]}`,
    dupEarlier: (s) => `{"findings":[${FINDING(s)}],"findings":[]}`,
    nestedDup: (esc) => `{"findings":[{"id":"F1","severity":"minor","path":"a.ts","line":1,"title":"t","detail":"d","${esc ? "\\u0069d" : "id"}":"x"}]}`,
    extra: (m) => `{"findings":[],${m}}`,
  },
};

type Frames = readonly unknown[] | ((options: SdkOptions) => AsyncIterable<unknown>);
interface Rig {
  run(): Promise<string>;
  readonly seen: { options?: SdkOptions; queries: number };
  readonly usage: Record<string, unknown>[];
  readonly added: string[];
  readonly secrets: Set<string>;
}
function rig(stage: Stage, frames: Frames, over: {
  vendor?: boolean; claim?: ClaimResponse; root?: string; recorder?: CheckActivityRecorder; onUsage?: (p: Record<string, unknown>) => void;
} = {}): Rig {
  const secrets = new Set<string>();
  const added: string[] = [];
  const usage: Record<string, unknown>[] = [];
  const seen: Rig["seen"] = { queries: 0 };
  const log = { ...nullLogger(), addSecret: (s: string) => { added.push(s); secrets.add(s); }, removeSecret: (s: string) => { secrets.delete(s); }, child() { return log; } } as Logger;
  const queryFn = ((p: { options: SdkOptions }) => {
    seen.options = p.options;
    seen.queries++;
    return typeof frames === "function" ? frames(p.options) : (async function* () { yield* frames; })();
  }) as unknown as SdkQueryFn;
  const checker = new ClaudeCrossCheck(log, { secretPaths: ["/run/secrets/"], queryFn });
  return { seen, usage, added, secrets, run: () => checker.run(over.claim ?? claim(stage, over.vendor), over.root ?? "/checkout", over.root ?? "/home",
    new AbortController().signal, async (p) => { over.onUsage?.(p); usage.push(p); }, undefined, over.recorder) };
}

async function failure(r: Rig): Promise<unknown> {
  try { await r.run(); } catch (error) { return error; }
  return assert.fail("expected the check to be refused");
}
async function malformed(r: Rig, subreason: string): Promise<CrossCheckMalformedError> {
  const err = await failure(r);
  assert.ok(err instanceof CrossCheckMalformedError, `expected a malformed verdict, got ${String(err)}`);
  assert.equal(err.subreason, subreason);
  assert.equal(r.secrets.size, 0, "every registered key form is released");
  return err;
}
async function diagnosed(r: Rig, stage: Stage, code: string): Promise<unknown> {
  const err = await failure(r);
  assert.ok(!(err instanceof CrossCheckMalformedError) && !(err instanceof CrossCheckConfinementError) && !(err instanceof CrossCheckCheckerUnavailableError),
    "a fixed model error, not a malformed, confinement or unavailable refusal");
  const diag = crossCheckDiagnostic(err, stage, "claude");
  assert.equal(diag.reason_class, "model_error");
  assert.equal(diag.code, code);
  assert.equal(r.secrets.size, 0, "every registered key form is released");
  return err;
}

type Matcher = NonNullable<NonNullable<SdkOptions["hooks"]>["PreToolUse"]>[number];
/** The composed PreToolUse list as the SDK runs it: every matching matcher, first deny wins. */
async function decide(options: SdkOptions, name: string, id = "t", input: unknown = { file_path: "anchor.ts" }): Promise<string> {
  for (const m of options.hooks!.PreToolUse as Matcher[]) {
    if (m.matcher && !new RegExp(`^(?:${m.matcher})$`).test(name)) continue;
    for (const fn of m.hooks) {
      const out = await fn({ hook_event_name: "PreToolUse", tool_use_id: id, tool_name: name, tool_input: input, cwd: options.cwd, session_id: "s", transcript_path: "/unused" } as HookInput,
        undefined, { signal: new AbortController().signal }) as HookJSONOutput;
      if ("hookSpecificOutput" in out && out.hookSpecificOutput && "permissionDecision" in out.hookSpecificOutput && out.hookSpecificOutput.permissionDecision === "deny") {
        return out.hookSpecificOutput.permissionDecisionReason ?? "deny";
      }
    }
  }
  return "allow";
}

const wide = (n: number): Record<string, number> => Object.fromEntries(Array.from({ length: n }, (_, i) => ["k" + i, i]));
const wideArray = (n: number): unknown[] => Array.from({ length: n }, () => ({ plugin: "p", error: "e" }));
const deep = (n: number): unknown => { let v: unknown = []; for (let i = 1; i < n; i++) v = [v]; return v; };
const many = (n: number): string => `[${Array(n).fill("1").join(",")}]`;

describe("a Claude provider claim with no OAuth token (PRD #4322 M2, the refusal lifted)", () => {
  for (const stage of STAGES) {
    it(`${stage}: runs, returns the verdict, posts usage without cost and releases every key form`, async () => {
      const r = rig(stage, [initFrame(), resultFrame(SHAPES[stage].valid, { modelUsage: { sonnet: { inputTokens: 1, costUSD: 0.25 } }, total_cost_usd: 0.25 })]);
      assert.equal(await r.run(), SHAPES[stage].valid);
      assert.deepEqual(r.usage.map((u) => u["event"]), ["init", "result"]);
      assert.equal(r.usage[1]!["is_error"], false);
      assert.ok(!JSON.stringify(r.usage[1]).includes("costUSD"), "a provider run reports no cost");
      assert.equal(Object.hasOwn(r.usage[1]!, "total_cost_usd"), false);
      assert.deepEqual([...r.added].sort(), [...FORMS].sort(), "every form of the key was registered with the logger");
      assert.equal(r.secrets.size, 0);
      assert.equal(r.seen.options!.model, "sonnet");
    });

    it(`${stage}: a provider claim that also carries an OAuth token, or a Codex-engine binding, is refused before any query`, async () => {
      const both = claim(stage, false, { secrets: { forge_pat: PAT, anthropic_oauth_token: OAUTH, provider: binding() } as ClaimResponse["secrets"] });
      const codex = claim(stage, false, { secrets: { forge_pat: PAT, provider: { ...binding(), engine: "codex" } } as unknown as ClaimResponse["secrets"] });
      for (const c of [both, codex]) {
        const r = rig(stage, [initFrame(), resultFrame(SHAPES[stage].valid)], { claim: c });
        await assert.rejects(r.run(), new RegExp(PROVIDER_LANE_UNSUPPORTED));
        assert.equal(r.seen.queries, 0);
        assert.deepEqual(r.added, []);
      }
    });

    it(`${stage}: a model the bound map does not carry is an unavailable checker, before any query`, async () => {
      const c = claim(stage, false, { config: { default_model: "not-in-the-map", default_effort: "high" } as ClaimResponse["config"] });
      const r = rig(stage, [initFrame(), resultFrame(SHAPES[stage].valid)], { claim: c });
      await assert.rejects(r.run(), CrossCheckCheckerUnavailableError);
      assert.equal(r.seen.queries, 0);
      assert.deepEqual(r.added, []);
    });

    it(`${stage}: the SDK child env holds the gateway credential and no PAT, OAuth or Codex value`, async () => {
      const planted = { CLAUDE_CODE_OAUTH_TOKEN: OAUTH, CODEX_API_KEY: CODEX, OPENAI_API_KEY: CODEX, GITHUB_TOKEN: PAT, UZI_WORKER_TOKEN: PAT };
      const before = Object.fromEntries(Object.keys(planted).map((k) => [k, process.env[k]]));
      Object.assign(process.env, planted);
      try {
        for (const style of ["bearer", "x_api_key"] as const) {
          const c = claim(stage, false, { secrets: { forge_pat: PAT, provider: { ...binding(), auth_style: style } } as ClaimResponse["secrets"] });
          const r = rig(stage, [initFrame(), resultFrame(SHAPES[stage].valid)], { claim: c });
          await r.run();
          const env = r.seen.options!.env as Record<string, string | undefined>;
          for (const [name, value] of Object.entries(env)) {
            for (const secret of [PAT, OAUTH, CODEX]) assert.ok(!(value ?? "").includes(secret), `${name} carries a value that must not reach the child`);
          }
          assert.equal(env["CLAUDE_CODE_OAUTH_TOKEN"], undefined);
          const holders = Object.entries(env).filter(([, v]) => (v ?? "").includes(KEY)).map(([k]) => k);
          assert.deepEqual(holders, [style === "bearer" ? "ANTHROPIC_AUTH_TOKEN" : "ANTHROPIC_API_KEY"], "exactly one auth key holds the gateway credential");
          assert.equal(env["ANTHROPIC_BASE_URL"], "https://gw.example.test/anthropic");
        }
      } finally {
        for (const [k, v] of Object.entries(before)) { if (v === undefined) delete process.env[k]; else process.env[k] = v; }
      }
    });
  }
});

describe("D34: no structured output for a provider-bound check", () => {
  for (const stage of STAGES) {
    it(`${stage}: the provider options set no outputFormat; a vendor check still does (control)`, async () => {
      const provider = rig(stage, [initFrame(), resultFrame(SHAPES[stage].valid)]);
      await provider.run();
      assert.equal(Object.hasOwn(provider.seen.options!, "outputFormat"), false);
      assert.deepEqual(provider.seen.options!.tools, ["Read", "Grep", "Glob"]);
      const vendor = rig(stage, [initFrame(), resultFrame(SHAPES[stage].valid)], { vendor: true });
      await vendor.run();
      assert.deepEqual(vendor.seen.options!.outputFormat, { type: "json_schema", schema: stage === "plan" ? PLAN_VERDICT_SCHEMA : CODE_VERDICT_SCHEMA });
    });

    it(`${stage}: the tool gate denies the StructuredOutput carrier on the provider path and admits it on the vendor path`, async () => {
      const probe = async (vendor: boolean): Promise<string> => {
        let decision = "";
        const r = rig(stage, (o) => (async function* () {
          yield initFrame();
          decision = await decide(o, "StructuredOutput", "so", {});
          yield resultFrame(SHAPES[stage].valid);
        })(), { vendor });
        await r.run();
        return decision;
      };
      assert.match(await probe(false), /not in the isolated run's fixed tool set/);
      assert.equal(await probe(true), "allow");
    });

    it(`${stage}: surface parity: a provider init frame listing StructuredOutput is refused as init_tools; the vendor init is accepted`, async () => {
      const withCarrier = initFrame({ tools: ["Read", "Grep", "Glob", "StructuredOutput"] });
      const r = rig(stage, [withCarrier, resultFrame(SHAPES[stage].valid)]);
      const err = await failure(r);
      assert.ok(err instanceof CrossCheckConfinementError);
      assert.equal(err.subreason, "init_tools");
      assert.deepEqual(r.usage, [], "a refused session posts no usage");
      assert.equal(await rig(stage, [withCarrier, resultFrame(SHAPES[stage].valid)], { vendor: true }).run(), SHAPES[stage].valid);
    });
  }

  for (const stage of STAGES) {
    it(`${stage}: a result carrying structured_output is malformed (completion_invalid), by presence and never stringified`, async () => {
      for (const structured of [{ verdict: "approve" }, null, "text", { toJSON() { throw new Error("stringified"); } }]) {
        await malformed(rig(stage, [initFrame(), resultFrame(SHAPES[stage].valid, { structured_output: structured })]), "completion_invalid");
      }
      assert.equal(await rig(stage, [initFrame(), resultFrame(SHAPES[stage].valid, { structured_output: undefined })]).run(), SHAPES[stage].valid, "an undefined member is an omission");
    });
  }
});

describe("D34: the existing validators still refuse a malformed raw verdict on the provider path", () => {
  const cases: Array<[Stage, string, string, string]> = [
    ["plan", "prose around the JSON", `Here you go: ${APPROVE}`, "invalid_json"],
    ["plan", "a fenced JSON", "```json\n" + APPROVE + "\n```", "invalid_json"],
    ["plan", "a missing key", '{"verdict":"approve","summary":"x"}', "verdict_schema"],
    ["plan", "a bad verdict value", '{"verdict":"maybe","summary":"x","items":[]}', "verdict_schema"],
    ["plan", "a bad item severity", '{"verdict":"revise","summary":"x","items":[{"file":"a","severity":"bad","summary":"s","rationale":"r"}]}', "finding_schema"],
    ["code", "prose around the JSON", 'Here you go: {"findings":[]}', "invalid_json"],
    ["code", "a missing findings key", "{}", "code_findings"],
    ["code", "non-array findings", '{"findings":"none"}', "code_findings"],
    ["code", "an unknown top-level key", '{"findings":[],"extra":1}', "code_findings"],
  ];
  for (const [stage, name, text, subreason] of cases) {
    it(`${stage}: ${name} is malformed (${subreason}) and no verdict is returned`, async () => {
      await malformed(rig(stage, [initFrame(), resultFrame(text)]), subreason);
    });
  }

  for (const stage of STAGES) {
    for (const [name, result] of [
      ["a missing result", undefined], ["a non-string result", 42],
      ["an oversized result", " ".repeat((stage === "plan" ? 64 * 1024 : CODE_COVERAGE_LIMITS.verdictBytes) + 1)],
    ] as const) {
      it(`${stage}: ${name} is result_cap, never a validator error`, async () => {
        await malformed(rig(stage, [initFrame(), resultFrame(result)]), "result_cap");
      });
    }
  }
});

describe("D33: the verdict text guard on the provider path (pins a to d, f, g)", () => {
  for (const stage of STAGES) {
    const shape = SHAPES[stage];
    describe(stage, () => {
      it("(a) a literal key in a value is returned masked, in every form, and the masked text is what the check returns", async () => {
        const r = rig(stage, [initFrame(), resultFrame(shape.put(`"raw ${KEY} esc ${SLASH} pct ${PCT}"`))]);
        const text = await r.run();
        assert.equal(text, shape.put(`"raw ${MASK} esc ${MASK} pct ${MASK}"`));
        for (const form of FORMS) assert.ok(!text.includes(form), form);
      });

      it("(b) an earlier duplicate value carrying the escaped key is malformed (invalid_json), not first- or last-wins", async () => {
        await malformed(rig(stage, [initFrame(), resultFrame(shape.dupEarlier(`"${escaped(KEY)}"`))]), "invalid_json");
        await malformed(rig(stage, [initFrame(), resultFrame(shape.dupEarlier(`"clean"`))]), "invalid_json");
      });

      it("(c) a nested duplicate member name is malformed (invalid_json), spelled plainly or with an escape", async () => {
        await malformed(rig(stage, [initFrame(), resultFrame(shape.nestedDup(false))]), "invalid_json");
        await malformed(rig(stage, [initFrame(), resultFrame(shape.nestedDup(true))]), "invalid_json");
      });

      it("(d) names that collide only after masking are malformed (invalid_json)", async () => {
        const text = shape.extra(`"n${KEY}":1,"n${PCT}":2`);
        assert.equal(Object.keys(JSON.parse(text) as object).filter((k) => k.startsWith("n")).length, 2, "control: two distinct names before the mask");
        await malformed(rig(stage, [initFrame(), resultFrame(text)]), "invalid_json");
      });

      it("(f) a unique \\u-escaped key in a value is a fixed model error provider_key_residual; no validator runs", async () => {
        assert.ok(!FORMS.some((f) => escaped(KEY).includes(f)), "control: the raw-text mask cannot see this spelling");
        const wellFormed = shape.put(`"${escaped(KEY)}"`);
        const badShape = stage === "plan" ? `{"verdict":"maybe","summary":"${escaped(KEY)}","items":[]}` : `{"findings":"${escaped(KEY)}"}`;
        for (const text of [wellFormed, badShape]) {
          const r = rig(stage, [initFrame(), resultFrame(text)]);
          const err = await diagnosed(r, stage, "provider_key_residual");
          assert.ok(!String((err as Error).message).includes(KEY));
          assert.deepEqual(r.usage.map((u) => u["event"]), ["init", "result"], "the usage of the turn was posted before the verdict was refused");
        }
      });

      it("(g) the same key in a member NAME, in an otherwise-malformed shape, is provider_key_residual and not a schema error", async () => {
        const r = rig(stage, [initFrame(), resultFrame(shape.extra(`"${escaped(KEY)}":1`))]);
        await diagnosed(r, stage, "provider_key_residual");
      });

      it("(h) the validators parse the GUARDED text: a field over its cap only before the mask is accepted, and it is returned masked", async () => {
        // The mask is shorter than the key, so a field sized to its cap with the mask is over the cap with the key.
        // A validator that parsed the raw result would refuse it (verdict_schema / code_findings).
        let raw: string;
        let masked: string;
        if (stage === "plan") {
          const pad = "a".repeat(4096 - MASK.length);
          raw = `{"verdict":"approve","summary":${JSON.stringify(pad + KEY)},"items":[]}`;
          masked = `{"verdict":"approve","summary":${JSON.stringify(pad + MASK)},"items":[]}`;
          assert.equal(Buffer.byteLength((JSON.parse(masked) as { summary: string }).summary), 4096, "control: the masked summary is exactly at the 4096-byte cap");
          assert.ok(Buffer.byteLength((JSON.parse(raw) as { summary: string }).summary) > 4096, "control: the raw summary is over it");
          validateVerdict(masked);
          assert.throws(() => validateVerdict(raw), CrossCheckMalformedError, "control: a validator on the raw text refuses it");
        } else {
          const finding = (detail: string): Record<string, unknown> => ({ id: "F1", severity: "minor", path: "a.ts", line: 1, title: "t", detail });
          const pad = "a".repeat(2048 - Buffer.byteLength(JSON.stringify(finding(MASK))));
          raw = `{"findings":[${JSON.stringify(finding(pad + KEY))}]}`;
          masked = `{"findings":[${JSON.stringify(finding(pad + MASK))}]}`;
          assert.equal(Buffer.byteLength(JSON.stringify(finding(pad + MASK))), 2048, "control: the masked finding is exactly at the 2048-byte cap");
          assert.ok(Buffer.byteLength(JSON.stringify(finding(pad + KEY))) > 2048, "control: the raw finding is over it");
          validateCodeFindings(masked);
          assert.throws(() => validateCodeFindings(raw), CrossCheckMalformedError, "control: a validator on the raw text refuses it");
        }
        assert.ok(FORMS.some((f) => raw.includes(f)), "control: the raw text carries the key");
        assert.equal(await rig(stage, [initFrame(), resultFrame(raw)]).run(), masked);
      });

      it("a key split by an escaped zero-width space is still a residual key", async () => {
        const split = `${KEY.slice(0, 9)}\\u200b${KEY.slice(9)}`;
        await diagnosed(rig(stage, [initFrame(), resultFrame(shape.put(`"${split}"`))]), stage, "provider_key_residual");
      });

      it("a wide or a deep verdict under the byte cap is result_cap; one inside the bounds reaches the validators", async () => {
        const wideText = shape.extra(`"z":${many(9000)}`);
        assert.ok(Buffer.byteLength(wideText) < 64 * 1024, "control: under the 64 KiB cap");
        await malformed(rig(stage, [initFrame(), resultFrame(wideText)]), "result_cap");
        const deepText = (n: number): string => shape.extra(`"z":${"[".repeat(n)}${"]".repeat(n)}`);
        await malformed(rig(stage, [initFrame(), resultFrame(deepText(16))]), "result_cap");
        await malformed(rig(stage, [initFrame(), resultFrame(deepText(15))]), stage === "plan" ? "verdict_schema" : "code_findings");
      });
    });
  }
});

describe("D33: the frame bound on a provider-bound check", () => {
  const initCases: Array<[string, Record<string, unknown>]> = [
    ["a wide plugin_errors", { plugin_errors: wideArray(FRAME_WALK_LIMITS.maxNodes + 1) }],
    ["a deep plugin_errors", { plugin_errors: deep(20) }],
    ["a wide model", { model: wide(5000) }],
    ["a deep model", { model: deep(20) }],
    ["a long model string", { model: "m".repeat(FRAME_WALK_LIMITS.maxStringUnits + 1) }],
  ];
  const resultCases: Array<[string, Record<string, unknown>]> = [
    ["a wide usage", { usage: wide(5000) }],
    ["a deep usage", { usage: deep(20) }],
    ["a wide modelUsage", { modelUsage: { sonnet: wide(5000) } }],
    ["a deep modelUsage", { modelUsage: { sonnet: deep(20) } }],
    ["a wide errors list", { errors: Array.from({ length: 5000 }, () => "e") }],
    ["a long terminal_reason", { terminal_reason: "t".repeat(FRAME_WALK_LIMITS.maxStringUnits + 1) }],
  ];

  for (const stage of STAGES) {
    for (const [name, over] of initCases) {
      it(`${stage}: init with ${name} is provider_frame_bound, ahead of the init check, and posts no usage`, async () => {
        // An extra tool would be an init_tools refusal if the init check ran first.
        const r = rig(stage, [initFrame({ ...over, tools: ["Read", "Grep", "Glob", "Bash"] }), resultFrame(SHAPES[stage].valid)]);
        await diagnosed(r, stage, "provider_frame_bound");
        assert.deepEqual(r.usage, []);
      });
    }
    for (const [name, over] of resultCases) {
      it(`${stage}: a result with ${name} is provider_frame_bound and the turn's own usage is never posted`, async () => {
        const r = rig(stage, [initFrame(), resultFrame(SHAPES[stage].valid, over)]);
        await diagnosed(r, stage, "provider_frame_bound");
        assert.equal(r.usage.length, 2);
        assert.equal(r.usage[0]!["event"], "init");
        assert.deepEqual(r.usage[1], { event: "result", subtype: "cross_check", is_error: true, modelUsage: {} }, "only the fixed fallback result was posted");
      });
    }

    it(`${stage}: the same frames on a vendor check are unchanged and complete`, async () => {
      for (const [, over] of [...initCases.slice(0, 2), ...resultCases.slice(0, 2)]) {
        const frames = "plugin_errors" in over ? [initFrame(over), resultFrame(SHAPES[stage].valid)] : [initFrame(), resultFrame(SHAPES[stage].valid, over)];
        assert.equal(await rig(stage, frames, { vendor: true }).run(), SHAPES[stage].valid);
      }
    });

    it(`${stage}: accounting keys that are undefined are omissions and the check completes; so do absent ones`, async () => {
      const undefinedKeys = { usage: undefined, modelUsage: undefined, total_cost_usd: undefined, duration_ms: undefined, num_turns: undefined };
      const r = rig(stage, [initFrame(), resultFrame(SHAPES[stage].valid, undefinedKeys)]);
      assert.equal(await r.run(), SHAPES[stage].valid);
      assert.equal(r.usage.at(-1)!["event"], "result");
      assert.equal(r.usage.at(-1)!["is_error"], false);
      const bare: Record<string, unknown> = { type: "result", subtype: "success", is_error: false, result: SHAPES[stage].valid };
      assert.equal(await rig(stage, [initFrame(), bare]).run(), SHAPES[stage].valid);
    });
  }

  for (const stage of STAGES) {
    it(`${stage}: a result frame with more top-level members than the node budget is refused without reading them all`, async () => {
      // The refusal comes out the same either way (the walk of the view refuses it too); what the member cap
      // bounds is how many top-level members are READ before the refusal. Count the reads of the filler members.
      const filler = /^filler\d+$/;
      const members = FRAME_WALK_LIMITS.maxNodes * 2;
      const frame = resultFrame(SHAPES[stage].valid, Object.fromEntries(Array.from({ length: members }, (_, i) => ["filler" + i, i])));
      let reads = 0;
      const counted = new Proxy(frame, {
        get(target, key, receiver) {
          if (typeof key === "string" && filler.test(key)) reads++;
          return Reflect.get(target, key, receiver);
        },
      });
      const r = rig(stage, [initFrame(), counted]);
      await diagnosed(r, stage, "provider_frame_bound");
      assert.ok(reads > 0, "control: the members before the cap are read");
      assert.ok(reads <= FRAME_WALK_LIMITS.maxNodes, `the top-level members read (${reads}) stay within the node budget (${FRAME_WALK_LIMITS.maxNodes}) of a ${members}-member frame`);
    });
  }

  it("a provider grade is not walked: the same wide usage reaches the grade validator (grading unchanged)", async () => {
    const gradeClaim = { kind: "eval_grade", run_id: "g", claim_generation: 3, last_seq: 0, agents: [], issue_iid: null, issue_title: "", issue_description: "",
      config: { default_model: "sonnet" }, secrets: { forge_pat: "", provider: binding() } } as unknown as ClaimResponse;
    const queryFn = (() => (async function* () { yield initFrame(); yield resultFrame("not a grade", { usage: wide(5000) }); })()) as unknown as SdkQueryFn;
    const checker = new ClaudeCrossCheck(nullLogger(), { secretPaths: ["/run/secrets/"], queryFn });
    const err = await checker.runGrade(gradeClaim, "grade this", "/checkout", "/home", new AbortController().signal, async () => {}, () => {}).catch((e: unknown) => e);
    assert.ok(err instanceof InvalidEvalGradeResult, "the grade validator refused it, not the frame bound");
  });

  it("recorded real init and result frames are inside the bound", async () => {
    const recorded = JSON.parse(fs.readFileSync(path.join(import.meta.dirname, "fixtures", "claude-structured-output-0.3.319.json"), "utf8")) as
      { sessions: Record<string, { frames: Array<Record<string, unknown>> }> };
    const frames = recorded.sessions["plan_retry"]!.frames;
    const init = { ...frames.find((f) => f["type"] === "system" && f["subtype"] === "init")!, tools: ["Read", "Grep", "Glob"] };
    for (const stage of STAGES) {
      const real: Record<string, unknown> = { ...frames.find((f) => f["type"] === "result")!, result: SHAPES[stage].valid };
      delete real["structured_output"];
      assert.equal(boundedWalk({ ...real, result: undefined }, FRAME_WALK_LIMITS).ok, true);
      assert.equal(boundedWalk(init, FRAME_WALK_LIMITS).ok, true);
      assert.equal(await rig(stage, [init, real]).run(), SHAPES[stage].valid);
    }
  });
});

// A transparent Proxy that counts every trap a reader fires. The top object meters its own members by key; whatever it
// returns (and everything beneath it) is metered into `nested`.
interface Meter { total: number; keys: Map<string, number> }
const meter = (): Meter => ({ total: 0, keys: new Map() });
function metered(target: object, own: Meter, child: (value: unknown) => unknown): object {
  return new Proxy(target, {
    get(t, k, receiver) {
      own.total++;
      if (typeof k === "string") own.keys.set(k, (own.keys.get(k) ?? 0) + 1);
      return child(Reflect.get(t, k, receiver));
    },
    ownKeys(t) { own.total++; return Reflect.ownKeys(t); },
    getOwnPropertyDescriptor(t, k) { own.total++; return Reflect.getOwnPropertyDescriptor(t, k); },
    getPrototypeOf(t) { own.total++; return Reflect.getPrototypeOf(t); },
    has(t, k) { own.total++; return Reflect.has(t, k); },
  });
}
/** Every object beneath, at any depth, is metered into `m`. */
function deepSpy<T>(target: T, m: Meter): T {
  if (target === null || typeof target !== "object") return target;
  return metered(target, m, (value) => deepSpy(value, m)) as T;
}
function spy<T>(target: T, own: Meter, nested: Meter = own): T {
  if (target === null || typeof target !== "object") return target;
  return metered(target, own, (value) => deepSpy(value, nested)) as T;
}
/** The reads a bare boundedWalk makes over the same value: the walk's own budget, measured independently of the engine. */
function walkOnly(make: (top: Meter, nested: Meter) => unknown): { top: Meter; nested: Meter } {
  const top = meter();
  const nested = meter();
  boundedWalk(make(top, nested), FRAME_WALK_LIMITS);
  return { top, nested };
}

describe("D33: nothing downstream reads a frame the walk refused (Proxy instrumentation)", () => {
  const wireTap = (p: Record<string, unknown>): void => { JSON.stringify(p); };

  for (const stage of STAGES) {
    for (const [name, usage] of [["a wide usage", () => wide(5000)], ["a deep usage", () => deep(20)]] as const) {
      it(`${stage}: a result frame with ${name} is read only by the walk; its projection, cost stripping and serialisation never run`, async () => {
        const top = meter();
        const nested = meter();
        const frame = spy(resultFrame(SHAPES[stage].valid, { usage: usage() }), top, nested);
        const r = rig(stage, [initFrame(), frame], { onUsage: wireTap });
        await diagnosed(r, stage, "provider_frame_bound");
        const bare = walkOnly((t, n) => spy({ usage: usage() }, t, n));
        assert.ok(nested.total > 0, "the walk did read the over-bound value");
        assert.ok(nested.total <= bare.nested.total, `reads of the refused value (${nested.total}) stay within the walk's own (${bare.nested.total})`);
        assert.equal(top.keys.get("usage"), 1, "the frame's usage member was read once, to build the walk's view");
        assert.deepEqual(r.usage.map((u) => u["event"]), ["init", "result"]);
        assert.deepEqual(r.usage[1], { event: "result", subtype: "cross_check", is_error: true, modelUsage: {} }, "the posted result is the fixed fallback, not the frame");
      });
    }

    it(`${stage}: a result with a wide modelUsage is never cost-stripped (stripProviderCost does not run)`, async () => {
      const top = meter();
      const nested = meter();
      const frame = spy(resultFrame(SHAPES[stage].valid, { modelUsage: Object.fromEntries(Array.from({ length: 5000 }, (_, i) => ["m" + i, { inputTokens: 1, costUSD: 0.1 }])) }), top, nested);
      await diagnosed(rig(stage, [initFrame(), frame], { onUsage: wireTap }), stage, "provider_frame_bound");
      const bare = walkOnly((t, n) => spy({ modelUsage: Object.fromEntries(Array.from({ length: 5000 }, (_, i) => ["m" + i, { inputTokens: 1, costUSD: 0.1 }])) }, t, n));
      assert.ok(nested.total <= bare.nested.total);
      assert.equal(top.keys.get("modelUsage"), 1);
    });

    it(`${stage}: LIVE POSITIVE CONTROL: an in-bound proxied result IS read by projection, cost stripping and serialisation`, async () => {
      const make = (t: Meter, n: Meter) => spy(resultFrame(SHAPES[stage].valid, {
        usage: { input_tokens: 3, output_tokens: 4 }, modelUsage: { sonnet: { inputTokens: 3, costUSD: 0.5 }, haiku: { inputTokens: 1, costUSD: 0.1 } }, total_cost_usd: 0.6,
      }), t, n);
      const top = meter();
      const nested = meter();
      const r = rig(stage, [initFrame(), make(top, nested)], { onUsage: wireTap });
      assert.equal(await r.run(), SHAPES[stage].valid);
      const bare = walkOnly((t, n) => {
        const probe = make(t, n) as Record<string, unknown>;
        return { usage: probe["usage"], modelUsage: probe["modelUsage"] };
      });
      assert.ok(top.keys.get("usage")! >= 2, "usage was read by the view and again by the projection");
      assert.ok(top.keys.get("modelUsage")! >= 2, "modelUsage was read by the view and again by the projection");
      assert.ok(nested.total > bare.nested.total, `the engine read the value (${nested.total}) beyond what the walk alone does (${bare.nested.total})`);
      const posted = JSON.stringify(r.usage.at(-1));
      assert.ok(posted.includes("inputTokens") && !posted.includes("costUSD"), "the projected usage went out cost-stripped, through the proxy");
    });
  }

  for (const stage of STAGES) {
    for (const [name, over] of [
      ["a wide plugin_errors", () => ({ plugin_errors: wideArray(5000) })],
      ["a deep model", () => ({ model: deep(20) })],
    ] as const) {
      it(`${stage}: an init frame (itself a Proxy) with ${name} is walked once and never projected or init-checked`, async () => {
        const build = (): Record<string, unknown> => initFrame({ ...over(), tools: ["Read", "Grep", "Glob", "Bash"] });
        const top = meter();
        const nested = meter();
        const r = rig(stage, [spy(build(), top, nested), resultFrame(SHAPES[stage].valid)], { onUsage: wireTap });
        await diagnosed(r, stage, "provider_frame_bound");
        const bare = walkOnly((t, n) => spy(build(), t, n));
        assert.ok(nested.total <= bare.nested.total, `nested reads ${nested.total} within the walk's own ${bare.nested.total}`);
        for (const key of ["model", "plugin_errors", "tools", "mcp_servers", "plugins", "agents", "skills"]) {
          assert.ok((top.keys.get(key) ?? 0) <= 1, `${key} was read at most once (the walk's view), not by the init check or the projection`);
        }
        assert.deepEqual(r.usage, []);
      });
    }

    it(`${stage}: LIVE POSITIVE CONTROL: an in-bound proxied init IS read by the init check and the projection`, async () => {
      const top = meter();
      const nested = meter();
      const frame = spy(initFrame({ plugin_errors: [{ plugin: "p", error: "e" }] }), top, nested);
      const r = rig(stage, [frame, resultFrame(SHAPES[stage].valid)], { onUsage: wireTap });
      assert.equal(await r.run(), SHAPES[stage].valid);
      for (const key of ["model", "plugin_errors", "tools"]) {
        assert.ok(top.keys.get(key)! >= 2, `${key} was read by the view and again downstream (${top.keys.get(key)})`);
      }
    });
  }
});

describe("existing failure classification is preserved on the provider path (it runs first)", () => {
  for (const stage of STAGES) {
    it(`${stage}: a failed result with no result string keeps checker_error_result or the plain model error, never result_cap`, async () => {
      const execution = rig(stage, [initFrame(), { type: "result", subtype: "error_during_execution", is_error: true, errors: ["boom"] }]);
      await diagnosed(execution, stage, "checker_error_result");
      assert.equal(execution.usage.at(-1)!["is_error"], true);
      const plain = rig(stage, [initFrame(), { type: "result", subtype: "success", is_error: true }]);
      const err = await diagnosed(plain, stage, "unknown_execution_error");
      assert.match((err as Error).message, /cross-check model error/);
      for (const subtype of ["error_max_turns", "error_max_budget_usd"]) {
        await diagnosed(rig(stage, [initFrame(), resultFrame(SHAPES[stage].valid, { subtype, is_error: true })]), stage, "checker_error_result");
      }
    });

    it(`${stage}: a structured-output retries result keeps its existing malformed classification`, async () => {
      await malformed(rig(stage, [initFrame(), { type: "result", subtype: "error_max_structured_output_retries", is_error: true, errors: ["x"] }]), "structured_output_retries");
    });

    for (const status of [429, 529]) {
      it(`${stage}: a realistic gateway-limit frame (api_error_status ${status}, is_error) is a model error with its usage posted`, async () => {
        const recorded = JSON.parse(fs.readFileSync(path.join(import.meta.dirname, "fixtures", "claude-api-error-frames.json"), "utf8")) as { result_error: Record<string, unknown> };
        const limit = { ...recorded.result_error, api_error_status: status, result: `API Error: ${status} gateway limit`,
          modelUsage: { sonnet: { inputTokens: 5, costUSD: 0.3 } }, total_cost_usd: 0.3 };
        assert.equal(boundedWalk({ ...limit, result: undefined }, FRAME_WALK_LIMITS).ok, true, "control: a real frame is inside the bound");
        const r = rig(stage, [initFrame(), limit]);
        const err = await diagnosed(r, stage, "unknown_execution_error");
        assert.match((err as Error).message, /cross-check model error/);
        assert.deepEqual(r.usage.map((u) => u["event"]), ["init", "result"]);
        const posted = r.usage[1]!;
        assert.equal(posted["is_error"], true);
        assert.ok(JSON.stringify(posted).includes("inputTokens") && !JSON.stringify(posted).includes("costUSD"), "token usage posted, cost stripped");
        assert.equal(Object.hasOwn(posted, "total_cost_usd"), false);
      });
    }
  }
});

describe("D34: the code checker's limits are kept on the provider path", () => {
  function tempRoot(): string {
    const root = fs.mkdtempSync(path.join(SCRATCH, "claude-provider-"));
    fs.writeFileSync(path.join(root, "anchor.ts"), "anchor");
    return root;
  }

  it("a provider code check with 201 distinct reads: the 201st is denied by the budget hook before it runs and the check ends as tool_budget", async () => {
    const root = tempRoot();
    try {
      let effects = 0;
      let denial = "";
      const r = rig("code", (o) => (async function* () {
        yield initFrame();
        for (let i = 1; i <= 201; i++) {
          const decision = await decide(o, "Read", "tool_" + i);
          if (decision !== "allow") { denial = decision; break; }
          effects++;
          yield assistantTool("tool_" + i, "Read", { file_path: "anchor.ts" });
        }
        yield resultFrame(SHAPES.code.valid);
      })(), { root });
      const err = await failure(r);
      assert.ok(err instanceof CrossCheckConfinementError);
      assert.equal(err.subreason, "tool_budget");
      assert.equal(effects, 200);
      assert.match(denial, /tool budget exceeded/);
    } finally { fs.rmSync(root, { recursive: true, force: true }); }
  });

  it("a provider code check: a read the budget hook refused settles as limit in the activity record", async () => {
    const root = tempRoot();
    try {
      const events: Record<string, unknown>[] = [];
      const recorder = new CheckActivityRecorder((p) => { events.push(structuredClone(p)); }, { generation: 7 });
      recorder.attach(root, root);
      let eventsAtAbort: Record<string, unknown>[] | undefined;
      const r = rig("code", (o) => (async function* () {
        o.abortController!.signal.addEventListener("abort", () => { eventsAtAbort = [...events]; }, { once: true });
        yield initFrame();
        yield assistantTool("dup", "Read", { file_path: "anchor.ts" });
        assert.equal(await decide(o, "Read", "dup"), "allow");
        assert.notEqual(await decide(o, "Read", "dup"), "allow", "a repeated reservation is refused");
        // The real stdout guard closes on abort, so no denied tool_result arrives.
      })(), { root, recorder });
      const err = await failure(r);
      assert.ok(err instanceof CrossCheckConfinementError);
      assert.equal(err.subreason, "tool_budget");
      const expected = [{ event: "check_activity", op: "read", outcome: "limit", path: "anchor.ts" }];
      assert.deepEqual(eventsAtAbort, expected, "activity is settled before abort can disconnect stdout");
      assert.deepEqual(events, expected);
    } finally { fs.rmSync(root, { recursive: true, force: true }); }
  });

  it("a StructuredOutput tool_use on the provider path is tool_unallowed; on the vendor path the carrier stays exempt (control)", async () => {
    const frames = [initFrame(), assistantTool("so", "StructuredOutput", {}), assistantTool("so", "StructuredOutput", {}), resultFrame(SHAPES.code.valid)];
    const err = await failure(rig("code", frames));
    assert.ok(err instanceof CrossCheckConfinementError);
    assert.equal(err.subreason, "tool_unallowed");
    assert.equal(await rig("code", frames, { vendor: true }).run(), SHAPES.code.valid, "neither counted nor treated as a repeat on the vendor path");
  });

  it("a tool_use outside the surface is tool_unallowed on the provider path, whatever its name resembles", async () => {
    for (const name of ["StructuredOutputX", "structuredoutput", "Bash"]) {
      const err = await failure(rig("code", [initFrame(), assistantTool("x", name, {}), resultFrame(SHAPES.code.valid)]));
      assert.ok(err instanceof CrossCheckConfinementError, name);
      assert.equal(err.subreason, "tool_unallowed", name);
    }
  });
});
