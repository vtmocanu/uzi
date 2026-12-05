package uzicli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
)

// client_account.go holds the account verbs (whoami / login / token / memory /
// version / self settings) of the Client/HTTPClient split out of client.go (PRD #1017).

func (c *HTTPClient) Whoami(ctx context.Context) (apitypes.UserDTO, error) {
	var env struct {
		User apitypes.UserDTO `json:"user"`
	}
	if err := c.get(ctx, "/api/auth/me", &env); err != nil {
		return apitypes.UserDTO{}, err
	}
	return env.User, nil
}

// WhoamiVault decodes the SAME GET /api/auth/me response as Whoami, but reads the
// sibling top-level `vault` object the response also carries and returns `locked`
// (PRD #1251 M2). An unprotected vault is off and never locked, regardless of
// vault.unlocked. Otherwise vault.unlocked is decoded as a *bool so ABSENT (a pre-vault server,
// which sends no `vault`) reads as unlocked rather than as `false` — a nil pointer
// yields locked=false, so an older server never shows a spurious lock. This mirrors
// the web client's absent-⇒-unlocked convention (web/src/auth/AuthContext.tsx). The
// viewer identity rides back too, off the same reply, for the admin-board own-run
// scoping a later milestone needs.
func (c *HTTPClient) WhoamiVault(ctx context.Context) (apitypes.UserDTO, bool, error) {
	var env struct {
		User  apitypes.UserDTO `json:"user"`
		Vault struct {
			Mode     string `json:"mode"`
			Unlocked *bool  `json:"unlocked"`
		} `json:"vault"`
	}
	if err := c.get(ctx, "/api/auth/me", &env); err != nil {
		return apitypes.UserDTO{}, false, err
	}
	locked := env.Vault.Mode != "unprotected" && env.Vault.Unlocked != nil && !*env.Vault.Unlocked
	return env.User, locked, nil
}

func (c *HTTPClient) ListSecrets(ctx context.Context) ([]apitypes.SecretDTO, error) {
	var env struct {
		Secrets []apitypes.SecretDTO `json:"secrets"`
	}
	if err := c.get(ctx, "/api/me/secrets", &env); err != nil {
		return nil, err
	}
	return env.Secrets, nil
}

// TestSecret probes one owned credential using the server's safe result vocabulary.
func (c *HTTPClient) TestSecret(ctx context.Context, kind, id string) (apitypes.SecretTestResult, error) {
	var result apitypes.SecretTestResult
	path := "/api/me/secrets/" + url.PathEscape(kind) + "/" + url.PathEscape(id) + "/test"
	if err := c.postJSON(ctx, path, nil, &result); err != nil {
		return apitypes.SecretTestResult{}, err
	}
	return result, nil
}

func (c *HTTPClient) SetTokenAutoEligible(ctx context.Context, id string, eligible bool) (apitypes.SecretDTO, error) {
	body := struct {
		AutoEligible bool `json:"auto_eligible"`
	}{AutoEligible: eligible}
	var env struct {
		Secret apitypes.SecretDTO `json:"secret"`
	}
	if err := c.patch(ctx, "/api/me/secrets/anthropic_token/"+url.PathEscape(id)+"/auto-eligible", body, &env); err != nil {
		return apitypes.SecretDTO{}, err
	}
	return env.Secret, nil
}

func (c *HTTPClient) SetCodexAutoEligible(ctx context.Context, id string, eligible bool) (apitypes.SecretDTO, error) {
	body := struct {
		AutoEligible bool `json:"auto_eligible"`
	}{AutoEligible: eligible}
	var resp struct {
		Secret apitypes.SecretDTO `json:"secret"`
	}
	if err := c.patch(ctx, "/api/me/secrets/codex_auth/"+url.PathEscape(id)+"/auto-eligible", body, &resp); err != nil {
		return apitypes.SecretDTO{}, err
	}
	return resp.Secret, nil
}

func (c *HTTPClient) SetCodexAccountMode(ctx context.Context, mode string) (string, error) {
	body := struct {
		Mode string `json:"codex_account_mode"`
	}{Mode: mode}
	var resp struct {
		Mode string `json:"codex_account_mode"`
	}
	if err := c.put(ctx, "/api/me/codex-account-mode", body, &resp); err != nil {
		return "", err
	}
	return resp.Mode, nil
}

func (c *HTTPClient) SetHarnessOverflowEnabled(ctx context.Context, enabled bool) (bool, error) {
	body := struct {
		Enabled bool `json:"harness_overflow_enabled"`
	}{Enabled: enabled}
	var resp struct {
		Enabled bool `json:"harness_overflow_enabled"`
	}
	if err := c.put(ctx, "/api/me/harness-overflow", body, &resp); err != nil {
		return false, err
	}
	return resp.Enabled, nil
}

func (c *HTTPClient) SelfUsage(ctx context.Context) (apitypes.SelfUsageDTO, error) {
	var out apitypes.SelfUsageDTO
	if err := c.get(ctx, "/api/usage", &out); err != nil {
		return apitypes.SelfUsageDTO{}, err
	}
	return out, nil
}

func (c *HTTPClient) SelfRateLimits(ctx context.Context) ([]apitypes.TokenRateLimitDTO, error) {
	var env struct {
		Tokens []apitypes.TokenRateLimitDTO `json:"tokens"`
	}
	if err := c.get(ctx, "/api/me/rate-limits", &env); err != nil {
		return nil, err
	}
	return env.Tokens, nil
}

// SelfCodexRateLimits returns the caller's OWN per-account Codex rate-limit meters
// (PRD #1209 M3): GET /api/me/codex-rate-limits, decoding the {accounts:[...]} envelope.
// Mirrors SelfRateLimits' request+decode idiom; the Codex meters carry a NESTED bucket
// shape (per apitypes.CodexAccountRateLimitDTO) rather than Anthropic's flat 5h/7d pair.
func (c *HTTPClient) SelfCodexRateLimits(ctx context.Context) ([]apitypes.CodexAccountRateLimitDTO, error) {
	var env struct {
		Accounts []apitypes.CodexAccountRateLimitDTO `json:"accounts"`
	}
	if err := c.get(ctx, "/api/me/codex-rate-limits", &env); err != nil {
		return nil, err
	}
	return env.Accounts, nil
}

func (c *HTTPClient) GetMySettings(ctx context.Context) (apitypes.UserSettingsDTO, error) {
	var env struct {
		Settings apitypes.UserSettingsDTO `json:"settings"`
	}
	if err := c.get(ctx, "/api/me/settings", &env); err != nil {
		return apitypes.UserSettingsDTO{}, err
	}
	return env.Settings, nil
}

func (c *HTTPClient) GetEffectiveSettings(ctx context.Context) (apitypes.EffectiveSettingsDTO, error) {
	var out apitypes.EffectiveSettingsDTO
	if err := c.get(ctx, "/api/me/effective-settings", &out); err != nil {
		return apitypes.EffectiveSettingsDTO{}, err
	}
	return out, nil
}

// ModelSettingsResult is the 200 reply of PUT /api/me/model-settings: the decoded settings and the
// server's envelope exactly as sent, so `--json` prints what the server said.
type ModelSettingsResult struct {
	Settings apitypes.UserSettingsDTO
	Raw      json.RawMessage
}

// errModelSettingsUnsupported is the refusal for a server that predates PUT /api/me/model-settings.
const errModelSettingsUnsupported = "this server does not support CLI model-setting writes; upgrade the server"

// unsupportedRouteError maps a 404 or 405 that carries no JSON {"error"} message to an
// ExitGeneric "upgrade the server" error with the given text, and returns nil for every other
// response. A route a server lacks answers the router's text/plain 404 or an empty 405, while a
// handler that exists answers a JSON error body, so only the former means "older server". Callers
// whose route can legitimately answer a JSON 404 (a missing resource) keep it as a not-found.
func unsupportedRouteError(status int, body []byte, message string) *ExitError {
	if (status == http.StatusNotFound || status == http.StatusMethodNotAllowed) && serverErrMsg(body) == "" {
		return Exitf(ExitGeneric, "%s", message)
	}
	return nil
}

func (c *HTTPClient) PutModelSettings(ctx context.Context, patch map[string]*string) (ModelSettingsResult, error) {
	return c.putModelSettingsBody(ctx, patch)
}

// CrossCheckPinWire is the wire form of one cross_check_pins cell of PUT /api/me/model-settings: a
// member present in Members is sent (nil is JSON null, a clear) and an absent member is left alone.
type CrossCheckPinWire struct {
	Stage   string
	Harness string
	Members map[string]*string
}

// MarshalJSON renders {"stage":..,"harness":..,<member>:<string|null>...}.
func (p CrossCheckPinWire) MarshalJSON() ([]byte, error) {
	cell := map[string]any{"stage": p.Stage, "harness": p.Harness}
	for k, v := range p.Members {
		cell[k] = v
	}
	return json.Marshal(cell)
}

func (c *HTTPClient) PutCrossCheckPins(ctx context.Context, cells []CrossCheckPinWire) (ModelSettingsResult, error) {
	return c.putModelSettingsBody(ctx, map[string][]CrossCheckPinWire{"cross_check_pins": cells})
}

func (c *HTTPClient) putModelSettingsBody(ctx context.Context, patch any) (ModelSettingsResult, error) {
	const path = "/api/me/model-settings"
	resp, body, err := c.doJSONRead(ctx, http.MethodPut, path, patch)
	if err != nil {
		return ModelSettingsResult{}, err
	}
	if resp.StatusCode/100 != 2 {
		if e := unsupportedRouteError(resp.StatusCode, body, errModelSettingsUnsupported); e != nil {
			return ModelSettingsResult{}, e
		}
		return ModelSettingsResult{}, statusError(resp.StatusCode, body, resp.Header.Get("Retry-After"))
	}
	var env struct {
		Settings *apitypes.UserSettingsDTO `json:"settings"`
	}
	if err := json.Unmarshal(body, &env); err != nil || env.Settings == nil {
		return ModelSettingsResult{}, Exitf(ExitGeneric, "malformed response from uzi (%s)", path)
	}
	return ModelSettingsResult{Settings: *env.Settings, Raw: json.RawMessage(body)}, nil
}

func (c *HTTPClient) PreviewScheduleSettings(ctx context.Context, scheduleID string) (apitypes.ScheduleSettingsPreviewDTO, error) {
	body := struct {
		ScheduleID string `json:"schedule_id"`
	}{ScheduleID: scheduleID}
	var out apitypes.ScheduleSettingsPreviewDTO
	if err := c.postJSON(ctx, "/api/me/effective-settings/schedule-preview", body, &out); err != nil {
		return apitypes.ScheduleSettingsPreviewDTO{}, err
	}
	return out, nil
}

func (c *HTTPClient) SetUsageReserve(ctx context.Context, thresholdPct *int, pauseRunning bool) (apitypes.UserDTO, error) {
	// threshold_pct is always present (null = off): the server rejects an absent field.
	body := struct {
		ThresholdPct *int `json:"threshold_pct"`
		PauseRunning bool `json:"pause_running"`
	}{ThresholdPct: thresholdPct, PauseRunning: pauseRunning}
	var env struct {
		User apitypes.UserDTO `json:"user"`
	}
	if err := c.put(ctx, "/api/me/usage-reserve", body, &env); err != nil {
		return apitypes.UserDTO{}, err
	}
	return env.User, nil
}

func (c *HTTPClient) SetWeeklyWarningMargin(ctx context.Context, marginPts int) (int, error) {
	body := struct {
		MarginPts int `json:"margin_pts"`
	}{MarginPts: marginPts}
	var out struct {
		Pts *int `json:"weekly_warning_margin_pts"`
	}
	if err := c.put(ctx, "/api/me/weekly-warning-margin", body, &out); err != nil {
		return 0, err
	}
	if out.Pts == nil {
		return 0, Exitf(ExitGeneric, "malformed response from uzi (/api/me/weekly-warning-margin)")
	}
	return *out.Pts, nil
}

// SlackPrefsUpdate is the PUT /api/me/slack/prefs body (PRD #4849, #4850). A nil field is omitted
// from the JSON, which tells the server to keep that stored value.
//
// QuietStart and QuietEnd travel together: "HH:MM" each, or "" for both to turn quiet hours off.
// omitempty on a pointer drops only a nil pointer, so a pointer to "" is still sent, which is what
// turning quiet hours off needs. DigestAt works the same way: "HH:MM" sets the daily digest time and
// a pointer to "" turns the digest off (the server reads "" like null).
type SlackPrefsUpdate struct {
	Outcome               *string `json:"outcome,omitempty"`
	Progress              *string `json:"progress,omitempty"`
	Health                *string `json:"health,omitempty"`
	Automation            *string `json:"automation,omitempty"`
	QuietStart            *string `json:"quiet_start,omitempty"`
	QuietEnd              *string `json:"quiet_end,omitempty"`
	DecisionsRespectQuiet *bool   `json:"decisions_respect_quiet,omitempty"`
	DigestAt              *string `json:"digest_at,omitempty"`
	ShowRunDetails        *bool   `json:"show_run_details,omitempty"`
}

// SlackPrefsReply is the GET and PUT /api/me/slack/prefs answer: the DTO plus whether the server
// sent the digest_at key at all. The DTO alone cannot say: a JSON null (the digest is off) and an
// absent key (a server that predates the daily digest) both leave DigestAt nil. Output that claims
// "off" must check DigestReported first.
type SlackPrefsReply struct {
	apitypes.SlackNotifyPrefsDTO
	DigestReported bool `json:"-"`
}

// UnmarshalJSON decodes the DTO and then probes the same body for the digest_at key, which is the
// side decode that keeps null (off) apart from absent (an older server).
func (r *SlackPrefsReply) UnmarshalJSON(b []byte) error {
	var dto apitypes.SlackNotifyPrefsDTO
	if err := json.Unmarshal(b, &dto); err != nil {
		return err
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(b, &keys); err != nil {
		return err
	}
	_, reported := keys["digest_at"]
	*r = SlackPrefsReply{SlackNotifyPrefsDTO: dto, DigestReported: reported}
	return nil
}

func (c *HTTPClient) GetMySlackPrefs(ctx context.Context) (SlackPrefsReply, error) {
	var out SlackPrefsReply
	if err := c.get(ctx, "/api/me/slack/prefs", &out); err != nil {
		return SlackPrefsReply{}, err
	}
	return out, nil
}

func (c *HTTPClient) SetMySlackPrefs(ctx context.Context, req SlackPrefsUpdate) (SlackPrefsReply, error) {
	var out SlackPrefsReply
	if err := c.put(ctx, "/api/me/slack/prefs", req, &out); err != nil {
		return SlackPrefsReply{}, err
	}
	return out, nil
}

func (c *HTTPClient) ListMemory(ctx context.Context) ([]apitypes.AgentMemoryDTO, error) {
	var env struct {
		Memories []apitypes.AgentMemoryDTO `json:"memories"`
	}
	if err := c.get(ctx, "/api/me/memory", &env); err != nil {
		return nil, err
	}
	return env.Memories, nil
}

func (c *HTTPClient) DeleteMemory(ctx context.Context, id string) error {
	return c.del(ctx, "/api/me/memory/"+url.PathEscape(id))
}

// BuildInfo reads GET /api/version. The response is decoded into the SHARED
// apitypes.BuildInfoDTO rather than a CLI-local struct, which is what keeps
// "unknown" distinguishable from zero for the fields that carry that distinction:
// Commits and UptimeSeconds are pointers, and Commit and BuiltAt are omitempty, so
// an unstamped server's absent values stay absent through `uzi version --json`. A
// local struct with plain int fields would render a dev server as commits 0 and
// uptime 0 — a build claiming to know things it does not, which is precisely what
// the server side of this PRD spent a pointer to prevent.
//
// FOUNDED IS THE EXCEPTION, and the boundary is worth stating because the sentence
// above is otherwise one field too broad. Founded has no omitempty — deliberately,
// since the server always sends it and TestBuildInfoDTOTags pins version+founded as
// the always-present pair. Against a PRE-#175 server, which sends neither, the
// decode leaves it "" and re-marshalling emits `"founded": ""`: present-but-empty,
// the one place this response conflates unknown with empty. Adding omitempty would
// fix the rollout-window cosmetic by changing the server's contract, which is the
// wrong trade. The window closes when the server is upgraded.
//
// Confined to --json. The text path skips empty values (serverRows in
// cmd/uzi/version.go), so it already prints nothing for an unknown founded.
// Measured against a server returning `{"version":"0.11.11"}`: --json emits
// `"founded": ""` while the text output shows only the version line.
func (c *HTTPClient) BuildInfo(ctx context.Context) (apitypes.BuildInfoDTO, error) {
	var out apitypes.BuildInfoDTO
	if err := c.get(ctx, "/api/version", &out); err != nil {
		return apitypes.BuildInfoDTO{}, err
	}
	return out, nil
}

func (c *HTTPClient) StartCLIAuth(ctx context.Context, challenge, clientDesc string) (CLIAuthStartResult, error) {
	reqBody := map[string]string{"code_challenge": challenge, "client_desc": clientDesc}
	var out struct {
		RequestID string `json:"request_id"`
		UserCode  string `json:"user_code"`
		ExpiresIn int    `json:"expires_in"`
		Interval  int    `json:"interval"`
	}
	if err := c.postJSON(ctx, "/api/auth/cli/start", reqBody, &out); err != nil {
		return CLIAuthStartResult{}, err
	}
	return CLIAuthStartResult{
		RequestID: out.RequestID,
		UserCode:  out.UserCode,
		ExpiresIn: out.ExpiresIn,
		Interval:  out.Interval,
	}, nil
}

func (c *HTTPClient) PollCLIAuth(ctx context.Context, requestID, verifier string) (CLIAuthPollResult, error) {
	reqBody := map[string]string{"request_id": requestID, "verifier": verifier}
	resp, body, err := c.doJSONRead(ctx, http.MethodPost, "/api/auth/cli/poll", reqBody)
	if err != nil {
		return CLIAuthPollResult{}, err
	}
	switch resp.StatusCode {
	case http.StatusOK:
		// 200 {token, user} — approved and minted, returned once. Store, never print.
		var out struct {
			Token string           `json:"token"`
			User  apitypes.UserDTO `json:"user"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			return CLIAuthPollResult{}, Exitf(ExitGeneric, "malformed login response from uzi: %v", err)
		}
		return CLIAuthPollResult{Status: CLIAuthAuthorized, Token: out.Token, User: out.User}, nil
	case http.StatusAccepted:
		// 202 {status:"pending"} — keep polling.
		return CLIAuthPollResult{Status: CLIAuthPending}, nil
	case http.StatusGone:
		// 410 {status:"expired"|"denied"|"consumed"} — terminal, stop.
		return CLIAuthPollResult{Status: CLIAuthTerminal, Reason: pollStatusField(body)}, nil
	default:
		// 400/401/429/5xx etc. — map to the documented exit code (auth/usage/...).
		return CLIAuthPollResult{}, statusError(resp.StatusCode, body, resp.Header.Get("Retry-After"))
	}
}

// pollStatusField pulls {"status": "..."} from a poll reply, defaulting to
// "expired" when absent — the request_id is not a secret, so a missing/opaque
// terminal body reads as expired rather than leaking existence.
func pollStatusField(body []byte) string {
	var s struct {
		Status string `json:"status"`
	}
	if json.Unmarshal(body, &s) == nil && strings.TrimSpace(s.Status) != "" {
		return s.Status
	}
	return "expired"
}
