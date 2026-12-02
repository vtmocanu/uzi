package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/httpx"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/pgerror"
	"github.com/vtmocanu/uzi/api/internal/privcheck"
	"github.com/vtmocanu/uzi/api/internal/provisionsvc"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// ── DTOs ────────────────────────────────────────────────────────────────────

type connectionDTO struct {
	ID             string `json:"id"`
	ForgeType      string `json:"forge_type"`
	BaseURL        string `json:"base_url"`
	BotUsername    string `json:"bot_username"`
	BotForgeUserID int64  `json:"bot_forge_user_id"`
	// HumanUsername is the owning user's own forge account, used for autopilot
	// attribution (PRD #19 M3). Null until the user declares it; distinct from the
	// bot identity above.
	HumanUsername  *string    `json:"human_username"`
	CreatedAt      time.Time  `json:"created_at"`
	LastVerifiedAt *time.Time `json:"last_verified_at"`
	// Privilege surfacing (PRD #5). A null status means never checked (the boot
	// sweep back-fills it); the report carries the token + per-repo findings the
	// UI expands and badges. checked_at is when the report was stamped.
	PrivilegeStatus    *string           `json:"privilege_status"`
	PrivilegeCheckedAt *time.Time        `json:"privilege_checked_at"`
	PrivilegeReport    *privcheck.Report `json:"privilege_report"`
}

func connToDTO(c store.ForgeConnection) connectionDTO {
	dto := connectionDTO{
		ID:             c.ID.String(),
		ForgeType:      c.ForgeType,
		BaseURL:        c.BaseUrl,
		BotUsername:    c.BotUsername,
		BotForgeUserID: c.BotForgeUserID,
		CreatedAt:      c.CreatedAt.Time,
	}
	if c.HumanUsername.Valid {
		s := c.HumanUsername.String
		dto.HumanUsername = &s
	}
	if c.LastVerifiedAt.Valid {
		t := c.LastVerifiedAt.Time
		dto.LastVerifiedAt = &t
	}
	if c.PrivilegeStatus.Valid {
		s := c.PrivilegeStatus.String
		dto.PrivilegeStatus = &s
	}
	if c.PrivilegeCheckedAt.Valid {
		t := c.PrivilegeCheckedAt.Time
		dto.PrivilegeCheckedAt = &t
	}
	dto.PrivilegeReport = parsePrivilegeReport(c.PrivilegeReport, c.ID)
	return dto
}

// parsePrivilegeReport unmarshals a connection's stored privilege_report jsonb into
// a *privcheck.Report, or nil when the column is empty or fails to unmarshal (a
// pre-#65 blob holding "role" as a number). Shared by connToDTO's report surfacing
// and M9's guardrail_blocked / admin blocked-repos computations so all three read the
// blob exactly one way.
func parsePrivilegeReport(raw []byte, connID uuid.UUID) *privcheck.Report {
	if len(raw) == 0 {
		return nil
	}
	var rep privcheck.Report
	if err := json.Unmarshal(raw, &rep); err != nil {
		// D7: rows written before PRD #65 hold "role" as a number, which no longer
		// unmarshals against the Role string field. The report blanks until the next
		// privilege sweep (UZI_PRIVILEGE_CHECK_INTERVAL, default 24h) re-stamps it in
		// the new shape. This log is deliberate — the pre-#65 code discarded the
		// error, which would hide a real corruption behind the same silent blank as
		// this expected one-time migration miss.
		slog.Warn("forge connection privilege report failed to unmarshal; blanking until the next privilege sweep re-stamps it",
			"connection", connID, "error", err)
		return nil
	}
	return &rep
}

// guardrailBlockedForRepo computes the authoritative "would a run be refused on this
// repo right now" from its OWNING connection's STORED privilege_report (PRD #66 M9,
// D8). It applies the admin per-repo override via the SINGLE shared
// privcheck.DowngradeOverridden — the same primitive the live gates use — so the web
// never re-derives the waivable set. A nil report (connection never swept, or
// UZI_PRIVILEGE_CHECK_INTERVAL=0) yields false, which is "unknown, not safe": the
// enable/run gates still fail closed live (M4-M6), and the admin blocked-repos list
// surfaces the unknown explicitly (R1).
func guardrailBlockedForRepo(rep *privcheck.Report, repoID string, overridden bool) bool {
	if rep == nil {
		return false
	}
	for _, rr := range rep.Repos {
		if rr.RepoID == repoID {
			return privcheck.RepoReport{Findings: privcheck.DowngradeOverridden(rr.Findings, overridden)}.Blocks()
		}
	}
	return false
}

// syncHealthForLink maps a github_project_links row to the caller-scoped sync-health
// DTO (PRD #576 M2), mirroring the pure guardrailBlockedForRepo seam so the badge
// state is offline-unit-testable. It is called ONLY for a repo that actually has a
// link row, so Linked is always true; Healthy is "the last sync recorded no error"
// (last_error IS NULL/empty). LastError/LastSyncedAt copy through from the pgtype
// fields when present. No forge call — purely the stored row.
func syncHealthForLink(link store.GithubProjectLink) *apitypes.RepoProjectSyncHealth {
	h := &apitypes.RepoProjectSyncHealth{Linked: true}
	if link.LastError.Valid && link.LastError.String != "" {
		msg := link.LastError.String
		h.LastError = &msg
	} else {
		h.Healthy = true
	}
	if link.LastSyncedAt.Valid {
		ts := link.LastSyncedAt.Time
		h.LastSyncedAt = &ts
	}
	return h
}

// capsOrEmpty normalizes a repo/run capability slice to a non-nil empty slice so the
// DTO marshals `[]` rather than `null` when the column holds the empty set. The column
// is NOT NULL DEFAULT '{}', but pgx can hand back a nil slice for a zero-length array,
// and the web/CLI want a stable array shape.
func capsOrEmpty(caps []string) []string {
	if caps == nil {
		return []string{}
	}
	return caps
}

// repoDTO (apitypes.RepoDTO) moved to the stdlib-only apitypes leaf (PRD #64 M1);
// repoToDTO stays here as the store→DTO mapper.
func repoToDTO(r store.Repo) apitypes.RepoDTO {
	dto := apitypes.RepoDTO{
		ID:                                r.ID.String(),
		ConnectionID:                      r.ConnectionID.String(),
		ForgeProjectID:                    r.ForgeProjectID,
		PathWithNamespace:                 r.PathWithNamespace,
		WebURL:                            r.WebUrl,
		Enabled:                           r.Enabled,
		RepoSkillsEnabled:                 r.RepoSkillsEnabled,
		RepoClaudemdEnabled:               r.RepoClaudemdEnabled,
		RepoDevboxOptIn:                   r.RepoDevboxOptIn,
		CrossCheckRepoInstructionsEnabled: r.CrossCheckRepoInstructionsEnabled,
		// PRD #686 D1: the per-repo self-improve dogfooding capability (folds the
		// owner's improve_uzi backlog + selects the uzi worker directive). Default false.
		RepoFoldImproveUziBacklog: r.FoldImproveUziBacklog,
		// PRD #84 M2: the static per-repo capability hint. Filter-ed at the write path,
		// so what the DTO surfaces is always a vocabulary-legal set. Normalized to a
		// non-nil empty slice ([] over null) so the JSON shape is stable for the web.
		RequiredCapabilities:        capsOrEmpty(r.RequiredCapabilities),
		IgnoredInferredCapabilities: capsOrEmpty(r.IgnoredInferredCapabilities),
	}
	if r.CodeCrossCheckGuidance.Valid {
		dto.CodeCrossCheckGuidance = &r.CodeCrossCheckGuidance.String
	}
	if r.DefaultBranch.Valid {
		dto.DefaultBranch = &r.DefaultBranch.String
	}
	if r.AgentSourceDefault.Valid {
		dto.AgentSourceDefault = &r.AgentSourceDefault.String
	}
	// #66 M8 (D8): expose the admin per-repo override metadata when active. The
	// reason NULL is the discriminator — a non-NULL reason means the override is on.
	// Display-only surfacing for M9's badge; no findings downgrade happens here.
	if r.GuardrailOverrideReason.Valid {
		ov := &apitypes.GuardrailOverrideDTO{Reason: r.GuardrailOverrideReason.String}
		if r.GuardrailOverrideBy.Valid {
			ov.By = uuid.UUID(r.GuardrailOverrideBy.Bytes).String()
		}
		if r.GuardrailOverrideAt.Valid {
			ov.At = r.GuardrailOverrideAt.Time
		}
		dto.GuardrailOverride = ov
	}
	if r.IssueTrackerConnectionID.Valid {
		link := &apitypes.RepoIssueTrackerLinkDTO{
			ConnectionID:     uuid.UUID(r.IssueTrackerConnectionID.Bytes).String(),
			ProjectID:        r.IssueTrackerProjectID.String,
			ProjectShortName: r.IssueTrackerProjectShort.String,
			TagID:            r.EligibilityTagID.String,
			TagName:          r.EligibilityTagName.String,
		}
		if r.IssueTrackerLinkedAt.Valid {
			link.LinkedAt = r.IssueTrackerLinkedAt.Time
		}
		dto.IssueTrackerLink = link
	}
	// IssueTrackerLinkable is not set here: whether a link can succeed depends on the
	// operator's allowlist and the user's connections, which the user-facing handlers
	// resolve once per request through linkableFor.
	return dto
}

// linkableFor reports whether the link control should be offered for a repo: it is
// never-enabled, not already linked, and a link could succeed (offered, from
// issueTrackerLinkOffered). Advisory only; the link service still decides (PRD #4173 M6
// follow-up, issue #27).
func linkableFor(r store.Repo, offered bool) bool {
	return awaitingLink(r) && offered
}

// awaitingLink reports whether a repo could take a link at all: never enabled and not
// yet linked. It is the part of linkableFor that needs no query.
func awaitingLink(r store.Repo) bool {
	return r.AwaitingFirstEnable && !r.IssueTrackerConnectionID.Valid
}

// issueTrackerLinkOffered reports whether linking is possible at all for this user: the
// operator configured an issue tracker base URL allowlist, or the user already holds a
// connection. A store error logs and reads as not offered, so the control stays hidden
// rather than promising a link that may be refused (PRD #4173 M6 follow-up, issue #27).
func (h *Handler) issueTrackerLinkOffered(ctx context.Context, userID uuid.UUID) bool {
	if len(h.cfg.IssueTrackerAllowedBaseURLs) > 0 {
		return true
	}
	conns, err := h.q.ListIssueTrackerConnectionsByUser(ctx, userID)
	if err != nil {
		slog.Warn("issue tracker link offer: list connections", "error", err)
		return false
	}
	return len(conns) > 0
}

// repoDTOForUser is repoToDTO plus the user-facing issue_tracker_linkable flag, for the
// handlers that answer with one repo. It runs setLinkable over that one repo, so the
// rule lives in one place.
func (h *Handler) repoDTOForUser(ctx context.Context, userID uuid.UUID, r store.Repo) apitypes.RepoDTO {
	dtos := []apitypes.RepoDTO{repoToDTO(r)}
	h.setLinkable(ctx, userID, []store.Repo{r}, dtos)
	return dtos[0]
}

// setLinkable fills IssueTrackerLinkable on the DTOs of repos, asking
// issueTrackerLinkOffered at most once and only if some repo could be linkable.
func (h *Handler) setLinkable(ctx context.Context, userID uuid.UUID, repos []store.Repo, dtos []apitypes.RepoDTO) {
	offered, asked := false, false
	for i, rp := range repos {
		if !awaitingLink(rp) {
			continue
		}
		if !asked {
			offered, asked = h.issueTrackerLinkOffered(ctx, userID), true
		}
		dtos[i].IssueTrackerLinkable = linkableFor(rp, offered)
	}
}

// ── Config ──────────────────────────────────────────────────────────────────

// ForgeConfig exposes the values the connect UI needs to offer only valid
// choices: the SSRF allowlist of base URLs and the supported forge types. It is
// read-only and reveals nothing secret (the allowlist is operator-set config).
func (h *Handler) ForgeConfig(w http.ResponseWriter, r *http.Request) {
	httpx.JSON(w, http.StatusOK, map[string]any{
		"allowed_base_urls": h.cfg.ForgeAllowedBaseURLs,
		"forge_types":       forge.SupportedTypes(),
	})
}

// ── Connections ─────────────────────────────────────────────────────────────

type createConnectionRequest struct {
	ForgeType string `json:"forge_type"`
	BaseURL   string `json:"base_url"`
	Token     string `json:"token"`
	// Replace is the explicit opt-in to rotate an EXISTING connection's credential.
	// Without it, a create that targets a (user, forge_type, base_url) already
	// connected is refused with 409 rather than silently overwriting the stored
	// token and bot identity. The Settings form reads as "add a repo", so a user
	// re-submitting the same host would otherwise destroy the credential they
	// already had. A plain bool, so absence means "do not replace".
	Replace bool `json:"replace"`
}

// CreateConnection connects (or reconnects/rotates) a bot PAT. It validates the
// base URL against the SSRF allowlist, verifies the token against the forge to
// capture the bot identity, then stores the PAT encrypted at rest. The token is
// never echoed back.
func (h *Handler) CreateConnection(w http.ResponseWriter, r *http.Request) {
	appRoute := strings.HasSuffix(r.URL.Path, "/github-app")
	if appRoute {
		w.Header().Set("Cache-Control", "no-store")
	}
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}

	var req createConnectionRequest
	var decodeErr error
	if appRoute {
		decodeErr = httpx.DecodeJSONStrict(r, &req)
	} else {
		decodeErr = httpx.DecodeJSON(r, &req)
	}
	if decodeErr != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}

	// App key envelopes must never fall through another forge PAT transport.
	if !appRoute && forge.IsGitHubAppCredential(req.Token) {
		w.Header().Set("Cache-Control", "no-store")
		httpx.Error(w, http.StatusBadRequest, "use GitHub App connection endpoint")
		return
	}
	if appRoute && (req.ForgeType != string(forge.TypeGitHub) || !forge.IsGitHubAppCredential(req.Token)) {
		httpx.Error(w, http.StatusBadRequest, "a GitHub App connection is required")
		return
	}

	// A create that targets an already-connected (user, forge_type, base_url) must
	// not silently rotate that connection's credential. The Settings form reads as
	// "add a repo", so a user re-submitting the same host would otherwise destroy
	// the token and bot identity they already had. Refuse with 409 and name the
	// existing connection, so the caller can either enable a repo on it (the thing
	// they probably meant) or re-submit with replace=true to rotate it deliberately.
	//
	// The refusal is the store's create-only insert, not a read followed by an
	// upsert. ON CONFLICT DO NOTHING makes it atomic, so two concurrent creates
	// cannot both pass a lookup and have the second overwrite the first. The cost is
	// that a duplicate now pays the token verification before the conflict is
	// detected, where a pre-flight lookup could have refused it for free; the
	// atomicity is worth more than the saved round trip, and the create-only path
	// shares validateConnection with the upsert path so the two cannot drift.
	//
	// h.q == nil is the validation-only test seam (issue #223): there is no store to
	// be atomic against, and validation is all those tests reach.
	prov := h.provisioner()
	if req.Replace || h.q == nil {
		conn, err := prov.ConnectForge(r.Context(), user.ID, req.ForgeType, req.BaseURL, req.Token)
		if err != nil {
			writeConnectError(w, err)
			return
		}
		httpx.JSON(w, http.StatusCreated, map[string]any{"connection": connToDTO(conn)})
		return
	}
	conn, created, err := prov.ConnectForgeCreateOnly(r.Context(), user.ID, req.ForgeType, req.BaseURL, req.Token)
	if err != nil {
		writeConnectError(w, err)
		return
	}
	if !created {
		httpx.JSON(w, http.StatusConflict, map[string]any{
			"error":         "a connection to this forge already exists; enable a repository on it, or resend with replace=true to rotate its credential",
			"code":          "forge_connection_exists",
			"connection_id": conn.ID.String(),
		})
		return
	}
	httpx.JSON(w, http.StatusCreated, map[string]any{"connection": connToDTO(conn)})
}

// writeConnectError maps a connect failure to its wire response: the
// over-privileged 422 carries the violations the form renders, everything else
// goes through the shared provisioning mapping.
func writeConnectError(w http.ResponseWriter, err error) {
	var pe *provisionsvc.Error
	if errors.As(err, &pe) && pe.Kind == provisionsvc.KindOverPrivileged {
		httpx.JSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error":      pe.Message,
			"violations": pe.Violations,
		})
		return
	}
	writeProvisionError(w, err)
}

// ListConnections returns the current user's forge connections.
func (h *Handler) ListConnections(w http.ResponseWriter, r *http.Request) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	conns, err := h.q.ListForgeConnectionsByUser(r.Context(), user.ID)
	if err != nil {
		slog.Error("list connections", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	out := make([]connectionDTO, 0, len(conns))
	for _, c := range conns {
		out = append(out, connToDTO(c))
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"connections": out})
}

// VerifyConnection re-checks a stored connection's token against the forge and
// stamps last_verified_at on success.
func (h *Handler) VerifyConnection(w http.ResponseWriter, r *http.Request) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	id, ok := httpx.PathUUID(w, r, "id", "connection")
	if !ok {
		return
	}
	conn, err := h.q.GetForgeConnectionForUser(r.Context(), store.GetForgeConnectionForUserParams{ID: id, UserID: user.ID})
	if err != nil {
		httpx.Error(w, http.StatusNotFound, "connection not found")
		return
	}
	f, err := h.svc.ForgeForConnection(conn.ForgeType, conn.BaseUrl, conn.TokenCiphertext)
	if err != nil {
		slog.Error("build forge for connection", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	var ch forge.CodeHost = f
	if _, err := ch.VerifyToken(r.Context()); err != nil {
		httpx.Error(w, http.StatusBadGateway, "token verification failed: "+err.Error())
		return
	}
	updated, err := h.q.TouchForgeConnectionVerified(r.Context(), store.TouchForgeConnectionVerifiedParams{ID: id, UserID: user.ID})
	if err != nil {
		slog.Error("touch connection verified", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"connection": connToDTO(updated)})
}

type updateConnectionRequest struct {
	HumanUsername string `json:"human_username"`
}

// maxHumanUsernameLen bounds the self-declared username; GitLab usernames top out
// well under this, so it only fences off absurd input written to a TEXT column.
const maxHumanUsernameLen = 255

const (
	// usernameNotFoundWarning is surfaced when the forge has no such account. The
	// value is still saved (verified-or-warned, PRD #19 Decision 3) — a warning,
	// not a hard reject, because a user may connect before their account is visible
	// to the bot, and hard-failing would be worse than a stored typo.
	usernameNotFoundWarning = "Saved, but no forge account with this username was found — double-check it matches your own forge username."
	// usernameUnverifiedWarning is surfaced when the lookup itself fails (forge
	// unreachable, rate-limited). The save is not blocked on our ability to verify.
	usernameUnverifiedWarning = "Saved, but the username could not be verified against the forge right now."
)

// UpdateConnection edits a connection's mutable fields — today only
// human_username, the owning user's own forge account used for autopilot
// attribution (PRD #19 M3). Saving is verified-or-warned: a value that does not
// resolve to a forge user is still stored, with a warning, never hard-rejected
// (Decision 3 — identity is self-declared). A value another uzi user has already
// mapped on the same host IS hard-rejected (409) by the partial unique index. An
// empty value clears the mapping (and skips the forge round-trip).
func (h *Handler) UpdateConnection(w http.ResponseWriter, r *http.Request) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	id, ok := httpx.PathUUID(w, r, "id", "connection")
	if !ok {
		return
	}
	var req updateConnectionRequest
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	username := strings.TrimSpace(req.HumanUsername)
	if utf8.RuneCountInString(username) > maxHumanUsernameLen {
		httpx.Error(w, http.StatusBadRequest, "username is too long")
		return
	}

	conn, err := h.q.GetForgeConnectionForUser(r.Context(), store.GetForgeConnectionForUserParams{ID: id, UserID: user.ID})
	if err != nil {
		httpx.Error(w, http.StatusNotFound, "connection not found")
		return
	}

	// Best-effort verify BEFORE the write so the warning describes exactly the
	// value we are about to store. Skip the round-trip entirely when clearing.
	var warning string
	if username != "" {
		f, ferr := h.svc.ForgeForConnection(conn.ForgeType, conn.BaseUrl, conn.TokenCiphertext)
		if ferr != nil {
			slog.Error("build forge for connection", "error", ferr)
			warning = usernameUnverifiedWarning
		} else {
			var ch forge.CodeHost = f
			warning = humanUsernameWarning(r.Context(), ch, username)
		}
	}

	updated, err := h.q.SetForgeConnectionHumanUsername(r.Context(), store.SetForgeConnectionHumanUsernameParams{
		ID:            id,
		UserID:        user.ID,
		HumanUsername: pgconv.TextOrNull(username),
	})
	if err != nil {
		if isUniqueViolation(err) {
			httpx.Error(w, http.StatusConflict, "that forge username is already mapped by another user on this host")
			return
		}
		if errors.Is(err, pgx.ErrNoRows) {
			// The connection was deleted between the read above and this write.
			httpx.Error(w, http.StatusNotFound, "connection not found")
			return
		}
		slog.Error("set connection human username", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}

	resp := map[string]any{"connection": connToDTO(updated)}
	if warning != "" {
		resp["warning"] = warning
	}
	httpx.JSON(w, http.StatusOK, resp)
}

// humanUsernameWarning best-effort confirms username resolves to a forge account.
// It returns "" when the user exists, and a warning string when the forge says no
// such user or the lookup itself fails — a forge blip must never block the save
// (PRD #19 Decision 3, verified-or-warned).
func humanUsernameWarning(ctx context.Context, f forge.CodeHost, username string) string {
	exists, err := f.UserExists(ctx, username)
	if err != nil {
		return usernameUnverifiedWarning
	}
	if !exists {
		return usernameNotFoundWarning
	}
	return ""
}

// PrivilegeCheck runs the full PAT least-privilege report for a connection
// (token + every enabled repo), persists it, and returns it. Owner-only, behind
// the per-user forge rate limiter (it is the heaviest forge-proxying route: two
// token-level calls — VerifyToken + TokenInfo — plus two per enabled repo). It
// never blocks — the report surfaces findings, the badge reflects them, and the
// user acts.
func (h *Handler) PrivilegeCheck(w http.ResponseWriter, r *http.Request) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	id, ok := httpx.PathUUID(w, r, "id", "connection")
	if !ok {
		return
	}
	conn, err := h.q.GetForgeConnectionForUser(r.Context(), store.GetForgeConnectionForUserParams{ID: id, UserID: user.ID})
	if err != nil {
		httpx.Error(w, http.StatusNotFound, "connection not found")
		return
	}
	report, err := h.pcheck.CheckConnection(r.Context(), conn)
	if err != nil {
		slog.Error("privilege check", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"report": report})
}

// DeleteConnection removes a connection (cascading its repos, board columns, and
// cached issues via FK).
func (h *Handler) DeleteConnection(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), evalRemovalBudget)
	defer cancel()
	r = r.WithContext(ctx)
	user, ok := mw.UserFromContext(ctx)
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	id, ok := httpx.PathUUID(w, r, "id", "connection")
	if !ok {
		return
	}
	// PRD #1867 M2: the connection delete cascades its repos and their runs, so a failed
	// run's live salvage row (live_run_id ON DELETE RESTRICT while its salvage copy is being
	// made or exists on the forge) would otherwise error mid-cascade. Refuse with a 409
	// naming the salvage refs and pending runs instead. Owner-scoped: a foreign id counts
	// nothing and 404s below.
	salvage, err := h.q.CountLiveSalvageForConnection(r.Context(), store.CountLiveSalvageForConnectionParams{ConnectionID: id, UserID: user.ID})
	if err != nil {
		if writeEvalRemovalTimeout(w, ctx, err) {
			return
		}
		slog.Error("count salvage refs for connection delete", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	if salvage > 0 {
		h.writeConnectionSalvageConflict(r.Context(), w, id, user.ID, salvage)
		return
	}
	// Issue #2545: a failed run's held-work publication keeps live_run_id (ON DELETE RESTRICT)
	// while its refs/uzi-held ref may exist on the forge, and deleting the connection would also
	// destroy the credential the retention delete needs. Refuse with a 409 naming the held refs.
	held, err := h.q.CountLiveHeldPublicationsForConnection(r.Context(), store.CountLiveHeldPublicationsForConnectionParams{ConnectionID: id, UserID: user.ID})
	if err != nil {
		if writeEvalRemovalTimeout(w, ctx, err) {
			return
		}
		slog.Error("count held refs for connection delete", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	if held > 0 {
		h.writeConnectionHeldConflict(r.Context(), w, id, user.ID, held)
		return
	}
	// Issue #4007: a pointer-bearing terminal preservation keeps refs/uzi-terminal/<run-id> on the
	// forge and needs the connection's credential to retire it. Refuse with a 409 naming the refs.
	terminal, err := h.q.CountLiveTerminalPreservationsForConnection(r.Context(), store.CountLiveTerminalPreservationsForConnectionParams{ConnectionID: id, UserID: user.ID})
	if err != nil {
		if writeEvalRemovalTimeout(w, ctx, err) {
			return
		}
		slog.Error("count terminal refs for connection delete", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	if terminal > 0 {
		h.writeConnectionTerminalConflict(r.Context(), w, id, user.ID, terminal)
		return
	}
	prerequisites, err := h.q.CountLivePrerequisiteClosuresForConnection(r.Context(), store.CountLivePrerequisiteClosuresForConnectionParams{ConnectionID: id, UserID: user.ID})
	if err != nil {
		if writeEvalRemovalTimeout(w, ctx, err) {
			return
		}
		slog.Error("count prerequisite closures for connection delete", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	if prerequisites > 0 {
		writePrerequisiteConflict(w, prerequisites)
		return
	}
	rows, err := h.withEvalRemovalFence(r.Context(), user.ID, func(q *store.Queries) (int64, error) {
		held, err := q.ListHeldEvalPublicationsForConnection(r.Context(), store.ListHeldEvalPublicationsForConnectionParams{
			ConnectionID: id, OwnerUserID: user.ID,
		})
		if err != nil {
			return 0, err
		}
		if len(held) > 0 {
			var refs []string
			for _, publication := range held {
				refs = append(refs, publication.ID.String()+" ("+publication.SourceRef+")")
			}
			return 0, evalPublicationRemovalConflict{refs: refs, connectionBlockingCount: held[0].TotalBlockingCount}
		}
		return q.DeleteForgeConnectionForUser(r.Context(), store.DeleteForgeConnectionForUserParams{ID: id, UserID: user.ID})
	})
	if err != nil {
		if writeEvalRemovalTimeout(w, ctx, err) {
			return
		}
		if writeEvalPublicationRemovalConflict(w, err) {
			return
		}
		// A sweep recorded a salvage row between the count above and this delete: the
		// RESTRICT FK refused the cascade. Same 409 as the guard, never a 500.
		if isSalvageRestrict(err) {
			h.writeConnectionSalvageConflict(r.Context(), w, id, user.ID, -1)
			return
		}
		// Same race for a held publication recorded between its count and this delete.
		if isHeldRestrict(err) {
			h.writeConnectionHeldConflict(r.Context(), w, id, user.ID, -1)
			return
		}
		// Same race for a terminal preservation recorded between its count and this delete.
		if isTerminalRestrict(err) {
			h.writeConnectionTerminalConflict(r.Context(), w, id, user.ID, -1)
			return
		}
		if isPrerequisiteRestrict(err) {
			count, countErr := h.q.CountLivePrerequisiteClosuresForConnection(r.Context(), store.CountLivePrerequisiteClosuresForConnectionParams{ConnectionID: id, UserID: user.ID})
			if countErr != nil {
				slog.Error("recount prerequisite closures for connection delete", "error", countErr)
			}
			writePrerequisiteConflict(w, count)
			return
		}
		slog.Error("delete connection", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	if rows == 0 {
		httpx.Error(w, http.StatusNotFound, "connection not found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ListProjects fetches the bot's live membership list from the forge and upserts
// each project as a repo row (enabled=false) so it is addressable, then returns
// the repos with their current enabled state.
func (h *Handler) ListProjects(w http.ResponseWriter, r *http.Request) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	id, ok := httpx.PathUUID(w, r, "id", "connection")
	if !ok {
		return
	}
	conn, err := h.provisioner().DiscoverRepos(r.Context(), user.ID, id)
	if err != nil {
		writeProvisionError(w, err)
		return
	}
	repos, err := h.q.ListReposByConnectionForUser(r.Context(), store.ListReposByConnectionForUserParams{ConnectionID: conn.ID, UserID: user.ID})
	if err != nil {
		slog.Error("list repos", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	out := make([]apitypes.RepoDTO, 0, len(repos))
	repoIDs := make([]uuid.UUID, len(repos))
	for i, rp := range repos {
		repoIDs[i] = rp.ID
	}
	pipelines, err := h.defaultBranchPipelines(r.Context(), repoIDs)
	if err != nil {
		// Non-fatal: badges are enrichment, not the payload. Render without them.
		slog.Warn("list projects: default-branch pipelines", "error", err)
	}
	// The badge STATE (PRD #66 M9) comes from this connection's stored report, run
	// through the single shared downgrade — parsed once for the whole page.
	report := parsePrivilegeReport(conn.PrivilegeReport, conn.ID)
	allowSet, blockedSet := h.dockerFlagsForRepos(r.Context(), user.ID, "list projects")
	// PRD #576 M2: batch-load each repo's GitHub Projects v2 sync-health once per
	// request and map it caller-scoped, alongside the docker/guardrail enrichments.
	// A store error degrades gracefully (empty map → field stays nil), never failing
	// the whole list, matching the docker-allowlist direction.
	syncLinks := syncLinksForRepos(r.Context(), h.q, repoIDs, "list projects")
	envCounts := h.envVarCountsForUser(r.Context(), user.ID, "list projects")
	// PRD #1432: the member's latest override-request per repo, so a not-yet-enabled
	// blocked repo can surface what they already asked for. Non-fatal on error — this
	// is enrichment like GuardrailBlocked, so a store failure logs and leaves the map
	// empty (the field stays nil) rather than failing the whole list.
	reqMap := map[uuid.UUID]store.GuardrailOverrideRequest{}
	if reqs, err := h.q.ListGuardrailOverrideRequestsForUser(r.Context(), user.ID); err != nil {
		slog.Warn("list projects: override requests", "error", err)
	} else {
		for _, req := range reqs {
			reqMap[req.RepoID] = req
		}
	}
	for _, rp := range repos {
		d := repoToDTO(rp)
		d.EnvVarCount = envCounts[rp.ID]
		d.Pipeline = pipelines[rp.ID]
		d.GuardrailBlocked = guardrailBlockedForRepo(report, rp.ID.String(), rp.GuardrailOverrideReason.Valid)
		d.DockerAllowlisted = allowSet[rp.ID]
		d.DockerBlocked = blockedSet[rp.ID]
		if link, ok := syncLinks[rp.ID]; ok {
			d.GithubProjectSync = syncHealthForLink(link)
		}
		// Attach the override-request state to a NOT-yet-enabled repo only: an enabled
		// repo carries none, so a successful enable does not leave a stale approved
		// request lingering on the card.
		if !rp.Enabled {
			if req, ok := reqMap[rp.ID]; ok {
				state := overrideRequestStateDTO(req)
				d.OverrideRequest = &state
			}
		}
		out = append(out, d)
	}
	h.setLinkable(r.Context(), user.ID, repos, out)
	httpx.JSON(w, http.StatusOK, map[string]any{"repos": out})
}

// dockerFlagsForRepos computes the per-repo Docker-worker allow/block sets for a
// caller, shared by ListProjects and ListRepos. logPrefix threads the calling
// handler's name so the two slog messages read the same as before the extraction.
//
// PRD #361: read the Docker-worker allowlist once per request. M1's per-repo
// docker_allowlisted flag membership-tests it; M3's docker_blocked reuses it to ask
// the DB which of the caller's repos a Docker-allowlist gap is actively blocking. The
// list itself is never sent — both fields are booleans about the caller's own repos.
func (h *Handler) dockerFlagsForRepos(ctx context.Context, userID uuid.UUID, logPrefix string) (allowSet, blockedSet map[uuid.UUID]bool) {
	var allowlist []uuid.UUID
	allowlistOK := false
	if al, err := h.settings.DockerRepoAllowlist(ctx); err != nil {
		// Non-fatal: the chip is enrichment. Degrade to "not allowlisted" (false).
		slog.Warn(logPrefix+": docker allowlist", "error", err)
	} else {
		allowlist = al
		allowlistOK = true
	}
	allowSet = map[uuid.UUID]bool{}
	for _, id := range allowlist {
		allowSet[id] = true
	}
	// docker_blocked reuses the same allowlist to ask the DB which repos a gap is actively
	// blocking. Only run it when the allowlist read SUCCEEDED: with an untrustworthy
	// (empty) allowlist the eligibility test fails closed and would over-escalate an
	// actually-allowlisted repo to blocked — the opposite of docker_allowlisted's
	// degrade-to-false. On a read failure, degrade to neutral (empty blockedSet, no
	// escalation) instead, matching M1's direction.
	blockedSet = map[uuid.UUID]bool{}
	if allowlistOK {
		if ids, err := h.q.ListDockerBlockedReposForUser(ctx, store.ListDockerBlockedReposForUserParams{
			UserID:              userID,
			DockerRepoAllowlist: allowlist,
		}); err != nil {
			// Non-fatal: the chip degrades to neutral (no escalation) on error.
			slog.Warn(logPrefix+": docker-blocked repos", "error", err)
		} else {
			for _, id := range ids {
				blockedSet[id] = true
			}
		}
	}
	return allowSet, blockedSet
}

// syncLinksForRepos batch-loads the GitHub Projects v2 link rows for a set of repo
// ids and returns them keyed by repo id, for the caller-scoped sync-health badge
// (PRD #576 M2). A query error is non-fatal — the badge is enrichment, so it logs and
// returns an empty map (every repo's field stays nil), mirroring how the docker
// enrichments degrade rather than failing the whole list.
func syncLinksForRepos(ctx context.Context, q *store.Queries, repoIDs []uuid.UUID, logPrefix string) map[uuid.UUID]store.GithubProjectLink {
	out := map[uuid.UUID]store.GithubProjectLink{}
	if len(repoIDs) == 0 {
		return out
	}
	links, err := q.ListGithubProjectLinksByRepoIDs(ctx, repoIDs)
	if err != nil {
		slog.Warn(logPrefix+": github project sync links", "error", err)
		return out
	}
	for _, l := range links {
		out[l.RepoID] = l
	}
	return out
}

// ── Repos ───────────────────────────────────────────────────────────────────

// ListRepos returns the current user's enabled repos (sidebar picker).
func (h *Handler) ListRepos(w http.ResponseWriter, r *http.Request) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	repos, err := h.q.ListEnabledReposForUser(r.Context(), user.ID)
	if err != nil {
		slog.Error("list enabled repos", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	out := make([]apitypes.RepoDTO, 0, len(repos))
	repoIDs := make([]uuid.UUID, len(repos))
	for i, rp := range repos {
		repoIDs[i] = rp.ID
	}
	pipelines, err := h.defaultBranchPipelines(r.Context(), repoIDs)
	if err != nil {
		slog.Warn("list repos: default-branch pipelines", "error", err)
	}
	// The badge STATE (PRD #66 M9) reads each repo's OWNING connection's stored
	// report. These repos span the user's connections, so parse each connection's
	// blob once into a map keyed by connection id. Non-fatal on error — the badge is
	// enrichment, and a missing report reads as "unknown" (false), never as "safe".
	reports := map[uuid.UUID]*privcheck.Report{}
	if conns, err := h.q.ListForgeConnectionsByUser(r.Context(), user.ID); err != nil {
		slog.Warn("list repos: connections for guardrail badge", "error", err)
	} else {
		for _, c := range conns {
			reports[c.ID] = parsePrivilegeReport(c.PrivilegeReport, c.ID)
		}
	}
	allowSet, blockedSet := h.dockerFlagsForRepos(r.Context(), user.ID, "list repos")
	// PRD #576 M2: batch-load each repo's GitHub Projects v2 sync-health once, keyed by
	// repo id, degrading gracefully on a store error (see syncLinksForRepos).
	syncLinks := syncLinksForRepos(r.Context(), h.q, repoIDs, "list repos")
	envCounts := h.envVarCountsForUser(r.Context(), user.ID, "list repos")
	for _, rp := range repos {
		d := repoToDTO(rp)
		d.EnvVarCount = envCounts[rp.ID]
		d.Pipeline = pipelines[rp.ID]
		d.GuardrailBlocked = guardrailBlockedForRepo(reports[rp.ConnectionID], rp.ID.String(), rp.GuardrailOverrideReason.Valid)
		d.DockerAllowlisted = allowSet[rp.ID]
		d.DockerBlocked = blockedSet[rp.ID]
		if link, ok := syncLinks[rp.ID]; ok {
			d.GithubProjectSync = syncHealthForLink(link)
		}
		out = append(out, d)
	}
	h.setLinkable(r.Context(), user.ID, repos, out)
	httpx.JSON(w, http.StatusOK, map[string]any{"repos": out})
}

type setRepoEnabledRequest struct {
	Enabled bool `json:"enabled"`
}

// blockFindingMessages extracts the human messages of exactly the SeverityBlock
// findings, for the 422 "violations" array (PRD #66 D1 layer 1). Overridden and
// warn findings are excluded — only findings that actually refuse the run are
// reported as the reason it was refused.
func blockFindingMessages(findings []privcheck.Finding) []string {
	msgs := make([]string, 0, len(findings))
	for _, f := range findings {
		if f.Severity == privcheck.SeverityBlock {
			msgs = append(msgs, f.Message)
		}
	}
	return msgs
}

// blockFindingDTOs maps exactly the SeverityBlock findings to the wire DTO carried by
// the enable-refusal 422's "findings" and snapshotted onto a member's override request
// (PRD #1432). Same filter as blockFindingMessages — overridden and warn findings are
// excluded — but it keeps the machine-readable Code and Severity alongside the message,
// so the member UI can drive its "Request admin approval" affordance off the codes
// rather than parsing prose. Never nil.
func blockFindingDTOs(findings []privcheck.Finding) []apitypes.GuardrailFindingDTO {
	out := make([]apitypes.GuardrailFindingDTO, 0, len(findings))
	for _, f := range findings {
		if f.Severity == privcheck.SeverityBlock {
			out = append(out, apitypes.GuardrailFindingDTO{
				Code:     string(f.Code),
				Severity: string(f.Severity),
				Message:  f.Message,
			})
		}
	}
	return out
}

// SetRepoEnabled toggles whether a repo is tracked (its board shown, its poller
// active). Authorization is enforced in the UPDATE (user must own the
// connection); a non-owned or unknown id returns 404.
func (h *Handler) SetRepoEnabled(w http.ResponseWriter, r *http.Request) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	id, ok := httpx.PathUUID(w, r, "id", "repo")
	if !ok {
		return
	}
	var req setRepoEnabledRequest
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}

	// D1 layer 1 (PRD #66): the repo-enable gate. Enabling is the moment the user
	// is present and can fix a forge misconfiguration, so a live, fail-closed guard
	// runs BEFORE the flip on the enable path only (inside provisionsvc). The
	// disable path is NEVER gated (D4) - a user must always be able to stop
	// tracking a repo.
	var repo store.Repo
	if req.Enabled {
		var err error
		repo, err = h.provisioner().EnableRepo(r.Context(), user.ID, id)
		if err != nil {
			var pe *provisionsvc.Error
			if errors.As(err, &pe) && pe.Kind == provisionsvc.KindGuardBlocked {
				writeEnableGuardBlocked(w, pe.Guard)
				return
			}
			writeProvisionError(w, err)
			return
		}
	} else {
		var err error
		repo, err = h.q.SetRepoEnabledForUser(r.Context(), store.SetRepoEnabledForUserParams{ID: id, Enabled: false, UserID: user.ID})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				httpx.Error(w, http.StatusNotFound, "repo not found")
				return
			}
			slog.Error("set repo enabled", "error", err)
			httpx.Error(w, http.StatusInternalServerError, "internal error")
			return
		}
	}

	if h.invalidateRepoSync != nil {
		h.invalidateRepoSync(id)
	}

	// The enable committed a waiting first import (EnableRepoForUser); wake the
	// poller to run it instead of importing on this request, which a large repo
	// would stretch past the gateway timeout and have cancelled (issue #4399). The
	// request is a hint: the poller's regular ticks run an owed import regardless.
	if req.Enabled && h.requestInitialImport != nil {
		h.requestInitialImport(id)
	}

	dto := h.repoDTOForUser(r.Context(), user.ID, repo)
	dto.EnvVarCount = h.envVarCountForRepo(r.Context(), user.ID, repo.ID)
	httpx.JSON(w, http.StatusOK, map[string]any{"repo": dto})
}

// DeleteRepo removes a single repo row (PRD #357), cascading its derived data
// (runs, cached issues, board columns, ...) via existing FKs. Owner-scoped: a
// non-owned or unknown id is a 404. Two structural guards keep this from nuking an
// actively-tracked repo's board/history: an ENABLED repo is refused with 409 (D2 —
// disable is the "I've stopped tracking this" state removal is reachable from), and
// a repo with a non-terminal run is refused with 409 (D7 — disabling drops the repo
// from the poll set but does not cancel an in-flight run). The DELETE itself also
// carries `AND enabled = false` (D6), so a concurrent enable between the fetch and
// the delete cannot slip a tracked repo through — the fetch drives the precise
// status code, the predicate is the atomic guard. 204 on success, mirroring
// DeleteConnection.
func (h *Handler) DeleteRepo(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), evalRemovalBudget)
	defer cancel()
	r = r.WithContext(ctx)
	user, ok := mw.UserFromContext(ctx)
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	id, ok := httpx.PathUUID(w, r, "id", "repo")
	if !ok {
		return
	}
	row, err := h.q.GetRepoForUser(r.Context(), store.GetRepoForUserParams{ID: id, UserID: user.ID})
	if err != nil {
		if writeEvalRemovalTimeout(w, ctx, err) {
			return
		}
		if errors.Is(err, pgx.ErrNoRows) {
			httpx.Error(w, http.StatusNotFound, "repo not found")
			return
		}
		slog.Error("get repo for delete", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	if row.Enabled {
		httpx.JSON(w, http.StatusConflict, map[string]any{"error": "disable this repo before removing it"})
		return
	}
	active, err := h.q.CountActiveRunsForRepo(r.Context(), id)
	if err != nil {
		if writeEvalRemovalTimeout(w, ctx, err) {
			return
		}
		slog.Error("count active runs for delete", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	if active > 0 {
		httpx.Error(w, http.StatusConflict, errRepoHasActiveRuns.Error())
		return
	}
	// PRD #1296 M4 (D3): refuse GRACEFULLY when the repo's runs still hold OPEN custody —
	// DeleteRepoForUser cascades the repo's runs (runs.repo_id ON DELETE CASCADE), which
	// would otherwise hit an open hold's live_run_id ON DELETE RESTRICT FK and error
	// mid-cascade, and — worse — destroy the last local source of unpublished work. Convert
	// that into an enumerated 409 naming how many recovery archives the delete would
	// destroy, so the owner must explicitly discard them (or let recovery complete) first.
	// A deliberate destructive delete that would drop the final source must name affected
	// captures and require an explicit discard decision, never inherit a generic cleanup.
	custody, err := h.q.CountOpenCustodyHoldsForRepo(r.Context(), id)
	if err != nil {
		if writeEvalRemovalTimeout(w, ctx, err) {
			return
		}
		slog.Error("count custody holds for delete", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	if custody > 0 {
		httpx.JSON(w, http.StatusConflict, map[string]any{
			"error":         fmt.Sprintf("this repo is retaining unpublished work for recovery in %d run(s); discard or download those recovery archives before removing it", custody),
			"custody_holds": custody,
		})
		return
	}
	// PRD #1867 M2: a failed run's live salvage row holds live_run_id (ON DELETE RESTRICT)
	// while its salvage copy is being made or exists on the forge; the runs.repo_id cascade
	// would error on it. Refuse with a 409 naming the salvage refs and pending runs until the
	// copies expire or a pending copy ends without being kept.
	salvage, err := h.q.CountLiveSalvageForRepo(r.Context(), store.CountLiveSalvageForRepoParams{RepoID: id, UserID: user.ID})
	if err != nil {
		if writeEvalRemovalTimeout(w, ctx, err) {
			return
		}
		slog.Error("count salvage refs for repo delete", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	if salvage > 0 {
		h.writeRepoSalvageConflict(r.Context(), w, id, user.ID, salvage)
		return
	}
	// Issue #2545: the same guard for a live held-work publication ref of one of the repo's runs.
	held, err := h.q.CountLiveHeldPublicationsForRepo(r.Context(), store.CountLiveHeldPublicationsForRepoParams{RepoID: id, UserID: user.ID})
	if err != nil {
		if writeEvalRemovalTimeout(w, ctx, err) {
			return
		}
		slog.Error("count held refs for repo delete", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	if held > 0 {
		h.writeRepoHeldConflict(r.Context(), w, id, user.ID, held)
		return
	}
	// Issue #4007: the same guard for a pointer-bearing terminal preservation ref of one of the repo's runs.
	terminal, err := h.q.CountLiveTerminalPreservationsForRepo(r.Context(), store.CountLiveTerminalPreservationsForRepoParams{RepoID: id, UserID: user.ID})
	if err != nil {
		if writeEvalRemovalTimeout(w, ctx, err) {
			return
		}
		slog.Error("count terminal refs for repo delete", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	if terminal > 0 {
		h.writeRepoTerminalConflict(r.Context(), w, id, user.ID, terminal)
		return
	}
	prerequisites, err := h.q.CountLivePrerequisiteClosuresForRepo(r.Context(), store.CountLivePrerequisiteClosuresForRepoParams{RepoID: id, UserID: user.ID})
	if err != nil {
		if writeEvalRemovalTimeout(w, ctx, err) {
			return
		}
		slog.Error("count prerequisite closures for repo delete", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	if prerequisites > 0 {
		writePrerequisiteConflict(w, prerequisites)
		return
	}
	// The :execrows return may be 0 if a concurrent enable slipped in between the
	// fetch above and this delete — that is the D6 `enabled = false` guard working, so
	// treat 0 rows as an already-gone no-op and still return 204, never 500.
	_, err = h.withEvalRemovalFence(r.Context(), user.ID, func(q *store.Queries) (int64, error) {
		// Eval settlement or admission may have queued another trial while
		// removal was waiting for the owner lock.
		active, err := q.CountActiveRunsForRepo(r.Context(), id)
		if err != nil {
			return 0, fmt.Errorf("recheck active runs for delete: %w", err)
		}
		if active > 0 {
			return 0, errRepoHasActiveRuns
		}
		held, err := q.ListHeldEvalPublicationsForRepo(r.Context(), store.ListHeldEvalPublicationsForRepoParams{
			RepoID: id, OwnerUserID: user.ID,
		})
		if err != nil {
			return 0, err
		}
		if len(held) > 0 {
			var refs []string
			for _, publication := range held {
				refs = append(refs, publication.ID.String()+" ("+publication.SourceRef+")")
			}
			return 0, evalPublicationRemovalConflict{refs: refs}
		}
		return q.DeleteRepoForUser(r.Context(), store.DeleteRepoForUserParams{ID: id, UserID: user.ID})
	})
	if err != nil {
		if writeEvalRemovalTimeout(w, ctx, err) {
			return
		}
		if writeEvalPublicationRemovalConflict(w, err) {
			return
		}
		if errors.Is(err, errRepoHasActiveRuns) {
			httpx.Error(w, http.StatusConflict, errRepoHasActiveRuns.Error())
			return
		}
		// A sweep recorded a salvage row between the salvage count above and this delete:
		// the RESTRICT FK refused the cascade. Same 409 as the guard, never a 500.
		if isSalvageRestrict(err) {
			h.writeRepoSalvageConflict(r.Context(), w, id, user.ID, -1)
			return
		}
		if isHeldRestrict(err) {
			h.writeRepoHeldConflict(r.Context(), w, id, user.ID, -1)
			return
		}
		if isTerminalRestrict(err) {
			h.writeRepoTerminalConflict(r.Context(), w, id, user.ID, -1)
			return
		}
		if isPrerequisiteRestrict(err) {
			count, countErr := h.q.CountLivePrerequisiteClosuresForRepo(r.Context(), store.CountLivePrerequisiteClosuresForRepoParams{RepoID: id, UserID: user.ID})
			if countErr != nil {
				slog.Error("recount prerequisite closures for repo delete", "error", countErr)
			}
			writePrerequisiteConflict(w, count)
			return
		}
		slog.Error("delete repo", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

var errRepoHasActiveRuns = errors.New("this repo has a run in progress; wait for it to finish before removing")

const prerequisiteRestrictConstraint = "recovery_prerequisite_closures_live_run_id_fkey"

func isPrerequisiteRestrict(err error) bool {
	return pgerror.IsRestrictViolation(err, prerequisiteRestrictConstraint)
}

// writePrerequisiteConflict also covers a marker committed after the pre-count.
// The FK proves at least one live pointer even if the recount fails or races cleanup.
func writePrerequisiteConflict(w http.ResponseWriter, count int64) {
	if count < 1 {
		count = 1
	}
	httpx.JSON(w, http.StatusConflict, map[string]any{
		"error":                      "prerequisite pins protect recovery archives; wait for their lifecycle to settle before removing this resource",
		"prerequisite_closure_count": count,
	})
}

// salvageRefListCap bounds how many live salvage rows a removal 409 names; the total row
// count is reported alongside.
const salvageRefListCap = 5

// salvageRestrictConstraint is run_salvage's live pointer FK (migration 00268). The
// handlers match it by name so only a salvage restriction maps to the salvage 409.
const salvageRestrictConstraint = "run_salvage_live_run_id_fkey"

// isSalvageRestrict reports whether err is the RESTRICT violation raised when a
// delete cascades onto a run that a live salvage row still points at.
func isSalvageRestrict(err error) bool {
	return pgerror.IsRestrictViolation(err, salvageRestrictConstraint)
}

// salvageConflictRow is one live salvage row a removal 409 names: the run, its salvage state
// and its salvage ref once created (empty before). The 409 names only salvage's own refs,
// never the branch-scoped checkpoint ref, which #1810's retention owns.
type salvageConflictRow struct {
	RunID      uuid.UUID
	State      string
	SalvageRef string
}

// writeRepoSalvageConflict writes the repo-removal salvage 409 (owner-scoped). count < 0
// means the caller hit the RESTRICT race and has no count yet, so it is re-read here.
func (h *Handler) writeRepoSalvageConflict(ctx context.Context, w http.ResponseWriter, repoID, userID uuid.UUID, count int64) {
	if count < 0 {
		n, err := h.q.CountLiveSalvageForRepo(ctx, store.CountLiveSalvageForRepoParams{RepoID: repoID, UserID: userID})
		if err != nil {
			slog.Error("count salvage refs for repo delete", "error", err)
		}
		count = n
	}
	rows, err := h.q.ListLiveSalvageRefsForRepo(ctx, store.ListLiveSalvageRefsForRepoParams{RepoID: repoID, UserID: userID, Lim: salvageRefListCap})
	if err != nil {
		slog.Error("list salvage refs for repo delete", "error", err)
	}
	named := make([]salvageConflictRow, 0, len(rows))
	for _, row := range rows {
		named = append(named, salvageConflictRow{RunID: row.RunID, State: row.State, SalvageRef: row.SalvageRef})
	}
	writeSalvageConflict(w, "repo", count, named)
}

// writeConnectionSalvageConflict is writeRepoSalvageConflict for a forge connection
// (owner-scoped).
func (h *Handler) writeConnectionSalvageConflict(ctx context.Context, w http.ResponseWriter, connID, userID uuid.UUID, count int64) {
	if count < 0 {
		n, err := h.q.CountLiveSalvageForConnection(ctx, store.CountLiveSalvageForConnectionParams{ConnectionID: connID, UserID: userID})
		if err != nil {
			slog.Error("count salvage refs for connection delete", "error", err)
		}
		count = n
	}
	rows, err := h.q.ListLiveSalvageRefsForConnection(ctx, store.ListLiveSalvageRefsForConnectionParams{ConnectionID: connID, UserID: userID, Lim: salvageRefListCap})
	if err != nil {
		slog.Error("list salvage refs for connection delete", "error", err)
	}
	named := make([]salvageConflictRow, 0, len(rows))
	for _, row := range rows {
		named = append(named, salvageConflictRow{RunID: row.RunID, State: row.State, SalvageRef: row.SalvageRef})
	}
	writeSalvageConflict(w, "connection", count, named)
}

// writeSalvageConflict writes the removal 409 for live salvage rows. what is "repo" or
// "connection", count the total number of failed runs with a live salvage row, rows the
// (at most salvageRefListCap) rows named. Every created refs/uzi-salvage/<run-id> is listed
// in salvage_refs; every row still in state pending (its copy not settled yet, whether or
// not the ref was already created) is listed by run id in salvage_pending_runs. A live row
// with no created ref is reported as pending whatever its state, since there is no ref to
// name. A lookup that failed or raced still refuses: the count is floored at the number of
// rows named, and at 1.
func writeSalvageConflict(w http.ResponseWriter, what string, count int64, rows []salvageConflictRow) {
	refs := []string{}
	pending := []string{}
	parts := make([]string, 0, len(rows)+1)
	for _, row := range rows {
		if row.SalvageRef != "" {
			refs = append(refs, row.SalvageRef)
		}
		if row.State != "pending" && row.SalvageRef != "" {
			parts = append(parts, row.SalvageRef)
			continue
		}
		pending = append(pending, row.RunID.String())
		part := "run " + row.RunID.String() + ", copy pending"
		if row.SalvageRef != "" {
			part += " at " + row.SalvageRef
		}
		parts = append(parts, part)
	}
	count = max(count, int64(len(rows)), 1)
	named := ""
	if len(parts) > 0 {
		if int64(len(rows)) < count {
			parts = append(parts, fmt.Sprintf("and %d more run(s)", count-int64(len(rows))))
		}
		named = " (" + strings.Join(parts, "; ") + ")"
	}
	httpx.JSON(w, http.StatusConflict, map[string]any{
		"error": fmt.Sprintf("this %s has live salvage copies, made or still being made, of the last published checkpoints of %d failed run(s)%s; "+
			"the block lifts when each copy expires, or when a pending copy ends without being kept, so remove the %s after that", what, count, named, what),
		"salvage_refs":         refs,
		"salvage_pending_runs": pending,
		"salvage_count":        count,
	})
}

// heldRefListCap bounds how many live held publications a removal 409 names; the total is
// always reported in held_count.
const heldRefListCap = 5

// heldRestrictConstraint is run_held_publications' live pointer FK (migration 00333). The
// handlers match it by name so only a held restriction maps to the held 409.
const heldRestrictConstraint = "run_held_publications_live_run_id_fkey"

// isHeldRestrict reports whether err is the RESTRICT violation raised when a delete
// cascades onto a run that a live held publication still points at.
func isHeldRestrict(err error) bool {
	return pgerror.IsRestrictViolation(err, heldRestrictConstraint)
}

// heldConflictRow is one live held publication a removal 409 names.
type heldConflictRow struct {
	RunID uuid.UUID
	State string
	Ref   string
}

// writeRepoHeldConflict writes the repo-removal held-publication 409 (owner-scoped). count < 0
// means the guard raced: the count is re-read so the response still reports a total.
func (h *Handler) writeRepoHeldConflict(ctx context.Context, w http.ResponseWriter, repoID, userID uuid.UUID, count int64) {
	if count < 0 {
		n, err := h.q.CountLiveHeldPublicationsForRepo(ctx, store.CountLiveHeldPublicationsForRepoParams{RepoID: repoID, UserID: userID})
		if err != nil {
			slog.Error("count held refs for repo delete", "error", err)
		}
		count = n
	}
	rows, err := h.q.ListLiveHeldPublicationRefsForRepo(ctx, store.ListLiveHeldPublicationRefsForRepoParams{RepoID: repoID, UserID: userID, Lim: heldRefListCap})
	if err != nil {
		slog.Error("list held refs for repo delete", "error", err)
	}
	named := make([]heldConflictRow, 0, len(rows))
	for _, row := range rows {
		named = append(named, heldConflictRow{RunID: row.RunID, State: row.State, Ref: row.Ref})
	}
	writeHeldConflict(w, "repo", count, named)
}

// writeConnectionHeldConflict is writeRepoHeldConflict for a forge connection removal.
func (h *Handler) writeConnectionHeldConflict(ctx context.Context, w http.ResponseWriter, connID, userID uuid.UUID, count int64) {
	if count < 0 {
		n, err := h.q.CountLiveHeldPublicationsForConnection(ctx, store.CountLiveHeldPublicationsForConnectionParams{ConnectionID: connID, UserID: userID})
		if err != nil {
			slog.Error("count held refs for connection delete", "error", err)
		}
		count = n
	}
	rows, err := h.q.ListLiveHeldPublicationRefsForConnection(ctx, store.ListLiveHeldPublicationRefsForConnectionParams{ConnectionID: connID, UserID: userID, Lim: heldRefListCap})
	if err != nil {
		slog.Error("list held refs for connection delete", "error", err)
	}
	named := make([]heldConflictRow, 0, len(rows))
	for _, row := range rows {
		named = append(named, heldConflictRow{RunID: row.RunID, State: row.State, Ref: row.Ref})
	}
	writeHeldConflict(w, "connection", count, named)
}

// writeHeldConflict writes the removal 409 for live held publications. what is "repo" or
// "connection", count the total number of live rows, rows the (at most heldRefListCap) rows
// named. held_refs lists every named refs/uzi-held ref; held_count is the total. A lookup that
// failed or raced still refuses: the count is floored at the number of rows named, and at 1.
func writeHeldConflict(w http.ResponseWriter, what string, count int64, rows []heldConflictRow) {
	refs := make([]string, 0, len(rows))
	parts := make([]string, 0, len(rows)+1)
	for _, row := range rows {
		refs = append(refs, row.Ref)
		parts = append(parts, row.Ref+" ("+row.State+")")
	}
	count = max(count, int64(len(rows)), 1)
	named := ""
	if len(parts) > 0 {
		if int64(len(rows)) < count {
			parts = append(parts, fmt.Sprintf("and %d more", count-int64(len(rows))))
		}
		named = " (" + strings.Join(parts, "; ") + ")"
	}
	httpx.JSON(w, http.StatusConflict, map[string]any{
		"error": fmt.Sprintf("this %s has %d held-work publication(s) of failed runs still on the forge%s; "+
			"acknowledged refs clear at their retention expiry (or sooner with `uzi run held expire <run-id>`); refs in any other state "+
			"(being created, reconciled or deleted) settle against the forge first; a ref that is then acknowledged follows the retention rule. "+
			"Remove the %s after the block lifts", what, count, named, what),
		"held_refs":  refs,
		"held_count": count,
	})
}

// terminalRefListCap bounds how many live terminal preservations a removal 409 names; the total
// is always reported in terminal_count.
const terminalRefListCap = 5

// terminalRestrictConstraint is run_terminal_preservations' live pointer FK (migration 00448).
// The handlers match it by name so only a terminal restriction maps to the terminal 409.
const terminalRestrictConstraint = "run_terminal_preservations_live_run_id_fkey"

// isTerminalRestrict reports whether err is the RESTRICT violation raised when a delete
// cascades onto a run that a pointer-bearing terminal preservation still points at.
func isTerminalRestrict(err error) bool {
	return pgerror.IsRestrictViolation(err, terminalRestrictConstraint)
}

// terminalConflictRow is one pointer-bearing terminal preservation a removal 409 names.
type terminalConflictRow struct {
	RunID uuid.UUID
	State string
	Ref   string
}

// writeRepoTerminalConflict writes the repo-removal terminal-preservation 409 (owner-scoped).
// count < 0 means the guard raced: the count is re-read so the response still reports a total.
func (h *Handler) writeRepoTerminalConflict(ctx context.Context, w http.ResponseWriter, repoID, userID uuid.UUID, count int64) {
	if count < 0 {
		n, err := h.q.CountLiveTerminalPreservationsForRepo(ctx, store.CountLiveTerminalPreservationsForRepoParams{RepoID: repoID, UserID: userID})
		if err != nil {
			slog.Error("count terminal refs for repo delete", "error", err)
		}
		count = n
	}
	rows, err := h.q.ListLiveTerminalRefsForRepo(ctx, store.ListLiveTerminalRefsForRepoParams{RepoID: repoID, UserID: userID, Lim: terminalRefListCap})
	if err != nil {
		slog.Error("list terminal refs for repo delete", "error", err)
	}
	named := make([]terminalConflictRow, 0, len(rows))
	for _, row := range rows {
		named = append(named, terminalConflictRow{RunID: row.RunID, State: row.State, Ref: row.Ref})
	}
	writeTerminalConflict(w, "repo", count, named)
}

// writeConnectionTerminalConflict is writeRepoTerminalConflict for a forge connection removal.
func (h *Handler) writeConnectionTerminalConflict(ctx context.Context, w http.ResponseWriter, connID, userID uuid.UUID, count int64) {
	if count < 0 {
		n, err := h.q.CountLiveTerminalPreservationsForConnection(ctx, store.CountLiveTerminalPreservationsForConnectionParams{ConnectionID: connID, UserID: userID})
		if err != nil {
			slog.Error("count terminal refs for connection delete", "error", err)
		}
		count = n
	}
	rows, err := h.q.ListLiveTerminalRefsForConnection(ctx, store.ListLiveTerminalRefsForConnectionParams{ConnectionID: connID, UserID: userID, Lim: terminalRefListCap})
	if err != nil {
		slog.Error("list terminal refs for connection delete", "error", err)
	}
	named := make([]terminalConflictRow, 0, len(rows))
	for _, row := range rows {
		named = append(named, terminalConflictRow{RunID: row.RunID, State: row.State, Ref: row.Ref})
	}
	writeTerminalConflict(w, "connection", count, named)
}

// writeTerminalConflict writes the removal 409 for pointer-bearing terminal preservations. what
// is "repo" or "connection", count the total number of such rows, rows the (at most
// terminalRefListCap) rows named. terminal_refs lists every named refs/uzi-terminal ref;
// terminal_count is the total. A lookup that failed or raced still refuses: the count is floored
// at the number of rows named, and at 1.
func writeTerminalConflict(w http.ResponseWriter, what string, count int64, rows []terminalConflictRow) {
	refs := make([]string, 0, len(rows))
	parts := make([]string, 0, len(rows)+1)
	for _, row := range rows {
		refs = append(refs, row.Ref)
		parts = append(parts, row.Ref+" ("+row.State+")")
	}
	count = max(count, int64(len(rows)), 1)
	named := ""
	if len(parts) > 0 {
		if int64(len(rows)) < count {
			parts = append(parts, fmt.Sprintf("and %d more", count-int64(len(rows))))
		}
		named = " (" + strings.Join(parts, "; ") + ")"
	}
	httpx.JSON(w, http.StatusConflict, map[string]any{
		"error": fmt.Sprintf("this %s has %d terminal-preservation ref(s) of finished runs still on the forge%s; "+
			"a ref clears when its retirement completes against the forge, so remove the %s after the block lifts", what, count, named, what),
		"terminal_refs":  refs,
		"terminal_count": count,
	})
}

type patchRepoRequest struct {
	CodeCrossCheckGuidance            json.RawMessage `json:"code_cross_check_guidance"`
	CrossCheckRepoInstructionsEnabled *bool           `json:"cross_check_repo_instructions_enabled"`
	// RepoSkillsEnabled is the repo-skills opt-in (PRD #16): load skills from the
	// repo's own .claude/skills at run time. Pointer so an omitted field is a
	// no-op rather than a silent disable.
	RepoSkillsEnabled *bool `json:"repo_skills_enabled"`
	// RepoClaudemdEnabled is the trusted-repo instructions opt-in (PRD #246): let the
	// lead read the clone's root CLAUDE.md as advisory context. Pointer so an omitted
	// field is a no-op. A sibling trust flag of RepoSkillsEnabled — the two may be set
	// together or individually in one request (the "Trusted repo" master).
	RepoClaudemdEnabled *bool `json:"repo_claudemd_enabled"`
	// RepoDevboxOptIn is the tier-2 opt-in (PRD #18 M5): union the repo's own
	// devbox.json packages (packages-only) into provisioning. Pointer = omitted is a
	// no-op. Its own exclusive path — cannot be combined with the trust flags.
	RepoDevboxOptIn *bool `json:"repo_devbox_opt_in"`
	// RepoRequiredCapabilities is the static per-repo capability hint (PRD #84 M2): the
	// non-provisionable capabilities every run on this repo requires ({docker,jvm}).
	// Pointer so an omitted field is a no-op; a present (possibly empty) slice replaces
	// the stored set. It may share a request with ignored inference. The list is Filter-ed against the
	// server-owned vocabulary before storage, so an unknown/spoofed name is dropped and
	// never persisted (enqueue-time validation, Decision 4).
	RepoRequiredCapabilities        *[]string `json:"required_capabilities"`
	RepoIgnoredInferredCapabilities *[]string `json:"ignored_inferred_capabilities"`
	// RepoFoldImproveUziBacklog is the per-repo capability flag (PRD #686 M1). Pointer
	// so an omitted field is a no-op; a present value replaces the stored flag. Its own
	// exclusive path — cannot be combined with the devbox, trust or capability paths.
	RepoFoldImproveUziBacklog *bool           `json:"repo_fold_improve_uzi_backlog"`
	AgentSourceDefault        json.RawMessage `json:"agent_source_default"`
}

// optBoolToPgtype maps an optional request bool to a pgtype.Bool: a nil pointer is
// an absent value (Valid:false), which the COALESCE in SetRepoTrustFlags reads as
// "leave this column unchanged"; a non-nil pointer is the value to set.
func optBoolToPgtype(v *bool) pgtype.Bool {
	if v == nil {
		return pgtype.Bool{Valid: false}
	}
	return pgtype.Bool{Bool: *v, Valid: true}
}

var errAgentSourceRepoOwnerOnly = errors.New("agent_source_default repo is owner-only")

func (h *Handler) setRepoAgentSourceDefault(ctx context.Context, user store.User, id uuid.UUID, value *string) (store.Repo, error) {
	param := pgconv.TextPtr(value)
	repo, err := h.q.SetRepoAgentSourceDefaultForUser(ctx, store.SetRepoAgentSourceDefaultForUserParams{ID: id, UserID: user.ID, AgentSourceDefault: param})
	if !errors.Is(err, pgx.ErrNoRows) || !user.IsAdmin {
		return repo, err
	}
	if value != nil && *value == "repo" {
		if _, lookupErr := h.q.GetRepoByID(ctx, id); lookupErr != nil {
			return store.Repo{}, lookupErr
		}
		return store.Repo{}, errAgentSourceRepoOwnerOnly
	}
	return h.q.SetRepoAgentSourceDefault(ctx, store.SetRepoAgentSourceDefaultParams{ID: id, AgentSourceDefault: param})
}

// PatchRepo updates one exclusive settings group for an owner or admin.
// Guidance and checker-instruction consent form one atomic group. The router
// mounts this handler under cookie authentication and CSRF enforcement.
func (h *Handler) PatchRepo(w http.ResponseWriter, r *http.Request) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	id, ok := httpx.PathUUID(w, r, "id", "repo")
	if !ok {
		return
	}
	var req patchRepoRequest
	raw, readErr := io.ReadAll(io.LimitReader(r.Body, (64<<10)+1))
	if readErr != nil || len(raw) > 64<<10 || !utf8.Valid(raw) {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if decoder.Decode(new(any)) != io.EOF {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	guidancePresent := len(req.CodeCrossCheckGuidance) != 0
	codeSet := guidancePresent || req.CrossCheckRepoInstructionsEnabled != nil
	var guidance *string
	if guidancePresent && (json.Unmarshal(req.CodeCrossCheckGuidance, &guidance) != nil || (guidance != nil && (len(*guidance) > 8192 || !utf8.ValidString(*guidance)))) {
		httpx.Error(w, http.StatusBadRequest, "invalid code cross-check guidance")
		return
	}
	devboxSet := req.RepoDevboxOptIn != nil
	trustSet := req.RepoSkillsEnabled != nil || req.RepoClaudemdEnabled != nil
	capsSet := req.RepoRequiredCapabilities != nil
	ignoredSet := req.RepoIgnoredInferredCapabilities != nil
	foldSet := req.RepoFoldImproveUziBacklog != nil
	agentSourceSet := len(req.AgentSourceDefault) != 0
	var agentSourceDefault *string
	if agentSourceSet && (json.Unmarshal(req.AgentSourceDefault, &agentSourceDefault) != nil ||
		(agentSourceDefault != nil && *agentSourceDefault != "own" && *agentSourceDefault != "repo")) {
		httpx.Error(w, http.StatusBadRequest, `agent_source_default must be "own", "repo" or null`)
		return
	}
	// Each settings group is its own exclusive path, at most one per
	// request. b2i counts how many are present so a combined request is rejected
	// uniformly rather than pairwise.
	b2i := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}
	if b2i(devboxSet)+b2i(trustSet)+b2i(capsSet || ignoredSet)+b2i(foldSet)+b2i(codeSet)+b2i(agentSourceSet) > 1 {
		httpx.Error(w, http.StatusBadRequest, "code cross-check inputs, repo_devbox_opt_in, capability settings (required_capabilities/ignored_inferred_capabilities), repo_fold_improve_uzi_backlog, agent_source_default, and the trust flags cannot be combined in one request")
		return
	}
	if !devboxSet && !trustSet && !capsSet && !ignoredSet && !foldSet && !codeSet && !agentSourceSet {
		httpx.Error(w, http.StatusBadRequest, "provide code cross-check inputs, repo_devbox_opt_in, required_capabilities, ignored_inferred_capabilities, repo_fold_improve_uzi_backlog, agent_source_default, or at least one trust flag")
		return
	}

	var repo store.Repo
	var err error
	switch {
	case agentSourceSet:
		repo, err = h.setRepoAgentSourceDefault(r.Context(), user, id, agentSourceDefault)
		if errors.Is(err, errAgentSourceRepoOwnerOnly) {
			httpx.Error(w, http.StatusForbidden, "only the repo's owner can choose repo agents as the default")
			return
		}
	case codeSet:
		if user.IsAdmin {
			repo, err = h.q.SetRepoCodeCrossCheckInputs(r.Context(), store.SetRepoCodeCrossCheckInputsParams{ID: id, GuidancePresent: guidancePresent, Guidance: pgconv.TextPtr(guidance), InstructionsEnabled: optBoolToPgtype(req.CrossCheckRepoInstructionsEnabled)})
		} else {
			repo, err = h.q.SetRepoCodeCrossCheckInputsForUser(r.Context(), store.SetRepoCodeCrossCheckInputsForUserParams{ID: id, UserID: user.ID, GuidancePresent: guidancePresent, Guidance: pgconv.TextPtr(guidance), InstructionsEnabled: optBoolToPgtype(req.CrossCheckRepoInstructionsEnabled)})
		}
	case trustSet:
		// One atomic round-trip sets both trust columns; a nil field is left unchanged
		// by the query's COALESCE, so the master toggle and each sub-toggle share this
		// path with no partial-failure window.
		skills := optBoolToPgtype(req.RepoSkillsEnabled)
		claudemd := optBoolToPgtype(req.RepoClaudemdEnabled)
		if user.IsAdmin {
			repo, err = h.q.SetRepoTrustFlags(r.Context(), store.SetRepoTrustFlagsParams{ID: id, Skills: skills, Claudemd: claudemd})
		} else {
			repo, err = h.q.SetRepoTrustFlagsForUser(r.Context(), store.SetRepoTrustFlagsForUserParams{ID: id, Skills: skills, Claudemd: claudemd, UserID: user.ID})
		}
	case devboxSet:
		if user.IsAdmin {
			repo, err = h.q.SetRepoDevboxOptIn(r.Context(), store.SetRepoDevboxOptInParams{ID: id, RepoDevboxOptIn: *req.RepoDevboxOptIn})
		} else {
			repo, err = h.q.SetRepoDevboxOptInForUser(r.Context(), store.SetRepoDevboxOptInForUserParams{ID: id, RepoDevboxOptIn: *req.RepoDevboxOptIn, UserID: user.ID})
		}
	case capsSet && ignoredSet:
		caps := capability.Filter(*req.RepoRequiredCapabilities)
		ignored := capability.Filter(*req.RepoIgnoredInferredCapabilities)
		if user.IsAdmin {
			repo, err = h.q.SetRepoCapabilityPolicy(r.Context(), store.SetRepoCapabilityPolicyParams{ID: id, RequiredCapabilities: caps, IgnoredInferredCapabilities: ignored})
		} else {
			repo, err = h.q.SetRepoCapabilityPolicyForUser(r.Context(), store.SetRepoCapabilityPolicyForUserParams{ID: id, RequiredCapabilities: caps, IgnoredInferredCapabilities: ignored, UserID: user.ID})
		}
	case capsSet:
		// Filter against the server-owned vocabulary BEFORE storage (Decision 4): an
		// unknown/spoofed name is dropped and never persisted, and the stored set is
		// deduped in stable vocabulary order.
		caps := capability.Filter(*req.RepoRequiredCapabilities)
		if user.IsAdmin {
			repo, err = h.q.SetRepoRequiredCapabilities(r.Context(), store.SetRepoRequiredCapabilitiesParams{ID: id, RequiredCapabilities: caps})
		} else {
			repo, err = h.q.SetRepoRequiredCapabilitiesForUser(r.Context(), store.SetRepoRequiredCapabilitiesForUserParams{ID: id, RequiredCapabilities: caps, UserID: user.ID})
		}
	case ignoredSet:
		caps := capability.Filter(*req.RepoIgnoredInferredCapabilities)
		if user.IsAdmin {
			repo, err = h.q.SetRepoIgnoredInferredCapabilities(r.Context(), store.SetRepoIgnoredInferredCapabilitiesParams{ID: id, IgnoredInferredCapabilities: caps})
		} else {
			repo, err = h.q.SetRepoIgnoredInferredCapabilitiesForUser(r.Context(), store.SetRepoIgnoredInferredCapabilitiesForUserParams{ID: id, IgnoredInferredCapabilities: caps, UserID: user.ID})
		}
	case foldSet:
		if user.IsAdmin {
			repo, err = h.q.SetRepoFoldImproveUziBacklog(r.Context(), store.SetRepoFoldImproveUziBacklogParams{ID: id, FoldImproveUziBacklog: *req.RepoFoldImproveUziBacklog})
		} else {
			repo, err = h.q.SetRepoFoldImproveUziBacklogForUser(r.Context(), store.SetRepoFoldImproveUziBacklogForUserParams{ID: id, FoldImproveUziBacklog: *req.RepoFoldImproveUziBacklog, UserID: user.ID})
		}
	}
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httpx.Error(w, http.StatusNotFound, "repo not found")
			return
		}
		slog.Error("patch repo settings", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	repoDTO := h.repoDTOForUser(r.Context(), user.ID, repo)
	repoDTO.EnvVarCount = h.envVarCountForRepo(r.Context(), user.ID, repo.ID)
	response := map[string]any{"repo": repoDTO}
	var overlap []string
	for _, cap := range repo.RequiredCapabilities {
		if slices.Contains(repo.IgnoredInferredCapabilities, cap) {
			overlap = append(overlap, cap)
		}
	}
	if len(overlap) > 0 {
		response["warning"] = "Explicitly required capabilities remain required despite ignored inference: " + strings.Join(overlap, ", ")
	}
	httpx.JSON(w, http.StatusOK, response)
}

// provisioner builds the shared provisioning service over the handler's
// collaborators. It is cheap, so it is built per call. The enable runs in a
// transaction over h.pool (PRD #4173 D13); a handler without a pool leaves
// transactions off.
func (h *Handler) provisioner() *provisionsvc.Service {
	svc := provisionsvc.New(h.q, h.svc, h.pcheck, h.cfg.ForgeBaseURLAllowed)
	if h.pool != nil {
		svc.UseTransactions(h.pool, func(tx pgx.Tx) provisionsvc.Store { return h.q.WithTx(tx) })
	}
	return svc
}

// writeProvisionError maps a provisionsvc error to the status and body the
// handlers have always sent.
func writeProvisionError(w http.ResponseWriter, err error) {
	var pe *provisionsvc.Error
	if !errors.As(err, &pe) {
		slog.Error("provisioning", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	switch pe.Kind {
	case provisionsvc.KindBadRequest:
		httpx.Error(w, http.StatusBadRequest, pe.Message)
	case provisionsvc.KindNotFound:
		httpx.Error(w, http.StatusNotFound, pe.Message)
	case provisionsvc.KindBadGateway:
		httpx.Error(w, http.StatusBadGateway, pe.Message)
	case provisionsvc.KindConflict:
		httpx.Error(w, http.StatusConflict, pe.Message)
	default:
		httpx.Error(w, http.StatusInternalServerError, "internal error")
	}
}

// writeEnableGuardBlocked writes the enable-refusal 422.
func writeEnableGuardBlocked(w http.ResponseWriter, res privcheck.GuardResult) {
	// 422 mirroring the save-time token gate's body shape (key "violations") so
	// the existing web 422 handling applies. Only the SeverityBlock findings'
	// messages go in "violations" - an overridden or warn finding must not
	// appear as a reason the run was refused.
	httpx.JSON(w, http.StatusUnprocessableEntity, map[string]any{
		// Headline stays cause-agnostic: the block set spans both "the bot
		// can push/merge to the default branch" and the fail-closed
		// "protection could not be verified" case. The specific, actionable
		// reason(s) are in "violations".
		"error":      "this repo cannot be enabled: uzi will not run while the bot can reach the default branch, or while that cannot be verified (main is never touched). See the reasons below, fix branch protection on the forge, then retry.",
		"violations": blockFindingMessages(res.Findings),
		// PRD #1432: machine-readable coded findings + whether an admin override
		// could clear this refusal; they drive the member's "Request admin
		// approval" affordance, offered only when waivable is true.
		"findings": blockFindingDTOs(res.Findings),
		"waivable": privcheck.AllBlocksWaivable(res.Findings),
	})
}

type evalPublicationRemovalConflict struct {
	refs                    []string
	connectionBlockingCount int64
}

func (e evalPublicationRemovalConflict) Error() string {
	message := "eval publication cleanup is required for " + strings.Join(e.refs, ", ") +
		". Keep the forge connection and run uzi eval publication verify-cleanup <publication-id> for each publication. " +
		"If cleanup cannot be verified, keep the hold and investigate the exact publication ID and ref with your forge administrator or support."
	if e.connectionBlockingCount > 0 {
		message += " Resolve the listed holds and retry the delete to see any remaining publications."
	}
	return message
}

func writeEvalPublicationRemovalConflict(w http.ResponseWriter, err error) bool {
	var conflict evalPublicationRemovalConflict
	if !errors.As(err, &conflict) {
		return false
	}
	if conflict.connectionBlockingCount > 0 {
		httpx.JSON(w, http.StatusConflict, struct {
			Error              string `json:"error"`
			TotalBlockingCount int64  `json:"total_blocking_count"`
			Truncated          bool   `json:"truncated"`
		}{
			Error: conflict.Error(), TotalBlockingCount: conflict.connectionBlockingCount,
			Truncated: conflict.connectionBlockingCount > int64(len(conflict.refs)),
		})
	} else {
		httpx.Error(w, http.StatusConflict, conflict.Error())
	}
	return true
}

const (
	evalRemovalBudget    = 10 * time.Second
	evalRemovalOwnerWait = 2 * time.Second
)

var errEvalRemovalOwnerBusy = errors.New("eval publication owner lock busy")

func writeEvalRemovalTimeout(w http.ResponseWriter, ctx context.Context, err error) bool {
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) && !errors.Is(err, errEvalRemovalOwnerBusy) {
		return false
	}
	httpx.Error(w, http.StatusServiceUnavailable, "repository or connection removal is busy; retry shortly")
	return true
}

// Serialize with eval settlement before the delete query locks cross-check lead rows.
func (h *Handler) withEvalRemovalFence(ctx context.Context, owner uuid.UUID, remove func(*store.Queries) (int64, error)) (int64, error) {
	begin := h.pool.BeginTx
	if h.evalRemovalBeginTx != nil {
		begin = h.evalRemovalBeginTx
	}
	tx, err := begin(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return 0, err
	}
	defer func() {
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		_ = tx.Rollback(rollbackCtx)
	}()
	q := h.q.WithTx(tx)
	lockCtx, cancel := context.WithTimeout(ctx, evalRemovalOwnerWait)
	err = q.LockEvalOwner(lockCtx, owner)
	lockExpired := errors.Is(lockCtx.Err(), context.DeadlineExceeded)
	cancel()
	if lockExpired {
		return 0, errEvalRemovalOwnerBusy
	}
	if err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	count, err := remove(q)
	if err != nil {
		return 0, err
	}
	return count, tx.Commit(ctx)
}

// evalPublicationCredential is called only with the locked owner connection.
func (h *Handler) evalPublicationCredential(conn store.ForgeConnection) (forge.CodeHost, string, error) {
	plain, err := h.box.Open(conn.TokenCiphertext)
	if err != nil {
		return nil, "", err
	}
	defer clear(plain)
	token := string(plain)
	code, err := h.svc.ForgeForToken(forge.Type(conn.ForgeType), conn.BaseUrl, token)
	if err != nil {
		return nil, "", err
	}
	return code, token, nil
}
