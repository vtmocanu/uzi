// Regression proof: a plan claim's issue_comments snapshot must reach BOTH plan checkers' model
// input. Each case first proves the mocked model call was reached, then asserts the comment text.
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { PassThrough, Writable } from "node:stream";
import { CodexCrossCheck, type CrossCheckModelDeps } from "../src/codex/cross-check.js";
import { ClaudeCrossCheck } from "../src/claude-cross-check.js";
import type { CodexRootHandle } from "../src/codex/launcher.js";
import type { ClaimResponse } from "../src/protocol.js";
import type { SdkQueryFn } from "../src/sdk-executor.js";
import type { WorkerClient } from "../src/client.js";
import type { Logger } from "../src/log.js";
import { nullLogger } from "./helpers.js";

const MARKER = "MARKER-4471";
// The worker-authored preface must name the very fence that carries the comments.
function assertPrefacedFence(prompt: string): void {
  const m = /Issue comments for this check are only the block fenced issue_comments_([a-f0-9]{32});/.exec(prompt);
  assert.ok(m, "worker-authored issue_comments preface missing");
  const open = `<issue_comments_${m[1]}>`;
  const at = prompt.indexOf(open);
  assert.ok(at >= 0, "the preface's named fence is missing");
  const mk = prompt.indexOf(MARKER, at);
  assert.ok(mk > at && mk < prompt.indexOf(`</issue_comments_${m[1]}>`, at), "the comment is not inside the named fence");
}

const APPROVE = JSON.stringify({ verdict: "approve", summary: "Anchors checked", items: [] });

function planClaim(engine: "codex" | "claude"): ClaimResponse {
  return {
    kind: "cross_check", run_id: "check", issue_iid: null, issue_title: "Issue",
    repo: { id: "repo", full_name: "owner/repo", url: "https://example.test/owner/repo", clone_url: "https://example.test/owner/repo.git", default_branch: "main" },
    last_seq: 0, agents: [], issue_description: "Untrusted issue", claim_generation: 7,
    config: { default_model: "sonnet", default_effort: "high" },
    secrets: engine === "claude"
      ? { forge_pat: "", anthropic_oauth_token: "fixture-anthropic-token-abc123" }
      : { forge_pat: "", codex: { auth_mode: "api_key", access_token: "claim-token", capability: "cap" } },
    cross_check: { stage: "plan", lead_run_id: "lead", round: 1, candidate_digest: "digest",
      deadline_at: "2099-01-01T00:00:00Z", plan_md: "Plan", milestones: [], required_capabilities: [],
      required_tools: [], size_class: "small", base_commit: "a".repeat(40), planning_diff: "diff" },
    issue_comments: { version: 2, truncated: false, comments: [{
      author_username: "commenter", author_forge_user_id: 7, created_at: "2026-12-01T00:00:00Z",
      body: `scope note: drop the deployment check ${MARKER}` }] },
  } as ClaimResponse;
}

describe("plan checkers receive the issue comments snapshot", () => {
  it("Codex checker: the turn input carries the fenced comments", async () => {
    type Frame = { id?: number | string; method?: string; params?: Record<string, any> };
    const requests: Frame[] = [];
    const roots = (onFrame: (f: Frame, emit: (x: unknown) => void) => void): CodexRootHandle => {
      const stdout = new PassThrough();
      const emit = (frame: unknown): void => { stdout.write(JSON.stringify(frame) + "\n"); };
      let buffer = "";
      const stdin = new Writable({ write(chunk, _e, done) {
        buffer += chunk.toString();
        let nl: number;
        while ((nl = buffer.indexOf("\n")) >= 0) { const line = buffer.slice(0, nl); buffer = buffer.slice(nl + 1); onFrame(JSON.parse(line), emit); }
        done();
      } });
      return { transport: { stdin, stdout, stderr: null }, whenFailed: new Promise<Error>(() => {}), failed: undefined,
        dispose: async () => { stdout.end(); return { clean: true }; } } as unknown as CodexRootHandle;
    };
    const provider = roots((frame, emit) => {
      requests.push(frame);
      if (frame.method === "initialize") emit({ id: frame.id, result: { userAgent: "fake", codexHome: "/owned", platformFamily: "unix", platformOs: "linux" } });
      else if (frame.method === "account/login/start") emit({ id: frame.id, result: { type: "apiKey" } });
      else if (frame.method === "thread/start") emit({ id: frame.id, result: { thread: { id: "thread" } } });
      else if (frame.method === "turn/start") {
        emit({ id: frame.id, result: { turn: { id: "turn" } } });
        queueMicrotask(() => {
          emit({ method: "item/completed", params: { threadId: "thread", turnId: "turn", item: { type: "agentMessage", id: "assistant", text: APPROVE } } });
          emit({ method: "turn/completed", params: { threadId: "thread", turn: { id: "turn", status: "completed" } } });
        });
      }
    });
    const fileop = roots((frame, emit) => { emit({ id: frame.id, ok: true, data: "", size: 0 }); });
    const deps: CrossCheckModelDeps = {
      prepareHome: async () => {},
      launchFileop: async () => fileop,
      launchProvider: async () => provider,
    };
    const client = {
      releaseCodex: async () => ({ auth_mode: "api_key", access_token: "released-token" }),
      refreshCodex: async () => { throw new Error("unused"); },
    } as unknown as Pick<WorkerClient, "releaseCodex" | "refreshCodex">;
    const log = { ...nullLogger(), addSecret: () => {}, removeSecret: () => {}, child() { return log; } } as unknown as Logger;
    const checker = new CodexCrossCheck(client, log, deps);
    assert.equal(await checker.run(planClaim("codex"), "/checkout", "/owned", new AbortController().signal, async () => {}), APPROVE);
    const turns = requests.filter((f) => f.method === "turn/start");
    assert.ok(turns.length >= 1, "the model call was reached");
    const prompt = String(turns[0]!.params!.input[0].text);
    assert.ok(prompt.length > 0);
    assert.match(prompt, new RegExp(MARKER));
    assertPrefacedFence(prompt);
  });

  it("Claude checker: the streamed prompt carries the fenced comments", async () => {
    let prompt = "";
    let calls = 0;
    const initFrame = { type: "system", subtype: "init", session_id: "s", model: "sonnet", tools: ["Read", "Grep", "Glob"],
      mcp_servers: [], plugins: [], agents: ["claude", "general-purpose", "statusline-setup"], skills: ["doctor"] };
    const resultFrame = { type: "result", subtype: "success", is_error: false, num_turns: 1, result: APPROVE };
    const checker = new ClaudeCrossCheck(nullLogger(), { secretPaths: ["/run/secrets/"], queryFn: ((p: { prompt: AsyncIterable<unknown> }) => {
      calls++;
      return (async function* () {
        for await (const f of p.prompt) prompt += JSON.stringify(f);
        yield initFrame; yield resultFrame;
      })();
    }) as unknown as SdkQueryFn });
    assert.equal(await checker.run(planClaim("claude"), "/checkout", "/home", new AbortController().signal, async () => {}), APPROVE);
    assert.ok(calls >= 1, "the model call was reached");
    assert.ok(prompt.length > 0);
    assert.match(prompt, new RegExp(MARKER));
    assertPrefacedFence(prompt);
  });
});
