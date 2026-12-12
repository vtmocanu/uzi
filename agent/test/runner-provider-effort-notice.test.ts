import { followSuccessfulPush } from "./publication-fixture.js";
import { after, describe, it } from "node:test";
import assert from "node:assert/strict";
import { promises as fs } from "node:fs";
import os from "node:os";
import path from "node:path";
import { nullLogger } from "./helpers.js";
import { StubExecutor, type ExecutorResult, type RunContext } from "../src/executor.js";
import { SummaryRunner } from "../src/summary-runner.js";
import type { SdkQueryFn } from "../src/sdk-executor.js";
import type { ClaimProviderBinding } from "../src/protocol.js";
import { FakePrDescApi } from "./fake-pr-desc-api.js";
import { api, fakeGitlab, git, gitlabClaim, installHarness, runner } from "./runner-harness.js";

installHarness();

// Issue #5115 (M3, Claude): the run tells a mapped provider effort ONCE per gateway model, however many
// consumers hit that model. The executor (lead, subagents, intent/plan summaries), the Now summary and the
// PR-description editor pass all reach the same model here, through the real RunRunner.execute(): the
// summary model and the Now model are both `haiku`, which the map sends to `corp-haiku` at effort `low`.

const KEY = ["gw", "effort", "notice", "runner", "fixture"].join("-");
const HAIKU = "claude-haiku-4-5-20251001";
const NOTICE = 'provider model "corp-haiku" maps effort low: it replaces the engine default';
const binding = (): ClaimProviderBinding => ({
  provider_id: "p-1", revision: 1, engine: "claude", protocol: "anthropic_messages", base_url: "https://gw.example.test/a",
  auth_style: "bearer", credential: KEY, model_map: { haiku: { model: "corp-haiku", effort: "low" } },
});
const secrets = () => ({ forge_pat: "fixture-forge-pat-000000", anthropic_oauth_token: "", provider: binding() });

const homes: string[] = [];
after(async () => { await Promise.all(homes.map((d) => fs.rm(d, { recursive: true, force: true }))); });

/** A lead that optionally tells the notice first (as the SdkExecutor does for its own haiku call), then
 *  works a milestone until the Now pass has made its model call. */
class Lead extends StubExecutor {
  seen: ((n: { model: string; text: string }) => void) | undefined;
  constructor(private readonly tellFirst: boolean, private readonly nowCalled: () => boolean) { super(nullLogger()); }
  override async run(ctx: RunContext): Promise<ExecutorResult> {
    this.seen = ctx.providerEffortNotice;
    if (this.tellFirst) ctx.providerEffortNotice?.({ model: "corp-haiku", text: NOTICE });
    await ctx.reportProgress!({ completed: [], in_progress: ["m1"] }, [{ id: "m1", title: "Write the docs" }] as never);
    const until = Date.now() + 4000;
    while (!this.nowCalled() && Date.now() < until) {
      ctx.emit({ kind: "tool_use", agent: "lead", payload: { id: "t", name: "Bash", input: { command: "task gate:api", description: "Run the api gate" } } });
      await new Promise((r) => setTimeout(r, 25));
    }
    return super.run(ctx);
  }
}

const frames = (texts: string[]): SdkQueryFn => (() => (async function* () {
  yield { type: "assistant", message: { id: "m", model: HAIKU, role: "assistant", content: [{ type: "text", text: texts[0] }], usage: { input_tokens: 2, output_tokens: 2 } } };
  yield { type: "result", subtype: "success", is_error: false };
})()) as unknown as SdkQueryFn;

let iid = 51150;
async function drive(tellFirst: boolean): Promise<{ notices: string[]; lead: Lead; nowCalls: number; editorCalls: number }> {
  const prApi = new FakePrDescApi();
  api.prDescription = prApi;
  const gl = fakeGitlab();
  followSuccessfulPush(git, gl.pr, true);
  const claim = gitlabClaim(iid++, { secrets: secrets() as never, summary_model: "haiku" } as never);
  api.nowSummary.set(claim.run_id, true);
  const homeRoot = await fs.mkdtemp(path.join(os.tmpdir(), "uzi-effort-notice-"));
  homes.push(homeRoot);
  let nowCalls = 0;
  let editorCalls = 0;
  const nowQuery = ((params: Parameters<SdkQueryFn>[0]) => { nowCalls++; return frames(["Running the api gate"])(params); }) as SdkQueryFn;
  const editorQuery = (() => { editorCalls++; return (async function* () {
    yield { type: "assistant", message: { id: "e", model: HAIKU, role: "assistant",
      content: [{ type: "text", text: JSON.stringify({ summary: "Editor wrote this.", changes: ["c"], scope_notes: [], review_pointers: [] }) }],
      usage: { input_tokens: 2, output_tokens: 2 } } };
    yield { type: "result", subtype: "success", is_error: false };
  })(); }) as unknown as SdkQueryFn;
  const lead = new Lead(tellFirst, () => nowCalls > 0);
  await runner(lead, gl.gitlab, undefined, {
    nowSummary: { homeRoot, queryFn: nowQuery },
    summaryRunner: new SummaryRunner(nullLogger(), { queryFn: editorQuery, homeRoot }),
  }).execute(claim);
  const notices = api.messages(claim.run_id)
    .filter((m) => m.kind === "status")
    .map((m) => (m.payload as { text?: unknown } | undefined)?.text)
    .filter((t): t is string => typeof t === "string" && t.startsWith("provider model "));
  return { notices, lead, nowCalls, editorCalls };
}

describe("one provider-effort notice per run across the executor, the Now summary and the PR description (issue #5115)", () => {
  it("the Now pass and the PR-description editor pass hit the same mapped model: the run is told once", async () => {
    const out = await drive(false);
    assert.ok(out.nowCalls > 0, "control: the Now pass made its model call");
    assert.ok(out.editorCalls > 0, "control: the editor pass made its model call");
    assert.deepEqual(out.notices, [NOTICE]);
  });

  it("the executor's own notice (RunContext.providerEffortNotice) is the same sink: nothing is repeated by either pass", async () => {
    const out = await drive(true);
    assert.equal(typeof out.lead.seen, "function", "the runner hands the executor the run's notice sink");
    assert.ok(out.nowCalls > 0 && out.editorCalls > 0, "control: both passes made their model calls");
    assert.deepEqual(out.notices, [NOTICE]);
  });
});
