# PRD #4847: Slack modals for answers and plan feedback

**Issue**: #4847
**Umbrella**: #4844
**Status**: Done (2026-11-29, PR #4866). The maintainer closed live acceptance in #4851 and accepted deferral of all modal and option-button checks.
**Priority**: Medium
**Blocked by**: none (lands before or after #4845; see "Landing with #4845")
**Design mock**: `prds/mockups/4845-slack-live-run-card.html` (tabs "Live run card" thread pane and "Modals"; yellow notes name each element's block and data source).

The mock is the presentation reference for the question card, the Answer modal and the Request-changes modal: layout, order, wording. Implement it, not only this text. Small deviations for consistency with the existing Slack rendering are expected. A larger deviation only when necessary, listed in the PR body under `Mock deviations` with its reason; an absent list claims parity. Validation compares rendered Block Kit and view JSON goldens with the mock, and the PR carries that evidence. This text wins where it specifies; the mock governs the rest. The mock's "Cancel run" modal belongs to #4846.

## Problem

- **Questions.** When a run parks on a clarification question, Slack posts it as one escaped blob with "Suggested answers" as bullets and asks for a thread reply (`questionThreadBlocks`, `api/internal/slacksvc/question.go`: "on Slack it is the ONLY way to answer, since M3 ships no option buttons"). Picking a suggested option means retyping it. A multi-question card needs one reply answering every question in order. The Slack adapter sends a single answer string at index 0 (`answerInputBody`, `api/cmd/server/main.go`), so a multi-question card cannot be answered per question from Slack.
- **Plan feedback.** Request changes puts the gate into `revise_pending` and Reject into `reject_pending`. The owner's next thread reply becomes the feedback or reason (`gate.go`, `gatekeeper.go`, `replier.go`). It is a two-step flow with an invisible mode: the reply box gives no hint, and a stray reply lands as feedback. `specs/human.md` records "buttons + threaded reject reason". The maintainer approved moving to modals (2026-11-29), and this PRD syncs that line.
- **Missing transport.** The Socket Mode loop handles only `block_actions`, drops `trigger_id`, ACKs every envelope before routing and runs handlers inline in the receive loop (`dialSocketMode` / `routeInteractive`, `socket.go`). No modal can be opened or validated, and a slow handler delays the next envelope's ACK.

## Outcome

The owner answers a single single-choice question with one click, and any other question shape through a modal. Plan feedback and a rejection reason go through a modal. Thread replies keep working as answers, and as feedback on gates already waiting for one.

Acceptance examples:

1. **One-click answer.** A run asks one single-select question with options "Project webhooks only" and "Both". The thread card shows those two buttons plus "Answer…". The owner presses "Both":
   - the run receives `{question_id, answers:["Both"]}` through the answer path;
   - the card's buttons are replaced by "Answer submitted · Both";
   - when the run leaves that question, the card reads "Question closed";
   - pressing either old button again gets an ephemeral "Already submitted", and no second answer is enqueued, even when the two presses race.
2. **Multi-question modal.** A run asks two questions, one multi-select. The card shows only "Answer…". The modal shows each question with its options (radio buttons for single-select, checkboxes for multi-select) and a separate optional free-text field.
   - Submitting a question with neither a choice nor text shows a field error on that question and keeps the modal open.
   - A valid submission sends two answers, index-aligned with the questions.
3. **Request changes on a replaced plan.** The plan is at revision 2. The owner presses "Request changes" and types feedback in the modal. Meanwhile revision 3 replaces the plan. The submission returns the field error "This plan was replaced. Open the newer one in the thread", and nothing is sent. With no newer plan, the run gets `revise_plan` bound to revision 2, and the gate card closes as today.

## Out of scope

- Gate buttons on the live card (#4845 keeps the gate thread-only), Cancel and Extend (#4846), App Home (#4848), preferences (#4849, #4850).
- A cross-surface single-answer lock. Web and CLI can still enqueue an answer to the same question before the worker settles it (`submitAnswer` accepts every matching `question_id` while the run is `awaiting_input`). This PRD makes Slack presses and modals single-shot and labels the state honestly ("submitted", "closed"). The cross-surface case gets its own issue if an incident shows it.
- Steering through a modal: PRD #322 D4 keeps the thread reply.
- Removing the legacy `revise_pending` / `reject_pending` reply states. That is a follow-up cleanup once no anchor holds them, noted in the PR.

## Modules and seams

### 1. Interactive transport

- **New pure seam.** `handleInteractive(ctx, acker, deps, req, cb)` with a one-method `acker` interface (`Ack(req, payload ...any)`). `dialSocketMode` calls it for `EventTypeInteractive`. `routeInteractive` stays unchanged for `block_actions`; it keeps its signature (it only gains the trigger id), per the cleanroom note.
- **Off the receive loop.**
  - Lanes carry only the gate action ids, the `slack_q_option_0` ... `slack_q_option_4` / `slack_q_answer` ids, `view_submission` and `view_closed`. Everything else (messages, chat actions, the linker, URL buttons such as `slack_gate_open`) stays inline in the receive loop as before.
  - Every envelope is ACKed as today, except `view_submission`, which gets exactly one ACK (see "Deadline from receipt"). Block actions are ACKed first, then handed to per-Slack-user serial lanes. A lane is a bounded queue (depth 16) keyed by Slack user id, with at most 8 lanes active at once. `views.open` and card edits for lane work never run in the receive loop.
  - One user's presses still run in order, as they do today for Gatekeeper, ChatActions and Linker. Two presses from the same user can never interleave (for example two run starts from one proposal card). Different users run in parallel.
  - A full lane gets the busy reply.
  - An admitted `view_submission` (see "Deadline from receipt") goes to its user lane. The lane worker ACKs it itself with the payload, which is safe because slack-go's `socketmode.Client.Ack` is a channel send through `SendCtx` and rejects responses of 20 KB or more.
  - A full lane makes a block action get an ephemeral busy reply; a `view_submission` to a non-idle lane is refused at admission with `response_action: "errors"` ("uzi is busy, try again").
  - `view_closed` is ACKed and ignored.
  - On socket exit, queued unstarted block actions are dropped and running handlers finish. Writes use a 10 s context detached from cancellation, so a handler that started is not cut off by the reconnect.
- **`BlockAction` gains `TriggerID`.**
- **`ViewHandler` interface.** `HandleViewSubmission(ctx, ViewSubmission) ViewResponse`, routed by `callback_id` to exactly one responder. This is a separate interface; `InboundHandler` and `InboundMux` are unchanged. `ViewResponse` is either empty (close the modal) or `{response_action: "errors", errors: {block_id: message}}`.
- **`ViewOpener` interface.** `OpenView(ctx, triggerID, view) error` (slack-go `OpenViewContext`), kept out of `Poster`. A failed open (expired trigger) posts an ephemeral pointing to the thread-reply path.
- **Deadline from receipt.** Every envelope is stamped `received_at` in the receive loop. The 2.5 s budget from that moment covers only trigger-bound work: `views.open`, the under-300 ms skip below, and the `view_submission` ACK. Slack's 3 s window covers both the ACK and a `trigger_id`. Handlers keep the connection context and their own timeouts; the budget does not bound them.
  - **Admission.** A `view_submission` is admitted to its user's lane only when that lane is idle: nothing running and nothing queued. Otherwise the receive loop ACKs it at once with the busy field error. This is a non-blocking check, so a submission never waits in a queue for its ACK.
  - **Exactly one ACK.** A `view_submission` is ACKed once, by whichever comes first: its lane worker with the payload, a 2.5 s guard (empty ACK), or an inline busy or over-limit refusal.
  - **Block actions** are ACKed in the receive loop as today, then queued. When a lane picks one up, the `views.open` call gets whatever is left of the budget. With less than 300 ms left, it skips `views.open` (an expired trigger can never open a modal) and posts an ephemeral "That took too long, press again".
  - **Tests:**
    - a submission arriving while the same user's lane runs an operation that outlasts the full 3 s window is ACKed busy at admission, within the window, exactly once;
    - a queued button press whose trigger expired opens no modal.

  If a running submission's deadline passes, the guard ACKs empty and the closed modal's outcome is reported to the verified owner in the anchor DM. A definite refusal that loses the race with the guard posts "Your form wasn't sent: <field errors>". "This may not have been recorded. Check the thread before trying again." is reserved for uncertain outcomes, which close the modal themselves (D30). A retry is safe:
  - for answers, the receipt (module 2) makes it single-shot;
  - for gate decisions, the left claim and its reconciliation (module 3) decide it.
- **`private_metadata`.** `{v:1, kind, run_id, channel_id, message_ts, question_id | gate_ts + gate_revision}`, at most 512 bytes; anything larger or unparsable is refused. It is a routing hint only. Every submission:
  - re-resolves the actor through `GetConfirmedUserBySlackID`;
  - reads the run owner-scoped (`GetRun`);
  - checks that the metadata's channel is the owner's current DM (`VerifiedDM` when #4845 has landed; otherwise `OpenDM` of the current resolved id compared with the anchor's channel);
  - compares the metadata with the live anchor and run state before any effect.
- **Shared flood limiter.** The per-Slack-user window (20 events per minute) is extracted from `Replier` (`replier.go`) into one limiter. `Replier`, `Gatekeeper`, the question handler, modal opens and submissions all use it, so modal-opening presses, question buttons and view submissions are rate-limited for the first time. Approve and Reject without reason are not newly limited.

### 2. Question card, Answer modal and the single-shot receipt

- **Answer seam.** A new adapter `SubmitAnswers(ctx, userID, runID, questionID string, answers []string) error` replaces the single-string `answerInputBody` call. It maps errors to slacksvc sentinels: `ErrAnswerStale` (question mismatch), `ErrNotAwaitingInput`, `ErrAnswerInvalid` (malformed or oversize), and `ErrAnswerAlreadySubmitted`. The existing thread-reply adapter calls it with one answer, so its behaviour is unchanged.
- **Atomic receipt and enqueue.** A new table `answer_submission_receipts (run_id, question_id, created_at)`, primary key `(run_id, question_id)`. A new `workersvc` method runs one transaction:
  1. lock the run row (`SELECT … FOR UPDATE`), the same row every status transition updates, so the question cannot change before the insert;
  2. check under the lock that the run is `awaiting_input` and that its `open_question_id` equals the named question;
  3. insert the receipt, `ON CONFLICT DO NOTHING`; a conflict means already submitted;
  4. run the existing `submitAnswer` work (scrubbing, size rejection, the answer input insert) inside the same transaction;
  5. commit.

  The Slack anchor is fenced inside the same transaction. Slack-originated submissions pass a precondition hook that the service runs right after step 1. The hook:
  - locks the run's `slack_run_messages` row (`SELECT … FOR UPDATE`);
  - checks that its `channel_id`, `root_ts`, `question_ts` and `question_id` equal the metadata's.

  #4845's anchor replacement updates that same row, so a replacement and an answer serialize: an answer submitted after a swap finds new coordinates and gets "This card was replaced, answer in the newer thread". The hook keeps Slack names out of `workersvc`; thread replies pass the same hook. Test: a replacement between the preflight read and the enqueue refuses the answer and writes no receipt.

  Any failure rolls back the receipt, so a failed submission is never marked accepted. Buttons and the modal require the receipt: a conflict returns `ErrAnswerAlreadySubmitted`, shown as "Already submitted". An existing receipt answers "Already submitted" before the stale checks. Thread replies keep today's behaviour (a second reply is still accepted) but record the receipt with the same insert, so a later button press is refused. The receipt is keyed by run and question, not by the DM anchor, so it survives #4845's anchor replacement.
- **Question card** (`questionThreadBlocks`). The body rendering is unchanged (ScrubSecrets, then SlackMrkdwn, then rune truncation). It gains an actions block:
  - **One-click case:** exactly one question, not multi-select, with 1 to 5 non-empty option labels. One button per option, with distinct action ids `slack_q_option_0` … `slack_q_option_4` and value `{run_id, question_id, index}`, plus "Answer…" (`slack_q_answer`).
  - **Every other shape:** "Answer…" only.
  - Button text is the option label, scrubbed and bounded to 75 characters.
  - The answer sent is the label re-read by index from the stored question payload, never from the button value. The re-read happens after the owner-scoped `GetRun`, and only when payload `QuestionID`, metadata question id and `run.OpenQuestionID` all agree. `GetLatestRunQuestion` alone has no owner check.
- **Answer modal** (`callback_id: uzi_answer`).
  - **Choices.** Per question, with stable block ids `q<i>_choice` and `q<i>_text`: a radio group (single-select) or checkboxes (multi-select), each limited to 10 options as Slack allows, plus a separate optional multiline plain-text input (max_length 2000).
  - **Text.** Labels, descriptions and prompts are scrubbed and bounded (label 75, description 150, prompt 2000).
  - **More than 10 options.** The question shows its options as text and the free-text input becomes required.
  - **More than 10 questions.** "Answer…" posts an ephemeral "Too many questions for Slack, answer in uzi" with the run link.
  - **Validation.** Each answer is the chosen labels (re-read by index, joined with "; " for multi-select), followed by the free text, if any. A question with neither gets a field error.
- **Recreated cards.** When a question card is posted again (after #4845's anchor replacement, or a re-park), it first reads the receipt for `(run_id, question_id)`. If one exists, it renders "Answer submitted" without buttons.
- **Compatibility choice.** Repeat thread replies stay accepted, as today. Only buttons and the modal are single-shot.
- **Card states after a submission.** Only option labels are echoed back, never free text:
  - after a button press: "Answer submitted · <label>";
  - after the modal or a thread reply: "Answer submitted";
  - once a state event shows the run left `awaiting_input`, or opened a different question: "Question closed". Nothing is attributed, because cancellation, a requeue or another surface may have settled it.

### 3. Plan feedback and reject modals

- **Buttons open modals.** "Request changes" (`slack_gate_request_changes`) and "Reject" (`slack_gate_reject`) open a modal, and no longer enter `revise_pending` / `reject_pending`.
  - Request changes (`callback_id: uzi_revise`): required feedback (max_length 3000 client-side, Slack's maximum for a plain_text_input; 4000 is still enforced server-side, D25) and an optional milestone select built from the candidate milestones (up to 50). A chosen milestone is prepended to the feedback as `Milestone M3: …`. Fresh Request-changes and Reject presses never enter `revise_pending` / `reject_pending`.
  - Reject (`callback_id: uzi_reject`): an optional reason input (block id `reason`, max_length 2000). It is a real input block, so a busy or failed submission has a field-error target.
  - Field errors always name a real input `block_id`: `feedback` / `reason` for gate modals, and the first question's `q0_choice` or `q0_text` for "busy" on the Answer modal.
  - Reject's modal reason is optional; the no-reason button (`slack_gate_reject_noreason`) remains only on legacy reject-pending cards.
- **Opening a modal is bound to:**
  - the actor (`GetConfirmedUserBySlackID`);
  - the owner-scoped run in `awaiting_approval`;
  - the current DM channel;
  - the exact live `gate_ts` and gate revision.

  Opening changes no anchor state.
- **One claim for every gate decision.** Approve (`slack_gate_approve`, `_approve_repo`, `_approve_own`), direct Reject without reason, the Request-changes and Reject modals, and the legacy reply path all compete for the same claim. The claim is one atomic, anchor-local UPDATE: `gate_state` goes to `submitting`, fenced on `gate_ts` and the gate revision. It records `gate_claim_kind`, `gate_claim_prior_state` and `gate_claimed_at`.
  - Allowed source states: `{open}` for approve and both modals; `{open, reject_pending}` for `slack_gate_reject_noreason`; `{revise_pending}` / `{reject_pending}` for the legacy replies.
  - The revision fence is a decided-revision check: `gate_decided_revision IS NULL OR COALESCE(gate_revision,0) > gate_decided_revision`. Legacy NULL revisions read as 0.
  - Only the winner calls the service, through `GateClaimer.SubmitClaimedGate` (approve, revise or reject, with the card's expected revision and the claim id). No Slack gate verdict goes through `SubmitInput` or `SubmitApproval`.
  - A loser gets "Already handled" (or "A decision is being sent"), and its handler has done nothing.
  - The current Approve path (`gatekeeper.go`) reads `open` and then submits. It moves to claim-then-submit, so an interleaving where both handlers are past their initial reads cannot produce two inputs.
- **The shared decision flow (`gateDecider.decide` in `gate_decision.go`)** replaces the replier's revise/reject accept logic (`replier.go`) and the gatekeeper's approve submit. After the claim:
  1. on success, it sets the end state for its kind, matching today:
     - **revise:** clear `gate_ts` and `gate_state` (the claim included) without resolving the gate, and edit the card to "Revising the plan…". The next plan generation re-gates normally.
     - **reject:** resolve the gate and close the card as today.
     - **approve:** resolve the gate and close the card as today.
  2. on `ErrGateRevisionMismatch`, the modal shows the field error "This plan was replaced. Open the newer one in the thread", and the claim stays, since the gate is superseded;
  3. on the revision cap, it edits the card exactly as today ("Revision limit reached…");
  4. on a definite failure (a typed failure raised before COMMIT was issued; see "Commit boundary"), it restores `gate_claim_prior_state`, fenced on its own `gate_claim_id`. A legacy reply returns to its pending state, so the thread's "reply with your feedback" instruction stays true; a modal returns to `open` and shows the field error;
  5. on an uncertain outcome (deadline, transport error, crash, or any error returned from COMMIT), it leaves the claim. Reconciliation then decides.
  - **Commit boundary.** Every error returned from COMMIT is uncertain, `pgx.ErrTxCommitRollback` and `*pgconn.PgError` included. The claim is kept, and reconciliation decides by `client_ref` under the anchor lock, restoring after 30 s only if no input exists. An immediate restore happens only on typed failures raised before COMMIT was issued. The server-side reject fan-out runs on the outer service only after COMMIT.
- **Claim correlation.** The claim also records a fresh `gate_claim_id` (uuid). The winner passes it to the service write as the input's `client_ref`: a new nullable column on the run inputs table with a partial unique index, set through a new optional service parameter that web and CLI never set. The claim is therefore tied to exactly one input row, never to "some input at this revision".
- **The gate write is fenced by the claim.** The winner's service write runs the same kind of precondition hook as answers, inside the input transaction. The hook locks the run's `slack_run_messages` row (`SELECT … FOR UPDATE`) and checks that `gate_state = 'submitting'` and that `gate_claim_id` is the writer's own id, then the input is inserted. A writer whose claim was restored or replaced is refused with no input written. Two inputs under two successive claim ids are therefore impossible.
- **Claim reconciliation.** A claim is reconciled on the next gate event, the next press on that gate, or #4845's sweep once it has landed (before that, on the next notifier state event for the run), once it is older than 30 s, so it never competes with a live request. Reconciliation takes the same row lock first, then looks up the input whose `client_ref` equals `gate_claim_id`. The lock serializes it against the writer: either the write committed first and is found, or recovery restores first and the late writer's hook refuses it. Under the lock:
  - **found:** settle the claim by that input's actual kind, using the end states in step 1 (a revise clears `gate_ts` and `gate_state` without resolving; an approve or reject resolves), and record the decided revision;
  - **not found, and the run is still `awaiting_approval` at the claimed revision:** restore `gate_claim_prior_state` (claim at least 30 s old), using a compare-and-set on `gate_claim_id` so a concurrent settle wins;
  - **not found, and the run left the gate or the revision moved:** clear the claim (moved on). Exception: a reject claim younger than 30 s on a terminal run at the claimed revision waits (reconcile reports pending) for its own writer to settle it, because a server-side reject writes no input row and clearing under the writer would show "no longer open" instead of "Plan rejected"; once 30 s old it is cleared like any moved-on gate. The reconciler never settles without a `client_ref` input.

  Inputs from other surfaces, and earlier inputs at the same revision, never settle a claim through the `client_ref` lookup, and a run's terminal state alone never settles one.
- **Reconciliation tests:**
  - an unrelated web input at the same revision does not settle the claim;
  - a write and a recovery racing on the row lock end in exactly one of two outcomes: the write commits and is found (settled), or recovery restores and the old writer is refused with no input;
  - a crash after the claim with no write is restored.
- **Races, tested with both handlers past their initial reads:** modal versus Approve, Approve versus direct Reject, and legacy reply versus modal.
- **Legacy anchors.** Anchors in `revise_pending` or `reject_pending` at deploy keep accepting the thread reply through `Replier.legacyGateReply`, which takes the claim before it submits. For gates opened after deploy, a thread reply never becomes feedback and is not a verdict. On an open gate it keeps the nudge, with new copy: "The plan gate takes Approve, Request changes, or Reject — a bare reply isn't a verdict. Press Request changes or Reject to open a form, or open the run in uzi."
- **Spec sync.** Change `specs/human.md` "Approve/reject the plan-approval gate from Slack: buttons + threaded reject reason" to "buttons; feedback and reject reasons in a modal (AI-synced 2026-11-29)".

### Resource bounds (untrusted input: Slack payloads)

- The shared flood limiter runs first for every modal-opening press, question button and view submission (Approve and Reject without reason are not newly limited; see module 1).
- Text is bounded by `max_length` in the view and re-checked in runes on the server. `private_metadata` is capped at 512 bytes. Option indexes are range-checked against the stored payload.
- At most 8 user lanes run at once, each with a queue of 16, and there is no goroutine per envelope. There is at most one `views.open` per press.
- Nothing is persisted before a submission is verified. The receipt is written in the same transaction as the input it guards.

## Landing with #4845

The shared files are the same as #4845 lists. Each PRD ships one additive migration set (here 00566, transactional, and 00567, a `CREATE UNIQUE INDEX CONCURRENTLY run_user_inputs_client_ref_key` NO TRANSACTION migration), renumbered at landing. Whichever lands second rebases, renumbers its migration, regenerates sqlc and the docs mirror (never hand-merging generated files), and owns these couplings:

- question and gate posts and edits use #4845's `VerifiedDM` and fenced writes;
- `chat.update` edits go through `slackBudget` at decision priority;
- the receipt table is untouched by anchor replacement;
- `submitting` and the legacy pending states reset with `gate_state` on a swap;
- the combined relink tests (awaiting approval, awaiting input) exist.

### Implemented on the combined branch

Both PRDs share one branch, so the couplings above are implemented there, not deferred:

- Question and gate edits go through the verified DM with a fresh anchor re-read per operation, at decision priority. A direct reply falls back to an ephemeral message. A modal verdict or answer gets a verified async notice: at most one queue offer to a bounded notice worker after the ACK attempt; delivery is best-effort (dropped and logged when the notice worker is full).
- Claims, gate and answer preconditions are fenced against invalidated delivery.
- A held claim is reconciled before an anchor swap, and the swap refuses a live claim.
- The decided revision is recorded inside the claimed verdict's transaction and survives a swap.
- The swap leaves the receipt table untouched and resets `gate_state` (including the legacy pending states) and the claim columns. A held `submitting` claim is never reset by the swap: it is reconciled first, and the swap refuses while it is held, so a committed verdict keeps its decided revision.
- A claim and a pending gate close exclude each other. The close is bound to the exact gate it closes and is repaired if the run returns to that gate.
- Sweep recovery treats a NULL revision as zero, skips decided revisions and reconciles stale claims.
- `SetOnDecision` covers modal verdicts and question actions.
- Combined relink tests (awaiting approval, awaiting input) exist.

Accepted residuals:

- A card-writer swap between the final anchor re-read and the Slack HTTP call can leave a stale edit on the old message.
- A crash between the post and the swap leaves an orphan root message.
- A question-card refresh held only in memory is lost on a crash; a later press gets "Already submitted".
- A notice is dropped (and logged) when the notice worker is saturated.
- In the no-live-card (uncarded) mode, a skipped close edit leaves the old card's buttons; a press gets "already handled".

## Testing decisions

- **Transport** (`socket_test.go`, via the new `handleInteractive` seam with a fake acker):
  - a `view_submission` response is the ACK payload;
  - block actions ACK first and run on the user lane;
  - a full lane returns the busy error; two presses from one user run in order;
  - a slow handler never delays the ACK of the next envelope.
- **Question** (`question_test.go`, `replier_test.go`, plus a `workersvc` test):
  - button rendering per shape, as golden JSON;
  - a forged button value is answered with the stored label;
  - a race of two presses yields exactly one input;
  - a failed submit leaves no receipt;
  - multi-question validation; oversize and stale errors arrive as field errors;
  - a thread reply records the receipt and still allows a second reply;
  - "Question closed" after a cancellation.
- **Gate** (`gate_test.go`, `gatekeeper_test.go`):
  - both buttons open a modal;
  - a superseded revision;
  - an Approve while `submitting`, and a modal after an Approve;
  - a transient failure releases the claim;
  - a legacy `revise_pending` reply and a legacy `reject_pending` reply.
- **Store.** `*LiveDB` tests for the receipt transaction and the `submitting` claim, in `store` and `workersvc` (both in `e2e/run-store-it.sh` PKGS).
- **Mutation.** Remove each of these once and watch the matching test fail: the index re-read, the receipt insert, the revision argument, and the limiter call.
- **In-run boundary** (AGENTS.md "Run economy"):
  - `task check:api`;
  - `go test -race -count=1` on `slacksvc`, `workersvc`, `store` and `api/cmd/server`;
  - `check:migration-numbering`, `check:migration-additive` and sqlc regeneration;
  - `docs:sync` + `check-docs:web`;
  - `check:changelog-entry`, `check:token-literals`, and `scan:secrets` (this diff handles untrusted input).

  Full suites and the LiveDB sweep stay pending on exact-head PR CI.
- **Live check.** Modal rendering on a real Slack client is the maintainer's acceptance issue, linked from #4844.

## Milestones

### M1: Interactive transport and answering questions
- Modules 1 and 2; docs (`docs/slack.md` answering section, then `task docs:sync`).
- Blocked by: none.
- Acceptance: examples 1 and 2, plus the transport and question tests.

### M2: Plan feedback and reject through modals
- Module 3, the `specs/human.md` sync, and docs.
- Blocked by: M1.
- Acceptance: example 3, plus the gate tests including legacy and race cases.

Landing obligations (not milestones):
- exact-head PR CI green;
- the migration renumbered above the live head;
- the coupling list above, if this PRD lands second;
- the PR states that the Slack app manifest needs no change (interactivity is already on, and modals need no new scope).

## Decision Log

| # | Decision | Reason | Rejected |
|---|---|---|---|
| D1 | One-click buttons only for one single-select question with 1 to 5 options | Unambiguous only there; other shapes need the full form | Buttons for every option of every question |
| D2 | Re-read the option label by index from the stored payload, after an owner-scoped read | A button value is client-controlled; `GetLatestRunQuestion` has no owner check | Using the button value as the answer |
| D3 | Handlers run on bounded per-Slack-user serial lanes; `view_submission` is ACKed by its lane worker with a payload | Field errors need the payload; nothing blocks the receive loop or delays another envelope's ACK; one user's presses keep today's serial order | A synchronous handler in the receive loop |
| D4 | Receipt and enqueue in one transaction, under a lock on the run row | Two racing presses cannot both enqueue; the question cannot change before the insert; a failed submit never leaves a false receipt | A compare-and-set after the write (both enqueue); a claim before the write (a failed submit stays "accepted"); a plain read inside the transaction (question can move) |
| D10 | One revision-scoped claim for every gate decision; restore only on proven no-write; reconcile uncertain claims by looking for the gate input | Approve and feedback can no longer both submit; a crash or timeout neither strands the gate nor allows a second input | Status checks without a shared claim (racy with concurrent handlers); blind release (second input); never releasing (stranded gate) |
| D5 | Thread replies keep today's semantics but record the receipt | No behaviour change for replies; buttons still cannot double-submit after a reply | Refusing a second reply (unrequested behaviour change) |
| D6 | Modals replace the pending states for new presses; legacy anchors keep the reply | Removes the invisible mode; no in-flight gate breaks. Maintainer-approved 2026-11-29 | Keeping both flows for new gates |
| D7 | "Submitted", then "Question closed", without attribution, and no free-text echo | The answer path queues before settlement, and another surface may win; echoing text adds exposure | "Answered · <text>" |
| D8 | Slack-only single-shot | Smallest fix for the observed double-press class; no cross-surface incident | A cross-surface answer lock in workersvc |
| D9 | Separate `ViewHandler` and `ViewOpener` interfaces | Existing `InboundHandler` implementations stay unchanged; narrow seams are easy to fake | Widening `InboundHandler` and `Poster` |
| D11 | The 2.5 s budget covers trigger-bound work only (`views.open`, the under-300 ms skip, the `view_submission` ACK) | Slack's 3 s window binds the ACK and the trigger id, not the handler; handlers keep the connection context and their own timeouts | A 2.5 s deadline on every handler |
| D12 | One additive migration set, two files: 00566 (transactional) and 00567 (`CREATE UNIQUE INDEX CONCURRENTLY run_user_inputs_client_ref_key`, NO TRANSACTION) | The concurrent index build cannot share a transaction; both stay additive and are renumbered at landing | One migration with a blocking index build |
| D13 | Claim-aware notifier: re-read the anchor, reconcile now if `submitting`, post, CAS the anchor, edit the old card only after the CAS; a CAS failure marks the new card superseded | A new gate card never replaces a claimed anchor, and the old card is never edited for a post that lost the anchor | Editing the old card before the CAS; posting over a claim |
| D14 | Reconcile outcomes: found settles (decided revision recorded); not found and still awaiting at the claimed revision restores (claim at least 30 s old); not found and the run left the gate or the revision moved clears (moved on), except that a reject claim younger than 30 s on a terminal run at the claimed revision waits for its writer (a server-side reject writes no input); the reconciler never settles without a `client_ref` input | Each case has one safe end state, decided under the anchor lock by `client_ref` | Leaving a moved-on claim in place |
| D15 | Definite-error set, all raised before COMMIT: revision mismatch (the claim is kept and cleared when the gate moves on), semantic-gate mismatch, plan revision pending, invalid selection, capability unmet, reconciliation required, milestones moved, revise cap (restore, with the exact copy "🔁 Revision limit reached — approve or reject this plan in uzi."), run terminal or not found, precondition refusal, statement or lock timeout | Each proves no input was written, so restoring is safe; everything else stays claimed | Treating any database error as definite |
| D16 | Deploy: single replica, Recreate strategy; migrations run with no API serving | No rolling window has old and new code on one claim schema | A rolling deploy with mixed versions |
| D17 | (R1) Lane scope is limited to this PRD's handlers; the shared limiter is extracted to `limiter.go` | Messages, chat actions, the linker and URL buttons keep their inline behaviour; one limiter serves every caller | Moving every interactive handler onto lanes |
| D18 | (R2) `view_submission` ACK carve-out: an ack-once guard, the `views.open` deadline and fallback text "Couldn't open the form — press the button again, or open the run in uzi." when the open fails | A submission needs exactly one ACK from the worker, the guard or a refusal; an expired trigger gets a usable next step | ACKing every envelope up front; a silent open failure |
| D19 | (R3) Shutdown semantics: queued unstarted block actions are dropped, running handlers finish, writes use a 10 s context detached from cancellation; no session framework | A reconnect must not cut off a started write, and a dropped press is safe to repeat | A session framework; cancelling running handlers |
| D20 | (R4) `slack_gate_reject_noreason` claims from `{open, reject_pending}`; fresh presses do not enter the pending states | The no-reason button lives only on legacy cards, which are in `reject_pending` | Entering `reject_pending` on a fresh press |
| D21 | (R5) A legacy NULL revision is normalized to 0 everywhere: the claim, the hook, settle, reconcile, downgrade, the notifier guard `gateRevisionAdvanced` and the `SetSlackRunGateGen` SQL guard. Two legacy-guard tests were inverted | The decided-revision fence needs one reading of NULL | Per-site NULL handling |
| D22 | (R6 and owner follow-up) Commit-boundary classification: every error returned from COMMIT is uncertain, including `pgx.ErrTxCommitRollback` and `*pgconn.PgError`; reconciliation decides by `client_ref` under the anchor lock and restores after 30 s only if no input exists; immediate restore only on typed failures raised before COMMIT was issued; the server-side reject fan-out runs on the outer service only after COMMIT | A failed COMMIT does not prove the transaction did not commit | Restoring on a rollback-shaped COMMIT error |
| D23 | (R7) Evidence: a single transaction plus LiveDB race, oversize and lost-result tests; no paused-transaction or process-exit test is claimed | Only what the tests exercise is claimed | Claiming crash coverage that no test runs |
| D24 | (R8) Regression tests for lost results and cap restores; the superseded copy and the cap copy are kept | The uncertain and cap paths are the ones most likely to regress silently | Relying on the happy-path tests |
| D25 | (R9) Per-field rune limits are checked server-side before persistence: `q<i>_text` 2000, feedback 4000, reason 2000 | A view's `max_length` is client-side; the server is the boundary | Trusting the view limits |
| D26 | (R10) Text pipeline: normalize model fields (strip control runes except `\n`, strip Cf) before assembly, then scrub, mrkdwn, truncate | Hidden control runes cannot reach a label, button or field | Normalizing after truncation |
| D27 | (R11) Modal shapes are pinned in goldens | A view change is a visible diff | Asserting on fragments |
| D28 | (R12) Gate thread replies: an open-gate reply gets the new nudge copy; legacy pending replies compete for the claim and then submit; the legacy revise loser gets the loser text, not the nudge | A reply is never a silent verdict, and a lost race is reported as one | One nudge for every loser |
| D29 | The Request-changes input's client `max_length` is 3000, Slack's maximum for a `plain_text_input` (AI-synced 2026-11-29) | A larger value makes `views.open` fail; the server-side bound of 4000 runes (D25) is unchanged and still enforced on the submission | A client `max_length` of 4000 (the modal would not open) |
| D30 | A definite refusal that loses the race to the ACK guard posts "Your form wasn't sent: <field errors>" to the verified owner in the anchor DM; "This may not have been recorded…" is reserved for uncertain outcomes, which close the modal themselves (AI-synced 2026-11-29) | A refusal is definite, so saying the outcome is unknown would be wrong and would send the user to check a thread for nothing | One "may not have been recorded" notice for every late outcome |

### Accepted edges

- An inline handler can still delay the receive loop (existing behaviour).
- A late or lost ACK makes Slack show its own error; a retry is safe.
- On socket exit, queued block actions are dropped and a submission's ACK may be lost.
- A crash after a fenced transition leaves the Slack edit undone.
- A claim with no later event stays `submitting` until one arrives.
- A post-commit fan-out lost to an API exit is not re-run.
- If the winning claimant fails definitely, the loser must press again.
- The rolling-deploy window (see D16).
