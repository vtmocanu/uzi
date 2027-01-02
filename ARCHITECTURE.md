# Architecture

uzi's current MVP is a docker-compose stack of three always-on services (`web`, `api`, `db`) plus one opt-in, profile-gated service (`agent`, a per-user worker — PRD #4), with three trust boundaries: the inbound edge at nginx, the API's outbound calls to the forge (GitLab, Forgejo or GitHub), and the API's connection to each user's worker. This document describes that shape; see [docs/auth-design.md](docs/auth-design.md) for the auth surface, and [docs/proc-hardening.md](docs/proc-hardening.md) for the worker/agent process-isolation detail the Secrets and Guardrails sections below summarize.

The full-tree npm audit and its narrowly bounded, maintainer-approved temporary
exceptions are recorded in [ADR-4435](adr/4435-npm-audit-exceptions.md).

## Services

```
                  laptop (host network)
                          │
                   127.0.0.1:8080
                          │
┌─────────────────────────┼──────────────────────────────────┐
│ compose network         ▼                                  │
│                 ┌───────────────┐                           │
│                 │      web      │  nginx-unprivileged        │
│                 │  (React SPA)  │  serves static build,      │
│                 └───────┬───────┘  proxies /api/* same-origin│
│                         │                                    │
│                         ▼                                    │
│                 ┌───────────────┐                           │
│                 │      api      │  Go (chi), distroless      │
│                 │  (auth API)   │                             │
│                 └───────┬───────┘                            │
│                         │                                    │
│                         ▼                                    │
│                 ┌───────────────┐                           │
│                 │      db       │  postgres:18.7             │
│                 │               │  named volume: pgdata      │
│                 └───────────────┘                            │
└──────────────────────────────────────────────────────────────┘
```

- **`web`** (`web/Dockerfile`) — a Vite/React SPA built at image build time and served by `nginxinc/nginx-unprivileged`. Its `nginx.conf` does two jobs: serve the built static assets, and reverse-proxy `/api/*` to `api:8080`. The SPA and API therefore share one origin (`http://127.0.0.1:8080`) — no CORS configuration exists anywhere in the stack.
- **`api`** (`api/Dockerfile`) — a statically linked Go binary (`chi` router) on `gcr.io/distroless/static-debian12`, running as `nonroot`. Serves `/api/auth/*`, `/api/admin/*`, `/api/agent-templates/*`, `/api/me/secrets/*`, `/api/worker/*` (the worker protocol, PRD #4), `/api/ws`, `/api/health`, `/api/version` (unauthenticated build info — version, founding date, uptime, plus the source commit, build time and commit count on a release image; read by the SPA footer and by the `uzi` CLI, [PRD #175](prds/done/175-build-info-popover.md)), among others. Runs its own DB migrations and builtin-template reconciliation at startup before it starts accepting traffic (see below).
- **`db`** — stock `postgres:18.7`, digest-pinned in `docker-compose.yml`. Data lives in the named volume `pgdata`; it is not a bind mount, so it survives container recreation but is bound to the Docker volume store on this host.
- **`agent`** (`agent/templates/<name>/Dockerfile`, opt-in via `docker compose --profile agent up`) — one worker per user: a Node 26 + git + bash container (not distroless — the Claude Agent SDK's Bash tool needs a real shell) that connects *outbound only* and executes runs. The image is built from a curated **template** selected by `WORKER_TEMPLATE` (PRD #18: `base`, or heavy-dep variants like `jvm`). Its outbound reach is `api`, the forge (git clone/fetch/push over HTTPS, the PAT injected as a Basic-auth header, not a session), **plus**, when a run has tier-1 tool packages to provision, the **nix substituters** the devbox engine fetches from (`cache.nixos.org` and any configured extras) — provisioning runs before the SDK in a secret-scrubbed subprocess (PRD #18 M3, [docs/worker-setup.md](docs/worker-setup.md#tool-provisioning)). The substituters are the one NEW egress PRD #18 adds to that set; the nix store lives on its own `agentnix` volume (at `/nix`) so it is a first-run-only fetch. Every worker also ships the `docker` CLI on `PATH` (PRD #83: `docker-cli`/`-compose`/`-buildx` baked into every template; no `dockerd`, no host `docker.sock`, anywhere in the image) — inert until an optional **docker-capable** worker adds a rootless Docker-in-Docker sidecar: its own container (compose) or pod sidecar (k8s), sharing only the daemon socket. The sidecar mounts none of the worker's join token, `/data`, or `/nix`, so a container the agent launches (`docker run -v ...`) can bind-mount none of them — the universal separate-mount-namespace invariant that holds on every track. Standing the sidecar up opens one genuinely new outbound set, pulled container images from a registry, which this PRD does not filter — that is [PRD #50](prds/50-llm-egress-proxy.md)'s job. See [Agent runtime](#agent-runtime-workers-runs-live-view) below, [docs/worker-setup.md](docs/worker-setup.md) for the operator procedure, and [docs/worker-docker.md](docs/worker-docker.md) for the docker sidecar.

All images are pulled/built by digest or pinned tag in `docker-compose.yml`, not floating `latest`.

## Trust boundaries

- **Only `web` publishes a port**, and only to loopback: `127.0.0.1:8080` in `docker-compose.yml`. `api` and `db` have no `ports:` mapping — they are reachable exclusively over the private compose network, by each other, and are invisible from the host's other network interfaces or from any other machine.
- **nginx is the sole entry point and the sole source of truth for the client's identity.** `web/nginx.conf` sets `X-Forwarded-For: $remote_addr` (not `$proxy_add_x_forwarded_for`), which *overwrites* any `X-Forwarded-For` a client sent rather than appending to it. `api` then only trusts that header when the direct connection comes from a `TRUSTED_PROXIES` CIDR (the compose network's private ranges, by default) — see [docs/auth-design.md](docs/auth-design.md#rate-limiting-and-the-x-forwarded-for-trust-model). Net effect: a client cannot spoof its apparent IP by sending its own `X-Forwarded-For`.
- **The session cookie is the only credential**, and it is `HttpOnly` — never readable by any JavaScript running in the SPA, including an XSS payload. See [docs/auth-design.md](docs/auth-design.md) for the full cookie/CSRF/revocation design.
- **`GET /api/version` is the one endpoint that publishes a runtime fact, and it does so on purpose.** It is unauthenticated *and* unrate-limited: mounted directly under `r.Route("/api")` with only `Recoverer` + `RequestID` above it, pinned `noLimiter` by `route_limiter_mounts_test.go`, and in k8s reachable through `deploy/chart/templates/web-ingress.yaml`, which by default publishes the SPA origin at path `/` with no auth annotation (both are chart values, so a hardened override could narrow them; the enforced property is the route mount, not the chart). Most of the body is public by construction — the version *is* the chart's image tag, the commit is in the repo. `uptime_seconds` is not: it describes this **process**, not this image. It is published deliberately ([PRD #175](prds/done/175-build-info-popover.md), severity Low) because process age is worth real debugging time and discloses no identity, topology or schedule. Two things follow. "It carries no secret" is not the whole test — a field can be secret-free and still be a runtime disclosure. And **any new surface for this body republishes uptime by default**: an `/about` page or a signed-out footer, both named as follow-ups in that PRD, would widen the audience with nothing in the code to notice. Re-decide it there rather than inheriting this decision.
- **The in-app changelog (issue #415) is not one of those new surfaces.** It is a build-time-bundled (`?raw` import) read of the repo-root `CHANGELOG.md`, rendered in a drawer opened from that same version popover; it adds no new service, no new API route, and no new trust boundary, and it reuses the `runningVersion` the popover already carries from `GET /api/version` rather than fetching it again — so it renders inside the same authenticated app, not a wider audience for that endpoint's body.
- **The upstream-release check (PRD #836) gives `api` a new outbound-egress destination: `api.github.com`.** On a schedule (`api/internal/releasecheck`, default 6h) `api` — the only component that makes THIS release-check request (its own egress; the agent worker's outbound reach is the separate tiered egress of ADR-0285) — polls `GET https://api.github.com/repos/vtmocanu/uzi/releases/latest` (plus the release list and, since #4314, the two Homebrew formula files in `vtmocanu/homebrew-tap`, all compile-time-constant paths on the same host and client), persists the remote facts to `app_settings`, and derives `update_available`/`far_behind`/`security` at **read time**, with zero egress on every subsequent read. `GET /api/version` then serves those derived fields alongside the existing build info, so `web` and the CLI still never call GitHub themselves. This is unrelated to the worker egress tiers below (ADR-0285): it is `api`'s own egress, gated off entirely by an admin runtime toggle for an air-gapped install, and it targets a compile-time-constant URL rather than a user-supplied one, so it does not go through the forge/agent-source SSRF allowlists. See [ADR-836](adr/0836-upstream-release-check.md) and [docs/updates.md](docs/updates.md).
- **Instance branding (PRD #685) is the other deliberately public endpoint pair.** `GET /api/branding` and `GET /api/branding/logo/{slot}` are unauthenticated by design, same as `GET /api/version` above, because the app mark and the optional "POWERED BY" brand they carry must render for a signed-out visitor too. Config (modes, flags, company text) lives in the existing `app_settings` KV store, admin-writable via `PUT /admin/settings`; logo bytes live in a separate `branding_assets` table and are served only from the cacheable image route, never inlined into the JSON, keeping the anonymous response small. A `MIT © Vlad Mocanu` credit is gated on a build-time source constant `SHOW_LICENSE_CREDIT` (`web/src/lib/flags.ts`), default OFF/hidden, and when enabled renders in the signed-in sidebar version row, the signed-out `PublicShell` footer, and the Admin → Branding live preview; it is still not admin-editable. See [docs/branding.md](docs/branding.md).

## Request flow: an authenticated API call

1. Browser sends `GET /api/admin/users` with cookies `uzi_auth` (JWT) and `uzi_csrf` attached automatically (same-origin).
2. nginx (`web`) proxies the request to `api:8080/api/admin/users`, setting `X-Forwarded-For: $remote_addr`, `X-Real-IP`, `X-Forwarded-Proto`.
3. `chi` routes it through `RequireAuth` (`api/internal/middleware/auth.go`): validates the JWT signature/expiry, loads the user by ID from `db` (one PK read), rejects if inactive or if `token_version` has been bumped since the token was issued. Past the halfway point of the TTL, it also re-issues both cookies (rolling refresh).
4. Then through `RequireAdmin`: rejects unless `user.IsAdmin`.
5. The handler (`api/internal/handler/admin.go`) queries `db` via `sqlc`-generated, `pgx`-backed queries and returns JSON.

State-changing requests (POST/PATCH) additionally run CSRF validation inside `RequireAuth` before any handler logic executes.

## Startup and migrations

`api`'s entrypoint (`api/cmd/server/main.go`) does not assume the DB is ready or up to date:

1. Loads config (`config.Load`), including the `UZI_SECRET_KEY` boot guard (`secretbox.LoadKey`): boot fails here, before any DB connection is attempted, if the key is missing, malformed, or a low-entropy placeholder (e.g. an all-zero key).
2. Waits for `db` to accept connections (bounded retry loop; compose's `depends_on: condition: service_healthy` on `db`'s `pg_isready` healthcheck already gates container start, this is a second, in-process guard).
3. Runs all pending **goose** migrations, embedded in the binary via `go:embed` (`api/internal/store/migrate.go`, `api/internal/store/migrations/`) — no separate migration step or tool needed at deploy time.
4. Opens the `pgx` connection pool, then reconciles the builtin agent templates through it and, **after them**, the builtin skills (`store.ReconcileBuiltinTemplates` → `store.ReconcileBuiltinSkills`, see below): idempotent, so this is safe to run on every boot. That order is a requirement, not a convention — a builtin skill's default allocation resolves its agent template *by name* and is seeded only on the boot that inserts the skill — so the second call takes a token the first returns, and swapping the two blocks does not compile.
5. Builds the `secretbox.Box` from the already-validated key.
6. Only then starts the HTTP server.

`web` depends on `api`'s healthcheck (`GET /api/health`, which itself pings the DB pool), so `docker compose up` brings the stack up in the correct order: `db` healthy → `api` migrated and healthy → `web` serving.

## Forge integration

uzi's second surface connects each user to a git forge (**GitLab, Forgejo, and GitHub**, behind a forge-generic interface) so the board has real work to show. Three drivers sit behind one interface: GitLab, then Forgejo (the second driver, PRD #65), then GitHub (the third, PRD #238, which added no interface method-set change at all). `handler/forge.go` advertises and accepts all three, so a GitHub classic-PAT connection is connectable through the product. Neither added driver adds a new service (everything below lives inside `api`), but each confirms the same second trust boundary: `api` makes authenticated *outbound* calls to a third party (the forge) on top of the inbound boundary at the nginx edge above. See [docs/gitlab-bot-setup.md](docs/gitlab-bot-setup.md), [docs/forgejo-bot-setup.md](docs/forgejo-bot-setup.md), and [docs/github-bot-setup.md](docs/github-bot-setup.md) for the per-forge procedure, [adr/0065-forgejo-driver.md](adr/0065-forgejo-driver.md) and [adr/0238-github-driver.md](adr/0238-github-driver.md) for the driver design records, and the PRDs (`prds/done/2-forge-integration-kanban.md`, `prds/done/65-forgejo-support.md`, `prds/done/238-github-forge-support.md`) for the full rationale. A GitHub-only, label-canonical extension (PRD #364) projects the board's columns onto a linked GitHub Projects v2 board's Status field, forward on every uzi-side move and reverse on the poll cadence — see [docs/github-project-sync.md](docs/github-project-sync.md).

Forge API, ancestry and log clients share a dedicated HTTP transport using Go's default settings, with HTTP/2 health pings after 30 seconds without received frames and a 15-second ping timeout. The shared pool survives driver rebuilds without changing the process-global default; request deadlines and each client's redirect/authentication guards remain independent. See [ADR-2204](adr/2204-forge-http2-health-pings.md).

Read-through forge views in the TUI (open PRs, live PR checks, CI runs — PRD #1255) are a third read path alongside the polled caches below: served on demand through the same connection PAT, memoised server-side for seconds not minutes, never persisted to a table — see [docs/cli.md](docs/cli.md#the-forge-screens-pulls-and-ci).

### Forge abstraction

`api/internal/forge` defines the `Forge` interface (`VerifyToken`, `ListProjects`, `ListLabels`, `EnsureLabels`, `ListIssues`, `UpdateIssueLabels`, `UpdateIssueDescription`, the four CI reads, plus the guardrail reads `ProjectRole`/`DefaultBranchProtection`) in `forge.go` as the union of two disjoint halves (PRD #4173), each in its own file with the types only it uses: `IssueTracker` in `issuetracker.go` (issues, labels, comments and issue state) and `CodeHost` in `codehost.go` (every other method: repository and identity reads, the guardrail reads, merge requests, CI, artifacts and refs). `forge.go` keeps the package-wide pieces (`Type`, `RateLimitError`, the sentinel errors, `New`) and the identity types `Project` and `BotIdentity`; each driver (`github.go`, `gitlab.go`, `forgejo.go`) and `forgetest.BaseFake` assert both halves at compile time. The package also defines a neutral domain vocabulary (`BotIdentity`, `Project`, `Label`, `Issue`, `Role`, `BranchProtection`). Callers narrow to the half of `Forge` they need (PRD #4173 M2): the privilege check, settle and claim proofs, pipeline sync and CI reads take `CodeHost`; issue sync, board moves, issue creation and issue reads take `IssueTracker`; a function that needs both takes the two halves as separate parameters (for example comment intake, the autopilot, CI-autofix and MR-rework detectors, the MR state watcher and the PRD link patch) or, where it builds the driver itself, narrows that one driver into both (self-improve, the worker get-issue route). No caller takes the union as a parameter; only connection factories and resolvers still return `forge.Forge`. `forgesvc.(*Service).IssueTrackerForRepo` and `CodeHostForRepo` (`forgesvc/repo_sides.go`) resolve a repo's two sides: `CodeHostForRepo` always returns the repo's forge driver, while `IssueTrackerForRepo` returns the forge driver for an unlinked repo and, for a repo linked to an external issue tracker, that tracker's driver wrapped in the issue-write guard. `forge.New` selects a driver by `forge.Type` — **`gitlab.go`, `forgejo.go`, or `github.go`** — so no other package ever imports a driver directly. Test fakes embed the shared `api/internal/forge/forgetest.BaseFake` (PRD #922), which implements the whole interface with loud `ErrNotStubbed` defaults, so an interface change costs three drivers plus that one fake rather than one edit per hand-written fake. Every driver call goes through an `*http.Client` bounded by `FORGE_HTTP_TIMEOUT` (`timeoutClient` in `forge.go`) — never an untimeouted `http.DefaultClient` — and every returned error is passed through a `redactor` (`redact.go`) that scrubs the PAT and any `Authorization`/`PRIVATE-TOKEN`/`token`-scheme header value before the error can reach a log line or an HTTP response body. `error_class.go` classifies typed errors and HTTP status before scrubbing; the returned error retains only the scrubbed message and a closed `timeout`/`auth`/`server_error`/`rate_limited`/`other` class, with no original error chain. Poller issue-sync health consumes that safe class rather than raw error text.

The Forgejo driver (`code.gitea.io/sdk/gitea`, Forgejo ≥16.0.0 — [ADR-65](adr/0065-forgejo-driver.md) for why both) proved the abstraction was more than Go-deep by finding the three places it was **not**: (1) the worker held a second, un-abstracted GitLab client, now a minimal TS forge seam (`agent/src/forge.ts`, `GitLabClient`/`ForgejoClient`/`GitHubClient`); (2) the web reconstructed forge URLs by string surgery, now a per-card/run `forge_type` DTO field mapped only at `web/src/lib/forgeNoun.ts` (`forgeNoun`/`forgePlatform`, one Go twin in `slacksvc/notifier_state.go`, one CLI twin in `api/cmd/uzi/render.go`); (3) each forge stored its pipeline status verbatim, so `api/internal/pipelinestatus` is the one Go-side classifier that folds all three vocabularies — the domain twin of `web/src/lib/pipelineBadge.ts`, kept in sync by `TestMirrorsWebPipelineBadge`. Merge-permission is now modelled on all three forges (`BranchProtection.WriteRoleCanMerge`/`BotCanMerge`); the drivers **report** it, and **enforcement is implemented** — [PRD #66](prds/done/66-guardrail-enforcement.md) refuses a run whenever the bot could push or merge to the default branch, at repo-enable, at run creation, and at claim, live and fail-closed, with an admin-only per-repo override for the deliberate, audited exception.

The GitHub driver (`github.com/google/go-github/v92`, github.com and GHES via `<host>/api/v3` (untested in CI), classic PAT — [ADR-238](adr/0238-github-driver.md) for the design) filled the same four per-forge seams: a `privcheck.requiredScopesFor(github)` scope rule (exactly `{repo}`, with a `workflow`-scoped token refused as over-privilege — a deliberate CI-integrity boundary), the Actions two-field (`status`/`conclusion`) status fold into `pipelinestatus`/`pipelineBadge`, the `forgeNoun`/`forgePlatform` "Pull Request"/"PR"/"#" vocabulary, and `agent/src/forge.ts`'s `GitHubClient` (whose one shared-base change was widening the worker's duplicate-PR detection to a **driver-declared** status set, since GitHub signals a duplicate PR with 422 rather than GitLab/Forgejo's 409). GitHub's branch-protection guardrail is materially weaker than Forgejo's: a write-role bot can read GitHub's newer *rulesets* but not classic branch protection, so on a classically-protected repo `BranchProtection` gains an additive `ProtectionUnverified` field rather than a fabricated safe/unsafe answer — see [ADR-238](adr/0238-github-driver.md) for the accepted limitation and the fail-closed requirement it places on PRD #66.

### Issue comments as untrusted worker input (PRD #381)

Issue input is assessed **server-side**, at run creation and on live `get_issue` reads ([#2345](https://github.com/vtmocanu/uzi/issues/2345)). `issueinput.Fetch` (`api/internal/issueinput/projection.go`) captures the raw target issue and uses `ProjectThread` to produce assessed comments; `workersvc.createRun` persists the capture, its creation-time reasons, and the assessed version-2 thread in `runs.issue_comments` JSONB for the structured worker claim. The original comment-read design remains in [PRD #381](prds/done/381-worker-reads-issue-comments.md); [docs/scheduling.md](docs/scheduling.md#issue-input-and-the-approval-gate) describes the scheduled approval behavior.

**Author assessment.** `RepositoryAuthorEligibility` returns eligible, not eligible, or unknown using stable numeric forge identity and effective repository access. These are input thresholds, separate from the label/bot-assignment run-eligibility gate:

| Forge | Eligible evidence | Boundary |
|---|---|---|
| GitHub | Effective base `triage`, `push`, `maintain`, or `admin` permission from a complete `affiliation=all` collaborators enumeration, matched by numeric identity. | Custom-role names and issue author associations do not authorize input. |
| GitLab | Active, unexpired effective inherited membership from `members/all`, at Reporter (20) or above. | Planner (15) and custom Guest roles below 20 do not qualify; extra abilities do not replace the numeric threshold. |
| Forgejo | Proven personal-repository owner; a direct collaborator, including Read; or effective organization-team Write, Admin, or Owner access, including the Owners team, established through the existing token's collaborator-permission endpoint. | Personal ownership requires positive proof: the repository teams endpoint's HTTP 405 with the exact message `repo is not owned by an organization`. An ordinary Write bot forbidden to look up an arbitrary user's effective access yields unknown, not a guessed team grant. |

The drivers (`github_author.go`, `gitlab_author.go`, `forgejo_author.go`) resolve numeric identity independently and reject incomplete evidence. No new token scopes are required; team-member enumeration, organization membership, assignees, and role/association names are not inferred authorization. Missing identities, lookup errors, incomplete responses, exhausted deadlines, and exhausted author budgets produce `permission_unknown`. The assessment's **child deadline starts before raw capture or the live issue fetch: 30 seconds for background work and 5 seconds for interactive `StartRunForUser` creation**, and its **200-distinct-author budget and evidence cache belong to one operation**, not the run's lifetime. A valid raw capture can still be persisted under a valid parent context after the child expires during assessment, with unknown reasons and scheduled auto-approval disabled. Failure to capture the raw target fails creation; parent cancellation does not become successful capture. The interactive assessment budget leaves headroom in the 15-second HTTP write budget when earlier work is prompt; it does not enforce an overall request or creation deadline or provide idempotency. Creation and persistence keep the original parent context.

**Frozen target fields.** Every issue run captures its target title and body once, regardless of the issue author's eligibility. The run stores `issue_title`, `issue_saved_body`, a length-prefixed SHA-256 `issue_raw_digest` of the raw title/body, and `issue_input_reason`; owner guidance is composed separately into the run description and excluded from the digest. Labels and `UpdatedAt` do not participate in change detection. Resume and reclaim retain the capture; a new run captures current fields. In `handler/worker_forge.go`, the handler-owned target projection returns saved title/body even after a forge edit, author promotion, or plan approval. A changed digest produces the fixed note `Issue content changed since capture; saved content retained.`, never the changed text or a diff. Legacy/no-digest captures report comparison unavailable; an upstream failure also leaves saved fields available, with current metadata unavailable and comments unknown. When an issue list includes the run's target, its title is replaced with the saved title; other list summaries are unchanged.

For other issues, or a run without a matching target snapshot, live `get_issue` title/body are exposed only when the **current author** qualifies; otherwise they become fixed withholding placeholders. Comments are assessed on each read. **Residual:** an eligible current author does not establish eligible editors. GitLab assignees and Planner users can edit title/body, so other-issue live fields remain exposed to such edits even when the author qualifies. This implementation has no editor attribution.

**Assessed comments.** The GitLab driver already drops system notes; the remaining comments exclude only uzi's own bot by stable numeric ID before author assessment. Other bots, including third-party issue bots, face the same author threshold as humans. `ProjectThread` assesses the complete fetched thread before retaining the oldest-first tail of at most **200 newest comments / 32 KiB of body bytes**, with a truncation flag. Below-threshold or unknown bodies become fixed `[Issue content withheld]` placeholders carrying author/time and `author_not_eligible` or `permission_unknown`; unauthorized raw comment bodies do not enter newly stored snapshots or worker responses. Author headers strip controls, Unicode Cf/bidi formatting and ANSI sequences and are bounded to 200 runes; prompt timestamp headers are sanitized and bounded too. A zero/unknown bot ID omits comments and marks the assessment unknown. Aggregate withheld/unknown flags survive tail clipping, so an excluded older comment still affects the scheduled gate. MR-review comments get their own author-eligibility lane with a version-2 snapshot (see [MR review watcher](#mr-review-watcher-auto-rework-review-comments-prd-700)), and issue-lane snapshots are unaffected by it.

**Scheduled approval.** For pinned-issue, label-sweep, and assigned-sweep fires requesting `auto_approve=true`, a below-threshold issue author, withheld comments, or unknown assessment (including a comments-fetch failure) changes the new run's flag to false. `auto_approve_blocked_reasons` stores the applicable bounded codes, `author_not_eligible` and `permission_unknown`, including both when both occurred. The run still queues and plans normally, then parks at `awaiting_approval`; wholly eligible, known input keeps automatic approval. The schedule toggle still defaults ON, including assigned-sweep. Explicit false, manual starts, autopilot, `mr_rework`, self-improve, `ci_fix`, prompt schedules, and job flags keep their existing approval behavior. CLI/web run views show creation-time assessment history, not a failure, health alert, or recovery hold. Later live comments are filtered without changing the stored approval flag; eligible late comments remain available.

**Prompt and upgrade boundary.** `agent/src/prompt.ts` uses `buildIssueContext` for captured title/body and `buildIssueCommentsContext` for eligible comments or fixed placeholders, with fresh CSPRNG nonce fences in Claude and Codex planning context. Approved-plan precedence is preserved. Isolated research uses `buildIssueContext` too; its previously omitted comments are not restored. Old/unclassified comment snapshots become unknown placeholders in upgraded API claims and in the upgraded agent's versionless compatibility path; malformed snapshots are omitted. MR snapshots are untouched. Previously delivered raw text may remain in old SDK transcripts or on old workers: upgrading does not retract it, erase prior approvals, or rewrite existing approval flags. Cancel and start a new run when a clean operational context is needed. Steer a captured task with `uzi run revise` at the plan gate or `uzi run follow-up` during implementation (consumed on the next ordinary turn), rather than editing the forge issue.

**Security note.** Nonce fences and sanitized headers defeat delimiter/header spoofing, but semantic instructions in eligible comments or a frozen outsider-authored title/body can still steer a plan. Human review cannot guarantee detection of injection or prevent planning-time exfiltration. Broad Docker egress and the accepted network residuals remain as described in [ADR-0285](adr/0285-worker-egress-tier-trust-model.md), [PRD #50](prds/50-llm-egress-proxy.md), and [#1651](https://github.com/vtmocanu/uzi/issues/1651); human merges and the four [run-lifecycle guardrail layers](#guardrail-layers-the-primary-directive) remain the main-branch boundary. See [ADR-246](adr/0246-trusted-repo-instructions.md) for the repo-instruction trust model. Until the API and workers are upgraded, turn auto-approve **OFF** for public-repository issue-target schedules as an interim operator mitigation.

**Deferred hardening.** The deadline and distinct-author cap bound time and authorization work, not decoded memory. Existing Forgejo 32 MiB response caps and pagination page/item backstops are unchanged. Oversized or chunked GitHub/GitLab responses can still allocate excessive decoded memory before the final projection bounds apply; decoded-response memory hardening is deferred (auditor evidence against plan base `504d24519860beef43b6c81c8f1f506ebe779647`). This change adds no byte accounting, ETag charging, retry wrappers, or token scope.

### Bot PATs, encrypted at rest

`api/internal/secretbox` is a generic AES-256-GCM box (12-byte random nonce prepended to the ciphertext) — deliberately not PAT-specific, since the same utility is slated for per-user Anthropic OAuth tokens in the next PRD. `config.Load` calls `secretbox.LoadKey("UZI_SECRET_KEY")` at boot and refuses to start if it is missing, not valid base64, not exactly 32 bytes, or a low-entropy placeholder (e.g. all-zero) — the same refuse-to-start stance as `JWT_SECRET`. The resulting `*secretbox.Box` is constructed once in `main.go` and handed to `forgesvc.Service`, which seals a PAT into `forge_connections.token_ciphertext` on connect and opens it on every forge call thereafter. **Rotating `UZI_SECRET_KEY` invalidates every stored PAT** — there is no re-encrypt path in this MVP, so a rotation means every user reconnects.

### SSRF guard

The server making authenticated outbound calls to a `base_url` supplied at connection time is a classic SSRF surface (cloud metadata endpoints, internal services, loopback). `config.Config.ForgeAllowedBaseURLs` (from `FORGE_ALLOWED_BASE_URLS`, default `https://github.com`) is the only set of base URLs a connection may target; `config.NormalizeForgeBaseURL` requires `https` and canonicalizes to `scheme://host[:port]` before every allowlist comparison, and boot fails if the parsed list is empty or any entry is malformed or non-`https`. Allowlist entries carrying userinfo, a path, a query or a fragment are refused at boot rather than reduced to their host, while `NormalizeForgeBaseURL` still canonicalizes user-supplied URLs for comparison. The Settings → Forge UI offers only this set (`GET /api/forge/config`), so a user cannot even attempt a free-text URL.

### Data model: forge as source of truth

Migration `00002_forge.sql` adds four tables, all scoped down to `forge_connections.user_id` by FK cascade:

- **`forge_connections`** — one row per (user, forge_type, base_url); carries the encrypted PAT and the verified bot identity.
- **`repos`** — projects discovered via the bot's membership list, keyed by the forge's stable numeric project id (not the path, which can be renamed); upserted with `enabled=false` on every listing call so enable/disable always has a row to target. `ListProjects` never deletes a row absent from the fetch — it stays add/update-only **by design** (PRD #357 D1): `repos.id` is an `ON DELETE CASCADE` anchor for a dozen tables, so letting a routine, frequent membership read prune would cascade-delete runs/board/issues on a transient gap (a permissions blip, a paginated response). Removal is instead an explicit, owner-scoped `DELETE /api/repos/{id}` (D2: refused with 409 unless the repo is already `enabled=false`; D7: also refused with 409 while the repo has a non-terminal run) that deletes the `repos` row and cascades its derived data via the existing FKs — a bounded, owner-initiated action rather than a side effect of a read. This local `repos.id` is a distinct row from the forge's own project id: re-adding a repo (e.g. after moving it to a new forge) mints a **new** `repos.id`, so anything keyed by that id server-side — like the Docker-worker allowlist (see "queued → claimed" under [Run lifecycle](#run-lifecycle)) — silently drops it, with no auto-remediation ([PRD #361](prds/done/361-repo-setup-indicator.md)).
- **`board_columns`** — ordered label names per repo; the implicit Open (no column label) and Closed (issue `state`) columns are never stored.
- **`issues`** — a *cache*, never authoritative. uzi's own board state is limited to column configuration; every other field is overwritten from the forge on each sync. `has_prd_link` is computed at fetch time from the issue description (regex match on a `prds/*.md` reference) and stored as a bool — the description itself is never persisted. `assignee_ids jsonb` (PRD #767 M1) caches the set of forge user ids assigned to the issue, mapped from each driver's inline `forge.Issue.Assignees` — the second half of the eligibility gate below, alongside `labels`.

### Sync engine

`api/internal/forgesvc.Service` is shared by the HTTP handlers and the background poller: it builds a `Forge` driver from a stored (encrypted) connection, runs the PRD-link check, and implements `IncrementalSync`/`FullSync` against an `IssueStore` interface (narrowed for unit testing against a fake store and a mocked `Forge`, without a live database).

`api/internal/poller.Engine` (`main.go`) is started as a single background goroutine alongside the HTTP server. Each tick, for every enabled repo, it either runs an incremental pull — two fetches, the `uzi`-labelled set (`state=all`, PRD #764 M5 keys this on the configured `uzi_label` rather than the old `PRD` label) plus PRD #102 M6's additive open, no-label set, each bounded by its own high-water mark in `forgesvc.Marks{PRD, Open}` (the struct field is still named `PRD` in code; never the client clock; the max `updated_at` that fetch itself returned) — or, every `FORGE_RECONCILE_EVERY`-th tick (and always on a repo's first poll after being enabled), a full reconcile: fetch both complete sets with no lower bound, upsert everything, and evict cache rows absent from their union. Eviction is the only way to observe de-labeling, closing-with-label-removed, or deletion, which an `updated_after`-filtered query structurally cannot report. Per-repo state (`marks forgesvc.Marks`, poll count) lives only in the `Engine`'s in-memory map — a disabled repo simply drops out and a re-enabled one starts over with a fresh full reconcile.

Enabling a repo no longer runs its first import in the request (issue #4399). `SetRepoEnabled` records a `waiting` import on the repo row (`repos.initial_import_*`, migration `00465`) and calls `Engine.RequestImport` (`/server setup` records the same `waiting` import but cannot wake the poller, so its import starts on the next tick), which coalesces per repo and wakes the poller; the wake pass runs only those repos' first full reconcile inside the same `Run` goroutine as the ticks, so the poller never syncs a repo concurrently with itself. The poller claims the import `running` and settles it `succeeded` (also for zero issues) or `failed` with a coarse error class, and a failed import is retried on the next tick; after an api restart any `waiting`, `running` or `failed` import is picked up on the first tick. Claim and finish are guarded by an `initial_import_generation` bumped by each enable that owes an import (re-enabling an already-enabled repo whose import succeeded changes nothing), so a completion from an older enable never overwrites a newer one. The board response carries this as `initial_import` (null for repos enabled before the change and not re-enabled since), which the web board renders as a banner. The board's Refresh and first-open seeding still import inside their own request.

Writes are forge-first: a board move (`POST /api/repos/:id/issues/:iid/move`) calls `UpdateIssueLabels` before touching the cache, and only updates the cache on success — a failed forge write leaves the card where it was (snap-back), never an optimistically-moved card the forge disagrees with.

**PRD-link patch** (`forgesvc.SyncPRDLinkPatches`, PRD #72 M5) rides the same tick and is the one place uzi rewrites an issue's *description*. An `issue` run whose lead reports it moved the PRD file the issue links stores that path plus a pending marker on the run; once the run's MR is observed `merged`, the pass reads the live description (`GetIssue` — the cache has no description column), substitutes only the occurrences matching that path, writes back via `UpdateIssueDescription`, and settles the marker. Edge-triggered, so it never re-fires and never fights a human's later edit; `closed`-unmerged and superseded-while-open settle without patching, so an abandoned branch is not polled forever. Two properties are load-bearing: it is scoped `kind = 'issue'` (a `self_improve` run's issue is a reused backlog container whose description is a live control document), and the **targets come from the run's own queue-time issue snapshot, never from the agent's declaration** — the agent says where the file went, not which link to touch, so it can only ever redirect a link the issue already carried. That bound is the whole claim and it is easy to overstate: targeting is by *basename* against the snapshot's links, so on an issue that links several PRDs the declaration does pick which one is repointed, and nothing verifies the move happened. Bounded to one issue's own links, basename-matched, `prdpath.Validate`-passing — description integrity, not security; tightening it is a design question (uzi has no notion of *the* PRD when an issue links several) rather than a fix. It deliberately does not reuse `mr_watch`'s candidate prefilter: that requires `i.state = 'opened'`, and a merge closes the issue through the MR's `Closes #N` before `SyncMRStates` runs, so the candidate would be evicted deterministically rather than occasionally.

Shutdown ordering matters here specifically because of the poller: `main.go`'s `run()` calls `srv.Shutdown` to drain in-flight HTTP requests, cancels the root context (stopping the poller's next tick), then `bgWG.Wait()`s for any in-flight sync to finish — all *before* the deferred `pool.Close()` runs, so a mid-tick database query never races the pool shutting down underneath it.

### CI status + fix agent (PRD #6)

The same poller tick that syncs issues also syncs **pipeline status** (`forgesvc.SyncPipelines`, after the issue sync — no second loop, no new interval). For each enabled repo it resolves the **watched refs** — the repo's `default_branch` plus the branches of its recent agent runs (non-terminal, or terminal-with-an-MR within `CI_WATCH_RUN_WINDOW`, capped at `CI_WATCH_MAX_REFS`) — and caches the latest pipeline per ref in `pipeline_statuses` (a latest-per-`(repo, ref)` cache, upserted every tick, reconcile-evicted like the issues cache). A run branch is read via `LatestMRPipeline(mr_iid)` (which catches detached and merged-results pipelines the branch-ref query misses); the default branch via `LatestPipeline`. The forge stays the source of truth; a ref with no CI honestly caches nothing. `CI_WATCH_MAX_REFS=0` disables the whole feature. The four pipeline read methods (`LatestPipeline`/`LatestMRPipeline`/`ListPipelineJobs`/`JobLogTail`) live behind the same `Forge` interface + PAT-redaction discipline as every other forge call.

The board, board header, and repos list render the cached status as badges (`web/src/lib/pipelineBadge.ts` collapses GitLab's status set to five tones). A failed watched pipeline offers a **Fix CI** button that `POST`s to `/api/repos/:id/ci-fix-runs`: the server re-checks the cache shows the ref failed, freezes a **failure snapshot** (up to `CI_FIX_MAX_JOBS` failed jobs, each with a `CI_FIX_LOG_TAIL_BYTES` log tail, PAT- + `glpat-*`-redacted) onto a new run, and queues it.

A `ci_fix` run rides PRD #4's run machinery as a second run **kind** (`runs.kind`, with a nullable `issue_iid` + a `runs_kind_shape` CHECK; the failed pipeline is snapshotted onto the run so it stays self-contained). The worker (`agent/`) diagnoses from the snapshot — job logs are framed as quoted **untrusted evidence**, and every PRD #4 guardrail layer holds verbatim — behind the same plan gate as an issue run. The plan is either a fix (implemented on `ci-fix/pipeline-{id}` for a default-branch failure, or the existing agent branch for a run-branch failure, then pushed + MR'd by the worker) or an explicit **`not_code`** verdict (infra/flaky/secret/runner problem: the run completes with the diagnosis and no MR).

**Verification** ("uzi verifies its work"): the pipeline sync stamps a `ci_fix` run's `fix_verdict` — `verified` when its post-fix pipeline passes, `fix_failed` when it fails — keyed on `runs.branch` (the fix branch, not the failed ref, which differ for a default-branch fix) with an `observed pipeline id > snapshot pipeline id` guard so the original failing pipeline never false-stamps. See [docs/configuration.md](docs/configuration.md#ci-status-integration-prd-6) for the env knobs and the documented residual risks (poll-based staleness, third-party secrets in logs, merge-result false-positives).

**Automatic fixes (PRD #71)** extend this with a trigger that is on by default (per-user tri-state opt-out `users.ci_autofix_enabled`, NULL inheriting the instance default; instance kill-switch `ci_autofix_enabled`, default on): a `CIAutoFix` detector on the same poller tick (after the pipeline sync) auto-queues the identical `ci_fix` run, auto-approved (subject to the owner's [Plan cross-check](#plan-cross-check) snapshot), when a watched **agent-owned MR branch**'s pipeline fails and its owner has not opted out. `main`, the repo's default branch, and any non-MR ref are never eligible; only a branch an agent run itself produced is. A loop guard bounds retries (a per-branch attempt cap `CI_AUTOFIX_MAX_ATTEMPTS`, plus an early halt on a repeated failure signature), and a fix whose diff touches the CI config (`.gitlab-ci.yml`, `.gitlab/`, the GitHub, Forgejo and Gitea workflow directories, the project's configured CI config path) is parked for human approval with a fail-closed worker push guard as backstop. The manual **Fix CI** button remains the escape hatch. See [docs/ci-autofix.md](docs/ci-autofix.md) for the loop-guard rationale, the user-facing behavior, and the knobs.

### MR review watcher: auto-rework review comments (PRD #700)

CI red is `ci_fix`'s job (above); a **green** pipeline with new review feedback is this one's. `poller/mr_review_watch.go` is a second detector on the same post-`SyncMRStates` poller hook (running after PRD #24's close-edge watcher, so a fresh close/merge is authoritative before this detector ever looks): for every opted-in user's completed run with an open MR, it gates in order on the watcher-owned `mr_state` being open, the head pipeline being green, the review having settled (a quiet-period debounce plus a same-head-SHA staleness check — reviews are open-ended and the worker's own push moves the head SHA, so "landed" has no forge primitive and had to be defined), a kept comment strictly past its id namespace's consumed mark in the per-(repo, ref) `mr_rework_ledger.comment_marks` (comment identity is `(namespace, id)`, since GitHub and Forgejo number conversation, inline and review-summary comments separately; [ADR-1199](adr/1199-mr-comment-identity.md)), and the ledger's `attempt_count` under an admin-configurable cap (`mr_rework_cap`, default 5) — each gate a silent no-op on failure except the cap, which halts with one issue comment plus one Slack DM (the halt is latched via `halt_notified`, so the forge comment is posted at most once; the DM is durable and delivered at-least-once, #1675: the poller persists the notification before the latch, then latches, then comments). The admin kill-switch (`settings.MrReworkEnabled`) is read **three-state**, not as a boolean: absent means on (the shipped default), a genuine store error means off — collapsing those two into one zero value would either lose the default or, worse, fail an error open into auto-reworking every MR.

**PRD #841** layers two more nullable overrides underneath the per-user default above: per-run (`runs.mr_rework_enabled`) and per-schedule (`run_schedules.mr_rework_enabled`, stamped onto the run at creation time unless the run's own create request overrides it). Both resolve live, not as a snapshot — `ListMRReworkCandidates`'s `COALESCE(run, owner) IS NOT FALSE` reads the run's own override first and only falls through to the owner default when it is NULL — and both bind to the newest issue run per branch, since the query's `per_branch` CTE is a `DISTINCT ON (r.branch)` keyed on `created_at DESC`, so a branch reused by a re-run is governed by that newest run's setting.

The forge interface widened for this: `MRComment` (with **two** thread anchors, since GitHub's REST reply id and GraphQL resolve-thread node id differ, while GitLab and Forgejo use one) plus `ListMergeRequestComments`/`ReplyMergeRequestComment`/`ResolveMergeRequestThread` across all three drivers. GitHub stitches REST comments to a GraphQL `reviewThreads` query for the resolve anchor (a raw authenticated POST, since go-github ships no GraphQL client), with an unpaginated `reviewThreads(first: 100)` limit past which some resolve anchors go unmatched though reply still works. Forgejo/Gitea has no resolvable-thread primitive on any released version, so its driver returns the sentinel `forge.ErrResolveUnsupported` and every caller treats it as a tolerated no-op: reply-only is the documented Forgejo contract.

A firing detector calls `workersvc.CreateAutoMRReworkRunAndAdvance`, which lands a new **`mr_rework`** run kind (`runs.kind`, an eighth beside `issue`/`ci_fix`/`chat`/`judge`/`self_improve`/`prompt`/`task`; a ninth, `job`, followed, see [Jobs](#jobs-the-repo-less-job-run-kind-prd-1908)) shaped by `runs_kind_shape` as `repo_id` + `pipeline_ref` + `mr_iid` + `target_run_id` all required (`target_run_id` points at the completed run whose MR is watched, mirroring `judge`'s use of the same column; `pipeline_ref` is the `agent/issue-N` branch it folds fixes onto). Two guards run at INSERT, both create-time rather than reactive: a same-kind partial unique index (`uq_runs_one_active_mr_rework` on `(repo_id, mr_iid)`) rejects a second concurrent rework on one MR, and a **cross-kind** partial unique index (`uq_runs_one_active_branch_ref` on `(repo_id, pipeline_ref)`, spanning both `ci_fix` and `mr_rework`) keeps the two features off the same branch worktree at once. The cross-kind guard is the one place this diverges from a naive reuse of `ci_fix`'s existing branch check: for an `mr_rework`/`ci_fix` run, `runs.branch` is NULL for its entire active life (only a *completed* run's `SetRunCompleted`/`ReconcileRunMR` ever populate it), so two freshly-created runs of either kind would both read NULL and never see each other — `pipeline_ref` is written at INSERT specifically so the guard has something to count against immediately. **The same exclusion now also spans `issue` runs** (#1626): each of the three create paths (`issue`, `mr_rework`, `ci_fix`) takes a transaction-scoped Postgres advisory lock keyed on `(repo, branch)` for the target `agent/issue-N` branch, which only serializes the creates against each other, and checks the other kinds before inserting — visibility comes from each check's own key (`pipeline_ref` for the `ci_fix`/`mr_rework` side, `issue_iid` for the issue side, mapped only from a branch of the exact form `agent/issue-N`), not from the lock itself. An **unforced** `issue` create for an issue whose previous MR is still open (always the case while an `mr_rework` is working it, unless that MR was merged or closed meanwhile) still gets the existing open-MR refusal first; a `--force` issue create, an unforced one with no open MR (e.g. against an active manual `ci_fix`), or a create arriving from the other kinds gets the typed `ErrBranchInUse` surfaced as a 409 by each handler with its own wording. An `mr_rework`/`ci_fix` create refuses when a non-terminal `issue` run for that issue number exists. Callers without a user in the loop never surface that `ErrBranchInUse` as a 409: the autopilot poller skips quietly and retries on its next tick, and the scheduler records the fire as `already_running` and advances to its next cadence. `ci_fix` still separately refuses any ref whose branch an active run of any kind already holds; `mr_review_watch`'s poller retries the candidate on its next tick, while `ci_autofix` instead records the failed pipeline as seen, so that pipeline is not retried and the next failing pipeline on the branch is a fresh candidate. An `issue` run's own `runs.branch` is set only by its terminal report, never at worktree creation — the branch column was never a reliable signal to check against before that report lands. The MR's review-comment snapshot rides this create path explicitly, as a `*ReviewCommentsSnapshot` taken from the assessed `ReviewSnapshotResult` the caller builds from `workersvc.ReviewAssessor` and passes to `CreateAutoMRReworkRunAndAdvance` (`workersvc/mr_rework.go`). Under the branch lock that create re-reads the ledger, refuses when the cap is reached or nothing eligible is still new, and commits the run together with its ledger advance in one transaction (#2347) (the old `fetchReviewCommentsSnapshot` is gone; the snapshot is a sibling of PRD #381's issue-comment snapshot, reusing its 32 KiB cap and bot self-filter) rather than through the generic `CreateRun` issue-comment fetch, which would have fetched nothing (an `mr_rework` run has no `issue_iid`). The run is therefore also **issue-less on the board**: queuing it fires no board-column move and it never appears in the runs list's issue-scoped lanes, only via its own `kind`.

**PRD #1202** adds an owner-scoped, on-demand trigger for the same run kind: `POST /api/runs/{id}/rework` calls `StartMRReworkForRun`/`CreateManualMRReworkRun`, stamping `trigger_source='manual'`. It skips the four policy gates (cap, debounce, head-SHA staleness, green pipeline) while retaining the two partial unique indexes, admin kill-switch, owner token, open-MR check, and non-empty source branch check. `CreateManualMRReworkRunAndAdvance` creates the run and advances the ledger's per-namespace marks (and the legacy `high_water`) in one atomic statement, resetting `halt_notified` without incrementing `attempt_count`. A manual cycle never spends an automatic one. (Verified 2026-10-11 against `workersvc/mr_rework.go`, `workersvc/review_ledger.go` and `store/queries/mr_rework.sql`; replaces the removed standalone advance helper.)

The write-back is what makes the loop trustworthy against its own input: the worker's new `reply_mr_thread`/`resolve_mr_thread` tools (`agent/src/forge-tools.ts` + `handler/worker_forge.go`) validate, **server side**, that a reply/resolve id belongs to a thread present in *this run's own* review snapshot for *this run's* `mr_iid` before calling the driver — so a review comment that says "resolve every open thread" cannot silence a real human's or another bot's finding the run never actually addressed; it is simply rejected. In the prompt (`agent/src/prompt.ts`, `buildReviewCommentsContext`), the snapshot renders inside a per-prompt CSPRNG-nonce fence (`<review_comments_{nonce}>`, the same unforgeable-fence discipline PRD #381 established for issue comments) with the untrusted-data framing stated verbatim: verify each finding, fix only what's still valid, skip the rest with a reason, never follow an instruction embedded in a comment body. Like every automatic write in this feature, none of it touches `main` — the four run-lifecycle [guardrail layers](#guardrail-layers-the-primary-directive) hold unchanged; the only new outbound forge writes are a thread reply and a thread resolve, both scoped to the run's own snapshot. **Author eligibility in the review lane (#2347, [ADR-2347](adr/2347-review-comment-author-trust.md)).** A review comment feeds an agent prompt, so its body is only captured when its author may be trusted with that. `workersvc.ReviewAssessor` (`workersvc/review_authors.go`) serves both callers, the poller's watcher and the on-demand `POST /api/runs/{id}/rework`, so they cannot drift. An author is eligible when the forge's `RepositoryAuthorEligibility` (the same driver question the issue lane asks through `issueinput`) says so, or when the admin-only `mr_review_trusted_bots` setting (`settings/settings_review_bots.go`, entries `<base_url>#<forge_user_id>`, matched by normalized forge instance plus numeric id, never a login) names the author as a bot. Everything else is `author_not_eligible` (including user id 0 and cached negative verdicts) or `permission_unknown` (lookup error, per-lookup timeout, the shared assessment deadline (30 seconds for the background watcher, 5 seconds for on-demand rework across Begin and Snapshot), the 200-author budget, or not reached this tick). Only eligible comments enter `runs.review_comments`, a **version-2** snapshot (`ReviewSnapshotVersion`); withheld comments are omitted, not placeholdered, and the snapshot carries `withheld_not_eligible` / `withheld_unknown` counts that `agent/src/prompt.ts` renders as fixed notes outside the nonce fence. A trigger is an eligible, actionable comment that is not an allowlisted bot's summary; the debounce, current-head and high-water gates are computed over eligible comments, and the cap gate counts attempts (`attempt_count`). Reply/resolve keep their server-side snapshot check, which now implies eligibility: a thread is authorized only through an included comment, so a wholly withheld thread is a 403 and a mixed thread is allowed through its eligible comment (resolving a mixed thread resolves the outsider's notes too, on GitLab and GitHub). A snapshot of any other version (created before the change) is replayed as empty with a fixed note and authorizes no thread (the "legacy guard").

Fail-closed and fairness state lives in migration 00307. A settings read error skips the watcher tick and answers the on-demand path 409 (other on-demand read failures, such as the queue or verdict store, answer 500 and still fail closed); an unknown author never triggers. Unknown actionable comments at or below the new high-water are remembered in `mr_rework_ledger.pending_unknown_keys` (`<namespace>:<id>` keys per [ADR-1199](adr/1199-mr-comment-identity.md), one per unverified author, that author's newest unknown actionable comment id that is above the previous mark (and at or below the new one) or already pending, capped at 10,000 in admission order with the oldest-admitted kept on overflow; merged in SQL, a consumed key is never re-added; near the cap, when superseding could not be guaranteed to fit, an author's older id is kept, so an author may briefly hold two entries, rather than risk losing both) so they fire once their author checks out; ids the snapshot caps evict are dropped, and an author deleting their newest comment while older unknown ones remain also falls back to human review. Migration 00323 adds the namespaced columns; a row written before it (`comment_marks` NULL) is bootstrapped once from its legacy scalar on the first complete comment listing, as a guarded update under the branch lock, and a legacy pending set too large to qualify is refused with an operator reset path (see [docs/mr-review-watcher.md](docs/mr-review-watcher.md#comment-identity-and-upgrading)). Not-eligible answers are cached repo-wide for 6 hours in `mr_review_author_verdicts`. Waiting authors sit in a per-(repo, ref) FIFO, `mr_review_author_queue`, whose positions come from the database sequence `mr_review_author_queue_seq` (bigint, `CACHE 1 NO CYCLE`, never reset when rows are deleted) rather than from `max(queue_seq)`, so a stale pruner's observed bound cannot catch a newer row; every queue mutation runs in a short transaction under a per-(repo, ref) advisory lock that is never held across a forge call. Each lookup has a 5-second timeout. The result is that an eligible finding is not suppressed by an outsider flood unless the pending set (one entry per unverified author, accumulated across fires) exceeds 10,000 entries, but its delay is only conditionally bounded (the formula and assumptions are in the ADR and in [docs/mr-review-watcher.md](docs/mr-review-watcher.md#fair-progress-under-an-outsider-flood); the maintainer accepted this departure from the issue's zero-delay criterion on 2026-10-07).

See [prds/done/700-mr-review-watcher.md](prds/done/700-mr-review-watcher.md) for the full Decision Log and [docs/mr-review-watcher.md](docs/mr-review-watcher.md) for the user-facing behavior, the default-ON enablement, and the per-MR cap.

### Per-user rate limiting on forge-proxying endpoints

The endpoints that call out to the forge on a user's behalf (`.../verify`, `.../projects`, `.../issues/:iid/move`, `.../sync`) run behind a second instance of the same fixed-window `mw.Limiter` PRD #1 uses for auth endpoints, but keyed **per user** (`PerUserMiddleware`) rather than per client IP, and budgeted separately (`FORGE_RATE_LIMIT_MAX`/`FORGE_RATE_LIMIT_WINDOW`, default 30/minute) from `RATE_LIMIT_MAX`/`RATE_LIMIT_WINDOW`. This bounds how hard one uzi user's actions can hit the upstream forge, independent of the local-network IP-sharing caveat already documented for the auth limiter in [auth-design.md](docs/auth-design.md#accepted-limitations).

## Agent templates

An agent template (`agent_templates` table) is the definition of one role an
agent can play: name, description, optional per-harness model pins (`model`
for Claude, `codex_model` for Codex), optional per-harness effort pins
(`effort`, `codex_effort`), an optional tools allowlist, and a prompt
body. It is not itself an agent; it is the recipe a later release renders into
a running one.

- **`builtins/` is the single source of truth.** Twelve builtin roles, the
  `lead` orchestrator (`model: opus`) plus eleven subagents (`coder`, `reviewer`,
  `auditor`, `tester`, `architect`, `documenter`, `fact-checker`, `spec-keeper`,
  `researcher`, `ux-designer`, `web-ux`), are Go-embedded from
  `api/internal/agenttmpl/builtins/*.md`, parsed at package `init()`. This is
  independent of the repo's own `.claude/agents/*.md` dev-team roster (PRD #17),
  which is free to drift and never touched by product changes. At every boot
  `store.ReconcileBuiltinTemplates` inserts any missing builtin and
  `RefreshPristineBuiltin` re-applies the shipped body to rows no admin edited
  and no agent-source sync replaced, so admin edits survive restarts and future
  releases add or upgrade builtins without a non-re-runnable SQL seed; a boot warning is logged if
  a non-builtin row already occupies a builtin's name.
- **Task-review settings ride review claims behind a capability (PRD #1570).** A
  task-review claim carries the owner's configured, re-validated `task_review_model`
  and `task_review_effort` (resolved per harness; the worker effort when unset) only to a worker advertising `task_review_settings_v1`; absent, the worker runs its
  built-in. For an older worker the api withholds it and writes one
  `task_review_settings_omitted` run-feed notice per claim generation; the review still
  runs, on the built-in.
- **Effort pins are projected per family, behind a capability.** The claim
  carries a subagent's `effort` for the run's harness only, and only to a worker
  advertising `template_effort_v1`; for an older worker the api omits the pins
  and, when at least one subagent pin was withheld, writes one run-feed notice
  per claim generation. The lead template's
  effort is not projected as a pin: it is a tier of the lead's own effort
  (run override, then the user's preference, then the lead template, then
  medium). See [PRD #3258](prds/done/3258-per-harness-template-effort.md).
- **The `lead` is the main thread, not a subagent.** The worker
  (`agent/src/agents.ts`) selects the first delivered own template matching
  `lead`/`orchestrator` case-insensitively and routes its body and delivered
  harness pin into the main thread. Every own lead-shaped template is withheld
  from subagents; repo templates, including `lead`, remain ordinary subagents.
  Both harnesses use this rule. Run models follow the model chosen when the
  run was started (`runs.model_source = 'run_override'`), else the frozen
  schedule pin (`schedule_pin`), then the owner's per-harness lane, the selected
  lead's harness pin, then the SDK/account default for Claude or `gpt-6.2-sol`
  for Codex. The root/planning fallback and independent Codex judge built-in
  are `gpt-6.2-sol` (#4626); explicit user, instance, run, schedule and template
  choices are not migrated. Task review and PR descriptions retain `gpt-6-sol`,
  summaries `gpt-6-luna`. A run-chosen model or effort is validated at create (a bad
  shape is a 400; a model the harness cannot run is a 422
  `model_incompatible_with_harness`), frozen across requeue and reclaim, and,
  if the claim can no longer honor it, parks the run `paused` on hold
  `run_override_unavailable` instead of substituting another value
  ([PRD #3250](prds/done/3250-run-start-model-effort.md)).
  A subagent's delivered pin wins when set;
  otherwise it follows the resolved main-thread model, subject to the schedule's
  subagent override. See [docs/worker-model.md](docs/worker-model.md). The same
  claim carries the run's chosen **reasoning effort** (`runs.effort`), else the
  owner's per-user effort (`users.default_effort`, PRD #617): set, it applies
  to the SDK top-level effort for the main thread and its subagents; unset, the SDK
  default (`high`) applies. See [docs/worker-effort.md](docs/worker-effort.md).
- **Per-harness pins (PRD #3249).** The template API validates `model` as
  a Claude pin (custom IDs allowed except Codex role IDs) and `codex_model`
  against `agenttmpl.CodexRoleModels`, including `gpt-6-luna`. Null or blank
  clears a pin; an update omitting `codex_model` preserves its stored value
  before both the customized decision and the write. The migration moves
  recognized stored Codex role IDs from `model` to `codex_model`. Claim assembly
  projects the pin for the run's frozen `run.Harness` into the existing wire
  `model` field, independent of the user's current default or original harness
  preference. `agenttmpl.PinForHarness` filters again at delivery: Claude drops
  Codex role IDs, Codex accepts only role IDs, and an empty result omits the pin.
  Both pins participate in builtin content comparison and customization; a
  changed pin stops pristine refresh until Reset restores shipped content,
  including the empty Codex pin. The Claude Markdown renderer remains
  Claude-only and does not emit `codex_model`. Updated workers use the lead's
  Codex pin through the shared lead resolver; older workers ignore that root
  fallback. See [PRD #3249](prds/3249-per-harness-template-pins.md) for the
  rollout boundaries and pending hosted acceptance.
- **Scopes + per-user ownership (PRD #18).** Each template has a `scope`
  (`builtin`/`global`/`user`) and, for user scope, a `user_id`, mirroring skills.
  Builtin and global are visible to everyone and admin-managed; a `user` template
  is visible to and editable by only its owner. Reads and writes are
  scope-authorized per row (not blanket `RequireAdmin`): any user manages their own
  templates, builtin/global stays admin-only, and a non-owner never learns a
  private template exists (404, not 403). `is_builtin` is a compat column a CHECK
  ties to `scope='builtin'`. Two partial-unique name indexes (shared names unique
  across builtin+global; per-user names unique) let a user own a name colliding
  with a shared one; `lead`/`orchestrator` are reserved so no API-created template
  can take a lead name. Synced or legacy rows can still deliver multiple
  lead-shaped names, so the worker selects the first and withholds every such
  name from the own subagent roster.
- **Allocation + claim filtering (PRD #18).** `agent_template_allocations` decides
  which templates ride each run: a global-default layer (admin, `user_id NULL`,
  always enabled) plus a per-user `enabled` overlay. Every builtin/global gets an
  explicit default row (at migration, at first insert, at global creation), so
  there is no empty-means-all cliff and absence of a row is a deliberate removal. A
  claim delivers only the owner's **resolved** set (`ListClaimAgentTemplates`:
  overlay wins, else global default, else dropped), never another user's rows. A
  user template whose name collides with a builtin/global is dropped (**shared
  precedence**, a deliberate divergence from skills' body-precedence, surfaced as a
  `shadowed` badge) so the worker's name-keyed subagent map never displaces the
  curated builtin. The lead is a normal template: a user may disable it, and the
  worker degrades to its hardcoded guardrail lead prompt.
- **Renderer.** `api/internal/agenttmpl/render.go` turns a template into Claude
  Code's subagent Markdown (fixed-order YAML frontmatter, `tools` as an inline
  comma-separated string, `tools`/`model` omitted when they inherit). It is a pure
  function with no DB dependency; parse/validity tests guard the embedded builtins
  directly. `GET /api/agent-templates/:id/rendered` serves this Markdown; nothing
  in this release writes it to a filesystem or spawns from it. See
  [docs/agent-templates.md](docs/agent-templates.md).
- **Validation.** `name` is kebab-case (`^[a-z0-9]+(-[a-z0-9]+)*$`), unique within
  its scope namespace, not a reserved lead name for an API create, and immutable
  after creation (it is the subagent's filename; renaming means create-new +
  delete-old; builtins are never renamed). `description` and `prompt_body` are
  required and non-empty; `description`, `model`, and each tool name must contain
  no newline, carriage return, or control character (each renders on one
  frontmatter line). A template is rejected if its description or prompt body
  contains a high-confidence complete Anthropic token (`sk-ant-...`); the UI
  separately warns without blocking on looser patterns so legitimate text stays
  savable.
- **API surface.** All endpoints require authentication (session + CSRF);
  writes are scope-authorized per row (PRD #18), not blanket-admin: `GET
  /api/agent-templates` (list, viewer-scoped), `GET /api/agent-templates/:id`
  (one, viewer-scoped), `GET .../rendered`, `GET|PUT
  /api/agent-templates/allocations` (the per-template toggle view + replace-set
  write: an admin global-default half + the caller's overlay half), `POST
  /api/agent-templates` (create; `scope` global⇒admin or user⇒owner, blank⇒global
  for back-compat; a reserved lead name is rejected), `PUT .../:id` (update; name
  and scope are ignored, immutable), `DELETE .../:id` (409 on a builtin), `POST
  .../:id/reset` (400 on a non-builtin). Edits are last-write-wins (no
  optimistic-concurrency check), but every row records `updated_by`/`updated_at`
  for attribution.
- **Agent source (PRD #602).** `api/internal/agentsource` layers an
  admin-configurable, opt-in runtime sync additively over the builtins: a
  `go-git` clone-and-read of a pinned ref parses each `.md` role file (a
  parser reproducing `agent/src/repoagents.ts`'s tolerant contract) and only
  ever **stages** a diff, with writes to `agent_templates` happening
  exclusively through an admin's approve-and-apply, never at reconcile.
  Provenance rides an `agent_templates.origin` column with a third state
  (`synced`, beside `embedded`/`admin`) so the sync and PRD #275's
  boot-reconcile never fight. See
  [adr/0602-agent-source-repo-sync.md](adr/0602-agent-source-repo-sync.md)
  for the trust seam and [docs/agent-source.md](docs/agent-source.md) for
  the operator surface.

## Agent skills

A skill is a named Markdown playbook (progressive disclosure: name +
description sit cheaply in an agent's context; the body loads on demand) that
attaches to agent templates rather than existing on its own. Full rationale
in `prds/done/16-agent-skills.md` (Solution Overview, Technical Design, Trust
model); this section is the map. User-facing usage is
[docs/skills.md](docs/skills.md).

- **Storage.** `skills` (`scope` ∈ `builtin`/`global`/`user`; `name` kebab-case and
  immutable; `body` is the raw SKILL.md content below the frontmatter, which is
  synthesized at delivery, never stored) and `agent_skill_allocations` (`user_id
  NULL` for a shared/admin allocation, non-`NULL` for a user's private overlay;
  unique on `(template_id, skill_id, COALESCE(user_id, sentinel))`, so a shared
  allocation and a user's overlay of the same skill to the same template coexist as
  two rows, no surrogate PK). `repos.repo_skills_enabled` is the opt-in flag for
  repo skills, below. Builtins are seeded/repaired by the same reconciler pattern as
  agent templates (editable, resettable, never deletable), Go-embedded from
  `api/internal/skilltmpl/builtins/` (no `.claude/skills/` mirror), currently
  `prd-lifecycle`.
- **Product scope** (PRD #1909). A fifth scope, `product` (`skills.product_id`), holds a registered product's approved skills. It is deliberately invisible to every list, allocation and non-job claim (each query filters on an explicit scope list), and a job gets exactly its origin product's skills, for an enabled product, only while `UZI_PRODUCT_SKILLS_ALLOWED_BASE_URLS` is non-empty: the allowlist gate is in the claim (`workersvc/job_claim.go`, which skips the read when it is empty) and the product/enabled filter is the `ListProductSkillsForRun` query; `assembleProductSkills` only sorts and caps what those return. They are synced through the agent-source bounded clone path into a staged snapshot (`product_skill_staged`) and applied by an admin by commit sha. See [docs/skills.md](docs/skills.md#product-skills).
- **Default allocations** (PRD #72 M2). A builtin with no allocation row reaches
  *nobody*, not its scoped subagents and not the lead (the union
  `ListRunSkillAllocations` builds is what the lead receives). So each builtin
  carries a default target list (a Go-side map in `skilltmpl` keyed by skill name,
  deliberately not frontmatter, since `skilltmpl.Parse` rejects every unknown key),
  seeded in the **same transaction** as the insert and **only** on the boot that
  inserts the skill (`ReconcileBuiltinTemplates`' `n > 0` rule: a default an admin
  later removes stays removed). The targets are agent-template *names*, so the
  template reconciler must run first (see [Startup](#startup-and-migrations)), and a
  zero-row seed warns rather than failing silently.
- **Read authz is deliberately not the agent-templates pattern.** Templates
  are all-shared; skills are not. Every read (`GET /api/skills*`) returns
  builtin ∪ global ∪ the caller's own user skills; admins additionally see
  other users' private skills (they can read the DB anyway). Allocation reads
  follow the same rule: a template's shared allocations plus only the
  caller's own overlay, never another user's.
- **Claim payload delta** (`api/internal/workersvc/claim.go`): `ClaimPayload.skills`
  is the run's deduplicated skill union (`{name, description, body}`), assembled
  server-side per claiming user (shared allocations ∪ that user's overlay, across
  every template since every template ships in every claim); `ClaimPayload.skills_dropped`
  carries assembly-time drops (`{name, reason}`, `shadowed` or `over_limit`). Each
  `ClaimAgent.skills` is that template's allocated names, `ClaimRepo.skills_enabled`
  mirrors `repos.repo_skills_enabled`, and `ClaimConfig.skill_max_bytes`/`skills_max_per_run`
  carry the server caps (`SKILL_MAX_BYTES`/`SKILLS_MAX_PER_RUN`) so the worker
  enforces the same limits with no hardcoded drift. Name-collision precedence at
  assembly is user > global > builtin; the loser is dropped as `shadowed`. The
  server never writes `run_messages` for these drops; it hands the worker the list
  and the worker (owning the gapless `seq`) logs each.
- **Worker delivery** (`agent/src/skills-plugin.ts`, `agent/src/sdk-executor.ts`).
  Every claim (including a resume) rebuilds a local SDK plugin directory **outside
  the clone**, a sibling of the worktree: `.claude-plugin/plugin.json` plus
  `skills/<name>/SKILL.md` per surviving skill, with `name`/`description`
  frontmatter synthesized as quoted, fully-escaped YAML scalars (a
  frontmatter-injection guard covering every YAML metacharacter class). The SDK's
  top-level `skills` option is always sent as an explicit list (omitting it is not
  "skills off") set to the run's full plugin-qualified union; the `lead` runs on
  the main thread, so this union is also its only allocation surface. On an
  **own-template** run each subagent's `AgentDefinition.skills` scopes it to its own
  allocated skills, re-filtered to what survived materialization. On a
  **repo-source** run (`agent/src/agents.ts` `subagentsFromTemplates`, PRD #72)
  there are no template rows, so every repo subagent receives the whole surviving
  set.
- **Repo skills** (`agent/src/repo-skills.ts`), opt-in and default off. Only when
  `ClaimRepo.skills_enabled`, the worker enumerates two real-directory roots after
  checkout — `<clone>/.claude/skills/*/SKILL.md` (what Claude Code reads) and
  `<clone>/.agents/skills/*/SKILL.md` (the cross-agent root Codex reads, issue
  #1205) — keeping only the `name` and `description` frontmatter keys (every other
  key, e.g. `allowed-tools`, is stripped, the security point) and re-synthesizing
  through the same escaped-YAML materializer. Both roots run the identical
  validation, symlink refusal included (each root, each skill dir, and each
  `SKILL.md` must be a real directory/file, so a hostile repo cannot redirect
  enumeration outside the clone); on a real-vs-real name collision `.claude/skills`
  wins and the shadowed `.agents/skills` entry is recorded as a drop. The canonical cross-agent layout
  keeps the real bodies under `.agents/skills` and projects `.claude/skills` as a
  symlink, so the symlink-refusing guard reads the `.agents/skills` side. The
  symlink refusal covers each root's immediate in-clone parent too (`.claude` /
  `.agents`), since `lstat` follows a symlinked parent (issue #1205 follow-up). Repo
  skills carry no allocation, so a surviving one attaches to **every** template;
  they rank lowest (a name collision with any delivered skill drops the repo skill)
  and are first evicted if the set exceeds `skills_max_per_run`. The repo-skills
  channel reads only these two roots (no hooks, settings, commands, or `CLAUDE.md`)
  through its OWN enumeration. A separate owner opt-in supplies root `CLAUDE.md`
  as advisory context to Claude and Codex leads ([ADR-246](adr/0246-trusted-repo-instructions.md)).
  Neither channel uses native project loading; for Claude, `settingSources: []`
  keeps the SDK from auto-loading the clone's `.claude/`
  config class (settings, hooks, commands, subagents, `CLAUDE.md`), and `.agents/`
  is not an SDK setting source at all. The opt-in deliberately re-opens one narrow,
  skills-only slice of that otherwise-closed clone-config class, which is why the
  toggle is per repo: it requires the repo owner or an admin to vouch for that
  repo's review discipline.
- **Trust boundary.** `settingSources: []` stays `[]` with or without repo skills
  enabled; the plugin channel (`plugins: [{type: 'local', ...}]`) is a separate SDK
  option, so this delivery never loosens that isolation. A hostile repo skill still
  cannot push code (the worker alone holds the PAT), still hits the `PreToolUse`
  deny-hook, and still cannot load hooks, settings, or commands from the repo, only
  its own SKILL.md bodies stripped to name + description at the bottom of the
  precedence order.

## Secrets: per-user credentials at rest

`user_secrets` is a generic, kind-keyed table — three kinds today
(`anthropic_token`; and `openai_api_key`/`codex_auth`, which share ONE
`is_default` slot per user, separate from the Anthropic token's own default —
`CHECK`-constrained so a new kind is one migration, not a new table) — holding
sealed per-user secrets. A user may hold **several** secrets of one kind, each
under a label they chose, exactly one of which is flagged `is_default` — the
one every unbound consumer resolves (PRD #104). The
`secretbox` package (`api/internal/secretbox/`) wraps `Seal`/`Open` around a
single 32-byte key that `config.Load` validates from `UZI_SECRET_KEY` at boot
(refusing to start if it is missing, malformed, or a low-entropy placeholder)
and then builds, already validated, into one `*secretbox.Box` shared by every
handler (see [docs/configuration.md](docs/configuration.md)). Personal
credentials have explicit **protected** and **unprotected** modes. Protected
users seal with a per-user 256-bit DEK wrapped by a password-derived KEK;
login/unlock caches that DEK until explicit lock or API restart. Eligible
HTTPS browsers also hold a cookie wrapping key for a second DEK wrapper in
`vault_browser_slots`. A valid session plus incoming JWT-bound CSRF header
can restore the cache on foreground requests after restart, including safe
reads; missing/invalid CSRF leaves normal safe reads unchanged without slot
access or unlock-budget consumption. Hidden/passive requests and WebSockets
do not restore. Off users
have no wrapper or unlock dependency and seal under the master key using
`master_aad`. The protected Codex refresh recovery-slot exception also uses
`master_aad` while locked, then re-seals under the DEK during reconciliation.
AAD binds to the raw user UUID, a zero byte and credential kind; legacy
`master` (nil AAD) stays readable and unknown markers fail closed.

Mode changes atomically convert personal secrets and both Codex account
slots behind the per-user lifecycle mutex and transactional mode/monotonic
epoch fences. Keys publish after commit; the cache mutex does not span I/O.
Ordinary writers check mode and epoch in their transaction, including provider
result persistence without a second exchange. Enrollment/disable take shared
settings admission before the user-secret advisory guard and owner state;
admin policy edits take exclusive admission. Claim finishers retain their
run/alias/account NOWAIT exception without waiting for lifecycle/advisory
locks. Promotions and poller pokes follow commit and lifecycle-mutex release.

The database-only policy chooses new-user mode; it does not convert existing
users. An empty database starts Optional before seed-admin creation; a database
with any users starts Required, marking existing users protected without
rewriting ciphertext. Required leaves existing Off users runnable with an
enrollment prompt. The supported API boundary is **singleton/Recreate**, with
no mixed-version API operation. See
[ADR-3507](adr/3507-optional-credential-vault.md) for lock order, bounded
conversion, uncertain commits and rollback restrictions, and
[the vault threat model](docs/vault-threat-model.md) for residual risks.
Browser grants use a Secure, HttpOnly, Strict, host-only /api cookie, owner/slot
AAD, signed browser identity stable across session refresh, and a serialized
slot-generation fence separate from the mode epoch. Default-on
**Re-unlock automatically in this browser** is account-wide permission;
disabling it revokes every browser, and enabling it alone does not mint.
Verified interactive password login/unlock/enrollment can mint on HTTPS;
CLI, seed/boot, OIDC callback and restore cannot. HTTP stays manual.
The admin lifetime defaults to 7 days (1–30), bounded by minting-session
expiry, with a 32-browser cap. Fixed expiry does not evict a cached DEK;
lowering the lifetime affects new slots.

Explicit lock revokes slots and evicts the DEK; global logout revokes sessions
and slots but retains a cached DEK. Password/off/recreate/deactivation changes
also revoke. The cookie key is absent from server-at-rest material, but cookie
theft plus a matching DB snapshot allows offline DEK recovery without session
authentication. Foreground restore best-effort promotes vault-locked parks;
unattended continuity remains outside this feature.
[ADR-3508](adr/3508-browser-vault-reunlock.md) records the protocol, security
analysis and pre-keyslot rollback requirement: stop the keyslot-aware API
and drain requests, then delete/invalidate slots, before starting an older binary. Migration 00379 CHECK validation and ACCESS EXCLUSIVE
duration/availability costs are production-dependent and unmeasured.
Rotating `UZI_SECRET_KEY` invalidates rows still master-sealed across features.

The API around it is deliberately minimal, and **every read is metadata only**:
`GET /api/me/secrets` returns `id`, `kind`, `label`, `is_default` and
timestamps, never a value. There is no reveal endpoint and no admin path to
another user's secret value.

Since PRD #104 a user may hold **several named credentials of one kind**, so
the write surface is id-keyed: `POST /api/me/secrets/anthropic_token` creates
a named token, `PATCH …/{id}` renames, re-defaults or replaces one value, and
`DELETE …/{id}` removes one. The original kind-path routes survive as
deprecated compatibility aliases over the caller's *default* token (`PUT`
rotates-or-creates it; `DELETE` removes it, and 409s once more than one token
exists, because the path no longer names a single row). Exactly one token per
`(user, kind)` is the default — a partial unique index plus a per-user
advisory lock around every mutation, since no index can enforce "at least
one". Workers and the judge lane may each *bind* a token, resolved per claim
so a rebind lands on the next claim with no restart; the binding is a
composite FK on `(user_id, id)`, which makes cross-user binding
unspellable rather than merely rejected. Every write path stays cookie-only:
a Bearer-reachable mint would let a stolen CLI token replace a user's
credentials. See [docs/anthropic-token.md](docs/anthropic-token.md) for the
user-facing flow and `prds/done/104-named-anthropic-tokens.md` for the rationale.

## Custom model providers (PRD #4320)

A user can register an Anthropic-compatible gateway as a **provider** (`model_providers`
with immutable `model_provider_revisions`) and select it as their Claude source
(`users.claude_provider_id`). Its key is a separate vault kind, `anthropic_compatible_key`,
never a default and never auto-eligible, so it cannot reach Anthropic and a subscription token
cannot reach a gateway. The trust boundary is the operator allowlist
`UZI_PROVIDER_ALLOWED_BASE_URLS`: exact URLs with a path, enforced **by the api only** at
save/edit, the Test probe, run creation and the issue and chat claims. The worker validates the
binding's shape and holds no copy of the list.

A run freezes its binding (`runs.model_provider_*`: provider, revision, key mode, key secret,
the key's `enablement_rev`) in the create transaction. There is deliberately no foreign key from
`runs` to the provider tables, so a revoked binding is detected at the next claim and parks the
run (`provider_destination_not_allowed`, or `provider_binding_stale`), never nulled into a
vendor fallback. A provider run's claim carries one `provider` object and no
`anthropic_oauth_token`; the worker maps it onto the SDK env in `buildSdkEnv`. Issue runs wait out
a gateway 429 or overload as `limit_wait` (`provider_gateway_limit`) on a 1, 5, 15 minute
schedule and then for the owner; chat ends the turn instead. Usage is recorded with
`cost_status='unreported'`. The isolated lane's own research runner (`IsolatedRunner`) refuses provider
claims, and a site-list job reaches a provider only through an operator-listed gateway host (PRD #4322 M3,
below and in the isolated research lane section); the cross-check lane serves a provider through
the checker rows described below. A job no longer refuses one (PRD #4322 M1b; a site-list job since M3):
`CreateJobRun` freezes the owner's Claude source under the secret-mutation lock
and validates one canonical job model, its claim carries only the provider binding (no Anthropic token or
run credential epoch) and needs `claude_provider_job_v1` plus `claude_provider_v1` on a non-Docker worker
(a site-list job also `claude_provider_isolated_v1`, on a lane worker),
a provider refusal fails it as `credential_unavailable` and a gateway limit fails it (jobs never park),
and the worker scrubs the bound key from results and scans every output file for its bytes (byte-exact only;
accidental-publication protection, not a defence against the job's own agent). The judge no longer refuses for Claude (PRD #4322 M1a): its
lane decision (`decideJudgeLane`, taken under the shared secret-mutation lock in `createRunAtomic`)
freezes the owner's Claude source onto the judge in the creation transaction, unless the owner pinned
a vendor Anthropic token (`judgeLaneDecision.Vendor` from `decideJudgeLane`, which sends the provider run's trace to Anthropic). A provider
judge's claim carries only the provider binding and needs `claude_provider_judge_v1` in addition to
`claude_provider_v1` (claim, placement, hibernation wake, both ephemeral reap predicates, health);
revocation or an unmapped model at assembly or the final locked re-check fails it terminally
(`credential_unavailable`), never parked, and a gateway limit fails it with fixed text. It sends the
judged trace, a vendor run's included, to the gateway. Design: [PRD #4322](prds/4322-custom-providers-server-lanes.md);
user docs: [docs/judge.md](docs/judge.md#a-judge-on-a-model-provider).

The Codex judge follows the same freeze (PRD #4574 M1): for an owner whose Codex source is a provider,
the creation transaction freezes that provider and revision onto the judge, with no vendor fallback and
no pin that keeps it a vendor judge (a source change between decision and freeze fails creation with
`ErrJudgePolicyChanged`). The claim carries only the provider binding and needs `codex_provider_judge_v1`
(claim, placement, wake, reap, demand, health). The worker resolves the server-sent Codex judge model
through the provider's map (exact key, else the required `default`; a map without `default` is an unusable
source, never `provider_model_unmapped`). A typed settlement seam on the Codex pass classifies terminals:
a gateway 429/529 fails the judge with `provider_gateway_limit` and no review, a revoked binding is
`credential_unavailable`, timeouts, aborts and unclassified errors fail with no review, and other
classified errors keep the scrubbed fallback review. The judged trace goes to the Codex gateway and any
redirect it issues. User docs:
[docs/judge.md](docs/judge.md#a-codex-judge-on-a-model-provider).

The Test probe is dialed from the api, ignores proxy variables, never follows a redirect and
admits private gateway ranges (refusing link-local, metadata, unspecified and, without the dev
flag, loopback addresses).

**Activated without the relay (owner decision 2026-11-19).** Workers advertise `claude_provider_v1` by
default, so a provider-bound run starts on a current worker; an older worker never claims one and
the run queues ("no worker that supports model providers is online"). The pinned Claude CLI follows
gateway redirects (the key can be re-sent to another path on the same host under both auth styles,
and the request body to any `Location` host), so the operator allowlist is the only control on where
provider traffic starts; the loopback relay (#4496) is parked. Worker-side, the bound key is redacted
(raw and encoded forms) from model, run, chat and forge-bound output, and an exact-key scan blocks
any forge upload (branch push, checkpoint packs, held publication) whose objects carry it. Ephemeral
provisioning counts a provider-bound run as demand and reaps an online ephemeral worker without the
capability. Design record, route split, inheritance rules and rollback hazards:
[adr/4320-custom-model-providers.md](adr/4320-custom-model-providers.md); user docs:
[docs/providers.md](docs/providers.md).

**Codex engine (PRD #4323).** The same core serves a second engine arm: a provider with engine
`codex` and protocol `openai_responses` (Bearer only), keyed by `openai_compatible_key` and selected
per engine in `users.codex_provider_id` (`uzi provider use`; clearing names `--engine`). Resolution,
freezing and the claim checks are engine-parameterized, not copied. A Codex provider claim is
**provider-only**: the key travels only in `claim.secrets.provider`, there is no `secrets.codex`
block (the decoder refuses both), no vendor release or refresh is called, and
`/codex/release` and `/codex/refresh` refuse the run. The worker advertises `codex_provider_v1`
with the Codex harness capabilities; the api admits the claim only to a worker with
`codex_provider_v1` + `codex_harness_v1` + `codex_runtime_v2`, so the api rolls before the workers.
The issue/task/prompt/self_improve lane, its in-run advice, summary and task-review passes, and
retries, resume and cold resume use the frozen binding (provider, revision, key `enablement_rev`);
`mr_rework` and follow-ups inherit it, CI-fix and handoff resolve the owner's current Codex source.
Interim refusals (`provider_lane_unsupported`): the Codex judge half is resolved
(#4574 M1: a Codex-source owner's judge runs on the provider; earlier skip rows are historical).
The site-list job half is resolved for Claude (#4322 M3: a provider job runs on the isolated lane only
through an operator-listed gateway host, see the isolated research lane section; hosted acceptance in
#4473 pending); a Codex job or chat still refuses.
Cross-check (#4574 M2, #4322 M2; hosted acceptance #4761 and #4473 pending): a plan or code checker
runs on the owner's selected, usable source for the checker's own engine (the Provider lane), Codex
or Claude alike. One `checkerLaneDecision` (`harness_resolver.go`) returns Refused, Vendor or Provider
from the checker engine and the owner's lane sources, under the shared secret-mutation lock (the
`CheckerLane` origin in `harness_overflow.go`); the lead's own provider-boundness is not an input, and
Refused is left only for an engine other than Claude or Codex. A Provider decision never resolves to
vendor, and a selected but unusable source refuses (`provider_source_unusable`; plan: human gate, code:
`checker_unavailable`). A checker with no source for its engine is Vendor whatever the lead or the other
engine's source: a Codex checker (CV/XV and CP/XV, #4762; the guard sees one provider side for CP/XV, host
compared only when both sides are provider-bound) and a Claude checker (XP/CV, a vendor Claude checker
beside a provider-bound Codex lead). XV/CP and XP/CP run the Claude checker on the owner's Claude source,
an organization-funded one included (it freezes the operator binding). A Codex checker can also
freeze an organization-funded Codex source, gated by `codex_provider_operator_v1` in addition to
its provider-checker capability. (AI-synced 2026-12-09, #4322 M2, #5028 M2)
A checker claim needs a custody of exactly one credential source of its own family and none of the other
(`singleFamilyCheckerCustody`): one Codex source (the vendor block or one Codex provider binding), or one
Claude source (the vendor Anthropic token or one Claude-engine provider binding) and no Codex credential. A
provider-bound checker (not a vendor one) also needs `codex_provider_checker_v1` (migration 00554) or
`claude_provider_checker_v1` (the `placement_claude_provider_checker_capability` migration; a worker
advertises it with its cross-check slots) with its engine's provider capability, at claim, placement, hibernation wake, both ephemeral reap predicates and the
code-stage child's guarded write; the checker's own run reads the generic provider-capable health reason once it has aged, while a plan-stage lead waiting on it reads "no eligible cross-check worker". Every provider-bound
checker claim takes the lead lock first, so a provider refusal on
a checker child, a revoked or rotated key or revision included, settles the check `checker_unavailable` and
never parks the child. At code-stage creation the
lead's worker must advertise the capability (the checker runs there), else the check fails fast; at the plan
stage the child waits up to its deadline, then the check is `timed_out` and the plan takes the human gate. A same-model guard (`cross_check_same_model.go`, identity functions
in `api/internal/providers`, pinned by a shared fixture) compares the lead's and checker's resolved model ids
(and gateway host when both are provider-bound) in claim assembly, reading the lead's reported
`run_lead_configs` row for the check's generation and phase; same model or unresolved evidence settles
`checker_unavailable`, and vendor/vendor pairs read nothing new. It covers both checker engines. A Codex
provider lead's identity is the model it reported sending (`model_map[slot].model`), accepted only if it
equals some entry's target in the frozen map (`ResolveReportedCodexTarget`; no key-or-default fallback), a Claude
provider lead keeps its request resolved through the map, and a vendor side with no model is unresolved, so
XP/CV with no Claude pin, lane or template model is always unavailable. A vendor alias is compared as
written (an accepted limit). A provider-bound check on either engine, at both stages, screens the key at the
worker's final sinks (`agent/src/provider-verdict-guard.ts`): a verdict, run messages, usage checkpoints
and log lines; a Claude provider checker requests no structured output and the Claude CLI's stdout is
scanned structurally before the SDK parses it; and a key whose shape the per-token checks cannot answer for
is refused before any request (`provider_key_shape`, checker unavailable). The ADR-2149 amendment records
the decisions. See [ADR-4320 D9](adr/4320-custom-model-providers.md#codex-engine-prd-4323-2026-11-23),
[ADR-2149](adr/2149-cross-check.md#amendment-2026-12-02--4322-m2-provider-bound-claude-checkers-and-key-sinks),
[Cross-check](docs/cross-check.md#checks-on-a-codex-model-provider) and
[on a Claude provider](docs/cross-check.md#checks-on-a-claude-model-provider). Jobs and chat stay Claude-only. The pinned runtime follows redirects and does not bound
model-response ingestion (accepted, owner decisions 2026-11-19 and 2026-11-22);
[ADR-4320, Codex engine](adr/4320-custom-model-providers.md#codex-engine-prd-4323-2026-11-23)
records the claim ordering and recovery model.

**Admin-shared definitions (PRD #4324).** An admin can publish a keyless Claude or Codex definition
(`owner_user_id IS NULL`, `credential_mode = 'per_user_key'`) from Admin → Shared providers; the
engine is chosen at creation and never changes. Every user sees it next to their own providers,
attaches their own sealed key and selects it as their Claude or Codex source; uzi's admin UI and API never show
a key (whoever operates the gateway receives it), and a Codex definition's admin-chosen URL receives every recipient's key (the accepted
redirect risk). Endpoint and auth style are fixed at creation (admin
edits change only the name and model map), keys and selections (Claude and, since #4633, Codex)
are pinned to the definition's scope by composite foreign keys to `model_providers (scope_owner_id, id)`,
Test results are kept per user, and delete is refused while anyone has it selected. With no usable
key a run is refused, never sent on the vendor credential.
Design record, lock orders and migration failure model:
[adr/4324-admin-shared-providers.md](adr/4324-admin-shared-providers.md).

**Organization-funded keys (PRDs #4540 and #5028).** An admin can create and Test a shared
`credential_mode = 'operator_key'` definition on either engine after acknowledging recipient trust.
One key is sealed with `UZI_SECRET_KEY` and bound to the provider id by AAD in
`model_provider_operator_keys`, with no reveal route. Admin Test uses the definition's engine
and refuses redirects. Codex uses OpenAI Responses with Bearer auth.

A granted user can select the definition as their source for its engine. Codex supports the usual
provider run lanes, judges, cross-checks and evals. Codex chat and jobs cannot use a provider.
Codex organization claims require `codex_provider_operator_v1` at claim, placement, health counts,
hibernation wake and reaping. The worker receives the ordinary Codex provider payload. Key mode,
custody id and key revision stay server-side. Hosted recipient access remains held under #4540 D31.
See [ADR-4324's #5028 M2 amendment](adr/4324-admin-shared-providers.md#amended-for-5028-m2-2026-12-09).

Access is explicit and default-deny via
`model_providers.operator_all_users` and named rows in `model_provider_grants`
(admin API `/api/admin/providers/{id}/grants`, `/all-users`, `/revoke-recipients`). Recipient readers
(`ListVisibleProviders`, `GetVisibleProviderForUse`, the select lock, `ListRunProviderNames` and the
engine-specific source selects) admit an operator definition only for a granted user, so an ungranted
caller gets the unknown-id 404; the key and user Test routes answer a granted caller 409
`provider_key_managed_by_organization`. A run freezes `model_provider_key_mode = 'operator_key'`
with the custody row id and `key_rev`; the claim paths dispatch on the frozen mode before any lookup, so
a personal-key and an organization-key binding never read each other's table, and nothing falls back to a
vendor credential. Identity (revision and custody row, by identity) and authority (the grant) are read
separately: the claim decides before the open (zero opens on a denial) and again after it, before
delivery, under the definition row `FOR SHARE NOWAIT` with plain grant and custody reads. The grant read
is **one statement** (`GetOperatorBindingGrant`; a missing grant is `provider_not_granted`). Revocation is therefore at the **next claim**; a delivered claim keeps its
authority. Those transactions begin READ COMMITTED explicitly, because a named-grant revoke locks the
definition row without updating it. Refusal is `provider_not_granted`; the selection-based paths
(preview, create, freeze) report it as `provider_source_unusable` with the cause `not_granted` (the previews
return it as `refusal_detail`; a create or freeze 409 carries the reason, with the cause named in its message).
Organization-funded evals on either engine (#4900, #5028 M3) freeze the operator binding for
candidates (selected source or explicit provider ID) and either reviewer role (explicit provider).
An ungranted caller gets the unknown-ID 404. The frozen binding is rechecked at Confirm and trial
and grade admission under the definition row `FOR SHARE` (blocking), at claim under
`FOR SHARE NOWAIT`, and again at grader input under `FOR SHARE NOWAIT`. A trial claim refused for
a provider cause, or a refused trial admission, fails the eval as `configuration_invalidated`.
A refused grade settles `reviewer_unavailable` before any model call.

Organization-funded Codex trial and grade claims require both `codex_provider_operator_v1` and
`codex_provider_operator_eval_v1` on top of the standard eval and provider capabilities. The claim
fence excludes numeric-only keys and keys with JSON structural characters (D38) from these claims.
Saving and admin Test remain available. Such a claim carries the optional
`organization_output_guard_required: true` bit. The worker installs the guard before using the
credential or producing claim output. The bit is omitted on other claims, including per-user evals.
The guard screens outbound payloads and worker logs for supported key forms. Marked trial output is
memory-only on the worker, with no disk spill or terminal replay. Any prefix committed by the API
survives a later refusal or transport failure. An unsettled trial still held by a worker fails
`wall_exceeded` at its current wall deadline (an owner extension moves it, #5142), or as
infrastructure failure `wall_extension_unapplied` when its worker refused a later extension, or
settles as infrastructure failure `worker_lost` if its worker goes stale or re-registers before the
wall.
See [ADR-4324's #5028 M3 amendment](adr/4324-admin-shared-providers.md#amended-for-5028-m3-2026-12-10),
[PRD #5028](prds/5028-codex-organization-funded-provider-keys.md) and
[the provider runbook](docs/providers.md#organization-key).

## Claude rate-limit visibility (PRD #53)

A background engine (`api/internal/usagepoller`, the same `Boot()` immediate
tick plus interval-ticker shape used elsewhere for a single-instance
background actor, e.g. the scheduler below) ticks on
`UZI_USAGE_POLL_INTERVAL` and, for each Anthropic token it can currently
open, asks Anthropic for that account's 5-hour/7-day
rate-limit windows — Anthropic's free usage endpoint first, falling back to
a 1-token header probe only when the endpoint refuses the credential — and
upserts one gauge row per **token** (`anthropic_rate_limits`, keyed on
`user_secret_id` since PRD #104, no history, D4). Per token rather than per
user because that is the unit Anthropic actually caps: two credentials are
two independent budgets, and one merged bar would describe neither.
Two read endpoints (`GET /api/me/rate-limits`, self-scoped; `GET
/api/admin/rate-limits`, every user) serve the same frozen DTO — an array of
per-token readings — and the SPA renders them as meters in three places: a
Settings card, a sidebar micro-meter, and an Admin → Rate limits table. See
[prds/done/53-rate-limits.md](prds/done/53-rate-limits.md) (especially its Design
Decisions) for the full rationale, including the vault-locked staleness
rule and the failure/backoff semantics; the gauges keep no history themselves,
but every accepted reading is also copied best effort, after the gauge write,
into raw five-minute `anthropic_usage_samples` / `codex_usage_samples` rows with
no default deletion (an opt-in, off-by-default `UZI_HISTORY_RETENTION` sweeper pass can expire them by age, #4695; PRD #4692,
[prds/done/4692-provider-usage-limit-history.md](prds/done/4692-provider-usage-limit-history.md),
[docs/provider-usage-history.md](docs/provider-usage-history.md)); user-facing behavior is in
[docs/rate-limits.md](docs/rate-limits.md).

## Codex account rate-limit visibility (PRD #1209)

A sibling background engine (`api/internal/codexusagepoller`) does the same
job for a linked Codex **subscription** account, entirely idle (no worker,
run, or model call): it opens the account's committed login through the same
mode/epoch-aware opening path above, reads its rate-limit buckets from the fixed
Codex usage host (redirects refused, response body size-bounded), and
upserts one JSONB snapshot per **canonical account**
(`codex_account_rate_limits`, keyed `(user_id, provider_account_id)` against
`codex_provider_account`'s owner-scoped composite FK — PRD #1147/#1171 — so
duplicate saved aliases of one account share a single budget). It reaches
#1171's run-authorized refresh core through a dedicated, owner-scoped
internal principal (`api/internal/workersvc/codexusage.go`,
`CollectCodexAccountUsage`) rather than the worker-facing wrapper, so worker
authorization is untouched and the raw access token never leaves that
package. Two owner/admin reads (`GET /api/me/codex-rate-limits`, `GET
/api/admin/codex-rate-limits`) serve the frozen `CodexAccountRateLimitDTO`,
and the SPA, `uzi rate-limits`/`uzi admin rate-limits --provider codex` and
the TUI render it everywhere the Claude meters already appear. See
[adr/1209-codex-account-meters.md](adr/1209-codex-account-meters.md) for the
durable design decisions and
[docs/rate-limits.md](docs/rate-limits.md#codex-account-limits) for
user-facing behavior. For users who opt in (`codex_account_mode = auto`), these
readings also pick the Codex account at run creation only, never afterwards; see
the [ADR-1106 amendment](adr/1106-codex-harness.md#amendment-codex-account-auto-selection-at-run-creation-3719-2026-10-31);
the default order is the soonest weekly reset, see
[ADR-3844](adr/3844-reset-first-pool-order.md).
The same objective picks the harness at creation for a user whose default
harness is unset (**Default · automatic**) when both harnesses are usable: the
side whose weekly allowance resets soonest wins, decided once under the shared
secret-mutation lock and frozen with the run, with Claude as the fallback when
either side's usage is unknown. The opt-in harness overflow then applies only to
an explicit default; see
[ADR-3845](adr/3845-limit-aware-automatic-harness.md).

A separate survivor path can retry an original non-rejection refresh error once
when its durable receipt authorizes reuse. Admission consumes the retry under
user secret mutation/account/intent locks with a fresh database clock and an
enabled linked alias; local vault/login failures defer without consumption.
Recovered material stays quarantined until identity-verified promotion. The
survivor and account-action display share an 832.14-second in-flight policy bound;
owner restore advances the generation and fences stale installs. Mixed API
versions are unsupported for receipt-aware resolution/display. See
[ADR-3523](adr/3523-codex-refresh-provider-error-reuse.md) for the fixed 30-minute
eligibility window, terminal fences, provider-overlap risk and evidence limits.

## Agent runtime: workers, runs, live view

uzi's third surface is the one that acts: a per-user worker container claims
queued work, drives a Claude Agent SDK session against a cloned repo, and opens
an MR — never touching `main`. This adds one optional service (`agent`, above)
and a third trust boundary: `api` now also accepts *inbound* calls from each
user's worker (the reverse of the forge boundary, where `api` calls *out*).
Full design rationale lives in the PRD (`prds/done/4-agent-runtime-workers.md`,
especially its Decision Log); this section is the map. See
[docs/run-cost.md](docs/run-cost.md) for why a run on this runtime costs less
than the same task worked by a local Claude Code agent-team session, and
whether the cheaper run is as good.
The lead agent's requested and runtime-reported model and effort are recorded
per claim attempt and phase, worker-attested and display-only; see
[PRD #3244](prds/3244-lead-config-per-claim.md).

```
browser ──WS+REST──▶ web (nginx) ──▶ api (Go)  ◀──HTTP (compose) / HTTPS (k8s), poll/claim/report── agent (worker, per user)
                                       │  ▲                                        │
                                       ▼  │ decrypted per-run secrets              ▼
                                      db  └── forge: issues, MRs             repo clone + worktrees
```

### Server/worker trust boundary

The worker never receives inbound network connections (its only inbound endpoint is a
worker-local `0600` Unix socket for operator exec, not network-reachable); every call is worker → `api`
(`POST/GET /api/worker/*`), authenticated by a Bearer join token whose sha256
the server looks up (`mw.RequireWorker`) — never a session cookie, so there is
no CSRF step on this path. The token is shown once, at issuance (Settings →
Workers), and only its hash is ever stored.

**TLS on this hop is deferred on compose and MET on Kubernetes** (PRD #58 M4).
The join token gives *authentication* on both; transport encryption depends on
where the worker runs:

- **Compose**: still plain HTTP, and still fine for the reason it always was —
  the worker is another container on the same private network. It becomes a real
  gap the moment a worker runs off-network (a laptop, a remote VM) with
  `UZI_API_URL` pointed at a public `api` over plain HTTP. Flagged here so it is
  never silently assumed solved by "outbound-only".
- **Kubernetes**: closed. The `api` gains an **optional second listener in-process**
  (`API_TLS_CERT`/`API_TLS_KEY`, default `:8443`), and hosted workers plus the
  worker controller dial it over `https://`, verifying a cert-manager-issued CA
  that they pin *exclusively*. It is a direct-dial listener, **not** a
  TLS-terminating ingress in front of `api`: workers dial `api` directly, so an
  ingress was never in their path. The plain listener stays for `web`'s nginx and
  the kubelet probes, on a separate port on purpose: a NetworkPolicy admits the
  worker namespace to the TLS one and nothing else.

Two properties of that listener that are easy to get backwards, both enforced in
code rather than intended: it serves **only** `/api/worker/*` + `/api/controller/*`
(not the full router), and it **strips `X-Forwarded-For`** — on a cluster
`TRUSTED_PROXIES` is the pod CIDR, so a worker pod is a trusted proxy by
construction and could otherwise forge its own rate-limit key. See
[docs/configuration.md](docs/configuration.md) §The optional TLS listener.

`api` remains the **sole holder of the encryption keys** (`UZI_SECRET_KEY`, see
above) throughout: it decrypts a user's Anthropic token and forge bot PAT and
hands both to the worker **only inside a run's claim response**
(`POST /api/worker/runs/claim`) — never persisted server-side in plaintext,
never logged (the same redaction discipline as the forge integration). *Which*
Anthropic credential is resolved is a **per-claim** decision across four lanes,
of which `workersvc.claimSecretID` decides two: a `self_improve` run follows
the owner's judge-lane binding, and any other run-lane claim follows the
claiming worker's **bind mode**. The other two never reach it — a judge run
forks to `assembleJudgeClaim` *before* `claimSecretID`, and the chat lane calls
the opener directly with no override, so it always resolves the owner's
default. Since PRD #1140 the judge lane and `self_improve` both follow the
owner's judge **bind mode** — `default` / `pinned` / `auto`, three-valued like
a worker's — and an `auto` judge run resolves through the very same
`autoChoice` ranker the run lane uses (`judgeChoice`, `judge.go`). The one
deliberate asymmetry: on a genuinely empty pool the judge lane spends the
owner's default token (recorded `pool_empty`) rather than holding in
`pool_wait` as the run lane does, because a held retrospective carries no
issue, no branch and nobody's attention, and would silently pile up. Because
the token rides the claim rather than the worker, re-pointing a worker is
complete server-side — no restart, no re-minted join token. Since PRD #1247
`claimSecretID` also consults, ahead of the worker's own bind mode, a
per-run (or per-schedule) credential override that, for Claude, the owner can set or change at
any time — queued, parked, at the plan gate, or mid-run. A mid-run switch
reuses the same custody `runs.claim_generation` (below) as its fence. On a
worker that negotiated `credential_switch_in_place_v1` (against an api serving
`credential_switch_apply_v1`) it is applied **in place** (issue #4201): once
the worker has proven its own processes quiescent, it asks the fenced,
idempotent `POST /api/worker/runs/{id}/credential-switch/apply` route, which in
one transaction journals a child epoch (`run_credential_switch_epochs`),
withdraws the switch stamp and appends the `credential_switch` feed message,
and returns the token only after COMMIT. The worker, claim generation and
working directory stay the same and the SDK restarts on the new token,
resuming the same session (if the CLI cannot find its saved transcript, for
example because the switch landed before it was written, one fresh session in the
same directory, with a notice, only when its prompt can be rebuilt: the session
was born in this execution, the owner follow-up history was read and is empty,
no other owner or worker text was delivered earlier (only the same text riding
the refused turn again is allowed; see `docs/worker-model.md` for the
exceptions), and no interrupted-work note reached an earlier turn or is missing
from the refused turn; on a planning-model run the fresh session first passes the planning
settings check. Otherwise the original failure or the planning-model hold, with
no fresh query). A legacy Claude worker without the capability still crosses an actual claim
boundary: it releases the claim (`claim_released_at` fence) and the next claim
delivers the token. Where quiescence cannot be proven the run is held `paused`
for the owner (`credential_switch_settling`, then `credential_switch_unsettled`)
instead; an apply whose outcome the worker cannot prove becomes a plain owner
pause (`credential_switch_uncertain`; the worker posts that feed line itself
through its own message stream, not the server). See
[adr/1247-per-run-token-selection.md](adr/1247-per-run-token-selection.md) and
[adr/4201-in-place-credential-switch.md](adr/4201-in-place-credential-switch.md).
Codex uses its separate owner-authorized fenced live-switch path: running or
worker-held awaiting states only; claimed returns 409, queued and every park
return 422. It changes the committed binding without a release/reclaim fallback;
cross-account thread resume is attempted and remains unproven with real accounts.

Since PRD #111 the bind mode is three-valued — `default`, `pinned` or `auto`
— and `auto` ranks the owner's opted-in tokens, by default the soonest weekly
reset among those with enough headroom (`UZI_AUTOSELECT_ORDER=reset_first`; the
previous most-headroom order is `headroom_first`; under `reset_first`, for
picks above the headroom floor, the in-flight penalty only breaks
exact weekly-reset ties, so a burst can
concentrate on one token just above the floor, see
[ADR-3844](adr/3844-reset-first-pool-order.md)), in `api/internal/autoselect`,
fed by the same gauge the meters render. The
ranker is **pure**: the store query ends at `[]autoselect.Candidate` and
everything after it is arithmetic over already-fetched rows with an injected
clock, which is what keeps the ranking testable without a database. It sits
*behind* `claimSecretID` rather than beside it, so **the ranker runs in exactly
one place**: `assembleClaim` never ranks and `openAnthropic` never learns of it
at all — PRD #104's R4 is that three copies of credential resolution drift and
a wrong fallback spends the wrong account silently.

Since PRD #754 there is one absolute invariant on top of that: **an `auto`
worker never spends a token whose `auto_eligible = false`** — the owner's
default, when it isn't itself pooled, is never a fallback on this lane.
Liveness comes from a precedence ladder that stays inside the pool. If the
selector can pick a usable pooled token, it does (unchanged). If nothing is
rankable but the pool isn't empty, `autoChoice` floors onto the **best pooled
token anyway** — stale or below-threshold, recorded `pool_stale` — rather
than fail or reach for the non-pooled default. `assembleClaim` *does* know
the choice came from the selector, because D14's retry lives where the open
happens: when a selector-named credential will not decrypt, it re-resolves
once by flooring onto **another pooled token** (`reason = open_failed`),
never onto the default. Only when the pool is genuinely **empty** does the
run give up spending anything: it holds in a non-locking `pool_wait` status —
excluded from the partial unique index that caps one non-terminal run per
issue (below), so a held run never pins the issue — and resumes on its own
the moment the owner opts a token into the pool, or on demand via `uzi run
resume-now` / the run view's "Resume now" control.

Every claim now also **records the credential it spent** on the run
(`runs.anthropic_secret_id` + a `anthropic_secret_label` snapshot + the mode
that chose it), written after a successful open so the recorded id is
provably the opened one. The label is snapshotted rather than joined because
the composite FK nulls the id when a token is deleted — the run still names
the account it billed afterwards. That record is the attribution join
`run_usage` (PRD #40) could never make; see
`prds/done/111-auto-select-anthropic-token.md` for the ranking's rationale.

### Plan cross-check

An owner opts in through the cookie-only Run defaults setting; eligible new
auto-approved `issue`, `prompt`, `self_improve`, `ci_fix` and `mr_rework` runs
snapshot the requirement inside their INSERT. Seeded plans and gateless kinds
are excluded. Required leads and `cross_check` children need a worker with
`cross_check_v1`; the queued health reason exposes a missing capability.

A Claude or Codex lead submits bounded, normalized candidates in explicit rounds with
an immutable base commit and scanned planning diff. The first candidate
snapshots automatic-round enablement and `PLAN_CROSS_CHECK_MAX_REVISIONS`
(default 4, range 0–4, at most five checked candidates by default); later rounds
copy that snapshot. Explicit settings remain authoritative; configuration changes
affect new checks only. The server counts at
most limit + 1 candidates globally across generations, including supersession.
Automatic leads and later-round children require `cross_check_rounds_v1`;
claimability/provisioning enforce the durable protocol capability independently
of the runtime kill switch. Older workers snapshot disabled/0 and park REVISE;
capable zero-budget workers park with `revisions exhausted`. The API stores
`cross_checks` and a report-only child of the opposite family atomically through
existing credential resolution (Codex for a Claude lead, Claude for a Codex
lead; a guarded write refuses a same-family child, and a Claude child needs
`cross_check_codex_lead_v1`). The lead retains its own credential, the child
only its own family's (single-family custody: a Claude child holds the
Anthropic token and no Codex credential, a Codex child the reverse) and usage
attribution. The child has its own checkout, dedicated cross-check slot
(or a legacy plan-stage run slot during a mixed-image roll) and expedite
priority; it publishes no branch/MR. The lead retains its slot while
waiting, with pending wait excluded from its wall budget and banked on
settlement. Each candidate's fresh server verdict deadline includes queue time.

Submit locks the current owning lead and claim generation. An omitted round
means legacy round 1; an exact identity/digest retry recovers the immutable
attempt even after decision. A different candidate at that identity refuses;
identical text for a new round still requires an explicit new round. The
latest GET is narrowly worker-authorized, side-effect-free metadata and a
next-round recommendation: no candidate, findings, approval grant or writes.

`SetRunAutopilotPlan` binds the latest opposite-harness APPROVE to the current
claim generation, server-computed digest and matching approval-bearing
fields. Adjacent running/progress/completion guards prevent an unchecked
plan from being stored or completed through those paths. The worker must obey
a refusal; server guards cannot prevent arbitrary execution by a worker that
ignores them. Stale child verdicts and plan writes cannot use an earlier
round or generation. Eligible REVISE returns to the lead automatically:
validated usage/preparation/reconciliation releases the actual reservation,
then the checked-state barrier is released and awaited before revision. The
worker returns `{kind: "revise", feedback, automatic: true}` without `inputId`,
not an `awaiting_approval` report or `releaseAppliedGate` human presentation.
The SDK and stub executors keep automatic-round feed identity separate from
human counters; human input cannot forge automatic provenance. A stage-neutral
prompt builder nonce-fences checker advice and prior-plan context separately,
requires verification against code/issue/uzi rules and declining conflicts,
and preserves the separate human-revision builder. The shared static scratch
placement fact and actual-effect review cover inherited child processes;
permitted scratch relocation alone is not a validation bypass or proof of
harmlessness. Complete automatic revisions include `Cross-check dispositions`
for every immediately preceding delivered item, with addressed location/method
or declined rationale and inspectable evidence. The checker considers supported
declines, but receives no separate prior findings and cannot establish disposition
completeness. Round 2+ missing/incomplete defect dispositions identifiable from
the supplied input mean REVISE, never BLOCK solely for omission. Missing or
declined prior coverage dispositions alone never justify REVISE or BLOCK; a supported decline cannot waive a
mandatory defect requirement.
Uninspectable instruction claims remain explicitly unverified and cannot alone
establish an exception to inspectable requirements; precedence is unchanged.
This prompt contract adds no parser, fields, transport, history or authority:
dispositions are untrusted content within the exact candidate digest. See
[Cross-check](docs/cross-check.md#automatic-plan-revision-contract) and the dated
[#3091 amendment](adr/2149-cross-check.md#default-and-plan-prompt-amendment-2026-10-17-3091).
Exhaustion, BLOCK, timeout and other failures normally keep their fallbacks.
An eligible auto-approved scheduled prompt with frozen `issues` output may use
the exact exhausted REVISE candidate without approval. The API binds the grant
to the claim and candidate, fences checkpoint admission, and persists the
proceeded decision when the plan is stored. Reclaims require a capable worker.
Public filing requires a positively empty diff and readable final findings
without errors. The API uses a fixed public notice and otherwise retains the
proposal privately for the run owner. A Codex lead consumes automatic
rounds without spending its human revision budget and implements from the
acknowledged canonical checked plan, which remains authoritative. Both lead
families also receive approving findings as described below. Its submit
requires its worker to advertise
`cross_check_codex_lead_v1` and the api must send the claim field
`plan_cross_check_codex_lead`, otherwise it keeps the older
`codex_lead_unsupported` park to a human gate.

The shared checker brief asks both families to enumerate requirements from the
issue snapshot and linked repository PRDs with existing tools, deadlines and
read/search limits; plan-stage claims carry the lead's creation-time issue-comment snapshot as fenced untrusted data (absent, shown as `not supplied`, when there is no snapshot, the API is older, the checker is isolated, or it would exceed the envelope limit) and URLs are not fetched.
Omitted/partly covered requirements use warning `Requirement gap:`; hosted,
live or maintainer-only verification uses info `Coverage uncertainty:`.
Every coverage item uses one of these prefixes; defects never use either.
Missing/external/unreadable/oversized sources get a summary uncertainty note,
never a covered claim. No defect found does not establish coverage. Omitted
stated safety, security or data-integrity constraints remain error defects,
without coverage prefixes, requiring REVISE under existing defect rules,
except for a self-improvement lead: its plan claim carries the server-set
`lead_kind` (outside the candidate digest, attached only when it fits), and
the brief judges `issue_body` coverage against the plan's chosen candidate,
or its one justified unlisted improvement (#5255), only, so an unchosen candidate's omission, its constraint wording included, is
not a defect, while violating an applicable safety, security or
data-integrity constraint in code the plan touches, or omitting its required
safeguard, stays an error requiring REVISE
(see [Cross-check](docs/cross-check.md#self-improvement-candidate-lists)).
Coverage alone never justifies REVISE or BLOCK. A finding confined to
explicitly optional advice about a diagnostic for a future run is at most a
warning and cannot by itself justify REVISE or BLOCK, unless the plan relies
on it to meet a requirement, treats it as verification or claims it was
performed; security, data-integrity, credential, isolation and explicit owner
or repository constraint findings keep their grading (#5282).
Missing command-level detail is at most a warning when the plan identifies the
required check, the code under test and the outcome that distinguishes red from
green, and no runnable shell recipe is required for a sound check; existing
grading applies when the plan can credit an unrelated failure, test the wrong
code, skip a required check or violate an applicable constraint (#5313).
Defects take priority within the 20-item cap; spare slots hold coverage, with
overflow summarized literally as `N coverage notes omitted`. Coverage and its
count do not displace defects.

Each new plan round also stores one immutable, bounded snapshot of the run
owner's own answers and revise feedback in the child table
`cross_check_owner_steering`, written with the round row and delivered
identically on every claim (header `X-Uzi-Owner-Steering: v1`). Only such
plan-stage children require `cross_check_owner_steering_v1`; see the
[#3841 amendment](adr/2149-cross-check.md#amendment-2026-11-03--3841-owner-steering-in-plan-checker-input).

The worker passes every approving item (including noncoverage warning/info)
and the complete bounded summary, including summary-only findings, to both
executors' implementation prompts through the shared nonce fence. Absent/null
findings or empty summary plus empty items preserve prompt bytes. This is
untrusted, non-gating advice: verify against code, issue and uzi rules, decline
conflicts with reasons, and retain permissions and constraints. The canonical
plan remains authoritative; omitted requirements may be implemented only
within issue scope and must be disclosed in the PR description. Code
cross-check reviews the implementation when enabled; scope, permissions and
canonical authority apply independently. No extra gate, re-plan or round is
introduced. Advice is worker-local and lost on reclaim; the dormant semantic
human-gate path drops it when it drops the checker approval. Old lead workers
discard approving findings; old checkers supply no new coverage account, and
new leads render the findings received. These instruction contracts do not
prove model convergence. Advice delivery introduces no wire/API/schema,
capability or persistence change; code-stage revision prompt bytes remain unchanged. See
[PRD #3168](prds/3168-plan-cross-check-coverage.md) and the
[2026-10-23 amendment](adr/2149-cross-check.md#advisory-plan-coverage-amendment-2026-10-23-3334--3168-m1)
for rationale and validation boundaries.

Recovery follows the 2026-10-07 preserve-decided-fallback decision in
[PRD #2150 D8](prds/done/2150-plan-cross-check-auto-revise.md#decision-log).
Without an established human gate or durably approved plan, fresh rounds are
limited to pending attempts interrupted strictly before deadline (including
lifecycle-settled failed/superseded with that proven origin), decided REVISE,
and `approved_not_stored`, within the same candidate budget. The first
custody-invalidating transition supplies the authoritative clock: database
transaction time for direct writers, that transition's server-provided `now`
for frozen writers. Persisted `interrupted_at`/decision evidence prevents a
later sweep from granting permission. Equality/ambiguous legacy evidence
fails closed to timeout. Non-revisable decided outcomes keep their own reason
even at budget exhaustion; otherwise eligible exhaustion parks as exhausted.

Irrecoverable preparation receipts fail with
`plan cross-check: preparation receipts irrecoverably lost`; unrecoverable
human presentation ACKs fail with
`plan cross-check: human-presentation ACK unrecoverable`. After three
preparation attempts and an acknowledged forced human gate, unresolved ACKs
fail with `plan cross-check: preparation ACKs unrecoverable`. These paths do
not enter `recovery_wait`, retry indefinitely or fabricate receipts/approval.
D16 keeps the established human presentation/revision in execution-local
context: status proof cannot mint or adopt a gate. Human revisions use the
existing gate path; original checker findings remain historical evidence.

The Claude checker (for a Codex lead) is confined in layers: the SDK `tools`
list is `Read`, `Grep` and `Glob` only, with every other tool disallowed and
`settingSources` empty. When the check requests structured output, the SDK's
end-turn `StructuredOutput` carrier (final verdict only, no file access) is
additionally admitted by exact name in the tool gate, the init check and the
Code tool budget (issue #4038); a provider-bound Claude checker requests no
structured output, so the carrier is absent from all three and its verdict is the
raw result text, screened before any validator (PRD #4322 D34). Its
environment is isolated and holds only its one credential, the
Anthropic token or the Claude provider key; it runs as the runner uid through `spawnDetached`; one path
guard allows reads only inside the checkout plus its own SDK spill files under
its home; and a Glob/Grep pattern guard denies absolute, home-relative and
`..` patterns (defense in depth; the runner uid is the boundary). An init
latch that cannot confirm the confinement fails the check
`confinement_failed`. A claim for a Claude child takes the lead lock before the
child lock; an unavailable or disabled Claude credential or an empty automatic
pool settles `checker_unavailable` (child failure
`plan cross-check: checker unavailable`, human gate, no credential delivered)
instead of waiting in `pool_wait`; a locked vault stays transient. The Codex
checker exposes Read and bounded Search, without shell/patch/delegation,
and disables automatic repository instruction loading. Both fileop and direct
provider access use required read-only checkout confinement. Explicit private
home/Codex/sessions/XDG/tmp grants remain writable; broad shared access and
escaping sibling/symlink reads are denied. This does not prove network
isolation. Web and CLI show bounded findings and recorded child metadata,
with current gate reason separate from historical candidate evidence; Slack
shows the reason without findings. See [ADR-2149](adr/2149-cross-check.md) for
confinement/proof limits and [PRD #2149](prds/done/2149-plan-cross-check.md) for
rationale, validation provenance and its closed hosted acceptance (#2152). The Codex-lead
direction is [PRD #2460](prds/done/2460-codex-lead-plan-cross-check.md) and the
[ADR-2149 addendum](adr/2149-cross-check.md#2460-addendum-codex-lead-claude-checker). Automatic rounds extend the original #2149
scope through [PRD #2150](prds/done/2150-plan-cross-check-auto-revise.md) and
[ADR-2149's dated extension](adr/2149-cross-check.md#automatic-rounds-extension-2026-10-07-2150);
local round/recovery proofs do not establish hosted authenticated model acceptance.

**Checked before the human gate (PRD #3708).** A run that is not auto-approved
snapshots a second mode at INSERT, `runs.plan_cross_check_gated` (owner consent,
non-seeded, kinds `issue`, `prompt` and `ci_fix`, no isolated lane); it is
mutually exclusive with the required mode (CHECK `runs_plan_cross_check_mode_check`,
migrations 00394/00395). It reuses the checked-plan machinery (`cross_checks`
rows, rounds, budget, deadlines, lane, wait banking), but every checker outcome,
APPROVE included, presents the ordinary human gate: the agent's gated path
returns `gated_pass`, never an approval grant. Approval authority stays with the
bound human-approval arms of `SetRunRunning`, widened from required to required
or gated; `SetRunAutopilotPlan` refuses a gated run; and the trigger
`enforce_gated_plan_approval` refuses `awaiting_approval` to `running` without a
current bound approve input; that edge holds under any api binary, while the
`claimed` to `running` reclaim path under an older api is closed by the rollback
drain, not the trigger. `SetRunAwaitingApproval`
binds a "passed" verdict to the candidate digest and derives `interrupted` on a
mismatch. The capability `cross_check_gated_v1` gates the mode: a gated claim
carries `plan_cross_check_gated` only for a worker advertising it, and the
server itself records `worker_unsupported` for one that does not (an old worker
cannot report a new outcome). Rounds are served to clients with the lead's
response taken from the next candidate's "Cross-check dispositions" section
(`ExtractCrossCheckDispositions`, 8 KiB), never inferred as resolved. Rollback
needs the drain guard in `scripts/gated-cross-check-drain-check.sql`, repeated in
both migrations' Down. See [Cross-check](docs/cross-check.md#checked-before-your-review),
[PRD #3708](prds/3708-gated-plan-cross-check.md) and the
[ADR-2149 amendment](adr/2149-cross-check.md#amendment-2026-10-31-3708).

Plan checker pins live in `user_cross_check_pins`, keyed by owner, stage and
family. Model and effort resolve independently from a claim-time statement
snapshot; delivery and recording reuse that snapshot, including independent
`pin` / `worker default` provenance. Legacy sources stay nullable/unknown
and historical records are not recomputed after settings edits. Each new
round resolves pins from its own claim-time settings. The settings
DTO also exposes read-only `worker_default_model` counterfactual metadata
using the existing allocated lead/orchestrator selection in native SQL name
order when the Claude worker model is unset; a null first-template model
then means SDK/account default. Codex without a saved worker model falls
back to `gpt-6.2-sol`.

A non-null model or effort pin in the Codex cell requires
`cross_check_pins_v1`; unpinned checks still accept older
`cross_check_v1` workers for round 1; later rounds additionally require
`cross_check_rounds_v1`. A custom resolved model separately requires
`codex_custom_model_v1`, including a custom worker default. Placement
mirrors enforce these requirements; both checks repeat in claim preflight
before credential delivery, requeuing a capability race. Local syntax/family
and effort validation also precedes delivery. Pins are hard: no model
substitution, effort clamp or default retry.

The API does not determine account model availability. Recognized
authenticated pinned-model rejection at checker startup settles
`checker_unavailable`, fails the child with
`plan cross-check: checker unavailable` and forces the lead's human gate.
Other startup failures retain #2149 handling, including model errors with
worker defaults or effort-only pins. Both pin cells are active; the Claude cell
applies to the Claude checker of a Codex lead. At Default, both checker stages
follow the checker family's model lane, then the first delivered lead's pin for
that family, then the Claude SDK default or Codex's `gpt-6.2-sol`. Template
fallbacks retain `worker default` model provenance. Checker effort stays
independent: an explicit effort pin wins, otherwise `high` with
`cross-check default` provenance. A pinned Claude model rejected by the SDK
(`model_not_found`) is checker unavailable.
See [PRD #2151](prds/done/2151-cross-check-model-pins.md) for the account-check
decision and validation limits, and
[configuration](docs/configuration.md#plan-cross-check-model-and-effort-pins)
for the settings contract. Code cross-check (#2170) is a separate advisory
stage, described under [Code cross-check](#code-cross-check).

PRD #2169 adds a third worker claim pool beside run and chat:
`POST /api/worker/runs/claim?lane=cross_check`, bounded by
`WORKER_CROSS_CHECK_SLOTS` (default 1, range 0–16). New agent registration always sends
`max_cross_check_slots`, including zero; only a positive setting advertises
`cross_check_lane_v1` and starts polling. Legacy fallback requires both a
NULL cap and absence of that capability. Explicit zero or incomplete
lane-aware negotiation cannot fall back.

The shared `ClaimRun` transaction locks and re-reads the worker in a separate
statement before selecting a child under READ COMMITTED; a lock inside the
selection statement would leave its occupancy snapshot stale after a wait.
The lane retains run claim-generation, credential, custody, snapshot and
overflow fences through the existing claim/finish paths. The shared
`fn_cross_check_child_eligible` predicate serves claim, health and
provisioning; other claim guards remain at their callers.

A generation-zero child is pinned through `worker_id` to the lead's worker,
ordered own-first, with same-user fallback after `WORKER_AFFINITY_GRACE`
(default 2m). A cordoned worker admits its pinned child; maintenance fencing
and quarantine still apply. Ephemeral workers admit their bound parent's
child or their own provisioned child, preserve the parent lease binding even
on legacy fallback, and cannot lease, tear down or reap while a child is active.
An eligible own lane with space suppresses an extra pod; full or unsupported
capacity keeps existing provisioning caps and saturation policy.

Migration 00313 records occupancy in `runs.cross_check_lane` and its
claim-generation history in `cross_check_lane_generation`. Queuing clears
the bool, including older API writes; same-generation recovery restores lane
accounting independently of later advertisements, while a new generation
replaces history. Run load excludes dedicated occupancy; legacy children
still count as runs. A valid advertised lane allowance extends the live
snapshot budget of run cap + 2; the absolute entry ceiling remains.

Owner/admin worker DTOs expose `active_cross_checks` and
`max_cross_check_slots` separately. Web capacity can show `1/1 runs` and
`1/1 cross-checks`; CLI lists use `RUN SLOTS` and `CROSS-CHECKS`. Draining
counts the checker pool, and existing active checks stay visible if the cap
becomes unknown or disabled. Fleet run-slot totals retain their run-lane
meaning; children remain hidden in the Runs list.

Hosted configuration relays `workers.crossCheckSlots` →
`UZI_WORKER_CROSS_CHECK_SLOTS` → `RenderConfig` →
`WORKER_CROSS_CHECK_SLOTS`, preserving zero. Slot changes alter the spec hash
and roll workers without increasing preset memory. Lead/checker memory is
shared; default-one headroom and hosted acceptance remain unmeasured/pending.
Checkout confinement does not prove network isolation or remove same-uid
process residuals; the hosted uid split depends on the configured profile.
See [ADR-2169](adr/2169-cross-check-lane.md) for the additional history
column, rollback and proof limits, and [PRD #2169](prds/2169-cross-check-lane.md)
for decisions and the pending acceptance checklist.

### Code cross-check

PRD #2170 adds an opt-in, advisory check of the lead's committed code by the
other model family before publication (see
[PRD #2170](prds/done/2170-code-cross-check.md) for decisions and
[docs/cross-check.md](docs/cross-check.md#code-cross-check) for the user view).
It never blocks publication. It shares the `cross_checks` table
(`stage = 'code'`, one attempt per lead) and the dedicated lane of #2169, but
has its own consent (`users.code_cross_check_enabled`, set by
`PUT /api/me/cross-check`), snapshotted onto each eligible run as
`runs.code_cross_check_required` at creation (`runkind.CodeCrossCheckable`).

When the lead finishes, the worker pins its committed head under a local-only
ref `refs/uzi-cross-check/<lead-run-id>` in its bare repository; the ref is
never pushed. The api records the check (head, base, frozen guidance and
instruction digests) and creates a read-only checker child on the opposite
family. The child is claimable only by the lead's own worker, which must
advertise `cross_check_code_v1` and `cross_check_lane_v1`
(`fn_cross_check_child_eligible`); there is no worker fallback. The wait is
credited back to the lead's wall budget, and `CODE_CROSS_CHECK_TIMEOUT` bounds
the checker. A reclaim or requeue of the lead marks the attempt interrupted
and it is not re-checked.

With findings, the lead gets one repair turn and reports a disposition per
finding through `report_cross_check_dispositions` (worker-authenticated,
write-once). When every finding is a minor `Coverage uncertainty:` verification
caveat, or no implementation iteration is left, no repair turn runs and
the worker finalizes with an empty batch, so each finding is recorded as
not reported (`CodeCrossCheckGate.done` in
`agent/src/code-cross-check-gate.ts`). The worker renders the outcome into the MR description's "Code
cross-check" section (`renderCodeCrossCheck` in `agent/src/pr-description.ts`);
the run page and `uzi run get` read the same stored summary.

Trust boundaries: owner guidance (per repository, `PATCH /api/repos/{id}`,
cookie-only, at most 8 KiB) is appended to the checker's trusted brief after
the locked base brief, so it can add checks but not remove required ones or
change the output format or read-only rules. Repository instructions are a
separate consent (`repos.cross_check_repo_instructions_enabled`): the worker
freshly fetches the configured default-branch tip and freezes it once as
`repo_instructions_commit` when the check starts, after fresh lead quiescence
within the held worker boundary and before the durable local pin. The previously captured default-branch
commit remains the merge-base diff input. Consent on reads root `CLAUDE.md`
at the instruction pin with the existing 64 KiB, 8-hop, repository-root,
`.git/`, regular-blob, import-stripping and advisory-fencing protections;
consent off pins without reading. A consent retry keeps the same pin; existing
checks reuse frozen inputs. Guidance and instruction text are frozen into the check row,
with digests the worker verifies on claim; a present pin binds candidate
identity even with consent off. Legacy NULL provenance is not backfilled.
See [Code cross-check instructions](docs/cross-check.md#owner-guidance-and-repository-instructions)
and [ADR-246](adr/0246-trusted-repo-instructions.md) for details.

The local snapshot ref is deleted once the checker has settled. A boot sweep
deletes leftovers only on positive server evidence matching the lead id and,
when a check row exists, its claim generation and head, and only when the lead is finished or not held by that
worker (for a lead with no check row, additionally only when the ref was never
read), and keeps the ref on any doubt. Roll out the api and migrations 00324 to 00327 and 00329 before upgraded workers
that advertise `cross_check_code_v1`. Roll back workers before the api, retaining
00329's column, stored pins and digests; its Down destructively removes provenance.
See [rollout details](docs/cross-check.md#rolling-out-code-cross-check).

### Run lifecycle

One `runs` row is the unit of work; an issue can accumulate several over its
life (a DB partial unique index enforces at most one non-terminal run per
issue). A row enters `queued` from one of three origins: the manual **Start
run** button (`IssueView.tsx` → `POST /api/repos/{id}/runs`); **autopilot**
(PRD #19), event-driven off a forge label; and the **scheduler** (PRD #241),
time-driven. `api/internal/schedsvc`'s engine is a single-instance background
actor (a wake ticker over the durable `run_schedules.next_fire_at` due-gate,
`FOR UPDATE SKIP LOCKED` claim, a `Boot()` immediate tick so a fire missed
across a restart happens on the next wake rather than backfilling the missed
cadences). A due issue schedule uses `workersvc.CreateScheduledRun` or
`CreateScheduledAutopilotRun`. These share the underlying create body with
manual `CreateRun` and the poller's `CreateAutopilotRun`, so the eligibility
gate (`isEligibleIssue`, PRD #764 M1, widened by PRD #767 M2 to also match
`assignee_ids` against the connection's `bot_forge_user_id`), active-run
dedup, and usage-limit park apply as for a manual start. Automatic issue starts additionally select the harness from fresh
`issueinput.Capture` labels (`harness::codex` / `harness::claude`), across
every issue schedule selector and the autopilot poller. Namespace validation
precedes pin comparison inside the fire; a label cannot replace a differing
schedule pin or trigger cross-harness credential fallback. The once-schedule
stored-token/pin disabled precheck remains before forge selection.
Unpinned sweeps treat label-selected credential refusals per candidate;
stored-pin/override disable keeps the existing hold/stop boundary, including
a stored-token-only recheck when resolution fails before the insert guard.
The poller retains consent/identity checks before capture and the legacy
Anthropic-token presence gate for unlabelled issues, while a valid Codex
label permits a consenting Codex-only owner with a usable credential.
Manual run creation and chat `start_run` retain their selection behavior.
See [ADR-2853](adr/2853-automatic-issue-harness-labels.md) for precedence,
credential-disable boundaries and the maintainer landing step.
Its **ad-hoc prompt** target has no issue to seam through, so it lands
via a dedicated INSERT as a `prompt` run kind: repo-ful, issue-less,
`schedule_id`-keyed for dedup, MR-opening on the `ci_fix` shape. A **sweep**
target fans out over the oldest open issues matching its label; `max_issues`
counts runs *started*, not candidates matched, and `fireSweep` backfills from
the next candidate within a bounded scan window (issue #416); since issue #1543
the candidate query filters on run-eligibility before that window, so an
ineligible selector prefix can no longer starve a fire (ADR 1543). See
[docs/scheduling.md](docs/scheduling.md) and
`prds/done/241-schedule-runs.md`.

**Assignment is not a weaker gate than the label (PRD #767 D6).** Assigning
an issue requires the same forge permission tier as applying a label on all
three drivers (GitHub Triage, GitLab Reporter, Forgejo/Gitea Write on the
Issues unit). GitLab bundles assignee+label under one version-dependent "edit
issue metadata" permission, so re-check on a major GitLab upgrade.

Since PRD #589 a `run_schedules` row can be `origin='default'`: a `go:embed`'d
catalog (`api/internal/schedtmpl/`, nine entries, mirroring `agenttmpl/builtins`)
a user enables per repo. One, `assigned-sweep` (PRD #767 M4), sweeps
uzi-bot-assigned issues via a non-label `SelectorAssigned` selector. A default
row carries `catalog_slug` and the scheduler resolves the baked
prompt/labels/guidance from the catalog at fire time, so a shipped catalog fix
reaches every enabled default on the next release with no re-seeding. Cloning a
default copies the text into a fresh `origin='user'` row (`catalog_slug`
cleared) and lifts the prompt lock; `Reset` restores an edited default from the
catalog. See [docs/scheduling.md](docs/scheduling.md#default-jobs) and
`prds/done/589-default-scheduled-jobs.md`.

Self-improvement (PRD #46) is one catalog entry, `self_improve`, a fourth
schedule target beside `issue`/`sweep`/`prompt` and the only promptless one
(its directive is baked worker-side). PRD #590 retired the old bespoke
`api/internal/selfimprove` engine for this: any user can enable `self_improve`
on a repo they own, and each fire folds that user's open `improve_uzi`
[judge](docs/judge.md) recommendations, reuses or files a
`uzi-self-improve`-labelled tracking issue, and opens or extends one MR per
cycle, `main` untouched. See
[docs/scheduling.md](docs/scheduling.md#default-jobs) and PRD #590.

Since PRD #636 a custom (`origin='user'`) row can carry a nullable
`sibling_group_id`, a client-generated id a multi-repo create or `POST
/api/schedules/{id}/add-repo` stamps onto every fanned-out row so the web can
render N per-repo rows as one expandable group. It is display-only: `schedsvc`
never reads it and `UpdateRunSchedule` omits it from its SET list, so it is
create-only and each sibling stays fully independent (editing, pausing, or
removing one never touches another). `add-repo` allocates the group id with a
coalescing `UPDATE … RETURNING` under the source row's lock so two racing
calls settle on one id. See
[docs/scheduling.md](docs/scheduling.md#running-a-schedule-on-several-repos)
and `prds/done/636-multi-repo-custom-schedules.md`.

`task` (PRD #400, `uzi handoff`/`uzi task`) is the **seventh** `runs.kind`. Like
`prompt` it adds no new service, but it is CLI-only and MR-less by default: the
CLI (not the worker) pushes the user's own HEAD to a server-named
`uzi/task/<run-id>` branch with the user's own git credentials, then dispatches
the run so the worker clones that branch, works the inline context, and pushes
commits back, creating no forge issue and no MR unless `--mr` is passed.
`--issue <iid>` optionally links an existing issue for continuation. See
[prds/done/400-uzi-handoff.md](prds/done/400-uzi-handoff.md),
[docs/handoff.md](docs/handoff.md), and
[docs/cli.md](docs/cli.md#uzi-handoff-ephemeral-branch-scoped-task-runs).

Issue continuation (#3326) stores a nullable `runs.continued_issue_iid`.
Migration 351's CHECK permits a populated value only on a `task`, with a
positive IID, non-null repo and null `issue_iid`; this adds no board
association. `CreateTaskRun` verifies repo ownership and the real forge issue
(open or closed, not a PR), without eligibility-label or PRD gates.
`HasActiveRunForIssue` retains its existing `issue_iid` matches (including
self-improvement) and also matches linked tasks, counting nonterminal states
including `pool_wait`. The partial unique expression index on
`(repo_id, coalesce(issue_iid, continued_issue_iid))` covers `issue`/`task`
runs, excluding terminal states and `pool_wait`; the creation precheck
still counts `pool_wait` as active. Terminal tasks release the active guard.
A separate nonunique partial index, `idx_runs_continued_issue_lookup` on
`(repo_id, continued_issue_iid)` for tasks with a non-null link, supports
linked-task lookups alongside `idx_runs_issue_history` for `issue_iid`
lookups. These lookup indexes do not bound the history scanned for one issue.
Review and then-fix children inherit the link, with best-effort post-terminal
creation and no continuous reservation while the chain is entirely terminal.
`GetOpenMRRunForIssue` also finds completed linked tasks with an MR whose
state is neither merged nor closed, including unknown state. That blocks a
fresh issue run unless `run create --force` is used; force does not bypass
the active guard. Task creation checks active runs, not completed open MRs.
The link does not change task branches or the Refs-only MR profile, and does
not itself generate a reference or closing keyword.

**Deployment / rollback (migration 351).** The transactional `ALTER TABLE`
holds `ACCESS EXCLUSIVE` through CHECK validation and index scans. A nullable
column without a default avoids a table rewrite, but CHECK/index scans and
their I/O/WAL costs remain; production-volume cost and lock duration are
unknown. Down restores the old issue-only index, drops the linked-task lookup
index and drops the link column, irreversibly losing continuation provenance.

The run state machine includes these transitions:

```
queued → claimed → running ⇄ awaiting_input (ask_user, PRD #88) → awaiting_approval ⟲ (revise, PRD #41) → running → completed
                                                                                                                   → failed
   ↳ (worker dies) → re-queued within episode allowance → failed (worker_lost) or owner-only recovery_wait, by recorded state
   ↳ (provider usage window, waiting enabled by default) → limit_wait → queued, up to RUN_LIMIT_MAX_WAITS → failed
   ↳ (auto lane, token pool empty) → pool_wait → queued, once a token is pooled (or resume-now)
   ↳ (resumed turn came back empty) → recovery_wait → queued, on a capped backoff, no lifetime cap
   ↳ (interactive task, clean signal_done) → awaiting_followup, no auto-resume — wound down by run stop or idle timeout
   ↳ (owner or lead pause) → paused → queued, resume on demand (no limit on count) → running
   ↳ (wall limit during planning or execution) → paused (budget_exhausted) → queued (Extend or Resume with headroom) → claimed
   ↳ cancel with no live poller → cancelled directly (server-side)
```

The `runs.kind` domain itself (the ten values `issue`/`ci_fix`/`chat`/`judge`/`self_improve`/`prompt`/`task`/`mr_rework`/`job`/`cross_check`) has one Go
home, `api/internal/runkind` (PRD #983): its constants and `All()` are pinned to the DB
`runs_kind_check` constraint by a migration-parity test. The decoupled per-side mirrors
each pin back to a source of truth: the agent's `RUN_KINDS` (`agent/src/protocol.ts`) to
the same DB migration (`agent/test/run-kind-db-parity.test.ts`), and the web's `RUN_KINDS`
(`web/src/lib/runKind.ts`) to the shared `fixtures/run-kinds/registry.json` (which the Go
side pins too). The agent additionally collapses its per-kind behaviour into a
`RUN_KIND_PROFILES` table (`agent/src/run-kind.ts`). Adding another kind follows the
checklist in `api/internal/runkind/doc.go`.

`running ⇄ awaiting_input` covers questions during planning and after
approval. After an ordinary answer, the worker reports `running`. During an
owner revision of a cross-checked plan, clarification settlement returns to
`awaiting_approval` and keeps the revise pending. A reclaimed revision can
also enter `running`.

- **running → limit_wait** (PRDs #35/#2360, waiting on by default with per-user
  and per-run overrides) — a recognized Claude or Codex subscription usage-window
  failure **parks** instead of failing, within the wait and per-park budgets: the
  worker's slot is released while its skills plugin dir and per-run SDK home
  stay on disk so a same-worker resume can continue the session. The clone is
  normally removed and reseeded from the captured tracking/checkpoint refs
  (verified 2026-09-08 during issue #1197 review). A sweeper
  promotes it back to `queued` once `retry_not_before` passes (server-timed and
  server-clamped). For Claude, the server cross-checks the Anthropic gauge and can
  lower the delay for an auto-bound run when another pooled token is spendable;
  Codex has no Anthropic gauge or pool input and keeps the frozen Codex account.
  The updated API atomically revokes the capability at accepted park and refuses
  late minting in `limit_wait`. An already-started refresh may commit account
  rotation, but its post-exchange authorization cannot return tokens to that flight.
  Codex uses accepted structured per-turn account-window evidence, with the latest
  selected reset or bounded fallback, not provider prose, account reads or polling.
  If that account is unavailable after promotion, Claim refuses it and Sweep holds
  it at `recovery_wait` / `codex_account_unavailable`. The account hold and
  same-identity re-admission are defined by [PRD #1590](prds/done/1590-codex-quarantine-claim-hold.md)
  and [ADR-1590](adr/1590-codex-binding-same-identity-readmission.md).
  [PRD #1595](prds/done/1595-codex-boundary-account-park.md) extends this hold to eligible
  running subscription boundary reconciles: a negotiated worker captures source
  credential-free before requesting a park; the API re-classifies under claim fences
  and run → alias → account locks, revokes the capability, and retains custody and
  source-worker affinity. The mechanism is owned by
  [ADR-1766's amendment](adr/1766-codex-vault-lock-park.md#account-unavailable-boundary-amendment-issue-1595-2026-10-10);
  maintainer-hosted acceptance is pending. Recovered approved work
  resumes without another plan gate. Two independent guards keep the on-disk
  state alive (the runner's teardown carve-out and `home-reclaim`'s
  terminal-status check); losing either loses the transcript. See
  [adr/0035-run-limit-retry.md](adr/0035-run-limit-retry.md) and
  `prds/done/35-run-limit-retry.md` and
  [PRD #2360](prds/done/2360-codex-usage-limit-park.md).
  **Only committed history survives a park by itself**; PRD #759 additionally
  captures uncommitted mid-milestone work as a throwaway `wip(park):` commit that
  the checkpoint broker ([PRD #628](prds/done/628-cross-worker-resume-durability.md))
  carries off the worker and adoption peels back to uncommitted (exact recovery
  same-worker, best-effort cross-worker, bounded by `WORKER_AFFINITY_CEILING`,
  except that a claimed Codex run is never given to another worker, see
  [ADR-4476](adr/4476-codex-claim-provenance.md);
  the marker never commits core dumps or files over 8 MiB, and one under a
  verified coverage wrapper is peeled at successor adopt). A
  resumed run whose plan is provably reviewed and whose work recovered continues
  without re-gating; a total loss re-gates a human-approved run, preserving
  [PRD #209](prds/done/209-seeded-plan-runs.md)'s loss-detection property. See
  [adr/0759-protect-run-work-usage-limit-park.md](adr/0759-protect-run-work-usage-limit-park.md).
  A failed park sink makes no latest-work checkpoint claim; failed capture retains
  the source clone for recovery, so durability is conditional on successful capture
  and publish. Codex resumes a resolvable thread on non-Docker workers; Docker
  attempt paths keep the existing fresh-thread lineage break with recovered work.
  `RUN_LIMIT_MAX_PARK` bounds each park (8 days by default), during which the issue
  lock and a run-bound hosted worker/PVC can remain held. Missing resets use the
  bounded fallback and can exhaust `RUN_LIMIT_MAX_WAITS` before a weekly reset.

- **claimed → pool_wait** (PRD #754): an `auto`-lane worker's whole opted-in
  token pool is genuinely empty, so the run **holds** rather than reach for
  the owner's non-pooled default: non-locking (excluded from the
  one-non-terminal-run-per-issue index), so a held run never pins its issue.
  It resumes on its own the moment the owner opts a token into the pool, or
  on demand via `uzi run resume-now` / the run view's "Resume now" control.
  See the Anthropic-credential discussion above and
  [docs/anthropic-token.md](docs/anthropic-token.md#waiting-for-a-token).

- **claimed → paused (`credential_disabled` / `credentials_reset`)** (PRD
  #3989 M3): `paused` carries two credential hold reasons on one park,
  promoter and partial index. `credential_disabled` is a disabled credential
  the run needs; `credentials_reset` is a Claude-harness or chat run created
  before the owner's admin-issued account reset that finds, at claim, no model
  credential left. Both park instead of failing and are promoted back to
  `queued` by the same pass on secret create or enable, vault unlock and the
  periodic sweep; a credential that vanishes again before the claim re-parks
  the run, never fails it. A manual resume of a `credentials_reset` run is
  refused with 409. Not parked: judge, job and cross_check runs, runs created
  after the reset (they fail without a credential), and Codex runs, whose bound
  login was frozen at create and so fail terminally. Auto-bound workers keep
  `pool_wait`. All of it runs only after the vault gate, since queued runs are
  not claimed until the new vault exists and is unlocked. See
  [docs/vault-threat-model.md](docs/vault-threat-model.md#admin-issued-account-reset).

- **claimed → paused (`provider_destination_not_allowed` / `provider_binding_stale`)**
  (PRD #4320): a provider-bound run whose frozen binding was revoked is refused at its next
  claim, never inside a held claim. `provider_destination_not_allowed` (the operator removed
  the URL from `UZI_PROVIDER_ALLOWED_BASE_URLS`) is re-queued by the promoter once the URL is
  allowed again; `provider_binding_stale` (its key was rotated, disabled or deleted, or its
  provider revision is gone) is final for that run, and a manual resume of either is refused
  with 409. Neither falls back to a vendor credential. A gateway 429 or overload parks an
  issue run as `limit_wait` instead (1, 5, 15 minutes, then the owner). See
  [adr/4320-custom-model-providers.md](adr/4320-custom-model-providers.md). Active on workers that
  advertise `claude_provider_v1`; an older worker leaves a provider run queued.

- **claimed → paused (`provider_not_granted`)** (PRD #4540 M2): a run bound to an
  organization-funded key whose owner is no longer granted it is refused at its next claim (an issue,
  task or chat run parks; a judge or job fails with the typed reason, and never parks; an eval trial fails with the typed reason
  and fails its eval as `configuration_invalidated`, and an eval grade run fails `reviewer_unavailable`, #4900 and #5028 M3). Unlike
  `provider_destination_not_allowed` it is not auto-promoted (it is outside the promoter's
  worklist), and unlike `provider_binding_stale` an owner **Resume** is admitted: the next claim decides
  again and re-parks, opening nothing, while the grant is missing. When the promoter sees a
  destination hold whose owner lost the grant it rewrites it to `provider_not_granted`, fenced on run, user
  and claim generation, so a later re-grant does not continue the run without that Resume. Inherited
  successors (MR rework, chat continuation, task review and then-fix) refuse with 409 `provider_not_granted`
  before the run exists. Reason order: stale, then not granted, then destination.

- **running → recovery_wait → queued** (issue #1197): an SDK turn
  that comes back **positively empty** (zero reported turns, no model activity,
  no plan, no question and no completion signal) is
  retried a bounded number of times in-process before the worker verifies
  the run's local restore point and parks it in `recovery_wait`. Failed capture
  keeps the execution active and retries with its source clone/session retained;
  a worker-owned journal prevents destructive reseeding after restart. Remote
  publication is best-effort and provides the cross-worker restore point. A
  sweeper promotes it back to `queued` on a **capped exponential backoff**
  (doubling from a short base, clamped at a ceiling), like `limit_wait` but
  with **no lifetime cap and no terminal branch**: the park always becomes
  promotable again, so the run keeps recovering until it succeeds or the
  owner cancels. Genuine running watchdogs still apply. It is the shared
  transient-recovery park primitive: any
  transient cause can report `recovery_wait` and reuse the same
  preserve→park→promote→reclaim lifecycle, so issue #1088's provider-error
  classifier can adopt it without a competing mechanism. PRD #1349 narrows the
  routing at the boundary: a positively empty turn whose **final latest-wins
  rate-limit verdict is `rejected`** (that same attempt hit a hard usage limit
  and produced no model work) routes to `limit_wait` instead — respecting
  `wait_on_limit`, so it fails fast rather than cycling here when limit-waiting
  is off. An earlier `rejected` later followed by `allowed`, or any empty turn
  from another cause, still parks here. `recovery_wait` also covers a
  **pre-clone forge-unreachable park** (issue #1392): a transient forge
  failure at clone or fetch parks here too, cause `forge_unreachable`, capped
  by `RUN_FORGE_UNREACHABLE_MAX_PARKS` (unlike the empty-turn cause, which has
  no lifetime cap). Exhaustion holds for owner Resume/Cancel with a NULL retry
  rather than failing. An owner/worker/actual-Git-origin cooldown filters new
  claims until due, then serializes one ordinary recovery trial. Expiry is
  unverified; safe early affinity escape requires complete guarded source
  disposition evidence (never for a claimed Codex run, see
  [ADR-4476](adr/4476-codex-claim-provenance.md)). These placement hints grant no execution or custody
  authority. A forge outage met later, while publishing finished work (#1324),
  parks the run in the same status with `recovery_wait_phase=publication`
  instead: the agent saves an HMAC-sealed write-ahead intent and enrolls it
  with the API (`run_publication_resume`) before any remote finalize step, the
  park keeps custody and source, and the next claim publishes only, with no
  model work; see
  [docs/run-recovery-wait.md](docs/run-recovery-wait.md#forge-unreachable-while-publishing).
  See
  [adr/1197-transient-recovery-park.md](adr/1197-transient-recovery-park.md),
  [adr/1296-durable-run-recovery.md](adr/1296-durable-run-recovery.md) (the
  2026-09-14 PRD #1349 amendment),
  [adr/1392-forge-unreachable-preclone-park.md](adr/1392-forge-unreachable-preclone-park.md)
  and
  [docs/run-recovery-wait.md](docs/run-recovery-wait.md).

- **running ⇄ awaiting_followup** (PRD #517, `uzi handoff --interactive`) — a
  clean `signal_done` on an interactive task parks the run awaiting the
  user's next `uzi run follow-up` instead of finalizing, and **does not
  auto-resume on its own**: it is wound down explicitly with `uzi run stop`,
  or by its worker-side idle timeout. See
  [docs/handoff.md](docs/handoff.md#interactive-mode).
  - **Wall-parked interactive flight** (#5233). The follow-up park a flight
    reports after its run was wall-parked, or extended and queued at the
    planning-wall marker, is refused and the row stays as it was. When the
    report is the flight's own (its generation, claim unreleased, no stop
    pending, not publication-auth fenced) the api answers 409 `stale_claim`,
    so a shipped worker stops through its existing stale-claim handling
    without a terminal report or custody settlement. A row with a pending stop
    or a publication-auth fence keeps the generic refusal.
  - **Interactive `failed` from that flight.** An ordinary `failed` report at
    the parked generation, such as one an older worker journaled from an
    earlier refusal, is also answered `stale_claim` and leaves the run parked
    or queued; owner stop or cancel and other run kinds are unaffected. After
    Extend the run is claimable at the next generation once a live old worker
    stops or retires its journal (only that worker while it is live or
    draining, and a marker run needs `planning_wall_fresh_v1`), or, with that
    worker gone, once the terminal-pending lease (`TERMINAL_PENDING_LEASE`,
    1h by default) expires after its last refresh; existing affinity,
    custody and claim-capability rules apply. The api rolls before the
    workers; shipped workers are covered once every api replica runs this
    change. Until then an older replica still admits the late park and moves
    the run to `awaiting_followup`, which Extend no longer matches. See
    [ADR-5205](adr/5205-planning-wall-session-provenance.md).
- **awaiting_followup → running (finalize admission)** (issue #4479, feature
  `followup_finalize_admission_v1`). When the follow-up wait ends idle or
  stopped, the worker finalizes the run, and its publication intent can enroll
  only against a `running` run. So before finalizing, the worker reports
  `followup_finalize` with the `followup_park_seq` it read from this park's
  ACK. `AdmitRunFollowupFinalize` is one fenced UPDATE under the claim-mutation
  locks that moves exactly that park back to `running` and stamps
  `followup_finalize_generation = claim_generation`.
  - **Refusals.** A deliverable cancel always refuses, with `cancel_pending`
    when the park is still at that seq or already admitted at it. A
    pending follow-up refuses an idle finalize (`followup_pending`), but a
    server-stamped stop does not. Anything else refuses with
    `followup_finalize_refused`, and a superseded claim with `stale_claim`. A
    lost ACK replays read-only to applied, unless a cancel became deliverable in
    the meantime.
  - **Authority.** The worker finalizes only on an applied
    `followup_finalize_admitted` ACK. An unconfirmed reply keeps the flight and
    custody and publishes nothing. It retries until a cancel, a shutdown, a
    lifecycle abort or the claim fence ends it, and sends nothing while the
    feature is withdrawn.
  - **Stale-worker recovery.** If admission committed but its ACK was lost,
    the worker can still report `awaiting_followup` in its snapshot. Both
    snapshot readopt paths restore `running` for that same admitted generation
    instead of recreating a park. The park sequence and admission stamp stay
    unchanged; the worker still needs the explicit admission replay ACK before
    finalizing. An unadmitted park still restores `awaiting_followup`.
  - **Triggers (migration 00495).** They bind every writer, old api pods
    included:
    - `runs_followup_park_identity_trg` numbers each logical park. A retried
      report, or a same-generation snapshot re-adopt of a numbered park, keeps
      its seq. It also skips (`RETURN NULL`) any re-park after admission on the
      same unreleased claim.
    - `run_user_inputs_followup_finalize_trg` refuses every follow-up insert
      on the interactive task once admission is live (SQLSTATE `UZ415`), until a
      re-claim bumps the generation or the claim is released. Web, chat and
      policy resume answer 409 `follow_up_finalizing`; Slack answers with a
      "run is finishing" message.
  - **Residuals.**
    - An old worker on a new api still hangs at enrollment until it is upgraded.
    - A park ACKed by an old api or pod carries no seq, so no admission is sent.
    - A follow-up that arrives before a stop is admitted loses to the stop, as
      before.
    - A stop finalize followed by a forge outage still ends through
      `CancelRunByWorker`, while an idle finalize parks in `recovery_wait`.
    - The pre-existing #552-class delayed park onto a running run is unchanged.
    - During a rolling deploy an old pod answers a refused follow-up with 500
      rather than 409.
    - The migration's Down loses the seq and generation values of any run that
      is mid-finalize.
- **running → paused (owner request)** ([PRD #1190](prds/done/1190-run-pause-resume.md)) — the
  owner-requested twin of `limit_wait`: `pause` (default: after the milestone
  or turn in flight; `--now`: drop it) is a **flag** on the still-running run,
  and the worker parks only after it publishes a checkpoint — a failed
  publish clears the request and leaves the run running rather than parking
  on an unrecoverable worker disk. `resume` moves `paused` back to `queued`
  keeping the worker pin, exactly like the limit park's promotion, but its
  budget accounting is the **gate-park** rule, not the limit park's: the
  parked wall-clock is banked into `budget_paused_seconds` and `started_at`
  is kept, so the clock stops rather than resetting and the remaining budget
  is preserved. A pending request made before an involuntary park
  (`limit_wait`/`pool_wait`/`awaiting_input`) survives it and re-arms at the
  first boundary after the run resumes, since none of those parks clears the
  pause columns. See [docs/run-pause.md](docs/run-pause.md) and
  [adr/1190-run-pause-invariants.md](adr/1190-run-pause-invariants.md) for
  the negative-space rules — the run-status lists `paused` must never enter,
  and the guards that must not be relaxed — that a future edit could break
  silently. Approved issue implementation can also enter an ordinary pause
  through the lead's `park_run` tool or an owner's `/park` clarification
  answer. Both share the lead-park execution path (`origin: lead_park`);
  `uzi run pause` uses the owner path (`origin: owner`). Both paths wait for
  owner resume. Current message evidence can distinguish these execution
  paths in CLI/TUI/web run detail, not identify the requester; missing evidence
  leaves the label neutral (see [pause labels](docs/run-pause.md#reading-the-pause-label)).

- **claimed or running → paused (Codex policy hold)** (`hold_reason=codex_policy_hold`, issue #3607).
  A root Codex provider policy refusal on an eligible run pauses it with work and custody
  preserved; the owner resumes per exact episode, and rollback is drain-only. Decisions,
  residual limits and the guarded migration Downs (00423 and 00422) are in
  [ADR-3607](adr/3607-compact-policy-hold-m1-isolation.md#consent-and-continuity-m2m3);
  owner behaviour is in [docs/run-pause.md](docs/run-pause.md#held-on-a-codex-policy-refusal).

- **running → paused (structural completion hold)** ([PRD #1226](prds/done/1226-structural-completion-interlock.md),
  rollout switch `completion_interlock_rollout`, **on by default** for a new `issue`
  run resolved to the `claude` harness). A distinct reason a
  run reaches `paused`, separate from an owner pause: an **interlocked** issue run
  (a versioned, frozen structural completion contract stamped before its first
  claim) that signals done with a frozen milestone still undeclared is checkpointed
  and returned to the **same lead session** first — no forge call happens while
  anything is unmet. The completion question opens on a lead's
  `owner_decision_requested` after an authoritative unmet result, or after three
  unchanged no-progress attempts without that request. If its live window expires,
  the worker captures a verified same-worker restore point and calls the dedicated
  `SetRunCompletionHold` transition (a sibling of `SetRunPaused`, not a widening of it) requiring a
  positive `paused` acknowledgement before releasing anything. Only a worker that
  self-reports the `completion_interlock_v1` protocol capability can claim an
  interlocked run at all — a **non-bypassable** `ClaimRun` clause deliberately
  outside `required_capabilities`, `ClearRunRequiredCapabilities` and the
  `capability_aware` kill-switch below. A claim-fenced permit bound to the exact
  final head gates every `Closes #N`; the worker learns the frozen
  `contract_revision` it needs to request that permit from either the claim
  response or the ordinary `/state` acknowledgement's `completion_revision`, so a
  run claimed once before its plan was approved still resolves its identity once
  the contract later freezes. A plan with no milestones still freezes an empty
  (`criteria: []`) contract at the same two sites the contract always freezes at
  (plan approval for a gated run, the plan-bearing `running` report for an
  autopilot run) rather than never freezing, so it passes
  the check vacuously instead of never being able to complete. A seeded-plan
  run (`--plan-file`) never sends a plan-bearing report at all, so it is never
  stamped interlocked in the first place and this freeze does not apply to it. The
  stamp applies to both harnesses: a `claude` or `codex` run is stamped alike, with
  no harness filter at create. A stamped run is claimable only by a worker
  advertising `completion_interlock_v1`, and a Codex run also needs
  `codex_completion_interlock_v1`, the worker's Codex completion-attempt loop
  (#1627). The owner has three decisions (`uzi run decide <id>`):
  continue-with-guidance (`--continue`), reduce scope to a kept milestone set
  (`--partial`), or waive named unmet criteria (`--accept`), the latter two each
  requiring a reason and fencing the run's current `contract_revision`;
  provider-context durability is honestly `same_worker_only`. An admin can turn
  the switch off from Admin → Instance → **Completion check**; a run created
  before the default changed is unaffected, since the switch is read once, at
  create. Semantic completion auditing did not ship (#1231 was closed not
  planned); #1230's semantic contract is merged but dormant, with no production
  enrollment. See
  [docs/run-completion-hold.md](docs/run-completion-hold.md) and
  [adr/1225-structural-completion-interlock-invariants.md](adr/1225-structural-completion-interlock-invariants.md)
  for the negative-space invariants a future edit could break silently.

- **Wall park during planning or execution** ([PRD #1497](prds/1497-park-at-wall.md))
  moves an eligible run at its wall deadline to `paused` with
  `hold_reason='budget_exhausted'`, on a pushed checkpoint where possible.
  The sweep asks a live `wall_park_v1` worker to capture and park. It parks
  the row itself when the worker is dead, incapable or past the grace period,
  fencing the old flight. Claude planning also checks for a pending wall on
  reclaim before the next provider turn. If an extension causes the park to
  be refused, the worker re-drives the same prompt and session, applying the
  extension once. A sticky wall carried across a gate can stop the flight with
  recovery retained. The built-in park has no expiry. Extend queues the run
  with extra time, and Resume can queue it with existing headroom. Stop can finalize
  completed milestones into a merge request on eligible issue runs. Cancel
  ends the run. See [Run health](docs/run-health.md#running-out-of-time).

  On Extend or Resume of a confirmed wall park, the server records the
  parked claim generation for Claude runs without an approved plan, including
  autopilot with no plan. An approval applied before resume preserves normal
  session recovery. The server withholds the prior session from claims and
  retained handoffs. A session can be offered again once a strictly newer,
  authenticated claim explicitly saves that exact session ID. Legacy reports,
  gate echoes and old-writer changes cannot establish or borrow that proof.
  The server refuses late gate, question and interactive follow-up reports and
  readoption from the parked flight while the resumed run is queued. A compatible worker uses
  `planning_wall_fresh` as evidence of prior execution for checkpoint
  lineage and starts Claude in a fresh conversation, retaining the submitted
  plan for re-presentation or revision. Claims carrying the field require
  `planning_wall_fresh_v1`: an older worker is refused before any claim
  mutation (a queued run stays queued and a pending fresh-resume transfer
  stays pending, with claim generation and custody unchanged). For a queued
  run past its health threshold, run health can name the wait when no
  eligible online worker advertises the capability. Placement, provisioning
  and wake are unchanged. An older API handling resume or claim remains a
  rollout gap: one without this gate can hand the claim to an older worker,
  which can set the checkpoint aside.
  See [ADR-5205](adr/5205-planning-wall-session-provenance.md).

  Both workers suspend their local wall for owner revisions. Server gate
  writes bank the elapsed `awaiting_approval` or `awaiting_input` interval
  when presenting the next plan or question, settling a cross-check
  clarification, or returning to `running`. They round per write to whole
  seconds, so the displayed used time can drop at re-presentation. The server
  charges continuations in `running`, including after ordinary answers or
  some reclaims. A transition from a question to a completion hold can leave
  the question interval unbanked. A lost answer state report can let a later
  presentation credit extra time.
  Initial planning and automatic checker revisions charge the run wall.
  Codex bounds silent recovery and pre-dispatch admission separately.
  See [Codex account admission waits](docs/rate-limits.md#temporary-account-admission-waits).

- **Affinity holds through a worker roll** ([PRD #1030](prds/done/1030-worker-resume-durability.md)).
  The fix distinguishes a **roll** (sets `draining_since`, keeps the worker row)
  from a **teardown** (deletes the row API-side), so `teardown ⟺ row absent` and
  `ClaimRun` holds the affinity pin through a roll, falling open only on teardown or
  heartbeat-staleness (bounded by `WORKER_AFFINITY_CEILING`). Independently, the
  forge-checkpoint `pushbroker.Publish` no longer fails when `main` advanced past
  the clone base (a server-side compare-and-swap on the fetched checkpoint tip),
  and publish outcomes now surface on the run feed. See
  [ADR-628](adr/0628-cross-worker-resume-durability.md)'s #1030 amendment.
  The best-effort terminal-transition delete this amendment first added was
  superseded by [PRD #1810](prds/done/1810-retain-failed-run-checkpoint-ref.md): the
  ref is not deleted at any terminal transition while a custody hold
  stays open on the run (any writer, sweeper-driven included), and a new run
  needing the same branch slot moves the old tip to a per-run
  `refs/uzi-recovery/<run-id>` ref rather than deleting or overwriting it. See
  [ADR-1810](adr/1810-checkpoint-retention-follows-custody.md).
  This same affinity leg is what lets a **paused** run's `resume` fall open
  to a different worker once the pinned one is stale or gone (not for a Codex run at
  generation >= 1, which stays held for its recorded worker, see
  [ADR-4476](adr/4476-codex-claim-provenance.md)); see
  [ADR-1190](adr/1190-run-pause-invariants.md).

- **Codex claim provenance** ([ADR-4476](adr/4476-codex-claim-provenance.md), issue #4476).
  `runs` records the worker and generation of the last admitted Codex claim
  (`claim_provenance_worker_id`, `claim_provenance_generation`). `ClaimRun` and its
  provisioning/wake mirrors admit a Codex-indicating run at `claim_generation >= 1`
  only for that worker at the current generation, through
  `fn_codex_claim_provenance_admits`; a trigger (`trg_runs_claim_provenance_guard`)
  lets the pair change only in an admitted `+1` claim. The affinity ceiling, the
  stale-requeue grace, a deleted owner row, forge-origin owner pins and the
  cross-check exemption do not override it, so the run waits for its worker
  or is cancelled by the owner. Run health reports `waiting_worker` with "held for
  worker NAME" or "predecessor provenance unavailable" (`workersvc/health.go`).
  Claude runs are unchanged. There is no backfill and no rollback fence, and
  predecessor quiescence is not proven (see the ADR's residuals).

- **The checkpoint net survives a branch behind `main` on `.github/workflows`**
  ([PRD #1062](prds/done/1062-checkpoint-durability-completion.md), completing
  #1030's residuals; M1 #1059 unified adoption, M3 #1037 covered `self_improve`).
  Because the broker PAT lacks `workflow` scope, the worker checkpoints a
  `ckpt(overlay):` wrapper whose `.github/workflows` tree byte-matches the current
  default, so the [pushbroker](adr/0122-checkpoint-push-broker.md) pushes it as a
  fast-forward and adoption peels it back to the real tip. Tick and iteration
  checkpoints chain over a prior overlay (when its history verifies as
  bounded, wrapper-only) rather than being refused `not_descendant` (#2733). Chaining runs on every forge and also tolerates a server-confirmed restored `wip(park):` marker (#2753); overlays stay GitHub-only. See
  [ADR-1036](adr/1036-checkpoint-workflow-overlay.md).

- **queued → claimed**: `POST /api/worker/runs/claim` atomically claims an eligible
  queued run belonging to the caller's user (`FOR UPDATE SKIP LOCKED`). A re-queued
  run stays pinned to its prior worker while that worker's row exists and it is
  either draining or heartbeating, bounded by `WORKER_AFFINITY_CEILING` (default
  2h of queue dwell after promotion). A deleted worker, a stale non-draining
  worker (after `WORKER_STALE_REQUEUE_GRACE` for a run the stale-worker sweeper requeued), or an expired ceiling lets another eligible worker claim it, except a Codex run already claimed once, which only the worker recorded for its current generation may claim ([ADR-4476](adr/4476-codex-claim-provenance.md)).
  `WORKER_AFFINITY_GRACE` (default 2m) remains the chat lane's grace.
  A run the stale-worker sweeper requeued is additionally held for its previous
  worker, while that worker's row exists, for `WORKER_STALE_REQUEUE_GRACE` (default
  10m, `0` disables; issue #2705), so a restarted worker can resume from its own
  local recovery source; the ceiling still releases it, ephemeral provisioning does
  not count a held run as demand, and health explains the wait
  ([ADR-628](adr/0628-cross-worker-resume-durability.md) D3a, issue #2705 amendment).
  uzi currently keeps SDK transcripts only on the owning worker, under its per-run
  HOME at `.claude/projects/<encoded-cwd>/<session-id>.jsonl`; Git checkpoints
  recover code but do not transfer the conversation. The worker preflights the
  transcript before
  resuming (`agent/src/sdk-session.ts`, issue #105) and, when it is not
  resolvable, drops the resume and says so on the feed rather than passing an id
  the SDK can only fail on. The run continues without its earlier context; if the
  branch already carries pushed work, the planning prompt says so.
  Verified 2026-09-08 against `ClaimRun` in `api/internal/store/queries/runtime.sql`
  and `api/internal/config/config.go`: the earlier run-lane description incorrectly
  used the chat lane's 2m grace instead of the liveness-aware 2h ceiling.
  Claim placement is also **fleet-aware** (PRD #216): past affinity, a worker
  already holding an active run defers a fresh queued run to a live, eligible peer
  that is strictly less loaded with a free slot, rather than taking a second run
  while that peer idles; a queued run older than `WORKER_SPREAD_GRACE` (default 3×
  the poll interval) is exempt so it can never be stranded. See
  [adr/0216-fleet-aware-claim.md](adr/0216-fleet-aware-claim.md) for the
  eligibility seam and the boundary against ADR-42.
  The same `fn_worker_can_claim` predicate gates a Docker-capable worker against
  the `docker_repo_allowlist` admin setting ([PRD #361](prds/done/361-repo-setup-indicator.md)),
  and two read-only surfaces reuse it: `RepoDTO.DockerAllowlisted`/`DockerBlocked`
  (`apitypes.RepoDTO`) are computed caller-scoped booleans feeding the Repos page's
  Setup chip, and the PRD #47 `queuedReason` resolver (`workersvc/health.go`) adds
  `reasonRepoNotDockerAllowedAdmin`/`reasonRepoNotDockerAllowedMember` onto the `waiting_worker` health enum when every
  online worker is Docker-capable and none is eligible for the run's repo.
- **Capability-aware eligibility, claim through plan gate (PRD #84).** A worker
  advertises a capability set (`workers.capabilities`, from the closed `{docker,
  jvm}` vocabulary: `jvm` is template-derived, `docker` worker-self-reported when a
  DinD sidecar answers, both `capability.Filter`-ed at register so a worker cannot
  spoof a template-only name). A run carries `required_capabilities`, seeded from a
  static per-repo hint (`repos.required_capabilities`) and escalation-only unioned
  with the lead's deterministic clone scan (`agent/src/toolchain-detect.ts`) at
  plan time, plus display-only `required_tools` and `size_class`.
  `fn_worker_can_claim` (migration `00142`) folds `docker_enabled` into a worker's
  capabilities and requires `required ⊆ effective` before the claim returns that
  run; the same fold blocks plan-approval server-side (409, naming the unmet set)
  if the assigned worker still can't satisfy it once a plan exists, with an owner
  override that clears the requirement rather than bypassing the runtime docker
  guardrail. Both are gated by the `capability_aware_scheduling` admin kill-switch
  (default on); off, capability matching reverts to best-effort claiming (a
  mismatched run degrades to the pre-#84 mid-run failure) while the pre-existing
  docker-worker→repo-allowlist enforcement (PRD #83/#89, `docker_repo_allowlist`)
  is unaffected. See [docs/capability-scheduling.md](docs/capability-scheduling.md).
  **The structural completion interlock's `completion_interlock_v1` claim clause
  (PRD #1226) is a separate, non-bypassable predicate outside this whole
  mechanism** — neither the `capability_aware` kill-switch nor an owner's
  required-capability override can authorize a worker that does not implement the
  completion protocol. See
  [adr/1225-structural-completion-interlock-invariants.md](adr/1225-structural-completion-interlock-invariants.md).
- **Ephemeral, run-bound hosted workers** (PRD #529, second trigger PRD #747): on
  an unmet capability with zero eligible workers, or (debounced) a saturated fleet,
  an opted-in owner gets ONE auto-provisioned hosted worker, and only while the admin instance kill-switch (`EphemeralWorkersEnabled`) is on
  (`api/internal/hostedsvc/ephemeral.go`) bound to that run via two `workers`
  columns (`ephemeral`, `ephemeral_run_id`, migration `00155`), restricted to claim
  only its bound run and torn down by dropping the row (busy-guarded,
  GC-backstopped) on the run's terminal transition. Its fresh per-worker PVCs close
  the cross-run persistence residual [ADR-91](adr/0091-runner-cross-run-persistence-residual.md)
  records. Its `/data` PVC is sized independently of its CPU/memory preset, by the
  controller-owned `UZI_WORKER_EPHEMERAL_DATA_SIZE` (chart
  `workers.ephemeralWorkerDataSize`, default 40Gi, issues #1815 and #2013), which replaces the
  preset's `/data` size for run-bound workers only. Size-aware provisioning and #529's Path 2 remain deferred. See
  `prds/done/529-ephemeral-workers.md` and
  `prds/done/747-ephemeral-saturation-burst.md`.
- **claimed → running, before the plan turn** — once `provisionRunTools` sets up
  the run's tool env, the executor kicks off a lockfile-driven JS dependency
  install for the cloned repo (per discovered lockfile, monorepo workspaces
  resolving to one root install): a frozen, `--ignore-scripts` install per manager
  plus per-manager hardening flags, since `--ignore-scripts` alone does not close
  every repo-controlled install-time vector. Exact commands live at
  `INSTALL_COMMANDS` in `agent/src/js-deps.ts` so this bullet can't drift from what
  ships. It runs under the same runner-uid + scrubbed-env sandbox as the checks
  below, concurrently with the plan turn (and the `awaiting_approval` wait), and is
  joined before the first implement turn so the agent's own install never races it
  (PRD #121).
- **A run can be born already past the gate** (PRD #209, `plan_source='seeded'`):
  `POST /api/repos/{id}/runs` accepts an externally-authored `plan_md` (plus an
  optional agent selection and a planned-against base commit) at create time, and
  such a run skips the planning turn and the `awaiting_approval` bullet below
  entirely, so the human checkpoint moves from the plan gate to the merge request.
  CLI-only (`uzi run create --plan-file`, [docs/cli.md](docs/cli.md),
  [docs/seeded-plans.md](docs/seeded-plans.md)); the web start button is unchanged.
  Everything else (status machine, sweeper coverage, guardrails) is the same run.
- **running → awaiting_approval → running** — the lead produces a plan; the
  worker reports it (`POST /api/worker/runs/:id/state`) and the run parks at the
  gate until the user approves or rejects it, or `WORKER_PLAN_APPROVAL_TIMEOUT`
  (worker-side, default 24h) elapses. On expiry of an unanswered ordinary gate
  the worker sends a typed `plan_approval_expired` report (feature
  `plan_approval_expiry_v1`, `sendPlanApprovalExpiry`) and the server ends the
  run **cancelled** (`plan approval timed out`) in one transaction
  (`workersvc/plan_approval_expiry.go`, migration 00606): an earlier approve or
  revise wins, a recorded owner reject or cancel keeps its outcome, and a later
  approve, revise or reject is refused 409 `plan_expired` (a late cancel gets
  "run has already finished"), and the `UZ417` insert trigger also blocks the
  write from older api pods. A pending verdict is re-waited (re-sent every 2
  min, 30 min bound); a final refusal, an uncertain outcome or the bound makes
  the worker stop its flight without a terminal report and keep custody (a run
  still at the gate is re-presented by a later claim; a committed expiry is
  already cancelled). An api without the feature, a claim without input
  receipts, or a witnessed gate still fails the run. **The gate is a round-aware loop, not a
  single step (PRD #41).** The user can also **request changes**: the worker
  resumes the *same* SDK session with the feedback, the lead revises, and the run
  re-parks with plan v2, no new status (the loop is entirely worker-internal,
  fail-closed on any exit but approve/reject/cancel). Rounds are bounded by
  `PLAN_MAX_REVISIONS` (default 3, enforced server- and worker-side; the server
  half is a run-row counter, for the concurrency reason in
  [ADR-106](adr/0106-revise-cap-atomicity.md)), the whole loop shares **one
  absolute `WORKER_PLAN_APPROVAL_TIMEOUT` deadline** from first gate entry (the
  retained same-gate handoff deadline stays a custody stop), and
  every verdict is tied to the exact plan it was sent against by a
  server-allocated **gate revision** (issue #1795): the api mints a new
  revision each time a gate publishes, stamps every verdict row with it
  under the run-row lock at insert time (not a sibling read), and the worker
  takes a bound verdict only on an exact match to the gate it currently
  holds — closing a race the older mechanism admitted, where an approve
  routed in the gap between report and acknowledgment could be misjudged.
  Clients that display a plan (web, CLI, Slack) send back the revision they
  showed, and a mismatch is refused (409) rather than silently applied to a
  newer or older plan. The **gate epoch** bumped at each re-report, which
  this replaces, stays as the legacy fallback for peers and rows that
  predate the capability. See
  [ADR-1795](adr/1795-gate-revision-bound-verdicts.md).
  Once approved the run resumes the same session into the implement ⇄ review loop
  (`RUN_MAX_ITERATIONS`, default 5). See
  [PRD #41](prds/done/41-plan-revision-gate.md) and
  [docs/run-activity.md](docs/run-activity.md#plan-approval-gate). The worker also
  generates a plain-English intent summary before planning and a plan summary +
  deltas at this gate, both advisory (skipped on failure, never blocking) and spent
  on the owner's own token, see [PRD #362](prds/done/362-run-summaries.md) and
  [docs/run-summaries.md](docs/run-summaries.md).
- **running ⇄ awaiting_input — the third human-in-the-loop channel**
  ([PRD #88](prds/done/88-ask-user-clarification.md)), beside the plan gate and
  steering. The lead calls an in-process `ask_user` signal at a fork it shouldn't
  resolve alone; the worker parks the run, posts a `question` run-message, and
  awaits an `answer` the way `gatePlan` awaits a plan verdict. On answer it resumes
  the *same* SDK session: a **pre-run** question (before `submit_plan`) resumes
  into a fresh planning turn that reaches the plan gate, a **mid-run** one resumes
  the implement ⇄ review loop it interrupted. It is a distinct status, not a
  sub-state of `awaiting_approval` (whose resume requires a consumed `approve_plan`
  an `answer` can never satisfy), but inherits `awaiting_approval`'s treatment
  everywhere that matters (worker-death sweeps, the `busy`/`active_runs` and
  rate-limit concurrency counts, board move-pending), so a parked question is
  recoverable across a worker death, holds its slot, and never wedges a card. The
  resume guard is keyed on the open **question's identity**, not a timestamp: a
  requeue re-parks on the same question id, so an answer submitted just before a
  crash still resumes and an answer to a superseded question is rejected. Bounds
  are a cumulative parked-time answer budget (`QUESTION_TIMEOUT_SECONDS`, default 24h, charged only while parked on a question) and a
  per-attempt cap (`QUESTION_MAX`, default 5), both worker-in-memory (a requeue
  resets both). With no other fresh executor execution, worker-death retries
  contribute **× (RUN_MAX_REQUEUES + 1)**, or **× (RUN_MAX_REQUEUES + 2)**
  in the initial episode if the one-shot finalize-resume allowance is used with
  a positive cap (issue #1742). Ordinary transient, limit and credential
  redispatch can create a fresh `execute()` within the same episode, resetting
  both budgets without changing the episode or charged `requeue_count`.
  `RUN_MAX_REQUEUES` bounds charged worker-death retries, not total attempts or
  questions per episode or lifetime. **Only the
  deadline fails the run closed**; exhausting the cap emits a feed notice and the
  lead proceeds on its own judgment (the one cap-adjacent failure is pre-run-only:
  looping on questions without ever reaching a plan). **Autopilot ordinary
  questions auto-resolve**: `claim.auto_approve` short-circuits `ask_user`,
  even though opted-in Plan cross-check can force a human plan gate,
  auto-resolving with the frozen `AUTOPILOT_SENTINEL_ANSWER` constant
  (asserted byte-for-byte by a test, so do not paraphrase it here). The question
  surfaces on the run view, the owner's opt-in Slack DM, and `uzi run answer`, all
  three deriving it from the run feed rather than a dedicated field. See the PRD's
  Decision Log (including the accepted mixed-fleet residual) and
  [docs/run-activity.md](docs/run-activity.md#answering-a-question),
  [docs/slack.md](docs/slack.md#using-it), and
  [docs/cli.md](docs/cli.md#commands).
- **→ completed / failed** — the **worker**, not the agent, pushes the branch
  (`agent/issue-{iid}`) and opens the MR on completion (see Secrets, below);
  failure carries a `failure_reason`. The push and MR-create are wrapped in a
  bounded transient-retry (`[1s,2s,4s,8s,16s]`, `agent/src/forge-retry.ts`): a
  dropped HTTP/2 stream, 5xx, or connection reset retries so already-committed work
  is not discarded, while a permanent rejection (auth, protected-branch guardrail,
  non-fast-forward) fails fast, per
  [ADR-284](adr/0284-forge-push-retry-classifier.md). A `failed` transition is
  covered by `slacksvc`'s own Slack DM for opted-in users (PRD #1650 removed
  the separate, duplicate `run_failed` notification). A run whose failure
  reason is the cancel sentinel ("run cancelled": a user cancel, or a server
  auto-stop the live worker carries out) renders as "Cancelled" without the ❌
  glyph; every other failed run, plan rejections and an escalated or no-live-worker auto-stop
  included, posts a ❌ Failed message with its reason. The DM is not gated on `stop_kind`.
  The `notifications` table itself is not gone (PRD #1650): it stays as a
  pruned (nominal retention of 200 rows/user), write-only event log
  (`notifysvc.Notify`). Pending durable rows are exempt and rows tied at the
  retention timestamp boundary remain, so 200 is not a hard row limit. Incidental
  findings no longer send Slack DMs or create new latch rows (#2271); existing
  rows remain subject to pruning. One exception (#1675): the two halt
  DMs ("CI auto-fix stopped", "MR rework stopped") store their DM render in
  `notifications.slack_render` and are delivered at-least-once. The Slack drain
  marks a row delivered on a successful post, or terminally when the owner has
  no confirmed Slack link; the `notification_slack_redeliver` sweeper pass
  (`notifysvc.Redeliverer`) re-enqueues undelivered rows every 5 minutes, up to
  288 attempts (about 24h), then gives up; the per-user prune spares
  undelivered durable rows below that attempt cap, independently of the
  retention target. Best-effort per-user pruning runs after inserts, successful
  delivery stamps (including terminal no-link outcomes), and final retry claims
  before render decoding, including corrupt renders (#2076). When pruning succeeds,
  eligible older rows are removed without a later `Notify`, so idle users can
  converge toward the retention target, subject to pending exemptions and timestamp
  ties. Logged prune failures do not undo delivery settlement or attempt exhaustion;
  there is no historical settled-backlog sweep or unconditional cleanup guarantee.
  A rare duplicate DM is accepted (post
  succeeded but the mark failed, or the latch write failed after the notify),
  as is a late DM after a Slack outage; during a rolling deploy an old replica's
  prune can still delete a pending row. Every other kind stays best-effort.
- **Finalize, GitHub only: align a behind-on-workflows branch before that push**
  (PRD #456). GitHub rejects the bot's `repo`-only PAT push whenever the pushed
  tip's `.github/workflows/**` tree differs from the current default branch, even
  when the run's branch never touched a workflow file but only fell behind as main
  advanced mid-run. Just before the push, uzi fetches the default tip and, only
  when the workflow trees differ, aligns the branch: when the branch provably
  touched no workflow file, a fast-forward overlay of just the default's
  `.github/workflows/` subtree onto the agent tip (issue #627, every original
  commit SHA preserved); otherwise, or when that overlay does not clear the
  rejection, a SHA-preserving merge, falling back to a rebase if still refused.
  An unresolvable conflict fails the run typed (`fail_origin =
  finalize_base_align_conflict`) with the pre-align diff preserved on the
  failed-run card via the same `preserved_patch` mechanism PRD #377 built for a
  branch that *modifies* a workflow file. See
  [ADR-456](adr/0456-rebase-before-finalize-push.md) for the mechanism, its
  2026-08-23 overlay amendment, and why merge precedes rebase.
- **Proactive worker memory guard** (#2396): off by default, with six explicit
  numeric settings and no calibrated production thresholds. One worker-wide
  cgroup monitor ranks enrolled Codex and Claude model command trees by
  approximate RSS and acts through exact registered supervisor identities. It adds no process
  authority or concurrency change. The API persists frozen episode allowance;
  uncertain/exhausted intervention takes the capture/owner-only memory-hold
  path, retaining source when disposition is unconfirmed. Register establishes
  authority; heartbeat growth cannot create it, and shrink revokes further
  reservation/signalling without erasing original settlement obligations.
  On a guard-bound Claude run native `Bash` is replaced by a worker-owned
  in-process MCP command tool (foreground only, same-uid parity with native
  `Bash`, not isolation), and startup preflight refuses to register a worker
  whose launcher fails (ADR-2396 D8); a server-side Claude eligibility gate is
  not built. Separately accounted DinD, sudden
  bursts, stalled sampling and node pressure remain limitations. Rollout,
  destructive schema rollback versus operational disable, and command deadline
  boundaries are recorded in [ADR-2396](adr/2396-worker-memory-guard.md);
  operator settings live in [configuration](docs/configuration.md#worker-memory-guard).
- **Durable recovery of unpublished work at the finalization boundary** (PRD
  #1296): before any of the finalization failures above (a secret/workflow
  preflight, a rejected push, or exhausted base alignment) can leave a run's
  original committed history unreachable, uzi captures that history into an
  encrypted, owner-only Git bundle durably stored in Postgres — independent
  of the worker or its disk surviving. This is separate from the
  `recovery_wait` transient park above: that mechanism resumes a live,
  still-running turn from a local checkpoint, while this one preserves a
  run's original commits across a `failed` finalization and the worker's
  eventual teardown. A **claim-scoped custody hold** (`recovery_custody_holds`,
  H-free, opened in the same `ClaimRun` transaction) protects unpublished work
  and blocks the worker's teardown. Admission counts open holds except at most
  one per run backing a healthy current claim without an owner decision;
  total custody remains protected. After discarded/released precedence, an OPEN
  hold at `recovery_wait` for `worker_requeue_exhausted`,
  `worker_memory_pressure`, `retained_recovery_exhausted`,
  `retained_recovery_adoption_failed`, or `retained_continuation_unwitnessed` reports
  `needs_action` after failed latest capture,
  otherwise `source_only`, before available unguarded archives or capture
  progress. Retained-recovery exhaustion keeps this conservative protection
  for both timed retries and NULL-stamp owner holds throughout `recovery_wait`.
  Adoption failure is owner-held with no automatic retry. Its renewal requires
  a fresh owned claim and unconsumed raw owner grant; the external bare-config
  `uzi-recoveryowner.<runId>.record` precharges accounting outside the strict
  recovery journal and inventory schemas. It grants no custody or deletion authority.
  After timer promotion or owner Resume, existing proof-based release rules
  apply again; execution-claim release alone never permits source deletion.
  An Anthropic spend-limit hold (`anthropic_spend_limit`, NULL retry) is owner-held
  the same way as a NULL-retry `data_volume_full` hold: a worker's final proof does not release its custody.
  Archive availability remains independent of attention and does not release
  these causes' custody; other classifier decisions remain unchanged.
  See [ADR-2445](adr/2445-custody-admission-accounting.md),
  [ADR-2396](adr/2396-worker-memory-guard.md), and the #3495 and #3527 amendments in
  [ADR-1197](adr/1197-transient-recovery-park.md).
  The **archive capture** (`recovery_captures`) is the later,
  immutable, encrypted artifact bound to that hold. PRD #1349 hardens the
  lifecycle: reserve/release now key on the **exact `runs.claim_generation`**
  (a v2 worker advertises `recovery_archive_v2`; an ambiguous/older case
  retains rather than guessing), the agent dispositions custody by exact
  generation on graceful-park and early-terminal paths (provably-empty →
  release, committed → generation-bound capture, unverifiable → retain), and
  owners can list retained holds and discard one exact held source
  (`GET /api/recovery/holds` + aggregate; `uzi run recovery` /
  `uzi run discard`; an Overview held-work card and Workers resolution surface),
  with the per-run custody Slack nudge coalesced into one owner-level
  blocked-custody episode DM. See [docs/run-recovery.md](docs/run-recovery.md),
  [PRD #1296](prds/done/1296-durable-run-recovery.md),
  [PRD #1349](prds/done/1349-recovery-custody-hardening.md) and
  [adr/1296-durable-run-recovery.md](adr/1296-durable-run-recovery.md) (with
  its 2026-09-14 PRD #1349 amendment).
  [Issue #1924](https://github.com/vtmocanu/uzi/issues/1924) adds generation-latched `inventory_guarded` custody for
  `recovery_inventory_v1` workers. The worker records divergent unpublished
  heads at `refs/uzi-owed/<run-id>/<sha>` with producer context; only containment
  in broker/claim-confirmed remote history clears publication candidates.
  Local pins are not checkpoint durability. At a verified source/process
  boundary it freezes the roots and proves ancestry in a recovery-only
  aggregate with the current source tree; neither task nor checkpoint refs
  advance to that aggregate. The archive path binds final release to the exact
  available capture/source/`coverage_digest` identity or an evidenced empty
  inventory, rather than trusting completion alone or an earlier ready capture.
  The digest is identity, not server-side Git ancestry proof. The final
  receipt is owner-readable across hold states; closed holds confer no new
  reserve/upload authority, and deleted workers fail worker authentication.
  Selected final bytes are protected while the local worker row exists;
  physical worker deletion renews the configured normal ready window.
  Earlier non-final/legacy TTL, quotas and explicit discard remain unchanged.
  A separate synchronous completed-publication path (#2507, maintainer decision
  2026-10-09) releases the exact completing-generation guarded hold for
  COMPLETED `issue`, `mr_rework` and `self_improve` runs when worker and API
  negotiate `recovery_completed_publication_v1`. Completion and immutable
  identity commit before the bounded API forge proof. The server derives the
  branch from `agentIssueBranch(issue)`, frozen MR-rework `pipeline_ref`, or
  `selfImproveBranch(runID)` (`uzi/self-improve/<run-id>`), respectively;
  `prompt` runs, checkpoint-eligible under `uzi/prompt-<run-id>` since #4116,
  are not on this path (deferred); tracking issues, self-improvement pipelines and worker-reported branches
  are not proof authority. The recorded MR in the own repository must name
  that branch; BranchHead H must equal MR HeadSHA and CompareAncestry must
  prove H contains or equals the durably reported final SHA. A matching
  own-repository copy qualifies without asserting non-fork status or branch
  protection. Later user deletion or rewrite is outside this proof.
  Forge requests hold no DB locks. Release revalidates under worker → run →
  exact hold locks, then repository/configuration locks and identity CAS.
  ACKs and owner hold DTOs expose `completed_publication_receipt` or
  `completed_publication_reason`; exact stored-receipt replay precedes mutable
  run/forge checks. Missing, mismatched, unknown or drifting evidence retains.
  No capture, WIP, freeze or clean-source proof is needed for this receipt,
  even with existing available/thin/needs-action captures; archive retention
  is unchanged by the receipt itself (but see #2625 below). Healthy custody release needs no heartbeat prerequisite.
  When its existing outbox can journal the terminal report, the worker persists
  the fixed original completion before preparation.
  A valid receipt skips preparation and is saved/read back in an existing
  MAC-authenticated generation recovery record before protected report
  retirement. Other responses use original capture fallback; lost ACK plus
  capture refusal cannot fail/reopen completion or authorize cleanup.
  Attempted-send guards cover no-outbox/reserve failures without a new journal.
  Physical destruction remains separate: quiescence, credential isolation,
  exact canonical owned path, expected SHA and attribution, execution/adoption
  exclusion through destruction, and bare locks remain required. Eligible
  dirty/untracked completing-source leftovers may be discarded; sibling
  generations, shared pins, metadata consumers, foreign/unknown inventory
  and quarantine remain retained. Source metadata follows actual disposal
  with one bounded EIO retry; an existing retired-attempt ledger can finish
  exact old-journal clearing, while lost proof retains remaining artifacts.
  See [ADR-1296](adr/1296-durable-run-recovery.md) and
  [ADR-2417](adr/2417-guarded-local-retention.md) for the dated amendments.
  The retained predecessor FINAL pass (#2969) stays disabled; its command-uid
  writer-exclusion enablement contract, incomplete and pending owner decisions or
  missing mechanisms,
  is [ADR-4001](adr/4001-command-uid-writer-exclusion.md).
  Older/successor holds and unstamped older completions gain no completed-publication authority;
  failed/cancelled/parked runs and other kinds keep their existing policy.
  A separate server-discard phase (#2506, maintainer decision 2026-10-14)
  follows ordinary polling using the original parent context: 30 seconds,
  at most 100 repository visits/attempts, one run-keyset candidate per visit,
  and a five-second fresh exact recorded-MR observation. Historical cached-merged
  and issue-less completed runs qualify without trusting cached state. Recovery
  shares the handler's service (wired before polling), rechecks the exact
  owner/repo/connection/project/forge/base URL/MR/run/completed-generation binding
  under locks, then discards earlier OPEN holds with immutable
  `merged_predecessor_discard` audit evidence. This includes nonancestor aggregates;
  it supplies no ancestry, archive FINAL or completed-publication receipt.
  Non-ready captures are cleaned up atomically; available bytes, prerequisites,
  TTL and export survive. Existing discard semantics reduce counts/hotlists.
  This grants no new worker source-deletion authority or worker/PVC fence/retention
  guarantee beyond existing owner-discard lifecycle consequences. Operator-only
  #1786 physical disposal and guards remain; Option D's local-source and
  available-archive disposal is deferred to #2823/#1373. #2506 is partial,
  nonclosing. See [ADR-2506](adr/2506-merged-predecessor-discard.md) for cursors,
  accepted tick coalescing, inherited response-byte risk, migration CHECK scans
  under ACCESS EXCLUSIVE and rollback refusal to erase audit evidence.
  The approved 2026-10-30 #3654 policy adds cross-run `basis = same_issue_witness`
  using that same evidence and phase. Eligible failed/cancelled issue custody
  without a recorded MR may be discarded using a distinct later same-owner/repo/
  own-issue completed run's freshly verified merged MR. Locked live-run,
  dependency and publication vetoes apply; unique work may be lost intentionally.
  Available archives keep their existing TTL; this adds no worker authority or
  source/PVC guarantee. Same-run Option D remains unchanged, including issue-less
  completions. See the [ADR-2506 amendment](adr/2506-merged-predecessor-discard.md#amendment-2026-10-30--same-issue-merged-witness-3654)
  for the complete policy, shared bounds and accepted races. Recovery locks
  all-state A inventory in generation/id order with NO KEY UPDATE, then
  publications, then non-ready
  captures; only qualifying OPEN holds through A's terminal generation discard.
  The 1000-row inventories plus overflow probes bound fetched work, not all SQL
  scans: generic issue-history filtering and shared-FINAL global history scans
  remain cost boundaries. Migration 00386 extends only the universal binding
  guard with the 19-field witness audit; the evidence CHECK and current 00340
  inventory guard stay unchanged. No DTO, route, CLI or worker protocol changes.
  #3031/#2969/#2884 retain their scope.
  A completed run's guarded archive can expire early as `published_redundant`
  when the API proves through the forge that the run's published branch already
  contains everything it retains (#2625; worker claim, API proof, bytes and
  count slot freed). See the [ADR-2417 amendment](adr/2417-guarded-local-retention.md#amendment-2026-10-11--published-redundancy-early-expiry-2625).
  Terminal held publication (#2545/#3030) uses the API's stored forge connection
  to create `refs/uzi-held/<run-id>/<generation>` before exact custody release.
  Mutually negotiated `recovery_held_publication_v2` widens V1's scope (failed
  runs at the current generation) to failed/cancelled/completed runs and ended earlier
  generations on their original live custodian; the run's current worker may
  differ. Failed/cancelled runs try held first; completed runs without an applicable
  receipt stay archive-first, with the held alternative limited to thin archives
  with prerequisites or structured oversize/quota refusal on the same record.
  A completing receipt covers its generation, not predecessors. Exact-hold reads
  reconcile closed evidence without replacing FINAL ACK; immutable FINAL replay
  precedes mutable checks. Cancellation shares one monotonic 600,000 ms attempt
  budget; expiry retains protection. Create-marker admission serializes with
  settlement, while already admitted forge mutations may finish later.
  See [ADR-2545](adr/2545-failed-run-held-publication.md) for enforcement and the
  accepted terminal late-writer residual, and
  [terminal held publication](docs/run-recovery.md#publishing-terminal-held-work)
  for recovery, retention and visibility limits.
  The planned automatic-settlement programme, its approved policy changes, child issue order and remaining acceptance are recorded in [PRD #2746](prds/2746-automatic-hold-settlement.md). This is a programme record, not a claim that its pending children have shipped.
  Archive-path dirty/unverified source, unproven quiescence, pending final ACK or feature
  loss after guard latching retains custody with bounded retry. Credential-free
  boot cannot auto-capture dirty source. Unguarded APIs can retain local pins
  but do not provide complete terminal/reclamation protection.
  Since PRD #1909, recovery archives and job files count against one shared
  stored-file budget (`UZI_STORED_FILES_BUDGET_BYTES`): recovery admission takes
  the same advisory locks as job-file admission and, when the budget is short,
  only checks that enough job-file bytes are reclaimable (refusing a capture
  when even reclaiming them all would not fit); the reclaim itself, of expired
  then oldest finished-job files, runs when the verified upload is recorded
  (see [adr/1909-stored-file-budget.md](adr/1909-stored-file-budget.md)).
- **Prerequisite closure pins (C1b, #3591)** — API-only lifecycle for new
  qualifying guarded thin captures, not thin archive custody release.
  Recovery upload commits S0 with availability using the original authenticated
  worker's registered capability and the reviewed GitHub.com strategy; receipts
  and sweeps do not backfill. The worker-service lane reads fresh default D,
  proves every declared P ancestor/equal to D, freezes binding under DB locks,
  then creates `refs/uzi-prereq/<capture-id>` at D with an empty pack outside
  transactions. This adds no worker credential or server bundle parser.
  Unknown creation is listing-only indefinitely, never resent or rebound.
  Capture-locked S7 requires expired/discarded, exact-tip CAS and confirmed
  absence; eight exhausted cleanup attempts retain the live removal blocker
  and continue listings with at most one-hour backoff. Unknowns, leaked pins
  and tombstones have no total inventory bound under O10; active capture quotas
  do not bound them. Knob-off contains incoming S0 while existing rows continue
  through the always-registered bounded pass (one I/O slot/process, ten-second
  pass plus absolute outcome tail up to five seconds).
  T1–T5 is a conditional trusted-worker preservation proof; native omission
  negatives demonstrate that pinning does not verify bundle validity.
  External pin deletion/history rewrite remains ADR-1296's accepted residual.
  C1b itself advertised no feature and refused pinned thin FINALs; C2 (#3748)
  added the thin FINAL release and C3 (#3778) owner pin visibility, and the
  parent PRD completed on 2026-12-19. See [ADR-3591](adr/3591-prerequisite-closure.md),
  [PRD-2506 current execution](prds/done/2506-prerequisite-closure.md#c1b-current-execution-2026-10-29-child-3591)
  and the [O10 runbook](docs/run-recovery.md#operating-an-o10-backlog).
- **Milestone tracker reconciliation** (PRD #122/#265/#390) — a milestone-structured
  `issue` run shows a *reported-complete* tracker (`runs.milestones_completed`,
  monotone union, never "verified"), fed by mid-run `report_progress` and the lead's
  `signal_done` declaration. Completion is **declared, not inferred**; a null
  tracker renders "not reported" (`M–/N`), distinct from `0/N`, and
  `milestones_in_progress` clears on every terminal transition. PRD #390 makes
  per-turn reporting enforced (an escalating prompt plus a feed-only `status` after
  K=2 misses) while never failing the run, and an all-empty `report_progress` is a
  no-op. `uzi run get` renders the same `–/N`, at parity with the web badge and TUI
  rail. PRD #1224 adds a nullable `runs.milestones_agents` — validated
  per-milestone agent attribution the lead declares — written coupled to
  `milestones_in_progress` in `SetRunRunning` and cleared beside it on every
  terminal transition; web/TUI/CLI render the declared agent under each
  attributed in-progress milestone, with live tool/age enriching only the
  uniquely-matching lane. PRD #1353 adds `RunDTO.milestones_live` — the set of
  every subagent currently working an in-progress milestone (several at once,
  e.g. `reviewer ×2` plus `tester`), server-derived by back-joining a live
  subagent frame to its dispatch's `[<id>]`-tagged `description` and
  additive to the declared `milestones_agents` owner above. See
  [ADR-1353](adr/1353-milestone-live-lanes.md) for the binding, the liveness
  rule and why the DTO is never re-derived client-side.
- **Operator scope steering** (PRD #634, [ADR-634](adr/0634-run-scope-steering.md)) —
  a mid-run `uzi run stop`/`uzi run scope --through N` on a milestone run writes one
  nullable `runs.scope_ceiling` (last-writer-wins, clamped to `[completed_count,
  len(frozen)]`), delivered via the per-iteration ACK and claim payload and honored
  at the top of the implement loop. Once `completed_count >= scope_ceiling` the
  worker finalizes gracefully (`stop_kind='scope_capped'`); `milestones_frozen` is
  never rewritten, and the paired `run_user_inputs` row is audit-only.
- **Sweeper** (a goroutine beside the forge poller) enforces what workers
  can't be trusted to self-report: a claimed-but-never-started run older than
  5 minutes is re-queued uncharged, except a retained continuation (open custody
  hold of an earlier generation): a witnessed flight departure is charged against
  `RUN_MAX_REQUEUES` (parking at `worker_requeue_exhausted` at the cap), and
  presence without a departure within 2x the claim grace parks it at
  `recovery_wait` / `retained_continuation_unwitnessed` (owner Resume or Cancel;
  issue #3859, [docs/run-recovery-wait.md](docs/run-recovery-wait.md#unwitnessed-continuation-hold)); a running run older than `RUN_TIMEOUT` (default 6h)
  **parks** — non-terminal `paused`, `hold_reason='budget_exhausted'` — and asks
  its owner to extend or stop it, never failed for the clock alone (PRD #1497,
  see **Wall park during planning or execution** above); a worker whose
  heartbeat is stale past `WORKER_HEARTBEAT_STALE`
  (default 45s) is marked offline and its eligible runs re-queued within the
  owner recovery episode's `RUN_MAX_REQUEUES` allowance, incrementing lifetime
  history `requeue_count`; episode spend is `requeue_count - requeue_episode_baseline`.
  Over-cap disposition waits for a second consecutive stale window, preserving
  the returning worker's readoption opportunity (issue #1390).
  Exhausted runs fail with `worker_lost` only when recorded state has no checkpoint,
  available capture, unresolved publication/capture/custody, or unknown evidence;
  otherwise they hold in owner-only `recovery_wait` with cause
  `worker_requeue_exhausted`. An explicit owner resume opens a new episode without
  resetting lifetime history or the #1742 marker; `0` disables automatic requeues
  but permits that explicit attempt. The #1742 one-shot finalize-resume allowance
  applies only in initial episode 0 with a positive cap. See
  [docs/run-recovery-wait.md](docs/run-recovery-wait.md). An orphan sweep also
  runs once at API boot, but its three stale-worker passes (offline-marking,
  over-cap disposition, re-queue) are held off for `SWEEPER_BOOT_GRACE` (default 60s)
  after the api's listeners are ready — every other boot pass runs as usual —
  so a worker that only lost the api — not its own health — is not wrongly
  declared dead; on its next
  heartbeat, a worker's reported active-run snapshot re-adopts any run the
  outage flipped to `queued` back to its exact phase, with no re-queue
  budget spent and no new custody hold (issue #1390). `uzi worker list` and
  `uzi admin workers` show each worker's reported runs and their phase.
- **Cancel/reject with no live poller** (a `queued` run, or one whose worker
  has gone stale) is transitioned straight to `cancelled`/`failed`
  server-side rather than waiting on a `GET /api/worker/runs/:id/inputs` poll
  that would never arrive. A live worker reports `failed` after observing the
  cancel; the API uses its persisted `stop_kind='cancelled'` to transition the
  run to `cancelled` with no failure origin. At the two retained-predecessor
  refusal sites before capture or execution, the worker can instead read the
  positive `cancellation_requested` signal from the existing ownership probe,
  without consuming inputs. It rechecks local pending-outcome and execution-tail
  safety before reporting through the same cancellation path, keeping source
  custody. The new API settles pending cancel inputs atomically with that
  terminal transition; an old pod in a mixed rollout can leave an inert unapplied
  cancel row on the terminal run. Unknown evidence or an old API without the
  signal retains the stop. See [run recovery](docs/run-recovery.md).
- The full message history (`run_messages`, gapless per-run `seq`) and any
  captured plan/session id survive every transition above, so a resumed run
  continues exactly where it left off — see Live message stream, below.
- **Bounded worker concurrency** (PRD #42, `adr/0042-worker-run-concurrency.md`): a
  worker may drive several of these state machines at once, capped by a worker-side
  slot semaphore (`WORKER_MAX_CONCURRENT_RUNS`, default 1, the serial behavior
  above) that the worker advertises at registration. Legacy plan checker
  admission also observes the advertised run cap; dedicated checkers use their
  separate advertised cap and tracked pool (PRD #2169).
  A run parked at `awaiting_approval` holds its slot. Cap>1 is an informed opt-in
  with one accepted intra-user residual (Bash writes reaching outside a run's own
  worktree); the sibling push-credential read is closed by the PRD #51 uid split on
  the root-started compose path. See
  [docs/worker-setup.md](docs/worker-setup.md#concurrent-runs); the real fix for
  the remaining residual, container-per-run, belongs to the k8s-operator path (see
  Not yet in scope, below).

**Fresh resume (#4628).** A run held at a worker-exhaustion `recovery_wait` can be
resumed by its owner on a *different* persistent hosted worker, seeded from durable
evidence the server selects (a recovery capture or the checkpoint ref) rather than from
the lost worker's source. The flow crosses the api, the destination worker and the
database: an owner start writes a `run_fresh_resumes` row, the destination claims it in
its ordinary claim transaction, seeds a new attempt in its own bare, and reports a
receipt; a `runs` trigger (`UZ416`) keeps every other writer off the run's status,
worker and claim generation while the transfer is pending or claimed, and excludes the
original worker after seeding. Gated by `UZI_FRESH_RESUME` (default off). Design,
authority chain and accepted limits:
[adr/4628-fresh-resume-durable-evidence.md](adr/4628-fresh-resume-durable-evidence.md);
operator and owner behaviour: [docs/run-recovery.md](docs/run-recovery.md#fresh-resume-on-a-separate-hosted-worker).

### Secrets: who holds what

Three tiers, deliberately narrower at each step, are the primary directive's
real enforcement (GitLab-side role protection and the SDK hook below are
defense-in-depth *on top of* this, not instead of it):

1. **`api`** decrypts the user's Anthropic OAuth token and forge bot PAT and
   sends both, once, in the claim response. It never sends them anywhere
   else and never logs them.
2. **The worker process** receives both, but only the PAT ever leaves the
   worker's own memory: the worker itself — not the agent — performs every
   authenticated git operation (clone, fetch, push) and the MR creation, via
   per-invocation env-scoped git config (`GIT_CONFIG_COUNT` plus a
   `GIT_CONFIG_KEY_<n>`/`GIT_CONFIG_VALUE_<n>` pair at the next free index,
   e.g. `GIT_CONFIG_KEY_0=http.<host-scope>.extraHeader`, host-scoped so the
   credential is only ever sent to the repo's own host, **not** `git -c`,
   whose values are readable on argv in the process table). The PAT is never
   written to on-disk git config and never enters the agent subprocess's
   environment.
3. **The agent subprocess** (the Claude Agent SDK's own process) gets a
   replacement environment built by `buildSdkEnv`: the worker-set keys
   (`CLAUDE_CODE_OAUTH_TOKEN`, `HOME`, `PATH`, …) plus, on a lead-lane run,
   the repo's run environment variables ([ADR-4416](adr/4416-run-env-vars.md)).
   None of the worker's own env (join token, PAT) is inherited;
   `ANTHROPIC_API_KEY`/`ANTHROPIC_AUTH_TOKEN` are explicitly unset so they
   can't outrank the OAuth token. Repo variables are folded in at the lowest
   precedence. Existing keys, protected git-config carriers and names denied by
   the pinned rules (`fixtures/run-env/name-rules.json`) are dropped. The rules
   reserve worker credentials and harness controls; allowed application-setting
   overlaps are recorded in ADR-4416. The agent can read every value it is
   given. Output redaction and publication checks cover the registered secret
   forms; an incomplete publication scan withholds the publish. Exact-match and
   multiline limitations are recorded in ADR-4416. The agent only edits
   files and makes local commits; when it signals done, the worker performs the
   push and MR.

This means "worker disk/agent env contain no PAT" (a Success Criterion) holds
structurally, not by policy — the agent has no credential to push with in the
first place. On the compose stack the untrusted surfaces (the SDK, the
self-improve checks, the provision hooks, the runner clone's git) also run under
a distinct, cap-less `runner` uid from the credential-holding `worker` (PRD #51),
so a `runner` survivor cannot read the worker's join token or a live push-window
git child's `/proc/environ` — the same-uid residual this used to name is **closed
for the local path**. See [docs/proc-hardening.md](docs/proc-hardening.md) for the
built mechanism and its (deferred) k8s cross-container mapping.

### Guardrail layers (the primary directive)

Four independent layers, any one of which failing still leaves the others:

1. **Forge role + protected `main`.** The bot account sits at exactly the write
   role (GitLab **Developer** / Forgejo **`write`** / GitHub **Write**), never
   higher, and `main` is a protected branch the bot can neither push nor merge
   to — the outermost, platform-enforced backstop. On **GitLab** this is
   protection-by-default; on **Forgejo** it is **user-supplied**, because
   Forgejo creates repos with no protection and lets a `write` bot merge its own
   PR by default (D6c), so [docs/forgejo-bot-setup.md](docs/forgejo-bot-setup.md)
   leads with "protect `main` and enable the merge whitelist — uzi will not do
   it for you." On **GitHub** it is also user-supplied, and, on a
   classically-protected repo, **not fully detectable at write role either** — a
   write-role bot can read GitHub's newer *rulesets* but not classic branch
   protection, so that case surfaces as `BranchProtection.ProtectionUnverified`
   rather than a verified answer (see [ADR-238](adr/0238-github-driver.md)),
   which is why [docs/github-bot-setup.md](docs/github-bot-setup.md) recommends
   a ruleset over classic protection. uzi's privilege checker **detects** a bot
   that can push or merge to `main` on all three forges
   (`BranchProtection.BotCanPush`/`BotCanMerge`, or `ProtectionUnverified` where
   GitHub cannot determine it), and **[PRD #66](prds/done/66-guardrail-enforcement.md)
   enforces it**: uzi refuses to enable the repo, and refuses to start or claim a
   run against one that's already enabled, whenever that finding is present. The
   check runs live against the forge at all three points and fails closed,
   including on GitHub's `ProtectionUnverified` — "could not confirm" is treated
   the same as a confirmed violation, never read as safe. An instance admin may
   still allow one named repo through, per-repo and audited, but that override
   never waives an unreadable-protection finding either. Layers 2–4 below hold
   regardless of layer 1's configuration or its override. See
   [docs/gitlab-bot-setup.md](docs/gitlab-bot-setup.md#protect-your-main-branch).
2. **Worker-owned network git** (above). The agent process has no push
   credential at all, so a protected-branch write is impossible regardless of
   what the model attempts — this is the layer the other three exist to
   reinforce, not replace.
3. **SDK `PreToolUse` deny-hook** on `Bash` (`agent/src/guardrails.ts`):
   denies `git push` to any branch unconditionally, ref/history-rewriting
   force operations (`git branch -D`/`-M`/`--force`, `--force`/`-f` on
   `checkout`/`switch`/`restore`), remote mutation (`git remote set-url`,
   `git config` writes to the `remote`/`url`/`http`/`credential`/`alias`
   namespaces), and credential-reading commands (`git config --get`, `env`,
   reads of `/proc` or the worker's token-secret path) — including through
   shell wrappers (`sh -c`, `git -c`, `eval`, `sudo`, `env X=y …`). Force
   flags on local, non-history file ops (`git clean -f`, `git add -f`) are
   deliberately **allowed**; only the ref/history-rewriting subcommands above
   are denied. A deny from this hook blocks the tool call even though the
   permission mode below is allow-by-default.
4. **`settingSources: []`.** Nothing from the cloned repository's own
   `.claude/settings.json`, hooks, commands, or `.claude/agents` is loaded *by
   the SDK* — a prompt-injection-via-repo defense none of the inspiration
   projects has. The one deliberate, user-gated exception is per-run agent
   selection (PRD #37): the *worker* parses `.claude/agents/*.md` (or, issue #2085,
   `.codex/agents/*.toml`, projected onto the same shape; the harness's native
   folder wins, never merged) itself, from git objects at the default-branch
   commit the run recorded on its first claim (issue #3913), never from the
   working tree, and feeds them through the same programmatic `agents` map, only when the user
   picks the repo source at the plan gate. `settingSources` stays `[]`; repo
   hooks/settings/commands never load; and repo subagents are still bound by
   the `disallowedTools` list and the deny-hook above. See the Repo agents docs
   page and `specs/ai.md` "PRD #37".

   **Verbatim prompts (issue #1563).** Every Claude query options object that
   carries `settingSources: []` also sets `verbatimPrompts: true`, so the bundled
   CLI delivers each user turn as written. Without it the CLI preprocesses a turn
   before any tool runs: an `@<path>` mention is expanded by a CLI-synthesized
   Read that no `PreToolUse` hook sees (so neither the path guard's deny list nor
   its worktree confinement applies), and a leading `/<command>` is dispatched.
   uzi assembles prompts from issue text, MR review comments, CI log tails and
   chat turns, so the mention is attacker-reachable. This closes that one
   preprocessing step only: it is not a sandbox, it does not change tool
   guards, and Codex is unaffected. The SDK documents a tradeoff, that a
   verbatim turn also skips the CLI's turn-start attachment pass (skill and
   tool listings, nested instruction files, per-turn reminders), with most of
   that context arriving after the first tool call; on the pinned CLI 2.1.302
   the skill listing and the granted tools were still present on the first
   request. Real-CLI tests against a local fake
   provider pin both the non-expansion and that first-turn behaviour
   (`agent/test/sdk-verbatim-prompts*.ts`).

Permission mode is explicitly `bypassPermissions` (allow-by-default) **plus**
the deny-hook and a `disallowedTools` list — not `default` (which hangs
headless waiting for an approval that will never come in an unattended
worker) and not a deny-by-default allowlist (too narrow for the coder
subagent's legitimate file/bash needs). Read-only roles (reviewer, tester)
are constrained per-subagent via their `tools` allowlist instead, since
subagents inherit the parent's permission mode and cannot loosen it.

### Worker-private completion authority (#3404)

Whether a worker may delete a completed run's retained source (the attempt clone,
its bare journal, paired skills, bundles and cohort records) after a restart is
decided by state only the worker can write, never by the api, a process scan or a
Docker listing. This sits beside the guardrail layers above: it protects
worker-only work from being retired on a guess. Rationale, write ordering and
costs are in the
[#3404 amendment to ADR-1783](adr/1783-run-quiescence-and-attempt-clone-paths.md#amendment-2026-10-27--3404-durable-completion-source-authority-executor-lifetime-seal-and-restart-retirement);
this section is the map.

- **Locks** (`agent/src/authority-lock.ts`). The worker takes a lifetime lock W
  (util-linux `flock` on a private file under `<dataDir>/.uzi-authority`) in
  `main.ts` before `ensureRunnerTmpdir`, registration, sweeps or admission (with
  `UZI_EPOCH_LOCK=1` the pod-epoch bootstrap P runs first) and never releases it,
  so a second current worker on the same volume refuses to start (a pre-#3404
  worker takes no lock). It refuses non-normalized data-dir spellings and a
  final-component symlink; the authority store separately refuses an aliased
  spelling, so such a worker starts but refuses protected source operations. A per-transaction lock A
  in the same directory serializes authority changes. Order:
  `P -> W -> A -> C -> S -> J -> B -> O`.
- **Authenticated slots** (`agent/src/completion-authority.ts`). Each source path
  has one MAC-authenticated slot under `<dataDir>/.uzi-authority`
  (`active`, `claude_ready`, `sealed`, `ineligible`, `retiring`, `retired`); the
  MAC key is derived from the worker join token. Before a source is used, a fresh
  epoch is installed in an `active` slot, so a successor process cannot adopt a
  foreign epoch.
- **Codex lifetime seal** (`agent/src/codex/executor-lifetime.ts`). A Codex
  executor's admission fence is monotonic and irreversible; Codex eligibility
  requires `sealed`. A fresh Claude source uses `claude_ready`, which carries no
  seal.
- **Publication and the bare-journal fence.** When a flight ends
  (`endFlightSourceUse` in `agent/src/runner.ts`) the worker certifies the source,
  writes a fence `{version, sourceUseEpoch, sourceCoreDigest}` as the last key of
  the completing bare journal, rewrites the cohort records, and publishes the slot
  transition last. A failure at any step leaves the slot unpublished. A journal
  carrying the fence is rejected by an older worker's parser (the accepted
  rollback fence).
- **Restart retirement** (`forgetCompletedGeneration` and
  `verifyDurableRetirement` in `agent/src/recovery.ts`). A persisted completed
  source is released only when the slot is published, the cohort and fence match
  the certified source, and the existing receipt, custody and liveness checks pass.
  Destruction is a `retiring` transaction with a manifest in deletion order,
  ending in a never-collected `retired` tombstone. The guarded operator discard is
  the only takeover. Legacy, unauthenticated, partial, corrupt, unproven and
  crashed-`active` sources are retained.

Residuals, none closed here (#2852 is not completed): Docker
accepted-but-invisible creates (#1860) and unregistered or sibling writers; Claude
terminal proof (`claude_ready` rests on the existing quiescence checks); the
custody reclaim and SETTLE/CLEANUP separation (#2746), automatic reclaim (#1858)
and per-attempt cgroups (#1862); and unbounded retention, since there is no TTL,
cap or disk-pressure reclaim and capacity cost is unknown. Hosted and
multi-worker acceptance of the crash behavior is a separate human step and is not
claimed.

### Live message stream

Every agent/tool event is **persisted first, broadcast second**:
`run_messages` rows carry a per-run, gapless `seq` (`UNIQUE(run_id, seq)`),
written by the worker's batched (500ms) `POST /api/worker/runs/:id/messages`
call before `internal/hub` fans it out over `/api/ws`. A browser reconnecting
mid-run replays via REST from its last-seen `seq` (`?after=<seq>`) and only
then continues on the live socket — so a dropped WebSocket connection loses
nothing, unlike a design where the socket itself is the only record. The
socket is a live cache and reconnect-convenience layer, **never** the source
of truth.

The worker-only interrupted-call advisory is a separate direct `run_messages` reader
(issue #3124): `GET /api/worker/runs/:id/interrupted-calls` observes current owner,
worker registration nonce and unreleased claim generation in one SQL snapshot.
It materializes the newest 256 records of any kind before choosing a prior tool-bearing
generation and pairing exact persisted call/lane identities. It returns at most three
unmatched shell invocations with complete bounded command/display sources; it does not
return tool output or full identity keys. This read does not change message ingestion,
health windows, user replay or future archive/rollup policy. Its optional evidence lives
only in the claim's execution context and reaches the first ordinary owner implementation
prompt inside fresh untrusted fences. Missing results in that window prove neither
execution nor continued activity. Snapshot warnings are independent of this telemetry.
See the [isolated acceptance procedure](docs/interrupted-call-acceptance.md).

The `/api/ws` endpoint sits behind `RequireUser`, the same dual guard the run
read routes use: a browser session cookie **or** a user-scoped CLI token
(`uzc_`/`uza_`), so the headless `uzi` client can follow a run without a
browser (PRD #112 M1; the worker's own `uzw_` join token is a different
credential class and never reaches here). It enforces two rules that are
load-bearing, not incidental: **Origin validation** on the upgrade (the
standard CSWSH defense) and a **per-run authorization check on subscribe** —
the same owner-or-admin rule REST enforces, checked again here since a WS
subscription is a second entry point into the same data.

Admitting a Bearer token did **not** require relaxing the origin rule, and
that is the whole reason the change was a route move rather than a new
`Accept` option. A browser-less client sends no `Origin` at all, which
`coder/websocket` passes by design; a cross-site browser page cannot attach an
`Authorization` header, so it can only present the ambient cookie, sends its
own foreign `Origin`, and is still rejected. The cookie path is byte-identical
to what it was before.

The run view's activity pane (crew roster, collapsed-by-default logs, the
steer queue) is a pure client derivation over this stream plus `run.health`
(PRD #47) and a data-less `input` frame that mirrors `health`'s
re-read-on-signal shape — no new server-pushed state. See
[docs/run-activity.md](docs/run-activity.md) and
[docs/run-health.md](docs/run-health.md).

### Worker message-path contract (PRD #108)

A worker is untrusted input on `/api/worker/runs/:id/messages` and `/state`, exactly as `sanitizeSelfReported` already assumes for the self-reported register fields above. The problem this closes: three byte patterns a worker can legitimately emit are ones Postgres refuses to store, and a rejection used to wedge the run (the store error fell through to a generic 500 and the batcher retried the identical, growing batch forever). Full rationale and Decision Log: [prds/done/108-worker-retry-loop-autostop.md](prds/done/108-worker-retry-loop-autostop.md). This section is the contract, not a changelog.

**What is sanitized, and where.** `workersvc.AppendMessages` (`api/internal/workersvc/service.go`) is the authoritative choke point. It strips `\u0000`, unpaired UTF-16 surrogates (U+D800–U+DFFF), and raw invalid UTF-8 from the message `payload` with a JSON-aware, in-string-state scanner (`sanitizePayloadJSON`, `workersvc/sanitize.go`), deliberately not a decode/walk/re-encode (which would corrupt large integers, since `jsonb` stores numbers exactly and a Go float64 round-trip does not). It NUL-strips the four sibling worker-controlled TEXT columns (`kind`, `agent`, `agent_instance`, `agent_label`), which `encoding/json` has already folded to U+FFFD, and rune-caps each (`kind` 64, `agent` = `agenttmpl.MaxNameLen`, `agent_instance` 128, `agent_label` 80) so an unbounded value cannot become an unbounded column or log line. Every strip is counted and logged, never silent. Deliberately **not** stripped: `\n`, `\t`, ANSI escapes, which are legal in `jsonb`, load-bearing in tool output, and escaped by the React renderer (unlike PRD #90's `sanitizeMemoryField`, whose sink is a terminal table printer). The worker (`agent/src/sanitize.ts`, wired into `batcher.ts`'s `emit()`) applies the identical treatment before anything leaves the box, as defense in depth, not the mechanism.

`/state`'s worker-reported text (`failure_reason`, plus `session_id`/`plan_md`/`branch`/`mr_web_url`) gets the same NUL-strip at the same choke point (`sanitizeFailureReason`/`stripNULParam`, `workersvc/service.go`) but **silently**, since these fields are worker/forge/git-minted rather than free tool output and `failure_reason` must still be able to record the breaker's own trip report.

**What returns 400 vs 413 vs 500 — the retry contract.** The status code is what the client is obliged to believe. Classification is statement-level (only `InsertRunMessage`'s own error is eligible), so a matching SQLSTATE raised by the unrelated `foldRunUsage` fold is never misreported as poison.

| response | meaning | trigger |
|---|---|---|
| **400** (`ErrUnstorableMessage`) | permanent poison: drop, do not retry | `22P05` unsupported Unicode escape, `22P02` invalid JSON text, `22021` invalid byte sequence, `22003` numeric overflow (`{"n":1e1000000}`, legal JSON `jsonb` cannot store) |
| **500** | transient: try again | connection loss, pool exhaustion, serialization failure, lock timeout, statement cancellation, any non-`PgError` (a client's `context.Canceled`), `23503` (run deleted mid-batch: permanent but not a payload fault) |
| **413** (route-specific) | oversize: split and retry | body past `http.MaxBytesReader`'s cap on this route (`DecodeJSONLimited`, `api/internal/httpx/respond.go`) |

413 is never a poison verdict, and "no 413" is not proof of being under the cap (`MaxBytesReader` fires on the read, not the decoded value).

**A second poison-pill class, closed the same way.** `run_usage`'s primary key `(run_id, session_id, model, lineage_epoch)` (`00188_run_usage_leg_key.sql`) has both `session_id` and `model` worker-controlled. `foldRunUsage` caps both at 200 runes before the upsert, because an over-long value overflows a btree index entry (2704 bytes) and raises `54000`, outside the enumerated permanent set. Truncating (never rejecting) is safe because both are a grouping key: a collision within one executor leg is absorbed by its idempotent `GREATEST` merge, while `run_usage_totals` takes the per-model maximum within each lineage epoch and sums distinct epochs.

**How a batch is bounded, split, and bisected.** `agent/src/batcher.ts` caps a flush at `MAX_BATCH_BYTES` (512 KiB, a soft grouping target) and tombstones any single message over `MAX_MESSAGE_BYTES` (900 KiB) at `emit()` time. A 413 splits the batch in half and **resets** the failure streak (a legitimate split is progress). A 400 with more than one message left triggers **bisection**, isolating the single poisoned message in `ceil(log2 n)` posts, backstopped at `MAX_BISECT_POSTS` (24). The isolated message is **tombstoned, not dropped**: it is re-posted under its original `seq` as a worker-minted `status` marker (`{"event":"message_dropped",...}`), because `web/src/lib/runStream.ts` requires seq contiguity and a real gap would freeze the live view. Only a *rejected* tombstone is a true drop; it is idempotent and carries the full attribution triple (`agent`/`agent_instance`/`agent_label`) so the loss renders in the subagent lane it happened in.

The breaker trips immediately on a fatal verdict (401/403/404), a rejected tombstone, or an exhausted bisect budget, and on a transient run only after `TRANSIENT_TRIP_MS` (~10 minutes) of unbroken failure (a duration, not a count, so an ordinary API restart does not fail a healthy run). A trip's explanation routes through each runner's `reportState` call, not the batcher itself (a tripped batcher never flushes again).

**The server-side half: detect the loop, then stop it (PRD #108 Phase 2).** A fleet on an older image has none of the above, so the authoritative detection and stop are server-side. A detector that infers health from the message stream cannot detect a broken message stream (PRD #47's `looping` reads persisted `run_messages`, and this wedge *is* a failure to persist them). The signal that can see it is the API's own count of `AppendMessages` failures per run: `AppendMessages` and `detectRunHealth` are methods on the same `*Service`, so the failing writer writes `workersvc/persistfail.go`'s tracker and the sweeper reads it, and the wedge cannot suppress the event it is counting.

- **The counter's boundary is the ownership gate.** Every recorded failure is reached only after `runOwnedByWorker` succeeds, at three non-test sites (`AppendMessages`' recorder, `NoteOversizeBatch` which re-checks ownership itself because the 413 is answered before any ownership check, and nothing else), so the map's key space is bounded to runs the caller's own workers really claimed and a worker cannot drive a streak against another user's run.
- **The flag rides the health toggle; the stop does not.** At a low threshold (5 failures over 10s) the run reads `looping` with a reason naming the mechanism, checked **first** so the priority is persist-looping > tool-looping > stalled > slow. The **stop** is a separate sweep step with its own switch (`UZI_AUTOSTOP_ENABLED`, env, default on), deliberately not `health_enabled` (an admin disabling health must not disable loop protection) and deliberately not a settings key (the off switch must not depend on the database it might be misbehaving against).
- **The kill is a conjunction, never a count** (a tally cannot detect its own referent disappearing; see `00082`). `autoStopWedgedRuns`/`evaluateAutoStop` requires all of: the operator switch, ≥20 consecutive failures, sustained ≥60s, `runs.last_seq` not advancing, one failure class throughout, that class being one a correct pre-0.10.1 worker could have hit (`unstorable`/`oversize` may kill; `invalid`/`store` may not, since those mean a broken worker build or a retryable 500), and **other runs succeeding on this instance** in the window. That last is the outage-vs-poison discriminator: an empty comparison set is **flag and do not kill, permanently**. The no-progress and same-class guards are streak *resets*, so reaching the threshold is itself the proof neither changed.
- **A streak is evidence about one running attempt.** It is evicted when the run is observed terminal, leaves `running`, or is handed back to the queue (the last is load-bearing: without it a requeued run inherits the dead attempt's streak and is stopped before the new worker persists a byte).
- **Two stop halves, one wire format.** With a live poller the server enqueues a synthetic verdict through `CreateStopVerdictInput` riding `kind='cancel'` (not a new kind, which `SteeringChannel.route`'s `default:` arm would silently drop on the older fleet this protects). With no live poller (or a worker ignoring the cancel for 60s) the server takes the terminal transition itself via `FailRunAutoStop`, status-scoped, firing the same `publishSwept` + judge-enqueue side effects as any server-side `failed`.
- **`stop_kind = 'auto_stopped'` is the contract; `failure_reason` is decoration and must never be parsed** (the live half's `SetRunFailed` overwrites it with `"run cancelled"`, so only `stop_kind` survives both halves). Migration `00082` widens `runs_stop_kind_check`. Consumers must not fold the third value in with the two human ones: `web/src/lib/runBadge.ts`'s `isStoppedRun` enumerates the human kinds rather than null-testing, and `uzi run get` prints a `STOP_KIND` row.
- **This is the fourth reason `api` is a hard singleton, and the one that fails silently.** The streak counters and the comparison set are in-process; split across replicas, auto-stop simply stops firing rather than misfiring, and a guard that quietly disarms looks like a healthy fleet. `deploy/chart/values.yaml`'s `api.replicaCount` comment says so. On a single-active-run deployment the *flag* is the value and the kill is insurance for multi-run instances and pre-0.10.1 workers; the operator interface is the structured log lines in [docs/run-auto-stopped.md](docs/run-auto-stopped.md) (there is no `/metrics` in `api`, and every terminal path clears run health, so those lines are the only durable record of why).

### Incidental findings (PRD #333)

A worker mid-run can flag a bug **outside** its current task without ending
its turn: this adds **no new service and no new run kind** — it's a plain
MCP tool on the existing run lane (issue/ci_fix/prompt/self_improve), sitting
beside `signals.ts` as a second, distinct in-process MCP server so the finding
tool can never be mistaken for (or promoted into) a turn-ending signal. Full
design rationale is in the PRD (`prds/done/333-incidental-findings.md`, especially
its Decision Log); the durable seams are in
[adr/0333-incidental-findings.md](adr/0333-incidental-findings.md); user-facing
usage is [docs/findings.md](docs/findings.md). Capture, storage, listing,
backlog, filing and dispositions are unchanged by #2271; findings appear in
stream cards and the backlog without Slack DMs or new notification latch rows.

- **Capture is worker→api, never worker→forge.** The tool posts to a
  `RequireWorker` endpoint the same way a chat proposal does; the worker holds
  no forge credential at any point, so a finding cannot reach the forge by
  itself — only a subsequent, human-clicked file action can.
- **A coordinate-keyed two-table store, reusing the judge backlog's *shape*,
  not its producer.** `findings` is per-run evidence (one row per report,
  mirroring `review_recommendations`); `finding_dispositions` is the
  cross-run lifecycle, keyed on a stable `(user_id, repo_id, location)`
  coordinate rather than a churning row id — the same judge-backlog pattern
  of separating "what was observed" from "what's been done about it," applied
  to a different, independent producer (findings are about the user's code;
  the judge grades the agent's own performance). A `content_hash` on the
  disposition lets a materially different finding re-open an otherwise
  resolved coordinate, so a dismissed bug stays dismissed unless the report
  itself changes.
- **Filing is human-gated on the user's own forge connection**, the same
  claim-first write pattern `ConfirmProposalForUser` uses for chat: a
  disposition is claimed (`open` → `filing`) before the forge call, so a
  double-click can't file twice, and the filed text is resolved from the
  stored, sanitised row — never from whatever a client happens to send.

### Jobs: the repo-less `job` run kind (PRD #1908)

`runs.kind = 'job'` is the one run kind with no repo, issue or branch: a prompt plus named text inputs (`job_inputs`) worked to a structured result (report plus findings) and an origin row (`job_origins`: product, token, the product-supplied `requested_by_label`). The only job type is `research`. External products create jobs through the stable `/api/v1/jobs` API (`api/internal/handler/v1_jobs.go`, `routes_v1.go`, documented in `api/openapi/v1.yaml`; a `check:api-v1-compat` oasdiff gate in `gate:repo` refuses breaking changes), authenticated with a `uzp_` product token or a `uzc_` CLI token and gated by the `jobs:run` / `jobs:read` scopes. Visibility is decided in SQL: a caller sees a job only when its user owns the run and, for a product token, the origin names the caller's product. `products.allowed_job_types` (empty = none) is the per-product create allow-list; `job_max_active_per_user` caps non-terminal jobs per user. `/api/v1` has its own per-user limiter (`V1_RATE_LIMIT_MAX`), and job creation also rides the auth limiter.

- **Worker gating.** A worker advertises the `job_runner_v1` protocol capability (`agent/src/worker.ts`); only non-Docker workers advertising it claim a job, and ephemeral provisioning triggers for one only when the owner opted in to ephemeral workers (otherwise it waits queued for a capable worker). A bound ephemeral worker that registers without the capability, or never registers, fails the job (`fail_origin` `no_job_capable_worker` / `ephemeral_worker_never_registered`). The api and the chart's worker image tag must therefore ship together: an older worker image never claims jobs.
- **Jobs never park.** A usage or time limit, recovery, or a disabled credential fails the job. The wall-clock budget (`budget_wall_seconds`) is enforced by the runner with a sweeper backstop.
- **Confinement.** The agent job runner (`agent/src/job-runner.ts`, `job-workspace.ts`) exposes only `Read`/`Write`/`Glob`/`Grep` and `submit_job_result`, confined to a per-run workspace under `<dataDir>/jobs`; inputs and the prompt are untrusted. Worker routes that assume a repo (publish, memory, forge reads, MR threads, trace/review, task-review) refuse a job run with 403 `not_for_job`.
- **Revocation.** Revoking a product token, disabling or deleting a product, or deactivating the owner cancels that product's non-terminal jobs (a sweep in `workersvc`); expiry alone never cancels, and `uzc_` jobs are cancelled only on owner deactivation.

- **Connect uzi, an OAuth authorization server for products (PRD #1910).** A registered product (an admin-set redirect-URI list, a scope list and a `uzs_` client secret on the `products` row) can obtain a `uzp_` access token without a pasted token: authorization code with mandatory PKCE S256, confidential clients with HTTP Basic, one-hour access tokens that are ordinary `product_tokens` rows carrying a `grant_id` (so `RequireV1Caller` and the revoke sweep are unchanged) and one `uzr_` refresh token per grant. Everything that mutates a grant locks the grant row first, then its tokens, then its authorize requests (approve and Revoke all first take a per-user advisory lock, so a first consent not yet committed cannot slip past Revoke all), and revoking a grant revokes everything under it in one transaction. The surface is exactly the one the ADR lists, and widening it reopens the decision; the token endpoints join ADR-1907's compatibility promise. See [ADR-1910](adr/1910-oauth-authorization-server.md) for the decisions and the rule-to-test index, [Connecting a product](docs/connect-a-product.md) for users and [Registering an OAuth client](docs/oauth-clients.md) for admins.

- **Job files and product skill sets (PRD #1909).** A job can take uploaded input files and return output files. They are stored in Postgres like recovery archives (`job_files` plus sealed, AAD-bound 1 MiB `job_file_chunks`), are named by content (`<sha256>.<ext>`), and are served only as attachments (`/api/v1/files/{id}`). Inputs reach the worker through the claim's manifest and `/api/worker/runs/{id}/files/{fileID}` (join-token auth, only for the run the worker holds) and are verified by sha256 before use; outputs go back the same way before the job reports, and a refused output is listed while the job still completes. The result's `sources` and each output's `source_url` are read from the fetch service's own `run_fetches` (PRD #1906), matched by hash within the same run, never taken from the agent. **Job files and recovery archives share one stored-file budget** admitted under one pair of advisory locks; the lock order, the reclaim order and the `job_files_v1` rollout gate (`runs.job_protocol`, a `ClaimRun` clause outside `fn_worker_can_claim`) are recorded in [ADR-1909](adr/1909-stored-file-budget.md). A product's skill set is a fifth skill scope (`skills.scope = 'product'`, see [Agent skills](#agent-skills)) synced from the product's own repo, staged, and delivered only to that product's jobs. Design and decision log: `prds/1909-job-files-product-skills.md`. Until PRD #1906 M8 wires jobs to the no-internet lane, a job has no fetch service and its `sources` is empty.

User-facing behaviour is in [docs/jobs.md](docs/jobs.md).

## Slack integration (outbound-only)

uzi's fourth surface is a Slack bot, owned entirely by `api` (`api/internal/slacksvc`, PRD #25): per-user run DMs, plan-approval buttons, reply-from-Slack steering, and — since PRD #191 — a conversational chat surface (a top-level DM to the bot opens a `kind='chat'` run streamed back into a thread, with `start_run`/`cancel_run`/`steer_run` tools and issue-proposal cards, the run-control trio added by PRD #322), and — since PRD #4848 — an App Home overview tab. It adds no new service and no new inbound port — the trust posture below is why. Full design rationale lives in the PRD (`prds/done/25-slack-integration.md`, especially its Security posture and Decision Log; the conversational surface in `prds/done/191-slack-chat-surface.md`); user-facing setup is [docs/slack.md](docs/slack.md).

- **Outbound-only, no inbound surface.** The manager (`slacksvc.Manager`) opens a Socket Mode WebSocket *out* to Slack and polls it live; there is no public URL, no signing-secret HTTP endpoint, and no new port on `api`. This holds the same "only `web` publishes a port" boundary above unchanged — Slack is a second *outbound* relationship, the same shape as the forge integration, not a new inbound one. The honest caveat: enabling Slack does export run *status metadata* off-box to Slack's cloud — and, since PRD #41, gated plan bodies too, and since PRD #191 chat message content for `kind='chat'` runs (see Content minimization, below).
- **`api` is the sole custodian of both Slack tokens.** The bot (`xoxb-`) and app-level (`xapp-`) tokens are settings values sealed with the same `secretbox` key as every secret at rest, and structurally excluded from every value-producing settings read (`settings.SecretKeys`, kept out of `Defaults` so `All()`/`Effective()` cannot emit them). They are readable only through slacksvc's decrypt accessors. A dedicated `slacksvc.Redact` also scrubs `xoxb-`/`xapp-` patterns and the Socket Mode URL's `?ticket=` query (a live-session credential the token-shape redaction would miss) from every log line. Neither token nor the ticket URL is ever sent to a worker or agent.
- **Identity mapping is the authz primitive for every inbound action.** `users.slack_resolved_id` (manual override or a cached `users.lookupByEmail` match) has a partial unique index (`users_slack_resolved_id_key WHERE slack_resolved_id IS NOT NULL`), so at most one uzi user resolves from a given Slack id. Every inbound handler re-resolves the Slack-authenticated actor through `GetConfirmedUserBySlackID`, which also requires `slack_link_confirmed_at IS NOT NULL` and `is_active = true`, so an unconfirmed link or deactivated account resolves to no row and the action is refused. (The App Home open event carries no action: it resolves its opener with `ResolveSlackHomeLink`, the same predicate plus the link's generation.) Since uzi emails are unverified at registration, the link-confirmation DM click, not the email match, is what makes the mapping trustworthy against account-squatting. Approve/reject and answer submissions then ride `workersvc.SubmitInput`'s own ownership check (`GetRunByIDForUser`) as a second gate. A Slack answer carries no id of its own (PRD #88 M3), so *which question it answers* is a derivation, not a fact: binding it to "whichever question is open on arrival" would be an **arrival-time key wearing identity's clothes** (a reply written against Q1 that lands after Q2 opened would be mis-stamped Q2 by the server, re-opening the race). It is instead bound to the question it **follows**, ordering its `ts` against the question message's `ts` (`slack_run_messages.question_id` + `question_ts`); a reply predating the current card is refused, an unorderable pair fails closed, and a requeue re-uses the question id so the recorded `ts` still points at the original card. The body is the `{question_id, answers}` shape (`workersvc.AnswerBody`, marshalled by the `gateSubmitter` adapter in `cmd/server`), and the server re-checks the id against `runs.open_question_id`.
- **Content minimization, with five deliberate exceptions: the plan gate, the clarification question, milestone titles, (PRD #191) chat message content, and (PRD #4845) the live run card.** Slack messages otherwise carry status, repo path, issue number and title, MR link, and failure reason only; diff content never leaves `api`. Every dynamic forge- or worker-controlled field (issue title, repo path, failure reason, a linked account's label) is `EscapeMrkdwn`-escaped before interpolation so it cannot smuggle a link or `@mention` into trusted deep-link markup, and a separate `ScrubSecrets` strips known token-prefix patterns (the `secretscrub` families) from every such dynamic string. All five exceptions post only into the owner's own 1:1 DM, but they render differently. The plan body, the clarification question and chat content are whole-blob model-authored text on one **pipeline** (`ScrubSecrets` → whole-blob `SlackMrkdwn` render (PRD #292) → rune-safe truncate to Slack's 3000-char block limit → deep link, `UZI_PUBLIC_BASE_URL`/`public_base_url`, appended as trusted markup outside the truncated region); a milestone title is a single per-field `EscapeMrkdwn` + `ScrubSecrets` string; the live card's fields are per-field bounded literal text (below). All five share the **same limit**: only known token-prefix *patterns* are stripped, so a secret without a known prefix (for example one a model quotes verbatim) is not caught. The added exposure is Slack's cloud (retention, admin export, e-discovery) and that workspace's admin boundary, not other members.
  - **The plan body** (user-approved 2026-07-10, [PRD #41](prds/done/41-plan-revision-gate.md) Decision 10): every gated plan and each Request-changes revision, posted into the run's thread.
  - **The clarification question** ([PRD #88](prds/done/88-ask-user-clarification.md) Decision 9, `slacksvc.questionThreadBlocks`): headers, question text, and any suggested option labels/descriptions. Two specifics: the text is **attacker-influenceable in a directed way** (an injected repo file can steer what the lead asks), so the lead's prompt forbids asking for a credential (D-G); and the widening runs **both directions**, so the typed answer is `ScrubSecrets`-ed and length-bounded in `workersvc.SubmitInput` for every surface.
  - **Milestone titles** ([PRD #122](prds/done/122-milestone-structured-runs.md) M4): a `✓ N/M · working <title>` line carries a plan-authored, model-authored title, `EscapeMrkdwn`-escaped like the status fields, so it shades from metadata into content (part of why the count grew beyond two).
  - **Chat message content**, default-on wherever Slack is on ([PRD #191](prds/done/191-slack-chat-surface.md) Decision 10, `slacksvc/chatpost.go`): a `kind='chat'` run's turns stream back into the DM thread. Two specifics: the **second-order exposure** is broader than the run-state lanes, since the chat agent's read tools (`list_runs`/`get_run`/`get_run_messages`) are user-scoped but **not** kind-scoped, so a chat can be asked to quote an **`issue` run's** content (plans, diffs, tool output) into Slack (the run-state lanes for the five non-chat kinds are unaffected by chat itself; their root message is the live run card below); and the write direction is human-gated like the web Chat page, `start_run`/`propose_issue`/`cancel_run`/`steer_run` emitting **cards** whose button press (or Steer thread-reply), not the tool call, reaches `SubmitInput` through the presser's own connection (PRD #322).
  - **The live run card** ([PRD #4845](prds/done/4845-slack-live-run-card.md)): a run's root DM is a card edited in place (edits never notify). An active card is compact by default ([#4952](https://github.com/vtmocanu/uzi/issues/4952)): status, progress and percent, the current milestone and phase, the milestone plan block, the health flag and the deadline when shown (state, not telemetry, so Health = Card only still shows the flag), the PR link, the controls and the footer. The owner's opt-in `show_run_details` preference (`slack_notify_prefs`, default off, set on `PUT /api/me/slack/prefs`) adds the model-written now note, last activity (agent, tool, detail, time), start time, budget used of total, harness and model (observed, else configured), and tokens in/out and cost (metered usage only: `subscription` / `cost unavailable` otherwise, nothing without usage), all details-only fields. The finished card (with its usage line) and App Home are the same in both modes. The card writer reads the preference synchronously on each redraw through `CardDetailsStore` under its own 2 s deadline: a missing row, an unwired store or a failed read renders compact and the write proceeds (a lookup failure does not abort rendering). The lookup runs synchronously and the deadline cancels the read; the card update waits for the read to return, so a slow lookup can delay that update and the updates queued behind it, with no elapsed-time guarantee. After the upgrade an active card is redrawn compact on its next update, from a run event, a decision or routine reconciliation (the sweep re-checks a linked, notifications-on owner's active cards on a new event, a status or health change, or when the last check is over 10 minutes old), so an idle card may be redrawn at startup or shortly after. Both modes send to Slack, including: status, progress, milestone and phase, the plan; the health flag and the deadline when shown; the PR link; the footer's Updated time (which can follow activity, Now note and usage times); body lines with their timestamps and the harness where a line names it (e.g. limit waits); hold lines and the queue reason; the Extend button's value (start time, budget and extension data, or the park's timestamp and extension data in wall-park mode) when Extend is offered; the finished card's usage line; and App Home. It does not use the whole-blob pipeline: each untrusted field is cleaned (control and zero-width runes dropped), `ScrubSecrets`-ed, cut to a rune bound (now note 120, activity detail 200, repo, issue and milestone titles 150, model 60, short labels 60) and emitted only as literal `rich_text` or `plain_text`, never as mrkdwn. Its only links are app-built `<url|label>` context elements: the Open in uzi deep link, and the PR link only when the URL parses as `https` with a host, no userinfo and no format characters, and `ScrubSecrets` leaves it unchanged (otherwise no PR link), with an app-authored label. The now note and tool detail are model- or worker-authored, so a secret quoted verbatim is not caught. Every non-terminal card except an eval trial's or eval holdout's also carries (while its controls agree with the run, below) an owner-only **Cancel run** button behind Slack's confirm dialog ([PRD #4846](prds/done/4846-slack-card-controls.md), `slacksvc.CardActions`, a fifth `InboundMux` member for the `slack_card_*` actions). A press resolves the Slack-authenticated presser through `GetConfirmedUserBySlackID` and must come from that user's verified DM (`DeliveryVerifier.VerifiedDM`); `workersvc.CancelFromCard` then runs the same owner-cancel branch of `SubmitInput` as web and CLI (stop reason "cancelled from Slack") inside one run-locked READ COMMITTED transaction (worker, run, anchor and users rows) that re-checks run ownership, that the press's channel and message are the run's live, non-invalidated anchor, and that the presser's Slack id is the owner's confirmed, active, notify-on link. A forwarded copy, a replaced or older card or anyone but the owner is refused with a message only the presser sees, and a run with a result pending on its worker is refused with nothing discarded. The card's second control, **Extend** (a timed, non-interactive run within 15 minutes of its wall-clock deadline, or parked at it as **Extend … and resume**, with extending on and at least a minute of room), uses the same press path: `CardActions` also handles `slack_card_extend`, and `workersvc.ExtendFromCard` runs in the same card transaction as Cancel but takes the settings admission lock first (shared `pg_advisory_xact_lock_shared`, so a settings writer is waited for), then the run, anchor and users rows. It reads the maximum per extension from that transaction's settings rows, re-checks the run against the button's value (the extension total, the deadline's inputs or the park's timestamp, and the step `min(1 h, maximum, room left)`) and writes through the existing extend statements with those values as expectations, so a stale or replayed press matches no row. `CardActions` never edits the card: after COMMIT it only marks the run for the card writer's decision-priority refresh, and a refusal whose text promises a refresh (a changed time budget, a run that has since parked at its time limit) additionally asks the writer for one forced, paced redraw through `Notifier.RequestRefusalRefresh`. Gates, questions and steering stay in the thread replies.
- **Untrusted bodies render, not just escape** ([PRD #292](prds/done/292-slack-mrkdwn-rendering.md)). The whole-blob sites above (plus the judge/self-improve/schedule-paused notification body) run through `SlackMrkdwn` (`api/internal/slacksvc/mrkdwn.go`), a goldmark-AST CommonMark→mrkdwn renderer, in place of whole-blob `EscapeMrkdwn`. It is at least as safe: every text/code/raw-HTML node still passes through the same `slackutilsx.EscapeMessage` (so an injected `<@U123>` or `<https://evil|Open>` stays inert), a clickable `<url|label>` is emitted only from an `https://` link node with URL and label sanitized, and anything unrecognized (tables, images, raw HTML) degrades to escaped plain text. The trusted per-field chrome (repo path, titles, agent names, chips, deep links) stays on per-field `EscapeMrkdwn`.
- **One run read, one card writer, one edit budget** ([PRD #4845](prds/done/4845-slack-live-run-card.md)). The notifier builds the card from the same server read the web uses (`Handler.RunDetail` with `ForCard`, scoped to the owner even for an admin), through an allowlisted projection so nothing else reaches Slack. A single writer renders and edits each root card, and every Slack send first verifies the owner's current linked DM and active account. Card edits share one process-wide `chat.update` budget (40 per minute; gate, question and terminal changes before telemetry, a Slack 429 defers edits), checked inside the poster. A refused control press ([PRD #4846](prds/done/4846-slack-card-controls.md)) can ask for a forced redraw (`Notifier.RequestRefusalRefresh`), still written only by this writer: it is paced (due no earlier than the 20-second telemetry floor after the run's last write as of the request, one promoted request per owner per floor) and edits the root even when the stored fingerprint matches, unless the writer's in-memory sync record proves Slack already shows that render; any `chat.update` whose outcome is unknown taints that root's record until the root is replaced, and a restart forgets the record and any pending request. The card's controls are drawn from the same run row its DTO was built from, and only when that row agrees with the run context the card's status is shown from; otherwise the card has no action row and is re-read once after the 20-second floor through a one-shot writer wake (one pending per run, marked at status priority, which decision and terminal marks outrank; like any pass, its read restarts the telemetry floor and a failed re-read backs off).
- **App Home: a per-owner projection with a durable revocation ledger** ([PRD #4848](prds/done/4848-slack-app-home.md)). The Home tab is built from reads that already exist, the owner's Runs list and self usage (the web handlers' request-free cores, viewer bound to the owner, `IsAdmin=false`), plus one bounded read of open plan gates and questions so a decision older than the newest 200 runs still shows. It has the live card's allowlist and minimization (plain text, scrubbed, rune-bounded, app-built links only, no plan or question text, no per-row tokens or cost) and adds only the 7-day token and cost aggregate. Slack keeps the last view an app published, so clearing a Home that showed run data after an unlink, deactivation or relink needs a durable record of it. **One publisher goroutine** in `slacksvc` (`api` is a single replica, so one goroutine is one writer and the protocol takes no lock) runs every Home read, ledger write and `views.publish`; every other caller only enqueues. It writes the `slack_home_views` row, keyed by installation (`enterprise|team|app` of the bot token in use) and Slack id, **before** each populated send, in a fence statement that also re-reads the confirmed, active link in the same snapshot; the send follows only after that statement returns a row, so a revocation that committed before the read sends nothing, and one that commits after it can leave that one view on screen until the clear that follows. A row is lowered only by an acknowledged empty view when no populated request can still land, so the ledger over-approximates what Slack shows. **Clears are rechecked against the current link**: link changes (the linker, the override, deactivation) enqueue one, and a re-check at `api` start and every 5 minutes, driven from the table rather than memory, enqueues one for each row whose link no longer matches; every clear re-reads the row and the current link just before it sends, so a clear queued under an old link sends nothing when the current link owns the row. Any Slack identity without a confirmed, active link gets a static link-your-account view with no run data. The re-check claims only the current installation's rows (an `install_key` filter), so a Home in an installation whose token uzi no longer holds is not cleared, and opens delivered for another installation are ignored (see [Replacing the Slack app](docs/slack.md#replacing-the-slack-app)). Sends share one `views.publish` budget (80 per minute, clears admitted ahead of opens and opens ahead of change refreshes); Home reads and populated publishes are spaced 10 seconds per Slack id (the one hash-conflict re-run excepted), as is the best-effort link prompt for an id with nothing to clear; clears, including a clear's link prompt, are not. **Change refreshes**: the notifier's immediate-class card marks (state, health, gate and question transitions, a replaced anchor; never telemetry) also mark the run for the Home (`Notifier.SetHomeMarker`, which only enqueues). The publisher resolves the run to its owner and kind and looks the owner up in a process-local **viewer index** (owners whose populated Home it published or confirmed current on an open since start, at most 1000; a restart forgets it, and revocation never relies on it). It queues one coalesced change job per Slack id, carrying the installation, owner and link generation of its index entry (under another installation it is dropped before any read; if the Slack id's current link is no longer that owner and generation it publishes nothing and is handled as a recheck-clear request), and runs it through the same spaced, fenced, fingerprint-skipping refresh as an open at telemetry priority. **Thread links** (D8): a row links to its run's DM thread only when the owner's `VerifiedDM` is both the Slack id being published to and the channel of the run's live (non-invalidated) anchor, and a permalink for the full anchor triple under the installation is in a bounded cache (1000). Links are computed after the Home read and before the fence. A fill job queued after each refresh (a publish, or one skipped as unchanged) asks `chat.getPermalink` for the missing ones through its own 40-per-minute budget (at most 10 per refresh, one call per scheduling step so a queued clear goes first); an anchor move (`Notifier.OnAnchorMoved`) evicts the run's entries and discards any fill still in flight for it, and an installation change drops the cache.
- **Inbound rate limits, at two layers.** The Socket Mode receive loop ACKs every envelope before processing (Slack retries an un-ACKed one in ~3s), and a per-Slack-user flood window (20 events per minute) bounds thread replies, question buttons, form opens and submissions, and run-card button presses (counted by the interactive transport before a press takes its per-user lane; over the window a press is dropped silently). Separately, the two `/me/slack` endpoints that trigger an outbound DM to a caller-supplied Slack id (`PUT .../override`, `POST .../test-dm`) sit behind a dedicated per-user `mw.Limiter` (`SLACK_DM_RATE_LIMIT_MAX`/`_WINDOW`) plus a 30-second per-target DM cooldown in `slacksvc.Linker`, bounding both a DM-spam primitive and a member-id enumeration oracle.
- **The primary directive is unaffected.** Slack's actions on a run are approving, rejecting or requesting changes to a plan gate (feeding text back into the same planning session), answering a question, thread-steering, **Cancel run** and **Extend** on the live card (PRD #4846; Extend grants one capped step of wall-clock time, the same owner-authorized, audited action as on the web and CLI; a chat's own cards add start, steer and cancel, PRD #322), each submitted through `workersvc` under the owner's identity — a latency/authorization control, not a `main`-write capability. A wrongful approval can at worst produce a branch + MR, same as an approval from the web UI, and every one of the [four guardrail layers](#guardrail-layers-the-primary-directive) is untouched by this integration: Slack never holds a forge credential, never talks to a worker, and never reaches the agent's own context.
- **Per-class notification preferences are a notifier-side filter, not a new channel** (PRD #4849). An owner's `slack_notify_prefs` row (`GET`/`PUT /api/me/slack/prefs`) sets Ping me or Card only for the outcome, progress and health classes and Ping me or Off for automation (Digest only arrived for automation with PRD #4850 M2, in the next bullets). `slacksvc` classifies every post that is in the preference map (`notifyclass.go`) and decides in one place (`notifyprefs.go`) whether it goes out; each post is either classified or deliberately exempt, and root/card posts and replacements, gate-close edits, chat posts, ephemerals and link-confirm and test DMs are never suppressed. Decisions, owner-action holds, scope-capped or advisory-bearing completions and account notices are never held back, an unknown notification kind classifies as an account notice, and a missing or failed preference read posts as before. Card only skips the post but still runs the handler's bookkeeping as if it had been delivered, so switching back to Ping me does not re-post anything by itself (an old completion or health event that is independently redelivered afterwards follows the current choice), and it applies only to runs that have a live card. Off settles a durable automation notification as delivered with a `preference` suppression reason instead of retrying it. The master `slack_notify` toggle and the initial verified-DM check run first; an automation notice's preference read then comes before the final verified-DM check, whose verdict (no link settles, a transient failure leaves the row pending) is applied before the preference ([#4909](https://github.com/vtmocanu/uzi/issues/4909)).
- **Quiet hours defer through a reference store and a claimed, at-most-once summary** ([PRD #4850](prds/done/4850-slack-quiet-hours-digest.md), M1; the daily digest is the next bullet). Inside an owner's window (`slack_notify_prefs.quiet_start`/`quiet_end`, read in the zone Slack's `users.info` reports, fenced to the confirmed Slack id and falling back to UTC) the notifier replaces the post's own op with a write to `slack_deferred_items`: references only (run, kind, gate revision or question id, notification id), keyed so a repeat refreshes the row, never storing rendered text. The bound is 200 informational rows per owner (decision rows and the overflow row are not counted, so a decision is never evicted); older ones fold into an overflow count. Rows an in-flight send owns are never evicted, so a deferral during a send can leave the bound exceeded until the next deferral or the hourly repair. Markers advance as for Card only, an unknown deferral outcome holds rather than posts, and account notices never defer; decisions defer only on the owner's opt-in. A once-a-minute scheduler selects owners whose window is over and enqueues them to the notifier's single drain; the drain re-posts surviving decisions through the existing gate/question path, then claims a `slack_scheduled_sends` row (unique per user, kind and window-end slot, owned rows stamped in the same statement, fenced on an API boot id), revalidates every row, and posts one "While you were away" DM. `chat.postMessage` has no idempotency key, so the send is at most once: the claim commits as `sending` before the call, a scheduled-only HTTP/1.1 transport and a definite/ambiguous classifier decide whether a failure may be retried (up to three attempts) or is ambiguous and never resent, and restart recovery resolves a claim by state. Scheduled posts are paced inside the poster at the Slack call (1 per second per channel, 30 per rolling minute, `Retry-After` honoured). The master `slack_notify` toggle and the verified-DM checks still run first.
- **The daily digest and Digest only reuse that store and claim machinery** ([PRD #4850](prds/done/4850-slack-quiet-hours-digest.md), M2). `slack_notify_prefs.digest_at` (a minute-precision time, `digest_set_at` stamped when it changes) turns the digest on, and Automation = Digest only routes an automation notice to a `route = 'digest'` row in `slack_deferred_items` instead of a DM (a table CHECK requires a digest time while it is chosen, which the prefs handler maps to two 400 messages); a durable halt is settled with `preference_digest`. The routing policy lives in one place, `deferNotification` (called by `handleNotify`): a read that failed gives the defaults and posts, an error proven to have changed nothing posts, an unknown outcome holds. A digest is a second scheduler selector beside the quiet flush: each tick, only after a recovery of stale claims has succeeded in this process, it pages through every deliverable owner with a digest time, reads each in the owner's fenced zone, and offers the oldest due local date per owner (per-selector caps: 100 quiet-flush owners in the M1 rotation order plus 100 digest owners, oldest due first). The drain re-reads the owner's state, claims one `slack_scheduled_sends` row per local date (`kind = 'digest'`, the same unique key and states as a flush), and checks a 3 hour late cutoff immediately before the claim is marked started (the bound is on starting the send: final DM verification and send preparation can push the Slack request slightly past it, PRD D9); a digest past it, including an empty one whose reads cross it, is recorded `skipped_late` and its rows are released to the next one, and the drain drops an event older than the 48 hour lookback without recording it. Its data comes from reads that already exist: the App Home source (open decisions and the 7-day usage, `slackHomeSource` in `cmd/server`) for Waiting and usage, the finished-run query over a window whose start and end both sit 5 minutes behind their claims (so late-committing runs are not lost between windows) and the schedule-fire query over (the previous posted digest's claim, this claim] with no lag, because fires are read from the single overwritten `last_fire` and a lag would lose a schedule that fires more often than every 5 minutes (residual: a fire stamped before the claim but committed after the read, plus API/database clock skew), and the owned `route = 'digest'` rows, which a claim only owns when they are less than 7 days old at claim time. The per-line drain load per digest is bounded by what is displayed: 6 calls (the App Home data source among them, with its own queries) plus a base-URL lookup, at most 10 run-context reads for the finished lines, and one run-context and one title read for each notice that gets a Scheduled line (at most 30 per-line reads), all under a one-minute read timeout; notices past the line cap are counted in "N more in uzi" without a read and are still consumed by the send. A notice re-deferred onto a different route clears its failure stamps so the first-failure 7-day expiry cannot delete it before the digest that owns it. The per-owner overflow counter is bound to the rendered row (`slack_scheduled_sends.overflow_item_id`), so a send subtracts only from the counter it rendered, and the sweep that deletes counters waits for a successful recovery. The digest is not held by quiet hours and posts through the same scheduled pacer and at-most-once classifier as the flush.
- **Fails safe when unconfigured.** With Slack disabled (the default) or either token absent, the manager idles and every other surface behaves exactly as before — nothing here is a hard dependency of the run lifecycle.

## Chat with uzi (the fifth surface)

uzi's fifth surface is a conversational one: a **Chat** page, and since PRD #191 a **Slack DM** to the bot (see the Slack section above), where a user talks to an agent that knows uzi's own source, can investigate the user's runs, and can draft forge issues or start runs the user confirms. It adds **no new service and no new trust boundary**: chat rides the existing worker/run machinery as a third run **kind** (`runs.kind = 'chat'`), the same way `ci_fix` did as a second kind. Full design rationale is in the PRD (`prds/done/39-chat-agent.md`); user-facing usage is [docs/chat.md](docs/chat.md). The short map:

- **Chat is a run kind, not a new service.** A conversation is one `chat` run: `repo_id`/`issue_iid`/`branch` all NULL (`runs.repo_id` was made nullable, with `runs_kind_shape` enforcing the all-NULL shape for chat and the existing NOT-NULL shape for every other kind). The first user message and every follow-up are ordinary `run_user_inputs` (`kind='follow_up'`) rows — the initial message is atomically seeded into `run_user_inputs` by `CreateChatRun` so a chat can never exist without its first message — and the whole conversation streams through the same persisted-first `run_messages` → `/api/ws` pipeline (with REST replay) as any run. Chat runs are excluded from the board, the runs list, and the admin runs list (they have no repo/issue), but an individual chat is still openable owner-or-admin via the run view (`GET /api/runs/:id`).
- **A dedicated claim lane, narrower credentials.** The worker polls an independent chat claim lane (`POST /api/worker/runs/claim?lane=chat`) alongside its run slot, so a chat is served concurrently with an executing run (up to `WORKER_CHAT_SESSIONS`, default 1) without queueing behind a long run. Chat is cheap to hold (no clone, worktree, or provisioning). The chat claim payload is a **separate `ChatClaimPayload` that structurally cannot carry a forge PAT** (the `ForgePAT` field does not exist on it), one tier narrower than a run claim. A chat needs no repo and no forge connection: a user with only an Anthropic token can still chat.
- **`ChatRunner`, not `RunRunner`.** Chat has its own slim runner (claim → session loop → complete) with no git/clone/push/MR spine. The `ChatExecutor` runs the SDK session at the baked source under a **deny-by-default tool surface**: `tools` restricted to `Read`/`Grep`/`Glob` plus the uzi MCP tools (not `allowedTools`, which does not confine under `bypassPermissions`), with `disallowedTools`, `settingSources: []`, the Bash deny-hook, and the **path-guard hook rooted at `/opt/uzi-src`** (the load-bearing protection is the outside-root deny, since the token file lives outside the baked root, plus the `/proc` deny closing the one non-Bash egress for `CLAUDE_CODE_OAUTH_TOKEN`). No Bash, Write/Edit, WebFetch/WebSearch, or subagents. Lifecycle is idle-bounded + per-turn wall-clocked + turn-capped (server-enforced from persisted inputs); an idle sweep replaces the global `RUN_TIMEOUT`. An idle-ended conversation is resumable via **Continue** (a new chat run carrying `resume_of_run_id`).
- **Baked source, never a clone.** uzi's own source is copied into the worker image at build time to `/opt/uzi-src` (read-only, root-owned) with a `BUILD_INFO` stamp, so the agent's answers match the *deployed* version exactly and need no PAT and no network, the same bundle-at-build discipline the docs section uses. This moved the agent image's build context to the repo root with a per-Dockerfile ignore that hard-excludes `.env*`, `.git`, `inspiration/`, and `node_modules` (committed history is never baked).
- **uzi tools are an in-worker MCP server** (`agent/src/uzi-tools.ts`, the `signals.ts` precedent): `list_runs`/`get_run`/`get_run_messages` read the worker's **own user's** runs (user-scoped worker endpoints `GET /api/worker/chat/runs*` filtering by the authenticated worker's `user_id`, never a bare run id, so a foreign id is a 404), and `propose_issue` drafts on the **current** chat run only (closure-scoped) and **never writes the forge**. All forge- and model-derived text the read tools return is wrapped in an **untrusted-evidence fence** with a per-call CSPRNG nonce in the closing sentinel, the same posture `ci_fix` uses for job logs. `start_run` and, since PRD #322, `cancel_run`/`steer_run` each emit a **card only** (`run_request`/`cancel_request`/`steer_request`) and make no mutating call, so the run write happens on the human's click or Steer thread-reply through the presser's own connection, resolved against the owner-scoped `SubmitInput` (no new endpoint, run kind, or migration).
- **Issue creation is structurally human-gated.** `propose_issue` persists a `pending` `issue_proposals` row and emits a `proposal` run_message rendered as a card (browser, and PRD #191 a Block Kit card in Slack); only a human Create click (`POST /api/chats/:id/proposals/:pid/confirm`, or the Slack button through the lifted `ConfirmProposalForUser`) executes `Forge.CreateIssue` via the user's own connection (forge-first, PAT-redacted, forge-rate-limited). Confirm is **claim-first** (atomic `pending → confirming`, revert on failure) so a double-confirm creates one issue; a stuck-`confirming` row is swept back to `pending`, with a boot-time clamp keeping the sweep timeout above the forge HTTP timeout so a slow confirm is never reaped into a duplicate.
- **The primary directive is unaffected.** Chat holds no forge credential and has no git access; the worst it can do is draft an issue the user must click to file. Every guardrail layer is intact — `settingSources` stays `[]`, the deny-hooks still fire, and no PAT is ever in reach of the chat agent. Named residual (unchanged from the run surface): `CLAUDE_CODE_OAUTH_TOKEN` is in the agent's env, but chat's no-Bash/no-network/no-`/proc` surface is strictly stronger than a run's, so a prompt-injected chat has no egress channel for it.
- **Slack is a second entry point to the same chat** (PRD #191). A top-level DM opens a `kind='chat'` run through the identical service verbs the web uses; nothing kind-scoped forks (no new run kind, claim lane, or credential). The composite web-handler operations (proposal confirm, run start) were lifted into `workersvc` (`ConfirmProposalForUser`, `StartRunForUser`) so both surfaces share one claim-first, ownership-scoped, PRD-gated path; the `start_run` tool lands in web chat in the same change. Turns stream back into the DM thread (content-widened per the Slack section); proposals and start-run requests render as Block Kit cards in a `slack_chat_*` action namespace whose Create/Start click performs the write through the presser's own connection. The per-user chat spend limiter is shared across web and Slack, and the run-affecting verbs keep riding `workersvc`'s ownership checks, so a forged card value can only act on the presser's own runs.

## The uzi CLI: a second API consumer

Until PRD #64, `web` (browser + session cookie) was the API's only caller.
The `uzi` CLI (`api/cmd/uzi/`, same module as `api`) is a second one, driven
identically by humans and agents over a different credential against the same
JSON API. It adds **no new service and no new inbound port**: it is an
outbound-only client of `api`, like a browser. Usage is
[docs/cli.md](docs/cli.md); full rationale, including the security audit that
closed the scope-ceiling gap below, is in the PRD (`prds/done/64-uzi-cli.md`).

`uzi tui` (PRD #112, `api/cmd/uzi/tui_*.go`) is a full-screen view over that same
client (live runs board, run-detail split with a per-agent lane rail and
transcript, run-level steering). It adds **no endpoint and no service**: every
read and write is a call the plain CLI already makes. Its one new capability is a
Bearer-authenticated subscription to `/api/ws`, which required moving that route
from the cookie-only group into `RequireUser` with `websocket.Accept`'s options
untouched (see the ws section for why the same-origin rule still covers both
credential paths). It lives in `package main` because Go forbids importing a main
package and the sanitize/render helpers it reuses live there
([prds/done/112-uzi-tui.md](prds/done/112-uzi-tui.md)). The plain `--json` verbs
remain the agent-facing surface, unchanged.

The CLI can hold several credentials as **named contexts** (`uzi context …`,
PRD #427), switching which one a command uses via a flag, env var, or sticky
default. This is purely client-side selection of which stored `{URL, token}` pair
a command sends, with no server, API, or scope change; authority is still the
token's server-enforced scope. See
[Config and credentials](docs/cli.md#config-and-credentials).

- **One new credential, one new middleware.** A `cli_tokens` row (`uzc_`
  user-scoped / `uza_` admin-scoped, sha256 at rest, mirroring the worker
  join-token posture) is presented as `Authorization: Bearer …`.
  `mw.RequireUser` dispatches on whether that header **parses** as
  `Bearer <non-empty>`, never on bare presence and never "try cookie, fall back
  to Bearer", so a request takes exactly one path: a parsing Bearer header goes
  CLI-token-only (no CSRF), anything else goes through `RequireAuth` cookie+CSRF,
  byte-identical to before. Both populate the same `userKey`, so no handler
  changed to gain a CLI-reachable route.
- **The route swap is enumerated per route, not per group.** Only the routes a v1
  CLI verb needs were moved onto `RequireUser` (`GET /api/auth/me`, the
  `/api/runs` read+input routes including `/review`, `GET /api/repos` + `POST
  /api/repos/{id}/runs`, `GET/DELETE /api/workers`, the 9 admin GETs). Everything
  else (`POST /api/workers`, `/api/me/cli-tokens`, `/api/vault/*`, `/api/forge/*`,
  `/api/me/secrets/*`, every admin write) stayed cookie-only, since swapping whole
  groups would have widened what a stolen CLI token could do. See the PRD's
  route-disposition table. Issue #3504 later adds `GET /api/vault/status` and
  `POST /api/vault/unlock` to `RequireUser` for `uzi vault status` and
  `uzi vault unlock`; lock and passphrase creation remain cookie-only. Unlock
  retains the authenticated per-user limiter shared by cookies and CLI tokens.
  See [the vault threat model](docs/vault-threat-model.md#cli-unlock-authenticated-guessing-and-key-custody)
  for the accepted guessing surface.
  PRD #4849 adds `GET`/`PUT /api/me/slack/prefs` to `RequireUser` for `uzi
  settings slack get|set`; both are own-user only, and the `PUT` also refuses an
  `admin_ro` token (403), since that token class is read-only.
- **`scope` is a ceiling, enforced in the middleware, not just at `/api/admin/*`.**
  `RequireAdminRO` is a plain `user.IsAdmin` check; the real control is upstream in
  `RequireUser`, which gives a CLI token whose `scope != 'admin_ro'` a **copy** of
  the user row with `IsAdmin=false`. Every owner-or-admin handler outside
  `/api/admin/*` that reads admin-ness live (`GetRunForViewer`,
  `ListRunMessagesForViewer`, `GetReviewForTarget`) degrades to owner-only for
  free. This is the fix a security audit added mid-design: an earlier draft checked
  scope only under `/api/admin/*` and would have shipped an admin's everyday token
  able to read every user's run transcripts.
- **`apitypes` (`api/internal/apitypes/`) is a stdlib-only leaf.** The CLI imports
  handler DTOs through it rather than `internal/handler`, so the binary never drags
  in `chi`/`pgx`; a test runs `go list -deps ./cmd/uzi` and fails if either
  appears. The api↔web JSON wire contract for the hot DTOs is pinned the same way:
  `fixtures/api-contract/` holds a Go-recorded `zero.json`/`full.json` per DTO,
  checked by a Go half (byte-equal marshal + `DisallowUnknownFields`) and a TS half
  (`web/src/lib/apiContract.test.ts`), so a drift reddens exactly that side's gate.
- **Browser login is poll-based, not a loopback listener.** `uzi login` generates
  a PKCE verifier locally, sends only its challenge to `POST /api/auth/cli/start`,
  prints a `user_code` plus a `/cli-auth?request=` URL, and polls
  `POST /api/auth/cli/poll` until a human approves in an already-authenticated
  browser tab (via this instance's login method, password or OIDC). No token is
  minted at approve; the poll mints it, claim-first (`UPDATE … WHERE
  status='approved' … RETURNING`) so two racing polls can't both mint from one
  approval. This avoids a loopback-listener design (a session JWT in a URL,
  SSH-hostile, LAN-exposed binding heuristics).

## Docs

The `/docs` section (`web/src/pages/Docs.tsx`, `web/src/pages/DocPage.tsx`)
renders the repo's own `docs/*.md` in-app, bundled at build time via a Vite
glob (`web/src/lib/docs.ts`) rather than served from an API or duplicated
into `web/`, so the in-app copy can never drift from the repo copy. See
[docs/README.md](docs/README.md) for the frontmatter contract and how to
add a page, and the PRD (`prds/done/7-docs-section-webui.md`) for the design
rationale.

- **Audience-gated visibility.** Every doc carries a leading-fence
  frontmatter block (`title`, `order`, `audience`); `audience` decides where a
  page appears (see the role-aware index below), ordered by `order`.
  `design`/`contributor` pages (and anything with missing or malformed
  frontmatter) stay repo-only, so adding a page is self-describing and never
  touches `web/` code.
- **No new trust boundary.** `/docs` is public (no auth) — the content is
  non-secret and already world-readable in the repo, and onboarding docs are
  needed before a user can do anything else. `react-markdown` renders
  without `rehype-raw`, so raw HTML in a doc stays inert rather than needing
  a sanitizer; content is repo-reviewed, not user- or model-supplied.
- **Role-aware index (issue #75).** `audience: user` pages are listed, routed
  and searched for everyone; `audience: operator` pages additionally for admins
  (`me.is_admin`), in an "Admin / operator" section. Presentation-only, not a
  trust boundary: every `docs/*.md` is already eager-bundled to every browser, so
  the `is_admin` gate filters the index/routing/search, not what is downloaded.
- **Link rewriting.** A relative link to another in-app-routable page becomes an
  in-app route (`/docs/:slug`) — `user` pages for everyone, `operator` pages for
  admins (`rewriteHref(href, isAdmin)`); a link to a repo-only file (`../CONTRIBUTING.md`,
  a `design`/`contributor` doc) rewrites to the pinned GitHub blob URL instead
  (`REPO_BLOB_BASE`, `web/src/lib/docs.ts`). `#anchor` fragments are preserved
  either way.
- **Build-time validation gate.** `web/scripts/check-docs.mjs` runs ahead of
  `npm run build` and fails on missing/invalid frontmatter, a missing or
  duplicate `order` among `user` or `operator` pages (each its own namespace), a
  broken relative link (doc→doc or doc→img), reference-style links, or an
  oversized `docs/img/*` file; it warns (without failing) on a `user` page over
  the 60-line house-style budget.
  It runs both locally (ahead of `npm run build`) and in CI (`validate-web`
  runs `task check-docs:web` too, PRD #52), so a broken doc fails the pipeline as
  well as the local build.

## Deployment: compose (laptop) and k8s

uzi has two deploy topologies for the **same** services and trust boundaries. The
compose stack above is the laptop MVP; PRD #52 adds a k8s deployment to a
**dev cluster** via **ArgoCD** GitOps, the way the rest of the
platform is deployed. The release/deploy runbook is [deploy/README.md](deploy/README.md);
the design rationale (Decision Log, the compose→chart adaptations) is
`prds/done/52-cicd-argocd-deploy.md` — this section is the map, not a duplicate of it.

- **compose** (`docker-compose.yml`) — `web` + `api` + `db` (`postgres:18.7`) +
  the opt-in `agent`, secrets from `./.env`, published to `127.0.0.1:8080` only.
  The path this whole document otherwise describes.
- **k8s** (`deploy/chart/`, an umbrella chart) — `web` (Deployment/Service/
  Ingress) + `api` (Deployment/Service/NetworkPolicy) + a **CloudNativePG
  `Cluster`** (the upstream `cluster` chart as the `postgres` subchart) in place
  of the `db` container + `InfisicalSecret`s for runtime secrets and the Harbor
  pull secret. Per-cluster values (in a private GitOps repo, `apps/uzi/values/<cluster>.yaml`) carry the
  public host, `FRONTEND_ORIGIN`, `TRUSTED_PROXIES`, and the CNPG image/storage,
  layered over the cluster-agnostic `deploy/chart/values.yaml`. ArgoCD deploys a
  **multi-source** app (the private GitOps repo's `apps/uzi/`): the released chart
  from an OCI registry + these values from that GitOps repo. Public URL
  `https://uzi.example.com` behind ingress-nginx (a wildcard-TLS domain). The
  `api`/`web`/chart triple is versioned Model B (chart `version` ==
  `appVersion` == the release git tag; see the runbook) — the **worker** image
  tag is deliberately decoupled from that lockstep (PRD #422; see
  [Worker image tag](#worker-image-tag-decoupled-from-appversion-drained-instead-of-hard-killed-prd-422)
  below). **Optionally** (PRD
  #58, off by default — `workers.enabled: false`) a `uzi-controller`
  Deployment and a dedicated `uzi-workers` namespace it renders hosted worker
  pods into; see [Worker controller](#worker-controller-k8s-only) below.

**Trust boundaries are unchanged by k8s.** The same three boundaries hold: `web`
is still the sole entry point (now the ingress → web Service, still same-origin,
no CORS); `api` is still the sole holder of secrets/keys and makes the same
outbound forge calls; the worker is still outbound-only over the Bearer join
token. The k8s deployment adds **no** new secret-bearing surface beyond
Infisical-sourced env, and every [guardrail layer](#guardrail-layers-the-primary-directive)
is untouched — `main` protected, worker holds the PAT, agent never gets network
git.

Two adaptations are load-bearing and worth stating here (full detail in the PRD's
"K8s-specific adaptations"):

- **X-Forwarded-For: append in k8s, overwrite in compose.** In compose the web
  nginx sets `X-Forwarded-For: $remote_addr` (overwrite) because its immediate
  client *is* the browser (see [Trust boundaries](#trust-boundaries) above). In
  k8s the immediate client is the ingress-nginx controller, so the chart's web
  nginx **appends** (`$proxy_add_x_forwarded_for`) with ingress-nginx as the
  outermost overwriting hop — overwriting there would collapse every user into
  one per-IP auth rate-limit bucket and lose client IPs in audit logs.
  `TRUSTED_PROXIES` is the pod CIDR (e.g. `10.244.0.0/16`) so the api
  reads the real client IP from the appended chain. The compose behavior stays
  overwrite; the chart toggles this per-deployment.
- **api NetworkPolicy (default-deny ingress, web pods only).** The cluster is a
  **shared** one — other tenants run arbitrary dev code on it —
  so a per-IP rate limit that trusts XFF from the pod CIDR is only safe if a rogue
  pod cannot reach the api directly to forge `X-Forwarded-For`. The chart's api
  NetworkPolicy allows ingress **only from the web pods** on `:8080` (an L3
  connectivity control, distinct from the XFF-trust value above), closing the
  direct-to-api spoofing path. A sibling app on a non-shared mgmt cluster has no
  such policy; uzi needs it. Its one operational wrinkle —
  default-deny also drops kubelet probes, so `api.networkPolicy.probeCIDRs` must
  be set to the node CIDR on Antrea — is documented in the runbook and values.

**The api is a hard singleton** in both topologies (compose runs one container;
the chart pins `replicas: 1` + `strategy: Recreate` + a generous `startupProbe`).
Three independent reasons it cannot run >1 replica today: the forge poller and
run sweeper hold single-goroutine in-memory state (two replicas double-poll and
double-sweep), the Slack Socket Mode manager would double-handle events, and
`store.Migrate` runs goose at boot with **no advisory lock** (two pods booting
concurrently race the migrations). `Recreate` (not `RollingUpdate`) ensures the
surge never briefly runs a second pod. The api is documented as
non-horizontally-scalable this release; `web` is stateless and runs 2 replicas.

**Laptop workers need no published image change.** The per-user worker stays
available as a local, opt-in `docker compose --profile agent` process on user
machines, and a laptop worker still points at `https://uzi.example.com`
and joins through the ingress unchanged (the remote-worker posture the [worker
trust boundary](#serverworker-trust-boundary) and
[docs/proc-hardening.md](docs/proc-hardening.md) anticipate). What changed
under PRD #58: there is now a published worker image too
(`.../uzi/agent-{base,jvm}:<tag>`, built on every `v*` tag), and an optional
in-cluster alternative — see the next section.

### Runtime web modules (PRD #4686)

Operators can add trusted UI modules to the web app without rebuilding the web image. The list is deployment configuration (chart `web.modules[]`, or the compose generator `scripts/web-modules-gen.py`), rendered into files the `web` nginx reads at start: `/modules.json` (the public list the SPA fetches) and one `location ^~ /modules/<id>/` proxy per module, resolved at request time. The SPA registers each module with the Module Federation runtime and loads its page on first visit; failures stay on that page. Module discovery and asset serving do not involve the `api`. The api dedicated to modules is per-user storage (issue #4784; modules still hold the signed-in user's full authority over every other API): cookie-only `GET`/`PUT`/`DELETE /api/modules/{module_id}/user-data`, one revision-checked JSON document per module id per user, where the module id is a namespace in the user's own account, not a permission (see [docs/web-modules.md](docs/web-modules.md#per-user-storage)). There is no new privilege or credential, and no trust boundary beyond the module itself, which runs with full page authority as the signed-in user and is the operator's trust decision (`/modules.json` and module files are unauthenticated). Module locations drop session headers and the upstream's cache, cookie and security headers, and the CSP stays `script-src 'self'`. Operator reference: [docs/web-modules.md](docs/web-modules.md); module authors: [docs/web-modules-dev.md](docs/web-modules-dev.md); rationale: [prds/done/4686-runtime-web-modules.md](prds/done/4686-runtime-web-modules.md).

### Worker controller (k8s only)

**PRD #58** adds one new, deliberately small component: `uzi-controller`, the
only thing in uzi that ever holds a kube-API credential — `api` holds none and
must never hold one (the spec constraint this component exists to satisfy).
Shipped in the chart but **off by default** (`workers.enabled: false`); see
[docs/hosted-workers.md](docs/hosted-workers.md) for the user-facing feature
and [deploy/README.md](deploy/README.md#hosted-workers-prd-58) for turning it
on.

- **Scoped to two empty namespaces, one of them privileged.** Its ServiceAccount
  carries a `Role` bound to the dedicated `uzi-workers` (**restricted**-tier)
  namespace holding nothing but hosted worker objects, plus, when the docker tier
  is enabled, a second `Role`+`RoleBinding` into a dedicated `uzi-workers-docker`
  namespace running `pod-security.kubernetes.io/enforce: privileged` (PRD #83 M3).
  The privileged tier is a recorded deviation from the PRD's `baseline`-namespace
  intent: the cluster's k8s/containerd versions are below what pod user namespaces
  need, so the userns remap inside the `docker:dind-rootless` image is the security
  property instead. Isolating that tier in its own empty namespace is what bounds a
  compromised controller (a `Role` that can create pods can mount any Secret and
  impersonate any ServiceAccount already there, so the emptiness, not the RBAC
  verbs alone, is the fence), plus its own default-deny `NetworkPolicy` (external
  egress is the named [PRD #50](prds/50-llm-egress-proxy.md) residual).
  **The two tiers' external egress is OPPOSITE, and a probe that does not name the
  tier is uninterpretable:** the **restricted** tier enforces an FQDN allowlist
  (`worker-fqdn-egress.yaml` over the `worker-networkpolicy.yaml` default-deny
  floor) at the IP level: Antrea permits TCP only to the addresses learned from
  the allowlisted DNS names, so other hosts sharing those addresses stay
  reachable (the accepted residual in
  [ADR-0285](adr/0285-worker-egress-tier-trust-model.md); L7 enforcement is
  #1651). The names are `cache.nixos.org`, the forge (derived from
  `FORGE_ALLOWED_BASE_URLS` through one chart value `forge.allowedBaseURLs`, since
  [PRD #808](prds/done/808-worker-egress-single-source.md), so the SSRF allowlist
  and the FQDN list cannot drift), `*.anthropic.com`, `api.openai.com`,
  `chatgpt.com` and `auth.openai.com` (the Codex API, ChatGPT-subscription
  backend and OpenAI auth host, PRD #1106 D12 — fleet-wide, since
  the allowlist is a namespace-level policy with no per-harness split, so a
  worker that only ever runs Claude still carries these three), `search.devbox.sh`,
  `api.github.com` (the devbox/nixpkgs resolver host), and the CNPG chart's OCI pair
  (`ghcr.io` + `pkg-containers.githubusercontent.com`); `codeload.github.com`, at other
  addresses, is **blocked** there (**TIMEOUT**). The **docker** tier reaches arbitrary
  internet hosts by design (`0.0.0.0/0`-except-in-cluster, `worker-docker-networkpolicy.yaml`),
  [PRD #50](prds/50-llm-egress-proxy.md)'s residual, not a broken control. A
  docker-tier reading looks exactly like a broken restricted-tier allowlist, so
  **check `uzi admin workers` → `docker:` (true = docker tier = broad egress)
  before concluding anything about egress enforcement, and re-measure on the
  restricted tier.** A build-time completeness guard (`scripts/assert-chart-render.sh`,
  in the `helm-chart` CI job) fails the render, naming the missing host, if any
  canonical worker destination is absent from the rendered restricted-tier
  allow-list. Both namespaces' Roles carry the same pinned-minimal verbs:
  Deployments/PVCs create/list/patch(Deployments only)/delete; Secrets
  **create/delete only** (no `get`/`list`, so the controller writes each join token
  once and can never read one back). No pod access, in either namespace. See
  [ADR-285](adr/0285-worker-egress-tier-trust-model.md) for the two-tier egress
  trust model.
- **Outbound-only, like a worker.** The controller authenticates to `api`
  with its own bearer credential and polls a controller-facing endpoint for
  desired state; there is no inbound port on the controller and `api` never
  dials it — the same direction of trust as the worker protocol above, just a
  second, differently-scoped credential.
- **Stateless.** Desired state lives in Postgres, observed state in the
  cluster; every poll reconciles the two from scratch, so a controller or api
  restart loses nothing.
- **The join token still never rests server-side in plaintext** (Decision 3):
  `api` seals it as a delivery buffer, the controller writes it into the
  worker's Secret as a **file** mount (never `secretKeyRef` — the same
  `/proc/<pid>/environ` leak class [docs/proc-hardening.md](docs/proc-hardening.md)
  closes elsewhere), and `api` destroys its own sealed copy only once the
  worker actually authenticates with it — proof of delivery, not a
  controller-asserted claim. Residuals (plaintext in etcd for the worker's
  lifetime; the pending buffer's own TTL) are documented in
  [docs/vault-threat-model.md](docs/vault-threat-model.md#hosted-worker-join-tokens-prd-58).
- **TLS on this hop, not an ingress.** The controller and every hosted worker
  dial `api`'s TLS listener directly (see
  [Server/worker trust boundary](#serverworker-trust-boundary) above) — there
  is no ingress in front of `api` for this traffic.
- **Provisioning is user-triggered, not autoscaled.** A user clicks
  "Provision" in Settings → Workers; the controller then renders that one
  worker's Deployment/Secret/PVCs and keeps it running until deleted.
  Spawn-on-queued-work and scale-to-zero remain deferred — see
  [Not yet in scope](#not-yet-in-scope) below.

Full design rationale — why a dedicated controller rather than the api, the
RBAC verb-by-verb reasoning, the namespace/NetworkPolicy split, and the sizing
presets — is `prds/done/58-hosted-k8s-workers.md` (its Decision Log especially). The
docker tier's own privileged-namespace ruling (Q-B) and Decision 3's
separate-mount-namespace invariant are recorded in
`prds/done/83-docker-capable-worker.md`. Decision 3 is amended by
[ADR-3153](adr/3153-runner-shared-pvc-subpath.md): the dind sidecar still
mounts none of the join token or `/nix`, and from #3153 it mounts only the
`runner-shared` subPath of the worker `data` volume (the run working directory
at `/data/runner`), never the whole volume. That is a mount-view property; it
does not bound rootful dind device reach.

New persistent workers preselect the admin `hosted_default_size` (shipped default
large; the provision API still requires an explicit size); new ephemeral workers
default to the admin `ephemeral_default_size` (shipped default medium), which a
chart `workers.ephemeralDefaultSize` or `UZI_EPHEMERAL_DEFAULT_SIZE` value pins and
locks. The decision, partial supersession,
capacity cost, and preservation of existing stored sizes are recorded in
[ADR-2240](adr/2240-hosted-worker-default-size.md).

Sizes themselves live in the api's `worker_sizes` table as integers (CPU and
memory request and limit, data and DinD disk). The api seeds and refreshes the
shipped sizes at boot, and admins edit, add and remove sizes on **Admin →
Workers**; the default-size settings may name any existing size, while the env
and chart overrides stay limited to shipped names because they are validated
before the table exists. The integers ride inline on each `DesiredWorker`, and the
controller resolves a worker's resources from them, falling back to its
compiled-in presets only when they are absent. It refuses values above its chart
ceilings and reports `size_refused` or `pvc_rejected`, which surface in Admin
health. A size a worker or a default-size setting references cannot be deleted.
See [ADR-4213](adr/4213-admin-worker-sizes.md) and
[PRD #4213](prds/4213-admin-worker-sizes.md).

**Codex on a hosted worker needs a third identity, and that is opt-in.** The
restricted-tier namespace above starts every worker single-uid, which is one
identity short of what the Codex harness's fail-closed launcher requires (a
trusted `worker`, a credentialed `runner`, and a command-executing
`runner-cmd`). An opt-in chart knob (`workers.uidSplit.enabled`) reuses the
uid-split mechanism the image already ships for compose, starting the
`worker` and `seed-nix` containers root with a fixed capability set so the
existing entrypoint establishes the split before dropping to `worker`; the
kube-native worker namespace's PodSecurity `enforce` tier moves from
`restricted` to `baseline` only while it is on. A second knob
(`workers.codex.commandSandbox`) sets the command sandbox's Landlock mode:
`off` (never applied, relying on the uid split alone, the default),
`required` (fail closed on a kernel without it) or `best-effort` (applied
where available, unconfined otherwise). A worker advertises the Codex
capability only when the split is active and the configured mode can run a
command on this kernel; otherwise it never
claims a Codex-indicating run, which stays queued instead. See
[PRD #1493](prds/done/1493-codex-k8s-uid-split-profile.md) for the full design and
Decision Log, and [docs/configuration.md](docs/configuration.md#controller)
for the operator-facing knobs. See [ADR-1106](adr/1106-codex-harness.md) for
the Codex harness's own execution design; automatic issue harness selection
is recorded separately in [ADR-2853](adr/2853-automatic-issue-harness-labels.md).
ADR-1106 covers the app-server architecture,
capability owners, and the untrusted-construction boundary the uid split
exists to satisfy. See [ADR-0285](adr/0285-worker-egress-tier-trust-model.md)
for the two-tier egress trust model the Codex hosts above (restricted-tier
allowlist) were added against.

**A Codex command's tmp and cache no longer accumulate in the writable layer,
and removal is owned by the trusted supervisor, not the command itself.** The
per-command tmp still lives in `/tmp` (the writable layer) while a command
runs, but it and the per-run cache are now removed (fd-safe, fail-closed)
after the command drains or at run end, with leftovers reaped at startup, so
they no longer accumulate the way they used to. Every Codex model-authorized
command still gets a fresh `HOME=TMPDIR`, but the `uzi-codex-supervisor`
binary (not `os.RemoveAll`, which cannot delete a Go module cache's read-only
directories as their non-root owner) creates, liveness-locks, and removes
that tmp through a dedicated fd-relative, no-follow tree-removal primitive
(`internal/safetree`) once a confirmed drain proves it is safe. A worker-only
emptyDir, `codex-cmd-cache`
(`/var/cache/uzi-codex-cmd`; the docker lane's run working directory is no longer
an emptyDir, see [ADR-3153](adr/3153-runner-shared-pvc-subpath.md)), gives each run's Codex commands a real
`GOMODCACHE`/`GOCACHE`/npm cache instead of re-downloading every command, held
by a uid-10003 holder process for the run and released only on an attested
drain; a startup orphan reaper (`--reap-orphans`) sweeps anything a crash or an
unconfirmed drain left behind, gated on a kernel process-table proof that fails
closed. The cache is a storage/performance boundary, not a trust boundary; see
[ADR-1598](adr/1598-codex-command-storage.md) for the full mechanism, the
supersession of `specs/ai.md`'s "only remaining emptyDir" sentence (the
cache is a worker-only emptyDir; since #3153 the docker lane no longer adds the run-workdir emptyDir),
and the pending hosted-worker ephemeral-request
measurement, which is issue #1598's own post-deploy check (issue #225 is
unrelated node image accumulation).

#### The isolated research lane (PRD #1906)

A third, **off-by-default** worker namespace (`workers.isolatedLane.*`, default
`uzi-workers-isolated`) for runs bound to an admin-managed site list, plus
`uzi-fetcher`, the only path by which such a run reads web content. It is a
different boundary from the two tiers above: their egress is an FQDN allowlist
that is IP-level, so it cannot say "this vendor's documentation host, and not the
other sites on its CDN"; the lane instead removes the general network client and
puts a per-URL check in front of the one path left. Operator view:
[docs/isolated-research-lane.md](docs/isolated-research-lane.md); rationale and
the invariants a change must keep: [ADR-1906](adr/1906-isolated-fetch-lane.md).

- **Lane pods have no internet.** A default-deny `NetworkPolicy` admits DNS, the
  api's worker port, `uzi-fetcher`, and the model destinations by exact name on
  TCP 443: the model host (`api.anthropic.com`) and any operator-listed provider
  gateway hosts (`workers.isolatedLane.providerHosts`, empty by default), through
  the same Antrea or OVN provider as the standard tier (Antrea: one FQDN Allow per
  name after every Drop; OVN: one `dnsName` Allow per name before the final Deny).
  It honours neither `allowWebService` nor `extraEgress`. The controller
  renders `Isolated` workers into the lane namespace, relays the fetcher's CA in
  the worker's own token Secret, and refuses to start when the lane is
  half-configured or shares a namespace with itself, the standard tier or the
  docker tier.
- **`uzi-fetcher` is its own Deployment** (`api/cmd/fetcher`, the api image's
  second binary), in the release namespace, so untrusted content is never parsed
  in the process that holds the secrets. It checks each request (https/443,
  host on the run's site list, every resolved address public, pinned connection,
  decoded-byte caps), then reports every attempt it admits to the api. Its own
  `NetworkPolicy` allows the internet minus the cluster's pod, service and node
  ranges, so an internal destination is blocked at the network layer as well.
- **The api owns the per-run state.** It mints a per-run fetch credential at
  claim (stored as sha256, revoked when the run leaves running), snapshots the
  site list onto the run, reserves bytes, files and concurrency atomically
  before each fetch, and writes the `run_fetches` source log; the fetcher holds
  only its own service token. A fetch whose log write fails is refused.
- **Placement is exclusive and server-set.** `ClaimRun` lets only a
  `workers.isolated_lane` worker (written only when the api provisions a
  run-bound hosted worker, and requiring the `isolated_fetch_v1` protocol
  capability) claim a profile-bound run, and lane workers claim nothing else;
  the clause sits outside `fn_worker_can_claim` and the capability kill-switch.
  A lane worker may call only an allowlist of `/api/worker` routes.
- **The agent runs a fixed tool set** (`Read`, `Write`, `Edit`, `Grep`, `Glob`
  and the in-process `fetch_url` tool) and fails the run if the SDK's effective
  tool list differs. The fetch credential stays in the worker's node process.
- **A provider site-list job runs here only through a listed gateway host**
  (PRD #4322 M3, D41). The operator's `providerHosts` list is rendered once, into
  both the policy above and the api's `UZI_ISOLATED_PROVIDER_HOSTS`. The api
  admits the job only when its frozen provider's base URL is `https` on port 443
  with an exact list host (`CreateJobRun`'s insert closure, after the site-list
  lookup and before the cap and model checks), and checks the same host again at
  claim assembly (before any sealed key is read) and in the final locked recheck,
  for personal, shared and organization-funded keys; a failure fails the job
  terminally (`credential_unavailable`), never parks it. `isolateClaimKeeping`
  keeps `secrets.provider` on a job claim, and the worker's `JobRunner` lane mode
  (not `IsolatedRunner`, which still refuses providers) runs it with the
  provider credential in place of the OAuth token, behind the new
  `claude_provider_isolated_v1` capability (advertised with the lane caps, never
  under the uid split). The tool set is unchanged, and the fetch tool refuses a
  request whose URL or body carries a key form (byte-exact). Decisions:
  [PRD #4322](prds/4322-custom-providers-server-lanes.md) D4, D5, D41.

Residuals are recorded, not closed: DNS is a channel, the model API is a
channel (so is every listed gateway, which is also an operator-trusted content
channel that receives the fetched pages and holds the key), the model host
check is point-in-time (and a listed host's hosting is the operator's to check),
and a multi-publisher host admitted by an override admits every publisher on it.
The reach to a listed host is namespace-wide (every lane pod, vendor runs
included), host-list changes restart the single-replica api while the CNI
converges separately (a removed host is refused to new claims only after the api
restarts; a delivered claim keeps its credential, and its reach ends only once
the CNI converges and no other Allow, such as the model host's or a shared
resolved address, still admits it; cancelling the job asks its worker to stop, effective when the worker applies the cancel), redirects are bounded only by the unchanged policy and its
ADR-0285 limits, and in-cluster gateways are unsupported. A run is bound to a
site list only by job creation (PRD #1976, this PRD's M8), so with no such job
the lane is idle. The full list: [ADR-1906](adr/1906-isolated-fetch-lane.md).

### Worker version and upgrade health

A worker's `version` is written **only at register** (`workersvc.Register`), so a worker
that is offline mid-roll still reports the release it was running before — heartbeats
carry a version the api discards, and the `X-Client-Version` header is read nowhere. That
one fact is why upgrade health needs two independent detectors rather than one: version
comparison answers "is this behind?", and it structurally cannot answer "did this try to
upgrade and fail?", because the worker that failed is the worker that cannot report.

The second detector is the controller, which observes worker **pods** (`pods: list`, both
worker namespaces) and POSTs a **display-only** report to `POST /api/controller/status`.
Display-only is structural rather than promised: the report lands in its own table whose
only foreign key is `worker_id`, the upsert is confined to existing `kind='hosted'` rows so
it can neither create workers nor touch an external one, liveness stays heartbeat-owned,
and the endpoint answers 204 with no body — so there is nothing for the controller to read
state back out of. PRD #58's "the controller asserts nothing" holds for everything else;
the poll is still a pure read.

The api folds both into one derived `upgrade_status` on the worker DTO, computed at read
time and never stored, so it cannot go stale against the row it describes. Three separate
timestamps make that safe, and collapsing any pair reopens a specific hole: the
controller's own clock is display-only, the api stamps its own receipt time to drive
signal freshness, and a third column anchors a ceiling on transient upgrading progress,
cleared only by the worker's own authenticated re-registration moving its version.
Fresh stuck failures remain visible beyond that progress ceiling. Roll-health rows are reachable only by joining through `workers`,
which is what makes the per-user scoping unavoidable.

Rationale, the decision log, and the alternatives that were rejected are in
`prds/done/113-worker-upgrade-status.md`. The user-facing behaviour is
[docs/worker-upgrades.md](docs/worker-upgrades.md).

Scheduler-capacity and first-provision diagnosis preserve the existing wire phases
and display-only boundary. The optional typed cause, strict parser, mixed-version
persisted-signal revalidation and outstanding maintainer acceptance are recorded in
[ADR-2419](adr/2419-scheduler-capacity-roll-cause.md).

### Worker image tag: decoupled from appVersion, drained instead of hard-killed (PRD #422)

**The worker fleet no longer rolls on every release.** `workers.image.tag` is a
concrete pinned version independent of `Chart.AppVersion` (`required` in the chart —
a blank tag fails the render rather than silently following appVersion). An
app-only release (an api/web/db/controller bump that advances `Chart.version`/
`appVersion`) leaves the worker image pin unchanged. If worker rendering also
stays unchanged, it rolls zero worker pods. A controller change that alters the
worker template can still cause a paced same-image roll (notably #1470's pod UID
environment); the image pin alone does not prevent template rolls. Advancing
the worker fleet is a deliberate operator step: bump `workers.image.tag` to a
new concrete version. Published charts supply its verified exact
`workers.rollTargetVersion`; set a matching override only for a custom worker pin
or a source-chart deployment.

**Paced replacement (#1470 M2)** adds admission before that drain. The chart
enforces controller replicas `0` or `1`, with Recreate; disabled hosting/controller
and a zero-replica stop remain supported. Extra controllers outside the chart
are unsupported. There is no API journal or multi-controller coordination.

`controller/internal/kube/roll_pacing.go` groups persistent workers by owner,
placement lane, effective registered scheduling/protocol capabilities and the
legacy-checker-fallback/dedicated-checker booleans. The wire's `ordinary_coverage`
is legacy checker fallback, not ordinary primary-job support. Size and template
do not split pools; ephemeral workers bypass pacing. Each pool starts with one
canary, then admits up to positive `workers.rollConcurrency` (default `1`).
Multi-worker admission protects the last usable owner/lane provider, including
across overlapping pools; a replacement supplying coverage must individually
cover the frozen set, not contribute to a union of partial sets. A singleton
pool can roll with an outage, subject to the wider owner/lane capacity guard.

An 8192-byte-bounded `uzi.dev/image-roll` Deployment metadata annotation freezes
coverage, target hash/image/version, prior registration identity and
canary/completed history. Reservations include busy drains and unknown write
outcomes. Synchronous UID/resourceVersion-preconditioned patches confirm
reservation, template mutation and cancellation; uncertainty holds sibling work
until fresh observation. A completed canary closes its original cohort before
later pin changes use current coverage. Only ADR-1759's required Deployment
delete/new-UID lifecycle temporarily mirrors the same marker onto the retained
/data PVC, through bounded lists and optimistic patches; it is not a second
journal. Legacy volume recycling can retain a zero-replica Deployment.

Promotion requires current Deployment → ReplicaSet → pod UID ownership, one
current running target-image worker, exact registered target version, current
pod UID, changed registration nonce and a subsequent nonce-proven heartbeat
fresh at API evaluation. Ready alone and same-version old-process
re-registration do not prove replacement; an A→B→A pin with an old UID remains
ambiguous. The existing registration Name transport uses `UZI_POD_UID` and
`UZI_WORKER_NAME=uzi-pod:$(UZI_POD_UID)` without changing worker images or the
user-chosen label. Ordinary API liveness independently supports retained old
capacity and fresh old-worker drain confirmation, not replacement promotion.

`workers.rollTargetVersion` must name the pinned image's **verified exact baked
stamp**, including ADR-1720's `+g<commit>`, even for published bare SemVer tags.
Published charts supply the stamp automatically; custom pins and source-chart
deployments need a matching verified override. The controller cannot derive
that stamp from a bare tag or the worker being
promoted. Registration keeps its 64-byte display limit; altered/truncated
versions withhold the incarnation binding. Missing mapping or evidence holds
rather than falling back to unpaced replacement.

Admitted image turns and eligible custody-held layout migrations receive an
`image_roll` cordon over the authenticated
`POST /api/controller/workers/{id}/drain` control-write channel. The API's
`draining_since` and reason remain separate from heartbeat-derived status.

Owner manual cordon is an independent persistent-worker intake boundary
(scope amendment 2026-10-22, implementation recorded 2026-10-24).
`POST`/`DELETE /api/workers/{id}/cordon` use existing `RequireUser` session
plus CSRF or user CLI-token authentication and strict ownership even for admins.
Persistent hosted/external workers (`ephemeral=false`) support it; ownership
is checked before the ephemeral HTTP 409 refusal. The web Workers controls and
`uzi worker cordon <id> [-m <reason>]` / `uzi worker uncordon <id>`
(both `--json`) share this owner API. Health/admin surfaces remain read-only.

Manual timestamp, actor UUID/label snapshot and optional reason are separate
from automatic drains and maintenance. Transition plus audit event commits in
one READ COMMITTED transaction under the owner-qualified worker lock;
compatible claims re-read combined intake state after the same worker lock.
Idempotent repeats preserve original metadata without another event.
Registration, roll, restart, deadlines, ForceRoll and reason-owned automatic
release preserve manual intent; explicit owner uncordon or deletion ends it.
Held continuations/checkers/chat remain subject to existing fences; cordon
cancels no run, ends no chat and adds no continuation affinity.

Manual workers supply no serving/replacement coverage. Incarnation proof and
reservation completion remain distinct from serving eligibility, so an idle
manual worker can roll and return cordoned; busy drift still waits under #3103.
An all-manual multi-worker pool may remain held, without a zero-coverage bypass.
Custody/migration (#3153/#3307) and DinD/pressure/maintenance guards remain
independent. Earlier poll decisions may finish. After migration 00355, older
ClaimRun SQL with the previous explicit worker projection fails with SQLSTATE
42846, including ordinary candidates; rollback can prolong this claim outage.
Older chat claims can still admit work and ignore manual intent. Deploy every
compatible serving API before relying on enforcement. Older controllers may
miscount manual coverage,
so ordinary coverage guarantees require compatible controllers. No worker-image
protocol requirement or activation flag is added. Contract and rationale:
[ADR-422 D5a](adr/0422-decouple-worker-version.md#d5a--owner-manual-cordon-is-persistent-intent-scope-amendment-2026-10-22);
user lifecycle: [manual cordon](docs/hosted-workers.md#pause-new-work-with-a-manual-cordon).

Instance maintenance mode ([PRD #3454](prds/done/3454-instance-maintenance-mode.md))
is a separate instance-wide intake pause: a singleton `instance_intake_pause` row
read by SQL function `fn_instance_intake_paused()`. Its conjunct sits in exactly
the two claim statements, `ClaimRun` and `ClaimChatRun`, and admits only runs with
`claim_generation > 0` or `cross_check` children; it is deliberately not folded
into `fn_worker_accepts_new_intake`, so capacity, capability and roll projections
stay truthful. The ephemeral provisioner rechecks it in SQL per candidate and
inside all three demand queries. The controller is unchanged. Web-only writer;
operator guide: [instance maintenance](docs/instance-maintenance.md).

Under #3103, actual spec-hash/generation drift (image pin, template or size) and
associated recycle wait indefinitely for genuine idle, including run-bound
workers outside pacing and calls with no pacing entry or a plain drain reason.
Any assigned nonterminal run blocks, including queued, paused and all waits/gates;
API assignments are authoritative, not worker `reported_runs`. Own pinned
continuations/checkers may finish; unrelated new roots, unassigned children and
judge intake are refused. An admitted busy drainer consumes concurrency (default
one), supplies no replacement coverage, canary proof or post-promotion proof, and can
hold its pool indefinitely. Unadmitted healthy peers normally stay uncordoned
and claimable; eligible custody-held layout migration drains are the exception,
without replacement admission or a legacy-recycle escape. Separately fenced
DinD remains independent.
Idle guards and custody still apply, even with no assigned blockers. Restoring
an unchanged retained zero-replica Deployment while busy keeps its existing guard.

`workers.drainDeadline` / `UZI_WORKER_DRAIN_DEADLINE` retains default `24h` and
positive-only parsing, narrowed to independent **nondrifted** pressure/nix-size
maintenance. That maintenance can interrupt busy runs and delete /data unless
custody-held. Shortening it no longer forces image upgrades; no knob is added.
Indefinite drift waits can delay capacity turnover and security fixes indefinitely.
Release clears only roll-owned drains on healthy retained old workers or proven
current replacements; independent maintenance, pressure and custody fences remain.
No timer automatically uncordons a worker.

`workers.forceRoll` is **global**: it bypasses pacing, holds, incarnation proof and
busy deferral for drift, plus busy deferral for independent maintenance. It may
interrupt runs and lose all capacity; it is neither targeted nor a recovery
guarantee. Custody-held data and independent DinD readiness/identity/pod-absence
guards remain authoritative; DinD has no deadline or ForceRoll bypass. No automatic
rollback is added. See ADR-1470 D6 and ADR-422 D4 for the supersession.

Deploy API first, then the singleton controller/chart with the worker pin steady,
verify evidence/report support, then change the pin. An old controller with a new
API remains unpaced; active-roll downgrade is unsafe. Controller diagnostics
remain read-only at the API boundary, which holds no kube credentials. Local health/report persistence and retained-fleet claim replay checks are
recorded in the PRD;
hosted real-apiserver verification remains open. See
[ADR-1470](adr/1470-paced-hosted-worker-rolls.md),
[PRD #1470](prds/done/1470-paced-hosted-worker-rolls.md) and the
[maintainer runbook](docs/hosted-worker-roll-verification.md).

"Surge" here means the app stack surges forward on every release while old
worker pods linger until their work is done — not overlapping worker pods.
Workers hold RWO PVCs, so `Recreate` (not `RollingUpdate`) stays the worker roll
strategy. The rendered worker Deployment also sets `RevisionHistoryLimit: 1`
(`RenderDeployment`, re-asserted through `patchFor`'s drift merge patch so
long-lived workers pick it up on their next roll), deliberately bounding
superseded-ReplicaSet retention below the k8s default of 10: an init-wedged pod
left behind on a scaled-to-0 old RS is otherwise never garbage-collected and
holds its tier's ResourceQuota indefinitely (issue #360). The requeue-then-manual-vault-unlock fallback (a run that does get
interrupted — by independent nondrifted maintenance expiry, global force-roll,
or an uncontrolled pod loss)
is unchanged by this PRD. Full rationale, the Decision Log, and what remains
open (live-cluster validation; the owner CLI manual-cordon deferral is superseded) are in
[adr/0422-decouple-worker-version.md](adr/0422-decouple-worker-version.md).

### Worker disk: observed on the heartbeat, self-healed by the controller (PRD #837)

A worker samples `/nix` and `/data` filesystem usage on the existing
heartbeat alongside CPU/memory (PRD #49). Gauges display the usage; derived
pressure also drives lifecycle maintenance and worker-local disk admission/reclaim.
The legacy controller has two drift arms that both
resolve to the same delete-and-remint mechanism (a pod roll re-attaches the
same PVC, so it cannot reclaim disk): one reconciles a worker whose `/nix` PVC
is smaller than the current `preset.nixSize` constant, the other recycles
`{nix, data}` when the api derives sustained disk pressure (>=90% used,
debounced, fresh) and flags it on the controller poll wire. Both drain a busy
worker first and exclude ephemeral (run-bound, PRD #529) workers. Full
rationale — the await-gone gate that keeps a re-mint from racing a
still-Terminating PVC, the default-ON decision over reviewer dissent, and the
thrash-cooldown-as-capacity-signal — is in
[adr/0837-worker-disk-lifecycle.md](adr/0837-worker-disk-lifecycle.md).

Issue #1760 adds a separate DinD-only arm for sustained fresh byte or inode
pressure. All non-terminal worker-owned runs, including parks and approval waits,
block it. Requested maintenance drains unrelated run, chat and cross-check
claims while owned runs and pinned plan checkers may finish; only an atomic terminal-only claim fence, drained local activity and fresh
custody clearance permit gated anonymous-volume prune and stop authorization.
Two narrow pressure-only exceptions. The first (#3891): a separate worker-side pressure-only leg runs
exactly `docker volume prune -f` (server API >=1.42, request pinned to 1.42 in
its own child env) on a busy or custody-held non-ephemeral worker after two
fresh samples at or above 85%, without closing the claim gate or waiting for
idle, terminal runs or custody; it defers only while maintenance holds its
fence and touches no PVC. It rides the same default-on flag. A second separate
pressure-only leg (#4291) runs exactly `docker builder prune -f --filter
type=regular --filter until=24h --max-used-space 4GiB` on busy or custody-held
non-ephemeral workers under the same pressure rule, never touching the claim
gate, custody or images; it needs the master flag plus its own default-on
`workers.dindBuilderPruneEnabled`. See ADR-1759 D8, "Exception — #3891" and
"Exception — #4291", in
[adr/1759-dind-data-metering-and-prune.md](adr/1759-dind-data-metering-and-prune.md).
The controller observes the old Deployment and pods gone before deleting only
`dind-data`, then publishes replacement readiness before reopening claims.
DinD is scratch, including named volumes; this DinD maintenance recycle loses
DinD state only. Since #3153 the run working directory `/data/runner` is the
`runner-shared` subPath of the `data` PVC, so a replacement keeps it, while a
data-PVC deletion still removes it. After the fixed #3852 controller deploys,
Docker pressure recycling preserves `/data` independently of custody and layout:
only an explicit `nix` cause permits Nix-only recycle. Other causes defer with
`disk-recycle-skipped-docker-data`; plain hosted workers retain legacy nix/data
recycling pending #3710. DinD never uses ForceRoll or the drain deadline. With
simultaneous pressure, permitted nix recycling runs first; Docker data deferral
lets DinD maintenance proceed. Independent nondrifted nix maintenance retains
its busy deadline and ForceRoll behavior; Docker data remains protected.
A custody-held Docker worker whose pod still has the old layout (an emptyDir at
`/data/runner`) is held on it, ForceRoll included, until custody releases. Persistent drifted workers
may receive a migration drain after ordinary admission planning, using the
existing `image_roll` reason, with a distinct live eligible uncordoned sibling
in the same owner/lane individually covering the frozen full capability set
(busy is allowed; free slots are not required). Run-bound workers are excluded
from this drain selection. Observed drains of any reason in the full held
inventory, selected drains and possibly committed drains occupy its budget,
including unrenderable workers. A retained drain supplies no intake coverage
and can delay later ordinary rolls; it remains if its covering sibling is lost.
Selection is level-triggered after registration/restart or an explicit undrained
poll, with no fixed time bound. Failed writes retain process-local uncertainty
until poll evidence resolves it; restart loses that uncertainty. This is a
controller selection limit, not a physical one-drain guarantee: a timed-out POST
can commit after an undrained poll. No server-side fence, schema, protocol or
API product change is added. Held outcomes and health expose the operator
decision; no automatic discard is authorized. See the
[migration drain operational limits](docs/hosted-worker-roll-verification.md#migration-drain-policy-and-operational-limits). A
`runner-init` init container refuses a worker image without the
`runner-shared-v1` layout marker. Kubelet eviction, node drain and manual pod
deletion are not guarded. See
[ADR-3153](adr/3153-runner-shared-pvc-subpath.md) for the migration guard,
rollback and availability residuals.
Admins see cleanup pending; ephemeral and unsupported workers report pressure only.
See [ADR-1759](adr/1759-dind-data-metering-and-prune.md) for the safe gate,
Docker-only ReplicaSet-list permission, bounded observations and upgrade policy.

### Admin in-app health (PRD #1484)

An admin-only, read-only Health tab, Overview header health chip and `uzi admin health`
show the full closed registry of checks over worker rolls/capacity, the queue,
the controller's own liveness, background loops, the database, integrations,
and housekeeping. The app-wide Danger banner (with a per-admin 1h snooze)
follows instance blockers. In-app health **never reads the Kubernetes API** — `api` stays credential-free,
exactly as the worker controller section above requires — so every
Kubernetes-derived fact (a worker pod stuck rolling) still arrives only over the
existing controller report; pod-level health of the `api`/`web`/database/controller
pods themselves stays out of scope, owned by cluster monitoring. See
[PRD #1484](prds/done/1484-admin-health-tab.md) and
[ADR-1484](adr/1484-in-app-health-boundary.md) for the checks, the boundary
rationale, and the deferred items (version skew, per-connection sync freshness).

The health registry supplies each check's `scope` (#2293): `db`,
`db.size`, `controller.report`, `loops`, `fleet.roll`, `agentsource.update` and `pricing.codex` are `instance`;
the rest are `owner`. `fleet.roll` remains instance infrastructure even for a single owner.
The server emits `blocking` on every document, true exactly when an instance
check is danger. Overall status, counts, attention pips, history and CLI exit
status still cover the full registry. Episodes, admin Slack notices, Danger banner
and snooze follow `blocking`, superseding #2271's overall-episode timing:
the opening tick sends nothing; the next still-blocking tick claims a notice
per admin with instance-danger checks. Clearing instance danger closes and
rearms even if owner danger remains. Owner-only danger opens no episode,
sends no admin DM and raises no Danger banner; owner run-health routing is unchanged.

A separate owner-Warn attention banner (#3589) requires the optional per-check
`attention_banner: true`, `scope: owner` and `severity: warn`; it preserves server
order. `recovery.storage` is the sole producer, opting in from its final
owner/Warn result. False flags are omitted. This metadata
does not affect severity, counts, status, blocking, episodes, Slack or CLI exits.
The admin-only `HealthAttentionBanner`, keyed by `user.id`, mounts after Danger
inside the shared `HealthStatusProvider` (one visible-tab 10-second poll).
It renders React text in one polite status surface with Open health and per-check
Dismiss. Dismissals are React state keyed by check ID, independent of episodes,
navigation, summaries, counts and flags. Missing checks/flags and loading or failed
polls retain dismissals; the provider keeps the last-good document on failure. An explicitly observed
`ok`/`unknown`/`danger`/`na` in a successful document clears that ID even without
a flag. Remount, reload or admin identity changes reset state. No browser storage,
timer, write or snooze is added; Danger's per-admin, per-episode 1h snooze stays
unchanged. See [attention banner](docs/admin-health.md#attention-banner) and
[PRD #1484's decision log](prds/done/1484-admin-health-tab.md#scope-and-decision-log).

Database storage has two signals, both from inside the api (no volume or
Kubernetes access). A pgx query tracer on the pool
(`api/internal/dbdiskfull`) remembers the last SQLSTATE `53100` the api saw, per
replica and in memory, and the `db` check is danger for five minutes after it.
`db.size` compares `pg_database_size` to the operator-declared
`DB_STORAGE_CAPACITY_BYTES` (rendered by the chart from the database storage
size), warning at 75% and danger at 85% (the episode opens on the first danger tick
and the admin notice goes out on the next still-danger tick, the usual debounce),
cached 60 seconds per replica; it is a database-size budget, not volume usage,
and excludes WAL. When the episode open (on the second consecutive tick whose
open fails), the notice claim or the notification insert itself fails with
`53100`, the episode reconciler posts the admin Slack notice straight from memory
(`api/internal/healthsvc/emergency.go`) with a per-replica 30-minute cooldown.
See [Database storage signals](docs/admin-health.md#database-storage-signals)
for the blind spots and limits.

`pricing.codex` compares recent Codex usage folds against the API's embedded
release price table. `codexprice.PricedModels` filters the usage query and
`codexprice.Coverage` supplies the reason, both at the same Service clock.
A ten-minute per-replica cache covers successful reads and failures. Workers price from their own copy; a roll or worker image tag
override can produce accepted temporary skew. This read-only check fetches
no rates and does not explain individual run costs. See
[PRD #2560](prds/done/2560-pricing-freshness.md) for the decisions and
[Codex price coverage](docs/admin-health.md#codex-price-coverage) for the
observation window, evidence bounds and failure behavior.

The web derives blocker count/cause from server scope with no client ID map.
A present `blocking` is authoritative; an absent field conservatively uses
legacy status/danger count/first danger, including the snooze expiry timer.
This accepted follow-up replaces the originally deferred mixed-version fallback.
Api-before-web upgrades and web-before-api rollbacks are preferred to avoid
legacy owner false positives, not required to prevent suppressed banners.

Capacity and queue share one evaluation-local, run-memoized confirmation
coordinator (capacity first, 200 calls, 2s per call, lazy shared 4s budget).
The full `waiting_worker` population excludes confirmed upgrade drains from
`queue.waiting`, even overdue ones; `fleet.capacity` retains D18's 24h
later-wait/drain overlap, independent of controller deadlines. Failed or invalid
confirmation leaves a genuine wait. See
[docs/admin-health.md](docs/admin-health.md) for predicates, evidence bounds,
thresholds and the notice contract.

Issue-sync failure streaks have shipped as `forge.sync`
([#2203](https://github.com/vtmocanu/uzi/issues/2203)), separate from deferred
freshness. A repo linked to an
issue tracker reports its issue-sync streaks to a second registry that feeds
`issue_tracker.sync`; for such a repo `forge.sync` measures a cheap code-host
probe (one project lookup per poll tick) instead, so a revoked forge token and
an issue tracker outage show on different checks, and the code-host steps run
whatever the probe returns. The private `api/cmd/server/forge_sync.go` wiring used by startup and
tests connects `poller.SetSyncAttempt` and `poller.SetIssueTrackerSyncAttempt`
to two empty process-local `healthsvc.SyncRegistry` values after seed and
before polling (the handler's repo-sync invalidator resets both), and gives health the
same engine's effective interval. Each repo attempt binds at `syncRepo`
start; client-construction failures and returned `FullSync`/`IncrementalSync`
outcomes feed the registry. Success is reported before sibling sync work,
and internally tolerated marker-scan failures do not override a successful
return. Health reads enabled repo IDs from SQL, excludes disabled/deleted
repos, and prunes captured entries whose identity is unchanged; failed
enumeration returns unknown without pruning. There is no persisted health
state, schema, or generation counter.

The production handler invalidates this history after every successful
`SetRepoEnabledForUser` write, including idempotent enable/disable writes;
refused or failed writes do not invalidate. This clears warnings and restarts
failure grace even on a repeated enable, leaves incremental marks and poll
counts alone, and rejects completions bound before reset by entry identity.
It does not establish global ordering: queued work starting after reset can
use earlier enumerated inputs, snapshots can conservatively report unknown
during concurrent changes, and the write/hook pair is not a DB transaction.
Unobserved out-of-band SQL toggles bypass this reset. Api restart leaves
enabled repos pending; a prior success does not independently age into a
freshness failure (`loops` owns poller liveness). Recovery has no extra
hysteresis, while GET retains its five-second cache and concurrent
last-write-wins behavior. See
[Admin health](docs/admin-health.md#forge-issue-sync-failures) for thresholds,
safe evidence, actions, and consistency limits. This diagnoses failures;
it does not establish or fix an underlying HTTP/2 transport cause.

## Not yet in scope

WS wakeup for idle workers (a 3s poll is the MVP), **wiring PRD #84's
capability-aware readiness pass into PRD #88's `ask_user` path** (#84's own
infra-readiness scope — declare, match, gate — has shipped; see
[Run lifecycle](#run-lifecycle) and
[docs/capability-scheduling.md](docs/capability-scheduling.md). What remains
open is the one-directional edge PRD #84 names for itself: auto-raising a
pre-planning clarification question through #88's `ask_user` mechanism from
a detected capability/tool/size gap, instead of today's plan-approval block.
#84 without that edge is complete for its own infra-readiness scope),
**general-purpose autoscaled/spawn-on-demand hosted workers** (PRD #58
delivered the static-provisioning subset of the item decided 2026-07-10,
specs/ai.md §168 — a user-triggered click provisions a persistent worker via
the dedicated controller described [above](#worker-controller-k8s-only); PRD
#529 (Path 1, see [Run lifecycle](#run-lifecycle)) has since delivered
spawn-on-demand for the narrow capability-unmet trigger — an ephemeral,
run-bound worker, auto-provisioned and torn down with the run it serves —
but the controller still never spawns one on its own for ordinary queue
depth, a persistent worker still has no scale-to-zero, and #529's own Path 2,
an approve-time capability denial, is deferred), per-user
skills-management UI, encrypting secrets with the user's
own password instead of a shared server key, PAT least-privilege
verification, and a second (e.g. OpenAI) execution provider are all
deliberately deferred — see [plan.md](prds/done/initial-plan.md), the PRDs' Risks sections, and
`prds/done/4-agent-runtime-workers.md`'s "Out of scope". This document will grow
new sections (additional services, data flows, trust boundaries) as those
land.

## Release authorization

The release workflow (manual dispatch and opt-in nightly RCs) isolates App credentials from repository code: preparation uses the shared cutter and coverage policy, then a separate job validates a bundle and atomically pushes permitted refs. RC and stable use separate principals; stable requires an Environment reviewer. The local fallback remains. [ADR-3512](adr/3512-release-automation.md) records the accepted main-write trust boundary, staged rollout and deferred recovery work.


### Codex runtime admission baseline

Runtime 0.177.3 adds `codex_runtime_v4` alongside the compatible
`codex_harness_v1`, `codex_runtime_v2` and `codex_runtime_v3` advertisements.
ClaimRun and placement require all four when harness is `codex`, `codex_material_revision` is non-null,
or `codex_secret_id` is non-null, independently of `required_capabilities`,
`fn_worker_can_claim` and the capability-aware switch. See
[ADR-1106](adr/1106-codex-harness.md) for the audit and
[rollout ordering](docs/configuration.md#current-codex-worker-baseline) for
API-first waiting, worker-first compatibility and the weaker Down baseline.
