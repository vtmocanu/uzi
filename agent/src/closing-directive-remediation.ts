// issue #5042 — text and budget helpers for the closing-directive checkpoint hold. Pure: no git,
// no I/O. The runner decides WHEN to hold and WHAT to send; this module only renders it.
//
// Rules every builder here keeps:
//  - commit SHAs are validated as 40-hex before they reach any text, and only hex is ever rendered
//    (never commit message text, which is attacker-shaped);
//  - no text claims that anything was "published"; whether a checkpoint lands is reported only by
//    the existing publish-outcome lines.

export const CLOSING_MAX_ATTEMPTS = 2;
/** Held routine publishes after which the hold is lifted. */
export const CLOSING_HOLD_MAX_PUBLISHES = 6;
/** Wall-clock budget since the first hold after the last confirmed routine publish. */
export const CLOSING_HOLD_MAX_MS = 30 * 60_000;
/** The follow-up lists at most this many SHAs (oldest first), then "and N more". */
export const CLOSING_FOLLOW_UP_MAX_SHAS = 200;
/** Feed lines list at most this many 12-hex abbreviations, then "and K more". */
const FEED_SHOWN = 5;

const SHA40 = /^[0-9a-f]{40}$/;
const ABBREV = /^[0-9a-f]{7,40}$/;
/** A branch name safe to render inside single quotes in a shell recipe. */
const BRANCH = /^[A-Za-z0-9][A-Za-z0-9._/-]*$/;

export interface ClosingHoldBudgetState {
  heldPublishes: number;
  heldSince?: number;
}

/** True once the hold has run for 6 held routine publishes or 30 minutes since `heldSince`. */
export function closingHoldBudgetSpent(state: ClosingHoldBudgetState, now: number): boolean {
  if (state.heldPublishes >= CLOSING_HOLD_MAX_PUBLISHES) return true;
  return state.heldSince !== undefined && now - state.heldSince >= CLOSING_HOLD_MAX_MS;
}

function requireShas(shas: readonly string[]): void {
  if (shas.length === 0) throw new Error("closing directive text needs at least one commit");
  for (const sha of shas) {
    if (!SHA40.test(sha)) throw new Error("closing directive text needs 40-hex commit SHAs");
  }
}

function shortList(shas: readonly string[]): string {
  const shown = shas.slice(0, FEED_SHOWN).map((s) => s.slice(0, 12)).join(", ");
  return shas.length > FEED_SHOWN ? `${shown} and ${shas.length - FEED_SHOWN} more` : shown;
}

/** Feed line when a checkpoint is withheld pending a reword. */
export function closingWithheldLine(shas: readonly string[]): string {
  requireShas(shas);
  return `checkpoint publish withheld: closing_directive (${shas.length} commit(s) carry a closing directive for the source issue: ${shortList(shas)}); the lead will be asked to reword them`;
}

/** Feed line when the withholding is lifted without a reword. */
export function closingLiftedLine(shas: readonly string[], reason: string): string {
  requireShas(shas);
  if (!/^[a-z_]+$/.test(reason)) throw new Error("closing directive lift reason must be a slug");
  return `checkpoint withholding lifted for ${shas.length} commit(s) carrying a closing directive for the source issue (${shortList(shas)}): no reword is possible (${reason}); the publication-time guard still refuses a non-closing delivery`;
}

/** Feed line when the new commit messages could not be read. */
export function closingUnreadLine(): string {
  return "closing-directive check could not read the new commit messages; checkpoint withholding not applied; the publication-time guard still applies";
}

/** Status line posted when a reword attempt is requested. */
export function closingAttemptLine(shas: readonly string[], attempt: number, maxAttempts: number): string {
  requireShas(shas);
  return `closing-directive reword requested for ${shas.length} commit(s) (${shortList(shas)}): attempt ${attempt} of ${maxAttempts}`;
}

/** Status line posted when the attempts are used up and the withholding is lifted. */
export function closingExhaustedLine(shas: readonly string[], maxAttempts: number): string {
  requireShas(shas);
  return `closing-directive reword attempts exhausted (${maxAttempts} of ${maxAttempts}) for ${shas.length} commit(s) (${shortList(shas)}); checkpoint withholding lifted; the publication-time guard still refuses a non-closing delivery`;
}

export interface ClosingFollowUpInput {
  shas: readonly string[];
  issueIid: number;
  shape: "tip" | "linear";
  /** Linear shape: the 40-hex commit the rebase starts from. */
  base?: string;
  /** Linear shape: one abbreviation per entry of `shas`, as `git rev-parse --short` prints it. */
  abbrevs?: readonly string[];
  attempt: number;
  maxAttempts: number;
  phase: "mid-run" | "done";
  /** The run branch the recipe must be applied on. */
  branch: string;
  /** The 40-hex tip the worker proved the rewrite range against; the recipe refuses any other HEAD. */
  tip: string;
}

/** Precondition shared by both recipes: act only on the run branch at the proven tip, else do nothing. */
function preconditionLines(branch: string, tip: string): string[] {
  return [
    "First check that the run branch is checked out at the tip the worker examined. Each command must succeed; if either fails, stop and change nothing (the worker re-checks at the next boundary):",
    `  test "$(git symbolic-ref --quiet --short HEAD)" = '${branch}'`,
    `  test "$(git rev-parse HEAD)" = "${tip}"`,
  ];
}

function tipRecipe(): string[] {
  return [
    "The commit to reword is your current HEAD. Run:",
    "  old=$(git rev-parse HEAD)",
    '  git commit --amend --only -m "<new message>"',
    "`--only` keeps any staged change staged and out of the amended commit. Then verify that only the message changed:",
    '  test "$(git rev-parse HEAD^{tree} HEAD^)" = "$(git rev-parse $old^{tree} $old^)"',
    '  (if it fails: git reset --keep "$old")',
  ];
}

function linearRecipe(base: string, shas: readonly string[], abbrevs: readonly string[]): string[] {
  const sed = abbrevs.map((a) => `-e '/^pick ${a} /a break'`).join(" ");
  return [
    "The commits to reword are older than HEAD, so reword them with an interactive rebase that stops after each one.",
    "The rebase needs no pending changes to tracked files (untracked files do not matter). Do not commit pending changes (that would add commits to the range being rewritten) and do not use `--autostash`. Run these in one shell session (they share $old and $n):",
    "  old=$(git rev-parse HEAD)",
    '  if test -n "$(git status --porcelain --untracked-files=no)"; then git stash push -m uzi-closing-reword; fi',
    `  n=$(git rev-list --count ${base}..$old)`,
    `  GIT_SEQUENCE_EDITOR="sed -i ${sed}" git rebase -i ${base}`,
    "At each stop run:",
    '  git commit --amend --only -m "<new message>"',
    "  git rebase --continue",
    "Change messages only: do not drop, reorder, edit or combine commits. When the rebase finishes, verify all four checks:",
    `  test -z "$(git rev-list --merges ${base}..HEAD)"`,
    `  test "$(git rev-list --count ${base}..HEAD)" = "$n"`,
    `  test "$(git rev-parse HEAD~$n)" = "${base}"`,
    `  test "$(git log --reverse --format=%T ${base}..$old)" = "$(git log --reverse --format=%T ${base}..HEAD)"`,
    'If a check fails, restore your work with: git reset --keep "$old"',
    "If the rebase reports a conflict, run: git rebase --abort",
    'In every case (the checks passed, after `git reset --keep "$old"`, or after `git rebase --abort`), finish by restoring any stash you pushed (safe to run whether or not a stash was made; it needs no shell variable):',
    "  ref=$(git stash list --format='%gd %s' | awk '/uzi-closing-reword$/{print $1; exit}'); test -z \"$ref\" || git stash pop \"$ref\"",
    `(Commits to reword: ${shas.length}.)`,
  ];
}

/** The reword instruction sent to the lead. Never contains commit message text. */
export function buildClosingDirectiveFollowUp(input: ClosingFollowUpInput): string {
  requireShas(input.shas);
  if (!Number.isSafeInteger(input.issueIid) || input.issueIid <= 0) throw new Error("invalid issue number");
  if (!Number.isSafeInteger(input.attempt) || input.attempt < 1 ||
      !Number.isSafeInteger(input.maxAttempts) || input.attempt > input.maxAttempts) {
    throw new Error("invalid attempt counters");
  }
  if (!BRANCH.test(input.branch) || input.branch.includes("..") || input.branch.endsWith("/") || input.branch.endsWith(".lock")) {
    throw new Error("invalid run branch");
  }
  if (!SHA40.test(input.tip)) throw new Error("closing directive text needs a 40-hex tip");
  const n = input.issueIid;
  const listed = input.shas.slice(0, CLOSING_FOLLOW_UP_MAX_SHAS);
  const more = input.shas.length - listed.length;
  const lines: string[] = [];
  lines.push(`Commit messages on this branch carry a closing keyword for issue #${n}. A closing keyword closes the issue when the change merges, which this delivery must not do on its own.`);
  lines.push(`Reword the commit message(s) below so that no closing keyword for #${n} remains (\`Refs #${n}\` is fine). Change messages only, never file contents. Do not push.`);
  lines.push("Commits (oldest first):");
  for (const sha of listed) lines.push(`  ${sha}`);
  if (more > 0) lines.push(`  and ${more} more`);
  lines.push("");
  lines.push(...preconditionLines(input.branch, input.tip));
  lines.push("");
  if (input.shape === "tip") {
    lines.push(...tipRecipe());
  } else {
    const base = input.base;
    const abbrevs = input.abbrevs;
    if (base === undefined || !SHA40.test(base)) throw new Error("linear recipe needs a 40-hex base");
    if (abbrevs === undefined || abbrevs.length !== input.shas.length || !abbrevs.every((a) => ABBREV.test(a))) {
      throw new Error("linear recipe needs one hex abbreviation per commit");
    }
    lines.push(...linearRecipe(base, input.shas, abbrevs));
  }
  lines.push("");
  const ending = input.phase === "done"
    ? "This is the last chance to reword before the final checkpoint."
    : "Reword now and then carry on with your work.";
  lines.push(`${ending} This is attempt ${input.attempt} of ${input.maxAttempts}. If the commits are not reworded, the checkpoint withholding is lifted and a non-closing delivery is refused at publication.`);
  return lines.join("\n");
}
