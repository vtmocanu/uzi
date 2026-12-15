// Package handler implements the HTTP API: auth, current-user and admin
// endpoints, plus the router wiring.
package handler

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/agentsource"
	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/config"
	"github.com/vtmocanu/uzi/api/internal/evalsvc"
	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/forgememo"
	"github.com/vtmocanu/uzi/api/internal/forgesvc"
	"github.com/vtmocanu/uzi/api/internal/healthsvc"
	"github.com/vtmocanu/uzi/api/internal/hostedsvc"
	"github.com/vtmocanu/uzi/api/internal/httpx"
	"github.com/vtmocanu/uzi/api/internal/hub"
	"github.com/vtmocanu/uzi/api/internal/issuetrackersvc"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/notifysvc"
	"github.com/vtmocanu/uzi/api/internal/oidc"
	"github.com/vtmocanu/uzi/api/internal/privcheck"
	"github.com/vtmocanu/uzi/api/internal/providers"
	"github.com/vtmocanu/uzi/api/internal/pushbroker"
	"github.com/vtmocanu/uzi/api/internal/recovery"
	"github.com/vtmocanu/uzi/api/internal/releasecheck"
	"github.com/vtmocanu/uzi/api/internal/schedsvc"
	"github.com/vtmocanu/uzi/api/internal/secretbox"
	"github.com/vtmocanu/uzi/api/internal/settings"
	"github.com/vtmocanu/uzi/api/internal/slacksvc"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/vault"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// Handler bundles the dependencies shared by every HTTP handler.
type Handler struct {
	// browserSessionRandom is a per-handler entropy seam for session preparation tests.
	// Nil uses crypto/rand; it never changes the process-wide random source.
	browserSessionRandom io.Reader
	vaultUnlockLimiter   *mw.Limiter
	secretTestOnce       sync.Once
	secretTestClients    *secretTestClients
	// providerProbeOnce builds providerProber and providerProbeLimiter on first use (see
	// providerProbe); a test may pin either before the first call.
	providerProbeOnce    sync.Once
	providerProber       *providers.Prober
	providerProbeLimiter *providers.ProbeLimiter
	// adminProbeWrap and adminProbeAfterDial are test-only seams of the admin organization-key Test
	// (providers_admin_probe.go). A nil adminProbeWrap uses *store.Queries as is; a nil
	// adminProbeAfterDial does nothing. Neither is set in production.
	adminProbeWrap      func(operatorProbeStore) operatorProbeStore
	adminProbeAfterDial func()
	// providerProbeAfterWrite is a test-only seam of the user Test (providers_probe.go): it runs between
	// the evidence write and the reread that confirms the tuple. A nil one does nothing; it is not set in
	// production.
	providerProbeAfterWrite func()
	pool                    *pgxpool.Pool
	q                       *store.Queries
	// analyticsPrecomputedDoc is a test seam for the stored all-time Spend read; nil reads h.q
	// (issue #4771).
	analyticsPrecomputedDoc func(ctx context.Context, section, key string) (doc []byte, generatedAt time.Time, err error)
	// anthropicHistory is a test-only override of the usage-history recorder the test-connection
	// handler copies accepted Anthropic readings through; nil means h.q (issue #4692).
	anthropicHistory anthropicUsageHistory
	cfg              config.Config
	// moduleData is the per-user module document store seam (issue #4784); nil in
	// production means the pool-backed implementation. Tests inject failures.
	moduleData moduleUserDataStore
	// secretTestProbeContext is a test-only deadline arm; nil retains the real probe budget.
	secretTestProbeContext func(context.Context, time.Duration) (context.Context, context.CancelFunc)
	// oauthBeginTx, when non-nil, replaces h.pool.Begin as the transaction source of the OAuth
	// token endpoint's code redemption, so a LiveDB test can hand it a transaction whose chosen
	// statement fails and prove a storage error answers 503 temporarily_unavailable at every step
	// (PRD #1910 D7). nil in production: New leaves it unset.
	oauthBeginTx func(ctx context.Context) (pgx.Tx, error)
	// evalRemovalBeginTx lets removal tests intercept statements in the fenced transaction.
	evalRemovalBeginTx func(context.Context, pgx.TxOptions) (pgx.Tx, error)
	// modelSettingsBeginTx and modelSettingsReadback are test seams of PUT /api/me/model-settings.
	// A non-nil modelSettingsBeginTx replaces h.pool.Begin, so a LiveDB test can hand the route a
	// transaction whose Commit reports an error after (or instead of) applying; a non-nil
	// modelSettingsReadback replaces the post-commit settings read, so a test can fail it. Both
	// are nil in production: New leaves them unset.
	modelSettingsBeginTx  func(ctx context.Context) (pgx.Tx, error)
	modelSettingsReadback func(r *http.Request, userID uuid.UUID) (userSettingsDTO, error)
	// modelSettingsEffectiveReadback replaces the post-commit effective-settings read of the same
	// route (h.buildEffectiveSettings when nil), so a test can fail it and prove the saved write
	// still answers 200 with effective null. nil in production.
	modelSettingsEffectiveReadback func(ctx context.Context, userID uuid.UUID) (apitypes.EffectiveSettingsDTO, error)
	// templatePinsBeginTx and templatePinsReadback are the same kind of test seams for
	// PUT /api/me/agent-templates/{id}/model-pins (PRD #3264 M3): a non-nil begin replaces
	// h.pool.Begin, a non-nil readback replaces the post-commit row read. Both nil in production.
	templatePinsBeginTx  func(ctx context.Context) (pgx.Tx, error)
	templatePinsReadback func(ctx context.Context, id uuid.UUID) (store.AgentTemplate, error)
	// secretBeginTx supplies a real transaction for secret mutations in tests.
	// Production uses pool.BeginTx; withSecretLock enforces READ COMMITTED.
	secretBeginTx func(ctx context.Context) (pgx.Tx, error)
	// runEnvHasReceipt, when non-nil, replaces store.RunEnvVersionHasReceipt as the answer to
	// "does any run hold a delivery receipt for this variable version" (PRD #4416), so a
	// test can reach the retire and pending-deletion paths without a run. nil in
	// production.
	runEnvHasReceipt func(ctx context.Context, varID uuid.UUID, rev int32) (bool, error)
	// tmplWriteStore, when non-nil, replaces h.q for the two builtin-definition/reset
	// agent-template handlers so their DB touch can be faked in a unit test without a
	// live database (issue #223). nil in production — New leaves it unset and the
	// accessor falls back to h.q. Deliberately narrow (see agentTemplateWriteStore)
	// rather than making Handler.q an interface.
	tmplWriteStore agentTemplateWriteStore
	// myProductTokenRowsOverride and adminProductTokenRowsOverride, when positive,
	// replace maxMyProductTokenRows / maxAdminProductTokenRows as the row bound of GET
	// /api/me/product-tokens and GET /api/admin/product-tokens (PRD #1907), so a LiveDB
	// test reaches the "truncated" path with a handful of rows. Zero in production (New
	// leaves them unset); read only through productTokenListBound.
	myProductTokenRowsOverride    int32
	adminProductTokenRowsOverride int32
	// forgeFactory, when non-nil, replaces forgesvc's IssueTrackerForRepo and
	// CodeHostForRepo behind the repo-side wrappers issueTrackerForRepo and
	// codeHostForRepo, for every repo-scoped handler on either half (PRD #1255 M2a
	// introduced it for the forge-view read routes). It lets those handlers be
	// exercised against a forgetest.BaseFake without a live forge or a wired
	// forgesvc.Service (the forge-view and ci-fix live-DB suites inject one). nil in
	// production — New leaves it unset and the wrappers fall back to h.svc. Mirrors
	// tmplWriteStore.
	forgeFactory func(forgeType, baseURL string, tokenCiphertext []byte) (forge.Forge, error)
	// forgeMemo folds duplicate forge reads under the forge-view routes (PRD #1255
	// M2b, D4): a short-TTL + singleflight memo so N terminals polling one PR cost
	// one forge round-trip per TTL window, and an unchanged PR costs zero enrichment.
	// It is effectively process-wide (one Handler per server), constructed in New.
	// Every key is tenant-scoped by forgeMemoPrefix (connection + token-ciphertext
	// hash + repo id) so singleflight never serves one connection's data to another.
	// Accessed only through memo(), which lazily constructs it under forgeMemoOnce so
	// a struct-literal test Handler (cliLiveDB builds one directly, not via New) is
	// race-safe under -race without every construction site having to set the field.
	forgeMemo     *forgememo.Cache
	forgeMemoOnce sync.Once
	// forgeBudget is the per-connection outbound SPEND budget over interactive forge
	// reads (PRD #1255 D4): a token bucket refilling at cfg.ForgeInteractiveRateMax
	// calls/min, charged at the forge-call site of the forge-view routes so the
	// enrichment fan-out is charged too and an interactive reader cannot starve the
	// poller (both ride the same PAT). Accessed only through budget(), which lazily
	// constructs it under forgeBudgetOnce so a struct-literal test Handler (cliLiveDB)
	// never nil-panics, mirroring forgeMemo/memo(). New sets it directly.
	forgeBudget     *forgeBudget
	forgeBudgetOnce sync.Once
	// heldListLimiter is the proposal limiter, stored by mountWorkerRoutes for step B's
	// per-worker forge-listing bucket (recovery()); nil permits every listing.
	heldListLimiter *mw.Limiter
	// recoverySvc is the durable-recovery archive service (PRD #1296 M2). recovery()
	// constructs it lazily under recoveryOnce from h.q/h.pool/h.box and the cfg limits,
	// for production and struct-literal test Handlers. During startup, mountWorkerRoutes
	// also configures an existing instance before listeners serve. A test may pin its own
	// service here before the first recovery() call.
	recoverySvc  *recovery.Service
	recoveryOnce sync.Once
	// box is the generic secret cipher used by the per-user secret endpoints
	// (Anthropic token). svc owns the forge-specific machinery (which also holds
	// its own box for PAT sealing); the two share the same key material.
	box *secretbox.Box
	// productSkillsFetch reads a product's skills repo (PRD #1909 M6). nil means
	// agentsource.FetchSkillFiles; a test injects a fake so the admin sync route is exercised
	// without a network clone.
	productSkillsFetch productSkillsFetcher
	// productSkillsSyncing is the per-process single-flight of the product skills sync: one
	// clone of an untrusted repo at a time, so concurrent admin syncs cannot multiply the
	// memory a clone decodes. A second sync while one runs is refused with a 429.
	productSkillsSyncing atomic.Bool
	svc                  *forgesvc.Service
	evalSvc              *evalsvc.Service
	evalArtifact         *evalArtifactRoute
	wsvc                 *workersvc.Service
	weeklyLimit          weeklyLimitSource // owner-only weekly-limit block (PRD #4123); nil = no block
	heldSvc              heldPublisher     // test seam for WorkerRunHeldPublication; nil = wsvc
	terminalSvc          terminalPublisher // test seam for WorkerRunTerminalPreservation; nil = wsvc
	runEnvRedactSvc      runEnvRedactor    // test seam for WorkerRunEnvRedact; nil = wsvc
	// catalogDefaults is the test seam for the settings cell's Codex catalog default read
	// (issue #3251); nil = wsvc, and a nil wsvc reads unknown.
	catalogDefaults codexCatalogReader
	// pcheck runs the PAT least-privilege checks (PRD #5): the save-time token
	// gate and the on-demand full connection check.
	pcheck *privcheck.Service
	// hub fans persisted run events out to browser WebSocket subscribers (M5). It
	// is the same instance workersvc broadcasts to.
	hub *hub.Hub
	// settings is the read-through cache over app_settings (PRD #19), shared with
	// the poller so both read the same configured labels.
	settings *settings.Cache
	// reviewLookupTimeout bounds one review-comment author lookup on the on-demand rework
	// path (issue #2347); zero means workersvc.DefaultReviewLookupTimeout. Tests shrink it.
	reviewLookupTimeout time.Duration
	// reconciler is signalled after a label-affecting settings change so the poller
	// full-syncs every repo on its next cycle (PRD #19 M2). Optional: nil in tests
	// that don't exercise the poller; UpdateSettings nil-guards the call.
	reconciler Reconciler
	// vault holds per-user DEKs and does the password-wrapped secret crypto
	// (PRD #32). Optional (nil-safe) like the other post-construction collaborators:
	// wired via SetVault in main. When nil, the secret endpoints fall back to the
	// legacy master-box behavior and the vault endpoints report "no gate", so tests
	// that don't exercise the vault need no change.
	vault *vault.Vault
	// oidc is the OIDC relying party (PRD #45). Optional (nil when UZI_OIDC_* is
	// unset): the login/callback handlers use it and AuthConfig reports whether it is
	// configured. Discovery is lazy + cached inside the provider, so a boot-time IdP
	// blip leaves it degraded (login retries) rather than crashing the API.
	oidc *oidc.Provider
	// slackValidator live-validates Slack tokens on save (PRD #25 M1). Optional:
	// nil falls back to the real slacksvc.Validator (see slackVal); tests inject a
	// fake so the settings PUT is exercised without a network call to Slack.
	slackValidator SlackValidator
	// slackStatus reports the live Slack socket connection state for the admin DTO
	// (PRD #25 M2). Wired to the slacksvc manager's State in main; nil (tests, or
	// before wiring) reads as "disabled".
	slackStatus func() string
	// slackLinker sends the Slack DMs the /me/slack endpoints need (PRD #25 M3): a
	// link-confirmation DM after a manual override, and the test DM. Wired to the
	// slacksvc linker in main; nil (tests, or Slack off) makes those endpoints
	// report Slack as unavailable rather than panic.
	slackLinker SlackLinker
	// slackTZRefresher fetches the owner's Slack time zone (PRD #4850). Optional: wired via
	// SetSlackTZRefresher in main, where it fetches only while Slack is enabled; nil (tests) means a
	// prefs save never fetches.
	slackTZRefresher func(ctx context.Context, userID uuid.UUID) error
	// onSlackLinkChanged is told, after a write to a user's Slack link or active flag has been
	// attempted, which Slack ids it may have moved between and whose link it was (PRD #4848): the
	// Slack App Home re-checks every view it holds for them. Wired in main via
	// SetSlackLinkChangedHook; nil (tests, or Slack off) is a no-op. Call it only through
	// slackLinkChanged.
	onSlackLinkChanged func(slackIDs []string, owner uuid.UUID)
	// notifier is the shared notifications write seam (PRD #46 M2): persist-first,
	// then best-effort Slack. The M2 REST endpoints (list/unread/mark-read) read
	// through h.q directly; this field is the seam future notification producers
	// (the judge, M4) call to create rows. Wired via SetNotifier; nil-safe.
	notifier *notifysvc.Service
	// hsvc is the api's half of the hosted-worker controller protocol (PRD #58).
	// Wired via SetHostedSvc, and reached only from the /api/controller route group
	// — which is mounted only when WORKER_HOSTING_ENABLED is true, so it stays nil
	// on a compose stack and in every test that does not exercise hosting.
	hsvc *hostedsvc.Service
	// issueTrackers serves the issue tracker connection routes and the repo link
	// (PRD #4173 M4); set by SetIssueTrackerService. Left unset, those routes answer 503.
	issueTrackers *issuetrackersvc.Service
	// usagePoker pokes the rate-limit poller when a user saves/replaces their
	// Anthropic token (PRD #53 D3b), so their meters appear within seconds instead
	// of up to a full poll interval; a vault-ready transition pokes every enabled
	// token of the user (#4406). Wired via SetUsagePoker; nil-safe (the poller
	// disabled, or a test handler) — the token still lands, just polled on the next
	// tick.
	usagePoker UsagePoker
	// codexUsagePoker pokes the Codex account rate-limit poller when a user
	// saves/replaces a codex credential (PRD #1209), so their account meters appear
	// within seconds instead of up to a full poll interval — the codex sibling of
	// usagePoker. Wired via SetCodexUsagePoker; nil-safe (the poller disabled, or a
	// test handler) — the credential still lands, just polled on the next tick.
	codexUsagePoker CodexUsagePoker
	// version is the server build version, stamped into cmd/server via ldflags
	// (Model B: == the release git tag) and served unauthenticated at GET
	// /api/version. Two consumers read it: the SPA, for the footer badge and for PRD
	// #113's worker upgrade classification, and the uzi CLI, which reports it
	// alongside its own ldflags stamp (PRD #175 M4). Defaults to "dev" on an
	// un-stamped local/compose build. Set via SetVersion.
	//
	// (Before PRD #175 this comment said the endpoint existed "so the SPA footer and
	// the uzi CLI report one coordinate", which was false as written: the CLI was not
	// a consumer at all — api/internal/uzicli held no /version call, `uzi version`
	// printed only its own stamp, and the two agreed solely because the same tag
	// stamps both. #175 M4 made the shared coordinate real rather than assumed; the
	// call is uzicli.(*HTTPClient).BuildInfo. Kept because the claim above was wrong
	// once for a reason worth remembering — two coordinates agreeing is not the same
	// as one being read.)
	version string
	// commit / builtAt / commits are the rest of GET /api/version's build coordinates
	// (PRD #175), stamped into cmd/server by the same ldflags line as version and
	// carried here as the raw strings the linker injected. Empty on every un-stamped
	// build — a local `go build`, `docker compose build`, and the MR/main validation
	// image, since only the tag (publish) build passes them — and an empty or
	// unparseable value is OMITTED from the response rather than served as a zero.
	// Set via SetBuildInfo.
	commit   string
	builtAt  string
	commits  string
	prdsDone string
	prdsOpen string
	// now / startedAt serve PRD #113's upgrade classification. startedAt anchors the
	// no-controller-signal grace for hosted workers: Model B rolls the api in the same
	// release as the workers, so process start is a free proxy for "a release just
	// happened" and needs no stored column. now is the clock seam — a bare time.Now()
	// in the classification path would make the graces testable only by sleeping.
	now       func() time.Time
	startedAt time.Time
	// analyticsDeps serves the scoped usage analytics routes (issue #4684). New builds it only
	// when there is a pool; nil answers every analytics request with the sanitized 500.
	analyticsDeps *analyticsDeps
	// scheduler is the PRD #241 scheduled-runs actor, constructed in New from deps the
	// handler already holds. M4 uses it ONLY for run-now (POST
	// /api/schedules/{id}/run-now), which fires a schedule once through the same seam a
	// tick would — never Boot/Run (the standalone background scheduler in cmd/server
	// owns the periodic tick). interval 0 and a nil notifier are deliberate: this
	// instance is never started. nil when a test builds a Handler as a struct literal;
	// the run-now handler nil-guards it.
	scheduler *schedsvc.Scheduler
	// projectSync adopts/links an existing GitHub Projects v2 board to a repo's label
	// board and seeds it (PRD #364 M3). Reached only from the owner-or-admin
	// github-project-sync routes; nil-guarded there so a struct-literal test handler
	// (or a build without the service wired) returns a clean error rather than panics.
	projectSync ProjectSyncer
	// agentSource is the agent-source reconciler (PRD #602). The admin agent-source
	// endpoints drive it: "Sync now" and the interval loop share Reconcile, and the
	// approve-and-apply gate calls Apply — the ONLY path that writes agent_templates
	// from a sync. Wired via SetAgentSourceReconciler in main; nil-guarded in the
	// handlers so a struct-literal test handler returns a clean error, not a panic.
	agentSource AgentSourceReconciler
	// releaseCheck is the upstream-release-check reconciler (PRD #836 M3). The admin
	// "Check now" endpoint drives it — the SAME CheckForUpdate the interval Runner
	// calls. Wired via SetReleaseCheckReconciler in main; nil-guarded in the handler so
	// a struct-literal test handler returns a clean error, not a panic.
	releaseCheck ReleaseCheckReconciler
	// healthSvc evaluates the admin-health registry for GET /api/admin/health (PRD #1484
	// M1). Lazily constructed under healthSvcOnce from the collaborators the handler
	// already holds (q/pool/cfg/settings/slackState/clock), so a struct-literal test
	// handler is race-safe without every construction site wiring it — mirroring memo()
	// and recovery(). The endpoint caches one evaluation for healthCacheTTL under
	// healthCacheMu so a fleet of open admin tabs polling every 10 s cost one evaluation
	// per window rather than one per request.
	invalidateRepoSync func(uuid.UUID)
	// requestInitialImport asks the poller to run a just-enabled repo's recorded
	// first import now (issue #4399). Optional and nil-safe: without it the poller's
	// regular ticks still run the owed import. It must not block.
	requestInitialImport func(uuid.UUID)
	healthSvc            *healthsvc.Service
	healthSvcOnce        sync.Once
	healthCacheMu        sync.Mutex
	healthCachedAt       time.Time
	healthCached         *apitypes.HealthDocDTO
}

// ReleaseCheckReconciler is the slice of *releasecheck.Reconciler the admin
// release-check "Check now" handler drives (PRD #836 M3). Kept as an interface so a
// handler test can inject a fake without the HTTP-client machinery, and so the handler
// package does not hard-depend on the concrete reconciler.
type ReleaseCheckReconciler interface {
	CheckForUpdate(ctx context.Context) (releasecheck.Result, error)
}

// AgentSourceReconciler is the slice of *agentsource.Reconciler the admin
// agent-source handlers drive (PRD #602 M4). Kept as an interface so a handler test
// can inject a fake without the go-git/clone machinery, and so the handler package
// does not hard-depend on the concrete reconciler.
type AgentSourceReconciler interface {
	Reconcile(ctx context.Context) (agentsource.Result, error)
	Apply(ctx context.Context, actor pgtype.UUID, expectedSHA string) (agentsource.ApplyResult, error)
	// CheckForUpdate ls-remotes the configured source and persists remote facts (PRD
	// #702 M4); GET/status derive "update available" from those facts with no egress.
	CheckForUpdate(ctx context.Context) (agentsource.UpdateCheckResult, error)
}

// ProjectSyncer is the slice of the GitHub Projects v2 provisioning service the
// github-project-sync handlers drive (PRD #364 M3). *forgesvc.ProjectSyncService
// satisfies it; kept as an interface so the handler test can inject a fake without
// the forge/secretbox machinery.
type ProjectSyncer interface {
	Adopt(ctx context.Context, repoID uuid.UUID, projectNumber int, ownerKind forge.ProjectV2OwnerKind) error
	// Provision autonomously CREATES a project + uzi's own Status field, links, and
	// seeds it (M4). owned_by_uzi is persisted true; title may be "" (defaulted).
	Provision(ctx context.Context, repoID uuid.UUID, ownerKind forge.ProjectV2OwnerKind, title string) error
	Disable(ctx context.Context, repoID uuid.UUID) error
	// ForwardMove projects a uzi label move onto the linked project's Status (M5).
	// Best-effort: the handler logs and continues on a returned error.
	ForwardMove(ctx context.Context, repoID uuid.UUID, issueIID int64, targetColumn string) error
	// ProjectSyncStatus reads a repo's link health for the GET status endpoint (M7).
	// Returns pgx.ErrNoRows when the repo has no link, which the handler maps to 404.
	ProjectSyncStatus(ctx context.Context, repoID uuid.UUID) (forgesvc.ProjectSyncStatus, error)
	// GetVisibility reads the linked board's current public flag (PRD #557 M2/M3): a
	// live forge round-trip, kept off the DB-only status endpoint (D4).
	GetVisibility(ctx context.Context, repoID uuid.UUID) (bool, error)
	// RepoOwnerType reports whether the repo's owner is a GitHub User or Organization
	// (PRD #576 M1), for the sync panel's Provision feasibility nudge. A live forge
	// round-trip; needs no link row (used before the repo is linked).
	RepoOwnerType(ctx context.Context, repoID uuid.UUID) (forge.ProjectV2OwnerType, error)
	// SetVisibility writes the linked board's public flag (PRD #557).
	SetVisibility(ctx context.Context, repoID uuid.UUID, public bool) error
	// ShareWithUser grants the named GitHub login Reader access to the linked board
	// (PRD #557). Write-only: GitHub exposes no readable collaborator list, so the
	// service grants but never enumerates. A non-existent login yields
	// ErrProjectSyncUserNotFound (→ 422).
	ShareWithUser(ctx context.Context, repoID uuid.UUID, username string) error
	// Unshare revokes the named GitHub login's access to the linked board (PRD #557).
	Unshare(ctx context.Context, repoID uuid.UUID, username string) error
	// Resync re-runs the adopt seed against a repo's already-linked board (PRD #576
	// M3), re-reading the Status field so newly-added options resolve and re-persisting
	// the unmatched set. Needs no owner_kind/project_number (uses the stored node id).
	// Returns ErrProjectSyncNotLinked when the repo has no link (the handler → 404).
	Resync(ctx context.Context, repoID uuid.UUID) (string, error)
	// AutoCreateColumns creates a FRESH uzi-owned Status field on an adopted board
	// carrying all the repo's columns and switches the link to it (PRD #576 M6),
	// turning skipped columns into synced ones with no destructive field replace.
	// Returns ErrProjectSyncNotLinked when the repo has no link (the handler → 404).
	AutoCreateColumns(ctx context.Context, repoID uuid.UUID) (string, error)
}

// SetProjectSync wires the GitHub Projects v2 provisioning service in after
// construction (built in main alongside the other forge collaborators), matching the
// repo's pattern for optional post-New dependencies. Safe to leave unset — the
// github-project-sync routes then return a clean 500 rather than panic.
func (h *Handler) SetProjectSync(p ProjectSyncer) { h.projectSync = p }

// SetIssueTrackerService wires the issue tracker connection and link service (PRD #4173 M4)
// after construction. Safe to leave unset: its routes then answer 503 rather than panic.
func (h *Handler) SetIssueTrackerService(s *issuetrackersvc.Service) { h.issueTrackers = s }

// SetAgentSourceReconciler wires the agent-source reconciler (PRD #602 M4) after
// construction. Safe to leave unset — the admin agent-source endpoints then return a
// clean 500 rather than panic (struct-literal test handlers that don't exercise them).
func (h *Handler) SetAgentSourceReconciler(r AgentSourceReconciler) { h.agentSource = r }

// SetReleaseCheckReconciler wires the upstream-release-check reconciler (PRD #836 M3)
// after construction. Safe to leave unset — the admin "Check now" endpoint then returns
// a clean 500 rather than panic (struct-literal test handlers that don't exercise it).
func (h *Handler) SetReleaseCheckReconciler(r ReleaseCheckReconciler) { h.releaseCheck = r }

// SetHealthService injects the SHARED admin-health evaluator (PRD #1484 M2) built in main
// — the one holding the loop-beat registry the four background loops beat into, so
// GetAdminHealth and the once-a-minute episode evaluator see the SAME beats. It is set
// before the first request, so the lazy healthService() fallback (used only by
// struct-literal test handlers that never call this) never overwrites it. Leaving it unset
// keeps the M1 lazy-construction behaviour, whose registry is empty (loops degrades to na).
func (h *Handler) SetHealthService(s *healthsvc.Service) { h.healthSvc = s }

// SetRepoSyncInvalidator wires health-history reset after a successful enabled write.
func (h *Handler) SetRepoSyncInvalidator(invalidate func(uuid.UUID)) {
	h.invalidateRepoSync = invalidate
}

// SetInitialImportRequester wires the non-blocking poller wake (poller.Engine.RequestImport)
// that SetRepoEnabled calls after a committed enable. Call before serving requests.
func (h *Handler) SetInitialImportRequester(request func(uuid.UUID)) {
	h.requestInitialImport = request
}

// clock reads the classification clock seam, nil-safe.
//
// Nil-safe because many tests build a Handler as a struct literal rather than through
// New, and a nil func would panic on a path that only renders a badge. A test that
// needs a fixed clock sets h.now; one that does not gets the real one.
//
// A zero startedAt (the same struct-literal case) makes now-startedAt enormous, so the
// hosted no-signal grace simply does not apply. That is the safe direction: the grace
// only ever SOFTENS `outdated` into `upgrading`, so its absence can never invent an
// alert, only decline to suppress one.
func (h *Handler) clock() time.Time {
	if h.now == nil {
		return time.Now()
	}
	return h.now()
}

// UsagePoker is the slice of the rate-limit poller the token-save handler needs
// (PRD #53 D3b): request an out-of-band poll for one user's default token, or for
// one named token (PokeSecret, the re-enable path of PRD #1732 M3a, whose token is
// usually not the default), or for every enabled token of the user (PokeUserAll, the
// vault-ready path, #4406). *usagepoller.Engine satisfies it.
type UsagePoker interface {
	Poke(userID uuid.UUID)
	PokeUserAll(userID uuid.UUID)
	PokeSecret(userID, secretID uuid.UUID)
}

// SetUsagePoker wires the rate-limit poller in after construction (built in main
// alongside the other background engines). Safe to leave unset — token saves then
// simply wait for the poller's next tick.
func (h *Handler) SetUsagePoker(p UsagePoker) { h.usagePoker = p }

// CodexUsagePoker is the slice of the Codex account rate-limit poller the settings /
// credential handlers need (PRD #1209): request an out-of-band poll for one user. The
// codex sibling of UsagePoker; the M2 poller engine satisfies it.
type CodexUsagePoker interface {
	Poke(userID uuid.UUID)
}

// SetCodexUsagePoker wires the Codex rate-limit poller in after construction (built in
// main alongside the other background engines). Safe to leave unset — credential saves
// then simply wait for the poller's next tick.
func (h *Handler) SetCodexUsagePoker(p CodexUsagePoker) { h.codexUsagePoker = p }

// SetNotifier wires the notifications write seam in after construction (built in
// main alongside the Slack notifier it delivers through). Safe to leave unset in
// tests that don't create notifications.
func (h *Handler) SetNotifier(n *notifysvc.Service) { h.notifier = n }

// SetHostedSvc wires the hosted-worker controller protocol (PRD #58). Call once at
// startup when WORKER_HOSTING_ENABLED is true; leaving it nil is the compose
// default and keeps hosting fully dormant — Routes does not mount the controller
// endpoint at all in that case, so nothing can reach a nil hsvc.
func (h *Handler) SetHostedSvc(s *hostedsvc.Service) { h.hsvc = s }

// SlackLinker is the slice of the slacksvc linker the /me/slack endpoints drive
// (PRD #25 M3): re-send the Confirm / Not-me DM to a newly set override target,
// and send the user-initiated test DM. *slacksvc.Linker satisfies it.
type SlackLinker interface {
	SendLinkConfirmation(ctx context.Context, slackID, accountLabel string)
	SendTestDM(ctx context.Context, slackID string) error
}

// SetSlackLinker wires the account linker in after construction (built alongside
// the Slack manager in main). Safe to leave unset — the /me/slack DM-sending
// endpoints then report Slack as unavailable.
func (h *Handler) SetSlackLinker(l SlackLinker) { h.slackLinker = l }

// SetSlackTZRefresher wires the Slack time zone fetch in after construction (PRD #4850). A prefs
// save that sets quiet hours calls it once, bounded by a short timeout, when the owner has no
// fetch attempt for their current Slack account, so the response carries the zone the quiet hours
// will be read in. Safe to leave unset (tests, Slack off): the save then never fetches and the
// response shows whatever zone is already stored.
func (h *Handler) SetSlackTZRefresher(fn func(ctx context.Context, userID uuid.UUID) error) {
	h.slackTZRefresher = fn
}

// SetSlackLinkChangedHook wires the post-commit hook the Slack App Home listens on for changes to
// a user's Slack link (PRD #4848): the manual override and account (de)activation. fn receives the
// non-empty, de-duplicated Slack ids the write may have moved between and the owner's user id. It
// runs on the request goroutine after the write, so it must be cheap and must not block: the
// publisher only enqueues. Safe to leave unset; call it before serving requests.
func (h *Handler) SetSlackLinkChangedHook(fn func(slackIDs []string, owner uuid.UUID)) {
	h.onSlackLinkChanged = fn
}

// slackLinkChanged reports a link change to the hook: owner plus every non-empty id once, in the
// order given. No hook does nothing. A hook that panics is contained and logged: a
// committed link write must never fail because the Home could not be told about it.
func (h *Handler) slackLinkChanged(owner uuid.UUID, ids ...string) {
	if h.onSlackLinkChanged == nil {
		return
	}
	var slackIDs []string
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		slackIDs = append(slackIDs, id)
	}
	defer func() {
		if r := recover(); r != nil {
			slog.Error("slack link changed hook panicked", "panic", slacksvc.Redact(fmt.Sprint(r)))
		}
	}()
	h.onSlackLinkChanged(slackIDs, owner)
}

// SetSlackStatus wires the Slack manager's connection-state accessor in after
// construction (the manager is built alongside the handler's other run-lifecycle
// collaborators). Safe to leave unset — the DTO then reports "disabled".
func (h *Handler) SetSlackStatus(state func() string) { h.slackStatus = state }

// slackState returns the live connection state, or "disabled" when no manager is
// wired (Slack off, or a test handler).
func (h *Handler) slackState() string {
	if h.slackStatus != nil {
		return h.slackStatus()
	}
	return "disabled"
}

// SlackValidator live-checks a pasted Slack token against Slack at save time
// (PRD #25). The settings PUT calls it before sealing a token; slacksvc.Validator
// is the production implementation, a fake stands in for tests.
type SlackValidator interface {
	ValidateBotToken(ctx context.Context, token string) error
	ValidateAppToken(ctx context.Context, token string) error
}

// slackVal returns the injected validator, or the real Slack-backed one. The
// real Validator is stateless, so defaulting here keeps handler.New's signature
// unchanged while tests still override via the field.
func (h *Handler) slackVal() SlackValidator {
	if h.slackValidator != nil {
		return h.slackValidator
	}
	// Bounded by the configured Slack HTTP timeout (Validator defaults it to 15s
	// when zero), so live token validation can never hang the admin PUT.
	return slacksvc.Validator{Timeout: h.cfg.SlackHTTPTimeout}
}

// templateWriteStore returns the injected agent-template write store, or the real
// *store.Queries. Nil-safe so struct-literal test handlers can inject a fake (issue #223).
func (h *Handler) templateWriteStore() agentTemplateWriteStore {
	if h.tmplWriteStore != nil {
		return h.tmplWriteStore
	}
	return h.q
}

// issueTrackerForRepo builds the issue-tracker half of a repo's forge for the repo's
// owner (PRD #4173 DL-5). link is the repo row's issue_tracker_connection_id: the
// injected forgeFactory test seam is taken only for an unlinked row (a linked row
// through it is an error, so no test or wiring gap can reach the forge for a linked
// repo); otherwise forgesvc.Service.IssueTrackerForRepo resolves the row itself. It
// returns a nil issue tracker whenever err != nil. nil-safe only when a factory is
// injected; in production h.svc is always wired.
func (h *Handler) issueTrackerForRepo(ctx context.Context, userID, repoID uuid.UUID, link pgtype.UUID, forgeType, baseURL string, tokenCiphertext []byte) (forge.IssueTracker, error) {
	if h.forgeFactory != nil {
		if link.Valid {
			return nil, forgesvc.ErrLinkedRepoUnresolvable
		}
		f, err := h.forgeFactory(forgeType, baseURL, tokenCiphertext)
		if err != nil {
			return nil, err
		}
		return f, nil
	}
	return h.svc.IssueTrackerForRepo(ctx, userID, repoID)
}

// codeHostForRepo is issueTrackerForRepo for the code-host half; the link never
// changes it (S2), so the factory seam is taken for linked rows too.
func (h *Handler) codeHostForRepo(ctx context.Context, userID, repoID uuid.UUID, _ pgtype.UUID, forgeType, baseURL string, tokenCiphertext []byte) (forge.CodeHost, error) {
	if h.forgeFactory != nil {
		f, err := h.forgeFactory(forgeType, baseURL, tokenCiphertext)
		if err != nil {
			return nil, err
		}
		return f, nil
	}
	return h.svc.CodeHostForRepo(ctx, userID, repoID)
}

// memo returns the process-wide forge-view read memo (PRD #1255 M2b), constructing
// it lazily and exactly once. New sets h.forgeMemo directly; this accessor covers a
// struct-literal test Handler (cliLiveDB) where New did not run, so the forge-view
// routes never dereference a nil cache and two concurrent requests race-safely see
// the same instance. forgememo.New(256, 512 KiB) is the D4 LRU/byte bound.
func (h *Handler) memo() *forgememo.Cache {
	h.forgeMemoOnce.Do(func() {
		if h.forgeMemo == nil {
			h.forgeMemo = forgememo.New(forgeMemoEntries, forgeMemoMaxBytes)
		}
	})
	return h.forgeMemo
}

// budget returns the per-connection interactive-read outbound spend budget (PRD #1255
// D4), constructing it lazily and exactly once. New sets h.forgeBudget directly; this
// accessor covers a struct-literal test Handler (cliLiveDB) where New did not run, so
// the forge-view routes never dereference a nil budget. It is built from
// cfg.ForgeInteractiveRateMax with h.now as the clock (both zero on a struct-literal
// handler: max 0 reads as unlimited, a nil clock defaults to time.Now). Mirrors memo().
func (h *Handler) budget() *forgeBudget {
	h.forgeBudgetOnce.Do(func() {
		if h.forgeBudget == nil {
			h.forgeBudget = newForgeBudget(h.cfg.ForgeInteractiveRateMax, h.now)
		}
	})
	return h.forgeBudget
}

// recovery returns the durable-recovery archive service (PRD #1296 M2), lazily built from
// h.q (the M1 recovery.sql store), h.pool (streaming + bounded upload transactions), h.box
// (chunk encryption) and the cfg limits. Constructed under recoveryOnce so a struct-literal
// test handler is race-safe. RecoveryService shares this instance with the poller.
// Mirrors budget().
//
// PRD #1810 D3: when the worker service is wired, the service's custody-settlement hook is
// workersvc.SettleRetainedCheckpoint, so a release or discard through this service triggers
// the run's retained-checkpoint delete check after its transaction commits.
// RecoveryService initializes the shared recovery service before background polling starts.
func (h *Handler) RecoveryService() *recovery.Service { return h.recovery() }

func (h *Handler) recovery() *recovery.Service {
	h.recoveryOnce.Do(func() {
		if h.recoverySvc == nil {
			h.recoverySvc = recovery.New(h.q, h.pool, h.box, h.recoveryLimits(), h.now)
			if h.wsvc != nil {
				h.recoverySvc.SetCustodySettledHook(h.wsvc.SettleRetainedCheckpoint)
				h.recoverySvc.SetPrerequisiteClosure(h.cfg.PrerequisiteClosureForges, func(userID, captureID uuid.UUID) {
					h.wsvc.KickPrerequisiteClosure(userID, captureID)
				})
				// Issue #2545 step B: the held-ref listing goes through the same SSRF-gated
				// derivation as step A's push.
				heldRemote := h.wsvc.HeldRemote()
				h.recoverySvc.SetHeldPublication(h.cfg.HeldPublication, func(ctx context.Context, runID uuid.UUID) (pushbroker.ListRefsOptions, error) {
					f, err := heldRemote(ctx, runID)
					return f.ListOptions(), heldRemoteForRecovery(err)
				})
				// Step B's forge listing spends the owner's forge quota: one shared per-worker
				// bucket, consulted by the service only just before that listing.
				if lim := h.heldListLimiter; lim != nil {
					h.recoverySvc.SetHeldListAllow(heldListAllowFor(lim))
				}
				// Closure-backed FINAL (issue #3727): the pin listing is request-owned and
				// gated by its own per-worker bucket on the same limiter. Without a limiter
				// the feature stays off (a nil allow denies).
				h.recoverySvc.SetPrerequisiteFinal(prerequisiteFinalAdapter{svc: h.wsvc})
				h.recoverySvc.SetPrerequisiteFinalAllow(prerequisiteFinalAllowFor(h.heldListLimiter))
			}
		}
	})
	return h.recoverySvc
}

// recoveryLimits maps the operator-configurable cfg fields onto recovery.Limits.
func (h *Handler) recoveryLimits() recovery.Limits {
	return recovery.Limits{
		MaxBundleBytes:         h.cfg.RecoveryMaxBundleBytes,
		ReadyPayloadPerOwner:   h.cfg.RecoveryReadyPayloadPerOwner,
		InstanceBytes:          h.cfg.RecoveryInstanceBytes,
		MaxCapturesPerClaim:    h.cfg.RecoveryMaxCapturesPerClaim,
		MaxCapturesPerOwner:    h.cfg.RecoveryMaxCapturesPerOwner,
		ReadyRetention:         h.cfg.RecoveryReadyRetention,
		MaxConcurrentUploads:   h.cfg.RecoveryMaxConcurrentUploads,
		MaxConcurrentDownloads: h.cfg.RecoveryMaxConcurrentDownloads,
		RequestDeadline:        h.cfg.RecoveryRequestDeadline,
		UploadRetryWindow:      h.cfg.RecoveryUploadRetryWindow,
		// PRD #1909 D2: recovery admission counts job-file bytes against the shared budget.
		StoredFilesBudgetBytes: h.cfg.StoredFilesBudgetBytes,
		// PRD #1349 M5 (D6/D10), #3150: the owner custody-hold aggregate reports the SAME admission
		// ceiling ClaimRun/health gate on, so the board alert and `uzi run recovery` never
		// disagree with the claim path: the custody_hold_limit admin setting, read through the
		// settings cache. The method value is safe on a nil *settings.Cache (the accessor
		// returns an error for a nil receiver), and a read failure fails the hold list with a
		// 500 rather than reporting a guessed number.
		CustodyHoldLimit:     h.settings.CustodyHoldLimit,
		WorkerHeartbeatStale: h.cfg.WorkerHeartbeatStale,
	}
}

// Reconciler receives the "labels changed, resync everything" signal from the
// settings PUT handler. *poller.Engine satisfies it; the handler depends on the
// behavior, not the concrete engine, so it stays decoupled from the poller
// package and testable with a nil (or fake) reconciler.
type Reconciler interface {
	ForceReconcile()
}

// New constructs a Handler.
func New(pool *pgxpool.Pool, q *store.Queries, cfg config.Config, box *secretbox.Box, svc *forgesvc.Service, wsvc *workersvc.Service, pcheck *privcheck.Service, h *hub.Hub, set *settings.Cache) *Handler {
	// Wire the M8 checkpoint-publish SSRF gate into workersvc here (PROD wiring, not
	// just tests): the broker refuses to fetch/push against a forge base URL that is
	// not on the configured allowlist. workersvc defaults publishFn to
	// pushbroker.Publish, so only the gate needs injecting. Nil-guarded because some
	// handler tests construct a Handler with no workersvc.
	if wsvc != nil {
		wsvc.SetForgeBaseURLAllowed(cfg.ForgeBaseURLAllowed)
	}
	// Build the run-now scheduler from the same concretes main.go wires into the
	// standalone background scheduler (Store/RunCreator/ForgeBuilder/SettingsReader).
	// interval 0 + nil notifier: this instance is never Boot/Run — the run-now handler
	// calls only RunNow, which fires once and never advances/parks the schedule. nil vault
	// too (PRD #590 M1): the run-now scheduler is nil-safe on the vault (treated as always
	// unlocked), so a manual self_improve run-now never skips on a vault it cannot see here.
	scheduler := schedsvc.New(q, wsvc, svc, set, nil, nil, 0, slog.Default())
	// A manual run-now on an issue or sweep schedule of a repo linked to an issue tracker
	// resolves its issue side through the same Sources the background scheduler in main.go
	// gets; without it issueSide fails closed with issuesource.ErrNotWired and the run-now
	// answers 502 (PRD #4173 DL-5). svc is checked for nil first: a nil *forgesvc.Service
	// stored in the interface would be non-nil and panic on first use (handler tests
	// construct a Handler with no forgesvc).
	if svc != nil {
		scheduler.SetIssueSources(svc)
	}
	scheduler.SetCIRepair(schedsvc.CIRepairConfig{MaxJobs: cfg.CIFixMaxJobs, LogTailBytes: cfg.CIFixLogTailBytes, MaxAttempts: cfg.CIAutofixMaxAttempts, ConfigPaths: cfg.CIAutofixConfigPaths, ArtifactMaxFiles: cfg.CIArtifactMaxFiles, ArtifactMaxBytes: cfg.CIArtifactMaxBytes})
	hd := &Handler{pool: pool, q: q, cfg: cfg, box: box, svc: svc, wsvc: wsvc, pcheck: pcheck, hub: h, settings: set, scheduler: scheduler, forgeMemo: forgememo.New(forgeMemoEntries, forgeMemoMaxBytes), forgeBudget: newForgeBudget(cfg.ForgeInteractiveRateMax, time.Now), version: "dev", now: time.Now, startedAt: time.Now()}
	if pool != nil {
		hd.analyticsDeps = newAnalyticsDeps(pool, cfg.HistoryRetention)
	}
	if pool != nil && svc != nil && wsvc != nil {
		hd.evalSvc = evalsvc.New(pool, svc, wsvc)
		hd.evalSvc.SetGradeAdmission(cfg.EvalGradingEnabled)
		hd.evalSvc.SetPairedAdmission(cfg.EvalPairedAdmissionEnabled)
		hd.evalSvc.SetTrialWallLimit(cfg.RunTimeout)
		wallExtension := evalsvc.WallExtensionConfig{Enabled: cfg.EvalWallExtendEnabled, WallCeiling: cfg.RunWallCeiling}
		if set != nil {
			// A nil cache must not become a non-nil interface holding a nil pointer: an unwired cache reads as a cap of 0.
			wallExtension.Settings = set
			hd.evalSvc.SetNearLimitPercent(set.HealthNearTimeoutPctFromRows)
		}
		hd.evalSvc.SetWallExtension(wallExtension)
		wsvc.SetEvalTrialSettler(hd.evalSvc.SettleWorkerTrial)
		wsvc.SetEvalMaintenance(hd.evalSvc.Maintain)
		hd.evalArtifact = &evalArtifactRoute{db: pool, ingest: hd.evalSvc.IngestArtifact}
	}
	return hd
}

// RunEvalPublications runs the server-owned forge publication loop until shutdown.
func (h *Handler) RunEvalPublications(ctx context.Context) {
	if h.evalSvc == nil || h.box == nil {
		return
	}
	h.evalSvc.RunPublications(ctx, h.evalPublicationCredential, h.cfg.CIAutofixConfigPaths)
}

// SetVersion stamps the server build version served at GET /api/version. Called
// once in main with the ldflags-injected value; an empty value leaves the "dev"
// default untouched (a local/compose build).
func (h *Handler) SetVersion(v string) {
	if v != "" {
		h.version = v
	}
}

// BuildStamp carries the ldflags-injected build coordinates from cmd/server into the
// handler (PRD #175 M1). A struct rather than three positional parameters because
// they are all strings: a positional signature could be miscalled with two of them
// swapped and nothing — not the compiler, not vet — would say so.
//
// Every field is optional and none is validated here. Unstamped or unparseable
// values are dropped at RESPONSE time rather than at set time, so the handler holds
// exactly what the linker injected and one place decides what "unknown" means.
type BuildStamp struct {
	// Commit is the full 40-char source SHA (-X main.commit).
	Commit string
	// BuiltAt is the image build time, expected RFC3339 in UTC (-X main.builtAt).
	BuiltAt string
	// Commits is the commit count as a decimal string (-X main.commits, PRD #175 M3).
	Commits string
	// PrdsDone / PrdsOpen are the completed / active PRD counts as decimal strings
	// (-X main.prdsDone, -X main.prdsOpen, #245). Computed in CI like Commits — the
	// api/ build context lacks the repo root the count needs — and omitted together
	// on any unstamped build.
	PrdsDone string
	PrdsOpen string
}

// SetBuildInfo stamps the non-version build coordinates served at GET /api/version.
// Called once in main alongside SetVersion with the ldflags-injected values.
//
// Unlike SetVersion — which must not let an empty stamp clobber the "dev" default —
// this assigns unconditionally: there is no default to protect, and empty genuinely
// means "this build does not know", which is what the response omits.
func (h *Handler) SetBuildInfo(s BuildStamp) {
	h.commit = strings.TrimSpace(s.Commit)
	h.builtAt = strings.TrimSpace(s.BuiltAt)
	h.commits = strings.TrimSpace(s.Commits)
	h.prdsDone = strings.TrimSpace(s.PrdsDone)
	h.prdsOpen = strings.TrimSpace(s.PrdsOpen)
}

// SetReconciler wires the poller's force-reconcile signal in after construction,
// matching how the run-lifecycle collaborators are attached in main (the poller
// is built after the handler's other deps). Safe to leave unset in tests.
func (h *Handler) SetReconciler(r Reconciler) { h.reconciler = r }

// SetVault wires the per-user vault (PRD #32). Call once at startup, before
// serving. The same *vault.Vault instance is shared with workersvc so a login on
// the API and a claim by the worker see one DEK cache. Leaving it unset keeps the
// legacy master-box secret behavior (used by tests that don't exercise the vault).
func (h *Handler) SetVault(v *vault.Vault) { h.vault = v }

// SetOIDC wires the OIDC relying party (PRD #45). Call once at startup when
// UZI_OIDC_* is configured; leaving it nil keeps OIDC dormant (the login/callback
// endpoints report the feature as unconfigured and AuthConfig sets oidc_enabled=false).
func (h *Handler) SetOIDC(p *oidc.Provider) { h.oidc = p }

// userDTO (apitypes.UserDTO) is the safe, JSON-serializable view of a user. It
// never exposes the password hash or token_version. The type moved to the
// stdlib-only apitypes leaf (PRD #64 M1); toDTO stays here as the store→DTO mapper.
func toDTO(u store.User) apitypes.UserDTO {
	dto := apitypes.UserDTO{
		ID:                      u.ID.String(),
		Email:                   u.Email,
		IsAdmin:                 u.IsAdmin,
		IsActive:                u.IsActive,
		AutopilotEnabled:        u.AutopilotEnabled,
		PlanCrossCheckEnabled:   u.PlanCrossCheckEnabled,
		CodeCrossCheckEnabled:   u.CodeCrossCheckEnabled,
		WaitOnLimit:             u.WaitOnLimit,
		NotifyEarlyLimitReset:   u.NotifyEarlyLimitReset,
		JudgeEnabled:            u.JudgeEnabled,
		CIAutofixEnabled:        boolPtrValue(u.CiAutofixEnabled),
		AttributionEnabled:      u.AttributionEnabled,
		EphemeralWorkersEnabled: u.EphemeralWorkersEnabled,
		EphemeralDockerEnabled:  u.EphemeralDockerEnabled,
		CreatedAt:               u.CreatedAt.Time,
		// The judge binding's id; the LABEL is filled in only by the routes that
		// resolved it (PUT /api/me/judge), since a bare users row carries no join to
		// look it up. A bound user rendered without a label is honest, not a bug.
		JudgeAnthropicSecretID: uuidPtrValue(u.JudgeAnthropicSecretID),
		// The EFFECTIVE judge bind mode (PRD #1140 M2, D6): effectiveBindMode maps a
		// "pinned" row whose pointer was nulled back to "default". Since SetUserJudgeBinding
		// writes NULL for every non-"pinned" mode, the id always agrees with the mode.
		JudgeAnthropicBindMode: effectiveBindMode(u.JudgeAnthropicBindMode, u.JudgeAnthropicSecretID),
		// The weekly usage reserve (PRD #3522): a NULL threshold is JSON null (off).
		WeeklyReservePct:          intPtrFromInt2(u.WeeklyReservePct),
		WeeklyReservePauseRunning: u.WeeklyReservePauseRunning,
	}
	if u.DisplayName.Valid {
		dto.DisplayName = &u.DisplayName.String
	}
	if u.LastLogin.Valid {
		t := u.LastLogin.Time
		dto.LastLogin = &t
	}
	return dto
}

// Health reports API and DB liveness for the compose healthcheck chain.
func (h *Handler) Health(w http.ResponseWriter, r *http.Request) {
	if err := h.pool.Ping(r.Context()); err != nil {
		httpx.Error(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// foundedDate is uzi's first commit date, and the `founded` field of GET
// /api/version. Evidence: 366a282d "Initial commit", authored 2026-07-03. A const
// because it is never going to change; the consumer computes the project's age from
// it, so the age stays correct without a release.
const foundedDate = "2026-07-03"

// isFullSHA reports whether s is a full 40-character hex commit SHA.
//
// It exists so `commit` degrades the same way `built_at` and `commits` do. Without it
// commit was the one stamp with no validity gate — served verbatim, any non-empty
// string — so an unexpanded CI variable reached the wire as the literal
// "$CI_COMMIT_SHA". That is the one shape this endpoint must not produce: a value that
// looks like an answer. It also makes BuildInfoDTO.Commit's "the full 40-char source
// SHA" an enforced property rather than an aspiration, which matters once a consumer
// truncates it for display — the first seven characters of "$CI_COMMIT_SHA" are
// "$CI_COM", and that reads like a short SHA.
//
// Uppercase is accepted. git and $CI_COMMIT_SHA both emit lowercase, so this will not
// come up; rejecting a hex SHA over its case would be a surprising failure with no
// upside.
func isFullSHA(s string) bool {
	if len(s) != 40 {
		return false
	}
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f', c >= 'A' && c <= 'F':
		default:
			return false
		}
	}
	return true
}

// Version reports this instance's build coordinates (PRD #175): the Model-B release
// version, the project's founding date, this process's uptime, and — on a stamped
// release image — the source commit, the build time, the commit count and the
// completed / active PRD counts (#245).
//
// Unauthenticated and unrate-limited like Health, and that is a deliberate standing
// property rather than an oversight. It is also where the property is ENFORCED, which
// is why the rest of this comment is here and not only in the PRD: the route is
// mounted directly under r.Route("/api") with nothing above it but Recoverer and
// RequestID, route_limiter_mounts_test.go pins it as noLimiter, and in k8s
// deploy/chart/templates/web-ingress.yaml publishes the SPA origin at path `/` with
// no auth annotation BY DEFAULT (both the path and the annotations are values, so a
// hardened override could narrow them — the enforced property is the route mount
// above, not the chart). So this body is world-readable, credential-free and unmetered
// to anyone who can reach the ingress.
//
// Most of what it carries is public by construction — the version is the chart's
// image tag, the commit is in the repo, built_at is implied by the
// release, founded and commits are consts, and prds_done / prds_open are scalar
// counts over the tracked tree (build facts, not runtime state). `uptime_seconds` is
// NOT in that class and
// is the one field that needs a decision rather than an observation: it is a RUNTIME
// fact about this process, not a build fact about this image. It is published
// DELIBERATELY (PRD #175, severity Low) because process age is worth real debugging
// time and reveals no identity, no topology and no schedule.
//
// Two consequences worth stating where a reader will hit them. First, "it carries no
// secret" is no longer the whole test — a field can be secret-free and still be a
// runtime disclosure, so weigh both. Second, any NEW surface for this body
// republishes uptime to a wider audience by default: the PRD's own named follow-ups,
// an /about page and a signed-out footer, would both do it, and nothing in the code
// would notice. If either ships, re-decide uptime rather than inheriting this one.
//
// A field that is neither public nor a considered disclosure — a hostname, an env
// var, a filesystem path, a dependency inventory — does not belong here at all. This
// is precisely the endpoint class where that conventionally goes wrong;
// TestVersionEndpointCarriesNothingPrivate pins the key set closed so an addition is
// a deliberate act.
//
// Unknown beats wrong throughout: a stamp that is absent or does not parse is omitted
// rather than half-decoded into a plausible-looking value. See apitypes.BuildInfoDTO.
func (h *Handler) Version(w http.ResponseWriter, r *http.Request) {
	info := apitypes.BuildInfoDTO{
		Version: h.version,
		Founded: foundedDate,
	}
	if isFullSHA(h.commit) {
		info.Commit = h.commit
	}
	if t, err := time.Parse(time.RFC3339, h.builtAt); err == nil {
		// Re-formatted from the parsed value, so the wire carries one canonical
		// spelling whatever offset notation CI stamped.
		info.BuiltAt = t.UTC().Format(time.RFC3339)
	}
	if n, err := strconv.Atoi(h.commits); err == nil && n >= 0 {
		info.Commits = &n
	}
	if n, err := strconv.Atoi(h.prdsDone); err == nil && n >= 0 {
		info.PrdsDone = &n
	}
	if n, err := strconv.Atoi(h.prdsOpen); err == nil && n >= 0 {
		info.PrdsOpen = &n
	}
	// A zero startedAt is the struct-literal Handler many tests build (see clock()),
	// not a process that started at the epoch: report unknown rather than ~2 millennia.
	if !h.startedAt.IsZero() {
		secs := int64(h.clock().Sub(h.startedAt).Seconds())
		if secs < 0 {
			// An injected clock set behind startedAt. Report the floor; a negative
			// age is never a truer answer than zero.
			secs = 0
		}
		info.UptimeSeconds = &secs
	}
	h.attachReleaseInfo(r.Context(), &info)
	httpx.JSON(w, http.StatusOK, info)
}

// attachReleaseInfo populates the optional upstream-release fields (PRD #836 M3) on
// the version DTO, DERIVED at read time from the persisted release-check facts read
// through h.settings (the read-through cache, no per-request DB hit — the token key is
// never serialized here). It leaves all three fields nil (omitted) unless a check has
// actually run (a non-empty CheckedAt) AND the feature is enabled — so a nil Latest is
// "never checked / disabled", and false vs true stay distinct via the *bool. The DTO's
// public `latest` carries no body: the raw notes are admin-only (see the admin
// release-check endpoint). Any read error leaves the fields nil (unknown), never
// erroring the endpoint.
func (h *Handler) attachReleaseInfo(ctx context.Context, info *apitypes.BuildInfoDTO) {
	if h.settings == nil {
		return
	}
	enabled, err := h.settings.ReleaseCheckEnabled(ctx)
	if err != nil || !enabled {
		return
	}
	st, err := h.settings.ReleaseStatus(ctx)
	if err != nil {
		return
	}
	// "Has a check run?" is signalled by a stamped CheckedAt — the Runner writes it on
	// every successful pass, so an empty CheckedAt means no facts have been persisted.
	if st.CheckedAt == "" {
		return
	}
	info.Latest = &apitypes.LatestReleaseDTO{
		Version:     st.LatestTag,
		Name:        st.LatestName,
		PublishedAt: st.PublishedAt,
		NotesURL:    st.NotesURL,
		Security:    releasecheck.Security(st.Body),
	}
	if st.RCTag != "" {
		info.LatestRC = &apitypes.LatestReleaseDTO{
			Version:     st.RCTag,
			Name:        st.RCName,
			PublishedAt: st.RCPublishedAt,
			NotesURL:    st.RCNotesURL,
			Security:    releasecheck.Security(st.RCBody),
		}
	}
	if st.FormulaStableTag != "" || st.FormulaRCTag != "" {
		info.HomebrewFormulas = &apitypes.HomebrewFormulasDTO{
			UziCLI:   st.FormulaStableTag,
			UziCLIRC: st.FormulaRCTag,
		}
	}
	ua := releasecheck.UpdateAvailable(h.version, st.LatestTag)
	info.UpdateAvailable = &ua
	fb := releasecheck.FarBehind(h.version, st.LatestTag, st.PublishedAt, h.clock())
	info.FarBehind = &fb
}

// ChatCreateRoutePattern is the chi route pattern of POST /chats (create a chat).
// The per-user chat spend limiter keys on RoutePattern + "|" + userID, so the Slack
// chat opener (PRD #191 Decision 9) composes this exact key to draw from the SAME
// per-user budget as the web Chat page. It is pinned to the real mounted pattern by
// TestChatCreateRoutePatternMatchesMount, so a route rename cannot silently split the
// shared bucket in two.
const ChatCreateRoutePattern = "/api/chats/"

// Routes builds the API router. authLimiter is applied per-route to the
// register and login endpoints; forgeLimiter is a per-user budget on the
// forge-proxying endpoints (verify/projects/sync/move) so one user cannot
// hammer the upstream forge; slackDMLimiter is a tighter per-user budget on the
// two Slack-DM-triggering /me/slack endpoints; judgeLimiter is a per-user budget
// on the re-run-judge action (PRD #46), separate from chat's; hostedLimiter is a
// per-user budget on the two endpoints that churn cluster objects (PRD #58
// Decision 8) — hosted provision and worker delete; cliPollLimiter is a dedicated
// per-(path,IP) budget on POST /api/auth/cli/poll (PRD #64 M5), sized to exceed the
// server-returned poll cadence so uzi login cannot trip its own rate limit; v1Limiter is the
// dedicated per-user budget on the whole /api/v1 subtree (PRD #1908 D-B); oauthLimiter is the
// per-IP budget on the OAuth token and revoke endpoints (PRD #1910 D7), which also keys a per-client
// budget inside the handlers once the client has authenticated.
func (h *Handler) Routes(authLimiter, forgeLimiter, slackDMLimiter, chatLimiter, proposalLimiter, judgeLimiter, hostedLimiter, cliPollLimiter, boardOrderLimiter, v1Limiter, oauthLimiter *mw.Limiter) http.Handler {
	h.vaultUnlockLimiter = authLimiter
	r := chi.NewRouter()
	r.Use(chimw.Recoverer)
	r.Use(chimw.RequestID)
	// Issue #4784: every /api/modules/ response is no-store. It is at the root, not in
	// mountModuleRoutes, because chi answers 405 for a method missing from a route's
	// methodMap before any subrouter middleware runs.
	r.Use(moduleUserDataNoStore)

	r.Route("/api", func(r chi.Router) {
		r.Get("/health", h.Health)
		// unauthenticated by design — see Version's doc comment before moving this
		// line or wrapping this group in middleware.
		r.Get("/version", h.Version)
		// Instance branding (PRD #685 M1), unauthenticated by design like /version so
		// the signed-out shell can brand itself. GetBranding returns an allowlisted
		// struct (only the branding fields — Risk R1); the logo route serves cacheable
		// bytes. Keep both OUTSIDE every RequireAuth group.
		r.Get("/branding", h.GetBranding)
		r.Get("/branding/logo/{slot}", h.GetBrandingLogo)

		h.mountAuthRoutes(r, authLimiter, cliPollLimiter)
		// The OAuth authorization server's consent half (PRD #1910 M2): see mountOAuthRoutes.
		h.mountOAuthRoutes(r, authLimiter, oauthLimiter)

		// mountJudgeRoutes MUST precede mountMeRoutes: the /me/judge stats subrouter
		// (r.Route("/me/judge"), in mountJudgeRoutes) and the /me/judge consent PUT
		// (r.Put("/me/judge"), in mountMeRoutes) share the exact /me/judge node, and
		// chi's Mount installs an mALL stub there — so the Route must register BEFORE
		// the Put or it clobbers the PUT method (the two were Route-then-Put inline).
		h.mountJudgeRoutes(r, forgeLimiter)
		h.mountMeRoutes(r, authLimiter)
		h.mountModuleRoutes(r)
		h.mountSchedulesRoutes(r, forgeLimiter)
		h.mountEvalRoutes(r, forgeLimiter)
		h.mountVaultRoutes(r, authLimiter)
		h.mountSlackRoutes(r, slackDMLimiter)
		h.mountAgentRoutes(r)
		h.mountAdminRoutes(r, forgeLimiter, authLimiter)
		h.mountForgeRoutes(r, forgeLimiter)
		h.mountIssueTrackerRoutes(r, forgeLimiter)
		h.mountRepoRoutes(r, forgeLimiter, boardOrderLimiter, authLimiter)
		h.mountWorkersRoutes(r, hostedLimiter)
		// The stable external API (PRD #1907): its own auth (RequireV1Caller, Bearer
		// only) and a per-user limit; read mountV1Routes before adding anything here.
		h.mountV1Routes(r, authLimiter, v1Limiter)

		// Runs (PRD #64): the core CLI loop is RequireUser — list/get/messages/inputs,
		// /{id}/review (Decision 21), and the forge FileIssue write (PRD #365 M1). The
		// cookie-only routes left in this group are POST /{id}/rejudge and PUT
		// /{id}/wait-on-limit: rejudge MINTS a token-spending judge run and wait-on-limit is
		// a consent toggle, both excluded on the read/spend/consent line, NOT by inheritance.
		// Do NOT wrap the whole /runs group in RequireUser — that shortcut passes the trio
		// 404 and the admin checks while silently exposing those two; the inner split is the
		// point.
		r.Group(func(r chi.Router) {
			r.Use(h.requireUser())
			r.Get("/cross-checks/availability", h.CrossCheckHistoryAvailability)
			r.Get("/cross-checks", h.ListCrossCheckHistory)
		})
		r.Route("/runs", func(r chi.Router) {
			r.Group(func(r chi.Router) {
				r.Use(h.requireUser())
				// gzip-compress the run list and the message history: both are large,
				// key-repetitive JSON that compresses dramatically (a 200-row list was
				// 5.0 MB plain vs 1.4 MB gzipped, and the TUI board and web Runs list poll
				// it). gzip is transparent: the uzi CLI's Go transport and browsers both
				// auto-negotiate Accept-Encoding and transparently decompress, so no caller
				// changes.
				r.With(chimw.Compress(5)).Get("/", h.ListRuns)
				r.Get("/{id}", h.GetRun)
				r.With(chimw.Compress(5)).Get("/{id}/messages", h.ListRunMessages)
				r.Post("/{id}/inputs", h.CreateRunInput)
				// Dispatch a task run (PRD #400 Decision 6): the CLI calls this after it
				// pushes local HEAD to the run's uzi/task/<id> branch, which is what makes
				// the run claimable. RequireUser + owner-scoped in the service, mirroring
				// CreateRunInput's auth — no token spend, no forge write.
				r.Post("/{id}/dispatch", h.DispatchTaskRun)
				// Steer queue (PRD #95): the run's follow_up inputs with delivery status.
				// Owner-only (GetRunByIDForUser) — a non-owner gets 404, closing a leak
				// (follow-ups are never in run_messages); the one exception is admin run
				// debug (UZI_ADMIN_RUN_DEBUG: a live admin's admin_ro Bearer, audited).
				// RequireUser so `uzi run inputs` reads it from a CLI token.
				r.Get("/{id}/inputs", h.ListRunInputs)
				// Judge surfacing (PRD #46 M4 / Decision 21): read the review, plus the
				// active judge run for the target (PRD #119 M1) — owner-or-admin,
				// GetRunReviewPanel → GetRunForViewer-scoped, capped by the same
				// RequireUser masking as GetRun.
				r.Get("/{id}/review", h.GetRunReview)
				// Lead-config history (PRD #3244 M3): every recorded lead model/effort row of the
				// run across claim generations, for `uzi run lead-config`. Owner-or-admin via
				// GetRunForViewer (404 otherwise); read-only, no token spend, so RequireUser.
				r.Get("/{id}/lead-config", h.GetRunLeadConfigHistory)
				// Task diff-review read (PRD #400 M4a): the handoff task's structured
				// findings as JSON, for `uzi handoff review <id>`. Owner-or-admin, same
				// GetRunForViewer scoping as the review read; no forge write, no token spend.
				r.Get("/{id}/task-review", h.GetTaskReview)
				// Issue-draft (PRD #68 M2): the templated, human-editable draft for
				// filing a forge issue from one recommendation. A READ (owner-or-admin,
				// same scoping as the review read); no forge write, no token spend. The
				// file POST (PRD #68 M3; moved to RequireUser in PRD #365 M1) mounts just
				// below in this same RequireUser group.
				r.Get("/{id}/review/recommendations/{recID}/issue-draft", h.GetIssueDraft)
				// Triage a recommendation (PRD #94 Decision 5): set/clear the caller's
				// disposition. RequireUser (CLI-reachable, no token spend, no forge write) —
				// NOT the cookie-only RequireAuth path rejudge/wait-on-limit sit on. OWNER-ONLY:
				// the service resolves by strict caller-ownership, so a uza_ admin_ro token
				// (which keeps IsAdmin) is refused on another user's review, like CreateRunInput.
				r.Put("/{id}/review/recommendations/{recID}/disposition", h.SetDisposition)
				r.Delete("/{id}/review/recommendations/{recID}/disposition", h.DeleteDisposition)
				// File a forge issue from a recommendation (PRD #68 M3; PRD #365 M1): a forge
				// WRITE, now RequireUser so `uzi review file` works from a uzc_ Bearer token
				// (browser callers still carry a cookie with CSRF enforced via RequireUser's
				// presence dispatch). Behind the per-user forge limiter; owner-or-admin to read
				// the recommendation, caller-owns-repo to write, and reversible.
				r.With(forgeLimiter.PerUserMiddleware).Post("/{id}/review/recommendations/{recID}/issue", h.FileIssue)
				// Expedite / undo one queued run's manual priority override (PRD #320 D6/D7).
				// RequireUser so the M5 `uzi run expedite` CLI verb (a CLI token) can reach it —
				// NOT the cookie+CSRF RequireAuth group where wait-on-limit sits. Owner-scoped
				// (foreign run → 404) and QUEUED-ONLY (non-queued → 409); no token spend, no
				// forge write, no status touch.
				r.Patch("/{id}/priority", h.SetRunPriority)
				// Manually resume ONE run held in pool_wait (PRD #754 M5), for when the
				// owner does not want to wait for the reactive sweeper to notice a token
				// pooled. RequireUser so the `uzi run resume-now` CLI verb (a uzc_ Bearer)
				// can reach it — NOT the cookie+CSRF RequireAuth group. Owner-scoped
				// (foreign run → 404) and POOL_WAIT-ONLY (non-held → 409); it only flips the
				// hold to queued, so no token spend and no forge write.
				r.Post("/{id}/resume-now", h.ResumeRunNow)
				// Per-run Anthropic credential switch (PRD #1247 M4, D4/D12): `uzi run
				// set-token` re-points which token a queued or parked run spends, promoting a
				// parked run to queued at once. RequireUser so the uzc_ CLI Bearer reaches it —
				// NOT the cookie+CSRF RequireAuth group; a router-level auth test pins the
				// mount. Owner-scoped in the service (foreign run → 404); a held/claimed/terminal
				// run is a 409 (the held-state switch protocol is M5). D6 warnings ride the 200.
				r.Post("/{id}/credential", h.SetRunCredential)
				// Owner completion decision (PRD #1226 M5, D7 + #1227 M1): continue, partial
				// (reduce scope) or accept (accept unmet criteria) a completion-blocked run,
				// valid in BOTH the live awaiting_input completion-question window and the paused
				// hold. RequireUser so the `uzi run decide` CLI verb (a uzc_ Bearer) reaches it —
				// NOT the cookie+CSRF RequireAuth group. ALL three decisions are OWNER-SCOPED (a
				// foreign caller — including a read-only admin_ro uza_ Bearer, which keeps
				// IsAdmin=true through RequireUser — gets 404), so this Bearer-reachable WRITE
				// preserves the read-only-ceiling invariant: no admin_ro token can reduce/accept
				// scope on another user's run. Completion-blocked-only (a run in neither state →
				// 409); it resumes the run (paused → queued) or delivers the decision to the live
				// worker, spending no forge and minting nothing.
				r.Post("/{id}/completion/decision", h.ContinueCompletionDecision)
				// Per-run MR-rework override (PRD #841 M2, Decision D3). RequireUser — NOT the
				// cookie-only RequireAuth group where wait-on-limit sits — because this is a
				// pure preference toggle with no resource-consent dimension (parking a run
				// holds a lock + worker disk; toggling auto-rework spends nothing and holds
				// nothing), and the M3 `uzi run mr-rework` CLI verb needs Bearer access.
				// Owner-scoped in SQL (foreign run → 404); no status guard (D2). Guarded
				// against a cookie-only mis-mount by a router-level auth test.
				r.Put("/{id}/mr-rework", h.SetRunMrReworkEnabled)
				// Issue #4617: the per-run CI-autofix override (tri-state). RequireUser so a uzc_
				// Bearer reaches it; owner-scoped in SQL, no limiter (no forge read).
				r.Put("/{id}/ci-autofix", h.SetRunCIAutofixEnabled)
				// On-demand MR rework past the automatic cap (PRD #1202). RequireUser (NOT the
				// cookie-only RequireAuth group) so the `uzi run rework` CLI verb reaches it
				// from a uzc_ Bearer, mirroring the mr-rework toggle above; behind the per-user
				// forge limiter because the endpoint reads the MR's review comments off the
				// forge on every call, exactly as the manual Fix CI button does. Owner-scoped
				// in SQL (foreign run → 404).
				r.With(forgeLimiter.PerUserMiddleware).Post("/{id}/rework", h.StartRunRework)
				// Durable recovery archive — owner side (PRD #1296 M2, D6/D7). RequireUser
				// (browser cookie OR uzc_/uza_ Bearer) so both the web run page and the CLI
				// reach it. Each handler resolves ownership through h.wsvc.GetRun (owner-only,
				// admin refused, except the audited admin run debug read on the list route)
				// exactly like ListRunInputs — NOT GetRunForViewer — then the recovery
				// service's own owner-scoped queries. Download streams decrypted bytes
				// with private/no-store/nosniff + a server-generated filename and no redirect.
				r.Get("/{id}/archives", h.ListRecoveryArchives)
				// Source log of a profile-bound research run (PRD #1906 M3). Same RequireUser
				// group and the same strict GetRun owner-or-404 gate as the archives above, so
				// `uzi run fetches` reaches it from a uzc_ Bearer and an admin is refused
				// unless the admin run debug predicate holds (admin_ro Bearer, flag on).
				r.Get("/{id}/fetches", h.ListRunFetches)
				r.Get("/{id}/archives/{captureID}/download", h.DownloadRecoveryArchive)
				r.Delete("/{id}/archives/{captureID}", h.DiscardRecoveryArchive)
				// Fresh resume (issue #4628): preview and start an owner's resume of a held run on a
				// separate persistent hosted worker from durable evidence. Same RequireUser group and
				// strict owner-or-404 gate as the archive routes above (admin refused), so the CLI
				// (uzc_ Bearer) and the web reach it. UZI_FRESH_RESUME off: the preview says disabled
				// and the start is a 409 disabled; neither writes.
				// Both call the forge (the selection's prerequisite proofs), so they sit behind the
				// same per-user forge limiter as /{id}/rework.
				r.With(forgeLimiter.PerUserMiddleware).Get("/{id}/fresh-resume", h.PreviewFreshResume)
				r.With(forgeLimiter.PerUserMiddleware).Post("/{id}/fresh-resume", h.StartFreshResume)
				// Exact owner custody-hold DISCARD (PRD #1349 M5, D7). Same RequireUser /runs
				// group and same strict GetRun owner-or-404 gate as the archive DELETE above, so
				// both the web dialog and the `uzi run discard` CLI (uzc_/uza_ Bearer) reach it;
				// admin refused. The mutating ?confirm=discard gate is validated in the handler
				// BEFORE any SQL. This disposes a HELD SOURCE (custody), distinct from the
				// archive-artifact DELETE above.
				r.Delete("/{id}/recovery-holds/{holdID}", h.DiscardRecoveryHold)
				// Held-work publication — owner side (issue #2545): the forge refs a failed run's
				// work was published to, and an early expiry of the acknowledged ones. Same
				// RequireUser group and strict GetRun owner-or-404 gate as the hold discard above, so
				// `uzi run held` reaches both from a uzc_ Bearer and a worker token is refused. The
				// list is owner-or-404 plus the audited admin_ro debug read of a foreign run
				// (adminRunDebugForeignRun); the expiry stays strictly owner-only. The expiry
				// deletes nothing: it makes the rows due, and the held_publication sweeper
				// pass deletes the refs. Not gated by UZI_HELD_PUBLICATION (cleanup never is).
				r.Get("/{id}/held-publications", h.ListRunHeldPublications)
				r.Post("/{id}/held-publications/expire", h.ExpireRunHeldPublications)
			})
			r.Group(func(r chi.Router) {
				r.Use(h.requireAuth())
				// Re-run judge (Decision 8/21): enqueue a fresh judge for a terminal run —
				// cookie-only, since it mints a token-spending run. Owner-only spend
				// (service-enforced, audit H3); behind a DEDICATED per-user judge spend
				// limiter (separate budget from chat).
				r.With(judgeLimiter.PerUserMiddleware).Post("/{id}/rejudge", h.RerunJudge)
				// Per-run usage-limit opt-in (PRD #35 Decision 7, the surface the user chose
				// over a start-run modal). Cookie-only, matching /me/wait-on-limit: the same
				// consent, at a finer grain. Owner-scoped in SQL, spends nothing, mints
				// nothing, and never touches the run's status.
				r.Put("/{id}/wait-on-limit", h.SetRunWaitOnLimit)
			})
		})

		// The run live channel (PRD #112 M1): a WebSocket subscribed to ONE run's
		// events. It is a SIBLING group carrying the same guard as the run READS above
		// — not inside r.Route("/runs"), which it cannot be, since the path is
		// /api/ws — and deliberately not below in the cookie-only tail, because it IS
		// a read: every frame it carries was already persisted and is
		// re-readable over GET /{id}/messages, and its per-run authz is the same
		// GetRunForViewer. RequireUser (session OR uzc_/uza_) so a headless CLI/TUI can
		// subscribe; a GET upgrade, so the cookie path passes CSRF exactly as it did
		// under RequireAuth and is byte-identical after the move. Origin validation +
		// per-run authz are enforced in ServeWS — read its docstring for why the one
		// unchanged same-origin rule covers both credential paths.
		r.Group(func(r chi.Router) {
			r.Use(h.requireUser())
			r.Get("/ws", h.ServeWS)
		})

		// Owner recovery custody holds — owner-wide list + aggregate (PRD #1349 M5, D7).
		// RequireUser (session cookie OR uzc_/uza_ Bearer) so the web board/Workers surface
		// and the `uzi run recovery` CLI both reach it, mirroring how the owner archive routes
		// gate ownership. Owner-scoped in SQL by the caller's user id; an optional ?user= or
		// ?run= names another owner or one run, served to other owners only under the admin
		// run debug predicate (the exact-hold DISCARD is the DELETE under /runs above).
		r.Group(func(r chi.Router) {
			r.Use(h.requireUser())
			r.Get("/recovery/holds", h.ListRecoveryHolds)
		})

		h.mountChatRoutes(r, chatLimiter, forgeLimiter)
		h.mountAnalyticsRoutes(r)

		h.mountWorkerRoutes(r, proposalLimiter)
		h.mountHoldoutWorkerRoutes(r)
		h.mountControllerRoutes(r)
		h.mountFetcherRoutes(r)
	})

	return r
}

// WorkerRoutes is the SUBSET router served on the TLS listener (PRD #58 M3).
//
// The TLS listener exists for exactly two callers — hosted worker pods and the
// controller — and it is NOT the same surface as the plain listener. Serving the
// full router there puts /api/auth/* and /api/admin/* inside a hosted worker's
// reach, and a hosted worker is a semi-hostile position BY DESIGN: it runs the
// agent SDK against a user's cloned repo, which is the whole reason
// agent/src/guardrails.ts exists. "It can reach the login endpoint but the limiter
// holds" is a strictly worse resting place than "it cannot reach the login
// endpoint", so the routes are simply not mounted here.
//
// This is layer (a) of two. Layer (b) is stripXFF in cmd/server, and BOTH are
// wanted: this codebase's guardrails are explicitly layered, and no layer may be
// weakened on the theory another covers it.
//
// IT SHARES THE LIMITER INSTANCES, and that is load-bearing. The callers pass the
// SAME *mw.Limiter pointers Routes got, so the buckets are one set of buckets — a
// second Limiter would give :8443 its own budget and silently double the per-worker
// cap. That is why the mounts below are functions called by both routers rather
// than a second Routes(): there is exactly one registration site per route, so the
// two can never drift into two different surfaces.
func (h *Handler) WorkerRoutes(proposalLimiter *mw.Limiter) http.Handler {
	r := chi.NewRouter()
	r.Use(chimw.Recoverer)
	r.Use(chimw.RequestID)

	r.Route("/api", func(r chi.Router) {
		h.mountWorkerRoutes(r, proposalLimiter)
		h.mountHoldoutWorkerRoutes(r)
		h.mountControllerRoutes(r)
		h.mountFetcherRoutes(r)
	})

	return r
}

// mountWorkerRoutes registers the worker protocol. Called by BOTH routers — never
// inline — so the plain and TLS listeners cannot drift apart.
//
// Worker protocol (PRD #4): outbound-only workers, authenticated by a Bearer join
// token (sha256 lookup), not a session cookie. No CSRF step — the credential is a
// held bearer secret, not an ambient cookie.
func (h *Handler) mountWorkerRoutes(r chi.Router, proposalLimiter *mw.Limiter) {
	h.heldListLimiter = proposalLimiter
	// RecoveryService may already have initialized the shared instance for polling.
	if h.recoverySvc != nil {
		h.recoverySvc.SetHeldListAllow(heldListAllowFor(proposalLimiter))
		h.recoverySvc.SetPrerequisiteFinalAllow(prerequisiteFinalAllowFor(proposalLimiter))
	}
	r.Route("/worker", func(r chi.Router) {
		r.Use(mw.RequireWorker(h.q))
		// PRD #1906 M5 (D-D): an isolated-lane worker reaches only the lifecycle routes its
		// research runner needs (laneWorkerAllowlist); every other route here, a new one
		// included, answers it 403. Ordinary workers pass through untouched.
		r.Use(laneWorkerRouteGuard)
		r.Use(h.workerEvalGradeRouteGuard)
		r.Post("/register", h.WorkerRegister)
		r.Post("/heartbeat", h.WorkerHeartbeat)
		// PRD #4208 M1: the volume inventory a preparing worker takes before scale-down, and its
		// last exclusion report. Identity is the bearer worker; neither is lane-allowlisted.
		r.Post("/hibernation/inventory", h.WorkerHibernationInventory)
		r.Post("/hibernation/exclusion-final", h.WorkerHibernationExclusionFinal)
		r.Post("/runs/claim", h.WorkerClaim)
		r.Post("/runs/{id}/messages", h.WorkerRunMessages)
		// Issue #2014: per-message usage for the estimated tail of an interrupted Claude session.
		// NOT lane-allowlisted: an isolated-lane run is not a Claude run-lane flight that posts it.
		r.Post("/runs/{id}/usage", h.WorkerRunUsage)
		r.Post("/runs/{id}/state", h.WorkerRunState)
		// Issue #4201: the in-place Claude credential switch apply. The response carries the
		// plaintext token, the service resolves and decrypts a credential per call, and the worker
		// retries on a lost response, so it rides the per-worker limiter.
		r.With(proposalLimiter.PerWorkerMiddleware).Post("/runs/{id}/credential-switch/apply", h.WorkerCredentialSwitchApply)
		r.With(proposalLimiter.PerWorkerMiddleware).Post("/runs/{id}/credential-switch/codex/preflight", h.WorkerCodexSwitchPreflight)
		// Bounded local lifecycle outcome, like /state and memory outcomes: no rate
		// limiter or upstream I/O. Strict 17 KiB decoding and worker/run fences apply.
		r.Post("/runs/{id}/policy-hold", h.WorkerRunPolicyHold)
		// Per-generation verification record for the required policy recovery head (#3607 M2a):
		// bounded 1 KiB local lifecycle write under the worker and run locks, no upstream I/O.
		r.Post("/runs/{id}/policy-recovery-verified", h.WorkerRunPolicyRecoveryVerified)
		r.Post("/runs/{id}/forge-clone-success", h.WorkerForgeCloneSuccess)
		// Bound intent body-decoding and enrollment writes per worker, like the semantic candidate.
		r.With(proposalLimiter.PerWorkerMiddleware, h.refuseEvalTrialRuns).Post("/runs/{id}/publication-intent", h.WorkerPublicationIntent)
		r.With(h.refuseEvalTrialRuns).Post("/runs/{id}/memory/reserve", h.WorkerMemoryReserve)
		r.With(h.refuseEvalTrialRuns).Post("/runs/{id}/memory/outcome", h.WorkerMemoryOutcome)
		// The receipt decodes up to 512 KiB of worker-supplied JSON, so it rides the per-worker limiter.
		r.With(proposalLimiter.PerWorkerMiddleware, h.refuseEvalTrialRuns).Post("/runs/{id}/memory/settlement", h.WorkerMemoryParkSettlement)
		// Bound semantic body-decoding work per worker, including while production enrollment is off.
		r.With(proposalLimiter.PerWorkerMiddleware).Post("/runs/{id}/semantic/candidate", h.WorkerSemanticCandidate)
		// PRD #1230 D5: each call reads the run's issue from the forge (best effort), so it rides
		// the per-worker limiter like the other forge-touching worker writes. The service
		// pre-checks ownership, generation and enrolment before that read.
		r.With(proposalLimiter.PerWorkerMiddleware, h.refuseEvalTrialRuns).Post("/runs/{id}/semantic/observation", h.WorkerSemanticObservation)
		r.Get("/runs/{id}/semantic/coverage", h.WorkerSemanticCoverageStatus)
		r.With(proposalLimiter.PerWorkerMiddleware).Post("/runs/{id}/semantic/coverage/reserve", h.WorkerSemanticCoverageReserve)
		r.With(proposalLimiter.PerWorkerMiddleware).Post("/runs/{id}/semantic/coverage/settle", h.WorkerSemanticCoverageSettle)
		r.With(proposalLimiter.PerWorkerMiddleware).Post("/runs/{id}/semantic/coverage/publish", h.WorkerSemanticCoveragePublish)
		r.Post("/runs/{id}/cross-checks", h.WorkerSubmitPlanCrossCheck)
		r.Get("/runs/{id}/cross-checks/code/latest", h.WorkerCodeCrossCheckStatus)
		r.Post("/runs/{id}/cross-checks/code/dispositions", h.WorkerCodeCrossCheckDispositions)
		r.Get("/runs/{id}/cross-checks/plan/latest", h.WorkerLatestPlanCrossCheck)
		r.Get("/runs/{id}/cross-checks/plan/{round}", h.WorkerPlanCrossCheckStatus)
		r.Post("/runs/{id}/cross-check-verdict", h.WorkerCrossCheckVerdict)
		r.Get("/runs/{id}/inputs", h.WorkerRunInputs)
		// Issue #5142: the eval trial's raised wall deadline (read) and the worker's armed/refused
		// acknowledgement (write). Not lane-allowlisted: only the eval trial of a held claim answers.
		r.Get("/runs/{id}/eval-wall", h.WorkerRunEvalWallGet)
		r.Post("/runs/{id}/eval-wall", h.WorkerRunEvalWallAck)
		r.Post("/runs/{id}/inputs/ack", h.WorkerRunInputsAck)
		r.Post("/runs/{id}/inputs/applied", h.WorkerRunInputsApplied)
		// Not lane-allowlisted: an isolated-lane run never includes follow-ups.
		r.Post("/runs/{id}/inputs/included", h.WorkerRunInputsIncluded)
		// Issue #1604: settles approve_plan rows the worker discarded as stale, so they leave
		// the replay list without counting as approval (disposition 'superseded').
		r.Post("/runs/{id}/inputs/discarded", h.WorkerRunInputsDiscarded)
		// Issue #1660: the run's already-consumed follow-ups, READ ONLY, run-scoped via
		// GetRunOwnedByWorker. The worker rehydrates its operator constraints from it on
		// every claim so a follow-up survives into the subagents of a later claim.
		r.Get("/runs/{id}/follow-ups", h.WorkerRunFollowUps)

		// Completion interlock (PRD #1226 M2): the permit-issue and same-lead attempt
		// endpoints. Both inherit RequireWorker, derive (run, owner) from the OWNED run
		// inside the service, and recompute the structural predicates server-side — a worker
		// never asserts "milestones done". Fed from this one mount into both listeners.
		r.Post("/runs/{id}/completion/permit", h.WorkerRunCompletionPermit)
		r.Post("/runs/{id}/completion/attempt", h.WorkerRunCompletionAttempt)
		// PRD #1226 M4 (D6): the dedicated completion-HOLD transition. The worker parks an
		// interlocked run it cannot complete (running/awaiting_input -> paused); the returned
		// status is the park-order ack (paused = clean up, anything else = retain live).
		r.Post("/runs/{id}/completion/hold", h.WorkerRunCompletionHold)
		// PRD #1497 M1 (D4/D15): the wall-clock PARK transition. The worker reports it dropped its
		// turn at the deadline and captured the tree; the service parks the run (running -> paused,
		// hold_reason='budget_exhausted') via the fenced SetRunWallPark, whose sole authority is the
		// three-term deadline. paused = parked (clean up), anything else = the owner extended in the
		// window, restart the turn. Mirrors the completion/hold ack contract.
		r.Post("/runs/{id}/wall-park", h.WorkerRunWallPark)
		r.Post("/runs/{id}/iteration-park", h.WorkerRunIterationPark)
		r.Post("/runs/{id}/pause", h.WorkerRunPause)
		// issue #3194: the --require-base base-attestation HOLD. The worker's preflight guard found
		// retained work no checkpoint attests; the service parks its own live claim (running ->
		// paused, hold_reason='base_attestation_missing') before the agent ever runs.
		r.Post("/runs/{id}/base-attestation-hold", h.WorkerRunBaseAttestationHold)
		// PRD #3252 m4: the Claude phase-switch HOLD. The worker could not bind the next plan/implement
		// phase to a supported model configuration; the service parks its own live claim (running |
		// awaiting_approval -> paused, hold_reason='phase_switch_unavailable'). A job run never holds.
		r.With(h.refuseJobRuns).Post("/runs/{id}/phase-switch-hold", h.WorkerRunPhaseSwitchHold)
		r.Post("/runs/{id}/repo-agent-source-hold", h.WorkerRunRepoAgentSourceHold)

		// Ownership/terminality probe (#559): worker-authenticated, run-scoped,
		// READ ONLY. The interactive park-SKIP path polls it to detect a mid-turn
		// reclaim (404) or terminal transition early — restoring the ACK the
		// skipped awaiting_followup park report used to give. Reuses
		// GetRunOwnedByWorker; no new query.
		r.Get("/runs/{id}/ownership", h.WorkerRunOwnership)

		// Message-gaps read (PRD #1391 Run B M3c): worker-authenticated, run-scoped, READ ONLY.
		// Returns the MISSING message-seq ranges in [1..through] as keyset-paginated {first,last}
		// pairs so a fence-blocked worker can fill the holes before re-reporting terminal. The gaps
		// query atomically fences on the exact worker + unreleased claim generation — a stale worker
		// or released/superseded generation gets 404, never a view of a newer flight's gaps.
		r.Get("/runs/{id}/message-gaps", h.WorkerRunMessageGaps)

		// Orphan-classification read (issue #1319): worker-authenticated, READ ONLY.
		// {id} = the CLAIMANT run the worker holds (authz anchor + current repo);
		// ?owner = the orphan owner run id. Scoped to the worker's OWNER (user) +
		// the claimant's repo, NOT worker_id, so a terminal owner that moved workers
		// is still found (Gap 2). Distinct query from GetRunOwnedByWorker.
		r.Get("/runs/{id}/orphan-classification", h.WorkerRunOrphanClassification)

		// Checkpoint publish (PRD #122 M8): the worker POSTs a raw delta packfile +
		// tip OID; the api derives repo/branch/PAT from the run row and pushes it
		// NON-FORCED to refs/uzi-checkpoints/<checkpoint-key>. Inherits RequireWorker; feeds
		// BOTH the plain and TLS listeners from this one mount.
		//
		// Concurrency (issue #4910): there is no request limiter on this route (the route-table
		// test pins it as noLimiter), but WorkerRunPublish admits ONE live upload at a time per
		// api process, through workersvc.Service.AcquireLivePublishSlot. A request that finds the
		// slot taken after its short wait (3 s by default) has its body drained and is answered
		// with a benign 200 {"published": false, "ref": "", "skipped": "busy"}, not queued. The
		// held-publication and terminal-preservation routes below draw on their own pool of
		// four slots. The cap is process-wide and ignores who owns the run, so how the one live
		// slot is shared between runs is a fairness question, tracked as issue #3892. The cost of
		// one admitted request stays bounded at the source: pushbroker's cumulative
		// inflation-work cap and per-publish wall-clock timeout (the old PRD#122 M8 hardening).
		r.With(h.refuseJobRuns, h.refuseEvalTrialRuns).Post("/runs/{id}/publish", h.WorkerRunPublish)

		// Held-work publication, step A (issue #2545): the worker of a FAILED run uploads one pack
		// and the api creates refs/uzi-held/<run-id>/<generation> with the stored credential. It
		// extends its own read/write deadlines (worker_held_publication.go); the body is capped
		// at maxPackBytes. Eligibility is checked before the body is read.
		r.With(h.refuseJobRuns, h.refuseEvalTrialHeldPublication).Post("/runs/{id}/held-publication", h.WorkerRunHeldPublication)
		r.With(h.refuseJobRuns, h.refuseEvalTrialRuns).Post("/runs/{id}/publication-context", h.WorkerRunPublicationContext)

		// Terminal preservation (issue #4007): the worker of a terminal run publishes its final work
		// to refs/uzi-terminal/<run-id>. Same deadlines, slot pool and pack cap as the route above;
		// the route refuses unsupported, with no write, for a worker without
		// recovery_terminal_preservation_v1.
		r.With(h.refuseJobRuns, h.refuseEvalTrialTerminalPreservation).Post("/runs/{id}/terminal-preservation", h.WorkerRunTerminalPreservation)

		// Run environment redact maintenance (PRD #4416 M2): the secret versions a run was ever
		// delivered, opened for its owner, so the worker that holds or last held the run can mask
		// its output. The answer carries plaintext secrets and is never cacheable.
		r.With(h.refuseJobRuns).Get("/runs/{id}/run-env-redact", h.WorkerRunEnvRedact)

		// Agent memory (PRD #90): the worker's save_memory tool POSTs one bounded
		// entry; the read half lists the run's (user, repo) memory the worker fences
		// into the lead's prompt at claim time. Both derive (user_id, repo_id) from
		// the run claim inside the service — never from the request body.
		r.With(h.refuseJobRuns, h.refuseEvalTrialRuns).Post("/runs/{id}/memory", h.WorkerSaveMemory)
		r.With(h.refuseJobRuns, h.refuseEvalTrialRuns).Get("/runs/{id}/memory", h.WorkerListMemory)

		// Run decisions memo (issue #2083): the lead saves one bounded memo per run, fenced on the
		// claim generation; a resumed mr_rework run reads the prior completed run's memo on its MR
		// lineage. Both are gated by the decisions_memo_enabled admin setting, failing closed.
		r.With(h.refuseJobRuns, h.refuseEvalTrialRuns).Post("/runs/{id}/decisions-memo", h.WorkerSaveDecisionsMemo)
		r.With(h.refuseJobRuns, h.refuseEvalTrialRuns).Get("/runs/{id}/decisions-memo", h.WorkerGetDecisionsMemo)

		// Lead-config record (PRD #3244): the worker reports what its lead agent was configured
		// to use and what the runtime reported, one claim-fenced row per report.
		r.With(h.refuseJobRuns).Post("/runs/{id}/lead-config", h.WorkerRecordLeadConfig)

		// Codex catalog default (issue #3251): the claim holder reports the Codex catalog's default
		// reasoning effort for the credential revision the claim released, one claim-fenced,
		// context-checked row per report.
		r.With(h.refuseJobRuns).Post("/runs/{id}/codex-catalog-default", h.WorkerRecordCodexCatalogDefault)
		r.With(interruptedCallsDeadline, h.refuseJobRuns).Get("/runs/{id}/interrupted-calls", h.WorkerInterruptedCalls)

		// Forge read surface (PRD #158 M1): worker-authenticated, run-scoped, READ
		// ONLY. Every route derives the (repo, connection, project id) from the OWNED
		// run — never from the request — builds a driver, and returns a coordinate-free
		// DTO (no WebURL, no forge project id/base url/token; driver errors are mapped
		// to fixed generic messages so the SDK's embedded URL never reaches the agent).
		r.With(h.refuseJobRuns, h.refuseEvalTrialRuns).Get("/runs/{id}/forge/issues/{iid}", h.WorkerForgeGetIssue)
		r.With(h.refuseJobRuns, h.refuseEvalTrialRuns).Get("/runs/{id}/forge/issues", h.WorkerForgeListIssues)
		r.With(h.refuseJobRuns, h.refuseEvalTrialRuns).Get("/runs/{id}/forge/issues/{iid}/label-events", h.WorkerForgeListIssueLabelEvents)
		r.With(h.refuseJobRuns, h.refuseEvalTrialRuns).Get("/runs/{id}/forge/merge-requests/{iid}", h.WorkerForgeGetMergeRequest)
		r.With(h.refuseJobRuns, h.refuseEvalTrialRuns).Get("/runs/{id}/forge/pipelines/{pipeline_id}/jobs", h.WorkerForgePipelineJobs)
		r.With(h.refuseJobRuns, h.refuseEvalTrialRuns).Get("/runs/{id}/forge/latest-pipeline", h.WorkerForgeLatestPipeline)

		// Forge WRITE surface (PRD #700 M4): the mr_rework run's write-back — reply in
		// and resolve the MR review threads it addressed. The only worker-mediated forge
		// WRITES besides git push + MR create + label. Each derives the mr_iid from the
		// OWNED run and enforces the Decision-11 scope check server-side (the reply/
		// resolve id must belong to a thread in THIS run's review snapshot), so an
		// injected "resolve all open threads" is a no-op. Neither touches `main`.
		r.With(h.refuseJobRuns, h.refuseEvalTrialRuns).Post("/runs/{id}/forge/mr-threads/reply", h.WorkerForgeReplyMRThread)
		r.With(h.refuseJobRuns, h.refuseEvalTrialRuns).Post("/runs/{id}/forge/mr-threads/resolve", h.WorkerForgeResolveMRThread)

		// Codex credential bridge (PRD #1171 M1), ships DARK. Bearer-only, run-scoped
		// worker→API routes over the M1 coordinated-refresh service half. release re-fetches
		// the run's committed access token; refresh runs the coordinated subscription
		// rotation. The path {id} is the SOLE run identity — strict request bodies carry only
		// capability/operation_id/observed_generation and reject any body-supplied run/user/
		// secret/account/token field; every response is Cache-Control: no-store. An ordinary
		// Claude run never has a Codex binding, so these fail closed for it (not codex-bound).
		r.Post("/runs/{id}/codex/release", h.WorkerCodexRelease)
		r.Post("/runs/{id}/codex/refresh", h.WorkerCodexRefresh)
		r.Post("/runs/{id}/codex/admission-signal", h.WorkerCodexAdmissionSignal)
		r.Post("/runs/{id}/codex/operation-admission", h.WorkerCodexOperationAdmission)

		// Run judge (PRD #46 M3): a judge run reads the run it reviews and posts a
		// verdict. Both are judge-run-scoped (the worker must own the active judge
		// run reviewing {id}); {id} is the TARGET run, not the judge run.
		//
		// PRD #1908: trace, review and task-review are refused (403 not_for_job) when the
		// REVIEWED run {id} is a job (refuseJobReviewTargets), not when the run the worker holds
		// is. The publish, memory and forge routes above are refused when the run the worker
		// holds is a job (refuseJobRuns).
		r.With(h.refuseJobReviewTargets, h.refuseEvalTrialTargets).Get("/runs/{id}/trace", h.WorkerRunTrace)
		r.With(h.refuseJobReviewTargets, h.refuseEvalTrialTargets).Post("/runs/{id}/review", h.WorkerRunReview)

		// Task diff-review (PRD #400 M4a): a review run (a task carrying
		// review_target_run_id) posts its structured findings for the reviewed task.
		// Review-run-scoped (the worker must own the active review run reviewing {id});
		// {id} is the TARGET run, not the review run.
		r.With(h.refuseJobReviewTargets, h.refuseEvalTrialTargets).Post("/runs/{id}/task-review", h.WorkerTaskReview)

		// Job result ingest (PRD #1908): a kind='job' run posts its structured result (report +
		// findings) before it reports `completed`. Fenced on the worker holding the run and the
		// body's claim_generation; job runs only (any other kind is 403 not_for_job). Idempotent:
		// one transaction upserts the result and replaces the run's findings. On the isolated-lane
		// allowlist (laneWorkerAllowlist): a profile-bound job (PRD #1976) posts its result from a
		// lane worker, still fenced to job runs by the handler.
		r.Post("/runs/{id}/job-result", h.WorkerJobResult)
		r.Post("/runs/{id}/eval-artifact", h.evalArtifact.serveHTTP)
		r.Get("/runs/{id}/eval-grade-input", h.workerEvalGradeInput)
		r.Post("/runs/{id}/eval-grade-result", h.workerEvalGradeResult)

		// Job input download (PRD #1909 D8): the worker pulls each attached input file named in
		// its claim. Fenced on the worker holding the run, the claim generation (query param) and
		// the file being an attached input of THIS run. On the isolated-lane allowlist
		// (laneWorkerAllowlist) for a profile-bound job (PRD #1976); the handler still fences it to
		// job runs.
		r.Get("/runs/{id}/files/{fileID}", h.WorkerJobInputFile)

		// Job output upload (PRD #1909 D4, M4): the worker stores the files it kept before it
		// posts the result (the report and the findings JSON are the server's, stored from the
		// result). Raw body + X-Uzi-Job-File metadata header; fenced exactly like the job-result
		// route, BEFORE the body is read. Also on the isolated-lane allowlist, for the same reason as
		// the download above.
		r.Post("/runs/{id}/files", h.WorkerJobOutputFile)

		// Chat-agent read surface (PRD #39 M3, Decision 7): the chat agent
		// investigates its OWNER'S runs. Every query is scoped to the worker's
		// user_id (a foreign run id is 404), never a bare run_id lookup.
		r.Get("/chat/runs", h.WorkerChatListRuns)
		r.With(h.refuseEvalTrialTargets).Get("/chat/runs/{id}", h.WorkerChatGetRun)
		r.With(h.refuseEvalTrialTargets).Get("/chat/runs/{id}/messages", h.WorkerChatRunMessages)
		// propose_issue (Decision 8): persists a PENDING proposal (never a forge
		// write). The per-worker proposal limiter caps mass-creation across a
		// user's chats; the per-run pending cap is the other half.
		r.With(proposalLimiter.PerWorkerMiddleware).Post("/runs/{id}/proposals", h.WorkerCreateProposal)
		// Incidental findings capture (PRD #333 M2, D2): the run-lane
		// report_incidental_issue tool records one off-task bug. Like proposals it is a
		// worker→api write that NEVER touches the forge (filing is human-gated), so it
		// reuses the per-worker proposal limiter to bound mass-creation; the per-run
		// MaxFindingsPerRun cap is the other half.
		r.With(proposalLimiter.PerWorkerMiddleware).Post("/runs/{id}/findings", h.WorkerCreateFinding)
		// Plain-English run summaries (PRD #362 M1): the run-lane executor posts the
		// intent summary (idempotent-on-set) and the plan summary + deltas (stale-write
		// guarded) back to the api, which persists them and emits a live-update WS frame.
		// Both are worker→api writes scoped to the worker's own run; advisory, never a
		// control (the generator is tool-less, the text renders inert).
		r.Post("/runs/{id}/summary/intent", h.WorkerSetIntentSummary)
		r.Post("/runs/{id}/summary/plan", h.WorkerSetPlanSummary)
		// Plain-English PR descriptions (PRD #1798 D9): stage the RAW fields (the api sanitizes
		// them and returns the only publishable text), bind the version to the PR, look up a
		// region hash read from the forge, and acknowledge the forge write (compare-and-swap on
		// lock_version, with lost-ack recovery). Each is fenced on the run's live
		// claim_generation and scoped to this worker's run; none touches the forge. Stage is the
		// one that creates rows, so like /proposals and /findings it rides the per-worker
		// proposal limiter; the per-run pending-version cap (409 too_many_versions) is the other
		// half. Bind, lookup and ack create no rows and are bounded by the run's own versions.
		r.With(proposalLimiter.PerWorkerMiddleware, h.refuseEvalTrialRuns).Post("/runs/{id}/pr-description/stage", h.WorkerStagePrDescription)
		r.With(h.refuseEvalTrialRuns).Post("/runs/{id}/pr-description/bind", h.WorkerBindPrDescription)
		r.With(h.refuseEvalTrialRuns).Post("/runs/{id}/pr-description/lookup", h.WorkerLookupPrDescription)
		r.With(h.refuseEvalTrialRuns).Post("/runs/{id}/pr-description/ack", h.WorkerAckPrDescription)

		// Durable recovery archive — worker side (PRD #1296 M2, D2/D4). Bearer-only
		// (RequireWorker), authorized by the caller's worker identity against the
		// capture's/hold's immutable original_worker_id and an OPEN hold, so a
		// different/later worker cannot adopt authority and a terminated run is still
		// serviceable (post-terminal recovery). None mutates run state. The upload is ONE
		// streaming octet-stream request the API splits into AAD-sealed chunks and commits
		// with the ready transition in one transaction; a retry starts from zero under the
		// same capture id. The two static paths (reserve/release) are registered before the
		// {captureID} wildcard so chi routes them by their static segment.
		r.Post("/terminal-rejections", h.WorkerTerminalRejections)
		r.Get("/runs/{id}/terminal-rejection-custody", h.WorkerTerminalRejectionCustody)
		r.Post("/runs/{id}/archives/reserve", h.WorkerRecoveryReserve)
		r.Post("/runs/{id}/archives/release", h.WorkerRecoveryRelease)
		r.Post("/runs/{id}/archives/{captureID}/reconcile", h.WorkerRecoveryReconcile)
		// Issue #2625: a completed run's archive may expire early on the api's own forge proof that
		// every retained object is already on the published branch. The worker supplies the inventory
		// claim only. Each call that passes the local checks spends the OWNER's forge quota (a
		// summary, a branch head and one compare per distinct commit), so it rides the per-worker
		// proposal limiter in its own route bucket, and a refused claim is memoized for an hour.
		r.With(proposalLimiter.PerWorkerMiddleware, h.refuseEvalTrialArchiveRedundancy).Post("/runs/{id}/archives/{captureID}/redundancy", h.WorkerRecoveryArchiveRedundancy)
		r.Post("/runs/{id}/archives/{captureID}/upload", h.WorkerRecoveryUpload)
		r.Get("/runs/{id}/archives/{captureID}", h.WorkerRecoveryStatus)
		// Issue #4628: the fresh resume destination's routes. They ignore the UZI_FRESH_RESUME gate;
		// all but state are fenced on the calling worker, its claim generation and a claimed transfer.
		r.With(proposalLimiter.PerWorkerMiddleware).Get("/runs/{id}/fresh-resume/{frid}/bundle", h.WorkerFreshResumeBundle)
		r.Post("/runs/{id}/fresh-resume/{frid}/abandon", h.WorkerFreshResumeAbandon)
		r.Post("/runs/{id}/fresh-resume/{frid}/seeded", h.WorkerFreshResumeSeeded)
		r.Get("/runs/{id}/fresh-resume/{frid}/state", h.WorkerFreshResumeState)
		// PRD #1349 M1: the post-clone generation-exact hold inventory for this worker's run.
		r.Get("/runs/{id}/recovery-holds", h.WorkerListRecoveryHolds)
		// Issue #1582 M1: settle ONE older-generation hold on a completed run by the api's own
		// forge ancestry proof. The worker supplies candidate SHAs only (strict decode). Each
		// call that reaches the proof spends the OWNER's forge quota (one branch-head read plus
		// up to three compares, six on Forgejo, which makes two calls per candidate, asking both
		// directions), so it rides the per-worker proposal limiter instance. That limiter keys
		// its buckets by (route pattern, worker id), so this route has its OWN bucket, separate
		// from the proposal and finding routes', but every bucket is sized by the same
		// PROPOSAL_RATE_LIMIT_MAX / PROPOSAL_RATE_LIMIT_WINDOW settings: a looping worker
		// cannot burn the owner's forge budget.
		r.With(proposalLimiter.PerWorkerMiddleware, h.refuseEvalTrialRuns).Post("/runs/{id}/recovery-holds/{holdID}/settle", h.WorkerSettleRecoveryHold)
		// Issue #1751 M2: the LIVE twin — settle ONE older-generation hold while the same-worker
		// successor is still live, proven against the target it published (checkpoint ref or run
		// branch). Same forge cost per call (one ref/branch-head read plus up to three compares,
		// six on Forgejo, which makes two calls per candidate), so it rides the same per-worker
		// proposal limiter instance, in its own route bucket.
		r.With(proposalLimiter.PerWorkerMiddleware, h.refuseEvalTrialRuns).Post("/runs/{id}/recovery-holds/{holdID}/settle-live", h.WorkerSettleRecoveryHoldLive)
	})
}

// mountControllerRoutes registers the hosted-worker controller protocol (PRD #58):
// outbound-only like a worker, authenticated by the controller's own Bearer
// credential (a hash compare against config, no DB, no cookies, hence no CSRF
// step). Called by BOTH routers.
//
// Mounted ONLY when hosting is enabled (Decision 12). Off — the compose default —
// this route does not exist rather than existing-and-refusing, so a compose stack
// is byte-for-byte the router it was before this PRD, and an api that was never
// given a controller credential exposes no surface that could be probed for one.
func (h *Handler) mountControllerRoutes(r chi.Router) {
	if !h.cfg.WorkerHostingEnabled {
		return
	}
	r.Route("/controller", func(r chi.Router) {
		r.Use(mw.RequireController(h.cfg.ControllerTokenSHA256))
		r.Get("/poll", h.ControllerPoll)
		r.Get("/holdouts", h.controllerHoldoutWork)
		r.Post("/holdouts/{attemptID}/reserve", h.controllerHoldoutReserve)
		r.Get("/holdouts/{attemptID}/provision", h.controllerHoldoutProvision)
		r.Post("/holdouts/{attemptID}/provision", h.controllerHoldoutProvision)
		r.Post("/holdouts/{attemptID}/transition", h.controllerHoldoutTransition)
		// Roll-health report (PRD #113 M4). Display-only; see ControllerStatus.
		r.Post("/status", h.ControllerStatus)
		// Cordon control-write (PRD #422 M4). Marks a hosted worker draining so it
		// drains before rolling; distinct from the display-only status report.
		r.Post("/workers/{workerID}/drain", h.ControllerCordonWorker)
		r.Post("/workers/{workerID}/dind-maintenance", h.ControllerDindMaintenance)
		// Hibernation control-write (PRD #4205): the controller reports each step of a
		// hibernate or wake operation, bound to the op id and validated by the state machine.
		r.Post("/workers/{workerID}/hibernation", h.ControllerHibernation)
		// Uncordon control-write (issue #458). Clears draining_since when drift was
		// reverted so the worker resumes claiming; same path, different method.
		r.Delete("/workers/{workerID}/drain", h.ControllerUncordonWorker)
	})
}
