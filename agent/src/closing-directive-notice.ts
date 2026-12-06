// issue #5042 — the owner-facing diagnostic for a checkpoint candidate whose new commit messages carry a
// closing keyword for the source issue. Text only: no message text, and no claim about what was uploaded.

const SHA40 = /^[0-9a-f]{40}$/;
const SHOWN = 10;

/** One status line naming the hit commits (full SHAs, at most ten). Throws on an empty or non-40-hex input. */
export function closingNoticeLine(shas: readonly string[]): string {
  if (shas.length === 0 || !shas.every((s) => SHA40.test(s))) {
    throw new Error("closingNoticeLine: expected a non-empty list of 40-hex commit ids");
  }
  const n = shas.length;
  const more = n > SHOWN ? ` and ${n - SHOWN} more` : "";
  return `new commit messages in the checkpoint candidate carry a closing keyword for the source issue: ${n} commit(s): ${shas.slice(0, SHOWN).join(", ")}${more}; the publication-time guard refuses a non-closing delivery whose outgoing history contains a closing directive`;
}
