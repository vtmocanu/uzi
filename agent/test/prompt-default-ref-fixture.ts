import { execFileSync } from "node:child_process";
import assert from "node:assert/strict";
import type { Executor } from "../src/executor.js";
import type { ClaimResponse } from "../src/protocol.js";
import { client, fakeGitlab, fx, git, runner, type FakeForge } from "./runner-harness.js";
import {
  PROPOSAL,
  SUMMARY,
  assertNothingPublished,
  countPushes,
  issuesClaim,
  promptClaim,
  summaryExecutor,
} from "./prompt-diff-unknown-fixture.js";

// #5338: fixtures for "a fallback ref cannot prove an empty diff". The run's claim names a configured
// default branch whose tracking ref disappears after fetch-back, while a fallback that
// defaultBranchRef would take points at the run's own commit (so a diff against it is empty). The
// executor and claim are parameters so a proceeded run can reuse the same cases.

/** The configured default branch of these cases: none of the fallback names. */
export const CONFIGURED_BRANCH = "trunk";
const CONFIGURED_REF = `refs/remotes/origin/${CONFIGURED_BRANCH}`;

/** Run git in `dir` with no user or system config; returns trimmed stdout. */
export function hermeticGit(dir: string, args: string[]): string {
  return execFileSync("git", ["-C", dir, ...args], {
    encoding: "utf8",
    stdio: "pipe",
    env: { ...process.env, GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_SYSTEM: "/dev/null" },
  }).trim();
}

export interface FetchedBack {
  /** The worker's bare repository. */
  bare: string;
  /** The ref fetch-back wrote. */
  trackingRef: string;
  /** The run's own final commit. */
  tip: string;
}

/**
 * Run `mutate` once, on the first runner-clone head read after a fetch-back: the read that computes
 * the run's final commit (publicationOriginalHead in runner.ts). Fetch-back itself needs the
 * configured ref, so refs can only change from here on. `head` replaces what that read returns.
 */
export function afterFetchBack(
  mutate: (f: FetchedBack) => void | Promise<void>,
  head: (tip: string | null) => string | null = (tip) => tip,
): { fired: () => number } {
  let fired = 0;
  let pending: { bare: string; trackingRef: string } | undefined;
  const fetch = git.fetchAgentBranch.bind(git);
  git.fetchAgentBranch = (async (...a: Parameters<typeof git.fetchAgentBranch>) => {
    const result = await fetch(...a);
    if (result.kind === "updated" && fired === 0) pending = { bare: a[0], trackingRef: result.trackingRef };
    return result;
  }) as typeof git.fetchAgentBranch;
  const branchTip = git.branchTip.bind(git);
  git.branchTip = (async (...a: Parameters<typeof git.branchTip>) => {
    const tip = await branchTip(...a);
    if (!pending) return tip;
    const at = pending;
    pending = undefined;
    fired++;
    assert.ok(tip, "the run's final commit is readable");
    await mutate({ ...at, tip });
    return head(tip);
  }) as typeof git.branchTip;
  return { fired: () => fired };
}

/** Delete `ref` in the bare, whether it is direct, symbolic or already absent. */
function drop(bare: string, ref: string): void {
  hermeticGit(bare, ["update-ref", "--no-deref", "-d", ref]);
}

/** defaultBranchRef's fallbacks, in the order it tries them, before the bare HEAD. */
const FALLBACK_REFS = [
  "refs/remotes/origin/HEAD",
  "refs/remotes/origin/main",
  "refs/remotes/origin/master",
  "refs/heads/main",
  "refs/heads/master",
];

/** Remove the fallbacks that come before position `n` of the fallback order. */
function dropEarlier(bare: string, n: number): void {
  for (const ref of FALLBACK_REFS.slice(0, n)) drop(bare, ref);
}

export interface FallbackCase {
  name: string;
  /** Applied after fetch-back, once the configured ref is gone. */
  arrange: (bare: string, tip: string) => void;
  /** The name under which the run's own commit now resolves, proving the trap is armed. */
  decoy: string;
  /** No candidate for defaultBranchRef survives, so held publication cannot resolve a pack floor. */
  heldRangeUnresolved?: true;
}

const direct = (position: number, ref: string): FallbackCase => ({
  name: ref,
  arrange: (bare, tip) => {
    dropEarlier(bare, position);
    hermeticGit(bare, ["update-ref", "--no-deref", ref, tip]);
  },
  decoy: ref,
});

export const FALLBACK_CASES: FallbackCase[] = [
  {
    name: "a symbolic origin/HEAD",
    arrange: (bare, tip) => {
      hermeticGit(bare, ["update-ref", "refs/remotes/origin/elsewhere", tip]);
      hermeticGit(bare, ["symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/elsewhere"]);
    },
    decoy: "refs/remotes/origin/HEAD",
  },
  direct(1, "refs/remotes/origin/main"),
  direct(2, "refs/remotes/origin/master"),
  direct(3, "refs/heads/main"),
  direct(4, "refs/heads/master"),
  {
    name: "the bare HEAD",
    arrange: (bare, tip) => {
      dropEarlier(bare, FALLBACK_REFS.length);
      hermeticGit(bare, ["update-ref", "--no-deref", "HEAD", tip]);
    },
    decoy: "HEAD",
  },
  {
    name: "a tag named like the missing configured ref",
    arrange: (bare, tip) => {
      dropEarlier(bare, FALLBACK_REFS.length);
      hermeticGit(bare, ["update-ref", `refs/tags/${CONFIGURED_REF}`, tip]);
    },
    decoy: CONFIGURED_REF,
    heldRangeUnresolved: true,
  },
  {
    name: "a child of the missing configured ref",
    arrange: (bare, tip) => {
      dropEarlier(bare, FALLBACK_REFS.length);
      hermeticGit(bare, ["update-ref", `${CONFIGURED_REF}/child`, tip]);
    },
    decoy: `${CONFIGURED_REF}/child`,
    heldRangeUnresolved: true,
  },
  {
    name: "a symbolic configured ref",
    arrange: (bare, tip) => {
      hermeticGit(bare, ["update-ref", "refs/remotes/origin/elsewhere", tip]);
      hermeticGit(bare, ["symbolic-ref", CONFIGURED_REF, "refs/remotes/origin/elsewhere"]);
    },
    decoy: CONFIGURED_REF,
  },
];

export interface FallbackRun {
  claim: ClaimResponse;
  forge: FakeForge;
  pushes: { count: () => number };
  checkpoints: () => number;
}

/** Count checkpoint publications; each is answered with a skip, so nothing reaches a forge. */
export function countCheckpointPublications(): () => number {
  let n = 0;
  client.publishCheckpoint = async (_run, _tip, pack) => {
    n++;
    for await (const chunk of pack) assert.ok(chunk.length);
    return { ok: true, body: { published: false, ref: "refs/uzi-checkpoints/test", reason: "workflow_scope" } };
  };
  return () => n;
}

/** An issues-mode claim whose configured default branch is CONFIGURED_BRANCH, present on origin. */
export function trunkClaim(overrides: Partial<ClaimResponse> = {}): ClaimResponse {
  hermeticGit(fx.originPath, ["branch", "-f", CONFIGURED_BRANCH, "main"]);
  return issuesClaim({
    repo: { ...promptClaim().repo, default_branch: CONFIGURED_BRANCH },
    ...overrides,
  });
}

/** Run one case through RunRunner.execute with real git. */
export async function runFallbackCase(
  c: FallbackCase,
  opts: { executor?: Executor; claim?: Partial<ClaimResponse>; joinToken?: string } = {},
): Promise<FallbackRun> {
  const forge = fakeGitlab();
  const pushes = countPushes();
  const checkpoints = countCheckpointPublications();
  const claim = trunkClaim(opts.claim);
  const hook = afterFetchBack(async ({ bare, tip, trackingRef }) => {
    drop(bare, CONFIGURED_REF);
    c.arrange(bare, tip);
    assert.equal(hermeticGit(bare, ["rev-parse", "--verify", `${c.decoy}^{commit}`]), tip, "the decoy names the run's commit");
    if (c.heldRangeUnresolved) {
      const branch = trackingRef.slice("refs/uzi-runner/".length);
      assert.equal(await git.resolveCheckpointRange(bare, branch, { tipSha: tip, defaultBranch: CONFIGURED_BRANCH }),
        null, "held publication has no pack floor in this fixture");
    }
  });
  await runner(opts.executor ?? summaryExecutor(true), forge.gitlab, opts.joinToken).execute(claim);
  assert.equal(hook.fired(), 1, "the refs changed after fetch-back");
  return { claim, forge, pushes, checkpoints };
}

/** No branch, checkpoint or held ref of any kind on origin, and no publication was attempted. */
export function assertNoPublication(run: FallbackRun): void {
  assertNothingPublished(run.claim.run_id, run.pushes, run.forge);
  assert.equal(run.checkpoints(), 0, "no checkpoint was published");
  assert.equal(
    hermeticGit(fx.originPath, ["for-each-ref", "--format=%(refname)", "refs/heads/uzi", "refs/uzi-checkpoints", "refs/uzi-held"]),
    "",
    "origin carries no run ref",
  );
}

/** A StubExecutor run commits one file; this one leaves the branch at its base commit and still
 *  returns the summary and the proposal. */
export const noCommitExecutor: Executor = {
  run: async (ctx) => ({ branch: ctx.branch, summary: SUMMARY, proposal: PROPOSAL }),
};
