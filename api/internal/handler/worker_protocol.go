package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/httpx"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/termsafe"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
	"github.com/vtmocanu/uzi/api/internal/workertmpl"
)

// maxSelfReportedBytes caps a worker's free-form self-reported string fields
// (version) before they reach the DB / worker-list UI. Generous for any real
// version string, tight enough to bound abuse.
const maxSelfReportedBytes = 64

// sanitizeSelfReported bounds an untrusted worker-reported string: trim, drop
// control AND format characters (so no terminal escape and no bidi override reaches
// a log, a terminal or the UI), and truncate to max bytes (the length check runs
// after each whole rune is written, so it never splits a multi-byte rune — the cap
// is max..max+3 bytes). It sanitizes rather than rejects — these fields are
// observability, and a register must never fail over cosmetic input (it would wedge
// the worker's retry loop).
//
// The Cf half is issue #124 at the SOURCE, and this function is where its headline
// case lands: it carries a review recommendation's `Target` (judge_worker.go:369),
// which is a FILENAME. Cc and Cf are disjoint categories, so IsControl alone never
// saw U+202E — meaning a judge could persist a target that visually names a
// different file than the one it points at, and every reader downstream (web, CLI,
// TUI) inherited it. The predicate now matches sanitizeTTY (api/cmd/uzi/run.go:524)
// and hasUnsafeChar (workersvc/agent_selection.go:236); those two and this are the
// codebase's one answer to "unsafe in untrusted display text".
//
// NO whitespace exception here, deliberately, and that is the difference from
// termsafe.SanitizeBounded (which keeps \n and \t) rather than an oversight: these are
// single-line identifiers — a worker version, a pod phase, a target — where a
// newline is already something to drop.
func sanitizeSelfReported(s string, max int) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	for _, r := range s {
		if termsafe.Unsafe(r) {
			continue
		}
		b.WriteRune(r)
		if b.Len() >= max {
			break
		}
	}
	// TRIM AGAIN, and the order is the whole point. TrimSpace above runs BEFORE the strip,
	// and Cf is not White_Space — so one format character at each edge shields the adjacent
	// ASCII space from the trim, the loop then removes the Cf, and the space survives.
	// Measured: "<ZWSP>  api/foo.go  <ZWSP>" came out as "  api/foo.go  " while the plain
	// "  api/foo.go  " came out clean, which is what makes it a defect rather than a choice.
	//
	// It matters here beyond tidiness because this function guards `target`, a COORDINATE:
	// " api/foo.go " and "api/foo.go" are different (category, target) pairs, so the same
	// recommendation raised on two runs — one Cf-padded, one not — becomes two backlog
	// groups a human reads as identical. Newly reachable as of the Cf strip, and it now
	// looks CLEAN rather than obviously junk, which is worse.
	return strings.TrimSpace(b.String())
}

// canonicalizeTargetRe matches any run of ASCII whitespace or ASCII punctuation, which
// canonicalizeTarget collapses to a single ASCII space. BOTH POSIX classes here —
// [:space:] and [:punct:] — are ASCII-ONLY in Go's RE2, and that narrowness is deliberate
// on two counts. First, folding cosmetic ASCII drift ("git-identity" ↔ "git identity",
// "foo.bar" ↔ "foo bar") must not reach into any script's letters or digits, so it can
// never fuse two adjacent words into one token. Second — the load-bearing property for the
// issue-#232 fix — it mirrors the 00097 backfill's regexp_replace(target COLLATE "C",
// '[[:space:][:punct:]]+', ' ', 'g') EXACTLY: the COLLATE "C" forces Postgres's POSIX
// classes to the same ASCII-only classes RE2 uses, so ingest and the historical rows fold
// byte-for-byte identically regardless of the production DB's UTF-8 locale.
var canonicalizeTargetRe = regexp.MustCompile(`[[:space:][:punct:]]+`)

// asciiLowerTarget lowercases ONLY ASCII bytes 'A'–'Z' → 'a'–'z', leaving every other byte
// untouched. The byte loop is safe for UTF-8: every byte of a multi-byte sequence has its
// high bit set, so no continuation byte can ever fall in the 'A'–'Z' range. This is
// DELIBERATELY not strings.ToLower (which is Unicode-aware): the fold must agree
// byte-for-byte with the 00097 backfill's lower(... COLLATE "C"), which is ASCII-only, and
// Postgres's locale-dependent Unicode lowercasing cannot be matched to Go's Unicode tables
// portably. Non-ASCII bytes pass through unchanged on both sides.
func asciiLowerTarget(s string) string {
	var b []byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			if b == nil {
				b = []byte(s)
			}
			b[i] = c + ('a' - 'A')
		}
	}
	if b == nil {
		return s
	}
	return string(b)
}

// canonicalizeTarget folds a recommendation target's COSMETIC drift so the same finding
// phrased with different casing/whitespace/punctuation collapses to one (category, target)
// coordinate — the exact key the cross-run backlog dedup and the disposition/filed-issue
// joins already match on (issue #232). "Worker Git-Identity Setup " and
// "worker  git-identity   setup" both become "worker git identity setup".
//
// Canonicalization is ASCII-ONLY and byte-deterministic: ASCII-lowercase A–Z, collapse
// every run of ASCII whitespace/punctuation (RE2 POSIX classes, ASCII-only) to one ASCII
// space, trim ASCII spaces. It folds ONLY those three cosmetic axes and DELIBERATELY does
// NOT reorder tokens, drop stopwords, or stem. That restraint is the whole safety argument,
// not a shortcut: this feeds a TRIAGE backlog, and over-merge (collapsing two genuinely
// different findings into one row a human then reads as identical) is the unsafe failure
// mode, strictly worse than under-merge (a cosmetic duplicate the human skims past).
// "worker clone setup (git identity)" and "worker runner clone setup" must stay distinct,
// and they do — nothing here moves or removes a word.
//
// It DELIBERATELY does NOT Unicode-NFC-normalize, Unicode-lowercase, or Unicode-trim —
// because it must agree BYTE-FOR-BYTE with the 00097 backfill SQL,
// lower(btrim(regexp_replace(target COLLATE "C", '[[:space:][:punct:]]+', ' ', 'g'))), and
// Postgres's locale-dependent Unicode class/lower/trim semantics cannot be matched to Go's
// Unicode tables portably. Non-ASCII bytes pass through UNCHANGED on both sides — an
// under-merge (the safe direction; over-merge is the unsafe one). The COLLATE "C" on the
// SQL side is what makes Postgres's POSIX classes, btrim and lower ASCII-only, so a value
// ingested today folds to exactly the coordinate the migration produced for the historical
// rows, no matter the DB locale or any Go/glibc Unicode-table difference.
//
// It runs AFTER sanitizeSelfReported + ScrubSecrets at ingest (judge_worker.go), so the
// control/Cf strip and secret redaction have already run on this string.
//
// `max` mirrors sanitizeSelfReported/termsafe.SanitizeBounded's (s, max) shape and re-bounds to
// the caller's cap. Today's sole caller passes ReviewTargetMaxBytes, so unparam flags it —
// suppressed below because the parameter is the byte-bound contract the plan requires and
// keeps this uniform with the two sibling scrubbers it runs beside on the ingest path.
//
//nolint:unparam // max is the byte-bound contract, uniform with the sibling scrubbers (see above)
func canonicalizeTarget(s string, max int) string {
	s = asciiLowerTarget(s)                           // ASCII-only lowercasing (A–Z); non-ASCII bytes untouched
	s = canonicalizeTargetRe.ReplaceAllString(s, " ") // ASCII whitespace/punct runs → one space
	s = strings.Trim(s, " ")                          // trim ASCII space (0x20) ONLY, matching Postgres btrim's default
	// Re-apply the byte bound rune-safely. This is now genuinely belt-and-suspenders: the
	// ASCII-only transforms above NEVER grow the byte length (folding runs and trimming only
	// shorten; ASCII-lower is 1:1), and the input already passed sanitizeSelfReported's byte
	// cap — so this branch never fires in practice. It stays rune-safe if it ever does: back
	// the cut off to the nearest rune boundary ≤ max, mirroring sanitizeSelfReported's
	// whole-rune cap style, then trim ASCII spaces again in case the cut exposed a fresh edge.
	if len(s) > max {
		cut := max
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = strings.Trim(s[:cut], " ")
	}
	return s
}

// maxPackBytes caps a checkpoint publish's raw packfile body (PRD #122 M8). Sized
// generously — a milestone delta is a handful of commits, but a checkpoint after a
// long turn can be larger — while bounding an abusive/garbled worker. The api reads
// the whole body into memory before handing it to the go-git broker, so this is
// also the memory ceiling per in-flight publish.
const maxPackBytes = 64 << 20 // 64 MiB

// checkpointTipRe matches exactly a 40-char lowercase-hex SHA-1 — the only shape a
// git object id takes on the wire. It is validated at the handler so a malformed
// tip is a 400 (a worker bug) and never reaches the broker as a would-be object id.
var checkpointTipRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// checkpointAttestedSourceRe matches a full lowercase-hex object id, SHA-1 (40) or SHA-256 (64):
// the source OID a --require-base flight attests (issue #3194). Never a prefix.
var checkpointAttestedSourceRe = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// WorkerRegister brings the worker online (and recovers any runs it orphaned by
// restarting). Accepts an optional {version} body.
func (h *Handler) WorkerRegister(w http.ResponseWriter, r *http.Request) {
	wkr, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	var req struct {
		Version string `json:"version"`
		// Name never overwrites the user-chosen label. Hosted workers may carry
		// reserved pod identity evidence in uzi-pod:<UUID>.
		Name string `json:"name"`
		// Template is the worker's self-reported image template (PRD #18). Unlike
		// Name, it IS read + persisted (as template_reported): it is observability
		// the server surfaces and badges drift on, never an authn/authz input.
		// Optional — an older image omits it and the column stays NULL.
		Template string `json:"template"`
		// MaxConcurrentRuns is the worker's advertised concurrency cap (PRD #42
		// Decisions 3 & 10): observability the server records and the UI renders as
		// "N/M runs", never enforced server-side. Optional — an older image (and
		// every M3a worker, before the M2 agent starts sending it) omits it and the
		// column stays NULL. A pointer so absent (NULL) is distinct from a sent 0.
		MaxConcurrentRuns  *int `json:"max_concurrent_runs"`
		MaxCrossCheckSlots *int `json:"max_cross_check_slots"`
		// Capabilities is the worker's self-reported REACHABLE capability set (PRD #83
		// Q1: today only ["docker"], meaning a daemon sidecar is reachable). Threaded
		// into wsvc.Register (PRD #84 M1), which UNIONs it with the template-derived
		// caps and passes the result through the server-owned capability.Filter before
		// persisting to workers.capabilities — so an unknown/garbled name here is
		// dropped, never stored, and the register never 400s over this field.
		Capabilities []string `json:"capabilities"`
		// ProtocolCapabilities is the worker's self-reported PROTOCOL capability set
		// (PRD #1226 M1, D2: today ["completion_interlock_v1"], meaning this image
		// implements the structural completion protocol). Threaded into wsvc.Register,
		// which passes it through the server-owned capability.FilterProtocol before
		// persisting to workers.protocol_capabilities — a SEPARATE column from
		// workers.capabilities, so a protocol string never leaks into the scheduler
		// vocabulary or the web capability picker. An unknown/garbled name here is
		// dropped, never stored, and the register never 400s over this field.
		ProtocolCapabilities []string `json:"protocol_capabilities"`
		// ActiveSnapshot is the worker's active-run snapshot (PRD #1390 M2a). #1390's worker
		// NEVER sends it on register — the path exists for #1391's restart-replay of pending
		// outcomes (it is the one snapshot exempt from the nonce check). Captured as an isolated
		// json.RawMessage, parsed defensively below, so a malformed body can never 400 the
		// register (a register that fails over soft input wedges the worker's retry loop).
		ActiveSnapshot json.RawMessage `json:"active_snapshot"`
	}
	if err := httpx.DecodeJSON(r, &req); err != nil && !errors.Is(err, io.EOF) {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	// template is untrusted worker self-report bound for the DB + web UI. Bound it
	// to a tight charset (workertmpl.WellFormed) and DROP anything else to empty
	// (persisted as NULL) rather than 400 — a soft observability field must never
	// wedge a worker's register-retry loop. Membership is NOT checked here: an
	// unknown-but-well-formed name is the drift signal, not an error.
	reported := strings.TrimSpace(req.Template)
	if reported != "" && !workertmpl.WellFormed(reported) {
		slog.Warn("worker reported a malformed template; dropping", "worker_id", wkr.ID.String())
		reported = ""
	}
	// version is the sibling self-reported field from the same join-token-
	// authenticated (but untrusted) worker, bound for the DB + worker list UI.
	// Cap + strip control AND format chars (Cc/Cf) so a hostile worker can't smuggle
	// unbounded text, terminal escapes, or a bidi override there. Sanitize (never
	// reject) — it is observability.
	version := sanitizeSelfReported(req.Version, maxSelfReportedBytes)
	// max_concurrent_runs is the sibling self-reported cap (PRD #42). It is pure
	// observability the server never enforces AND it flows into the fleet UI's
	// "N/M runs" math, so a nonsensical report must be neither trusted nor allowed
	// to wedge the register-retry loop: accept it only within a sane
	// workersvc.ValidAdvertisedConcurrentRuns band, else drop it to NULL (treat as
	// unadvertised) with a warn — like a malformed template, never a 400. The worker
	// validates ≥ 1 and warns above the documented soft ceiling before sending (M2);
	// this is the server-side backstop against a hostile/garbled report.
	if req.MaxCrossCheckSlots != nil && !workersvc.ValidAdvertisedCrossCheckSlots(*req.MaxCrossCheckSlots) {
		httpx.Error(w, http.StatusBadRequest, "max_cross_check_slots must be between 0 and 16")
		return
	}
	advertisedCap := req.MaxConcurrentRuns
	if advertisedCap != nil && !workersvc.ValidAdvertisedConcurrentRuns(*advertisedCap) {
		slog.Warn("worker reported an out-of-range max_concurrent_runs; dropping", "worker_id", wkr.ID.String(), "value", *advertisedCap)
		advertisedCap = nil
	}
	// An ephemeral (run-bound) worker can claim only its bound run (PRD #529
	// Decision 4: ClaimRun's is_ephemeral/ephemeral_run_id clause), so its effective
	// run-lane cap is 1 whatever it advertises (absent, 2, out of range). Clamped
	// here, server-side, so the stored cap does not depend on the worker image
	// version. Protocol refresh shares this clamp after validating its raw input.
	// Persistent workers keep their advertised cap (issue #1624).
	advertisedCap = workersvc.EffectiveConcurrentRuns(advertisedCap, wkr.Ephemeral)
	// A register-carried snapshot is parsed only when the feature is enabled; #1390's worker
	// never sends one, so this is nil in practice (the path is #1391's). An unparseable body
	// yields nil (dropped, logged) — never a register failure.
	var regSnapshot *workersvc.ActiveSnapshot
	if h.cfg.ActiveSnapshotDisabled {
		if req.ActiveSnapshot != nil {
			slog.Warn("worker register active snapshot dropped: feature disabled", "worker_id", wkr.ID.String())
		}
	} else {
		regSnapshot = parseActiveSnapshot(req.ActiveSnapshot, wkr.ID)
		if req.ActiveSnapshot != nil && string(req.ActiveSnapshot) != "null" && regSnapshot == nil {
			slog.Warn("worker register active snapshot dropped: parse rejected", "worker_id", wkr.ID.String())
		}
	}
	var podUID uuid.UUID
	// UI sanitization must not turn a different (or truncated) build version into
	// exact roll proof. Keep ordinary registration unchanged, but withhold the
	// incarnation binding when the version cannot be preserved verbatim.
	if wkr.Kind == "hosted" && version != "" && req.Version == version && strings.HasPrefix(req.Name, "uzi-pod:") {
		candidate := strings.TrimPrefix(req.Name, "uzi-pod:")
		if len(candidate) == 36 {
			podUID, _ = uuid.Parse(candidate)
		}
	}
	updated, registerNonce, err := h.wsvc.RegisterWithCrossCheckSlots(r.Context(), wkr, version, reported, advertisedCap, req.MaxCrossCheckSlots, req.Capabilities, req.ProtocolCapabilities, regSnapshot, podUID)
	if err != nil {
		slog.Error("worker register", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	// A hosted worker registering is the PROOF that its join token reached the pod
	// (PRD #58 Decision 3): RequireWorker resolved wkr by matching sha256(the token
	// this caller presented) against workers.token_hash, so getting here means a pod
	// holds the current token and it works. That — not any report from the controller
	// — is what licenses destroying the api's sealed copy.
	//
	// wkr.TokenHash, NOT updated.TokenHash: `wkr` is the row RequireWorker
	// authenticated against, so its hash is what this caller actually PROVED.
	// `updated` came back from RegisterWorker's RETURNING *, so its hash is a fresh
	// read that would already reflect a rotation committed during that round trip —
	// passing it would silently defeat the qualification and let this request destroy
	// a token it never held. The store statement re-checks the proved hash is still
	// current, so a mid-flight rotation matches zero rows and leaves the new token
	// pending for the pod that actually has it.
	//
	// Orchestrated here rather than inside workersvc on purpose: workersvc owns runs
	// and must not learn about hosted workers, and handler-level orchestration is this
	// repo's idiom. hsvc is nil unless hosting is enabled, and the Kind check keeps an
	// ordinary hand-run worker off this path entirely.
	//
	// Best-effort and NON-FATAL: this is buffer cleanup, and a worker that has already
	// registered successfully must never be failed because the cleanup did not land.
	// The TTL sweep is the backstop. WithoutCancel so a worker that disconnects the
	// instant its registration lands does not cancel its own cleanup — it would
	// self-heal on the retry and the TTL, but there is no reason to leave the buffer
	// sitting for an hour over a dropped connection.
	if h.hsvc != nil && updated.Kind == "hosted" {
		if err := h.hsvc.NoteRegistered(context.WithoutCancel(r.Context()), updated.ID, wkr.TokenHash); err != nil {
			slog.Error("note hosted worker registered", "worker_id", updated.ID.String(), "error", err)
		}
	}
	// worker_id is echoed for the worker's convenience; identity on every other
	// call comes from the Bearer token, never a URL path (M2 wire contract).
	//
	// protocol_features is the shared negotiation wire (PRD #1392 M1 / #1391 D8 / #1390 M2a):
	// the worker sends a gated wire extension only when its feature string appears here. A
	// just-registered worker holds nothing, so the overlay is a no-op, but the register
	// response is one of the WorkerDTO surfaces and stays uniform with the list/heartbeat
	// paths.
	dto := workerDTOFromWorker(updated, 0, false, "", h.version, h.cfg.HostedWorkerVersion, h.clock(), h.startedAt)
	h.overlayWorkerReports(&dto, updated.ID)
	// register_nonce (PRD #1390 M2a): the per-registration nonce every subsequent heartbeat and
	// claim snapshot must echo. Minted + persisted on the worker row inside Register's tx and
	// returned here. protocol_features gates whether the worker even sends snapshots, but the
	// nonce is issued unconditionally (harmless to an old worker, which ignores it).
	httpx.JSON(w, http.StatusOK, map[string]any{
		"worker_id":         updated.ID.String(),
		"worker":            dto,
		"protocol_features": h.advertisedFeatures(),
		"register_nonce":    registerNonce,
		// worker_outbox_max_pending (PRD #1391 Run B M3c): the server's terminal_pending outbox cap,
		// returned at register so the worker can size its own pending-outcome quota to match the
		// server's WORKER_OUTBOX_MAX_PENDING without a separate config channel.
		"worker_outbox_max_pending": h.cfg.WorkerOutboxMaxPending,
	})
}

// advertisedFeatures computes the protocol feature set for one response. The closure token is
// derived from the recovery service on every call, never cached: RecoveryService() runs before
// mountWorkerRoutes wires the limiter, so a boot-time snapshot would be stale.
func (h *Handler) advertisedFeatures() []string {
	return protocolFeatures(!h.cfg.ActiveSnapshotDisabled, h.cfg.HeldPublication, h.cfg.PublicationResume, h.recovery().PrerequisiteFinalEnabled())
}

// protocolFeatures is the set of optional wire-protocol behaviours this api implements,
// advertised on register and successful heartbeat responses — the negotiation wire workers read to
// decide which gated heartbeat/message extensions to send. Composed as a UNION of per-PRD
// slices, deduped — NEVER a single literal a sibling PRD would overwrite.
//
// 🔴 THE RULE, VERBATIM: each PRD adds its own slice at its landing rebase (union, never
// replace). PRD #1392 M1 adds `recovery_park_cause` and `recovery_release_exact_echo`;
// PRD #1391 Run A adds `heartbeat_outbox`; PRD #1247 adds `claim_generation_fence`.
//
// `claim_generation_fence` is a SERVER-SUPPORT advertisement, not an issue-ownership token:
// this api now implements the per-query claim-generation fence — a `credential_switch_v1`
// worker fails closed (ErrMissingClaimGeneration) if a mutating batch omits the generation.
// The advertisement is what lets a NON-capability (#1391-era) worker know it may stamp the
// field; a `credential_switch_v1` CAPABILITY worker stamps OPTIMISTICALLY regardless of this
// advertisement (its runs are fenced server-side, and a one-shot register may have missed the
// feature under rollout skew), and rides the strict-decode strip-and-retry fallback (PRD #1247
// fix round) on the message, /state and completion wires if it meets an api that predates the
// field. #1390 lands after #1247 and its own slice must preserve/dedupe
// this token, not activate it for the first time.
//
// `terminal_fence` (PRD #1391 Run B M3c) is Run B's own slice, added AFTER claim_generation_fence
// and BEFORE the conditional active_run_snapshot append. This api now implements the terminal
// fence — a terminal (completed/failed) report may stamp messages_through_seq and SetState refuses
// the transition (ErrMessagesPending / ErrGapUnrecoverable) until run_messages are contiguous
// through it — so advertising the token tells a fence-capable worker it may send the field. Returns
// a fresh slice so a caller cannot mutate the advertised set.
//
// `recovery_held_publication_v1` and `recovery_held_publication_v2` are appended last, in its own group, only while
// heldPublicationEnabled (= cfg.HeldPublication, UZI_HELD_PUBLICATION).
//
// `publication_resume_v1` (issue #1324) is appended in its own group only while
// publicationResumeEnabled (= cfg.PublicationResume, RUN_PUBLICATION_RESUME_ENABLED).
//
// `active_run_snapshot` (PRD #1390 M2a) is appended in its own group, gated on
// activeSnapshotEnabled (= !cfg.ActiveSnapshotDisabled). When the api is started with
// UZI_ACTIVE_SNAPSHOT_DISABLED set (the D7 rollback simulation) the token is omitted and the
// worker never sends the snapshot — the same shape an old worker sees.
//
// `recovery_prerequisite_closure_v1` (issue #3727) is the last group, gated on
// prerequisiteClosureEnabled (= the recovery service's PrerequisiteFinalEnabled(), evaluated per
// request by Handler.advertisedFeatures because the limiter is wired after boot).
func protocolFeatures(activeSnapshotEnabled, heldPublicationEnabled, publicationResumeEnabled, prerequisiteClosureEnabled bool) []string {
	groups := [][]string{
		{workersvc.ForgeCloneSuccessFeature},
		{workersvc.CapabilityEvidenceFeature},
		{"heartbeat_protocol_refresh_v1"},
		{"codex_account_admission_signal_v1"},
		{"codex_account_operation_admission_v1"},
		{"completion_non_closing_v1"},
		{"refresh_publication_context_v1"},
		{"completion_semantic_publication_v1"}, // PRD #1230 D4: independent of completion_non_closing_v1; advertises the semantic coverage park report
		{"dind_maintenance_v1"},
		{capability.HibernationInventoryV1}, // PRD #4208 M1: this api binds a worker's pre-scale-down volume inventory (the heartbeat's hibernation_inventory and hibernation_exclusion members)
		{"worker_memory_pressure_v1"},
		{"memory_park_settlement_v1"},        // issue #3639: this api accepts the memory-park settlement receipt and answers the claim body's memory_park_reference
		{"worker_memory_authority_claim_v1"}, // issue #3142: this api accepts the run-lane claim body's memory_authority member
		{"recovery_park_cause", "recovery_release_exact_echo", "recovery_inventory_v1", "recovery_completed_publication_v1", "recovery_archive_redundancy_v1"}, // PRD #1392 M1; issue #2625 adds the redundancy route
		{capability.RecoveryBindinglessClosedV1}, // Historical reads are independent of publication write switches.
		{capability.RecoveryRunOpenHoldsV1},      // Issue #3431: the worker holds read may carry the run-wide open-hold count.
		{"heartbeat_outbox"},                     // PRD #1391 M5, Run A
		{"heartbeat_outbox_root_unusable"},       // optional worker-global diagnostic
		{"worker_residue_quarantine"},            // issue #2213: this api accepts the heartbeat's residue_quarantine member
		{"claim_generation_fence"},               // PRD #1247 M5 (D11): this api fences message/report inserts on claim_generation for a credential_switch_v1 worker
		{"terminal_fence"},                       // PRD #1391 Run B M3c: this api fences a terminal transition on messages_through_seq contiguity
		// Issue #1766 M2: this api accepts {status:"recovery_wait", recovery_cause:"vault_locked"}
		// and stores the cause. Advertised UNCONDITIONALLY (no config gates the park): a worker
		// must see it before sending the cause, because an older api 400s an unknown recovery_cause.
		{"recovery_cause_vault_locked"},
		{"recovery_cause_codex_account_unavailable"},
		// PRD #1795 M1: this api accepts presentation_id / adopt_gate_revision on the
		// awaiting_approval report and answers the allocated gate_revision on its ACK. A worker
		// sends the new fields ONLY when it sees this token, because an older api's strict
		// decoder 400s an unknown field.
		{"gate_revision_v1"},
		{"milestone_reconciliation_v1"}, // accepts gate checkpoint witness; existing claim generation remains the fence
		{"plan_revision_retry_v1"},
		// PRD #1809 M5 (D6): this api accepts {status:"recovery_wait",
		// recovery_cause:"data_volume_full"} with the optional disk_park_preventive flag, stores
		// the cause and counts the park toward UZI_RUN_DISK_PARK_MAX. Advertised UNCONDITIONALLY
		// (no config gates the park; 0 only lifts the cap): a worker must see it before sending
		// the cause or the flag, because an older api 400s both.
		{"recovery_cause_codex_idle_stall_v1"},
		{"recovery_cause_retained_recovery_exhausted"},
		// Issue #4046: this api accepts retained_capacity_only on a retained_recovery_exhausted
		// park and holds it owner-side without counting it. A worker sends the marker ONLY after
		// seeing this token, because an older api's strict decoder 400s the unknown field.
		{workersvc.RetainedCapacityHoldFeature},
		// Issue #4177: this api accepts recovery_detail on a retained_recovery_adoption_failed park
		// and refuses Resume for the secret_remediation_active value. A worker sends the field ONLY
		// after seeing this token, because an older api's strict decoder 400s the unknown field.
		{workersvc.RecoveryDetailFeature},
		{workersvc.RetainedSourceEndHoldFeature},
		// Issue #3859: this api accepts the nested registration_evidence object on a `running`
		// report ({register_nonce, claim_generation, registration_epoch}) and answers
		// registration_evidence "recorded" | "refused" on the ACK, whether or not the status write
		// applied. Advertised UNCONDITIONALLY: a worker sends the object ONLY after seeing this
		// token, because an older api's strict decoder 400s the unknown field.
		{"run_registration_evidence_v1"},
		// Issue #4257: this api accepts the optional checkpoint_publication object on a `running`
		// report ({state, since, claim_generation, register_nonce, report_seq}), stores it as a
		// fenced, server-ordered fact and answers checkpoint_publication "recorded" | "cleared" |
		// "refused" | "unrecorded" on the ACK. Advertised UNCONDITIONALLY: a worker sends the object
		// ONLY after seeing this token, because an older api's strict decoder 400s the unknown field.
		{workersvc.CheckpointPublicationWithheldFeature},
		{"recovery_cause_retained_recovery_adoption_failed"},
		{"recovery_cause_data_volume_full"},
		// PRD #1733: this api accepts {status:"recovery_wait", recovery_cause:"provider_outage"}
		// with the optional productive_turns count, stores and counts the typed park, bounds an
		// unbroken streak of them in elapsed time, and may answer the park with status "paused"
		// (hold_reason provider_unavailable). Advertised UNCONDITIONALLY (RUN_PROVIDER_PARK_MAX_DURATION=0
		// only lifts the hold): a worker sends the typed body ONLY after seeing this token, both
		// because an older api's strict decoder 400s productive_turns and because only a worker
		// that handles a "paused" ack may receive one.
		{"recovery_cause_provider_outage"},
		// Issue #3767: this api accepts {status:"recovery_wait", recovery_cause:"anthropic_spend_limit"}
		// and parks it as an owner-held hold with a NULL retry. Advertised UNCONDITIONALLY: a worker
		// types the park only after seeing this token, because an older api answers an unknown
		// recovery_cause 400 and the worker would fail the run.
		{"recovery_cause_anthropic_spend_limit"},
		// Fenced ordinary and disk recovery parks can atomically consume completed-turn evidence.
		{"provider_progress_on_recovery_park_v1"},
		// PRD #1809 M6 (D8): this api accepts checkpoint_contains_latest on a park report (the
		// /state limit_wait / recovery_wait / paused reports and the wall-park report) and stores
		// it for display. Advertised UNCONDITIONALLY: an older api 400s the unknown field, so a
		// worker sends it only after seeing this token.
		{"run_checkpoint_durability"},
		// Issue #2085: this api accepts an optional folder (".claude/agents" or
		// ".codex/agents") on each repo_agents element of a /state report and stores it with
		// the roster. Advertised UNCONDITIONALLY: an older api's strict decoder 400s the
		// unknown field, so a worker sends it only after seeing this token.
		{"repo_agent_folder"},
		{workersvc.RepoAgentSourceFeature},
		{workersvc.PlanAgentSourceFeature},
		{"terminal_rejection_report"}, // Issue #1974 M1; independent of active snapshots.
		// Issue #3181: this api accepts {status:"credential_switch_held"} and
		// {status:"credential_switch_hold_settled"} (each with claim_generation AND the reporting worker's
		// register_nonce, a missing nonce being a 400) and answers them
		// with disposition "held" / "hold_settled". Advertised UNCONDITIONALLY: a worker sends
		// the two reports ONLY after seeing this token, because an older api 400s the unknown states.
		{"credential_switch_hold"},
		// Issue #4201: this api serves POST /api/worker/runs/{id}/credential-switch/apply, accepts
		// op_id on the credential_switch_failed and credential_switch_held reports, accepts
		// {status:"credential_switch_uncertain", claim_generation, register_nonce, op_id}, and accepts
		// a per-message credential_epoch_ordinal on the message append. Advertised UNCONDITIONALLY:
		// a worker applies a switch in place ONLY after seeing this token, because an older api 404s
		// the route and 400s the unknown fields and state.
		{workersvc.CredentialSwitchApplyFeature},
		{workersvc.CodexCredentialSwitchApplyFeature},
		{workersvc.CodexSwitchStoppedFeature},
		// Issue #3985: this api accepts {status:"clarification_settled", claim_generation,
		// clarification_settlement:{question_id, revision_input_id, gate_revision}} and answers it
		// with disposition "clarification_settled". It returns a plan cross-check run parked at
		// awaiting_input, after a clarification asked during a human revision was answered, to its
		// awaiting_approval gate. Advertised UNCONDITIONALLY: a worker sends the report ONLY after
		// seeing this token, because an older api 400s the unknown state and field.
		{"clarification_revision_settlement_v1"},
		// Issue #4479: this api accepts {status:"followup_finalize", claim_generation,
		// followup_park_seq}, answers an applied or replayed admission with disposition
		// "followup_finalize_admitted" and a refusal with a 409 {applied:false, reason} where reason
		// is followup_pending, cancel_pending or followup_finalize_refused, and echoes
		// followup_park_seq on the awaiting_followup park ACK. It moves a parked interactive task run
		// back to running just before the worker finalizes it. Advertised UNCONDITIONALLY: a worker
		// sends the report ONLY after seeing this token, because an older api 400s the unknown state
		// and field.
		{"followup_finalize_admission_v1"},
		// Issue #5068: this api accepts {status:"plan_approval_expired", claim_generation,
		// messages_through_seq, plan_approval_expiry:{gate_revision}} and decides the run's outcome
		// in one typed transaction: applied (200, terminal_outcome "plan_expiry", the run ends
		// 'cancelled' with stop_reason 'plan approval timed out') or a 409 {applied:false, reason}
		// with reason gate_changed, owner_verdict, expiry_refused or verdict_pending (a stale claim
		// keeps the stale_claim disposition). It also carries terminal_outcome (plan_expiry or
		// owner_cancel) on the ACK of a report whose run ended cancelled and on the /inputs
		// terminal_cancelled reply, and plan_expired on the ownership probe. Advertised
		// UNCONDITIONALLY: a worker sends the report ONLY after seeing this token, because an older
		// api 400s the unknown state and field.
		{workersvc.PlanApprovalExpiryFeature},
		// Issue #5142: this api serves GET and POST /api/worker/runs/{id}/eval-wall (the worker reads its eval
		// trial's raised wall deadline and acknowledges the deadline it armed or refused) and marks every
		// eval trial claim eval_trial.wall_extendable with run_timeout_seconds raised to the largest eval
		// limit. Advertised UNCONDITIONALLY: a worker calls the routes ONLY after seeing this token, because
		// an older api answers them 404.
		{workersvc.EvalWallFeature},
		// Issue #3607: this api accepts the compact provider policy hold report and the owner
		// policy Resume. Advertised UNCONDITIONALLY; a worker negotiates the protocol by
		// registering the same capability, and the claim SQL fences policy-held runs to workers
		// that registered it.
		{capability.ProviderPolicyHoldV1},
		// Issue #4838: this api accepts publication_hold_reason "publication_forge_auth_rejected" on a
		// publication park report, stamps the same-generation fence, answers the applied hold with a
		// publication_hold_receipt {reason, claim_generation} on the ACK, and serves recovery_wait_cause,
		// recovery_wait_phase, publication_hold_reason and publication_auth_hold_generation on the
		// worker ownership probe. Advertised UNCONDITIONALLY: a worker reports the new reason ONLY
		// after seeing this token, because an older api answers an unknown hold reason 400.
		{workersvc.PublicationHoldForgeAuthFeature},
		// Issue #4918: this api accepts recovery_detail_reason and recovery_detail_finding on an
		// adoption-refusal park report and stores them as diagnostics after the park committed. They
		// never gate the park, its ACK, Resume or any SQL fence, and a malformed value is dropped
		// with a fixed log code, never a refusal. Advertised UNCONDITIONALLY: a worker sends the two
		// fields ONLY after seeing this token, because an older api answers the unknown fields 400.
		{workersvc.RecoveryDetailEvidenceFeature},
	}
	if publicationResumeEnabled {
		// Issue #1324: this api accepts NEW publication intents. Omitted when
		// RUN_PUBLICATION_RESUME_ENABLED is off, which refuses new enrollment only: an existing
		// enrollment keeps its candidate updates, and publication_resume still rides the claim of
		// a capable worker.
		groups = append(groups, []string{workersvc.PublicationResumeFeature})
	}
	if activeSnapshotEnabled {
		groups = append(groups, []string{"active_run_snapshot", capability.PendingOutcomeScopedClaimV1}) // PRD #1390 M2a
	}
	if heldPublicationEnabled {
		// Issue #2545: this api accepts the step-A held-work upload. Its own group, separate from
		// the worker capability of the same name, and omitted when UZI_HELD_PUBLICATION is off so
		// a worker defers nothing and takes the archive path. Step B needs no advertisement.
		groups = append(groups, []string{"recovery_held_publication_v1", "recovery_held_publication_v2"})
	}
	if prerequisiteClosureEnabled {
		// Issue #3727: this api releases a thin guarded capture against its pinned closure.
		// Its own trailing group, true only while recovery Service.PrerequisiteFinalEnabled()
		// holds (knob has github, port wired, limiter wired).
		groups = append(groups, []string{capability.RecoveryPrerequisiteClosureV1})
	}
	seen := make(map[string]bool)
	out := make([]string, 0)
	for _, g := range groups {
		for _, f := range g {
			if !seen[f] {
				seen[f] = true
				out = append(out, f)
			}
		}
	}
	return out
}

// maxWorkerCPUPct clamps a worker's self-reported CPU percentage (PRD #49 Decision
// 5): 100% × 64 CPUs. The worker is the least-trusted component and can report
// anything; stats are display-only, so this is an absurd-value ceiling that also keeps
// a hostile 6400000% out of the DOM (the UI additionally clamps the bar to 100%), not
// a policy limit.
const maxWorkerCPUPct = 100 * 64

// WorkerHeartbeat refreshes liveness and records the worker's latest resource sample
// (PRD #49). Accepts an optional {version, stats} body.
func (h *Handler) WorkerHeartbeat(w http.ResponseWriter, r *http.Request) {
	wkr, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	// Decode contract (PRD #49 Decision 3), mirroring register EXACTLY so a strict
	// decoder never bricks the fleet: declare `version` (accepted, ignored — every
	// current worker already sends {"version":...} and DisallowUnknownFields would 400
	// it otherwise, marking the whole fleet stale within the sweeper window), tolerate
	// an empty body via io.EOF, and capture `stats` as a json.RawMessage so a malformed
	// NUMBER inside it can never abort THIS decode. A literal float64 field would 400
	// the entire heartbeat on 1e999 / int64-overflow before any validation runs — one
	// bad telemetry number becoming a self-DoS. Liveness must never hinge on telemetry
	// hygiene, so the stats are parsed defensively in a second step below.
	var req struct {
		Version         string          `json:"version"`
		Stats           json.RawMessage `json:"stats"`
		ProtocolRefresh json.RawMessage `json:"protocol_refresh"`
		// Outbox is the per-run outbox depth (PRD #1391 M5), its OWN isolated
		// json.RawMessage exactly like Stats and for the same reason: a malformed or
		// oversized report must drop the depth WITHOUT failing the heartbeat's liveness.
		// The worker sends it only when the register response advertised
		// `heartbeat_outbox` AND a run has depth, so an older api never sees it and a
		// current worker on a rolled-back api strips it on the generic-400 retry (D8).
		Outbox                  json.RawMessage                    `json:"outbox"`
		OutboxRootUnusable      json.RawMessage                    `json:"outbox_root_unusable"`
		DindMeter               json.RawMessage                    `json:"dind_meter"`
		DindMaintenanceReadyACK *workersvc.DindMaintenanceReadyACK `json:"dind_maintenance_ready_ack"`
		// HibernationCachePruneReport (PRD #4206) is the agent's report on its hibernation
		// cache prune attempt, a sibling of the maintenance ACK and never a kind inside it.
		HibernationCachePruneReport *workersvc.HibernationCachePruneReport `json:"hibernation_cache_prune_report"`
		// ActiveSnapshot is the worker's active-run snapshot (PRD #1390 M2a), its OWN isolated
		// json.RawMessage like Stats/Outbox and for the same reason: a malformed body must drop
		// the snapshot WITHOUT failing the heartbeat's liveness. The worker sends it only when
		// the register response advertised `active_run_snapshot`. When the api is started with
		// UZI_ACTIVE_SNAPSHOT_DISABLED (D7's rollback simulation) it is not advertised, and a
		// heartbeat that still carries it is 400'd below — exactly the generic 400 that triggers
		// the worker's strip-and-retry fallback.
		ActiveSnapshot json.RawMessage `json:"active_snapshot"`
		// ResidueQuarantine (issue #2213) is the worker's latched residue quarantine, its
		// OWN isolated json.RawMessage like Outbox: a malformed member drops the report
		// without failing the heartbeat's liveness. The worker sends it only while latched
		// and only after the register response advertised `worker_residue_quarantine`.
		ResidueQuarantine json.RawMessage `json:"residue_quarantine"`
		// HibernationExclusion (PRD #4208 M1) is the worker's report that it still holds, or
		// has lost, the writer exclusion its volume inventory was taken under. A malformed member
		// is answered 400 rather than dropped. The whole heartbeat is refused, so the agent's
		// strip-and-retry fallback resends it without its extension members: a held=false can be
		// dropped there and liveness is kept. The consequence is an unproven exclusion, not a hidden
		// one: no exclusion-final follows, so the inventory is never confirmed as still held.
		HibernationExclusion *workersvc.HibernationExclusionReport `json:"hibernation_exclusion"`
	}
	if err := httpx.DecodeJSON(r, &req); err != nil && !errors.Is(err, io.EOF) {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	var exclusion *workersvc.HibernationExclusion
	if req.HibernationExclusion != nil {
		var perr error
		if exclusion, perr = req.HibernationExclusion.Parse(); perr != nil {
			httpx.Error(w, http.StatusBadRequest, "invalid request body")
			return
		}
	}
	// Second step: validate + clamp the isolated stats (Decision 5). A malformed or
	// invalid sample drops to nil (columns written NULL) and the heartbeat still 200s.
	stats := parseWorkerStats(req.Stats, wkr.ID)
	if stats != nil && len(req.DindMeter) > 0 {
		var meter workersvc.DindMeter
		if json.Unmarshal(req.DindMeter, &meter) == nil {
			stats.DindMeter = &meter
		}
	}
	// Same defensive second step for the isolated outbox (PRD #1391 M5): validate
	// drop-not-fail and hand the parsed entries to the service, which records them in
	// its in-process tracker. An absent/empty/malformed body yields nil — which CLEARS
	// the worker's tracked depth (the "clears on the next empty report" contract) — and
	// the 200 stands.
	outbox := parseWorkerOutbox(req.Outbox, wkr.ID)
	// Active-run snapshot (PRD #1390 M2a, D7). When the feature is DISABLED, a heartbeat carrying
	// the field is rejected with a generic 400 — the same rejection a pre-#1390 strict decoder
	// would give an unknown field, which is what makes the worker strip the field and retry
	// (never a lost heartbeat once it does). When enabled, parse defensively: a malformed body
	// drops to nil (snapshot ignored) and the heartbeat still 200s.
	var snapshot *workersvc.ActiveSnapshot
	if h.cfg.ActiveSnapshotDisabled {
		if req.ActiveSnapshot != nil {
			httpx.Error(w, http.StatusBadRequest, "invalid request body")
			return
		}
	} else {
		snapshot = parseActiveSnapshot(req.ActiveSnapshot, wkr.ID)
	}
	// Recorded on EVERY heartbeat: an absent or invalid member yields nil, which clears
	// the worker's tracked latch (the worker's own state, tick by tick).
	h.wsvc.RecordResidueQuarantine(wkr.ID, parseWorkerResidueQuarantine(req.ResidueQuarantine, wkr.ID, h.clock()))
	updated, err := h.wsvc.Heartbeat(r.Context(), wkr, stats, outbox, snapshot, workersvc.ParseProtocolRefresh(req.ProtocolRefresh))
	if err != nil {
		slog.Error("worker heartbeat", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	var rootUnusable string
	// Isolated enum parsing drops invalid telemetry without failing liveness.
	if len(req.OutboxRootUnusable) <= 32 {
		_ = json.Unmarshal(req.OutboxRootUnusable, &rootUnusable)
	}
	h.wsvc.RecordOutboxRootUnusable(wkr.ID, rootUnusable)
	dto := workerDTOFromWorker(updated, 0, false, "", h.version, h.cfg.HostedWorkerVersion, h.clock(), h.startedAt)
	h.overlayEphemeralLease(&dto, updated.LeaseSince, updated.DrainingSince, h.currentEphemeralLease(r.Context()))
	h.overlayWorkerReports(&dto, updated.ID)
	// Custody flag (issue #1759): whether this worker still holds an OPEN durable-recovery
	// custody hold, i.e. keeps the only local copy of work a run could not publish. The
	// docker-tier worker reads it off this response to decide whether its allowlisted
	// image/build-cache prune is allowed. DinD maintenance also requires fresh clearance
	// after local activity before its separately fenced anonymous-volume prune or ready ACK.
	// System prune remains forbidden. FAIL CLOSED: on a query
	// error we log and report TRUE, so a transient DB fault can only make the worker skip
	// a prune (recoverable: the next heartbeat retries), never let it destroy retained
	// work. The owner is the authenticated worker row's own user_id.
	retaining, err := h.wsvc.RetainingUnpublishedWork(r.Context(), wkr)
	if err != nil {
		slog.Error("worker heartbeat: custody lookup failed; reporting retaining_unpublished_work=true",
			"worker_id", wkr.ID.String(), "error", err)
		retaining = true
	}
	dto.RetainingUnpublishedWork = retaining
	// Disk-pressure threshold (PRD #1809 D5): hand the worker the SAME threshold the
	// service applies to its self-reported volumes, so the worker's soft reclaim/admission
	// and hard stop thresholds track the api's disk_pressure signal. Only a value in (0,1]
	// is sent; anything else (e.g. an unset Params in a struct-literal service) is omitted,
	// and the worker then falls back to its 0.90 default.
	if t := h.wsvc.DiskPressureThreshold(); t > 0 && t <= 1 {
		dto.DiskPressureThreshold = &t
	}
	maintenance := workersvc.DindMaintenanceFromWorker(updated)
	if req.DindMaintenanceReadyACK != nil {
		var ackErr error
		maintenance, ackErr = h.wsvc.AckDindMaintenance(r.Context(), wkr.ID, *req.DindMaintenanceReadyACK)
		if errors.Is(ackErr, workersvc.ErrDindMaintenanceConflict) {
			httpx.Error(w, http.StatusConflict, "maintenance precondition failed")
			return
		}
		if ackErr != nil {
			httpx.Error(w, http.StatusInternalServerError, "internal error")
			return
		}
	}
	response := map[string]any{
		"worker":                    dto,
		"protocol_features":         h.advertisedFeatures(),
		"worker_outbox_max_pending": h.cfg.WorkerOutboxMaxPending,
	}
	if slices.Contains(updated.ProtocolCapabilities, capability.DindMaintenanceV1) {
		response["dind_maintenance"] = maintenance
	}
	if slices.Contains(updated.ProtocolCapabilities, capability.HibernationCachePruneV1) {
		// The report is applied in its own transaction after the heartbeat committed, and the
		// field is built from the row that transaction committed, so an agent never reads a
		// phase older than its own report. Any stale or mismatched report is a 409.
		committed := updated
		if rep := req.HibernationCachePruneReport; rep != nil {
			row, repErr := h.wsvc.ReportHibernationCachePrune(r.Context(), wkr.ID, *rep)
			if errors.Is(repErr, workersvc.ErrHibernationCleanupConflict) {
				httpx.Error(w, http.StatusConflict, "hibernation cache prune precondition failed")
				return
			}
			if repErr != nil {
				slog.Error("worker heartbeat: hibernation cache prune report", "worker_id", wkr.ID.String(), "error", repErr)
				httpx.Error(w, http.StatusInternalServerError, "internal error")
				return
			}
			committed = row
		}
		response["hibernation_cache_prune"] = workersvc.HibernationCachePruneFromWorker(committed)
	} else if req.HibernationCachePruneReport != nil {
		httpx.Error(w, http.StatusConflict, "hibernation cache prune precondition failed")
		return
	}
	// PRD #4208 M1: the hibernation half runs in its own transaction that locks the worker row
	// first (Service.HibernationHeartbeat), so an exclusion report is always recorded under the
	// worker lock, never on the lockless liveness write above. Only a preparing worker with the
	// capability is asked for an inventory; a worker that reports an exclusion is always heard.
	if exclusion != nil || (updated.HibernationState == "preparing" && slices.Contains(updated.ProtocolCapabilities, capability.HibernationInventoryV1)) {
		member, herr := h.wsvc.HibernationHeartbeat(r.Context(), wkr.ID, exclusion)
		switch {
		case errors.Is(herr, workersvc.ErrHibernationUnavailable):
		case herr != nil:
			slog.Error("worker heartbeat: hibernation inventory", "worker_id", wkr.ID.String(), "error", herr)
			// Liveness is already committed, but omission in a 200 would tell the worker to
			// release its exclusion. Fail the heartbeat so it keeps the observation unknown
			// and retries any exclusion report instead of acknowledging evidence we lost.
			httpx.Error(w, http.StatusInternalServerError, "internal error")
			return
		case member != nil:
			response["hibernation_inventory"] = member
		}
	}
	httpx.JSON(w, http.StatusOK, response)
}

// Residue-quarantine heartbeat validation bounds (issue #2213). The member is untrusted
// worker self-report bound for an in-process map and the fleet UI and health page.
const (
	// maxResidueQuarantineBytes is the whole-member byte cap; past it the member is dropped.
	// The agent sends a cause of at most 160 characters, so this is generous.
	maxResidueQuarantineBytes = 4 << 10
	// maxResidueQuarantineCauseBytes bounds the sanitized cause (the contract's 200).
	maxResidueQuarantineCauseBytes = 200
	// maxResidueQuarantineSiteBytes bounds the sanitized site name.
	maxResidueQuarantineSiteBytes = 64
)

// parseWorkerResidueQuarantine is the heartbeat's defensive second-step parse of the
// isolated `residue_quarantine` member (issue #2213). It NEVER fails the heartbeat: an
// absent/null member returns nil; an oversized or malformed (non-object) one drops the
// WHOLE member (nil, with a logged warning), so the worker reads as not latched on this
// tick and the next valid heartbeat restores it. A member that proves a latch exists but
// carries a bad field degrades instead, so visibility never fails open: a missing or
// unparseable `latched_at` keeps the latch stamped with the api receive time (now), and a
// `run_id` that is neither null nor a UUID drops only run_id. cause and site are sanitized
// and bounded.
//
// A `latched_at` more than a minute ahead of the api clock is clamped to now, so a skewed
// or hostile worker clock cannot show a latch from the future.
func parseWorkerResidueQuarantine(raw json.RawMessage, workerID uuid.UUID, now time.Time) *workersvc.ResidueQuarantine {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	drop := func(reason string) *workersvc.ResidueQuarantine {
		slog.Warn("worker reported invalid residue_quarantine; dropping", "worker_id", workerID.String(), "reason", reason)
		return nil
	}
	if len(raw) > maxResidueQuarantineBytes {
		return drop("oversized")
	}
	var in struct {
		Cause     string  `json:"cause"`
		LatchedAt string  `json:"latched_at"`
		RunID     *string `json:"run_id"`
		Site      string  `json:"site"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return drop("malformed")
	}
	at, err := time.Parse(time.RFC3339Nano, in.LatchedAt)
	if err != nil {
		slog.Warn("worker reported invalid residue_quarantine latched_at; using receive time", "worker_id", workerID.String())
		at = now
	}
	if at.After(now.Add(time.Minute)) {
		at = now
	}
	var runID *uuid.UUID
	if in.RunID != nil {
		id, perr := uuid.Parse(*in.RunID)
		if perr != nil {
			slog.Warn("worker reported invalid residue_quarantine run_id; dropping the field", "worker_id", workerID.String())
		} else {
			runID = &id
		}
	}
	cause := sanitizeSelfReported(in.Cause, maxResidueQuarantineCauseBytes)
	if cause == "" {
		cause = "unreported"
	}
	return &workersvc.ResidueQuarantine{
		Cause:     cause,
		LatchedAt: at.UTC(),
		RunID:     runID,
		Site:      sanitizeSelfReported(in.Site, maxResidueQuarantineSiteBytes),
	}
}

// Outbox heartbeat validation bounds (PRD #1391 M5). The report is untrusted
// worker self-report bound for an in-process map and the fleet UI.
const (
	// maxOutboxReportBytes is the WHOLE-REPORT byte cap: past it the entire report is
	// dropped (like parseWorkerStats drops the whole stats object), so a hostile worker
	// cannot make the api parse an unbounded array. A worker holds at most a handful of
	// runs, each entry a few hundred bytes, so this is generous headroom.
	maxOutboxReportBytes = 128 << 10 // 128 KiB
	// maxOutboxEntries is the ENTRY-COUNT cap: past it the whole report is dropped. Far
	// above any real worker's concurrent-run count (documented soft ceiling 8).
	maxOutboxEntries = 256
	// maxOutboxCount is the sane per-count ceiling. A count outside [0, maxOutboxCount]
	// drops only THAT entry (the granular precedent is parseWorkerStats' per-disk-field
	// drop). ~1e9 is orders of magnitude above any real backlog the quota permits.
	maxOutboxCount = 1 << 30
	// maxOutboxBlockedBytes bounds the blocked_reason string. It is sanitized (control
	// + format chars stripped) and truncated, never rejected — same posture as
	// sanitizeSelfReported.
	maxOutboxBlockedBytes = 200
)

// parseWorkerOutbox is the heartbeat's defensive second-step parse of the untrusted,
// isolated `outbox` field (PRD #1391 M5), mirroring parseWorkerStats. It NEVER fails
// the heartbeat: an absent, empty, null, oversized, or malformed body returns nil (a
// nil clears the worker's tracked depth) and the 200 stands. On a drop it logs
// worker_id + a STATIC reason only — never the raw values, which are attacker-
// controlled until validation passes (mirrors sanitizeSelfReported's no-echo posture).
//
// Drop granularity, chosen deliberately (see parseWorkerStats' two precedents — the
// coarse whole-object drop and the granular per-disk-field drop):
//   - WHOLE-REPORT drop: the byte cap, the entry-count cap, and a top-level non-array
//     (the outer []json.RawMessage decode fails) — none of these can be trusted to
//     bound anything.
//   - PER-ENTRY drop: a wrong-typed entry (its own typed Unmarshal fails), a bad run_id,
//     a negative/absurd count, or an invalid `since` drops only that one entry (the rest
//     of a valid report still lands), because one bad entry proves nothing about the others.
func parseWorkerOutbox(raw json.RawMessage, workerID uuid.UUID) []workersvc.OutboxEntry {
	if len(raw) == 0 || string(raw) == "null" {
		return nil // no outbox on this tick (older worker, feature off, or drained → clears)
	}
	drop := func(reason string) []workersvc.OutboxEntry {
		slog.Warn("worker reported invalid outbox; dropping", "worker_id", workerID.String(), "reason", reason)
		return nil
	}
	// Whole-report byte cap FIRST, before Unmarshal touches it.
	if len(raw) > maxOutboxReportBytes {
		return drop("oversize")
	}
	// Decode the TOP LEVEL into []json.RawMessage first, then each element into the typed
	// per-entry struct below. Only a top-level shape error (not a JSON array) is a
	// whole-report "malformed" drop; a WRONG-TYPED element (e.g. a numeric run_id or an
	// object-valued blocked_reason) fails only its own per-entry Unmarshal and drops just
	// that entry — a single typed field must never abort the whole array and discard every
	// valid entry with it. Counts and `since` likewise decode as *json.Number so a float /
	// overflow / non-integer value fails per-entry (converted below), the same reason
	// parseWorkerStats decodes its disk fields as *json.Number.
	var rawItems []json.RawMessage
	if err := json.Unmarshal(raw, &rawItems); err != nil {
		return drop("malformed")
	}
	if len(rawItems) > maxOutboxEntries {
		return drop("too many entries")
	}
	out := make([]workersvc.OutboxEntry, 0, len(rawItems))
	for _, rawItem := range rawItems {
		var it struct {
			RunID                         string          `json:"run_id"`
			PendingMessages               *json.Number    `json:"pending_messages"`
			PendingTerminal               *json.Number    `json:"pending_terminal"`
			StaleRetired                  *json.Number    `json:"stale_retired"`
			BlockedReason                 string          `json:"blocked_reason"`
			Since                         *json.Number    `json:"since"`
			PolicyPendingOutcomeID        json.RawMessage `json:"policy_pending_outcome_id"`
			PolicyPendingSourceGeneration json.RawMessage `json:"policy_pending_source_generation"`
		}
		if err := json.Unmarshal(rawItem, &it); err != nil {
			continue // wrong-typed entry → drop only this entry
		}
		id, err := uuid.Parse(it.RunID)
		if err != nil {
			continue // bad run_id → drop only this entry
		}
		pm, ok := outboxCountOrDrop(it.PendingMessages)
		if !ok {
			continue
		}
		pt, ok := outboxCountOrDrop(it.PendingTerminal)
		if !ok {
			continue
		}
		sr, ok := outboxCountOrDrop(it.StaleRetired)
		if !ok {
			continue
		}
		since, ok := outboxSinceOrDrop(it.Since)
		if !ok {
			continue
		}
		// Bad optional evidence drops only those facts, never the ordinary depth.
		var policyID string
		var policyGeneration int64
		var policyUUID uuid.UUID
		if json.Unmarshal(it.PolicyPendingOutcomeID, &policyID) == nil &&
			json.Unmarshal(it.PolicyPendingSourceGeneration, &policyGeneration) == nil &&
			policyGeneration > 0 && policyGeneration <= (1<<53)-1 {
			if parsed, err := uuid.Parse(policyID); err == nil && parsed != uuid.Nil && parsed.String() == policyID {
				policyUUID = parsed
			}
		}
		if policyUUID == uuid.Nil {
			policyGeneration = 0
		}
		out = append(out, workersvc.OutboxEntry{
			PolicyPendingOutcomeID: policyUUID, PolicyPendingSourceGeneration: policyGeneration,
			RunID:           id,
			PendingMessages: pm,
			PendingTerminal: pt,
			StaleRetired:    sr,
			// Sanitize (strip control + format chars, bound) rather than reject: the
			// reason reaches a CLI column and the web, and a register/heartbeat must never
			// fail over cosmetic input. Same posture as sanitizeSelfReported.
			BlockedReason: sanitizeSelfReported(it.BlockedReason, maxOutboxBlockedBytes),
			Since:         since,
		})
	}
	return out
}

// maxActiveSnapshotBytes bounds the heartbeat/claim/register active_snapshot body before
// Unmarshal touches it (PRD #1390 M2a). Generous for ACTIVE_SNAPSHOT_MAX_ENTRIES entries (each
// ~150 bytes) while bounding an abusive/garbled worker; the semantic entry caps are enforced
// server-side in ReplaceWorkerActiveRuns.
const maxActiveSnapshotBytes = 128 << 10 // 128 KiB

// parseActiveSnapshot is the defensive JSON-shape parse of the untrusted active_snapshot body
// (PRD #1390 M2a). It NEVER fails the request: an absent/empty/oversize/malformed body returns
// nil (the snapshot is simply not applied) and, for a heartbeat, the 200 stands. It does only
// the shape decode; the SEMANTIC validation (nonce, epoch ordering, phase set, caps, ownership)
// lives in ReplaceWorkerActiveRuns, which needs the worker's stored nonce/epoch from the DB. A
// lenient Unmarshal (not the strict whole-body decoder) is used on purpose, so a future worker
// adding an inner field never 400s a heartbeat that carries the snapshot.
func parseActiveSnapshot(raw json.RawMessage, workerID uuid.UUID) *workersvc.ActiveSnapshot {
	if len(raw) == 0 || string(raw) == "null" {
		return nil // no snapshot on this tick (older worker, feature off/absent)
	}
	if len(raw) > maxActiveSnapshotBytes {
		slog.Warn("worker reported oversize active snapshot; dropping", "worker_id", workerID.String())
		return nil
	}
	var snap workersvc.ActiveSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		slog.Warn("worker reported malformed active snapshot; dropping", "worker_id", workerID.String())
		return nil
	}
	return &snap
}

// outboxCountOrDrop converts a raw count field to a non-negative int within the sane
// ceiling, reporting ok=false (drop the entry) on absent / parse error / overflow /
// negative / absurd. The counts are REQUIRED on the wire, so a nil is a malformed
// entry, not a zero.
func outboxCountOrDrop(n *json.Number) (int, bool) {
	if n == nil {
		return 0, false
	}
	v, err := n.Int64()
	if err != nil || v < 0 || v > maxOutboxCount {
		return 0, false
	}
	return int(v), true
}

// outboxSinceOrDrop converts the epoch-millisecond `since` (a NUMBER on the wire, not
// an RFC3339 string) to a time, reporting ok=false (drop the entry) on absent / parse
// error / overflow / negative. Only the ordering of blocked reasons depends on it.
func outboxSinceOrDrop(n *json.Number) (time.Time, bool) {
	if n == nil {
		return time.Time{}, false
	}
	ms, err := n.Int64()
	if err != nil || ms < 0 {
		return time.Time{}, false
	}
	return time.UnixMilli(ms), true
}

// parseWorkerStats is Decision 3's second-step defensive parse plus Decision 5's
// validation/clamping of the heartbeat's untrusted `stats`. It NEVER fails the
// heartbeat: an absent, malformed, or invalid sample returns nil (every stats_ column
// is written NULL) and the 200 stands. On a drop it logs worker_id + a STATIC reason
// only — never the raw values or the source string, which is attacker-controlled until
// the enum check passes (mirrors sanitizeSelfReported's no-echo posture).
func parseWorkerStats(raw json.RawMessage, workerID uuid.UUID) *workersvc.WorkerStats {
	if len(raw) == 0 || string(raw) == "null" {
		return nil // no stats on this tick (older worker, or the collector produced none)
	}
	drop := func() *workersvc.WorkerStats {
		slog.Warn("worker reported invalid stats; dropping", "worker_id", workerID.String())
		return nil
	}
	// Typed second-step decode of the isolated RawMessage: a 1e999 (float64 overflow)
	// or an int64-overflow mem value errors HERE only, dropping the stats without
	// touching the outer heartbeat decode.
	var s struct {
		CPUPct   *float64 `json:"cpu_pct"`
		MemBytes *int64   `json:"mem_bytes"`
		MemLimit *int64   `json:"mem_limit_bytes"`
		Source   string   `json:"source"`
		// Disk fields decode as *json.Number, NOT *int64, so an out-of-range or
		// malformed disk NUMBER (e.g. an int64-overflow like 99999999999999999999)
		// stores its literal here instead of failing the outer Unmarshal — which would
		// take the whole-object drop() path and null cpu/mem/source too, contradicting
		// PRD #837 M1's "a bad DISK field drops only that field." Each is converted to
		// *int64 below by diskBytesOrNil, which drops (nil) on parse error / overflow /
		// negative. cpu/mem stay *int64 on purpose: their overflow-drops-the-object
		// behavior is pre-existing and out of scope here.
		DiskNixBytes       *json.Number `json:"disk_nix_bytes"`
		DiskNixTotalBytes  *json.Number `json:"disk_nix_total_bytes"`
		DiskDataBytes      *json.Number `json:"disk_data_bytes"`
		DiskDataTotalBytes *json.Number `json:"disk_data_total_bytes"`
		// Docker-in-docker volume (issue #1759): bytes AND inodes, same tolerant
		// per-field *json.Number decode as the nix/data fields. Display-only.
		DiskDindBytes       *json.Number `json:"disk_dind_bytes"`
		DiskDindTotalBytes  *json.Number `json:"disk_dind_total_bytes"`
		DiskDindInodes      *json.Number `json:"disk_dind_inodes"`
		DiskDindTotalInodes *json.Number `json:"disk_dind_total_inodes"`
		// Data-volume inodes (PRD #1809 M6, D8): used + total, the same tolerant per-field
		// decode. Display-only.
		DiskDataInodes      *json.Number `json:"disk_data_inodes"`
		DiskDataTotalInodes *json.Number `json:"disk_data_total_inodes"`
		// Per-run sizes (PRD #1809 M6, D8), kept RAW so a malformed list (not an array, or a
		// junk entry) is handled by parseRunDisk alone and never drops the cpu/mem gauge.
		RunDisk json.RawMessage `json:"run_disk"`
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return drop()
	}
	// Validation (Decision 5): any violation drops the WHOLE stats object.
	if s.MemBytes == nil || *s.MemBytes < 0 {
		return drop()
	}
	if s.MemLimit != nil && *s.MemLimit < 0 {
		return drop()
	}
	if s.Source != "cgroup" && s.Source != "process" {
		return drop()
	}
	out := &workersvc.WorkerStats{MemBytes: *s.MemBytes, MemLimit: s.MemLimit, Source: s.Source}
	// cpu_pct is optional (omitted on the worker's first tick). When present it must be
	// finite; clamp to [0, maxWorkerCPUPct].
	if s.CPUPct != nil {
		v := *s.CPUPct
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return drop()
		}
		switch {
		case v < 0:
			v = 0
		case v > maxWorkerCPUPct:
			v = maxWorkerCPUPct
		}
		out.CPUPct = &v
	}
	// Disk fields (PRD #837 M1) are per-volume used/total, each optional (omitted when
	// the worker's statfs failed or the mount was absent). Unlike mem, a bad DISK value
	// drops ONLY that field — never the whole stats object — so a negative on one volume
	// cannot discard the cpu/mem gauge. A negative is dropped by leaving the pointer nil.
	out.DiskNixBytes = diskBytesOrNil(s.DiskNixBytes)
	out.DiskNixTotalBytes = diskBytesOrNil(s.DiskNixTotalBytes)
	out.DiskDataBytes = diskBytesOrNil(s.DiskDataBytes)
	out.DiskDataTotalBytes = diskBytesOrNil(s.DiskDataTotalBytes)
	// dind-data volume (issue #1759): the same per-field drop. diskBytesOrNil's
	// non-negative int64 contract fits an inode count as well as a byte count.
	out.DiskDindBytes = diskBytesOrNil(s.DiskDindBytes)
	out.DiskDindTotalBytes = diskBytesOrNil(s.DiskDindTotalBytes)
	out.DiskDindInodes = diskBytesOrNil(s.DiskDindInodes)
	out.DiskDindTotalInodes = diskBytesOrNil(s.DiskDindTotalInodes)
	out.DiskDataInodes = diskBytesOrNil(s.DiskDataInodes)
	out.DiskDataTotalInodes = diskBytesOrNil(s.DiskDataTotalInodes)
	out.RunDisk = parseRunDisk(s.RunDisk)
	return out
}

// maxRunDiskEntries caps how many run_disk entries one heartbeat may store (PRD #1809 M6, D8).
// A worker runs a handful of runs at once; the cap bounds what a garbled or hostile list can
// write per tick. Entries past it are ignored, not an error.
const maxRunDiskEntries = 50

// parseRunDisk decodes a heartbeat's run_disk list (PRD #1809 M6, D8) defensively. It returns nil
// when the key is absent, null, or not a JSON array: the worker's stored sizes are then left
// untouched (the same outcome as an older worker that never sends the list). An array, even an
// empty one, returns a non-nil slice, which replaces the worker's stored set. Each entry must
// carry a uuid run_id and non-negative int64 home_bytes and cache_bytes; truncated is optional
// (false when absent or not a boolean). sampled_at is the measurement time (an RFC 3339 string,
// when the worker's size walk finished): absent or null leaves it nil, which the store records as
// now() (an older worker that predates the field); present but not an RFC 3339 string skips the
// entry, because a garbled time must not be stored as a fresh measurement. The store clamps a
// parsed time to [now-24h, now+5m]. An invalid entry is skipped on its own, a repeated run_id
// keeps its first entry, and at most maxRunDiskEntries entries are kept.
func parseRunDisk(raw json.RawMessage) []workersvc.RunDiskSample {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil
	}
	out := make([]workersvc.RunDiskSample, 0, min(len(entries), maxRunDiskEntries))
	seen := make(map[uuid.UUID]bool, len(out))
	for _, e := range entries {
		if len(out) >= maxRunDiskEntries {
			break
		}
		var v struct {
			RunID      string          `json:"run_id"`
			HomeBytes  *json.Number    `json:"home_bytes"`
			CacheBytes *json.Number    `json:"cache_bytes"`
			Truncated  json.RawMessage `json:"truncated"`
			SampledAt  json.RawMessage `json:"sampled_at"`
		}
		if err := json.Unmarshal(e, &v); err != nil {
			continue
		}
		id, err := uuid.Parse(v.RunID)
		if err != nil || seen[id] {
			continue
		}
		home := diskBytesOrNil(v.HomeBytes)
		cache := diskBytesOrNil(v.CacheBytes)
		if home == nil || cache == nil {
			continue
		}
		sampledAt, ok := parseRunDiskSampledAt(v.SampledAt)
		if !ok {
			continue
		}
		seen[id] = true
		out = append(out, workersvc.RunDiskSample{
			RunID:      id,
			HomeBytes:  *home,
			CacheBytes: *cache,
			Truncated:  string(v.Truncated) == "true",
			SampledAt:  sampledAt,
		})
	}
	return out
}

// parseRunDiskSampledAt decodes a run_disk entry's sampled_at (PRD #1809 M6, D8). Absent or JSON
// null returns (nil, true): not reported. A JSON string in RFC 3339 returns the time in UTC.
// Anything else (a number, an unparseable string) returns ok=false and the caller skips the entry.
func parseRunDiskSampledAt(raw json.RawMessage) (*time.Time, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, true
	}
	var str string
	if err := json.Unmarshal(raw, &str); err != nil {
		return nil, false
	}
	t, err := time.Parse(time.RFC3339Nano, str)
	if err != nil {
		return nil, false
	}
	t = t.UTC()
	return &t, true
}

// diskBytesOrNil converts a raw disk-field JSON number to a non-negative *int64, dropping
// (nil) on absent / parse error / int64-overflow / negative. It is the display-only disk
// fields' tolerant per-field decode: because the field arrives as a *json.Number (its
// literal, never coerced at Unmarshal time), a bad value drops ONLY that field here rather
// than failing the whole stats decode and discarding the cpu/mem gauge with it (PRD #837
// M1). Number.Int64 folds both the overflow and the malformed/non-integer cases into an
// error, and a negative is dropped just as the previous non-negative check did.
func diskBytesOrNil(n *json.Number) *int64 {
	if n == nil {
		return nil
	}
	v, err := n.Int64()
	if err != nil || v < 0 {
		return nil
	}
	return &v
}

// WorkerClaim atomically claims the next run for the worker's user. 204 when the
// queue is idle; otherwise the full claim payload (never logged — it carries
// decrypted credentials).
//
// The optional ?lane= query selects which queue to claim from (PRD #39 Decision 4):
// the default/absent/"run" lane claims issue+ci_fix runs (back-compat — an older
// worker sends no lane), and "chat" claims chat runs via the disjoint chat lane and
// returns the narrower ChatClaimPayload (no forge PAT). The worker runs the two
// lanes as independent, concurrent claim loops.
func (h *Handler) WorkerClaim(w http.ResponseWriter, r *http.Request) {
	// A claim can carry secret values (credentials, and run environment variables from PRD #4416
	// M2): no cache or proxy may store any answer of this endpoint, 200 or 204.
	w.Header().Set("Cache-Control", "no-store")
	wkr, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}

	switch r.URL.Query().Get("lane") {
	case "chat":
		payload, err := h.wsvc.ClaimChat(r.Context(), wkr)
		if err != nil {
			slog.Error("worker claim (chat lane)", "error", err)
			httpx.Error(w, http.StatusInternalServerError, "internal error")
			return
		}
		if payload == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		httpx.JSON(w, http.StatusOK, payload)
	case "", "run", "cross_check":
		// PRD #1390 M3 (Task 1): the run-lane claim carries the worker's active-run snapshot, so a
		// claim that beats the first post-outage heartbeat (fact 7) still dedupes and pre-locks its
		// own runs. Strict-decode a body with just `active_snapshot`, treating EOF as "no snapshot"
		// (the same !io.EOF guard the heartbeat/register handlers use) so an OLD bodyless worker
		// never 400s. Chat stays bodyless (D10).
		var req struct {
			ActiveSnapshot json.RawMessage `json:"active_snapshot"`
			// MemoryAuthority is the worker's "held" | "lost" report (issue #3142), sent only when
			// this api advertised worker_memory_authority_claim_v1. Independent of the active-snapshot
			// kill switch below: it carries no snapshot, so a disabled api still accepts it. Any
			// value other than "held" counts as lost; the cross_check lane ignores it.
			MemoryAuthority *string `json:"memory_authority"`
		}
		if err := httpx.DecodeJSON(r, &req); err != nil && !errors.Is(err, io.EOF) {
			httpx.Error(w, http.StatusBadRequest, "invalid request body")
			return
		}
		// Feature gate, mirroring WorkerHeartbeat's D7 rule EXACTLY: a disabled api 400s a claim that
		// still carries the field. The worker's claim call has no strip-and-retry: the 400 fails
		// that poll and the worker claims again on its next poll with a fresh snapshot (without
		// the field once a rollback strip-and-retry on another wire has cleared the negotiated
		// features). When enabled, parse the snapshot defensively (a malformed body drops to nil).
		var snapshot *workersvc.ActiveSnapshot
		if h.cfg.ActiveSnapshotDisabled {
			if req.ActiveSnapshot != nil {
				httpx.Error(w, http.StatusBadRequest, "invalid request body")
				return
			}
		} else {
			snapshot = parseActiveSnapshot(req.ActiveSnapshot, wkr.ID)
		}
		var payload *workersvc.ClaimPayload
		var err error
		if r.URL.Query().Get("lane") == "cross_check" {
			payload, err = h.wsvc.ClaimCrossCheck(r.Context(), wkr, snapshot)
		} else {
			payload, err = h.wsvc.ClaimReported(r.Context(), wkr, snapshot, workersvc.MemoryAuthorityReport{Value: req.MemoryAuthority})
		}
		if err != nil {
			// An invalid/stale-epoch/wrong-nonce claim snapshot fails the claim CLOSED (D3): 400,
			// no claim, no side effect. The worker's claim call does not strip-and-retry: it claims
			// again on its next poll with a fresh snapshot.
			if errors.Is(err, workersvc.ErrActiveSnapshotInvalid) {
				httpx.Error(w, http.StatusBadRequest, "invalid request body")
				return
			}
			slog.Error("worker claim", "error", err)
			httpx.Error(w, http.StatusInternalServerError, "internal error")
			return
		}
		if payload == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeWorkerRunClaim(w, payload)
	default:
		httpx.Error(w, http.StatusBadRequest, "lane must be one of run, chat, cross_check")
	}
}

// WorkerRunMessages appends a batch of seq-numbered messages (idempotent on
// (run_id, seq)).
func (h *Handler) WorkerRunMessages(w http.ResponseWriter, r *http.Request) {
	wkr, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	var req struct {
		Messages []workersvc.IncomingMessage `json:"messages"`
		// ClaimGeneration is the runs.claim_generation the reporting worker believes it holds
		// (PRD #1247 M5, D3). A CAPABILITY worker stamps it on every batch; the fenced append
		// then persists ONLY while the run is still at that generation with an unreleased claim,
		// so a released/reclaimed old flight's batch lands nothing. Nullable + OPTIONAL: a legacy
		// worker omits it and the append is unfenced. The field must exist here because
		// DecodeJSONLimited rejects unknown fields.
		ClaimGeneration *int64 `json:"claim_generation"`
	}
	// DecodeJSONLimited, not DecodeJSON: this is the one route whose client is a
	// machine that must decide whether to retry (PRD #108 M2). DecodeJSON's
	// io.LimitReader truncates silently, so an oversize batch arrives as malformed
	// JSON and the api literally cannot say "too large" — it would be a THIRD
	// unrelated cause answered 400 through the same generic body, leaving the
	// worker to tell "split and retry" from "bisect out the poison" by
	// prose-matching an error string across a version skew.
	if err := httpx.DecodeJSONLimited(w, r, &req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			// 413 is a SPLIT-AND-RETRY signal, never a poison verdict: a healthy,
			// chatty run that merely rode out a transient outage grows its batch
			// across the cap, and failing it for that would be the mirror-image bug.
			// The worker's own byte cap (batcher.ts) is below this one, so reaching
			// here means an un-updated worker — which now gets a truthful answer
			// instead of an ambiguous one.
			//
			// The body is uzi's own prose, never err.Error(): that string is the
			// fixed net/http literal "http: request body too large", pinned by
			// Hyrum's law in the stdlib, and echoing it would couple our wire
			// contract to a stdlib constant. err.Limit is likewise never disclosed.
			//
			// Counted against the run's persistence-failure streak (PRD #108 M4)
			// because this arm answers BEFORE AppendMessages runs, so the recorder
			// inside it never sees a 413. That blind spot is the incident's own long
			// tail: a pre-0.10.1 worker's retry batch grows, so the failure rotates
			// 500 → 413 and then stays 413 forever. NoteOversizeBatch re-checks
			// ownership itself — this handler has authenticated the worker but has not
			// yet established that it holds THIS run.
			h.wsvc.NoteOversizeBatch(r.Context(), wkr, runID)
			httpx.Error(w, http.StatusRequestEntityTooLarge, "this batch is too large; split it and retry")
			return
		}
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if err := h.wsvc.AppendMessagesForClaim(r.Context(), wkr, runID, req.Messages, req.ClaimGeneration); err != nil {
		switch {
		case errors.Is(err, workersvc.ErrRunNotOwned):
			httpx.Error(w, http.StatusNotFound, "run not found for this worker")
		case errors.Is(err, workersvc.ErrMissingClaimGeneration):
			// PRD #1247 M5a-1 rework (auditor fail-open finding): a CAPABILITY worker
			// (advertising credential_switch_v1) omitted claim_generation on a message batch, so
			// the per-query fence could not engage. Refuse rather than persist unfenced. 409 is
			// the refuse ack — a protocol violation the worker fixes by stamping the generation,
			// distinct from the 404 (not owned) and 400 (bad/unstorable batch) causes.
			httpx.Error(w, http.StatusConflict, "this worker must stamp claim_generation on every message batch")
		case errors.Is(err, workersvc.ErrStaleClaim):
			// PRD #1247 M5 (BLOCKING-4 rework): the message batch fenced out — a held-state switch
			// RELEASED this claim or a reclaim SUPERSEDED it, so it persisted NOTHING and no usage
			// was folded. Answer the same stale_claim 409 disposition WorkerRunState uses, which
			// the worker reads to STOP the old flight rather than treat a 409 as a permanent
			// per-message reject and bisect the batch. The old flight no longer owns the run, so no
			// run DTO is carried — the disposition is the whole signal.
			httpx.JSON(w, http.StatusConflict, map[string]any{"disposition": "stale_claim"})
		case errors.Is(err, workersvc.ErrInvalidMessage):
			httpx.Error(w, http.StatusBadRequest, "each message needs a positive seq, a kind, and a JSON payload")
		case errors.Is(err, workersvc.ErrUnstorableMessage):
			// PRD #108 M2: the database refused this batch for a reason that can
			// never succeed on retry. 400 IS the fix — the status code is the retry
			// contract, and answering 500 here is what turned one poisoned payload
			// into a 27-minute, 239-message wedge (the batcher treats any throw as
			// retryable and re-posts the identical batch at ~2 Hz).
			//
			// Deliberately NOT logged here, and not because it does not matter:
			// workersvc already emitted one WARN carrying run id, seq, kind and the
			// SQLSTATE at the failing insert, which is the only place the seq and
			// kind exist. A second line here would add a run id this route can
			// already be grepped by and duplicate the event at whatever rate the
			// worker retries — while the `default:` arm below deliberately keeps
			// ERROR with the full error, because a genuine 500 is an operator's
			// problem and there is no seq to attach to it.
			//
			// The body carries no SQLSTATE and nothing derived from the database
			// error: it is returned to an untrusted worker, and 22P02/22021 messages
			// quote a fragment of the offending value.
			httpx.Error(w, http.StatusBadRequest, "a message in this batch cannot be stored and will never succeed; do not retry it unchanged")
		default:
			// This logs the WRAPPED error, which for a store failure is a
			// *pgconn.PgError — safe for a NON-OBVIOUS reason, because the obvious
			// "improvement" breaks it.
			//
			// slog special-cases values implementing `error` and renders err.Error(),
			// and PgError.Error() emits only Severity + Message + SQLSTATE. Its
			// Detail/Where/File/Hint fields — which for 22P02 and 22021 quote the
			// offending value, i.e. worker-controlled payload bytes — never reach the
			// line. Keep the error attached AS an error: passing it as a plain value
			// ("pg", *pgErr) makes slog marshal the struct field by field and the
			// poison lands in the log.
			//
			// TestWorkerMessagesLogDoesNotLeakPgErrorFields holds this, rather than
			// this comment holding it — a comment cannot stop the change it warns
			// about. It runs both the JSON and text handlers, because the property
			// belongs to how the error is ATTACHED, not to which handler is wired.
			slog.Error("worker run messages", "error", err)
			httpx.Error(w, http.StatusInternalServerError, "internal error")
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// WorkerRunUsage records the per-message usage of a Claude run's SDK legs, the side channel that
// lets the api show an estimated, clearly separate tail for a leg interrupted before its result
// frame (issue #2014, ADR-2014). It is NOT run_messages: no frame, no seq, no broadcast, and
// nothing it writes feeds run_usage_totals.
//
// It matches WorkerRunMessages' claim fence (decode limits, ErrMissingClaimGeneration 409, the
// {"disposition":"stale_claim"} 409) and deliberately deviates on two points: a run the worker does
// not own is a TYPED stale 404 (the recorder stops that run only; an untyped 404 would count toward
// its route-missing streak), and the route is not in laneWorkerAllowlist, so an isolated-lane
// worker answers 403 before this handler runs.
func (h *Handler) WorkerRunUsage(w http.ResponseWriter, r *http.Request) {
	wkr, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	var req workersvc.UsagePostBody
	if err := httpx.DecodeJSONLimited(w, r, &req); err != nil {
		httpx.RespondDecodeError(w, err, "invalid request body")
		return
	}
	err := h.wsvc.RecordRunUsage(r.Context(), wkr, runID, req.UsageRequest, req.ClaimGeneration)
	if err != nil {
		switch {
		case errors.Is(err, workersvc.ErrRunNotOwned):
			httpx.ErrorReason(w, http.StatusNotFound, "run not found for this worker", workersvc.ReceiptStale)
		case errors.Is(err, workersvc.ErrMissingClaimGeneration):
			httpx.Error(w, http.StatusConflict, "this worker must stamp claim_generation on every usage report")
		case errors.Is(err, workersvc.ErrStaleClaim):
			httpx.JSON(w, http.StatusConflict, map[string]any{"disposition": "stale_claim"})
		case errors.Is(err, workersvc.ErrUsageTooLarge):
			httpx.Error(w, http.StatusBadRequest, "a usage report carries at most 500 records and 16 leg markers; split it")
		case errors.Is(err, workersvc.ErrUsageRunUnsupported):
			httpx.Error(w, http.StatusBadRequest, "usage is not recorded for this run")
		case errors.Is(err, workersvc.ErrUsageInvalid):
			httpx.Error(w, http.StatusBadRequest, "invalid usage report")
		default:
			// The wrapped store error is logged as an error value, never as fields: a *pgconn.PgError
			// renders only severity, message and SQLSTATE, not the offending (worker-supplied) value.
			slog.Error("worker run usage", "error", err)
			httpx.Error(w, http.StatusInternalServerError, "internal error")
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// forgeParkRefusalReason maps a forge-park precedence refusal (PRD #1392 M1) to the token the
// WorkerRunState 409 {run, reason} body carries, which the worker dispatches on:
//   - "stale_claim": a newer claim superseded this worker's, nothing was mutated — the worker
//     stops silently.
//   - "custody_unsettled": the generation's custody hold could not be settled — the worker falls
//     to today's failed path.
//
// It returns ("", false) for EVERY other error so WorkerRunState keeps routing
// ErrRunNotOwned / ErrInvalidState and the generic 500 through its own switch. Kept as a pure
// function for two reasons: the exact error→reason mapping is unit-tested (a
// stale_claim↔custody_unsettled swap reddens) WITHOUT the live-DB forge-park transaction that
// raises these errors; and, being the single source of the reason token, it makes the two 409
// bodies structurally incapable of the copy-paste mixup two hand-written case arms invited.
func forgeParkRefusalReason(err error) (string, bool) {
	switch {
	case errors.Is(err, workersvc.ErrForgeParkStaleClaim):
		return "stale_claim", true
	case errors.Is(err, workersvc.ErrForgeParkCustodyUnsettled):
		return "custody_unsettled", true
	case errors.Is(err, workersvc.ErrPublicationEnrolled):
		// Issue #1324: a legacy forge park for a run with an active publication intent. Nothing was
		// mutated; the worker retries with recovery_phase "publication".
		return "publication_enrolled", true
	case errors.Is(err, workersvc.ErrPublicationNotEnrolled):
		// Issue #1324: a typed publication park for a run with no active intent. Nothing was
		// mutated; the pre-clone path must not absorb it.
		return "publication_not_enrolled", true
	default:
		return "", false
	}
}

// WorkerRunState applies a state transition and echoes the run's resulting
// status, so the worker learns if the run was cancelled out from under it.
func (h *Handler) WorkerRunState(w http.ResponseWriter, r *http.Request) {
	wkr, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	var req workersvc.StateRequest
	if err := decodeWorkerState(r, &req); err != nil {
		if errors.Is(err, workersvc.ErrRetainedHandoffShape) {
			httpx.ErrorReason(w, http.StatusBadRequest, "retained handoff report shape is invalid", "retained_handoff_shape")
			return
		}
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	// Issue #4918: the deferred flush dispatches the evidence job after the handler's response
	// writes. The handler never waits for the evidence write, so it cannot delay or reshape the ACK.
	ctx, flushAfterResponse := workersvc.WithAfterResponse(r.Context())
	defer flushAfterResponse()
	result, err := h.wsvc.SetStateReportWithReconciliation(ctx, wkr, runID, req)
	run, applied, gateRevision := result.Run, result.Applied, result.GateRevision
	if err != nil {
		// PRD #1795 M1: a refused awaiting_approval report (historical presentation id, changed
		// payload under the current id, stale adoption) published nothing. 409 with the same
		// {run, reason} shape as the forge-park refusals; the worker parks through transient
		// recovery and the next claim re-presents. The run may already be failed when the
		// refusal cap was reached.
		if errors.Is(err, workersvc.ErrStaleRevisionSource) {
			httpx.JSON(w, http.StatusConflict, map[string]any{"run": h.workerRunDTO(r.Context(), run), "reason": "stale_revision_source"})
			return
		}
		// Issue #4158: the retained-handoff fences. A malformed or un-negotiated flagged report is a
		// typed 400; a pending-switch or retain-only refusal is a typed 409 {applied:false, run,
		// reason} that wrote nothing.
		if errors.Is(err, workersvc.ErrRetainedHandoffShape) {
			httpx.ErrorReason(w, http.StatusBadRequest, "retained handoff report shape is invalid", "retained_handoff_shape")
			return
		}
		if reason, ok := workersvc.RetainedHandoffRefusalReason(err); ok {
			ack, ackErr := h.workerStateAck(w, r, run)
			if ackErr != nil {
				httpx.Error(w, http.StatusInternalServerError, "semantic completion authority unavailable")
				return
			}
			ack["applied"] = false
			ack["reason"] = reason
			httpx.JSON(w, http.StatusConflict, ack)
			return
		}
		if reason, ok := workersvc.GatePresentationRefusalReason(err); ok {
			httpx.JSON(w, http.StatusConflict, map[string]any{
				"run":    h.workerRunDTO(r.Context(), run),
				"reason": reason,
			})
			return
		}
		if errors.Is(err, workersvc.ErrClaimGenerationRequired) {
			httpx.ErrorReason(w, http.StatusBadRequest, "presentation_id and adopt_gate_revision require claim_generation", "claim_generation_required")
			return
		}
		if errors.Is(err, workersvc.ErrRepoAgentSourceConflict) {
			httpx.ErrorReason(w, http.StatusConflict, err.Error(), "repo_agent_source_conflict")
			return
		}
		// Issue #4838: a publication_forge_auth_rejected hold needs the transactional park; with no
		// transaction beginner nothing was written, so the worker may retry or fail the run itself.
		if errors.Is(err, workersvc.ErrPublicationHoldUnavailable) {
			httpx.ErrorReason(w, http.StatusServiceUnavailable, "publication hold unavailable", "publication_hold_unavailable")
			return
		}
		// PRD #1392 M1: the two forge-park precedence refusals are 409 with a {run, reason}
		// body — the worker dispatches on `reason` (stale_claim stops silently; custody_unsettled
		// falls to today's failed path). recovery_retry_not_before rides on the run (RunDTO), not
		// the top-level body. Both carry the run row (SetState returns it alongside the error).
		// The reason token comes from the single pure forgeParkRefusalReason mapping, so the two
		// bodies cannot drift or swap; a non-forge-park error returns ok=false and falls through.
		if reason, ok := forgeParkRefusalReason(err); ok {
			httpx.JSON(w, http.StatusConflict, map[string]any{
				"run":    h.workerRunDTO(r.Context(), run),
				"reason": reason,
			})
			return
		}
		// Issue #4479: a refused followup_finalize is a 409 {run, applied:false, reason}; the worker
		// dispatches on the reason. A stale claim is not here: it keeps the stale_claim disposition
		// below.
		if reason, ok := workersvc.FollowupFinalizeRefusalReason(err); ok {
			ack, ackErr := h.workerStateAck(w, r, run)
			if ackErr != nil {
				httpx.Error(w, http.StatusInternalServerError, "semantic completion authority unavailable")
				return
			}
			ack["applied"] = false
			ack["reason"] = reason
			httpx.JSON(w, http.StatusConflict, ack)
			return
		}
		// Issue #5068: a refused plan_approval_expired is a 409 {run, applied:false, reason}; the
		// worker dispatches on the reason. A stale claim is not here: it keeps the stale_claim
		// disposition below, and a messages_pending / gap_unrecoverable fence miss keeps its own
		// answer.
		if reason, ok := workersvc.PlanApprovalExpiryRefusalReason(err); ok {
			ack, ackErr := h.workerStateAck(w, r, run)
			if ackErr != nil {
				httpx.Error(w, http.StatusInternalServerError, "semantic completion authority unavailable")
				return
			}
			ack["applied"] = false
			ack["reason"] = reason
			httpx.JSON(w, http.StatusConflict, ack)
			return
		}
		switch {
		case errors.Is(err, workersvc.ErrMessagesPending):
			// PRD #1391 Run B M3c (D3): the terminal fence refused a completed/failed report whose
			// run_messages are not yet contiguous through the reported messages_through_seq. 409 with
			// the SAME {run, reason} shape as the forge-park refusals (top-level reason, NOT the
			// disposition shape) so the worker fills the missing seqs and re-reports. SetState returns
			// the run alongside the error.
			httpx.JSON(w, http.StatusConflict, map[string]any{
				"run":    h.workerRunDTO(r.Context(), run),
				"reason": "messages_pending",
			})
		case errors.Is(err, workersvc.ErrGapUnrecoverable):
			// PRD #1391 Run B M3c: the hole below messages_through_seq is larger than
			// WorkerGapFillMax, so it can never be filled — a typed 409 (NOT a 400) telling the worker
			// to stop re-parking on it. Distinct reason token from messages_pending.
			httpx.JSON(w, http.StatusConflict, map[string]any{
				"reason": "gap_unrecoverable",
			})
		case errors.Is(err, workersvc.ErrStaleClaim), errors.Is(err, workersvc.ErrMissingClaimGeneration):
			// PRD #1247 M5 (D3): the generation fence rejected this report — a held-state switch
			// RELEASED this claim, or a reclaim SUPERSEDED it. M5a-1 rework: it ALSO covers a
			// CAPABILITY worker that OMITTED claim_generation on a mutating report
			// (ErrMissingClaimGeneration, fail-closed). Answer 409 with the run PLUS a
			// disposition:"stale_claim" field the new worker reads to STOP the old flight without
			// further reports. The 409 status is shared with an ordinary not-applied ack (an old
			// worker that ignores the extra field still treats it as "changed nothing"); the
			// disposition is what distinguishes a stale claim from a benign no-op.
			stale := map[string]any{
				"run":         h.workerRunDTO(r.Context(), run),
				"disposition": "stale_claim",
			}
			if result.RegistrationEvidence != "" {
				stale["registration_evidence"] = result.RegistrationEvidence
			}
			if result.CheckpointPublication != "" {
				stale["checkpoint_publication"] = result.CheckpointPublication
			}
			httpx.JSON(w, http.StatusConflict, stale)
		case errors.Is(err, workersvc.ErrCredentialSwitchUncertainParkPending):
			// Issue #4201: a pending wall or reserve pause owns the park; the worker takes that one
			// instead of the uncertain hold. Nothing was written. Same {run, reason} shape as the
			// other typed 409 refusals.
			httpx.JSON(w, http.StatusConflict, map[string]any{
				"run":    h.workerRunDTO(r.Context(), run),
				"reason": "park_pending",
			})
		case errors.Is(err, workersvc.ErrCredentialSwitchReleaseRetired):
			// Issue #4201 m3a: the worker's current registration negotiated in-place apply, so a v1
			// release (or an un-fenced hold) is a protocol bug. Nothing was written.
			httpx.JSON(w, http.StatusConflict, map[string]any{
				"run":    h.workerRunDTO(r.Context(), run),
				"reason": "credential_switch_release_retired",
			})
		case errors.Is(err, workersvc.ErrRunNotOwned):
			// Issue #2950: a machine-readable reason so the worker can BLOCK (not retire) its
			// write-ahead terminal journal instead of retrying a 404 forever. Body is exactly
			// {error, reason}: no run body, no ownership change, and deliberately not the
			// stale_claim disposition. The ownership check runs before any generation fence, so
			// this answers whenever the run's worker_id is not this worker (another worker or
			// NULL), at any generation; it proves neither a newer claim nor a landed outcome.
			httpx.ErrorReason(w, http.StatusNotFound, "run not found for this worker", "run_not_owned")
		case errors.Is(err, workersvc.ErrPublicationEnrollmentChanged):
			// The run was enrolled while this report waited for its lock; nothing was written.
			// A retryable 503 (not a 409 no-op ack), so the worker re-sends the report.
			httpx.ErrorReason(w, http.StatusServiceUnavailable, "publication enrollment changed; retry", "publication_enrollment_changed")
		case errors.Is(err, workersvc.ErrRunWallExpired):
			ack, ackErr := h.workerStateAck(w, r, run)
			if ackErr != nil {
				httpx.Error(w, http.StatusInternalServerError, "semantic completion authority unavailable")
				return
			}
			ack["applied"] = false
			ack["reason"] = "wall_expired"
			if result.RegistrationEvidence != "" {
				ack["registration_evidence"] = result.RegistrationEvidence
			}
			httpx.JSON(w, http.StatusConflict, ack)
		case req.State != "running" && h.refuseFreshPreSeedOnGuard(w, r, wkr, runID, run, err):
			// Issue #4628: a park or fail writer that reached the fresh resume guard instead of
			// skipping the run; the reply is already written.
		case errors.Is(err, workersvc.ErrInvalidRegistrationEvidence), errors.Is(err, workersvc.ErrInvalidCheckpointPublication):
			httpx.Error(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, workersvc.ErrJobNeverParks):
			// The service error text already reads "invalid run state: a job run never parks (<state>)".
			httpx.Error(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, workersvc.ErrInvalidState):
			httpx.Error(w, http.StatusBadRequest, "state must be one of running, awaiting_approval, awaiting_input, awaiting_followup, limit_wait, recovery_wait, paused, pause_failed, credential_switch, credential_switch_failed, credential_switch_held, credential_switch_hold_settled, credential_switch_uncertain, codex_switch_stopped, clarification_settled, followup_finalize, plan_approval_expired, completed, failed")
		default:
			slog.Error("worker run state", "error", err)
			httpx.Error(w, http.StatusInternalServerError, "internal error")
		}
		return
	}
	if !applied && req.State == "recovery_wait" && req.RecoveryCause != nil &&
		*req.RecoveryCause == "retained_recovery_adoption_failed" && req.RecoveryDetail != nil &&
		*req.RecoveryDetail == workersvc.RecoveryDetailSourceEndDeclined && req.ClaimGeneration != nil &&
		*req.ClaimGeneration > 0 && run.ClaimGeneration == *req.ClaimGeneration && req.RegisterNonce != "" &&
		run.Status == "recovery_wait" && run.RecoveryWaitCause.String == *req.RecoveryCause &&
		run.RecoveryWaitDetail.String == *req.RecoveryDetail && run.ClaimReleasedAt.Valid &&
		run.ReleasedWorkerID.Valid && run.ReleasedWorkerID.Bytes == wkr.ID &&
		run.ReleasedWorkerNonce.Valid && run.ReleasedWorkerNonce.String == req.RegisterNonce && run.StopKind.String == "" {
		// The service validated current registration and prior evidence under the worker lock.
		// ACK a lost response to that exact hold without repeating transition effects.
		ack, ackErr := h.workerStateAck(w, r, run)
		if ackErr != nil {
			httpx.Error(w, http.StatusInternalServerError, "semantic completion authority unavailable")
			return
		}
		ack["applied"] = false
		httpx.JSON(w, http.StatusOK, ack)
		return
	}
	if !applied {
		// The transition was a no-op: 409 with the run's REAL status, which the worker
		// reads off the body.
		//
		// This used to say "the run was already terminal (e.g. cancelled out from under
		// the worker)", and PRD #35 made that false in the same commit that shipped
		// limit_wait. A 409 now means any of: the run was already terminal; the park's
		// POSITIVE source guard rejected a report against a run that is not `running`;
		// the report was a re-delivered park onto an already-parked run; or the run is a
		// judge, which never parks. What they share — and the only thing the worker may
		// infer — is that THIS report changed nothing.
		//
		// 🔴 A 409 IS NOT "THE RUN IS FINISHED", AND THE WORKER MUST NOT KEY CLEANUP ON
		// IT. The worker's carve-out (skip the clone/plugin-dir/HOME removals) keys off
		// the RETURNED STATUS matching the requested park, never off applied, because
		// the three most common ways a park does not happen (budget spent, park too far,
		// run opted out) are server-side FAILURES delivered as 200s with
		// status: "failed", where applied is TRUE. An applied-keyed branch leaks the
		// disk on exactly those.
		//
		// Issue #4628: a park or fail report of a fresh resume destination whose transfer is claimed
		// and not yet seeded is not an ordinary no-op: the excluded writer skipped the run, and the
		// worker must abandon the transfer, so it gets the typed fresh_resume_pre_seed refusal.
		if req.State != "running" && h.refuseFreshPreSeed(w, r, wkr, run) {
			return
		}
		ack, ackErr := h.workerStateAck(w, r, run)
		if ackErr != nil {
			httpx.Error(w, http.StatusInternalServerError, "semantic completion authority unavailable")
			return
		}
		if req.State == "followup_finalize" {
			// Issue #4479: an early no-op return in the service (an owner hold, a policy episode, an
			// iteration-budget pause) is a refusal too. Without a reason the worker would read the
			// 409 as unconfirmed and retry forever.
			ack["applied"] = false
			ack["reason"] = workersvc.FollowupFinalizeReasonRefused
		}
		if req.RequireRunning {
			ack["applied"] = false
			if run.Status == "running" && run.PauseMode.String == "wall" {
				ack["reason"] = "wall_pending"
			}
		}
		if result.RegistrationEvidence != "" {
			ack["registration_evidence"] = result.RegistrationEvidence
		}
		if result.CheckpointPublication != "" {
			ack["checkpoint_publication"] = result.CheckpointPublication
		}
		httpx.JSON(w, http.StatusConflict, ack)
		return
	}
	ack, ackErr := h.workerStateAck(w, r, run)
	if ackErr != nil {
		httpx.Error(w, http.StatusInternalServerError, "semantic completion authority unavailable")
		return
	}
	if result.RegistrationEvidence != "" {
		ack["registration_evidence"] = result.RegistrationEvidence
	}
	if result.CheckpointPublication != "" {
		ack["checkpoint_publication"] = result.CheckpointPublication
	}
	if result.RevisionInputID != nil {
		ack["revision_input_id"] = *result.RevisionInputID
		ack["superseded_revision_input_ids"] = append([]int64{}, result.SupersededRevisionInputIDs...)
	}
	if req.RequireRunning {
		ack["applied"] = true
	}
	if result.CompletedPublicationReceipt != nil {
		ack["completed_publication_receipt"] = result.CompletedPublicationReceipt
	}
	if result.PublicationHoldReceipt != nil {
		// Issue #4838: present only on the applied publication_forge_auth_rejected park.
		ack["publication_hold_receipt"] = result.PublicationHoldReceipt
	}
	if result.CompletedPublicationReason != "" {
		ack["completed_publication_reason"] = result.CompletedPublicationReason
	}
	if req.State == "credential_switch" {
		// PRD #1247 M5b (BLOCKING-2 rework): the held-state credential-switch RELEASE applied — a
		// FRESH requeue (status 'queued') OR an idempotent release after a reclaim (applied, status
		// 'running'). Tell the worker EXPLICITLY the release took, so enterCredentialSwitch accepts
		// it regardless of the run's status. It previously required status == 'queued' and so gave
		// up on the idempotent-after-reclaim success (applied=true, status 'running'), leaving the
		// old flight to continue on a claim the reclaim already owns.
		ack["disposition"] = "released"
	}
	switch req.State {
	case "credential_switch_held":
		// Issue #3181: the hold applied (or replayed idempotently): the run is paused with its
		// claim kept while the worker finishes its own operations. The worker keys on this.
		ack["disposition"] = "held"
	case "credential_switch_hold_settled":
		// Issue #3181: the settlement acknowledgement applied (or replayed): the hold is now
		// credential_switch_unsettled and the owner's Resume is open.
		ack["disposition"] = "hold_settled"
	case "codex_switch_stopped":
		ack = stoppedSettlementAck(run)
	case "credential_switch_uncertain":
		// Issue #4201: the uncertain-apply park applied (or replayed): the run is paused for the
		// owner with its claim, worker and session kept. The worker keys on this.
		ack["disposition"] = "uncertain"
	case "clarification_settled":
		// Issue #3985: the settlement applied (or replayed): the run is back at awaiting_approval
		// with the human revise still pending. The worker keys on this.
		ack["disposition"] = "clarification_settled"
	case "followup_finalize":
		// Issue #4479: the admission applied (or replayed): the run is running again for the
		// worker's finalize and will not re-park on this claim. The worker keys on this.
		ack["applied"] = true
		ack["disposition"] = "followup_finalize_admitted"
	case "plan_approval_expired":
		// Issue #5068: the expiry applied (or replayed): the run is cancelled with
		// terminal_outcome plan_expiry (set by workerStateAck from the run's plan_expired_at).
		ack["applied"] = true
		ack["disposition"] = "plan_approval_expired"
	case "awaiting_followup":
		// Issue #4479: the park sequence the worker echoes in its followup_finalize report. Only an
		// applied park that left the run awaiting_followup carries it.
		if run.Status == "awaiting_followup" && run.FollowupParkSeq > 0 {
			ack["followup_park_seq"] = run.FollowupParkSeq
		}
	}
	if req.State == "awaiting_approval" && gateRevision > 0 {
		// PRD #1795 M1 (decision 5): the revision this report was answered with, allocated or
		// returned inside the report's transaction and threaded back from SetStateReport, never
		// re-read after commit. The worker confirms THIS revision for bound-verdict matching.
		ack["gate_revision"] = gateRevision
		if presentation, approval := workersvc.SemanticGateBindingFromRun(run); presentation != nil {
			ack["semantic_presentation"] = presentation
			ack["semantic_approval"] = approval
		}
	}
	if result.Reconciliation != nil {
		var supersededIDs *[]int64
		if result.RevisionInputID != nil {
			ids := append([]int64{}, result.SupersededRevisionInputIDs...)
			supersededIDs = &ids
		}
		httpx.JSON(w, http.StatusOK, workerReconciledStateAck{
			RevisionInputID: result.RevisionInputID, SupersededRevisionInputIDs: supersededIDs,
			Run: ack["run"], CredentialSwitch: ack["credential_switch"], Disposition: ack["disposition"],
			CheckpointPublication: result.CheckpointPublication, RegistrationEvidence: result.RegistrationEvidence,
			leadReconciliationResponse: reconciliationResponse(0, result.Reconciliation),
		})
		return
	}
	httpx.JSON(w, http.StatusOK, ack)
}

// maxCredentialSwitchApplyBody bounds the apply request: 64 old_cumulative entries of keys up to 200
// bytes plus the fixed fields fit well inside it.
const maxCredentialSwitchApplyBody = 32 << 10

// WorkerCredentialSwitchApply answers POST /api/worker/runs/{id}/credential-switch/apply (issue
// #4201): the in-place Claude credential switch. The body is strict and bounded; the response
// carries a plaintext token on an applied outcome, so it is never cacheable. A run the worker does
// not hold is the same exact 404 the other worker run routes answer; every other refusal is a 200
// with an outcome the worker dispatches on.
func (h *Handler) WorkerCredentialSwitchApply(w http.ResponseWriter, r *http.Request) {
	wkr, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	var req workersvc.CredentialSwitchApplyRequest
	if err := httpx.DecodeJSONStrictBounded(r, &req, maxCredentialSwitchApplyBody); err != nil {
		httpx.RespondDecodeError(w, err, "invalid request body")
		return
	}
	res, err := h.wsvc.ApplyCredentialSwitch(r.Context(), wkr, runID, req)
	if err != nil {
		switch {
		case errors.Is(err, workersvc.ErrInvalidApplyRequest):
			httpx.Error(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, workersvc.ErrRunNotOwned):
			httpx.Error(w, http.StatusNotFound, "run not found for this worker")
		default:
			// The error never carries token bytes (the service returns it before any token is read
			// back into a result), and the result itself is not logged here.
			slog.Error("worker credential switch apply", "error", err)
			httpx.Error(w, http.StatusInternalServerError, "internal error")
		}
		return
	}
	slog.Info("worker credential switch apply", "run_id", runID, "worker_id", wkr.ID, "result", res)
	httpx.JSON(w, http.StatusOK, res)
}

// WorkerCodexSwitchPreflight returns only a bounded, point-in-time decision.
// It never grants authority; apply repeats validation in its write transaction.
func (h *Handler) WorkerCodexSwitchPreflight(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	wkr, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	var req workersvc.CodexSwitchPreflightRequest
	if err := httpx.DecodeJSONStrictBounded(r, &req, maxCredentialSwitchApplyBody); err != nil {
		httpx.RespondDecodeError(w, err, "invalid request body")
		return
	}
	res, err := h.wsvc.PreflightCodexCredentialSwitch(r.Context(), wkr, runID, req)
	if err != nil {
		if errors.Is(err, workersvc.ErrInvalidApplyRequest) || errors.Is(err, workersvc.ErrCredentialOverridePinnedNeedsSecret) {
			httpx.Error(w, http.StatusBadRequest, "invalid request body")
		} else {
			httpx.Error(w, http.StatusInternalServerError, "internal error")
		}
		return
	}
	httpx.JSON(w, http.StatusOK, res)
}

// workerStateAck builds the state-report ack body: the run DTO plus, when a held-state switch is
// pending for the run's CURRENT claim, the worker-facing credential_switch signal (PRD #1247 M5,
// D3/D4). It is shared by the 200 ack and the ORDINARY not-applied 409 ack — both hand back a run
// the worker may still be holding, so both must carry the switch signal. It is deliberately NOT
// used for the stale_claim 409 disposition, which already tells the worker to STOP the flight.
// A non-nil completion_pending also sets the header that grants the worker its bounded
// pending allowance on top of the ordinary ACK cap (PRD #1230 M4).
func (h *Handler) workerStateAck(w http.ResponseWriter, r *http.Request, run store.Run) (map[string]any, error) {
	pending, err := workersvc.CompletionPending(run)
	if err != nil {
		return nil, err
	}
	if pending != nil {
		w.Header().Set(apitypes.CompletionPendingHeader, apitypes.CompletionPendingVersion)
	}
	dto := h.workerRunDTO(r.Context(), run)
	dto.CompletionPending = pending
	ack := map[string]any{"run": dto}
	// Issue #5068: the provenance of a cancelled run, so a worker can tell the plan-approval expiry
	// terminal from an owner cancel.
	if outcome := workersvc.TerminalOutcomeFor(run); outcome != "" {
		ack["terminal_outcome"] = outcome
	}
	if sig := workersvc.PendingCredentialSwitchSignal(run); sig != nil {
		ack["credential_switch"] = sig
	}
	return ack, nil
}

// WorkerRunInputs consumes and returns any pending steering inputs, FIFO.
func (h *Handler) WorkerRunInputs(w http.ResponseWriter, r *http.Request) {
	wkr, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	var generation *int64
	if raw := r.URL.Query().Get("claim_generation"); raw != "" {
		value, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || value <= 0 {
			httpx.Error(w, http.StatusBadRequest, "claim_generation must be positive")
			return
		}
		generation = &value
	}
	res, err := h.wsvc.ConsumeInputs(r.Context(), wkr, runID, generation)
	if err != nil {
		if errors.Is(err, workersvc.ErrMissingClaimGeneration) || errors.Is(err, workersvc.ErrStaleClaim) {
			httpx.ErrorReason(w, http.StatusConflict, err.Error(), "stale_claim")
			return
		}
		if errors.Is(err, workersvc.ErrRunNotOwned) {
			httpx.Error(w, http.StatusNotFound, "run not found for this worker")
			return
		}
		slog.Error("worker run inputs", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	// inputs is ALWAYS an array (never nil) — the consume-nothing path returns an empty slice.
	inputs := res.Inputs
	if inputs == nil {
		inputs = []workersvc.InputDTO{}
	}
	body := map[string]any{"inputs": inputs}
	if res.TerminalCancelled != nil {
		body["terminal_cancelled"] = res.TerminalCancelled
		// Issue #5068: plan_expiry vs owner_cancel, beside (not inside) the stop-only signal.
		body["terminal_outcome"] = res.TerminalOutcome
	}
	// PRD #1247 M5 (D3/D4, step 2): surface the held-state switch signal on EVERY inputs
	// response — including an empty-inputs poll (the idle gate/question/follow-up waiters poll
	// this route continuously) — so the worker holding the current claim learns a switch was
	// requested and begins its local release. Omitted when no switch is pending for this claim.
	if res.CredentialSwitch != nil {
		body["credential_switch"] = res.CredentialSwitch
	}
	// Issue #1673: declare receipt mode on the reply itself. A worker that advertised
	// input_receipts_v1 can still reach an older api pod mid-roll, which consumes on read and
	// sends no marker; the worker then routes that reply at once instead of waiting on an ACK.
	if res.Receipts {
		body["receipts"] = true
	}
	// PRD #2603: the effective model-written Now-summary setting for THIS run's owner (instance
	// switch AND the owner's own switch). One cheap read per poll: the instance key is a cache
	// hit and the user switch is a primary-key read. Left out on the consume-nothing early
	// returns (OwnerID unset) and on a read error; the worker reads a missing field as off, so a
	// failed read can never spend a token.
	if res.OwnerID != uuid.Nil {
		if on, err := h.EffectiveNowSummary(r.Context(), res.OwnerID); err != nil {
			slog.Warn("worker run inputs: now summary setting", "run_id", runID, "error", err)
		} else {
			body["now_summary"] = on
		}
	}
	httpx.JSON(w, http.StatusOK, body)
}

// inputReceiptFunc is one of the workersvc receipt entry points (ACK, APPLIED, DISCARDED),
// which share a body, auth, capability requirement and status mapping.
type inputReceiptFunc func(ctx context.Context, wkr store.Worker, runID uuid.UUID, generation int64, ids []int64) (workersvc.InputReceiptResult, error)

func (h *Handler) workerInputReceipt(w http.ResponseWriter, r *http.Request, receipt inputReceiptFunc) {
	wkr, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	var body struct {
		IDs             []int64 `json:"ids"`
		ClaimGeneration *int64  `json:"claim_generation"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil || body.ClaimGeneration == nil {
		httpx.Error(w, http.StatusBadRequest, "invalid input receipt body")
		return
	}
	res, err := receipt(r.Context(), wkr, runID, *body.ClaimGeneration, body.IDs)
	if err != nil {
		switch {
		case errors.Is(err, workersvc.ErrRunNotOwned):
			// Typed, like the 409: the worker ends its flight only on reason "stale", and keeps
			// retrying an untyped 404 (an older api pod without this route, mid-roll).
			httpx.ErrorReason(w, http.StatusNotFound, "run not found", workersvc.ReceiptStale)
		case errors.Is(err, workersvc.ErrInputReceiptInvalid):
			httpx.Error(w, http.StatusBadRequest, "invalid input ids or capability")
		case errors.Is(err, workersvc.ErrInputReceiptConflict):
			// The inactive reason tells the worker whether to keep polling (switch_pending)
			// or end its old flight (released, stale); empty for a row-state conflict.
			var conflict *workersvc.InputReceiptConflictError
			reason := ""
			if errors.As(err, &conflict) {
				reason = conflict.Reason
			}
			httpx.ErrorReason(w, http.StatusConflict, "input receipt conflicts with claim", reason)
		default:
			slog.Error("worker input receipt", "error", err)
			httpx.Error(w, http.StatusInternalServerError, "internal error")
		}
		return
	}
	httpx.JSON(w, http.StatusOK, res)
}

func (h *Handler) WorkerRunInputsAck(w http.ResponseWriter, r *http.Request) {
	h.workerInputReceipt(w, r, h.wsvc.AckInputs)
}

func (h *Handler) WorkerRunInputsApplied(w http.ResponseWriter, r *http.Request) {
	h.workerInputReceipt(w, r, h.wsvc.ApplyInputs)
}

// WorkerRunInputsIncluded records follow_up rows the worker put into an executor prompt. Same
// body, auth and status mapping as the other receipts; fenced on the caller's claim only (see
// workersvc.Service.IncludeInputs), and a worker without input_inclusion_v1 is a 400.
func (h *Handler) WorkerRunInputsIncluded(w http.ResponseWriter, r *http.Request) {
	h.workerInputReceipt(w, r, h.wsvc.IncludeInputs)
}

// WorkerRunInputsDiscarded settles approve_plan inputs the worker received and dropped as
// stale (issue #1604): a discarded approve must leave the replay list, which is oldest-first
// and capped, without counting as a human plan approval. Same body, auth, capability and
// status mapping as APPLIED; a non-approve_plan id is a 400.
func (h *Handler) WorkerRunInputsDiscarded(w http.ResponseWriter, r *http.Request) {
	h.workerInputReceipt(w, r, h.wsvc.DiscardInputs)
}

// WorkerRunFollowUps returns the already-consumed follow_up inputs of a run this worker owns,
// oldest first, as {"inputs": [...]} in the /inputs shape (issue #1660). READ ONLY. The worker
// reads it on every claim to rehydrate the run's operator constraints, which it attaches to
// every subagent dispatch. A run this worker does not hold is a 404.
func (h *Handler) WorkerRunFollowUps(w http.ResponseWriter, r *http.Request) {
	wkr, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	inputs, err := h.wsvc.ConsumedFollowUps(r.Context(), wkr, runID)
	if err != nil {
		if errors.Is(err, workersvc.ErrRunNotOwned) {
			httpx.Error(w, http.StatusNotFound, "run not found for this worker")
			return
		}
		slog.Error("worker run follow-ups", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"inputs": inputs})
}

// WorkerRunOwnership returns the current status of a run this worker owns —
// a lightweight, READ-ONLY ownership/terminality probe (#559). The interactive
// park-SKIP path uses it to detect a mid-turn reclaim (404) or a terminal
// transition (200 with a terminal status) early, restoring the ACK the skipped
// awaiting_followup park report used to give.
func (h *Handler) WorkerRunOwnership(w http.ResponseWriter, r *http.Request) {
	wkr, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	if _, cleanup := r.URL.Query()["purpose"]; cleanup {
		h.workerCodeSnapshotCleanup(w, r, wkr, runID)
		return
	}
	own, err := h.wsvc.RunOwnership(r.Context(), wkr, runID)
	if err != nil {
		if errors.Is(err, workersvc.ErrRunNotOwned) {
			httpx.Error(w, http.StatusNotFound, "run not found for this worker")
			return
		}
		slog.Error("worker run ownership", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	// PRD #1392 M1 (D10): recovery_retry_not_before rides the ownership probe so a worker
	// reconciling an unknown forge-park outcome (a transport failure after the report was sent)
	// can still quote the acknowledged retry time on its feed event. Explicit NULL
	// distinguishes an owner hold from an omitted stamp on a non-parked run.
	//
	// PRD #1391 Run B M4: claim_generation rides the same probe (additive) so the run-lane claim
	// router can proceed ONLY on a claimed/running row AT the claim's generation, and end the
	// attempt (no report) on a terminal status or a DIFFERENT generation.
	guarded, err := h.wsvc.RunInventoryGuard(r.Context(), wkr, runID, own.ClaimGeneration)
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	// Issue #3860: cancellation_requested is the read-only signal the worker's held-seam
	// refusal path reads. It is true only for a stop_kind='cancelled' run with a deliverable
	// cancel input; it carries no generation or status filter of its own, so the worker acts
	// on it only with a claimed/running status, its own claim_generation and
	// claim_released=false from this same body. Always present, false when unknown.
	body := map[string]any{"status": own.Status, "claim_generation": own.ClaimGeneration, "inventory_guarded": guarded, "hold_reason": own.HoldReason, "claim_released": own.ClaimReleased, "gate_revision": own.GateRevision, "cancellation_requested": own.CancellationRequested, "plan_expired": own.PlanExpired}
	if own.RecoveryRetryNotBefore != nil || own.Status == "recovery_wait" {
		body["recovery_retry_not_before"] = own.RecoveryRetryNotBefore
	}
	// Issue #4838: the park cause and phase, the active publication hold reason and the
	// same-generation auth-hold fence, all from the one ownership row, so a worker that lost the ACK
	// of a publication_forge_auth_rejected park reconciles it from a single read. Explicit null when
	// absent.
	body["recovery_wait_cause"] = own.RecoveryWaitCause
	body["recovery_wait_phase"] = own.RecoveryWaitPhase
	body["publication_hold_reason"] = own.PublicationHoldReason
	body["publication_auth_hold_generation"] = own.PublicationAuthHoldGeneration
	httpx.JSON(w, http.StatusOK, body)
}

// Message-gaps read bounds (PRD #1391 Run B M3c). maxMessageGapsThrough caps the `through` query
// param well below math.MaxInt32 so the query's `through+1` sentinel and the int32 casts never
// overflow; it is far above any real run's message count. defaultMessageGapsLimit /
// maxMessageGapsLimit bound the page size — the default when `limit` is omitted, the hard ceiling
// a larger value is clamped to.
const (
	maxMessageGapsThrough   = 1 << 30
	defaultMessageGapsLimit = 256
	maxMessageGapsLimit     = 1024
)

// WorkerRunMessageGaps returns the MISSING message-seq ranges in [1..through] for a run this worker
// holds at its current, unreleased claim (PRD #1391 Run B M3c). Worker-authenticated, run-scoped,
// generation-fenced and keyset-paginated: required `claim_generation` (>=0), `through` (>=0, <= a
// cap), `limit` (default 256, hard-capped) and `cursor` (the previous page's next_cursor). A
// foreign worker, or a stale/released flight, is 404 (ErrRunNotOwned) — it must not inspect or fill
// a newer flight's gaps. Response: {"gaps":[{"first":F,"last":L},...], "next_cursor":<seq or omitted>}.
func (h *Handler) WorkerRunMessageGaps(w http.ResponseWriter, r *http.Request) {
	wkr, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	// claim_generation: required and non-negative. The journal generation is what prevents an old
	// same-worker flight from inspecting a newer reclaim's gaps; this endpoint and terminal_fence
	// ship together, so there is no legacy generation-less caller to admit.
	claimGeneration, perr := strconv.ParseInt(r.URL.Query().Get("claim_generation"), 10, 64)
	if perr != nil || claimGeneration < 0 {
		httpx.Error(w, http.StatusBadRequest, "claim_generation must be a non-negative integer")
		return
	}
	// through: required, >= 0, <= the cap (a bounded window the keyset walks).
	through := int64(0)
	if raw := r.URL.Query().Get("through"); raw != "" {
		n, perr := strconv.ParseInt(raw, 10, 64)
		if perr != nil || n < 0 || n > maxMessageGapsThrough {
			httpx.Error(w, http.StatusBadRequest, "through must be an integer in [0, 2^30]")
			return
		}
		through = n
	}
	// cursor: the seq keyset value to resume after; >= 0. 0 (the default) starts from the head.
	cursor := int64(0)
	if raw := r.URL.Query().Get("cursor"); raw != "" {
		n, perr := strconv.ParseInt(raw, 10, 64)
		if perr != nil || n < 0 || n > maxMessageGapsThrough {
			httpx.Error(w, http.StatusBadRequest, "cursor must be an integer in [0, 2^30]")
			return
		}
		cursor = n
	}
	// limit: default when omitted, clamped to the hard ceiling; a value <= 0 is invalid.
	limit := int64(defaultMessageGapsLimit)
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, perr := strconv.ParseInt(raw, 10, 64)
		if perr != nil || n <= 0 {
			httpx.Error(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		if n > maxMessageGapsLimit {
			n = maxMessageGapsLimit
		}
		limit = n
	}
	page, err := h.wsvc.RunMessageGaps(r.Context(), wkr, runID, claimGeneration, through, cursor, limit)
	if err != nil {
		if errors.Is(err, workersvc.ErrRunNotOwned) {
			httpx.Error(w, http.StatusNotFound, "run not found for this worker")
			return
		}
		slog.Error("worker run message gaps", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	body := map[string]any{"gaps": page.Gaps}
	if page.NextCursor != nil {
		body["next_cursor"] = *page.NextCursor
	}
	httpx.JSON(w, http.StatusOK, body)
}

// WorkerRunOrphanClassification classifies a clone orphan's OWNER run (issue #1319): the
// {id} path param is the CLAIMANT run the worker currently holds (the authz anchor + source
// of the current repo), and the ?owner query param is the orphan's owner run id. The service
// scopes the read to the worker's OWNER (user) + the claimant's repo — NOT worker_id — so a
// terminal owner that moved workers is still found. ErrRunNotOwned (claimant not held, a
// repo-less claimant, or no matching owner run) maps to 404, mirroring WorkerRunOwnership.
func (h *Handler) WorkerRunOrphanClassification(w http.ResponseWriter, r *http.Request) {
	wkr, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	claimantRunID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	ownerRunID, err := uuid.Parse(r.URL.Query().Get("owner"))
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid owner run id")
		return
	}
	id, err := h.wsvc.RunOrphanClassification(r.Context(), wkr, claimantRunID, ownerRunID)
	if err != nil {
		if errors.Is(err, workersvc.ErrRunNotOwned) {
			httpx.Error(w, http.StatusNotFound, "run not found for this worker")
			return
		}
		slog.Error("worker run orphan classification", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{
		"status": id.Status, "repo_id": id.RepoID.String(), "kind": id.Kind,
		"issue_iid": id.IssueIID, "branch": id.Branch, "pipeline_ref": id.PipelineRef, "pipeline_id": id.PipelineID,
	})
}

// WorkerRunCompletionPermit is the completion-interlock permit endpoint (PRD #1226 M2, D4/D5):
// the worker requests a permit bound to the frozen contract revision, the source branch, and the
// EXACT final head. The service applies the claim fence, recomputes the unmet structural
// criteria server-side, and either issues an idempotent permit or returns a structured
// non-terminal denial. Mirrors WorkerRunState's decode/auth pattern.
func (h *Handler) WorkerRunCompletionPermit(w http.ResponseWriter, r *http.Request) {
	wkr, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	var body struct {
		ScopeCapped      *bool  `json:"scope_capped"`
		ContractRevision int    `json:"contract_revision"`
		Branch           string `json:"branch"`
		Head             string `json:"head"`
		// PRD #1247 M5 (D3): the claim generation the worker holds. A CAPABILITY worker stamps it so
		// RequestCompletionPermit's fence refuses to issue a permit for a released/superseded stale
		// flight. Legacy omission is allowed only before reconciliation. Reconciled runs require a
		// positive generation regardless of capability. The field must exist because decoding
		// rejects unknown fields.
		ClaimGeneration *int64 `json:"claim_generation"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	branch := strings.TrimSpace(body.Branch)
	head := strings.TrimSpace(body.Head)
	if body.ContractRevision < 1 || branch == "" || head == "" {
		httpx.Error(w, http.StatusBadRequest, "contract_revision (>=1), branch and head are required")
		return
	}
	res, err := h.wsvc.RequestCompletionPermit(r.Context(), wkr, runID, workersvc.CompletionPermitRequest{
		ContractRevision: body.ContractRevision, Branch: branch, Head: head, ClaimGeneration: body.ClaimGeneration, ScopeCapped: body.ScopeCapped,
	})
	if err != nil {
		switch {
		case errors.Is(err, workersvc.ErrRunNotOwned):
			httpx.Error(w, http.StatusNotFound, "run not found for this worker")
		case errors.Is(err, workersvc.ErrCompletionStaleClaim):
			// PRD #1247 M5: the generation fence refused — a held-state switch RELEASED this claim or
			// a reclaim SUPERSEDED it, so no permit is issued for the stale flight. 409, non-terminal.
			httpx.Error(w, http.StatusConflict, "run is not in a live claimed state for this worker")
		case errors.Is(err, workersvc.ErrMissingClaimGeneration):
			// PRD #1247 M5: a CAPABILITY worker omitted claim_generation, so the fence could not
			// engage. Refuse (409) rather than issue an unfenced permit, mirroring WorkerRunState.
			httpx.Error(w, http.StatusConflict, "this worker must stamp claim_generation on the completion permit request")
		default:
			slog.Error("worker run completion permit", "error", err)
			httpx.Error(w, http.StatusInternalServerError, "internal error")
		}
		return
	}
	httpx.JSON(w, http.StatusOK, res)
}

// completionAttemptNonClosing preserves presence through the outer strict decoder.
// Decoding this value field invokes UnmarshalJSON for explicit null; omission leaves Value nil.
type completionAttemptNonClosing struct {
	Value *workersvc.CompletionNonClosing
}

func (n *completionAttemptNonClosing) UnmarshalJSON(data []byte) error {
	var body struct {
		Reason *string `json:"reason"`
	}
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		return err
	}
	if body.Reason == nil {
		return workersvc.ErrInvalidNonClosing
	}
	n.Value = &workersvc.CompletionNonClosing{Reason: *body.Reason}
	return nil
}

// WorkerRunCompletionAttempt records a bounded attempt and returns the server-authoritative unmet set.
func (h *Handler) WorkerRunCompletionAttempt(w http.ResponseWriter, r *http.Request) {
	wkr, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	var body struct {
		NonClosing completionAttemptNonClosing `json:"non_closing"`
		// PRD #1226 M3: the lead's signal_done declaration. The service subset-validates it
		// against the frozen list and union-merges it into runs.milestones_completed before
		// recomputing unmet. Omitted/null ⇒ nothing declared this attempt (union no-op).
		MilestonesCompleted []string `json:"milestones_completed"`
		Head                string   `json:"head"`
		WorktreeFingerprint string   `json:"worktree_fingerprint"`
		// PRD #1247 M5 (D3): the claim generation the worker holds. A CAPABILITY worker stamps it so
		// the RecordCompletionAttempt fence refuses a released/superseded stale flight's attempt.
		// Nullable + OPTIONAL, but the field must exist because httpx.DecodeJSON rejects unknown fields.
		ClaimGeneration *int64 `json:"claim_generation"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	res, err := h.wsvc.RecordCompletionAttempt(r.Context(), wkr, runID, workersvc.CompletionAttemptRequest{
		NonClosing:          body.NonClosing.Value,
		MilestonesCompleted: body.MilestonesCompleted,
		Head:                strings.TrimSpace(body.Head),
		WorktreeFingerprint: strings.TrimSpace(body.WorktreeFingerprint),
		ClaimGeneration:     body.ClaimGeneration,
	})
	if err != nil {
		switch {
		case errors.Is(err, workersvc.ErrRunNotOwned):
			httpx.Error(w, http.StatusNotFound, "run not found for this worker")
		case errors.Is(err, workersvc.ErrCompletionStaleClaim):
			httpx.Error(w, http.StatusConflict, "run is not in a live claimed state for this worker")
		case errors.Is(err, workersvc.ErrMissingClaimGeneration):
			// PRD #1247 M5: a CAPABILITY worker omitted claim_generation, so the fence could not
			// engage. Refuse (409) rather than record an unfenced attempt, mirroring WorkerRunState.
			httpx.Error(w, http.StatusConflict, "this worker must stamp claim_generation on the completion attempt")
		case errors.Is(err, workersvc.ErrInvalidNonClosing):
			httpx.Error(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, workersvc.ErrCompletionNotInterlocked):
			httpx.Error(w, http.StatusBadRequest, "run is not interlocked")
		default:
			slog.Error("worker run completion attempt", "error", err)
			httpx.Error(w, http.StatusInternalServerError, "internal error")
		}
		return
	}
	httpx.JSON(w, http.StatusOK, res)
}

// WorkerRunCompletionHold is the completion-interlock HOLD endpoint (PRD #1226 M4, D6): the worker
// reports the head it captured at hold time, and the service parks an owned, interlocked run with
// a recorded completion attempt (running/awaiting_input -> paused, hold_reason='completion_blocked').
//
// It mirrors WorkerRunState's applied/409 shape EXACTLY, and that shape is load-bearing for the
// park-order ack contract: on success it returns 200 with the paused run, and on a REFUSED hold it
// returns 409 with the run's ACTUAL status. That status is usually non-paused (a still-live run the
// guard rejected, or one that moved to queued/terminal), but it CAN be `paused`: an idempotent
// retry after a hold already landed — or a run an owner already paused — re-reads as `paused` while
// the guard (source running/awaiting_input) legitimately refuses. The worker keys its cleanup
// (removes the clone / plugin dir / HOME) off a `paused` status; a `paused` 409 is SAFE, not a bug,
// because the run IS already held and cleaning up an already-held run is idempotent (a later resume
// re-clones). A non-paused body means retain the run live. (A reclaim surfaces as ErrRunNotOwned ->
// 404, which the worker never reads as `paused`.)
func (h *Handler) WorkerRunCompletionHold(w http.ResponseWriter, r *http.Request) {
	wkr, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	var body struct {
		// The exact head the worker captured at hold time. Empty is allowed (the column is
		// nullable); the service NUL-strips + TrimSpaces it, matching the permit path.
		Head string `json:"head"`
		// PRD #1247 M5 (D3): the claim generation the worker holds. A CAPABILITY worker stamps it so
		// the hold's fence refuses to park a released/superseded stale flight's reclaimed run.
		// Nullable + OPTIONAL, but the field must exist because httpx.DecodeJSON rejects unknown fields.
		ClaimGeneration *int64 `json:"claim_generation"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	run, applied, err := h.wsvc.SetRunCompletionHold(r.Context(), wkr, runID, body.Head, body.ClaimGeneration)
	if err != nil {
		// Issue #4628: the paused write hit the fresh resume guard on a claimed, unseeded transfer.
		if h.refuseFreshPreSeedOnGuard(w, r, wkr, runID, run, err) {
			return
		}
		if errors.Is(err, workersvc.ErrRunNotOwned) {
			httpx.Error(w, http.StatusNotFound, "run not found for this worker")
			return
		}
		if errors.Is(err, workersvc.ErrMissingClaimGeneration) {
			// PRD #1247 M5: a CAPABILITY worker omitted claim_generation, so the hold's fence could
			// not engage. Refuse (409) rather than park unfenced, mirroring WorkerRunState.
			httpx.Error(w, http.StatusConflict, "this worker must stamp claim_generation on the completion hold")
			return
		}
		slog.Error("worker run completion hold", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	if !applied {
		// The hold's guard refused (wrong status, not interlocked, or no recorded completion
		// attempt): 409 with the run's REAL status, which the worker reads off the body and
		// retains the run on (it cleans up ONLY on a `paused` ack).
		// Issue #4628: unless the run's transfer is claimed for this worker, the typed pre-seed refusal.
		if h.refuseFreshPreSeed(w, r, wkr, run) {
			return
		}
		httpx.JSON(w, http.StatusConflict, map[string]any{"run": h.workerRunDTO(r.Context(), run)})
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"run": h.workerRunDTO(r.Context(), run)})
}

// WorkerRunWallPark is the wall-clock PARK endpoint (PRD #1497 M1, D4/D15): the worker reports it
// dropped its turn at the run's deadline and captured the tree, and the service parks the run
// (running -> paused, hold_reason='budget_exhausted') via the fenced SetRunWallPark whose SOLE
// authority is the three-term deadline. It mirrors WorkerRunCompletionHold's applied/409 shape,
// which is load-bearing for the park-order ack contract: 200 with the paused run on success; a
// 409 with the run's ACTUAL status when the park is REFUSED — usually `running` (the owner extended
// in the request-then-park window, so the worker clears its sticky wall mode, lifts its wall from
// the served total, and restarts the turn). An idempotent report after the SERVER already parked the
// row (ParkRunsAtWall beat the worker) is answered 200/`paused` (D16), and a captured head it
// carries is kept via RecordWallParkCapturedHead. A reclaim surfaces as ErrRunNotOwned -> 404.
func (h *Handler) WorkerRunWallPark(w http.ResponseWriter, r *http.Request) {
	wkr, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	var body struct {
		// The exact head the worker captured at park time. Empty is allowed (the column is
		// nullable; a degraded park reports it null); the service NUL-strips + TrimSpaces it.
		Head string `json:"head"`
		// Published reports whether the checkpoint was published to the forge (informational for the
		// degraded-park feed message, M2). The park transition itself does not depend on it — a
		// verified LOCAL capture makes the park (D4). Present so DecodeJSON does not reject it.
		Published bool `json:"published"`
		// PRD #1497 M1 (D16): the claim generation the worker holds. A wall_park_v1 worker stamps it
		// so the fence refuses a released/superseded stale flight's reclaimed run. Nullable + OPTIONAL.
		ClaimGeneration *int64 `json:"claim_generation"`
		// PRD #1809 M6 (D8): whether the checkpoint this park published contains the run's latest
		// committed work. Nullable + OPTIONAL, display-only (advertised as run_checkpoint_durability).
		CheckpointContainsLatest *bool `json:"checkpoint_contains_latest"`
	}
	if err := httpx.DecodeJSON(r, &body); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	run, applied, err := h.wsvc.ReportWallPark(r.Context(), wkr, runID, body.Head, body.Published, body.ClaimGeneration, body.CheckpointContainsLatest)
	if err != nil {
		if errors.Is(err, workersvc.ErrRunNotOwned) {
			httpx.Error(w, http.StatusNotFound, "run not found for this worker")
			return
		}
		slog.Error("worker run wall park", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	if !applied {
		// The park was refused (the owner extended in the window, or the run moved on): 409 with the
		// run's REAL status, which the worker reads off the body to clear the wall mode and restart.
		// Issue #4628: unless the run's transfer is claimed for this worker and unseeded, in which case
		// the typed fresh_resume_pre_seed refusal is the reply.
		if h.refuseFreshPreSeed(w, r, wkr, run) {
			return
		}
		httpx.JSON(w, http.StatusConflict, map[string]any{"run": h.workerRunDTO(r.Context(), run)})
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"run": h.workerRunDTO(r.Context(), run)})
}

// workerMemoryToDTO maps a stored entry to the worker-facing DTO. It carries run_id
// (provenance) but OMITS repo_id/repo_name — the worker already knows the run's repo
// and the write derives it server-side, so echoing it would be redundant surface.
func workerMemoryToDTO(m store.AgentMemory) apitypes.AgentMemoryDTO {
	dto := apitypes.AgentMemoryDTO{
		ID:        m.ID.String(),
		Title:     m.Title,
		Body:      m.Body,
		Basis:     normalizeMemoryBasis(m.Basis),
		Evidence:  memoryEvidence(m.Evidence),
		CreatedAt: m.CreatedAt.Time,
	}
	if m.RunID.Valid {
		dto.RunID = uuid.UUID(m.RunID.Bytes).String()
	}
	return dto
}

// normalizeMemoryBasis is the READ-side default for writer-declared provenance
// (PRD #266): a stored basis is surfaced only when it is one of the known trust
// labels ("observed" = the run saw it; "inferred" = the lead reasoned it). Anything
// else — NULL (a legacy pre-provenance row), empty, or an unrecognized value a
// worker sent — reads back as "inferred", the conservative label, so the DTO's Basis
// is never blank and an untrusted worker cannot invent a stronger-looking basis.
func normalizeMemoryBasis(basis pgtype.Text) string {
	if basis.Valid {
		switch basis.String {
		case "observed", "inferred":
			return basis.String
		}
	}
	return "inferred"
}

// memoryEvidence surfaces the stored evidence pointer, or "" when NULL/absent (the
// DTO field is omitempty, so an empty value is dropped from the JSON).
func memoryEvidence(evidence pgtype.Text) string {
	if evidence.Valid {
		return evidence.String
	}
	return ""
}

// WorkerSaveMemory persists one cross-run memory entry for the run's (user, repo)
// — the worker's save_memory tool (PRD #90). The identity is derived from the run
// claim inside the service, NEVER from the body: the body carries only {title,
// body}. A repo-less run is a 409, oversize/empty content a 400, the per-run write
// cap a 429.
func (h *Handler) WorkerSaveMemory(w http.ResponseWriter, r *http.Request) {
	wkr, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	var req apitypes.AgentMemoryWriteRequest
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	mem, err := h.wsvc.SaveMemory(r.Context(), wkr, runID, req.Title, req.Body, req.Basis, req.Evidence, req.ClaimGeneration)
	if err != nil {
		switch {
		case errors.Is(err, workersvc.ErrRunNotOwned):
			httpx.Error(w, http.StatusNotFound, "run not found for this worker")
		case errors.Is(err, workersvc.ErrMissingClaimGeneration):
			httpx.Error(w, http.StatusConflict, "claim_generation is required")
		case errors.Is(err, workersvc.ErrStaleClaim):
			httpx.Error(w, http.StatusConflict, "stale claim")
		case errors.Is(err, workersvc.ErrMemoryNoRepo):
			httpx.Error(w, http.StatusConflict, "this run has no repo, so it has no memory to write")
		case errors.Is(err, workersvc.ErrMemoryEmpty):
			httpx.Error(w, http.StatusBadRequest, "memory title and body must be non-empty")
		case errors.Is(err, workersvc.ErrMemoryTooLarge):
			httpx.Error(w, http.StatusBadRequest, "memory title must be at most 200 bytes and body at most 2048 bytes")
		case errors.Is(err, workersvc.ErrMemoryWriteCap):
			httpx.Error(w, http.StatusTooManyRequests, "this run has reached its memory write limit")
		default:
			slog.Error("worker save memory", "error", err)
			httpx.Error(w, http.StatusInternalServerError, "internal error")
		}
		return
	}
	// The write echo is the bare entry {id,title,body,basis,evidence,created_at}
	// (run_id is present on the read path, not the write echo). Basis is normalized
	// the same way the read mappers do, so the echo reflects what a later read will
	// return (an unknown/empty basis the worker sent comes back as "inferred").
	httpx.JSON(w, http.StatusCreated, apitypes.AgentMemoryDTO{
		ID:        mem.ID.String(),
		Title:     mem.Title,
		Body:      mem.Body,
		Basis:     normalizeMemoryBasis(mem.Basis),
		Evidence:  memoryEvidence(mem.Evidence),
		CreatedAt: mem.CreatedAt.Time,
	})
}

// WorkerListMemory returns the run's (user, repo) memory, newest first — the read
// half of the loop the worker composes (nonce-fenced, inert) into the lead's prompt
// at claim time (PRD #90). Scoped to the OWNED run's (user, repo); a repo-less run
// yields an empty list.
func (h *Handler) WorkerListMemory(w http.ResponseWriter, r *http.Request) {
	wkr, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	rows, err := h.wsvc.ListMemoryForRun(r.Context(), wkr, runID)
	if err != nil {
		if errors.Is(err, workersvc.ErrRunNotOwned) {
			httpx.Error(w, http.StatusNotFound, "run not found for this worker")
			return
		}
		slog.Error("worker list memory", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	out := make([]apitypes.AgentMemoryDTO, 0, len(rows))
	for _, m := range rows {
		out = append(out, workerMemoryToDTO(m))
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"memories": out})
}

// WorkerRunPublish is the api side of the M8 brokered checkpoint publish (PRD
// #122): the worker POSTs a raw delta PACKFILE (octet-stream body) plus the tip OID
// it claims (header X-Uzi-Checkpoint-Tip), naming ONLY the run id in the path. The
// api derives the repo/branch/PAT entirely from the run row and pushes the pack
// NON-FORCED to refs/uzi-checkpoints/<checkpoint-key> — the worker can never name the
// repo/ref/credential.
//
// This is a best-effort durability path: a 500 is ignored by the worker, and the
// benign "origin moved / unsupported" outcomes are 200 skips, not errors.
//
// Order (issue #4910): validation (the 400s), the deadline extension below, the live upload slot,
// then one of two paths. With the slot the body is read and the UNCHANGED PublishAttested runs, so
// the authority's answers (404, 409 stale_claim, 500, the 200 skips) are exactly the ones it always
// gave. Without it the body is drained (capped at maxPackBytes, never buffered, under the same
// deadlines), and the answer is a 200 {"published": false, "ref": "", "skipped": "busy"}; a drain
// that fails is a 413, 408 or 400, exactly as the admitted path's body read would answer it. There
// is no ownership gate in front of that answer: "busy" means only that there was no slot, and it
// says nothing about the run named in the URL, which is why its log line (answerPublishBusy) names
// that id as requested_run_id and never as run_id.
//
// The slot (workersvc.Service.AcquireLivePublishSlot) is a pool of one per api process that a
// request waits up to the service's livePublishSlotWait (3 s by default) for, or until its request
// context ends. Over HTTP/2 (what the worker negotiates on the TLS listener) a client that resets
// its stream or drops the connection ends that context, and so the wait. Over HTTP/1.1 (the plain
// listener) net/http does not watch the connection until the body has been read, so a departed
// client stays in the wait like a live one: it can still be admitted, and its departure shows up
// only at the body read, or as a cancelled context once a complete body has been read.
// `defer release()` here keeps the slot through the body read and PublishAttested's return,
// including the synchronous tail that outlives its context, and nothing else releases it: a client
// that cancels while the service call is running does not free the slot. The held and terminal
// routes have their own pool of four.
//
// The base listeners time a request out after 15 s, too short for an upload followed by a forge
// push, so this route extends its own deadlines through http.NewResponseController (the
// WorkerRunHeldPublication precedent). Every budget is measured from start, captured on handler
// entry (before the header and query validation); the deadlines themselves are set once that
// validation has passed, before the slot is taken, so the slot wait, the body read and the busy
// drain all run under them:
//
//	slot      workersvc livePublishSlotWait (3 s)  spent inside the upload window below, not added
//	                to it: the read deadline is absolute, so a request that waited w for the slot
//	                has upload-w left for its body, and the write deadline needs no extra term
//	upload    60 s  read deadline start+upload: the body read, or the busy drain (a stalled upload
//	                is a 408 and never reaches the publisher)
//	context  workersvc.PublishContextBudget  the one context handed to PublishAttested: a
//	                live-routed push is sent within its pre-push budget and the broker waits on
//	                it for its own ceiling
//	service  workersvc.PublishServiceBound  PublishAttested from entry to return: the context
//	                budget plus the detached retention work that can still run after it expires
//	grace     15 s  writing the answer
//
// and the write deadline is start + upload + service + grace. The vars (worker_publish_deadline.go) are
// named so a test can scale them, keeping the ratio. No other wrapper deadline is added: the
// service's own bounds are the argument, and cutting the context shorter would cut the
// request-context persist and track writes of the publish. (The detached retention bookkeeping
// runs on retentionBookkeepingCtx, which is WithoutCancel, and is not affected.)
func (h *Handler) WorkerRunPublish(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	wkr, ok := mw.WorkerFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "worker authentication required")
		return
	}
	runID, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	tip := r.Header.Get("X-Uzi-Checkpoint-Tip")
	if !checkpointTipRe.MatchString(tip) {
		httpx.Error(w, http.StatusBadRequest, "invalid checkpoint tip")
		return
	}
	// Issue #3194: the optional source attestation. Absent is a legacy or unattested publish
	// (nil); present must be a full OID, else a 400 (a worker bug) before anything is admitted.
	var attestedSource *string
	if raw, present := r.Header[http.CanonicalHeaderKey("X-Uzi-Checkpoint-Attested-Source")]; present {
		if len(raw) != 1 || !checkpointAttestedSourceRe.MatchString(raw[0]) {
			httpx.Error(w, http.StatusBadRequest, "invalid attested source")
			return
		}
		attestedSource = &raw[0]
	}
	var claimGeneration *int64
	if raw, present := r.URL.Query()["claim_generation"]; present {
		if len(raw) != 1 {
			httpx.Error(w, http.StatusBadRequest, "claim_generation must be positive")
			return
		}
		generation, err := strconv.ParseInt(raw[0], 10, 64)
		if err != nil || generation <= 0 {
			httpx.Error(w, http.StatusBadRequest, "claim_generation must be positive")
			return
		}
		claimGeneration = &generation
	}
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(start.Add(publishUploadBudget))
	_ = rc.SetWriteDeadline(start.Add(publishUploadBudget + publishServiceBound + publishResponseGrace))
	// The live upload slot (issue #4910): one upload at a time per api process. Taken before the
	// body is read, released only by this defer, so it covers the body read and PublishAttested's
	// return (its synchronous tail included) and survives the client going away in between.
	release, admitted := h.wsvc.AcquireLivePublishSlot(r.Context())
	if !admitted {
		answerPublishBusy(w, r, runID, wkr)
		return
	}
	defer release()
	// Raw octet-stream body, NOT JSON: httpx.DecodeJSON is JSON+1 MiB only. Cap with
	// MaxBytesReader so an over-cap pack is a truthful 413 (a split/too-large signal),
	// not a silently truncated — and thus malformed — pack.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxPackBytes))
	if err != nil {
		writePublishBodyReadError(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), publishContextBudget)
	defer cancel()
	res, err := h.wsvc.PublishAttested(ctx, wkr, runID, tip, attestedSource, body, claimGeneration)
	if err != nil {
		if errors.Is(err, workersvc.ErrMissingClaimGeneration) || errors.Is(err, workersvc.ErrStaleClaim) {
			httpx.ErrorReason(w, http.StatusConflict, "checkpoint publish claim is stale", "stale_claim")
			return
		}
		if errors.Is(err, workersvc.ErrRunNotOwned) {
			httpx.Error(w, http.StatusNotFound, "run not found for this worker")
			return
		}
		// A genuine 5xx from the broker (transport/non-sentinel fault; the benign
		// "origin moved / unsupported" outcomes come back with err==nil and a res.Skipped
		// reason, logged below). Carry run_id + worker_id so an operator can pin the log
		// line to a run without a second lookup, and a static `reason` ("internal") that
		// distinguishes this outcome the same way a metric label would — matching the
		// repo's log-based observability idiom (there is no metrics surface in the api;
		// see internal/workersvc/autostop.go). NOTE: the checkpoint branch is derived
		// server-side inside workersvc.Publish (from the run's issue iid) and is NOT
		// returned on this error path, so it cannot be attached here — run_id is the
		// correlation key. The error is already PAT-scrubbed by workersvc
		// (secretscrub.Scrub) before it reaches this line.
		slog.Error("worker run publish",
			"run_id", runID.String(),
			"worker_id", wkr.ID.String(),
			"reason", "internal",
			"error", err,
		)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	out := map[string]any{"published": res.Published, "ref": res.Ref}
	if res.Skipped != "" {
		// A benign non-publish outcome (origin moved / workflow-scope / unsupported /
		// no-ref / tip_missing / pack_too_large / pack_invalid): a 200, not a fault. Log it
		// with the mapped skip reason so the distribution of publish outcomes is observable by
		// `reason` — the same label a checkpoint_publish_failures_total counter would carry —
		// without adding a metrics dependency the api does not have (see the error arm above).
		// A skip that carries a Detail (the broker refused the pack or tip) is an operator
		// signal and logs at WARN with that content-free, scrubbed detail; the rest stay INFO
		// (not_descendant is the common "origin advanced" case and must not read as an alert).
		// Detail never goes on the wire: the response below stays the explicit map.
		if res.Detail != "" {
			slog.Warn("worker run publish refused",
				"run_id", runID.String(),
				"worker_id", wkr.ID.String(),
				"reason", res.Skipped,
				"detail", res.Detail,
			)
		} else {
			slog.Info("worker run publish skipped",
				"run_id", runID.String(),
				"worker_id", wkr.ID.String(),
				"reason", res.Skipped,
			)
		}
		out["skipped"] = res.Skipped
	}
	httpx.JSON(w, http.StatusOK, out)
}

// writePublishBodyReadError answers a failed read of the pack, whether the admitted path's read
// or the busy path's drain: an over-cap body is a 413, a read deadline a 408 (an incomplete upload
// never reaches the publisher) and anything else a 400.
func writePublishBodyReadError(w http.ResponseWriter, err error) {
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		httpx.Error(w, http.StatusRequestEntityTooLarge, "checkpoint pack too large")
	case isUploadTimeout(err):
		httpx.Error(w, http.StatusRequestTimeout, "checkpoint pack upload timed out")
	default:
		httpx.Error(w, http.StatusBadRequest, "could not read checkpoint pack")
	}
}

// answerPublishBusy answers a live publish that found no upload slot (WorkerRunPublish). It reads
// the pack to its end without keeping it, rather than answering over a body the worker is still
// sending, under the same cap and deadlines as an admitted read; a drain that fails is answered by
// writePublishBodyReadError and is not logged as busy. Otherwise it logs one "worker run publish
// busy" line and answers the benign 200 busy skip.
//
// The line is the handler's own and carries requested_run_id, never run_id: the id is the URL's,
// read before the authority checked that this worker owns the run, so it must not be joined with
// the run_id of the service's publish_id events or of the post-authority "worker run publish
// skipped" line, which this path never reaches.
func answerPublishBusy(w http.ResponseWriter, r *http.Request, requestedRunID uuid.UUID, wkr store.Worker) {
	if _, err := io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, maxPackBytes)); err != nil {
		writePublishBodyReadError(w, err)
		return
	}
	slog.Info("worker run publish busy",
		"requested_run_id", requestedRunID.String(),
		"worker_id", wkr.ID.String(),
	)
	httpx.JSON(w, http.StatusOK, map[string]any{"published": false, "ref": "", "skipped": "busy"})
}

// workerRunDTO supplies ordinary worker-facing run bodies. The stopped-settlement
// acknowledgement instead uses a bounded identity/status snapshot. This is runToDTO with the hold
// reason passed through workersvc.WorkerVisibleHoldReason and the pending pause mode through
// workersvc.WorkerVisiblePauseMode, so the weekly usage reserve's request reads as an ordinary
// 'milestone' request and its park as an ordinary pause (null hold) to the agent; owner-facing DTOs
// keep using runToDTO directly.
func (h *Handler) workerRunDTO(ctx context.Context, run store.Run) apitypes.RunDTO {
	dto := runToDTO(run, h.runPriorityClass(ctx, run), h.cfg.RunTimeout, h.runExtensionCapSeconds(ctx), h.cfg.RunForgeUnreachableMaxParks, h.clock(), h.cfg.RunMaxRequeues)
	dto.HoldReason = workersvc.WorkerVisibleHoldReason(dto.HoldReason)
	dto.PauseMode = workersvc.WorkerVisiblePauseMode(dto.PauseMode)
	return dto
}

// stoppedSettlementAck is used only after a stopped report applies or replays.
// Do not include the full run DTO: its plan and other detail fields can exceed
// the worker's bounded confirmation response. Use the committed row snapshot.
func stoppedSettlementAck(run store.Run) map[string]any {
	var holdReason *string
	if run.HoldReason.Valid {
		holdReason = &run.HoldReason.String
	}
	return map[string]any{
		"applied": true, "disposition": "codex_switch_stopped",
		"run": map[string]any{
			"id": run.ID, "status": run.Status,
			"claim_generation": run.ClaimGeneration, "hold_reason": holdReason,
		},
	}
}
