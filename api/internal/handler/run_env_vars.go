package handler

// run_env_vars.go: per-repo environment variables for runs (PRD #4416). Variables are stored
// and managed here, and the claim path (api/internal/workersvc) delivers them to runs.
//
// Every value, plain or secret, is sealed through the vault seam with the context that
// runenv.AADFor selects by the row's aad_version: new seals use version 2 (AADKindV2, which
// also binds the owner, the variable id and the version number), and a version-1 row keeps
// opening under AADKind until its value is next written. A secret's value is never opened for
// a response. Writes run in one transaction that takes the owner's secret-mutation advisory
// lock and then the users-row fence, like every other secret writer (withSecretLock).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/httpx"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/runenv"
	"github.com/vtmocanu/uzi/api/internal/secretopen"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/vault"
)

// Machine-readable codes of the 409 answers a client branches on.
const (
	runEnvCodeLimitReached = "env_limit_reached"
	runEnvCodeHistoryFull  = "env_history_full"
	runEnvCodeChanged      = "env_changed"
	runEnvCodeFormsBudget  = "env_forms_budget"
)

// runEnvMaxBodyBytes caps a PUT body, the same 1 MiB as httpx.DecodeJSONLimited.
const runEnvMaxBodyBytes = 1 << 20

// errRunEnvChanged: the live row moved between the read that planned the write and the
// locked re-read inside the transaction.
var errRunEnvChanged = errors.New("run env: the variable changed concurrently")

// errRunEnvRepoGone: the repo was deleted between the ownership check and the write.
var errRunEnvRepoGone = errors.New("run env: repo not found")

// lockRunEnvRepo pins the repo row (FOR KEY SHARE) right after the users-row fence and
// before any run_env_vars statement, so a concurrent repo delete (whose cascade takes the
// env rows) cannot interleave with this write. The lock order of every env writer is:
// secret-mutation advisory lock, users row, repos row, env rows. The full vault conversion
// lock order (lockLifecycleState, lockVaultRows, convertMaterial) is:
//  1. the settings admission lock (LockSettingsAdmission), taken when the lifecycle takes it;
//  2. the secret-mutation advisory lock;
//  3. the users row, then the user_vaults row (lockVaultRows);
//  4. connections, repos, accounts, secrets, env rows (convertMaterial).
//
// An env writer's order is a subsequence of this one, so the two cannot deadlock.
func lockRunEnvRepo(ctx context.Context, q *store.Queries, repoID uuid.UUID) error {
	if _, err := q.LockRepoKeyShare(ctx, repoID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return errRunEnvRepoGone
		}
		return err
	}
	return nil
}

// runEnvScope names the set of variables one request works on: a repo's (repoID set) or the
// user level (PRD #4416 M4, repoID nil), which every repo of the user inherits. The methods
// pick the repo or the user-scope query twin (same row shapes, literal repo_id IS NULL), so the
// handlers below are shared by both scopes.
type runEnvScope struct {
	userID uuid.UUID
	repoID *uuid.UUID
}

func repoRunEnvScope(userID, repoID uuid.UUID) runEnvScope {
	return runEnvScope{userID: userID, repoID: &repoID}
}

func userRunEnvScope(userID uuid.UUID) runEnvScope { return runEnvScope{userID: userID} }

func (s runEnvScope) isUser() bool { return s.repoID == nil }

// pgRepo is the repo_id column value of a row of this scope (NULL for the user scope).
func (s runEnvScope) pgRepo() pgtype.UUID {
	if s.repoID == nil {
		return pgtype.UUID{}
	}
	return repoPG(*s.repoID)
}

// noun is how a limit message names the scope.
func (s runEnvScope) noun() string {
	if s.isUser() {
		return "your account"
	}
	return "this repo"
}

// reach is how the form-budget message names the runs the scope's variables reach.
func (s runEnvScope) reach() string {
	if s.isUser() {
		return "your repos"
	}
	return "this repo"
}

// aad is the sealing context of one row of this scope (runenv.AADFor).
func (s runEnvScope) aad(aadVersion int16, secret bool, name string, varID uuid.UUID, rev int32) (string, error) {
	if s.isUser() {
		return runenv.AADFor(aadVersion, s.userID, runenv.ScopeUser, nil, secret, name, varID, rev)
	}
	return runenv.AADFor(aadVersion, s.userID, runenv.ScopeRepo, s.repoID, secret, name, varID, rev)
}

// lock pins the repo row of a repo scope (lockRunEnvRepo). The user scope has no repo row, so
// it takes nothing beyond the users-row fence the caller already holds.
func (s runEnvScope) lock(ctx context.Context, q *store.Queries) error {
	if s.isUser() {
		return nil
	}
	return lockRunEnvRepo(ctx, q, *s.repoID)
}

func (s runEnvScope) list(ctx context.Context, q *store.Queries) ([]store.ListRunEnvVarsForRepoRow, error) {
	if s.isUser() {
		rows, err := q.ListRunEnvVarsForUserScope(ctx, s.userID)
		out := make([]store.ListRunEnvVarsForRepoRow, len(rows))
		for i, row := range rows {
			out[i] = store.ListRunEnvVarsForRepoRow(row)
		}
		return out, err
	}
	return q.ListRunEnvVarsForRepo(ctx, store.ListRunEnvVarsForRepoParams{UserID: s.userID, RepoID: s.pgRepo()})
}

func (s runEnvScope) liveByName(ctx context.Context, q *store.Queries, name string) (store.RunEnvVar, error) {
	if s.isUser() {
		return q.GetLiveRunEnvVarByNameForUserScope(ctx, store.GetLiveRunEnvVarByNameForUserScopeParams{UserID: s.userID, Name: name})
	}
	return q.GetLiveRunEnvVarByName(ctx, store.GetLiveRunEnvVarByNameParams{UserID: s.userID, RepoID: s.pgRepo(), Name: name})
}

func (s runEnvScope) liveByNameWithEpoch(ctx context.Context, q *store.Queries, name string) (store.GetLiveRunEnvVarByNameWithEpochRow, error) {
	if s.isUser() {
		row, err := q.GetLiveRunEnvVarByNameForUserScopeWithEpoch(ctx, store.GetLiveRunEnvVarByNameForUserScopeWithEpochParams{UserID: s.userID, Name: name})
		return store.GetLiveRunEnvVarByNameWithEpochRow(row), err
	}
	return q.GetLiveRunEnvVarByNameWithEpoch(ctx, store.GetLiveRunEnvVarByNameWithEpochParams{UserID: s.userID, RepoID: s.pgRepo(), Name: name})
}

func (s runEnvScope) liveForUpdate(ctx context.Context, q *store.Queries, name string) (store.RunEnvVar, error) {
	if s.isUser() {
		return q.GetLiveRunEnvVarByNameForUserScopeForUpdate(ctx, store.GetLiveRunEnvVarByNameForUserScopeForUpdateParams{UserID: s.userID, Name: name})
	}
	return q.GetLiveRunEnvVarByNameForUpdate(ctx, store.GetLiveRunEnvVarByNameForUpdateParams{UserID: s.userID, RepoID: s.pgRepo(), Name: name})
}

// usage is what the scope holds against the per-scope limits.
func (s runEnvScope) usage(ctx context.Context, q *store.Queries) (store.GetRunEnvScopeUsageRow, error) {
	if s.isUser() {
		u, err := q.GetRunEnvUserScopeUsage(ctx, s.userID)
		return store.GetRunEnvScopeUsageRow(u), err
	}
	return q.GetRunEnvScopeUsage(ctx, store.GetRunEnvScopeUsageParams{UserID: s.userID, RepoID: s.pgRepo()})
}

// formBudgetUsage is the secret value bytes a run can register for masking after a write in
// this scope: for a repo, that repo's plus the user scope's; for the user scope, the user
// scope's plus the worst repo's, since a user-scope variable reaches every repo's runs.
func (s runEnvScope) formBudgetUsage(ctx context.Context, q *store.Queries) (int64, error) {
	if s.isUser() {
		return q.GetRunEnvUserFormBudgetUsage(ctx, s.userID)
	}
	return q.GetRunEnvFormBudgetUsage(ctx, store.GetRunEnvFormBudgetUsageParams{UserID: s.userID, RepoID: s.pgRepo()})
}

// runEnvMasterSealed: an env row sealed under the nil-AAD legacy marker. The table never
// admits one (its CHECK), so seeing one means the row was tampered with; it is refused
// rather than opened without its name/repo binding.
func runEnvMasterSealed(sealedWith string) bool { return sealedWith == store.SealedWithMaster }

// runEnvConflictError is a 409 raised inside a write transaction.
type runEnvConflictError struct{ code, message string }

func (e *runEnvConflictError) Error() string { return e.code + ": " + e.message }

// runEnvHeadroomConflict turns a failed vault headroom check into the 409 a run-env save
// answers with. The vault's own message talks about enabling or disabling the vault, which
// is not what the caller is doing; any other error is returned unchanged (a 500).
func runEnvHeadroomConflict(code string, err error) error {
	var limit *vault.ConversionLimitError
	if !errors.As(err, &limit) {
		return err
	}
	return &runEnvConflictError{code, fmt.Sprintf("saving this would bring your stored credentials and variables to %d records and %d bytes, over the vault's storage limit; disable or delete a variable, or remove a credential, first", limit.Rows, limit.Bytes)}
}

// runEnvRow is the shape the run_env_vars write queries return, and the one the response view
// (runEnvScopeDTOAt, which wraps runEnvDTOAt) takes. The list read, ListRunEnvVarsForRepoRow,
// carries one more column (VaultEpoch, read in the same statement as the ciphertext);
// runEnvRowFromList drops it into the epoch the caller passes to runEnvScopeDTOAt.
type runEnvRow = store.InsertRunEnvVarRow

// runEnvRowFromList is the list row's runEnvRow; its VaultEpoch is the caller's to pass to
// runEnvScopeDTOAt (and on to runEnvDTOAt).
func runEnvRowFromList(row store.ListRunEnvVarsForRepoRow) runEnvRow {
	return runEnvRow{
		ID: row.ID, VarID: row.VarID, Name: row.Name, Secret: row.Secret, Description: row.Description,
		Ciphertext: row.Ciphertext, SealedWith: row.SealedWith, ValueBytes: row.ValueBytes, Rev: row.Rev,
		DisabledAt: row.DisabledAt, PendingDeleteAt: row.PendingDeleteAt, CreatedAt: row.CreatedAt,
		UpdatedAt: row.UpdatedAt, AadVersion: row.AadVersion,
	}
}

// runEnvOwner resolves the caller and the repo they own, answering 401/400/404 itself
// (the same preflight as GetRepoToolProfile: a foreign or unknown repo is a 404).
func (h *Handler) runEnvOwner(w http.ResponseWriter, r *http.Request) (userID, repoID uuid.UUID, ok bool) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return uuid.Nil, uuid.Nil, false
	}
	id, ok := httpx.PathUUID(w, r, "id", "repo")
	if !ok {
		return uuid.Nil, uuid.Nil, false
	}
	if _, err := h.q.GetRepoForUser(r.Context(), store.GetRepoForUserParams{ID: id, UserID: user.ID}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httpx.Error(w, http.StatusNotFound, "repo not found")
			return uuid.Nil, uuid.Nil, false
		}
		slog.Error("get repo for run env", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return uuid.Nil, uuid.Nil, false
	}
	return user.ID, id, true
}

// repoEnvScope is runEnvOwner as a scope: the caller's repo scope after the repo preflight.
func (h *Handler) repoEnvScope(w http.ResponseWriter, r *http.Request) (runEnvScope, bool) {
	userID, repoID, ok := h.runEnvOwner(w, r)
	if !ok {
		return runEnvScope{}, false
	}
	return repoRunEnvScope(userID, repoID), true
}

// meEnvScope is the caller's user scope (PRD #4416 M4). There is no repo to check: the
// authenticated user is the owner by construction.
func (h *Handler) meEnvScope(w http.ResponseWriter, r *http.Request) (runEnvScope, bool) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return runEnvScope{}, false
	}
	return userRunEnvScope(user.ID), true
}

func repoPG(id uuid.UUID) pgtype.UUID { return pgtype.UUID{Bytes: id, Valid: true} }

// writeRunEnvRule answers a broken field rule with 422, naming the field and the rule.
func writeRunEnvRule(w http.ResponseWriter, err error) {
	var rule *runenv.RuleError
	if !errors.As(err, &rule) {
		httpx.Error(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	httpx.JSON(w, http.StatusUnprocessableEntity, map[string]string{
		"error": rule.Field + ": " + rule.Rule,
		"field": rule.Field,
		"rule":  rule.Rule,
	})
}

func writeRunEnvConflict(w http.ResponseWriter, code, message string) {
	httpx.JSON(w, http.StatusConflict, map[string]string{"error": message, "code": code})
}

// runEnvHeldByRunsMax bounds held_by_runs on an env_history_full answer.
const runEnvHeldByRunsMax = 20

// runEnvHistoryFullError is an env_history_full conflict that also names the held runs keeping
// retired secret versions of the owner sealed (up to runEnvHeldByRunsMax run ids).
type runEnvHistoryFullError struct {
	*runEnvConflictError
	heldByRuns []string
}

// withHeldByRuns adds held_by_runs to a history-full conflict, using the same hold predicate as
// the retired-version sweeper. A failed lookup returns the conflict unchanged: the answer is
// still correct, only less informative.
func withHeldByRuns(ctx context.Context, q *store.Queries, userID uuid.UUID, err error) error {
	var conflict *runEnvConflictError
	if !errors.As(err, &conflict) {
		return err
	}
	ids, lerr := q.ListRunsHoldingRunEnvVersions(ctx, store.ListRunsHoldingRunEnvVersionsParams{UserID: userID, MaxRuns: runEnvHeldByRunsMax})
	if lerr != nil {
		slog.Warn("run env held_by_runs lookup", "error", lerr)
		return err
	}
	held := make([]string, 0, len(ids))
	for _, id := range ids {
		held = append(held, id.String())
	}
	return &runEnvHistoryFullError{runEnvConflictError: conflict, heldByRuns: held}
}

// writeRunEnvTxError maps an error out of a write transaction.
func (h *Handler) writeRunEnvTxError(w http.ResponseWriter, err error, op string) {
	var conflict *runEnvConflictError
	var historyFull *runEnvHistoryFullError
	var pgErr *pgconn.PgError
	switch {
	case h.writeVaultStale(w, err):
	case h.writeVaultLocked(w, err):
	case errors.As(err, &historyFull):
		httpx.JSON(w, http.StatusConflict, map[string]any{
			"error": historyFull.message, "code": historyFull.code, "held_by_runs": historyFull.heldByRuns,
		})
	case errors.As(err, &conflict):
		writeRunEnvConflict(w, conflict.code, conflict.message)
	case errors.Is(err, errRunEnvRepoGone), errors.As(err, &pgErr) && pgErr.Code == "23503":
		httpx.Error(w, http.StatusNotFound, "repo not found")
	case errors.Is(err, errRunEnvChanged), errors.Is(err, pgx.ErrNoRows), errors.As(err, &pgErr) && pgErr.Code == "23505":
		writeRunEnvConflict(w, runEnvCodeChanged, "the variable changed while you were saving; reload and try again")
	default:
		slog.Error(op, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
	}
}

func runEnvState(r runEnvRow) string {
	switch {
	case r.PendingDeleteAt.Valid:
		return apitypes.RunEnvStatePendingDeletion
	case r.DisabledAt.Valid:
		return apitypes.RunEnvStateDisabled
	}
	return apitypes.RunEnvStateEnabled
}

// runEnvDTOAt builds the response view of one row. A secret's value is never opened. A plain
// value is opened through the vault at epoch, the users.vault_epoch the row's ciphertext was
// read or written at; a locked vault, a stale seal (the epoch moved since) or a value that
// cannot be opened withholds it, and locked is true for the locked and stale cases (the next
// read is coherent). vaultLocked withholds every plain value without opening it: a row read
// before the vault was protected and locked may still carry master_aad material the master key
// opens.
func (h *Handler) runEnvDTOAt(ctx context.Context, userID, repoID uuid.UUID, row runEnvRow, vaultLocked bool, epoch int64) (dto apitypes.RunEnvVarDTO, locked bool) {
	return h.runEnvScopeDTOAt(ctx, repoRunEnvScope(userID, repoID), row, vaultLocked, epoch)
}

// runEnvScopeDTOAt is runEnvDTOAt for either scope.
func (h *Handler) runEnvScopeDTOAt(ctx context.Context, sc runEnvScope, row runEnvRow, vaultLocked bool, epoch int64) (dto apitypes.RunEnvVarDTO, locked bool) {
	userID := sc.userID
	dto = apitypes.RunEnvVarDTO{
		VarID:       row.VarID,
		Name:        row.Name,
		Secret:      row.Secret,
		Description: row.Description,
		State:       runEnvState(row),
		Rev:         row.Rev,
		CreatedAt:   row.CreatedAt.Time,
		UpdatedAt:   row.UpdatedAt.Time,
	}
	if row.DisabledAt.Valid {
		t := row.DisabledAt.Time
		dto.DisabledAt = &t
	}
	if row.Secret {
		return dto, false
	}
	if h.vault == nil {
		dto.ValueWithheld = true
		return dto, false
	}
	if vaultLocked {
		dto.ValueWithheld = true
		return dto, true
	}
	if runEnvMasterSealed(row.SealedWith) {
		slog.Error("run env value sealed without AAD", "name", row.Name)
		dto.ValueWithheld = true
		return dto, false
	}
	kind, err := sc.aad(row.AadVersion, row.Secret, row.Name, row.VarID, row.Rev)
	if err != nil {
		slog.Error("run env aad", "name", row.Name, "error", err)
		dto.ValueWithheld = true
		return dto, false
	}
	plain, err := secretopen.OpenSealedAtEpoch(ctx, h.vault, h.box, userID, kind, row.SealedWith, row.Ciphertext, epoch)
	if err != nil {
		dto.ValueWithheld = true
		if errors.Is(err, vault.ErrLocked) || errors.Is(err, secretopen.ErrVaultLocked) || errors.Is(err, store.ErrVaultSealStale) {
			return dto, true
		}
		slog.Error("open plain run env value", "error", err)
		return dto, false
	}
	v := string(plain)
	wipeBytes(plain)
	dto.Value = &v
	return dto, false
}

// runEnvWriteDTO builds a write response's view of the saved row. epoch is the vault epoch the
// row was written or read at (under the owner's users-row lock, or in the same statement as the
// ciphertext): the plain value is opened at that epoch, so an enable+lock or rewrap that lands
// after it withholds the value (a stale or locked result, as the list does).
func (h *Handler) runEnvWriteDTO(ctx context.Context, userID, repoID uuid.UUID, row runEnvRow, epoch int64) apitypes.RunEnvVarDTO {
	return h.runEnvScopeWriteDTO(ctx, repoRunEnvScope(userID, repoID), row, epoch)
}

// runEnvScopeWriteDTO is runEnvWriteDTO for either scope.
func (h *Handler) runEnvScopeWriteDTO(ctx context.Context, sc runEnvScope, row runEnvRow, epoch int64) apitypes.RunEnvVarDTO {
	dto, _ := h.runEnvScopeDTOAt(ctx, sc, row, false, epoch)
	return dto
}

func wipeBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// ListRepoEnvVars is GET /api/repos/{id}/env: names, kinds, descriptions, states and
// plain values. Accepts the session cookie or a CLI token (RequireUser). A secret's
// value is in no response; a locked vault withholds plain values and says so.
func (h *Handler) ListRepoEnvVars(w http.ResponseWriter, r *http.Request) {
	sc, ok := h.repoEnvScope(w, r)
	if !ok {
		return
	}
	h.listRunEnv(w, r, sc)
}

// ListMyEnvVars is GET /api/me/env: the user-level variables every repo of the caller
// inherits (PRD #4416 M4). Same shape, same auth (session cookie or CLI token) and the same
// withholding as the repo list.
func (h *Handler) ListMyEnvVars(w http.ResponseWriter, r *http.Request) {
	sc, ok := h.meEnvScope(w, r)
	if !ok {
		return
	}
	h.listRunEnv(w, r, sc)
}

func (h *Handler) listRunEnv(w http.ResponseWriter, r *http.Request, sc runEnvScope) {
	userID := sc.userID
	rows, err := sc.list(r.Context(), h.q)
	if err != nil {
		slog.Error("list run env vars", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	out := apitypes.RunEnvListDTO{
		Variables: make([]apitypes.RunEnvVarDTO, 0, len(rows)),
		Counts:    apitypes.RunEnvCountsDTO{Limit: runenv.MaxVarsPerScope},
	}
	// Secret rows never open here, so a secret-only list cannot tell a locked vault from
	// an unlocked one by its rows: ask the vault itself (fail-closed on a lookup error).
	// Asked after the rows are read, so a lock that lands in between still withholds them.
	if h.vault != nil {
		out.VaultLocked = h.vault.RequiresUnlock(r.Context(), userID)
	}
	vaultLocked := out.VaultLocked
	for _, row := range rows {
		epoch := row.VaultEpoch
		dto, locked := h.runEnvScopeDTOAt(r.Context(), sc, runEnvRowFromList(row), vaultLocked, epoch)
		out.VaultLocked = out.VaultLocked || locked
		out.Variables = append(out.Variables, dto)
		out.Counts.Total++
		switch dto.State {
		case apitypes.RunEnvStateDisabled:
			out.Counts.Disabled++
		case apitypes.RunEnvStatePendingDeletion:
			out.Counts.PendingDeletion++
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, http.StatusOK, out)
}

type putRunEnvRequest struct {
	Value       *string `json:"value"`
	Secret      *bool   `json:"secret"`
	Description *string `json:"description"`
}

// receiptHeld asks whether any run holds a secret delivery receipt for one version
// (store.RunEnvVersionHasReceipt); tests replace the seam to reach the retire and
// pending-deletion paths without a run.
func (h *Handler) receiptHeld(ctx context.Context, q *store.Queries, varID uuid.UUID, rev int32) (bool, error) {
	if h.runEnvHasReceipt != nil {
		return h.runEnvHasReceipt(ctx, varID, rev)
	}
	return q.RunEnvVersionHasReceipt(ctx, varID, rev)
}

// PutRepoEnvVar is PUT /api/repos/{id}/env/{name}: create a variable, change its
// description in place (no value), or write a new version (a value, or a change of the
// secret flag). Cookie and CSRF only.
func (h *Handler) PutRepoEnvVar(w http.ResponseWriter, r *http.Request) {
	sc, ok := h.repoEnvScope(w, r)
	if !ok {
		return
	}
	h.putRunEnv(w, r, sc)
}

// PutMyEnvVar is PUT /api/me/env/{name}: PutRepoEnvVar for the user scope (PRD #4416 M4).
// Cookie and CSRF only. A save here is checked against the worst repo's form budget.
func (h *Handler) PutMyEnvVar(w http.ResponseWriter, r *http.Request) {
	sc, ok := h.meEnvScope(w, r)
	if !ok {
		return
	}
	h.putRunEnv(w, r, sc)
}

func (h *Handler) putRunEnv(w http.ResponseWriter, r *http.Request, sc runEnvScope) {
	userID := sc.userID
	name := chi.URLParam(r, "name")
	if err := runenv.ValidateName(name); err != nil {
		writeRunEnvRule(w, err)
		return
	}
	// encoding/json replaces invalid UTF-8 with U+FFFD, which would store a different
	// value than the caller sent, so the raw body is checked before it is decoded.
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, runEnvMaxBodyBytes))
	if err != nil {
		httpx.RespondDecodeError(w, err, "invalid request body")
		return
	}
	if !utf8.Valid(raw) {
		httpx.Error(w, http.StatusBadRequest, "the request body is not valid UTF-8")
		return
	}
	var req putRunEnvRequest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		httpx.RespondDecodeError(w, err, "invalid request body")
		return
	}
	// An escaped unpaired UTF-16 surrogate also decodes to U+FFFD; refuse it for the same
	// reason. The walk is valid only on a body that already decoded as JSON.
	if hasLoneSurrogateEscape(raw) {
		httpx.Error(w, http.StatusBadRequest, "the request body contains an unpaired UTF-16 surrogate escape (\\uD800-\\uDFFF)")
		return
	}
	if req.Description != nil {
		if err := runenv.ValidateDescription(*req.Description); err != nil {
			writeRunEnvRule(w, err)
			return
		}
	}
	ctx := r.Context()

	cur, err := sc.liveByName(ctx, h.q, name)
	exists := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		slog.Error("get run env var", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}

	secret := true // a new variable is secret unless the caller says otherwise
	description := ""
	if exists {
		secret, description = cur.Secret, cur.Description
	}
	if req.Secret != nil {
		secret = *req.Secret
	}
	if req.Description != nil {
		description = *req.Description
	}
	if !exists && req.Value == nil {
		writeRunEnvRule(w, &runenv.RuleError{Field: "value", Rule: "a value is required to create a variable"})
		return
	}
	if exists && cur.Secret && !secret && req.Value == nil {
		writeRunEnvRule(w, &runenv.RuleError{Field: "value", Rule: "changing a secret to a plain value needs a new value in the same save: a stored secret is never read back"})
		return
	}

	newVersion := req.Value != nil || (exists && secret != cur.Secret)
	if exists && !newVersion {
		h.putRunEnvDescription(ctx, w, sc, cur, description)
		return
	}

	// A new version: obtain the plaintext, validate it for the TARGET secret flag, seal it
	// before the transaction. A plain-to-secret change reseals the stored value.
	var value []byte
	if req.Value != nil {
		value = []byte(*req.Value)
	} else {
		if h.vault == nil {
			httpx.Error(w, http.StatusInternalServerError, "internal error")
			return
		}
		if runEnvMasterSealed(cur.SealedWith) {
			slog.Error("run env value sealed without AAD", "name", name)
			httpx.Error(w, http.StatusInternalServerError, "internal error")
			return
		}
		oldKind, kindErr := sc.aad(cur.AadVersion, cur.Secret, name, cur.VarID, cur.Rev)
		if kindErr != nil {
			slog.Error("run env aad", "name", name, "error", kindErr)
			httpx.Error(w, http.StatusInternalServerError, "internal error")
			return
		}
		old, openErr := h.vault.Open(userID, oldKind, cur.SealedWith, cur.Ciphertext)
		if openErr != nil {
			if h.writeVaultLocked(w, openErr) {
				return
			}
			slog.Error("open stored run env value", "error", openErr)
			httpx.Error(w, http.StatusInternalServerError, "internal error")
			return
		}
		value = old
	}
	defer wipeBytes(value)
	if err := runenv.ValidateValue(secret, string(value)); err != nil {
		writeRunEnvRule(w, err)
		return
	}
	if h.vault == nil {
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	// The version-2 context binds var_id and rev, so both are fixed before the seal: a new
	// variable mints its id now, a new version of an existing one is cur.Rev+1 (the
	// transaction below refuses to write it unless the live row is still cur).
	newVarID, newRev := uuid.New(), int32(1)
	if exists {
		newVarID, newRev = cur.VarID, cur.Rev+1
	}
	sealKind, err := sc.aad(runenv.AADVersion2, secret, name, newVarID, newRev)
	if err != nil {
		slog.Error("run env aad", "name", name, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	material, err := h.vault.Seal(ctx, userID, sealKind, value, vault.SealForUse)
	if err != nil {
		if h.writeVaultLocked(w, err) {
			return
		}
		slog.Error("seal run env value", "error", err) // carries no plaintext
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}

	var saved runEnvRow
	err = h.withSecretLock(ctx, userID, &material, func(q *store.Queries) error {
		if err := sc.lock(ctx, q); err != nil {
			return err
		}
		live, getErr := sc.liveForUpdate(ctx, q, name)
		switch {
		case exists && getErr != nil, exists && (live.ID != cur.ID || live.Rev != cur.Rev):
			if getErr != nil && !errors.Is(getErr, pgx.ErrNoRows) {
				return getErr
			}
			return errRunEnvChanged
		case !exists && getErr == nil:
			return errRunEnvChanged
		case !exists && !errors.Is(getErr, pgx.ErrNoRows):
			return getErr
		}
		usage, err := sc.usage(ctx, q)
		if err != nil {
			return err
		}
		totals, err := q.GetVaultMaterialTotals(ctx, userID)
		if err != nil {
			return err
		}
		newBytes := int64(len(value))
		// The form budget: the secret value bytes a run registers for masking. A repo scope
		// counts a run of this repo; the user scope counts the worst repo (its own bytes plus
		// the largest per-repo total), since its variables reach every repo's runs.
		// Refuse only a write that would end over the cap AND grow the total, so a store
		// already over the cap can still shrink.
		secretBytes, err := sc.formBudgetUsage(ctx, q)
		if err != nil {
			return err
		}
		checkFormBudget := func(retainOld bool) error {
			var newSecret, oldSecret int64
			if secret {
				newSecret = newBytes
			}
			if exists && live.Secret && !retainOld {
				oldSecret = int64(live.ValueBytes)
			}
			if after := secretBytes - oldSecret + newSecret; after > runenv.MaxClaimSecretBytes && after > secretBytes {
				return &runEnvConflictError{runEnvCodeFormsBudget, fmt.Sprintf("this save would give runs of %s more secret value bytes (%d) than a run can register for masking (%d); delete or shorten a secret, or wait for held versions to expire", sc.reach(), after, runenv.MaxClaimSecretBytes)}
			}
			return nil
		}
		// A description-only save does not bump rev, so one committed between the planning
		// read and this transaction passes the id/rev check: an omitted description keeps
		// the locked row's, not the planning read's.
		description := description
		if exists && req.Description == nil {
			description = live.Description
		}
		params := store.InsertRunEnvVarParams{
			UserID: userID, RepoID: sc.pgRepo(), Name: name, Secret: secret, Description: description,
			Ciphertext: material.Ciphertext, SealedWith: material.SealedWith, ValueBytes: int32(newBytes), //nolint:gosec // G115: bounded to 65536 by ValidateValue.
			VarID: newVarID, Rev: newRev, AadVersion: runenv.AADVersion2,
		}
		if !exists {
			if err := checkFormBudget(false); err != nil {
				return err
			}
			if usage.LiveCount+usage.PendingCount >= runenv.MaxVarsPerScope {
				return &runEnvConflictError{runEnvCodeLimitReached, fmt.Sprintf("%s already has %d variables (disabled ones and ones pending deletion count); delete one first", sc.noun(), runenv.MaxVarsPerScope)}
			}
			if usage.ValueBytes+newBytes > runenv.MaxScopeValueBytes {
				return &runEnvConflictError{runEnvCodeLimitReached, fmt.Sprintf("the variables of %s may hold at most %d bytes of values", sc.noun(), runenv.MaxScopeValueBytes)}
			}
			if err := vault.CheckMaterialHeadroom(totals, 1, int64(len(material.Ciphertext)), int64(len(material.Ciphertext))); err != nil {
				return runEnvHeadroomConflict(runEnvCodeLimitReached, err)
			}
		} else {
			if usage.ValueBytes-int64(live.ValueBytes)+newBytes > runenv.MaxScopeValueBytes {
				return &runEnvConflictError{runEnvCodeLimitReached, fmt.Sprintf("the variables of %s may hold at most %d bytes of values", sc.noun(), runenv.MaxScopeValueBytes)}
			}
			retain := false
			if live.Secret {
				if retain, err = h.receiptHeld(ctx, q, live.VarID, live.Rev); err != nil {
					return err
				}
			}
			if err := checkFormBudget(retain); err != nil {
				return err
			}
			if retain {
				// The previous secret version stays sealed for the runs that hold a receipt
				// for it, inside the per-user history budget and the vault material totals.
				retired, err := q.GetRunEnvRetiredUsage(ctx, userID)
				if err != nil {
					return err
				}
				if retired.RetiredCount+1 > runenv.MaxRetiredVersions || retired.ValueBytes+int64(live.ValueBytes) > runenv.MaxRetiredValueBytes {
					return withHeldByRuns(ctx, q, userID, &runEnvConflictError{runEnvCodeHistoryFull, fmt.Sprintf("this update keeps the previous secret version for runs that still hold it, and the history budget is full (%d of %d versions, %d of %d bytes); disable or delete a variable instead", retired.RetiredCount, runenv.MaxRetiredVersions, retired.ValueBytes, runenv.MaxRetiredValueBytes)})
				}
				if err := vault.CheckMaterialHeadroom(totals, 1, int64(len(material.Ciphertext)), int64(len(material.Ciphertext))); err != nil {
					return withHeldByRuns(ctx, q, userID, runEnvHeadroomConflict(runEnvCodeHistoryFull, err))
				}
				if n, err := q.RetireRunEnvVarVersion(ctx, store.RetireRunEnvVarVersionParams{ID: live.ID, UserID: userID}); err != nil || n != 1 {
					if err == nil {
						err = errRunEnvChanged
					}
					return err
				}
			} else {
				// The old ciphertext is replaced, so only growth counts against the vault totals.
				if err := vault.CheckMaterialHeadroom(totals, 0, int64(len(material.Ciphertext))-int64(len(live.Ciphertext)), int64(len(material.Ciphertext))); err != nil {
					return runEnvHeadroomConflict(runEnvCodeHistoryFull, err)
				}
				if n, err := q.DeleteRunEnvVarVersion(ctx, store.DeleteRunEnvVarVersionParams{ID: live.ID, UserID: userID}); err != nil || n != 1 {
					if err == nil {
						err = errRunEnvChanged
					}
					return err
				}
			}
			params.DisabledAt = live.DisabledAt
		}
		inserted, err := q.InsertRunEnvVar(ctx, params)
		if err != nil {
			return err
		}
		saved = runEnvRow(inserted)
		return nil
	})
	if err != nil {
		h.writeRunEnvTxError(w, err, "write run env var")
		return
	}
	// FenceVaultWrite checked material's epoch under the owner's lock, so the saved row is sealed at it.
	savedEpoch := material.Epoch
	dto := h.runEnvScopeWriteDTO(r.Context(), sc, saved, savedEpoch)
	status := http.StatusOK
	if !exists {
		status = http.StatusCreated
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, status, apitypes.RunEnvWriteDTO{Variable: dto})
}

// putRunEnvDescription is the description-only save: the live row changes in place and
// no new version is written. It needs no vault capacity, so it works while locked.
func (h *Handler) putRunEnvDescription(ctx context.Context, w http.ResponseWriter, sc runEnvScope, cur store.RunEnvVar, description string) {
	userID := sc.userID
	var row runEnvRow
	var epoch int64
	if description != cur.Description {
		var err error
		row, epoch, err = h.mutateLiveRunEnv(ctx, sc, cur.Name, cur, func(q *store.Queries, live store.RunEnvVar) (runEnvRow, error) {
			updated, err := q.UpdateRunEnvVarDescription(ctx, store.UpdateRunEnvVarDescriptionParams{ID: live.ID, UserID: userID, Description: description})
			return runEnvRow(updated), err
		})
		if err != nil {
			h.writeRunEnvTxError(w, err, "update run env description")
			return
		}
	} else {
		// Nothing is written: the response is built from a fresh read of the live row whose
		// ciphertext and vault epoch come from one statement. A row that moved since the
		// planning read is answered as the fresh row, at its own epoch.
		fresh, err := sc.liveByNameWithEpoch(ctx, h.q, cur.Name)
		if errors.Is(err, pgx.ErrNoRows) {
			httpx.Error(w, http.StatusNotFound, "variable not found")
			return
		}
		if err != nil {
			slog.Error("get run env var for description response", "error", err)
			httpx.Error(w, http.StatusInternalServerError, "internal error")
			return
		}
		row = runEnvRow{
			ID: fresh.ID, VarID: fresh.VarID, Name: fresh.Name, Secret: fresh.Secret, Description: fresh.Description,
			Ciphertext: fresh.Ciphertext, SealedWith: fresh.SealedWith, ValueBytes: fresh.ValueBytes, Rev: fresh.Rev,
			DisabledAt: fresh.DisabledAt, PendingDeleteAt: fresh.PendingDeleteAt, CreatedAt: fresh.CreatedAt, UpdatedAt: fresh.UpdatedAt,
			AadVersion: fresh.AadVersion,
		}
		epoch = fresh.VaultEpoch
	}
	dto := h.runEnvScopeWriteDTO(ctx, sc, row, epoch)
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, http.StatusOK, apitypes.RunEnvWriteDTO{Variable: dto})
}

// mutateLiveRunEnv runs a metadata-only change on the live row of a name in a locked
// transaction: the advisory lock, then the users-row fence (without a seal snapshot,
// since no ciphertext is written). expect, when set, is the row the caller planned
// against; a moved row is errRunEnvChanged. A missing row is pgx.ErrNoRows. It also returns the
// vault epoch read under the users-row lock, the epoch the returned row's ciphertext is sealed at.
func (h *Handler) mutateLiveRunEnv(ctx context.Context, sc runEnvScope, name string, expect store.RunEnvVar, fn func(*store.Queries, store.RunEnvVar) (runEnvRow, error)) (runEnvRow, int64, error) {
	var out runEnvRow
	var epoch int64
	userID := sc.userID
	err := h.withSecretLock(ctx, userID, nil, func(q *store.Queries) error {
		state, err := q.LockUserVaultState(ctx, userID)
		if err != nil {
			return err
		}
		epoch = state.VaultEpoch
		if err := sc.lock(ctx, q); err != nil {
			return err
		}
		live, err := sc.liveForUpdate(ctx, q, name)
		if err != nil {
			return err
		}
		if expect.ID != uuid.Nil && (live.ID != expect.ID || live.Rev != expect.Rev) {
			return errRunEnvChanged
		}
		out, err = fn(q, live)
		return err
	})
	return out, epoch, err
}

// SetRepoEnvVarDisabled is POST /api/repos/{id}/env/{name}/disable and .../enable:
// metadata-only on the live version (no new version, no history or vault capacity, no
// unlock needed). Idempotent. Disable applies the name shape only, so a stored name the rules
// now deny can still be switched off; enable applies the full name rule.
func (h *Handler) setRepoEnvVarDisabled(w http.ResponseWriter, r *http.Request, disabled bool) {
	sc, ok := h.repoEnvScope(w, r)
	if !ok {
		return
	}
	h.setRunEnvDisabled(w, r, sc, disabled)
}

func (h *Handler) setRunEnvDisabled(w http.ResponseWriter, r *http.Request, sc runEnvScope, disabled bool) {
	userID := sc.userID
	name := chi.URLParam(r, "name")
	// PRD 4416: disabling must always cut a compromised or newly denied variable
	// off, so it checks only the grammar; enabling keeps the full denylist.
	validate := runenv.ValidateName
	if disabled {
		validate = runenv.ValidateNameShape
	}
	if err := validate(name); err != nil {
		writeRunEnvRule(w, err)
		return
	}
	row, epoch, err := h.mutateLiveRunEnv(r.Context(), sc, name, store.RunEnvVar{}, func(q *store.Queries, live store.RunEnvVar) (runEnvRow, error) {
		updated, err := q.SetRunEnvVarDisabled(r.Context(), store.SetRunEnvVarDisabledParams{ID: live.ID, UserID: userID, Disabled: disabled})
		return runEnvRow(updated), err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.Error(w, http.StatusNotFound, "variable not found")
		return
	}
	if err != nil {
		h.writeRunEnvTxError(w, err, "disable run env var")
		return
	}
	dto := h.runEnvScopeWriteDTO(r.Context(), sc, row, epoch)
	w.Header().Set("Cache-Control", "no-store")
	httpx.JSON(w, http.StatusOK, apitypes.RunEnvWriteDTO{Variable: dto})
}

// DisableRepoEnvVar is POST /api/repos/{id}/env/{name}/disable.
func (h *Handler) DisableRepoEnvVar(w http.ResponseWriter, r *http.Request) {
	h.setRepoEnvVarDisabled(w, r, true)
}

// EnableRepoEnvVar is POST /api/repos/{id}/env/{name}/enable.
func (h *Handler) EnableRepoEnvVar(w http.ResponseWriter, r *http.Request) {
	h.setRepoEnvVarDisabled(w, r, false)
}

// DisableMyEnvVar is POST /api/me/env/{name}/disable (PRD #4416 M4), the user-scope twin.
func (h *Handler) DisableMyEnvVar(w http.ResponseWriter, r *http.Request) {
	sc, ok := h.meEnvScope(w, r)
	if !ok {
		return
	}
	h.setRunEnvDisabled(w, r, sc, true)
}

// EnableMyEnvVar is POST /api/me/env/{name}/enable, the user-scope twin.
func (h *Handler) EnableMyEnvVar(w http.ResponseWriter, r *http.Request) {
	sc, ok := h.meEnvScope(w, r)
	if !ok {
		return
	}
	h.setRunEnvDisabled(w, r, sc, false)
}

// DeleteRepoEnvVar is DELETE /api/repos/{id}/env/{name}. A variable no run holds a
// receipt for is dropped at once (200). A secret some run holds a receipt for is kept
// sealed as pending deletion so that run can still mask it (202); its name is free
// again, it still counts toward the per-scope limit, and it is never refused for a
// budget reason. Neither answer revokes the credential at its provider.
func (h *Handler) DeleteRepoEnvVar(w http.ResponseWriter, r *http.Request) {
	// The answer names a state about retained secret history; no cache keeps it.
	w.Header().Set("Cache-Control", "no-store")
	sc, ok := h.repoEnvScope(w, r)
	if !ok {
		return
	}
	h.deleteRunEnv(w, r, sc)
}

// DeleteMyEnvVar is DELETE /api/me/env/{name} (PRD #4416 M4), the user-scope twin.
func (h *Handler) DeleteMyEnvVar(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	sc, ok := h.meEnvScope(w, r)
	if !ok {
		return
	}
	h.deleteRunEnv(w, r, sc)
}

func (h *Handler) deleteRunEnv(w http.ResponseWriter, r *http.Request, sc runEnvScope) {
	userID := sc.userID
	name := chi.URLParam(r, "name")
	// PRD 4416: delete, like disable, must work for a name denied after it was saved.
	if err := runenv.ValidateNameShape(name); err != nil {
		writeRunEnvRule(w, err)
		return
	}
	state := apitypes.RunEnvStateDisabled // overwritten below
	_, _, err := h.mutateLiveRunEnv(r.Context(), sc, name, store.RunEnvVar{}, func(q *store.Queries, live store.RunEnvVar) (runEnvRow, error) {
		retain := false
		if live.Secret {
			var err error
			if retain, err = h.receiptHeld(r.Context(), q, live.VarID, live.Rev); err != nil {
				return runEnvRow{}, err
			}
		}
		if retain {
			if n, err := q.MarkRunEnvVarPendingDeletion(r.Context(), store.MarkRunEnvVarPendingDeletionParams{ID: live.ID, UserID: userID}); err != nil || n != 1 {
				if err == nil {
					err = errRunEnvChanged
				}
				return runEnvRow{}, err
			}
			state = apitypes.RunEnvStatePendingDeletion
			return runEnvRow{}, nil
		}
		if n, err := q.DeleteRunEnvVarVersion(r.Context(), store.DeleteRunEnvVarVersionParams{ID: live.ID, UserID: userID}); err != nil || n != 1 {
			if err == nil {
				err = errRunEnvChanged
			}
			return runEnvRow{}, err
		}
		state = "deleted"
		return runEnvRow{}, nil
	})
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.Error(w, http.StatusNotFound, "variable not found")
		return
	}
	if err != nil {
		h.writeRunEnvTxError(w, err, "delete run env var")
		return
	}
	status := http.StatusOK
	if state == apitypes.RunEnvStatePendingDeletion {
		status = http.StatusAccepted
	}
	httpx.JSON(w, status, apitypes.RunEnvDeleteDTO{State: state})
}

// envVarCountsForUser maps each of the user's repos to its live variable count for the
// repo DTO. Enrichment: a store failure logs and leaves the counts at zero.
func (h *Handler) envVarCountsForUser(ctx context.Context, userID uuid.UUID, logPrefix string) map[uuid.UUID]int {
	out := map[uuid.UUID]int{}
	rows, err := h.q.ListRunEnvVarCountsForUser(ctx, userID)
	if err != nil {
		slog.Warn(logPrefix+": env var counts", "error", err)
		return out
	}
	for _, r := range rows {
		out[r.RepoID] = int(r.VarCount)
	}
	return out
}

// envVarCountForRepo is the single-repo form for responses that carry one RepoDTO.
func (h *Handler) envVarCountForRepo(ctx context.Context, userID, repoID uuid.UUID) int {
	n, err := h.q.CountRunEnvVarsForRepo(ctx, store.CountRunEnvVarsForRepoParams{UserID: userID, RepoID: repoPG(repoID)})
	if err != nil {
		slog.Warn("repo response: env var count", "error", err)
		return 0
	}
	return int(n)
}
