# PRD #4814: Evals tab

**Status**: Complete on the delivery branch (2026-12-10). M1 and M2 shipped in #5080, with follow-ups in #5086.
**Priority**: Normal  
**Umbrella**: #4808  
**Prerequisites merged**: #4809, #4810, #4811, #4812 (M1 and M2), #4813. Holdouts
stay off by default (`eval_holdouts_enabled=false`) until the live isolation check
in #4815 passes; this PRD renders that state and never enables it.

## Problem

Owners can create an eval and inspect its report through the CLI. They need one web
surface that explains what will run, shows progress after reconnect, and lets them
compare the same issue across candidate configurations.

## Outcome

1. An owner selects open issue 42 and two candidates with two trials each. The
   server creates a revisioned draft. Attaching a holdout advances the revision.
   After verification and consent to the refreshed run and publication summary,
   confirm starts exactly four trials. A stale confirmation starts none.
2. The owner reopens a finished eval. The table shows all four trials, both
   reviewer scores, one disagreement, the publication stage and its CI on live
   target check status,
   and an ungradable holdout separately from the model review.
3. The owner compares one eval with unknown cost for one candidate. The comparison
   shows intervals and “Insufficient data”, identifies the candidate with unknown
   cost, and shows the composite weights and dropped cost term without a winner.

## Out of scope

New execution, publication, holdout, grading, or statistical rules. C renders the
owner API contracts shipped by its prerequisites. Cross-owner sharing stays out.
The one API change is additive and read-only: the list item and the frozen view
gain the eval's frozen `repo_id` and `issue_iid` (neither carries them today), and
`uzi eval list` / `uzi eval get` show them too.

## Shipped owner API (refreshed 2026-12-08)

The prerequisites shipped these routes (`api/internal/handler/evals.go`,
`api/internal/handler/eval_holdout.go`, `api/internal/handler/routes_admin.go`).
The tab consumes them as they are and adds no endpoint (see Out of scope for the
two added fields).

- `GET /api/evals?cursor=` lists 50 per page (server-fixed), returning `next_cursor`
  and rows of `id`, `created_at`, `status`, `revision`, optional `failure_reason`
  (plus the two frozen fields this PRD adds). There is no updated-at or issue
  title. `GET /api/evals/{id}` is the frozen view; `GET /api/evals/{id}/report` is the result report.
- `POST /api/evals` creates the draft (`repo_id`, `issue_iid`, optional `base_sha`,
  `idempotency_key`, `publish`, `spend_threshold_usd`, `candidates`,
  `lead_reviewer` (required on new drafts), `cross_reviewer` (the opposite
  harness)). There is no draft edit route. While the form is open, each distinct
  request body gets its own idempotency key and retries reuse that body's key.
  `POST /api/evals/{id}/confirm` takes the
  revision and the grading consents (`confirm_grading`, `confirm_cross_grading`,
  `confirm_pairwise_grading`); a changed publication admission answers 409 with
  the refreshed draft view in the body, and stale revisions, policy revisions and admission changes answer 409 with a
  reason (`eval_admission_changed` among them).
- `POST /api/evals/{id}/cancel`; `DELETE /api/evals/{id}` for a draft or a terminal
  eval, which can answer 409 `holdout cleanup is pending`.
- `GET|PUT /api/evals/{id}/holdout` (the bundle is the raw request body, capped by
  `evalholdout.MaxBundleBytes`) and `POST /api/evals/{id}/holdout/verify`.
  Verify returns an `attempt_id`; follow it with `GET …/holdout?attempt=<id>`.
  Refetch the draft after a replacement. While `eval_holdouts_enabled` is false,
  attach and verify can refuse with `holdouts_disabled`, verify can answer
  `holdout_verifier_unavailable` when hosting is off, and the metadata GET can
  still return existing evidence. A draft with an attached holdout stays blocked
  while holdouts are disabled; an unattached draft confirms normally.
- `GET|PUT /api/evals/publication/{repo}` (PUT needs `revision` and
  `draft_pr_enabled`; `expected_checks` holds up to 16 `{app_id,name}` entries,
  omitted keeps them and `[]` clears them; admission shows `expected_check_pairs`) and `POST /api/evals/publication/verify-cleanup/{publication-id}`.
- `GET /api/evals/compare?ids=a,b,…` (at most 50) or `?fingerprint=<sha256>`; the
  list carries no fingerprint, so start from explicit selection and reuse the
  fingerprint compare returns. `PUT /api/evals/weights` (`quality`, `cost`,
  `active_time`) answers 204 with no GET; refetch compare to show saved and
  effective weights. Unknown estimates and intervals can be null and the pass-rate
  difference can be `not_assessed`.
- The report carries `candidate_counts`, `all_trials_passed`, `timing_notice`,
  `limit_wait_count`, publication stage and reason, `rename_cleanup` and
  `ci_on_live_target`. It carries no draft PR URL (#4903 removed it).
- `GET /api/evals/{id}/trials/{trial}/patch` serves a trial's patch on demand only.
- Admin: `GET /api/admin/holdout-images`, `PUT|DELETE /api/admin/holdout-images/{digest}`.

Candidates and reviewers may name an organization-funded provider (`provider_id`
on a candidate, `provider` on a reviewer; `docs/evals.md`, "Use an
organization-funded provider"). Which harnesses accept one is the server's answer:
render its 404, 422 `no_credential_for_harness` and 409 `eval_admission_changed`
refusals, never a client-side harness rule.

## Modules and seams

- Add protected `/evals` and `/evals/:id` routes through the same route table as Runs
  (the route table in `web/src/App.tsx`) and add Evals in Work (`web/src/components/navItems.tsx`).
  The list and details use the existing owner-scoped endpoints, never a second state machine. Map the CLI's draft and confirmation flow to a review
  screen that uses the server's canonical admission summary.
- Use the session and CSRF client (`web/src/lib/api.ts`); its shared request
  helper takes no abort signal today, so extend it minimally for polling. The API remains the
  authority for ownership, open issue eligibility, exact base, capability, candidate
  limits, and provider and credential ownership. Show owner-visible IDs and labels
  only. Keep raw credentials out of form payloads and browser persistence.
- Reuse the owner-scoped repo, issue, harness, and model/provider options used by the
  existing product where applicable. Require only candidate fields accepted by A.
  Use B's resolved reviewer options and consent language. Show frozen configuration
  on the detail page (in-run cross-check is always off for trials, per A).
- Snapshot-progress polling can use the existing API client with one in-flight
  request per visible view and a default five-second interval. Poll the light
  `GET /api/evals/{id}` view while the eval runs; once it is terminal, switch to
  `GET /api/evals/{id}/report`, which alone says whether publication, CI or
  holdout evidence is still pending. Abort on route change. Stop when the report
  shows no pending evidence, or only a disposition that waits on the owner (for
  example `draft_route_renamed`, with its cleanup steps shown); a retained
  manual-custody state never keeps polling alive, refetch on return to visibility, and back off
  on transient failures. Preserve the last successful snapshot while retrying.
- Use server pagination for the list, with a page size of at most 50. Cap the detail
  at the six trial rows specified by A. Fetch summary fields only. Render issue
  text, model labels and reviewer evidence as escaped text, with long fields behind
  details. Omit patch bytes and any large nested response from the default view.
- Use the run cost formatter (`web/src/lib/costStatus.ts`) through an explicit
  mapping: a missing eval amount or a provider-backed value is never fed in as zero. Preserve recorded,
  API-equivalent, and unavailable values. Separate implementation from grading cost
  and active, elapsed, and queue durations. Show the limit-wait count and mark
  active time as including limit waits when the report says so. Label endpoint timing as
  dependent on the endpoint hardware where applicable. Link to the owned run when
  there is a valid run ID and the target route supports it.
- Use the server's pass counts, denominators and exclusions (B's mapping, E's
  joined rule, A's infrastructure failures outside the denominator), never a
  client recount. Per-arm counts show passed, failed, ungraded and excluded trials. Show
  whether all trials passed only once each has a grade. Display pairwise preference
  separately, including ties, order disagreement and unavailable evidence. Use E's
  final pass classification when a holdout was attached.
- Show D's per-repo opt-out, expected checks, and the per-eval publication
  override. Show the resolved mode, local fallback reason when applicable, target
  repo, maximum draft count, and CI and installed-app activity before confirmation. On a result, show the
  publication stage and reason, `rename_cleanup` when present, and, only when
  `ci_on_live_target` is present, labelled "CI on live target", the check source, the published head and the target base observed at publication and at evidence collection as details. Render
  pending and ungraded check evidence without changing the pass classification.
- Provide E's bundle attach/verify controls on the unstarted draft. Clear upload
  inputs after the request and keep only returned metadata and reason codes. A bundle
  update replaces the revision and voids consent until the latest summary is shown.
  Never persist bundle bytes in browser storage, send them to analytics, or include
  them in a read request. Finished results show separate holdout outcome and reason.
- Add the admin holdout image allowlist page (admin-only) over E's admin API, next
  to the existing admin worker settings.
- Render F's owner-scoped compare query over up to 50 eligible evals. Use its returned
  intervals, sample sizes, exclusions, trade-off set, composite weights and dropped
  terms. Use F's response for insufficient data and unknown cost; avoid client-side
  score recomputation. Offer an accessible table alongside any plot.

### Layout reference

```text
Work / Evals                              Create eval
Repo · Issue #                  Status   Revision  Created

Evals / Repo · Issue #                    Cancel eval
Issue digest · Base commit · Status
Candidate A [harness / model]             Candidate B [harness / model]
Pass count, unknown count                Pass count, unknown count

Trial  Status       Active  Elapsed  Cost      Lead   Cross
A1     Complete     04:32   05:01    Estimated Pass   Pass
B1     Ungraded     04:50   06:10    Unknown   N/A    N/A
Pairwise preference                       Reviewer disagreement
```

The form shows repo and issue first, candidate rows next, then reviewer settings,
limits and consent. On narrow screens, preserve the trial labels and header meanings
when the table scrolls. Use semantic labels for status and score, visible focus,
and text alongside color indicators. The prose governs behavior. The layout governs
grouping and reading order.

## Testing decisions

Use the existing route and app-shell fixture style
(`web/src/components/AppShell.test.tsx`, route coverage in
`web/src/App.routes.test.tsx`) and mocked API responses. Cover deep-link
loading, signed-out access, generic unavailable handling for missing or foreign IDs,
duplicate submit, 409 eligibility changes, cancel conflict, polling through terminal
status, and estimated versus missing cost. Seed a lead pass with a cross-review
disagreement and an ungraded trial. Check keyboard navigation, a narrow viewport,
and the established light and dark themes using the mock build.

## Milestones

### M1. Find and watch evals

Prerequisites merged (see the header).

Add the frozen `repo_id` and `issue_iid` to the list item and view (API, CLI,
OpenAPI or generated types where they apply). Populate the shared view everywhere
it is returned, the report's embedded copy included; the web resolves repo labels
from the existing owner repo collection with the UUID as fallback, and the CLI
tolerates an older server that omits the fields. Then add the protected routes, paginated
list, frozen detail, cancellation, and deletion of a draft or terminal eval
(including the holdout-teardown-pending answer).
Acceptance: an owner opens an active eval from a direct link, reconnects after
a transient error, and cancels it. A foreign ID gets the same unavailable state
as a missing eval.

Implemented on the first delivery branch (2026-12-08): the API, CLI and web now carry the frozen `repo_id` and
`issue_iid` (`uzi eval list` and `uzi eval get` show them). The protected Evals tab
lists evals 50 per page and shows the frozen detail with trial links, refreshing
every 5 seconds while the eval runs, with Cancel and Delete.

### M2. Create and confirm a draft

**Blocked by** M1.

Drive the server create, draft revision, and confirmation flow. Configure candidate
and reviewer options, repo publication opt-out and expected checks, publication mode,
and optional holdout attachment and verification. Render canonical limits,
endpoint consent, exposure and the final revision immediately before confirmation.
Acceptance: example 1. Retry an interrupted create with the same idempotency key.
Cover a repository, issue or revision becoming ineligible between create and confirm.
An admin adds and removes approved holdout image digests; a non-admin cannot reach
the page or its API. The owner's manifest names its own `image_digest` (owners
cannot list the allowlist); with holdouts enabled in the mocked API, an unapproved
digest shows the `holdout_image_not_allowed` reason and its next step, and the form
follows the exact verification attempt the POST returned. With `eval_holdouts_enabled` false, an unattached draft confirms normally, the
holdout controls show the `holdouts_disabled` reason, and a draft that already has
a holdout attached shows it as blocked.

Implemented on the first delivery branch (2026-12-08): `/evals/new` creates drafts and edits the repository's
publication policy; the draft page renders the admission summary, publication
disclosure and one consent per disclosed exposure (grading, cross reviewer, pairwise), with Confirm enabled only for the latest
rendered revision. Holdout attach and verify work on the draft, and Admin → Holdout
images lists, approves and removes approved digests.

### M3. Compare completed trial evidence

**Blocked by** M1.

Render model grades, per-arm counts, pairwise preferences, PR and CI evidence,
holdout results, and timings including the limit-wait disclosure. Keep pending,
ungraded, failed, and unavailable values visually distinct.
Acceptance: example 2. Check narrow and keyboard navigation, a skipped CI check,
an unavailable cost and an active-time value that includes wait time.

The second delivery branch adds the owner report to finished evals. It keeps trial
and reviewer spend separate, shows rubric and pairwise evidence, distinguishes
the holdout verdict from the joined verdict, and renders live-target CI and
rename cleanup. The report refreshes during visible automatic publication work,
on return to the tab, and on request. The trial patch can be downloaded on demand
while it is retained.

### M4. Render statistics and trade-offs

**Blocked by** M3.

Render F's comparison selector and output, including weights saved through `PUT /api/evals/weights`, with an
accessible representation of intervals and trade-offs. Update `docs/evals.md`
for the complete web flow (see Landing obligations).
Acceptance: example 3. Select two or more compatible evals into one comparison and
show the exclusions returned by F. Switching weights displays the updated composite and the weight labels.
The existing in-app Evals guide describes the web flow after sync.

The protected list supports comparison by selected IDs across pages and can
discover matching evals using the returned fingerprint. The comparison shows
the server's model-review evidence, intervals, exclusions and descriptive scores.
Saving shared weights refreshes the active selector. Focused web cases exercise
the 50-selection cap, discovery refusal, compatible results and exclusions, and
switching selectors during a weight save. The Evals guide describes this flow.

## Landing obligations

- Every delivery (a PR may ship a prefix of the milestones) updates `docs/evals.md`
  for the web flow it ships, runs `task docs:sync`, and adds a shipping changelog
  fragment; a partial delivery references #4814 without closing it.
- In-run, from M1 (it touches Go API and CLI code): focused `go test -race -count=1`
  on the touched packages, `task check:api`, `task check:web` and the touched
  Vitest files. Full `test:api`, `test:web`, `test:web-browser` and
  `check-docs:web` stay pending exact-head PR CI.

## Decision Log

- A single list and detail route supports navigation and recovery without inventing
  a second run stream. All controls use the same owner API as the CLI.
- Separate propagation states from grade outcomes. A finished implementation can
  still have no grade, and a missing value must never contribute a zero.
- The comparison shows raw evidence first. Additional outcomes from later PRDs can
  add detail without changing this view's core columns.
- 2026-12-08 refresh before dispatch: the prerequisites shipped, so the PRD now
  names the shipped owner API instead of letters alone, adds draft and terminal
  deletion, cleanup verification and organization-funded provider fields, and
  pins holdouts to the server's default-off state until #4815 passes. Shipped
  contracts it now follows: no owner allowlist read (the manifest names its
  digest), no draft PR URL in the report (#4903), no draft edit route, weights
  without a GET. The list and view lacked any repo or issue identity, so a list of
  bare IDs would be unusable: the PRD adds the two frozen fields, additive and
  read-only, rather than a detail fetch per row. No product rule changed.
- 2026-12-08 dispatch scope (owner decision): the first run delivers M1 and M2
  only, as a non-closing PR that references #4814 and meets every Landing
  obligation for what it ships. M3 and M4 follow in a later run.
- 2026-12-08: report-phase polling (switching to the report once the eval is
  terminal, and the pending-evidence stop rules) moves to M3 with the report
  rendering. The M1 watch polls the light view and stops at a terminal status; the
  polling hook is parameterized for M3 to extend.
- 2026-12-08: holdouts-disabled "blocked" display. Owners cannot read the instance
  flag, so an attached draft shows as blocked once an owner operation (upload,
  verify or confirm) returns `holdouts_disabled`. The server still refuses
  confirmation; verify is never used as a probe.
- 2026-12-10 dispatch scope (owner decision): the second run delivers M3 and M4
  on the Codex harness, building on the shipped M1 and M2 code
  (`web/src/pages/evals/`, `useEvalSnapshot.ts`). The deferred draft-review timing
  races (#5083) stay out of scope. If M4 completes, the PR may close #4814;
  otherwise it references #4814 without closing it.
- 2026-12-10: the terminal report polls while the payload identifies pending
  work. An empty publication section without a retry reason, or ungraded CI
  before the first matching observation, can look settled. The page reads
  again on visibility return or explicit refresh. #5100 tracks exposing these
  pending states through the report.
