// Package config loads and validates runtime configuration from the
// environment. It fails loud at boot on an unsafe or missing JWT secret so a
// misconfigured deployment never silently runs with guessable credentials.
package config

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vtmocanu/uzi/api/internal/auth"
	"github.com/vtmocanu/uzi/api/internal/autoselect"
	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/providers"
	"github.com/vtmocanu/uzi/api/internal/secretbox"
	"github.com/vtmocanu/uzi/api/internal/settings"
	"github.com/vtmocanu/uzi/api/internal/workersize/builtin"
)

// defaultDBMaxConns is the pgx pool size when neither DB_MAX_CONNS nor the DATABASE_URL
// pool_max_conns parameter sets one. A fixed constant, never derived from runtime.NumCPU.
const defaultDBMaxConns int32 = 20

// resolveDBMaxConns picks the pool size from raw (the DB_MAX_CONNS value) then the dsn's
// pool_max_conns parameter, then defaultDBMaxConns, and reports which one won ("env", "dsn",
// "default"). An invalid raw value is warned about and skipped. A dsn pool_max_conns that is
// present but not a positive int32 returns (0, "dsn"): no override, so store.OpenPool's own
// parse fails boot as before. A dsn pgconn cannot parse is never logged (it holds credentials)
// and falls through to the default.
func resolveDBMaxConns(raw, dsn string) (int32, string) {
	raw = strings.TrimSpace(raw)
	if raw != "" {
		if v, err := strconv.ParseInt(raw, 10, 32); err == nil && v > 0 {
			return int32(v), "env"
		}
		slog.Warn("DB_MAX_CONNS is not a positive 32-bit integer; ignoring it", "value", raw)
	}
	if pc, err := pgconn.ParseConfig(dsn); err == nil {
		if p, ok := pc.RuntimeParams["pool_max_conns"]; ok {
			if v, perr := strconv.ParseInt(p, 10, 32); perr == nil && v > 0 {
				return int32(v), "dsn"
			}
			return 0, "dsn"
		}
	}
	return defaultDBMaxConns, "default"
}

// defaultDBMinIdleConns is the pgx pool idle floor when neither DB_MIN_IDLE_CONNS nor the
// DATABASE_URL pool_min_idle_conns parameter sets one.
const defaultDBMinIdleConns int32 = 2

// resolveDBMinIdleConns picks the pool idle floor from raw (the DB_MIN_IDLE_CONNS value), then
// the dsn's pool_min_idle_conns parameter, then defaultDBMinIdleConns, and reports which one won
// ("env", "dsn", "default"). Zero is valid and disables the floor. An invalid raw value is warned
// about once and skipped. A dsn pool_min_idle_conns that is present but not a non-negative int32
// returns (-1, "dsn"): no override, so the store's own parse fails boot. A dsn pgconn cannot
// parse is never logged (it holds credentials) and falls through to the default.
func resolveDBMinIdleConns(raw, dsn string) (int32, string) {
	raw = strings.TrimSpace(raw)
	if raw != "" {
		if v, err := strconv.ParseInt(raw, 10, 32); err == nil && v >= 0 {
			return int32(v), "env"
		}
		slog.Warn("DB_MIN_IDLE_CONNS is not a non-negative 32-bit integer; ignoring it", "value", raw)
	}
	if pc, err := pgconn.ParseConfig(dsn); err == nil {
		if p, ok := pc.RuntimeParams["pool_min_idle_conns"]; ok {
			if v, perr := strconv.ParseInt(p, 10, 32); perr == nil && v >= 0 {
				return int32(v), "dsn"
			}
			return -1, "dsn"
		}
	}
	return defaultDBMinIdleConns, "default"
}

// Config holds all runtime settings derived from the environment.
type Config struct {
	// EvalGradingEnabled opens admission after every API and maintenance process is upgraded.
	EvalGradingEnabled bool
	// EvalPairedAdmissionEnabled lets new evals request paired admission. Enable it
	// only after every API and maintenance process runs this release (every
	// admission writer is upgraded).
	EvalPairedAdmissionEnabled bool
	// EvalWallExtendEnabled lets the owner extend a running eval's per-trial wall limit
	// (POST /api/evals/{id}/extend). Enable it only after every API process and every
	// worker that can claim an eval trial runs a release that carries eval_wall_extend_v1.
	// While off, an extend that is not a replay answers 409 eval_extend_disabled.
	EvalWallExtendEnabled bool

	// Addr is the TCP address the API listens on (e.g. ":8080").
	Addr string
	// TLSAddr, TLSCertFile and TLSKeyFile configure the OPTIONAL SECOND listener
	// (PRD #58 Decision 4): the same routes, served over TLS, on a separate port.
	//
	// Optional and additive by design. Unset (the compose default) the api binds
	// Addr alone and behaves exactly as it did before this existed. Set, it binds
	// BOTH: the plain listener stays because it is what web's nginx and the kubelet
	// probes speak to (in k8s the api sits behind an in-namespace reverse proxy, so
	// that hop is already policed by the api NetworkPolicy — web pods only), while
	// the TLS listener is the one the hosted workers and the controller dial ACROSS
	// a shared cluster's pod network. That hop carries claim responses holding a
	// decrypted forge PAT and Anthropic token, which is why it does not go in the
	// clear; the two listeners are separate ports precisely so a NetworkPolicy can
	// admit the worker namespace to the TLS one and nothing else.
	//
	// TLSCertFile/TLSKeyFile are PATHS (PEM), not the material — cert-manager
	// delivers the pair as a mounted Secret and rotates it in place, so the files
	// are re-read on rotation rather than snapshotted at boot (see internal/tlsx).
	TLSAddr     string
	TLSCertFile string
	TLSKeyFile  string
	// DatabaseURL is the pgx connection string.
	DatabaseURL string
	// DBMaxConns is the resolved pgx pool size: DB_MAX_CONNS first, then the DATABASE_URL
	// pool_max_conns parameter, then defaultDBMaxConns. 0 means "do not override" (the DSN
	// carried an invalid pool_max_conns, which store.OpenPool rejects at boot).
	DBMaxConns int32
	// DBMaxConnsSource says where DBMaxConns came from: "env", "dsn" or "default".
	DBMaxConnsSource string
	// DBMinIdleConns is the resolved pgx pool idle floor: DB_MIN_IDLE_CONNS first, then the
	// DATABASE_URL pool_min_idle_conns parameter, then defaultDBMinIdleConns. 0 disables the
	// floor; -1 means "do not override" (the DSN carried an invalid pool_min_idle_conns, which
	// the store rejects at boot).
	DBMinIdleConns int32
	// DBMinIdleConnsSource says where DBMinIdleConns came from: "env", "dsn" or "default".
	DBMinIdleConnsSource string
	// JWTSecret is the validated HS256 signing key.
	JWTSecret []byte
	// AuthTokenTTL is the session lifetime and cookie MaxAge.
	AuthTokenTTL time.Duration
	// FrontendOrigin is the user-facing origin; its scheme decides the
	// cookie Secure flag.
	FrontendOrigin string
	// CookieSecure is derived from FrontendOrigin (https => true).
	CookieSecure bool
	// RegistrationEnabled is the registration kill-switch (UZI_REGISTRATION_ENABLED,
	// default true). When false, POST /api/auth/register returns 403 and the SPA
	// hides the register form; login is unaffected. The seed admin is created
	// out-of-band (seedAdmin in main.go) and is never gated by this.
	RegistrationEnabled bool
	// AllowedEmailDomains is the registration email-domain allowlist
	// (UZI_ALLOWED_EMAIL_DOMAINS), lowercased, exact-match, no subdomain
	// wildcards. Empty means every domain is allowed (today's behavior; the
	// compose demo stays zero-config). Enforced in the register handler and the
	// OIDC JIT-provisioning path (PRD #45).
	AllowedEmailDomains []string
	// PasswordLoginEnabled is the password-auth kill-switch (UZI_PASSWORD_LOGIN_ENABLED,
	// default true; PRD #45 Decision 8). When false the SPA hides the password form
	// and POST /api/auth/register is refused (no point minting password accounts that
	// can never log in). Boot refuses when this is false AND OIDC is unconfigured
	// (total lockout guard): the seed admin keeps a password_hash, so the break-glass
	// is flipping this back to true and restarting.
	PasswordLoginEnabled bool
	// OIDC single-sign-on (PRD #45). All-or-nothing (Decision 8): issuer, client id,
	// and client secret must be set together to enable the feature, else boot fails.
	// An empty issuer means OIDC is off (fully dormant). The client secret is env-only
	// and never stored in the DB — same trust level as JWTSecret, so secretbox is not
	// involved.
	OIDCIssuerURL    string
	OIDCClientID     string
	OIDCClientSecret string
	// OIDCScopes is the requested scope set (UZI_OIDC_SCOPES, space-separated,
	// default "openid profile email"). "openid" is always force-included — an OIDC
	// ID token is not issued without it.
	OIDCScopes []string
	// OIDCProviderName is the label the "Sign in with …" button shows
	// (UZI_OIDC_PROVIDER_NAME, default "SSO").
	OIDCProviderName string
	// OIDCRedirectURL is derived as FrontendOrigin + /api/auth/oidc/callback — the
	// exact callback URI the IdP client must allow-list. Derived (not env-set) so an
	// operator configures the origin in one place.
	OIDCRedirectURL string
	// OIDCHTTPTimeout bounds every outbound OIDC call (discovery, JWKS, token
	// exchange), mirroring ForgeHTTPTimeout/SlackHTTPTimeout so a slow or unreachable
	// IdP can never hang a request (audit L3).
	OIDCHTTPTimeout time.Duration
	// OIDCGroupsClaim is the ID-token claim name carrying the user's group
	// membership (UZI_OIDC_GROUPS_CLAIM, default "groups"; PRD #55). Providers
	// differ — Keycloak emits it via a group-membership mapper, Pocket ID via the
	// `groups` scope. Only meaningful when OIDC is enabled; defaulted only then.
	OIDCGroupsClaim string
	// OIDCAdminGroups is the set of IdP group names whose membership grants
	// is_admin on OIDC login (UZI_OIDC_ADMIN_GROUPS, comma-separated, trimmed,
	// de-duped; PRD #55). Empty = the admin-by-group feature is off (first-OIDC-user
	// -admin stays in effect). When set, membership is authoritative every login:
	// leaving the group demotes on the next SSO login. Matching is exact and
	// case-sensitive (Decision 2). The UZI_SEED_EMAIL admin is exempt from demotion.
	OIDCAdminGroups []string
	// OIDCAllowedGroups is the set of IdP group names required to SSO-login or
	// JIT-provision at all (UZI_OIDC_ALLOWED_GROUPS, comma-separated, trimmed,
	// de-duped; PRD #55). Empty = no gate (any verified IdP user may log in).
	// Membership in any one is sufficient; matching is exact and case-sensitive.
	OIDCAllowedGroups []string
	// RateLimitMax is the request budget per window for auth endpoints.
	RateLimitMax int
	// RateLimitWindow is the fixed window for the rate limiter.
	RateLimitWindow time.Duration
	// TrustedProxies is the set of CIDRs whose direct connections are allowed
	// to speak for a real client via X-Forwarded-For. Empty means never trust
	// XFF (RemoteAddr only) — the conservative default.
	TrustedProxies []*net.IPNet
	// SecretKey is the validated 32-byte AES-256 master key (from
	// UZI_SECRET_KEY) that encrypts secrets at rest: forge bot PATs and per-user
	// Anthropic tokens. Boot fails without it.
	SecretKey []byte
	// ForgeAllowedBaseURLs is the SSRF allowlist: the only forge base URLs a
	// connection may target. Normalized (scheme+host, no trailing slash), https
	// only. The connect UI offers exactly this set.
	ForgeAllowedBaseURLs []string
	// AgentSourceAllowedBaseURLs is the SEPARATE SSRF allowlist for the agent-source
	// repo sync (PRD #602 M2): the only base URLs an agent-source clone may target.
	// Normalized (scheme+host, no trailing slash), https only — same shape as
	// ForgeAllowedBaseURLs but a DISTINCT list, because the forge host set and the
	// role-source host set share no concern (reusing the forge list would couple
	// them for no reason). Unlike the forge list this may be EMPTY: the feature is
	// off by default, so an unconfigured instance must still boot, and an empty list
	// means nothing is allowed until an admin configures it (AgentSourceBaseURLAllowed
	// returns false on a nil list).
	AgentSourceAllowedBaseURLs []string
	// ProductSkillsAllowedBaseURLs is the SEPARATE SSRF allowlist for product skill sets
	// (PRD #1909 D9, UZI_PRODUCT_SKILLS_ALLOWED_BASE_URLS): the only base URLs a product's
	// skills_repo_url may target. Same shape as AgentSourceAllowedBaseURLs (normalized
	// scheme+host, https only) but a DISTINCT list, so enabling one source never widens the
	// other. EMPTY means the feature is off: ProductSkillsBaseURLAllowed is false for every URL.
	ProductSkillsAllowedBaseURLs []string
	// IssueTrackerAllowedBaseURLs is the SEPARATE SSRF allowlist for external issue tracker
	// connections (PRD #4173 D8, ISSUE_TRACKER_ALLOWED_BASE_URLS): the only base URLs a
	// connection may target. Same shape as the other allowlists (normalized scheme+host, https
	// only) but a DISTINCT list, never FORGE_ALLOWED_BASE_URLS, so a forge host is not an issue
	// tracker host. EMPTY by default, which means no connection can be created:
	// IssueTrackerBaseURLAllowed is false for every URL.
	IssueTrackerAllowedBaseURLs []string
	// ProviderAllowedBaseURLs is the operator allowlist of exact model-provider base URLs, WITH
	// path (PRD #4320, UZI_PROVIDER_ALLOWED_BASE_URLS). Entries are normalized by
	// providers.NormalizeBaseURL; a provider URL matches only an equal entry (no prefix or segment
	// matching). Empty or unset means the feature is off: no provider can be created.
	ProviderAllowedBaseURLs []string
	// IsolatedProviderHosts (UZI_ISOLATED_PROVIDER_HOSTS, PRD #4322 M3 D41) is the operator-listed
	// set of exact provider gateway host names an isolated-lane run may reach, the same list the
	// chart renders into the lane's network policies (workers.isolatedLane.providerHosts). Entries
	// are exact lowercase host names (checkIsolatedProviderHost), deduplicated in first-seen order;
	// the list is parsed whether or not the lane is on. Empty or unset means no provider gateway
	// is admitted on the lane. It is a host list only: a provider's base URL must still be an
	// entry of ProviderAllowedBaseURLs.
	IsolatedProviderHosts []string
	// ProviderAllowLoopback (UZI_PROVIDER_ALLOW_LOOPBACK, default false) is the explicit dev flag
	// that lets a loopback host, and http for it, appear in the allowlist and in a provider URL.
	ProviderAllowLoopback bool
	// ProviderExtraCAFile (UZI_PROVIDER_EXTRA_CA_FILE) is the path of an extra PEM CA bundle the
	// provider Test probe trusts in addition to the system roots; empty means system roots only.
	// ProviderExtraCAPEM is that file's content, read and parsed at boot (an unreadable file or
	// one with no certificate refuses boot). Only the probe client uses it.
	ProviderExtraCAFile string
	ProviderExtraCAPEM  []byte
	// ForgePollInterval is the per-enabled-repo incremental poll cadence.
	ForgePollInterval time.Duration
	// ForgeReconcileEvery is the number of incremental polls between full
	// reconcile passes (the eviction-capable freshness floor).
	ForgeReconcileEvery int
	// ForgeHTTPTimeout bounds every outbound forge HTTP call.
	ForgeHTTPTimeout time.Duration
	// SettingsCacheTTL is how long the app_settings read-through cache (PRD #19)
	// serves a value before refetching. Short: an admin's label change should
	// take effect within a poll cycle or two. A settings write also invalidates
	// the cache immediately, so the TTL only bounds staleness from direct DB
	// edits, not from the app's own writes.
	SettingsCacheTTL time.Duration
	// ForgeRateLimitMax/Window bound how often one authenticated user may hit
	// the forge-proxying endpoints (verify/projects/sync/move), protecting the
	// upstream forge from a single user's abuse.
	ForgeRateLimitMax    int
	ForgeRateLimitWindow time.Duration
	// ForgeInteractiveRateMax is the per-connection interactive-read forge SPEND
	// budget (PRD #1255 D4): a token bucket refilling at this many forge calls per
	// minute (burst == max, window fixed at 1 minute). It is charged at the forge-call
	// site of the forge-view read routes, so the enrichment fan-out is charged too and
	// an interactive reader cannot starve the poller (both ride the same PAT). Distinct
	// from ForgeRateLimitMax, which caps INBOUND HTTP requests per user/route, not forge
	// spend. <= 0 means unlimited (never shed) — though parseInt floors a non-positive
	// override back to the default.
	ForgeInteractiveRateMax int
	// SlackDMRateLimitMax/Window bound how often one authenticated user may hit
	// the two Slack-DM-triggering endpoints (PUT /me/slack/override, POST
	// /me/slack/test-dm). A dedicated, tighter budget than the forge one (PRD #25
	// M3 fast-follow): those endpoints DM a user-supplied member id, so the limit
	// caps arbitrary-member spam and the enumeration-oracle throughput. The
	// per-target DM cooldown in slacksvc is the finer control; this is the coarse
	// per-user burst cap.
	SlackDMRateLimitMax    int
	SlackDMRateLimitWindow time.Duration
	// CLIPollRateLimitMax/Window is the dedicated budget for POST /api/auth/cli/poll
	// (PRD #64 M5). It MUST comfortably exceed the poll cadence the server itself
	// returns: an RFC 8628 poll at the 5s interval is 12/min, so the shared authLimiter
	// (10/min) would trip `uzi login` at poll #11 — a broken login, not tidiness. This
	// budget and the returned interval are one decision; the default (60/min) leaves
	// ~5x headroom over 12/min so several concurrent logins behind one NAT still fit.
	// Unauthenticated + per-(path,IP) keyed like authLimiter, so it stays a DoS cap on
	// a cheap indexed endpoint.
	CLIPollRateLimitMax    int
	CLIPollRateLimitWindow time.Duration
	// BoardOrderRateLimitMax/Window is the dedicated per-user budget for
	// PUT /api/repos/{id}/board/order (PRD #102 M5). It is dedicated rather than
	// shared for the reason that route is deliberately off the FORGE budget: a reorder
	// makes zero forge calls, so charging it there would let a burst of dragging
	// starve the user's real forge operations (move, sync, issue create). "Give it its
	// own" is the answer this codebase has already reached five times (slackDM, chat,
	// proposal, hosted, cliPoll), and "no limiter at all" was the odd one out.
	//
	// Each request is a whole-board renumber inside a transaction plus a full board
	// rebuild, so it is the most write-amplifying authenticated route on the board.
	// The default (120/min) is generous against human dragging — a fast drag is ~1/s
	// and the board itself polls only every 10s — while still bounding a scripted
	// burst. Sized above the plausible interaction rate on purpose: a limiter that
	// trips a user reordering their own backlog is a bug, not protection.
	BoardOrderRateLimitMax    int
	BoardOrderRateLimitWindow time.Duration
	// V1RateLimitMax/Window is the dedicated per-user budget for the whole /api/v1
	// subtree (PRD #1908 D-B), keyed on the caller's user AFTER RequireV1Caller so minting
	// more tokens buys no extra budget. It replaces the authLimiter (10/min) budget PRD
	// #1907 put there: a job client polls GET /api/v1/jobs/{id} and its messages feed, so
	// 10/min is unusable for the API's whole purpose. The default (120/min, two requests a
	// second) leaves headroom for one polling client per user with a few jobs in flight.
	// POST /api/v1/jobs additionally rides authLimiter per user (a create is the spend
	// action, so it keeps the tighter credential-surface budget on top of this one).
	V1RateLimitMax    int
	V1RateLimitWindow time.Duration
	// OAuthRateLimitMax/Window is the budget of the OAuth token and revoke endpoints (PRD #1910
	// D7). It is applied twice: per client IP on every request (oauthLimiter.Middleware, so
	// failed client authentication also spends it) and per client_id once the client has
	// authenticated, so one product's retry storm cannot starve another's. The per-client bucket is
	// ONE bucket per product shared by all of that product's users (not one per user), so a busy
	// multi-user product needs a higher OAUTH_RATE_LIMIT_MAX: the value is tunable per deployment.
	// The default (60/min) is far above a single user's exchange and refresh rate (a refresh per
	// access token, an hour apart) while bounding a guessing loop.
	OAuthRateLimitMax    int
	OAuthRateLimitWindow time.Duration
	// PrivilegeCheckInterval is the cadence of the background PAT least-privilege
	// re-check sweep (PRD #5). Default 24h; 0 disables the sweep entirely (no boot
	// pass, no loop). A boot pass runs at start when enabled, so grandfathered
	// connections get a report immediately.
	PrivilegeCheckInterval time.Duration
	// UsagePollInterval is the per-user Claude rate-limit poll cadence (PRD #53).
	// Default 5m; 0 disables the engine entirely (no Boot pass, no loop). A nonzero
	// value below 1m is clamped up to 1m with a boot warning — the header-probe
	// fallback spends the user's own tokens, so a tight interval is a footgun (D2).
	UsagePollInterval time.Duration
	// CodexUsagePollInterval is the per-ACCOUNT Codex rate-limit poll cadence (PRD #1209
	// M2), the Codex sibling of UsagePollInterval. Default 5m; 0 disables the engine
	// entirely — no Boot pass, no ticker, no poke, and no staged-alias reconcile egress
	// (the whole background goroutine is never started). A nonzero value below 1m is
	// clamped up to 1m with a boot warning. The rationale differs from the Claude one:
	// the Codex usage GET is FREE (it spends no token — it reads the account's own
	// rate-limit meter), so the floor is not about token spend but about bounding
	// provider EGRESS to the fixed usage host — a tight interval would hammer
	// chatgpt.com with one request per linked account per tick for no added freshness.
	CodexUsagePollInterval time.Duration
	// Auto-selection policy (PRD #111 D6): the knobs that decide which of a user's
	// opted-in Anthropic credentials an `auto` worker's claim spends. Server env
	// rather than per-user settings deliberately — one operator-set policy keeps the
	// selector testable and the settings UI simple; per-user tuning is a future
	// refinement, not a gap this leaves.
	//
	// All three integer knobs are PERCENTAGE POINTS, because the gauge they read is a
	// SMALLINT 0..100. There are no fractions anywhere in this policy.
	//
	// AutoselectMinHeadroom is the floor below which a token is not picked by
	// preference. Default 15. 0 is legitimate ("never mind the floor"); a value above
	// 100 is not satisfiable by any reading, so it is clamped with a warning rather
	// than left to silently disable auto-selection entirely.
	AutoselectMinHeadroom int
	// AutoselectHeadroomTiePct is M4's clustering tolerance T: under headroom_first,
	// tokens within this many points of the emptiest are treated as tied and broken by
	// soonest reset. Default 5. 0 means "only an exact tie counts", which is a coherent
	// policy. Under reset_first (#3844) it is ignored for ReasonAuto picks, which rank
	// by weekly reset; best_of_pool still clusters with it under either order.
	AutoselectHeadroomTiePct int
	// AutoselectMaxStaleness bounds how old a gauge reading may be and still steer a
	// choice — steering on numbers Anthropic has since moved past is worse than not
	// steering. Default 3× UsagePollInterval, which is NOT the 2× the PRD drafted:
	// handler.rateLimitStale already ships 3× and renders the meter a user looks at,
	// and two answers to "is this reading stale" in one product is a bug report
	// waiting to happen (D17). They agree by matching DEFAULTS, not by sharing one
	// definition, so an operator who overrides this re-opens the divergence.
	//
	// 0 means nothing is ever fresh. That is not a degenerate case to guard against:
	// with the poller disabled (UZI_USAGE_POLL_INTERVAL=0, which the e2e overlay
	// sets) the default computes to 0, every token classifies stale, and auto
	// degrades to the worker's non-auto binding — the correct behaviour (R2).
	AutoselectMaxStaleness time.Duration
	// AutoselectInflightPenalty is M4's herd control: points subtracted from a
	// token's ranking headroom per run currently spending it, so several claims
	// inside one poll interval do not all pile onto the same emptiest credential.
	// Default 3. 0 disables the bias. Under reset_first (#3844) a ReasonAuto pick uses
	// it only to break exact weekly-reset ties; under headroom_first, and for
	// best_of_pool under either order, it shifts the headroom ranking.
	AutoselectInflightPenalty int
	// AutoselectOrder is how the eligible set is ranked (UZI_AUTOSELECT_ORDER, #3844):
	// "reset_first" (default) picks the soonest weekly reset among tokens at or above
	// the floor, because the weekly window is the one Claude and Codex subscriptions
	// always report; "headroom_first" is the earlier most-headroom ranking. Under
	// reset_first HeadroomTiePct is ignored for those picks (best_of_pool keeps the
	// headroom ranking). An unknown value falls back to reset_first with a boot warning.
	AutoselectOrder autoselect.Order
	// UsageProbe enables the ~1-token Messages header probe fallback (PRD #53 D2).
	// Default true; false makes users the free usage endpoint refuses show
	// `unavailable` rather than spend a token. A security/spend control, so a
	// set-but-malformed value aborts boot (same stance as the other kill-switches).
	UsageProbe bool
	// AnthropicHTTPTimeout bounds every outbound Anthropic call (usage endpoint +
	// header probe), mirroring OIDCHTTPTimeout/ForgeHTTPTimeout/SlackHTTPTimeout so
	// a slow or unreachable Anthropic can never hang the poller. Default 15s.
	AnthropicHTTPTimeout time.Duration
	// SchedulerCheckInterval is how often the run scheduler WAKES to claim due
	// schedules (PRD #241 Decision 8). It is the tick cadence, not a per-schedule
	// interval — "due" is the durable run_schedules.next_fire_at, checked each wake.
	// Default 1m; 0 disables the scheduler entirely (no boot pass, no loop). A boot
	// pass runs at start when enabled so a schedule that came due while the api was
	// down fires promptly after a restart instead of one cadence later.
	SchedulerCheckInterval time.Duration
	// VaultLockNoticeEnabled is the kill-switch for the vault-lock Slack notice
	// (PRD #890, UZI_VAULT_LOCK_NOTICE_ENABLED, default true). It is the feature's
	// ONLY global off-switch besides the per-user slack_notify gate (Decisions
	// D1/D3): disabling scheduled runs (UZI_SCHEDULER_CHECK_INTERVAL=0) does NOT
	// disable it, because the reconciler is wired independently of the scheduler
	// goroutine. Like RegistrationEnabled it is a control switch, so a
	// set-but-malformed value aborts boot rather than silently defaulting.
	VaultLockNoticeEnabled bool
	// VaultLockNoticeInterval is how often the vault-lock reconciler re-checks for
	// newly-locked, work-blocked users (PRD #890). Default 15m. A non-positive
	// parsed value is clamped back to the default rather than disabling the
	// reconciler: D1 forbids this tuning knob from becoming a hidden second
	// off-switch (UZI_VAULT_LOCK_NOTICE_ENABLED is the only interval-independent
	// off-switch).
	VaultLockNoticeInterval time.Duration
	// VaultLockNoticeGraceDelay is the boot one-shot grace delay (PRD #890): the
	// reconciler waits this long after boot before its first pass, so the boot
	// sequence settles first. Default 30s. A non-positive value is fine here — it
	// means "fire the one-shot immediately" — and is NOT clamped; the call site
	// guards the timer for a zero/negative value.
	VaultLockNoticeGraceDelay time.Duration
	// UsageRefoldEnabled is the kill-switch for the boot-time one-off history refold
	// (PRD #1079 M3, UZI_USAGE_REFOLD_ENABLED, default true). The refold re-folds every
	// pre-migration terminal non-chat run's run_usage per SDK query() leg, replacing the
	// collapsed MAX-per-model rows. It is a true one-off — a post-migration run is born
	// refolded and never touched — so this switch only matters on the first boots after
	// the 00188 migration. Like RegistrationEnabled it is a control switch, so a
	// set-but-malformed value aborts boot rather than silently defaulting.
	UsageRefoldEnabled bool
	// UsageRefoldBatch is how many pending runs the boot refold processes per batch
	// (PRD #1079 M3, UZI_USAGE_REFOLD_BATCH, default 50). Each run is one transaction, so
	// this bounds how many run_usage rewrites are outstanding at once, not a single
	// query's size. A set-but-malformed or non-positive value aborts boot rather than
	// silently defaulting, so an operator tuning it learns of a typo loudly.
	UsageRefoldBatch int
	// SeedEmail/SeedPassword/SeedName optionally provision an admin at startup.
	// Empty SeedEmail disables seeding. Validated at boot (see Load).
	SeedEmail    string
	SeedPassword string
	SeedName     string
	// SeedForgePAT/SeedForgeBaseURL/SeedForgeRepos optionally seed a forge
	// connection (belonging to the seed admin) and enable a set of repos at
	// startup. Empty SeedForgePAT disables it. Requires SeedEmail; the base URL
	// must be allowlisted. Validated at boot (see loadSeedForge). SeedForgeBaseURL
	// is stored normalized to match how a connection's base_url is stored.
	// SeedForgeType is the forge driver the seed builds and stores
	// (UZI_SEED_FORGE_TYPE, default gitlab); it is the seed's one forge-type
	// site, read by the presence check, the client build and the stored row.
	SeedForgePAT     string
	SeedForgeType    forge.Type
	SeedForgeBaseURL string
	SeedForgeRepos   []string

	// SeedAnthropicToken optionally seeds the seed admin's Anthropic token from
	// UZI_SEED_ANTHROPIC_TOKEN at startup (create-only), so a local
	// `docker compose down -v` does not force re-pasting it. Empty disables it.
	// Requires SeedEmail (the token belongs to that user), rejected at Load
	// otherwise. This seeds the operator's EXISTING token — it never mints one —
	// and is format-checked (never network-verified) at seed time.
	SeedAnthropicToken string

	// SeedSlackBotToken/SeedSlackAppToken/SeedPublicBaseURL optionally seed the
	// Slack app_settings rows at startup (UZI_SEED_SLACK_BOT_TOKEN /
	// UZI_SEED_SLACK_APP_TOKEN / UZI_SEED_PUBLIC_BASE_URL, create-only per key):
	// the tokens are sealed with the settings secretbox before storage and
	// slack_enabled is flipped to "true" in the same pass. Unlike the SLACK_* ENV
	// overlay below — which wins over the DB on every read and greys the webui
	// fields — a seeded value is an ordinary DB row: rotatable from the admin UI
	// afterwards, with later .env edits ignored while the row exists. Each seed
	// var is mutually exclusive with its overlay counterpart (boot-fatal), so a
	// key can never have two competing env sources. The tokens are prefix-checked
	// (xoxb-/xapp-) at Load and must be set together; they are settings-level
	// secrets, never logged.
	SeedSlackBotToken string
	SeedSlackAppToken string
	SeedPublicBaseURL string

	// SeedReleaseCheck* carry the initial defaults for the upstream-release check
	// (PRD #836 M2), seeded create-only into app_settings at boot by
	// seed.ReleaseCheckSettings. They are the *initial* values only — the admin
	// runtime settings are authoritative after first seed (D8), so redeploying with
	// an env var still set never re-enables a feature an admin turned off.
	//
	// The two bools come from UZI_RELEASE_CHECK_ENABLED / UZI_RELEASE_CHECK_BANNER_ENABLED
	// (default true), and a typo in either aborts boot via parseBool. The interval is
	// UZI_RELEASE_CHECK_INTERVAL (default 6h). SeedReleaseCheckToken is the OPTIONAL
	// GitHub token (UZI_RELEASE_CHECK_TOKEN, default ""); it is a settings-level secret
	// sealed with the settings secretbox before storage and never logged.
	SeedReleaseCheckEnabled       bool
	SeedReleaseCheckBannerEnabled bool
	SeedReleaseCheckInterval      time.Duration
	SeedReleaseCheckToken         string

	// Agent-runtime (PRD #4) knobs tune the run queue / worker liveness.
	// Defaults and invalid-value handling vary per setting; some malformed values
	// reject API startup. RunIdleTimeout and RunMaxIterations are enforced
	// worker-side and shipped in the claim payload; the rest drive the server
	// sweeper and claim affinity.
	PlanCrossCheckMaxRevisions int32
	CodeCrossCheckTimeout      time.Duration // independent code checker wall-clock budget
	PlanCrossCheckTimeout      time.Duration // bounded checker wall-clock budget
	RunTimeout                 time.Duration // base wall clock before a running run parks at budget_exhausted
	RunWallCeiling             time.Duration // server-enforced ceiling on scaled and handoff wall budgets
	RunIdleTimeout             time.Duration // worker-side no-message idle cap
	WorkerTaskIdleTimeout      time.Duration // PRD #517 M5: interactive-task park idle cap (worker-side); rides the claim
	RunMaxIterations           int           // implement⇄review loop cap (worker-side)

	// AnalyticsSnapshotInterval is the cadence of the stored admin all-users all-time documents
	// (Spend, issue #4771; Reliability, Capacity, Quality and Flow, issue #4837); 0 turns the feature off. UZI_ANALYTICS_SNAPSHOT_INTERVAL, default 4h.
	AnalyticsSnapshotInterval time.Duration
	// HandoffRunTimeout / HandoffRunMaxIterations (issue #785) are the dedicated default
	// wall-clock budget and iteration cap for a NON-interactive `uzi handoff` task run.
	// Decoupled from RunTimeout / RunMaxIterations so raising one does not move the other.
	// Interactive handoffs are exempt (they are idle-bounded by WorkerTaskIdleTimeout).
	HandoffRunTimeout       time.Duration // non-interactive handoff wall-clock budget
	HandoffRunMaxIterations int           // non-interactive handoff implement⇄review loop cap
	PlanMaxRevisions        int           // PRD #41 plan-revision cap at the approval gate (server + worker)
	QuestionMax             int           // PRD #88 clarification-question cap per execute() attempt (worker-enforced)
	QuestionTimeoutSeconds  int           // PRD #88 answer deadline before a parked run fails (worker-enforced)
	// CompletionHoldWindowSeconds (PRD #1226 M5, D6) is the live owner-continue window a
	// completion-blocked run waits before it parks: the worker's completion-question timer uses
	// it INSTEAD of QuestionTimeoutSeconds for the completion hold. Shipped in the claim like the
	// other worker-enforced timers. Default 900s.
	CompletionHoldWindowSeconds int
	RunMaxRequeues              int           // automatic worker-death requeues allowed per owner recovery episode (zero disables automatic requeues)
	WorkerHeartbeatInterval     time.Duration // how often a worker heartbeats
	WorkerHeartbeatStale        time.Duration // no heartbeat past this ⇒ worker offline + eligible runs re-queued within episode allowance, else held or failed by recorded state
	// DBStorageCapacityBytes is DB_STORAGE_CAPACITY_BYTES: the database-size budget (bytes) the
	// admin-health db.size check measures pg_database_size against. 0 means unset or invalid,
	// and the check reports `na`.
	DBStorageCapacityBytes int64
	DiskPressureThreshold  float64       // PRD #837 M4: used/total fraction in (0,1] at/above which a worker's self-reported volume counts as under disk pressure (display/lifecycle-only)
	SweepInterval          time.Duration // run-liveness sweep cadence; 0 ⇒ sweeper's built-in 15s default
	// SweeperBootGrace (PRD #1390 M1, D1): the three stale-worker passes
	// (MarkStaleWorkersOffline, FailRunsOfStaleWorkersOverCap, RequeueRunsOfStaleWorkers)
	// are skipped until this has elapsed since the LISTENER became ready — not since the
	// process started — so an api that was unreachable does not declare every worker dead
	// the instant it comes back, before any worker could reconnect. Default 60s (the 45s
	// stale window plus one 15s heartbeat interval). 0 means "immediate", today's behaviour.
	SweeperBootGrace time.Duration
	// TerminalPendingLease (PRD #1390 M2a, D11, TERMINAL_PENDING_LEASE) is how long a
	// worker_active_runs entry reported terminal_pending (an outcome journaled on the worker
	// but not yet accepted by the api, #1391) is protected from every terminal writer, and
	// how long the worker-level pending_overflow closure lasts. Default 1h. The lease and the
	// overflow closure share this one clock, so a worker that never returns still frees its
	// runs when it expires.
	TerminalPendingLease time.Duration
	// ActiveSnapshotMaxEntries (PRD #1390 M2a, ACTIVE_SNAPSHOT_MAX_ENTRIES) is the absolute
	// server ceiling on the number of entries in one worker active-run snapshot, above the
	// per-type caps (max_concurrent_runs + 2 live, WORKER_OUTBOX_MAX_PENDING pending). A
	// snapshot exceeding it is rejected as invalid. Default 256. Loud-on-misconfig (a
	// set-but-malformed or non-positive value aborts boot).
	ActiveSnapshotMaxEntries int
	// WorkerOutboxMaxPending (PRD #1390 M2a / #1391, WORKER_OUTBOX_MAX_PENDING) is the cap on
	// terminal_pending=true entries in one snapshot (#1391's pending-outcome quota). A worker
	// with more sets pending_overflow instead of listing them. Default 32.
	WorkerOutboxMaxPending int
	// WorkerGapFillMax (PRD #1391 Run B M3c, WORKER_GAP_FILL_MAX) is the ceiling on how many
	// contiguity gaps in [1..through] the terminal fence will let a worker recover before it
	// gives up. When a `completed`/`failed` report's messages_through_seq leaves more than this
	// many seqs missing from the stored run_messages (through - stored_count > WorkerGapFillMax),
	// the fence answers a typed gap_unrecoverable 409 instead of messages_pending — the hole is
	// too large to ever fill, so the worker must not keep re-parking on it. Default 10000.
	WorkerGapFillMax int
	// ActiveSnapshotDisabled (PRD #1390 M2a / D7, UZI_ACTIVE_SNAPSHOT_DISABLED) is the rollback
	// switch: when set truthy the api omits `active_run_snapshot` from the register
	// protocol_features and decodes heartbeats strictly as before (an active_snapshot field on
	// a heartbeat 400s, which is exactly what triggers the worker's strip-and-retry fallback).
	ActiveSnapshotDisabled bool
	WorkerPollInterval     time.Duration // worker claim-poll cadence
	WorkerAffinityGrace    time.Duration // a re-queued run waits this long for its prior worker (chat lane; ClaimChatRun)
	// WorkerStaleRequeueGrace (#2705): how long a run the stale-worker sweeper requeued stays
	// pinned to its (heartbeat-stale) previous worker so a returning worker can resume it. 0 disables.
	WorkerStaleRequeueGrace time.Duration
	WorkerAffinityCeiling   time.Duration // PRD #628 D3a: run-lane affinity ceiling — a promoted run stays pinned to a LIVE, non-draining prior worker (liveness leg) but never longer than this, bounding the live-but-wedged case
	WorkerSpreadGrace       time.Duration // PRD #216: a queued run older than this is exempt from the fleet-aware spread
	WorkerBackgroundGrace   time.Duration // PRD #320: a demoted (judge/self_improve) run older than this fails open to normal priority so background work never starves

	// Anthropic usage-limit park (PRD #35). Both are server-side bounds on a
	// WORKER-REPORTED event, which is why they are here and not in the claim payload:
	// the worker asks to park, the server decides for how long and how often.
	//
	// RunLimitMaxWaits caps parks PER RUN (runs.limit_wait_count); the next limit
	// failure past it fails the run with "usage-limit retry budget exhausted"
	// instead of parking again. RunLimitMaxPark caps how far out ONE park may
	// reach; a computed retry_not_before beyond it fails the run rather than
	// parking, so a compromised or buggy worker cannot park a run for years.
	//
	// The default park ceiling is 8d rather than 7d because the longest window the
	// SDK reports is seven_day and a reset stamped at the far edge of one needs
	// headroom for jitter and clock skew.
	//
	// The two COMPOSE: a run can hold the one-active-per-issue lock for at most
	// RunLimitMaxWaits × RunLimitMaxPark ≈ 40 days at the defaults. Recompute that
	// figure if either default changes; cancel-while-parked is the escape hatch.
	RunLimitMaxWaits int           // parks allowed per run before it fails
	RunLimitMaxPark  time.Duration // furthest a single park may defer a run

	// Transient-recovery park (issue #1197). A run that reports a positively-empty SDK
	// turn (after bounded in-process retries) parks in 'recovery_wait' and the sweeper
	// auto-promotes timed parks on a capped exponential backoff. Untyped recovery has
	// no per-run park cap; typed causes such as Codex idle stalls apply their own
	// retry bound and may instead wait for the owner.
	//
	// RunRecoveryParkBase is the FIRST park's wait (the backoff's base); each subsequent
	// park doubles it, clamped at RunRecoveryMaxPark. Both shape only the retry cadence —
	// neither can fail a run. recovery_wait_count feeds the curve, never a limit.
	RunRecoveryParkBase time.Duration // first recovery park's wait; doubles per prior park
	RunRecoveryMaxPark  time.Duration // ceiling on one recovery park's backoff

	// Idle parks above this count wait for owner Resume. Zero holds the first park.
	RunCodexIdleStallMaxParks int

	// RunRetainedRecoveryMaxParks bounds automatic budget-exhaustion renewals only.
	// RUN_RETAINED_RECOVERY_MAX_PARKS defaults to 3; zero holds for the owner immediately.
	RunRetainedRecoveryMaxParks int

	// Forge-unreachable pre-clone park cap (PRD #1392 M1, D2). A transient forge failure at
	// clone parks the run in 'recovery_wait' with recovery_wait_cause='forge_unreachable';
	// forge_park_count is its FORGE-ONLY lifetime counter (distinct from the backoff-shaping
	// recovery_wait_count). After this many timed parks, the next exhausted group holds
	// in recovery_wait with a NULL retry stamp until owner Resume. Resume preserves the
	// lifetime allowance, so another exhausted group holds again. Zero means unlimited
	// automatic retry, the deliberate off switch; the default
	// (6 parks ≈ an hour at the recovery-park defaults) lives in Load. Counted separately from
	// recovery_wait_count so the empty-turn park keeps its no-lifetime-cap contract (fact 7).
	RunForgeUnreachableMaxParks int

	// Plan-gate re-presentation refusal cap (PRD #1795 M1, RUN_GATE_REFUSAL_MAX). A refused
	// awaiting_approval report (a historical presentation id, a changed payload on the current
	// id, or a stale adoption) publishes nothing and the worker parks through the transient
	// recovery path, so the next claim re-presents. The refusal is counted once per claim
	// generation; the refusal that would push the count past this cap fails the run with
	// fail_origin='gate_presentation_refused'. 0 = unlimited (never fail on the count); the
	// default (3) lives in Load.
	RunGateRefusalMax int
	// Data-volume-full park cap (PRD #1809 M5, D6). A worker whose write to its data volume
	// failed disk-full (after its reclaim and one retry) parks the run in 'recovery_wait' with
	// recovery_wait_cause='data_volume_full'; disk_park_count is its DISK-ONLY lifetime counter
	// (distinct from recovery_wait_count and forge_park_count), and this is the cap the
	// park-or-hold decision consults inside SetState. Past the cap the run holds for
	// owner Resume with no automatic retry time. A PREVENTIVE park (the worker stopped the run before the
	// volume filled) is neither counted nor capped. 0 = unlimited; the default (3) lives in Load.
	RunDiskParkMax int
	// Provider-transient park bound (PRD #1733, RUN_PROVIDER_PARK_MAX_DURATION). An unbroken
	// streak of typed provider_outage recovery parks is bounded in ELAPSED time: the first
	// provider park at or past this age since the streak began becomes a paused owner hold
	// (hold_reason 'provider_unavailable') instead of another recovery_wait. It never fails a
	// run. 0 disables the hold (typing and counting stay on); the default (24h) lives in Load.
	RunProviderParkMaxDuration time.Duration

	// CI status integration (PRD #6). The pipeline sync rides the existing poller
	// tick (no new interval). CIWatchRunWindow bounds how long a finished run's
	// branch stays watched after it completes; CIWatchMaxRefs caps how many run
	// branches are watched per repo per tick and, set to 0, disables the pipeline
	// sync (and with it the badges + Fix CI) entirely — reproducing pre-PRD-6
	// behaviour for operators who want CI awareness off.
	CIWatchRunWindow time.Duration
	CIWatchMaxRefs   int
	// MRReviewQuietPeriod is the review-landed debounce the MR review-watcher (PRD
	// #24 mr_rework) waits after the newest review comment before it queues a rework,
	// so an in-flight review thread is not acted on mid-conversation. Default 3m; a
	// negative or malformed value falls back to the default. The e2e overlay sets it
	// to 2s so the harness can exercise mr_rework inside its runtime budget (PRD #966
	// D6, same shape as SWEEP_INTERVAL).
	MRReviewQuietPeriod time.Duration
	// CIFixMaxJobs caps how many failed jobs a Fix CI snapshot captures;
	// CIFixLogTailBytes caps each job's captured log tail. Both bound the snapshot
	// size (jobs × tail) frozen onto a ci_fix run at queue time.
	CIFixMaxJobs      int
	CIFixLogTailBytes int
	// CIAutofixMaxAttempts caps how many times the server-side auto-fix guard (PRD
	// #71) will re-queue a ci_fix for the same recurring failure before it stops
	// retrying. CIAutofixConfigPaths is the guard's watch set: the CI-config glob
	// patterns a change must touch for a fix to count as a CI-config edit (unioned at
	// queue time with the project's own ci_config_path). Always contains CIAutofixConfigFloor.
	CIAutofixMaxAttempts int
	CIAutofixConfigPaths []string

	// Slack integration ENV overlay (PRD #25). When set, each wins over its DB
	// app_settings row (enforced in the settings cache) and the webui field renders
	// greyed with a "set from environment" hint (a PUT to it is rejected 409).
	// SlackBotToken (SLACK_BOT_TOKEN, xoxb-) and SlackAppToken (SLACK_APP_TOKEN,
	// xapp-) are secrets held only in api memory; PublicBaseURL (UZI_PUBLIC_BASE_URL)
	// is the http(s) base for webui deep links in Slack messages. All optional and
	// empty by default (Slack is off until configured).
	SlackBotToken string
	SlackAppToken string
	PublicBaseURL string
	// SlackHTTPTimeout bounds every outbound Slack HTTP call (the admin PUT's
	// live token validation and the manager's Socket Mode handshake), so a slow or
	// unreachable Slack can never hang a request or wedge the connect path. Mirrors
	// ForgeHTTPTimeout for the forge layer.
	SlackHTTPTimeout time.Duration

	// Agent skills (PRD #16). SkillMaxBytes caps a skill body at save (server) and
	// is re-applied to repo-borne skills worker-side; SkillsMaxPerRun caps the
	// per-run skill union, enforced at claim assembly (M3) and re-enforced
	// worker-side (M4) over the delivered ∪ repo set. Both ride the claim payload
	// so the worker enforces the same caps the server configured (no drift). M2
	// consumes only SkillMaxBytes (save-time body check); SkillsMaxPerRun is
	// declared here so M3 can consume it.
	SkillMaxBytes   int
	SkillsMaxPerRun int

	// Chat agent (PRD #39). Chat runs get their own lifecycle clocks (Decision 3):
	// the sweeper skips RUN_TIMEOUT for them and applies these instead.
	//   - ChatIdleTimeout is the SERVER idle backstop: a chat whose last message is
	//     older than this is completed by the sweep (the not-trusting-the-worker
	//     clock, raised above the worker's own idle timer so the worker completes
	//     first in the normal case).
	//   - WorkerChatIdleTimeout / WorkerChatTurnTimeout ride the chat claim so the
	//     worker enforces the same idle + per-turn wall-clock the server configured
	//     (no drift, the RUN_IDLE_TIMEOUT precedent).
	//   - ChatMaxTurns is enforced BOTH server-side (the browser message endpoint
	//     counts persisted follow_ups) and worker-side (delivered in the claim), so a
	//     compromised worker can't burn spend past the cap.
	// ChatRateLimit* is a dedicated per-user budget on chat create + message posts.
	ChatIdleTimeout       time.Duration
	WorkerChatIdleTimeout time.Duration
	WorkerChatTurnTimeout time.Duration
	ChatMaxTurns          int
	ChatRateLimitMax      int
	ChatRateLimitWindow   time.Duration
	// JudgeRateLimit* is a dedicated per-user budget on the re-run-judge action (PRD
	// #46 Decision 8): it mints a token-spending judge run, so it gets its OWN budget
	// (same shape/defaults as chat) rather than sharing the chat limiter — neither
	// action should consume the other's allowance.
	JudgeRateLimitMax    int
	JudgeRateLimitWindow time.Duration
	// ProposalRateLimit* is the per-worker budget on the propose_issue endpoint
	// (PRD #39 M3): a spam guard complementing the per-run pending-proposal cap, so a
	// prompt-injected worker cannot mass-create proposals across its user's chats.
	ProposalRateLimitMax    int
	ProposalRateLimitWindow time.Duration
	// HostedRateLimit* is the per-user budget on the two endpoints that churn
	// cluster objects (PRD #58 Decision 8): hosted provision and worker delete. A
	// provision creates a Deployment, a Secret and volumes; a delete tears them
	// down. Sized between the Slack-DM (6) and proposal (20) budgets — nobody
	// legitimately provisions or deletes 10 workers a minute, and the quota, not
	// this, is the real bound on how many can exist.
	HostedRateLimitMax    int
	HostedRateLimitWindow time.Duration
	// ProposalConfirmStuckTimeout is how long a proposal may sit in the transient
	// 'confirming' state before the sweeper reverts it to pending (PRD #39 M3): the
	// recovery for a confirm handler killed after the claim but before it settled.
	// Above the forge HTTP timeout so an in-flight confirm is never reaped. 0 disables it.
	ProposalConfirmStuckTimeout time.Duration

	// AutoStopEnabled is the operator kill switch for PRD #108 M5's auto-stop of a
	// run whose message writes are in a confirmed permanent-failure loop
	// (UZI_AUTOSTOP_ENABLED, default true).
	//
	// It exists as env rather than as an instance setting for two reasons. Decision 8
	// refuses to subordinate auto-stop to health_enabled, which would otherwise leave
	// nothing short of a redeploy to stop a misfiring kill switch; and an automatic
	// DESTRUCTIVE behaviour should not depend for its off switch on the database it
	// might be misbehaving against. Phase 1 set the precedent with UZI_HOME_RECLAIM.
	//
	// It is a RUNTIME ESCAPE HATCH and nothing more. It is NOT the PRD's "ship M4,
	// hold M5" fallback — that framing was retracted, and correctly: holding M5 means
	// not landing its code, whereas if this variable exists then M5's tests, its
	// migration and its review have all completed and one `helm upgrade --set` arms
	// it. The code seam is the shipping decision; this is the lever for an incident.
	//
	// It is a control over a destructive action, so — like UZI_REGISTRATION_ENABLED
	// and unlike the tuning knobs — a set-but-malformed value aborts boot rather than
	// silently taking the default.
	AutoStopEnabled bool

	// IssueFilingStuckTimeout is how long a recommendation_filed_issues claim may sit
	// with filing_since set but filed_at NULL before the sweeper DELETEs it (PRD #68 M3):
	// recovery for a file handler killed after the claim but before it settled. This
	// path is HARSHER than the proposal precedent — the revert is a DELETE of the claim,
	// so a premature sweep during a live CreateIssue lets a retry re-INSERT and file a
	// SECOND forge issue — so it is clamped >= 2x ForgeHTTPTimeout exactly like
	// ProposalConfirmStuckTimeout. An unset/zero/invalid env value falls back to the 2m
	// default (parseDuration keeps only a positive duration), so the sweep is effectively
	// always on; the clamp only raises a too-low positive value. The sweeper's own
	// non-positive guard is defensive for a direct code-set 0, not an env-reachable path.
	IssueFilingStuckTimeout time.Duration

	// Hosted k8s workers (PRD #58 Decision 12). WorkerHostingEnabled gates the whole
	// feature; it is false by default and on compose, where there is no controller and
	// no cluster to host anything in — so a compose stack is zero-diff. Off, the
	// controller-facing route group is not mounted at all: the endpoint does not exist
	// rather than existing-and-refusing.
	//
	// ControllerTokenSHA256 is the sha256 of the controller's bearer credential
	// (Decision 2), decoded from the hex WORKER_HOSTING_CONTROLLER_TOKEN_SHA256. The
	// api holds ONLY the hash and never the plaintext, so an api env/memory disclosure
	// (the very /proc/<pid>/environ class of leak Decision 3 and docs/proc-hardening.md
	// exist to close) yields nothing that authenticates. The chart generates the token,
	// mounts the plaintext into the controller, and passes this hash to the api (M6).
	// Required when hosting is enabled, refused when it is not (see loadWorkerHosting).
	WorkerHostingEnabled  bool
	ControllerTokenSHA256 []byte
	// WorkerDockerEnabled reports effective Docker tier availability; requires hosting.
	WorkerDockerEnabled bool
	// FetcherTokenSHA256 is the sha256 of uzi-fetcher's service credential (PRD #1906 M3),
	// decoded from the hex UZI_FETCHER_TOKEN_SHA256: the hash of the token in the fetcher's
	// UZI_FETCHER_TOKEN_FILE, surrounding whitespace trimmed (the fetcher trims it too).
	// Like the controller's, only the hash is held. Nil (the variable unset) means the
	// fetcher control routes are not mounted at all; a set but malformed value refuses boot.
	FetcherTokenSHA256 []byte
	// HostedTokenTTL bounds how long a sealed, undelivered join token may sit at
	// rest in Postgres before the sweep destroys it (default 1h; 0 disables the
	// sweep, with a boot warning). This is a residual BEYOND the one Decision 3
	// documents: the pending copy is sealed under UZI_SECRET_KEY, the master key
	// PRD #32's vault exists to stop relying on, so an undelivered token must not
	// linger indefinitely.
	//
	// It means "NO POD EVER PROVED IT BOOTED", not "the controller never picked it
	// up": delivery is settled by the worker's own registration, so the pending
	// window spans pod scheduling + image pull + container start + register —
	// minutes, not the ~20-60s two-poll window an ack-based handoff would have had.
	//
	// 1h is still right, because expiry is BENIGN in the normal case. It clears the
	// api's sealed BUFFER; if the controller already wrote the Secret, the plaintext
	// is in the cluster and workers.token_hash is untouched, so a pod that finally
	// boots still authenticates, registers, and self-heals the row late. Expiry only
	// strands when the Secret was never written — precisely what the TTL is for — and
	// 1h leaves ~10-30x headroom over even a pathological multi-GB image pull.
	//
	// Read REGARDLESS of WorkerHostingEnabled: a stack that provisioned hosted
	// workers and then turned hosting off is exactly the case that would strand
	// ciphertext, so the sweep — and therefore this knob — outlives the flag.
	HostedTokenTTL time.Duration

	// HostedWorkerVersion is the concrete pinned hosted-worker image tag (the deploy's
	// workers.image.tag, PRD #422), used as the hosted-worker upgrade-badge target so a
	// worker intentionally pinned behind appVersion is not flagged outdated once the
	// api's own release (appVersion) has moved ahead of it. Optional and unvalidated at
	// load (empty = unknown, handled at use): empty falls back to the api's own release,
	// which is today's behavior.
	HostedWorkerVersion string

	// WorkerSizeCeilings and WorkerSizeQuota are the chart-rendered cluster limits a hosted
	// worker size is validated against (PRD #4213; UZI_WORKER_SIZE_* env, see
	// worker_sizes.go). Ceilings are strict at boot; quota is advisory and degrades to
	// "unavailable" when absent or malformed.
	WorkerSizeCeilings builtin.Ceilings
	WorkerSizeQuota    builtin.Quota

	// Ephemeral worker auto-provisioning knobs (PRD #529 M2). The feature is gated by
	// TWO switches beyond these — the instance kill-switch (app_settings
	// ephemeral_workers_enabled) and the per-user opt-in (users.ephemeral_workers_enabled)
	// — so these tune HOW MUCH provisioning happens once it is turned on, never WHETHER.

	// EphemeralMaxPerUser is the per-user cap on CONCURRENT ephemeral hosted workers
	// (UZI_EPHEMERAL_MAX_PER_USER, default 2). It is a SEPARATE cap from the standing
	// per-user hosted quota (CountHostedWorkersForUser), so an opted-in user with a full
	// persistent quota is not blocked from ephemeral auto-provisioning. Checked under the
	// same per-user advisory lock the persistent provision uses, so the cap is atomic.
	EphemeralMaxPerUser int

	// EphemeralDefaultSize is the workersize preset every ephemeral worker is provisioned
	// at (UZI_EPHEMERAL_DEFAULT_SIZE, default "m"). v1 provisions at a fixed default
	// because a run's size_class is empty on the pre-claim trigger path (it is only
	// written post-plan); size-aware provisioning is a Path-2 follow-on. Validated against
	// the workersize vocabulary at load — an unknown preset the controller cannot resolve
	// would leave a worker pending until its token expires.
	EphemeralDefaultSize string

	// EphemeralProvisionDeadline bounds how long a freshly provisioned ephemeral worker
	// may sit before reaching status='online' before the reaper deletes it
	// (UZI_EPHEMERAL_PROVISION_DEADLINE, default 10m). Consumed by ReapPass (ephemeral.go),
	// which deletes an ephemeral worker that makes no progress within it.
	EphemeralProvisionDeadline time.Duration

	// EphemeralSaturationDelay is the queue-wait debounce for the SATURATION trigger
	// path (UZI_EPHEMERAL_SATURATION_DELAY, default 90s ≈ worker cold-start). A run
	// that is capability-placeable but slot-blocked (every capable worker at its
	// max_concurrent_runs cap) provisions a burst worker only once it has been queued
	// longer than this, so transient claim-cycle queueing does not churn pods and a
	// freeing slot claims the run first. Threaded to the saturation query's interval
	// param. parseDuration's >0 guard means =0 falls back to 90s (anti-churn safety),
	// so the path cannot be accidentally disabled via env.
	EphemeralSaturationDelay time.Duration

	// EphemeralLease (UZI_EPHEMERAL_LEASE, PRD #2006) is how long an ephemeral worker that
	// just reported a terminal state stays alive to serve a follow-up run on the same
	// repo/branch before the reaper releases it. Default 2h; 0 disables the lease (the
	// worker is torn down at once, as before); values above MaxEphemeralLease are refused.
	// Load returns an error for a malformed, negative or over-cap value so the api refuses
	// to boot rather than silently running with a different lease.
	EphemeralLease time.Duration

	// HistoryRetention (UZI_HISTORY_RETENTION, issue #4695) is the opt-in age after which the
	// history_retention sweeper pass deletes recorded history (pr_history_events except
	// first_merge rows, and the usage and capacity sample tables). 0 (the default) is off; any
	// other value must be at least MinHistoryRetention. Load refuses a malformed, negative or
	// too-short value so the api never boots with a retention the operator did not mean.
	HistoryRetention time.Duration

	// Durable-recovery archive limits (PRD #1296 M2, D4/D6). Every knob is
	// operator-configurable via env with the PRD default; byte ceilings are int64 so
	// a 4 GiB instance quota is representable on every platform. They bound the
	// authenticated archive API: an upload over the bundle ceiling is REJECTED (413),
	// never truncated, and a quota/transport/integrity failure records needs_action
	// and retains the source rather than evicting an existing last copy.
	RecoveryMaxBundleBytes         int64         // UZI_RECOVERY_MAX_BUNDLE_BYTES — max complete bundle. Default 64 MiB.
	RecoveryReadyPayloadPerOwner   int64         // UZI_RECOVERY_READY_PAYLOAD_PER_OWNER_BYTES — ready payload quota per owner. Default 1 GiB.
	RecoveryInstanceBytes          int64         // UZI_RECOVERY_INSTANCE_BYTES — instance-wide byte quota (scoped to the affected owner on breach, never a global stop). Default 4 GiB.
	RecoveryMaxCapturesPerClaim    int           // UZI_RECOVERY_MAX_CAPTURES_PER_CLAIM — captures admitted under one hold. Default 16.
	RecoveryMaxCapturesPerOwner    int           // UZI_RECOVERY_MAX_CAPTURES_PER_OWNER — retained (non-discarded, non-expired) captures per owner. Default 256.
	RecoveryReadyRetention         time.Duration // UZI_RECOVERY_READY_RETENTION — ready-artifact TTL, begins at durable capture. Default 168h (7d).
	RecoveryUploadRetryWindow      time.Duration // UZI_RECOVERY_UPLOAD_RETRY_WINDOW — governs the periodic stalled→needs_action sweep (workersvc ExpireStalledUploads), NOT an in-request loop: a capture stuck in a non-terminal upload state longer than this is surfaced as needs_action with the source retained. Default 24h; the sweep disables on a non-positive value.
	RecoveryMaxConcurrentUploads   int           // UZI_RECOVERY_MAX_CONCURRENT_UPLOADS — concurrent uploads per API process. Default 2.
	RecoveryMaxConcurrentDownloads int           // UZI_RECOVERY_MAX_CONCURRENT_DOWNLOADS — concurrent downloads per API process. Default 2.
	RecoveryRequestDeadline        time.Duration // UZI_RECOVERY_REQUEST_DEADLINE — per upload/download request+transaction deadline. Default 120s.

	// Job-file limits (PRD #1909 D1). Every knob is operator-configurable with the PRD default;
	// byte ceilings are int64. parseInt/parseInt64/parseDuration floor at >0, so a non-positive
	// or malformed override falls back to the default rather than disabling a ceiling.
	CIArtifactMaxFiles     int
	CIArtifactMaxBytes     int64
	JobInputFileMaxBytes   int64         // UZI_JOB_INPUT_FILE_MAX_BYTES — one input file. Default 25 MiB.
	JobInputsMaxFiles      int           // UZI_JOB_INPUTS_MAX_FILES — input files per job. Default 10.
	JobInputsMaxBytes      int64         // UZI_JOB_INPUTS_MAX_BYTES — total input bytes per job. Default 50 MiB.
	JobOutputFileMaxBytes  int64         // UZI_JOB_OUTPUT_FILE_MAX_BYTES — one output file. Default 25 MiB.
	JobOutputsMaxFiles     int           // UZI_JOB_OUTPUTS_MAX_FILES — output files per job. Default 50.
	JobOutputsMaxBytes     int64         // UZI_JOB_OUTPUTS_MAX_BYTES — total output bytes per job. Default 100 MiB.
	JobFilesPerOwnerBytes  int64         // UZI_JOB_FILES_PER_OWNER_BYTES — retained job-file bytes per owner. Default 256 MiB.
	JobFilesInstanceBytes  int64         // UZI_JOB_FILES_INSTANCE_BYTES — retained job-file bytes, instance-wide. Default 1 GiB.
	StoredFilesBudgetBytes int64         // UZI_STORED_FILES_BUDGET_BYTES — the shared ceiling on job files PLUS recovery archives (job-file bytes + recovery bytes, reservations included). Default 4 GiB.
	JobFilesRetention      time.Duration // UZI_JOB_FILES_RETENTION — how long a finished job's files stay downloadable. Default 168h (7d).
	JobUploadTTL           time.Duration // UZI_JOB_UPLOAD_TTL — an uploaded input never attached to a job. Default 1h.

	// SalvageForges (PRD #1867, UZI_SALVAGE_FORGES) is the comma list of forge kinds
	// (github, gitlab, forgejo; trimmed and lower-cased) whose failed runs the salvage sweep
	// copies into refs/uzi-salvage/<run-id>. Default empty: OFF. It is enabled per forge only
	// after the maintainer real-forge check for that forge passes (PRD #1867 M6). An unknown
	// entry refuses to start (config.Load errors). It gates the enqueue and the create: rows
	// already recorded keep expiring after UZI_RECOVERY_READY_RETENTION, and a pending row
	// on a forge that left the list is settled 'disabled' (after a CAS delete of any
	// unrecorded copy), so a rollback can still make forge calls for existing rows.
	SalvageForges []string
	// PrerequisiteClosureForges opts new captures into reviewed prerequisite pinning strategies.
	PrerequisiteClosureForges []string

	// HeldPublication (issue #2545, UZI_HELD_PUBLICATION) is the held-work publication switch.
	// Unset or empty means on. Accepted values, case-insensitive and trimmed: true, on, 1, yes, t,
	// y (on) and false, off, 0, no, f, n (off); any other value fails startup. It is copied to
	// workersvc.Params.HeldPublication (step A admission); the handler reads it from Config for the
	// advertised protocol feature and step B.
	HeldPublication bool

	// AdminRunDebug (UZI_ADMIN_RUN_DEBUG, default off) enables cross-user, read-only run debug
	// reads for a live admin using a Bearer CLI token whose stored scope is admin_ro. Cookies
	// and uzc_ tokens never qualify. Each newly authorized read writes one audit log line.
	AdminRunDebug bool

	// PublicationResume (issue #1324, RUN_PUBLICATION_RESUME_ENABLED) is the write-ahead
	// publication intent switch. Unset or empty means on; parsed like UZI_HELD_PUBLICATION.
	// Off stops advertising publication_resume_v1 and refuses NEW enrollment only: existing
	// intents keep their meaning and stay guarded.
	PublicationResume bool

	// FreshResume (issue #4628, UZI_FRESH_RESUME, default OFF) is the fresh resume activation gate:
	// an owner may start a held run on a separate persistent hosted worker from durable evidence.
	// Parsed like UZI_HELD_PUBLICATION (on/off or true/false, case-insensitive; anything else fails
	// startup). While off the preview reports status disabled and start is refused; the worker
	// routes of a transfer already in flight ignore it so a live claimant still finishes.
	FreshResume bool

	// The push broker's disk scratch (issue #4910, D4). Every request of the broker (the live
	// checkpoint publish, held publication and terminal preservation) runs on a request directory under
	// <BrokerScratchDir>/uzi-pushbroker, with two byte budgets: a process-wide total and a per-request
	// ceiling. Load refuses a malformed, non-positive or absurd value, and a request budget above the
	// total, so the api never boots with a budget the operator did not mean. See loadBrokerScratch.
	BrokerScratchDir          string // UZI_BROKER_SCRATCH_DIR — the base directory. Default os.TempDir().
	BrokerScratchBytes        int64  // UZI_BROKER_SCRATCH_BYTES — the process-wide budget. Default 2 GiB.
	BrokerScratchRequestBytes int64  // UZI_BROKER_SCRATCH_REQUEST_BYTES — one request's budget. Default 1 GiB; at most the total.
}

// placeholderSecrets are values that must never be accepted as a real signing
// key. They are the well-known dev fallbacks the inspiration projects shipped
// (and refused, in bottega's case) plus common footguns.
var placeholderSecrets = map[string]struct{}{
	"bottega-dev-secret-change-in-production": {},
	"uzi-dev-secret-change-in-production":     {},
	"change-me":                               {},
	"changeme":                                {},
	"secret":                                  {},
	"password":                                {},
}

// placeholderControllerTokens are plaintext values that must never be accepted as
// the controller credential (PRD #58) — the hash-side analogue of
// placeholderSecrets above, sharing its dev-fallback entries.
//
// The api never holds this credential's plaintext, so it cannot check length or
// entropy the way validateSecret does. It can still recognise the hash of a value
// someone copied out of a README or left in a chart default, which is the failure
// mode that actually ships; a working default is worse than no default.
//
// Listed as PLAINTEXTS and hashed at check time, deliberately, rather than as
// precomputed hex digests: a table of 64-char hex literals is indistinguishable
// from a table of real credentials to a secret scanner (gitleaks flags them as
// generic-api-key) and to a human reader, and it hides which value each entry
// actually guards. Twelve sha256 calls on a boot path that runs once is free.
var placeholderControllerTokens = []string{
	"changeme",
	"change-me",
	"changeit",
	"secret",
	"password",
	"token",
	"replace-me",
	"example",
	"uzi-controller-token",
	"controller-token",
	"uzi-controller-dev-token",
	"uzi-dev-secret-change-in-production",
}

// placeholderControllerToken returns the placeholder whose sha256 is sum, if any.
// The compare is a plain byte compare: both sides are public (sum is the operator's
// configured hash, the candidates are well-known strings), so there is no secret
// here to leak through timing.
func placeholderControllerToken(sum []byte) (string, bool) {
	for _, p := range placeholderControllerTokens {
		h := sha256.Sum256([]byte(p))
		if bytes.Equal(h[:], sum) {
			return p, true
		}
	}
	return "", false
}

// minSecretLen is the minimum acceptable JWT secret length. `openssl rand -hex
// 64` produces 128 chars; this floor rejects obviously weak keys while staying
// permissive enough for hand-set values in local demos.
const minSecretLen = 16

// defaultForgeBaseURL is the single allowlisted forge by default, overridable via
// FORGE_ALLOWED_BASE_URLS.
const defaultForgeBaseURL = "https://github.com"

// DefaultAnalyticsSnapshotInterval is the stored-analytics build cadence when
// UZI_ANALYTICS_SNAPSHOT_INTERVAL is absent.
const DefaultAnalyticsSnapshotInterval = 4 * time.Hour

// AnalyticsSnapshotIntervalError is Load's error for an invalid UZI_ANALYTICS_SNAPSHOT_INTERVAL.
const AnalyticsSnapshotIntervalError = "UZI_ANALYTICS_SNAPSHOT_INTERVAL must be 0 (off) or a Go duration of at least 1h"

// Load reads configuration from the environment and validates it. It returns
// an error (rather than exiting) so the caller controls the failure path.
func Load() (Config, error) {
	cfg := Config{
		Addr:            getenv("API_ADDR", ":8080"),
		TLSAddr:         getenv("API_TLS_ADDR", ":8443"),
		FrontendOrigin:  getenv("FRONTEND_ORIGIN", "http://127.0.0.1:8080"),
		AuthTokenTTL:    parseDuration("AUTH_TOKEN_TTL", 168*time.Hour),
		RateLimitMax:    parseInt("RATE_LIMIT_MAX", 10),
		RateLimitWindow: parseDuration("RATE_LIMIT_WINDOW", time.Minute),
		TrustedProxies:  parseTrustedProxies(os.Getenv("TRUSTED_PROXIES")),
	}

	// The three boot secrets each come from the plain variable or from a
	// <NAME>_FILE path (a mounted Docker/Kubernetes secret), never both.
	dbURL, dbSource, err := resolveSecret("DATABASE_URL")
	if err != nil {
		return Config{}, err
	}
	cfg.DatabaseURL = dbURL
	if strings.TrimSpace(cfg.DatabaseURL) == "" {
		return Config{}, fmt.Errorf("%s is required", dbSource)
	}
	cfg.DBMaxConns, cfg.DBMaxConnsSource = resolveDBMaxConns(os.Getenv("DB_MAX_CONNS"), cfg.DatabaseURL)
	cfg.DBMinIdleConns, cfg.DBMinIdleConnsSource = resolveDBMinIdleConns(os.Getenv("DB_MIN_IDLE_CONNS"), cfg.DatabaseURL)

	jwtRaw, jwtSource, err := resolveSecret("JWT_SECRET")
	if err != nil {
		return Config{}, err
	}
	secret, err := validateSecret(jwtSource, jwtRaw)
	if err != nil {
		return Config{}, err
	}
	cfg.JWTSecret = secret

	// Registration policy. The kill-switch is a security control, so — unlike the
	// tuning knobs below — a set-but-malformed value aborts boot (loud
	// misconfiguration, same stance as the seed guards) rather than silently
	// defaulting to open.
	regEnabled, err := parseBool("UZI_REGISTRATION_ENABLED", true)
	if err != nil {
		return Config{}, err
	}
	cfg.RegistrationEnabled = regEnabled
	cfg.EvalGradingEnabled, err = parseBool("UZI_EVAL_GRADING_ENABLED", false)
	if err != nil {
		return Config{}, err
	}
	cfg.EvalPairedAdmissionEnabled, err = parseBool("UZI_EVAL_PAIRED_ADMISSION_ENABLED", false)
	if err != nil {
		return Config{}, err
	}
	cfg.EvalWallExtendEnabled, err = parseBool("UZI_EVAL_WALL_EXTEND_ENABLED", false)
	if err != nil {
		return Config{}, err
	}
	cfg.AllowedEmailDomains = parseEmailDomains(os.Getenv("UZI_ALLOWED_EMAIL_DOMAINS"))

	// Boot guard for the at-rest encryption key, same stance as JWT_SECRET: a
	// missing/short/mis-encoded UZI_SECRET_KEY aborts start rather than running
	// with unencryptable or guessable-keyed token storage.
	keyRaw, keySource, err := resolveSecret("UZI_SECRET_KEY")
	if err != nil {
		return Config{}, err
	}
	key, err := secretbox.DecodeKey(keySource, keyRaw)
	if err != nil {
		return Config{}, fmt.Errorf("%w; generate one with: openssl rand -base64 32", err)
	}
	cfg.SecretKey = key

	allowed, err := parseAllowedBaseURLs(getenv("FORGE_ALLOWED_BASE_URLS", defaultForgeBaseURL))
	if err != nil {
		return Config{}, err
	}
	cfg.ForgeAllowedBaseURLs = allowed
	// PRD #602 M2: the SEPARATE agent-source SSRF allowlist. Default EMPTY (the
	// feature is off by default), so unlike the forge list an empty value is NOT a
	// boot error — but a present-but-non-https/malformed entry still is (fail-closed).
	agentSourceAllowed, err := parseAgentSourceAllowedBaseURLs(getenv("AGENT_SOURCE_ALLOWED_BASE_URLS", ""))
	if err != nil {
		return Config{}, err
	}
	cfg.AgentSourceAllowedBaseURLs = agentSourceAllowed
	// PRD #1909 M6: the product-skills allowlist, default EMPTY (feature off, instance still boots).
	productSkillsAllowed, err := parseBaseURLAllowlist("UZI_PRODUCT_SKILLS_ALLOWED_BASE_URLS", getenv("UZI_PRODUCT_SKILLS_ALLOWED_BASE_URLS", ""))
	if err != nil {
		return Config{}, err
	}
	cfg.ProductSkillsAllowedBaseURLs = productSkillsAllowed
	// PRD #4173 D8: the issue tracker allowlist, default EMPTY (no connection can be created, instance still boots).
	issueTrackerAllowed, err := parseBaseURLAllowlist("ISSUE_TRACKER_ALLOWED_BASE_URLS", getenv("ISSUE_TRACKER_ALLOWED_BASE_URLS", ""))
	if err != nil {
		return Config{}, err
	}
	cfg.IssueTrackerAllowedBaseURLs = issueTrackerAllowed
	// PRD #4320: the model-provider allowlist (exact URL with path), default EMPTY (feature off).
	cfg.ProviderAllowLoopback, err = parseBool("UZI_PROVIDER_ALLOW_LOOPBACK", false)
	if err != nil {
		return Config{}, err
	}
	cfg.ProviderAllowedBaseURLs, err = parseProviderAllowlist(getenv("UZI_PROVIDER_ALLOWED_BASE_URLS", ""), cfg.ProviderAllowLoopback)
	if err != nil {
		return Config{}, err
	}
	// PRD #4322 M3 D41: the isolated lane's provider gateway hosts, parsed even with the lane off.
	cfg.IsolatedProviderHosts, err = parseIsolatedProviderHosts(getenv("UZI_ISOLATED_PROVIDER_HOSTS", ""))
	if err != nil {
		return Config{}, err
	}
	cfg.ProviderExtraCAFile = strings.TrimSpace(getenv("UZI_PROVIDER_EXTRA_CA_FILE", ""))
	if cfg.ProviderExtraCAFile != "" {
		cfg.ProviderExtraCAPEM, err = loadProviderExtraCA(cfg.ProviderExtraCAFile)
		if err != nil {
			return Config{}, err
		}
	}
	cfg.ForgePollInterval = parseDuration("FORGE_POLL_INTERVAL", time.Minute)
	cfg.ForgeReconcileEvery = parseInt("FORGE_RECONCILE_EVERY", 10)
	cfg.ForgeHTTPTimeout = parseDuration("FORGE_HTTP_TIMEOUT", 15*time.Second)
	cfg.SettingsCacheTTL = parseDuration("SETTINGS_CACHE_TTL", 5*time.Second)
	cfg.ForgeRateLimitMax = parseInt("FORGE_RATE_LIMIT_MAX", 30)
	cfg.ForgeRateLimitWindow = parseDuration("FORGE_RATE_LIMIT_WINDOW", time.Minute)
	cfg.ForgeInteractiveRateMax = parseInt("FORGE_INTERACTIVE_RATE_MAX", 120)
	// Deliberately tighter than the forge budget: these two routes DM an arbitrary
	// member id, so a low per-user burst cap plus the per-target cooldown is the
	// abuse control.
	cfg.SlackDMRateLimitMax = parseInt("SLACK_DM_RATE_LIMIT_MAX", 6)
	cfg.SlackDMRateLimitWindow = parseDuration("SLACK_DM_RATE_LIMIT_WINDOW", time.Minute)
	// 60/min: ~5x the 12/min a 5s poll costs, so uzi login never trips its own limit
	// (authLimiter's 10/min would). See the field doc for why this and the returned
	// interval are one decision.
	cfg.CLIPollRateLimitMax = parseInt("CLI_POLL_RATE_LIMIT_MAX", 60)
	cfg.CLIPollRateLimitWindow = parseDuration("CLI_POLL_RATE_LIMIT_WINDOW", time.Minute)
	cfg.BoardOrderRateLimitMax = parseInt("BOARD_ORDER_RATE_LIMIT_MAX", 120)
	cfg.BoardOrderRateLimitWindow = parseDuration("BOARD_ORDER_RATE_LIMIT_WINDOW", time.Minute)
	cfg.V1RateLimitMax = parseInt("V1_RATE_LIMIT_MAX", 120)
	cfg.V1RateLimitWindow = parseDuration("V1_RATE_LIMIT_WINDOW", time.Minute)
	cfg.OAuthRateLimitMax = parseInt("OAUTH_RATE_LIMIT_MAX", 60)
	cfg.OAuthRateLimitWindow = parseDuration("OAUTH_RATE_LIMIT_WINDOW", time.Minute)
	// parseNonNegDuration (not parseDuration): 0 is a legitimate value here —
	// it disables the privilege sweep — and parseDuration rejects 0.
	cfg.PrivilegeCheckInterval = parseNonNegDuration("UZI_PRIVILEGE_CHECK_INTERVAL", 24*time.Hour)
	// Run scheduler (PRD #241). parseNonNegDuration: 0 disables it. Default 1m — a
	// tight wake cadence is cheap (a single indexed claim query per tick) and keeps
	// scheduled fires punctual.
	cfg.SchedulerCheckInterval = parseNonNegDuration("UZI_SCHEDULER_CHECK_INTERVAL", time.Minute)

	// Vault-lock Slack notice (PRD #890). The kill-switch is a control, so — same
	// loud-on-misconfig stance as RegistrationEnabled — a set-but-malformed value
	// aborts boot rather than silently defaulting to on.
	vaultLockNotice, err := parseBool("UZI_VAULT_LOCK_NOTICE_ENABLED", true)
	if err != nil {
		return Config{}, err
	}
	cfg.VaultLockNoticeEnabled = vaultLockNotice
	cfg.VaultLockNoticeInterval = parseNonNegDuration("UZI_VAULT_LOCK_NOTICE_INTERVAL", 15*time.Minute)
	if cfg.VaultLockNoticeInterval <= 0 {
		// Clamp a non-positive interval back to the default: D1 forbids this tuning
		// knob from becoming a hidden second off-switch. The only off-switches are
		// UZI_VAULT_LOCK_NOTICE_ENABLED and the per-user slack_notify gate.
		cfg.VaultLockNoticeInterval = 15 * time.Minute
	}
	// The boot one-shot grace delay. Not clamped: a non-positive value legitimately
	// means "fire the one-shot immediately", and the call site guards the timer.
	cfg.VaultLockNoticeGraceDelay = parseNonNegDuration("UZI_VAULT_LOCK_NOTICE_GRACE", 30*time.Second)

	// History usage refold (PRD #1079 M3). The kill-switch is a control, so — same
	// loud-on-misconfig stance as the vault-lock switch above — a set-but-malformed
	// value aborts boot rather than silently defaulting to on.
	usageRefold, err := parseBool("UZI_USAGE_REFOLD_ENABLED", true)
	if err != nil {
		return Config{}, err
	}
	cfg.UsageRefoldEnabled = usageRefold
	// The batch size is loud-on-misconfig too (a set-but-malformed or non-positive
	// value aborts boot), so a tuning typo cannot silently fall back to the default.
	cfg.UsageRefoldBatch, err = parsePositiveInt("UZI_USAGE_REFOLD_BATCH", 50)
	if err != nil {
		return Config{}, err
	}

	// Per-user Claude rate-limit poller (PRD #53). parseNonNegDuration (not
	// parseDuration): 0 is legitimate — it disables the engine. A nonzero value
	// below the 1m floor is clamped up, because the header-probe fallback spends the
	// user's own tokens and a tight interval multiplies that spend (D2).
	cfg.UsagePollInterval = parseNonNegDuration("UZI_USAGE_POLL_INTERVAL", 5*time.Minute)
	if cfg.UsagePollInterval > 0 && cfg.UsagePollInterval < time.Minute {
		slog.Warn("UZI_USAGE_POLL_INTERVAL is below the 1m floor; clamping up (the header probe spends users' own Anthropic tokens, so a tight interval is a footgun)",
			"configured", cfg.UsagePollInterval.String(),
			"clamped_to", time.Minute.String())
		cfg.UsagePollInterval = time.Minute
	}
	// Per-account Codex rate-limit poller (PRD #1209 M2). parseNonNegDuration: 0 is
	// legitimate — it disables the engine (no Boot, no ticker, no poke, no staged
	// reconcile). A nonzero value below the 1m floor is clamped up — NOT because the poll
	// spends a token (the Codex usage GET is free), but to bound provider EGRESS to the
	// fixed usage host: a tight interval fires one request per linked account per tick with
	// no added freshness.
	cfg.CodexUsagePollInterval = parseNonNegDuration("UZI_CODEX_USAGE_POLL_INTERVAL", 5*time.Minute)
	if cfg.CodexUsagePollInterval > 0 && cfg.CodexUsagePollInterval < time.Minute {
		slog.Warn("UZI_CODEX_USAGE_POLL_INTERVAL is below the 1m floor; clamping up (the Codex usage read is free, but a tight interval floods the fixed usage host with per-account egress for no added freshness)",
			"configured", cfg.CodexUsagePollInterval.String(),
			"clamped_to", time.Minute.String())
		cfg.CodexUsagePollInterval = time.Minute
	}
	// Auto-selection policy (PRD #111 D6). parseNonNegInt, not parseInt: 0 is
	// meaningful for all three — no floor, exact-tie-only, no in-flight bias — and
	// parseInt would silently substitute the default for it.
	cfg.AutoselectMinHeadroom = parseNonNegInt("UZI_AUTOSELECT_MIN_HEADROOM", 15)
	if cfg.AutoselectMinHeadroom > 100 {
		// Not merely odd: headroom is min(100-five, 100-seven), so it can never
		// exceed 100 and a floor above it classifies EVERY token below_threshold.
		// Auto would then permanently fall back, looking exactly like a broken
		// selector rather than a mis-set knob. Clamp loudly.
		slog.Warn("UZI_AUTOSELECT_MIN_HEADROOM is above 100; clamping (headroom is a 0..100 percentage, so a higher floor is unsatisfiable and would make every token ineligible)",
			"configured", cfg.AutoselectMinHeadroom, "clamped_to", 100)
		cfg.AutoselectMinHeadroom = 100
	}
	// Deliberately NOT clamped: a tie window wider than 100 points is degenerate but
	// coherent — every measurable token clusters and the pick falls through to
	// soonest-reset then lowest id, which is still a total order and still
	// deterministic. Nothing breaks, so there is nothing to warn about.
	cfg.AutoselectHeadroomTiePct = parseNonNegInt("UZI_AUTOSELECT_HEADROOM_TIE_PCT", 5)
	cfg.AutoselectInflightPenalty = parseNonNegInt("UZI_AUTOSELECT_INFLIGHT_PENALTY", 3)
	// The default TRACKS the poll interval rather than being a constant, so the two
	// stay related when an operator retunes polling. With polling disabled this is
	// 0 — nothing is ever fresh — which is the correct answer for a gauge nothing
	// updates, and matches what rateLimitStale already reports for the same case.
	cfg.AutoselectMaxStaleness = parseNonNegDuration("UZI_AUTOSELECT_MAX_STALENESS", 3*cfg.UsagePollInterval)
	// Ordering (#3844). A typo falls back to the default with a boot warning rather than
	// failing startup, the same shape as UZI_EPHEMERAL_DEFAULT_SIZE.
	cfg.AutoselectOrder = autoselect.Order(strings.TrimSpace(getenv("UZI_AUTOSELECT_ORDER", string(autoselect.OrderResetFirst))))
	if cfg.AutoselectOrder != autoselect.OrderResetFirst && cfg.AutoselectOrder != autoselect.OrderHeadroomFirst {
		slog.Warn("UZI_AUTOSELECT_ORDER is not a known order; falling back to \"reset_first\"",
			"configured", string(cfg.AutoselectOrder),
			"valid", []string{string(autoselect.OrderResetFirst), string(autoselect.OrderHeadroomFirst)})
		cfg.AutoselectOrder = autoselect.OrderResetFirst
	}

	usageProbe, err := parseBool("UZI_USAGE_PROBE", true)
	if err != nil {
		return Config{}, err
	}
	cfg.UsageProbe = usageProbe
	cfg.AnthropicHTTPTimeout = parseDuration("UZI_ANTHROPIC_HTTP_TIMEOUT", 15*time.Second)

	cfg.RunTimeout = parseDuration("RUN_TIMEOUT", 6*time.Hour)
	cfg.RunWallCeiling = min(max(24*time.Hour, cfg.RunTimeout), 72*time.Hour)
	if raw := strings.TrimSpace(os.Getenv("RUN_WALL_CEILING")); raw != "" {
		var err error
		cfg.RunWallCeiling, err = time.ParseDuration(strings.TrimSpace(raw))
		if err != nil {
			return Config{}, fmt.Errorf("RUN_WALL_CEILING: %w", err)
		}
		if cfg.RunWallCeiling < time.Second || cfg.RunWallCeiling < cfg.RunTimeout || cfg.RunWallCeiling > 72*time.Hour {
			return Config{}, fmt.Errorf("RUN_WALL_CEILING must be at least 1s, at least RUN_TIMEOUT, and at most 72h")
		}
	}
	cfg.AnalyticsSnapshotInterval = DefaultAnalyticsSnapshotInterval
	if raw, present := os.LookupEnv("UZI_ANALYTICS_SNAPSHOT_INTERVAL"); present {
		d, err := time.ParseDuration(raw)
		if err != nil || d < 0 || (d != 0 && d < time.Hour) {
			return Config{}, errors.New(AnalyticsSnapshotIntervalError)
		}
		cfg.AnalyticsSnapshotInterval = d
	}
	cfg.PlanCrossCheckMaxRevisions = DefaultPlanCrossCheckMaxRevisions
	if raw, present := os.LookupEnv("PLAN_CROSS_CHECK_MAX_REVISIONS"); present {
		value, err := strconv.ParseInt(raw, 10, 32)
		if err != nil || value < 0 || value > int64(MaxPlanCrossCheckMaxRevisions) {
			return Config{}, fmt.Errorf("PLAN_CROSS_CHECK_MAX_REVISIONS must be an integer from 0 to %d", MaxPlanCrossCheckMaxRevisions)
		}
		cfg.PlanCrossCheckMaxRevisions = int32(value)
	}
	cfg.PlanCrossCheckTimeout = 30 * time.Minute
	if cfg.RunTimeout > 0 && cfg.PlanCrossCheckTimeout >= cfg.RunTimeout {
		// An install with a short RUN_TIMEOUT and no explicit checker timeout must
		// still boot after upgrade; an explicit value is validated strictly below.
		cfg.PlanCrossCheckTimeout = cfg.RunTimeout / 2
	}
	if raw, present := os.LookupEnv("PLAN_CROSS_CHECK_TIMEOUT"); present {
		value, err := time.ParseDuration(raw)
		if err != nil {
			return Config{}, fmt.Errorf("PLAN_CROSS_CHECK_TIMEOUT: %w", err)
		}
		cfg.PlanCrossCheckTimeout = value
	}
	if cfg.PlanCrossCheckTimeout <= 0 || cfg.PlanCrossCheckTimeout > 2*time.Hour || cfg.PlanCrossCheckTimeout >= cfg.RunTimeout {
		return Config{}, fmt.Errorf("PLAN_CROSS_CHECK_TIMEOUT must be positive, at most 2h, and below RUN_TIMEOUT")
	}
	cfg.CodeCrossCheckTimeout = 30 * time.Minute
	if raw, present := os.LookupEnv("CODE_CROSS_CHECK_TIMEOUT"); present {
		value, err := time.ParseDuration(raw)
		if err != nil {
			return Config{}, fmt.Errorf("CODE_CROSS_CHECK_TIMEOUT: %w", err)
		}
		cfg.CodeCrossCheckTimeout = value
	}
	if cfg.CodeCrossCheckTimeout <= 0 || cfg.CodeCrossCheckTimeout > 2*time.Hour {
		return Config{}, fmt.Errorf("CODE_CROSS_CHECK_TIMEOUT must be positive and at most 2h")
	}
	cfg.RunIdleTimeout = parseDuration("RUN_IDLE_TIMEOUT", 10*time.Minute)
	// PRD #517 M5: the interactive-task park's worker-side idle backstop, delivered on
	// the claim (like RunIdleTimeout). Shorter than chat's 60m because a parked task pins
	// a git clone/HOME + worker slot; on idle the worker gracefully finalizes (push, MR
	// iff open_mr) → completed. There is deliberately NO server-side park-age sweep: a
	// dead-worker park follows stale-worker recovery (episode requeue or recorded-state
	// owner hold/worker_lost failure), not a new
	// TASK_IDLE_TIMEOUT completing a run the server cannot push.
	cfg.WorkerTaskIdleTimeout = parseDuration("WORKER_TASK_IDLE_TIMEOUT", 30*time.Minute)
	cfg.RunMaxIterations = parseInt("RUN_MAX_ITERATIONS", 5)
	// issue #785: dedicated budget for a NON-interactive `uzi handoff` task run, decoupled
	// from RUN_TIMEOUT / RUN_MAX_ITERATIONS.
	cfg.HandoffRunTimeout = parseDuration("HANDOFF_RUN_TIMEOUT", 4*time.Hour)
	cfg.HandoffRunMaxIterations = parseInt("HANDOFF_RUN_MAX_ITERATIONS", 10)
	cfg.PlanMaxRevisions = parseInt("PLAN_MAX_REVISIONS", 3)
	// Fresh execute() resets worker-memory question budgets, including ordinary
	// transient/limit/credential redispatch within the same recovery episode.
	// RUN_MAX_REQUEUES bounds charged worker-death retries, not total attempts
	// or questions per episode or lifetime; this introduces no runtime budget.
	cfg.QuestionMax = parseInt("QUESTION_MAX", 5)
	cfg.QuestionTimeoutSeconds = parseInt("QUESTION_TIMEOUT_SECONDS", 86400)
	// PRD #1226 M5 (D6): the completion-hold owner-continue window, default 900s.
	cfg.CompletionHoldWindowSeconds = parseInt("COMPLETION_HOLD_WINDOW_SECONDS", 900)
	cfg.RunMaxRequeues = parseNonNegInt("RUN_MAX_REQUEUES", 3)
	cfg.WorkerHeartbeatInterval = parseDuration("WORKER_HEARTBEAT_INTERVAL", 15*time.Second)
	cfg.WorkerHeartbeatStale = parseDuration("WORKER_HEARTBEAT_STALE", 45*time.Second)
	// PRD #837 M4: the disk-pressure threshold. There is no shared float parser, so parse
	// inline. Soft-parse: this is a display/lifecycle tuning knob, not a security lever, so
	// a malformed or out-of-range override keeps the 0.90 default and warns rather than
	// failing boot. Valid range is (0,1]: 0 would make every worker perpetually pressured
	// and >1 is unsatisfiable.
	cfg.DiskPressureThreshold = 0.90
	if raw := strings.TrimSpace(os.Getenv("UZI_DISK_PRESSURE_THRESHOLD")); raw != "" {
		if v, err := strconv.ParseFloat(raw, 64); err == nil && v > 0 && v <= 1 {
			cfg.DiskPressureThreshold = v
		} else {
			slog.Warn("UZI_DISK_PRESSURE_THRESHOLD is not a float in (0,1]; keeping the 0.90 default (this is a display/lifecycle tuning knob, so a bad value is non-fatal)",
				"value", raw)
		}
	}
	// DB_STORAGE_CAPACITY_BYTES: a positive base-10 int64 byte count of at most 1 EiB (the same
	// bound deploy/chart/templates/_helpers.tpl enforces). Unset is silently 0; a set but
	// unparseable, nonpositive or oversized value is 0 with one boot warning. Non-fatal: it
	// only feeds the db.size health check.
	if raw := strings.TrimSpace(os.Getenv("DB_STORAGE_CAPACITY_BYTES")); raw != "" {
		if v, perr := strconv.ParseInt(raw, 10, 64); perr == nil && v > 0 && v <= maxDBStorageCapacityBytes {
			cfg.DBStorageCapacityBytes = v
		} else {
			slog.Warn("DB_STORAGE_CAPACITY_BYTES is not a positive integer of at most 1 EiB (1152921504606846976 bytes); ignoring it, so the db.size health check is `na`",
				"value", raw)
		}
	}
	// 0 (or unset) delegates to the sweeper's own built-in 15s default, so current
	// behaviour is preserved unless SWEEP_INTERVAL is explicitly set.
	cfg.SweepInterval = parseNonNegDuration("SWEEP_INTERVAL", 0)
	// PRD #1390 M1 (D1): the boot-grace window that anchors on listener-ready. parseNonNegDuration
	// so 0 is a legitimate value ("immediate", today's behaviour) rather than falling back to the
	// default. Default 60s = WORKER_HEARTBEAT_STALE (45s) + WORKER_HEARTBEAT_INTERVAL (15s).
	cfg.SweeperBootGrace = parseNonNegDuration("SWEEPER_BOOT_GRACE", 60*time.Second)
	// PRD #1390 M2a (D11): the terminal-pending lease + pending_overflow closure clock. Default 1h.
	cfg.TerminalPendingLease = parseDuration("TERMINAL_PENDING_LEASE", time.Hour)
	// PRD #1390 M2a: the absolute snapshot-entry ceiling. Loud-on-misconfig (like
	// UZI_USAGE_REFOLD_BATCH), so a set-but-non-positive value aborts boot rather than
	// silently taking 256.
	cfg.ActiveSnapshotMaxEntries, err = parsePositiveInt("ACTIVE_SNAPSHOT_MAX_ENTRIES", 256)
	if err != nil {
		return Config{}, err
	}
	// PRD #1390 M2a / #1391: the pending-outcome quota (terminal_pending entries per snapshot).
	// parseNonNegInt so 0 is legal (list no pending entries) and a malformed value falls back.
	cfg.WorkerOutboxMaxPending = parseNonNegInt("WORKER_OUTBOX_MAX_PENDING", 32)
	// PRD #1391 Run B M3c: the terminal-fence gap-recovery ceiling. parseNonNegInt so 0 is legal
	// (any missing seq past `through` is immediately unrecoverable) and a malformed value falls back.
	cfg.WorkerGapFillMax = parseNonNegInt("WORKER_GAP_FILL_MAX", 10000)
	// PRD #1390 M2a / D7: the rollback switch. loud-on-misconfig (a control knob), matching
	// UZI_USAGE_REFOLD_ENABLED — a set-but-malformed value aborts boot rather than silently
	// defaulting.
	cfg.ActiveSnapshotDisabled, err = parseBool("UZI_ACTIVE_SNAPSHOT_DISABLED", false)
	if err != nil {
		return Config{}, err
	}
	cfg.MRReviewQuietPeriod = parseNonNegDuration("MR_REVIEW_QUIET_PERIOD", 3*time.Minute)
	cfg.WorkerPollInterval = parseDuration("WORKER_POLL_INTERVAL", 3*time.Second)
	cfg.WorkerAffinityGrace = parseDuration("WORKER_AFFINITY_GRACE", 2*time.Minute)
	// #2705: a stale-requeued run stays pinned to its previous worker this long while that
	// worker's row exists; 0 disables the pin. The pin runs from status_since (the requeue, or
	// a later Codex account promotion, which opens a new queued episode). WORKER_AFFINITY_CEILING
	// bounds each queued episode, not the total.
	cfg.WorkerStaleRequeueGrace = parseNonNegDuration("WORKER_STALE_REQUEUE_GRACE", 10*time.Minute)
	// PRD #628 D3a: the run-lane affinity ceiling. ClaimRun now pins a promoted run
	// to its prior worker while its row exists and it is heartbeating or draining
	// (PRD #1030, verified against ClaimRun on 2026-09-08; the earlier comment
	// incorrectly excluded draining workers). This ceiling bounds the pathology a pure
	// liveness test would strand forever. Generous by design (a healthy worker
	// re-claims its own promoted run within one poll long before this fires) and much
	// longer than the 2-min WorkerAffinityGrace, which stays the CHAT lane's grace
	// (ClaimChatRun gets no liveness short-circuit in M1's scope).
	// PRD #759 M3: raised 30m→2h so an alive-but-busy original worker holds its
	// promoted (parked) run long enough to re-claim it with the intact SDK session
	// before an idle peer takes it. The affinity clock is stamped at PROMOTION
	// (PromoteLimitWaitRuns sets updated_at = now()), so this bounds post-promotion
	// queue-dwell, NOT park duration; it stays FLAT, not park-duration-aware (D3a:
	// no crisp claim-time signal isolates a park promotion).
	cfg.WorkerAffinityCeiling = parseDuration("WORKER_AFFINITY_CEILING", 2*time.Hour)
	// PRD #216: a queued run older than this grace is exempt from the fleet-aware
	// spread (fail-open, D4). Tracks the poll interval so the two stay related.
	cfg.WorkerSpreadGrace = parseDuration("WORKER_SPREAD_GRACE", 3*cfg.WorkerPollInterval)
	// PRD #320 D4: a demoted (judge/self_improve) run older than this collapses to
	// normal priority so background work can never starve. The default is
	// deliberately minutes-scale — it measures run-age starvation, NOT the
	// sub-minute poll-cadence timescale of the sibling graces (WorkerSpreadGrace,
	// WorkerAffinityGrace) — so it does NOT track WorkerPollInterval.
	cfg.WorkerBackgroundGrace = parseDuration("RUN_BACKGROUND_GRACE", 15*time.Minute)

	// PRD #35. parseNonNegInt, so RUN_LIMIT_MAX_WAITS=0 is legal and means "never
	// park" — the deliberate off switch for an operator who wants today's
	// fail-immediately behaviour. RUN_MAX_REQUEUES=0 similarly disables automatic
	// requeues, but still permits an explicit owner resume attempt from exhaustion.
	cfg.RunLimitMaxWaits = parseNonNegInt("RUN_LIMIT_MAX_WAITS", 5)
	cfg.RunLimitMaxPark = parseDuration("RUN_LIMIT_MAX_PARK", 8*24*time.Hour)

	// Transient-recovery park (issue #1197). parseDuration, so an invalid/non-positive
	// value silently falls back to the default (like RUN_LIMIT_MAX_PARK): these shape the
	// auto-promote cadence and have no off switch — there is no "never recover" mode.
	cfg.RunRecoveryParkBase = parseDuration("RUN_RECOVERY_PARK_BASE", time.Minute)
	cfg.RunCodexIdleStallMaxParks = 3
	if n, err := strconv.ParseInt(strings.TrimSpace(os.Getenv("RUN_CODEX_IDLE_STALL_MAX_PARKS")), 10, 32); err == nil && n >= 0 && n <= 2147483646 {
		cfg.RunCodexIdleStallMaxParks = int(n)
	}
	cfg.RunRetainedRecoveryMaxParks = parseNonNegInt("RUN_RETAINED_RECOVERY_MAX_PARKS", 3)
	cfg.RunRecoveryMaxPark = parseDuration("RUN_RECOVERY_MAX_PARK", 30*time.Minute)

	// Forge-unreachable lifetime timed-park allowance. After the allowance is
	// consumed, the next exhausted group waits for owner Resume with NULL retry.
	// RUN_FORGE_UNREACHABLE_MAX_PARKS=0 deliberately permits unlimited timed parks.
	cfg.RunForgeUnreachableMaxParks = parseNonNegInt("RUN_FORGE_UNREACHABLE_MAX_PARKS", 6)
	// Plan-gate re-presentation refusal cap (PRD #1795 M1). parseNonNegInt, so
	// RUN_GATE_REFUSAL_MAX=0 is legal and means "unlimited", the same off switch as
	// RUN_FORGE_UNREACHABLE_MAX_PARKS. Default 3 refused claims.
	cfg.RunGateRefusalMax = parseNonNegInt("RUN_GATE_REFUSAL_MAX", 3)

	// Data-volume-full park cap (PRD #1809 M5, D6). parseNonNegInt, the forge cap's parser:
	// UZI_RUN_DISK_PARK_MAX=0 is legal and means "unlimited" (never fail on the count), and an
	// invalid or negative value falls back to the default of 3 counted disk parks.
	cfg.RunDiskParkMax = parseNonNegInt("UZI_RUN_DISK_PARK_MAX", 3)

	// Provider-transient park bound (PRD #1733). parseNonNegDuration, NOT parseDuration:
	// RUN_PROVIDER_PARK_MAX_DURATION=0 is legal and disables the hold (parseDuration would turn
	// it into the default), while a negative or malformed value falls back to 24h.
	cfg.RunProviderParkMaxDuration = parseNonNegDuration("RUN_PROVIDER_PARK_MAX_DURATION", 24*time.Hour)

	cfg.SkillMaxBytes = parseInt("SKILL_MAX_BYTES", 65536)
	cfg.SkillsMaxPerRun = parseInt("SKILLS_MAX_PER_RUN", 32)

	// Chat agent (PRD #39 Decision 3). Idle windows are generous — an idle-death
	// discards the conversation, so the Continue affordance is the recovery, not a
	// tight reaper. The server idle backstop sits above the worker's own idle timer.
	cfg.ChatIdleTimeout = parseDuration("CHAT_IDLE_TIMEOUT", 70*time.Minute)
	cfg.WorkerChatIdleTimeout = parseDuration("WORKER_CHAT_IDLE_TIMEOUT", 60*time.Minute)
	cfg.WorkerChatTurnTimeout = parseDuration("WORKER_CHAT_TURN_TIMEOUT", 10*time.Minute)
	cfg.ChatMaxTurns = parseInt("CHAT_MAX_TURNS", 50)
	cfg.ChatRateLimitMax = parseInt("CHAT_RATE_LIMIT_MAX", 60)
	cfg.ChatRateLimitWindow = parseDuration("CHAT_RATE_LIMIT_WINDOW", time.Minute)
	cfg.JudgeRateLimitMax = parseInt("JUDGE_RATE_LIMIT_MAX", 60)
	cfg.JudgeRateLimitWindow = parseDuration("JUDGE_RATE_LIMIT_WINDOW", time.Minute)
	cfg.ProposalRateLimitMax = parseInt("PROPOSAL_RATE_LIMIT_MAX", 20)
	cfg.ProposalRateLimitWindow = parseDuration("PROPOSAL_RATE_LIMIT_WINDOW", time.Minute)
	cfg.HostedRateLimitMax = parseInt("HOSTED_RATE_LIMIT_MAX", 10)
	cfg.HostedRateLimitWindow = parseDuration("HOSTED_RATE_LIMIT_WINDOW", time.Minute)
	// PRD #108 M5. parseBool, not parseDuration/parseInt: a typo must abort boot,
	// because the two failure modes are not symmetric. A misread that silently
	// defaults to TRUE leaves an operator who typed `UZI_AUTOSTOP_ENABLED=flase`
	// believing they disarmed a behaviour that kills runs.
	autoStop, err := parseBool("UZI_AUTOSTOP_ENABLED", true)
	if err != nil {
		return Config{}, err
	}
	cfg.AutoStopEnabled = autoStop

	cfg.ProposalConfirmStuckTimeout = parseDuration("PROPOSAL_CONFIRM_STUCK_TIMEOUT", 2*time.Minute)
	// LOAD-BEARING ordering invariant (reviewer + auditor): the stuck-confirming sweep
	// must NEVER revert a proposal to pending while a legitimately-slow CreateIssue is
	// still in flight. If it did, the forge call could then succeed while
	// MarkProposalConfirmed (guarded on status='confirming') finds 'pending' -> 0 rows,
	// leaving a real issue created but the proposal re-confirmable into a DUPLICATE —
	// exactly what claim-first removed. The in-flight confirm window is bounded by
	// ForgeHTTPTimeout, so the sweep timeout MUST sit safely above it. Clamp up (never
	// trust a low operator value) with a full ForgeHTTPTimeout of margin, and warn.
	// 0 means the sweep is disabled, so it is left alone.
	if floor := 2 * cfg.ForgeHTTPTimeout; cfg.ProposalConfirmStuckTimeout > 0 && cfg.ProposalConfirmStuckTimeout < floor {
		slog.Warn("PROPOSAL_CONFIRM_STUCK_TIMEOUT is not safely above FORGE_HTTP_TIMEOUT; clamping up to protect the confirm ordering invariant (else a slow forge write could be reverted mid-flight and re-confirmed into a duplicate issue)",
			"configured", cfg.ProposalConfirmStuckTimeout.String(),
			"forge_http_timeout", cfg.ForgeHTTPTimeout.String(),
			"clamped_to", floor.String())
		cfg.ProposalConfirmStuckTimeout = floor
	}

	cfg.IssueFilingStuckTimeout = parseDuration("ISSUE_FILING_STUCK_TIMEOUT", 2*time.Minute)
	// Same LOAD-BEARING clamp as PROPOSAL_CONFIRM_STUCK_TIMEOUT above, and it matters
	// MORE here (PRD #68 Decision 7): the filing revert is a DELETE of the claim row, so
	// if the sweep reaped a claim while its CreateIssue was still legitimately in flight,
	// a retry or a concurrent POST would re-INSERT the coordinate and file a SECOND forge
	// issue — the exact duplicate claim-first exists to prevent. The in-flight window is
	// bounded by ForgeHTTPTimeout, so the sweep floor MUST sit safely above it. Clamp up
	// (never trust a low operator value); 0 disables the sweep and is left alone.
	if floor := 2 * cfg.ForgeHTTPTimeout; cfg.IssueFilingStuckTimeout > 0 && cfg.IssueFilingStuckTimeout < floor {
		slog.Warn("ISSUE_FILING_STUCK_TIMEOUT is not safely above FORGE_HTTP_TIMEOUT; clamping up (else a slow forge write could be swept mid-flight and re-filed into a duplicate issue)",
			"configured", cfg.IssueFilingStuckTimeout.String(),
			"forge_http_timeout", cfg.ForgeHTTPTimeout.String(),
			"clamped_to", floor.String())
		cfg.IssueFilingStuckTimeout = floor
	}

	cfg.CIWatchRunWindow = parseDuration("CI_WATCH_RUN_WINDOW", 14*24*time.Hour)
	// parseNonNegInt: 0 is legitimate here — it disables the pipeline sync.
	cfg.CIWatchMaxRefs = parseNonNegInt("CI_WATCH_MAX_REFS", 20)
	cfg.CIFixMaxJobs = parseInt("CI_FIX_MAX_JOBS", 10)
	cfg.CIFixLogTailBytes = parseInt("CI_FIX_LOG_TAIL_BYTES", 32768)
	cfg.CIAutofixMaxAttempts = parseInt("CI_AUTOFIX_MAX_ATTEMPTS", 2)
	// The floor is always kept: an operator list adds protected paths, it cannot drop a
	// forge's CI-config location.
	cfg.CIAutofixConfigPaths = append([]string{}, CIAutofixConfigFloor...)
	for _, p := range parseCommaList(os.Getenv("CI_AUTOFIX_CONFIG_PATHS")) {
		if !slices.Contains(cfg.CIAutofixConfigPaths, p) {
			cfg.CIAutofixConfigPaths = append(cfg.CIAutofixConfigPaths, p)
		}
	}

	// Slack ENV overlay (PRD #25). The tokens are passed through verbatim (their
	// live validity is surfaced by slacksvc when it connects, not at boot); the
	// public base URL is scheme-checked here so a bad deep-link base is a loud boot
	// failure rather than a broken button in every DM.
	cfg.SlackBotToken = strings.TrimSpace(os.Getenv("SLACK_BOT_TOKEN"))
	cfg.SlackAppToken = strings.TrimSpace(os.Getenv("SLACK_APP_TOKEN"))
	cfg.SlackHTTPTimeout = parseDuration("SLACK_HTTP_TIMEOUT", 15*time.Second)
	if pub := strings.TrimSpace(os.Getenv("UZI_PUBLIC_BASE_URL")); pub != "" {
		if err := settings.ValidatePublicBaseURL(pub); err != nil {
			return Config{}, fmt.Errorf("UZI_PUBLIC_BASE_URL %s", err)
		}
		cfg.PublicBaseURL = pub
	}

	if err := loadSeedAdmin(&cfg); err != nil {
		return Config{}, err
	}
	// Must run after loadSeedAdmin (needs SeedEmail) and after the allowlist is
	// set (needs it for the default base URL and the allowlist check).
	if err := loadSeedForge(&cfg); err != nil {
		return Config{}, err
	}
	// Must run after loadSeedAdmin (the token belongs to the seed admin).
	if err := loadSeedAnthropic(&cfg); err != nil {
		return Config{}, err
	}
	// Must run after the SLACK_*/UZI_PUBLIC_BASE_URL overlay vars are read above
	// (it rejects a seed var whose overlay counterpart is also set).
	if err := loadSeedSlack(&cfg); err != nil {
		return Config{}, err
	}
	// PRD #836 M2. A typo in either release-check bool aborts boot (parseBool),
	// mirroring UZI_AUTOSTOP_ENABLED — these seed the initial app_settings defaults.
	if err := loadReleaseCheck(&cfg); err != nil {
		return Config{}, err
	}
	// Must run after FrontendOrigin is set (the redirect URL is derived from it).
	if err := loadOIDC(&cfg); err != nil {
		return Config{}, err
	}
	if err := loadWorkerHosting(&cfg); err != nil {
		return Config{}, err
	}
	if err := loadFetcherToken(&cfg); err != nil {
		return Config{}, err
	}
	// PRD #529 M2 ephemeral worker auto-provisioning knobs. These only tune the
	// provisioner's volume; the feature stays a strict no-op until both the instance
	// kill-switch and a user's opt-in are on. parseInt already floors at >0, so a
	// non-positive or malformed cap falls back to the default 2.
	cfg.EphemeralMaxPerUser = parseInt("UZI_EPHEMERAL_MAX_PER_USER", 2)
	cfg.EphemeralProvisionDeadline = parseDuration("UZI_EPHEMERAL_PROVISION_DEADLINE", 10*time.Minute)
	cfg.EphemeralSaturationDelay = parseDuration("UZI_EPHEMERAL_SATURATION_DELAY", 90*time.Second)
	lease, err := parseEphemeralLease(os.Getenv("UZI_EPHEMERAL_LEASE"))
	if err != nil {
		return Config{}, err
	}
	cfg.EphemeralLease = lease
	historyRetention, err := parseHistoryRetention(os.Getenv("UZI_HISTORY_RETENTION"))
	if err != nil {
		return Config{}, err
	}
	cfg.HistoryRetention = historyRetention
	// The default size must be a preset the controller can resolve — an unknown value
	// would provision a worker that never renders and sits pending until its token
	// expires (workersize's own doc). Reject a bad value at load rather than at use, and
	// fall back to "m" with a boot warning so a typo cannot silently disable the feature.
	cfg.EphemeralDefaultSize = strings.TrimSpace(getenv("UZI_EPHEMERAL_DEFAULT_SIZE", "m"))
	// Builtins only, by design (PRD #4213): the size table is not readable at config load, so
	// the env may name a shipped preset only. That is also what lets a size delete skip the env
	// overlay: a builtin cannot be deleted. An admin-set ephemeral_default_size may name any
	// existing size (checked at write time inside the settings transaction).
	if !builtin.ValidBuiltin(cfg.EphemeralDefaultSize) {
		slog.Warn("UZI_EPHEMERAL_DEFAULT_SIZE is not a builtin worker size preset; falling back to \"m\"",
			"configured", cfg.EphemeralDefaultSize, "valid", builtin.Names())
		cfg.EphemeralDefaultSize = "m"
	}
	// PRD #422: the concrete pinned hosted-worker image tag (deploy's workers.image.tag),
	// used as the hosted-worker upgrade-badge target. Optional, unvalidated at load (empty
	// falls back to the api's own release at classification time — today's behavior).
	cfg.HostedWorkerVersion = getenv("HOSTED_WORKER_VERSION", "")
	// PRD #4213: the chart-rendered ceilings and quota the admin size editor validates against.
	if err := loadWorkerSizeLimits(&cfg); err != nil {
		return Config{}, err
	}

	// Durable-recovery archive limits (PRD #1296 M2, D4/D6). parseInt/parseInt64/
	// parseDuration all floor at >0, so a non-positive or malformed override falls back
	// to the PRD default rather than disabling a ceiling.
	cfg.RecoveryMaxBundleBytes = parseInt64("UZI_RECOVERY_MAX_BUNDLE_BYTES", 64<<20)
	cfg.RecoveryReadyPayloadPerOwner = parseInt64("UZI_RECOVERY_READY_PAYLOAD_PER_OWNER_BYTES", 1<<30)
	cfg.RecoveryInstanceBytes = parseInt64("UZI_RECOVERY_INSTANCE_BYTES", 4<<30)
	cfg.RecoveryMaxCapturesPerClaim = parseInt("UZI_RECOVERY_MAX_CAPTURES_PER_CLAIM", 16)
	cfg.RecoveryMaxCapturesPerOwner = parseInt("UZI_RECOVERY_MAX_CAPTURES_PER_OWNER", 256)
	cfg.RecoveryReadyRetention = parseDuration("UZI_RECOVERY_READY_RETENTION", 7*24*time.Hour)
	cfg.RecoveryUploadRetryWindow = parseDuration("UZI_RECOVERY_UPLOAD_RETRY_WINDOW", 24*time.Hour)
	cfg.RecoveryMaxConcurrentUploads = parseInt("UZI_RECOVERY_MAX_CONCURRENT_UPLOADS", 2)
	cfg.RecoveryMaxConcurrentDownloads = parseInt("UZI_RECOVERY_MAX_CONCURRENT_DOWNLOADS", 2)
	cfg.RecoveryRequestDeadline = parseDuration("UZI_RECOVERY_REQUEST_DEADLINE", 120*time.Second)

	// Job-file limits (PRD #1909 D1).
	cfg.CIArtifactMaxFiles = int(clampToWorkerCeiling("UZI_CI_ARTIFACT_MAX_FILES", int64(parseInt("UZI_CI_ARTIFACT_MAX_FILES", 50)), 50))
	cfg.CIArtifactMaxBytes = clampToWorkerCeiling("UZI_CI_ARTIFACT_MAX_BYTES", parseInt64("UZI_CI_ARTIFACT_MAX_BYTES", 16<<20), 16<<20)
	cfg.JobInputFileMaxBytes = clampToWorkerCeiling("UZI_JOB_INPUT_FILE_MAX_BYTES", parseInt64("UZI_JOB_INPUT_FILE_MAX_BYTES", 25<<20), WorkerJobInputFileMaxBytes)
	cfg.JobInputsMaxFiles = int(clampToWorkerCeiling("UZI_JOB_INPUTS_MAX_FILES", int64(parseInt("UZI_JOB_INPUTS_MAX_FILES", 10)), WorkerJobInputsMaxFiles))
	cfg.JobInputsMaxBytes = clampToWorkerCeiling("UZI_JOB_INPUTS_MAX_BYTES", parseInt64("UZI_JOB_INPUTS_MAX_BYTES", 50<<20), WorkerJobInputsMaxBytes)
	cfg.JobOutputFileMaxBytes = parseInt64("UZI_JOB_OUTPUT_FILE_MAX_BYTES", 25<<20)
	cfg.JobOutputsMaxFiles = parseInt("UZI_JOB_OUTPUTS_MAX_FILES", 50)
	cfg.JobOutputsMaxBytes = parseInt64("UZI_JOB_OUTPUTS_MAX_BYTES", 100<<20)
	cfg.JobFilesPerOwnerBytes = parseInt64("UZI_JOB_FILES_PER_OWNER_BYTES", 256<<20)
	cfg.JobFilesInstanceBytes = parseInt64("UZI_JOB_FILES_INSTANCE_BYTES", 1<<30)
	cfg.StoredFilesBudgetBytes = parseInt64("UZI_STORED_FILES_BUDGET_BYTES", 4<<30)
	cfg.JobFilesRetention = parseDuration("UZI_JOB_FILES_RETENTION", 7*24*time.Hour)
	cfg.JobUploadTTL = parseDuration("UZI_JOB_UPLOAD_TTL", time.Hour)

	salvageForges, err := parseSalvageForges(getenv("UZI_SALVAGE_FORGES", ""))
	if err != nil {
		return Config{}, err
	}
	cfg.SalvageForges = salvageForges
	closureForges, err := parseForgeKinds("UZI_PREREQUISITE_CLOSURE_FORGES", getenv("UZI_PREREQUISITE_CLOSURE_FORGES", ""))
	if err != nil {
		return Config{}, err
	}
	cfg.PrerequisiteClosureForges = closureForges

	heldPublication, err := parseOnOff("UZI_HELD_PUBLICATION", true)
	if err != nil {
		return Config{}, err
	}
	cfg.HeldPublication = heldPublication

	adminRunDebug, err := parseOnOff("UZI_ADMIN_RUN_DEBUG", false)
	if err != nil {
		return Config{}, err
	}
	cfg.AdminRunDebug = adminRunDebug

	publicationResume, err := parseOnOff("RUN_PUBLICATION_RESUME_ENABLED", true)
	if err != nil {
		return Config{}, err
	}
	cfg.PublicationResume = publicationResume

	freshResume, err := parseOnOff("UZI_FRESH_RESUME", false)
	if err != nil {
		return Config{}, err
	}
	cfg.FreshResume = freshResume

	if err := loadBrokerScratch(&cfg); err != nil {
		return Config{}, err
	}

	// Must run after Addr and TLSAddr are set (it rejects the two colliding).
	if err := loadTLS(&cfg); err != nil {
		return Config{}, err
	}

	cfg.CookieSecure = originIsHTTPS(cfg.FrontendOrigin)

	return cfg, nil
}

// parseSalvageForges parses UZI_SALVAGE_FORGES: a comma list, each entry trimmed and
// lower-cased, empty entries ignored, duplicates collapsed. Every entry must be a forge
// kind uzi supports (github, gitlab, forgejo); anything else is an error so a typo refuses
// to start rather than silently leaving salvage off for that forge. Empty returns nil (off).
func parseSalvageForges(raw string) ([]string, error) {
	return parseForgeKinds("UZI_SALVAGE_FORGES", raw)
}

func parseForgeKinds(name, raw string) ([]string, error) {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		kind := strings.ToLower(strings.TrimSpace(part))
		if kind == "" {
			continue
		}
		switch kind {
		case "github", "gitlab", "forgejo":
		default:
			return nil, fmt.Errorf("%s: unknown forge %q (want a comma list of github, gitlab, forgejo)", name, kind)
		}
		if !slices.Contains(out, kind) {
			out = append(out, kind)
		}
	}
	return out, nil
}

// OIDCEnabled reports whether the OIDC SSO login flow is configured. Boot
// validation guarantees the issuer, client id, and client secret are all set
// together, so the issuer alone is a sufficient signal. This is deliberately
// decoupled from discovery success: OIDC can be enabled but degraded (the IdP was
// down at boot), in which case login attempts retry discovery and the SSO button
// must stay visible (PRD #45, Decision 8/9).
func (c Config) OIDCEnabled() bool { return c.OIDCIssuerURL != "" }

// IsolatedLaneEnabled reports whether the isolated research lane is enabled on this
// deployment (issue #1965). The chart renders UZI_FETCHER_TOKEN_SHA256 only inside
// `{{- if include "uzi.isolatedLaneEnabled" . }}` (deploy/chart/templates/api-deployment.yaml),
// so a set hash is the api's lane-enabled signal. A lane enabled with the optional key
// missing also reads off, which fails closed: the fetcher routes are unmounted too
// (fetcher_control.go), so nothing could serve a profile-bound run anyway.
func (c Config) IsolatedLaneEnabled() bool { return len(c.FetcherTokenSHA256) != 0 }

// AutoselectPolicy assembles the UZI_AUTOSELECT_* knobs into the pure ranker's
// Policy (PRD #111 D6).
//
// 🔴 IT IS A METHOD SO THERE CAN ONLY BE ONE. The policy is read in two places that
// must never disagree: the settings page classifies each token's live eligibility,
// and the claim path ranks on the same predicate. Two literals mapping four fields
// each is D21's failure in a new costume — and it fails SILENTLY, because both sides
// would be internally consistent while promising a token is eligible that the
// selector skips, with nothing going red. A shared constructor is the only version of
// "one policy" that a future field addition cannot quietly break.
func (c Config) AutoselectPolicy() autoselect.Policy {
	return autoselect.Policy{
		MinHeadroom:     c.AutoselectMinHeadroom,
		HeadroomTiePct:  c.AutoselectHeadroomTiePct,
		MaxStaleness:    c.AutoselectMaxStaleness,
		InflightPenalty: c.AutoselectInflightPenalty,
		Order:           c.AutoselectOrder,
	}
}

// loadOIDC reads and validates the OIDC SSO config and the password-login
// kill-switch (PRD #45, Decision 8). UZI_OIDC_ISSUER_URL enables the feature;
// issuer/client-id/client-secret are all-or-nothing (any-set-but-not-all is a loud
// boot failure, matching the other static boot guards). The issuer must be https,
// except loopback hosts for local development — mirroring the FORGE_ALLOWED_BASE_URLS
// posture: the issuer host is implicitly trusted because its discovery document
// dictates the token endpoint the client secret is POSTed to. The redirect URL is
// derived from FrontendOrigin. With UZI_PASSWORD_LOGIN_ENABLED=false and OIDC
// unconfigured, boot refuses (total lockout guard).
func loadOIDC(cfg *Config) error {
	pwEnabled, err := parseBool("UZI_PASSWORD_LOGIN_ENABLED", true)
	if err != nil {
		return err
	}
	cfg.PasswordLoginEnabled = pwEnabled

	issuer := strings.TrimSpace(os.Getenv("UZI_OIDC_ISSUER_URL"))
	clientID := strings.TrimSpace(os.Getenv("UZI_OIDC_CLIENT_ID"))
	clientSecret := strings.TrimSpace(os.Getenv("UZI_OIDC_CLIENT_SECRET"))

	// Group-based role/access mapping (PRD #55). Parsed up-front so the "set while
	// OIDC is off" guard (Decision 7) can fire in the fully-unconfigured branch.
	// The group lists are comma-split, trimmed, de-duped, empties dropped (NOT
	// lowercased — matching is exact and case-sensitive, Decision 2).
	groupsClaim := strings.TrimSpace(os.Getenv("UZI_OIDC_GROUPS_CLAIM"))
	adminGroups := parseCommaList(os.Getenv("UZI_OIDC_ADMIN_GROUPS"))
	allowedGroups := parseCommaList(os.Getenv("UZI_OIDC_ALLOWED_GROUPS"))
	// Only the GATING vars arm the guard. UZI_OIDC_GROUPS_CLAIM is a format knob that
	// is inert without an admin/allowed group AND ships as a compose default
	// (docker-compose.yml / .env.example set it to "groups"), so a default password-
	// login stack with no OIDC would trip a claim-name-aware guard and refuse to boot
	// — breaking the "fully dormant when unset" criterion. Decision 7 is about the
	// gating feature, not the claim name.
	groupVarsSet := len(adminGroups) > 0 || len(allowedGroups) > 0

	if issuer == "" && clientID == "" && clientSecret == "" {
		// OIDC fully unconfigured. Group gating is meaningless without it, so a set
		// admin/allowed group is a loud misconfiguration, not a silent no-op (Decision
		// 7, same all-or-nothing posture as the issuer/id/secret triple below).
		if groupVarsSet {
			return fmt.Errorf("UZI_OIDC_ADMIN_GROUPS/UZI_OIDC_ALLOWED_GROUPS require OIDC to be configured (set UZI_OIDC_ISSUER_URL/UZI_OIDC_CLIENT_ID/UZI_OIDC_CLIENT_SECRET)")
		}
		// The only remaining guard is the total-lockout check: with password login
		// off too, nobody could ever authenticate.
		if !pwEnabled {
			return fmt.Errorf("UZI_PASSWORD_LOGIN_ENABLED=false requires OIDC to be configured (set UZI_OIDC_ISSUER_URL/UZI_OIDC_CLIENT_ID/UZI_OIDC_CLIENT_SECRET), else no one can log in")
		}
		return nil
	}
	if issuer == "" || clientID == "" || clientSecret == "" {
		return fmt.Errorf("UZI_OIDC_ISSUER_URL, UZI_OIDC_CLIENT_ID, and UZI_OIDC_CLIENT_SECRET must be set together to enable OIDC")
	}
	if err := validateOIDCIssuerURL(issuer); err != nil {
		return err
	}

	cfg.OIDCIssuerURL = issuer
	cfg.OIDCClientID = clientID
	cfg.OIDCClientSecret = clientSecret
	cfg.OIDCScopes = parseScopes(os.Getenv("UZI_OIDC_SCOPES"))
	cfg.OIDCProviderName = getenv("UZI_OIDC_PROVIDER_NAME", "SSO")
	cfg.OIDCRedirectURL = strings.TrimRight(cfg.FrontendOrigin, "/") + "/api/auth/oidc/callback"
	cfg.OIDCHTTPTimeout = parseDuration("UZI_OIDC_HTTP_TIMEOUT", 15*time.Second)

	// Group mapping (PRD #55). Default the claim name; the group lists stay empty
	// (feature dormant) unless configured.
	cfg.OIDCGroupsClaim = groupsClaim
	if cfg.OIDCGroupsClaim == "" {
		cfg.OIDCGroupsClaim = "groups"
	}
	cfg.OIDCAdminGroups = adminGroups
	cfg.OIDCAllowedGroups = allowedGroups
	// A doc-hint at boot when gating is active — deliberately NOT a "missing groups
	// scope" warning (Decision 3: scopes are not auto-appended, and a scope-presence
	// warning false-positives on every Keycloak deployment, which emits groups via a
	// mapper and needs no `groups` scope). The runtime absent-claim warn (Decision 1,
	// M2) is the real misconfig signal; this only points operators at the docs.
	if len(cfg.OIDCAdminGroups) > 0 || len(cfg.OIDCAllowedGroups) > 0 {
		slog.Info("OIDC group mapping active; ensure your IdP emits the configured groups claim in the ID token (Keycloak: a group-membership mapper with 'Add to ID token'; Pocket ID: add 'groups' to UZI_OIDC_SCOPES). See docs/oidc.md",
			"groups_claim", cfg.OIDCGroupsClaim,
			"admin_gating", len(cfg.OIDCAdminGroups) > 0,
			"allowed_gating", len(cfg.OIDCAllowedGroups) > 0)
	}
	return nil
}

// validateOIDCIssuerURL enforces the issuer scheme guard: https everywhere except
// loopback hosts, where http is allowed for local IdP development. The issuer is
// stored verbatim (only surrounding whitespace trimmed) so go-oidc can enforce the
// exact issuer/discovery-document match itself.
func validateOIDCIssuerURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("UZI_OIDC_ISSUER_URL is not a valid URL: %w", err)
	}
	if u.Host == "" {
		return fmt.Errorf("UZI_OIDC_ISSUER_URL %q has no host", raw)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return nil
	case "http":
		if isLoopbackHost(u.Hostname()) {
			return nil
		}
		return fmt.Errorf("UZI_OIDC_ISSUER_URL %q must use https (http is allowed only for loopback hosts)", raw)
	default:
		return fmt.Errorf("UZI_OIDC_ISSUER_URL %q must use https", raw)
	}
}

// isLoopbackHost reports whether host is a loopback name or IP (localhost,
// 127.0.0.0/8, ::1). Used to permit plain-http OIDC issuers only for local dev.
func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// parseScopes parses the space-separated OIDC scope list. Empty/unset yields the
// default "openid profile email". "openid" is always force-included (the OIDC spec
// requires it for an ID token to be issued); entries are de-duplicated, first-seen
// order preserved.
func parseScopes(raw string) []string {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return []string{"openid", "profile", "email"}
	}
	out := make([]string, 0, len(fields)+1)
	seen := map[string]struct{}{}
	for _, f := range fields {
		if _, dup := seen[f]; dup {
			continue
		}
		seen[f] = struct{}{}
		out = append(out, f)
	}
	if _, ok := seen["openid"]; !ok {
		out = append([]string{"openid"}, out...)
	}
	return out
}

// TLSEnabled reports whether the optional TLS listener is configured. Boot
// validation guarantees the cert and key are set together, so the cert alone is a
// sufficient signal.
func (c Config) TLSEnabled() bool { return c.TLSCertFile != "" }

// loadTLS reads and validates the optional TLS listener (PRD #58 Decision 4).
//
// All-or-nothing, the stance loadOIDC and loadWorkerHosting take on their gating
// vars: a cert without a key (or the reverse) cannot serve TLS, and taking it as
// "TLS off" would hand an operator who meant to encrypt the worker hop a silently
// plaintext one. Both unset is the compose default and a strict no-op — this is
// the whole of the flag-off path.
//
// The files are NOT read here. tlsx.NewReloader parses them at boot (so a bad pair
// is still a loud boot failure, not a failed handshake an hour later) and re-reads
// them on rotation; loading them into Config would snapshot material that
// cert-manager replaces underneath us.
func loadTLS(cfg *Config) error {
	cert := strings.TrimSpace(os.Getenv("API_TLS_CERT"))
	key := strings.TrimSpace(os.Getenv("API_TLS_KEY"))
	switch {
	case cert == "" && key == "":
		return nil
	case cert == "":
		return fmt.Errorf("API_TLS_KEY is set but API_TLS_CERT is not; both are required to serve TLS (they are the paths to the mounted PEM pair)")
	case key == "":
		return fmt.Errorf("API_TLS_CERT is set but API_TLS_KEY is not; both are required to serve TLS (they are the paths to the mounted PEM pair)")
	}
	// Both listeners are bound, so a shared address is not a preference to resolve
	// but a boot that half-works: one Listen wins, the other errors, and which is
	// which is a race. Catch it here rather than as a 3am "address already in use".
	//
	// Compare the PORTS, not the strings. A string compare passes `API_ADDR` of
	// `0.0.0.0:8443` against the default `API_TLS_ADDR` of `:8443` — different text,
	// same socket, since an empty host means all interfaces. The chart cannot produce
	// that shape and it fails closed either way (the losing Listen takes the process
	// down), but the guard exists precisely to name the problem instead of letting it
	// surface as a race.
	if samePort(cfg.Addr, cfg.TLSAddr) {
		return fmt.Errorf("API_TLS_ADDR (%s) and API_ADDR (%s) resolve to the same port: the plain and TLS listeners are separate ports (the plain one serves web's reverse proxy and the kubelet probes; the TLS one serves the workers)", cfg.TLSAddr, cfg.Addr)
	}
	cfg.TLSCertFile = cert
	cfg.TLSKeyFile = key
	return nil
}

// loadWorkerHosting reads and validates the hosted-k8s-worker feature gate (PRD
// #58 Decision 12) and the controller's credential hash (Decision 2).
//
// The two are all-or-nothing, the same stance loadOIDC takes on its gating vars:
// hosting enabled without a token hash would mount a controller endpoint no
// controller could ever authenticate to, and a token hash set while hosting is off
// means an operator provisioned a credential the api will silently ignore while
// their controller 404s forever. Both are loud boot failures rather than a quiet
// half-configured feature. Neither var ships as a compose default (compose has no
// controller), so neither guard can fire on a default stack.
//
// WORKER_HOSTING_ENABLED goes through parseBool, so a typo aborts boot instead of
// silently taking the default — it gates a privileged protocol, and this is the
// stance every other kill-switch here takes.
func loadWorkerHosting(cfg *Config) error {
	// The at-rest bound is loaded FIRST and unconditionally: the expiry sweep runs
	// whether or not hosting is enabled, because a stack that provisioned hosted
	// workers and then disabled hosting is precisely the one whose sealed tokens
	// would otherwise sit in Postgres forever. parseNonNegDuration (not
	// parseDuration): 0 is a legitimate value here — it disables the sweep.
	cfg.HostedTokenTTL = parseNonNegDuration("WORKER_HOSTING_PENDING_TOKEN_TTL", time.Hour)
	if cfg.HostedTokenTTL == 0 {
		slog.Warn("WORKER_HOSTING_PENDING_TOKEN_TTL=0 disables the pending-join-token expiry sweep; an undelivered token then stays sealed under UZI_SECRET_KEY in the database indefinitely (see docs/vault-threat-model.md)")
	}

	enabled, err := parseBool("WORKER_HOSTING_ENABLED", false)
	if err != nil {
		return err
	}
	docker, err := parseBool("WORKER_DOCKER_ENABLED", false)
	if err != nil {
		return err
	}
	cfg.WorkerDockerEnabled = enabled && docker
	raw := strings.TrimSpace(os.Getenv("WORKER_HOSTING_CONTROLLER_TOKEN_SHA256"))
	if !enabled {
		if raw != "" {
			return fmt.Errorf("WORKER_HOSTING_CONTROLLER_TOKEN_SHA256 is set but WORKER_HOSTING_ENABLED is false; the api would ignore the credential and every controller poll would 404")
		}
		// Hosting off ⇒ the credential is not merely unused, it is never loaded.
		return nil
	}
	if raw == "" {
		return fmt.Errorf("WORKER_HOSTING_ENABLED=true requires WORKER_HOSTING_CONTROLLER_TOKEN_SHA256 (the sha256 of the controller's bearer token, hex-encoded); generate the token with: openssl rand -base64 32")
	}
	sum, err := hex.DecodeString(raw)
	if err != nil {
		// The value is a HASH, not a secret, but it is adjacent to one — report the
		// variable name only, never the value, matching loadSeedSlack's discipline.
		return fmt.Errorf("WORKER_HOSTING_CONTROLLER_TOKEN_SHA256 is not valid hex (it must be sha256 of the controller token, hex-encoded — not the token itself)")
	}
	if len(sum) != sha256.Size {
		return fmt.Errorf("WORKER_HOSTING_CONTROLLER_TOKEN_SHA256 decodes to %d bytes, expected %d (it must be sha256 of the controller token, hex-encoded)", len(sum), sha256.Size)
	}
	// Placeholder guard, mirroring validateSecret's placeholderSecrets and
	// secretbox.LoadKey's ErrWeakKey: refuse to boot on a credential whose
	// plaintext is a well-known dev value. The api holds only the hash, so it
	// cannot judge the plaintext's entropy — but it CAN recognise the hash of an
	// obvious placeholder, which is the failure mode that actually ships (a chart
	// default, a copied README line), and a working default is worse than none.
	if name, bad := placeholderControllerToken(sum); bad {
		return fmt.Errorf("WORKER_HOSTING_CONTROLLER_TOKEN_SHA256 is the hash of the well-known placeholder %q; generate a real controller token with: openssl rand -base64 32", name)
	}
	cfg.WorkerHostingEnabled = true
	cfg.ControllerTokenSHA256 = sum
	return nil
}

// loadFetcherToken reads UZI_FETCHER_TOKEN_SHA256 (PRD #1906 M3), the hex sha256 of
// uzi-fetcher's service token. Unset leaves the fetcher control routes unmounted (the
// compose default: there is no fetcher, so the endpoints do not exist). A set value must be
// exactly 32 bytes of hex, not the hash of a well-known placeholder, and not the controller's
// hash (WORKER_HOSTING_CONTROLLER_TOKEN_SHA256), or boot fails: it
// authenticates a route that writes every profile-bound run's source log, so a typo must
// not quietly leave the lane without a working log (every fetch would then be refused) or
// worse, accept a guessable token. The value is never echoed in an error.
func loadFetcherToken(cfg *Config) error {
	raw := strings.TrimSpace(os.Getenv("UZI_FETCHER_TOKEN_SHA256"))
	if raw == "" {
		return nil
	}
	sum, err := hex.DecodeString(raw)
	if err != nil {
		return fmt.Errorf("UZI_FETCHER_TOKEN_SHA256 is not valid hex (it must be sha256 of the fetcher token, hex-encoded, not the token itself)")
	}
	if len(sum) != sha256.Size {
		return fmt.Errorf("UZI_FETCHER_TOKEN_SHA256 decodes to %d bytes, expected %d (it must be sha256 of the fetcher token, hex-encoded)", len(sum), sha256.Size)
	}
	if name, bad := placeholderControllerToken(sum); bad {
		return fmt.Errorf("UZI_FETCHER_TOKEN_SHA256 is the hash of the well-known placeholder %q; generate a real fetcher token with: openssl rand -base64 32", name)
	}
	// One credential for two services would let a compromised fetcher (the isolated lane's
	// internet-facing process) pass RequireController, which compares only against the
	// controller hash. Refuse the pair outright. loadWorkerHosting runs first, so
	// ControllerTokenSHA256 is already set when hosting is on; constant-time like the
	// middlewares' own compares, though both values are hashes the operator configured.
	if len(cfg.ControllerTokenSHA256) != 0 && subtle.ConstantTimeCompare(sum, cfg.ControllerTokenSHA256) == 1 {
		return fmt.Errorf("UZI_FETCHER_TOKEN_SHA256 equals WORKER_HOSTING_CONTROLLER_TOKEN_SHA256; the fetcher and the controller must hold distinct tokens (generate another with: openssl rand -base64 32)")
	}
	cfg.FetcherTokenSHA256 = sum
	return nil
}

// loadSeedAdmin reads and validates the optional startup-admin seed. Seeding is
// off unless UZI_SEED_EMAIL is set; when it is, the email must be valid and the
// password must satisfy the same length policy as registration, or boot fails
// (a set-but-invalid seed should be a loud misconfiguration, not a silent
// skip). The email is normalized to match how registration stores it.
func loadSeedAdmin(cfg *Config) error {
	email, err := parseSeedEmail(os.Getenv("UZI_SEED_EMAIL"))
	if err != nil {
		return err
	}
	if email == "" {
		return nil
	}
	password := os.Getenv("UZI_SEED_PASSWORD")
	if len(password) < auth.MinPasswordLen {
		return fmt.Errorf("UZI_SEED_PASSWORD must be at least %d characters when UZI_SEED_EMAIL is set", auth.MinPasswordLen)
	}
	if len(password) > auth.MaxPasswordLen {
		return fmt.Errorf("UZI_SEED_PASSWORD is too long (max %d characters)", auth.MaxPasswordLen)
	}
	cfg.SeedEmail = email
	cfg.SeedPassword = password
	cfg.SeedName = strings.TrimSpace(os.Getenv("UZI_SEED_NAME"))
	return nil
}

// loadSeedForge reads and validates the optional startup forge-connection seed.
// It is off unless UZI_SEED_FORGE_PAT is set; when set it requires the admin
// seed (the connection belongs to that user) and a base URL that is in the
// FORGE_ALLOWED_BASE_URLS allowlist, or boot fails — a set-but-invalid seed is a
// loud misconfiguration, consistent with the other static boot guards.
// UZI_SEED_FORGE_BASE_URL defaults to the first allowlisted entry and is stored
// normalized so it matches how a connection's base_url is stored.
// UZI_SEED_FORGE_TYPE defaults to gitlab; an unknown value refuses boot. Runtime forge
// failures at seed time are handled non-fatally by the seeder, not here.
func loadSeedForge(cfg *Config) error {
	pat := strings.TrimSpace(os.Getenv("UZI_SEED_FORGE_PAT"))
	if pat == "" {
		return nil
	}
	if cfg.SeedEmail == "" {
		return fmt.Errorf("UZI_SEED_FORGE_PAT is set but UZI_SEED_EMAIL is not; the seeded forge connection must belong to the seed admin")
	}
	baseURL := strings.TrimSpace(os.Getenv("UZI_SEED_FORGE_BASE_URL"))
	if baseURL == "" {
		baseURL = cfg.ForgeAllowedBaseURLs[0] // already normalized; default to the first allowlisted forge
	}
	if !cfg.ForgeBaseURLAllowed(baseURL) {
		return fmt.Errorf("UZI_SEED_FORGE_BASE_URL %q is not in FORGE_ALLOWED_BASE_URLS", baseURL)
	}
	norm, err := NormalizeForgeBaseURL(baseURL)
	if err != nil {
		return fmt.Errorf("UZI_SEED_FORGE_BASE_URL: %w", err)
	}
	// The forge is configured, never detected from the URL or the token: the
	// driver must be chosen before the token can be verified (PRD #65 D11).
	// Unset keeps the pre-#3785 behaviour, GitLab.
	forgeType := forge.TypeGitLab
	if raw := strings.TrimSpace(os.Getenv("UZI_SEED_FORGE_TYPE")); raw != "" {
		t, ok := forge.ParseType(raw)
		if !ok {
			return fmt.Errorf("UZI_SEED_FORGE_TYPE %q is not a supported forge type; supported values: %s", raw, forge.SupportedTypesList())
		}
		forgeType = t
	}
	cfg.SeedForgePAT = pat
	cfg.SeedForgeType = forgeType
	cfg.SeedForgeBaseURL = norm
	cfg.SeedForgeRepos = parseCommaList(os.Getenv("UZI_SEED_FORGE_REPOS"))
	return nil
}

// loadSeedAnthropic reads the optional startup Anthropic-token seed. It is off
// unless UZI_SEED_ANTHROPIC_TOKEN is set; when set it requires the admin seed
// (the token belongs to that user) or boot fails — a set-but-invalid seed is a
// loud misconfiguration, consistent with loadSeedAdmin/loadSeedForge. Only the
// static presence/pairing is checked here; the token FORMAT is validated at seed
// time (no network, never logged), never here where a bad value could surface in
// an error. The trimmed value is stored, mirroring how the forge PAT is stored.
func loadSeedAnthropic(cfg *Config) error {
	token := strings.TrimSpace(os.Getenv("UZI_SEED_ANTHROPIC_TOKEN"))
	if token == "" {
		return nil
	}
	if cfg.SeedEmail == "" {
		return fmt.Errorf("UZI_SEED_ANTHROPIC_TOKEN is set but UZI_SEED_EMAIL is not; the seeded token must belong to the seed admin")
	}
	cfg.SeedAnthropicToken = token
	return nil
}

// loadSeedSlack reads and validates the optional startup Slack-settings seed
// (UZI_SEED_SLACK_BOT_TOKEN / UZI_SEED_SLACK_APP_TOKEN / UZI_SEED_PUBLIC_BASE_URL).
// It is off unless one of them is set; when set, a static misconfiguration is a
// loud boot failure, consistent with the other seed loaders:
//   - the two tokens must be set together (a half-configured pair can never
//     connect) and must carry their well-known prefixes (xoxb-/xapp- — the
//     cheapest catch for swapped or pasted-wrong values);
//   - a seed var whose SLACK_*/UZI_PUBLIC_BASE_URL overlay counterpart is also
//     set is rejected: the overlay wins over the DB on every read, so the seeded
//     row would be dead weight that silently diverges from what runs.
//
// Error messages carry only the variable names, never a token byte. The seeded
// public base URL passes the same http(s) shape check as its overlay twin.
func loadSeedSlack(cfg *Config) error {
	bot := strings.TrimSpace(os.Getenv("UZI_SEED_SLACK_BOT_TOKEN"))
	app := strings.TrimSpace(os.Getenv("UZI_SEED_SLACK_APP_TOKEN"))
	pub := strings.TrimSpace(os.Getenv("UZI_SEED_PUBLIC_BASE_URL"))
	if bot == "" && app == "" && pub == "" {
		return nil
	}
	if (bot == "") != (app == "") {
		return fmt.Errorf("UZI_SEED_SLACK_BOT_TOKEN and UZI_SEED_SLACK_APP_TOKEN must be set together")
	}
	if bot != "" {
		if cfg.SlackBotToken != "" || cfg.SlackAppToken != "" {
			return fmt.Errorf("UZI_SEED_SLACK_* and the SLACK_BOT_TOKEN/SLACK_APP_TOKEN overlay are mutually exclusive (the overlay always wins over a DB row); set one or the other")
		}
		if !strings.HasPrefix(bot, "xoxb-") {
			return fmt.Errorf("UZI_SEED_SLACK_BOT_TOKEN must be a bot token (xoxb-…)")
		}
		if !strings.HasPrefix(app, "xapp-") {
			return fmt.Errorf("UZI_SEED_SLACK_APP_TOKEN must be an app-level token (xapp-…)")
		}
	}
	if pub != "" {
		if cfg.PublicBaseURL != "" {
			return fmt.Errorf("UZI_SEED_PUBLIC_BASE_URL and UZI_PUBLIC_BASE_URL are mutually exclusive (the overlay always wins over a DB row); set one or the other")
		}
		if err := settings.ValidatePublicBaseURL(pub); err != nil {
			return fmt.Errorf("UZI_SEED_PUBLIC_BASE_URL %s", err)
		}
	}
	cfg.SeedSlackBotToken = bot
	cfg.SeedSlackAppToken = app
	cfg.SeedPublicBaseURL = pub
	return nil
}

// loadReleaseCheck reads the upstream-release-check env seeds (PRD #836 M2) into the
// SeedReleaseCheck* config fields, which seed.ReleaseCheckSettings later writes
// create-only into app_settings. The two toggles use parseBool so a typo (e.g.
// UZI_RELEASE_CHECK_ENABLED=flase) aborts boot loudly instead of silently defaulting —
// the same convention as UZI_AUTOSTOP_ENABLED, and for the same reason (an operator who
// believes they disabled the github.com poll must not be silently left with it on).
// The interval uses parseDuration (default 6h; a malformed value falls back). The
// OPTIONAL token is read verbatim (default ""); it is a settings-level secret, sealed
// at seed time and never logged.
func loadReleaseCheck(cfg *Config) error {
	enabled, err := parseBool("UZI_RELEASE_CHECK_ENABLED", true)
	if err != nil {
		return err
	}
	banner, err := parseBool("UZI_RELEASE_CHECK_BANNER_ENABLED", true)
	if err != nil {
		return err
	}
	cfg.SeedReleaseCheckEnabled = enabled
	cfg.SeedReleaseCheckBannerEnabled = banner
	cfg.SeedReleaseCheckInterval = parseDuration("UZI_RELEASE_CHECK_INTERVAL", 6*time.Hour)
	cfg.SeedReleaseCheckToken = getenv("UZI_RELEASE_CHECK_TOKEN", "")
	return nil
}

// parseEmailDomains parses the registration email-domain allowlist: a
// comma-separated list, lowercased and trimmed, empty entries dropped, first-seen
// order preserved and de-duplicated. Empty/unset yields nil (allow all domains).
// Matching is byte-wise after lowercasing — no IDNA folding, irrelevant for the
// ASCII domains uzi targets.
func parseEmailDomains(raw string) []string {
	var out []string
	seen := map[string]struct{}{}
	for _, part := range strings.Split(raw, ",") {
		part = strings.ToLower(strings.TrimSpace(part))
		if part == "" {
			continue
		}
		if _, dup := seen[part]; dup {
			continue
		}
		seen[part] = struct{}{}
		out = append(out, part)
	}
	return out
}

// parseCommaList splits a comma-separated env value into trimmed, non-empty,
// de-duplicated entries, preserving first-seen order.
func parseCommaList(raw string) []string {
	var out []string
	seen := map[string]struct{}{}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if _, dup := seen[part]; dup {
			continue
		}
		seen[part] = struct{}{}
		out = append(out, part)
	}
	return out
}

// normalizeAllowlistEntry validates one allowlist entry strictly and returns it as
// https://host[:port]. Unlike NormalizeForgeBaseURL, which strips, it REFUSES an entry
// carrying userinfo, a path (other than a lone trailing slash), a query or a fragment,
// so an operator typo such as https://tracker.example.com@evil.example.com can never be
// silently reduced to a different host. pos is the 1-based position among the non-empty
// entries. The returned error never contains the entry or any part of it, since an entry
// may embed credentials.
func normalizeAllowlistEntry(envName string, pos int, entry string) (string, error) {
	refuse := func(reason string) (string, error) {
		return "", fmt.Errorf("%s: entry %d: %s", envName, pos, reason)
	}
	const userinfo = "contains userinfo (user@ or user:password@ before the host); list the bare https://host[:port]"
	if strings.Contains(entry, "@") {
		return refuse(userinfo)
	}
	u, err := url.Parse(entry)
	if err != nil {
		return refuse("is not a valid URL")
	}
	if u.User != nil {
		return refuse(userinfo)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return refuse("must use https")
	}
	if u.Host == "" || u.Opaque != "" {
		return refuse("must be an absolute https URL with a host")
	}
	if u.Path != "" && u.Path != "/" {
		return refuse("has a path; only https://host[:port] with an optional trailing / is allowed")
	}
	if u.RawQuery != "" || u.ForceQuery || strings.Contains(entry, "?") {
		return refuse("has a query")
	}
	if u.Fragment != "" || strings.Contains(entry, "#") {
		return refuse("has a fragment")
	}
	return "https://" + strings.ToLower(u.Host), nil
}

// parseAllowedBaseURLs parses the comma-separated SSRF allowlist. Every entry
// must be an absolute https URL of the bare form https://host[:port] (one trailing
// slash tolerated); it is normalized to that form so comparisons against a
// connection's base_url are exact. An entry with userinfo, a path, a query or a
// fragment is refused, not stripped (normalizeAllowlistEntry). An empty list or any
// non-https/malformed entry is a hard error — an empty allowlist would silently
// forbid all connections, and a plain-http entry would defeat the guard.
func parseAllowedBaseURLs(raw string) ([]string, error) {
	var out []string
	seen := map[string]struct{}{}
	pos := 0
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		pos++
		norm, err := normalizeAllowlistEntry("FORGE_ALLOWED_BASE_URLS", pos, part)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("FORGE_ALLOWED_BASE_URLS resolves to an empty allowlist; set at least one https URL")
	}
	return out, nil
}

// NormalizeForgeBaseURL validates and canonicalizes a forge base URL to
// scheme://host[:port]. It requires the https scheme and a host, and strips any
// path, query, or fragment. Used to check a user-supplied base_url against an
// allowlist; the allowlists themselves are built by normalizeAllowlistEntry,
// which refuses (rather than strips) userinfo, a path, a query or a fragment.
func NormalizeForgeBaseURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", fmt.Errorf("invalid URL %q: %w", raw, err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return "", fmt.Errorf("base URL %q must use https", raw)
	}
	if u.Host == "" {
		return "", fmt.Errorf("base URL %q has no host", raw)
	}
	return "https://" + strings.ToLower(u.Host), nil
}

// ForgeBaseURLAllowed reports whether raw normalizes to an allowlisted base URL.
func (c Config) ForgeBaseURLAllowed(raw string) bool {
	norm, err := NormalizeForgeBaseURL(raw)
	if err != nil {
		return false
	}
	for _, a := range c.ForgeAllowedBaseURLs {
		if a == norm {
			return true
		}
	}
	return false
}

// parseAgentSourceAllowedBaseURLs parses the SEPARATE agent-source SSRF allowlist
// (PRD #602 M2). Like parseAllowedBaseURLs, every PRESENT entry must be an absolute
// https URL, normalized to https://host[:port] via normalizeAllowlistEntry and deduped, and a
// non-https/malformed entry, or one with userinfo, a path, a query or a fragment, is a
// hard boot error (refused, not stripped; fail-closed on malformed). The
// CRITICAL difference from parseAllowedBaseURLs: an EMPTY list is TOLERATED and
// returns nil — the agent-source feature is off by default, so an unconfigured
// instance must still boot. Nothing is allowed until the list is configured, which
// AgentSourceBaseURLAllowed enforces by returning false on a nil list.
func parseAgentSourceAllowedBaseURLs(raw string) ([]string, error) {
	return parseBaseURLAllowlist("AGENT_SOURCE_ALLOWED_BASE_URLS", raw)
}

// parseBaseURLAllowlist is the shared parser of the optional (may-be-empty) https base-URL
// allowlists: every present entry is normalized via normalizeAllowlistEntry and deduped, a
// non-https or malformed entry, or one with userinfo, a path, a query or a fragment (refused,
// not stripped), is a hard boot error naming envName, and an empty list returns nil
// (feature off).
func parseBaseURLAllowlist(envName, raw string) ([]string, error) {
	var out []string
	seen := map[string]struct{}{}
	pos := 0
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		pos++
		norm, err := normalizeAllowlistEntry(envName, pos, part)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	return out, nil
}

// parseProviderAllowlist parses UZI_PROVIDER_ALLOWED_BASE_URLS (PRD #4320): a comma list of
// exact provider base URLs WITH path. It is the path-aware sibling of parseBaseURLAllowlist, which
// refuses paths and so cannot be reused. Each entry is normalized by providers.NormalizeBaseURL
// (https only; loopback and http for it only when allowLoopback; query, fragment, userinfo, dot
// segments, percent-encoding, semicolons, backslashes and non-ASCII refused), then deduplicated.
// A bad entry is a hard boot error naming the variable and the entry's position, never its text.
// An empty list returns nil: the feature is off.
func parseProviderAllowlist(raw string, allowLoopback bool) ([]string, error) {
	var out []string
	seen := map[string]struct{}{}
	pos := 0
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		pos++
		norm, err := providers.NormalizeBaseURL(part, allowLoopback)
		if err != nil {
			return nil, fmt.Errorf("UZI_PROVIDER_ALLOWED_BASE_URLS entry %d: %w", pos, err)
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	return out, nil
}

// isolatedProviderHostBadSuffixes are the special-use and in-cluster suffixes the isolated-lane
// host list refuses (PRD #4322 M3 D41). The cluster's own DNS can be steered to answer them, so an
// in-cluster or private gateway is unsupported; the lane's Drop rules keep those addresses
// unreachable regardless. The chart helper uzi.isolatedProviderHostRefusal carries the same list.
var isolatedProviderHostBadSuffixes = []string{".localhost", ".local", ".internal", ".arpa", ".svc", ".cluster.local"}

// checkIsolatedProviderHost is the one host-name grammar of the isolated lane's provider host
// list, shared with the chart (fixtures/isolated-provider-hosts/cases.json pins both readers).
// A name is accepted only when it is: lowercase ASCII letters, digits, hyphens and dots; at most
// 253 bytes; at least two labels of 1 to 63 bytes with no empty label and no leading or trailing
// hyphen (xn-- punycode labels included); a LAST label that starts with a letter, which refuses
// dotted-decimal IPs, numeric TLDs and numeric shorthand such as 0x7f.0x1; and not ending in a
// special-use or in-cluster suffix. The returned reason is a fixed phrase and never carries the
// input: the caller names the entry by position.
func checkIsolatedProviderHost(h string) error {
	if h == "" {
		return errors.New("empty")
	}
	if len(h) > 253 {
		return errors.New("longer than 253 bytes")
	}
	for i := 0; i < len(h); i++ {
		c := h[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '.' {
			return errors.New("not an exact lowercase host name (ASCII letters, digits, hyphens and dots only: no uppercase, wildcard, scheme, port, path, IPv6 literal or non-ASCII)")
		}
	}
	labels := strings.Split(h, ".")
	if len(labels) < 2 {
		return errors.New("needs at least two labels")
	}
	for _, l := range labels {
		switch {
		case l == "":
			return errors.New("has an empty label (a leading, trailing or doubled dot)")
		case len(l) > 63:
			return errors.New("has a label longer than 63 bytes")
		case l[0] == '-' || l[len(l)-1] == '-':
			return errors.New("has a label that starts or ends with a hyphen")
		}
	}
	if last := labels[len(labels)-1]; last[0] < 'a' || last[0] > 'z' {
		return errors.New("its last label must start with a letter (an IP address or numeric name is not a host name)")
	}
	for _, suffix := range isolatedProviderHostBadSuffixes {
		if strings.HasSuffix(h, suffix) {
			return errors.New("ends in a special-use or in-cluster suffix (.localhost, .local, .internal, .arpa, .svc, .cluster.local): in-cluster and private gateways are unsupported")
		}
	}
	return nil
}

// parseIsolatedProviderHosts parses UZI_ISOLATED_PROVIDER_HOSTS (PRD #4322 M3 D41): a comma list of
// exact provider gateway host names the isolated lane may reach, the same list the chart renders
// from workers.isolatedLane.providerHosts. Whitespace around an entry is trimmed and empty entries
// are skipped; each remaining entry must satisfy checkIsolatedProviderHost, and duplicates are
// dropped keeping the first-seen order. A bad entry is a hard boot error naming the variable and the
// entry's 1-based position, never its text. An empty list returns nil: no provider gateway is
// admitted on the lane.
func parseIsolatedProviderHosts(raw string) ([]string, error) {
	var out []string
	seen := map[string]struct{}{}
	pos := 0
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		pos++
		if err := checkIsolatedProviderHost(part); err != nil {
			return nil, fmt.Errorf("UZI_ISOLATED_PROVIDER_HOSTS entry %d: %w", pos, err)
		}
		if _, dup := seen[part]; dup {
			continue
		}
		seen[part] = struct{}{}
		out = append(out, part)
	}
	return out, nil
}

// loadProviderExtraCA reads the UZI_PROVIDER_EXTRA_CA_FILE bundle and requires it to hold at
// least one parseable certificate, so a typo or a truncated mount refuses boot instead of leaving
// every private-CA gateway probing "inconclusive". The error names the variable, never the content.
func loadProviderExtraCA(path string) ([]byte, error) {
	pem, err := os.ReadFile(path) //nolint:gosec // G304: an operator-set path, read once at boot
	if err != nil {
		return nil, fmt.Errorf("UZI_PROVIDER_EXTRA_CA_FILE is unreadable: %w", err)
	}
	if err := providers.CheckCABundle(pem); err != nil {
		return nil, fmt.Errorf("UZI_PROVIDER_EXTRA_CA_FILE: %w", err)
	}
	return pem, nil
}

// ProviderBaseURLAllowed reports the allowlist entry candidate matches exactly (PRD #4320), and
// false when the list is empty (feature off) or nothing matches.
func (c Config) ProviderBaseURLAllowed(candidate string) (string, bool) {
	return providers.MatchAllowed(c.ProviderAllowedBaseURLs, candidate, c.ProviderAllowLoopback)
}

// ProductSkillsBaseURLAllowed reports whether raw normalizes to an allowlisted product-skills
// base URL (PRD #1909 D9). It checks the SEPARATE ProductSkillsAllowedBaseURLs list and is false
// when that list is empty. NormalizeForgeBaseURL keeps only scheme and host, so it does NOT
// reject URL userinfo: the caller (the admin product PATCH) refuses userinfo itself.
func (c Config) ProductSkillsBaseURLAllowed(raw string) bool {
	norm, err := NormalizeForgeBaseURL(raw)
	if err != nil {
		return false
	}
	for _, a := range c.ProductSkillsAllowedBaseURLs {
		if a == norm {
			return true
		}
	}
	return false
}

// AgentSourceBaseURLAllowed reports whether raw normalizes to an allowlisted
// agent-source base URL (PRD #602 M2). It mirrors ForgeBaseURLAllowed but checks the
// SEPARATE AgentSourceAllowedBaseURLs list, and returns false when that list is
// empty — nothing is allowed until an admin configures the allowlist.
func (c Config) AgentSourceBaseURLAllowed(raw string) bool {
	norm, err := NormalizeForgeBaseURL(raw)
	if err != nil {
		return false
	}
	for _, a := range c.AgentSourceAllowedBaseURLs {
		if a == norm {
			return true
		}
	}
	return false
}

// IssueTrackerBaseURLAllowed reports whether raw normalizes to an allowlisted issue tracker base
// URL (PRD #4173 D8). It checks the SEPARATE IssueTrackerAllowedBaseURLs list and is false when
// that list is empty. NormalizeForgeBaseURL keeps only scheme and host, so it does NOT reject
// userinfo, a path, a query or a fragment: the issue tracker service applies its own strict check
// first and passes this method the already-normalized value.
func (c Config) IssueTrackerBaseURLAllowed(raw string) bool {
	norm, err := NormalizeForgeBaseURL(raw)
	if err != nil {
		return false
	}
	for _, a := range c.IssueTrackerAllowedBaseURLs {
		if a == norm {
			return true
		}
	}
	return false
}

// validateSecret enforces the boot guard: reject missing, empty, placeholder,
// or too-short secrets.
func validateSecret(name, raw string) ([]byte, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, fmt.Errorf("%s is required and must not be empty; generate one with: openssl rand -hex 64", name)
	}
	if _, bad := placeholderSecrets[strings.ToLower(s)]; bad {
		return nil, fmt.Errorf("%s is set to a well-known placeholder value; generate a real one with: openssl rand -hex 64", name)
	}
	if len(s) < minSecretLen {
		return nil, fmt.Errorf("%s is too short (%d chars, need >= %d); generate one with: openssl rand -hex 64", name, len(s), minSecretLen)
	}
	return []byte(s), nil
}

// resolveSecret reads a boot secret from the variable name or from the file
// that name+"_FILE" points at (issue #3938). A variable counts as set when it
// is non-empty after trimming spaces, so a deployment that renders an empty
// NAME beside NAME_FILE still boots. Both set is a refusal, not a precedence
// rule: the operator must say which one is meant. File content loses exactly
// one trailing newline (what `echo` and most editors add) and nothing else.
// source names where the value came from, so later validation errors point
// the operator at the right variable.
func resolveSecret(name string) (value, source string, err error) {
	return resolveSecretWith(name, os.ReadFile)
}

// resolveSecretWith is resolveSecret with the file read supplied by the
// caller, so the setup command can refuse a file that would block (PRD #3760)
// while the server keeps its plain read. Every other rule is shared.
func resolveSecretWith(name string, readFile func(path string) ([]byte, error)) (value, source string, err error) {
	fileVar := name + "_FILE"
	direct := os.Getenv(name)
	path := strings.TrimSpace(os.Getenv(fileVar))
	if strings.TrimSpace(direct) != "" && path != "" {
		return "", "", fmt.Errorf("%s and %s are both set; set only one of them", name, fileVar)
	}
	if path == "" {
		return direct, name, nil
	}
	raw, err := readFile(path)
	if err != nil {
		return "", "", fmt.Errorf("%s: read %s: %w", fileVar, path, err)
	}
	return strings.TrimSuffix(string(raw), "\n"), fileVar, nil
}

// originIsHTTPS reports whether the given origin uses the https scheme, which
// is what makes Secure cookies deliverable (browsers drop Secure cookies on
// plain-HTTP pages).
func originIsHTTPS(origin string) bool {
	u, err := url.Parse(strings.TrimSpace(origin))
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Scheme, "https")
}

// parseTrustedProxies parses a comma-separated list of CIDRs. Invalid entries
// are warned and skipped. Returns nil for empty input (never trust XFF).
func parseTrustedProxies(raw string) []*net.IPNet {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var nets []*net.IPNet
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		_, cidr, err := net.ParseCIDR(part)
		if err != nil {
			slog.Warn("TRUSTED_PROXIES: skipping invalid CIDR", "cidr", part, "error", err)
			continue
		}
		nets = append(nets, cidr)
	}
	return nets
}

func getenv(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// MaxEphemeralLease is the longest ephemeral worker lease Load accepts (PRD #2006).
const MaxEphemeralLease = 2 * time.Hour

// DefaultEphemeralLease is the lease used when UZI_EPHEMERAL_LEASE is unset or empty.
const DefaultEphemeralLease = 2 * time.Hour

// parseEphemeralLease is the strict parser of UZI_EPHEMERAL_LEASE: unset or empty is the
// default, "0" disables the lease, and anything malformed, negative or above
// MaxEphemeralLease is an error (unlike parseDuration, which silently falls back).
func parseEphemeralLease(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultEphemeralLease, nil
	}
	if raw == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("UZI_EPHEMERAL_LEASE: %q is not a valid duration (use e.g. 30m or 2h, or 0 to disable): %w", raw, err)
	}
	if d < 0 {
		return 0, fmt.Errorf("UZI_EPHEMERAL_LEASE: %q is negative (use 0 to disable the lease)", raw)
	}
	if d > MaxEphemeralLease {
		return 0, fmt.Errorf("UZI_EPHEMERAL_LEASE: %q exceeds the maximum of %s", raw, MaxEphemeralLease)
	}
	return d, nil
}

// MinHistoryRetention is the shortest UZI_HISTORY_RETENTION Load accepts besides 0 (off).
const MinHistoryRetention = 24 * time.Hour

// parseHistoryRetention is the strict parser of UZI_HISTORY_RETENTION: unset, empty or a zero
// duration is off (0); anything malformed, negative or shorter than MinHistoryRetention is an
// error naming the key. There is no maximum.
func parseHistoryRetention(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("UZI_HISTORY_RETENTION: %q is not a valid duration (use e.g. 720h, or 0 to disable): %w", raw, err)
	}
	if d == 0 {
		return 0, nil
	}
	if d < 0 {
		return 0, fmt.Errorf("UZI_HISTORY_RETENTION: %q is negative (use 0 to disable)", raw)
	}
	if d < MinHistoryRetention {
		return 0, fmt.Errorf("UZI_HISTORY_RETENTION: %q is shorter than the minimum of %s (use 0 to disable)", raw, MinHistoryRetention)
	}
	return d, nil
}

func parseDuration(key string, def time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d
	}
	return def
}

// The worker's fixed ceilings on one job's uploaded input files (PRD #1909 D1). They mirror
// JOB_INPUT_CEILINGS in agent/src/job-workspace.ts (TestWorkerJobInputCeilingsMatchTheAgent pins the
// two together): a worker refuses any manifest over them whatever the claim says, so an operator
// limit above them would accept jobs that every worker then refuses. Load clamps to them.
const (
	WorkerJobInputFileMaxBytes int64 = 256 << 20
	WorkerJobInputsMaxFiles    int64 = 64
	WorkerJobInputsMaxBytes    int64 = 1 << 30
)

// clampToWorkerCeiling returns v, or ceiling with a warning when v is above it.
func clampToWorkerCeiling(key string, v, ceiling int64) int64 {
	if v <= ceiling {
		return v
	}
	slog.Warn(key+" is above the worker's fixed ceiling; clamping (a worker refuses any job input over it, so a higher limit would accept jobs every worker then refuses)",
		"configured", v,
		"clamped_to", ceiling)
	return ceiling
}

func parseInt(key string, def int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	var n int
	if _, err := fmt.Sscanf(raw, "%d", &n); err == nil && n > 0 {
		return n
	}
	return def
}

// parseInt64 parses a signed 64-bit int env var, flooring at >0 like parseInt. It
// exists for byte ceilings a 32-bit int cannot hold (e.g. the 4 GiB recovery instance
// quota); an empty, non-positive or malformed value returns def.
func parseInt64(key string, def int64) int64 {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
		return n
	}
	return def
}

// parseBool parses a boolean env var via strconv.ParseBool (1/t/T/TRUE/true/...,
// 0/f/F/FALSE/false/...). Empty/unset returns def. A set-but-unparseable value is
// an error, so a security-relevant flag (e.g. UZI_REGISTRATION_ENABLED) fails boot
// loudly on a typo instead of silently taking the default.
func parseBool(key string, def bool) (bool, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def, nil
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("%s must be a boolean (true/false), got %q", key, raw)
	}
	return v, nil
}

// parseOnOff parses a switch that operators write either as a boolean or as on/off. Empty or
// unset returns def; true/on/1/yes and false/off/0/no are accepted case-insensitively. Anything
// else is an error, so a typo fails boot instead of silently keeping the default.
func parseOnOff(key string, def bool) (bool, error) {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch raw {
	case "":
		return def, nil
	case "true", "on", "1", "yes", "t", "y":
		return true, nil
	case "false", "off", "0", "no", "f", "n":
		return false, nil
	}
	return false, fmt.Errorf("%s must be on/off or true/false, got %q", key, os.Getenv(key))
}

// parsePositiveInt parses a strictly-positive integer env var. Empty/unset returns
// def. Unlike parseInt (which silently falls back to def on any bad value), a
// set-but-malformed or non-positive value is an error, so a control-flavoured knob
// (e.g. UZI_USAGE_REFOLD_BATCH) fails boot loudly on a typo instead of silently
// taking the default.
func parsePositiveInt(key string, def int) (int, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer, got %q", key, raw)
	}
	return n, nil
}

// parseNonNegDuration is parseDuration but accepts 0 (a legitimate value for a
// knob where 0 means "disabled", e.g. UZI_PRIVILEGE_CHECK_INTERVAL). A negative
// or malformed value falls back to def.
func parseNonNegDuration(key string, def time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	if d, err := time.ParseDuration(raw); err == nil && d >= 0 {
		return d
	}
	return def
}

// parseNonNegInt is parseInt but accepts 0 (a legitimate value for e.g.
// RUN_MAX_REQUEUES, meaning "no automatic requeues"; an explicit owner resume
// attempt remains allowed from exhaustion). A negative or malformed value
// falls back to def.
func parseNonNegInt(key string, def int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	var n int
	if _, err := fmt.Sscanf(raw, "%d", &n); err == nil && n >= 0 {
		return n
	}
	return def
}

// samePort reports whether two listen addresses would bind the same TCP port on an
// overlapping interface (PRD #58 M3).
//
// It is deliberately conservative: it compares ports, and treats an empty/wildcard
// host as overlapping ANY host, because that is what it does at bind time. Two
// concrete, different hosts on the same port are left alone — that is a legitimate
// (if unusual) configuration and not ours to refuse.
func samePort(a, b string) bool {
	hostA, portA, errA := net.SplitHostPort(a)
	hostB, portB, errB := net.SplitHostPort(b)
	if errA != nil || errB != nil {
		// Not a host:port pair we can reason about; fall back to the literal compare
		// rather than guessing.
		return a == b
	}
	if portA != portB {
		return false
	}
	wildcard := func(h string) bool { return h == "" || h == "0.0.0.0" || h == "::" || h == "[::]" }
	if wildcard(hostA) || wildcard(hostB) {
		return true
	}
	return hostA == hostB
}

// maxDBStorageCapacityBytes is 1 EiB, the ceiling deploy/chart/templates/_helpers.tpl applies
// to the rendered DB_STORAGE_CAPACITY_BYTES.
const maxDBStorageCapacityBytes = int64(1) << 60

// CIAutofixConfigFloor is the CI-config path set the auto CI-fix guard always protects: the
// GitLab files plus the GitHub, Forgejo and Gitea workflow directories.
var CIAutofixConfigFloor = []string{".gitlab-ci.yml", ".gitlab/**", "**/*.gitlab-ci.yml", ".github/workflows/**", ".forgejo/workflows/**", ".gitea/workflows/**"}
