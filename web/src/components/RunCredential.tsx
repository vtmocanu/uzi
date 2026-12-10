// RunCredential names the credential snapshot for the run's harness, with the
// server-recorded selection reason: claim-time mode and headroom for Claude runs (PRD
// #111 M1/M5), creation-time codex_select_reason for Codex runs (issue #3719).
//
// It keys off the LABEL, not the id, and that is the whole reason it is a component
// rather than three lines inline. The fields go null INDEPENDENTLY: the label is a
// snapshot taken at claim time, while the id is a live foreign key that the server
// nulls when the token is deleted. So `id === null` with a label is the normal shape
// of a historical run whose credential has since been removed, and rendering it is
// the point — the run still names the account it billed. Gating on the id would make
// exactly that case disappear.
//
// Renders nothing when there is no label: a run claimed before this landed, and a
// run not yet claimed, have nothing truthful to say and must not show a placeholder.
//
// M5 adds the MODE (D20), and the reason it is not decoration: an auto pick and a
// default fallback can name the SAME token, so the label answers "which account" and
// leaves "why that account" open — and PRD #104's compatibility path creates a row
// labelled literally `default`, so the label is not even a reliable hint. The words
// come from lib/runCredential, which renders the server's own record and derives
// nothing from the other fields.
//
// The label is USER-AUTHORED text and is rendered as plain JSX (React escapes it),
// never through <Markdown> and never interpolated into a URL.

import { Link } from "react-router-dom";

import type { Run } from "../lib/api";
import { describeCodexCredential, describeCredential } from "../lib/runCredential";
import { sanitizeLabel } from "../lib/sanitizeLabel";
import { Badge } from "./ui";

export function RunCredential({
  run,
  variant = "full",
  displayLabel,
}: {
  run: Pick<
    Run,
    | "anthropic_secret_id"
    | "anthropic_secret_label"
    | "anthropic_select_reason"
    | "anthropic_headroom_pct"
    | "harness"
    | "codex_secret_id"
    | "codex_secret_label"
    | "codex_select_reason"
    | "provider_id"
    | "provider_name"
    | "provider_choice"
  >;
  // variant "compact" (PRD #295) is the Runs-list rendering: label + a tone dot
  // (non-neutral only) + `(deleted)`, with mode/hint moved into the title so the
  // row stays scannable. "full" is the run-detail sentence chip and stays the
  // default for the run-detail page.
  variant?: "full" | "compact";
  // Personal list presentation only; the recorded snapshot remains in the tooltip.
  displayLabel?: string;
}) {
  // PRD #4320: a run bound to a custom model provider names the provider, never an
  // Anthropic token (it spent none). provider_name is user-authored text: sanitized like a
  // label and rendered as escaped JSX. A null name with an id only means the name was not
  // resolved for this response (deleted, failed lookup, or a mutation response), so it is
  // never presented as a deletion.
  if (run.provider_id || run.provider_choice === "named") {
    const name = run.provider_name ? sanitizeLabel(run.provider_name) : null;
    const unresolved = name === null;
    const named = run.provider_choice === "named";
    const description = name ? `Provider “${name}”` : "A provider";
    const source = named ? "was selected for this run" : "was used for this run";
    const title = `${description} ${source}.${unresolved ? " Its name is unavailable." : ""}`;
    return variant === "compact" ? (
      <Badge tone="info" title={title}>
        <span className="max-w-[12rem] truncate">{unresolved ? "provider" : name}</span>
        {unresolved && " (name unavailable)"}
      </Badge>
    ) : (
      <Badge tone="info" wrap title={title}>
        provider {!unresolved && <>“<span className="font-semibold">{name}</span>”</>}
        {unresolved && "(name unavailable)"}
        {named && " — selected for this run"}
      </Badge>
    );
  }
  const vendorOnly = run.provider_choice === "none"
    ? <Badge tone="info" title="Vendor credentials were selected for this run.">Vendor only</Badge>
    : null;
  const codex = run.harness === "codex";
  const label = codex ? run.codex_secret_label : run.anthropic_secret_label;
  if (!label) return vendorOnly;
  // The label is user-authored and reaches a renderer without necessarily having
  // passed the server validator — see lib/sanitizeLabel for the three routes. React
  // escaping does not touch a bidi override.
  const safe = sanitizeLabel(label);
  // web-ux F8 is `deleted`: a run whose credential was DELETED is otherwise
  // indistinguishable from one whose credential still exists. Saying so is the
  // difference between "go look at this token" and "this token is gone".
  const description = codex ? describeCodexCredential(run) : describeCredential(run);
  const { mode, hint, tone, linked, deleted } = description;
  const hintId = `run-credential-hint-${codex ? "codex" : "claude"}-${(codex ? run.codex_secret_id : run.anthropic_secret_id) ?? "gone"}`;
  const noun = codex ? "credential" : "token";
  const deletedHint = codex
    ? "The credential has since been deleted; the name is the one recorded for this run."
    : "The credential has since been deleted; the name is the one recorded when the run was claimed.";

  const chip =
    variant === "compact" ? (
      // PRD #295: the Runs-list rendering. Since issue #485 this badge is a SIBLING of the
      // row's stretched-link overlay <Link> (no longer a child of it), and it is raised
      // above that overlay (relative z-10, applied by the badge-cluster container in
      // RunsList) so its native `title` tooltip fires on hover — without the raise the
      // transparent overlay would intercept the pointer and the title, which holds the
      // whole story below, would never show. The tone dot carries the "worth a look"
      // signal the full chip carries with a link, and the label answers "which account".
      // Everything else — mode, hint, the full (untruncated) label — lives in the title,
      // NOT in a visible pill or an sr-only span: an sr-only hint would bloat the row and
      // (were this badge ever nested back under a link) fold a whole sentence into its
      // accessible name. So the compact badge is deliberately a bare Badge with no
      // aria-describedby and no inner link; the direct /settings link and the described
      // hint stay on the full run-detail chip.
      <Badge
        tone={tone === "warning" ? "warning" : tone === "info" ? "info" : "neutral"}
        // dot only where the state is non-neutral, matching the full chip's
        // "link iff non-neutral" rule: a calm auto/pinned pick stays quiet.
        dot={tone !== "neutral"}
        title={
          deleted
            ? `${noun} “${safe}”${mode ? " — " + mode : ""} — ${hint} ${deletedHint}`
            : `${noun} “${safe}”${mode ? " — " + mode : ""} — ${hint}`
        }
      >
        {/* web-ux F20 (compact): the server allows a 64-char label, and the Badge is
            whitespace-nowrap with no width cap, so a long unbroken label pushes the
            document past a 375px viewport. Clamp the LABEL child rather than adding
            `wrap` (a 64-char token has no break opportunity to wrap on); `truncate`
            keeps the full text in the DOM so screen readers still read it, and the
            title carries the full label for mouse users. */}
        <span className="max-w-[12rem] truncate">{displayLabel !== undefined ? sanitizeLabel(displayLabel) : safe}</span>
        {deleted && " (deleted)"}
      </Badge>
    ) : (
      <Badge
        tone={tone === "warning" ? "warning" : tone === "info" ? "info" : "neutral"}
        // web-ux F20: this badge carries sentence-length reasons — the pre-#754
        // `default (auto: the chosen token would not open)` measured 389px against a
        // 375px viewport and overflowed the document (#754 reworded that reason to
        // `auto (fell to another pooled token)`, but the wrap invariant is unchanged).
        // The em dash is not the cause; a pill that cannot wrap is.
        wrap
        // web-ux F21: the explanation is DESCRIBED, never the accessible NAME. An
        // aria-label here would replace the visible text, so a voice-control user saying
        // "click token default" would match nothing — WCAG 2.5.3 Label in Name. The
        // sr-only span below is the same pattern this file's sibling uses for D6_HINT.
        aria-describedby={hintId}
        title={
          deleted
            ? `${hint} ${deletedHint}`
            : hint
        }
      >
        {/* web-ux F19, second attempt, and the first one is why this is QUOTES rather
          than weight. `token default — default` is the exact input D20 named as its
          motivating case: the same word twice, first a NAME and then a MODE, with
          nothing marking which is which. Bolding the label was measured at 3x zoom and
          the one weight step (600 vs 500) at 11px in muted grey is not perceptible at
          actual size — the markup changed and the meaning did not.

          Quotes do the work at any size and any contrast, and they are unambiguous
          about WHICH token is a name. The weight stays because it costs nothing and
          helps where it is visible. */}
        {noun} “<span className="font-semibold">{safe}</span>”
        {deleted && " (deleted)"}
        {mode && ` — ${mode}`}
        <span id={hintId} className="sr-only">
          {hint}
        </span>
      </Badge>
    );

  // The COMPACT badge never links: it sits beside the Runs-list row's stretched-link
  // overlay <Link>, raised above it (relative z-10) so its `title` tooltip works while
  // the overlay handles run navigation (issue #485). Adding an inner <a> would put a
  // second link on the same card competing with the overlay, and the tone dot + title
  // already carry the "worth a look" signal. Only the FULL run-detail chip links, and
  // only where there is something to do — link iff the tone is not neutral, one rule so
  // the two cannot drift. PRD #104 M5 already ships the per-token meters and
  // eligibility chips on Settings → Anthropic tokens, so this points at them rather
  // than rebuilding a meter in the run header — but only where the user has something
  // to DO there. On an ordinary `auto` or `pinned` run nothing is wrong and a link is a
  // dead end dressed as an action; on a deleted credential there is nothing left to
  // look at.
  //
  // The USER'S OWN settings page, deliberately not /admin/rate-limits: that route is
  // admin-only and would 403 for exactly the person reading their own run.
  const credential = variant === "full" && linked ? (
    <Link to="/settings" className="no-underline">
      {chip}
    </Link>
  ) : (
    chip
  );
  return vendorOnly ? <>{credential}{vendorOnly}</> : credential;
}
