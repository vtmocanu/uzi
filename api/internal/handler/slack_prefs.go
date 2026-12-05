package handler

// slack_prefs.go serves the owner's Slack notification preferences (PRD #4849, #4850): GET and PUT
// /api/me/slack/prefs. The routes are mounted RequireUser in mountSlackRoutes so the CLI works over
// a uzc_ Bearer; the PUT additionally refuses the read-only admin_ro token class.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/clitoken"
	"github.com/vtmocanu/uzi/api/internal/httpx"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/slacksvc"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// slackTZRefreshTimeout bounds the one best-effort Slack time zone fetch a PUT that sets quiet
// hours may wait for. The save has already committed by then; a slow or failing Slack only means
// the response shows the UTC fallback until the next fetch.
const slackTZRefreshTimeout = 5 * time.Second

// slackQuietClock renders a stored quiet time as "HH:MM"; a NULL time is "" (quiet hours off).
func slackQuietClock(t pgtype.Time) string {
	if !t.Valid {
		return ""
	}
	minutes := t.Microseconds / int64(time.Minute/time.Microsecond)
	return fmt.Sprintf("%02d:%02d", minutes/60, minutes%60)
}

// slackDigestClock renders the stored daily digest time as the wire value: "HH:MM", or nil (JSON
// null) when the digest is off.
func slackDigestClock(t pgtype.Time) *string {
	if !t.Valid {
		return nil
	}
	s := slackQuietClock(t)
	return &s
}

// parseSlackQuietClock reads a quiet time sent as exactly "HH:MM": two digits, a colon, two
// digits, 00:00 to 23:59. "7:00", "24:00", "22:00:00" and a time zone suffix are all refused, so
// the stored value (minute precision, below 24:00) is the value that was sent.
func parseSlackQuietClock(s string) (pgtype.Time, bool) {
	if len(s) != 5 || s[2] != ':' {
		return pgtype.Time{}, false
	}
	digit := func(c byte) (int, bool) { return int(c - '0'), c >= '0' && c <= '9' }
	h1, ok1 := digit(s[0])
	h2, ok2 := digit(s[1])
	m1, ok3 := digit(s[3])
	m2, ok4 := digit(s[4])
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return pgtype.Time{}, false
	}
	hh, mm := h1*10+h2, m1*10+m2
	if hh > 23 || mm > 59 {
		return pgtype.Time{}, false
	}
	return pgtype.Time{Microseconds: int64(hh*60+mm) * int64(time.Minute/time.Microsecond), Valid: true}, true
}

// slackPrefsDTO maps a stored row to the wire shape with the UTC fallback zone: the PUT's own
// upsert result carries no zone. A response that should carry the owner's zone is built from the
// context row (slackPrefsFromContext).
func slackPrefsDTO(row store.SlackNotifyPref) apitypes.SlackNotifyPrefsDTO {
	dto := apitypes.DefaultSlackNotifyPrefs()
	dto.Outcome = row.Outcome
	dto.Progress = row.Progress
	dto.Health = row.Health
	dto.Automation = row.Automation
	dto.QuietStart = slackQuietClock(row.QuietStart)
	dto.QuietEnd = slackQuietClock(row.QuietEnd)
	dto.DecisionsRespectQuiet = row.DecisionsRespectQuiet
	dto.DigestAt = slackDigestClock(row.DigestAt)
	dto.ShowRunDetails = row.ShowRunDetails
	return dto
}

// slackPrefsFromContext maps the one-read notification context (preferences, or the defaults when
// none are saved, plus the owner's fenced Slack zone) to the wire shape, so the GET and the PUT
// never drift. The echoed zone is what quiet hours are read in: the Slack zone when one is stored
// for the current link and loads, else UTC.
func slackPrefsFromContext(row store.GetSlackNotifyContextRow) apitypes.SlackNotifyPrefsDTO {
	_, name, source := slacksvc.EffectiveTZ(row.FencedTz)
	return apitypes.SlackNotifyPrefsDTO{
		Outcome:               row.Outcome,
		Progress:              row.Progress,
		Health:                row.Health,
		Automation:            row.Automation,
		QuietStart:            slackQuietClock(row.QuietStart),
		QuietEnd:              slackQuietClock(row.QuietEnd),
		DecisionsRespectQuiet: row.DecisionsRespectQuiet,
		DigestAt:              slackDigestClock(row.DigestAt),
		ShowRunDetails:        row.ShowRunDetails,
		TZ:                    name,
		TZSource:              source,
	}
}

// GetMySlackPrefs returns the caller's own preferences, or the defaults (every class pings, no
// quiet hours) when none are saved, with the zone their quiet hours are read in. Identity is the
// session or token user, never the request.
func (h *Handler) GetMySlackPrefs(w http.ResponseWriter, r *http.Request) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	row, err := h.q.GetSlackNotifyContext(r.Context(), user.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		httpx.JSON(w, http.StatusOK, apitypes.DefaultSlackNotifyPrefs())
		return
	}
	if err != nil {
		slog.Error("get slack notify context", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	httpx.JSON(w, http.StatusOK, slackPrefsFromContext(row))
}

// slackPrefAllowed lists the values each configurable class accepts over the API. digest_only is
// accepted for automation only; the store CHECK additionally requires a digest time to be set
// (PutMySlackPrefs maps that refusal to a 400).
var slackPrefAllowed = map[string][]string{
	"outcome":    {apitypes.SlackNotifyPing, apitypes.SlackNotifyCardOnly},
	"progress":   {apitypes.SlackNotifyPing, apitypes.SlackNotifyCardOnly},
	"health":     {apitypes.SlackNotifyPing, apitypes.SlackNotifyCardOnly},
	"automation": {apitypes.SlackNotifyPing, apitypes.SlackNotifyOff, apitypes.SlackNotifyDigestOnly},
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
	return pgtype.Text{}, field + " must be one of: " + strings.Join(allowed, ", ")
}

// slackQuietParams validates the quiet-hours fields of a PUT and returns the upsert arguments.
// Omitted (both nil) keeps the stored window. The two times are one setting: sending only one is
// refused; both "" clears the window; otherwise each must be "HH:MM" and they must differ. The
// message is empty when valid.
func slackQuietParams(start, end *string) (setQuiet bool, qs, qe pgtype.Time, msg string) {
	if start == nil && end == nil {
		return false, pgtype.Time{}, pgtype.Time{}, ""
	}
	if start == nil || end == nil {
		return false, pgtype.Time{}, pgtype.Time{}, "quiet_start and quiet_end must be sent together"
	}
	if *start == "" && *end == "" {
		return true, pgtype.Time{}, pgtype.Time{}, ""
	}
	if (*start == "") != (*end == "") {
		return false, pgtype.Time{}, pgtype.Time{}, "quiet_start and quiet_end must both be times, or both empty to turn quiet hours off"
	}
	qs, ok := parseSlackQuietClock(*start)
	if !ok {
		return false, pgtype.Time{}, pgtype.Time{}, "quiet_start must be a time as HH:MM, from 00:00 to 23:59"
	}
	qe, ok = parseSlackQuietClock(*end)
	if !ok {
		return false, pgtype.Time{}, pgtype.Time{}, "quiet_end must be a time as HH:MM, from 00:00 to 23:59"
	}
	if qs == qe {
		return false, pgtype.Time{}, pgtype.Time{}, "quiet_start and quiet_end must be different times"
	}
	return true, qs, qe, ""
}

// slackDigestParams reads the digest_at field of a PUT, which keeps presence: an absent key keeps the
// stored time (setDigest false), JSON null or "" turns the digest off, "HH:MM" sets it (the same
// exact-form rule as quiet hours), and any other JSON value is refused. The message is empty when
// valid.
func slackDigestParams(raw json.RawMessage) (setDigest bool, at pgtype.Time, msg string) {
	const bad = "digest_at must be a time as HH:MM, from 00:00 to 23:59, or null to turn the daily digest off"
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return false, pgtype.Time{}, ""
	}
	if bytes.Equal(raw, []byte("null")) {
		return true, pgtype.Time{}, ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return false, pgtype.Time{}, bad
	}
	if s == "" {
		return true, pgtype.Time{}, ""
	}
	at, ok := parseSlackQuietClock(s)
	if !ok {
		return false, pgtype.Time{}, bad
	}
	return true, at, ""
}

// slackTZNeedsFetch reports whether the owner's Slack zone has never been fetched for the Slack
// account they are linked to now: the link is confirmed and no attempt (a stored zone, or a failed
// fetch) is recorded for the current resolved id. Once an attempt exists the daily refresh is the
// notifier's, not a settings save's.
func slackTZNeedsFetch(row store.GetSlackNotifyContextRow) bool {
	if !row.SlackLinkConfirmedAt.Valid || !row.SlackResolvedID.Valid || row.SlackResolvedID.String == "" {
		return false
	}
	return !row.SlackTzFetchedAt.Valid || !row.SlackTzForID.Valid || row.SlackTzForID.String != row.SlackResolvedID.String
}

// refreshSlackTZAfterSave fetches the owner's Slack zone once, best effort, so the response to a
// PUT that set quiet hours or a digest time carries the zone they will be read in. It runs only when a refresher is
// wired and the owner has no fetch attempt for the current Slack id (so repeated saves add no
// fetches), bounded by slackTZRefreshTimeout; an error is logged and the response then shows the
// fallback. It reports whether a fetch was attempted.
func (h *Handler) refreshSlackTZAfterSave(ctx context.Context, userID uuid.UUID, row store.GetSlackNotifyContextRow) bool {
	if h.slackTZRefresher == nil || !slackTZNeedsFetch(row) {
		return false
	}
	fetchCtx, cancel := context.WithTimeout(ctx, slackTZRefreshTimeout)
	defer cancel()
	if err := h.slackTZRefresher(fetchCtx, userID); err != nil {
		slog.Warn("refresh slack time zone after prefs save", "error", err)
	}
	return true
}

// PutMySlackPrefs saves a partial update of the caller's preferences: a field that is present
// replaces that setting, an omitted field keeps its stored value. Own-user only. An admin_ro
// (uza_) token is refused because that token class is read-only.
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
		Outcome               *string `json:"outcome"`
		Progress              *string `json:"progress"`
		Health                *string `json:"health"`
		Automation            *string `json:"automation"`
		QuietStart            *string `json:"quiet_start"`
		QuietEnd              *string `json:"quiet_end"`
		DecisionsRespectQuiet *bool   `json:"decisions_respect_quiet"`
		// DigestAt keeps presence: a plain *string cannot tell an absent key (keep) from a null
		// (turn the digest off).
		DigestAt       json.RawMessage `json:"digest_at"`
		ShowRunDetails *bool           `json:"show_run_details"`
	}
	if err := httpx.DecodeJSONStrict(r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Outcome == nil && req.Progress == nil && req.Health == nil && req.Automation == nil &&
		req.QuietStart == nil && req.QuietEnd == nil && req.DecisionsRespectQuiet == nil && len(req.DigestAt) == 0 &&
		req.ShowRunDetails == nil {
		httpx.Error(w, http.StatusBadRequest,
			"at least one of outcome, progress, health, automation, quiet_start with quiet_end, decisions_respect_quiet, digest_at, or show_run_details is required")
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
	setQuiet, quietStart, quietEnd, msg := slackQuietParams(req.QuietStart, req.QuietEnd)
	if msg != "" {
		httpx.Error(w, http.StatusBadRequest, msg)
		return
	}
	arg.SetQuiet, arg.QuietStart, arg.QuietEnd = setQuiet, quietStart, quietEnd
	if req.DecisionsRespectQuiet != nil {
		arg.DecisionsRespectQuiet = pgtype.Bool{Bool: *req.DecisionsRespectQuiet, Valid: true}
	}
	setDigest, digestAt, msg := slackDigestParams(req.DigestAt)
	if msg != "" {
		httpx.Error(w, http.StatusBadRequest, msg)
		return
	}
	arg.SetDigest, arg.DigestAt = setDigest, digestAt
	if req.ShowRunDetails != nil {
		arg.ShowRunDetails = pgtype.Bool{Bool: *req.ShowRunDetails, Valid: true}
	}
	row, err := h.q.UpsertSlackNotifyPrefs(r.Context(), arg)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23514" && pgErr.ConstraintName == "slack_notify_prefs_digest_only_check" {
			// The final row would pair automation = digest_only with no digest time: either this
			// request chose digest_only without one on file, or it cleared the time while the stored
			// automation is digest_only. Nothing was written.
			if req.Automation != nil && *req.Automation == apitypes.SlackNotifyDigestOnly {
				httpx.Error(w, http.StatusBadRequest, "Set a daily digest time before choosing Digest only for automation")
			} else {
				httpx.Error(w, http.StatusBadRequest, "Choose Ping me or Off for automation first")
			}
			return
		}
		if errors.As(err, &pgErr) && pgErr.Code == "23514" {
			// A CHECK refused the final row: a concurrent save left a combination the table does not
			// allow. Nothing was written; the owner reloads and saves again.
			httpx.Error(w, http.StatusConflict, "your Slack notification settings changed while saving; reload and try again")
			return
		}
		slog.Error("upsert slack notify prefs", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	// The save committed. Read the owner's zone (one read), fetching it from Slack first when this
	// save set quiet hours or a digest time and no fetch was ever tried for their current Slack account. A read that
	// fails after a committed save is not an error to the owner: the response then carries the
	// saved preferences with the UTC fallback zone.
	ctxRow, err := h.q.GetSlackNotifyContext(r.Context(), user.ID)
	if err == nil && (setQuiet && quietStart.Valid || setDigest && digestAt.Valid) && h.refreshSlackTZAfterSave(r.Context(), user.ID, ctxRow) {
		ctxRow, err = h.q.GetSlackNotifyContext(r.Context(), user.ID)
	}
	if err != nil {
		slog.Error("read slack notify context after prefs save", "error", err)
		httpx.JSON(w, http.StatusOK, slackPrefsDTO(row))
		return
	}
	httpx.JSON(w, http.StatusOK, slackPrefsFromContext(ctxRow))
}
