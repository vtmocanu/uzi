package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/httpx"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/termsafe"
	"github.com/vtmocanu/uzi/api/internal/vault"
)

// sealUserSecret captures the durable mode and epoch before the write transaction.
func (h *Handler) sealUserSecret(ctx context.Context, userID uuid.UUID, kind string, plaintext []byte) (vault.SealedMaterial, error) {
	return h.vault.Seal(ctx, userID, kind, plaintext, vault.SealForUse)
}

// maxTokenBytes bounds a pasted credential. Generous enough for both
// `claude setup-token` OAuth tokens and console API keys; no format assumption
// is made beyond length + no control/whitespace.
const maxTokenBytes = 4096

// maxLabelBytes bounds a token label (PRD #104 D7). Mirrors the migration's CHECK
// (char_length BETWEEN 1 AND 64); the Go validator additionally rejects control
// characters, which the CHECK does not.
const maxLabelBytes = 64

// secretMeta builds the metadata-only DTO (apitypes.SecretDTO) for one stored
// secret. The value appears in no field — there is no reveal endpoint.
//
// autoEligible is passed rather than defaulted (PRD #111 M2): every query feeding
// this now RETURNs the column, so a caller that does not have it has taken a row
// from somewhere that cannot answer, and should say so rather than guess `false` —
// a wrong `false` reads as "you never opted this token in", which is a setting the
// user did set.
func secretMeta(id uuid.UUID, kind, label string, isDefault, autoEligible bool, created, updated pgtype.Timestamptz) apitypes.SecretDTO {
	return apitypes.SecretDTO{
		ID:           id.String(),
		Kind:         kind,
		Label:        label,
		IsDefault:    isDefault,
		Enabled:      true,
		AutoEligible: autoEligible,
		CreatedAt:    created.Time,
		UpdatedAt:    updated.Time,
	}
}

// ListMySecrets returns metadata for ALL of the current user's stored secrets across
// every kind (PRD #1147 M1): the Anthropic tokens (PRD #104 M2) plus the codex-kind
// credentials (openai_api_key, codex_auth), each with its id/label/default flag and
// timestamps — never the ciphertext. Ordered by ListUserSecretsAll (kind, then
// default-first, then label), so each kind's group reads default-first.
//
// A codex-kind row additionally carries its codex_credential_state status
// (staging/linked/failed/static) in CodexStatus, merged from
// ListCodexCredentialStatesForUser; an anthropic_token row has no such state and
// leaves CodexStatus empty. Metadata-only and RequireUser, exactly as the
// Anthropic-only form was.
func (h *Handler) ListMySecrets(w http.ResponseWriter, r *http.Request) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	rows, err := h.q.ListSecretEnablement(r.Context(), user.ID)
	if err != nil {
		slog.Error("list user secrets", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	// One owner-scoped read of every codex alias's status, turned into a by-id map so
	// each codex row below is a lookup rather than a per-row query. Anthropic rows are
	// absent from this map and keep an empty status.
	states, err := h.q.ListCodexCredentialStatesForUser(r.Context(), user.ID)
	if err != nil {
		slog.Error("list codex credential states", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	statusByID := make(map[uuid.UUID]string, len(states))
	for _, s := range states {
		statusByID[s.UserSecretID] = s.Status
	}
	out := make([]apitypes.SecretDTO, 0, len(rows))
	for _, s := range rows {
		// A model provider's gateway key is managed through /me/providers and is not a token.
		if s.Kind == store.KindAnthropicCompatibleKey || s.Kind == store.KindOpenAICompatibleKey {
			continue
		}
		dto := secretMeta(s.ID, s.Kind, s.Label, s.IsDefault, s.AutoEligible, s.CreatedAt, s.UpdatedAt)
		dto.Enabled = !s.DisabledAt.Valid
		if s.DisabledAt.Valid {
			dto.DisabledAt = &s.DisabledAt.Time
		}
		if isCodexKind(s.Kind) {
			dto.CodexStatus = statusByID[s.ID]
		}
		out = append(out, dto)
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"secrets": out})
}

// withSecretLock serializes all secret mutations. A material snapshot is fenced
// after the advisory lock and before fn can touch credentials, defaults or aliases.
// Metadata-only callers pass nil and retain the same transaction boundary.
func (h *Handler) withSecretLock(ctx context.Context, userID uuid.UUID, snapshot *vault.SealedMaterial, fn func(q *store.Queries) error) error {
	var tx pgx.Tx
	var err error
	if h.secretBeginTx != nil {
		tx, err = h.secretBeginTx(ctx)
	} else if h.pool != nil {
		tx, err = h.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	} else {
		return store.ErrVaultTransactionRequired
	}
	if err != nil {
		return err
	}
	if tx == nil {
		return store.ErrVaultTransactionRequired
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(cleanup)
	}()
	// Also enforce isolation for an injected transaction source.
	if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
		return err
	}
	q := store.New(tx)
	if err := q.LockSecretMutation(ctx, userID); err != nil {
		return err
	}
	if snapshot != nil {
		if _, err := q.FenceVaultWrite(ctx, userID, snapshot.Mode, snapshot.Epoch); err != nil {
			return err
		}
	}
	if err := fn(q); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	h.requestCredentialPromotion(userID)
	return nil
}

// requestCredentialPromotion asks workersvc for a non-blocking credential_disabled promoter
// pass for userID (PRD #1732 D14). It is called only AFTER a secret mutation committed, so
// the advisory lock is already released: enable, default hand-off, default creation or
// promotion, and delete can each make a parked run's requirement available again. The
// request never blocks the handler and is nil-safe for handler tests without workersvc.
func (h *Handler) requestCredentialPromotion(userID uuid.UUID) {
	if h.wsvc != nil {
		h.wsvc.RequestCredentialDisabledPromotion(userID)
	}
}

// PutAnthropicToken stores (or rotates) the current user's DEFAULT Anthropic token,
// encrypted at rest (PRD #104 D14 compatibility alias — deprecated in favor of the
// id-keyed POST/PATCH below). The plaintext is never logged, never echoed back, and
// never appears in any error string. Marked deprecated via the Deprecation header.
//
// The mutation lock covers both existing-row promotion and the upsert.
// A disabled row is never rotated or made default by this compatibility route.
func (h *Handler) PutAnthropicToken(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Deprecation", "true")
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}

	var req struct {
		Token string `json:"token"`
	}
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}

	token, err := validateAnthropicToken(req.Token)
	if err != nil {
		// err carries no token bytes (see validateAnthropicToken).
		httpx.Error(w, http.StatusBadRequest, err.Error())
		return
	}

	// Seal before starting the mutation transaction.
	material, err := h.sealUserSecret(r.Context(), user.ID, store.KindAnthropicToken, []byte(token))
	if err != nil {
		if h.writeVaultLocked(w, err) {
			return
		}
		slog.Error("seal anthropic token", "error", err) // error carries no plaintext
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}

	// Rotates the user's DEFAULT token, or creates their first one labelled
	// 'default' (PRD #104 D14 — this kind-path route is a compatibility alias over
	// the default; M2 adds the id-keyed routes and deprecates this one).
	var row store.UpsertDefaultUserSecretRow
	err = h.withSecretLock(r.Context(), user.ID, &material, func(q *store.Queries) error {
		_, getErr := q.GetDefaultUserSecretID(r.Context(), store.GetDefaultUserSecretIDParams{
			UserID: user.ID, Kind: store.KindAnthropicToken,
		})
		if getErr != nil && !errors.Is(getErr, pgx.ErrNoRows) {
			return getErr
		}
		if errors.Is(getErr, pgx.ErrNoRows) {
			candidate, candidateErr := q.GetEnabledUserSecretForKind(r.Context(), store.GetEnabledUserSecretForKindParams{
				UserID: user.ID, Kind: store.KindAnthropicToken,
			})
			if candidateErr != nil && !errors.Is(candidateErr, pgx.ErrNoRows) {
				return candidateErr
			}
			if candidateErr == nil {
				rotated, rotateErr := q.RotateUserSecret(r.Context(), store.RotateUserSecretParams{
					ID: candidate, UserID: user.ID, Ciphertext: material.Ciphertext, SealedWith: material.SealedWith,
				})
				if rotateErr != nil {
					return rotateErr
				}
				promoted, promoteErr := q.SetUserSecretDefault(r.Context(), store.SetUserSecretDefaultParams{
					ID: rotated.ID, UserID: user.ID,
				})
				row = store.UpsertDefaultUserSecretRow(promoted)
				return promoteErr
			}
		}
		var writeErr error
		row, writeErr = q.UpsertDefaultUserSecret(r.Context(), store.UpsertDefaultUserSecretParams{
			UserID: user.ID, Kind: store.KindAnthropicToken,
			Ciphertext: material.Ciphertext, SealedWith: material.SealedWith,
		})
		return writeErr
	})
	if err != nil {
		if h.writeVaultStale(w, err) {
			return
		}
		if errors.Is(err, pgx.ErrNoRows) {
			httpx.Error(w, http.StatusConflict, errSecretDisabled.Error())
			return
		}
		slog.Error("store anthropic token", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	// Poke the rate-limit poller so this user's meters appear within seconds of
	// saving, not up to a full poll interval later (PRD #53 D3b). Best-effort and
	// non-blocking; nil when the poller is disabled or in tests.
	if h.usagePoker != nil {
		h.usagePoker.Poke(user.ID)
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"secret": secretMeta(row.ID, row.Kind, row.Label, row.IsDefault, row.AutoEligible, row.CreatedAt, row.UpdatedAt)})
}

// DeleteAnthropicToken removes the current user's DEFAULT Anthropic token (PRD #104
// D14 compatibility alias — deprecated in favor of the id-keyed DELETE below).
//
// It 409s when another enabled token exists: deleting the default then
// would leave an enabled token without a default. That breaks this route's former
// unconditional-204 contract (D14/R5). A token-less user gets an idempotent 204.
// Runs under the mutation lock so the count-then-delete cannot race a concurrent
// create into deleting-the-default-while-a-second-token-lands.
func (h *Handler) DeleteAnthropicToken(w http.ResponseWriter, r *http.Request) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	w.Header().Set("Deprecation", "true")

	var multiToken, deleted bool
	err := h.withSecretLock(r.Context(), user.ID, nil, func(q *store.Queries) error {
		secretID, gerr := q.GetDefaultUserSecretID(r.Context(), store.GetDefaultUserSecretIDParams{
			UserID: user.ID, Kind: store.KindAnthropicToken,
		})
		if errors.Is(gerr, pgx.ErrNoRows) {
			return nil // token-less: idempotent 204, nothing to delete
		}
		if gerr != nil {
			return gerr
		}
		cur, gerr := q.GetUserSecretForUpdate(r.Context(), store.GetUserSecretForUpdateParams{
			ID: secretID, UserID: user.ID,
		})
		if gerr != nil {
			return gerr
		}
		n, cerr := q.CountEnabledSecretSlot(r.Context(), store.CountEnabledSecretSlotParams{
			UserID: user.ID, Kind: store.KindAnthropicToken,
		})
		if cerr != nil {
			return cerr
		}
		if n > 1 || (cur.DisabledAt.Valid && n > 0) {
			multiToken = true // 409: another enabled token needs a default (D14)
			return nil
		}
		// No other enabled token remains. Its gauge row goes via the
		// ON DELETE CASCADE (M5); no DeleteRateLimits call needed.
		if _, derr := q.DeleteUserSecret(r.Context(), store.DeleteUserSecretParams{
			ID: secretID, UserID: user.ID,
		}); derr != nil {
			return derr
		}
		deleted = true
		return nil
	})
	if err != nil {
		slog.Error("delete anthropic token", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	if multiToken {
		httpx.Error(w, http.StatusConflict,
			"another enabled token exists; delete a specific one by id (DELETE /api/me/secrets/anthropic_token/{id})")
		return
	}
	if deleted && h.usagePoker != nil {
		h.usagePoker.Poke(user.ID)
	}
	w.WriteHeader(http.StatusNoContent)
}

// CreateAnthropicToken creates a NEW named Anthropic token for the current user
// (PRD #104 M2). This is the request-body create path: `default` comes from the
// body, and it is the exact caller the M1 InsertUserSecret hardening protects — a
// user's FIRST token is forced default whatever the body asks, so a wrong client
// can never mint an invisible token. A second token is the caller's choice; asking
// for it as default clears the old default in the same transaction.
func (h *Handler) CreateAnthropicToken(w http.ResponseWriter, r *http.Request) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	var req struct {
		Token   string `json:"token"`
		Label   string `json:"label"`
		Default bool   `json:"default"`
	}
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	token, err := validateAnthropicToken(req.Token)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	label, err := validateSecretLabel(req.Label)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	material, err := h.sealUserSecret(r.Context(), user.ID, store.KindAnthropicToken, []byte(token))
	if err != nil {
		if h.writeVaultLocked(w, err) {
			return
		}
		slog.Error("seal anthropic token", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}

	var row store.InsertUserSecretRow
	err = h.withSecretLock(r.Context(), user.ID, &material, func(q *store.Queries) error {
		// If the caller wants this the default, clear the current one first — the
		// insert then sets is_default=true and there is exactly one default at commit.
		// Under the advisory lock this clear-then-insert cannot interleave with a
		// concurrent mutation into a two-default or no-default state (D12).
		if req.Default {
			if _, cerr := q.ClearDefaultUserSecret(r.Context(), store.ClearDefaultUserSecretParams{
				UserID: user.ID, Kind: store.KindAnthropicToken,
			}); cerr != nil {
				return cerr
			}
		}
		var ierr error
		row, ierr = q.InsertUserSecret(r.Context(), store.InsertUserSecretParams{
			UserID:      user.ID,
			Kind:        store.KindAnthropicToken,
			Label:       label,
			WantDefault: req.Default, // first token is forced default by the query regardless
			Ciphertext:  material.Ciphertext,
			SealedWith:  material.SealedWith,
		})
		return ierr
	})
	if err != nil {
		if h.writeVaultStale(w, err) {
			return
		}
		if isLabelCollision(err) {
			httpx.Error(w, http.StatusConflict, "a token with that label already exists")
			return
		}
		slog.Error("create anthropic token", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	// A newly created (or re-defaulted) token changes what the poller should read;
	// poke so its meter appears within seconds (PRD #53 D3b).
	if h.usagePoker != nil {
		h.usagePoker.Poke(user.ID)
	}
	httpx.JSON(w, http.StatusCreated, map[string]any{
		"secret": secretMeta(row.ID, row.Kind, row.Label, row.IsDefault, row.AutoEligible, row.CreatedAt, row.UpdatedAt),
	})
}

// PatchAnthropicToken renames, sets-default, and/or rotates the value of ONE of the
// user's tokens (PRD #104 M2). All requested changes apply in one transaction under
// the advisory lock, so a set-default's clear-then-set swap cannot race another
// mutation. Every field is optional; an id that is not the caller's is a 404.
func (h *Handler) PatchAnthropicToken(w http.ResponseWriter, r *http.Request) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	secretID, ok := httpx.PathUUID(w, r, "id", "secret")
	if !ok {
		return
	}
	var req struct {
		Label   *string `json:"label"`
		Default *bool   `json:"default"`
		Token   *string `json:"token"`
	}
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}

	// Seal the optional new value before the transaction. A protected locked vault
	// surfaces as a 409 before starting a mutation.
	var err error
	var newLabel string
	if req.Label != nil {
		newLabel, err = validateSecretLabel(*req.Label)
		if err != nil {
			httpx.Error(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	var material vault.SealedMaterial
	var snapshot *vault.SealedMaterial
	if req.Token != nil {
		tok, verr := validateAnthropicToken(*req.Token)
		if verr != nil {
			httpx.Error(w, http.StatusBadRequest, verr.Error())
			return
		}
		material, err = h.sealUserSecret(r.Context(), user.ID, store.KindAnthropicToken, []byte(tok))
		if err != nil {
			if h.writeVaultLocked(w, err) {
				return
			}
			slog.Error("seal anthropic token", "error", err)
			httpx.Error(w, http.StatusInternalServerError, "internal error")
			return
		}
	}
	// default=false is refused: there is always a default while any token exists
	// (D6), so you promote another token, you never un-default this one.
	if req.Default != nil && !*req.Default {
		httpx.Error(w, http.StatusBadRequest, "cannot clear the default; set another token as default instead")
		return
	}

	if req.Token != nil {
		snapshot = &material
	}

	var out store.RenameUserSecretRow // id/kind/label/is_default/timestamps, shared shape
	var disabledAt pgtype.Timestamptz
	var found bool
	err = h.withSecretLock(r.Context(), user.ID, snapshot, func(q *store.Queries) error {
		cur, gerr := q.GetUserSecretForUpdate(r.Context(), store.GetUserSecretForUpdateParams{
			ID: secretID, UserID: user.ID,
		})
		if gerr != nil {
			if errors.Is(gerr, pgx.ErrNoRows) {
				return nil // found stays false → 404
			}
			return gerr
		}
		// The route names the kind; an id of another kind (a codex_auth or
		// openai_api_key alias) is not addressable here → 404, never a cross-kind
		// rotate, rename or default change.
		if cur.Kind != store.KindAnthropicToken {
			return nil // found stays false → 404
		}
		found = true
		disabledAt = cur.DisabledAt
		if cur.DisabledAt.Valid && req.Default != nil && *req.Default {
			return errSecretDisabled
		}
		// AutoEligible is carried from the CURRENT row, not left zero: this handler
		// never changes the pool flag (that is its own route, D13), so the response
		// must report what the token's flag actually is. A zero here would answer
		// "not pooled" to a rotate of a pooled token — a wrong answer about a
		// setting the user did set, on the one response they are looking at.
		out = store.RenameUserSecretRow{
			ID: cur.ID, Kind: cur.Kind, Label: cur.Label,
			IsDefault: cur.IsDefault, AutoEligible: cur.AutoEligible,
		}

		if req.Token != nil {
			if _, rerr := q.RotateUserSecret(r.Context(), store.RotateUserSecretParams{
				ID: secretID, UserID: user.ID, Ciphertext: material.Ciphertext, SealedWith: material.SealedWith,
			}); rerr != nil {
				return rerr
			}
		}
		if req.Label != nil {
			renamed, rerr := q.RenameUserSecret(r.Context(), store.RenameUserSecretParams{
				ID: secretID, UserID: user.ID, Label: newLabel,
			})
			if rerr != nil {
				return rerr
			}
			out = renamed
		}
		if req.Default != nil && *req.Default && !cur.IsDefault {
			if _, cerr := q.ClearDefaultUserSecret(r.Context(), store.ClearDefaultUserSecretParams{
				UserID: user.ID, Kind: store.KindAnthropicToken,
			}); cerr != nil {
				return cerr
			}
			promoted, perr := q.SetUserSecretDefault(r.Context(), store.SetUserSecretDefaultParams{
				ID: secretID, UserID: user.ID,
			})
			if perr != nil {
				return perr
			}
			out = store.RenameUserSecretRow(promoted)
		}
		return nil
	})
	if err != nil {
		if h.writeVaultStale(w, err) {
			return
		}
		if isLabelCollision(err) {
			httpx.Error(w, http.StatusConflict, "a token with that label already exists")
			return
		}
		if errors.Is(err, errSecretDisabled) {
			httpx.Error(w, http.StatusConflict, err.Error())
			return
		}
		slog.Error("patch anthropic token", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	if !found {
		httpx.Error(w, http.StatusNotFound, "token not found")
		return
	}
	// A rotate or a default change alters what the poller should read for this user.
	if h.usagePoker != nil {
		h.usagePoker.Poke(user.ID)
	}
	dto := secretMeta(out.ID, out.Kind, out.Label, out.IsDefault, out.AutoEligible, out.CreatedAt, out.UpdatedAt)
	dto.Enabled = !disabledAt.Valid
	if disabledAt.Valid {
		dto.DisabledAt = &disabledAt.Time
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"secret": dto})
}

// PatchAnthropicTokenAutoEligible opts ONE of the user's tokens into or out of the
// auto-selection pool (PRD #111 M2, D2). An id that is not the caller's is a 404.
//
// 🔴 WHY THIS IS ITS OWN ROUTE INSTEAD OF A FIELD ON PatchAnthropicToken (D13).
// The obvious implementation — one more optional field on the PATCH above — cannot
// be reached by the CLI, because every secrets WRITE is deliberately cookie-only
// (RequireAuth): "a Bearer-reachable mint would let a stolen uzc_ replace a user's
// tokens" (PRD #104 D8). Moving that PATCH under RequireUser to reach the toggle
// would make RENAME, ROTATE and SET-DEFAULT Bearer-reachable as collateral damage,
// which is precisely the exposure D8 closes.
//
// So the toggle gets a narrow route of its own, mounted under RequireUser, and the
// existing writes stay exactly where they are. The precedent is exact: PATCH
// /workers/{id} is RequireUser because "it mints nothing and yields no credential
// the caller lacks — it only re-points a worker at a token they already hold". This
// is the same class of action: it re-points SPEND among tokens the caller already
// holds. It creates nothing, reveals nothing, and its worst outcome from a stolen
// CLI token is that the thief changes which of the victim's own credentials the
// victim's own runs bill — bad, but strictly less than replacing them.
//
// The ownership check is COPIED, not reinvented, from the mutating handlers above:
// the advisory lock, then the owner-scoped GetUserSecretForUpdate, then 404 (never
// 403) for a foreign id — a 403 would confirm the id names a real credential
// belonging to someone else (handler/judge.go says the same). The lock is arguably
// unnecessary for a lone boolean, since it guards the exactly-one-default
// invariant this write does not touch; it is taken anyway because it costs nothing
// and keeps the toggle from racing a concurrent delete of the same row.
func (h *Handler) PatchAnthropicTokenAutoEligible(w http.ResponseWriter, r *http.Request) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	secretID, ok := httpx.PathUUID(w, r, "id", "secret")
	if !ok {
		return
	}
	// A POINTER, so "field omitted" is distinguishable from "set to false". A plain
	// bool would silently opt a token OUT for any client that sent `{}`, which is
	// the wrong direction to be lenient in for a spend control.
	var req struct {
		AutoEligible *bool `json:"auto_eligible"`
	}
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.AutoEligible == nil {
		httpx.Error(w, http.StatusBadRequest, "auto_eligible is required")
		return
	}

	var out store.SetUserSecretAutoEligibleRow
	var disabledAt pgtype.Timestamptz
	var found bool
	err := h.withSecretLock(r.Context(), user.ID, nil, func(q *store.Queries) error {
		cur, gerr := q.GetUserSecretForUpdate(r.Context(), store.GetUserSecretForUpdateParams{
			ID: secretID, UserID: user.ID,
		})
		if gerr != nil {
			if errors.Is(gerr, pgx.ErrNoRows) {
				return nil // found stays false → 404
			}
			return gerr
		}
		if cur.Kind != store.KindAnthropicToken {
			// Another kind's id (a codex_auth or openai_api_key alias): 404, never the
			// 500 the kind-scoped write below would otherwise surface as ErrNoRows.
			return nil
		}
		found = true
		disabledAt = cur.DisabledAt
		if cur.DisabledAt.Valid && *req.AutoEligible {
			return errSecretDisabled
		}
		row, serr := q.SetUserSecretAutoEligible(r.Context(), store.SetUserSecretAutoEligibleParams{
			ID: secretID, UserID: user.ID, Kind: store.KindAnthropicToken,
			AutoEligible: *req.AutoEligible,
		})
		if serr != nil {
			return serr
		}
		out = row
		return nil
	})
	if err != nil {
		if errors.Is(err, errSecretDisabled) {
			httpx.Error(w, http.StatusConflict, err.Error())
			return
		}
		slog.Error("patch anthropic token auto-eligible", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	if !found {
		httpx.Error(w, http.StatusNotFound, "token not found")
		return
	}
	// No usagePoker.Poke here, unlike rotate and set-default: pooling a token
	// changes which credential future claims PREFER, not which one the poller reads
	// or what it would read. Poking would spend a header probe to learn nothing.
	dto := secretMeta(out.ID, out.Kind, out.Label, out.IsDefault, out.AutoEligible, out.CreatedAt, out.UpdatedAt)
	dto.Enabled = !disabledAt.Valid
	if disabledAt.Valid {
		dto.DisabledAt = &disabledAt.Time
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"secret": dto})
}

// DeleteAnthropicTokenByID deletes ONE of the user's tokens by id (PRD #104 M2).
// D6: the default may NOT be deleted while other enabled tokens exist — promote
// another first (409). Deleting the last enabled token is allowed.
// D5: workers/judge bound to the
// deleted token fall back to their default automatically via the ON DELETE SET NULL
// FKs, and the token's rate-limit gauge row is dropped by the ON DELETE CASCADE
// (PRD #104 M5) — no app-level cleanup needed.
func (h *Handler) DeleteAnthropicTokenByID(w http.ResponseWriter, r *http.Request) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	secretID, ok := httpx.PathUUID(w, r, "id", "secret")
	if !ok {
		return
	}

	var found, refusedDefault bool
	err := h.withSecretLock(r.Context(), user.ID, nil, func(q *store.Queries) error {
		cur, gerr := q.GetUserSecretForUpdate(r.Context(), store.GetUserSecretForUpdateParams{
			ID: secretID, UserID: user.ID,
		})
		if gerr != nil {
			if errors.Is(gerr, pgx.ErrNoRows) {
				return nil // found stays false → 404
			}
			return gerr
		}
		// Another kind's id is a 404: the default guard below counts the anthropic
		// slot only, so a cross-kind delete could strand another slot without a default.
		if cur.Kind != store.KindAnthropicToken {
			return nil // found stays false → 404
		}
		found = true
		if cur.IsDefault {
			n, cerr := q.CountEnabledSecretSlot(r.Context(), store.CountEnabledSecretSlotParams{
				UserID: user.ID, Kind: store.KindAnthropicToken,
			})
			if cerr != nil {
				return cerr
			}
			// The default can be deleted only when no other enabled token remains.
			// Under the lock this count is stable against concurrent creates (D12).
			if n > 1 || (cur.DisabledAt.Valid && n > 0) {
				refusedDefault = true
				return nil
			}
		}
		_, derr := q.DeleteUserSecret(r.Context(), store.DeleteUserSecretParams{ID: secretID, UserID: user.ID})
		return derr
	})
	if err != nil {
		slog.Error("delete anthropic token by id", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	if !found {
		httpx.Error(w, http.StatusNotFound, "token not found")
		return
	}
	if refusedDefault {
		httpx.Error(w, http.StatusConflict,
			"cannot delete the default token while other enabled tokens exist; set another token as default first")
		return
	}
	if h.usagePoker != nil {
		h.usagePoker.Poke(user.ID)
	}
	w.WriteHeader(http.StatusNoContent)
}

// Codex credential link statuses (PRD #1147 M1), mirroring codex_credential_state's
// CHECK (00200). Only the two a WRITE sets appear here: a fresh codex_auth is born
// 'staging' (awaiting an account link a later milestone resolves); an openai_api_key
// is 'static' (a standalone key with no subscription lifecycle). 'linked'/'failed' are
// reached only by the resolver, not by these handlers.
const (
	codexStatusStaging = "staging"
	codexStatusStatic  = "static"
)

// maxCodexBlobBytes bounds a pasted Codex login blob. Larger than maxTokenBytes
// because the blob is a JSON object carrying several JWTs (access/refresh/id tokens),
// which comfortably exceed a single token's 4 KiB; this is a DoS sanity bound, not a
// format assumption.
const maxCodexBlobBytes = 64 * 1024

// isCodexKind reports whether a user_secrets.kind is one of the two codex kinds that
// share a single default slot and carry a codex_credential_state row.
func isCodexKind(kind string) bool {
	return kind == store.KindCodexAuth || kind == store.KindOpenAIAPIKey
}

// codexInitialStatus is the codex_credential_state.status a NEW secret of the kind is
// born with, and the status a manual replacement (rotate) resets it to: a codex_auth
// awaits a link ('staging'); an openai_api_key is standalone ('static').
func codexInitialStatus(kind string) string {
	if kind == store.KindCodexAuth {
		return codexStatusStaging
	}
	return codexStatusStatic
}

// validateCodexValue validates a pasted codex-kind credential value for the kind,
// returning the sanitized value to seal. It NEVER contacts the provider (M1 ships
// dark) and NEVER includes the value in an error string.
func validateCodexValue(kind, raw string) (string, error) {
	if kind == store.KindCodexAuth {
		return validateCodexAuthBlob(raw)
	}
	return validateOpenAIAPIKey(raw)
}

// CreateCodexAuth stores a NEW named Codex subscription login for the current user
// (PRD #1147 M1). Cookie-only. Ships dark: saving enables no provider execution.
func (h *Handler) CreateCodexAuth(w http.ResponseWriter, r *http.Request) {
	h.createCodexSecret(w, r, store.KindCodexAuth)
}

// CreateOpenAIAPIKey stores a NEW named static OpenAI API key for the current user
// (PRD #1147 M1). Cookie-only. Ships dark.
func (h *Handler) CreateOpenAIAPIKey(w http.ResponseWriter, r *http.Request) {
	h.createCodexSecret(w, r, store.KindOpenAIAPIKey)
}

// createCodexSecret is the shared create path for both codex kinds (PRD #1147 M1). It
// mirrors CreateAnthropicToken but with the codex-specific rules:
//
//   - The value is validated per-kind (validateCodexValue) and sealed for the user's
//     durable protection mode; a protected locked vault surfaces as 409.
//   - Default is decided across BOTH codex kinds: the user's FIRST codex credential is
//     forced default (CountCodexSecrets == 0), otherwise the caller's `default` stands.
//     InsertCodexSecret sets is_default EXACTLY as asked — deliberately NOT the
//     first-of-a-kind auto-force InsertUserSecret does, which would mint a SECOND codex
//     default the moment a user adds their first openai_api_key while already holding a
//     codex_auth default. So the handler computes wantDefault and clears the single
//     shared codex default first when it wins.
//   - A per-alias codex_credential_state row is created ('staging' for a codex_auth,
//     'static' for an openai_api_key).
//
// On a successful codex_auth LOGIN save it pokes the CODEX account rate-limit poller (PRD
// #1209) so a subscription account's meter appears within seconds instead of up to a full
// poll interval — the Codex sibling of CreateAnthropicToken's usagePoker.Poke. It does NOT
// poke the ANTHROPIC usage poller (that surface is Anthropic-only), and does NOT poke for an
// openai_api_key: a static API key carries no subscription rate-limit meter to poll.
func (h *Handler) createCodexSecret(w http.ResponseWriter, r *http.Request, kind string) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	var req struct {
		Token   string `json:"token"`
		Label   string `json:"label"`
		Default bool   `json:"default"`
	}
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	value, err := validateCodexValue(kind, req.Token)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	label, err := validateSecretLabel(req.Label)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	material, err := h.sealUserSecret(r.Context(), user.ID, kind, []byte(value))
	if err != nil {
		if h.writeVaultLocked(w, err) {
			return
		}
		slog.Error("seal codex secret", "error", err) // error carries no plaintext
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	status := codexInitialStatus(kind)

	var row store.InsertCodexSecretRow
	err = h.withSecretLock(r.Context(), user.ID, &material, func(q *store.Queries) error {
		// The user's FIRST codex credential (across both kinds) is forced default so it
		// is never invisible; a later one is default only if the caller asks. Under the
		// advisory lock this count is stable against a concurrent create.
		n, cerr := q.CountCodexSecrets(r.Context(), user.ID)
		if cerr != nil {
			return cerr
		}
		hasDefault, derr := q.HasSecretDefaultSlot(r.Context(), store.HasSecretDefaultSlotParams{UserID: user.ID, Kind: kind})
		if derr != nil {
			return derr
		}
		wantDefault := req.Default || n == 0 || !hasDefault
		if wantDefault {
			// Clear the single shared codex default first — across BOTH kinds — so the
			// insert leaves exactly one, never tripping user_secrets_codex_one_default_key.
			if _, cerr := q.ClearCodexDefaults(r.Context(), user.ID); cerr != nil {
				return cerr
			}
		}
		var ierr error
		row, ierr = q.InsertCodexSecret(r.Context(), store.InsertCodexSecretParams{
			UserID:      user.ID,
			Kind:        kind,
			Label:       label,
			WantDefault: wantDefault,
			Ciphertext:  material.Ciphertext,
			SealedWith:  material.SealedWith,
		})
		if ierr != nil {
			return ierr
		}
		_, serr := q.InsertCodexCredentialState(r.Context(), store.InsertCodexCredentialStateParams{
			UserSecretID: row.ID,
			UserID:       user.ID,
			Status:       status,
		})
		return serr
	})
	if err != nil {
		if h.writeVaultStale(w, err) {
			return
		}
		if isLabelCollision(err) {
			httpx.Error(w, http.StatusConflict, "a credential with that label already exists")
			return
		}
		slog.Error("create codex secret", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	// Poke the Codex account rate-limit poller so a codex_auth LOGIN's account meter appears
	// within seconds of saving, not up to a full poll interval later (PRD #1209). codex_auth
	// only — an openai_api_key is a static key with no subscription meter to poll. Best-effort
	// and non-blocking; nil when the poller is disabled or in tests.
	if kind == store.KindCodexAuth && h.codexUsagePoker != nil {
		h.codexUsagePoker.Poke(user.ID)
	}
	dto := secretMeta(row.ID, row.Kind, row.Label, row.IsDefault, row.AutoEligible, row.CreatedAt, row.UpdatedAt)
	dto.CodexStatus = status
	httpx.JSON(w, http.StatusCreated, map[string]any{"secret": dto})
}

// PatchCodexAuth renames, sets-default, and/or replaces the value of ONE of the user's
// codex_auth credentials (PRD #1147 M1). Cookie-only; a foreign or wrong-kind id is a
// 404.
func (h *Handler) PatchCodexAuth(w http.ResponseWriter, r *http.Request) {
	h.patchCodexSecret(w, r, store.KindCodexAuth)
}

// PatchOpenAIAPIKey renames, sets-default, and/or replaces the value of ONE of the
// user's openai_api_key credentials (PRD #1147 M1). Cookie-only; a foreign or
// wrong-kind id is a 404.
func (h *Handler) PatchOpenAIAPIKey(w http.ResponseWriter, r *http.Request) {
	h.patchCodexSecret(w, r, store.KindOpenAIAPIKey)
}

// patchCodexSecret is the shared patch path for both codex kinds (PRD #1147 M1),
// mirroring PatchAnthropicToken. Every requested change applies in one transaction
// under the advisory lock. Fields are optional:
//
//   - rename (RenameUserSecret);
//   - set-default (`default:true`): ClearCodexDefaults then SetUserSecretDefault — the
//     cross-kind single-default swap, atomic under the per-user lock. `default:false`
//     is refused, as with anthropic: promote another credential instead;
//   - replace/rotate (`token`): validate+seal, RotateUserSecret, then
//     BumpCodexMaterialRevision, which advances material_revision, resets the status
//     ('staging' for a codex_auth, 'static' for an openai_api_key) and drops any account
//     link — a manual replacement invalidates the previous binding.
//
// The id must name a secret of THIS kind (the route's kind); a foreign or mismatched id
// is a 404, never a 403. A locked vault is a 409; a label collision is a 409.
func (h *Handler) patchCodexSecret(w http.ResponseWriter, r *http.Request, kind string) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	secretID, ok := httpx.PathUUID(w, r, "id", "secret")
	if !ok {
		return
	}
	var req struct {
		Label   *string `json:"label"`
		Default *bool   `json:"default"`
		Token   *string `json:"token"`
	}
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}

	// Validate + seal the new value (if any) BEFORE the transaction: a locked vault must
	// surface as a 409 without ever opening a tx, exactly as PatchAnthropicToken does.
	var err error
	var newLabel string
	if req.Label != nil {
		newLabel, err = validateSecretLabel(*req.Label)
		if err != nil {
			httpx.Error(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	var material vault.SealedMaterial
	var snapshot *vault.SealedMaterial
	if req.Token != nil {
		val, verr := validateCodexValue(kind, *req.Token)
		if verr != nil {
			httpx.Error(w, http.StatusBadRequest, verr.Error())
			return
		}
		material, err = h.sealUserSecret(r.Context(), user.ID, kind, []byte(val))
		if err != nil {
			if h.writeVaultLocked(w, err) {
				return
			}
			slog.Error("seal codex secret", "error", err)
			httpx.Error(w, http.StatusInternalServerError, "internal error")
			return
		}
	}
	if req.Default != nil && !*req.Default {
		httpx.Error(w, http.StatusBadRequest, "cannot clear the default; set another credential as default instead")
		return
	}

	if req.Token != nil {
		snapshot = &material
	}

	var out store.RenameUserSecretRow
	var disabledAt pgtype.Timestamptz
	var status string
	var found bool
	err = h.withSecretLock(r.Context(), user.ID, snapshot, func(q *store.Queries) error {
		cur, gerr := q.GetUserSecretForUpdate(r.Context(), store.GetUserSecretForUpdateParams{
			ID: secretID, UserID: user.ID,
		})
		if gerr != nil {
			if errors.Is(gerr, pgx.ErrNoRows) {
				return nil // found stays false → 404
			}
			return gerr
		}
		// The route names the kind; an id of some OTHER kind (an anthropic token, or the
		// sibling codex kind) is not addressable here → 404, never a cross-kind edit.
		if cur.Kind != kind {
			return nil // found stays false → 404
		}
		found = true
		disabledAt = cur.DisabledAt
		if cur.DisabledAt.Valid && req.Default != nil && *req.Default {
			return errSecretDisabled
		}
		out = store.RenameUserSecretRow{
			ID: cur.ID, Kind: cur.Kind, Label: cur.Label,
			IsDefault: cur.IsDefault, AutoEligible: cur.AutoEligible,
		}

		if req.Token != nil {
			rotated, rerr := q.RotateUserSecret(r.Context(), store.RotateUserSecretParams{
				ID: secretID, UserID: user.ID, Ciphertext: material.Ciphertext, SealedWith: material.SealedWith,
			})
			if rerr != nil {
				return rerr
			}
			// RotateUserSecretRow is field-identical to RenameUserSecretRow (both carry
			// CreatedAt/UpdatedAt); capture it so a rotate-only patch reports live
			// timestamps instead of the zero values a bare cur copy would leave.
			out = store.RenameUserSecretRow(rotated)
			// A manual replacement invalidates the previous account binding: bump the
			// material revision, reset the status for the kind, and drop the link.
			if _, berr := q.BumpCodexMaterialRevision(r.Context(), store.BumpCodexMaterialRevisionParams{
				Status: codexInitialStatus(kind), UserSecretID: secretID, UserID: user.ID,
			}); berr != nil {
				return berr
			}
		}
		if req.Label != nil {
			renamed, rerr := q.RenameUserSecret(r.Context(), store.RenameUserSecretParams{
				ID: secretID, UserID: user.ID, Label: newLabel,
			})
			if rerr != nil {
				return rerr
			}
			out = renamed
		}
		if req.Default != nil && *req.Default && !cur.IsDefault {
			if _, cerr := q.ClearCodexDefaults(r.Context(), user.ID); cerr != nil {
				return cerr
			}
			promoted, perr := q.SetUserSecretDefault(r.Context(), store.SetUserSecretDefaultParams{
				ID: secretID, UserID: user.ID,
			})
			if perr != nil {
				return perr
			}
			out = store.RenameUserSecretRow(promoted)
		}
		// Report the alias's status AFTER the mutations, from the single source of truth
		// (a rotate has just reset it; other patches leave it unchanged). A missing state
		// row leaves status empty rather than failing the patch.
		st, serr := q.GetCodexCredentialState(r.Context(), store.GetCodexCredentialStateParams{
			UserSecretID: secretID, UserID: user.ID,
		})
		if serr != nil {
			if errors.Is(serr, pgx.ErrNoRows) {
				return nil
			}
			return serr
		}
		status = st.Status
		return nil
	})
	if err != nil {
		if h.writeVaultStale(w, err) {
			return
		}
		if isLabelCollision(err) {
			httpx.Error(w, http.StatusConflict, "a credential with that label already exists")
			return
		}
		if errors.Is(err, errSecretDisabled) {
			httpx.Error(w, http.StatusConflict, err.Error())
			return
		}
		slog.Error("patch codex secret", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	if !found {
		httpx.Error(w, http.StatusNotFound, "credential not found")
		return
	}
	// Poke the Codex account rate-limit poller after a codex_auth LOGIN patch (rotate /
	// rename / set-default) so the account meter reflects the change within seconds (PRD
	// #1209). codex_auth only, and best-effort; nil when the poller is disabled or in tests.
	if kind == store.KindCodexAuth && h.codexUsagePoker != nil {
		h.codexUsagePoker.Poke(user.ID)
	}
	dto := secretMeta(out.ID, out.Kind, out.Label, out.IsDefault, out.AutoEligible, out.CreatedAt, out.UpdatedAt)
	dto.Enabled = !disabledAt.Valid
	if disabledAt.Valid {
		dto.DisabledAt = &disabledAt.Time
	}
	dto.CodexStatus = status
	httpx.JSON(w, http.StatusOK, map[string]any{"secret": dto})
}

// DeleteCodexAuthByID deletes ONE of the user's codex_auth credentials by id (PRD
// #1147 M1). Cookie-only; a foreign or wrong-kind id is a 404.
func (h *Handler) DeleteCodexAuthByID(w http.ResponseWriter, r *http.Request) {
	h.deleteCodexSecretByID(w, r, store.KindCodexAuth)
}

// DeleteOpenAIAPIKeyByID deletes ONE of the user's openai_api_key credentials by id
// (PRD #1147 M1). Cookie-only; a foreign or wrong-kind id is a 404.
func (h *Handler) DeleteOpenAIAPIKeyByID(w http.ResponseWriter, r *http.Request) {
	h.deleteCodexSecretByID(w, r, store.KindOpenAIAPIKey)
}

// deleteCodexSecretByID is the shared delete path for both codex kinds (PRD #1147 M1),
// mirroring DeleteAnthropicTokenByID. Owner-scoped; the id must name a secret of the
// route's kind, so a foreign or mismatched id is a 404. The codex_credential_state row
// is dropped by its ON DELETE CASCADE FK (00200) — no app-level cleanup.
//
// Deleting the default while enabled Codex siblings remain returns 409. The
// caller explicitly promotes an enabled sibling first. The check and delete share
// the mutation lock, so an enabled slot retains its default.
func (h *Handler) deleteCodexSecretByID(w http.ResponseWriter, r *http.Request, kind string) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	secretID, ok := httpx.PathUUID(w, r, "id", "secret")
	if !ok {
		return
	}

	var found bool
	err := h.withSecretLock(r.Context(), user.ID, nil, func(q *store.Queries) error {
		cur, gerr := q.GetUserSecretForUpdate(r.Context(), store.GetUserSecretForUpdateParams{
			ID: secretID, UserID: user.ID,
		})
		if gerr != nil {
			if errors.Is(gerr, pgx.ErrNoRows) {
				return nil // found stays false → 404
			}
			return gerr
		}
		if cur.Kind != kind {
			return nil // wrong-kind id → 404
		}
		found = true
		if cur.IsDefault {
			count, countErr := q.CountEnabledSecretSlot(r.Context(), store.CountEnabledSecretSlotParams{
				UserID: user.ID, Kind: kind,
			})
			if countErr != nil {
				return countErr
			}
			if count > 1 || (cur.DisabledAt.Valid && count > 0) {
				return errSecretTransitionConflict
			}
		}
		_, derr := q.DeleteUserSecret(r.Context(), store.DeleteUserSecretParams{ID: secretID, UserID: user.ID})
		return derr
	})
	if err != nil {
		if errors.Is(err, errSecretTransitionConflict) {
			// PRD #1732 D12: deleting the default is fixed by picking a new default, which is
			// the advice the Anthropic twin (DeleteAnthropicTokenByID) gives.
			httpx.Error(w, http.StatusConflict,
				"cannot delete the default credential while other enabled credentials exist; set another credential as default first")
			return
		}
		slog.Error("delete codex secret by id", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	if !found {
		httpx.Error(w, http.StatusNotFound, "credential not found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// validateCodexAuthBlob checks a pasted Codex login blob (PRD #1147 M1): non-empty,
// within maxCodexBlobBytes, and parsing to a JSON OBJECT that carries a non-empty
// `access_token`. Validation is deliberately light — the blob is untrusted user input
// and M1 ships dark, so NOTHING here contacts the provider; a later milestone resolves
// and links the account. The whole blob (trimmed) is returned to seal, not just the
// access_token. Errors NEVER include the blob bytes.
func validateCodexAuthBlob(raw string) (string, error) {
	blob := strings.TrimSpace(raw)
	if blob == "" {
		return "", errors.New("codex login must not be empty")
	}
	if len(blob) > maxCodexBlobBytes {
		return "", fmt.Errorf("codex login must be at most %d bytes", maxCodexBlobBytes)
	}
	var parsed struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal([]byte(blob), &parsed); err != nil {
		return "", errors.New("codex login must be a JSON object with an access_token")
	}
	if strings.TrimSpace(parsed.AccessToken) == "" {
		return "", errors.New("codex login must contain a non-empty access_token")
	}
	return blob, nil
}

// validateOpenAIAPIKey checks a pasted OpenAI API key (PRD #1147 M1): non-empty, within
// maxTokenBytes, and free of interior whitespace and control characters. It makes no
// assumption about the key's prefix or format and NEVER contacts the provider (M1 ships
// dark). Errors NEVER include the key bytes. Mirrors validateAnthropicToken.
func validateOpenAIAPIKey(raw string) (string, error) {
	key := strings.TrimSpace(raw)
	if key == "" {
		return "", errors.New("api key must not be empty")
	}
	if len(key) > maxTokenBytes {
		return "", fmt.Errorf("api key must be at most %d bytes", maxTokenBytes)
	}
	for _, r := range key {
		if r == unicode.ReplacementChar || unicode.IsControl(r) || unicode.IsSpace(r) {
			return "", errors.New("api key must not contain whitespace or control characters")
		}
	}
	return key, nil
}

// validateSecretLabel trims and checks a token label (PRD #104 D7): non-empty, at
// most maxLabelBytes, no control characters and no Unicode FORMAT characters.
// Leading/trailing whitespace is trimmed (so the stored value satisfies the
// migration's `label = btrim(label)` CHECK); interior spaces are allowed (a label
// is a human name, not a token).
//
// 🔴 THE Cf HALF IS ABOUT WHAT A LABEL IS FOR, NOT ABOUT TERMINAL SAFETY.
// Since PRD #111 a label is the string a user reads to answer "which account did
// this run bill?" — so a label that can render as something it is not defeats the
// feature it exists to serve. Two measured consequences, both closed here:
//
//   - U+202E (RIGHT-TO-LEFT OVERRIDE) and its neighbours visually REVERSE the text
//     after them, so a label can be made to read as a different account entirely.
//   - Zero-widths make two DISTINCT tokens render identically: `work` and
//     `work`+U+200B are different rows that look the same in a browser, and 00077's
//     unique index is on `lower(label)`, which does not fold them.
//
// 🔴 THE SECOND HAZARD IS NARROWED, NOT CLOSED, AND THE DIFFERENCE MATTERS. The bidi
// half is fully closed — every reordering codepoint is `Cf`. The identical-rendering
// half is not: measured, these are all still accepted because NONE of them is `Cf` —
// U+3164 HANGUL FILLER and U+FFA0 (both `Lo`), U+2800 BRAILLE PATTERN BLANK (`So`),
// U+00A0 NBSP and U+3000 IDEOGRAPHIC SPACE (both `Zs`). So `work` and `work`+U+3164
// remain two rows a browser draws identically.
//
// That residual is ACCEPTED, deliberately, and the list must not grow here: the set
// of blank-rendering codepoints is unbounded, homoglyphs (`work` with a Cyrillic о)
// are the same class with no character rule reaching them at all, and this repo has
// now settled on the `control + Cf` pair in three places — a longer list here would
// make the three disagree about what a label is. A comment claiming a closed hazard
// is how the next person skips checking, which is why this one says what it does not
// cover.
//
// The predicate is the pair this repo has already settled on twice — sanitizeTTY
// (cmd/uzi/run.go) and workersvc.hasUnsafeChar — rather than a third spelling of
// almost the same rule.
//
// THE COST, DECIDED RATHER THAN DISCOVERED: U+200D (zero-width joiner) is itself a
// format character, so EMOJI ZWJ SEQUENCES ARE NOT STORABLE — `family 👨‍👩‍👧 key` is
// refused, and a single-codepoint emoji like `🔑 key` is fine. That is accepted on
// purpose. A token label is an operational identifier used to answer a billing
// question; the identical-rendering hazard applies to a zero-width JOINER exactly
// as it does to a bidi override, and a partial reject-list (bidi controls only)
// would leave the collision live while looking like it had solved something. The
// error message says so, because a user hitting this deserves the reason and not a
// mystery.
//
// Only NEW writes are validated. Labels stored before this landed are unaffected,
// which is why the CLI still routes every label through cellText — see the tests
// there for why that is defense in depth rather than redundancy.
func validateSecretLabel(raw string) (string, error) {
	label := strings.TrimSpace(raw)
	if label == "" {
		return "", errors.New("label must not be empty")
	}
	if len(label) > maxLabelBytes {
		return "", fmt.Errorf("label must be at most %d bytes", maxLabelBytes)
	}
	for _, r := range label {
		if unicode.In(r, unicode.Cf) {
			return "", errors.New("label must not contain invisible formatting characters " +
				"(zero-width spaces and joiners, bidirectional overrides, the byte-order mark): " +
				"they let two different tokens look identical, or make a label read as a different " +
				"account. This also rules out multi-part emoji such as 👨‍👩‍👧, which are joined by one " +
				"of these characters, so use a plain name instead")
		}
		if r == unicode.ReplacementChar || termsafe.Unsafe(r) {
			return "", errors.New("label must not contain control characters")
		}
	}
	return label, nil
}

// writeVaultLocked writes the 409 vault_locked envelope when err is vault.ErrLocked
// and reports whether it did, so a caller can `if h.writeVaultLocked(w, err) {
// return }`. The vault is unlocked right after login; a mid-session pod restart is
// the only way to reach locked, which the SPA turns into an unlock prompt.
func (h *Handler) writeVaultLocked(w http.ResponseWriter, err error) bool {
	if !errors.Is(err, vault.ErrLocked) {
		return false
	}
	httpx.JSON(w, http.StatusConflict, map[string]string{
		"error": "vault is locked; unlock it with your password, then save again",
		"code":  "vault_locked",
	})
	return true
}

// isLabelCollision reports whether err is the unique violation on
// user_secrets_user_kind_label_key — a duplicate LABEL — as opposed to the other
// unique index on this table (user_secrets_one_default_key, two defaults).
//
// Distinguishing them matters: mapping every 23505 to "that label already exists"
// would report a default-invariant violation as a naming problem, sending whoever
// hit it to rename a token that was never the issue. Under the mutation lock a
// concurrent create cannot produce the default violation (each create clears the
// old default first, serialized) — so this is defensive, and the point is that if it
// ever DOES fire the message will be honest instead of misleading.
func isLabelCollision(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		return false
	}
	return pgErr.ConstraintName == "user_secrets_user_kind_label_key"
}

// validateAnthropicToken trims and sanity-checks a pasted token. It makes no
// assumption about the token's prefix or format (Anthropic prefixes are not a
// documented contract), only that it is non-empty, within the length bound, and
// free of interior whitespace and control characters. Errors are deliberately
// generic and NEVER include the token bytes.
func validateAnthropicToken(raw string) (string, error) {
	token := strings.TrimSpace(raw)
	if token == "" {
		return "", errors.New("token must not be empty")
	}
	if len(token) > maxTokenBytes {
		return "", fmt.Errorf("token must be at most %d bytes", maxTokenBytes)
	}
	for _, r := range token {
		if r == unicode.ReplacementChar || unicode.IsControl(r) || unicode.IsSpace(r) {
			return "", errors.New("token must not contain whitespace or control characters")
		}
	}
	return token, nil
}

// writeVaultStale tells the client to retry with material sealed for current state.
func (h *Handler) writeVaultStale(w http.ResponseWriter, err error) bool {
	if !errors.Is(err, store.ErrVaultSealStale) {
		return false
	}
	httpx.Error(w, http.StatusConflict, "vault protection changed; retry saving the credential")
	return true
}
