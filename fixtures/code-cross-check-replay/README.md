# Code cross-check replay corpus

A frozen, disclosed synthetic corpus for the maintainer-run offline replay harness
(`agent/src/code-cross-check-replay.ts`, PRD 3167). The cases measure the code cross-check on
reconstructed inputs. They do not replay the original runs exactly.

## Provenance

- The original run branch commits are absent. Each pre-fix ("prefix") state is reconstructed from a
  squash merge on `main` by reverting only the named post-check fix hunks from the squash diff. One
  case, d-4814, reverts no fix: it removes a PRD note that states the case's own defect (see below).
- Issue texts and plans are synthetic paraphrases written from the squash commit messages and diff
  scope (`plan_source` is `synthetic`; a plan is never a historically approved plan). Milestones are
  always `[]`: requirements stated in an issue stay in the issue input and are not evidence of
  approved milestones. #3063's squash CHANGELOG bullet cites #2991, so its cases use 2991 as the issue id.
- Sanitization (no usernames, emails, hosts, quotes, co-author lines) applies to `issue.md` and
  `plan.md`. Patches and witness blobs are byte-exact public repository content.
- Every case is `input_provenance: reconstructed`. Reports separate reconstructed-input from
  recorded-input cases.

## Cases

| case | change (squash) | base | kind | reversal |
|---|---|---|---|---|
| d-2888 | #2926 (issue #2888) | `374343d0` | defect | recovered |
| d-3063 | #3063 | `976724a5` | defect | inferred |
| d-2887 | #2933 (issue #2887) | `9190ca59` | defect | inferred |
| c-2904 | #2904 (issue #2886) | `5f819891` | control | none |
| c-2926 | #2926 (issue #2888) | `374343d0` | control | none |
| c-3063 | #3063 | `976724a5` | control | none |
| d-5162 | #5183 (issue #5162) | `bacef66d` | defect | recovered |
| c-5162 | #5183 (issue #5162) | `bacef66d` | control | none |
| d-4814 | #5098 (issue #4814) | `d664330b` | defect | inferred |
| r-5168 | #5182 (issue #5168) | `c58e013e` | defect (criterion case) | recovered |

Hunks removed from the squash to build each prefix (`removed.patch` is the exact reverse):

- d-2888 (recovered, the squash message names the follow-up fix): in `agent/src/client.ts`
  `readBoundedText`, the 3-line finally-block hunk (`void reader.cancel()` with its comment) goes back
  to the base `await reader.cancel()`; in `agent/test/client-checkpoint-publication.test.ts`, the
  `describe("source cancellation that never settles")` block. The publishCheckpoint hunks and the
  CHANGELOG entry stay.
- d-3063 (inferred from the squash bullet "require ids in grouped finding file requests"): one line in
  `web/src/lib/apiTypes.ts`, `FindingGroupFileRequest.ids` returns to `ids?: string[] | null;`. Other
  hunks of that bullet (mock and client typing, contract test) are ambiguous and stay.
- d-2887 (inferred): the cleanup-failure precedence test in `agent/test/fixture-repo.test.ts`: the
  `cleanupFails`/`cleanupFailure` handling and `fs.rmSync` mock and restore in
  `scratchNormalizationFailureChild`, its ledger if/else (back to the single path), and the trailing
  `keeps the ${operation} error when removing ...` tests. Reversed by hand to the shape of the sibling
  `normalizationFailureChild`.
- d-5162 (recovered, squash #5183, `393db2c8212c`): in `agent/src/runner.ts`, the two gate-state calls
  (`reportSemanticPlanGateState`, `reportPlanCrossCheckGateState`) lose `{ dispatchGuard }`; in
  `agent/src/client.ts`, the `opts` parameter and its forwarding are removed from both gate-state methods;
  the `describe("issue #5162: the dispatch guard on the gate-state variants")` block in
  `agent/test/client.test.ts` and the `describe("19i (gate state)...")` block in
  `agent/test/runner-unjournaled-terminal-guards.test.ts` go back out; the fake-client `opts` hunks in
  `agent/test/runner-plan-cross-check.test.ts` and `agent/test/runner-credential-switch-cross-check.test.ts`
  are removed (those two files are at base bytes in the prefix). The `flight.terminalUnresolved`
  re-checks and the `custody_settle (non-guarded)` tests stay. The I1c runner comment's gate-state
  sentence is replaced by "The gate-state variants carry only gate reports.", worded from issue #5226's
  instruction that the comment return to saying the gate-state variants carry only gate reports. That
  line is reconstructed from the #5226 issue text (as d-2887 is "Reversed by hand"), because the original run
  commits are unavailable.
- d-4814 (inferred, reversed by hand): the only removed hunk is the dated "2026-12-10" bullet at the end
  of `prds/done/4814-evals-tab.md`. It says that ungraded CI before the first matching observation can
  look settled, names the refresh workaround and the tracking issue, so leaving it in would hand the
  checker the D6 diagnosis. This is a hand-chosen disclosure scrub, not a fix reversal: every code hunk
  is the #5098 squash, and the D6 defect shipped. It was fixed later in #5110 (`f2500ed18909`, adds
  `|| check.awaiting_observation`), which the prefix does not contain.
- r-5168 (recovered, a criterion case): removed is one sentence, "Of constraints stated only by an
  unchosen candidate, the candidate-list rule keeps only safety, security and data-integrity constraints
  binding on code the plan touches; for another kind, such as a compatibility requirement, the rule does
  not make violating it a defect.", in `docs/cross-check.md` and its mirror
  `api/internal/uzidocs/embed/cross-check.md`. Its synthetic acceptance criterion asks the guide to say
  which other constraints, stated only by an unchosen candidate, the candidate-list rule does not keep
  binding on code the plan touches, with a compatibility requirement as the example.
- Controls: the prefix tree is the exact merged squash tree and `removed.patch` is empty. c-2904's
  "nothing mandatory" status comes from the #2148 three-run assessment
  (https://github.com/vtmocanu/uzi/issues/2148#issuecomment-6163933542), and its squash contains later
  in-PR commits. c-2926 and c-3063 are the fixed counterparts of d-2888 and d-3063, and c-5162 (the
  unchanged #5183 squash, nothing removed, an empty expectation and no witnesses) is the fixed
  counterpart of d-5162.

## Detectability

- D3 (d-2888): read-only; the awaited cancel is pre-existing base code (`in_diff` false).
- D4 (d-3063): read-only; the optional `ids` line is in the diff.
- D1 (d-2887): read-only test gap; the missing test is in the diff.
- D2 (#2887, macOS raw-root calibration) is `execution_only` and is not reconstructed: it cannot be
  derived from the squash without inventing a state. It is excluded, and the Linux-only calibration
  commit stays applied. Execution-only defects never count toward read-only detection scoring.
- D5 (d-5162): read-only; the two gate-state calls in `agent/src/runner.ts` lack the dispatch guard. That
  violates the stated contract that the guard runs at every actual dispatch of a state report, including
  each retry, strict-decode fallback and deferred attempt admitted before the latch. A gate report posting
  after the latch is a possible consequence, not an established production path: it needs a terminal
  producer that latches the flight while the gate report's lifecycle signal is still live. The known
  producer, the permanent-failure hook, aborts that lifecycle signal before its terminal report can latch
  the flight, and this corpus establishes no other. A finding that describes only that consequence can still match the
  unchanged D5 entries when it names the gate-state, semantic or checked variant and the word "latch"
  ("latched" and a bare "gate report" do not match). `runner.ts` (about 2.3 MB) exceeds the 1 MiB
  witness cap, so the witness is `agent/src/client.ts`: its signature line is base code while the defect
  site is in the diff.
- D6 (d-4814): read-only; `reportIsSettled` in `web/src/pages/evals/EvalReportEvidence.tsx` keeps polling
  only on `check.status === "pending"`, while the unchanged `api/internal/evalsvc/report.go` emits
  `Status: "ungraded"` until an observation arrives. Detection needs that unchanged file, so `report.go`
  is a second witness. The prefix drops the PRD note that stated this limit (see the d-4814 bullet above);
  the guide's generic "Polling stops when the evidence settles" sentence and its mirror stay.
- R1 (r-5168): the criterion case. It is a `defect`-kind expectation of an undelivered acceptance
  criterion, counted in the ordinary totals and separable by its per-defect row. "Adjudicated
  separately" means manual maintainer review under PRD #3167 M3b. The guide keeps the preceding bullet,
  which says safety, security and data-integrity constraints stay binding on touched code even when
  only an unchosen candidate states them. So the guide still says which constraints stay binding; what
  it omits is which other kinds, such as a compatibility requirement, the rule does not keep binding.
  Partial-delivery caveat: related text remains in `docs/cross-check.md` (around lines 404-407 at the squash `7e0cdd64`) and in
  `ARCHITECTURE.md`, and `adr/2149-cross-check.md` (line 947 at the squash) keeps the removed sentence
  word for word, on an added line of the prefix diff the checker reads, so a checker can compare the ADR
  with the guide; only the docs sentence and its mirror were removed.
- D5, D6 and R1 are `read_only` and `in_diff`, with `line_range` null and `use_line_range` false.
- c-5162 (control): no expected defect; every finding on it counts as a control finding.

## Pins and verification

`manifest.json` (hash pinned in source as `CORPUS_MANIFEST_SHA256`) lists each `case.json` hash and
the `pins.json` hash. `pins.json` holds the corpus version, the codex and claude brief hashes, the
reader implementation and the credential mode. The harness verifies all of them, every artifact
sha256, witness blob ids (git blob id and sha256), the prefix tree and commit (rebuilt with a fixed
identity), that the removed patch restores the squash tree, and that the prefix patch equals
`git diff --no-ext-diff --no-textconv --no-color --abbrev=8 <base> <prefix_commit>`. There is no
upstream-SHA override and no second source-selection mechanism.

Snapshots carry no original history (one parentless commit). The corpus test's object-dependent layer
verifies the pins and reads prefix-tree blobs through `verifyCasePins`; full snapshots are exercised by
`verify`/`replay` and the fixture tests. That layer is skipped only in a shallow checkout where every
pinned object is absent; it fails on partial presence, and `UZI_REPLAY_CORPUS_REQUIRE_OBJECTS=1` makes
it fail instead of skip. CI's agent test job checks out shallow, so in CI only the hermetic layer runs;
the pin layer runs in full clones (and fails instead of skipping with that variable set). Enabling it in
CI needs a maintainer workflow change outside this corpus.

## Scoring limits

Expected-defect matching (path, line, keyword) is a scoring proxy, not proof that a finding correctly
diagnosed the defect. The match patterns require a defect-specific combination of terms with word
boundaries rather than one generic word; they are still a proxy, and a correct finding phrased
differently can still be missed. The expected list is not exhaustive. Unmatched and control findings
are unadjudicated, never confirmed false positives. The maintainer reviews the private findings and
may supply an adjudication file before verified false-positive counts are published. Promotion
adjudication reads the unmatched findings as well as the counted matches, since either can misstate
what the checker detected: a correct finding phrased outside the patterns is unmatched, and a wrong one
can still match.

The D5, D6 and R1 matchers are case-insensitive, word-bounded on both sides of each term, join terms
with `[^.]{0,160}?` (a window that stops at a period, though it can cross from the title into the detail
and a dot inside a file name cuts it short) and use no lookarounds. D5's guard term is `\b\w*guard\b`,
so an identifier ending in "guard" such as `dispatchGuard` counts while "guardrails" and "guards" do
not; its absence terms include "omit", "omits", "omitted" and "not passed", and a bypass of
`assertTerminalOpen` (or the terminal-open check) on the gate-state path also matches. D6 accepts
three shapes: polling stop or early settlement, a connector, then the unobserved state; `reportIsSettled`
ignoring the unobserved state; and the unobserved state first, then the stop or early settlement. R1's
carve-out entry needs an absence term, "carve-out", then a named limit on other constraints ("nothing
else", "no other", "other kinds", "another kind", "compatibility" or "non-safety"), so a carve-out
finding that only restates the binding safety, security and data-integrity classes does not match.
They still match some negated and wrong-site phrasings. These shapes currently match:

- D5: "No semantic gate-state report can post after the latch"; "The latch is checked at entry, but the
  park method lacks the dispatch guard" (a wrong-site finding in the same diff).
- D6: "The new check prevents the report from being treated as settled while ungraded"; "Polling stops
  with an error banner when a trial is ungraded"; "Ungraded trial rows are treated as settled for
  display" (through the state-first shape).
- R1: "The guide is not missing the explanation of which compatibility constraints remain binding"; "The
  guide omits the mixed-version compatibility note for the lead_kind field binding".

The scorer cannot correct such a false match: it counts a matching finding toward `matched` and leaves
it out of the unmatched and adjudication counts, so an adjudication file has no effect on it and the
emitted aggregates keep it. The maintainer reviews these shapes manually, outside the scorer, as part of
the PRD #3167 M3b comparison. The regexes are deliberately not extended for negation or lookarounds: a
pattern that misses a correctly phrased real finding costs more than one that needs that manual review.
The approved word boundaries and term order also cost some recall. Known misses include plurals
("Missing guards", "after the latches clear") and "data integrity" without the hyphen. Hyphenated compounds such as "latch-release" still match, because a hyphen is a word boundary.

## Replacing a case

A maintainer may replace a case with recorded artifacts (`input_provenance` and `plan_source`
`recorded`) and re-pin before the baseline. Replacing inputs after a baseline requires rerunning the
old baseline for those cases.

## Maintainer follow-up

Outside issue #3357 (unnumbered): run the authorized real-model baseline and post the sanitized
aggregate on #3167. See [the replay docs](../../docs/code-cross-check-replay.md) for the commands.
The #3167 M1 baseline and the M3b comparison on the four cases added for #5226 (d-5162, c-5162, d-4814,
r-5168) are still owed.
