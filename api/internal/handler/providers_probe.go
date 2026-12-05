package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/httpx"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/providers"
	"github.com/vtmocanu/uzi/api/internal/secretopen"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/vault"
)

// providerHaikuModel is the mapped haiku model of a stored model map ("" when absent).
func providerHaikuModel(raw []byte) string {
	var m providers.ModelMap
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	return m[providers.HaikuAlias].Model
}

// reasonProviderProbeRateLimited is the 429 code of the provider Test route (PRD #4320 section 8):
// one probe in flight per owner, four instance-wide, 30 per owner per hour.
const reasonProviderProbeRateLimited = "provider_probe_rate_limited"

// errBusyProviderProbeMessage is the 409 body of a Test whose result transaction ran out of its lock wait.
const errBusyProviderProbeMessage = "the provider or your key is being changed; test it again"

// providerProbeEvidenceLockWait bounds each lock wait of the result transaction
// (recordProviderProbeResult). It is a variable only so a LiveDB test can lower it; nothing else
// assigns it.
var providerProbeEvidenceLockWait = 2 * time.Second

// providerProbeResponseGrace is added to the two probe steps when extending the response write
// deadline: the listener's own WriteTimeout (15 s from the request start) is shorter than a probe.
const providerProbeResponseGrace = 10 * time.Second

// providerProbe returns the probe client and the admission limiter, built on first use from the
// config. The allowlist is read live from h.cfg on every probe.
func (h *Handler) providerProbe() (*providers.Prober, *providers.ProbeLimiter) {
	h.providerProbeOnce.Do(func() {
		if h.providerProber == nil {
			pool, err := providers.RootCAs(h.cfg.ProviderExtraCAPEM)
			if err != nil {
				// Boot already refused an unparseable bundle; fall back to system roots rather than panic.
				slog.Error("provider probe: extra CA bundle unusable; using system roots", "error", err)
				pool = nil
			}
			h.providerProber = providers.NewProber(providers.ProbeConfig{
				Allowed:       func(u string) (string, bool) { return h.cfg.ProviderBaseURLAllowed(u) },
				AllowLoopback: h.cfg.ProviderAllowLoopback,
				RootCAs:       pool,
			})
		}
		if h.providerProbeLimiter == nil {
			h.providerProbeLimiter = providers.NewProbeLimiter()
		}
	})
	return h.providerProber, h.providerProbeLimiter
}

// TestMyProvider probes a provider visible to the caller, with the caller's own key (POST /api/me/providers/{id}/test): a bounded
// request in the profile's protocol and, if it succeeds, a forced single-tool request at its base URL
// with its key. The key is opened for the call and dropped after it; the response carries the two
// outcomes, the fixed key-shape category when the key has one up-to-date workers refuse for
// cross-checks (issue #4948), and nothing from the gateway's bodies. The result is stored for the
// current revision.
func (h *Handler) TestMyProvider(w http.ResponseWriter, r *http.Request) {
	user, ok := userForProviderRoute(w, r)
	if !ok {
		return
	}
	id, ok := httpx.PathUUID(w, r, "id", "provider")
	if !ok {
		return
	}
	row, err := h.q.GetVisibleProviderForUse(r.Context(), store.GetVisibleProviderForUseParams{ID: id, UserID: user.ID})
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.Error(w, http.StatusNotFound, "provider not found")
		return
	}
	if err != nil {
		internalProviderError(w, "get model provider for test", err)
		return
	}
	if isOperatorRow(row) {
		// No user Test on an organization-funded definition: the admin Test is its only probe (PRD #4540 R7).
		writeProviderKeyManaged(w)
		return
	}
	if row.RetiredAt.Valid {
		writeProviderError(w, errProviderRetired)
		return
	}
	if !row.KeySecretID.Valid || row.KeyDisabledAt.Valid {
		writeProviderError(w, errProviderNoKey)
		return
	}
	// The feature being off, or the stored URL having left the allowlist, is the same typed refusal
	// as everywhere else; the probe re-checks it again before it dials.
	entry, allowed := h.cfg.ProviderBaseURLAllowed(row.BaseUrl)
	if !allowed {
		writeBaseURLRefusal(w)
		return
	}
	var models providers.ModelMap
	if json.Unmarshal(row.ModelMap, &models) != nil || providers.ValidateProfile(row.Engine, row.Protocol, row.AuthStyle, models) != nil {
		httpx.Error(w, http.StatusConflict, "the provider profile is invalid")
		return
	}
	model := providerHaikuModel(row.ModelMap)
	expectedKind := store.KindAnthropicCompatibleKey
	if row.Engine == providers.EngineCodex {
		model = models["default"].Model
		expectedKind = store.KindOpenAICompatibleKey
	}
	if model == "" {
		httpx.Error(w, http.StatusConflict, "the provider has no probe model")
		return
	}

	prober, limiter := h.providerProbe()
	release, _, retryAfter, admitted := limiter.Acquire(user.ID.String())
	if !admitted {
		secs := int((retryAfter + time.Second - 1) / time.Second)
		w.Header().Set("Retry-After", strconv.Itoa(max(secs, 1)))
		httpx.ErrorReason(w, http.StatusTooManyRequests, "too many provider tests; try again later", reasonProviderProbeRateLimited)
		return
	}
	defer release()

	key, err := secretopen.OpenByIDOfKind(r.Context(), h.q, h.vault, h.box, user.ID, row.KeySecretID.Bytes, expectedKind)
	if err != nil {
		switch {
		case errors.Is(err, secretopen.ErrVaultLocked) || errors.Is(err, vault.ErrLocked):
			h.writeVaultLocked(w, vault.ErrLocked)
		case errors.Is(err, secretopen.ErrNoSecret):
			writeProviderError(w, errProviderNoKey)
		default:
			internalProviderError(w, "open provider key for test", err)
		}
		return
	}
	defer func() {
		for i := range key {
			key[i] = 0
		}
	}()
	// A fixed key-shape category (issue #4948) of the opened key, computed before the buffer is zeroed;
	// the response carries the category and never the key.
	keyShape := providers.KeyShapeWarning(key)
	// The ID alone does not bind the opened material: rotation keeps the secret
	// ID and bumps enablement_rev without changing the provider revision. Re-read
	// both revisions in one snapshot after opening and before any network request,
	// so a new destination's key can never be sent to the old destination. Edits
	// after this check can only leave us sending the old key to its old endpoint.
	current, err := h.q.GetVisibleProviderForUse(r.Context(), store.GetVisibleProviderForUseParams{ID: id, UserID: user.ID})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (current.CurrentRevision != row.CurrentRevision ||
		current.KeySecretID != row.KeySecretID || !row.KeyEnablementRev.Valid ||
		current.KeyEnablementRev != row.KeyEnablementRev || current.KeyDisabledAt.Valid || current.RetiredAt.Valid) {
		httpx.Error(w, http.StatusConflict, "the provider was edited or removed while it was being tested; test it again")
		return
	}
	if err != nil {
		internalProviderError(w, "recheck provider key for test", err)
		return
	}

	// The listener's 15 s WriteTimeout would cut a probe (two steps of up to 20 s) short.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(2*providers.DefaultProbeStepTimeout + providerProbeResponseGrace))

	res, err := prober.Probe(r.Context(), providers.ProbeTarget{Protocol: row.Protocol, BaseURL: entry, AuthStyle: row.AuthStyle, Model: model, Key: key})
	if errors.Is(err, providers.ErrBaseURLNotAllowed) {
		writeBaseURLRefusal(w)
		return
	}
	if err != nil {
		internalProviderError(w, "provider probe", err)
		return
	}

	written, err := h.recordProviderProbeResult(r.Context(), user.ID, id, row, res.Auth, res.Tool)
	if isLockTimeout(err) {
		httpx.Error(w, http.StatusConflict, errBusyProviderProbeMessage)
		return
	}
	if err != nil {
		internalProviderError(w, "store provider probe result", err)
		return
	}
	if !written {
		httpx.Error(w, http.StatusConflict, "the provider was edited or removed while it was being tested; test it again")
		return
	}
	fresh, err := h.q.GetVisibleProviderForUse(r.Context(), store.GetVisibleProviderForUseParams{ID: id, UserID: user.ID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		internalProviderError(w, "read provider probe result", err)
		return
	}
	// No current evidence after the commit means the key rotated, or the provider changed, after the
	// write: the same benign race as a lost write, not a server fault. The reread row must also match the
	// tuple captured before the dial (revision, key row, key enablement revision), so the key-shape
	// warning and the probe returned both describe the key that was probed.
	if err != nil || !fresh.ProbeAuthResult.Valid || fresh.RetiredAt.Valid ||
		fresh.CurrentRevision != row.CurrentRevision || fresh.KeySecretID != row.KeySecretID ||
		fresh.KeyEnablementRev != row.KeyEnablementRev {
		httpx.Error(w, http.StatusConflict, "the provider was edited or removed while it was being tested; test it again")
		return
	}
	httpx.JSON(w, http.StatusOK, apitypes.ProviderTestResultDTO{Probe: providerDTO(fresh).Probe, KeyShapeWarning: keyShape})
}

// recordProviderProbeResult stores a Test result for the exact tuple the probe ran against: the
// provider revision, the key row and its enablement revision, all captured before the dial. It runs in
// one short transaction AFTER the probe returned (no lock spans the network call) and takes the
// provider row lock before the key row lock, the order every key mutation uses. A rotation, disable,
// delete, edit or retire that committed first leaves a lock with no row, so a late result writes
// nothing and the caller reports the conflict; one still in flight is waited for and re-checked.
//
// From the statement that sets it onward, providerProbeEvidenceLockWait is the transaction's PostgreSQL
// lock_timeout, so it covers every lock wait in this transaction, row or table: the two FOR SHARE locks
// and the upsert's own waits (a conflicting or concurrently inserted result row, and the foreign-key
// checks on insert). PostgreSQL applies it separately to each lock acquisition attempt, so the bound is
// per acquisition and the total wait is not bounded. A wait that runs out returns SQLSTATE 55P03
// (isLockTimeout), stores nothing and rolls back; the handler answers 409 and frees the admission slot.
// A holder that ends within the bound is still waited for and re-checked (READ COMMITTED), and a tuple
// mismatch at those locks stores nothing. The setting ends with the transaction, committed or rolled
// back, so the pooled connection keeps its own value.
func (h *Handler) recordProviderProbeResult(ctx context.Context, userID, providerID uuid.UUID, row providerRow, auth, tool string) (bool, error) {
	if h.pool == nil {
		return false, store.ErrVaultTransactionRequired
	}
	tx, err := h.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return false, err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(cleanup)
	}()
	// Transaction-local, on tx and not on the pool. A value under 1 ms is raised to 1 ms: 0 would disable
	// the timeout.
	if _, err := tx.Exec(ctx, "SELECT set_config('lock_timeout', $1, true)",
		strconv.FormatInt(max(providerProbeEvidenceLockWait.Milliseconds(), 1), 10)+"ms"); err != nil {
		return false, err
	}
	q := store.New(tx)
	if _, err := q.LockVisibleProviderForEvidence(ctx, store.LockVisibleProviderForEvidenceParams{ID: providerID, UserID: userID, Revision: row.CurrentRevision}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if !row.KeySecretID.Valid || !row.KeyEnablementRev.Valid {
		return false, nil
	}
	if _, err := q.LockProviderKeyForEvidence(ctx, store.LockProviderKeyForEvidenceParams{
		KeyID: row.KeySecretID.Bytes, UserID: userID, ProviderID: pgtype.UUID{Bytes: providerID, Valid: true}, KeyRev: row.KeyEnablementRev.Int64,
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if err := q.UpsertProviderKeyTestResult(ctx, store.UpsertProviderKeyTestResultParams{
		ProviderID: providerID, UserID: userID, Revision: row.CurrentRevision, KeySecretID: row.KeySecretID.Bytes,
		KeyEnablementRev: row.KeyEnablementRev.Int64, AuthResult: auth, ToolResult: pgconv.Text(tool),
	}); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}
