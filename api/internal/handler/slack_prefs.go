package handler

// slack_prefs.go serves the owner's Slack notification preferences (PRD #4849): GET and PUT
// /api/me/slack/prefs. The routes are mounted RequireUser in mountSlackRoutes so the CLI works over
// a uzc_ Bearer; the PUT additionally refuses the read-only admin_ro token class.

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/clitoken"
	"github.com/vtmocanu/uzi/api/internal/httpx"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// slackPrefsDTO maps a stored row to the wire shape, so the GET and the PUT never drift.
func slackPrefsDTO(row store.SlackNotifyPref) apitypes.SlackNotifyPrefsDTO {
	return apitypes.SlackNotifyPrefsDTO{
		Outcome:    row.Outcome,
		Progress:   row.Progress,
		Health:     row.Health,
		Automation: row.Automation,
	}
}

// GetMySlackPrefs returns the caller's own preferences, or the defaults (every class pings)
// when none are saved. Identity is the session or token user, never the request.
func (h *Handler) GetMySlackPrefs(w http.ResponseWriter, r *http.Request) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	row, err := h.q.GetSlackNotifyPrefs(r.Context(), user.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.JSON(w, http.StatusOK, apitypes.DefaultSlackNotifyPrefs())
		return
	}
	if err != nil {
		slog.Error("get slack notify prefs", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	httpx.JSON(w, http.StatusOK, slackPrefsDTO(row))
}

// slackPrefAllowed lists the values each configurable class accepts over the API. digest_only is
// admitted by the store CHECK but refused here until the digest work (#4850) lands.
var slackPrefAllowed = map[string][]string{
	"outcome":    {apitypes.SlackNotifyPing, apitypes.SlackNotifyCardOnly},
	"progress":   {apitypes.SlackNotifyPing, apitypes.SlackNotifyCardOnly},
	"health":     {apitypes.SlackNotifyPing, apitypes.SlackNotifyCardOnly},
	"automation": {apitypes.SlackNotifyPing, apitypes.SlackNotifyOff},
}

// slackPrefParam validates one optional field and returns its upsert argument: a valid Text for a
// given value, NULL (keep the stored value) for an omitted one. The message is empty when valid.
func slackPrefParam(field string, v *string) (pgtype.Text, string) {
	if v == nil {
		return pgtype.Text{}, ""
	}
	allowed := slackPrefAllowed[field]
	for _, a := range allowed {
		if *v == a {
			return pgtype.Text{String: *v, Valid: true}, ""
		}
	}
	return pgtype.Text{}, field + " must be one of: " + allowed[0] + ", " + allowed[1]
}

// PutMySlackPrefs saves a partial update of the caller's preferences: a field that is present
// replaces that class, an omitted field keeps its stored value. Own-user only. An admin_ro (uza_)
// token is refused because that token class is read-only.
func (h *Handler) PutMySlackPrefs(w http.ResponseWriter, r *http.Request) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	if cred, ok := mw.CLICredentialFromContext(r.Context()); ok && cred.Scope == clitoken.ScopeAdminRO {
		httpx.Error(w, http.StatusForbidden, "read-only token cannot change Slack notification preferences")
		return
	}
	var req struct {
		Outcome    *string `json:"outcome"`
		Progress   *string `json:"progress"`
		Health     *string `json:"health"`
		Automation *string `json:"automation"`
	}
	if err := httpx.DecodeJSONStrict(r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Outcome == nil && req.Progress == nil && req.Health == nil && req.Automation == nil {
		httpx.Error(w, http.StatusBadRequest, "at least one of outcome, progress, health or automation is required")
		return
	}
	var arg store.UpsertSlackNotifyPrefsParams
	arg.UserID = user.ID
	for _, f := range []struct {
		name string
		in   *string
		out  *pgtype.Text
	}{
		{"outcome", req.Outcome, &arg.Outcome},
		{"progress", req.Progress, &arg.Progress},
		{"health", req.Health, &arg.Health},
		{"automation", req.Automation, &arg.Automation},
	} {
		param, msg := slackPrefParam(f.name, f.in)
		if msg != "" {
			httpx.Error(w, http.StatusBadRequest, msg)
			return
		}
		*f.out = param
	}
	row, err := h.q.UpsertSlackNotifyPrefs(r.Context(), arg)
	if err != nil {
		slog.Error("upsert slack notify prefs", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	httpx.JSON(w, http.StatusOK, slackPrefsDTO(row))
}
