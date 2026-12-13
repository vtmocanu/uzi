package workersvc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/agenttmpl"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/providers"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/termsafe"
)

// MaxChatMessageBytes bounds a single chat message (create prompt or follow-up).
// Generous for a conversational turn, tight enough to bound abuse; the whole-body
// cap DecodeJSON already enforces is the outer guard.
const MaxChatMessageBytes = 64 * 1024

// maxChatTitleRunes bounds the derived conversation title.
const maxChatTitleRunes = 80

// Chat sentinel errors, mapped to HTTP status by the handlers.
var (
	ErrEmptyChatMessage    = errors.New("chat message is empty")
	ErrChatMessageTooLarge = errors.New("chat message is too large")
	// ErrChatTurnCapReached is returned when a chat has hit CHAT_MAX_TURNS server
	// follow-ups; the client surfaces it as "start a new chat" (Decision 3).
	ErrChatTurnCapReached = errors.New("chat has reached its turn limit")
	// ErrChatNotEnded rejects a Continue on a still-active conversation (Decision 11
	// resumes an ENDED chat).
	ErrChatNotEnded = errors.New("chat has not ended")
	// ErrProposalNotFound covers an unknown proposal, one on another user's chat, or
	// one on a non-chat run (all indistinguishable to the caller by design).
	ErrProposalNotFound = errors.New("proposal not found")
	// ErrProposalNotPending is returned when a confirm/dismiss targets a proposal
	// that was already resolved (idempotency guard against a double click / race).
	ErrProposalNotPending = errors.New("proposal already resolved")
	// ErrProposalRunNotChat rejects a propose_issue against a non-chat run (M3):
	// only a chat conversation proposes issues.
	ErrProposalRunNotChat = errors.New("proposal target is not a chat run")
	// ErrProposalCapReached rejects proposal creation once a run already holds
	// MaxPendingProposalsPerRun unresolved proposals (anti-spam, Decision 7/8).
	ErrProposalCapReached = errors.New("too many pending proposals for this chat")
	// ErrChatInputNotAllowed rejects a follow_up steering input against a chat run:
	// chat turns MUST go through SubmitChatMessage so the CHAT_MAX_TURNS ceiling is
	// enforced. Routed to the generic /inputs endpoint a follow_up would bypass the
	// cap entirely (unbounded spend); the guard sits at the service boundary so it
	// covers HTTP/CLI/future Slack alike. cancel/reject_plan/approve_plan/answer are
	// still legal on a chat run (EndChat rides the cancel path).
	ErrChatInputNotAllowed = errors.New("chat runs accept input only through the chat message endpoint")
)

// MaxPendingProposalsPerRun caps how many unresolved (pending) proposals a single
// chat run may hold at once — the per-run half of the proposal anti-spam controls
// (the per-worker creation rate limiter is the other half). A prompt-injected loop
// can create at most this many inert rows before it must wait for the human to
// confirm/dismiss.
const MaxPendingProposalsPerRun = 10

// Proposal field caps (M3): title mirrors the forge issue-title cap; the label set
// is bounded in count and each label in length so a runaway tool call can't store an
// unbounded blob. Description reuses MaxIssueDescriptionBytes.
const (
	MaxProposalTitleBytes = 255
	MaxProposalLabels     = 20
	MaxProposalLabelBytes = 255
)

// -------------------------------------------------------------------------
// Chat claim payload (worker wire) — the chat lane's counterpart to ClaimPayload
// -------------------------------------------------------------------------

// ChatClaimPayload is the self-contained handoff a worker receives on the CHAT
// claim lane (POST /api/worker/runs/claim?lane=chat). It is a distinct, narrower
// shape than the run-lane ClaimPayload (Decision 9/10): it carries the Anthropic
// token ONLY — no forge PAT, no forge username, no repo, no agent templates, no
// skills — so the "chat claims omit the forge PAT" guarantee is STRUCTURAL (the
// field does not exist here to be populated), not an omit-empty on a shared struct.
// Like ClaimPayload it is returned only over the claim response and must never be
// logged.
type ChatClaimPayload struct {
	// WorkerRecoveryEpisode has the same projected meaning as ClaimPayload.WorkerRecoveryEpisode.
	WorkerRecoveryEpisode int64 `json:"worker_recovery_episode"`
	// WorkerRecoveryOwnerEpisode is the stored owner-authorized episode, including zero.
	WorkerRecoveryOwnerEpisode int64         `json:"worker_recovery_owner_episode"`
	MemoryEpisode              int64         `json:"memory_episode"`
	MemoryInterventionCount    int32         `json:"memory_intervention_count"`
	MemoryPolicy               *MemoryPolicy `json:"memory_policy"`
	RunID                      string        `json:"run_id"`
	// Kind is always "chat" — the worker's chat lane asserts it, and it keeps the
	// two lanes' payloads self-describing.
	Kind string `json:"kind"`
	// Title is the conversation's display title. There is deliberately no prompt
	// field (pinned M4 contract): the user's first message is delivered as a seeded
	// run_user_inputs follow_up (see CreateChatRun), so the worker consumes it through
	// the same input path as every later turn — one code path, uniform user_message
	// emission. A Continue run (Decision 11) carries no seeded input; the worker
	// resumes the prior session and parks awaiting the next message.
	Title  string `json:"title"`
	Status string `json:"status"`
	// SessionID is the SDK session to resume: the run's own session (a
	// requeued/resumed chat) or, for a Continue run, the resumed-from run's session
	// (Decision 11). Null for a fresh chat. ResumeOfRunID is set only for a Continue
	// run, so the worker can honestly say "continuing without prior context" when the
	// session is gone.
	SessionID     *string `json:"session_id"`
	ResumeOfRunID *string `json:"resume_of_run_id"`
	LastSeq       int32   `json:"last_seq"` // resume: continue message numbering
	RequeueCount  int32   `json:"requeue_count"`
	// ClaimGeneration is the run's claim_generation, which the worker sends on its input
	// receipts (issue #1673). Every successful chat claim opens a fresh generation.
	ClaimGeneration int64 `json:"claim_generation"`

	Secrets ChatClaimSecrets `json:"secrets"`
	Config  ChatClaimConfig  `json:"config"`
}

// ChatClaimSecrets are the decrypted secrets a chat run needs — the Anthropic
// token and nothing else (Decision 9/12). There is deliberately no ForgePAT /
// ForgeUsername field: a chat agent holds no forge credential, one tier narrower
// than a run.
type ChatClaimSecrets struct {
	AnthropicOAuthToken string `json:"anthropic_oauth_token"`
	// Provider is the model-provider binding of a PROVIDER-BOUND chat (PRD #4320 module 5): present
	// ONLY then, with AnthropicOAuthToken "" (the key stays non-omitempty, so a provider chat sends
	// `anthropic_oauth_token: ""` plus `provider`). omitempty keeps every vendor chat claim
	// BYTE-IDENTICAL to today's wire. Exclusive with the token (assertClaimSecretsExclusive).
	Provider *ClaimProviderBinding `json:"provider,omitempty"`
}

// ChatClaimConfig are the chat lifecycle caps the worker enforces, delivered so the
// worker's own clocks match what the server configured (Decision 3, the no-drift
// principle). IdleTimeoutSeconds is when the worker completes an idle chat;
// TurnTimeoutSeconds is the per-turn wall-clock; MaxTurns is the turn ceiling the
// worker also enforces (the server counts persisted follow_ups independently).
// DefaultModel is the owner's per-user default model (omitted when unset).
type ChatClaimConfig struct {
	IdleTimeoutSeconds int     `json:"idle_timeout_seconds"`
	TurnTimeoutSeconds int     `json:"turn_timeout_seconds"`
	MaxTurns           int     `json:"max_turns"`
	DefaultModel       *string `json:"default_model,omitempty"`
	// DefaultEffort carries the owner's per-user reasoning effort (PRD #617), or the
	// uzi default `medium` when the owner has not chosen (NULL, issue #1157). It is nil
	// (key omitted) when the owner's preference is Runtime default: no level is sent.
	DefaultEffort *string `json:"default_effort,omitempty"`
	// DefaultEffortBuiltin is true only when DefaultEffort is uzi's own built-in default (issue #5115): the
	// owner's chat effort preference is unset. An explicit level and Runtime default are false. Omitted when
	// false, so an older worker ignores it.
	DefaultEffortBuiltin bool `json:"default_effort_builtin,omitempty"`
}

// -------------------------------------------------------------------------
// Chat claim lane
// -------------------------------------------------------------------------

// ClaimChat is the chat lane's counterpart to Claim (Decision 4): it claims the
// oldest queued CHAT run for the worker's user and assembles the repo-less chat
// payload. A nil payload with a nil error means the chat queue is idle. It shares
// Claim's vault gate and assembly-error recovery, so a locked owner's chats wait
// and a chat with no Anthropic token fails cleanly instead of wedging the loop.
func (s *Service) ClaimChat(ctx context.Context, wkr store.Worker) (*ChatClaimPayload, error) {
	if s.vlt != nil && s.vlt.RequiresUnlock(ctx, wkr.UserID) {
		return nil, nil // idle: owner locked
	}
	// PRD #1906 M5 (Decision D-D): a chat run is never profile-bound (runs_egress_profile_not_chat),
	// so every chat run is on the other side of the isolated lane from a lane worker. ClaimChatRun
	// already excludes every ephemeral worker, which every lane worker is (ck_workers_isolated_lane);
	// this refuses before the claim, so finishChatClaimTx's locked re-read never sees such a pair.
	if wkr.IsolatedLane {
		return nil, nil
	}
	run, err := s.claimChatRun(ctx, wkr, store.ClaimChatRunParams{
		WorkerID: pgconv.UUID(wkr.ID),
		UserID:   wkr.UserID,
		// PRD #529 Decision 4: an ephemeral (run-bound) worker never claims a chat.
		IsEphemeral:    wkr.Ephemeral,
		AffinityCutoff: pgconv.Time(s.now().Add(-s.p.WorkerAffinityGrace)),
		// PRD #4320 module 5: the claimant's protocol capabilities feed ClaimChatRun's NON-BYPASSABLE
		// provider clause (claimChatRun re-reads them under the claimant row lock).
		WorkerProtocolCaps: wkr.ProtocolCapabilities,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil // idle
		}
		return nil, err
	}
	payload, err := s.assembleChatClaim(ctx, wkr, run)
	if errors.Is(err, errCredentialDisabled) {
		return nil, s.parkChatCredentialDisabled(ctx, wkr, run, holdCredentialDisabled)
	}
	if refusal, ok := isProviderClaimRefusal(err); ok {
		// PRD #4320 module 5 (D9): a provider-bound chat whose frozen binding was revoked parks on the
		// provider reason, never on a vendor credential; the claim is idle.
		return nil, s.parkChatCredentialDisabled(ctx, wkr, run, refusal.Reason)
	}
	if errors.Is(err, errNoModelCredential) {
		// PRD #3989 M3: a chat created before its owner's account reset waits for a credential
		// instead of failing; a never-reset owner keeps today's terminal failure below.
		reset, rerr := s.chatCreatedBeforeReset(ctx, run)
		if rerr != nil {
			return nil, rerr
		}
		if reset {
			return nil, s.parkChatCredentialDisabled(ctx, wkr, run, holdCredentialsReset)
		}
	}
	if err != nil {
		return nil, s.recoverClaimAssembly(ctx, run, err)
	}
	if h := s.claimHooks; h != nil && h.afterChatAssembly != nil {
		h.afterChatAssembly(ctx, run)
	}
	out, err := s.finishChatClaim(ctx, wkr, run, payload)
	if errors.Is(err, errProviderEffortCapabilityMissing) {
		// Issue #5115 D5/R1: the final-delivery fence refused (the claimant's registration no longer advertises
		// provider_model_effort_v1). Nothing was delivered and the finish transaction rolled back, so the chat
		// settles exactly like the assembly-time refusal above.
		return nil, s.recoverClaimAssembly(ctx, run, err)
	}
	return out, err
}

// chatFinishOutcome is what one finishChatClaimTx attempt decided.
type chatFinishOutcome int

const (
	chatFinishDeliver chatFinishOutcome = iota // the credential is still enabled: deliver
	chatFinishParked                           // parked on credential_disabled: idle, published
	chatFinishIdle                             // another transition won the claim: idle
)

// finishChatClaim is the chat lane's counterpart to the run lane's claimCredentialDisabled
// re-check (PRD #1732 D1/D14): assembleChatClaim opened the owner's default token outside any
// lock, so a disable committing between that open and the delivery would otherwise still hand
// the worker a disabled token. It re-checks the credential the claim recorded under the chat
// row's lock and parks the undelivered claim instead. A 55P03 (the credential row is held by a
// concurrent disable) rolls back and retries, bounded like finishRunClaim, and past the budget
// returns the error with no payload and no mutation. With no transaction source (fake-store
// unit tests) there is no fenced re-check: a per-user-key or vendor chat is delivered as assembled, and an
// organization-funded chat (a payload binding or a frozen row in operator mode) is refused with
// errClaimRecoveryNoTx and delivers nothing.
func (s *Service) finishChatClaim(ctx context.Context, wkr store.Worker, run store.Run, payload *ChatClaimPayload) (*ChatClaimPayload, error) {
	if s.txBeginner == nil {
		// PRD #4540 R9: an organization-funded chat's final decision needs the definition-row fence, which
		// only a transaction gives. Without one it refuses to deliver rather than hand out the key unchecked.
		if payload != nil && payload.Secrets.Provider != nil && payload.Secrets.Provider.KeyMode == providerKeyModeOperator ||
			run.ModelProviderKeyMode.Valid && run.ModelProviderKeyMode.String == providerKeyModeOperator {
			return nil, fmt.Errorf("%w: an organization-funded chat claim needs a transaction", errClaimRecoveryNoTx)
		}
		return payload, nil
	}
	var binding *ClaimProviderBinding
	if payload != nil {
		binding = payload.Secrets.Provider
	}
	for attempt := 1; ; attempt++ {
		outcome, err := s.finishChatClaimTx(ctx, wkr, run, binding)
		if err == nil {
			switch outcome {
			case chatFinishParked:
				s.publishSwept(run.ID, "paused")
				return nil, nil
			case chatFinishIdle:
				return nil, nil
			}
			return payload, nil
		}
		if !isLockNotAvailable(err) || attempt >= finishRunClaimAttempts {
			return nil, err
		}
		timer := time.NewTimer(finishRunClaimRetryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, fmt.Errorf("finish chat claim retry: %w", ctx.Err())
		case <-timer.C:
		}
	}
}

// finishChatClaimTx is one attempt of finishChatClaim's transaction. Its lock order is the chat
// row FOR UPDATE, then the recorded credential row FOR SHARE NOWAIT; it never takes the user's
// secret mutation lock (which a disable holds before the credential row), so it never waits on
// that writer while holding the run row. A concurrent disable either committed first (seen
// here: the chat parks) or waits for this decision (the claim was issued first and finishes,
// D3). A missing credential row is not this classification. A NULL recorded credential with an
// account-reset marker newer than the chat parks it on credentials_reset (PRD #3989 review rework).
func (s *Service) finishChatClaimTx(ctx context.Context, wkr store.Worker, run store.Run, binding *ClaimProviderBinding) (chatFinishOutcome, error) {
	// READ COMMITTED explicitly (PRD #4540 R9, D18): a named-grant revoke locks the definition row without
	// updating it, so the grant read after the definition lock sees the committed revoke only when each
	// statement takes a fresh snapshot, never under a repeatable-read database default.
	tx, err := s.beginReadCommitted(ctx)
	if err != nil {
		return chatFinishIdle, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := store.New(tx)
	// Issue #5115 D5/R1, the effort-gated final-delivery fence (the run lanes' twin in finishRunClaimTx): an
	// effort-bearing binding reads the claimant's capabilities under FOR SHARE NOWAIT BEFORE the chat row lock
	// (worker, then run), so a registration that drops provider_model_effort_v1 cannot slip between this read
	// and the commit; a held lock is 55P03, which finishChatClaim retries within its bounded attempts. An
	// effort-less chat takes no new statement. The decision is acted on below, after lockedProviderRefusal.
	effortBearing := bindingNeedsProviderEffort(binding)
	var workerCaps []string
	if effortBearing {
		workerCaps, err = q.LockWorkerForShareNoWait(ctx, wkr.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return chatFinishIdle, nil // the worker is gone: idle, nothing delivered
		}
		if err != nil {
			return chatFinishIdle, err
		}
	}
	locked, err := q.GetRunOwnedByWorkerForUpdate(ctx, store.GetRunOwnedByWorkerForUpdateParams{
		ID: run.ID, WorkerID: pgconv.UUID(wkr.ID),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return chatFinishIdle, nil
	}
	if err != nil {
		return chatFinishIdle, err
	}
	if locked.Status != "claimed" || locked.Kind != runkind.Chat || locked.ClaimGeneration != run.ClaimGeneration {
		return chatFinishIdle, nil // cancelled or reclaimed (a same-worker reclaim bumps the generation) since: deliver nothing
	}
	if providerBoundRun(locked) || binding != nil {
		// PRD #4320 module 5 (D9): same lock order as the vendor arm (the chat row, then the frozen key
		// row FOR SHARE NOWAIT, a 55P03 retried by finishChatClaim) and the same outcome: an undelivered
		// claim parks (chatFinishParked), here with the provider reason, never on a vendor credential.
		// PRD #4540 R9: it also runs for a payload binding on an unbound row (refused as stale).
		reason, err := s.lockedProviderRefusal(ctx, q, locked, binding)
		if err != nil {
			return chatFinishIdle, err
		}
		if reason != "" {
			n, err := q.ParkCredentialDisabledChatRun(ctx, store.ParkCredentialDisabledChatRunParams{
				ID: run.ID, WorkerID: pgconv.UUID(wkr.ID), ClaimGeneration: run.ClaimGeneration, HoldReason: reason,
			})
			if err != nil {
				return chatFinishIdle, fmt.Errorf("park chat on %s: %w", reason, err)
			}
			if err := tx.Commit(ctx); err != nil {
				return chatFinishIdle, err
			}
			if n != 1 {
				return chatFinishIdle, nil
			}
			return chatFinishParked, nil
		}
		if effortBearing && !workerAdvertisesProviderEffort(workerCaps) {
			// The binding passed the locked re-check, so its map is the locked chat's frozen revision: refuse
			// before commit. The deferred rollback leaves the claim as ClaimChatRun made it; ClaimChat requeues
			// it through recoverClaimAssembly, fenced on the claim generation.
			return chatFinishIdle, errProviderEffortCapabilityMissing
		}
	} else if locked.AnthropicSecretID.Valid {
		disabled, err := q.LockSecretEnablementForShareNowait(ctx, store.LockSecretEnablementForShareNowaitParams{
			ID: uuid.UUID(locked.AnthropicSecretID.Bytes), UserID: locked.UserID,
		})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
		case err != nil:
			return chatFinishIdle, err
		case disabled:
			n, err := q.ParkCredentialDisabledChatRun(ctx, store.ParkCredentialDisabledChatRunParams{
				ID: run.ID, WorkerID: pgconv.UUID(wkr.ID), ClaimGeneration: run.ClaimGeneration, HoldReason: holdCredentialDisabled,
			})
			if err != nil {
				return chatFinishIdle, fmt.Errorf("park chat on credential_disabled: %w", err)
			}
			if err := tx.Commit(ctx); err != nil {
				return chatFinishIdle, err
			}
			if n != 1 {
				return chatFinishIdle, nil
			}
			return chatFinishParked, nil
		}
	} else {
		// PRD #3989 review rework: a chat payload always carries a token and the recorded
		// secret id is set before assembly returns, so a NULL id under the run lock means the
		// secret was deleted after assembly. With a reset marker newer than the chat that is an
		// account reset committing in between (it deletes secrets in the same transaction that
		// stamps the marker): park instead of delivering the token. Without a marker deliver.
		reset, err := claimCredentialsReset(ctx, q, locked)
		if err != nil {
			return chatFinishIdle, err
		}
		if reset {
			n, err := q.ParkCredentialDisabledChatRun(ctx, store.ParkCredentialDisabledChatRunParams{
				ID: run.ID, WorkerID: pgconv.UUID(wkr.ID), ClaimGeneration: run.ClaimGeneration, HoldReason: holdCredentialsReset,
			})
			if err != nil {
				return chatFinishIdle, fmt.Errorf("park chat on credentials_reset: %w", err)
			}
			if err := tx.Commit(ctx); err != nil {
				return chatFinishIdle, err
			}
			if n != 1 {
				return chatFinishIdle, nil
			}
			return chatFinishParked, nil
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return chatFinishIdle, err
	}
	return chatFinishDeliver, nil
}

// chatCreatedBeforeReset reports whether the chat's owner redeemed an account reset link after the
// chat was created (PRD #3989 M3). The claimed row is the one ClaimChatRun just returned.
func (s *Service) chatCreatedBeforeReset(ctx context.Context, run store.Run) (bool, error) {
	marker, err := s.q.GetUserCredentialsResetAt(ctx, run.UserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("chat credentials reset marker: %w", err)
	}
	return marker.Valid && run.CreatedAt.Valid && marker.Time.After(run.CreatedAt.Time), nil
}

// parkChatCredentialDisabled holds an undelivered chat claim on credential_disabled (PRD #1732
// D2/D14) instead of failing it or spending another token: chat is not bindable and takes no
// per-run override (D16), so it waits for the owner to enable a token (the promoter then
// queues it again). The claim is idle either way; a 0-row park means another transition won.
//
// holdReason is credential_disabled, or credentials_reset for a chat created before its owner's
// account reset (PRD #3989 M3).
func (s *Service) parkChatCredentialDisabled(ctx context.Context, wkr store.Worker, run store.Run, holdReason string) error {
	n, err := s.q.ParkCredentialDisabledChatRun(ctx, store.ParkCredentialDisabledChatRunParams{
		ID: run.ID, WorkerID: pgconv.UUID(wkr.ID), ClaimGeneration: run.ClaimGeneration, HoldReason: holdReason,
	})
	if err != nil {
		return fmt.Errorf("park chat on %s: %w", holdReason, err)
	}
	if n == 1 {
		s.publishSwept(run.ID, "paused")
	}
	return nil
}

// assembleChatClaim builds the chat claim payload for an already-claimed chat run.
// It joins NO repo and NO forge connection (Decision 12): the only context it needs
// beyond the run row is the resumed-from session for a Continue run, and the only
// secret it opens is the Anthropic token.
func (s *Service) assembleChatClaim(ctx context.Context, wkr store.Worker, run store.Run) (*ChatClaimPayload, error) {
	resumeSession, err := s.q.GetChatRunClaimContext(ctx, run.ID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errRunVanished
		}
		return nil, fmt.Errorf("chat claim context: %w", err)
	}

	// PRD #1332 M5A (D3): belt-and-suspenders Codex refusal, mirroring assembleClaim's
	// harness-authoritative fail-closed branch but UNCONDITIONAL — the Chat CONVERSATION lane
	// deliberately has NO Codex executor (a later PRD, not this one — #1429 activates Codex for
	// the ordinary run lanes only), and there is no worker capability that authorizes it.
	// ClaimChatRun's WHERE already excludes every Codex-indicating chat row, so a run reaching
	// here should never be Codex; if one somehow does (a claim raced a binding write, or
	// inconsistent legacy data), refuse rather than assemble a Claude chat claim for a
	// Codex-indicating run. Checks all THREE binding facts so it stays closed on the
	// deleted-alias / coherence edge the run lane guards. errCredentialUnavailable is TERMINAL,
	// so the run fails cleanly. (The guard logic is unchanged; only the wording was updated to
	// point at a later PRD rather than the retired "M5B" label.)
	if run.Harness == harnessCodex || run.CodexMaterialRevision.Valid || run.CodexSecretID.Valid {
		return nil, fmt.Errorf("%w: chat run is Codex-indicating; Codex chat is deferred to a later PRD", errCredentialUnavailable)
	}

	// nil, and it stays nil: chat is deliberately NOT bindable (PRD #104 D1), so a
	// bound worker's chat runs still spend the owner's default token.
	// PRD #1732 D2: openAnthropic refuses a disabled row (errCredentialDisabled), and a slot
	// whose tokens are all disabled has no default: both hold the chat on credential_disabled
	// (ClaimChat) rather than failing it. A token-less owner's chat fails, unless the owner
	// redeemed an account reset after the chat was created: that chat parks on credentials_reset
	// (PRD #3989).
	var anthropic []byte
	var providerBinding *ClaimProviderBinding
	if providerBoundRun(run) {
		// PRD #4320 module 5: a provider-bound chat carries the frozen provider binding and NO vendor
		// credential: openAnthropic, recordRunCredential and the credential_disabled/reset parks are
		// never reached (the owner's Anthropic default is irrelevant to it).
		pb, err := s.assembleProviderBinding(ctx, wkr, run)
		if err != nil {
			return nil, err
		}
		providerBinding = pb
	} else {
		cred, err := s.openAnthropic(ctx, run.UserID, nil)
		if err != nil {
			if perr := s.parkIfDefaultSlotDisabled(ctx, run.UserID, err); perr != nil {
				return nil, perr
			}
			return nil, err
		}
		// Chat records its credential too (PRD #111 M1). Its reason is always "default"
		// by construction — the nil above is the whole reason chat is not bindable — but
		// the RECORD is not redundant: it is what lets M4's in-flight bias see chat spend
		// against a credential at all (D18), and what makes a chat run's cost attributable
		// alongside every other lane's.
		// The nil override is passed through staticChoice rather than hand-writing the
		// reason, so chat cannot drift from the one function that maps overrides to
		// reasons. Its second argument is unreachable here by construction (a nil override
		// is `default` whatever it says), and it is spelled selectReasonDefault rather than
		// a placeholder so a reader does not have to check.
		// emitSwitchMessage=false: chat is deliberately unbindable (D5), so it can never switch tokens
		// and never emits a 'credential_switch' message. The returned last_seq is discarded (chat sets
		// its ClaimPayload.LastSeq from run.LastSeq / the resume session directly).
		if _, err := s.recordRunCredential(ctx, run, cred, staticChoice(nil, selectReasonDefault), false); err != nil {
			return nil, err
		}
		anthropic = cred.Token
	}

	// PRD #1551 M4 (D4): Chat is the literal-Claude exception and always reads the CLAUDE lane
	// (this PRD does not enable Codex Chat; assembleChatClaim refuses a Codex-indicating run
	// above). The Codex lane is never consulted here. NULL ⇒ nil ⇒ the worker's Claude default.
	lanes, err := s.q.GetUserHarnessModelDefaults(ctx, run.UserID)
	if err != nil {
		return nil, fmt.Errorf("harness model defaults lookup: %w", err)
	}
	defaultModel := lanes.DefaultClaudeModel
	if defaultModel.Valid && agenttmpl.CodexRoleModels[strings.TrimSpace(defaultModel.String)] {
		slog.Warn("chat claim: dropped Codex role model from Claude lane", "run_id", run.ID.String(), "model", strings.TrimSpace(defaultModel.String))
		defaultModel = pgtype.Text{}
	}

	defaultEffort, err := s.q.GetUserDefaultEffort(ctx, run.UserID)
	if err != nil {
		return nil, fmt.Errorf("default effort lookup: %w", err)
	}

	// Resume the run's own session if it has one (a requeued/resumed chat), else the
	// resumed-from run's session (a Continue) — so the worker resumes uniformly from
	// SessionID regardless of which case produced it.
	sessionID := run.SessionID
	if !sessionID.Valid {
		sessionID = resumeSession
	}

	frozenMemoryPolicy, err := optionalMemoryPolicy(run.MemoryPolicy)
	if err != nil {
		return nil, err
	}
	secrets := ChatClaimSecrets{AnthropicOAuthToken: string(anthropic), Provider: providerBinding}
	if err := assertClaimSecretsExclusive(ClaimSecrets{AnthropicOAuthToken: secrets.AnthropicOAuthToken, Provider: secrets.Provider}); err != nil {
		return nil, fmt.Errorf("%w: %w", errCredentialUnavailable, err)
	}
	return &ChatClaimPayload{
		RunID:                      run.ID.String(),
		Kind:                       run.Kind,
		Title:                      run.Title.String,
		Status:                     run.Status,
		SessionID:                  textPtr(sessionID),
		ResumeOfRunID:              uuidPtr(run.ResumeOfRunID),
		LastSeq:                    run.LastSeq,
		RequeueCount:               run.RequeueCount,
		ClaimGeneration:            run.ClaimGeneration,
		WorkerRecoveryEpisode:      claimRecoveryEpisode(run),
		WorkerRecoveryOwnerEpisode: run.WorkerRecoveryEpisode,
		MemoryEpisode:              run.MemoryEpisode,
		MemoryInterventionCount:    run.MemoryInterventionCount,
		MemoryPolicy:               frozenMemoryPolicy,
		Secrets:                    secrets,
		Config: ChatClaimConfig{
			IdleTimeoutSeconds: int(s.p.WorkerChatIdleTimeout.Seconds()),
			TurnTimeoutSeconds: int(s.p.WorkerChatTurnTimeout.Seconds()),
			MaxTurns:           s.p.ChatMaxTurns,
			DefaultModel:       textPtr(defaultModel),
			DefaultEffort:      resolveEffortPtr(defaultEffort),
			// The same resolution that produced DefaultEffort (issue #5115).
			DefaultEffortBuiltin: resolveHarnessEffortBuiltin(HarnessClaude, defaultEffort),
		},
	}, nil
}

// -------------------------------------------------------------------------
// Chat CRUD (session-authenticated, owner-scoped)
// -------------------------------------------------------------------------

// CreateChatRun queues a chat run whose first message is the initial prompt
// (Decision 2). The message becomes both the run's stored prompt (issue_description)
// and, derived down to a short line, its conversation title.
func (s *Service) CreateChatRun(ctx context.Context, userID uuid.UUID, message string) (store.Run, error) {
	message, _ = stripNUL(message)
	message = strings.TrimSpace(message)
	if err := validateChatMessage(message); err != nil {
		return store.Run{}, err
	}
	title := deriveChatTitle(message)
	params := store.CreateChatRunParams{
		RunID:            uuid.New(),
		UserID:           userID,
		IssueTitle:       title,
		IssueDescription: message,
		Title:            pgconv.TextOrNull(title),
	}
	// PRD #4320: a chat is Claude-only, so the owner's Claude source decides. NULL is today's
	// non-transactional insert with no binding (byte-identical); a set source (usable or not)
	// needs the freeze transaction, and an unusable one is a typed refusal, never a vendor chat.
	// A store that cannot read the engine source fails closed (an error, never an unchecked vendor chat),
	// as refuseOverrideForProviderOwner does.
	r, ok := s.q.(engineProviderSourceReader)
	if !ok {
		return store.Run{}, errors.New("create chat run: the query surface cannot read the provider source")
	}
	src, err := ResolveProviderSource(ctx, r, userID, providers.EngineClaude, s.providerAllow)
	if err != nil {
		return store.Run{}, err
	}
	if src.Set() {
		run, err := s.createChatRunBound(ctx, params)
		if err != nil {
			return store.Run{}, err
		}
		logRunCreated(run)
		return run, nil
	}
	run, err := s.q.CreateChatRun(ctx, params)
	if err != nil {
		return store.Run{}, err
	}
	logRunCreated(run)
	return run, nil
}

// createChatRunBound creates a provider-sourced chat in one transaction: the freeze locks and
// re-validation, the insert carrying the five binding columns, the binding assertion and the
// model-map check (the chat lead model: the owner's Claude lane default, else the sonnet alias).
func (s *Service) createChatRunBound(ctx context.Context, params store.CreateChatRunParams) (store.Run, error) {
	if s.txBeginner == nil {
		return store.Run{}, errProviderCreateRequiresTx
	}
	// READ COMMITTED explicitly (PRD #4540 D18, D25): the freeze reads the grant after the definition-row
	// lock, so a repeatable-read database default must not decide the grant on the first snapshot.
	tx, err := s.beginReadCommitted(ctx)
	if err != nil {
		return store.Run{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	qtx := store.New(tx)
	frozen, err := s.freezeProviderSource(ctx, tx, qtx, params.UserID)
	if err != nil {
		return store.Run{}, err
	}
	res := resolvedHarness{Harness: HarnessClaude, ClaudeSourceSet: true, ProviderSource: &frozen}
	b := bindingOf(res)
	params.ModelProviderID, params.ModelProviderRevision, params.ModelProviderKeyMode = b.ProviderID, b.Revision, b.KeyMode
	params.ModelProviderKeySecretID, params.ModelProviderKeyRev = b.KeySecret, b.KeyRev
	run, err := qtx.CreateChatRun(ctx, params)
	if err != nil {
		return store.Run{}, err
	}
	if err := s.verifyRunBinding(ctx, qtx, run, res); err != nil {
		return store.Run{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return store.Run{}, err
	}
	return run, nil
}

// ListChatRuns returns the user's chat conversations for the Chat page's list,
// ordered by last activity, each with its turn_count and last_message_at.
func (s *Service) ListChatRuns(ctx context.Context, userID uuid.UUID) ([]store.ListChatRunsForUserRow, error) {
	return s.q.ListChatRunsForUser(ctx, userID)
}

// LiveChatForUser returns the user's newest non-terminal chat run and whether one
// exists (PRD #191 M2, Decision 3): the Slack surface refuses a second top-level DM
// while a chat is live, pointing the user at the existing thread instead of minting a
// second run that would queue behind it. ok=false with a nil error means no live chat.
func (s *Service) LiveChatForUser(ctx context.Context, userID uuid.UUID) (store.Run, bool, error) {
	run, err := s.q.GetLiveChatForUser(ctx, userID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return store.Run{}, false, nil
		}
		return store.Run{}, false, err
	}
	return run, true, nil
}

// HasOnlineWorker reports whether the user has at least one online worker (PRD #191
// M6): the Slack chat opener names "no worker connected" as the reason a fresh chat
// sits queued, instead of leaving the user staring at silence. Off the hot path
// (opener only). A DB error is surfaced so the caller can degrade to a neutral message.
func (s *Service) HasOnlineWorker(ctx context.Context, userID uuid.UUID) (bool, error) {
	n, err := s.q.CountOnlineWorkersForUser(ctx, userID)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// GetChatRun returns a CHAT run owned by the user. A non-chat run (or another
// user's run, or an unknown id) is ErrRunNotFound — a non-chat run is simply not
// addressable through the /api/chats surface.
func (s *Service) GetChatRun(ctx context.Context, userID, runID uuid.UUID) (store.Run, error) {
	run, err := s.q.GetRunByIDForUser(ctx, store.GetRunByIDForUserParams{ID: runID, UserID: userID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return store.Run{}, ErrRunNotFound
		}
		return store.Run{}, err
	}
	if run.Kind != runkind.Chat {
		return store.Run{}, ErrRunNotFound
	}
	return run, nil
}

// SubmitChatMessage records a follow-up turn on a live chat run (Decision 2): it
// rides the existing run_user_inputs steering wire as a follow_up, which the worker
// picks up between turns. It rejects a terminal chat (ErrRunTerminal → the client
// shows Continue) and enforces the server-side turn ceiling (Decision 3) BEFORE
// enqueuing, counting persisted follow_ups so a compromised worker can't burn spend
// past CHAT_MAX_TURNS.
func (s *Service) SubmitChatMessage(ctx context.Context, userID, runID uuid.UUID, message string) (SubmitInputResult, error) {
	message, _ = stripNUL(message)
	message = strings.TrimSpace(message)
	if err := validateChatMessage(message); err != nil {
		return SubmitInputResult{}, err
	}
	run, err := s.GetChatRun(ctx, userID, runID)
	if err != nil {
		return SubmitInputResult{}, err
	}
	if terminalStatuses[run.Status] {
		return SubmitInputResult{}, ErrRunTerminal
	}
	count, err := s.q.CountChatFollowUps(ctx, runID)
	if err != nil {
		return SubmitInputResult{}, err
	}
	if int(count) >= s.p.ChatMaxTurns {
		return SubmitInputResult{}, ErrChatTurnCapReached
	}
	if _, err := s.q.CreateRunInput(ctx, store.CreateRunInputParams{
		RunID: runID, Kind: "follow_up", Body: pgconv.TextOrNull(message),
	}); err != nil {
		return SubmitInputResult{}, mapFollowupFinalizingErr(err)
	}
	return SubmitInputResult{ServerSide: false}, nil
}

// EndChat gracefully ends a conversation (Decision 3's explicit "End chat"). It
// rides SubmitInput's cancel path: a live worker consumes the cancel and completes
// cleanly; with no live poller the run is cancelled server-side. A terminal chat is
// ErrRunTerminal (already ended).
func (s *Service) EndChat(ctx context.Context, userID, runID uuid.UUID) (SubmitInputResult, error) {
	if _, err := s.GetChatRun(ctx, userID, runID); err != nil {
		return SubmitInputResult{}, err
	}
	// nil agent selection: chat has no plan gate / agent roster (PRD #37's selection
	// applies only to approve_plan on issue runs).
	return s.SubmitInput(ctx, userID, runID, "cancel", "", nil)
}

// ContinueChat resumes an ENDED conversation (Decision 11): a NEW queued chat run
// carrying resume_of_run_id → the ended run, with worker_id pre-set to the ended
// run's worker for resume affinity. The claiming worker best-effort resumes the
// persisted SDK session. A still-active source is ErrChatNotEnded.
func (s *Service) ContinueChat(ctx context.Context, userID, runID uuid.UUID) (store.Run, error) {
	src, err := s.GetChatRun(ctx, userID, runID)
	if err != nil {
		return store.Run{}, err
	}
	if !terminalStatuses[src.Status] {
		return store.Run{}, ErrChatNotEnded
	}
	title := src.Title
	if !title.Valid {
		title = pgconv.TextOrNull(src.IssueTitle)
	}
	params := store.CreateChatContinueRunParams{
		UserID:        userID,
		IssueTitle:    src.IssueTitle,
		Title:         title,
		ResumeOfRunID: pgconv.UUID(src.ID),
		WorkerID:      src.WorkerID, // affinity to the worker whose disk holds the session (may be NULL)
	}
	if providerBoundRun(src) {
		// PRD #4320 inheritance: the continuation uses the ended chat's frozen binding (re-validated
		// first), never the owner's current source.
		run, err := s.continueChatBound(ctx, src, params)
		if err != nil {
			return store.Run{}, err
		}
		logRunCreated(run)
		return run, nil
	}
	run, err := s.q.CreateChatContinueRun(ctx, params)
	if err != nil {
		return store.Run{}, err
	}
	logRunCreated(run)
	return run, nil
}

// continueChatBound inserts the continuation of a provider-bound chat in one transaction, with the
// source run's binding copied verbatim after re-validation (provider_binding_stale,
// provider_destination_not_allowed).
func (s *Service) continueChatBound(ctx context.Context, src store.Run, params store.CreateChatContinueRunParams) (store.Run, error) {
	if s.txBeginner == nil {
		return store.Run{}, errProviderCreateRequiresTx
	}
	// READ COMMITTED explicitly (PRD #4540 D18, D25): an organization-funded binding reads its grant after
	// the definition-row lock, so a repeatable-read database default must not decide it on the first snapshot.
	tx, err := s.beginReadCommitted(ctx)
	if err != nil {
		return store.Run{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	qtx := store.New(tx)
	bound, err := s.inheritProviderBinding(ctx, tx, qtx, src)
	if err != nil {
		return store.Run{}, err
	}
	res := resolvedHarness{Harness: HarnessClaude, ClaudeSourceSet: true, ProviderSource: &bound}
	b := bindingOf(res)
	if b != bindingOfRun(src) {
		return store.Run{}, errProviderBindingMismatch
	}
	params.ModelProviderID, params.ModelProviderRevision, params.ModelProviderKeyMode = b.ProviderID, b.Revision, b.KeyMode
	params.ModelProviderKeySecretID, params.ModelProviderKeyRev = b.KeySecret, b.KeyRev
	run, err := qtx.CreateChatContinueRun(ctx, params)
	if err != nil {
		return store.Run{}, err
	}
	if err := s.verifyRunBinding(ctx, qtx, run, res); err != nil {
		return store.Run{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return store.Run{}, err
	}
	return run, nil
}

// -------------------------------------------------------------------------
// Issue proposals (Decision 8) — the browser-side confirm/dismiss half
// -------------------------------------------------------------------------

// GetChatProposal loads a PENDING proposal for the browser confirm/dismiss flow,
// scoped to the requesting user through the owning chat run. A proposal that is not
// pending is ErrProposalNotPending (rejected before any forge write, closing the
// common double-click); an unknown/foreign/non-chat proposal is ErrProposalNotFound.
func (s *Service) GetChatProposal(ctx context.Context, userID, runID, propID uuid.UUID) (store.GetChatProposalForConfirmRow, error) {
	row, err := s.q.GetChatProposalForConfirm(ctx, store.GetChatProposalForConfirmParams{
		ID: propID, RunID: runID, UserID: userID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return store.GetChatProposalForConfirmRow{}, ErrProposalNotFound
		}
		return store.GetChatProposalForConfirmRow{}, err
	}
	if row.Status != "pending" {
		return store.GetChatProposalForConfirmRow{}, ErrProposalNotPending
	}
	return row, nil
}

// ClaimProposalForConfirm is claim-first confirmation phase 1 (M3, audit Minor #1):
// it atomically moves a PENDING proposal to 'confirming' BEFORE the handler's forge
// CreateIssue, user-scoped through the owning chat run, so of two concurrent confirms
// exactly one wins the claim (the other gets ErrProposalNotPending). It returns the
// draft the handler writes to the forge. On the 0-row path it does one follow-up read
// to tell not-found/not-owned (ErrProposalNotFound → 404) from already-resolved-or-
// in-flight (ErrProposalNotPending → 409).
func (s *Service) ClaimProposalForConfirm(ctx context.Context, userID, runID, propID uuid.UUID) (store.ClaimProposalForConfirmRow, error) {
	row, err := s.q.ClaimProposalForConfirm(ctx, store.ClaimProposalForConfirmParams{
		ID: propID, RunID: runID, UserID: userID,
	})
	if err == nil {
		return row, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return store.ClaimProposalForConfirmRow{}, err
	}
	// The claim matched no pending row: distinguish a genuinely absent/foreign
	// proposal from one that exists but is no longer pending (resolved or a
	// concurrent confirm in flight).
	if _, gerr := s.q.GetChatProposalForConfirm(ctx, store.GetChatProposalForConfirmParams{
		ID: propID, RunID: runID, UserID: userID,
	}); gerr != nil {
		if errors.Is(gerr, pgx.ErrNoRows) {
			return store.ClaimProposalForConfirmRow{}, ErrProposalNotFound
		}
		return store.ClaimProposalForConfirmRow{}, gerr
	}
	return store.ClaimProposalForConfirmRow{}, ErrProposalNotPending
}

// ConfirmProposal is claim-first phase 2: stamp the created issue iid after the forge
// CreateIssue succeeded. Guarded on status='confirming' (the state
// ClaimProposalForConfirm left the row in), so it only ever settles a proposal this
// same flow claimed.
func (s *Service) ConfirmProposal(ctx context.Context, propID uuid.UUID, issueIID int64) error {
	if _, err := s.q.MarkProposalConfirmed(ctx, store.MarkProposalConfirmedParams{
		ID:              propID,
		CreatedIssueIid: pgtype.Int8{Int64: issueIID, Valid: true},
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrProposalNotPending
		}
		return err
	}
	return nil
}

// RevertProposalToPending returns a claimed ('confirming') proposal to 'pending' when
// a step after the claim failed (repo gone, forge build, forge CreateIssue), so the
// user can retry or dismiss it. Best-effort: the caller logs a non-nil error but the
// user still sees the underlying failure.
func (s *Service) RevertProposalToPending(ctx context.Context, propID uuid.UUID) error {
	_, err := s.q.RevertProposalToPending(ctx, propID)
	return err
}

// DismissProposal flips a proposal to dismissed. Status-only — it NEVER touches the
// forge (Decision 8: dismissing provably writes nothing).
func (s *Service) DismissProposal(ctx context.Context, propID uuid.UUID) error {
	if _, err := s.q.MarkProposalDismissed(ctx, propID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrProposalNotPending
		}
		return err
	}
	return nil
}

// CreateProposal creates a PENDING issue proposal from the worker's propose_issue
// tool (M3, Decision 8). It NEVER touches the forge — only the browser's confirm
// does. It verifies the target run is the worker's user's chat run and still
// non-terminal, that repo_id is a repo that user owns, and that the run is under the
// per-run pending cap. labelsJSON is the already-marshaled JSON array (the handler
// validated the label bounds).
func (s *Service) CreateProposal(ctx context.Context, wkr store.Worker, runID, repoID uuid.UUID, title, description string, labelsJSON []byte) (store.IssueProposal, error) {
	run, err := s.q.GetRunByIDForUser(ctx, store.GetRunByIDForUserParams{ID: runID, UserID: wkr.UserID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return store.IssueProposal{}, ErrRunNotFound
		}
		return store.IssueProposal{}, err
	}
	if run.Kind != runkind.Chat {
		return store.IssueProposal{}, ErrProposalRunNotChat
	}
	if terminalStatuses[run.Status] {
		return store.IssueProposal{}, ErrRunTerminal
	}
	// The target issue repo must belong to the same user (never trust a worker-
	// supplied repo_id blindly).
	prow, err := s.q.GetRepoForUser(ctx, store.GetRepoForUserParams{ID: repoID, UserID: wkr.UserID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return store.IssueProposal{}, ErrRepoNotFound
		}
		return store.IssueProposal{}, err
	}
	// PRD 4173 D13: a proposal for a never-enabled repo could never be confirmed.
	if err := store.RefuseNeverEnabled(prow.AwaitingFirstEnable, prow.IssueSourceLocked); err != nil {
		return store.IssueProposal{}, err
	}
	count, err := s.q.CountPendingProposalsForRun(ctx, runID)
	if err != nil {
		return store.IssueProposal{}, err
	}
	if count >= MaxPendingProposalsPerRun {
		return store.IssueProposal{}, ErrProposalCapReached
	}
	return s.q.CreateIssueProposal(ctx, store.CreateIssueProposalParams{
		RunID: runID, RepoID: repoID, Title: title, Description: description, Labels: labelsJSON,
	})
}

// ResolveRepoForWorker resolves a repo PATH (path_with_namespace) to its internal id,
// scoped to the worker's user — the propose_issue tool sends the repo path the read
// endpoints expose, never an internal UUID (Decision 7). An unknown or non-owned path
// is ErrRepoNotFound.
func (s *Service) ResolveRepoForWorker(ctx context.Context, wkr store.Worker, repoPath string) (uuid.UUID, error) {
	id, err := s.q.GetRepoIDByPathForUser(ctx, store.GetRepoIDByPathForUserParams{Path: repoPath, UserID: wkr.UserID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, ErrRepoNotFound
		}
		return uuid.Nil, err
	}
	return id, nil
}

// ListRunsForWorker returns a bounded, newest-first list of the worker's USER's runs
// (both kinds — the chat agent investigates issue runs too), Decision 7. limit is
// clamped to [1, workerRunsMaxLimit].
func (s *Service) ListRunsForWorker(ctx context.Context, wkr store.Worker, limit int) ([]store.ListRunsForWorkerUserRow, error) {
	return s.q.ListRunsForWorkerUser(ctx, store.ListRunsForWorkerUserParams{
		UserID: wkr.UserID,
		Lim:    clampLimit(limit, workerRunsDefaultLimit, workerRunsMaxLimit),
	})
}

// GetRunForWorker returns one run's detail scoped to the worker's user; a foreign or
// unknown id is ErrRunNotFound (404), never a bare run_id lookup (Decision 7).
func (s *Service) GetRunForWorker(ctx context.Context, wkr store.Worker, runID uuid.UUID) (store.GetRunForWorkerUserRow, error) {
	row, err := s.q.GetRunForWorkerUser(ctx, store.GetRunForWorkerUserParams{ID: runID, UserID: wkr.UserID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return store.GetRunForWorkerUserRow{}, ErrRunNotFound
		}
		return store.GetRunForWorkerUserRow{}, err
	}
	return row, nil
}

// ListRunMessagesForWorker returns a bounded page of a run's messages after a seq.
// Authorization is enforced first (the run must be the worker's user's — a foreign id
// is ErrRunNotFound), so this is never a bare run_id message read (Decision 7).
func (s *Service) ListRunMessagesForWorker(ctx context.Context, wkr store.Worker, runID uuid.UUID, afterSeq int32, limit int) ([]store.RunMessage, error) {
	if _, err := s.q.GetRunByIDForUser(ctx, store.GetRunByIDForUserParams{ID: runID, UserID: wkr.UserID}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrRunNotFound
		}
		return nil, err
	}
	return s.q.ListRunMessagesForWorkerPage(ctx, store.ListRunMessagesForWorkerPageParams{
		RunID:    runID,
		AfterSeq: afterSeq,
		Lim:      clampLimit(limit, workerMessagesDefaultLimit, workerMessagesMaxLimit),
	})
}

// Worker read paging bounds (Decision 7: bounded responses).
const (
	workerRunsDefaultLimit     = 50
	workerRunsMaxLimit         = 50
	workerMessagesDefaultLimit = 200
	workerMessagesMaxLimit     = 200
)

// clampLimit returns limit clamped to [1, max] as an int32, or def when limit <= 0
// (unset). max is a small worker paging cap well within int32; the explicit
// math.MaxInt32 guard on the cast makes it provable to the integer-conversion
// analyzers (gosec G115 / CodeQL go/incorrect-integer-conversion), mirroring
// submit.go's scope-ceiling guard. The >MaxInt32 arm is unreachable for these caps.
func clampLimit(limit, def, max int) int32 {
	if limit <= 0 {
		limit = def
	}
	if limit > max {
		limit = max
	}
	if limit < 0 || limit > math.MaxInt32 {
		return 0
	}
	return int32(limit)
}

// -------------------------------------------------------------------------
// helpers
// -------------------------------------------------------------------------

func validateChatMessage(trimmed string) error {
	if trimmed == "" {
		return ErrEmptyChatMessage
	}
	if len(trimmed) > MaxChatMessageBytes {
		return ErrChatMessageTooLarge
	}
	return nil
}

// deriveChatTitle turns the first message into a short conversation title: the
// first non-empty line, terminal-safety stripped, collapsed whitespace, truncated
// to maxChatTitleRunes with an ellipsis. The termsafe.CellText strip removes
// terminal-control and bidi runes (which strings.Fields does not, as they are not
// IsSpace) so a crafted message cannot inject escapes into the cross-tenant admin
// runs listing (#213). Empty input yields a stable fallback (the caller has already
// rejected an empty message, so this only guards a whitespace-only first line).
func deriveChatTitle(message string) string {
	line := message
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	line = termsafe.CellText(line)                 // strip terminal-control/bidi runes; fold tab/newline to space (#213)
	line = strings.Join(strings.Fields(line), " ") // collapse the resulting whitespace runs
	if line == "" {
		return "New chat"
	}
	if utf8.RuneCountInString(line) > maxChatTitleRunes {
		runes := []rune(line)
		line = strings.TrimSpace(string(runes[:maxChatTitleRunes])) + "…"
	}
	return line
}

// uuidPtr formats a nullable uuid column as a *string (nil when NULL), the DTO /
// wire convention for an optional id.
func uuidPtr(u pgtype.UUID) *string {
	if !u.Valid {
		return nil
	}
	s := uuid.UUID(u.Bytes).String()
	return &s
}

// claimChatRun takes a fresh statement snapshot after locking the worker, matching
// ordinary and checker intake. Assembly runs after commit, outside the worker lock.
func (s *Service) claimChatRun(ctx context.Context, wkr store.Worker, params store.ClaimChatRunParams) (store.Run, error) {
	if s.txBeginner == nil {
		return s.q.ClaimChatRun(ctx, params)
	}
	tx, err := s.txBeginner.Begin(ctx)
	if err != nil {
		return store.Run{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
		return store.Run{}, err
	}
	q := store.New(tx)
	if _, err := q.GetWorkerForUpdate(ctx, wkr.ID); err != nil {
		return store.Run{}, err
	}
	current, err := q.GetWorkerByID(ctx, wkr.ID)
	if err != nil {
		return store.Run{}, err
	}
	params.IsEphemeral = current.Ephemeral
	// PRD #4320 module 5: the provider clause reads the claimant's stored capabilities, re-read here
	// under the claimant row lock exactly like ClaimRun's.
	params.WorkerProtocolCaps = current.ProtocolCapabilities
	if current.IsolatedLane {
		return store.Run{}, pgx.ErrNoRows
	}
	run, err := q.ClaimChatRun(ctx, params)
	if err != nil {
		return store.Run{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return store.Run{}, err
	}
	return run, nil
}
