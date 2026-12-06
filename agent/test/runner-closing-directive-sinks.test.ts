// issue #5042 — sinks are never held (T9, T15) and the Codex in-permit milestone (T16), over the real runner.
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import type { BoundaryPermit, CodexExecutionSafety } from "../src/harness.js";
import { LimitReachedError } from "../src/limit.js";
import { CredentialSwitchSignal } from "../src/steering.js";
import { api, fx, git, installHarness } from "./runner-harness.js";
import { recordingLogger } from "./helpers.js";
import {
  CLOSING, ENV, IDENT, REFS, commitMsg, gitIn, lines, scenario, type Scene,
} from "./runner-closing-directive-fixture.js";

installHarness();

/** Count calls of the runner's closing check, so a sink is proven never to consult it. */
function countVerdicts(s: Scene): { calls: () => number } {
  let n = 0;
  const target = s.r as unknown as { closingCheckpointVerdict: (...a: unknown[]) => Promise<unknown> };
  const real = target.closingCheckpointVerdict.bind(s.r);
  target.closingCheckpointVerdict = (...a) => { n++; return real(...a); };
  return { calls: () => n };
}

/** Start the linear recipe's rebase only: it stops at the first `break`, with a detached HEAD, mid-rebase. */
function startRebaseOnly(tree: string, followUp: string): void {
  const line = followUp.split("\n").find((l) => l.trimStart().startsWith("GIT_SEQUENCE_EDITOR="));
  assert.ok(line, "the follow-up carries the rebase recipe");
  const env = { ...ENV, GIT_EDITOR: "true", GIT_COMMITTER_NAME: "t", GIT_COMMITTER_EMAIL: "t@t", GIT_AUTHOR_NAME: "t", GIT_AUTHOR_EMAIL: "t@t" };
  execFileSync("sh", ["-c", line.trim()], { cwd: tree, env, stdio: "pipe" });
}

describe("sinks are never held (#5042)", () => {
  it("T9: a pause during a reword turn stopped at the rebase break (detached HEAD) is not refused, and the latest work is published", async () => {
    await scenario({ tickRig: true }, async (s) => {
      const tree = s.ctx.worktreePath;
      const flagged = commitMsg(tree, "a.txt", CLOSING(s.iid));
      const head = commitMsg(tree, "b.txt", REFS(s.iid));
      s.elapse();
      assert.equal(await s.tick(), "closing_directive_pending");
      const turn = await s.midRun();
      assert.equal(turn.action, "remediate");
      assert.ok(turn.followUp!.includes(flagged));
      const verdicts = countVerdicts(s);
      startRebaseOnly(tree, turn.followUp!);
      assert.equal(gitIn(tree, ["rev-parse", "--abbrev-ref", "HEAD"]), "HEAD", "stopped mid-rebase on a detached HEAD");
      const parked = await s.ctx.parkForPause!({ completedCount: 1, total: 2 });
      assert.equal(parked, true, "the pause is not refused");
      assert.ok(s.uploads.length >= 1, "the latest work was published unheld");
      assert.ok(s.uploads.includes(head), JSON.stringify({ uploads: s.uploads, head }));
      assert.ok(s.f.closingDirective.uploadedTips.includes(head), "the sink upload is recorded");
      assert.equal(verdicts.calls(), 0, "the pause sink never consults the closing check");
      assert.ok(!(await s.feed()).some((t) => /pause_failed|pause failed/i.test(t)));
      // Resume: the pause uploaded the whole range, so the next consumer judgement and tick find nothing to
      // flag and offer no new reword turn for those commits.
      assert.equal(s.f.closingDirective.attempts, 1, "one turn was offered before the pause");
      assert.equal((await s.midRun()).action, "proceed", "no new mid-run reword turn after the resume");
      assert.equal((await s.done()).action, "proceed", "no new done-gate reword turn after the resume");
      assert.equal(s.f.closingDirective.attempts, 1, "no attempt was spent after the resume");
      assert.equal(s.f.closingDirective.trigger, undefined);
      s.elapse();
      assert.notEqual(await s.tick(), "closing_directive_pending", "the resumed run never holds the published range again");
      const after = await s.feed();
      assert.equal(lines(after, /reword requested/).length, 1, JSON.stringify(after));
      assert.deepEqual(lines(after, /lifted/), [], "the hit simply disappears under the published floor: no lifted line");
      s.result.pausedAt = { completedCount: 1, total: 2 };
    });
    assert.ok(api.states.some((st) => st.body.status === "paused"), "the run parked paused");
  });

  it("T15: the completion-hold capture publishes a held commit unheld, and the next evaluation lifts it as uploaded", async () => {
    await scenario({ tickRig: true }, async (s: Scene) => {
      const sha = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      s.elapse();
      assert.equal(await s.tick(), "closing_directive_pending");
      const verdicts = countVerdicts(s);
      const captured = await (s.r as unknown as {
        captureHoldContext: (c: unknown, f: unknown, l: unknown) => Promise<{ verified: boolean; published: boolean; head: string | null }>;
      }).captureHoldContext(s.claim, s.f, (s.f as unknown as { runLog: unknown }).runLog);
      assert.equal(captured.published, true, JSON.stringify(captured));
      assert.deepEqual(s.uploads, [sha], "the hold capture uploaded the commit unheld");
      assert.equal(verdicts.calls(), 0, "the hold-capture sink never consults the closing check");
      assert.ok(s.f.closingDirective.uploadedTips.includes(sha));
      s.elapse();
      assert.notEqual(await s.tick(), "closing_directive_pending", "the uploaded commit is under the floor: not held again");
      assert.equal((await s.midRun()).action, "proceed", "no turn is offered for an uploaded commit");
      const later = commitMsg(s.ctx.worktreePath, "b.txt", CLOSING(s.iid));
      s.elapse();
      // The uploaded closing commit is under the floor; only the new commit is judged.
      assert.equal(await s.tick(), "closing_directive_pending");
      assert.ok(lines(await s.feed(), /checkpoint publish withheld/).some((t) => t.includes(later.slice(0, 12))));
    });
  });
});

const feedOf = (runId: string): string[] =>
  api.messages(runId).filter((m) => m.kind === "status" && m.agent === "worker").map((m) => String(m.payload.text));

describe("terminal sinks publish a held closing commit unheld (#5042, T15)", () => {
  const sinks: Array<{ name: string; claim?: Record<string, unknown>; end: (s: Scene) => unknown; status?: string }> = [
    {
      name: "limit park", claim: { wait_on_limit: true }, status: "limit_wait",
      end: () => new LimitReachedError({ resetsAtMs: Date.now() + 3600_000, rateLimitType: "five_hour" }),
    },
    { name: "worker shutdown", end: (s) => { s.r.shutdown(); return new Error("shutdown fixture"); } },
    { name: "credential-switch capture", status: "credential_switch", end: () => new CredentialSwitchSignal() },
  ];
  for (const sink of sinks) {
    it(`${sink.name}: the held commit is uploaded unheld, never judged, and the recovery is reported after the confirmation`, async () => {
      let verdicts: { calls: () => number } | undefined;
      let sha = "";
      let flight: Scene["f"] | undefined;
      const res = await scenario({ tickRig: true, ...(sink.claim ? { claim: sink.claim } : {}) }, async (s) => {
        sha = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
        s.elapse();
        assert.equal(await s.tick(), "closing_directive_pending");
        assert.deepEqual(s.uploads, []);
        verdicts = countVerdicts(s);
        flight = s.f;
        s.endWith(sink.end(s));
      });
      assert.ok(sink.status === undefined || api.states.some((st) => st.runId === res.runId && st.body.status === sink.status),
        `${sink.name}: reached ${sink.status}: ${JSON.stringify(api.states.filter((st) => st.runId === res.runId).map((st) => st.body.status))}`);
      assert.deepEqual(res.uploads, [sha], `${sink.name} published the held commit`);
      assert.equal(verdicts!.calls(), 0, `${sink.name} never consults the closing check`);
      assert.ok(flight!.closingDirective.uploadedTips.includes(sha), "the sink upload is recorded");
      assert.equal(flight!.closingDirective.attempts, 0, "no reword turn was spent");
      const feed = feedOf(res.runId);
      assert.equal(lines(feed, /checkpoint publish withheld: closing_directive/).length, 1, JSON.stringify(feed));
      assert.deepEqual(lines(feed, /lifted|reword requested/), [], "a sink upload leaves no lifted line and no turn");
      assert.equal(lines(feed, /checkpoint publishing recovered — published to origin/).length, 1, JSON.stringify(feed));
    });
  }

  // The capture-first wall park the executor requests mid-body publishes through the shared hold capture, unheld.
  // (The iteration park needs a negotiated protocol feature the harness claim does not carry: not drivable here.)
  const parks: Array<{ name: string; call: (s: Scene) => Promise<unknown> }> = [
    { name: "wall park", call: (s) => s.ctx.parkForWall!({ completedCount: 1, total: 2 }) },
  ];
  for (const park of parks) {
    it(`${park.name}: the held commit is uploaded unheld and never judged`, async () => {
      let verdicts: { calls: () => number } | undefined;
      let sha = "";
      await scenario({ tickRig: true }, async (s) => {
        sha = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
        s.elapse();
        assert.equal(await s.tick(), "closing_directive_pending");
        verdicts = countVerdicts(s);
        const outcome = await park.call(s);
        assert.equal(outcome, "parked");
        assert.deepEqual(s.uploads, [sha], `${park.name} published the held commit (outcome ${String(outcome)})`);
        assert.equal(verdicts.calls(), 0, `${park.name} never consults the closing check`);
        assert.equal(s.f.closingDirective.attempts, 0);
        assert.deepEqual(lines(await s.feed(), /lifted|reword requested/), []);
        s.result.pausedAt = { completedCount: 1, total: 2 };
      });
    });
  }
});

/** A Codex-style execution safety: `withBoundary` runs the checkpoint inside a permit, children spawn for real. */
function codexSafety(inPermit: { now: boolean }): CodexExecutionSafety {
  const safety: CodexExecutionSafety = {
    kind: "codex",
    acceptsTerminalDisposal: () => false,
    withBoundary: async (req, action) => {
      const ac = new AbortController();
      inPermit.now = true;
      try {
        return await action({ epoch: 1, boundary: req.boundary, signal: ac.signal } as unknown as BoundaryPermit);
      } finally {
        inPermit.now = false;
      }
    },
    spawnBoundaryProcess: async (_permit, request) => {
      const [command, ...args] = request.argv;
      const child = spawn(command!, args, { cwd: request.cwd, env: request.env, stdio: ["pipe", "pipe", "pipe"] });
      const completed = new Promise<{ code: number }>((resolve, reject) => {
        child.once("error", reject);
        child.once("exit", (code, sig) => resolve({ code: code ?? (sig ? 128 : 1) }));
      });
      return {
        stdin: child.stdin, stdout: child.stdout, stderr: child.stderr,
        cancel: async () => { if (child.exitCode === null && child.signalCode === null) child.kill("SIGKILL"); await completed; },
        completed,
      };
    },
    dispose: async () => ({ kind: "disposed" }),
  };
  return safety;
}

describe("Codex in-permit milestone (#5042, T16)", () => {
  const WORKFLOW = ".github/workflows/ci.yml";
  const githubRepo = () => ({ repo: { id: "r1", url: "https://github.com/org/repo", clone_url: fx.originPath, forge_type: "github" } });
  const advanceWorkflow = (note: string): void => {
    fs.mkdirSync(path.join(fx.originPath, ".github/workflows"), { recursive: true });
    fs.writeFileSync(path.join(fx.originPath, WORKFLOW), `name: ci\non: push\njobs: {}\n# ${note}\n`);
    gitIn(fx.originPath, ["add", "-A"]);
    gitIn(fx.originPath, [...IDENT, "commit", "-q", "-m", `workflow ${note}`]);
  };
  const progress = { completed: ["m1"], in_progress: [] };

  /** Count the proof-phase git reads, which must never run inside the permit. */
  function proofCalls(permit: { now: boolean }): { inPermit: () => number; total: () => number; restore: () => void } {
    let inside = 0;
    let total = 0;
    const reals = new Map<string, unknown>();
    for (const name of ["closingRewriteRange", "unpublishedRangeProof"] as const) {
      const real = (git[name] as (...a: unknown[]) => Promise<unknown>).bind(git);
      reals.set(name, real);
      (git as unknown as Record<string, unknown>)[name] = async (...a: unknown[]) => {
        total++;
        if (permit.now) inside++;
        return real(...a);
      };
    }
    return {
      inPermit: () => inside, total: () => total,
      restore: () => { for (const [name, real] of reals) (git as unknown as Record<string, unknown>)[name] = real; },
    };
  }

  it("a clean milestone lands with the workflow overlay, with no proof work in the permit", async () => {
    advanceWorkflow("base");
    const permit = { now: false };
    const proofs = proofCalls(permit);
    try {
      await scenario({ claim: githubRepo(), github: true, safety: codexSafety(permit), tickRig: true }, async (s) => {
        const real = commitMsg(s.ctx.worktreePath, "a.txt", REFS(s.iid));
        advanceWorkflow("advanced");
        await s.ctx.checkpoint!({ reap: true, progress });
        assert.equal(s.uploads.length, 1, "the milestone published inside the permit");
        assert.notEqual(s.uploads[0], real, "the upload is the overlay commit");
        assert.equal(gitIn(s.f.barePath, ["rev-list", "--parents", "-n", "1", s.uploads[0]!]).split(" ").at(-1), real, "over the real tip");
        assert.equal(proofs.inPermit(), 0);
        // An overlay-only upload records the overlay tip AND the raw source SHA it was built over, so the
        // unpublished proof recognises the real commit as published too (T19).
        const recorded = s.f.closingDirective.uploadedTips;
        assert.ok(recorded.includes(s.uploads[0]!), "the overlay tip is recorded");
        assert.ok(recorded.includes(real), "the raw source SHA is recorded alongside the overlay tip");
        assert.deepEqual(lines(await s.feed(), /closing|withheld|lifted/), []);
      });
      assert.equal(proofs.total(), 0, "a clean candidate never reaches the proof");
    } finally {
      proofs.restore();
    }
  });

  it("the closing reads of a permit milestone never outlive its soft deadline, even with a longer scan budget", async () => {
    advanceWorkflow("base");
    const permit = { now: false };
    const seen: Array<{ name: string; deadlineAt: number }> = [];
    const g = git as unknown as Record<string, (...a: unknown[]) => Promise<unknown>>;
    const reals = new Map<string, (...a: unknown[]) => Promise<unknown>>();
    for (const name of ["packFloorFor", "closingScanMessages"]) {
      const real = g[name]!.bind(git);
      reals.set(name, real);
      g[name] = (...a) => {
        if (recording) seen.push({ name, deadlineAt: (a.at(-1) as { deadlineAt: number }).deadlineAt });
        return real(...a);
      };
    }
    let soft = 0;
    let recording = false;
    try {
      await scenario({
        claim: githubRepo(), github: true, safety: codexSafety(permit), tickRig: true,
        hooks: {
          scanDeadlineMs: 600_000,
          armSoftDeadline: () => { soft = Date.now() + 5_000; return { deadlineAt: soft, cancel: () => undefined }; },
        },
      }, async (s) => {
        commitMsg(s.ctx.worktreePath, "a.txt", REFS(s.iid));
        advanceWorkflow("advanced");
        recording = true;
        await s.ctx.checkpoint!({ reap: true, progress });
        recording = false;
        assert.equal(s.uploads.length, 1, "the milestone published inside the permit");
      });
    } finally {
      for (const [name, real] of reals) g[name] = real;
    }
    assert.ok(soft > 0, "the soft deadline was armed");
    assert.ok(seen.some((c) => c.name === "packFloorFor") && seen.some((c) => c.name === "closingScanMessages"), JSON.stringify(seen));
    for (const c of seen) assert.ok(c.deadlineAt <= soft, `${c.name} deadline ${c.deadlineAt - soft}ms past the soft deadline`);
  });

  it("a soft deadline that expires during the closing detection of a permit milestone is the existing soft-deadline outcome: nothing is uploaded and the closing state is untouched", async () => {
    advanceWorkflow("base");
    const permit = { now: false };
    const g = git as unknown as Record<string, (...a: unknown[]) => Promise<unknown>>;
    const real = g.closingScanMessages!.bind(git);
    let fire: (() => void) | undefined;
    let expiries = 0;
    const { logger, lines: logged } = recordingLogger();
    try {
      await scenario({
        claim: githubRepo(), github: true, safety: codexSafety(permit), tickRig: true, logger,
        hooks: {
          armSoftDeadline: (f: () => void) => { fire = f; return { deadlineAt: Date.now() + 600_000, cancel: () => undefined }; },
        },
      }, async (s) => {
        const sha = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
        advanceWorkflow("advanced");
        // The soft budget runs out while the closing scan of the milestone candidate is reading.
        g.closingScanMessages = async (...a) => { expiries++; fire!(); return real(...a); };
        await s.ctx.checkpoint!({ reap: true, progress });
        g.closingScanMessages = real;
        assert.equal(expiries, 1, "the closing detection ran inside the permit and the soft deadline fired during it");
        const warned = logged.filter((l) => /closing-directive check failed/.test(String((l as { msg?: string }).msg)));
        assert.deepEqual(warned, [], "the soft deadline is rethrown, never swallowed as a failed closing check");
        assert.deepEqual(s.uploads, [], "nothing was uploaded");
        const feed = await s.feed();
        assert.equal(lines(feed, /checkpoint publish skipped: soft deadline/).length, 1, JSON.stringify(feed));
        assert.deepEqual(lines(feed, /closing|withheld|lifted|reword/), [], "no closing line: the soft deadline is not a closing outcome");
        assert.equal(s.f.closingDirective.trigger, undefined);
        assert.equal(s.f.closingDirective.attempts, 0);
        assert.ok(!s.f.closingDirective.released.has(sha), "nothing was released");
        // The run goes on: the out-of-permit tick still finds and holds the commit.
        s.elapse();
        assert.equal(await s.tick(), "closing_directive_pending");
      });
    } finally {
      g.closingScanMessages = real;
    }
  });

  it("a GitHub overlay milestone with a closing commit stays held when the secret scan is untrusted, and adds no second scan", async () => {
    advanceWorkflow("base");
    const g = git as unknown as Record<string, (...a: unknown[]) => Promise<unknown>>;
    const real = g.secretScanCheckpointRange!.bind(git);
    let scans = 0;
    g.secretScanCheckpointRange = async () => { scans++; return { findings: [], trusted: false }; };
    try {
      await scenario({ claim: githubRepo(), github: true, tickRig: true }, async (s) => {
        const sha = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
        advanceWorkflow("advanced");
        await s.ctx.checkpoint!({ reap: true, progress });
        assert.deepEqual(s.uploads, [], "the closing commit is held, never uploaded under an overlay");
        assert.ok(!s.f.closingDirective.uploadedTips.includes(sha));
        // The one scan is the checkpoint's own remediation-hold judgement, as before #5042; the closing check adds none.
        assert.equal(scans, 1, "the overlay publish runs no secret scan, so the closing check adds none");
        assert.equal(lines(await s.feed(), /checkpoint publish withheld: closing_directive/).length, 1);
      });
    } finally {
      g.secretScanCheckpointRange = real;
    }
  });

  it("a flagged milestone is deferred out of the permit with no proof work in it, and the next tick holds it", async () => {
    advanceWorkflow("base");
    const permit = { now: false };
    const proofs = proofCalls(permit);
    try {
      await scenario({ claim: githubRepo(), github: true, safety: codexSafety(permit), tickRig: true }, async (s) => {
        const sha = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
        advanceWorkflow("advanced");
        await s.ctx.checkpoint!({ reap: true, progress });
        assert.deepEqual(s.uploads, [], "nothing was published inside the permit");
        assert.equal(s.f.pendingPublish, true, "the publish is owed to a tick outside the permit");
        assert.equal(proofs.total(), 0, "no proof work ran in the permit");
        assert.equal(await s.tick(), "closing_directive_pending", "the out-of-permit tick holds it");
        assert.equal(proofs.inPermit(), 0);
        assert.ok(proofs.total() > 0, "the full check ran on the tick");
        assert.ok((await s.feed()).join("\n").includes(sha.slice(0, 12)));
        const turn = await s.midRun();
        assert.equal(turn.action, "remediate");
      });
    } finally {
      proofs.restore();
    }
  });
});
