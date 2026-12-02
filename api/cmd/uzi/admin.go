package main

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

// newAdminCmd — `uzi admin`. Read-only by construction: the admin write
// endpoints are cookie-only, so there is nothing for the CLI to call. Needs a
// uza_ (admin_ro) token; a 403 from the scope gate maps to exit 3 with an
// actionable message (statusError in the client).
func newAdminCmd(env Env, gf *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "admin",
		Short: "Read-only admin views (requires an admin-scoped token)",
	}

	users := &cobra.Command{
		Use:   "users",
		Short: "List all users",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := env.client(gf)
			if err != nil {
				return err
			}
			us, err := c.AdminListUsers(cmd.Context())
			if err != nil {
				return err
			}
			p := env.printer(gf)
			if p.Format == uzicli.FormatJSON {
				return p.JSON(us)
			}
			rows := make([][]string, 0, len(us))
			for _, u := range us {
				rows = append(rows, []string{u.ID, u.Email, boolStr(u.IsAdmin)})
			}
			return p.Table([]string{"ID", "EMAIL", "ADMIN"}, rows)
		},
	}

	var runsAll bool
	var runsUser, runsSince, runsStatus string
	runs := &cobra.Command{
		Use:   "runs",
		Short: "List active runs across the factory (newest 500), or every run with --all",
		Long: "List the newest 500 non-terminal runs across all users, excluding chat, judge, and cross-check runs.\n\n" +
			"--all lists runs of every status instead (admin run debug, read-only, audited), newest first, " +
			"capped at 500: narrow with --user <uuid|email> (one owner), --since <RFC3339> (created at or after) " +
			"and --status <a,b> (comma-separated run statuses, e.g. failed,cancelled). " +
			"It needs the server flag UZI_ADMIN_RUN_DEBUG and an admin_ro (uza_) token. --json then emits " +
			"the {runs, truncated} envelope.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			// Flag presence, not value, decides: an explicitly empty --user, --since or --status
			// (e.g. an unset shell variable) is a usage error, never a silent widening.
			userSet, sinceSet, statusSet := cmd.Flags().Changed("user"), cmd.Flags().Changed("since"), cmd.Flags().Changed("status")
			var statuses []string
			userEmail := ""
			if !runsAll {
				if userSet || sinceSet || statusSet {
					return uzicli.Exitf(uzicli.ExitUsage, "--user, --since and --status need --all")
				}
			} else {
				if statusSet {
					var err error
					if statuses, err = parseAdminRunsStatuses(runsStatus); err != nil {
						return err
					}
				}
				if userSet {
					switch id, err := uuid.Parse(runsUser); {
					case err == nil:
						runsUser = id.String()
					case strings.Contains(runsUser, "@"):
						userEmail, runsUser = runsUser, ""
					default:
						return uzicli.Exitf(uzicli.ExitUsage, "invalid --user %q: a user UUID or email is required", cellText(runsUser))
					}
				}
				if sinceSet {
					if _, err := time.Parse(time.RFC3339, runsSince); err != nil {
						return uzicli.Exitf(uzicli.ExitUsage, "invalid --since %q: an RFC3339 time such as 2026-01-02T15:04:05Z is required", cellText(runsSince))
					}
				}
			}
			c, err := env.client(gf)
			if err != nil {
				return err
			}
			if runsAll {
				if userEmail != "" {
					id, err := resolveAdminUserEmail(cmd, env, c, userEmail)
					if err != nil {
						return err
					}
					runsUser = id
				}
				return runAdminRunsAll(cmd, env, gf, c, runsUser, runsSince, statuses)
			}
			rs, err := c.AdminListRuns(cmd.Context())
			if err != nil {
				return err
			}
			p := env.printer(gf)
			if p.Format == uzicli.FormatJSON {
				return p.JSON(rs)
			}
			return renderAdminRunRows(p, rs)
		},
	}
	runs.Flags().BoolVar(&runsAll, "all", false, "list runs of every status (admin run debug; needs UZI_ADMIN_RUN_DEBUG on the server)")
	runs.Flags().StringVar(&runsUser, "user", "", "with --all: only this owner's runs (user UUID or email)")
	runs.Flags().StringVar(&runsSince, "since", "", "with --all: only runs created at or after this RFC3339 time")
	runs.Flags().StringVar(&runsStatus, "status", "", "with --all: only runs in these statuses (comma-separated, e.g. failed,cancelled)")

	workers := &cobra.Command{
		Use:   "workers",
		Short: "List all workers across the factory",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := env.client(gf)
			if err != nil {
				return err
			}
			ws, err := c.AdminListWorkers(cmd.Context())
			if err != nil {
				return err
			}
			p := env.printer(gf)
			if p.Format == uzicli.FormatJSON {
				return p.JSON(ws)
			}
			rows := make([][]string, 0, len(ws))
			for _, w := range ws {
				// 🔴 THE CROSS-TENANT ONE. This prints another user's worker name into an
				// ADMIN's terminal, and worker names are validated for length only — no
				// control-character check, no Cf check, and workers.name carries no CHECK.
				// So a crafted name is terminal control injection into someone else's
				// session, and an embedded newline forges a row in a table an admin reads
				// to make decisions. Strictly worse than the token-label case, where the
				// validator had already put ANSI out of reach.
				//
				// The render site is the trust boundary and does not depend on the
				// validator holding; hardening the validator is a separate change.
				//
				// 🔴 THE SIGNPOST THIS COMMENT USED TO CARRY IS DISCHARGED (#180). It read
				// "`uzi admin cli-tokens` below renders `t.Name` raw ... it goes up as a
				// follow-up", and that is no longer true of this file: uzicli.Printer.Table
				// now runs CellText over every header and every cell, so the cli-tokens
				// table below — and every other table in the CLI — is sanitized at the
				// render boundary whether or not its call site remembers.
				//
				// The explicit cellText here STAYS, and not out of caution. It states at the
				// call site that this value is untrusted, which the boundary cannot say; it
				// is idempotent, so it costs nothing; and a per-cell call survives a
				// refactor that stops routing through Printer.Table, which the direct
				// writers in version.go and root.go are the standing proof of.
				//
				// #169's OTHER half is untouched and still open: worker names have no
				// validator at all (handler/workers.go checks length only, and workers.name
				// carries no CHECK), so ESC remains STORABLE in one. That is a behaviour
				// change to a shipped endpoint and belongs in its own MR.
				// VERSION is the worker's self-reported version — untrusted, so cellText, with
				// the same sanitize-then-"-" fold `uzi worker list` uses (a version that is all
				// format characters must still read "-", not blank). UPGRADE reuses upgradeCell
				// (worker.go), the SAME five-state renderer `uzi worker list` uses, so the two
				// consumers never describe a worker differently — this is the roll-health column
				// the admin list was missing (PRD #1484). BLOCKING is the compact
				// container/reason behind an upgrade_failed, through cellText.
				version := cellText(strOr(w.Version, ""))
				if version == "" {
					version = "-"
				}
				disk := "-"
				if len(w.DiskPressureVolumes) > 0 {
					disk = cellText(strings.Join(w.DiskPressureVolumes, ","))
				}
				cleanup := "-"
				if w.CleanupPending {
					cleanup = "cleanup pending"
				}
				rows = append(rows, []string{
					w.ID, cellText(w.OwnerEmail), cellText(w.Name), statusCell(w.WorkerDTO),
					version, upgradeCell(w.WorkerDTO), blockingCell(w.WorkerDTO),
					workerSlots(w.WorkerDTO), workerCrossCheckSlots(w.WorkerDTO), reportedRunsCell(w.WorkerDTO), disk, cleanup, largestRunCell(w.WorkerDTO), outboxCell(w.WorkerDTO),
				})
			}
			// VERSION / UPGRADE / BLOCKING (PRD #1484 M3): the roll health the admin list finally
			// carries, now that ListAllWorkers joins worker_upgrade_reports (M2) — cross-user,
			// so an admin can see which owner's fleet is stuck rolling and why. RUNS (PRD #1390
			// M2c): what each worker SAYS it is executing, summarized per phase. OUTBOX (PRD
			// #1391 M5): the depth of a worker's locally-buffered updates waiting to replay —
			// "-" in the steady state, a count while the api was unreachable. RUNS/UPGRADE/OUTBOX
			// share their renderers with `uzi worker list` (worker.go), read off the embedded
			// WorkerDTO. LARGEST RUN (PRD #1809 M6, D8) is the HOME size of each worker's largest
			// run, the same largestRunCell `uzi worker list` uses; it is the fleet-wide view the
			// fleet.rundisk health check's action points at.
			if err := p.Table([]string{"ID", "OWNER", "NAME", "STATUS", "VERSION", "ROLL", "BLOCKING", "RUN SLOTS", "CROSS-CHECKS", "RUNS", "DISK", "CLEANUP", "LARGEST RUN", "OUTBOX"}, rows); err != nil {
				return err
			}
			for _, w := range ws {
				printWorkerManualDetail(p, w.WorkerDTO)
				printWorkerDrainDetail(p, w.WorkerDTO)
				printWorkerHibernationDetail(p, w.WorkerDTO)
			}
			return nil
		},
	}

	var healthAll, healthStrict bool
	health := &cobra.Command{
		Use:   "health",
		Short: "Instance health: the checks needing attention, a verdict and a tally",
		Long: "Read the admin health document (PRD #1484): a closed registry of checks over " +
			"what uzi knows about itself — worker rolls, queue and capacity, the controller " +
			"report, background loops, the database, integrations and housekeeping.\n\n" +
			"By default it prints only the checks needing attention (everything that is not " +
			"ok and not na), then the overall verdict and a per-severity tally. --all lists " +
			"every check. --json emits the endpoint's document unchanged.\n\n" +
			"EXIT CODE, for a probe: 0 unless the overall status is danger, then 8. --strict " +
			"also exits 8 on warn or unknown. Exit 8 is a SUCCESS-path exit — the HTTP call " +
			"returned 200 carrying an unhealthy verdict — so the full report prints first. A " +
			"transport or auth failure keeps its own code (3 for a 401, 6 for a 5xx or an " +
			"unreachable server), so a cron probe can tell \"unhealthy\" (8) from \"could not " +
			"ask\" (3/6). Needs a uza_ (admin_ro) token.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := env.client(gf)
			if err != nil {
				return err
			}
			return runAdminHealth(env, gf, c, cmd, healthAll, healthStrict)
		},
	}
	health.Flags().BoolVar(&healthAll, "all", false, "list every check, not just the ones needing attention")
	health.Flags().BoolVar(&healthStrict, "strict", false, "also exit 8 when the overall status is warn or unknown")

	var usageWindow string
	usage := &cobra.Command{
		Use:   "usage",
		Short: "Show token/cost usage across the factory",
		Long: "RUNS counts primary work runs (issue, task, prompt, job, self_improve) with recorded usage. " +
			"Finished, failed and fail rate count every terminal run except chat (helper runs included), including runs with no recorded usage. " +
			"Tokens and cost also include helper runs (judge, cross_check, mr_rework, ci_fix); chat is excluded.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if usageWindow != "lifetime" && usageWindow != "last_7_days" {
				return uzicli.Exitf(uzicli.ExitUsage, "invalid --window %q: choose lifetime or last_7_days", usageWindow)
			}
			c, err := env.client(gf)
			if err != nil {
				return err
			}
			u, err := c.AdminUsage(cmd.Context())
			if err != nil {
				return err
			}
			p := env.printer(gf)
			if p.Format == uzicli.FormatJSON {
				return p.JSON(u)
			}
			return renderAdminUsage(p, u, usageWindow)
		},
	}
	usage.Flags().StringVar(&usageWindow, "window", "lifetime", "human-readable usage window: lifetime|last_7_days (--json returns both)")

	var rlProvider string
	rateLimits := &cobra.Command{
		Use:   "rate-limits",
		Short: "Show rate-limit meters per user (--provider claude|codex)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateProvider(rlProvider); err != nil {
				return err
			}
			c, err := env.client(gf)
			if err != nil {
				return err
			}
			p := env.printer(gf)
			if rlProvider == providerCodex {
				return runAdminCodexRateLimits(cmd, c, p)
			}
			rls, err := c.AdminRateLimits(cmd.Context())
			if err != nil {
				return err
			}
			if p.Format == uzicli.FormatJSON {
				return p.JSON(rls)
			}
			// One table row per (user, token) since #104 M5: the table gains a TOKEN
			// column, and a user with no enabled token is a single row with an empty token
			// cell and a no_enabled_token status — so every user still appears exactly once
			// when they hold no enabled token, and once per token when they hold several.
			//
			// PRD #1732 D9: the server omits disabled tokens (no row, no count), so an empty
			// token list means "no ENABLED token", not "no token". The cell says exactly that
			// and nothing more, so it neither claims the user holds none nor hints at how
			// many are disabled.
			rows := make([][]string, 0, len(rls))
			for _, rl := range rls {
				if len(rl.Tokens) == 0 {
					rows = append(rows, []string{
						rl.Email, vaultCell(rl.VaultMode, rl.VaultLocked), "-", "no_enabled_token", "-", "-",
					})
					continue
				}
				for _, tk := range rl.Tokens {
					rows = append(rows, []string{
						rl.Email,
						vaultCell(rl.VaultMode, rl.VaultLocked),
						tokenCell(tk.Label, tk.IsDefault),
						tk.Limits.Status,
						windowPct(tk.Limits.FiveHour),
						windowPct(tk.Limits.SevenDay),
					})
				}
			}
			return p.Table([]string{"EMAIL", "VAULT", "TOKEN", "STATUS", "5H%", "7D%"}, rows)
		},
	}
	// --provider selects the credential family. Absent or "claude" keeps the historical
	// Anthropic output above byte-for-byte; "codex" renders the per-account Codex view
	// below (PRD #1209 M3).
	rateLimits.Flags().StringVar(&rlProvider, "provider", providerClaude, "credential family: claude|codex")

	cliTokens := &cobra.Command{
		Use:   "cli-tokens",
		Short: "List every CLI token in the factory (metadata only)",
		Long: "List every CLI token in the factory with its owner, so an operator can " +
			"answer who holds standing credentials to this instance and whether any are " +
			"stale or unexpected.\n\n" +
			"Never prints a token value or its hash: the value is not stored at all, and " +
			"the hash is excluded by the query's projection. USED is the coarse (<=1/min) " +
			"last-use stamp and, with the prefix, the only forensic signal there is -- " +
			"there is no per-request audit log. A blank EXPIRES is a never-expiring " +
			"user-scope token, which is the row most worth looking at.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := env.client(gf)
			if err != nil {
				return err
			}
			ts, err := c.AdminListCLITokens(cmd.Context())
			if err != nil {
				return err
			}
			p := env.printer(gf)
			if p.Format == uzicli.FormatJSON {
				return p.JSON(ts)
			}
			rows := make([][]string, 0, len(ts))
			for _, t := range ts {
				rows = append(rows, []string{
					t.OwnerEmail,
					t.TokenPrefix,
					t.Name,
					t.Scope,
					tokenStateCell(t),
					tsCell(t.LastUsedAt),
					tsCell(t.ExpiresAt),
				})
			}
			return p.Table([]string{"OWNER", "PREFIX", "NAME", "SCOPE", "STATE", "USED", "EXPIRES"}, rows)
		},
	}

	products := &cobra.Command{
		Use:   "products",
		Short: "List registered external products (read-only)",
		Long: "List every external product registered for product tokens (PRD #1907), " +
			"soft-deleted ones included, with how many of its manual tokens are active " +
			"(neither revoked nor expired; OAuth connections' access tokens are not counted) " +
			"and how many live OAuth connections it has.\n\n" +
			"STATE is enabled, disabled, or deleted. A disabled or deleted product's " +
			"tokens and connections are refused on /api/v1; a deleted product can never be re-enabled. " +
			"ID is the product's OAuth client_id. " +
			"CLIENT is yes when the product can run the OAuth consent flow (PRD #1910: a " +
			"redirect URI, a scope list and a client secret) and SCOPES lists the scopes it " +
			"may be granted. The client secret is never shown here. " +
			"Registering, editing and deleting products, and OAuth client registration, " +
			"are browser-only admin actions.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := env.client(gf)
			if err != nil {
				return err
			}
			ps, err := c.AdminListProducts(cmd.Context())
			if err != nil {
				return err
			}
			p := env.printer(gf)
			if p.Format == uzicli.FormatJSON {
				return p.JSON(ps)
			}
			rows := make([][]string, 0, len(ps))
			for _, pr := range ps {
				rows = append(rows, []string{
					pr.Name,
					pr.ID,
					productStateCell(pr),
					strconv.FormatInt(pr.ActiveTokenCount, 10),
					strconv.FormatInt(pr.LiveConnectionCount, 10),
					allowedJobTypesCell(pr.AllowedJobTypes),
					oauthClientCell(pr.OAuthClient),
					allowedJobTypesCell(pr.OAuthClient.Scopes),
					pr.CreatedAt.UTC().Format(time.RFC3339),
					// Up to 1000 bytes server-side: cellText bounds the cell.
					cellText(pr.Description),
				})
			}
			return p.Table([]string{"NAME", "ID", "STATE", "ACTIVE_TOKENS", "CONNECTIONS", "JOB_TYPES", "CLIENT", "SCOPES", "CREATED", "DESCRIPTION"}, rows)
		},
	}

	products.AddCommand(newAdminProductSkillsCmd(env, gf))
	products.AddCommand(newAdminProductEgressProfilesCmd(env, gf))
	products.AddCommand(newAdminProductConnectionsCmd(env, gf))

	guardrailImpact := &cobra.Command{
		Use:   "guardrail-impact",
		Short: "Pre-flight count of repos the push/merge guardrail would refuse",
		Long: "Run a LIVE, read-only scan of every enabled repo across the factory and " +
			"report how many would be refused under the PRD #66 guardrail (the bot can " +
			"push or merge to the default branch).\n\n" +
			"It persists nothing: it re-checks the forge on each call rather than reading " +
			"the stored privilege report, so it reflects the forge as it is right now. " +
			"UNEVALUABLE repos are counted separately and are NOT safe: a forge error, or " +
			"a repo with no default branch, means uzi could not tell — treat it as unknown, " +
			"not as zero affected.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := env.client(gf)
			if err != nil {
				return err
			}
			rep, err := c.GuardrailImpact(cmd.Context())
			if err != nil {
				return err
			}
			p := env.printer(gf)
			if p.Format == uzicli.FormatJSON {
				return p.JSON(rep)
			}
			rows := make([][]string, 0, len(rep.Repos))
			for _, r := range rep.Repos {
				rows = append(rows, []string{cellText(r.Path), boolStr(r.Blocked), boolStr(r.Unevaluable)})
			}
			if err := p.Table([]string{"PATH", "BLOCKED", "UNEVALUABLE"}, rows); err != nil {
				return err
			}
			p.Printf("enabled=%d blocked=%d unevaluable=%d\n",
				rep.EnabledRepoCount, rep.BlockedCount, rep.UnevaluableCount)
			return nil
		},
	}

	blockedRepos := &cobra.Command{
		Use:   "blocked-repos",
		Short: "Cross-user list of repos the guardrail blocks or an admin has allowed",
		Long: "List every user's repos that the push/merge guardrail refuses right now, " +
			"OR that an admin has explicitly allowed (PRD #66 D8). It reads the STORED " +
			"privilege report (cheap, display-appropriate) rather than re-sweeping the " +
			"forge — so unlike `guardrail-impact`, a repo whose connection was never " +
			"checked (UZI_PRIVILEGE_CHECK_INTERVAL=0) is INVISIBLE here. When that is the " +
			"case a warning is printed and CHECKS_UNKNOWN is true: an empty list then means " +
			"\"unknown\", not \"none blocked\".",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := env.client(gf)
			if err != nil {
				return err
			}
			rep, err := c.AdminBlockedRepos(cmd.Context())
			if err != nil {
				return err
			}
			p := env.printer(gf)
			if p.Format == uzicli.FormatJSON {
				return p.JSON(rep)
			}
			rows := make([][]string, 0, len(rep.Repos))
			for _, r := range rep.Repos {
				allowed := "—"
				if r.Override != nil {
					allowed = r.Override.By
				}
				rows = append(rows, []string{cellText(r.OwnerEmail), cellText(r.Path), boolStr(r.Blocked), cellText(allowed)})
			}
			if err := p.Table([]string{"OWNER", "PATH", "BLOCKED", "ALLOWED BY"}, rows); err != nil {
				return err
			}
			if rep.ChecksUnknown {
				p.Printf("note: at least one connection was never privilege-checked — this list may be incomplete (empty is \"unknown\", not \"none blocked\").\n")
			}
			return nil
		},
	}

	cmd.AddCommand(newAdminHoldoutImageCmd(env, gf))
	cmd.AddCommand(users, runs, workers, health, usage, rateLimits, cliTokens, products, guardrailImpact, blockedRepos, newAdminAgentSourceCmd(env, gf), newAdminReviewCmd(env, gf), newAdminReviewBotsCmd(env, gf), newAdminEgressProfileCmd(env, gf), newAdminProviderCmd(env, gf), newAdminMaintenanceCmd(env, gf), newAdminRunWritersCmd(env, gf))
	return cmd
}

// runAdminHealth fetches and renders the admin health document, then returns the exit-8
// sentinel when the overall verdict warrants it. The flow is deliberate: PRINT THE FULL
// REPORT FIRST, then return uzicli.ErrHealthDanger (which ExitCodeFor maps to
// ExitHealthDanger = 8). Exit 8 is a SUCCESS-path exit — the HTTP GET returned 200 carrying
// an unhealthy verdict — so a transport/auth failure (c.AdminHealth error) is returned
// straight through and keeps its own code (3/6), never 8.
//
// EVERY server string that lands in a table cell goes through the bounded package-local
// cellText, never the unbounded uzicli.CellText: the document is server-authored from fixed
// templates, but it interpolates already-sanitized identifiers an owner controls (worker
// names, repo paths), and this is an ADMIN's terminal. cellText's 200-rune cap is what bounds
// a hostile megabyte-long summary that CellText alone would print in full. fleet.capacity
// evidence is sanitized and wrapped into bounded continuation cells before cellText, so
// run UUIDs, actions and omissions survive without changing other checks' output.
func runAdminHealth(env Env, gf *globalFlags, c uzicli.Client, cmd *cobra.Command, all, strict bool) error {
	doc, err := c.AdminHealth(cmd.Context())
	if err != nil {
		return err
	}
	p := env.printer(gf)
	if p.Format == uzicli.FormatJSON {
		// --json emits the endpoint's document unchanged (a re-marshal of the decoded DTO).
		// The verdict still drives the exit code so a probe piping --json to a log still
		// distinguishes danger (8) from healthy (0).
		if err := p.JSON(doc); err != nil {
			return err
		}
		return healthVerdictError(doc.Status, strict)
	}
	rows := make([][]string, 0, len(doc.Checks))
	for _, ck := range doc.Checks {
		if !all && (ck.Severity == "ok" || ck.Severity == "na") {
			continue
		}
		row := []string{
			cellText(strings.ToUpper(ck.Severity)),
			cellText(ck.ID),
			cellText(healthSince(ck.Since)),
			cellText(ck.Summary),
			"",
		}
		for i, evidence := range ck.Evidence {
			if i > 0 {
				rows = append(rows, row)
				row = []string{"", "", "", "", ""}
			}
			text := evidence.Label + ": " + evidence.Value
			if evidence.RunID != "" {
				text = "run " + evidence.RunID + "; " + text
			}
			if evidence.OwnerID != "" {
				text = "owner " + evidence.OwnerID + "; " + text
			}
			if ck.ID == "fleet.capacity" || evidence.RunID != "" {
				pieces := safeDetailLines(text)
				for j, piece := range pieces {
					if j > 0 {
						rows = append(rows, row)
						row = []string{"", "", "", "", ""}
					}
					row[4] = cellText(piece)
				}
			} else {
				row[4] = cellText(text)
			}
		}
		rows = append(rows, row)
	}
	if len(rows) > 0 {
		if err := p.Table([]string{"SEVERITY", "CHECK", "SINCE", "SUMMARY", "EVIDENCE"}, rows); err != nil {
			return err
		}
	} else if !all {
		// Nothing needs attention and --all was not asked for: say so rather than print an
		// empty table with only a header.
		p.Println("all checks passing")
	}
	p.Printf("status: %s\n", strings.ToUpper(doc.Status))
	p.Printf("blocking: %t (instance-wide)\n", doc.Blocking)
	p.Printf("checks: %d ok, %d warn, %d danger, %d unknown, %d na\n",
		doc.Counts.OK, doc.Counts.Warn, doc.Counts.Danger, doc.Counts.Unknown, doc.Counts.NA)
	return healthVerdictError(doc.Status, strict)
}

// healthVerdictError maps the overall status to the exit-8 sentinel when the CLI should
// exit nonzero: always on danger, and additionally on warn/unknown under --strict. A plain
// ok returns nil (exit 0). Any value OUTSIDE the closed overall enum (ok | warn | danger |
// unknown — "na" is never an overall status) is a malformed document and returns an error:
// an empty Status from a `{}` body must NOT read as healthy to a cron probe, or exit 0 would
// silently mask a broken endpoint. The bare sentinel reads cleanly on the danger path; the
// strict path wraps it with the actual status so the stderr line is honest that a warn or
// unknown, not a danger, drove the exit-8 code.
func healthVerdictError(status string, strict bool) error {
	switch status {
	case "danger":
		return uzicli.ErrHealthDanger
	case "warn", "unknown":
		if strict {
			return fmt.Errorf("overall health status is %s (--strict): %w", status, uzicli.ErrHealthDanger)
		}
		return nil
	case "ok":
		return nil
	default:
		return fmt.Errorf("invalid overall health status %q", status)
	}
}

// healthSince renders a check's nullable RFC3339 `since` for the SINCE column: "-" when the
// check carries none (an ok/na check, or a source with no timestamp).
func healthSince(since *string) string {
	if since == nil || *since == "" {
		return "-"
	}
	return *since
}

// newAdminReviewCmd — `uzi admin review`. A container group (no RunE) of two READ-ONLY
// leaves onto the admin "All users" judge aggregate (PRD #1184 M5): `backlog` reads GET
// /admin/judge/recommendations and `stats` reads GET /admin/judge/stats. Both mount in the
// admin READ group server-side (RequireUser + RequireAdminRO), so a uza_ (admin_ro) token
// reads them; a masked uzc_/non-admin session is a 403 (exit 3).
//
// There is deliberately NO write verb here — the cross-user Mark done / Undo are cookie-only
// (§379's read/write split), so there is nothing for the CLI to call — and NO --run flag on
// backlog: the admin path has no ?run= anchor, because an anchor names a run and this view
// hides attribution. Rendering shows only the aggregate counts ("K users · M runs · N open")
// and never a per-run/occurrence line, so no owner, run id or run title reaches the terminal.
func newAdminReviewCmd(env Env, gf *globalFlags) *cobra.Command {
	group := &cobra.Command{
		Use:   "review",
		Short: "Read-only admin \"All users\" judge aggregate (attribution hidden)",
	}

	backlog := &cobra.Command{
		Use:   "backlog",
		Short: "List every user's judge recommendations, deduped and attribution-hidden",
		Long: "List every recommendation across ALL users' runs, deduped by (category, target),\n" +
			"with attribution hidden: each group reads \"K users · M runs · N open\" and there\n" +
			"are NO per-run or occurrence lines — no owner, run id or run title is shown. This is\n" +
			"the terminal form of the Judge page's admin \"All users\" view. Needs a uza_\n" +
			"(admin_ro) token; there is no --run anchor (an anchor names a run).",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := env.client(gf)
			if err != nil {
				return err
			}
			return runAdminReviewBacklog(env, gf, c, cmd)
		},
	}
	// Reuse the owner backlog's help text verbatim (the ONE place the CLI writes each set
	// down), and forward both values verbatim: the server owns the validators, so an unknown
	// bucket/category is its own 400 → the usage exit code, never a silently empty list.
	backlog.Flags().String("bucket", "", backlogBucketFlagUsage)
	backlog.Flags().String("category", "", backlogCategoryFlagUsage)

	stats := &cobra.Command{
		Use:   "stats",
		Short: "Show the \"All users\" judge triage totals across every user's runs",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := env.client(gf)
			if err != nil {
				return err
			}
			t, err := c.AdminJudgeStats(cmd.Context())
			if err != nil {
				return err
			}
			p := env.printer(gf)
			if p.Format == uzicli.FormatJSON {
				return p.JSON(t)
			}
			rows := [][]string{
				{"TOTAL", fmt.Sprintf("%d", t.Total)},
				{"TO DO", fmt.Sprintf("%d", t.Todo)},
				{"FILED", fmt.Sprintf("%d", t.Filed)},
				{"DONE", fmt.Sprintf("%d", t.Done)},
				{"DISMISSED", fmt.Sprintf("%d", t.Dismissed)},
				{"FALSE POSITIVES", fmt.Sprintf("%d", t.FalsePositives)},
			}
			return p.Table(nil, rows)
		},
	}

	group.AddCommand(backlog, stats)
	return group
}

// runAdminReviewBacklog fetches and renders the admin "All users" aggregate. --bucket and
// --category are forwarded verbatim (empty omits the parameter, so the server's default
// applies — "todo" for bucket, "all labels" for category); an unknown value is the server's
// 400, never a silent empty list. --json passes the server's envelope through unchanged, so an
// agent sees `truncated` and the canonical `triage` alongside the attribution-hidden groups.
func runAdminReviewBacklog(env Env, gf *globalFlags, c uzicli.Client, cmd *cobra.Command) error {
	bucket, _ := cmd.Flags().GetString("bucket")
	category, _ := cmd.Flags().GetString("category")
	b, err := c.AdminJudgeBacklog(cmd.Context(), strings.TrimSpace(bucket), strings.TrimSpace(category))
	if err != nil {
		return err
	}
	p := env.printer(gf)
	if p.Format == uzicli.FormatJSON {
		return p.JSON(b)
	}
	return renderAdminBacklog(p, b)
}

// renderAdminBacklog is the human view of the admin "All users" aggregate: the canonical
// triage line, then one block per group showing ONLY the aggregate counts
// ("K users · M runs · N open") and the rationale preview. It deliberately prints NO per-run
// or occurrence line — no owner, run id or run title — which is the CLI half of the
// four-layer attribution hiding (§379); the DTO carries none of those fields to leak.
//
// The tally comes from the response's Triage, which the server sources from the separate
// all-users stats query rather than tallying off these rows, so it stays correct under both
// the bucket filter and truncation. Do NOT recompute it from the groups on screen.
func renderAdminBacklog(p *uzicli.Printer, b apitypes.JudgeAdminBacklogDTO) error {
	p.Println(triageLine(b.Triage))
	if b.Truncated {
		// The cap bounds ROWS and applies BEFORE grouping, so a surviving group's counts can
		// be understated and a group whose only open occurrence fell outside the cut is missing
		// from a todo view entirely. A MISSING group is UNKNOWN, not settled. Unlike the owner
		// backlog there is no --run remedy — the admin path has no anchor — so the warning only
		// states the caveat.
		p.Println("warning: backlog truncated at the server's row cap — counts below may be understated and groups may be missing; a missing group is UNKNOWN, not settled")
	}
	if len(b.Groups) == 0 {
		p.Println("no recommendations in this bucket")
		return nil
	}
	p.Printf("groups (%d):\n", len(b.Groups))
	for _, g := range b.Groups {
		// Target and the rationale preview are attacker-influencable free text rendered into a
		// terminal, so both go through sanitizeTTY — the same treatment the owner backlog gives.
		// g.Category is CHECK-constrained to the closed taxonomy and bucket is a closed server
		// enum, so both print raw, matching renderBacklog's considered exception.
		p.Printf("- [%s] %s → %s · %s\n",
			g.Bucket, g.Category, sanitizeTTY(g.Target), adminGroupCountsPhrase(g.UserCount, g.RunCount, g.OpenCount))
		if r := sanitizeTTY(strings.TrimSpace(g.RationalePreview)); r != "" {
			for _, line := range strings.Split(r, "\n") {
				p.Printf("    %s\n", line)
			}
		}
	}
	return nil
}

// adminGroupCountsPhrase renders an admin aggregate group's evidence chip:
// "K users · M runs · N open" (PRD #1184 M5), the cross-user cousin of the owner backlog's
// openOfRunsPhrase. The user count leads because how many distinct people hit a pattern is the
// strongest cross-user priority signal (the backlog ranks by it). The user and run nouns
// singularise at 1; "open" is a bare count, matching the aggregate's spoken form.
func adminGroupCountsPhrase(users, runs, open int) string {
	return usersPhrase(users) + " · " + runsPhrase(runs) + " · " + fmt.Sprintf("%d open", open)
}

// usersPhrase renders the distinct-user evidence chip, singular at 1. The admin aggregate's
// answer to runsPhrase.
func usersPhrase(n int) string {
	if n == 1 {
		return "1 user"
	}
	return fmt.Sprintf("%d users", n)
}

// newAdminAgentSourceCmd — `uzi admin agent-source`. A container group (no RunE) of
// two READ-ONLY leaves that read GET /admin/agent-source (PRD #602 M6). The writes —
// "Sync now" and approve-and-apply — stay web-only per ADR 0602 (cookie-only admin),
// so there is deliberately no sync/apply/config verb here: a uza_ (admin_ro) token
// can read the config and status, nothing more.
func newAdminAgentSourceCmd(env Env, gf *globalFlags) *cobra.Command {
	group := &cobra.Command{
		Use:   "agent-source",
		Short: "Read-only agent-source config + sync status (writes are web-only)",
	}

	get := &cobra.Command{
		Use:   "get",
		Short: "Show the agent-source config (repo, ref, folder, enabled, interval, credential set?)",
		Long: "Print the agent-source configuration: the source repo URL, ref, and folder " +
			"(the repo-relative subfolder role files are read from), whether the interval " +
			"puller is enabled, the poll interval, and whether a fetch credential is " +
			"configured.\n\n" +
			"Never prints the credential value — only whether one is set. Read-only: this " +
			"does not trigger a fetch. Changing the config is web-only (ADR 0602).",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := env.client(gf)
			if err != nil {
				return err
			}
			as, err := c.AdminAgentSource(cmd.Context())
			if err != nil {
				return err
			}
			p := env.printer(gf)
			cfg := as.Config
			if p.Format == uzicli.FormatJSON {
				return p.JSON(cfg)
			}
			rows := [][]string{
				{"url", cellText(cfg.URL)},
				{"ref", cellText(cfg.Ref)},
				{"folder", cellText(cfg.Folder)},
				{"enabled", boolStr(cfg.Enabled)},
				{"interval", cfg.Interval},
				{"credential_configured", boolStr(cfg.CredentialConfigured)},
			}
			return p.Table([]string{"FIELD", "VALUE"}, rows)
		},
	}

	status := &cobra.Command{
		Use:   "status",
		Short: "Show the agent-source sync status (last sync/apply, staged counts, pending)",
		Long: "Print the agent-source sync status: the last fetch's time/sha/status/error, " +
			"the last apply's time/sha, the staged snapshot's counts, and whether a staged " +
			"snapshot is pending review.\n\n" +
			"Read-only: this does not trigger a sync. Approving and applying a staged " +
			"snapshot is web-only (ADR 0602).",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := env.client(gf)
			if err != nil {
				return err
			}
			as, err := c.AdminAgentSource(cmd.Context())
			if err != nil {
				return err
			}
			p := env.printer(gf)
			if p.Format == uzicli.FormatJSON {
				// Dump status + the staged snapshot's pending/counts so `--json` carries the
				// whole read surface (Staged is nil when nothing has been staged yet).
				return p.JSON(struct {
					Status apitypes.AgentSourceStatusDTO  `json:"status"`
					Staged *apitypes.AgentSourceStagedDTO `json:"staged"`
				}{Status: as.Status, Staged: as.Staged})
			}
			st := as.Status
			rows := [][]string{
				{"last_sync_at", dashOr(st.LastSyncAt)},
				{"last_sync_sha", dashOr(st.LastSyncSHA)},
				{"last_sync_status", dashOr(st.LastSyncStatus)},
				// PAT-scrubbed + display-sanitized server-side; cellText defensively here.
				{"last_sync_error", dashOr(cellText(st.LastSyncError))},
				{"last_applied_at", dashOr(st.LastAppliedAt)},
				{"last_applied_sha", dashOr(st.LastAppliedSHA)},
				{"staged", stagedCountCell(as.Staged, func(c apitypes.AgentSourceCountsDTO) int { return c.Staged })},
				{"changed", stagedCountCell(as.Staged, func(c apitypes.AgentSourceCountsDTO) int { return c.Changed })},
				{"failed", stagedCountCell(as.Staged, func(c apitypes.AgentSourceCountsDTO) int { return c.Failed })},
				{"pending", boolStr(as.Staged != nil && as.Staged.Pending)},
				// Derived server-side (PRD #702 M4, Decision 6); the CLI does no egress.
				{"update_available", boolStr(st.UpdateAvailable)},
			}
			if st.LatestRef != "" {
				rows = append(rows, []string{"latest_ref", cellText(st.LatestRef)})
			}
			if st.UpdateCheckedAt != "" {
				rows = append(rows, []string{"update_checked_at", cellText(st.UpdateCheckedAt)})
			}
			return p.Table([]string{"FIELD", "VALUE"}, rows)
		},
	}

	group.AddCommand(get, status)
	return group
}

// dashOr renders an empty string as "-" so an absent status field reads as "not set"
// rather than a blank cell.
func dashOr(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// stagedCountCell reads one count off the staged snapshot, or "-" when nothing is
// staged (the snapshot is nil until the first fetch stages one).
func stagedCountCell(staged *apitypes.AgentSourceStagedDTO, pick func(apitypes.AgentSourceCountsDTO) int) string {
	if staged == nil {
		return "-"
	}
	return fmt.Sprintf("%d", pick(staged.Counts))
}

// failRate renders the failed-run rate as a one-decimal percentage with a "%"
// suffix, or "-" when there are no finished runs (PRD #1293 D6). The rate is
// client-computed (failed/finished) so the CLI and web share one formatting rule
// and cannot disagree with each other or the server.
func failRate(failed, finished int64) string {
	if finished == 0 {
		return "-"
	}
	return fmt.Sprintf("%.1f%%", float64(failed)/float64(finished)*100)
}

// failedFigure adds the issue #1418 recoverable subset when positive. Recoverable
// work may already have been landed; this is not an outstanding-work count.
func failedFigure(failed, needsLanding int64) string {
	if needsLanding > 0 {
		return fmt.Sprintf("%d (%d recoverable)", failed, needsLanding)
	}
	return fmt.Sprintf("%d", failed)
}

// renderAdminUsage prints selected-window totals; failure recency stays lifetime.
func renderAdminUsage(p *uzicli.Printer, u apitypes.AdminUsageDTO, window string) error {
	users := append([]apitypes.AdminUserUsageDTO(nil), u.Users...)
	lt := u.Factory.Lifetime
	lo := u.Factory.Outcomes.Lifetime
	runs := u.Factory.RunCount
	subscription := u.Factory.LifetimeSubscriptionRunCount
	unreported := u.Factory.LifetimeUnreportedRunCount
	if window == "last_7_days" {
		// Validate every row before printing, including mixed old/new API responses.
		for _, row := range users {
			if row.Last7Days == nil {
				return fmt.Errorf("last_7_days usage requires an API upgrade: per-user seven-day usage is unavailable; use --window lifetime or --json")
			}
		}
		lt, lo = u.Factory.Last7Days, u.Factory.Outcomes.Last7Days
		subscription, unreported = u.Factory.Last7SubscriptionRunCount, u.Factory.Last7UnreportedRunCount
		runs = 0
		for i := range users {
			row := &users[i]
			row.Usage = *row.Last7Days
			row.RunCount = row.Last7RunCount
			row.SubscriptionRunCount = row.Last7SubscriptionRunCount
			row.UnreportedRunCount = row.Last7UnreportedRunCount
			row.HarnessRuns = row.Last7HarnessRuns
			runs += row.RunCount
		}
	}
	sort.Slice(users, func(i, j int) bool {
		if users[i].Usage.CostUSD != users[j].Usage.CostUSD {
			return users[i].Usage.CostUSD > users[j].Usage.CostUSD
		}
		if users[i].Usage.OutputTokens != users[j].Usage.OutputTokens {
			return users[i].Usage.OutputTokens > users[j].Usage.OutputTokens
		}
		return users[i].UserID < users[j].UserID
	})
	now := time.Now()
	// Match the dashboard's recoverable-work note without claiming a landing backlog.
	p.Printf("factory (%s): input=%d cache_read=%d cache_creation=%d output=%d cost=%s (runs=%d) finished=%d failed=%s fail_rate=%s since_last_failure=%s\n",
		window, lt.InputTokens, lt.CacheReadTokens, lt.CacheCreationTokens, lt.OutputTokens, adminUsageCost(lt.CostUSD, subscription, unreported), runs,
		lo.Finished, failedFigure(lo.Failed, lo.NeedsLanding), failRate(lo.Failed, lo.Finished), sinceLastFailure(u.Factory.Outcomes.Lifetime, now))
	if len(users) == 0 {
		return nil
	}
	p.Println()
	// CLAUDE/CODEX (issue #3876) appears only when every row carries the selected window's
	// split; an older server omits the fields, and a partial column would mislead.
	showHarness := true
	for _, row := range users {
		if row.HarnessRuns == nil {
			showHarness = false
			break
		}
	}
	header := []string{"EMAIL", "RUNS"}
	if showHarness {
		header = append(header, "CLAUDE/CODEX")
	}
	header = append(header, "FAILED", "FAIL%", "SINCE", "INPUT", "CACHE_READ", "CACHE_CREATION", "OUTPUT", "COST")
	rows := make([][]string, 0, len(users))
	for _, row := range users {
		outcomes := row.Outcomes
		if window == "last_7_days" {
			outcomes = row.Last7Outcomes
		}
		cells := []string{row.Email, fmt.Sprintf("%d", row.RunCount)}
		if showHarness {
			cells = append(cells, fmt.Sprintf("%d/%d", row.HarnessRuns.Claude, row.HarnessRuns.Codex))
		}
		rows = append(rows, append(cells,
			// FAILED carries the same inline needs-landing sub-cut as the factory line, so the
			// per-user row and the total read the split the same way (no new column).
			failedFigure(outcomes.Failed, outcomes.NeedsLanding),
			failRate(outcomes.Failed, outcomes.Finished),
			sinceLastFailure(row.Outcomes, now),
			fmt.Sprintf("%d", row.Usage.InputTokens),
			fmt.Sprintf("%d", row.Usage.CacheReadTokens),
			fmt.Sprintf("%d", row.Usage.CacheCreationTokens),
			fmt.Sprintf("%d", row.Usage.OutputTokens),
			adminUsageCost(row.Usage.CostUSD, row.SubscriptionRunCount, row.UnreportedRunCount),
		))
	}
	return p.Table(header, rows)
}

func adminUsageCost(cost float64, subscription, unreported int64) string {
	value := fmt.Sprintf("$%.2f", cost)
	if subscription > 0 || unreported > 0 {
		value += fmt.Sprintf(" (API-equivalent estimate incomplete; legacy runs have tokens without an estimate; unreported partial costs included: subscription_runs=%d unreported_runs=%d)", subscription, unreported)
	} else {
		value += " (API-equivalent)"
	}
	return value
}

// sinceLastFailure uses the same whole-minute/hour/day boundaries as the Overview.
func sinceLastFailure(o apitypes.RunOutcomesDTO, now time.Time) string {
	if o.LastFailedAt == nil {
		if o.Finished == 0 {
			return "-"
		}
		return "no failures"
	}
	minutes := int64(now.Sub(*o.LastFailedAt) / time.Minute)
	if minutes < 1 {
		return "<1m"
	}
	if minutes < 60 {
		return fmt.Sprintf("%dm", minutes)
	}
	if minutes < 1440 {
		return fmt.Sprintf("%dh", minutes/60)
	}
	return fmt.Sprintf("%dd", minutes/1440)
}

func vaultCell(mode string, locked bool) string {
	if mode == "unprotected" {
		return "off"
	}
	if locked {
		return "locked"
	}
	return "unlocked"
}

// tokenCell renders a token's label for the admin table, marking the default so an
// operator can see at a glance which credential a user's unbound workers spend
// against (#104 M5). The label is a name, never the credential.
//
// 🔴 THE ONLY PATH WHERE A CRAFTED LABEL REACHES SOMEONE OTHER THAN ITS AUTHOR, which
// is why it goes through cellText even though every other admin cell is
// server-controlled. Everywhere else a hostile label can only spoof its own owner's
// terminal; here it renders in an ADMIN's, listing every user's credentials.
//
// PRD #111 M2's validateSecretLabel now rejects Cf on write, which narrows this
// without closing it: rows written before that landed were never re-validated, and
// nothing re-validates on read. The auditor enumerated every write path that sets
// user_secrets.label — the two body-driven ones validate, and UpsertDefaultUserSecret
// and the seed pass compiled-in constants — so HISTORY is precisely the remaining
// route, and a render-site defense is what covers history and future drift alike.
func tokenCell(label string, isDefault bool) string {
	if isDefault {
		return cellText(label) + " (default)"
	}
	return cellText(label)
}

// windowPct renders a rate-limit window's percentage, or "-" when the window is
// absent (status other than "ok", or Anthropic reported none).
func windowPct(w *apitypes.RateLimitWindow) string {
	if w == nil {
		return "-"
	}
	return fmt.Sprintf("%d", w.Pct)
}

// tokenStateCell folds the two independent ways a token stops working into one
// column. They are genuinely different states and an operator reading an incident
// needs to tell them apart: "revoked" is a deliberate act with a trail, "expired" is
// the server-set 90-day bound arriving. Revoked wins when both are true, because it
// is the one someone DID.
func tokenStateCell(t apitypes.AdminCLITokenDTO) string {
	switch {
	case t.Revoked:
		return "revoked"
	case t.ExpiresAt != nil && t.ExpiresAt.Before(time.Now()):
		return "expired"
	default:
		return "active"
	}
}

// productStateCell renders a product's lifecycle state. deleted wins: a soft-deleted
// product is always disabled too (PRD #1907 D9).
func productStateCell(p apitypes.ProductDTO) string {
	switch {
	case p.DeletedAt != nil:
		return "deleted"
	case p.Enabled:
		return "enabled"
	default:
		return "disabled"
	}
}

// allowedJobTypesCell renders a product's allowed job types (PRD #1908), "-" for none.
func allowedJobTypesCell(types []string) string {
	if len(types) == 0 {
		return "-"
	}
	return cellText(strings.Join(types, ","))
}

// oauthClientCell renders whether a product is an OAuth client (PRD #1910): yes only when it
// has a redirect URI, a scope list and a secret (the server derives is_client).
func oauthClientCell(c apitypes.ProductOAuthClientDTO) string {
	if c.IsClient {
		return "yes"
	}
	return "no"
}

// tsCell renders a nullable timestamp. "-" means the column is genuinely empty, not
// unknown: never used, or (for expires_at) never expires.
func tsCell(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}

// renderAdminRunRows prints the admin runs table shared by the active listing and --all.
func renderAdminRunRows(p *uzicli.Printer, rs []apitypes.RunListItemDTO) error {
	rows := make([][]string, 0, len(rs))
	for _, r := range rs {
		rows = append(rows, []string{r.ID, strOr(r.OwnerEmail, "-"), r.Kind, r.TriggerSource, runStatusCell(r), runTitle(r.RunDTO)})
	}
	return p.Table([]string{"ID", "OWNER", "KIND", "TRIGGER", "STATUS", "TITLE"}, rows)
}

// adminRunsTruncatedNote is the stderr line printed when --all hit the server's row cap.
const adminRunsTruncatedNote = "note: showing the newest 500 runs; narrow with --user, --since or --status"

// parseAdminRunsStatuses splits a --status value on commas and dedupes it in order. An empty
// value, an empty element or a status outside apitypes.RunStatuses is a usage error.
func parseAdminRunsStatuses(v string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, s := range strings.Split(v, ",") {
		if s == "" {
			return nil, uzicli.Exitf(uzicli.ExitUsage, "invalid --status %q: expected comma-separated run statuses without empty entries", cellText(v))
		}
		if !apitypes.IsRunStatus(s) {
			return nil, uzicli.Exitf(uzicli.ExitUsage, "invalid --status %q: unknown run status (one of %s)", cellText(s), strings.Join(apitypes.RunStatuses, ", "))
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out, nil
}

// resolveAdminUserEmail maps an email to a user UUID through `admin users`, matching
// case-insensitively. No match is not-found and several matches are ambiguous; every
// server-supplied value is rendered through cellText.
func resolveAdminUserEmail(cmd *cobra.Command, env Env, c uzicli.Client, email string) (string, error) {
	users, err := c.AdminListUsers(cmd.Context())
	if err != nil {
		return "", hintOnForeignReadRefusal(env, err)
	}
	var ids []string
	for _, u := range users {
		if strings.EqualFold(u.Email, email) {
			ids = append(ids, u.ID)
		}
	}
	switch len(ids) {
	case 0:
		return "", uzicli.Exitf(uzicli.ExitNotFound, "no user with email %q", cellText(email))
	case 1:
		id, err := uuid.Parse(ids[0])
		if err != nil {
			return "", uzicli.Exitf(uzicli.ExitGeneric, "the server returned an invalid user id %q for %q", cellText(ids[0]), cellText(email))
		}
		return id.String(), nil
	}
	shown := make([]string, len(ids))
	for i, id := range ids {
		shown[i] = cellText(id)
	}
	return "", uzicli.Exitf(uzicli.ExitGeneric, "email %q matches %d users (%s); pass --user <uuid>", cellText(email), len(ids), strings.Join(shown, ", "))
}

// runAdminRunsAll is `uzi admin runs --all`: the admin run debug listing. A refused read (403
// without the flag or token) keeps the server's message in the returned error and adds the
// prerequisites hint on stderr.
func runAdminRunsAll(cmd *cobra.Command, env Env, gf *globalFlags, c uzicli.Client, userID, since string, statuses []string) error {
	out, err := c.AdminListRunsDebug(cmd.Context(), userID, since, statuses)
	if err != nil {
		return hintOnForeignReadRefusal(env, err)
	}
	p := env.printer(gf)
	if out.Runs == nil {
		out.Runs = []apitypes.RunSummaryItemDTO{}
	}
	if out.Truncated {
		_, _ = fmt.Fprintln(env.Stderr, adminRunsTruncatedNote)
	}
	if p.Format == uzicli.FormatJSON {
		return p.JSON(out)
	}
	rs := make([]apitypes.RunListItemDTO, 0, len(out.Runs))
	for _, s := range out.Runs {
		rs = append(rs, s.ListItem())
	}
	return renderAdminRunRows(p, rs)
}
