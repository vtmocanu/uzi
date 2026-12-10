// Issue #105: the resume preflight. Two properties are pinned here, both load-bearing.
//
// SUPERSET (the glob is deliberately broader than the CLI's own lookup): the check finds
// a transcript in ANY project dir, and through a SYMLINKED one — so it can never produce
// a FALSE ABSENT, the one destructive error. The CLI encodes realpath(cwd), so a single
// computed dir would false-absent on any symlinked data dir; the glob's only possible
// error is a harmless false present. See the sdk-session.ts header for the full argument.
//
// FAIL-OPEN cut line: "the file is not there" (ENOENT/ENOTDIR) is an answer and drops the
// resume; anything else (unreadable dir, unparseable id) is a failure to look and keeps
// it, because a spurious absent silently discards a good session.
//
// The path layout (`$HOME/.claude/projects/<dir>/<sid>.jsonl`) was verified against the
// real CLI shipped with @anthropic-ai/claude-agent-sdk 0.3.201: an empty HOME makes
// `--resume` fail locally with "No conversation found with session ID: …" (exit 1,
// duration_api_ms 0 — it never reaches the API), and planting a transcript at that path
// gets the same invocation past resolution and on to an auth failure.

import { describe, it, beforeEach, afterEach } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import {
  sessionTranscriptResolvable,
  isResumeTranscriptIncompatible,
  isResumeRefusalResultFrame,
  ResumeTranscriptRefusedError,
} from "../src/sdk-session.js";

const SID = "11111111-2222-3333-4444-555555555555";

let home: string;

beforeEach(() => {
  home = fs.mkdtempSync(path.join(os.tmpdir(), "uzi-sdksession-"));
});

afterEach(() => {
  fs.chmodSync(home, 0o700); // a test below drops permissions; restore so rm works
  fs.rmSync(home, { recursive: true, force: true });
});

/** Plant a transcript the way the CLI writes one: one dir per cwd, `<sid>.jsonl`. */
function plant(encodedCwd: string, sessionId: string): void {
  const dir = path.join(home, ".claude", "projects", encodedCwd);
  fs.mkdirSync(dir, { recursive: true });
  fs.writeFileSync(path.join(dir, `${sessionId}.jsonl`), "{}\n");
}

describe("sessionTranscriptResolvable (issue #105)", () => {
  it("finds a transcript under its project dir", async () => {
    plant("-data-runner-repo-issue-7", SID);
    assert.equal(await sessionTranscriptResolvable(home, SID), true);
  });

  it("finds it regardless of WHICH project dir holds it (glob is a deliberate superset)", async () => {
    // This is the guard against re-narrowing to one computed path. The CLI encodes
    // realpath(cwd), so a single computed dir false-absents on any symlinked data dir
    // and silently discards a live session; the glob cannot. See sdk-session.ts header.
    plant("-some-entirely-different-cwd", SID);
    assert.equal(await sessionTranscriptResolvable(home, SID), true);
  });

  it("reports absent when the HOME has no .claude/projects at all — the cross-worker case", async () => {
    // Exactly what a different worker sees: `agent-home/<runId>` never existed here.
    assert.equal(await sessionTranscriptResolvable(home, SID), false);
  });

  it("reports absent when the projects dir exists but holds a DIFFERENT session", async () => {
    plant("-data-runner-repo-issue-7", "99999999-8888-7777-6666-555555555555");
    assert.equal(await sessionTranscriptResolvable(home, SID), false);
  });

  it("ignores stray files next to the project dirs", async () => {
    const projects = path.join(home, ".claude", "projects");
    fs.mkdirSync(projects, { recursive: true });
    fs.writeFileSync(path.join(projects, `${SID}.jsonl`), "{}\n"); // not inside a project dir
    assert.equal(await sessionTranscriptResolvable(home, SID), false);
  });

  it("finds a transcript through a SYMLINKED project dir (no isDirectory filter)", async () => {
    // A Dirent for a symlink-to-dir has isDirectory() === false. An isDirectory()
    // guard would skip it and answer absent — a false absent, the one destructive
    // error. This is why the loop carries no such guard. The realpath finding proves
    // symlinked path components exist in this environment, so this is not academic.
    const projects = path.join(home, ".claude", "projects");
    const realDir = path.join(home, "real-project-dir");
    fs.mkdirSync(realDir, { recursive: true });
    fs.writeFileSync(path.join(realDir, `${SID}.jsonl`), "{}\n");
    fs.mkdirSync(projects, { recursive: true });
    fs.symlinkSync(realDir, path.join(projects, "-a-symlinked-project-dir"));
    assert.equal(await sessionTranscriptResolvable(home, SID), true);
  });

  it("FAILS OPEN on a session id that is not UUID-shaped (never joins it onto a path)", async () => {
    // Keeping the resume yields the CLI's loud, honest failure. Silently starting
    // fresh on an id we merely failed to parse would be the worse answer.
    for (const bogus of ["", "../../etc/passwd", "not-a-uuid", `${SID}/..`]) {
      assert.equal(await sessionTranscriptResolvable(home, bogus), true, bogus);
    }
  });

  it("FAILS OPEN when the projects dir cannot be read (an error is not an answer)", async (t) => {
    if (process.getuid?.() === 0) return t.skip("root ignores directory permissions");
    const projects = path.join(home, ".claude", "projects");
    fs.mkdirSync(projects, { recursive: true });
    fs.chmodSync(home, 0o000); // EACCES on the readdir, not ENOENT
    try {
      assert.equal(await sessionTranscriptResolvable(home, SID), true);
    } finally {
      fs.chmodSync(home, 0o700);
    }
  });
});

// Issue #4201 m2d: the allowlist of transcript-incompatibility failures that a post-switch resume refusal
// may answer with a fresh session. Auth, billing, policy, transport and partial failures are not on it.
describe("isResumeTranscriptIncompatible (issue #4201)", () => {
  it("accepts the CLI's pre-model session-resolution failure, bare or wrapped", () => {
    assert.equal(isResumeTranscriptIncompatible(new Error("No conversation found with session ID: 1234")), true);
    assert.equal(isResumeTranscriptIncompatible(new Error("agent run failed: No conversation found with session ID: abc")), true);
    assert.equal(isResumeTranscriptIncompatible(new Error("outer", { cause: new Error("No conversation found with session ID: x") })), true);
  });
  it("rejects every other failure and non-errors", () => {
    for (const message of ["401 Unauthorized", "provider error: 402 billing", "usage policy violation", "ECONNRESET", "rate limited", "agent run failed: unknown"])
      assert.equal(isResumeTranscriptIncompatible(new Error(message)), false, message);
    assert.equal(isResumeTranscriptIncompatible("No conversation found with session ID: x"), false, "only Error instances");
    assert.equal(isResumeTranscriptIncompatible(undefined), false);
  });
});

// Issue #5065: the refusal arrives as a RESULT FRAME, judged on the raw frame. The shape below is the exact
// frame the pinned SDK yielded in an offline probe (first and only frame, no api_error_status/terminal_reason).
describe("isResumeRefusalResultFrame (issue #5065)", () => {
  const ID = "sess-1";
  const observed = (): Record<string, unknown> => ({
    type: "result",
    subtype: "error_during_execution",
    duration_ms: 0,
    duration_api_ms: 0,
    is_error: true,
    num_turns: 0,
    stop_reason: null,
    session_id: ID,
    total_cost_usd: 0,
    usage: {
      output_tokens_details: { thinking_tokens: 0 },
      input_tokens: 0,
      cache_creation_input_tokens: 0,
      cache_read_input_tokens: 0,
      output_tokens: 0,
      server_tool_use: { web_search_requests: 0, web_fetch_requests: 0 },
      service_tier: "standard",
      cache_creation: { ephemeral_1h_input_tokens: 0, ephemeral_5m_input_tokens: 0 },
      inference_geo: "",
      iterations: [],
      speed: "standard",
      fallback_credit: null,
    },
    modelUsage: {},
    permission_denials: [],
    uuid: "refusal-frame-fixture",
    errors: [`No conversation found with session ID: ${ID}`],
    result_index: 0,
  });
  const mutate = (fn: (f: Record<string, unknown>) => void): Record<string, unknown> => {
    const f = observed();
    fn(f);
    return f;
  };
  const usageOf = (f: Record<string, unknown>): Record<string, unknown> => f["usage"] as Record<string, unknown>;

  it("accepts the observed frame", () => {
    assert.equal(isResumeRefusalResultFrame(observed(), ID), true);
  });
  it("accepts an absent usage, an absent session_id, and absent cost and api duration", () => {
    assert.equal(isResumeRefusalResultFrame(mutate((f) => { delete f["usage"]; }), ID), true);
    assert.equal(isResumeRefusalResultFrame(mutate((f) => { delete f["session_id"]; }), ID), true);
    assert.equal(isResumeRefusalResultFrame(mutate((f) => { delete f["duration_api_ms"]; delete f["total_cost_usd"]; }), ID), true);
    assert.equal(isResumeRefusalResultFrame(mutate((f) => { delete f["modelUsage"]; }), ID), true);
  });
  it("accepts repeated identical error entries", () => {
    const entry = `No conversation found with session ID: ${ID}`;
    assert.equal(isResumeRefusalResultFrame(mutate((f) => { f["errors"] = [entry, entry]; }), ID), true);
  });

  const negatives: Array<[string, (f: Record<string, unknown>) => void]> = [
    ["a different id in the error string", (f) => { f["errors"] = ["No conversation found with session ID: other"]; }],
    ["a missing id", (f) => { f["errors"] = ["No conversation found with session ID"]; }],
    ["a truncated message", (f) => { f["errors"] = ["No conversation found with"]; }],
    ["extra text after the id", (f) => { f["errors"] = [`No conversation found with session ID: ${ID} (see logs)`]; }],
    ["extra text before the phrase", (f) => { f["errors"] = [`agent run failed: No conversation found with session ID: ${ID}`]; }],
    ["a different prefix case", (f) => { f["errors"] = [`no conversation found with session ID: ${ID}`]; }],
    ["a non-string entry", (f) => { f["errors"] = [42]; }],
    ["a mixed entry", (f) => { f["errors"] = [`No conversation found with session ID: ${ID}`, "something else"]; }],
    ["empty errors", (f) => { f["errors"] = []; }],
    ["missing errors", (f) => { delete f["errors"]; }],
    ["errors that is not an array", (f) => { f["errors"] = `No conversation found with session ID: ${ID}`; }],
    ["an api_error_status of null", (f) => { f["api_error_status"] = null; }],
    ["an api_error_status of 529", (f) => { f["api_error_status"] = 529; }],
    ["an api_error_status of a string", (f) => { f["api_error_status"] = "x"; }],
    ["a terminal_reason key", (f) => { f["terminal_reason"] = "api_error"; }],
    ["a missing num_turns", (f) => { delete f["num_turns"]; }],
    ["a num_turns of \"0\"", (f) => { f["num_turns"] = "0"; }],
    ["a num_turns of 1", (f) => { f["num_turns"] = 1; }],
    ["a duration_api_ms of 5", (f) => { f["duration_api_ms"] = 5; }],
    ["a duration_api_ms of \"0\"", (f) => { f["duration_api_ms"] = "0"; }],
    ["a total_cost_usd of 0.01", (f) => { f["total_cost_usd"] = 0.01; }],
    ["a usage.input_tokens of 3", (f) => { usageOf(f)["input_tokens"] = 3; }],
    ["a usage.output_tokens of \"0\"", (f) => { usageOf(f)["output_tokens"] = "0"; }],
    ["a usage.cache_read_input_tokens of null", (f) => { usageOf(f)["cache_read_input_tokens"] = null; }],
    ["a positive nested usage number", (f) => { (usageOf(f)["server_tool_use"] as Record<string, unknown>)["web_search_requests"] = 1; }],
    ["a nested thinking_tokens of \"0\"", (f) => { (usageOf(f)["output_tokens_details"] as Record<string, unknown>)["thinking_tokens"] = "0"; }],
    ["a nested ephemeral_1h_input_tokens of null", (f) => { (usageOf(f)["cache_creation"] as Record<string, unknown>)["ephemeral_1h_input_tokens"] = null; }],
    ["a nested web_fetch_requests that is an object", (f) => { (usageOf(f)["server_tool_use"] as Record<string, unknown>)["web_fetch_requests"] = {}; }],
    ["a non-empty usage.iterations", (f) => { usageOf(f)["iterations"] = [{ input_tokens: 0 }]; }],
    ["a usage that is not an object", (f) => { f["usage"] = null; }],
    ["a non-empty modelUsage", (f) => { f["modelUsage"] = { m: { inputTokens: 0 } }; }],
    ["a modelUsage that is not an object", (f) => { f["modelUsage"] = []; }],
    ["is_error false", (f) => { f["is_error"] = false; }],
    ["a missing is_error", (f) => { delete f["is_error"]; }],
    ["another subtype", (f) => { f["subtype"] = "success"; }],
    ["another type", (f) => { f["type"] = "assistant"; }],
    ["a mismatched session_id", (f) => { f["session_id"] = "other"; }],
  ];
  for (const [name, change] of negatives) {
    it(`rejects ${name}`, () => {
      assert.equal(isResumeRefusalResultFrame(mutate(change), ID), false);
    });
  }
  it("rejects non-object inputs", () => {
    for (const value of [undefined, null, "result", 0, [], [observed()]]) assert.equal(isResumeRefusalResultFrame(value, ID), false);
  });
  it("judges against the requested id, not the one in the frame", () => {
    assert.equal(isResumeRefusalResultFrame(observed(), "other"), false);
  });
});

describe("ResumeTranscriptRefusedError (issue #5065)", () => {
  it("passes the original message through, with its own name and no extra text", () => {
    const original = new Error("agent run failed: error_during_execution");
    const err = new ResumeTranscriptRefusedError(original, false);
    assert.equal(err.name, "ResumeTranscriptRefusedError");
    assert.equal(err.message, "agent run failed: error_during_execution");
    assert.ok(err instanceof Error);
    assert.equal(err.original, original);
    assert.equal(err.positiveUsage, false);
    assert.equal(err.heldUnverified, undefined);
  });
  it("carries the barrier's held error when given one", () => {
    const held = new Error("held");
    const err = new ResumeTranscriptRefusedError(new Error("x"), true, held);
    assert.equal(err.positiveUsage, true);
    assert.equal(err.heldUnverified, held);
  });
});
