// issue #5042 — a closing keyword in a new commit message of a checkpoint candidate is reported to the owner
// once, and changes nothing else: the same checkpoint still publishes exactly as it would without the keyword.
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import type { BoundaryPermit, CodexExecutionSafety } from "../src/harness.js";
import { fx, git, installHarness } from "./runner-harness.js";
import { recordingLogger } from "./helpers.js";
import {
  CLOSING, CONFIRMED, IDENT, REFS, commitMsg, gitIn, lines, scenario,
} from "./runner-closing-directive-fixture.js";

installHarness();

const NOTICE = /closing keyword for the source issue/;
const RECOVERED = /checkpoint publishing recovered/;
const progress = { completed: ["m1"], in_progress: [] };

/** Replace `git.closingScanMessages` for one scenario; returns the call counter and the restore. */
function stubScan(impl: (...a: unknown[]) => Promise<unknown>): { calls: () => number; restore: () => void } {
  const g = git as unknown as Record<string, (...a: unknown[]) => Promise<unknown>>;
  const real = g.closingScanMessages!;
  let n = 0;
  g.closingScanMessages = (...a) => { n++; return impl(...a); };
  return { calls: () => n, restore: () => { g.closingScanMessages = real; } };
}

function countScan(): { calls: () => number; restore: () => void } {
  const g = git as unknown as Record<string, (...a: unknown[]) => Promise<unknown>>;
  const real = g.closingScanMessages!.bind(git);
  return stubScan((...a) => real(...a));
}

describe("closing keyword notice on a checkpoint candidate (#5042)", () => {
  it("a routine tick posts exactly one notice with the full SHA, still publishes the candidate, and never reports a recovery", async () => {
    const res = await scenario({ tickRig: true }, async (s) => {
      const sha = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      s.elapse();
      assert.equal(await s.tick(), "published");
      assert.deepEqual(s.uploads, [sha]);
      const feed = await s.feed();
      const notices = lines(feed, NOTICE);
      assert.equal(notices.length, 1, JSON.stringify(feed));
      assert.ok(notices[0]!.includes(sha), "the notice names the full SHA");
      assert.ok(!feed.some((t) => /Closes|Fix the thing/.test(t)), "no commit text on the feed");
      assert.deepEqual(lines(feed, RECOVERED), []);
      assert.ok(!feed.some((t) => /upload|reword/i.test(t) && NOTICE.test(t)), "the notice claims no upload");
    });
    assert.equal(res.status, "completed");
  });

  it("a milestone checkpoint posts one notice and still publishes", async () => {
    await scenario({ tickRig: true }, async (s) => {
      const sha = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      await s.ctx.checkpoint!({ reap: true, progress });
      assert.deepEqual(s.uploads, [sha]);
      const feed = await s.feed();
      assert.equal(lines(feed, NOTICE).length, 1, JSON.stringify(feed));
      assert.deepEqual(lines(feed, RECOVERED), []);
    });
  });

  it("the body outcome and the publish call are the same with and without a closing keyword", async () => {
    const observed: Array<{ outcome: string; uploads: number }> = [];
    for (const message of [CLOSING, REFS]) {
      await scenario({ tickRig: true }, async (s) => {
        commitMsg(s.ctx.worktreePath, "a.txt", message(s.iid));
        s.elapse();
        const outcome = await s.tick();
        observed.push({ outcome, uploads: s.uploads.length });
      });
    }
    assert.deepEqual(observed[0], observed[1]);
    assert.deepEqual(observed[0], { outcome: "published", uploads: 1 });
  });

  it("a failed publish (5xx) after a hit leaves one notice and no line that claims an upload", async () => {
    await scenario({ tickRig: true, publish: () => ({ ok: false, httpStatus: 503 }) }, async (s) => {
      const sha = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      s.elapse();
      assert.notEqual(await s.tick(), "published");
      assert.equal(s.uploads[0], sha, "the candidate was offered for upload");
      const feed = await s.feed();
      assert.equal(lines(feed, NOTICE).length, 1, JSON.stringify(feed));
      assert.ok(!feed.some((t) => /published/.test(t)), JSON.stringify(feed));
    });
  });

  it("a secret-blocked publish after a hit leaves one notice and uploads nothing", async () => {
    await scenario({ tickRig: true }, async (s) => {
      const tree = s.ctx.worktreePath;
      commitMsg(tree, "a.txt", CLOSING(s.iid));
      // A GitHub-PAT-shaped value the test scanner flags, assembled at runtime (never a literal token).
      fs.writeFileSync(path.join(tree, "env.txt"), `TOKEN=${"gh" + "p_" + "aB3dE7fG9hJ2kL5mN8pQ1rS4tU6vW0xY2zA7"}\n`);
      gitIn(tree, ["add", "env.txt"]);
      gitIn(tree, [...IDENT, "commit", "-q", "-m", "add env"]);
      s.elapse();
      assert.equal(await s.tick(), "secret_found");
      assert.deepEqual(s.uploads, []);
      const feed = await s.feed();
      assert.equal(lines(feed, NOTICE).length, 1, JSON.stringify(feed));
      assert.ok(!feed.some((t) => NOTICE.test(t) && /upload|published/.test(t)));
    });
  });

  it("two ticks whose publish is skipped (no attempted tip) re-detect the same hit set and post exactly one notice", async () => {
    await scenario({ tickRig: true, publish: () => ({ ok: true, body: { published: false, skipped: "fixture" } }) }, async (s) => {
      const tree = s.ctx.worktreePath;
      const sha = commitMsg(tree, "a.txt", CLOSING(s.iid));
      const counter = countScan();
      try {
        s.elapse();
        await s.tick();
        s.elapse();
        await s.tick();
        assert.equal(s.uploads.length, 2, "both ticks offered the same candidate");
        assert.ok(counter.calls() >= 2, "the second tick scanned the same hit set again");
      } finally {
        counter.restore();
      }
      const notices = lines(await s.feed(), NOTICE);
      assert.equal(notices.length, 1, JSON.stringify(notices));
      assert.ok(notices[0]!.includes(sha));
    });
  });

  it("after a confirmed publish of closing commit A, a later hit C is reported without A", async () => {
    await scenario({ tickRig: true }, async (s) => {
      const a = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      s.elapse();
      assert.equal(await s.tick(), "published");
      const c = commitMsg(s.ctx.worktreePath, "c.txt", CLOSING(s.iid));
      s.elapse();
      assert.equal(await s.tick(), "published");
      const notices = lines(await s.feed(), NOTICE);
      assert.equal(notices.length, 2, JSON.stringify(notices));
      assert.ok(notices[0]!.includes(a));
      assert.ok(notices[1]!.includes(c), "the later notice names C");
      assert.ok(!notices[1]!.includes(a), "the later notice does not name the published A");
    });
  });

  it("a repeat tick on the same unpublished hit set posts no second notice; a new hit posts another", async () => {
    let confirm = false;
    await scenario({ tickRig: true, publish: () => (confirm ? CONFIRMED : { ok: false, httpStatus: 503 }) }, async (s) => {
      commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      s.elapse();
      await s.tick();
      s.elapse();
      await s.tick();
      assert.equal(lines(await s.feed(), NOTICE).length, 1);
      const second = commitMsg(s.ctx.worktreePath, "b.txt", CLOSING(s.iid));
      s.elapse();
      await s.tick();
      const notices = lines(await s.feed(), NOTICE);
      assert.equal(notices.length, 2, JSON.stringify(notices));
      assert.ok(notices[1]!.includes(second), "the new hit set names the new commit");
      confirm = true;
    });
  });
});

describe("no notice (#5042)", () => {
  it("a candidate without a closing keyword posts none", async () => {
    await scenario({ tickRig: true }, async (s) => {
      commitMsg(s.ctx.worktreePath, "a.txt", REFS(s.iid));
      s.elapse();
      assert.equal(await s.tick(), "published");
      assert.deepEqual(lines(await s.feed(), NOTICE), []);
    });
  });

  it("an unreadable scan posts none and the checkpoint still publishes", async () => {
    const stub = stubScan(async () => null);
    try {
      await scenario({ tickRig: true }, async (s) => {
        const sha = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
        s.elapse();
        assert.equal(await s.tick(), "published");
        assert.deepEqual(s.uploads, [sha]);
        assert.deepEqual(lines(await s.feed(), NOTICE), []);
      });
      assert.ok(stub.calls() > 0, "the scan was attempted");
    } finally {
      stub.restore();
    }
  });

  it("an explicit done sink checkpoint never reads for a notice", async () => {
    const counter = countScan();
    try {
      await scenario({}, async (s) => {
        const sha = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
        s.elapse();
        await s.ctx.checkpoint!({ reap: true, sink: "done_checkpoint" });
        assert.deepEqual(s.uploads, [sha]);
        assert.deepEqual(lines(await s.feed(), NOTICE), []);
      });
      assert.equal(counter.calls(), 0);
    } finally {
      counter.restore();
    }
  });

  describe("inside a Codex permit", () => {
    const WORKFLOW = ".github/workflows/ci.yml";
    const githubRepo = () => ({ repo: { id: "r1", url: "https://github.com/org/repo", clone_url: fx.originPath, forge_type: "github" } });
    const advanceWorkflow = (note: string): void => {
      fs.mkdirSync(path.join(fx.originPath, ".github/workflows"), { recursive: true });
      fs.writeFileSync(path.join(fx.originPath, WORKFLOW), `name: ci\non: push\njobs: {}\n# ${note}\n`);
      gitIn(fx.originPath, ["add", "-A"]);
      gitIn(fx.originPath, [...IDENT, "commit", "-q", "-m", `workflow ${note}`]);
    };

    /** A Codex-style execution safety: `withBoundary` runs the checkpoint inside a permit, children spawn for real. */
    function codexSafety(inPermit: { now: boolean }): CodexExecutionSafety {
      return {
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
    }

    it("a milestone in the permit never reads commit messages and posts no notice", async () => {
      advanceWorkflow("base");
      const permit = { now: false };
      const counter = countScan();
      try {
        await scenario({ claim: githubRepo(), github: true, safety: codexSafety(permit), tickRig: true }, async (s) => {
          const real = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
          advanceWorkflow("advanced");
          await s.ctx.checkpoint!({ reap: true, progress });
          assert.equal(s.uploads.length, 1, "the milestone published inside the permit");
          assert.notEqual(s.uploads[0], real, "the upload is the overlay commit");
          assert.deepEqual(lines(await s.feed(), NOTICE), []);
        });
        assert.equal(counter.calls(), 0, "no closing read ran in the permit");
      } finally {
        counter.restore();
      }
    });
  });

  it("the executor's done gate and mid-run seam return proceed: no closing remediate turn exists", async () => {
    await scenario({ tickRig: true }, async (s) => {
      commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      assert.equal((await s.midRun()).action, "proceed");
      assert.equal((await s.done()).action, "proceed");
      s.elapse();
      assert.equal(await s.tick(), "published");
      assert.equal((await s.midRun()).action, "proceed");
      assert.equal((await s.done()).action, "proceed");
    });
  });
});

describe("an aborted quiet tick (#5042)", () => {
  it("ends aborted and logs no closing-directive warning", async () => {
    const { logger, lines: logged } = recordingLogger();
    const stub = stubScan(async () => { throw new Error("stopped"); });
    try {
      await scenario({ tickRig: true, logger }, async (s) => {
        commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
        s.elapse();
        const g = git as unknown as Record<string, (...a: unknown[]) => Promise<unknown>>;
        g.closingScanMessages = async () => { s.f.steering.markCancelled(); throw new Error("stopped"); };
        assert.equal(await s.tick(), "aborted");
        assert.deepEqual(s.uploads, []);
        assert.deepEqual(lines(await s.feed(), NOTICE), []);
      });
    } finally {
      stub.restore();
    }
    assert.deepEqual(
      (logged as Array<{ level: string; msg: string }>).filter((l) => l.level === "warn" && /closing/.test(l.msg)),
      [],
    );
  });
});
