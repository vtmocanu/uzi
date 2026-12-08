// Command server is the uzi API: it runs DB migrations, then serves the auth
// and admin HTTP API.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/agentsource"
	"github.com/vtmocanu/uzi/api/internal/analyticsprecompute"
	"github.com/vtmocanu/uzi/api/internal/anthropic"
	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/codexauth"
	"github.com/vtmocanu/uzi/api/internal/codexusagepoller"
	"github.com/vtmocanu/uzi/api/internal/config"
	"github.com/vtmocanu/uzi/api/internal/dbdiskfull"
	"github.com/vtmocanu/uzi/api/internal/fetchctl"
	"github.com/vtmocanu/uzi/api/internal/forgesvc"
	"github.com/vtmocanu/uzi/api/internal/handler"
	"github.com/vtmocanu/uzi/api/internal/healthsvc"
	"github.com/vtmocanu/uzi/api/internal/historyretention"
	"github.com/vtmocanu/uzi/api/internal/hostedsvc"
	"github.com/vtmocanu/uzi/api/internal/hub"
	"github.com/vtmocanu/uzi/api/internal/issuesource"
	"github.com/vtmocanu/uzi/api/internal/issuetracker"
	"github.com/vtmocanu/uzi/api/internal/issuetrackersvc"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/notifysvc"
	"github.com/vtmocanu/uzi/api/internal/oidc"
	"github.com/vtmocanu/uzi/api/internal/poller"
	"github.com/vtmocanu/uzi/api/internal/privcheck"
	"github.com/vtmocanu/uzi/api/internal/pushbroker"
	"github.com/vtmocanu/uzi/api/internal/releasecheck"
	"github.com/vtmocanu/uzi/api/internal/runlifecycle"
	"github.com/vtmocanu/uzi/api/internal/schedsvc"
	"github.com/vtmocanu/uzi/api/internal/secretbox"
	"github.com/vtmocanu/uzi/api/internal/secretopen"
	"github.com/vtmocanu/uzi/api/internal/seed"
	"github.com/vtmocanu/uzi/api/internal/settings"
	"github.com/vtmocanu/uzi/api/internal/setupcmd"
	"github.com/vtmocanu/uzi/api/internal/slacksvc"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/sweeper"
	"github.com/vtmocanu/uzi/api/internal/tlsx"
	"github.com/vtmocanu/uzi/api/internal/toolseed"
	"github.com/vtmocanu/uzi/api/internal/usagepoller"
	"github.com/vtmocanu/uzi/api/internal/vault"
	"github.com/vtmocanu/uzi/api/internal/weeklylimit"
	"github.com/vtmocanu/uzi/api/internal/weeklywarn"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// version is stamped at build time via -ldflags "-X main.version=X.Y.Z" — BARE, with
// no leading v. api/Dockerfile stamps ${UZI_VERSION#v} from the release git tag, and
// that strip is the point of Model B rather than a detail: the served value equals the
// image tag equals the chart appVersion, all bare, and the SPA re-adds a "v" only for
// display. Unset on a plain local `go build`, so it defaults to "dev" and is served
// that way at GET /api/version — alongside the coordinates below.
//
// api/cmd/uzi/root.go carries the IDENTICAL sentence and says vX.Y.Z, and it is
// correct there: Formula/uzi-cli.rb stamps -X main.version=v#{version}, so the CLI
// binary really does carry the v. The two binaries genuinely differ here. Do not
// "fix" one to match the other — root CLAUDE.md's semver.Compare warning is entirely
// about which side of this line a string sits on, and it cites this Dockerfile strip
// as the reason every version this project ships is bare.
var version = "dev"

// commit, builtAt, commits, prdsDone and prdsOpen are the rest of GET /api/version's
// build info (PRD #175, #245), stamped from the same Dockerfile ldflags line as
// version:
//
//	-X main.commit=<full 40-char source SHA>
//	-X main.builtAt=<RFC3339 UTC>
//	-X main.commits=<decimal commit count>
//	-X main.prdsDone=<decimal count of prds/done/*.md>
//	-X main.prdsOpen=<decimal count of prds/*.md>
//
// commits — and, for the same reason, prdsDone/prdsOpen — need what the image build
// does not have: commits needs git history, and the PRD counts need the repo root the
// api/ build context lacks (prds/ is never copied into the api/ image). The publish
// context is api/ with no .git and no prds/, and the kaniko image carries neither. CI
// computes all three in publish:assert-changelog and delivers them as a dotenv report
// (PRD #175 M3, #245), which is why their CI path looks nothing like the other two.
//
// They live in THIS package because that is the only place the linker can reach: the
// values are served from internal/handler, but -X names a package-level string var by
// its own package path, so -X main.commit targets cmd/server and not handler.
//
// Only the tag (publish) build passes them, so all five are empty on a plain
// `go build`, on `docker compose build`, and on the MR/main validation image. That is
// deliberate rather than a gap — a `dev` build's commit is not a release coordinate —
// and an empty value is OMITTED from the response, never served as "" or as a zero
// timestamp.
var (
	commit   = ""
	builtAt  = ""
	commits  = ""
	prdsDone = ""
	prdsOpen = ""
)

// The Codex usage poller discovers poke-time recovery (PRD #1732 D7) by a type assertion on
// its collector, and a failed assertion silently skips the recovery pass. The production
// collector is the workersvc Service, so this keeps a signature drift a build error.
var _ codexusagepoller.Recoverer = (*workersvc.Service)(nil)

// Both pollers hand each written reading to the weekly-limit warning (PRD #4123 M3); a signature
// drift on either hook must be a build error, not a silently unwired warning.
var (
	_ usagepoller.WeeklyWarner      = (*weeklywarn.Warner)(nil)
	_ codexusagepoller.WeeklyWarner = (*weeklywarn.Warner)(nil)
)

// Both pollers copy each accepted reading into the raw usage-limit history (issue #4692); a
// signature drift must be a build error, not a silently unwired history.
var (
	_ usagepoller.HistoryRecorder      = (*store.Queries)(nil)
	_ codexusagepoller.HistoryRecorder = (*store.Queries)(nil)
)

// codexProviderRequestTimeout bounds nonrotating identity and usage reads in the
// production codexauth.Client (PRD #1171 M1).
const codexProviderRequestTimeout = 2500 * time.Millisecond

// codexRefreshTimeout bounds the refresh callback's single OAuth exchange. Request-entry
// anchoring leaves commit/recheck and response-delivery margin inside the unchanged 7.5s
// route budget, while the worker HTTP client remains capped at 8s.
const codexRefreshTimeout = 5 * time.Second

// bindWorkerListeners binds the worker-facing listener(s) and, ONLY after every enabled bind
// succeeds, calls setReady — so the boot-grace anchor (Service.SetReadyAt) fires after the api
// can actually be reached, never before (PRD #1390 M1, D1). The plain listener binds first;
// when tlsEnabled the TLS listener binds next, and a failure of EITHER bind returns the error
// (crashing startup, as ListenAndServe did) with setReady NEVER called and any already-bound
// listener closed. It is factored out with an injectable listen func so the bind ORDER — and
// that setReady fires only after all enabled binds — is unit-testable without real sockets.
func bindWorkerListeners(
	addr, tlsAddr string,
	tlsEnabled bool,
	listen func(network, address string) (net.Listener, error),
	setReady func(),
) (lnPlain, lnTLS net.Listener, err error) {
	lnPlain, err = listen("tcp", addr)
	if err != nil {
		return nil, nil, fmt.Errorf("bind api listener %s: %w", addr, err)
	}
	if tlsEnabled {
		lnTLS, err = listen("tcp", tlsAddr)
		if err != nil {
			// Undo the plain bind so a partial failure leaves no dangling socket, and
			// setReady stays uncalled — the grace never starts on a half-bound api.
			_ = lnPlain.Close()
			return nil, nil, fmt.Errorf("bind api tls listener %s: %w", tlsAddr, err)
		}
	}
	// Every enabled listener is bound: workers can now reach the api, so anchor the grace.
	setReady()
	return lnPlain, lnTLS, nil
}

func main() {
	// `setup` is the one-shot operator command (PRD #3760). It dispatches
	// before flag parsing and normal initialisation: no seeds, no listener, no
	// background service, and no config.Load.
	if len(os.Args) > 1 && os.Args[1] == "setup" {
		os.Exit(setupcmd.Main(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}

	// -health is a shell-free container healthcheck: the distroless runtime
	// image has no wget/curl, so the binary probes itself.
	health := flag.Bool("health", false, "probe the local /api/health endpoint and exit")
	flag.Parse()
	if *health {
		os.Exit(healthcheck())
	}

	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})))

	if err := run(); err != nil {
		slog.Error("fatal", "error", err)
		os.Exit(1)
	}
}

// healthcheck hits the local health endpoint and returns a process exit code.
func healthcheck() int {
	addr := os.Getenv("API_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://127.0.0.1" + addr + "/api/health") //nolint:gosec // G704: the host is the fixed literal 127.0.0.1 loopback; only the port comes from the operator's own API_ADDR env, so this is the intended local health probe, not untrusted-URL SSRF.
	if err != nil {
		return 1
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

// configureBrokerScratch boots the push broker's disk scratch from the configured base directory
// and budgets and installs it as the broker's process default (pushbroker.ConfigureScratch). Any
// error refuses boot: the message names the base directory and carries the broker's own reason.
func configureBrokerScratch(cfg config.Config) (*pushbroker.Scratch, error) {
	s, err := pushbroker.ConfigureScratch(pushbroker.ScratchConfig{
		Dir:          cfg.BrokerScratchDir,
		TotalBytes:   cfg.BrokerScratchBytes,
		RequestBytes: cfg.BrokerScratchRequestBytes,
	})
	if err != nil {
		return nil, fmt.Errorf("broker scratch (UZI_BROKER_SCRATCH_DIR=%q): %w", cfg.BrokerScratchDir, err)
	}
	return s, nil
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	slog.Info("running migrations")
	migrationDSN, releaseMigrationDSN, err := store.RegisterMigrationDSN(cfg.DatabaseURL)
	if err != nil {
		return err
	}
	err = store.Migrate(ctx, migrationDSN)
	releaseMigrationDSN()
	if err != nil {
		return err
	}

	// diskFull records SQLSTATE 53100 write failures seen on the api pool; the admin
	// health db check reads it.
	diskFull := dbdiskfull.New(time.Now)
	pool, err := store.OpenPool(ctx, cfg.DatabaseURL,
		store.WithQueryTracer(&dbdiskfull.Tracer{Signal: diskFull}),
		store.WithMaxConns(cfg.DBMaxConns),
		store.WithMinIdleConns(cfg.DBMinIdleConns))
	if err != nil {
		return err
	}
	defer pool.Close()
	slog.Info("db pool sized", "max_conns", pool.Config().MaxConns, "source", cfg.DBMaxConnsSource,
		"min_idle_conns", pool.Config().MinIdleConns, "min_idle_conns_source", cfg.DBMinIdleConnsSource,
		"min_idle_conns_clamped", cfg.DBMinIdleConns > pool.Config().MinIdleConns)

	q := store.New(pool)

	// Seed/refresh the builtin agent templates. Idempotent and edit-preserving:
	// missing builtins are inserted, existing rows are left untouched.
	//
	// This MUST precede the skills reconciler: a builtin skill's default
	// allocation resolves its agent template BY NAME and is seeded only on the
	// boot that first inserts the skill, so running skills first would seed
	// nothing and never retry (PRD #72 M2, Decision 9). `templatesDone` is what
	// makes that ordering a compile-time dependency rather than a convention —
	// swapping these two blocks does not compile.
	templatesDone, err := store.ReconcileBuiltinTemplates(ctx, q)
	if err != nil {
		return err
	}
	// Seed/refresh the shipped hosted-worker sizes (PRD #4213) before anything serves the
	// hosted poll or a provision: an existing pristine row tracks the shipped values, an
	// admin-edited row is kept. A failure aborts boot like the template reconcile above.
	if err := store.ReconcileBuiltinWorkerSizes(ctx, pool); err != nil {
		return err
	}
	// Same for the builtin agent skills (PRD #16): missing builtin skills are
	// inserted, admin edits survive restarts. Newly-inserted builtins also get
	// their default shared allocations (PRD #72 M2).
	if err := store.ReconcileBuiltinSkills(ctx, store.PoolTxer{Pool: pool, Q: q}, templatesDone); err != nil {
		return err
	}

	// Boot-migrate a legacy engine-configured self-improvement install onto the PRD
	// #590 self_improve default-schedule row, then retire the legacy selfimprove_*
	// app_settings keys (the bespoke engine is deleted this milestone). Idempotent and
	// self-healing (see schedsvc.MigrateLegacySelfImprove); a disabled/unconfigured or
	// disconnected-repo install is a no-op. Non-fatal — a DB error here must not stop
	// serve: the run scheduler below is the live path, and the next boot retries.
	if err := schedsvc.MigrateLegacySelfImprove(ctx, pool, time.Now(), slog.Default()); err != nil {
		slog.Default().Error("selfimprove legacy migration failed (non-fatal)", "error", err)
	}

	// Boot-time offender report (PRD #123 M3): name any tool_allowlist rows that
	// are NOT in the baked worker toolchain, so an admin can fix them deliberately.
	// A run requesting such a package would hang then fail behind the worker egress
	// block; the write-time gates (CreateToolAllowlistEntry / SetRepoToolProfile)
	// block new ones, and this surfaces rows that predate the gate. Non-fatal: a
	// query error is logged and boot continues. This replaces the PRD's "reporting
	// migration" — toolseed is the single source of truth, so this cannot drift.
	if rows, err := q.ListToolAllowlist(ctx); err != nil {
		slog.Warn("tool_allowlist coverage report skipped (list failed)", "error", err)
	} else {
		var unbaked []string
		for _, row := range rows {
			if !toolseed.Covered(row.Name) {
				unbaked = append(unbaked, row.Name)
			}
		}
		if len(unbaked) > 0 {
			slog.Warn("tool_allowlist entries are not in the baked worker toolchain; runs requesting them will fail until the image is rolled or the rows removed", "packages", unbaked)
		}
	}

	box, err := secretbox.New(cfg.SecretKey)
	if err != nil {
		return err
	}

	// Instance settings (PRD #19): a per-process read-through cache over
	// app_settings, shared by the HTTP handlers (read + invalidate on write) and
	// the forge sync/poller (read the configured PRD label every cycle). One
	// process, so one cache. Built before the forge service, which reads it.
	settingsCache := settings.New(q, cfg.SettingsCacheTTL)
	// Wire the secret cipher + ENV-source overlay (PRD #25): the Slack tokens and
	// public base URL an operator set via environment win over their DB rows, and
	// the box seals/opens the secret keys. Only keys actually set appear in the
	// overlay, so an unconfigured Slack instance stays a strict no-op. The three
	// ephemeral worker knobs (PRD #4212) join it only when their raw env var is set,
	// carrying the canonical value config.Load produced (ephemeralSettingsEnv).
	settingsEnv := map[string]string{}
	if cfg.SlackBotToken != "" {
		settingsEnv[settings.KeySlackBotToken] = cfg.SlackBotToken
	}
	if cfg.SlackAppToken != "" {
		settingsEnv[settings.KeySlackAppToken] = cfg.SlackAppToken
	}
	if cfg.PublicBaseURL != "" {
		settingsEnv[settings.KeyPublicBaseURL] = cfg.PublicBaseURL
	}
	for k, v := range ephemeralSettingsEnv(os.LookupEnv, &cfg) {
		settingsEnv[k] = v
	}
	settingsCache.ConfigureSecrets(box, settingsEnv)

	// Shared bot-token Slack surface (PRD #25 M3): the run notifier, the account
	// linker, and the /me/slack test-DM endpoint all post through it. It reads the
	// CURRENT bot token per call (hot-rotation safe), bounded by the Slack HTTP
	// timeout.
	// The per-method admission budget the poster draws on at every HTTP call. The App Home
	// publisher below reads the SAME budget (without consuming it), so both must hold this one
	// pointer (PRD #4848).
	slackBudget := slacksvc.NewSlackBudget()
	slackPoster := slacksvc.NewPoster(settingsCache.SlackBotToken, &http.Client{Timeout: cfg.SlackHTTPTimeout}, slackBudget)

	// Account linker (PRD #25 M3): the email auto-match pass (fired on every socket
	// connect) plus the link-confirmation DM round-trip (Confirm / Not-me). It is
	// the Manager's inbound Block Kit handler and its on-connected hook, and it
	// backs the user-settings override / test-DM endpoints. Best-effort throughout —
	// it never affects a run or the socket.
	slackLinker := slacksvc.NewLinker(q, slackPoster, slog.Default())

	// The push broker's disk scratch (issue #4910, D4): boot it before the workersvc is built and
	// before any listener starts, so no publish runs on anything else. A scratch that cannot be set up
	// (an unusable or shared base directory, a second process on the same root) refuses boot rather
	// than serving on the broker's unconfigured stand-in, a per-process temporary directory with no
	// crash reclaim and no lock that exists for tests. It is closed when run returns, after the
	// shutdown wait below, which is bounded (10 s). A request that outlives that wait (a held-work
	// publication runs up to its 150 s service budget, workersvc.HeldServiceBudget) keeps its own
	// handles, and what it leaves is reclaimed at the next boot (see (*pushbroker.Scratch).Close).
	brokerScratch, err := configureBrokerScratch(cfg)
	if err != nil {
		return err
	}
	defer func() {
		if err := brokerScratch.Close(); err != nil {
			slog.Warn("broker scratch: close", "error", err)
		}
	}()

	// Agent-runtime service (PRD #4): the run queue, worker protocol, and sweeper
	// DB work. Shares the same secret cipher (sole key holder) as the forge svc.
	// Constructed here (ahead of the seeds it used to follow) because the Slack
	// approval-gate handler needs its SubmitInput and the socket manager captures
	// its inbound handler at construction.
	wsvc := workersvc.New(q, box, workersvc.Params{
		// #3150: the claim and the health pill read the custody_hold_limit admin setting through
		// the same settings cache every other custody consumer uses.
		CustodyHoldLimit: settingsCache,
		// PRD #4320: the operator's provider allowlist, re-checked by run creation (api-enforced).
		ProviderAllowedBaseURLs:       cfg.ProviderAllowedBaseURLs,
		IsolatedProviderHosts:         cfg.IsolatedProviderHosts,
		ProviderAllowLoopback:         cfg.ProviderAllowLoopback,
		RunTimeout:                    cfg.RunTimeout,
		RunWallCeiling:                cfg.RunWallCeiling,
		PlanCrossCheckTimeout:         cfg.PlanCrossCheckTimeout,
		CodeCrossCheckTimeout:         cfg.CodeCrossCheckTimeout,
		PlanCrossCheckMaxRevisions:    cfg.PlanCrossCheckMaxRevisions,
		PlanCrossCheckMaxRevisionsSet: true,
		RunIdleTimeout:                cfg.RunIdleTimeout,
		WorkerTaskIdleTimeout:         cfg.WorkerTaskIdleTimeout,
		RunMaxIterations:              cfg.RunMaxIterations,
		HandoffRunTimeout:             cfg.HandoffRunTimeout,
		HandoffRunMaxIterations:       cfg.HandoffRunMaxIterations,
		PlanMaxRevisions:              cfg.PlanMaxRevisions,
		QuestionMax:                   cfg.QuestionMax,
		QuestionTimeoutSeconds:        cfg.QuestionTimeoutSeconds,
		CompletionHoldWindowSeconds:   cfg.CompletionHoldWindowSeconds,
		RunMaxRequeues:                cfg.RunMaxRequeues,
		WorkerHeartbeatStale:          cfg.WorkerHeartbeatStale,
		// PRD #1390 M2b (D4): the missing-run fence is WorkerHeartbeatStale + WorkerHeartbeatInterval.
		WorkerHeartbeatInterval: cfg.WorkerHeartbeatInterval,
		// PRD #1390 M1 (D1): the boot-grace window that suppresses the stale-worker passes
		// until the worker-facing listener has been ready this long (SetReadyAt, below).
		SweeperBootGrace: cfg.SweeperBootGrace,
		// PRD #1390 M2a: the terminal-pending lease clock + the snapshot entry caps that
		// ReplaceWorkerActiveRuns validates and stamps against.
		TerminalPendingLease:     cfg.TerminalPendingLease,
		ActiveSnapshotMaxEntries: cfg.ActiveSnapshotMaxEntries,
		WorkerOutboxMaxPending:   cfg.WorkerOutboxMaxPending,
		// PRD #1391 Run B M3c: the terminal fence's gap-recovery ceiling.
		WorkerGapFillMax:            cfg.WorkerGapFillMax,
		DiskPressureThreshold:       cfg.DiskPressureThreshold,
		WorkerAffinityGrace:         cfg.WorkerAffinityGrace,
		WorkerAffinityCeiling:       cfg.WorkerAffinityCeiling,
		WorkerStaleRequeueGrace:     cfg.WorkerStaleRequeueGrace,
		WorkerSpreadGrace:           cfg.WorkerSpreadGrace,
		WorkerBackgroundGrace:       cfg.WorkerBackgroundGrace,
		SkillMaxBytes:               cfg.SkillMaxBytes,
		SkillsMaxPerRun:             cfg.SkillsMaxPerRun,
		ProductSkillsEnabled:        len(cfg.ProductSkillsAllowedBaseURLs) > 0,
		ChatIdleTimeout:             cfg.ChatIdleTimeout,
		ChatMaxTurns:                cfg.ChatMaxTurns,
		WorkerChatIdleTimeout:       cfg.WorkerChatIdleTimeout,
		WorkerChatTurnTimeout:       cfg.WorkerChatTurnTimeout,
		ProposalConfirmStuckTimeout: cfg.ProposalConfirmStuckTimeout,
		AutoStopEnabled:             cfg.AutoStopEnabled,
		// The SAME constructor the settings page reads (PRD #111 D21) — not a second
		// literal mapping the UZI_AUTOSELECT_* knobs. Two mappings would each be
		// internally consistent while the meter and the selector disagreed about the
		// same token, with nothing going red.
		Autoselect: cfg.AutoselectPolicy(),
		// PRD #3522: the weekly usage reserve's freshness window is three of these, the rule the
		// rate-limit surfaces already apply.
		UsagePollInterval:      cfg.UsagePollInterval,
		CodexUsagePollInterval: cfg.CodexUsagePollInterval,
		// PRD #35 usage-limit park. Both are server-side bounds on a WORKER-REPORTED
		// event: the worker asks to park, the server decides for how long and how often.
		RunLimitMaxWaits: cfg.RunLimitMaxWaits,
		RunLimitMaxPark:  cfg.RunLimitMaxPark,
		// Transient-recovery park (issue #1197): the base/ceiling of the server-owned
		// exponential backoff used by timed recovery parks. Codex idle stalls have
		// their own count bound and wait for owner Resume above that bound.
		RunCodexIdleStallMaxParks: cfg.RunCodexIdleStallMaxParks,
		RunRecoveryParkBase:       cfg.RunRecoveryParkBase,
		RunRecoveryMaxPark:        cfg.RunRecoveryMaxPark,
		// Forge-unreachable timed-park allowance: the next exhausted group enters
		// an owner-held NULL-retry recovery wait. Zero deliberately means unlimited.
		// Counted separately from the recovery-park backoff (recovery_wait_count).
		RunForgeUnreachableMaxParks: cfg.RunForgeUnreachableMaxParks,
		RunGateRefusalMax:           cfg.RunGateRefusalMax,
		// Data-volume-full park cap (PRD #1809 M5, D6): past this many COUNTED disk parks the run
		// holds for owner Resume with no retry deadline. 0 = unlimited. Preventive parks never count.
		RunDiskParkMax:              cfg.RunDiskParkMax,
		RunRetainedRecoveryMaxParks: cfg.RunRetainedRecoveryMaxParks,
		// PRD #1733: elapsed-time bound on an unbroken provider-outage park streak; past it the next
		// provider park becomes a paused 'provider_unavailable' hold. 0 disables the hold.
		RunProviderParkMaxDuration: cfg.RunProviderParkMaxDuration,
		// PRD #1296 D3/D4 durable-archive upload-retry window: the sweep flips a capture stuck
		// in a non-terminal upload state past this to needs_action WITHOUT releasing its
		// custody hold (source retained). Non-positive disables the pass.
		RecoveryUploadRetryWindow: cfg.RecoveryUploadRetryWindow,
		// PRD #1296 D4 ready-artifact retention: the enforcement toggle for the expiry sweep,
		// which flips 'available' captures past their (capture-time-set) expires_at to 'expired'
		// AND reclaims their bytes. Non-positive disables the pass.
		RecoveryReadyRetention: cfg.RecoveryReadyRetention,
		// PRD #1867 failed-run salvage: the forge kinds whose failed runs the run_salvage
		// pass enqueues (UZI_SALVAGE_FORGES). Empty is off; it gates only the enqueue.
		SalvageForges: cfg.SalvageForges,
		// Issue #2545 held-work publication step A switch (UZI_HELD_PUBLICATION, default on).
		HeldPublication:   cfg.HeldPublication,
		PublicationResume: cfg.PublicationResume,
		// Issue #4628 fresh resume gate (UZI_FRESH_RESUME, default off).
		FreshResume: cfg.FreshResume,
	})

	// Job files (PRD #1909 M1): the bounded, sealed file store the /api/v1 upload and the worker
	// transfer routes reach through wsvc.JobFiles(), and the job_files_sweep pass below. The
	// request deadline is the recovery archive's: both are one bounded upload transaction.
	// The upload write slots are clamped to half the actual pool (ClampWriteSlots): each streaming
	// upload holds a pooled connection. The pool size is explicit (DB_MAX_CONNS, then the
	// DATABASE_URL pool_max_conns, then the default 20), so the clamp now guards a small
	// operator-chosen size.
	jobFiles := workersvc.NewJobFiles(pool, box, workersvc.ClampWriteSlots(pool.Config().MaxConns, workersvc.JobFileLimits{
		InputFileMaxBytes:      cfg.JobInputFileMaxBytes,
		InputsMaxFiles:         cfg.JobInputsMaxFiles,
		InputsMaxBytes:         cfg.JobInputsMaxBytes,
		OutputFileMaxBytes:     cfg.JobOutputFileMaxBytes,
		OutputsMaxFiles:        cfg.JobOutputsMaxFiles,
		OutputsMaxBytes:        cfg.JobOutputsMaxBytes,
		PerOwnerBytes:          cfg.JobFilesPerOwnerBytes,
		InstanceBytes:          cfg.JobFilesInstanceBytes,
		StoredFilesBudgetBytes: cfg.StoredFilesBudgetBytes,
		Retention:              cfg.JobFilesRetention,
		UploadTTL:              cfg.JobUploadTTL,
		RequestDeadline:        cfg.RecoveryRequestDeadline,
	}), nil)
	wsvc.SetJobFiles(jobFiles)
	wsvc.SetCIArtifactLimits(cfg.CIArtifactMaxFiles, cfg.CIArtifactMaxBytes)

	// Plan-approval gatekeeper (PRD #25 M4): handles the Slack Approve / Reject /
	// Reject-without-reason buttons. It rides workersvc's ownership-checked
	// SubmitInput (via the gateSubmitter adapter, which keeps slacksvc free of a
	// workersvc import) and reads run status itself for stale-click handling.
	// One delivery verifier (PRD #4845) shared by the notifier, gatekeeper and replier: every
	// outbound run call re-resolves the owner's DM right before it is made, through one cache.
	slackDelivery := slacksvc.NewDeliveryVerifier(q, slackPoster, slog.Default())
	slackGate := slacksvc.NewGatekeeper(q, gateSubmitter{wsvc, q}, slackPoster, slog.Default())
	slackGate.SetDeliveryVerifier(slackDelivery)

	// Reply-from-Slack handler (PRD #25 M5): inbound message.im thread replies →
	// reasoned reject during a reject-pending gate, follow_up on a live run, a nudge
	// during an open gate, or a coalesced ephemeral otherwise. Same ownership-checked
	// submitter as the gatekeeper.
	slackReplier := slacksvc.NewReplier(q, gateSubmitter{wsvc, q}, slackPoster, slog.Default())
	slackReplier.SetDeliveryVerifier(slackDelivery)
	slackReplier.SetBaseURL(settingsCache.PublicBaseURL)

	// ONE per-Slack-user flood window shared by thread replies and the interactive path
	// (question actions, modal opens, view submissions; PRD #4847).
	slackLimiter := slacksvc.NewLimiter()
	slackReplier.SetLimiter(slackLimiter)

	// Per-user chat budget (PRD #39): a spend guard on chat create + message posts.
	// Created here (ahead of the other route limiters) because the Slack chat opener
	// captures it below — the socket manager starts before the route wiring — and
	// because web and Slack MUST share ONE bucket per user (PRD #191 Decision 9). The
	// opener keys it identically to the web POST /chats mount (RoutePattern|userID) so a
	// heavy Slack day rate-limits the web Chat page and vice versa.
	chatLimiter := mw.NewLimiter(cfg.ChatRateLimitMax, cfg.ChatRateLimitWindow, cfg.TrustedProxies)
	slackReplier.SetChatSpendGuard(func(userID uuid.UUID) bool {
		return chatLimiter.Allow(handler.ChatCreateRoutePattern + "|" + userID.String())
	})

	// Chat-card handler (PRD #191 M4): the slack_chat_* Block Kit buttons — Create /
	// Dismiss on an issue-proposal card — routed as a THIRD InboundMux member beside the
	// linker and the gatekeeper. The forge write rides the same claim-first
	// ConfirmProposalForUser the web confirm uses (lifted in M1).
	slackChatActions := slacksvc.NewChatActions(q, gateSubmitter{wsvc, q}, slackPoster, settingsCache.PublicBaseURL, slog.Default())
	// The Continue button mints a run and spends the owner's token, so it draws from the
	// SAME shared per-user chat budget the opener uses (PRD #191 M6) — same key, one pool.
	slackChatActions.SetChatSpendGuard(func(userID uuid.UUID) bool {
		return chatLimiter.Allow(handler.ChatCreateRoutePattern + "|" + userID.String())
	})

	// Shared pending-steer registry (PRD #322 M4): the Steer button (ChatActions) arms a
	// one-shot pending here, and the next in-thread reply (Replier) consumes it as a
	// follow_up to the target run. In-memory, no migration — the api is single-replica
	// (deploy/chart/values.yaml replicaCount: 1), so the same process handles both the
	// press and the reply. Both surfaces MUST share ONE instance.
	steerPending := slacksvc.NewSteerPendings()
	slackChatActions.SetSteerPending(steerPending)
	slackReplier.SetSteerPending(steerPending)

	// Slack Socket Mode manager (PRD #25 M2). Supervises the single outbound
	// connection: it polls the settings cache and, while Slack is enabled with both
	// tokens present, keeps a socket up (backoff reconnect, hot-restart on a
	// token/enable change); otherwise it idles as a strict no-op. It never touches
	// the run lifecycle — Slack is best-effort. Run in the background WaitGroup below.
	// Inbound Block Kit actions fan out through an InboundMux to the linker (Confirm
	// / Not-me) and the gatekeeper (gate buttons); message.im thread replies go to
	// the replier.
	// Question card buttons and the Answer modal (PRD #4847 module 2): a fourth InboundMux
	// member for the slack_q_* actions and the uzi_answer view handler. The modal opener is
	// the Interactive that routes to it, so it is wired after that is built.
	slackGateModals := slacksvc.NewGateModals(q, gateSubmitter{wsvc, q}, slackPoster, slog.Default())
	slackQuestions := slacksvc.NewQuestionActions(q, gateSubmitter{wsvc, q}, slackPoster,
		settingsCache.PublicBaseURL, slackLimiter, slog.Default())
	// Live run card controls (PRD #4846): a fifth InboundMux member for the slack_card_* actions.
	// A Cancel run or Extend press is counted against the shared flood window by the interactive
	// transport (slackLimiter, below), never by this handler. Its card refresh is the decision
	// mark the run service requests after COMMIT (SetOnDecision), and an Extend refused as stale
	// asks for one forced redraw (SetOnRefusalRefresh); both are wired with the notifier.
	slackCards := slacksvc.NewCardActions(q, gateSubmitter{wsvc, q}, slackPoster, slog.Default())
	slackCards.SetDeliveryVerifier(slackDelivery)
	slackInteractive := newSlackInbound(
		slacksvc.InboundMux{slackLinker, slackGate, slackChatActions, slackQuestions, slackCards},
		slackLimiter, slackViewRouter(slackQuestions, slackGateModals), slackPoster)
	slackQuestions.SetModalOpener(slackInteractive)
	// A card edit that did not reach Slack (a denied budget, an owner whose DM moved) is told to the
	// person another way: gate modals through their ACK, answers through the async notice worker
	// the Interactive owns (PRD #4845 x #4847), and every gate card edit re-verifies the owner's DM.
	slackGateModals.SetDeliveryVerifier(slackDelivery)
	slackQuestions.SetNoticeOffer(slackInteractive.NoticeOffer())
	slackReplier.SetNoticeOffer(slackInteractive.NoticeOffer())
	// Request changes and Reject open modals instead of entering a pending reply state (PRD
	// #4847 module 3); the gatekeeper draws on the shared flood window and opens them through
	// the Interactive that routes their submissions.
	slackGate.SetLimiter(slackLimiter)
	slackGate.SetModalOpener(slackInteractive)

	// Slack App Home (PRD #4848): a per-owner dashboard published to the Home tab. The publisher
	// MUST be built here, ahead of the manager, because the manager captures its event handlers at
	// construction. It must be handed the production poster and the SAME budget that poster draws
	// on (NewHomePublisher asserts the Home calls on the poster value). The handler does not exist
	// yet, so the source's run reader is bound right after handler.New below, before the publisher's
	// goroutine starts; a Home read before then errors rather than answering with an empty Home.
	slackHomeSrc := newSlackHomeSource(q)
	slackHome, err := slacksvc.NewHomePublisher(slacksvc.HomePublisherConfig{
		Store:         q,
		Source:        slackHomeSrc,
		Poster:        slackPoster,
		Budget:        slackBudget,
		BaseURL:       settingsCache.PublicBaseURL,
		HTTPTimeout:   cfg.SlackHTTPTimeout,
		ResetDelivery: slackDelivery.Reset,
		// A row links to its DM thread only when this verifier says the owner's DM is the anchor's.
		Verifier: slackDelivery,
		Logger:   slog.Default(),
	})
	if err != nil {
		// A programming error (the poster is always NewPoster's value): fail the boot loudly
		// rather than run with Slack Home silently absent.
		return fmt.Errorf("build slack home publisher: %w", err)
	}
	// A link change reaches the publisher from the linker (Confirm, Not me, auto-match) here and
	// from the handler (the manual override, account deactivation) once it exists. The linker's
	// single-listener SetOnLinkConfirmed stays bound to the notifier.
	slackLinker.SetOnLinkChanged(slackHome.LinkChanged)

	slackManager := slacksvc.NewManager(settingsCache, slacksvc.Config{
		HTTPTimeout: cfg.SlackHTTPTimeout,
		Inbound:     slackInteractive,
		Messages:    slacksvc.EventHandlers{Messages: slackReplier, Home: slackHome},
		OnConnected: slackLinker.AutoMatch,
	})

	svc := forgesvc.New(q, box, cfg.ForgeHTTPTimeout, settingsCache)
	svc.SetFindingGroupDB(pool)

	// GitHub Projects v2 Status-sync provisioning service (PRD #364 M3): adopt/link
	// an existing project + seed it. Builds forges through svc (same decryption path
	// the handlers use) and gates on the instance kill-switch in settingsCache.
	projectSync := forgesvc.NewProjectSync(q, svc, settingsCache, slog.Default())
	// Reverse (Status → label) writeback collaborator (PRD #364 M6): the reverse
	// poller writes column labels through svc.AutoMove — the ordinary label-move path,
	// deliberately NOT one of the two forward-hooked call sites (D6), so a reverse
	// write does not re-project back onto Status.
	projectSync.SetMover(svc)

	// Wire the forge builder into workersvc so its composite forge-write operations —
	// ConfirmProposalForUser, StartRunForUser (PRD #191 Decision 8) — reach the forge
	// through the same decryption path the handlers use, without a forgesvc↔workersvc
	// import cycle. selfimprove/privcheck already pass this same *forgesvc.Service.
	wsvc.SetForges(svc)

	// Optional startup admin seed. Runs after migrations, before serving. A
	// failure here (e.g. DB error) aborts boot; an already-present seed user is
	// left untouched.
	if err := seedAdmin(ctx, pool, cfg); err != nil {
		return err
	}
	// Optional startup forge-connection seed for the seed admin. Runs after the
	// admin seed (whose user it belongs to) and before the poller starts (so a
	// seeded repo is picked up on the first tick). A forge outage here is
	// non-fatal — it logs and skips, retrying on the next boot — but a DB error
	// aborts boot, same as the admin seed.
	if err := seed.ForgeConnection(ctx, q, svc, cfg); err != nil {
		return err
	}
	// Shared policy-aware credential vault: protected users use password-wrapped
	// DEKs; unprotected users use the master box with owner/kind AAD. HTTP handlers
	// and workers share this instance and its per-user DEK cache.
	vlt := vault.NewPostgres(box, pool)
	// Boot-unlock the seed admin so a headless deployment runs overnight autopilot
	// from the first boot: the DEK cache is empty after every restart, and without
	// this a protected seed admin would sit locked until an interactive login.
	// Off accounts skip unlock. A protected seed admin whose vault cannot be
	// unlocked at boot is a broken bootstrap, matching the other seed
	// steps' loud-on-misconfig stance. First boot creates the vault here; a later
	// boot re-derives it and lazily rewraps any legacy master-sealed secret to the DEK.
	if err := seed.UnlockAdminVault(ctx, q, vlt, cfg); err != nil {
		return err
	}
	// Optional startup Anthropic-token seed for the seed admin (dev convenience:
	// survives `docker compose down -v` so the token need not be re-pasted). Runs
	// after the admin seed (whose user it belongs to) and the boot-unlock (so it can
	// seal for its current mode). Create-only and format-checked only — it seeds
	// the operator's EXISTING token, never mints a credential, never does a live
	// network check, and never logs the value. A DB error or malformed token aborts boot;
	// an already-present token is left untouched.
	if err := seed.AnthropicToken(ctx, seed.NewPostgresSecretStore(pool), vlt, cfg); err != nil {
		return err
	}
	// Optional startup Slack-settings seed (UZI_SEED_SLACK_*): create-only
	// app_settings rows — tokens sealed at rest, slack_enabled flipped on, and
	// optionally public_base_url — so a fresh `down -v` stack comes up
	// Slack-configured from .env while the admin UI stays the editable source of
	// truth afterwards (unlike the SLACK_* overlay, which pins and greys the
	// fields). No network validation at boot: a bad token surfaces as the socket
	// manager's failed connect. DB or seal errors abort boot; existing rows are
	// left untouched. Runs before the manager goroutine starts, and the cache is
	// invalidated so its first read sees the seeded rows.
	if err := seed.SlackSettings(ctx, q, box, cfg); err != nil {
		return err
	}
	// Upstream-release-check seed (PRD #836 M2): create-only, so an admin's later
	// "off" flip is never re-enabled on reboot. DB or seal errors abort boot; the
	// shared Invalidate below covers it so the cache's first read sees the seeded rows.
	if err := seed.ReleaseCheckSettings(ctx, q, box, cfg); err != nil {
		return err
	}
	settingsCache.Invalidate()

	// Claim gating + claim-time token open share the same vault instance the HTTP
	// handlers hold (PRD #32 M3): a locked owner's runs stay queued instead of
	// claiming, and a 'dek'-sealed Anthropic token opens only while unlocked. wsvc
	// is built above (ahead of the Slack setup that needs it); vlt just above.
	wsvc.SetVault(vlt)

	// Instance settings (PRD #46): gate the judge terminal-funnel enqueue on the
	// global judge_enabled kill-switch and ride the judge model into the claim.
	wsvc.SetSettings(settingsCache)
	// Run-health detector settings (PRD #47): the sweeper reads the runtime-tunable
	// health thresholds from the same settings cache the HTTP handlers hold, so an
	// admin change takes effect within the cache TTL. Nil would disable detection;
	// wiring it here turns it on with the compiled-in defaults.
	wsvc.SetHealthSettings(settingsCache)
	// Docker-worker repo allowlist (PRD #89 M-allow): the claim gate reads which repos
	// a docker-enabled worker may claim runs for from the same settings cache, so an
	// admin change takes effect within the cache TTL. This is the accepted-risk
	// likelihood control for the non-rootless DinD tier — a docker worker fail-closes
	// (claims no repo-bearing run) for any repo not on the list. Non-docker workers are
	// unaffected.
	wsvc.SetDockerAllowlist(settingsCache)
	wsvc.SetEffectiveDockerTier(cfg.WorkerDockerEnabled)

	// Capability-aware scheduling kill-switch (PRD #84 Decision 13): the claim gate reads
	// it from the same settings cache, so an admin flip takes effect within the cache TTL.
	// Default ON — a docker-needing run is claimable only by a docker-capable worker; OFF
	// reverts to best-effort claiming while the docker allowlist above stays enforced.
	wsvc.SetCapabilitySettings(settingsCache)

	// Ephemeral-worker kill-switch (PRD #1906 M5): the health detector reads it so a queued
	// profile-bound run says provisioning is off, rather than waiting on a lane worker that the
	// provisioner will never create.
	wsvc.SetEphemeralSettings(settingsCache)
	// Worker hibernation kill-switch (PRD #4205): admission and the disable-wake pass read it.
	wsvc.SetHibernationSettings(settingsCache)
	// Automatic idle-worker hibernation (issue #4207): the pass reads worker_hibernation_auto and
	// worker_hibernation_idle_after on top of the kill-switch above.
	wsvc.SetHibernationAutoSettings(settingsCache)
	// Issue #4395: with the active-snapshot kill switch on, memory-authority loss is never
	// persisted, so the surplus pool policy treats memory authority as unknown.
	wsvc.SetActiveSnapshotDisabled(cfg.ActiveSnapshotDisabled)
	// Issue #1965: a profile-bound run on a deployment without the lane says so instead of waiting.
	wsvc.SetIsolatedLaneEnabled(cfg.IsolatedLaneEnabled())
	// PRD #2006 / #4212: the lease (lease entry on a worker-reported terminal, lease-arm claims; 0
	// disables) is read per decision from the settings cache set just above, never snapshotted.

	// Completion-interlock rollout switch (PRD #1226 M1, D1): createRun reads it from the
	// same settings cache to decide whether to stamp completion_contract_version=1 on a new
	// issue run, so an admin flip takes effect within the cache TTL. Default ON for
	// unseeded Claude and Codex issue runs (issue #1626); an explicit
	// "false" is the admin kill-switch, and a cold read error still creates a legacy run.
	wsvc.SetCompletionInterlockSettings(settingsCache)

	// Completion-interlock permit transaction (PRD #1226 M2, D4): the permit-gated completion
	// (completeRunWithPermitLease) consumes the permit and writes `completed` atomically through a pgx
	// transaction opened on the shared pool. A nil beginner is fail-closed (an interlocked
	// completion errors rather than completing non-atomically), so this wiring is what lets an
	// interlocked run complete at all.
	wsvc.SetTxBeginner(pool)
	wsvc.StartPrerequisiteClosures(ctx)
	// Checkpoint-ref retention (PRD #1810): the per-run SESSION advisory lock that serialises
	// every forge write against a retained checkpoint ref pins its connection from this pool. A
	// nil pool is fail-safe (every retained ref is kept, nothing is deleted).
	wsvc.SetRetentionLockPool(pool)

	// Codex production oauth-exchange client (PRD #1171 M1), ships DARK. Wire the API-owned
	// codexauth.Client into the coordinated refresher so a worker /codex/refresh route can
	// actually rotate a subscription login; without it CoordinatedCodexRefresh fails closed
	// (ErrCodexRefreshNoClient) and no route ever touches the provider. The endpoint,
	// provider name and client id are the compiled-in provider defaults
	// (codexauth.NewClient) — NEVER from a claim, model, repo, saved label or callback. Tests
	// inject a fake through WithHTTPDoer; production takes the fixed defaults.
	//
	// The refresh-only deadline (codexRefreshTimeout) is the innermost of a
	// nested budget that keeps the WHOLE worker → API → provider → durable-commit → callback
	// round trip UNDER the pinned app-server 10-second external-auth callback deadline
	// (PRD #1147 M2 B6):
	//
	//	app-server external-auth callback deadline ......... 10s   (pinned, provider-imposed)
	//	future worker callback deadline ...................... 9s   (callback implementation is
	//	                                                           outside this Phase-1 unit)
	//	worker → API HTTP timeout ............................. 8s   (agent WorkerClient)
	//	API route handling timeout .......................... 7.5s   (worker_codex.go)
	//	coordinated-refresh lease ............................. 7s   (codexrefresh.go)
	//	oauth exchange (codexRefreshTimeout) .................. 5s   (the callback's only
	//	                                                           provider network call)
	//
	// Each outer layer therefore has actual response/cancellation margin. A timeout keeps
	// the logical operation id and observed generation unchanged so reconciliation retries
	// the same operation instead of blindly starting another exchange.
	wsvc.SetCodexRefresh(codexauth.NewClient(
		codexauth.WithPerRequestTimeout(codexProviderRequestTimeout),
		codexauth.WithRefreshTimeout(codexRefreshTimeout),
	))

	// Browser live-event hub (M5): workersvc broadcasts persisted run events to
	// it, and the WS handler fans them out to subscribed browsers. In-process and
	// stateless — every event is already durable in the DB.
	liveHub := hub.New()

	// Slack run-notifier (PRD #25 M3): a Broadcaster that turns run state
	// transitions into per-owner DMs. It shares the workersvc broadcast seam with
	// the WS hub via MultiBroadcaster, so a persisted transition fans out to both
	// the browser and Slack. PublishState never blocks (it enqueues); a Slack
	// failure is logged redacted and never affects the run. Unconfigured users are
	// dropped silently, so this is a strict no-op until linking is set up.
	const notificationUserCap = notifysvc.DefaultUserCap
	// PRD #4123: one read-only weekly-limit block source for the run DTO and Slack park lines.
	weeklyLimits := weeklylimit.NewLoader(wsvc)
	slackNotifier := slacksvc.NewNotifier(
		q,
		slackPoster,
		settingsCache.PublicBaseURL,
		slog.Default(),
		// PRD #1189 M4: the near-timeout DM names the run's wall-clock deadline (needs the
		// instance RUN_TIMEOUT for a run on the global default) and offers the `run extend`
		// command with a duration within the per-request maximum and the run's remaining total-time room
		// (nothing when extending is disabled, cap 0).
		slacksvc.WithNotificationUserCap(notificationUserCap),
		slacksvc.WithRunTimeout(cfg.RunTimeout),
		slacksvc.WithRunWallCeiling(cfg.RunWallCeiling),
		slacksvc.WithExtensionCap(settingsCache.RunExtensionCapSeconds),
		// PRD #4123: the seven_day / weekly-reserve park lines append the next-claim switch
		// reason and the fix command, computed by the same weeklylimit function the run DTO uses.
		slacksvc.WithWeeklyLimit(weeklyLimits.ForRunID),
		slacksvc.WithDeliveryVerifier(slackDelivery),
		// PRD #4849: per-owner notification preferences (Card only, Off) and the markers a held-back
		// post leaves.
		slacksvc.WithNotifyPrefs(q),
		// Issue #4952: the live card reads the owner's Show run details preference. Without it every
		// active card renders compact, so an owner who opted in would silently lose the details.
		slacksvc.WithCardDetails(q),
		// PRD #4850: a fresh boot id per process start. It is the owner_instance of every quiet-hours
		// summary this process claims, so a claim a previous process left in flight is resolved by
		// its state at the next start (claimed: failed_definite, sending: ambiguous) and never sent
		// twice. The scheduler (quiet-hours flush, decision retry) stays off without it.
		slacksvc.WithBootID(uuid.New()),
		// PRD #4850 M2: the daily digest reads the owner's open decisions and 7-day usage through the
		// same request-free viewer reads as the App Home. Without it the scheduler selects no digest.
		// The source's run reader is bound by SetHandler below, before slackNotifier.Run starts the
		// scheduler (which exists only inside Run), so no digest read precedes the binding.
		slacksvc.WithDigestSource(slackHomeSrc),
	)
	// Live run card (PRD #4845): an inbound gate or answer, and a Slack link confirmation, mark the
	// run for the card writer. All three are non-blocking.
	slackGate.SetOnDecision(slackNotifier.MarkDecision)
	slackReplier.SetOnDecision(slackNotifier.MarkDecision)
	slackGateModals.SetOnDecision(slackNotifier.MarkDecision)
	slackQuestions.SetOnDecision(slackNotifier.MarkDecision)
	slackCards.SetOnDecision(slackNotifier.MarkDecision)
	slackCards.SetOnRefusalRefresh(slackNotifier.RequestRefusalRefresh)
	slackLinker.SetOnLinkConfirmed(slackNotifier.OnLinkConfirmed)
	// Slack App Home (PRD #4848): every card mark above Telemetry (state, health, gate or question,
	// decision), the card sweep's status, terminal and invalidated marks, and an anchor invalidation
	// mark the owner's Home (retry, wake, link-confirm and telemetry-drift marks do not), and a run
	// that moved to a replacement root drops its cached thread permalink and marks the Home. Both are
	// registered before slackNotifier.Run starts the goroutines that call them, and both only enqueue.
	slackNotifier.SetHomeMarker(slackHome.MarkRun)
	slackNotifier.OnAnchorMoved(func(runID uuid.UUID, _, _ store.SlackRunMessage) { slackHome.AnchorMoved(runID) })

	// An accepted threaded answer asks the notifier to refresh the question card (PRD #4847).
	slackReplier.SetQuestionCardPublisher(slackNotifier)
	slackQuestions.SetQuestionCardPublisher(slackNotifier)
	// A re-card or close reconciles a stuck Slack gate claim first (PRD #4847 module 3).
	slackNotifier.SetGateClaimer(gateSubmitter{wsvc, q})
	// Notifications write seam (PRD #46 M2): the one place that creates notification
	// rows. It persists the row first, then delivers best-effort through slackNotifier
	// (reusing its per-user opt-in gating + drain goroutine via a separate queue). The
	// in-app inbox read path is retired (PRD #1650 D1), so the table is a pruned,
	// event log with durable halt delivery; the Slack DM is what
	// the user sees. Every producer below (handler, poller detectors, scheduler,
	// reconcilers, usage engine) calls notifier.Notify or one of its helpers.
	notifier := notifysvc.New(q, slackNotifier, notificationUserCap, slog.Default())
	// Slack redelivery (issue #1675): the halt DMs opt into durable delivery, and this
	// re-enqueues the ones whose in-memory enqueue was dropped or whose post failed, via the
	// sweeper pass registered below.
	redeliverer := notifysvc.NewRedeliverer(q, slackNotifier, slog.Default(), notifysvc.WithRedeliveryUserCap(notificationUserCap))

	// Wire the mid-flight mr_rework abort (#853): when the MR-close watcher observes a
	// merge/close, cancel any in-flight rework for that MR through workersvc's cancel path.
	svc.SetReworkCanceller(wsvc)
	// Wire the early-polling terminal-target cancel (#4616): the poller stops active ci_fix /
	// mr_rework runs whose bound MR merged or closed (workersvc re-validates under row locks).
	svc.SetTerminalTargetCanceller(wsvc)

	// A failed run lands no notification row (PRD #1650 D2): the slacksvc failed-run DM
	// (notifier_state.go) reaches Slack-linked users, and the run page plus the Runs list
	// carry the signal for everyone else.
	wsvc.SetBroadcaster(workersvc.MultiBroadcaster{liveHub, slackNotifier})

	// Admin-health loop-beat registry (PRD #1484 M2, D8): ONE registry, built here before
	// the four background loops so each can be Registered with its effective interval and
	// handed a plain func(){ healthBeats.Beat("<name>") }. It is a leaf held by the SHARED
	// healthsvc.Service (built below and injected into both the handler and the once-a-minute
	// episode evaluator), so the endpoint and the evaluator see the SAME beats. No loop
	// package imports healthsvc — each only receives a callback.
	healthBeats := healthsvc.NewBeatRegistry(time.Now)

	// Board column automation (PRD #12): reacts to run status changes with
	// forge-first label moves, plus a reconcile loop that retries moves a down
	// forge dropped. Wired into workersvc as the status-change hook and run as its
	// own goroutine, isolated from the liveness sweep so a stalled forge never
	// delays worker-loss recovery.
	lifecycle := runlifecycle.New(q, svc, cfg.FrontendOrigin)
	// Project a successful uzi-originated column move onto a linked GitHub Projects
	// v2 Status (PRD #364 M5), best-effort. The same service backs the drag handler.
	lifecycle.SetProjector(projectSync)
	// Usage fold (#4700 M2): the lifecycle also kicks a per-run materialization on a terminal
	// status; the returned sweeper pass is the safety net registered with sweeper.New below.
	usageFolder := store.NewUsageFolder(pool, store.UsageFolderOptions{})
	usageFoldPass := wireUsageFolder(wsvc, lifecycle, usageFolder)
	// Admin-health loop-beat: the run-lifecycle reconciler is one of the four loops (M2).
	lifecycle.SetBeat(func() { healthBeats.Beat("lifecycle") })
	healthBeats.Register("lifecycle", lifecycle.Interval())

	// Background sync engine: pulls forge changes into the issue cache for every
	// enabled repo. Its lifetime is tracked so shutdown waits for it before the
	// pool is closed (a mid-tick query must not race pool.Close).
	engine := poller.New(svc, q, cfg.ForgePollInterval, cfg.ForgeReconcileEvery)
	forgeHealth := wireForgeSync(engine, time.Now)
	// Floor the per-tick deadline at the forge HTTP timeout so a poll interval shorter
	// than a single forge call (the e2e harness pins 2s, under the 15s default) can't
	// cancel an in-flight sync call — decouples the tick DEADLINE from the poll cadence
	// (issue #139).
	engine.SetForgeTimeout(cfg.ForgeHTTPTimeout)
	// Durable first-import status (issue #4399): the poller claims and settles the
	// import a repo enable records, so the enable request never imports itself.
	engine.SetImportStateStore(q)
	// Autopilot (PRD #19 M4): the poller's post-sync detector turns an autopilot-label
	// application on a PRD issue into an auto_approve run for the mapped consenting
	// user (or one explanatory issue comment). Wired post-construction like the other
	// optional poller collaborators; run creation reuses workersvc's manual-start path
	// (same state machine and gates) and the label comes from the settings cache.
	engine.SetAutopilot(poller.NewAutopilot(q, wsvc, settingsCache))
	// CI status sync (PRD #6): the poller tick also refreshes the pipeline-status
	// cache (default branch + watched run branches). CI_WATCH_MAX_REFS=0 disables it
	// (and the badges + Fix CI), preserving today's behaviour.
	engine.SetPipelineWatch(cfg.CIWatchRunWindow, cfg.CIWatchMaxRefs)
	// CI-autofix (PRD #71 M6): the poller's post-pipeline-sync detector turns an
	// eligible failing agent-MR branch into an automatic ci_fix run (or one halt
	// comment), through the same workersvc create path the manual "Fix CI" button uses
	// and the M4 loop-guard ledger. Activation is gated by an admin global kill-switch
	// (settings ci_autofix_enabled, default ON), read fail-closed inside the detector
	// (PRD #914), plus the per-user opt-in (users.ci_autofix_enabled) and the
	// pipelineMaxRefs>0 gate. notifier sends the halt DM (and records its row).
	engine.SetCIAutoFix(poller.NewCIAutoFix(q, wsvc, notifier, settingsCache, cfg.CIFixMaxJobs, cfg.CIFixLogTailBytes, cfg.CIAutofixMaxAttempts, cfg.CIAutofixConfigPaths))
	// MR review watcher (PRD #700 M3): the poller's post-SyncMRStates detector turns an
	// opted-in completed run's MR that gained new review comments on a green head
	// pipeline into an automatic mr_rework run, through the workersvc create path and
	// the M3 loop-guard ledger. Wired unconditionally — the instance kill-switch is
	// simply NOT wiring it; the admin kill-switch (settings mr_rework_enabled, default
	// on), the per-user opt-in (users.mr_rework_enabled, default on), the per-MR cap and
	// the pipelineMaxRefs>0 gate control activation. The literal 5 mirrors
	// settings.DefaultMrReworkCap (the admin-read fallback used only on a cap-read
	// error); the review-landed quiet-period debounce (Decision 6) is now the
	// MR_REVIEW_QUIET_PERIOD knob (cfg.MRReviewQuietPeriod, default 3m; PRD #966 M6).
	engine.SetMRReviewWatch(poller.NewMRReviewWatch(q, wsvc, wsvc, notifier, settingsCache, 5, cfg.MRReviewQuietPeriod))
	// Reverse GitHub Projects v2 sync (PRD #364 M6): a per-tick poller sibling for
	// GitHub synced repos that reads item Statuses, diffs each against the stored
	// marker, and writes the matching column label via AutoMove for GitHub-side
	// changes. Wired unconditionally — the instance kill-switch is simply NOT wiring
	// it; the per-repo link row + the settings kill-switch gate activation.
	engine.SetProjectReverseSync(projectSync)
	// Admin-health loop-beat: the forge poller is one of the four loops (PRD #1484 M2).
	engine.SetBeat(func() { healthBeats.Beat("poller") })
	healthBeats.Register("poller", engine.Interval())

	// Run-liveness sweeper (sibling of the poller). Boot runs one orphan sweep
	// immediately, then the goroutine sweeps on its own interval. Both lifetimes
	// are awaited on shutdown before the pool closes.
	//
	// It also carries PRD #58's pending-join-token expiry, which bounds how long a
	// sealed, undelivered token sits at rest under UZI_SECRET_KEY. That pass is
	// wired UNCONDITIONALLY — deliberately NOT behind cfg.WorkerHostingEnabled: a
	// stack that provisioned hosted workers and then turned hosting off is exactly
	// the one whose tokens would otherwise never be swept. Riding this existing
	// ticker (rather than a goroutine of its own) also keeps the flag-off footprint
	// to one indexed UPDATE that matches nothing on a stack with no hosted workers.
	// PRD #529 M2 ephemeral worker auto-provisioner, wired as a sweeper pass below.
	// Shares the sweep ticker (like the hosted-token expiry pass) and takes the pool,
	// store, box and settings cache already in scope, plus the ephemeral cap + default
	// size knobs.
	ephemeralProv := hostedsvc.NewEphemeralProvisioner(pool, q, box, settingsCache, hostedsvc.EphemeralConfig{
		WorkerAffinityGrace:     cfg.WorkerAffinityGrace,
		WorkerStaleRequeueGrace: cfg.WorkerStaleRequeueGrace,
		WorkerAffinityCeiling:   cfg.WorkerAffinityCeiling,
		// PRD #3522: the weekly usage reserve's freshness window for provisionOne's recheck.
		UsagePollInterval:      cfg.UsagePollInterval,
		CodexUsagePollInterval: cfg.CodexUsagePollInterval,
		// Issue #1965: lane workers are provisioned only where the chart enabled the lane.
		IsolatedLaneEnabled: cfg.IsolatedLaneEnabled(),
		DockerEnabled:       cfg.WorkerDockerEnabled,
		ProvisionDeadline:   cfg.EphemeralProvisionDeadline,
		SaturationDelay:     cfg.EphemeralSaturationDelay,
		BackgroundGrace:     cfg.WorkerBackgroundGrace,
		// PRD #4212: the per-user cap, default size and lease are admin settings the provisioner
		// reads per pass from settingsCache (env overlay included), not config here.
	})

	// PRD #4205 M5: the demand-wake pass. Shares the claim knobs ClaimRun uses so its demand query
	// agrees with what a woken worker could claim.
	hibernationWaker := hostedsvc.NewHibernationWaker(q, wsvc, settingsCache, hostedsvc.HibernationWakerConfig{
		WorkerAffinityGrace:     cfg.WorkerAffinityGrace,
		WorkerStaleRequeueGrace: cfg.WorkerStaleRequeueGrace,
		WorkerAffinityCeiling:   cfg.WorkerAffinityCeiling,
		WorkerHeartbeatStale:    cfg.WorkerHeartbeatStale,
		BackgroundGrace:         cfg.WorkerBackgroundGrace,
	})

	capacitySampler, err := workersvc.NewCapacitySampler(pool, cfg.WorkerHeartbeatStale)
	if err != nil {
		return err
	}

	// History retention (issue #4695): off unless UZI_HISTORY_RETENTION is set (24h or more).
	historyRetention := historyretention.New(pool, cfg.HistoryRetention)

	sweepPasses := []sweeper.Pass{
		sweeper.Pass{
			Name: "vault_browser_slots_expired",
			Run: func(ctx context.Context) (int64, error) {
				return q.DeleteExpiredVaultBrowserSlots(ctx, store.DeleteExpiredVaultBrowserSlotsParams{
					ObservedAt: pgtype.Timestamptz{Time: time.Now(), Valid: true}, BatchSize: 256,
				})
			},
		},
		sweeper.Pass{
			Name: "hosted_tokens_expired",
			Run: func(ctx context.Context) (int64, error) {
				return hostedsvc.ExpirePendingTokens(ctx, q, cfg.HostedTokenTTL)
			},
		},
		// Browser-brokered CLI login requests (PRD #64 M5) are short-lived (~5 min) but
		// nothing deletes them once expired. The start handler sweeps opportunistically;
		// this rides the same ticker so a stack no one has logged in through recently
		// still gets its expired rows cleared, folding into the existing goroutine rather
		// than spawning its own.
		sweeper.Pass{
			Name: "cli_auth_requests_expired",
			Run: func(ctx context.Context) (int64, error) {
				return q.DeleteExpiredCLIAuthRequests(ctx)
			},
		},
		// OAuth authorize requests (PRD #1910 M2) are pending for 5 minutes, and an approved one
		// carries a 60 s authorization code. The authorize handler sweeps opportunistically;
		// this rides the same ticker. DeleteExpiredOAuthAuthorizeRequests keeps approved and
		// redeemed rows until their code expired more than 10 minutes ago, so M3's code replay
		// detection still recognises a recently redeemed code.
		sweeper.Pass{
			Name: "oauth_authorize_requests_expired",
			Run: func(ctx context.Context) (int64, error) {
				return q.DeleteExpiredOAuthAuthorizeRequests(ctx)
			},
		},
		// Stranded issue-filing claims (PRD #68 M3): a file handler killed after the
		// claim (filing_since set) but before it settled leaves a row that blocks the
		// coordinate forever. This DELETEs claims older than the clamped cutoff (>= 2x
		// ForgeHTTPTimeout, config.go) so a slow-but-alive CreateIssue is never reaped
		// mid-flight. 0 disables the sweep. Rides this ticker rather than its own
		// goroutine, like the passes above.
		sweeper.Pass{
			Name: "issue_filing_claims_stranded",
			Run: func(ctx context.Context) (int64, error) {
				if cfg.IssueFilingStuckTimeout <= 0 {
					return 0, nil
				}
				cutoff := time.Now().Add(-cfg.IssueFilingStuckTimeout)
				return q.SweepStrandedRecommendationClaims(ctx, pgtype.Timestamptz{Time: cutoff, Valid: true})
			},
		},
		// Stranded incidental-finding filing claims (PRD #333 M5): the finding sibling of
		// the pass above. A FileFinding killed after ClaimFindingForFiling (status='filing')
		// but before it settled/reverted leaves the coordinate `filing` forever — both
		// ClaimFindingForFiling and DismissFinding guard status='open', so nothing else can
		// move it. This resets it to `open` past the SAME clamped cutoff (>= 2x
		// ForgeHTTPTimeout) so a slow-but-alive CreateIssue is never reset mid-flight. Reuses
		// IssueFilingStuckTimeout (identical semantics — no new knob); 0 disables it.
		sweeper.Pass{
			Name: "finding_filing_claims_stranded",
			Run: func(ctx context.Context) (int64, error) {
				if cfg.IssueFilingStuckTimeout <= 0 {
					return 0, nil
				}
				cutoff := time.Now().Add(-cfg.IssueFilingStuckTimeout)
				return q.SweepStrandedFilingFindings(ctx, pgtype.Timestamptz{Time: cutoff, Valid: true})
			},
		},
		// Product-revoke sweep (PRD #1908 D14): cancels non-terminal jobs whose creating product
		// token was explicitly revoked, whose product is disabled or deleted, or whose owner is
		// deactivated, through the existing cancel path. Token expiry alone never cancels. It
		// runs before the ephemeral provision pass so a revoked queued job is cancelled before a
		// worker is provisioned for it in the same tick.
		sweeper.Pass{
			Name: "job_product_revoke_cancel",
			Run:  wsvc.CancelRevokedProductJobs,
		},
		// Ephemeral worker auto-provisioning (PRD #529 M2): find unplaceable queued runs
		// of opted-in users and spin one run-bound ephemeral hosted worker each, capped
		// and concurrency-safe. Rides this ticker like the passes above rather than a
		// goroutine of its own. Flag-off footprint is one settings read: the pass returns
		// immediately unless the instance kill-switch (ephemeral_workers_enabled) is on.
		// Worker hibernation settle pass (PRD #4205): withdraws overdue preparations, paces
		// wakes after the setting is switched off, settles waking workers and flags an
		// unconfirmed wake. Unconditional: waking a sleeper never depends on the setting.
		sweeper.Pass{
			Name: "worker_hibernation_settle",
			Run:  wsvc.HibernationSettlePass,
		},
		// Automatic idle-worker hibernation (issue #4207). It sits AFTER the settle pass so a wake that
		// settled this tick has already stamped last_wake_settled_at (its grace anchor) before idle
		// workers are listed, and BEFORE the demand wake so a worker admitted here is seen as
		// preparing by the wake pass rather than racing it. It is gated inside the pass on
		// worker_hibernation_enabled AND worker_hibernation_auto and runs at most once a minute.
		sweeper.Pass{
			Name: "worker_hibernation_auto",
			Run:  wsvc.HibernationAutoPass,
		},
		// Hibernation demand wake (PRD #4205 M5): wakes a sleeping worker for a queued run no online
		// worker can claim. It MUST run BEFORE ephemeral_workers_provision so sleeping capacity is
		// used first and provisioning sees the recorded wake that suppresses a duplicate worker.
		// Unconditional: it runs whatever ephemeral_workers_enabled and worker_hibernation_enabled say.
		sweeper.Pass{
			Name: "worker_hibernation_wake",
			Run:  hibernationWaker.WakePass,
		},
		sweeper.Pass{
			Name: "ephemeral_workers_provision",
			Run:  ephemeralProv.ProvisionPass,
		},
		// Unservable-ephemeral job failure (PRD #1908 D-A2). A run-bound ephemeral worker that
		// registered without job_runner_v1, or never registered by the provision deadline, can
		// never serve its kind='job' run; this fails the still-queued, unclaimed job (typed
		// fail_origin) and deletes the worker in one transaction so the gap trigger cannot
		// re-provision for it forever. It MUST run BEFORE the reap pass below, which would
		// otherwise delete a never-booted worker silently and leave the job queued.
		// UNCONDITIONAL (not gated on the ephemeral kill-switch), like the reap.
		sweeper.Pass{
			Name: "ephemeral_job_unservable_fail",
			Run: func(ctx context.Context) (int64, error) {
				return wsvc.FailJobsWithUnservableEphemeral(ctx, cfg.EphemeralProvisionDeadline)
			},
		},
		// Job wall-clock backstop (PRD #1908 D-E). A job never parks at its wall (the wall-park
		// passes exclude it), so a claimed or running job past its budget plus a grace, whose
		// runner died or wedged, is failed with fail_origin='run_timeout'.
		sweeper.Pass{
			Name: "job_wall_backstop",
			Run: func(ctx context.Context) (int64, error) {
				return wsvc.FailJobsPastWallDeadline(ctx, cfg.RunTimeout)
			},
		},
		// Ephemeral worker orphan/failure GC backstop (PRD #529 M5, Decision 6). Deletes
		// ephemeral workers that can no longer make progress — owning run terminal/absent,
		// never booted past the provision deadline, or idle-stolen by a sibling — all
		// busy-guarded. UNCONDITIONAL by design: unlike the provision pass it is NOT gated on
		// the kill-switch, so a stack that turned the feature off after provisioning still
		// reaps its orphans. Flag-off footprint is one indexed DELETE that matches nothing.
		sweeper.Pass{
			Name: "ephemeral_workers_reap",
			Run:  ephemeralProv.ReapPass,
		},
		// Failed-run checkpoint salvage (PRD #1867): records failed runs on the
		// UZI_SALVAGE_FORGES forges, creates their run-scoped refs/uzi-salvage/<run-id>
		// (create-only: it never deletes or moves a branch checkpoint or recovery ref) and
		// CAS-deletes each salvage ref once it expires. It runs serially on this tick before
		// the run-liveness sweep, at most 5 broker items per pass, and holds the tick for at
		// most its 10s pass budget plus up to 5s for the detached outcome write of the item
		// in flight when the budget runs out. That is salvage's own share of the tick; other
		// passes on it (e.g. the checkpoint-retention reconcile, PRD #1810) add theirs. Always
		// registered: with the setting empty and no rows it is two empty SELECTs and no
		// forge call.
		sweeper.Pass{
			Name: "run_salvage",
			Run:  wsvc.SweepSalvage,
		},
		// Held-work publication cleanup (issue #2545): reconcile of unknown creates and deletes, the
		// retention expiry of acknowledged refs and the orphan delete of never-acknowledged ones.
		// ALWAYS registered: UZI_HELD_PUBLICATION gates only new step A and B work, never cleanup,
		// so refs already published are still released with the switch off.
		sweeper.Pass{
			Name: "held_publication",
			Run:  wsvc.SweepHeldPublications,
		},
		// Terminal preservation (issue #4007): reconcile of unknown publications and stale-bound rows
		// for the refs/uzi-terminal refs; its retire lane is compiled in but disabled
		// (terminalRetirementEnabled). ALWAYS registered and effect-inert when nothing is due: one
		// bounded, indexed due-row query, no credential resolution, no forge call, no row write.
		// It never touches run_held_publications, which SweepHeldPublications alone owns.
		sweeper.Pass{
			Name: "terminal_preservation",
			Run:  wsvc.SweepTerminalPreservations,
		},
		// Server-side plan reject fan-out replay (#4868): completes the terminal fan-out (broadcast,
		// judge, scope settle, checkpoint retention) of a reject whose COMMIT reply was lost, from
		// the durable server_side_reject_fanouts marker. Independent of the run-liveness sweep and
		// bounded: the pass returns within its 10s budget whatever one marker does, and a marker
		// still running at the budget makes later ticks skip instead of stacking. Effect-inert when
		// no marker is due: one bounded, indexed SELECT.
		sweeper.Pass{
			Name: "server_side_reject_fanout_replay",
			Run:  wsvc.ReplayRejectFanOutsPass,
		},
		// Run environment retired versions (PRD #4416 M2): deletes retired and pending-deletion
		// secret versions no held run holds a receipt for, then the variable identities nothing
		// references. ALWAYS registered and effect-inert when there is nothing to sweep: one
		// bounded owner scan. It locks only the owner's users row (FOR SHARE NOWAIT, a busy owner
		// is skipped) and never a run or a custody row.
		sweeper.Pass{
			Name: "run_env_retired_sweep",
			Run:  wsvc.SweepRunEnvRetired,
		},
		// Prerequisite closure always advances existing rows, regardless of admission knobs.
		// Its extra share before run liveness is at most a 10s pass plus a 5s in-flight
		// durable outcome tail (15s), independent of WorkerHeartbeatStale and RunTimeout.
		// Prior pass costs and the tick cadence add to this; this is no pin-latency promise.
		sweeper.Pass{
			Name: "prerequisite_closure",
			Run:  wsvc.SweepPrerequisiteClosures,
		},
		// Stale fetch reservations (PRD #1906 M3): a reservation older than
		// fetchctl.StaleReservationAge belongs to a fetch whose fetcher crashed or lost its
		// Complete; its bytes and concurrency slot go back to the run. Always registered:
		// with no profile-bound runs it is one UPDATE matching nothing.
		sweeper.Pass{
			Name: "fetch_reservations_stale",
			Run:  fetchctl.New(pool, settingsCache).SweepStale,
		},
		// Job files (PRD #1909 M1): release stale reservations, move a finished job's files to
		// 'available' with the retention clock, and expire unattached/available files past
		// expires_at (chunks deleted, row kept). Always registered: with no job files it is three
		// statements matching nothing.
		sweeper.Pass{
			Name: "job_files_sweep",
			Run:  jobFiles.SweepPass,
		},
		// Durable Slack halt DMs (issue #1675): claim up to 50 notifications whose DM was never
		// confirmed delivered (last attempt older than notifysvc.SlackRetryAfter, under
		// notifysvc.MaxSlackAttempts) and re-enqueue them on the notifier. Always registered:
		// with no pending durable rows it is one UPDATE matching nothing.
		sweeper.Pass{
			Name: "notification_slack_redeliver",
			Run:  redeliverer.Pass,
		},
		// Worker capacity samples (issue #4693): record at most one row per worker per
		// five-minute bucket, under a cross-replica session advisory lock and a 2 s total
		// deadline (up to 4 batches of 1000 per tick). Always registered: once every worker
		// is sampled for the bucket it is one statement inserting nothing.
		sweeper.Pass{
			Name: "worker_capacity_samples",
			Run:  capacitySampler.Pass,
		},
		// History retention (issue #4695): opt-in age-based deletion of recorded history under
		// a cross-replica session lock and a 2 s client budget. Registered but inert while
		// UZI_HISTORY_RETENTION is unset (the pass returns before touching the database). It
		// sits before the usage fold pass, which must stay the LAST registered pass.
		sweeper.Pass{
			Name: "history_retention",
			Run:  historyRetention.Pass,
		},
		// Usage fold safety net (#4700 M2): registered LAST so a slow fold lane (it can spend up to
		// its 5 s parent deadline per tick) delays no other extra pass. sweeper.Engine.runOnce
		// runs every extra pass BEFORE the run-liveness Sweep (Boot included), so the fold pass
		// can still delay that sweep: by its 5 s parent deadline plus a detached cleanup rollback
		// that runs after it (at most 2 s, store.usageFolderRollbackTimeout), so about 7 s.
		usageFoldPass,
	}
	// Stored analytics documents (issue #4771): inserted immediately before the last pass, so the
	// usage fold pass stays last. The pass only schedules a background build and returns at once, so
	// it delays no other pass. Nothing is constructed or registered when the setting is 0.
	var analyticsPrecompute *analyticsprecompute.Scheduler
	sweepPasses, analyticsPrecompute = wireAnalyticsPrecompute(ctx, pool, cfg.AnalyticsSnapshotInterval, sweepPasses, cfg.HistoryRetention)
	if analyticsPrecompute != nil {
		// Registered after the deferred pool.Close, so it runs first (LIFO) on every return, the
		// early startup-error returns (TLS setup, listener bind) included. It cancels the process
		// context and joins any running build before the pool closes; Stop also makes later
		// Pass calls launch nothing. A Pass that raced the cancel and started a build before Stop
		// ran is still joined here, and that build fails fast on the cancelled context.
		// The calls are idempotent; the normal shutdown path below repeats them in its own order.
		defer func() {
			stop()
			analyticsPrecompute.Stop()
		}()
	}
	sweep := sweeper.New(wsvc, cfg.SweepInterval, sweepPasses...)
	// Admin-health loop-beat: the run-liveness sweeper is one of the four loops (PRD #1484
	// M2). Registered before Boot so the loops check has its baseline from api start.
	sweep.SetBeat(func() { healthBeats.Beat("sweeper") })
	healthBeats.Register("sweeper", sweep.Interval())
	sweep.Boot(ctx)

	// PAT least-privilege service + sweep (PRD #5). The service is shared by the
	// on-demand handler and the sweep; it reuses forgesvc to build a driver from a
	// stored connection. The sweep is the poller's/worker-sweeper's sibling: a Boot
	// pass back-fills reports for grandfathered (never-checked) connections right
	// after deploy, then it ticks on UZI_PRIVILEGE_CHECK_INTERVAL. 0 disables it
	// entirely (no boot pass, no loop).
	pcheck := privcheck.NewService(q, svc)
	// #66 D1 layer 2: wire the default-branch guardrail into the run-create service.
	// Late-injected here because pcheck is built after wsvc; *privcheck.Service
	// satisfies workersvc.RepoGuard via its GuardRepo method (M2).
	wsvc.SetRepoGuard(pcheck)

	h := handler.New(pool, q, cfg, box, svc, wsvc, pcheck, liveHub, settingsCache)
	h.SetWeeklyLimit(weeklyLimits)
	// PRD #4850: a preferences save that sets quiet hours fetches the owner's Slack time zone once
	// (the handler bounds the wait and skips an owner that already has an attempt for the current
	// Slack account), so the response carries the zone the hours will be read in. slackNotifier is
	// always built, so the hook is wired whether or not Slack is configured; it fetches only while
	// the integration is enabled (slackTZRefresher), and an owner with no confirmed Slack link never
	// reaches the fetch.
	h.SetSlackTZRefresher(slackTZRefresher(settingsCache.SlackEnabled, slackNotifier.RefreshUserTZ))
	// The Slack live run card reads the run detail through the handler, as the owner and trimmed
	// to what the card projects (PRD #4845). Set before slackNotifier.Run starts the card writer.
	slackNotifier.SetRunCardSource(slackCardSource{h: h, q: q})
	// The Slack App Home reads its owner's runs, open decisions and usage through the handler's
	// request-free viewer methods (PRD #4848), and the daily digest (WithDigestSource above) reads
	// the same decisions and usage through this one source. Bound before slackHome.Run and
	// slackNotifier.Run start (the digest scheduler exists only inside Run), so the first Home or
	// digest read already has its reader; the handler's link-change hook (the manual override and
	// account (de)activation) is set before the server accepts a request.
	slackHomeSrc.SetHandler(h)
	h.SetSlackLinkChangedHook(slackHome.LinkChanged)
	// External issue tracker connections and the repo link (PRD #4173 M4). The link and
	// the reconnect rule run in transactions on the pool. An empty allowlist
	// (ISSUE_TRACKER_ALLOWED_BASE_URLS) still boots: Connect then refuses every URL.
	itSvc := issuetrackersvc.New(q, box, cfg.IssueTrackerBaseURLAllowed, issuetracker.New).
		UseTransactions(pool, func(tx pgx.Tx) issuetrackersvc.Querier { return q.WithTx(tx) })
	h.SetIssueTrackerService(itSvc)
	// The same service is forgesvc's driver source for a linked repo's issue side (DL-5);
	// without it a linked repo fails closed.
	svc.SetIssueTrackerDrivers(itSvc)
	// DL-5: the services M2 left on their own forge factories resolve a linked repo's
	// issue side through forgesvc too; each fails closed for a linked repo without it.
	// provisionsvc needs none: enabling a linked repo only records column rows.
	wsvc.SetIssueSources(svc)
	lifecycle.SetIssueSources(svc)
	svc.SetMergedPredecessorRecovery(q, h.RecoveryService())

	var bgWG sync.WaitGroup
	bgWG.Add(6)
	go func() {
		defer bgWG.Done()
		engine.Run(ctx)
	}()
	go func() {
		defer bgWG.Done()
		sweep.Run(ctx)
	}()
	go func() {
		defer bgWG.Done()
		lifecycle.RunReconciler(ctx)
	}()
	go func() {
		defer bgWG.Done()
		slackManager.Run(ctx)
	}()
	go func() {
		defer bgWG.Done()
		slackNotifier.Run(ctx)
	}()
	// The App Home publisher's one goroutine (PRD #4848): every Home read, ledger write and
	// views.publish runs here. It starts after slackHomeSrc.SetHandler above, and returns when ctx is
	// cancelled, which bgWG.Wait joins on shutdown. Its first pass is the startup re-check that clears
	// any Home left populated by an earlier process.
	go func() {
		defer bgWG.Done()
		slackHome.Run(ctx)
	}()
	if cfg.PrivilegeCheckInterval > 0 {
		privSweep := privcheck.NewEngine(pcheck, cfg.PrivilegeCheckInterval)
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			// Boot pass runs INSIDE the goroutine (poller precedent), not on the
			// boot path: it makes forge network calls, so a slow/down forge at
			// deploy must not delay ListenAndServe or the /api/health endpoint (and
			// trip the compose healthcheck chain). Async still back-fills
			// grandfathered reports within seconds of a healthy forge.
			privSweep.Boot(ctx)
			privSweep.Run(ctx)
		}()
	} else {
		slog.Info("privilege sweeper disabled (UZI_PRIVILEGE_CHECK_INTERVAL=0)")
	}

	// Run scheduler (PRD #241): a time-driven run origin alongside autopilot. Each
	// tick it claims due run_schedules and fires each through the SAME shared
	// run-creation seam autopilot uses (workersvc), so every gate — uzi-label
	// eligibility, fresh forge fetch, active-run dedup, usage-limit park — is
	// inherited. It shares the same collaborators: workersvc creates the run, forgesvc
	// builds the driver from the stored connection, settingsCache resolves the uzi
	// label, notifysvc
	// delivers error notifications, and the vault gates the self_improve fire path
	// (PRD #590 M1) so a locked owner vault yields a benign skip. 0 disables it; the Boot pass runs inside the
	// goroutine (poller precedent) so a slow forge can't delay serve, and it makes a
	// schedule that came due while the api was down fire promptly after a restart.
	if cfg.SchedulerCheckInterval > 0 {
		scheduler := schedsvc.New(q, wsvc, svc, settingsCache, notifier, vlt, cfg.SchedulerCheckInterval, slog.Default())
		scheduler.SetIssueSources(svc)
		scheduler.SetCIRepair(schedsvc.CIRepairConfig{MaxJobs: cfg.CIFixMaxJobs, LogTailBytes: cfg.CIFixLogTailBytes, MaxAttempts: cfg.CIAutofixMaxAttempts, ConfigPaths: cfg.CIAutofixConfigPaths, ArtifactMaxFiles: cfg.CIArtifactMaxFiles, ArtifactMaxBytes: cfg.CIArtifactMaxBytes})
		// Admin-health loop-beat: the scheduler is one of the four loops (PRD #1484 M2, D15).
		// Registered ONLY inside this started-block, so a not-started scheduler
		// (SCHEDULER_CHECK_INTERVAL=0) is left OUT of the loops evidence entirely rather than
		// counted as a silent loop.
		scheduler.SetBeat(func() { healthBeats.Beat("scheduler") })
		healthBeats.Register("scheduler", scheduler.Interval())
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			scheduler.Boot(ctx)
			scheduler.Run(ctx)
		}()
	} else {
		slog.Info("run scheduler disabled (UZI_SCHEDULER_CHECK_INTERVAL=0)")
	}

	// Vault-lock Slack notice (PRD #890): after a restart the in-memory DEK cache is
	// empty, so every vault is locked and a locked owner's queued/scheduled work
	// silently stalls. This reconciler DMs each affected, Slack-linked user once per
	// lock-episode. Wired INDEPENDENTLY of the scheduler gate (Decision D1): its only
	// off-switches are UZI_VAULT_LOCK_NOTICE_ENABLED and the per-user slack_notify gate,
	// so disabling scheduled runs (UZI_SCHEDULER_CHECK_INTERVAL=0) does NOT disable it.
	// A grace-delayed boot one-shot lets the boot sequence settle, then it re-checks on
	// its own ticker (not the scheduler's tick) so a vault locked at any later point
	// (a manual lock, a cross-pod state) is still noticed.
	if cfg.VaultLockNoticeEnabled {
		vaultLockRec := schedsvc.NewVaultLockReconciler(q, vlt, notifier, settingsCache, slog.Default())
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			// grace-delayed boot one-shot (honour ctx cancellation during the wait)
			if cfg.VaultLockNoticeGraceDelay > 0 {
				t := time.NewTimer(cfg.VaultLockNoticeGraceDelay)
				select {
				case <-ctx.Done():
					t.Stop()
					return
				case <-t.C:
				}
			}
			vaultLockRec.Reconcile(ctx)
			// periodic re-check on our OWN ticker, independent of the scheduler goroutine
			tick := time.NewTicker(cfg.VaultLockNoticeInterval)
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
					vaultLockRec.Reconcile(ctx)
				}
			}
		}()
	} else {
		slog.Info("vault-lock notice disabled (UZI_VAULT_LOCK_NOTICE_ENABLED=false)")
	}

	// Owner blocked-custody episode Slack DM (PRD #1349 M6, Decision D10): when an owner's
	// unpublished-work custody holds cross the admission limit and block new runs, this
	// STANDALONE reconciler DMs the owner ONCE per episode (coalesced by owner, never one DM per
	// queued run — the per-run custody-limit health nudge is suppressed in workersvc/health.go so
	// this owns the crossing). It is wired like the vault-lock reconciler above, on its OWN
	// goroutine, but reuses the health-notification ENABLEMENT gate (read inside Reconcile) rather
	// than a new enable flag (D10), so it has no dedicated kill-switch — HealthEnabled(false)
	// suppresses it, exactly as it suppresses the per-run health nudge. It ticks on the sweep
	// cadence (the SAME cadence the per-run health detector runs on), falling back to 15s when
	// SWEEP_INTERVAL is unset (0), matching the sweeper's own default.
	custodyEpisodeRec := slacksvc.NewCustodyEpisodeReconciler(q, notifier, settingsCache, cfg.WorkerHeartbeatStale, time.Now, slog.Default())
	custodyEpisodeInterval := cfg.SweepInterval
	if custodyEpisodeInterval <= 0 {
		custodyEpisodeInterval = 15 * time.Second
	}
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		custodyEpisodeRec.Reconcile(ctx) // immediate boot pass so a live episode notifies promptly
		tick := time.NewTicker(custodyEpisodeInterval)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				custodyEpisodeRec.Reconcile(ctx)
			}
		}
	}()

	// Admin-health evaluator (PRD #1484 M2, D14). ONE shared healthsvc.Service holds the
	// loop-beat registry wired above plus every check dep the handler passes to Evaluate, so
	// the GET /api/admin/health endpoint and this once-a-minute episode evaluator can never
	// disagree about the instance's health. It is injected into the handler below via
	// SetHealthService, and driven here to open/close DANGER episodes (M2 has NO notice — the
	// debounced claimed fan-out is M6). Wired beside the custody-episode reconciler above: a
	// standalone reconciler with a boot pass then a one-minute ticker.
	healthSvc := healthsvc.New(healthsvc.Config{
		WorkerEligibilityForHealth: wsvc.WorkerEligibilityForHealth,
		ResidueQuarantine:          wsvc.ResidueQuarantineFor,
		MemoryAuthorityLost:        wsvc.MemoryAuthorityLostFor,
		HibernationRetirement:      wsvc.EvaluateHibernationRetirement,
		Store:                      q,
		MaintenanceReadout: func(ctx context.Context) (store.MaintenanceReadout, error) {
			return store.ReadMaintenanceReadout(ctx, pool)
		},
		Pool:                         pool,
		DiskFull:                     diskFull,
		DBStorageCapacityBytes:       cfg.DBStorageCapacityBytes,
		Settings:                     settingsCache,
		SlackState:                   slackManager.State,
		Now:                          time.Now,
		HostedWorkerVersion:          cfg.HostedWorkerVersion,
		RunningVersion:               version,
		HeartbeatStale:               cfg.WorkerHeartbeatStale,
		RecoveryReadyPayloadPerOwner: cfg.RecoveryReadyPayloadPerOwner,
		RecoveryInstanceBytes:        cfg.RecoveryInstanceBytes,
		StoredFilesBudgetBytes:       cfg.StoredFilesBudgetBytes,
		BootTime:                     time.Now(),
		CIWatchMaxRefs:               cfg.CIWatchMaxRefs,
		CIWatchRunWindow:             cfg.CIWatchRunWindow,
		Registry:                     healthBeats,
		ForgeSyncRegistry:            forgeHealth.ForgeSyncRegistry,
		IssueTrackerSyncRegistry:     forgeHealth.IssueTrackerSyncRegistry,
		ForgeSyncInterval:            forgeHealth.ForgeSyncInterval,
	})
	// M6 wires the notice fan-out into the SAME reconciler: the persist-first notifysvc
	// seam, the store (ListAdmins fan-out set + the atomic ClaimHealthEpisodeNotice slot),
	// and the health-notification enablement gate (settingsCache.HealthEnabled — the SAME
	// gate the custody-episode reconciler reuses, no new enable flag, D10). notifier and
	// settingsCache are the same collaborators wired into custodyEpisodeRec above.
	// WithEmergencySlack adds the in-memory disk-full DM for a database that refuses the
	// episode-open/claim/persist writes (SQLSTATE 53100); see EpisodeReconciler for its limits.
	healthEpisodeRec := healthsvc.NewEpisodeReconciler(healthSvc, q, notifier, settingsCache, slog.Default()).
		WithEmergencySlack(slackNotifier, diskFull)
	healthEpisodeInterval := time.Minute
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		healthEpisodeRec.Reconcile(ctx) // immediate boot pass so a live danger opens promptly
		tick := time.NewTicker(healthEpisodeInterval)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				healthEpisodeRec.Reconcile(ctx)
			}
		}
	}()

	// History usage refold (PRD #1079 M3): the 00188 migration marked every pre-migration
	// non-chat run usage_refolded=false, because those runs' run_usage rows were collapsed
	// by the old MAX-per-model key. This boot one-shot re-folds each such TERMINAL run
	// through the SAME foldUsageFrames the incremental path uses (over its full status/error
	// history), replacing the collapsed rows with correct per-leg rows. Wired like the
	// vault-lock reconciler: a grace-delayed boot pass that drains batches until the pending
	// list empties, then a SLOW own-ticker whose stop condition is CountRunsAwaitingUsageRefold
	// == 0 — NOT the terminal-only pending list emptying — so a pre-migration run still
	// RUNNING at boot (usage_refolded=false but not yet terminal) is caught when it finishes,
	// in THIS process, rather than waiting for the next boot. A post-migration run is born
	// refolded (DEFAULT true) so the incremental fold stays the only writer for live runs and
	// the job is a true one-off. The grace/interval are code constants (PRD keeps to the two
	// documented env knobs UZI_USAGE_REFOLD_ENABLED / UZI_USAGE_REFOLD_BATCH).
	if cfg.UsageRefoldEnabled {
		const (
			usageRefoldGraceDelay   = 45 * time.Second
			usageRefoldRecheckEvery = 5 * time.Minute
		)
		// parsePositiveInt guarantees UsageRefoldBatch >= 1; bound the int32 cast
		// explicitly (a batch beyond int32 is nonsensical) so the conversion is
		// provably in range, mirroring usage_fold.go's legCount guard for gosec G115.
		var refoldBatch int32 = math.MaxInt32
		if b := cfg.UsageRefoldBatch; b >= 1 && b <= math.MaxInt32 {
			refoldBatch = int32(b)
		}
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			// drainPending refolds terminal pending runs one batch at a time until the
			// pending list — minus the runs that failed to refold THIS cycle — empties.
			// A per-run failure marks nothing and is logged; the run is added to a
			// per-cycle skip-set (failed) and excluded from every subsequent list in this
			// same drainPending call so the batch advances PAST it rather than re-listing
			// the identical oldest rows forever. The skip-set is reset at the top of each
			// drainPending call, so a later ticker cycle RETRIES a previously-failed run
			// (transient DB errors clear). Termination is len(runs) == 0: once every
			// non-failed pending run is drained, the exclusion makes the list return empty
			// and the loop returns. A fully-poison DB walks its whole pending set once per
			// cycle, failing each — bounded and acceptable. There is deliberately no
			// give-up-and-exit here: per D10 the caller's ticker keeps running for the
			// process lifetime so a pre-migration run still RUNNING at boot is refolded
			// once it turns terminal.
			drainPending := func() {
				failed := make(map[uuid.UUID]struct{})
				for {
					if ctx.Err() != nil {
						return
					}
					exclude := make([]uuid.UUID, 0, len(failed))
					for id := range failed {
						exclude = append(exclude, id)
					}
					runs, err := q.ListRunsPendingUsageRefold(ctx, store.ListRunsPendingUsageRefoldParams{
						ExcludeIds: exclude,
						Lim:        refoldBatch,
					})
					if err != nil {
						slog.Error("usage refold: list pending runs failed", "err", err)
						return
					}
					if len(runs) == 0 {
						return
					}
					refolded := 0
					for i := range runs {
						if ctx.Err() != nil {
							return
						}
						if err := workersvc.RefoldRunUsage(ctx, pool, q, runs[i]); err != nil {
							slog.Error("usage refold: run failed (retried on next tick)",
								"run_id", runs[i].ID.String(), "err", err)
							failed[runs[i].ID] = struct{}{}
							continue
						}
						refolded++
					}
					awaiting, err := q.CountRunsAwaitingUsageRefold(ctx)
					if err != nil {
						slog.Error("usage refold: count awaiting failed", "err", err)
						awaiting = -1
					}
					slog.Info("usage refold", "refolded", refolded, "awaiting", awaiting,
						"failed_this_cycle", len(failed))
				}
			}

			// Grace-delayed boot pass (honour ctx cancellation during the wait).
			if usageRefoldGraceDelay > 0 {
				t := time.NewTimer(usageRefoldGraceDelay)
				select {
				case <-ctx.Done():
					t.Stop()
					return
				case <-t.C:
				}
			}
			drainPending()

			// Slow own-ticker re-check: a pre-migration run still running at boot becomes
			// terminal later and must then be refolded in-process. Stop only once NOTHING
			// is awaiting (terminal or not), which the pending list alone cannot tell us.
			tick := time.NewTicker(usageRefoldRecheckEvery)
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
					awaiting, err := q.CountRunsAwaitingUsageRefold(ctx)
					if err != nil {
						slog.Error("usage refold: count awaiting failed", "err", err)
						continue
					}
					if awaiting == 0 {
						slog.Info("usage refold complete; nothing awaiting")
						return
					}
					drainPending()
				}
			}
		}()
	} else {
		slog.Info("usage refold disabled (UZI_USAGE_REFOLD_ENABLED=false)")
	}

	// Per-user Claude rate-limit poller (PRD #53): each tick it polls every
	// token-holding user's two Anthropic windows (free usage endpoint first, ~1-token
	// header probe fallback) and upserts one gauge row per user. The token opener is
	// the same vault path the run lane uses (secretopen), so a locked owner is
	// skipped and a master-sealed token still polled. 0 disables it entirely; the
	// Boot pass runs inside the goroutine (poller precedent) so a slow Anthropic can't
	// delay serve. Held in an outer var so the token-save handler can poke it (D3b).
	// PRD #4123 M3: the once-per-observed-weekly-period near-limit DM. Both pollers hand it each
	// written reading; it shares their configured cadences for its freshness gate.
	weeklyWarner := weeklywarn.New(weeklywarn.Config{
		Pool: pool, Queries: q, Publisher: notifier, Blocks: weeklyLimits,
		ClaudeInterval: cfg.UsagePollInterval, CodexInterval: cfg.CodexUsagePollInterval,
	})
	var usageEngine *usagepoller.Engine
	if cfg.UsagePollInterval > 0 {
		anthropicClient := anthropic.New(&http.Client{Timeout: cfg.AnthropicHTTPTimeout})
		usageEngine = usagepoller.New(q, secretopen.NewOpener(vlt, box), anthropicClient, cfg.UsagePollInterval, cfg.UsageProbe, slog.Default())
		usageEngine.SetNotifier(notifier) // PRD #1020 M2: deliver the loud early-reset DM
		usageEngine.SetWeeklyWarner(weeklyWarner)
		usageEngine.SetHistory(q)
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			usageEngine.Boot(ctx)
			usageEngine.Run(ctx)
		}()
	} else {
		slog.Info("usage poller disabled (UZI_USAGE_POLL_INTERVAL=0)")
	}

	// Per-account Codex rate-limit poller (PRD #1209 M2): each pass reconciles staged codex
	// aliases (the first production caller of the NONROTATING identity reconciler) and then
	// polls every canonical linked account's rate-limit meter through workersvc — whose
	// collector returns a token-free reading, so the raw access token never leaves workersvc.
	// The usage GET is FREE (it reads the account's own meter, spending no token), so 0
	// disables the WHOLE goroutine — Boot, ticker, poke AND the staged-reconcile egress. Held
	// in an outer var so the credential-save handler can poke it.
	//
	// The M2 usage read REUSES the refresher's injected client (workersvc reaches ReadUsage
	// through its own s.codexRefresh seam, set by SetCodexRefresh above), so no client is
	// created for it. The reconciler's NONROTATING DiscoverIdentity gets its own client here,
	// wired with the SAME per-request bound as the refresher — the same bounds, not a second
	// differently-bounded client.
	var codexUsageEngine *codexusagepoller.Engine
	if cfg.CodexUsagePollInterval > 0 {
		codexReconciler := workersvc.NewCodexReconciler(q, vlt, box,
			codexauth.NewClient(codexauth.WithPerRequestTimeout(codexProviderRequestTimeout)), pool)
		codexUsageEngine = codexusagepoller.New(q, wsvc, codexReconciler, cfg.CodexUsagePollInterval, slog.Default())
		codexUsageEngine.SetNotifier(notifier)
		codexUsageEngine.SetWeeklyWarner(weeklyWarner)
		codexUsageEngine.SetHistory(q)
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			codexUsageEngine.Boot(ctx)
			codexUsageEngine.Run(ctx)
		}()
	} else {
		slog.Info("codex usage poller disabled (UZI_CODEX_USAGE_POLL_INTERVAL=0)")
	}

	// Agent-source reconcile loop (PRD #602 M3): on each AgentSourceInterval tick, and
	// only when agent_source_enabled is true, it clones the configured source at the
	// pinned ref, parses the `.claude/agents/*.md` role files with the shared M3a
	// parser, computes a preview diff against the current templates, and STAGES a
	// snapshot for an admin to approve (M4). It NEVER writes agent_templates. Started
	// unconditionally as a NON-BLOCKING background goroutine here — after migrations and
	// ReconcileBuiltinTemplates, and BEFORE the listener starts (ListenAndServe, below) —
	// so the loop idles when the feature is disabled (the fresh-install default), a first
	// tick against an unreachable source can never delay ListenAndServe (it runs on its
	// own goroutine, and the first tick only fires after AgentSourceInterval anyway), and
	// each tick is panic-recovered so a parse bug can never crash the process.
	agentSourceRec := agentsource.NewReconciler(q, settingsCache, cfg, pool, slog.Default())
	agentSourceRunner := agentsource.NewRunner(agentSourceRec, settingsCache, slog.Default())
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		agentSourceRunner.Start(ctx)
	}()

	// Upstream-release-check Runner (PRD #836 M2): a panic-recovered background
	// goroutine whose initial wait uses the persisted checked-at timestamp, with a
	// one-minute boot delay for overdue checks. Later attempts wait a full interval.
	// CheckForUpdate owns the master enable gate (disabled means no egress), so
	// scheduling never delays boot or calls github.com when the feature is off.
	releaseRec := releasecheck.NewReconciler(q, settingsCache, time.Now, slog.Default())
	releaseRunner := releasecheck.NewRunner(releaseRec, settingsCache, slog.Default())
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		releaseRunner.Start(ctx)
	}()

	authLimiter := mw.NewLimiter(cfg.RateLimitMax, cfg.RateLimitWindow, cfg.TrustedProxies)
	forgeLimiter := mw.NewLimiter(cfg.ForgeRateLimitMax, cfg.ForgeRateLimitWindow, cfg.TrustedProxies)
	// Dedicated tighter budget for the two Slack-DM-triggering /me/slack endpoints
	// (PRD #25 M3 fast-follow) — see the wiring in handler.Routes.
	slackDMLimiter := mw.NewLimiter(cfg.SlackDMRateLimitMax, cfg.SlackDMRateLimitWindow, cfg.TrustedProxies)
	// Per-user re-run-judge budget (PRD #46 Decision 8): a dedicated spend guard on the
	// re-run-judge action, separate from chat so neither consumes the other's allowance.
	judgeLimiter := mw.NewLimiter(cfg.JudgeRateLimitMax, cfg.JudgeRateLimitWindow, cfg.TrustedProxies)
	// Per-worker budget on the propose_issue endpoint (PRD #39 M3): a proposal-spam
	// guard complementing the per-run pending cap.
	proposalLimiter := mw.NewLimiter(cfg.ProposalRateLimitMax, cfg.ProposalRateLimitWindow, cfg.TrustedProxies)
	// Per-user budget on the cluster-object-churning endpoints (PRD #58 Decision 8):
	// hosted provision and worker delete. Built unconditionally — it also covers
	// external-worker deletes, which exist whether or not hosting is enabled.
	hostedLimiter := mw.NewLimiter(cfg.HostedRateLimitMax, cfg.HostedRateLimitWindow, cfg.TrustedProxies)
	// Dedicated per-(path,IP) budget for POST /api/auth/cli/poll (PRD #64 M5). Sized to
	// comfortably exceed the poll cadence the server itself returns (12/min at 5s) so
	// uzi login never trips its own limit — which the shared 10/min authLimiter would.
	cliPollLimiter := mw.NewLimiter(cfg.CLIPollRateLimitMax, cfg.CLIPollRateLimitWindow, cfg.TrustedProxies)
	// Dedicated per-user budget for the board reorder (PRD #102 M5). Deliberately NOT
	// the forge budget: a reorder makes zero forge calls, and charging it there would
	// let a burst of dragging starve the user's real forge operations.
	boardOrderLimiter := mw.NewLimiter(cfg.BoardOrderRateLimitMax, cfg.BoardOrderRateLimitWindow, cfg.TrustedProxies)
	// Dedicated per-user budget for the whole /api/v1 subtree (PRD #1908 D-B): job clients poll,
	// which the 10/min authLimiter budget PRD #1907 used there cannot carry.
	v1Limiter := mw.NewLimiter(cfg.V1RateLimitMax, cfg.V1RateLimitWindow, cfg.TrustedProxies)
	oauthLimiter := mw.NewLimiter(cfg.OAuthRateLimitMax, cfg.OAuthRateLimitWindow, cfg.TrustedProxies)
	// GitHub Projects v2 Status-sync provisioning service (PRD #364 M3), wired
	// post-construction like the other optional forge collaborators.
	h.SetProjectSync(projectSync)
	h.SetVersion(version)
	// The rest of the build coordinates (PRD #175). Passed raw: the handler decides
	// what an absent or unparseable stamp means, so there is one such place.
	h.SetBuildInfo(handler.BuildStamp{Commit: commit, BuiltAt: builtAt, Commits: commits, PrdsDone: prdsDone, PrdsOpen: prdsOpen})
	// The settings PUT handler asks the poller to full-sync every repo when a label
	// changes (PRD #19 M2). Wired post-construction: the poller is built above but
	// the signal target is the handler.
	h.SetReconciler(engine)
	h.SetInitialImportRequester(engine.RequestImport)
	// The admin agent-source endpoints (PRD #602 M4) drive the SAME reconciler the
	// interval loop uses: "Sync now" calls Reconcile, approve-and-apply calls Apply.
	h.SetAgentSourceReconciler(agentSourceRec)
	// The admin release-check "Check now" endpoint (PRD #836 M3) drives the SAME
	// reconciler the interval Runner uses (releaseRec, built above): CheckForUpdate.
	h.SetReleaseCheckReconciler(releaseRec)
	// Inject the SHARED admin-health evaluator (PRD #1484 M2): the SAME Service the episode
	// evaluator uses, holding the loop-beat registry the four background loops beat into, so
	// GET /api/admin/health and the evaluator agree on the beats. Without this the handler
	// would lazily build its own registry-less Service (loops → na); production always sets it.
	h.SetHealthService(healthSvc)
	wireHandlerForgeSync(h, forgeHealth)
	// Share the vault with the HTTP handlers: unlock at login, DEK-seal on secret
	// save, the /api/vault endpoints, and vault status on /api/me (PRD #32). M3 adds
	// the same instance to workersvc for claim-time gating + open.
	h.SetVault(vlt)
	// Surface the live Slack connection state on the admin settings DTO (PRD #25 M2).
	h.SetSlackStatus(slackManager.State)
	// Wire the account linker so the /me/slack override + test-DM endpoints can send
	// their Slack DMs (PRD #25 M3). Best-effort: a nil linker (never in production)
	// would make those endpoints report Slack as unavailable.
	h.SetSlackLinker(slackLinker)
	// Wire the notifications write seam (PRD #46 M2) for the handler's producers (the
	// judge review, guardrail override decisions, incidental findings). Nothing reads
	// the rows back as an inbox (PRD #1650 D1): the Slack DM is the delivery.
	h.SetNotifier(notifier)
	// Hosted k8s workers (PRD #58 Decision 12). Only when the feature is on: off (the
	// compose default) Routes mounts no controller endpoint, so the service would have
	// no caller. Shares the same secret cipher (sole key holder) as the forge/worker
	// services — it seals pending join tokens with it.
	if cfg.WorkerHostingEnabled {
		h.SetHostedSvc(hostedsvc.New(q, box, time.Now, cfg.WorkerHeartbeatStale))
		slog.Info("hosted k8s workers enabled; serving the controller protocol on /api/controller")
	}
	// Wire the rate-limit poller so saving/replacing an Anthropic token pokes it for
	// an immediate poll (PRD #53 D3b). Only when the poller is enabled — a nil
	// *usagepoller.Engine must never be handed to the handler.
	if usageEngine != nil {
		h.SetUsagePoker(usageEngine)
	}
	// Wire the Codex account rate-limit poller so saving/replacing a codex credential pokes it
	// for an immediate reconcile+poll (PRD #1209 M2). Only when the poller is enabled — a nil
	// engine must never be handed to the handler.
	if codexUsageEngine != nil {
		h.SetCodexUsagePoker(codexUsageEngine)
	}
	// Wire the OIDC relying party when configured (PRD #45). Discovery is warmed once
	// here so a misconfigured or unreachable IdP is surfaced loudly at boot; a failure
	// leaves the provider configured-but-degraded (login attempts retry discovery)
	// rather than crash-looping the API (Decision 8).
	if cfg.OIDCEnabled() {
		oidcProvider := oidc.New(oidc.Config{
			IssuerURL:    cfg.OIDCIssuerURL,
			ClientID:     cfg.OIDCClientID,
			ClientSecret: cfg.OIDCClientSecret,
			RedirectURL:  cfg.OIDCRedirectURL,
			Scopes:       cfg.OIDCScopes,
			HTTPTimeout:  cfg.OIDCHTTPTimeout,
			GroupsClaim:  cfg.OIDCGroupsClaim,
		})
		warmCtx, cancelWarm := context.WithTimeout(ctx, cfg.OIDCHTTPTimeout)
		if err := oidcProvider.Discover(warmCtx); err != nil {
			slog.Error("oidc discovery failed at boot; SSO is configured but degraded (login attempts will retry discovery)",
				"issuer", cfg.OIDCIssuerURL, "error", err)
		} else {
			slog.Info("oidc provider discovered", "issuer", cfg.OIDCIssuerURL, "provider_name", cfg.OIDCProviderName)
		}
		cancelWarm()
		h.SetOIDC(oidcProvider)
	}

	// One router, shared by both listeners: the TLS listener (when configured) is
	// the SAME api on a second port, not a second surface. Building Routes twice
	// would be two independent middleware chains — and two rate limiters, so a
	// per-IP budget would silently double.
	routes := h.Routes(authLimiter, forgeLimiter, slackDMLimiter, chatLimiter, proposalLimiter, judgeLimiter, hostedLimiter, cliPollLimiter, boardOrderLimiter, v1Limiter, oauthLimiter)

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           routes,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	// Optional TLS listener (PRD #58 Decision 4): the hop the hosted workers and
	// the controller dial across a shared cluster's pod network, carrying claim
	// responses that hold a decrypted forge PAT and Anthropic token. Unconfigured
	// (the compose default) nothing below happens and the api is exactly what it
	// was. The plain listener is NOT replaced when this is on: web's nginx and the
	// kubelet probes speak to it, and the NetworkPolicy is what keeps anything else
	// off it.
	var tlsSrv *http.Server
	if cfg.TLSEnabled() {
		reloader, err := tlsx.NewReloader(cfg.TLSCertFile, cfg.TLSKeyFile, slog.Default())
		if err != nil {
			return err
		}
		tlsSrv = &http.Server{
			Addr: cfg.TLSAddr,
			// NOT `routes`. Two independent layers, and both are wanted — this codebase's
			// guardrails are layered on purpose and no layer may be weakened on the theory
			// another covers it (PRD #58 M3).
			//
			// (a) A SUBSET router: only /api/worker/* and /api/controller/* — the exact set
			//     the agent and the controller dial, derived from their code rather than
			//     assumed (the agent's only base is WORKER_API_PREFIX = "/api/worker"; it
			//     opens no websocket). So /api/auth/* and /api/admin/* are not reachable
			//     from a hosted worker at all, rather than reachable-but-rate-limited.
			// (b) stripXFF: the header cannot be forged because it is gone.
			//
			// It shares the limiter INSTANCES with the plain listener (same pointers), so
			// this is not a second middleware chain and no per-IP budget is doubled.
			Handler:           stripXFF(h.WorkerRoutes(proposalLimiter)),
			TLSConfig:         reloader.ServerConfig(),
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       15 * time.Second,
			WriteTimeout:      15 * time.Second,
			IdleTimeout:       60 * time.Second,
		}
	}

	// PRD #1390 M1 (D1): bind every enabled worker-facing listener BEFORE serving, and only
	// once all binds succeed stamp the boot-grace anchor (wsvc.SetReadyAt). This replaces
	// srv.ListenAndServe()/tlsSrv.ListenAndServeTLS("", ""), whose bind+serve are one call —
	// there was no moment "the listener is ready" to anchor on. A bind failure still returns
	// the error (crashing startup) exactly as before. bindWorkerListeners is factored out with
	// an injectable listen func so the bind ORDER and the "ready only after all binds" rule are
	// unit-tested without real sockets.
	lnPlain, lnTLS, err := bindWorkerListeners(cfg.Addr, cfg.TLSAddr, tlsSrv != nil, net.Listen, func() {
		wsvc.SetReadyAt(time.Now())
	})
	if err != nil {
		return err
	}

	// Start publication work once startup can reach the shutdown join.
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		h.RunEvalPublications(ctx)
	}()

	// Buffered for both listeners: an unbuffered channel would leak whichever
	// goroutine lost the race to report its error.
	errCh := make(chan error, 2)
	go func() {
		slog.Info("api listening", "addr", cfg.Addr)
		if err := srv.Serve(lnPlain); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()
	if tlsSrv != nil {
		go func() {
			slog.Info("api listening (tls)", "addr", cfg.TLSAddr, "cert_file", cfg.TLSCertFile)
			// Empty cert/key args ⇒ use the server's TLSConfig, identical to
			// ListenAndServeTLS("", ""); the reloader's GetCertificate is preserved.
			if err := tlsSrv.ServeTLS(lnTLS, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- err
			}
		}()
	} else {
		slog.Info("api tls listener disabled (API_TLS_CERT/API_TLS_KEY unset)")
	}

	var runErr error
	select {
	case runErr = <-errCh:
	case <-ctx.Done():
		slog.Info("shutting down")
	}

	// Drain the HTTP server(s), then stop and await the background goroutines before
	// returning so the deferred pool.Close() cannot race an in-flight query. Both
	// listeners share one router and one pool, so both must drain before that.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// CONCURRENTLY, against the shared deadline — not one after the other. Draining
	// them in sequence lets the plain listener consume the whole budget (WriteTimeout
	// is 15s, LONGER than the 10s here), leaving tlsSrv.Shutdown an already-expired
	// context: it would close the listener and return WITHOUT draining in-flight TLS
	// requests, and the deferred pool.Close() would then race an in-flight worker
	// claim. Each server gets the full 10s this way, which is what the budget meant.
	var drainWG sync.WaitGroup
	var drainMu sync.Mutex
	drain := func(s *http.Server) {
		defer drainWG.Done()
		if err := s.Shutdown(shutdownCtx); err != nil {
			drainMu.Lock()
			if runErr == nil {
				runErr = err
			}
			drainMu.Unlock()
		}
	}
	drainWG.Add(1)
	go drain(srv)
	if tlsSrv != nil {
		drainWG.Add(1)
		go drain(tlsSrv)
	}
	drainWG.Wait()
	// Generated job outputs (report.md, findings.json) are stored by detached goroutines after the
	// ingest reply. ORDER: after the HTTP drain above (no request can start one any more, so the
	// service's WaitGroup sees no new Add) and BEFORE the deferred pool.Close (they store through
	// the pool). The service refuses new ones from here on (recorded generation_shutdown) and this
	// waits for the running ones for 15 s; it then cancels their service-owned context, which ends
	// the storage work they are blocked in (pool acquire, lock wait, queries), and waits 2 s more
	// for them to return. So the worst case is 17 s, not the 60 s storage deadline: a generation
	// holding a pooled connection does not make the deferred pool.Close wait that long. Budget: the
	// HTTP drain above is up to 10 s; the prerequisite drain runs concurrently for up to 5 s,
	// so 10 s + max(17 s, 5 s) stays inside the default 30 s Kubernetes
	// termination grace (the chart sets none). The usage-fold drain (usageFolder.Wait, bounded by
	// usageFolderShutdownBudget = 5 s) runs concurrently with this drain, so it also sits under
	// the 17 s term and adds nothing to the sum. A generation that does not return even then (stuck
	// outside a context-aware call) is left behind, and is not lost silently: SubmitJobResult
	// committed a generation_pending refusal row for each generated file with the result, and only
	// storing the file (or recording its failure) removes it, so an abandoned one (this bound, a
	// SIGKILL, a crash) stays visible as generation_pending.
	// Usage-fold kicks (best-effort): drained concurrently with the generated-output drain, bounded
	// so a stuck materialization cannot hang shutdown. A kick cut short, or a terminal write after
	// the folder closes, leaves its run for the sweeper pass of the next process.
	foldWaitCtx, foldWaitCancel := context.WithTimeout(context.Background(), usageFolderShutdownBudget)
	foldDrained := make(chan struct{})
	go func() {
		defer close(foldDrained)
		if err := usageFolder.Wait(foldWaitCtx); err != nil {
			slog.Warn("shutdown: usage fold kicks still in flight at the drain deadline", "error", err)
		}
	}()
	generatedDrained, prerequisiteErr := drainShutdownWork(wsvc.DrainPrerequisiteClosures, wsvc.DrainGeneratedOutputs)
	<-foldDrained
	foldWaitCancel()
	if !generatedDrained {
		slog.Warn("shutdown: generated job outputs still in flight at the drain deadline")
	}
	if prerequisiteErr != nil {
		slog.Warn("shutdown: prerequisite closures failed to drain", "error", prerequisiteErr)
	}
	stop() // cancel ctx so the poller + sweeper + reconciler Run return (covers the server-error path too)
	bgWG.Wait()
	// bgWG joined the sweeper, so no pass starts a new analytics build; ctx is cancelled, which
	// cancels a running one. Join it before the deferred pool.Close.
	if analyticsPrecompute != nil {
		analyticsPrecompute.Stop()
	}
	// The HTTP server has drained, so no new inline Notify can be fired; wait for
	// any in-flight ones to finish before the deferred pool.Close so they don't
	// race a closing pool.
	lifecycle.Wait()
	return runErr
}

const prerequisiteShutdownBudget = 5 * time.Second

// usageFolderShutdownBudget bounds the wait for in-flight usage-fold kicks at shutdown,
// matching the sibling drain budget above.
const usageFolderShutdownBudget = 5 * time.Second

// drainShutdownWork joins the prerequisite drain alongside the existing generated-output
// drain. Call after HTTP shutdown and before pool.Close. Each callback owns its bounded
// drain; an error in one does not prevent joining the other.
func drainShutdownWork(prerequisiteDrain func(context.Context) error, generatedDrain func() bool) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), prerequisiteShutdownBudget)
	defer cancel()
	prerequisiteDone := make(chan error, 1)
	go func() {
		prerequisiteDone <- prerequisiteDrain(ctx)
	}()
	generatedDrained := generatedDrain()
	return generatedDrained, <-prerequisiteDone
}

// gateSubmitter adapts *workersvc.Service to slacksvc.PlanGateSubmitter — the
// slice the Slack approval gatekeeper needs (read a run, submit an approve/reject
// input). It drops SubmitInput's result (the gatekeeper only cares whether it
// succeeded) and keeps slacksvc free of a workersvc import.
type gateSubmitter struct {
	svc *workersvc.Service
	q   *store.Queries
}

func (g gateSubmitter) GetRun(ctx context.Context, userID, runID uuid.UUID) (store.Run, error) {
	return g.svc.GetRun(ctx, userID, runID)
}

// SubmitInput adapts the replier's non-verdict inputs (follow_up) to the run service.
// No Slack gate verdict uses it: approve, reject and revise go through the claim
// (SubmitClaimedGate, PRD #4847). It carries no selection. expectedGateRevision binds an input
// to a card's revision (PRD #1795 M5); nil (a follow_up) keeps the unbound behaviour.
func (g gateSubmitter) SubmitInput(ctx context.Context, userID, runID uuid.UUID, kind, body string, expectedGateRevision *int64) error {
	_, err := g.svc.SubmitInputWithOptions(ctx, userID, runID, kind, body, nil,
		workersvc.SubmitInputOptions{ExpectedGateRevision: expectedGateRevision})
	return translateGateSubmitErr(err)
}

// SubmitApproval adapts the Slack agent-picker approve (PRD #37 M7): the gatekeeper
// passes a source string from a closed action-id set; here we build the
// workersvc.AgentSelection (Slack never sets exclusions — those live in the web UI).
// The server re-reads the run's roster and validates; ErrInvalidSelection (the
// source no longer holds) is translated to the slacksvc sentinel so the gatekeeper
// leaves the gate open. Keeping this translation in main keeps slacksvc free of a
// workersvc import. expectedGateRevision binds the approve to the card's revision, as
// for SubmitInput.
func (g gateSubmitter) SubmitApproval(ctx context.Context, userID, runID uuid.UUID, source string, expectedGateRevision *int64) error {
	_, err := g.svc.SubmitInputWithOptions(ctx, userID, runID, "approve_plan", "",
		&workersvc.AgentSelection{Source: source, Exclusions: []string{}},
		workersvc.SubmitInputOptions{ExpectedGateRevision: expectedGateRevision})
	return translateGateSubmitErr(err)
}

// translateGateSubmitErr maps the plan-gate sentinels the Slack gatekeeper and replier branch
// on to their slacksvc translations, keeping slacksvc free of a workersvc import:
// ErrReviseCapReached (PRD #41, the "revision limit reached" ephemeral), ErrInvalidSelection
// (PRD #37 M7, the gate stays open) and *GateRevisionMismatchError (PRD #1795 M5, the card's
// revision is no longer the run's gate: the superseded notice), plus ErrApprovalMilestonesMoved (#2680,
// mapped to the same superseded notice), and ErrPlanRevisionPending (#3080, the gate stays
// open with feedback guidance). Any other error passes through.
func translateGateSubmitErr(err error) error {
	var mismatch *workersvc.GateRevisionMismatchError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &mismatch):
		return slacksvc.ErrGateRevisionMismatch
	case errors.Is(err, workersvc.ErrApprovalMilestonesMoved):
		// Issue #2680: the plan's milestones moved under the approve, so the card no longer shows
		// the plan on screen: the same superseded notice as a revision mismatch.
		return slacksvc.ErrGateRevisionMismatch
	case errors.Is(err, workersvc.ErrPlanExpired):
		// Issue #5068: the plan approval expired and the run was cancelled.
		return slacksvc.ErrPlanExpired
	case errors.Is(err, workersvc.ErrPlanRevisionPending):
		return slacksvc.ErrPlanRevisionPending
	case errors.Is(err, workersvc.ErrReviseCapReached):
		return slacksvc.ErrReviseCapReached
	case errors.Is(err, workersvc.ErrInvalidSelection):
		return slacksvc.ErrSelectionRejected
	case errors.Is(err, workersvc.ErrFollowUpFinalizing):
		// Issue #4479: the interactive run is finishing; the replier tells the user.
		return slacksvc.ErrFollowUpFinalizing
	case errors.Is(err, workersvc.ErrEvalInputNotAllowed):
		return slacksvc.ErrEvalInputNotAllowed
	}
	return err
}

// slackViewRouter registers the modal submission handlers by callback_id: the Answer modal on
// the question handler, and the Request-changes and Reject modals on the gate-modal handler
// (PRD #4847).
func slackViewRouter(questions, gates slacksvc.ViewHandler) slacksvc.ViewRouter {
	return slacksvc.ViewRouter{
		slacksvc.CallbackAnswer: questions,
		slacksvc.CallbackRevise: gates,
		slacksvc.CallbackReject: gates,
	}
}

// Slack plan-gate claim adapter (PRD #4847 m4): slacksvc.GateClaimer over the store and workersvc.
var _ slacksvc.GateClaimer = gateSubmitter{}

// ClaimGate is the atomic anchor claim (store.ClaimSlackRunGate); no row means it was lost.
func (g gateSubmitter) ClaimGate(ctx context.Context, req slacksvc.GateClaimRequest) (store.SlackRunMessage, bool, error) {
	msg, err := g.q.ClaimSlackRunGate(ctx, store.ClaimSlackRunGateParams{
		Kind: req.Kind, ClaimID: req.ClaimID, RunID: req.RunID, GateTs: req.GateTS,
		GateRevision: req.GateRevision, Allowed: req.Allowed,
		ChannelID: req.ChannelID, RootTs: req.RootTS,
	})
	return msg, wroteRow(err), claimWriteErr(err)
}

// SubmitClaimedGate writes the claimed verdict through the service's transactional gate path,
// fenced by SlackGatePrecondition and correlated by the claim id as the input's client_ref.
func (g gateSubmitter) SubmitClaimedGate(ctx context.Context, req slacksvc.GateSubmitRequest) error {
	return submitClaimedGate(ctx, req, g.svc.SubmitInputWithOptions)
}

// claimedGateSubmitFunc is workersvc.Service.SubmitInputWithOptions, the seam a test fakes.
type claimedGateSubmitFunc func(ctx context.Context, userID, runID uuid.UUID, kind, body string, sel *workersvc.AgentSelection, opts workersvc.SubmitInputOptions) (workersvc.SubmitInputResult, error)

// submitClaimedGate builds the claimed write's options (Precondition bound to the anchor
// coordinates and claim, ClientRef == claim id) and submits through submit.
func submitClaimedGate(ctx context.Context, req slacksvc.GateSubmitRequest, submit claimedGateSubmitFunc) error {
	opts := workersvc.SubmitInputOptions{
		ExpectedGateRevision: req.ExpectedGateRevision,
		Precondition:         workersvc.SlackGatePrecondition(req.ChannelID, req.RootTS, req.GateTS, req.GateRevision, req.ClaimID),
		PostWrite:            workersvc.SlackGatePostWrite(req.ClaimID),
		ClientRef:            req.ClaimID,
	}
	var (
		kind string
		sel  *workersvc.AgentSelection
	)
	switch req.Kind {
	case slacksvc.GateClaimApprove:
		kind, sel = "approve_plan", &workersvc.AgentSelection{Source: req.Source, Exclusions: []string{}}
	case slacksvc.GateClaimRevise:
		kind = "revise_plan"
	case slacksvc.GateClaimReject:
		kind = "reject_plan"
	default:
		return fmt.Errorf("unknown gate claim kind %q", req.Kind)
	}
	body := req.Body
	if kind == "approve_plan" {
		body = ""
	}
	_, err := submit(ctx, req.UserID, req.RunID, kind, body, sel, opts)
	return translateClaimedGateErr(err)
}

func (g gateSubmitter) SettleGateClaim(ctx context.Context, runID, claimID uuid.UUID) (store.SlackRunMessage, bool, error) {
	msg, err := g.q.SettleSlackRunGateClaim(ctx, store.SettleSlackRunGateClaimParams{RunID: runID, ClaimID: claimID})
	return msg, wroteRow(err), claimWriteErr(err)
}

func (g gateSubmitter) RestoreGateClaim(ctx context.Context, runID, claimID uuid.UUID) (store.SlackRunMessage, bool, error) {
	msg, err := g.q.RestoreSlackRunGateClaim(ctx, store.RestoreSlackRunGateClaimParams{RunID: runID, ClaimID: claimID})
	return msg, wroteRow(err), claimWriteErr(err)
}

func (g gateSubmitter) ClearGateClaim(ctx context.Context, runID, claimID uuid.UUID) (store.SlackRunMessage, bool, error) {
	msg, err := g.q.ClearSlackRunGateClaim(ctx, store.ClearSlackRunGateClaimParams{RunID: runID, ClaimID: claimID})
	return msg, wroteRow(err), claimWriteErr(err)
}

// wroteRow and claimWriteErr split a fenced :one write's error: pgx.ErrNoRows is "the fence
// refused, nothing written", not a failure.
func wroteRow(err error) bool { return err == nil }

func claimWriteErr(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}

// ReconcileGateClaim runs workersvc.ReconcileSlackGateClaim and maps its outcome.
func (g gateSubmitter) ReconcileGateClaim(ctx context.Context, runID, claimID uuid.UUID) (slacksvc.GateReconcileResult, error) {
	r, err := g.svc.ReconcileSlackGateClaim(ctx, runID, claimID)
	if err != nil {
		return slacksvc.GateReconcileResult{}, translateClaimedGateErr(err)
	}
	out := map[workersvc.GateReconcileOutcome]slacksvc.GateReconcileOutcome{
		workersvc.GateReconcileNoClaim:  slacksvc.GateReconcileNoClaim,
		workersvc.GateReconcileSettled:  slacksvc.GateReconcileSettled,
		workersvc.GateReconcileRestored: slacksvc.GateReconcileRestored,
		workersvc.GateReconcileCleared:  slacksvc.GateReconcileCleared,
		workersvc.GateReconcilePending:  slacksvc.GateReconcilePending,
	}[r.Outcome]
	return slacksvc.GateReconcileResult{Outcome: out, Row: r.Row, ClaimKind: r.ClaimKind, InputKind: r.InputKind}, nil
}

// translateClaimedGateErr classifies a claimed-gate write for the Slack handlers:
//
//   - nil: the verdict landed (an earlier attempt's commit included).
//   - slacksvc.ErrGateCommitUncertain: COMMIT returned an error (any error). Checked first, so a
//     pgx or pg cause can never be read as a definite failure.
//   - slacksvc.ErrGateNotWritten (also matching the specific slacksvc sentinel when one exists):
//     a typed failure raised before COMMIT was issued, including statement-raised lock_timeout
//     and statement_timeout. Nothing was written.
//   - anything else (a context deadline, a transport error) passes through unclassified and must
//     be treated as uncertain by the caller.
func translateClaimedGateErr(err error) error {
	var mismatch *workersvc.GateRevisionMismatchError
	notWritten := func(specific error) error {
		if specific == nil {
			return fmt.Errorf("%w: %w", slacksvc.ErrGateNotWritten, err)
		}
		return errors.Join(slacksvc.ErrGateNotWritten, specific, err)
	}
	switch {
	case err == nil:
		return nil
	case errors.Is(err, workersvc.ErrCommitUncertain):
		return fmt.Errorf("%w: %w", slacksvc.ErrGateCommitUncertain, err)
	case errors.As(err, &mismatch):
		return notWritten(slacksvc.ErrGateRevisionMismatch)
	case errors.Is(err, workersvc.ErrGateClaimLost):
		return notWritten(slacksvc.ErrGateClaimLost)
	case errors.Is(err, workersvc.ErrGateDeliveryInvalidated):
		return notWritten(slacksvc.ErrGateDeliveryInvalidated)
	case errors.Is(err, workersvc.ErrPlanRevisionPending):
		return notWritten(slacksvc.ErrPlanRevisionPending)
	case errors.Is(err, workersvc.ErrPlanExpired):
		return notWritten(slacksvc.ErrPlanExpired)
	case errors.Is(err, workersvc.ErrReviseCapReached):
		return notWritten(slacksvc.ErrReviseCapReached)
	case errors.Is(err, workersvc.ErrInvalidSelection):
		return notWritten(slacksvc.ErrSelectionRejected)
	case errors.Is(err, workersvc.ErrRunTerminal), errors.Is(err, workersvc.ErrRunNotFound),
		errors.Is(err, workersvc.ErrEvalInputNotAllowed),
		// Transaction setup (BEGIN, SET LOCAL, the initial run lock) failed before any write.
		errors.Is(err, workersvc.ErrGateTxNotStarted),
		errors.Is(err, workersvc.ErrCapabilityUnmet), errors.Is(err, workersvc.ErrReconciliationRequired),
		errors.Is(err, workersvc.ErrSemanticGateMismatch), errors.Is(err, workersvc.ErrGateClaimNotApplicable),
		// The plan's milestones moved under the approve: refused before COMMIT while the run can
		// still be at the claimed revision, so the claim is restored (PRD #4847 D15), not kept as
		// a superseded gate.
		errors.Is(err, workersvc.ErrApprovalMilestonesMoved),
		isStatementTimeout(err):
		return notWritten(nil)
	}
	return err
}

// isStatementTimeout reports a lock_timeout (55P03) or statement_timeout (57014 "statement
// timeout") raised by a statement. Both fire before COMMIT is issued, so the transaction never
// committed. A 57014 from a client-side cancel is not matched: that stays unclassified.
func isStatementTimeout(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return pgErr.Code == "55P03" || (pgErr.Code == "57014" && strings.Contains(pgErr.Message, "statement timeout"))
}

// SubmitAnswers adapts the Slack clarification answer (PRD #88 M3, PRD #4847 module 2) to
// workersvc.SubmitAnswers. The wire body is built inside workersvc from its own AnswerBody,
// so Slack cannot drift into a second contract for the same input kind, and slacksvc stays
// free of a workersvc import.
//
// The question id and the answers pass through UNMODIFIED: the id is compared for equality
// against runs.open_question_id and never parsed for meaning, and answers are index-aligned
// with the question payload (the replier sends exactly one, at index 0, deliberately: repeating
// one message under every question would assert it answers each).
//
// The anchor coordinates become a workersvc Precondition that runs under the run lock: it
// locks the run's slack_run_messages row and refuses unless channel, root, question ts and
// question id still match, so an answer written against a card a re-card replaced is refused.
//
// The run can leave the question between the replier reading its status and this call
// landing, so the sentinels are translated rather than letting a silent drop leave the user
// with neither a check nor an explanation.
func (g gateSubmitter) SubmitAnswers(ctx context.Context, userID, runID uuid.UUID, questionID string, answers []string, opts slacksvc.AnswerOptions) error {
	mode := workersvc.AnswerRequired
	if opts.Mode == slacksvc.AnswerRecordOnly {
		mode = workersvc.AnswerRecordOnly
	}
	_, err := g.svc.SubmitAnswers(ctx, userID, runID, questionID, answers, workersvc.AnswerOptions{
		Precondition: workersvc.SlackAnswerAnchorPrecondition(opts.ChannelID, opts.RootTS, opts.QuestionTS, opts.QuestionID, opts.QuestionDigest),
		Mode:         mode,
		Label:        opts.Label,
	})
	return translateAnswerErr(err)
}

// translateAnswerErr maps workersvc's answer sentinels onto slacksvc's. ErrCommitUncertain is
// checked first: it wraps the underlying commit error, which must never be read as any other
// outcome.
func translateAnswerErr(err error) error {
	var tl *workersvc.AnswerTotalTooLongError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, workersvc.ErrCommitUncertain):
		return slacksvc.ErrAnswerUncertain
	case errors.Is(err, workersvc.ErrAnswerAlreadySubmitted):
		return slacksvc.ErrAnswerAlreadySubmitted
	case errors.Is(err, workersvc.ErrAnswerCardReplaced):
		return slacksvc.ErrAnswerCardReplaced
	case errors.Is(err, workersvc.ErrStaleAnswer):
		return slacksvc.ErrAnswerStale
	case errors.Is(err, workersvc.ErrRunNotAwaitingInput):
		return slacksvc.ErrNotAwaitingInput
	case errors.As(err, &tl):
		return &slacksvc.AnswerTotalTooLongError{Total: tl.Total, Limit: tl.Limit}
	case errors.Is(err, workersvc.ErrInvalidAnswer):
		return slacksvc.ErrAnswerInvalid
	}
	return err
}

// translateExtendErr maps ExtendFromCard's refusals to the *slacksvc.CardPressError an Extend press
// shows: the user-safe text (built here, so it can carry user-facing punctuation without tripping
// ST1005) and the card refresh to ask for. ErrCommitUncertain is checked first: it wraps the
// underlying commit error, which must never be read as any other outcome, and it asks for one plain
// mark. A stale or mode-changed press asks for a forced redraw: the service returns those only after
// its in-transaction ownership and anchor checks, so the card the presser holds is the run's card and
// is out of date. Every other refusal asks for nothing, and so does anything unrecognised, which
// takes the retry text.
func translateExtendErr(err error) *slacksvc.CardPressError {
	press := func(text string, refresh slacksvc.CardRefresh) *slacksvc.CardPressError {
		return &slacksvc.CardPressError{Text: text, Refresh: refresh}
	}
	switch {
	case err == nil:
		return nil
	case errors.Is(err, workersvc.ErrCommitUncertain):
		return press(slacksvc.CardExtendRetryText, slacksvc.CardRefreshReconcile)
	case errors.Is(err, workersvc.ErrExtendStale):
		return press("This run's time budget changed since this card was drawn; the card is refreshed", slacksvc.CardRefreshForced)
	case errors.Is(err, workersvc.ErrExtendModeChanged):
		return press("This run paused at its time limit; the card now offers Extend and resume", slacksvc.CardRefreshForced)
	case errors.Is(err, workersvc.ErrExtendDisabled):
		return press("Extending runs is turned off on this uzi instance.", slacksvc.CardRefreshNone)
	case errors.Is(err, workersvc.ErrExtensionLimitReached):
		return press("This run has reached its total time limit, so it can't be extended.", slacksvc.CardRefreshNone)
	case errors.Is(err, workersvc.ErrExtendNotTimed), errors.Is(err, workersvc.ErrEvalInputNotAllowed),
		errors.Is(err, workersvc.ErrBaseAttestationHeld):
		return press("This run can't be extended. Open it in uzi for its options.", slacksvc.CardRefreshNone)
	case errors.Is(err, workersvc.ErrExtendFreshResume):
		return press("This run is moving to another worker; extend it in uzi once that finishes.", slacksvc.CardRefreshNone)
	case errors.Is(err, workersvc.ErrRunNotFound):
		return press("That run isn't yours, or it no longer exists.", slacksvc.CardRefreshNone)
	case errors.Is(err, workersvc.ErrRunTerminal):
		return press("That run has already finished.", slacksvc.CardRefreshNone)
	case errors.Is(err, workersvc.ErrCardAnchorMoved), errors.Is(err, workersvc.ErrCardDeliveryInvalidated):
		return press("This card is no longer live. Use the newest run card in your uzi DM.", slacksvc.CardRefreshNone)
	}
	return press(slacksvc.CardExtendRetryText, slacksvc.CardRefreshNone)
}

// LiveChatForUser adapts the Slack chat opener's Decision 3 refusal to the run
// service (PRD #191 M2): the newest non-terminal chat run for the user, if any.
func (g gateSubmitter) LiveChatForUser(ctx context.Context, userID uuid.UUID) (store.Run, bool, error) {
	return g.svc.LiveChatForUser(ctx, userID)
}

// CreateChatRun adapts the Slack chat opener to the run service (PRD #191 M2): it
// queues a kind='chat' run seeded with the opening message. The Slack path has
// already drawn from the shared chat spend budget before calling this.
func (g gateSubmitter) CreateChatRun(ctx context.Context, userID uuid.UUID, message string) (store.Run, error) {
	return g.svc.CreateChatRun(ctx, userID, message)
}

// HasOnlineWorker adapts the opener's no-worker check (PRD #191 M6).
func (g gateSubmitter) HasOnlineWorker(ctx context.Context, userID uuid.UUID) (bool, error) {
	return g.svc.HasOnlineWorker(ctx, userID)
}

// MaintenanceNotice adapts the create-time maintenance notice (PRD #3454).
func (g gateSubmitter) MaintenanceNotice(ctx context.Context) string {
	st, err := store.ReadInstanceIntakePause(ctx, g.q)
	if err != nil {
		slog.Warn("read intake pause for create notice", "error", err)
		return ""
	}
	return store.MaintenanceNoticeText(st)
}

// EndChat adapts the Slack End-chat button (PRD #191 M6): cancel the live chat, with
// the terminal/not-found sentinels translated for the ChatActions handler.
func (g gateSubmitter) EndChat(ctx context.Context, userID, runID uuid.UUID) error {
	_, err := g.svc.EndChat(ctx, userID, runID)
	switch {
	case errors.Is(err, workersvc.ErrRunTerminal):
		return slacksvc.ErrChatEnded
	case errors.Is(err, workersvc.ErrRunNotFound):
		return slacksvc.ErrChatGone
	}
	return err
}

// ContinueChat adapts the Slack Continue button (PRD #191 M6): mint a fresh chat
// resuming a terminal one, returning the new run's id, with sentinels translated.
func (g gateSubmitter) ContinueChat(ctx context.Context, userID, runID uuid.UUID) (uuid.UUID, error) {
	run, err := g.svc.ContinueChat(ctx, userID, runID)
	switch {
	case errors.Is(err, workersvc.ErrChatNotEnded):
		return uuid.Nil, slacksvc.ErrChatNotEndedYet
	case errors.Is(err, workersvc.ErrRunNotFound):
		return uuid.Nil, slacksvc.ErrChatGone
	case err != nil:
		return uuid.Nil, err
	}
	return run.ID, nil
}

// SubmitChatMessage adapts a Slack thread reply on a chat run to the run service
// (PRD #191 Decision 5): it rides SubmitChatMessage (turn cap + terminal 409 enforced
// at the boundary), drops the result the replier does not use, and translates the two
// user-facing sentinels into the slacksvc ones so the replier can say which happened —
// the same translate-in-main pattern SubmitInput/SubmitApproval/SubmitAnswers use to
// keep slacksvc free of a workersvc import.
func (g gateSubmitter) SubmitChatMessage(ctx context.Context, userID, runID uuid.UUID, message string) error {
	_, err := g.svc.SubmitChatMessage(ctx, userID, runID, message)
	switch {
	case errors.Is(err, workersvc.ErrChatTurnCapReached):
		return slacksvc.ErrChatTurnCapReached
	case errors.Is(err, workersvc.ErrRunTerminal):
		return slacksvc.ErrChatEnded
	}
	return err
}

// ConfirmProposalForUser adapts the Slack proposal card's Create to the run service
// (PRD #191 M4): the lifted claim-first forge write (M1). It converts the workersvc
// CreatedIssue to the slacksvc one and translates the proposal sentinels so ChatActions
// can tell already-handled (edit the card) from not-yours (ephemeral) from a forge
// failure (retry), all without a workersvc import on the slacksvc side.
func (g gateSubmitter) ConfirmProposalForUser(ctx context.Context, userID, runID, propID uuid.UUID) (slacksvc.CreatedIssue, error) {
	ci, err := g.svc.ConfirmProposalForUser(ctx, userID, runID, propID)
	if err != nil {
		return slacksvc.CreatedIssue{}, translateConfirmProposalErr(err)
	}
	return slacksvc.CreatedIssue{IID: ci.IID, WebURL: ci.WebURL, Title: ci.Title}, nil
}

// translateConfirmProposalErr maps a workersvc confirm failure to the slacksvc sentinel. The
// issue-write refusal on a linked repo is matched BEFORE ErrForgeIssueWrite because workersvc
// wraps it inside that error: retrying can never succeed, so Slack must not say "press Create
// again".
func translateConfirmProposalErr(err error) error {
	switch {
	case errors.Is(err, workersvc.ErrProposalNotPending):
		return slacksvc.ErrChatProposalHandled
	case errors.Is(err, workersvc.ErrProposalNotFound):
		return slacksvc.ErrChatProposalGone
	case errors.Is(err, workersvc.ErrRepoNeverEnabled):
		return slacksvc.ErrChatProposalRepoNeverEnabled
	case errors.Is(err, issuesource.ErrIssueWriteNotOffered):
		return slacksvc.ErrChatProposalLinkedRepo
	case errors.Is(err, workersvc.ErrProposalRepoGone),
		errors.Is(err, workersvc.ErrForgeBuild),
		errors.Is(err, workersvc.ErrForgeIssueWrite),
		errors.Is(err, workersvc.ErrForgesUnavailable):
		return slacksvc.ErrChatProposalForge
	}
	return err
}

// DismissProposalForUser adapts the Slack proposal card's Dismiss (PRD #191 M4): the
// ownership-checked, forge-free dismiss, with the two lookup sentinels translated.
func (g gateSubmitter) DismissProposalForUser(ctx context.Context, userID, runID, propID uuid.UUID) error {
	err := g.svc.DismissProposalForUser(ctx, userID, runID, propID)
	switch {
	case errors.Is(err, workersvc.ErrProposalNotPending):
		return slacksvc.ErrChatProposalHandled
	case errors.Is(err, workersvc.ErrProposalNotFound):
		return slacksvc.ErrChatProposalGone
	}
	return err
}

// StartRunFromCard adapts the Slack start-run card's Start (PRD #191 M5): the lifted,
// path-keyed, PRD-gated StartRunForUserByPath. On refusal it returns an error whose
// MESSAGE is user-safe (built from the gate sentinels below, mirroring the web start
// button's intent) and logs the raw cause, so slacksvc surfaces a helpful line without
// importing workersvc.
func (g gateSubmitter) StartRunFromCard(ctx context.Context, userID uuid.UUID, repoPath string, issueIID int64) (uuid.UUID, error) {
	// nil explicit (PRD #1429 M2): the Slack start-run card has no harness picker, so it uses
	// implicit D11 resolution.
	run, err := g.svc.StartRunForUserByPath(ctx, userID, repoPath, issueIID, nil, nil, nil)
	if err == nil {
		return run.ID, nil
	}
	if isInternalStartRunErr(err) {
		slog.Error("slack start-run card", "repo", repoPath, "issue_iid", issueIID, "error", err)
	}
	return uuid.Nil, errors.New(startRunCardMessage(err))
}

// CancelRunFromCard adapts the Slack cancel-run card (PRD #322) and the live run card's
// Cancel run button (PRD #4846). A nil fence (the chat cancel card) is today's owner-only
// SubmitInput(cancel); a fence runs the cancel under the card's anchor and the presser's
// link (workersvc.CancelFromCard) and reports whether the cancel was handed to a live
// worker. On refusal it returns an error whose MESSAGE is user-safe (built from the run
// sentinels, mirroring StartRunFromCard), so slacksvc surfaces a helpful line without
// importing workersvc. run_id is untrusted → the service re-resolves it.
func (g gateSubmitter) CancelRunFromCard(ctx context.Context, userID, runID uuid.UUID, reason string, fence *slacksvc.CardFence) (bool, error) {
	return cancelRunFromCard(ctx, userID, runID, reason, fence, g.svc.SubmitInput, g.svc.CancelFromCard)
}

// cancelSubmitFunc is workersvc.Service.SubmitInput and cancelFromCardFunc is
// workersvc.Service.CancelFromCard: the two entries a cancel can take, the seams a test fakes.
type (
	cancelSubmitFunc   func(ctx context.Context, userID, runID uuid.UUID, kind, body string, sel *workersvc.AgentSelection) (workersvc.SubmitInputResult, error)
	cancelFromCardFunc func(ctx context.Context, userID, runID uuid.UUID, reason string, anchor workersvc.CardAnchor) (workersvc.SubmitInputResult, error)
)

// cancelRunFromCard routes a cancel by its fence. nil fence: submit("cancel", reason), so the
// chat card (reason "") is byte-identical to the path before the run card existed, and
// CancelFromCard is never reached. A fence: fromCard with the fence mapped to the service's
// anchor (the presser's Slack id, the press's channel and message, and the post-commit hook).
// stopping is true when the cancel awaits the run's live worker, false when it was applied
// server-side. Errors become user-safe messages; only an unexpected one is logged at error level.
func cancelRunFromCard(ctx context.Context, userID, runID uuid.UUID, reason string, fence *slacksvc.CardFence, submit cancelSubmitFunc, fromCard cancelFromCardFunc) (bool, error) {
	var (
		res workersvc.SubmitInputResult
		err error
	)
	if fence == nil {
		res, err = submit(ctx, userID, runID, "cancel", reason, nil)
	} else {
		res, err = fromCard(ctx, userID, runID, reason, workersvc.CardAnchor{
			ChannelID: fence.ChannelID, RootTS: fence.RootTS,
			PresserSlackID: fence.SlackUserID, OnCommitted: fence.OnCommitted,
		})
	}
	if err != nil {
		if !isExpectedCancelRefusal(err) {
			slog.Error("slack cancel-run card", "run_id", runID, "error", err)
		}
		return false, errors.New(cancelRunCardMessage(err))
	}
	return !res.ServerSide, nil
}

// isExpectedCancelRefusal reports whether err is one of the typed refusals a cancel can meet
// in normal operation (a foreign, finished or moved run, a result waiting on its worker, a
// card that is no longer the run's, an eval-controlled run), which are not worth an error log.
func isExpectedCancelRefusal(err error) bool {
	for _, target := range []error{
		workersvc.ErrRunNotFound, workersvc.ErrRunTerminal, workersvc.ErrOutcomePendingConfirmationRequired,
		workersvc.ErrCardAnchorMoved, workersvc.ErrCardDeliveryInvalidated, workersvc.ErrCardRetry,
		workersvc.ErrEvalInputNotAllowed,
	} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

// cancelRunCardMessage maps a cancel error (SubmitInput(cancel) or CancelFromCard) to a
// user-safe Slack message, mirroring startRunCardMessage: the string is built here (not a
// literal in errors.New) so the message can carry user-facing punctuation without tripping
// ST1005. ErrCardRetry (the run moved while it was locked) is retryable and takes the generic line.
func cancelRunCardMessage(err error) string {
	switch {
	case errors.Is(err, workersvc.ErrRunNotFound):
		return "That run isn't yours, or it no longer exists."
	case errors.Is(err, workersvc.ErrRunTerminal):
		return "That run has already finished."
	case errors.Is(err, workersvc.ErrOutcomePendingConfirmationRequired):
		return "This run has a result waiting on its worker; resolve it in uzi"
	case errors.Is(err, workersvc.ErrEvalInputNotAllowed):
		return slacksvc.EvalInputNotAllowedText
	case errors.Is(err, workersvc.ErrCardAnchorMoved), errors.Is(err, workersvc.ErrCardDeliveryInvalidated):
		return "This card is no longer live. Use the newest run card in your uzi DM."
	default:
		return "Couldn't cancel that run right now — try again, or cancel it in uzi."
	}
}

// ExtendRunFromCard adapts the live run card's Extend button (PRD #4846) to the run service:
// workersvc.ExtendFromCard under the press's anchor and presser. Every refusal comes back as a
// *slacksvc.CardPressError carrying its user-safe text and the card refresh it asks for.
func (g gateSubmitter) ExtendRunFromCard(ctx context.Context, userID, runID uuid.UUID, snap workersvc.CardExtendSnapshot, fence *slacksvc.CardFence) error {
	return extendRunFromCard(ctx, userID, runID, snap, fence, g.svc.ExtendFromCard)
}

// extendFromCardFunc is workersvc.Service.ExtendFromCard, the seam a test fakes.
type extendFromCardFunc func(ctx context.Context, userID, runID uuid.UUID, snap workersvc.CardExtendSnapshot, anchor workersvc.CardAnchor) (workersvc.SubmitInputResult, error)

// extendRunFromCard routes an Extend press to fromCard with the fence mapped to the service's
// anchor (the presser's Slack id, the press's channel and message, and the post-commit hook). A nil
// fence is refused before the service is reached: an extension is only ever written under a card's
// anchor. Errors become *slacksvc.CardPressError (translateExtendErr); only an unexpected one is
// logged at error level.
func extendRunFromCard(ctx context.Context, userID, runID uuid.UUID, snap workersvc.CardExtendSnapshot, fence *slacksvc.CardFence, fromCard extendFromCardFunc) error {
	if fence == nil {
		return &slacksvc.CardPressError{Text: slacksvc.CardExtendRetryText}
	}
	_, err := fromCard(ctx, userID, runID, snap, workersvc.CardAnchor{
		ChannelID: fence.ChannelID, RootTS: fence.RootTS,
		PresserSlackID: fence.SlackUserID, OnCommitted: fence.OnCommitted,
	})
	if err == nil {
		return nil
	}
	if !isExpectedExtendRefusal(err) {
		slog.Error("slack extend-run card", "run_id", runID, "error", err)
	}
	return translateExtendErr(err)
}

// isExpectedExtendRefusal reports whether err is one of the typed refusals an Extend press meets in
// normal operation, which are not worth an error log. An unknown commit outcome, a transaction that
// did not start and anything unrecognised are logged.
func isExpectedExtendRefusal(err error) bool {
	if errors.Is(err, workersvc.ErrCommitUncertain) {
		return false
	}
	for _, target := range []error{
		workersvc.ErrExtendStale, workersvc.ErrExtendModeChanged, workersvc.ErrExtendDisabled,
		workersvc.ErrExtensionLimitReached, workersvc.ErrExtendNotTimed, workersvc.ErrBaseAttestationHeld,
		workersvc.ErrEvalInputNotAllowed, workersvc.ErrExtendFreshResume, workersvc.ErrRunNotFound,
		workersvc.ErrRunTerminal, workersvc.ErrCardAnchorMoved, workersvc.ErrCardDeliveryInvalidated,
		workersvc.ErrCardRetry,
	} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

// SteerRunFromCard adapts a Slack steer reply to the run service (PRD #322 M4): the
// owner-only SubmitInput(follow_up) on the pending's TARGET issue run. On refusal it
// returns an error whose MESSAGE is user-safe (built from the run sentinels, mirroring
// CancelRunFromCard), so slacksvc surfaces a helpful line without importing workersvc.
// run_id is untrusted → SubmitInput re-resolves ownership, terminality, and the
// chat-vs-issue kind (a chat target returns ErrChatInputNotAllowed).
func (g gateSubmitter) SteerRunFromCard(ctx context.Context, userID, runID uuid.UUID, message string) error {
	_, err := g.svc.SubmitInput(ctx, userID, runID, "follow_up", message, nil)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, workersvc.ErrChatInputNotAllowed),
		errors.Is(err, workersvc.ErrRunNotFound),
		errors.Is(err, workersvc.ErrRunTerminal),
		errors.Is(err, workersvc.ErrEvalInputNotAllowed),
		errors.Is(err, workersvc.ErrFollowUpFinalizing):
		return errors.New(steerRunCardMessage(err))
	default:
		slog.Error("slack steer-run card", "run_id", runID, "error", err)
		return errors.New(steerRunCardMessage(err))
	}
}

// steerRunCardMessage maps a SubmitInput(follow_up) error to a user-safe Slack message,
// mirroring cancelRunCardMessage. A chat-run target is the steer-specific case: follow_up
// is rejected for a chat run (ErrChatInputNotAllowed), and the message points the user at
// the chat itself rather than leaving them confused.
func steerRunCardMessage(err error) string {
	switch {
	case errors.Is(err, workersvc.ErrChatInputNotAllowed):
		return "Steering applies to issue runs, not chats — reply in the chat itself to continue it."
	case errors.Is(err, workersvc.ErrRunNotFound):
		return "That run isn't yours, or it no longer exists."
	case errors.Is(err, workersvc.ErrRunTerminal):
		return "That run has already finished."
	case errors.Is(err, workersvc.ErrEvalInputNotAllowed):
		return slacksvc.EvalInputNotAllowedText
	case errors.Is(err, workersvc.ErrFollowUpFinalizing):
		// Issue #4479: the worker is finalizing the run; retrying cannot succeed.
		return "That run is finishing; your follow-up was not delivered."
	default:
		return "Couldn't steer that run right now — try again, or steer it in uzi."
	}
}

// isInternalStartRunErr reports whether a StartRun error is an unexpected/internal
// failure worth logging (vs a user-actionable gate refusal).
func isInternalStartRunErr(err error) bool {
	switch {
	case errors.Is(err, workersvc.ErrRepoNotFound), errors.Is(err, workersvc.ErrIssueNotFound),
		errors.Is(err, workersvc.ErrRepoNeverEnabled),
		errors.Is(err, workersvc.ErrNotPRDIssue),
		errors.Is(err, workersvc.ErrActiveRunExists), errors.Is(err, workersvc.ErrBranchInUse),
		errors.Is(err, workersvc.ErrDescriptionTooLarge), errors.Is(err, workersvc.ErrForgeIssueRead):
		return false
	default:
		return true
	}
}

// startRunCardMessage maps a StartRun error to a user-safe Slack message, mirroring the
// intent of the web start button's per-sentinel copy (the web chat card gets the
// byte-identical HTTP copy; this is the DM paraphrase).
func startRunCardMessage(err error) string {
	switch {
	case errors.Is(err, workersvc.ErrRepoNotFound):
		return "That repo isn't yours, or it no longer exists."
	case errors.Is(err, store.ErrRepoSourceLocked):
		// Checked first: ErrRepoSourceLocked matches ErrRepoNeverEnabled under errors.Is, but
		// enabling the repo is refused, so the never-enabled advice would be wrong.
		return "That repo's issues were on an issue tracker link that was removed, so it can't be used in uzi."
	case errors.Is(err, workersvc.ErrRepoNeverEnabled):
		return "That repo has never been enabled; enable it in uzi first."
	case errors.Is(err, workersvc.ErrIssueNotFound):
		return "That issue isn't on this repo's board."
	case errors.Is(err, workersvc.ErrNotPRDIssue):
		return "This issue isn't marked as uzi's work; add the configured uzi label or assign it to uzi first."
	case errors.Is(err, workersvc.ErrActiveRunExists):
		return "A run is already in progress for this issue."
	case errors.Is(err, workersvc.ErrBranchInUse):
		return "A CI-fix or MR-rework run is already working this issue's branch — cancel it first."
	case errors.Is(err, workersvc.ErrDescriptionTooLarge):
		return "That issue's description is too large to run."
	case errors.Is(err, workersvc.ErrForgeIssueRead):
		return "Couldn't read that issue from the forge — check the issue number."
	default:
		return "Couldn't start the run right now — try from the Chat page in uzi."
	}
}

// seedAdmin retains the server's boot entry point for the shared production helper.
func seedAdmin(ctx context.Context, pool *pgxpool.Pool, cfg config.Config) error {
	return seed.Admin(ctx, pool, cfg)
}

// stripXFF removes the forwarding headers from every request on the TLS listener
// (PRD #58 M3). Layer (b) of two — layer (a) is the subset router in
// handler.WorkerRoutes.
//
// WHY THIS EXISTS, so nobody simplifies it away:
//
// mw.ClientIP trusts X-Forwarded-For based on the PEER IP alone — it knows nothing
// about which listener or route the request arrived on. In a cluster deployment
// TRUSTED_PROXIES is set to the whole pod CIDR, because pod IPs are dynamic and no
// narrower value is maintainable. Hosted worker pods get IPs inside it, so they are
// trusted proxies BY CONSTRUCTION. Until PRD #58 M3 nothing could
// exploit that, because the api NetworkPolicy admitted web pods and nothing else —
// and M3's own Decision 5(a) rule, which admits the worker namespace to this port,
// is exactly what removes that mitigation. Without this, a compromised worker (the
// agent runs a model against a user's cloned repo — squarely in the threat model,
// it is why agent/src/guardrails.ts exists) could POST /api/auth/login with a
// rotating XFF and defeat the per-IP auth rate limit outright. Layer (a) already
// takes /api/auth/* off this listener; this makes the property hold for every route
// on it, now and later.
//
// The blast radius is the RATE LIMITER ONLY, and stating it precisely matters more
// than stating it dramatically: ClientIP has exactly three call sites, all in
// ratelimit.go, and no migration defines an IP column — uzi persists no client IP
// anywhere, so there is no audit attribution to forge. A bypassed brute-force
// control on the admin login is the whole of it, and is reason enough.
//
// Narrowing TRUSTED_PROXIES is NOT the fix and was rejected: pod IPs are dynamic,
// which is why the whole-CIDR value exists in the first place. This makes
// docs/configuration.md's claim ("no X-Forwarded-For is trusted from workers") true
// BY CONSTRUCTION rather than by CIDR bookkeeping that a future pod-CIDR change
// would silently invalidate.
//
// THE ONE CONDITION THAT WOULD CHANGE THIS: the TLS listener exists for clients
// that dial the api DIRECTLY — hosted workers and the controller — so they are
// never proxied and an XFF on this hop can only be forgery. If anyone ever fronts
// this port with a real reverse proxy, this is the line they must revisit; deleting
// it silently re-opens the bypass above.
//
// Only X-Forwarded-For is read today (mw.ClientIP); X-Real-IP and Forwarded are
// dropped too so a future middleware that reads either cannot inherit the hole.
func stripXFF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del("X-Forwarded-For")
		r.Header.Del("X-Real-IP")
		r.Header.Del("Forwarded")
		next.ServeHTTP(w, r)
	})
}

// slackCardSource is the slacksvc.RunCardSource: the run detail the live run card renders, read
// through the handler's RunDetail as the run's owner (never widened to an admin's view) and
// trimmed to what the card projects.
type slackCardSource struct {
	h *handler.Handler
	q *store.Queries
}

func (s slackCardSource) RunCard(ctx context.Context, ownerID, runID uuid.UUID) (apitypes.RunDTO, time.Time, error) {
	dto, readAt, _, err := s.RunCardRow(ctx, ownerID, runID)
	return dto, readAt, err
}

// RunCardRow is slacksvc.RunCardRowSource: the same single read, plus the run row the DTO was built
// from (RunDetailMeta.Run), from which the card draws its Cancel and Extend controls.
func (s slackCardSource) RunCardRow(ctx context.Context, ownerID, runID uuid.UUID) (apitypes.RunDTO, time.Time, store.Run, error) {
	owner, err := s.q.GetUserByID(ctx, ownerID)
	if err != nil {
		return apitypes.RunDTO{}, time.Time{}, store.Run{}, fmt.Errorf("load run owner: %w", err)
	}
	owner.IsAdmin = false
	dto, meta, err := s.h.RunDetail(ctx, owner, runID, handler.RunDetailOptions{OwnerOnly: true, ForCard: true})
	return dto, meta.ReadAt, meta.Run, err
}

var _ slacksvc.RunCardRowSource = slackCardSource{}
