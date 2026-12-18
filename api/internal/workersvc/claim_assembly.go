package workersvc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/agenttmpl"
	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/forgecred"
	"github.com/vtmocanu/uzi/api/internal/issuetracker"
	"github.com/vtmocanu/uzi/api/internal/leadcfg"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/privcheck"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/secretopen"
	"github.com/vtmocanu/uzi/api/internal/settings"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/toolprofile"
	"github.com/vtmocanu/uzi/api/internal/toolseed"
)

// openWithAutoRetry opens choice's credential and returns the POST-retry choice, so
// the caller records the final reason (open_failed on a fallback). It is the extracted
// open-plus-retry both the run lane and the judge lane now share (PRD #1140 M2): before
// this extraction assembleJudgeClaim opened directly with no retry, so an `auto` judge
// pick that would not decrypt failed the judge run terminally while the identical pick
// on the run lane floored onto another pooled token.
//
// 🔴 D14, reshaped by #754 M2. Without the retry arm, "auto never fails a run" is
// simply untrue. finishRunClaim maps errCredentialUnavailable to
// FailClaimAssemblyExact — a TERMINAL failure — so a token that passes the gauge gate
// and then will not decrypt (a rotated UZI_SECRET_KEY, a corrupt row, a token
// deleted between the ranking query and the open) kills a run another POOLED
// token could have completed.
//
// #754: the retry NEVER lands on workerSecretID(wkr)/nil/the non-pooled owner
// default. autoFloorRetry re-floors onto ANOTHER pooled token (excluding the
// pick that just failed, and still honouring the run's dead-secret exclude); when
// no other pooled token remains it returns errCredentialUnavailable and the run
// fails terminally rather than spending the default.
//
// Scoped as tightly as it can be, on three axes:
//   - only a credential the AUTO lane resolved (choice.autoLaneRetryable) — a
//     selector pick or a floor pick, never pinned/default/judge, which the user
//     named and whose failure is how they learn the token is broken;
//   - only errCredentialUnavailable. NOT errVaultLocked: that path already
//     requeues the run, which is transient and correct, and retrying it would
//     convert a wait into a spend on the wrong account;
//   - exactly ONCE, by STRUCTURE. autoFloorRetry records reason=open_failed, which
//     fails autoLaneRetryable on its REASON conjunct whatever the id turns out to
//     be — so a second open failure is terminal with no counter and no dependency
//     on an invariant enforced three files away.
func (s *Service) openWithAutoRetry(ctx context.Context, run store.Run, choice secretChoice) (claimCred, secretChoice, error) {
	cred, err := s.openAnthropic(ctx, run.UserID, choice.secretID)
	if err != nil {
		if choice.parkOnEmptyDefault {
			if perr := s.parkIfDefaultSlotDisabled(ctx, run.UserID, err); perr != nil {
				return claimCred{}, secretChoice{}, perr
			}
		}
		if !choice.autoLaneRetryable() || !errors.Is(err, errCredentialUnavailable) {
			return claimCred{}, secretChoice{}, err
		}
		// autoLaneRetryable guarantees a non-nil secretID; read it BEFORE overwriting.
		failedID := *choice.secretID
		choice, err = s.autoFloorRetry(ctx, run, failedID)
		if err != nil {
			return claimCred{}, secretChoice{}, err
		}
		cred, err = s.openAnthropic(ctx, run.UserID, choice.secretID)
		if err != nil {
			return claimCred{}, secretChoice{}, err
		}
	}
	if s.anthropicOpenedHook != nil {
		s.anthropicOpenedHook(ctx, run.ID)
	}
	return cred, choice, nil
}

// parkIfDefaultSlotDisabled turns a default-only lane's (Judge, self-improve, chat) "no default
// token" open failure into the credential_disabled park when the owner does hold Anthropic
// tokens and every one of them is disabled (PRD #1732 D2/D4: disabling the slot's last token
// cleared its default). An owner with no token at all, or with an enabled token but no default
// (not reachable under D4), keeps today's terminal failure. It returns nil when openErr is not
// the no-default case or the slot is not all-disabled, so the caller keeps openErr.
func (s *Service) parkIfDefaultSlotDisabled(ctx context.Context, userID uuid.UUID, openErr error) error {
	var noDefault noAnthropicDefaultError
	if !errors.As(openErr, &noDefault) {
		return nil
	}
	allDisabled, err := s.anthropicSlotAllDisabled(ctx, userID)
	if err != nil {
		return err
	}
	if !allDisabled {
		return nil
	}
	return fmt.Errorf("%w: every Anthropic token is disabled, so there is no default; enable one in Settings", errCredentialDisabled)
}

// anthropicSlotAllDisabled reports whether the owner holds Anthropic tokens and none of them is
// enabled (PRD #1732 D4: the slot then has no default).
func (s *Service) anthropicSlotAllDisabled(ctx context.Context, userID uuid.UUID) (bool, error) {
	has, err := s.q.UserHasAnthropicToken(ctx, userID)
	if err != nil {
		return false, fmt.Errorf("anthropic token presence check: %w", err)
	}
	if !has {
		return false, nil
	}
	enabled, err := s.q.UserHasEnabledAnthropicToken(ctx, userID)
	if err != nil {
		return false, fmt.Errorf("enabled anthropic token check: %w", err)
	}
	return !enabled, nil
}

// workerIdentity is the immutable, non-secret provenance label recorded on a custody
// hold and its captures (PRD #1296 M1, D1/D2). It must be reproducible by the SAME worker
// at a post-terminal recovery retry and is bound into the capture AAD, so it is derived
// from stable worker facts — the worker's name, falling back to its id when unnamed. It is
// NEVER the join token or token hash (those are secrets and rotate); it is only an
// identity label paired with the immutable original_worker_id the authorization enforces.
func workerIdentity(wkr store.Worker) string {
	if strings.TrimSpace(wkr.Name) != "" {
		return wkr.Name
	}
	return wkr.ID.String()
}

// resumePhaseFor derives the phase a resumed claim should RESTORE, from the persisted run row
// (PRD #1247 M5, D13). planApproved is the value assembleClaim already computes
// (run.AutoApprove || rc.HumanPlanApproved || run.PlanSource == planSourceSeeded). Ordered, and
// the order matters:
//
//  1. OpenQuestionID set  -> "awaiting_input". Checked FIRST and unconditionally: every other
//     transition clears a resolved open_question_id (the "NO SETTER MAY LEAVE A RESOLVED
//     open_question_id BEHIND" invariant, runtime.sql), so a non-null id can ONLY mean the run's
//     held state was awaiting_input — even when planApproved is independently true (a mid-run
//     clarification, PRD #88).
//  2. has plan && planApproved -> "implementing". The approved-plan resume the worker already
//     skips the planning turn for (preApproved). This bucket ALSO absorbs a released
//     awaiting_followup run: awaiting_followup is NOT distinguishable from implementing once a
//     run is released to queued (ReleaseCredentialSwitch records no source state and
//     open_followup_id is a monotone ratchet), so it collapses here by design. That is safe:
//     the worker's existing interactive-resume logic (Interactive + StopPending + follow-up
//     inputs, all still delivered on the claim) drives the idle-for-follow-up behaviour exactly
//     as it does today, with or without resume_phase.
//  3. has plan && !planApproved && SessionID set -> "awaiting_approval". A plan was submitted
//     (SetRunAwaitingApproval sets plan_md + plan_source='agent' + session_id and clears
//     auto_approve + open_question_id) and not yet approved; the session exists to resume, so
//     the worker restores the GATE with plan_md rather than re-planning. SessionID is required
//     because a gate restore needs a resumable session; SetRunAwaitingApproval always sets it,
//     so this is a safety guard, not a common exclusion.
//  4. else -> "". A fresh queued run (plan_md null, session_id null) falls through here, and the
//     worker plans normally.
func resumePhaseFor(run store.Run, planApproved bool) string {
	hasPlan := run.PlanMd.Valid && strings.TrimSpace(run.PlanMd.String) != ""
	switch {
	case run.OpenQuestionID.Valid && strings.TrimSpace(run.OpenQuestionID.String) != "":
		return "awaiting_input"
	case hasPlan && planApproved:
		return "implementing"
	case hasPlan && !planApproved && run.SessionID.Valid && strings.TrimSpace(run.SessionID.String) != "":
		return "awaiting_approval"
	default:
		return ""
	}
}

func completionNonClosingClaim(run store.Run) *CompletionNonClosing {
	if !run.CompletionNonClosingReason.Valid {
		return nil
	}
	return &CompletionNonClosing{Reason: run.CompletionNonClosingReason.String}
}

// errForgeOriginClaimRefused uses existing exact-generation assembly cleanup without
// attributing missing normalization or an edited mapping to foreign ownership.
var errForgeOriginClaimRefused = errors.New("forge origin snapshot is unknown or repository mapping changed after claim")

// assembleClaim builds the claim payload for an already-claimed run. It takes the
// CLAIMING worker, not just the run, because since PRD #104 M3 the credential a
// run spends can depend on which worker picked it up.
func (s *Service) assembleClaim(ctx context.Context, wkr store.Worker, run store.Run) (*ClaimPayload, error) {
	if run.Kind == runkind.EvalGrade || run.Kind == runkind.EvalHoldout {
		return nil, ErrRunNotOwned
	}
	evalTrial := run.Kind == runkind.EvalTrial
	if evalTrial && !slices.Contains(wkr.ProtocolCapabilities, capability.EvalTrialV1) {
		return nil, errors.New(reasonNoEvalTrialCapableWorker)
	}
	// Issue #4900: an organization-funded trial may be released and claimed again, and a reclaim is
	// generation >= 2: only a worker that accepts claim_generation != 1 may hold either.
	if evalTrial && evalTrialNeedsReclaim(run.ModelProviderKeyMode, run.ClaimGeneration >= 2) &&
		!slices.Contains(wkr.ProtocolCapabilities, capability.EvalTrialReclaimV1) {
		return nil, errors.New(reasonNoEvalTrialReclaimWorker)
	}
	if evalTrial && !providerBoundRun(run) {
		q, ok := s.q.(evalVendorClaimReader)
		if !ok {
			return nil, errors.New("eval vendor claim store unavailable")
		}
		if err := checkEvalVendorClaim(ctx, q, run); err != nil {
			return nil, err
		}
	}
	var frozen *EvalTrialSettings
	var frozenCandidate EvalCandidateSettings
	if evalTrial {
		q, ok := s.q.(evalSettingsClaimReader)
		if !ok {
			return nil, errors.New("eval trial settings store unavailable")
		}
		var err error
		frozen, frozenCandidate, err = evalSettingsForClaim(ctx, q, run)
		if err != nil {
			return nil, err
		}
		if frozen != nil && !slices.Contains(wkr.ProtocolCapabilities, capability.TemplateEffortV1) {
			for _, agent := range frozenCandidate.Agents {
				if agent.Effort != nil {
					return nil, errPhaseModelsCapabilityMissing
				}
			}
		}
	}
	pending, pendingErr := CompletionPending(run)
	if pendingErr != nil {
		return nil, pendingErr
	}
	if run.Kind == runkind.CrossCheck {
		if err := validateCrossCheckContext(run.IssueTitle, run.IssueDescription); err != nil {
			return nil, err
		}
	}
	// Judge lane (PRD #46 Decision 1): a judge run has no repo and no forge
	// connection, so it MUST fork before GetRunClaimContext (which INNER-JOINs
	// repos → forge_connections and returns no rows for a repo-less judge run, which
	// the no-rows branch below would then fail as an owner mismatch, #1691)
	// and before the bot-PAT open. A vendor judge's claim carries only the Anthropic token; a
	// provider-bound judge (Claude or Codex) carries only its frozen provider binding, and a provider refusal
	// fails it terminally (credential_unavailable) rather than parking it (PRD #4322 D-G).
	// PRD #1906 M3: a profile-bound run (runs.egress_profile_id) is claimed only as an
	// isolated research claim (isolateClaim, at the end). Refuse, before anything is opened,
	// the shapes that cannot be isolated: the judge lane below has no isolation, and a Codex
	// run's own web search is server-side (Decision 10; the schema CHECK forbids the pair,
	// this is the backstop).
	isolated := run.EgressProfileID.Valid
	if isolated && (run.Kind == runkind.Judge || run.Harness == harnessCodex) {
		return nil, errIsolatedClaimRefused
	}
	// Provider claims support ordinary engine-aware lanes only; refuse unsupported
	// shapes before context or credential reads, without entering a vendor ladder. A Claude or
	// Codex judge is supported (PRD #4322 M1a, #4574 M1); the worker capability check below gates it.
	// A provider-bound cross-check checker is supported for either engine (Codex PRD #4574 M2, Claude
	// PRD #4322 M2); the worker capability check below gates each engine.
	// A Claude job is supported (PRD #4322 M1b), a profile-bound (isolated site-list) Claude job too since
	// M3 (it needs claude_provider_isolated_v1, checked below, and the host decision of assembleProviderBinding);
	// a provider-bound Codex job (a data error) stays refused, and so does every other profile-bound
	// provider run: only a job is admitted onto the isolated lane.
	if providerBoundRun(run) && ((run.Kind == runkind.Job && run.Harness != harnessClaude) ||
		(isolated && run.Kind != runkind.Job) || (run.Harness != harnessClaude && run.Harness != harnessCodex) ||
		(run.Harness == harnessCodex && run.Kind == runkind.Chat)) {
		return nil, errProviderLaneClaimRefused
	}
	if providerBoundRun(run) && !workerSupportsRunProvider(wkr, run, isolated) {
		return nil, errProviderLaneClaimRefused
	}
	// PRD #1906 M5 (Decision 9): the Go backstop of ClaimRun's two-way isolated-lane clause. A
	// profile-bound run on a worker outside the lane, or an unbound run on a lane worker, means
	// the SQL gate did not hold: refuse before anything is opened rather than deliver it.
	if isolated != wkr.IsolatedLane {
		return nil, errIsolatedLaneMismatch
	}
	// PRD #3522 M3: the weekly usage reserve. The gate is nil unless the reserve applies to this
	// run (a threshold is set, the run is not chat, no manual-resume override is active, and a
	// started run's pause toggle is on), and then rides the context into every credential
	// resolution below (claimSecretID, judgeChoice, autoChoice, autoFloorRetry), so the credential
	// a claim finally spends is checked, not only the one ClaimRun admitted. A Codex run is checked
	// HERE, before anything is minted or opened: a held Codex claim leaves no capability behind.
	gate, gerr := s.reserveGateFor(ctx, run)
	if gerr != nil {
		return nil, gerr
	}
	ctx = gate.attach(ctx)
	// PRD #3522 M4a: a pending RESERVE pause request the reserve no longer enforces (threshold cleared,
	// pause toggle off, a manual-resume override in force) is withdrawn BEFORE it is re-delivered, so a
	// requeued run does not park on a request nobody would now make. The sweeper's withdraw pass is the
	// authority for the other withdrawals (a fresh OK reading); this is only the claim-time floor.
	if gate == nil {
		run = s.withdrawStaleReserveRequest(ctx, run)
	}
	if run.Harness == harnessCodex {
		if herr := gate.checkCodex(run); herr != nil {
			return nil, herr
		}
	}
	if run.Kind == runkind.Judge {
		// PRD #1429 M3: the judge lane now threads the CLAIMING worker through too —
		// assembleJudgeClaim's Codex branch needs it (codexClaimSecrets is worker-scoped),
		// mirroring why THIS function itself takes wkr.
		return s.assembleJudgeClaim(ctx, wkr, run)
	}

	// Job lane (PRD #1908): a job is repo-less like a judge, so it forks here too, before
	// GetRunClaimContext and any PAT decrypt. Its claim carries the model credential and the job
	// block, and no repo, PAT or memory (and no skills but a product's approved set). PRD #1976:
	// a profile-bound job (isolated, checked above) then goes through the same isolation
	// snapshot, fetch credential and strip as any profile-bound run, keeping only the product
	// skills assembleJobClaim built; an unbound job's claim is returned untouched.
	if run.Kind == runkind.Job {
		payload, err := s.assembleJobClaim(ctx, wkr, run)
		if err != nil {
			return nil, err
		}
		if isolated {
			if err := s.isolateClaimKeeping(ctx, run, payload, true); err != nil {
				return nil, err
			}
		}
		return payload, nil
	}

	// GetRunClaimContext rechecks the separately loaded repo/connection against the
	// exact-generation run_forge_origins snapshot before any URL or PAT is delivered.
	rc, err := s.q.GetRunClaimContext(ctx, run.ID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			if q, ok := s.q.(interface {
				RunForgeOriginClaimRefused(context.Context, uuid.UUID) (bool, error)
			}); ok {
				refused, refusalErr := q.RunForgeOriginClaimRefused(ctx, run.ID)
				if refusalErr != nil {
					return nil, fmt.Errorf("claim origin context: %w", refusalErr)
				}
				if refused {
					// Use the existing fenced assembly failure/custody cleanup.
					return nil, fmt.Errorf("%w: %w", errCredentialUnavailable, errForgeOriginClaimRefused)
				}
			}
			// After excluding an origin refusal, distinguish deletion from ownership.
			// A repo or connection delete cascades to the run, and every kind that reaches here has a repo, so a run row that still
			// exists means the owner predicate (#1688) refused it: the run's repo belongs
			// to another user. Failing that terminally (#1691) beats the silent drop,
			// which left the run cycling claimed -> queued.
			if _, gerr := s.q.GetRunByID(ctx, run.ID); gerr != nil {
				if errors.Is(gerr, pgx.ErrNoRows) {
					return nil, errRunVanished
				}
				return nil, fmt.Errorf("claim context: %w", gerr)
			}
			return nil, fmt.Errorf("%w: %w", errCredentialUnavailable, errRunRepoOwnerMismatch)
		}
		return nil, fmt.Errorf("claim context: %w", err)
	}

	var trial *ClaimEvalTrial
	if evalTrial {
		var err error
		trial, err = s.evalTrialClaim(ctx, run.ID)
		if err != nil {
			return nil, err
		}
	}

	// #66 D1 layer 3, the claim backstop: this is the single ForgePAT-attach choke
	// point (the PAT is decrypted just below and shipped at ~1790), reached ONLY by
	// PAT-bearing runs — the judge lane forked above, and chat is claimed on a
	// separate lane (ClaimChat/assembleChatClaim; ClaimRun excludes kind<>'chat'), so
	// no extra kind-guard is needed. This is the security net that SUBSUMES layer 2:
	// a run queued while main was protected and claimed after protection was removed
	// is refused HERE rather than pushing. Placed before box.Open so a blocked run is
	// never decrypted. A nil guard skips (same nil-safety as layer 2; production wires
	// it via SetRepoGuard). Overridden comes from the live guardrail_override_reason
	// column GetRunClaimContext now carries (M8): a non-NULL reason means the admin
	// per-repo override is active, so GuardRepo downgrades the waivable findings
	// post-evaluation — never protection_unreadable (D8/D3), so a queued-then-claimed
	// run whose protection read errors is still refused even on an overridden repo.
	if s.guard != nil {
		res := s.guard.GuardRepo(ctx, privcheck.GuardInput{
			ForgeType:       rc.ForgeType,
			BaseURL:         rc.BaseUrl,
			TokenCiphertext: rc.TokenCiphertext,
			Repo: privcheck.Repo{
				ID:             uuid.UUID(run.RepoID.Bytes).String(),
				Path:           rc.RepoPath,
				ForgeProjectID: rc.ForgeProjectID,
				DefaultBranch:  rc.DefaultBranch.String,
			},
			// Live per-repo override (M8): NULL reason ⇒ no override.
			Overridden: rc.GuardrailOverrideReason.Valid,
		})
		if res.Blocked {
			if class, ok := res.TransientForgeCause(); ok {
				// The only blocker is an unreadable forge that may recover: finishRunClaimTx parks a
				// started run on it instead of failing it terminally.
				return nil, guardrailForgeTransientError{
					class: class,
					msg:   errGuardrailBlockedClaim.Error() + ": " + strings.Join(res.BlockMessages(), "; "),
				}
			}
			return nil, fmt.Errorf("%w: %s", errGuardrailBlockedClaim, strings.Join(res.BlockMessages(), "; "))
		}
	}

	// Decision 12: a profile-bound run's claim carries no forge credential, so its PAT is
	// not decrypted here, and the two claim extras that would read forge-derived state for
	// it (the PR description, and a self_improve run's open-MR set, which builds a forge
	// client from the connection) are skipped below. GetRunClaimContext above still reads
	// the repo and connection ROWS (the per-repo settings the claim is assembled from);
	// nothing reaches the forge.
	var botPAT []byte
	if !isolated {
		// forgecred.Open, not box.Open: a GitHub App connection stores a
		// domain-separated envelope, and the raw box cannot authenticate it.
		botPAT, err = forgecred.Open(s.box, rc.TokenCiphertext)
		if err != nil {
			// Decrypt errors carry no plaintext.
			return nil, fmt.Errorf("%w: bot PAT could not be decrypted", errCredentialUnavailable)
		}
		// An App connection is refused here until worker delivery is enabled (see
		// forgeAppWorkerDelivery). The App private key never reaches a worker either way.
		if err := refuseAppForWorker(botPAT); err != nil {
			return nil, err
		}
		gitToken, _, resolveErr := forge.ResolveRepoGitCredentialWithExpiry(ctx, forge.Type(rc.ForgeType), rc.BaseUrl, string(botPAT),
			forge.GitRepo{Path: rc.RepoPath, ID: rc.ForgeProjectID, CloneURL: rc.RepoWebUrl + ".git"}, 20*time.Second)
		if resolveErr != nil {
			return nil, fmt.Errorf("%w: forge credential could not be resolved", errCredentialUnavailable)
		}
		botPAT = []byte(gitToken)
	}

	// A trial's only forge credential goes to the worker's checkout seam.
	var forgeFetchPAT string
	if evalTrial {
		forgeFetchPAT, botPAT = string(botPAT), nil
	}

	// PRD #1429 M2 (D4): claim assembly is HARNESS-AUTHORITATIVE — the Codex/Claude split is
	// decided HERE, BEFORE the Anthropic credential ladder, not after the payload is built. A
	// Codex run NEVER traverses the ladder: claimSecretID / openWithAutoRetry / recordRunCredential
	// are skipped, so it opens no Anthropic credential, never calls SetRunAnthropicSecret and carries
	// no anthropic_oauth_token (anthropic stays nil → AnthropicOAuthToken == ""). Its credential
	// epoch (the bound Codex secret, select_reason codex_binding) is journaled by recordCodexEpoch
	// inside the exact-mint finish transaction, before payload delivery (issue #4202).
	// Its Codex secrets are attached just below, in the harnessCodex block after the payload
	// literal. A Claude run keeps the exact existing ladder — byte-identical.
	var anthropic []byte
	var providerBinding *ClaimProviderBinding
	recordedLastSeq := run.LastSeq
	if providerBoundRun(run) {
		// PRD #4320 module 5: a provider-bound run takes this branch BEFORE the vendor ladder. Its
		// claim carries ONE `provider` binding built from the run's frozen binding and no Anthropic
		// credential: claimSecretID, openWithAutoRetry, recordRunCredential and SetRunAnthropicSecret
		// are never called (runs.anthropic_secret_id and anthropic_rejected_at are never written), the
		// claiming worker's anthropic_bind_mode is ignored, and `anthropic` stays nil.
		pb, err := s.assembleProviderBinding(ctx, wkr, run)
		if err != nil {
			return nil, err
		}
		providerBinding = pb
	} else if run.Harness != harnessCodex {
		// Which credential this claim spends: the claiming worker's binding for ordinary
		// runs, the owner's judge binding for self_improve, the owner's default when
		// neither names one (PRD #104 D1). Resolution is per-claim, which is what makes a
		// rebind take effect on the worker's next claim with no restart and no re-minted
		// join token — the token has never ridden the worker, only each claim response.
		choice, err := s.claimSecretID(ctx, wkr, run)
		if err != nil {
			return nil, err
		}
		// Open with the shared auto-lane open-failed retry (D14), which returns the
		// post-retry choice so the record below names the credential actually spent.
		cred, choice, err := s.openWithAutoRetry(ctx, run, choice)
		if err != nil {
			return nil, err
		}
		// Record it before anything else can fail (PRD #111 M1): the credential HAS been
		// opened at this point, so from the run's perspective it is already the account
		// this claim commits to, whether or not the rest of assembly succeeds.
		//
		// PRD #1247 M9 (task c): the RUN LANE passes emitSwitchMessage=true, so recordRunCredential
		// emits a 'credential_switch' feed message on an APPLIED token switch (an epoch delta onto a
		// different token) atomically with the credential write, and RETURNS the (possibly bumped)
		// last_seq — the seq of the server-inserted message, or the run's current high-water mark when
		// no message was emitted. ClaimPayload.LastSeq MUST be this returned value, not the stale
		// run.LastSeq snapshot: the worker resumes seq numbering from it, so a stale snapshot would let
		// it re-use the message's seq and collide.
		rls, err := s.recordRunCredential(ctx, run, cred, choice, true)
		if err != nil {
			return nil, err
		}
		recordedLastSeq = rls
		anthropic = cred.Token
	}

	// Only the templates allocated to this run's owner ride the claim (PRD #18
	// M7): builtin/global defaults ± the owner's overlay + the owner's own
	// allocated user templates. The reserved-name check (M6) guarantees at most
	// one lead-matching template can exist, so the payload can never carry two.
	var templates []store.AgentTemplate
	if frozen == nil {
		templates, err = s.q.ListClaimAgentTemplates(ctx, pgconv.UUID(run.UserID))
		if err != nil {
			return nil, fmt.Errorf("list claim agent templates: %w", err)
		}
	}

	// PRD #1551 M4 (D4): read the per-harness model lane matching the ALREADY-FROZEN run
	// harness, replacing the legacy shared default_model. A REVIEW run (kind='task' with
	// review_target_run_id set) reads NO Codex lane: a Codex task review uses the agent's
	// built-in gpt-6-sol, so a Codex review ships no default_model at all; a Claude review
	// still ships the Claude lane, keeping Claude reviews equivalent to today's shared slot.
	// Judge runs never reach here (they forked to assembleJudgeClaim above), and chat has its
	// own Claude-only lane read (chat.go). Empty lane ⇒ nil ⇒ the worker's own harness default.
	harness := Harness(run.Harness)
	isReviewRun := run.ReviewTargetRunID.Valid
	var checkerResolution *agenttmpl.CrossCheckResolution
	if run.Kind == runkind.CrossCheck {
		checkerResolution, err = s.preflightCrossCheckPins(ctx, wkr, run)
		if err != nil {
			return nil, err
		}
	}
	var defaultModel pgtype.Text
	var leadSettings LeadSettings
	var leadInput LeadSettingsInput
	leadResolved := false
	if frozen != nil {
		defaultModel = pgconv.TextPtr(frozenCandidate.Model)
	} else if checkerResolution == nil && (harness != HarnessCodex || !isReviewRun) {
		lanes, lerr := s.q.GetUserHarnessModelDefaults(ctx, run.UserID)
		if lerr != nil {
			return nil, fmt.Errorf("harness model defaults lookup: %w", lerr)
		}
		laneModel := lanes.DefaultClaudeModel
		if harness == HarnessCodex {
			laneModel = lanes.DefaultCodexModel
		}
		// PRD #300 / PRD #1551 D4 / #3245 / #3244: resolveLeadSettings owns the lead precedence.
		// A Claude lane holding a Codex role token is cleared (note below); a schedule's frozen
		// runs.model wins over the owner's lane ONLY when compatible with the run harness,
		// delivered on the SAME default_model claim field so the worker is unchanged (Decision 7)
		// and a subagent template's own model: pin still wins. An INCOMPATIBLE frozen model
		// records the existing visible fallback note and falls back to the lane, or the harness
		// default when that lane is unset or dropped.
		leadInput = LeadSettingsInput{
			Harness:         harness,
			RunModel:        run.Model,
			RunModelSource:  run.ModelSource,
			RunEffort:       run.Effort,
			RunEffortSource: run.EffortSource,
			LaneModel:       laneModel,
			TemplateEffort:  leadTemplateEffort(templates, harness),
		}
		// Only lead-lane claims read planning defaults; errors fail the claim.
		if leadcfg.LeadLane(run.Kind, run.ReviewTargetRunID.Valid, run.EgressProfileID.Valid) {
			model, effort, perr := s.readPlanningDefaults(ctx, run.UserID, harness)
			if perr != nil {
				return nil, fmt.Errorf("planning defaults lookup: %w", perr)
			}
			leadInput.PlanningModel, leadInput.PlanningEffort = model, effort
		}
		leadSettings = resolveLeadSettings(leadInput)
		// PRD #3250: a run_override model or effort the claim cannot honor parks the run (never a
		// fallback). Checked before any fallback note, the custom-Codex capability re-check and the
		// late effort read, so a held run writes no harness_model_fallback line.
		if u := leadSettings.Unhonorable; u != nil {
			return nil, &runOverrideUnavailableError{Setting: u.Setting, Value: u.Value, Harness: u.Harness}
		}
		leadResolved = true
		defaultModel = leadSettings.Model
		if leadSettings.DroppedLaneModel.Valid {
			recordedLastSeq = s.recordHarnessModelFallbackNote(ctx, run, recordedLastSeq, harness, leadSettings.DroppedLaneModel.String)
		}
		if leadSettings.DroppedRunModel.Valid {
			recordedLastSeq = s.recordHarnessModelFallbackNote(ctx, run, recordedLastSeq, harness, leadSettings.DroppedRunModel.String)
		}
	}

	if checkerResolution != nil {
		defaultModel = pgconv.TextPtr(checkerResolution.Model)
	}

	// Issue #3258 N6: stored subagent effort pins ride the claim only to a worker advertising
	// template_effort_v1. The withheld-pins feed line is recorded at the end of assembly, once no
	// later refusal or isolation strip can make it misleading.
	templateEffortSupported := slices.Contains(wkr.ProtocolCapabilities, capability.TemplateEffortV1)

	// PRD #1551 M4 (D6): post-claim custom-Codex capability re-check. ClaimRun commits BEFORE
	// assembleClaim runs (service.go), so the owner's Codex lane could have flipped to a CUSTOM
	// (non-curated) id in the window between the claim's SQL gate and here. For an ordinary
	// (non-review) Codex run whose effective root is custom, refuse to ship it to a worker that
	// lacks codex_custom_model_v1 and return an error finishRunClaim REQUEUES — the run
	// goes back to queued for a capable worker rather than silently running Astra or failing. A
	// review run left defaultModel nil above and is exempt; judge/chat never reach here. A custom
	// id is exactly one harnessModelCompatible rejects for the Codex harness (non-empty,
	// non-curated), so the same closed vocabulary decides the claim gate and this re-check.
	if harness == HarnessCodex && !isReviewRun && defaultModel.Valid {
		if err := requireCodexCustomModelCapability(run, defaultModel.String, wkr.ProtocolCapabilities); err != nil {
			return nil, err
		}
	}

	// The run owner's per-user default reasoning effort (PRD #617). Ordinary lanes resolve NULL
	// to the built-in medium; the lead lane also applies its template tier below the user's choice.
	// An explicit level is carried and
	// the owner's `runtime` choice (PRD #3247) yields no default_effort at all. A start-time
	// run_override effort frozen onto the run (runs.effort, PRD #3250) wins over the owner's value
	// through leadEffortFor (or the lead-specific helper below), except for a
	// checker child, which carries its frozen cross-check
	// resolution (an unpinned checker is CrossCheckDefaultEffort). That checker effort
	// is always a canonical level (validated pin or high), never `runtime`, so it
	// passes through resolveHarnessEffortPtr unchanged and the worker's ordinary
	// preference cannot omit it.
	var defaultEffort pgtype.Text
	if frozen != nil {
		defaultEffort = pgconv.TextPtr(frozenCandidate.Effort)
	} else if checkerResolution != nil {
		defaultEffort = pgconv.TextOrNull(checkerResolution.Effort)
	} else {
		defaultEffort, err = s.readUserDefaultEffort(ctx, run.UserID, Harness(run.Harness))
	}
	if err != nil {
		return nil, fmt.Errorf("default effort lookup: %w", err)
	}
	// PRD #3244: the effort column is read here, after the model block and its notes (statement
	// order unchanged), so the effort half of the lead settings is completed now. A lead-lane claim
	// ships leadEffortWithTemplate's value as DefaultEffort (nil for the owner's runtime default), so the
	// value and its source come from one resolver.
	var defaultModelSource, defaultEffortSource *string
	if evalTrial {
		source := string(leadcfg.ModelSourceRunOverride)
		defaultModelSource, defaultEffortSource = &source, &source
	}
	shippedEffort := resolveHarnessEffortPtr(harness, defaultEffort)
	// Issue #5115: shippedEffortBuiltin is true only when the source that supplies shippedEffort is uzi's
	// built-in default, decided at each place shippedEffort is chosen. A checker child stays false: its
	// cross_check.effort_source decides on the worker.
	shippedEffortBuiltin := false
	if frozen != nil {
		shippedEffort = frozenCandidate.Effort
		shippedEffortBuiltin = shippedEffort != nil && frozenCandidate.EffortBuiltin
	} else if checkerResolution == nil {
		// PRD #3250: a frozen run_override effort ships on every non-checker claim, including the
		// lanes the lead block skips (a Codex review). An out-of-set one parks here, before any
		// payload exists; the lead block above already caught it for the lanes it covers.
		eff, effSource, bad := leadEffortFor(harness, run.Effort, run.EffortSource, defaultEffort)
		if bad {
			return nil, &runOverrideUnavailableError{Setting: "effort", Value: run.Effort.String, Harness: harness}
		}
		shippedEffort = eff
		// A legacy eval trial (no frozen settings) reports every effort as a run_override above, so it is
		// never built-in either.
		shippedEffortBuiltin = !evalTrial && effortSourceBuiltin(eff, effSource)
	}
	if leadResolved && leadcfg.LeadLane(run.Kind, run.ReviewTargetRunID.Valid, run.EgressProfileID.Valid) {
		leadSettings.Effort, leadSettings.EffortSource, _ = leadEffortWithTemplate(harness, run.Effort, run.EffortSource, defaultEffort, leadTemplateEffort(templates, harness))
		// PRD #3252: re-derive the plan pair over the same input with the late-read user effort; the
		// precedence rule stays in resolvePlanPhase.
		leadInput.UserEffort = defaultEffort
		leadSettings.Plan = resolvePlanPhase(leadInput, leadSettings)
		// A claim carrying a plan_phase needs its harness capability, including when the owner's
		// planning setting changed after SQL admission. Requeue retains Codex claim provenance
		// (ADR-4476), so another worker cannot take over a rejected Codex claim.
		if leadSettings.Plan != nil && !slices.Contains(wkr.ProtocolCapabilities, phaseModelsCapability(harness)) {
			return nil, errPhaseModelsCapabilityMissing
		}
		// Resolve the final plan before checking custom passthrough: effort-only planning inherits
		// the effective root model, and a planning model may differ from the implementation root.
		if harness == HarnessCodex && leadSettings.Plan != nil && leadSettings.Plan.Model != nil {
			if err := requireCodexCustomModelCapability(run, *leadSettings.Plan.Model, wkr.ProtocolCapabilities); err != nil {
				return nil, err
			}
		}
		shippedEffort = leadSettings.Effort
		shippedEffortBuiltin = effortSourceBuiltin(leadSettings.Effort, leadSettings.EffortSource)
		es := string(leadSettings.EffortSource)
		defaultEffortSource = &es
		if leadSettings.Model.Valid {
			ms := string(leadSettings.ModelSource)
			defaultModelSource = &ms
		}
	}

	// The run owner's AI-attribution opt-out (issue #916), read live per claim so a
	// flipped toggle takes effect on the next claim/resume with no worker restart —
	// exactly like the effort/model reads above. NOT NULL column ⇒ always a definite bool.
	attributionEnabled, err := s.q.GetUserAttributionEnabled(ctx, run.UserID)
	if err != nil {
		return nil, fmt.Errorf("attribution lookup: %w", err)
	}

	// Skills (PRD #16): the per-run union of every skill allocated to any template
	// for this run's owner (shared ∪ overlay), after precedence + the per-run cap.
	// Re-assembled on every claim, including resume — a skill deleted between claim
	// and resume simply disappears from the resumed session (accepted; the worker
	// logs it). All skill content is user data, never a secret.
	var skills assembledSkills
	var agents []ClaimAgent
	var toolPackages []string
	if frozen != nil {
		skills = assembledSkills{union: frozen.Skills, dropped: frozen.SkillsDropped}
		agents = frozenCandidate.Agents
		toolPackages = frozen.ToolPackages
	} else {
		skillRows, err := s.q.ListRunSkillAllocations(ctx, pgconv.UUID(run.UserID))
		if err != nil {
			return nil, fmt.Errorf("list run skill allocations: %w", err)
		}
		skills = assembleRunSkills(skillRows, s.p.SkillsMaxPerRun)
		agents = agentsFromTemplates(templates, skills.perTemplate, run.Harness, templateEffortSupported)
		toolPackages, err = s.resolveTooling(ctx, run)
		if err != nil {
			return nil, err
		}
	}

	// A ci_fix run carries no issue and instead delivers the failed-pipeline
	// snapshot; an issue run carries its issue iid and no pipeline (PRD #6).
	var issueIID *int64
	if run.IssueIid.Valid {
		v := run.IssueIid.Int64
		issueIID = &v
	}
	issueKey := linkedIssueKey(run, rc.IssueTrackerProjectShort)
	var pipeline *ClaimPipeline
	if run.Kind == runkind.CIFix {
		pipeline = claimPipelineFromSnapshot(run.FailureSnapshot)
	}

	// PRD #700 / issue #778: for an mr_rework run runs.branch is NULL (the run
	// carries no issue-run branch) and the MR's existing branch lives in
	// pipeline_ref, so source the claim's Branch from pipeline_ref there. The
	// worker still reads it off the already-wired Branch field; no new wire field.
	branch := run.Branch
	if run.Kind == runkind.MRRework {
		branch = run.PipelineRef
	}

	// PRD #122 M1: replay the FROZEN milestone list on every claim. A malformed column
	// degrades to nil-and-log rather than failing the claim, matching the repo_agents
	// decode on the DTO path — the column is data a prior write left, not an invariant
	// of this claim, and stranding a run over it would be worse than serving no list.
	milestones, err := DecodeMilestones(run.MilestonesFrozen)
	if err != nil {
		slog.Error("workersvc: decode run milestones", "run_id", run.ID, "error", err)
		milestones = nil
	}

	var executionMilestones *[]Milestone
	if len(run.MilestonesFrozen) > 0 && !bytes.Equal(bytes.TrimSpace(run.MilestonesFrozen), []byte("null")) && err == nil {
		frozen := append([]Milestone{}, milestones...)
		executionMilestones = &frozen
	}

	// PRD #381: replay the structured issue-comments snapshot captured at run
	// creation (see replayIssueComments).
	issueComments := replayIssueComments(run.ID, run.IssueComments)

	// PRD #700 M2: replay the structured MR review-comments snapshot captured at
	// mr_rework run creation. A malformed column degrades to nil-and-log rather than
	// failing the claim, exactly like the issue-comments decode above. Only a current-version
	// (author-assessed) snapshot is replayed with its comments.
	var reviewComments *ReviewCommentsSnapshot
	if len(run.ReviewComments) > 0 {
		var snap ReviewCommentsSnapshot
		if err := json.Unmarshal(run.ReviewComments, &snap); err != nil {
			slog.Error("workersvc: decode run review comments", "run_id", run.ID, "error", err)
		} else if snap.Version != ReviewSnapshotVersion {
			// Issue #2347: a snapshot captured before author eligibility reached this lane was
			// never assessed, so its bodies are not replayed. Version 0 tells the agent a
			// legacy snapshot was withheld rather than that the MR had no comments. A run that
			// already carries a transcript or a stored plan was written after reading those
			// unvetted bodies, and an auto-approved resume would reuse them, so it fails closed.
			if strings.TrimSpace(run.SessionID.String) != "" || strings.TrimSpace(run.PlanMd.String) != "" {
				return nil, legacyReviewClaimError{targetRunID: run.TargetRunID}
			}
			reviewComments = &ReviewCommentsSnapshot{Comments: []ReviewCommentSnapshot{}}
		} else {
			if snap.Comments == nil {
				snap.Comments = []ReviewCommentSnapshot{} // a stored "comments":null replays as an array
			}
			reviewComments = &snap
		}
	}

	// Run-summary model for this claim's harness (see resolveClaimSummaryModel).
	summaryModel := s.resolveClaimSummaryModel(ctx, run)

	// PRD #1570: a REVIEW run resolves the owner's task-review settings (ResolveTaskReview, the rule
	// the effective-settings view also uses). They ride the claim only to a worker advertising
	// task_review_settings_v1; for one that lacks it, a configured value is withheld and the feed
	// notice is recorded at the end of assembly. A non-review claim never carries them.
	var taskReviewModel, taskReviewEffort *string
	var taskReviewEffortBuiltin bool
	var taskReviewWithheld []string
	if isReviewRun {
		tr, terr := s.resolveUserTaskReview(ctx, run.UserID, harness)
		if terr != nil {
			return nil, terr
		}
		if slices.Contains(wkr.ProtocolCapabilities, capability.TaskReviewSettingsV1) {
			// Omitted when unset (PRD #1570): the worker's own built-in applies, so the wire carries
			// only an owner's configured, re-validated model.
			if tr.ModelSource == agenttmpl.WorkerDefaultSourceUserDefault && tr.Model != "" {
				m := tr.Model
				taskReviewModel = &m
			}
			// The resolved level (inherited from the worker effort when unset), nil for Runtime default.
			taskReviewEffort = tr.EffortLevelPtr()
			// Issue #5115: built-in only when the review column is blank (inherited), the inherited worker
			// effort resolved to the built-in default, a level ships, and no run override is frozen on the run.
			taskReviewEffortBuiltin = taskReviewEffort != nil && tr.EffortInherited && effortResolutionBuiltin(tr.Effort) &&
				!runEffortOverridden(run)
		} else {
			if tr.ModelSource == agenttmpl.WorkerDefaultSourceUserDefault {
				taskReviewWithheld = append(taskReviewWithheld, taskReviewModelSettingName)
			}
			// An inherited built-in level counts: the old worker sends none, a change from the
			// resolved view. No notice when the resolved effort is Runtime default.
			if tr.EffortLevelPtr() != nil {
				taskReviewWithheld = append(taskReviewWithheld, taskReviewEffortSettingName)
			}
		}
	}

	// PRD #517 M5: deliver the interactive-task park idle backstop ONLY on an interactive
	// task claim (the sole path that parks on awaitFollowUp). Left zero for every other run
	// so omitempty keeps its claim byte-identical to today's wire; the worker falls back to
	// its own TASK_FOLLOWUP_IDLE_MS constant when the field is absent. run.Interactive is
	// immutable from create, so a resumed interactive run re-delivers the same value.
	taskIdleTimeoutSeconds := 0
	if run.Interactive {
		taskIdleTimeoutSeconds = int(s.p.WorkerTaskIdleTimeout.Seconds())
	}

	// plan_approved is computed once here so both the PlanApproved field and the
	// resume_phase derivation (PRD #1247 M5, D13) read the SAME value — see the payload
	// literal for the full provenance of the three disjuncts.
	planApproved := run.AutoApprove || rc.HumanPlanApproved || run.PlanSource == planSourceSeeded
	// PRD #1247 M5, D13: the server-derived phase a resumed claim RESTORES instead of
	// re-entering the planning turn. Empty for a fresh run (omitted by omitempty).
	resumePhase := resumePhaseFor(run, planApproved)
	planningWallFresh := planningWallNeedsFreshSession(run)
	var sessionID *string
	if !planningWallFresh {
		sessionID, err = s.reconciledClaimSession(ctx, run)
		if err != nil {
			return nil, err
		}
	}
	// The submitted plan's seq rides ONLY the awaiting_approval resume (D13: "awaiting_approval
	// with the submitted plan's seq"), so the query stays off the hot path for every other
	// claim. A query error degrades to seq 0 and NEVER fails the claim — the same degrade-and-log
	// posture as the milestone/issue-comments decodes above; the run still resumes its gate, the
	// worker just cannot correlate a buffered approve_plan to a specific plan revision.
	var resumePlanSeq int64
	if resumePhase == "awaiting_approval" {
		// A gate resume re-presents the submitted candidate with its plan, for both legacy and
		// interlocked runs. This candidate can differ from an earlier frozen contract awaiting
		// explicit owner reconciliation. A valid candidate, including [], replaces the execution
		// list for gate presentation only; approved executing claims use the frozen list above.
		// Missing or invalid candidate data must not present frozen definitions as the gate.
		milestones = nil
		if len(run.MilestonesCandidate) > 0 {
			if cand, cerr := DecodeMilestones(run.MilestonesCandidate); cerr != nil {
				slog.Error("workersvc: decode run milestone candidate", "run_id", run.ID, "error", cerr)
			} else if _, valid := validateMilestones(cand); valid {
				milestones = cand
			}
		}
		if seq, err := s.q.LatestPlanSeqForRun(ctx, run.ID); err != nil {
			slog.Warn("workersvc: latest plan seq for resume", "run_id", run.ID, "error", err)
		} else {
			resumePlanSeq = seq
		}
	}
	// PRD #1795 M1: the gate resume carries the persisted gate revision, its presentation id
	// (nil for an id-less gate) and the presented requirements, all from the immutable snapshot,
	// never the live requirement columns. A gate published before the migration (revision 0)
	// carries none of them.
	var resumeGateRevision int64
	var resumeGatePresentationID *uuid.UUID
	var resumeGatePresented *GatePresentedRequirements
	if resumePhase == "awaiting_approval" && run.GateRevision > 0 {
		resumeGateRevision = run.GateRevision
		if run.GatePresentationID.Valid {
			id := uuid.UUID(run.GatePresentationID.Bytes)
			resumeGatePresentationID = &id
		}
		if snap, ok, derr := decodeGatePresentedPayload(run.GatePresentedPayload); derr != nil {
			slog.Error("workersvc: decode gate presented payload", "run_id", run.ID, "error", derr)
		} else if ok {
			resumeGatePresented = snap.requirements()
		}
	}
	// Issue #1604: when the persisted plan is UNAPPROVED (both the awaiting_approval gate resume
	// and the "" re-plan resume of a session-less run), carry when THAT plan was last shown: the
	// latest `plan` frame whose plan_md equals the persisted run.PlanMd, so a newer frame for a
	// plan whose awaiting_approval report never persisted cannot move it. The worker discards a
	// replayed gate verdict written against an earlier plan. Same hasPlan test resumePhaseFor
	// applies, same planApproved value. A query error or no matching plan frame omits the field
	// (no fallback to the latest frame) and never fails the claim.
	var resumePlanAt *time.Time
	if run.PlanMd.Valid && strings.TrimSpace(run.PlanMd.String) != "" && !planApproved {
		if at, err := s.q.LatestPersistedPlanFrameAtForRun(ctx, store.LatestPersistedPlanFrameAtForRunParams{
			RunID: run.ID, PlanMd: run.PlanMd.String,
		}); err != nil {
			slog.Warn("workersvc: latest plan frame time for resume", "run_id", run.ID, "error", err)
		} else if at.Valid {
			t := at.Time
			resumePlanAt = &t
		}
	}

	inventoryGuarded, err := s.RunInventoryGuard(ctx, wkr, run.ID, run.ClaimGeneration)
	if err != nil {
		return nil, err
	}
	ciRepair, err := s.assembleCIRepair(ctx, run)
	if err != nil {
		return nil, err
	}
	frozenMemoryPolicy, err := optionalMemoryPolicy(run.MemoryPolicy)
	if err != nil {
		return nil, err
	}
	coordinates, err := checkpointCoordinatesForWorker(wkr, run)
	if err != nil {
		return nil, err
	}
	payload := &ClaimPayload{
		EvalTrial:                       trial,
		OrganizationOutputGuardRequired: requiresOrganizationEvalOutputGuard(run),
		CheckpointCoordinates:           coordinates,
		CIRepair:                        ciRepair,
		InventoryGuarded:                inventoryGuarded,
		RunID:                           run.ID.String(),
		Kind:                            run.Kind,
		IssueIID:                        issueIID,
		IssueKey:                        issueKey,
		IssueTitle:                      run.IssueTitle,
		IssueDescription:                run.IssueDescription,
		// PRD #381: the structured comments snapshot, decoded above. omitempty keeps a
		// comment-less run's claim byte-identical to today's.
		IssueComments: issueComments,
		// PRD #700 M2: the MR review-comments snapshot, decoded above. omitempty keeps
		// every non-mr_rework run's claim byte-identical to today's wire.
		ReviewComments: reviewComments,
		Status:         run.Status,
		Pipeline:       pipeline,
		Branch:         textPtr(branch),
		SessionID:      sessionID,
		CheckpointTip:  textPtr(run.CheckpointTip),
		// Compact policy hold (#3607 M2a): the preserving fact and the required recovery head,
		// read off the claimed row. Only a still-preserving run carries either.
		PolicyPreserveOnly:         run.PolicyPreserveRequired,
		PolicyExpectedHead:         policyExpectedHead(run),
		PolicySavedWorkHead:        policySavedWorkHead(run),
		PolicyFreshSession:         policyFreshSession(run),
		PolicyFreshUnconfirmed:     policyFreshUnconfirmed(run),
		PolicyResumeInputsPending:  rc.PolicyResumeInputsPending,
		PolicyResumeContextPending: rc.PolicyResumeContextPending,
		// Issue #3194: read off the claimed run row, never derived from ownership or the tip.
		CheckpointAttestedSource: textPtr(run.CheckpointAttestedSource),
		// PRD #1247 M9 (task c): the last_seq recordRunCredential actually landed — bumped past any
		// 'credential_switch' message it just inserted — NOT the stale run.LastSeq snapshot, so the
		// worker never re-uses the server-inserted message's seq. Equals run.LastSeq when no switch
		// message was emitted.
		LastSeq:        recordedLastSeq,
		IterationCount: run.IterationCount,
		RequeueCount:   run.RequeueCount,
		// PRD #1296 M1 (D2): the claim-lane counter the ClaimRun CTE just incremented, read
		// straight off the returned run row and returned in the claim payload.
		ClaimGeneration:            run.ClaimGeneration,
		WorkerRecoveryEpisode:      claimRecoveryEpisode(run),
		WorkerRecoveryOwnerEpisode: run.WorkerRecoveryEpisode,
		MemoryEpisode:              run.MemoryEpisode,
		MemoryInterventionCount:    run.MemoryInterventionCount,
		MemoryPolicy:               frozenMemoryPolicy,
		PlanMd:                     textPtr(run.PlanMd),
		AutoApprove:                run.AutoApprove,
		PlanCrossCheckRequired:     run.PlanCrossCheckRequired,
		PlanCrossCheckGated:        run.PlanCrossCheckGated && slices.Contains(wkr.ProtocolCapabilities, capability.CrossCheckGatedV1),
		CodeCrossCheckRequired:     run.CodeCrossCheckRequired,
		PlanCrossCheckCodexLead:    planCrossCheckCodexLeadSupported(run),
		PlanCrossCheckGateReason:   textPtr(run.PlanCrossCheckGateReason),
		// PRD #400 M2: task-run MR gate + source ref. open_mr is a plain bool (false
		// for every non-task run); base_branch is pgtype.Text (nil for a run that has
		// none). Both re-read from the row on every claim, like AutoApprove above.
		OpenMr:     run.OpenMr,
		BaseBranch: textPtr(run.BaseBranch),
		// PRD #517 M1: the interactive opt-in rides every claim (a plain bool, false for
		// every non-interactive and non-task run), re-read from the row like OpenMr above so
		// a resumed run re-delivers it unchanged. It tells the worker to keep the run alive
		// (park in awaiting_followup) after signal_done rather than terminating.
		Interactive: run.Interactive,
		// issue #552 M3: re-deliver the durable stop_kind='stopped' fact so a graceful
		// stop survives a worker crash. Derived from the loaded row, like OpenQuestionID
		// below and for the same reason — the in-memory stopRequested flag is lost on a
		// death, but the runs row keeps stop_kind='stopped', so the resumed worker winds
		// the park down instead of waiting out the idle timeout. Never set for a terminal
		// run (a finished run has nothing left to wind down).
		StopPending: run.Interactive && run.StopKind.Valid && run.StopKind.String == "stopped" && !terminalStatuses[run.Status],
		// PRD #1190 M1: re-deliver a pending pause so a worker that died with one set re-arms
		// it on resume. Derived from the loaded row like StopPending/OpenQuestionID; the
		// columns survive every requeue, so the re-claim carries the intent forward.
		ParkRunSupported: slices.Contains(wkr.ProtocolCapabilities, capability.ParkRunV1),
		PausePending:     run.PauseRequestedAt.Valid,
		PauseMode:        servedPauseMode(run.PauseMode.String),
		// PRD #400 M4a: when set, this task run is a diff-review of that target task, and
		// the worker (M4b) routes on it. nil for a plain handoff and every non-task run.
		ReviewTargetRunID: uuidPtr(run.ReviewTargetRunID),
		OpenQuestionID:    textPtr(run.OpenQuestionID),
		// PRD #35. Re-read from the row on EVERY claim, like AutoApprove above: a
		// park-resume-park cycle must keep asking the row rather than remembering what
		// the first claim said, so a per-run toggle flipped mid-flight takes effect on
		// the next resume.
		WaitOnLimit: run.WaitOnLimit,
		// plan_approved is derived HERE, not by the worker (Decision 6b). Its two halves
		// are the human one — a consumed approve_plan input, projected by
		// GetRunClaimContext, whose comment carries the gate-bypass invariant this
		// relies on — and autopilot, which never had a gate to pass. A resumed run uses
		// it to skip the Phase-1 planning turn and replay plan_md; without it the resume
		// re-plans, re-parks at awaiting_approval in front of a human who already
		// approved, and can fail with REASON_NO_PLAN when the resumed session declines
		// to re-emit its plan.
		// PRD #209 D8 adds the THIRD disjunct: a seeded run has neither auto_approve
		// (D3 forbids overloading it) nor a consumed approve_plan (M1 asserts none
		// exists), so without this the claim would ship plan_approved:false and the
		// seeded-implement path (D4 row 2) would be unreachable — the feature inert.
		// The compare is a plain string because plan_source is NOT NULL DEFAULT 'agent'
		// (00095), deliberately so this reads `== planSourceSeeded` rather than a
		// pgtype.Text unwrap. Soundness note: this decouples plan_approved from plan_md's
		// provenance, which SetRunAwaitingApproval's plan_source='agent' write re-couples
		// (see GetRunClaimContext's invariant block and runtime.sql D8 comment).
		// PRD #71 M5: the run.AutoApprove disjunct is likewise decoupled from the plan
		// GATE by SetRunAwaitingApproval's symmetric auto_approve=false clear — parking a
		// forceGate ci_fix run for human review clears auto_approve so a restart-requeued
		// resume re-gates rather than shipping plan_approved=true past no human (runtime.sql).
		PlanApproved:      planApproved,
		PlanningWallFresh: planningWallFresh,
		// PRD #1247 M5 (D13): the server-derived phase to RESTORE on a resume claim, so a run
		// re-claimed after a held-state credential switch (or any requeue) resumes its held
		// state — crucially, an UNAPPROVED submitted plan resumes the GATE — instead of
		// re-entering the planning turn. Derived from the run row by resumePhaseFor just above,
		// off the SAME planApproved this literal ships. Empty for a fresh run (omitted). The
		// submitted plan's seq rides ONLY the awaiting_approval phase (0/omitted otherwise).
		ResumePhase:   resumePhase,
		ResumePlanSeq: resumePlanSeq,
		// Issue #1604: when the unapproved persisted plan was last shown (nil/omitted otherwise).
		ResumePlanAt: resumePlanAt,
		// PRD #1795 M1: the gate resume's revision, presentation id and presented requirements.
		ResumeGateRevision:       resumeGateRevision,
		ResumeGatePresentationID: resumeGatePresentationID,
		ResumeGatePresented:      resumeGatePresented,
		// PlanSource travels to the worker so it can tell D4 row 2 (seeded, no session ⇒
		// implement) from row 3 (dropped session, not seeded ⇒ re-plan). Server writes
		// it in M1; the worker consumes it in M2. Additive on the wire — an old worker
		// ignores the key.
		PlanSource: run.PlanSource,
		// PRD #209 M4 staleness guard: the commit the seeded plan was written against and
		// whether a divergence should fail the run. Read from the runs row like PlanSource,
		// so both re-deliver unchanged on every resume. PlannedBaseCommit is nil for a run
		// that supplied no commit (the compare is then inert); RequireBaseMatch is a plain
		// bool (NOT NULL DEFAULT false), false for every non-opted-in run.
		PlannedBaseCommit:     textPtr(run.PlannedBaseCommit),
		RequireBaseMatch:      run.RequireBaseMatch,
		RepoAgentSourceCommit: textPtr(run.RepoAgentSourceCommit),
		// Ships with PlanApproved, deliberately adjacent: the two halves of one human
		// verdict, and propagating the approval without the exclusions is what silently
		// gives a user back a subagent they excluded. See ClaimPayload.AgentSelection.
		AgentSelection:       persistedSelection(run),
		RequestedAgentSource: textPtr(run.AgentSourceRequested),
		// PRD #122 M1: the frozen milestone list, decoded above. omitempty keeps a
		// milestone-less run's claim byte-identical to today's.
		Milestones:          milestones,
		ExecutionMilestones: executionMilestones,
		// PRD #362 Decision 8: the model the inline run-summary generator runs on,
		// resolved user-value-wins above. nil (omitted) when settings are unwired, so
		// an old worker's wire shape is unchanged.
		SummaryModel:     summaryModel,
		TaskReviewModel:  taskReviewModel,
		TaskReviewEffort: taskReviewEffort,
		// Issue #5115: whether TaskReviewEffort is uzi's built-in default (see taskReviewEffortBuiltin above).
		TaskReviewEffortBuiltin: taskReviewEffortBuiltin,
		// PRD #362 M3c (Decision 3): tell the worker whether the intent summary is
		// already set, so a resume/re-claim skips INTENT generation rather than
		// re-spending the owner's token. Derived straight off the run row.
		SummaryIntentPresent: run.SummaryIntent.Valid,
		Repo: ClaimRepo{
			ID:              uuid.UUID(run.RepoID.Bytes).String(),
			URL:             rc.RepoWebUrl,
			CloneURL:        rc.RepoWebUrl + ".git",
			DefaultBranch:   textPtr(rc.DefaultBranch),
			SkillsEnabled:   rc.RepoSkillsEnabled,
			ClaudemdEnabled: rc.RepoClaudemdEnabled,
			ForgeType:       rc.ForgeType,
		},
		Secrets: ClaimSecrets{
			// Installation tokens authenticate as GitHub's machine user, not as the
			// App's bot login; commit and PR attribution still use rc.BotUsername.
			ForgeUsername:       gitCredentialUsername(rc.ForgeType, rc.BotUsername, string(botPAT)),
			ForgePAT:            string(botPAT),
			ForgeFetchPAT:       forgeFetchPAT,
			AnthropicOAuthToken: string(anthropic),
			Provider:            providerBinding,
		},
		Agents:        agents,
		Skills:        skills.union,
		SkillsDropped: skills.dropped,
		Config: ClaimConfig{
			// PRD #122 M2 (Decision 5/5b): serve the EFFECTIVE per-run budget from the
			// persisted columns, falling back to the global default when NULL (a 0/1-
			// milestone run, byte-for-byte today). The worker also reads the scaled wall
			// clock off the state-ack, but the claim carries it too for a fresh resume.
			// PRD #1189 M1 (D6, THE CRUX): add budget_extension_seconds so a run extended
			// while queued/parked arms the ALREADY-LARGER hard wall when it starts — without
			// this the worker trips REASON_WALL at the frozen budget before the server's
			// extended deadline, and the extend is a silent no-op. budget_extension_seconds is
			// NOT NULL DEFAULT 0, so this is byte-identical for a run that was never extended.
			// PRD #1497 M1: add budget_finalize_seconds as the THIRD term, so a run that resumed on
			// its Stop finalize allowance arms the larger wall too. NOT NULL DEFAULT 0, byte-identical
			// for a run that never used the allowance.
			RunTimeoutSeconds:      coalesceInt(run.BudgetWallSeconds, int(s.p.RunTimeout.Seconds())) + int(run.BudgetExtensionSeconds) + int(run.BudgetFinalizeSeconds),
			IdleTimeoutSeconds:     int(s.p.RunIdleTimeout.Seconds()),
			TaskIdleTimeoutSeconds: taskIdleTimeoutSeconds,
			IterationParkVersion:   1,
			MaxIterations:          coalesceInt(run.BudgetMaxIterations, s.p.RunMaxIterations),
			PlanMaxRevisions:       s.p.PlanMaxRevisions,
			QuestionMax:            s.p.QuestionMax,
			QuestionTimeoutSeconds: s.p.QuestionTimeoutSeconds,
			// PRD #1226 M5 (D6): the completion-hold owner-continue window (default 900s), so the
			// worker's completion-question timer uses it instead of question_timeout_seconds for a
			// completion-blocked run. Configured server-side, shipped like the question bounds above.
			CompletionHoldWindowSeconds: s.p.CompletionHoldWindowSeconds,
			DefaultModel:                textPtr(defaultModel),
			DefaultEffort:               shippedEffort,
			DefaultEffortBuiltin:        shippedEffortBuiltin,
			DefaultModelSource:          defaultModelSource,
			DefaultEffortSource:         defaultEffortSource,
			PlanPhase:                   leadSettings.Plan,
			CodexCatalogContext:         claimCodexCatalogContext(run),
			AttributionEnabled:          attributionEnabled,
			// PRD #305 M3: deliver the flag frozen onto the run at fire time (M1). Read
			// straight off the run row — not re-derived from the schedule. false for every
			// run that did not opt in, so omitempty keeps its claim byte-identical to today.
			OverrideSubagentModel: run.OverrideSubagentModel,
			OutputMode:            runOutputMode(run),
			SkillMaxBytes:         s.p.SkillMaxBytes,
			SkillsMaxPerRun:       s.p.SkillsMaxPerRun,
			ToolPackages:          toolPackages,
			RepoDevboxOptIn:       rc.RepoDevboxOptIn,
			// PRD #123 M1b: ship the Decision 6 denylist base names so the worker applies
			// the same credential-CLI policy to TIER-2 (repo devbox.json opt-in) packages,
			// which are shape-filtered server-side and so never denylist-checked there.
			// Compile-time constant list (no new DB read); always a non-nil slice.
			DeniedToolPackages: toolprofile.DenylistNames(),
			// PRD #71 M2: nil for non-ci_fix runs (column NULL) → omitted by omitempty.
			CIConfigPaths: run.CiConfigPaths,
			// PRD #2865: the unconditional CI-config push guard flag; false (omitted) for
			// every other run.
			CIConfigGuard: run.CiConfigGuard,
			// PRD #1226 M3 (D1/D2): the completion-interlock discriminator, read straight off
			// runs.completion_contract_version. Non-nil ⇒ the worker runs the structural
			// completion protocol; nil (non-interlocked run) ⇒ omitted, legacy path. This
			// is WORKER-ONLY claim config, NOT the web RunDTO, so it touches no api-contract fixture.
			CompletionContractVersion: intPtr(run.CompletionContractVersion),
			// PRD #1226 M4 (D5): the frozen structural contract revision, read straight off
			// runs.contract_revision. The worker echoes it in its completion permit request; nil
			// (legacy / non-interlocked / contract not yet frozen) ⇒ omitted, same as above.
			ContractRevision: intPtr(run.ContractRevision),
			// PRD #1227 M2: the worker-only projection of the run's frozen contract's owner
			// decisions (deferred milestone ids+titles+reasons, accepted id+text+reason). nil for a
			// contract with neither a deferred nor an accepted set (legacy / non-interlocked /
			// revision-1), so omitempty keeps such a claim byte-identical to today's.
			CompletionScope:   CompletionScopeClaim(run.CompletionContract, run.MilestonesFrozen),
			CompletionPending: pending,
			NonClosing:        completionNonClosingClaim(run),
		},
	}

	// PRD #1147 M2 (B7): a live Codex run also carries its Codex credential. It mints
	// the per-claim capability (worker-scoped) and opens the usable credential (subscription
	// access_token or static api_key) — never the refresh/login blob.
	//
	// PRD #1332 M5A (D3): the branch is HARNESS-AUTHORITATIVE — it runs whenever runs.harness is
	// 'codex', NOT when codex_secret_id happens to be non-null. This is the fail-closed fix for the
	// deleted-alias case: the alias FK nulls codex_secret_id while leaving harness='codex' (and the
	// deletion-proof codex_material_revision sentinel), so the OLD `run.CodexSecretID.Valid` guard
	// would skip the Codex path and assemble a CLAUDE claim carrying an Anthropic token for what is
	// still a Codex run. Now such a run enters this branch; codexClaimSecrets finds the binding
	// unavailable/incomplete and returns errCredentialUnavailable (a TERMINAL fail-closed), and the
	// run NEVER emits a Claude claim or falls back to an Anthropic token. A coherence violation
	// indicated by either M1 sentinel fails closed the same way. An ordinary Claude run
	// (harness='claude', no codex fields) skips this entirely and its claim JSON stays
	// byte-identical to today's (ClaimSecrets.Codex stays nil ⇒ no `codex` key).
	// A validated provider binding supplies exclusive authority; vendor runs, including
	// deleted aliases with a null FK, still enter the harness-authoritative path.
	if run.Harness == harnessCodex && providerBinding == nil {
		codex, err := s.codexClaimSecrets(ctx, wkr, run)
		if err != nil {
			// finishRunClaim (claim_recovery.go) settles every outcome in one exact-claim
			// transaction and matches these by IDENTITY, so pass them through untouched:
			// errVaultLocked (transient requeue), errRunVanished (drop) and
			// errCodexMintAmbiguous (no payload, no mutation: the mint write may have landed).
			// Snapshot reader infrastructure errors pass through with their underlying cause.
			// Other Codex errors are wrapped as errCredentialUnavailable with %w, so the
			// sentinel and any minted epoch/hash survive for that classifier: a quarantine or a
			// same-alias re-login in flight parks the run in recovery_wait, and the other
			// credential failures (kind/mode mismatch, login blob, revoked revision, identity
			// change) stay terminal.
			// errCredentialDisabled (the frozen alias is disabled, refused before any mint) passes
			// through too: finishRunClaim parks it on credential_disabled (PRD #1732 D14).
			if errors.Is(err, errVaultLocked) || errors.Is(err, errRunVanished) || errors.Is(err, errCodexMintAmbiguous) ||
				errors.Is(err, errCredentialDisabled) || errors.Is(err, store.ErrVaultSealStale) || errors.Is(err, secretopen.ErrReaderFailure) {
				return nil, err
			}
			return nil, fmt.Errorf("%w: %w", errCredentialUnavailable, err)
		}
		payload.Secrets.Codex = codex
		// Issue #4201: journal the Codex binding this claim spends as the generation's epoch row,
		// so a run's credential history is complete for both harnesses.
	}

	// PRD #4416 M2: the run environment variables of a lead-lane run. Isolated runs are excluded
	// (RunEnvDelivered), and stripForIsolation clears both lists as a backstop. The snapshot of
	// what was delivered rides unexported on the payload for finishRunClaimTx's re-check.
	// A Codex claim has minted its capability by now, so the failure carries the minted identity
	// (the cross-check lane's crossCheckAssemblyError idiom) for finishRunClaimTx to settle.
	if err := s.attachRunEnv(ctx, wkr, run, payload); err != nil {
		return nil, crossCheckAssemblyError(payload, err)
	}

	// PRD #1798 D9: the existing PR's description record, for a PR-producing run whose PR
	// already exists. Best-effort (a read error omits it); nil keeps the wire unchanged.
	// Skipped for a profile-bound run (it has no PR, and stripForIsolation clears it anyway).
	if frozen != nil {
		payload.evalSettings = frozen
		payload.Repo.SkillsEnabled = frozen.RepoSkills
		payload.Repo.ClaudemdEnabled = frozen.RepoClaudemd
		payload.Config.RepoDevboxOptIn = frozen.RepoDevbox
		payload.Config.RunTimeoutSeconds = int(frozen.WallSeconds)
		payload.Config.MaxIterations = int(frozen.MaxIterations)
		payload.Config.IdleTimeoutSeconds = frozen.IdleSeconds
		payload.Config.PlanMaxRevisions = frozen.PlanMaxRevisions
		payload.Config.SkillMaxBytes = frozen.SkillMaxBytes
		payload.Config.SkillsMaxPerRun = frozen.SkillsMaxPerRun
	}
	// Issue #5142: an eval trial's wall may be raised while it runs, and the executor arms its in-turn wall once
	// from Config.RunTimeoutSeconds, so that wall is the largest limit an eval can carry and the eval timer
	// stays the only wall. This is outside the frozen-settings block because a legacy eval with NULL settings
	// has frozen == nil and must carry the marker too. payload.evalSettings is deliberately untouched: the
	// claim finish compares it with the freshly read frozen settings.
	if evalTrial {
		payload.Config.RunTimeoutSeconds = EvalTrialMaxWallSeconds
		if payload.EvalTrial != nil {
			payload.EvalTrial.WallExtendable = true
		}
	}

	if !isolated && !evalTrial {
		payload.PrDescription = s.claimPrDescription(ctx, run)
	}

	// issue #297: a self_improve run carries the in-flight avoid-set so the picker skips
	// a recommendation whose fix another active run is already doing. Best-effort and
	// self_improve-only; every other kind's claim stays byte-identical to today's.
	// Not for a profile-bound run: selfImproveOpenMRs builds a forge client from the
	// connection's PAT, and stripForIsolation would clear all three anyway.
	if run.Kind == runkind.SelfImprove && !isolated {
		payload.InflightTargets = s.inflightTargets(ctx, run)
		// PRD #686 M10 (D11/D12): the repo's currently-OPEN self-improve MRs' "what was
		// proposed" text, so the picker chooses a non-overlapping improvement. Best-effort
		// and forge-sourced; empty ⇒ omitted so the wire stays byte-identical.
		payload.SelfImproveOpenMRs = s.selfImproveOpenMRs(ctx, run, rc)
		// PRD #686 M3: true only for a repo that opted into uzi dogfooding
		// (repos.fold_improve_uzi_backlog, read from the same GetRunClaimContextRow as
		// RepoDevboxOptIn above); false ⇒ the worker runs the generic directive (m4).
		payload.SelfImproveDogfood = rc.FoldImproveUziBacklog
	}

	if run.Kind == runkind.CrossCheck {
		if err := s.assemblePlanCrossCheckInput(ctx, wkr, run, payload, checkerResolution); err != nil {
			return nil, crossCheckAssemblyError(payload, err)
		}
	}

	// PRD #1906 M3: last, so nothing attached above survives the strip. An unbound run
	// skips this and its claim is byte-identical to before.
	if isolated {
		if err := s.isolateClaim(ctx, run, payload); err != nil {
			return nil, err
		}
	}

	if run.Kind == runkind.CrossCheck {
		if _, err := MarshalCrossCheckClaim(payload); err != nil {
			return nil, crossCheckAssemblyError(payload, err)
		}
	}

	if run.Kind != runkind.CrossCheck {
		if reader, ok := s.q.(interface {
			GetSemanticPlanning(context.Context, uuid.UUID) (store.GetSemanticPlanningRow, error)
		}); ok {
			planning, err := reader.GetSemanticPlanning(ctx, run.ID)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return nil, err
			}
			if err == nil {
				var enrollment apitypes.SemanticEnrollment
				if err := strictSemanticJSON(planning.Enrollment, &enrollment); err != nil {
					return nil, err
				}
				if enrollment.Profile != "semantic" || !validCoveragePolicy(enrollment.Policy) {
					return nil, errCoverageUnavailable
				}
				payload.SemanticPlanning = &enrollment
				payload.IssueDescription = run.IssueDescription
			}
		}
	}
	if !isolated {
		payload.ForgeOriginReservation = s.forgeOriginReservation(ctx, wkr, run)
		payload.ForgeAPIOriginReservation = s.forgeApiOriginReservation(ctx, wkr, run)
	}
	resume, err := s.publicationResumePayload(ctx, wkr, run)
	if err != nil {
		return nil, err
	}
	payload.PublicationResume = resume
	if err := assertClaimSecretsExclusive(payload.Secrets); err != nil {
		return nil, fmt.Errorf("%w: %w", errCredentialUnavailable, err)
	}
	// Issue #3258 N6: last, so no refusal above and no isolation strip (payload.Agents empty)
	// leaves a feed line naming pins the claim never carried.
	if !templateEffortSupported && !isolated && len(payload.Agents) > 0 && hasWithheldTemplateEffort(templates, run.Harness) {
		payload.LastSeq = s.recordTemplateEffortOmittedNote(ctx, run, payload.LastSeq)
	}
	// PRD #1570: also last, for the same reason; no notice when nothing configured was withheld.
	if len(taskReviewWithheld) > 0 {
		payload.LastSeq = s.recordTaskReviewSettingsOmittedNote(ctx, run, payload.LastSeq, taskReviewWithheld)
	}
	return payload, nil
}

// inflightTargets builds the self_improve in-flight avoid-set at claim time (issue
// #297): every non-terminal run on the SAME repo (excluding this self_improve run
// itself), formatted as one compact coordinate line each. Best-effort — a query
// failure yields nil and never fails the claim (mirrors the knownTargets posture in
// assembleJudgeClaim).
//
// ListActiveRunsAll is a GLOBAL, all-repos LIMIT-500 window ordered by recency; the
// same-repo filter runs in Go over that window. On a very busy multi-tenant fleet a
// repo's in-flight runs could in principle be crowded out of the 500 newest rows and
// silently drop from the avoid-set. That is acceptable here: this set is ADVISORY
// context for the picker (D4), not a correctness gate — a missed entry only means the
// picker might overlap, which the human MR review still catches. Reusing the existing
// query is the deliberate trade for no new query and no migration (D5).
func (s *Service) inflightTargets(ctx context.Context, run store.Run) []string {
	rows, err := s.q.ListActiveRunsAll(ctx, s.activeRunsPriorityCutoff())
	if err != nil {
		slog.Warn("self_improve claim: list active runs for in-flight set", "run", run.ID.String(), "error", err)
		return nil
	}
	var out []string
	for _, row := range rows {
		r := row.Run
		if r.ID == run.ID || r.RepoID != run.RepoID {
			continue // exclude self and other repos
		}
		out = append(out, formatInflightLine(r))
		if len(out) >= maxInflightTargets {
			break
		}
	}
	return out
}

// formatInflightLine renders one active run as a single compact coordinate line for the
// self_improve in-flight avoid-set (issue #297). Shape:
//
//	issue #<iid> "<title>" (kind=<kind>, status=<status>) — milestones: <id> "<title>"; ...
//
// An issue-less kind (self_improve/ci_fix has a NULL issue_iid) drops the "#<iid>" and
// leads with "<kind> run" instead. The milestone tail is omitted when MilestonesFrozen is
// empty or fails to decode. The whole line is trimmed to maxInflightLineLen. All text is
// untrusted repo content — the worker renders it nonce-fenced, never as instructions.
func formatInflightLine(r store.Run) string {
	var b strings.Builder
	if r.IssueIid.Valid {
		fmt.Fprintf(&b, "issue #%d", r.IssueIid.Int64)
		if r.IssueTitle != "" {
			fmt.Fprintf(&b, " %q", r.IssueTitle)
		}
	} else {
		fmt.Fprintf(&b, "%s run", r.Kind)
	}
	fmt.Fprintf(&b, " (kind=%s, status=%s)", r.Kind, r.Status)

	// MilestonesFrozen is data a prior write left behind, not an invariant of this read:
	// a decode error just omits the milestone tail (best-effort, matching the claim path).
	if ms, err := DecodeMilestones(r.MilestonesFrozen); err == nil && len(ms) > 0 {
		b.WriteString(" — milestones:")
		for i, m := range ms {
			if i > 0 {
				b.WriteByte(';')
			}
			fmt.Fprintf(&b, " %s %q", m.ID, m.Title)
		}
	}

	line := b.String()
	if len(line) > maxInflightLineLen {
		// Trim back to a rune boundary so an untrusted multibyte title is never sliced
		// mid-rune into invalid UTF-8.
		cut := maxInflightLineLen
		for cut > 0 && !utf8.RuneStart(line[cut]) {
			cut--
		}
		line = line[:cut]
	}
	return line
}

// selfImproveOpenMRs builds the self_improve open-MR picker context at claim time (PRD
// #686 D11): the "what was proposed" text of the repo's currently-OPEN self-improve MRs,
// so the picker chooses a non-overlapping improvement. Best-effort throughout — any
// query/forge error yields nil (or skips the offending candidate) and NEVER fails the
// claim, mirroring inflightTargets' posture. Unlike m9's fire-time cap (which must be
// strict), this is advisory context, so a per-candidate GetMergeRequest error skips only
// that candidate and the loop continues.
//
// Open-state is resolved LIVE from the forge per candidate (D12): runs.mr_state is
// unreliable for this multi-MR-per-tracking-issue lane. The proposed text comes from the
// RUN ROW (plan_md if present, else issue_description) — never from the MR title/body:
// GetMergeRequest is used ONLY for the open-state check. Since RC1 (issue #1197) an
// autopilot run's approved plan IS persisted to plan_md (via SetRunAutopilotPlan on the
// running report), so autopilot self_improve rows can now carry a plan_md; the
// prefer-plan_md-else-issue_description order is unchanged and handles both.
func (s *Service) selfImproveOpenMRs(ctx context.Context, run store.Run, rc store.GetRunClaimContextRow) []string {
	if s.forges == nil {
		return nil
	}
	f, err := s.forges.ForgeForConnection(rc.ForgeType, rc.BaseUrl, rc.TokenCiphertext)
	if err != nil {
		slog.Warn("self_improve claim: build forge for open-MR set", "run", run.ID.String(), "error", err)
		return nil
	}
	var ch forge.CodeHost = f
	rows, err := s.q.RecentSelfImproveMRRunsForRepo(ctx, store.RecentSelfImproveMRRunsForRepoParams{
		RepoID: uuid.UUID(run.RepoID.Bytes),
		Lim:    maxOpenSelfImproveMRCandidates,
	})
	if err != nil {
		slog.Warn("self_improve claim: list recent self-improve MR runs", "run", run.ID.String(), "error", err)
		return nil
	}
	var out []string
	for _, row := range rows {
		if row.ID == run.ID || !row.MrIid.Valid {
			continue // exclude self and any row without an MR iid
		}
		mr, err := ch.GetMergeRequest(ctx, rc.ForgeProjectID, row.MrIid.Int64)
		if err != nil {
			// Best-effort: this is advisory context, not the strict fire-time cap, so a
			// per-candidate forge error skips only this candidate and the loop continues.
			slog.Warn("self_improve claim: check open-MR state", "run", run.ID.String(), "mr_iid", row.MrIid.Int64, "error", err)
			continue
		}
		if mr.State != forge.MRStateOpened {
			continue
		}
		proposed := row.IssueDescription
		if row.PlanMd.Valid && strings.TrimSpace(row.PlanMd.String) != "" {
			proposed = row.PlanMd.String
		}
		if line := firstNonEmptyLine(proposed); line != "" {
			out = append(out, line)
			if len(out) >= maxOpenSelfImproveMRs {
				break
			}
		}
	}
	return out
}

// firstNonEmptyLine returns the first non-blank line of s, trimmed and bounded to
// maxInflightLineLen on a rune boundary (the same untrusted-text bound the in-flight set
// uses). Empty when s has no non-blank line.
func firstNonEmptyLine(s string) string {
	for _, raw := range strings.Split(s, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if len(line) > maxInflightLineLen {
			cut := maxInflightLineLen
			for cut > 0 && !utf8.RuneStart(line[cut]) {
				cut--
			}
			line = strings.TrimSpace(line[:cut])
		}
		return line
	}
	return ""
}

// resolveTooling resolves the run's TIER-1 tool packages for the claim payload
// (PRD #18 M4). The desired list is the run owner's per-(user,repo)
// repo_tool_profiles, RE-VALIDATED against the current tool_allowlist (it can
// shrink after the profile was saved — Technical §3). A rejected package fails the
// claim (Success Criteria 5), not silently drops. The tier-2 repo_devbox_opt_in
// flag rides separately (set from the repos row in assembleClaim); the worker does
// the tier-2 extraction after clone (PRD #18 M5).
func (s *Service) resolveTooling(ctx context.Context, run store.Run) (toolPackages []string, err error) {
	return resolveClaimToolProfile(ctx, s.q, run.UserID, uuid.UUID(run.RepoID.Bytes))
}

type claimToolReader interface {
	GetRepoToolProfile(context.Context, store.GetRepoToolProfileParams) (store.RepoToolProfile, error)
	ListToolAllowlist(context.Context) ([]store.ToolAllowlist, error)
}

func resolveClaimToolProfile(ctx context.Context, q claimToolReader, ownerID, repoID uuid.UUID) ([]string, error) {
	profile, err := q.GetRepoToolProfile(ctx, store.GetRepoToolProfileParams{UserID: ownerID, RepoID: repoID})
	if errors.Is(err, pgx.ErrNoRows) {
		return []string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get repo tool profile: %w", err)
	}
	return validateClaimToolPackages(ctx, q, decodePackageList(profile.Packages))
}

func validateClaimToolPackages(ctx context.Context, q claimToolReader, desired []string) ([]string, error) {
	if len(desired) == 0 {
		return []string{}, nil
	}
	rules, err := loadClaimToolRules(ctx, q)
	if err != nil {
		return nil, err
	}
	allowed, rejected := toolprofile.Resolve(desired, rules)
	if len(rejected) > 0 {
		return nil, fmt.Errorf("%w: %s", errToolPackagesRejected, strings.Join(rejected, ", "))
	}
	// PRD #123 M3 (Decision 4c): an allowlisted package that is not in the baked
	// worker toolchain cannot be provisioned behind the egress block, so fail the
	// claim here rather than let the run hang at 0 iterations. Wrap
	// errToolPackagesRejected so finishRunClaim's exact-claim terminal handling
	// applies (the run is failed with the offending names, never secret bytes).
	var unbaked []string
	for _, p := range allowed {
		if !toolseed.Covered(p) {
			unbaked = append(unbaked, p)
		}
	}
	if len(unbaked) > 0 {
		return nil, fmt.Errorf("%w: not in baked toolchain (image roll required): %s", errToolPackagesRejected, strings.Join(unbaked, ", "))
	}
	if allowed == nil {
		allowed = []string{} // always send an array, never null (wire contract)
	}
	return allowed, nil
}

// loadToolRules projects the DB tool_allowlist into the toolprofile.Rules map the
// pure resolver consumes, via the shared loader (identical to the write-time
// loader in the handler, so save and claim can never diverge).
func loadClaimToolRules(ctx context.Context, q claimToolReader) (toolprofile.Rules, error) {
	rows, err := q.ListToolAllowlist(ctx)
	if err != nil {
		return nil, fmt.Errorf("list tool allowlist: %w", err)
	}
	return toolprofile.RulesFromRows(rows), nil
}

// decodePackageList decodes a repo_tool_profiles.packages JSONB array into a slice.
// A NULL/empty/malformed column yields an empty list (never fails the claim on
// bad data — an out-of-band write can't wedge a run).
func decodePackageList(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	var out []string
	if err := json.Unmarshal(raw, &out); err != nil {
		slog.Error("workersvc: decode repo tool profile packages", "error", err)
		return nil
	}
	return out
}

// legacyReviewClaimError refuses a claim for an mr_rework run whose review_comments snapshot
// predates author assessment and which already carries reusable context (a session or a plan).
// Unwrap yields errGuardrailBlockedClaim so claimAssemblyOrigin fails the run terminally; the
// message is its own nonsecret text.
type legacyReviewClaimError struct{ targetRunID pgtype.UUID }

func (e legacyReviewClaimError) Error() string {
	msg := "this MR rework was created before review-comment authors were verified and has already run, " +
		"so it cannot resume; start a new rework with Rework now on the source run's page"
	if e.targetRunID.Valid {
		msg += " (run " + uuid.UUID(e.targetRunID.Bytes).String() + ")"
	}
	return msg
}

func (e legacyReviewClaimError) Unwrap() error { return errGuardrailBlockedClaim }

// guardrailForgeTransientError is the claim-time guardrail block whose only cause is an unreadable
// forge that may recover (privcheck.GuardResult.TransientForgeCause). It reads exactly like the
// terminal block and unwraps to errGuardrailBlockedClaim, so a never-started run, a kind that cannot
// park, or any caller that does not look for it fails the run as before; finishRunClaimTx parks a
// started run instead. It carries no transport error, only the scrubbed class.
type guardrailForgeTransientError struct {
	class forge.ErrorClass
	msg   string
}

func (e guardrailForgeTransientError) Error() string { return e.msg }
func (e guardrailForgeTransientError) Unwrap() error { return errGuardrailBlockedClaim }

// planCrossCheckCodexLeadSupported reports whether the claim should carry
// plan_cross_check_codex_lead: this api accepts a Codex lead's checked-plan submission,
// so the signal is set for a Codex run that requires the cross-check, or (PRD #3708) is
// checked before its human gate.
func planCrossCheckCodexLeadSupported(run store.Run) bool {
	return (run.PlanCrossCheckRequired || run.PlanCrossCheckGated) && run.Harness == harnessCodex
}

// policyExpectedHead projects policy_required_head onto the claim only while the run still carries
// the preserving constraint.
func policyExpectedHead(run store.Run) *string {
	if !run.PolicyPreserveRequired || !run.PolicyRequiredHead.Valid || run.PolicyRequiredHead.String == "" {
		return nil
	}
	return textPtr(run.PolicyRequiredHead)
}

// policyFreshSession is true only for the claim that consumed the one-claim Fresh authorization:
// the consumed generation is this claim's, no report confirmed a new conversation, and the run is
// still preserving. It is read off the row ClaimRun returned, never reconstructed from audit.
func policyFreshSession(run store.Run) bool {
	return run.PolicyPreserveRequired && run.PolicyFreshConsumedGeneration.Valid &&
		run.PolicyFreshConsumedGeneration.Int64 == run.ClaimGeneration &&
		(!run.PolicyFreshConfirmedGeneration.Valid || run.PolicyFreshConfirmedGeneration.Int64 != run.PolicyFreshConsumedGeneration.Int64)
}

// policyFreshUnconfirmed is true on a later claim of a preserving run whose consumed one-claim Fresh
// authorization (an earlier generation) was never confirmed by a current-generation session report.
func policyFreshUnconfirmed(run store.Run) bool {
	return run.PolicyPreserveRequired && run.PolicyFreshConsumedGeneration.Valid &&
		run.PolicyFreshConsumedGeneration.Int64 < run.ClaimGeneration &&
		(!run.PolicyFreshConfirmedGeneration.Valid || run.PolicyFreshConfirmedGeneration.Int64 != run.PolicyFreshConsumedGeneration.Int64)
}

// policySavedWorkHead projects policy_required_head onto the claim for a run whose episode was
// resolved fresh_from_saved_work: not preserving, but the saved work must still contain the head.
// policy_expected_head stays preserve-only.
func policySavedWorkHead(run store.Run) *string {
	if run.PolicyPreserveRequired || !run.PolicyRequiredHead.Valid || run.PolicyRequiredHead.String == "" {
		return nil
	}
	return textPtr(run.PolicyRequiredHead)
}

// resolveClaimSummaryModel resolves the run-summary model riding an ISSUE-run claim
// (PRD #362 Decision 8, PRD #3248): the summary model for this claim's harness,
// walking the run owner's per-user lane, the instance lane and the built-in
// (agenttmpl.ResolveSummaryModel). Guarded by s.settings != nil: a nil-settings
// deployment leaves it nil, so the summary generator (advisory) is simply not told a
// model. A read error on either tier is logged and that tier is treated as unset;
// it never fails the claim and never sends an empty model.
func (s *Service) resolveClaimSummaryModel(ctx context.Context, run store.Run) *string {
	if s.settings == nil {
		return nil
	}
	harness := Harness(run.Harness)
	instanceKey := settings.KeySummaryModel
	if harness == harnessCodex {
		instanceKey = settings.KeyCodexSummaryModel
	}
	var user string
	if ums, uerr := s.q.GetUserSummaryModels(ctx, run.UserID); uerr != nil {
		slog.Warn("issue claim: read user summary models", "user", run.UserID.String(), "error", uerr)
	} else if harness == harnessCodex {
		user = ums.CodexSummaryModel.String
	} else {
		user = ums.SummaryModel.String
	}
	instance, ierr := s.settings.InstanceModel(ctx, instanceKey)
	if ierr != nil {
		slog.Warn("issue claim: read instance summary model", "key", instanceKey, "error", ierr)
		instance = ""
	}
	m := agenttmpl.ResolveSummaryModel(string(harness), user, instance).Model
	return &m
}

// selectReasonCodexBinding is the run_credential_epochs.select_reason of a Codex claim: the run's
// frozen Codex binding, never a ladder pick.
const selectReasonCodexBinding = "codex_binding"

// codexEpochWriter writes binding metadata only; capability bytes never enter the journal.
type codexEpochWriter interface {
	RecordCodexCredentialEpoch(context.Context, store.RecordCodexCredentialEpochParams) error
}

// recordCodexEpoch is retained for existing journal callers. Claim delivery uses
// the transaction-bound writer below and handles every error.
func (s *Service) recordCodexEpoch(ctx context.Context, run store.Run) error {
	return recordCodexEpoch(ctx, s.q, run)
}

func recordCodexEpoch(ctx context.Context, q codexEpochWriter, run store.Run) error {
	return q.RecordCodexCredentialEpoch(ctx, store.RecordCodexCredentialEpochParams{
		RunID:           run.ID,
		ClaimGeneration: run.ClaimGeneration,
		SecretID:        run.CodexSecretID,
		Label:           run.CodexSecretLabel,
		SelectReason:    pgconv.TextOrNull(selectReasonCodexBinding),
	})
}

// linkedIssueKey is the issue tracker key (PRD #4173) of an issue run on a linked
// repo: the repo link's project short name and the run's issue number. It is empty
// for an unlinked repo (a NULL short) and for every run that is not an issue run.
func linkedIssueKey(run store.Run, projectShort pgtype.Text) string {
	if run.Kind != runkind.Issue || !run.IssueIid.Valid || !projectShort.Valid || projectShort.String == "" {
		return ""
	}
	return issuetracker.IssueKey(projectShort.String, run.IssueIid.Int64)
}

// phaseModelsCapability selects the protocol for the run's harness.
func phaseModelsCapability(h Harness) string {
	if h == HarnessCodex {
		return capability.CodexPhaseModelsV1
	}
	return capability.ClaudePhaseModelsV1
}

// requireCodexCustomModelCapability returns errCustomModelCapabilityMissing when a Codex run's
// effective model is not in the curated vocabulary and the worker lacks codex_custom_model_v1. A
// provider-bound run is exempt: its model names are slots in the frozen provider map, resolved by
// the worker, never vendor models. Phase-model capability is checked separately.
func requireCodexCustomModelCapability(run store.Run, model string, caps []string) error {
	if providerBoundRun(run) {
		return nil
	}
	if !harnessModelCompatible(HarnessCodex, model) && !slices.Contains(caps, capability.CodexCustomModelV1) {
		return errCustomModelCapabilityMissing
	}
	return nil
}

// runOutputMode is the run's frozen prompt output mode for the claim (#5157); nil when the
// column is NULL (legacy, unscheduled or CI-repair runs).
func runOutputMode(run store.Run) *string {
	if !run.OutputMode.Valid {
		return nil
	}
	v := run.OutputMode.String
	return &v
}
