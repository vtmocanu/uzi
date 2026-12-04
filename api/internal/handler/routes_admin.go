package handler

// routes_admin.go carries the /api/admin/* route group split out of Routes()
// (PRD #1008, epic #915 Batch 3). Pure motion: the two-level nesting (RequireUser+
// RequireAdminRO reads, RequireAuth+RequireAdmin writes) moves intact.

import (
	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"

	mw "github.com/vtmocanu/uzi/api/internal/middleware"
)

// mountAdminRoutes registers the admin read/write split (PRD #64): session-or-CLI
// reads under RequireAdminRO, cookie-only writes under RequireAdmin.
func (h *Handler) mountAdminRoutes(r chi.Router, forgeLimiter, authLimiter *mw.Limiter) {
	// Admin split by ROUTING (PRD #64): reads reachable by a session OR an
	// admin-scoped CLI token, writes cookie-only. The read/write split is
	// enforced by the middleware chain, not a handler flag, so "a read-only token
	// reaches a write handler" is structurally impossible: the write group's
	// RequireAuth is cookie-only, and a Bearer request 401s before any handler
	// exists to hold a flag.
	r.Route("/admin", func(r chi.Router) {
		// READS: RequireUser (session OR admin-scoped CLI token) + RequireAdminRO —
		// which is JUST user.IsAdmin on the context user. RequireUser already masked
		// any non-admin_ro token to IsAdmin=false, so a re-check of scope here would
		// be a second mechanism that can drift from the masking. One mechanism, one
		// place. admin-ness resolves live from the row, so demoting the owner instantly
		// kills a uza_ token's admin reads with no revocation step.
		r.Group(func(r chi.Router) {
			r.Use(h.requireUser())
			r.Use(mw.RequireAdminRO)
			r.Get("/users", h.ListUsers)
			// Instance settings (PRD #19): the configurable forge labels today.
			r.Get("/settings", h.GetSettings)
			r.Get("/holdout-images", h.listHoldoutImages)
			// Instance maintenance (PRD #3454): pause state plus the drain readout.
			r.Get("/maintenance", h.AdminGetMaintenance)
			r.Get("/docker-allowlist-repos", h.AdminListDockerAllowlistRepos)
			// Vault migration progress (PRD #32): count of still-master-sealed secrets.
			r.Get("/vault-migration", h.VaultMigration)
			// Lightweight live Slack connection state for the admin webui chip's poll
			// (PRD #25 M3), so it need not re-fetch the whole settings blob every 5s.
			r.Get("/slack/status", h.GetAdminSlackStatus)
			// Agents-status overview: every user's workers + active runs.
			r.Get("/workers", h.AdminListWorkers)
			// gzip: the all-users active run list is large, key-repetitive JSON (same
			// reasoning as the owner /runs list in handler.go); transparent to clients.
			// Issue #4198: ?state=all[&user=][&since=] switches this handler to the all-states debug
			// listing; it additionally needs UZI_ADMIN_RUN_DEBUG and an admin_ro Bearer token
			// (checked in the handler, 403 otherwise). Without those keys the response is unchanged.
			r.With(chimw.Compress(5)).Get("/runs", h.AdminListRuns)
			// Issue #4618: the active ci_fix / mr_rework writers of one branch across ALL owners.
			// Same gate as the debug listing above: UZI_ADMIN_RUN_DEBUG plus an admin_ro Bearer
			// token, checked in the handler (403 otherwise).
			r.Get("/run-writers", h.AdminRunWriters)
			// Admin "All users" judge aggregate reads (PRD #1184 M1): every user's judge
			// recommendations deduped by (category, target) with attribution hidden, plus the
			// cross-user triage strip and filter-chip counts. Separate handlers calling distinct
			// all-users store methods (the AdminListRuns shape), so the owner /me/judge routes
			// and queries stay byte-identical. CLI-reachable with a uza_ token; a masked uzc_ or
			// a non-admin session is 403 by RequireAdminRO above. No ?run= anchor (an anchor
			// names a run); writes/dispositions are a later milestone in the write group below.
			r.Get("/judge/recommendations", h.AdminJudgeRecommendations)
			r.Get("/judge/stats", h.AdminJudgeStats)
			r.Get("/judge/category-stats", h.AdminJudgeCategoryStats)
			// Admin "All users" issue DRAFT (PRD #1184 M3): the #68 draft for a (category,
			// target) coordinate's NEWEST OPEN occurrence across users. A READ (no forge write,
			// no token spend), so it sits here in the CLI-reachable read group like the owner
			// draft — the file WRITE below is cookie-only. The draft card is the ONE place
			// attribution is shown (Decision 8): it names the producing run + user so the admin
			// sees whose worker text they are about to publish.
			r.Get("/judge/recommendations/issue-draft", h.AdminGetJudgeIssueDraft)
			// PRD #66 M9 (D8): the admin cross-user blocked-repos list. A read of the
			// STORED privilege_report across all users (no forge call), so it carries no
			// per-user limiter — same shape as /runs and /workers.
			r.Get("/blocked-repos", h.AdminListBlockedRepos)
			// Issue #4334: the admin cross-user repo-activity list (enabled or active repos); a DB read, no limiter.
			r.Get("/repo-activity", h.AdminRepoActivity)
			// PRD #66 M3: the live, non-persisting guardrail pre-flight impact count.
			// It fans out a 1 + 2×repos forge scan across every user's connections,
			// so it wears the per-user forge budget — forgeLimiter is a Routes
			// parameter and so in scope here, the same limiter POST
			// /{id}/privilege-check uses for the same reason.
			r.With(forgeLimiter.PerUserMiddleware).Get("/guardrail-impact", h.AdminGuardrailImpact)
			// Factory-wide token/cost usage + per-user breakdown (PRD #40).
			r.Get("/usage", h.AdminUsage)
			// Scoped usage analytics (issue #4684): filter options and Spend; Reliability (#4685),
			// Capacity (#4731) and Quality (#4730). The admin read group only; reveal-repos comes
			// from this mount, never from the query.
			r.Get("/analytics/options", h.AdminAnalyticsOptions)
			r.Get("/analytics/spend", h.AdminAnalyticsSpend)
			r.Get("/analytics/reliability", h.AdminAnalyticsReliability)
			r.Get("/analytics/capacity", h.AdminAnalyticsCapacity)
			r.Get("/analytics/quality", h.AdminAnalyticsQuality)
			// Scoped run Flow (issue #4729), same admin read group and reveal rules.
			r.Get("/analytics/flow", h.AdminAnalyticsFlow)
			// Every user's Claude rate-limit meters + staleness (PRD #53). Mirrors
			// /usage: admin-only via this group, per-user rows incl. no_token.
			r.Get("/rate-limits", h.AdminRateLimits)
			// Every user's Codex account rate-limit meters + live vault-lock state (PRD
			// #1209 M3), the Codex sibling of /rate-limits. Admin-only via this group
			// (session OR admin-scoped CLI token), per-user rows grouped by account; a user
			// with no linked codex account simply does not appear.
			r.Get("/codex-rate-limits", h.AdminCodexRateLimits)
			// Agent-source config + sync status + the staged snapshot for review
			// (PRD #602 M4). Read-only: the "Sync now" trigger and approve-and-apply
			// are cookie-only writes in the group below. The staged roles' body is
			// display-sanitized in the DTO (the approval surface must not be spoofable).
			r.Get("/agent-source", h.GetAgentSource)
			// Upstream-release-check config + persisted facts + derived signals for
			// the admin Updates card (PRD #836 M3). Read-only: the "Check now" trigger
			// is a cookie-only write in the group below. Admin-only route, so the DTO
			// carries the raw release body the card previews.
			r.Get("/release-check", h.GetReleaseCheck)
			// Admin-health document (PRD #1484 M1): the closed registry of checks with the
			// overall verdict, tally and evidence. A cache-backed read, no forge call →
			// noLimiter, like the release-check GET beside it. Admin-only by this group, so
			// the owner/worker names it carries never reach a uzc_ token or a non-admin.
			r.Get("/health", h.GetAdminHealth)
			// Factory-wide standing-credential inventory: every CLI token with its
			// owner. Closes the gap that `workers` has not had since PRD #42 — a CLI
			// token was visible to its owner and to NOBODY else, and a user-scope token
			// never expires, so nobody could answer "who holds credentials to this
			// instance?". Metadata only; the query projects columns explicitly so the
			// sha256 is not even in the Go type (see cli_tokens.sql).
			//
			// READ-ONLY BY DECISION, not by omission: there is no admin revoke. Taking
			// someone's credential away is a different blast radius from looking at the
			// list, and only visibility was authorised.
			//
			// The limiter is authLimiter, and the reuse is deliberate. PerUserMiddleware
			// keys buckets by (route pattern, user id), so sharing the OBJECT shares only
			// the rate configuration — this route's bucket is disjoint from /vault/unlock's
			// and cannot contend with it. authLimiter's budget is the credential-surface
			// one (RATE_LIMIT_MAX, default 10/min), which is the right shape for enumerating
			// credentials; a ninth limiter parameter would change Routes' signature, and
			// with it the position-to-name mapping the mount tests pin, for no behavioural
			// gain.
			r.With(authLimiter.PerUserMiddleware).Get("/cli-tokens", h.AdminListCLITokens)
			// Product registry and product-credential inventory (PRD #1907 M4). Both are
			// reads a uza_ token may make, and both ride authLimiter's per-user budget for
			// the reason /cli-tokens does: /product-tokens enumerates standing credentials,
			// and /products carries each product's live-token count. Buckets are keyed by
			// (pattern, user), so neither contends with /cli-tokens. Soft-deleted products
			// and their token rows are listed (D9: the audit trail). The writes are
			// cookie-only, in the group below.
			r.With(authLimiter.PerUserMiddleware).Get("/products", h.AdminListProducts)
			// A product's skill set (PRD #1909 M6): its skills source config (the clone token only
			// as set/not set), the applied skills and the staged snapshot with its diff. A read a
			// uza_ token may make (it carries skill bodies, which uzi admins may see) and on
			// authLimiter's per-user budget like the registry read beside it. The sync and apply
			// writes are cookie-only, in the group below.
			r.With(authLimiter.PerUserMiddleware).Get("/products/{id}/skills", h.AdminGetProductSkills)
			// A product's site-list allowance (PRD #1976 M1): the egress profiles its tokens may name
			// on job create. A read a uza_ token may make, on authLimiter's per-user budget like the
			// product reads beside it; the PUT and DELETE writes are cookie-only, in the group below.
			r.With(authLimiter.PerUserMiddleware).Get("/products/{id}/egress-profiles", h.AdminListProductEgressProfiles)
			// A product's live OAuth connections (PRD #1910 M5): who has connected it, whatever the
			// state of their access tokens. A read a uza_ token may make, on authLimiter's per-user
			// budget like the product reads beside it; the revoke write is cookie-only, below.
			r.With(authLimiter.PerUserMiddleware).Get("/products/{id}/connections", h.AdminListProductConnections)
			r.With(authLimiter.PerUserMiddleware).Get("/product-tokens", h.AdminListProductTokens)
			// Egress profiles (PRD #1906 M1): the named site lists an official-sources
			// research run will be bound to. Reads only here, so a uza_ token can list and
			// show them (`uzi admin egress-profile list|show`); create/edit/delete are
			// cookie-only writes in the group below. No limiter: a local read.
			r.Get("/egress-profiles", h.AdminListEgressProfiles)
			r.Get("/egress-profiles/{name}", h.AdminGetEgressProfile)
			// Admin-shared provider definitions (PRD #4324): list and show, with the selected-user and
			// attached-key counts and never a key or a per-user result. A uza_ token may read them
			// (`uzi admin provider list|get`); every write is cookie-only, in the group below. A
			// personal provider id is a 404.
			r.Get("/providers", h.AdminListSharedProviders)
			r.Get("/providers/{id}", h.AdminGetSharedProvider)
			// The recipients of an organization-funded definition (PRD #4540 M2): one keyset page of
			// named grants with the all-users flag and the count (`uzi admin provider get` shows the flag and
			// the count from the definition read, not this route). User ids only; the writes are cookie-only, in the group below.
			r.Get("/providers/{id}/grants", h.AdminListProviderGrants)
		})
		// Hosted worker sizes (PRD #4213 M2): the editor's read. Browser-session only (PRD: no
		// new CLI-readable route), so any Bearer, uza_ included, 401s before the handler.
		// Cookie-only so no CLI token can read it; any admin browser session may read.
		r.Group(func(r chi.Router) {
			r.Use(h.requireAuth())
			r.Use(mw.RequireAdmin)
			r.Get("/worker-sizes", h.AdminListWorkerSizes)
		})
		// WRITES: cookie-only (RequireAuth + RequireAdmin), unchanged.
		r.Group(func(r chi.Router) {
			r.Use(h.requireAuth())
			r.Use(mw.RequireAdmin)
			r.Patch("/users/{id}", h.PatchUser)
			// Admin-issued one-time account reset link (PRD #3989): cookie-only so a uza_
			// Bearer 401s before the handler and CSRF applies. Actor from the session, target
			// from the path; the plaintext token is returned once.
			r.Post("/users/{id}/reset-link", h.IssueResetLink)
			// Admin per-user run-judge toggle (PRD #46 Decision 7): actor authorized by
			// RequireAdmin, target from the path, never the body (audit H3).
			r.Put("/users/{id}/judge", h.SetUserJudgeEnabled)
			// Admin per-user CI-autofix toggle (PRD #71): actor authorized by
			// RequireAdmin, target from the path, never the body.
			r.Put("/users/{id}/ci-autofix", h.SetUserCIAutofixEnabled)
			r.Put("/settings", h.UpdateSettings)
			r.Put("/holdout-images/{digest}", h.setHoldoutImage)
			r.Delete("/holdout-images/{digest}", h.setHoldoutImage)
			// Hosted worker sizes (PRD #4213 M2): edit and reset an existing size. Cookie-only
			// (a uza_ Bearer 401s before the handler, CSRF applies); the actor is the session
			// user. Refused 409 until a fresh controller report advertises admin-size support.
			r.Put("/worker-sizes/{name}", h.AdminPutWorkerSize)
			r.Post("/worker-sizes/{name}/reset", h.AdminResetWorkerSize)
			// PRD #4213 M3: PUT also creates an absent size (If-None-Match: * makes it create-only, 412 when present); DELETE removes an unused admin size.
			r.Delete("/worker-sizes/{name}", h.AdminDeleteWorkerSize)
			// Worker hibernation (PRD #4205): admin-only sleep and wake of a persistent hosted
			// worker. Cookie-only so a uza_ Bearer 401s and CSRF applies; the actor is the
			// session user and the target comes from the path.
			r.Post("/workers/{id}/hibernate", h.AdminHibernateWorker)
			r.Post("/workers/{id}/wake", h.AdminWakeWorker)
			// Instance maintenance (PRD #3454): cookie-only like settings, so an admin read
			// token is refused and CSRF applies; the actor is the session user.
			r.Put("/maintenance", h.AdminPutMaintenance)
			// Admin "All users" cross-user Mark done + its Undo (PRD #1184 M2): mark every
			// user's OPEN member of a (category, target) coordinate done with set_via='admin'
			// (ON CONFLICT DO NOTHING, so a human verdict is never overwritten), and delete only
			// those admin rows again. Cookie-only by decision (§379's read/write split): the
			// aggregate reads above are CLI-reachable with a uza_ token, but the writes sit here
			// under RequireAuth so a Bearer 401s before the handler. No forge limiter — a local
			// upsert, no token spend and no forge write.
			r.Put("/judge/recommendations/disposition", h.AdminSetJudgeDisposition)
			r.Delete("/judge/recommendations/disposition", h.AdminUndoJudgeDisposition)
			// Admin "All users" FILE issue (PRD #1184 M3): files the coordinate's newest open
			// occurrence through the existing owner filer (caller-owns-repo against the ADMIN's
			// own repo, write-boundary sanitizer, server-side [uzi] label, claim-first). A forge
			// WRITE, so it wears forgeLimiter.PerUserMiddleware exactly like the owner FileIssue,
			// and is cookie-only in this group so a uza_ Bearer 401s before the handler (§379).
			// The occurrence is resolved AGAIN at file time, so a fresher review moves the link.
			r.With(forgeLimiter.PerUserMiddleware).Post("/judge/recommendations/issue", h.AdminFileJudgeIssue)
			// Instance branding logo bytes (PRD #685 M1): admin upload/clear of the
			// app-mark and POWERED BY logos. Cookie-only admin write like the settings
			// PUT beside it; the bytes ride a dedicated raw-body route (off the 1 MiB
			// JSON PUT cap, Risk R4) with a 256 KiB cap and a type allowlist in the
			// handler. No per-user limiter — same as the neighbouring admin writes.
			r.Put("/branding/logo/{slot}", h.PutBrandingLogo)
			r.Delete("/branding/logo/{slot}", h.DeleteBrandingLogo)
			// Admin per-repo guardrail override (PRD #66 D8, M8): allow/revoke ONE named
			// repo through the guardrail, with a reason, audited. Deliberately a dedicated
			// admin-only route (NOT a branch in PatchRepo, which has a member path) using
			// the unscoped-by-id set/clear queries — a member self-allowing is the R6
			// route-around D8 forbids. Actor + timestamp from the session, never the body.
			r.Post("/repos/{id}/guardrail-override", h.SetRepoGuardrailOverride)
			r.Delete("/repos/{id}/guardrail-override", h.ClearRepoGuardrailOverride)
			// Admin approve/reject of a member guardrail-override request (#1432): approve
			// sets the existing audited per-repo override (never enables the repo — the
			// member retries Enable so the live guard re-runs), reject just settles the
			// request; both notify the requester. No forge limiter (a DB-only decision write
			// + audited override set, no forge call). Cookie-only in this write group, so a
			// uza_ Bearer 401s before the handler.
			r.Post("/override-requests/{id}/approve", h.ApproveGuardrailOverrideRequest)
			r.Post("/override-requests/{id}/reject", h.RejectGuardrailOverrideRequest)
			// Agent-source "Sync now" + approve-and-apply (PRD #602 M4). Cookie-only
			// admin writes: sync runs the same reconcile the interval loop uses; apply
			// is the ONLY path that writes agent_templates from a sync, so nothing
			// reaches a run before this call.
			r.Post("/agent-source/sync", h.PostAgentSourceSync)
			r.Post("/agent-source/apply", h.PostAgentSourceApply)
			// PRD #702 M2: resolve the latest semver tag for a TYPED, unsaved source URL
			// (anonymous, public source only), SSRF-rechecked. Cookie-only admin: the ONLY
			// new egress path, off the read-only GET and off the uza_ token.
			r.Post("/agent-source/resolve-latest", h.PostAgentSourceResolveLatest)
			// PRD #702 M4: ls-remote the CONFIGURED source (sealed credential) and
			// persist remote facts; GET/status DERIVE "update available" from those
			// facts with zero egress. Cookie-only admin, off the read-only GET and the
			// uza_ CLI token.
			r.Post("/agent-source/update-check", h.PostAgentSourceUpdateCheck)
			// PRD #836 M3: "Check now" — trigger one upstream-release check (the SAME
			// CheckForUpdate the interval Runner calls), persist the remote facts, and
			// return the refreshed status. Cookie-only admin, off the read-only GET and
			// the uza_ CLI token — the ONE new outbound-egress trigger this PRD adds.
			r.Post("/release-check", h.PostReleaseCheck)
			// PRD #836 M6: snooze the admin escalation banner for the current release.
			// Cookie-only admin, no egress — upserts the snooze tag = latest_tag so a
			// newer release auto-clears it. Off the read-only GET and the uza_ CLI token.
			r.Post("/release-check/snooze", h.PostReleaseCheckSnooze)
			// PRD #1484 D2: snooze the admin Danger health banner for the current episode,
			// per admin. Cookie-only admin write (no CLI verb, matching "no admin write
			// verbs" — a uza_/uzc_ Bearer 401s/403s before the handler). 409 when no episode
			// is open. No forge limiter — a local per-(episode, caller) upsert, no egress.
			r.Post("/health/snooze", h.PostAdminHealthSnooze)
			// Product registry writes (PRD #1907 M4, D14): register, edit description /
			// enabled, soft delete (D9), and admin-revoke ONE product token (D8; product
			// credentials, so PRD #64's no-admin-revoke rule for CLI tokens is unchanged).
			// Cookie-only here, so a uza_ Bearer 401s before the handler. No per-user
			// limiter, like every sibling admin write: local DB writes, no forge call, no
			// token spend, and the actor is an authenticated admin session.
			r.Post("/products", h.AdminCreateProduct)
			r.Patch("/products/{id}", h.AdminPatchProduct)
			r.Delete("/products/{id}", h.AdminDeleteProduct)
			// Product skill sets (PRD #1909 M6): sync STAGES the product's skills repo (the one
			// egress path, through the same bounded clone the agent source uses) and apply is the
			// admin approval that replaces the product's applied skills in one transaction.
			// Nothing reaches a job before apply. Cookie-only, so a uza_ Bearer 401s before the
			// handler; no per-user limiter, like the agent-source sync beside it.
			r.Post("/products/{id}/skills/sync", h.AdminSyncProductSkills)
			r.Post("/products/{id}/skills/apply", h.AdminApplyProductSkills)
			// Product site-list allowance writes (PRD #1976 M1): allow (idempotent PUT) and revoke
			// (DELETE) one list for a product. Cookie-only, so a uza_ Bearer 401s before the
			// handler; no limiter, a local write. A revoke gates only later job creates.
			r.Put("/products/{id}/egress-profiles/{name}", h.AdminAllowProductEgressProfile)
			r.Delete("/products/{id}/egress-profiles/{name}", h.AdminRevokeProductEgressProfile)
			r.Post("/product-tokens/{id}/revoke", h.AdminRevokeProductToken)
			// Revoke one OAuth connection (PRD #1910 M5, D6): the grant and every token under it.
			// Cookie-only, so a uza_ Bearer 401s before the handler; no limiter, a local write.
			r.Post("/oauth-connections/{id}/revoke", h.AdminRevokeOAuthConnection)
			// Product OAuth client registration (PRD #1910 M1, D2): set the redirect URIs and
			// allowed scopes (PUT, both lists together), and rotate the client secret (POST,
			// shown once). Cookie-only, so a uza_ Bearer 401s before the handler; no limiter,
			// local DB writes by an authenticated admin session.
			r.Put("/products/{id}/oauth", h.AdminSetProductOAuth)
			r.Post("/products/{id}/oauth/secret", h.AdminRotateProductClientSecret)
			// Egress profile writes (PRD #1906 M1): create, full replace, delete. Cookie-only
			// admin writes, so a uza_ Bearer 401s before the handler and the CLI stays
			// read-only; the web Admin page is the editor. The name is immutable (a run will
			// reference a list by name). No limiter: a local write, no egress.
			r.Post("/egress-profiles", h.AdminCreateEgressProfile)
			r.Put("/egress-profiles/{name}", h.AdminUpdateEgressProfile)
			r.Delete("/egress-profiles/{name}", h.AdminDeleteEgressProfile)
			// Admin-shared provider writes (PRD #4324): create, name/model-map edit, retire, guarded
			// delete. Cookie-only admin writes, so a uza_ Bearer 401s before the handler and the CLI
			// stays read-only. Base URL and auth style are fixed at creation. No limiter, no
			// per-user lock: a local write (create takes the advisory catalogue lock; edit, retire and
			// delete take the definition row lock first).
			r.Post("/providers", h.AdminCreateSharedProvider)
			r.Patch("/providers/{id}", h.AdminPatchSharedProvider)
			r.Post("/providers/{id}/retire", h.AdminRetireSharedProvider)
			r.Delete("/providers/{id}", h.AdminDeleteSharedProvider)
			// Organization key of an operator_key definition (PRD #4540): set or replace, enable or
			// disable, delete, and the admin Test that dials the gateway with it. Cookie + CSRF admin
			// writes like the rest of this group (a uza_ Bearer 401s before the handler). The Test is
			// limited per definition in the handler, not by a route limiter.
			r.Put("/providers/{id}/key", h.AdminPutOperatorKey)
			r.Patch("/providers/{id}/key/enabled", h.AdminPatchOperatorKeyEnabled)
			r.Delete("/providers/{id}/key", h.AdminDeleteOperatorKey)
			r.Post("/providers/{id}/test", h.AdminTestSharedProvider)
			// Recipients of an organization-funded definition (PRD #4540 M2): name or remove one grant,
			// switch all-users, or revoke every recipient at once. Cookie + CSRF admin writes like the
			// rest of this group; each takes the definition row lock first.
			r.Put("/providers/{id}/grants/{user_id}", h.AdminPutProviderGrant)
			r.Delete("/providers/{id}/grants/{user_id}", h.AdminDeleteProviderGrant)
			r.Put("/providers/{id}/all-users", h.AdminPutProviderAllUsers)
			r.Post("/providers/{id}/revoke-recipients", h.AdminRevokeProviderRecipients)
		})
	})
}
