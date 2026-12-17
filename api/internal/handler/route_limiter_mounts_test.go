package handler

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/config"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// This file guards the rate-limiter MOUNTS on the real route table. It exists
// because nothing else could: measured at ad6c63d9, deleting all 24
// `.With(<limiter>.PerUserMiddleware)` mounts from Routes left `go vet` clean and
// `go test ./...` at zero failures. It compiles without them because each limiter
// stays used as a Routes parameter, so a dropped mount is a live behaviour change
// that no build step and no existing test could see. Three mechanisms explain the
// blindness, and each one dictates a rule this file follows:
//
//  1. Handlers are called as plain functions elsewhere (review_issue_livedb_test.go
//     calls h.FileIssue(rr, req) directly), so no middleware chain executes at all.
//     => Here the router comes from h.Routes, and only from h.Routes.
//  2. The only two prior PerUserMiddleware assertions (chat_test.go, slack_test.go)
//     hand-build a chi.NewRouter() and register the very .With(...) they then observe
//     working — tautologies with respect to the mount. Both their routes are in the
//     24 and both suites stayed green through the deletion.
//     => This file registers no route. If you find yourself adding one, the test has
//     become the third tautology.
//  3. chi.Walk appears nowhere else in api/; the tests that do build the real table
//     pass a limiter that cannot fire (noLimit at 1000/min, or 100000/min).
//     => Here every limiter has a budget small enough to fire, and each probe asserts
//     it actually fired.

// limiterNames maps a limiter's POSITION in the Routes(...) parameter list to its
// parameter name. Order is load-bearing: it is how a probed budget is turned back
// into an identity (see newProbeLimiters). Keep it in sync with Routes' signature —
// a mismatch is caught by TestLimiterNamesCoverEveryRoutesLimiterParameter below.
// An ARRAY, not a slice, so len(limiterNames) is a constant and probeCeiling can
// be one too.
var limiterNames = [...]string{
	limAuth,
	limForge,
	limSlackDM,
	limChat,
	limProposal,
	limJudge,
	limHosted,
	limCLIPoll,
	limBoardOrder,
	limV1,
	limOAuth,
}

// The limiter names, as constants so a typo in the 483-row table below is a compile
// error rather than a failing row. Spelled `lim*` rather than matching the parameter
// names exactly, so nothing here shadows a parameter inside Routes.
//
// PRD #1908 M5 added the six /api/v1/jobs routes (GET and POST
// /api/v1/jobs, GET /api/v1/jobs/{id}, GET .../result, GET .../messages and POST
// .../cancel) and moved the /api/v1 subtree onto its own tenth limiter, v1Limiter: every
// /api/v1 route reads limV1, and POST /api/v1/jobs additionally carries authLimiter
// (limAuthAndV1). GET /api/v1/whoami changed from limAuth to limV1. (The running count in
// the next sentence predates this and was not re-tallied: the mechanism, not the figure, is
// what the test enforces.)
// 220 as of the commit before it. PRD #1906 M1 added the egress-profile admin routes: GET
// /api/admin/egress-profiles and GET /api/admin/egress-profiles/{name} in the admin READ
// group, and POST /api/admin/egress-profiles, PUT and DELETE
// /api/admin/egress-profiles/{name} in the cookie-only admin WRITE group. All five are
// local DB reads or writes with no forge call and no token spend → noLimiter, like the
// settings GET/PUT they sit beside. It was 215 until then. PRD #1907 M5 added the user's product-token routes, all
// cookie-only (RequireAuth): GET /api/me/product-tokens/, GET
// /api/me/product-tokens/products and DELETE /api/me/product-tokens/{id} (noLimiter), and
// the mint, POST /api/me/product-tokens/, on authLimiter.PerUserMiddleware.
// It was 211 until then. PRD #1907 M4 added the admin product registry: GET
// /api/admin/products and GET /api/admin/product-tokens (both authLimiter per-user), and
// the cookie-only writes POST /api/admin/products, PATCH and DELETE
// /api/admin/products/{id} and POST /api/admin/product-tokens/{id}/revoke (noLimiter).
// It was 205 until then. PRD #1907 M3 added GET /api/v1/whoami, the first route of the
// stable external API, behind RequireV1Caller and authLimiter.PerUserMiddleware mounted on
// the whole /api/v1 subtree (one per-user budget across /api/v1, keyed "/api/v1/*").
// It was 204 until then. Issue #1751 M2 added POST
// /api/worker/runs/{id}/recovery-holds/{holdID}/settle-live — the live twin of /settle below,
// mounted on the same proposalLimiter.PerWorkerMiddleware (noLimiter to this per-USER probe).
// It was 203 until then. PRD #1650 M2 retired the notifications inbox read path (GET
// /api/notifications/, GET /api/notifications/unread_count and POST
// /api/notifications/{id}/read were removed, all three noLimiter; the removal is pinned by
// TestNotificationsInboxRoutesAreGone). Issue #1660 added GET /api/worker/runs/{id}/follow-ups,
// the worker-authenticated, run-scoped read of the run's already-consumed follow-ups a worker
// rehydrates its operator constraints from on every claim: noLimiter, like the other worker
// /runs/{id}/... reads it sits beside (a READ ONLY DB query, no forge call and no token spend).
// It was 205 until then (issue #1582 M1 added POST
// /api/worker/runs/{id}/recovery-holds/{holdID}/settle — the worker-authenticated
// predecessor-hold settle by the api's own forge ancestry proof. Each call can spend the owner's
// forge quota, so it rides proposalLimiter.PerWorkerMiddleware, which this per-USER probe reads
// as noLimiter, like /proposals and /findings; TestRecoverySettleIsRateLimitedLiveDB drives
// that mount through the real WorkerRoutes).
// It was 204 until then (PRD #1484 M2-B added POST /api/admin/health/snooze — the per-admin,
// per-episode Danger-banner snooze in the admin WRITE group, cookie+CSRF, a single local
// per-(episode, caller) upsert → noLimiter, like the release-check snooze it sits beside).
// It was 203 until then (PRD #1484 M1 added GET /api/admin/health — the admin-health document
// read in the admin READ group, a cache-backed read with no forge call → noLimiter, like the
// release-check GET beside it).
// It was 202 until then (issue #1432 M3 added POST /api/admin/override-requests/{id}/approve and
// POST /api/admin/override-requests/{id}/reject — the admin approve/reject of a member
// guardrail-override request. Both are cookie-only admin writes in the admin WRITE group: a DB-only
// decision write plus, on approve, the audited per-repo override set, no forge call → noLimiter,
// like the guardrail-override set/revoke they sit beside.)
// It was 200 until then (PRD #1391 Run B M3c added GET /api/worker/runs/{id}/message-gaps — the
// worker-authenticated, generation-fenced, keyset-paginated message-gaps read a fence-blocked
// worker uses to find the seqs it must fill before re-reporting terminal. noLimiter, like the other
// worker /runs/{id}/... reads it sits beside — a READ ONLY DB query, no forge call and no token spend.)
// It was 199 until then (PRD #1349 M5 added GET /api/recovery/holds — the owner-wide custody
// hold list + aggregate the board/Workers surface and `uzi run recovery` read — and DELETE
// /api/runs/{id}/recovery-holds/{holdID} — the exact owner hold DISCARD. Both are owner-scoped
// RequireUser routes with no forge call and no token spend → noLimiter, like the owner archive
// routes they sit beside; the DISCARD gate is the handler's pre-SQL ?confirm=discard check.)
// It was 197 until then (PRD #1349 M1 added GET /api/worker/runs/{id}/recovery-holds — the
// worker-authenticated post-clone generation-exact custody-hold inventory read; noLimiter,
// like the other worker /runs/{id}/... reads it sits beside.)
// It was 196 until then (issue #1319 added GET /api/worker/runs/{id}/orphan-classification —
// the worker-authenticated, owner-scoped orphan-classification read; {id}=claimant, ?owner=
// the orphan owner run. noLimiter, like the other worker /runs/{id}/... reads it sits beside.)
// It was 195 until then (PRD #1184 M3 added GET /api/admin/judge/recommendations/issue-draft
// and POST /api/admin/judge/recommendations/issue — the admin "All users" issue draft READ and
// the FILE write. The draft is a read in the admin read group → noLimiter, like the aggregate
// reads; the file is a forge WRITE in the admin write group behind forgeLimiter, like the owner
// POST /api/runs/{id}/review/recommendations/{recID}/issue → limForge.)
// It was 193 until then (PRD #1184 M2 added PUT and DELETE
// /api/admin/judge/recommendations/disposition — the admin "All users" cross-user Mark done
// and its Undo, mounted in the admin WRITE group beside /admin/settings, both cookie-only and
// both noLimiter: a local upsert/delete, no forge call and no token spend.)
// It was 191 until then (PRD #1184 M1 added GET /api/admin/judge/recommendations,
// GET /api/admin/judge/stats and GET /api/admin/judge/category-stats — the admin "All users"
// judge aggregate reads, mounted in the admin read group beside /admin/runs, all noLimiter.)
// It was 188 until then (PRD #1255 M2a added the four forge-view GET reads
// GET /api/repos/{id}/pulls, /pulls/{iid}, /ci/runs and /ci/runs/{run_id} — all limForge,
// like the sibling /{id}/issues/{iid} forge read. POST /api/repos/{id}/ci-fix-runs also
// MOVED from the cookie-only group to RequireUser (D12) but its method/pattern/limiter
// row is unchanged, so it is not a count change — a move, not an add.)
// It was 184 until then (PRD #1171 M1 added POST /api/worker/runs/{id}/codex/release and
// POST /api/worker/runs/{id}/codex/refresh — the Bearer-only Codex credential
// release/refresh bridge, both worker-authenticated and both noLimiter, like the other
// worker /runs/{id}/... routes they sit beside.)
// It was 182 until then (PRD #1147 M1 added the six id-keyed codex credential writes —
// POST/PATCH/DELETE for /api/me/secrets/codex_auth and /api/me/secrets/openai_api_key,
// all cookie-only and all noLimiter, like the anthropic writes they sit beside.)
// It was 176 until then (PRD #1093 M2 added GET, PUT and DELETE /api/schedules/pause —
// the user-level pause-all-schedules singleton: read the normalized state, pause with an
// optional auto-resume until, and resume. All three carry noLimiter.)
// It was 173 until then (PRD #836 M6 added POST /api/admin/release-check/snooze — the
// admin escalation-banner server-side snooze, keyed to the current release tag).
// It was 172 until then (PRD #836 M3 added GET /api/admin/release-check and POST
// /api/admin/release-check — the admin Updates-card read plus the "Check now" trigger).
// It was 170 until then (issue #559 added GET /api/worker/runs/{id}/ownership —
// the interactive park-skip ownership/terminality probe).
// It was 169 until then (PRD #685 M1 added GET /api/branding, GET
// /api/branding/logo/{slot}, PUT /api/admin/branding/logo/{slot} and DELETE
// /api/admin/branding/logo/{slot} — the public instance-branding config + logo reads
// and the admin logo upload/clear writes).
// It was 165 until then — but that count was NOT because the API gained a route. The
// go-chi/chi v5.3.2 bump (PR go-chi/chi#1148, "don't drop handlers that collide with a
// Mount()/Route() pattern") made chi.Walk enumerate PUT /api/me/judge, an existing
// route (SetJudgeEnabled, PRD #46) whose pattern collides with the Route("/me/judge")
// read subrouter; Walk silently skipped the colliding handler through v5.3.1. The
// route always SERVED (verified 200 on both versions) — only its visibility to this
// table changed. This is the sole case in this list where the count moved without a
// route being added.
// It was 164 until then (PRD #702 M4 added POST /api/admin/agent-source/update-check —
// the cookie-only admin ls-remote of the CONFIGURED source that persists remote facts;
// GET/status DERIVE "update available" from those facts with no egress).
// It was 163 until then (PRD #702 M2 added POST /api/admin/agent-source/resolve-latest —
// the cookie-only admin ls-remote that resolves the latest semver tag for a typed, unsaved
// source URL).
// It was 162 until then (PRD #636 M1 added POST /api/schedules/{id}/add-repo — the
// custom multi-repo "add another repo" endpoint that replicates a schedule's config onto
// another owned repo as a grouped sibling).
// It was 161 until then (PRD #602 M4 added GET /api/admin/agent-source, POST
// /api/admin/agent-source/sync and POST /api/admin/agent-source/apply — the admin
// agent-source config/status read plus the "Sync now" and approve-and-apply writes).
// It was 158 until then (PRD #576 M6 added POST
// /api/repos/{id}/github-project-sync/autocreate-columns — create a fresh uzi-owned
// Status field on an adopted board so skipped columns become synced ones).
// It was 157 until then (PRD #576 M3 added POST
// /api/repos/{id}/github-project-sync/resync — re-seed an already-linked board to pick
// up newly-added Status options).
// It was 156 until then (PRD #576 M1 added GET
// /api/repos/{id}/github-project-sync/owner-type — the Adopt-first Provision nudge's
// owner-type read).
// It was 155 until then (PRD #557 added GET+PUT /api/repos/{id}/github-project-sync/
// visibility and POST+DELETE /api/repos/{id}/github-project-sync/collaborators — the
// four board-access routes).
// It was 151 until then (issue #534 relocated the four github-project-sync routes
// from /api/admin/repos/{id}/... to /api/repos/{id}/... — a move, not a count change).
// It was 150 until PRD #364 M4 added POST
// /api/admin/repos/{id}/github-project-sync/provision, 149 until PRD #364 M7 added GET
// /api/admin/repos/{id}/github-project-sync, 147 until PRD #364 M3 added POST and DELETE
// /api/admin/repos/{id}/github-project-sync, 146 until PRD #66 M9 added GET
// /api/admin/blocked-repos, 144 until PRD #66 M8 added POST and DELETE
// /api/admin/repos/{id}/guardrail-override, 143 until PRD #66 M3 added GET
// /api/admin/guardrail-impact, 142 until PRD #122 M8 added POST
// /api/worker/runs/{id}/publish, and 141 until `c309e8a0` added GET
// /api/admin/cli-tokens.
// PRD #3244 M1 added POST /api/worker/runs/{id}/lead-config (noLimiter, like decisions-memo);
// the table had 388 rows after it. PRD #3244 M3 added GET /api/runs/{id}/lead-config (noLimiter, an
// owner-or-admin read like /review), making it 389 rows. Issue #3811 adds the two owner-only
// cross-check history reads, making it 391 rows. The earlier history figures above were not re-tallied.
// Issue #3251 adds POST /api/worker/runs/{id}/codex-catalog-default (noLimiter, like lead-config).
// PRD #4205 adds POST /api/admin/workers/{id}/hibernate, POST /api/admin/workers/{id}/wake and
// POST /api/controller/workers/{workerID}/hibernation (all noLimiter), making the table 411 rows
// (len(wantRouteMounts) at that change). Issue #4334 adds GET /api/admin/repo-activity (noLimiter); re-tallied at that change,
// len(wantRouteMounts) is 414 (the earlier figures above were not re-tallied).
// PRD #4208 adds the two noLimiter inventory/exclusion-final routes, making 416 rows.
// PRD #4416 M1 adds the five per-repo environment variable routes (GET /api/repos/{id}/env,
// PUT and DELETE /api/repos/{id}/env/{name}, POST .../disable and .../enable; local DB reads and
// writes with no forge call), making 421 rows; re-tallied at that change. M2 puts the four writes
// under authLimiter (the per-user secret-write budget) and adds the noLimiter worker route
// GET /api/worker/runs/{id}/run-env-redact (422 rows). M4 adds the five user-level routes
// (GET /api/me/env/, PUT and DELETE /api/me/env/{name}, POST .../disable and .../enable), five more rows; re-tallied at this change, len(wantRouteMounts) is 489 (the 422 figure above predates other
// routes added since and was not carried forward row by row).
// THIS SENTENCE IS DOWNSTREAM OF ANY NEW ROUTE — see the note above wantRouteMounts for
// which lines a mount-adder owns.
//
// noLimiter marks a route that carries NO per-user limiter. Spelling that out
// (rather than omitting the route) is what makes an ADDED-without-a-limiter route
// visible: the table enumerates every route in the API, so a new one fails
// TestEveryRouteCarriesItsExpectedPerUserLimiter until someone writes a row for it
// and thereby decides whether it needs a budget.
const (
	noLimiter   = ""
	limAuth     = "authLimiter"
	limForge    = "forgeLimiter"
	limSlackDM  = "slackDMLimiter"
	limChat     = "chatLimiter"
	limProposal = "proposalLimiter"
	limJudge    = "judgeLimiter"
	limHosted   = "hostedLimiter"
	limCLIPoll  = "cliPollLimiter"
	// PRD #102 M5. Dedicated rather than shared with limForge: a reorder makes zero
	// forge calls, so charging it to the forge budget would let a burst of dragging
	// starve the user's real forge operations.
	limBoardOrder = "boardOrderLimiter"
	// PRD #1908 D-B. The dedicated per-user budget of the whole /api/v1 subtree (job clients
	// poll, which authLimiter's 10/min cannot carry), mounted by r.Use after RequireV1Caller.
	limV1 = "v1Limiter"
	// PRD #1910 D7. The OAuth token and revoke endpoints' budget: a PER-IP Middleware mount (so a
	// noLimiter row here, like the authorize route) plus a per-client Allow inside the handler.
	limOAuth = "oauthLimiter"
	// POST /api/v1/jobs carries BOTH: the subtree's v1Limiter and, per route, authLimiter (a
	// create is the spend action). A route with two per-user limiters is spelled with this
	// constant; perUserLimiterOn joins the names in limiterNames order.
	limAuthAndV1 = limAuth + "+" + limV1
)

type routeMount struct {
	method  string
	pattern string
	limiter string
}

// wantRouteMounts is the complete route table of h.Routes(...) with hosted-worker
// support ON, each row naming the per-user limiter mounted on it. 141 rows / 24
// limiter mounts as of ad6c63d9 — both figures are that tree's inventory and will
// drift; the durable claim is that the list is COMPLETE, which is what
// TestEveryRouteCarriesItsExpectedPerUserLimiter enforces in both directions.
//
// The vault's password/passphrase surfaces use authLimiter: POST /api/vault/unlock,
// POST /api/vault/enable and POST /api/vault/passphrase. Disabling protection also
// uses that limiter class to bound conversion requests.
//
// NOTE on authLimiter: it is mounted BOTH ways. Its per-IP Middleware sits on
// /register, /login, /config, the OIDC pair and /cli/start. Its PerUserMiddleware
// protects /cli/approve, /vault/unlock, /vault/enable, /vault/disable, /vault/passphrase,
// /admin/cli-tokens, /admin/products, /admin/product-tokens, the product-token mint
// POST /me/product-tokens/ and POST /v1/jobs (a per-route mount inside the /api/v1
// subtree, whose own r.Use is v1Limiter since PRD #1908 D-B, so every /api/v1 route
// inherits THAT one and only the create adds authLimiter).
// This table covers the per-user mounts ONLY —
// the per-IP ones read as noLimiter here and are not guarded by this file.
// e2e/run-e2e.sh asserts a 429 on /api/auth/login, which is the per-IP mount and closes
// none of the 28.
//
// 🔴 WHICH LINES A MOUNT-ADDER OWNS, because two numerals in this paragraph and one at
// the `lim*` constants above were rotted by a single commit — `c309e8a0`, which added
// GET /api/admin/cli-tokens as the FOURTH auth per-user mount and the 142nd table row:
//
//	any new ROUTE                  -> the "143-row table" sentence at the lim* constants
//	a new AUTH per-user mount      -> this paragraph: the four-route list AND the "25"
//
// Both figures are this commit's inventory. THE TABLE BELOW IS THE MECHANISM THAT FAILS
// WHEN THE TREE MOVES; this prose only has to stop lying, which is why it is bound to a
// tip rather than derived — deriving it would put a second parser in the file and give it
// a way to be self-consistently wrong.
//
// The pattern is measured rather than argued, and this file ran the experiment on itself:
// across `c309e8a0`, every SHA-BOUND claim here survived (the `ad6c63d9` figures at :27
// and below) and every UNBOUND one rotted (three of three, each way).
var wantRouteMounts = []routeMount{
	// PRD #1906 M1: egress profiles (named site lists). Reads in the admin read group,
	// writes cookie-only; every one a local DB statement with no forge call → noLimiter.
	{"GET", "/api/admin/egress-profiles", noLimiter},
	{"GET", "/api/admin/egress-profiles/{name}", noLimiter},
	// Admin-shared provider definitions (PRD #4324): local DB reads and writes, no egress.
	{"GET", "/api/admin/providers", noLimiter},
	{"GET", "/api/admin/providers/{id}", noLimiter},
	// PRD #4540 M2: the recipient grants of an organization-funded definition, local DB reads and writes.
	{"GET", "/api/admin/providers/{id}/grants", noLimiter},
	{"PUT", "/api/admin/providers/{id}/grants/{user_id}", noLimiter},
	{"DELETE", "/api/admin/providers/{id}/grants/{user_id}", noLimiter},
	{"PUT", "/api/admin/providers/{id}/all-users", noLimiter},
	{"POST", "/api/admin/providers/{id}/revoke-recipients", noLimiter},
	{"POST", "/api/admin/providers", noLimiter},
	{"PATCH", "/api/admin/providers/{id}", noLimiter},
	{"POST", "/api/admin/providers/{id}/retire", noLimiter},
	{"DELETE", "/api/admin/providers/{id}", noLimiter},
	// PRD #4540: the organization key writes are local DB writes. The admin Test dials the definition's
	// own gateway but is limited inside the handler (one in flight per definition, four instance-wide,
	// 30 per definition per hour), not by a route limiter.
	{"PUT", "/api/admin/providers/{id}/key", noLimiter},
	{"DELETE", "/api/admin/providers/{id}/key", noLimiter},
	{"PATCH", "/api/admin/providers/{id}/key/enabled", noLimiter},
	{"POST", "/api/admin/providers/{id}/test", noLimiter},
	// PRD #3989: admin-issued reset link, a cookie-only admin DB write with no per-user limiter.
	{"POST", "/api/admin/users/{id}/reset-link", noLimiter},
	{"POST", "/api/admin/egress-profiles", noLimiter},
	{"PUT", "/api/admin/egress-profiles/{name}", noLimiter},
	{"PUT", "/api/me/providers/claude-source", noLimiter},
	// Issue #4323: owned local DB source selection, with no outbound probe.
	{"PUT", "/api/me/providers/codex-source", noLimiter},
	{"PUT", "/api/me/providers/{id}/key", noLimiter},
	{"DELETE", "/api/admin/egress-profiles/{name}", noLimiter},
	// PRD #685 M1: admin clear of a branding logo — cookie-only admin DB delete, no
	// forge call → noLimiter, like the settings PUT and guardrail-override it sits
	// beside.
	{"DELETE", "/api/admin/branding/logo/{slot}", noLimiter},
	// PRD #1184 M2: admin cross-user Mark-done UNDO — a cookie-only admin DB delete of the
	// set_via='admin' rows on a coordinate, no forge call → noLimiter.
	{"DELETE", "/api/admin/judge/recommendations/disposition", noLimiter},
	// PRD #66 M8 (D8): admin per-repo guardrail override revoke — an admin-only,
	// unscoped-by-id DB write, no forge call → noLimiter.
	{"DELETE", "/api/admin/repos/{id}/guardrail-override", noLimiter},
	// PRD #1907 M4: admin soft delete of a product (D9) — a cookie-only admin DB write,
	// no forge call → noLimiter, like every sibling admin write.
	{"DELETE", "/api/admin/products/{id}", noLimiter},
	// PRD #1976 M1: revoke one site-list allowance — a cookie-only admin DB write → noLimiter.
	{"DELETE", "/api/admin/products/{id}/egress-profiles/{name}", noLimiter},
	{"DELETE", "/api/agent-templates/{id}", noLimiter},
	{"DELETE", "/api/forge/connections/{id}", noLimiter},
	{"DELETE", "/api/issue-trackers/connections/{id}", noLimiter},
	{"DELETE", "/api/me/cli-tokens/{id}", noLimiter},
	{"DELETE", "/api/me/providers/{id}", noLimiter},
	{"DELETE", "/api/me/providers/{id}/key", noLimiter},
	// PRD #1907 M5: revoke one of the caller's own product tokens, a cookie-only,
	// owner-scoped DB write → noLimiter, like the CLI-token revoke above.
	{"DELETE", "/api/me/product-tokens/{id}", noLimiter},
	{"DELETE", "/api/me/memory/{id}", noLimiter},
	// PRD #4416 M4: the user-level environment variable writes, limAuth like the repo ones.
	{"DELETE", "/api/me/env/{name}", limAuth},
	{"DELETE", "/api/me/secrets/anthropic_token", noLimiter},
	{"DELETE", "/api/me/secrets/anthropic_token/{id}", noLimiter},
	// PRD #1147 M1 codex credential deletes: owner-scoped DB delete, no forge call, no
	// spendable mint → noLimiter, exactly like the anthropic id-keyed delete above.
	{"DELETE", "/api/me/secrets/codex_auth/{id}", noLimiter},
	{"DELETE", "/api/me/secrets/openai_api_key/{id}", noLimiter},
	// Explicit per-repo remove (PRD #357): owner-scoped DB delete, no forge call →
	// noLimiter, like the schedule/connection deletes it sits beside.
	{"DELETE", "/api/repos/{id}", noLimiter},
	{"DELETE", "/api/repos/{id}/env/{name}", limAuth},
	// GitHub Projects v2 sync disable (issue #534, PRD #364 follow-up): relocated
	// from /admin to the owner-or-admin /repos group (D4). Owner preflight + DB
	// teardown, no user-spammable forge proxying → noLimiter, like the admin write
	// group it left.
	{"DELETE", "/api/repos/{id}/github-project-sync", noLimiter},
	// PRD #557 board-access revoke: same owner-or-admin write group as the sibling
	// github-project-sync routes → noLimiter.
	{"DELETE", "/api/repos/{id}/github-project-sync/collaborators", noLimiter},
	{"DELETE", "/api/runs/{id}/review/recommendations/{recID}/disposition", noLimiter},
	// Schedule delete (PRD #241 M4): owner-scoped DB delete, no forge read → noLimiter.
	{"DELETE", "/api/schedules/{id}", noLimiter},
	{"DELETE", "/api/skills/{id}", noLimiter},
	{"DELETE", "/api/tool-allowlist/{id}", noLimiter},
	{"DELETE", "/api/workers/{id}", limHosted},
	// The one admin read that carries a per-user budget: it enumerates standing
	// credentials, so it rides the credential-surface limiter. Its bucket is keyed by
	// (pattern, user) and is therefore disjoint from the other authLimiter mounts.
	{"GET", "/api/admin/cli-tokens", limAuth},
	// PRD #1907 M4: the product registry and the product-credential inventory (the
	// /cli-tokens sibling) ride the same credential-surface limiter, each in its own
	// (pattern, user) bucket.
	{"GET", "/api/admin/products", limAuth},
	{"GET", "/api/admin/products/{id}/skills", limAuth},
	// PRD #1976 M1: a product's site-list allowance read, like its skills read beside it.
	{"GET", "/api/admin/products/{id}/egress-profiles", limAuth},
	{"GET", "/api/admin/product-tokens", limAuth},
	// PRD #66 M9 (D8): the admin cross-user blocked-repos list reads the STORED
	// privilege_report (no forge call) → noLimiter.
	{"GET", "/api/admin/blocked-repos", noLimiter},
	// Issue #4334: the admin repo-activity read is a DB-only cross-user list, like blocked-repos.
	{"GET", "/api/admin/repo-activity", noLimiter},
	// PRD #66 M3: the live guardrail impact scan carries the per-user forge budget,
	// like POST /{id}/privilege-check — it makes the same class of upstream forge
	// reads (2 + 2×repos), so it draws from the forge pocket rather than none.
	{"GET", "/api/admin/guardrail-impact", limForge},
	// PRD #1484 M1: the admin-health document — a cache-backed read, no forge call →
	// noLimiter, like the release-check GET.
	{"GET", "/api/admin/health", noLimiter},
	// PRD #1184 M1: the admin "All users" judge aggregate reads — deduped recommendations,
	// the cross-user triage strip and filter-chip counts. Reads of stored review rows, no
	// forge call → noLimiter, like /admin/runs beside them.
	{"GET", "/api/admin/judge/category-stats", noLimiter},
	{"GET", "/api/admin/judge/recommendations", noLimiter},
	// PRD #1184 M3: the admin "All users" issue DRAFT read for a coordinate's newest open
	// occurrence. A READ (no forge write, no token spend) in the admin read group → noLimiter,
	// like the aggregate reads it sits beside; the FILE write is a separate POST below.
	{"GET", "/api/admin/judge/recommendations/issue-draft", noLimiter},
	{"GET", "/api/admin/judge/stats", noLimiter},
	{"GET", "/api/admin/rate-limits", noLimiter},
	// PRD #1209 M3: the admin per-account Codex rate-limit read — a store read (no forge
	// call, no token spend) in the admin read group → noLimiter, like /rate-limits beside it.
	{"GET", "/api/admin/codex-rate-limits", noLimiter},
	{"GET", "/api/admin/runs", noLimiter},
	{"GET", "/api/admin/run-writers", noLimiter},
	{"GET", "/api/admin/agent-source", noLimiter},
	// PRD #836 M3: the admin Updates-card data source — a cache-backed read, no forge
	// call → noLimiter, like the agent-source GET beside it.
	{"GET", "/api/admin/release-check", noLimiter},
	{"GET", "/api/admin/settings", noLimiter},
	{"GET", "/api/admin/holdout-images", noLimiter},
	{"GET", "/api/admin/maintenance", noLimiter},
	// PRD #4213 M2: the sizes editor. Local reads and writes (no token spend, no forge call).
	{"GET", "/api/admin/worker-sizes", noLimiter},
	{"PUT", "/api/admin/worker-sizes/{name}", noLimiter},
	{"POST", "/api/admin/worker-sizes/{name}/reset", noLimiter},
	{"DELETE", "/api/admin/worker-sizes/{name}", noLimiter},
	{"GET", "/api/admin/docker-allowlist-repos", noLimiter},
	{"GET", "/api/admin/slack/status", noLimiter},
	{"GET", "/api/admin/usage", noLimiter},
	// Issue #4684: scoped usage analytics. Store reads behind single-flight admission and an 8s
	// snapshot deadline (no forge call, no token spend) → noLimiter, like /usage beside them.
	{"GET", "/api/admin/analytics/options", noLimiter},
	{"GET", "/api/admin/analytics/spend", noLimiter},
	{"GET", "/api/admin/analytics/capacity", noLimiter},
	{"GET", "/api/admin/analytics/reliability", noLimiter},
	{"GET", "/api/admin/analytics/quality", noLimiter},
	{"GET", "/api/admin/analytics/flow", noLimiter},
	{"GET", "/api/admin/users", noLimiter},
	{"GET", "/api/admin/vault-migration", noLimiter},
	{"GET", "/api/admin/workers", noLimiter},
	{"GET", "/api/agent-templates/", noLimiter},
	{"GET", "/api/agent-templates/allocations", noLimiter},
	{"GET", "/api/agent-templates/{id}", noLimiter},
	// The shipped builtin definition (issue #201 M4a). noLimiter, like every
	// sibling here: it is a read of data embedded in the binary — no database
	// query beyond the row fetch the neighbours already do, no external call, and
	// it is gated to callers who pass the template WRITE authz.
	{"GET", "/api/agent-templates/{id}/builtin", noLimiter},
	{"GET", "/api/agent-templates/{id}/rendered", noLimiter},
	{"GET", "/api/agent-templates/{id}/skills", noLimiter},
	{"GET", "/api/auth/cli/request/{id}", noLimiter},
	// PRD #1910 M2: the consent half of the OAuth server. authorize is unauthenticated and
	// fronted by authLimiter's PER-IP middleware (not guarded by this table → noLimiter); the
	// request read is a cookie-session DB read.
	{"GET", "/api/oauth/authorize", noLimiter},
	{"GET", "/api/oauth/requests/{id}", noLimiter},
	// PRD #1910 M3: the token endpoint is unauthenticated (client-authenticated inside the handler) and
	// fronted by oauthLimiter's PER-IP middleware, not guarded by this per-user table → noLimiter;
	// TestOAuthTokenIsBehindThePerIPOAuthLimiter pins the mount.
	{"POST", "/api/oauth/token", noLimiter},
	// PRD #1910 M4: the RFC 7009 revoke endpoint is mounted exactly like the token endpoint.
	// TestOAuthRevokeIsBehindThePerIPOAuthLimiter pins the mount.
	{"POST", "/api/oauth/revoke", noLimiter},
	{"GET", "/api/auth/config", noLimiter},
	{"GET", "/api/auth/me", noLimiter},
	{"GET", "/api/auth/oidc/callback", noLimiter},
	{"GET", "/api/auth/oidc/login", noLimiter},
	// PRD #685 M1: public branding config + logo bytes. Unauthenticated by design (like
	// /api/version) so the signed-out shell can brand itself → noLimiter. GetBranding
	// returns an allowlisted struct (Risk R1); the logo route serves cacheable bytes.
	{"GET", "/api/branding", noLimiter},
	{"GET", "/api/branding/logo/{slot}", noLimiter},
	{"GET", "/api/chats/", noLimiter},
	{"GET", "/api/controller/poll", noLimiter},
	// PRD #1906 M3: the fetcher control routes. Authenticated by the fetcher's single
	// service credential (no user to key a per-user bucket on); the per-run caps are the
	// admission itself (Begin's reservation), so no limiter → noLimiter.
	{"POST", "/api/fetcher/v1/begin", noLimiter},
	{"POST", "/api/fetcher/v1/complete", noLimiter},
	// PRD #333 M4: the Findings backlog read + the issue-draft read. Both are RequireUser
	// reads with no per-user limiter — owner-scoped, no forge call, no spend → noLimiter.
	{"GET", "/api/findings/", noLimiter},
	// PRD #1183 M3: the per-status tally read — owner-scoped, no forge call, no spend → noLimiter.
	{"GET", "/api/findings/stats", noLimiter},
	{"GET", "/api/findings/issue-draft", noLimiter},
	{"GET", "/api/findings/{id}/issue-draft", noLimiter},
	{"GET", "/api/forge/config", noLimiter},
	{"GET", "/api/forge/connections/", noLimiter},
	{"GET", "/api/forge/connections/{id}/projects", limForge},
	// PRD #4173 M4: the issue tracker connection list reads only the store; projects and tags
	// call the issue tracker, so they ride the per-user forge budget.
	{"GET", "/api/issue-trackers/config", noLimiter},
	{"GET", "/api/issue-trackers/connections/", noLimiter},
	{"GET", "/api/issue-trackers/connections/{id}/projects", limForge},
	{"GET", "/api/issue-trackers/connections/{id}/tags", limForge},
	{"GET", "/api/health", noLimiter},
	{"GET", "/api/me/cli-tokens/", noLimiter},
	{"GET", "/api/me/providers/", noLimiter},
	{"GET", "/api/me/providers/{id}", noLimiter},
	// PRD #1907 M5: the caller's own product-token list and the mint picker, cookie-only
	// metadata reads with no forge call → noLimiter, like the CLI-token list above.
	{"GET", "/api/me/product-tokens/", noLimiter},
	// PRD #1910 M3: the caller's live OAuth connections, a cookie-only plain read like the product-token list.
	{"GET", "/api/me/oauth-connections/", noLimiter},
	// PRD #1910 M5: the owner's revoke of one connection, a cookie-only local write → noLimiter.
	{"POST", "/api/me/oauth-connections/{id}/revoke", noLimiter},
	// PRD #1910 M5: a product's live connections, an admin read a uza_ token may make → limAuth.
	{"GET", "/api/admin/products/{id}/connections", limAuth},
	// PRD #1910 M5: the admin's revoke of one connection, a cookie-only admin DB write → noLimiter.
	{"POST", "/api/admin/oauth-connections/{id}/revoke", noLimiter},
	{"GET", "/api/me/product-tokens/products", noLimiter},
	{"GET", "/api/me/judge/category-stats", noLimiter},
	{"GET", "/api/me/judge/recommendations", noLimiter},
	{"GET", "/api/me/judge/stats", noLimiter},
	// noLimiter, same reasoning as /me/judge/stats beside it: an authenticated read that
	// AppShell polls on a fixed interval for every logged-in user. A per-user budget here
	// would throttle the app's own shell — the badge would silently stop updating for a
	// user doing nothing wrong — and the endpoint spends nothing: one indexed
	// user-scoped query, no forge call, no model call (PRD #113 M6).
	{"GET", "/api/me/workers/upgrade-summary", noLimiter},
	// noLimiter, same class and reasoning as the two badge-count reads above
	// (/me/judge/stats, /me/workers/upgrade-summary): AppShell polls it for every
	// logged-in user to feed the Runs nav badge (PRD #239), so a per-user budget would
	// throttle the app's own shell; it spends nothing — one indexed user-scoped
	// count(*), no forge or model call.
	{"GET", "/api/me/runs/in-progress-count", noLimiter},
	// noLimiter, same class as the Runs badge count above: AppShell polls it to feed the
	// Evals nav badge (#5139); one owner-scoped count(*), no forge or model call.
	{"GET", "/api/me/evals/in-progress-count", noLimiter},
	// Schedule list/get (PRD #241 M4): owner-scoped reads, no forge → noLimiter.
	{"GET", "/api/me/schedules/", noLimiter},
	{"GET", "/api/maintenance/", noLimiter},
	{"GET", "/api/schedules/{id}", noLimiter},
	{"GET", "/api/schedules/{id}/ci-episodes", noLimiter},
	// Pause-all singleton (PRD #1093 M2, D7): the user-level kill switch. All three are
	// owner-scoped writes/reads on the caller's own users row — a boolean + nullable
	// timestamp, no forge call, no token spend, mints nothing → noLimiter, matching the
	// other schedule reads/writes and the /me/* toggles.
	{"GET", "/api/schedules/pause", noLimiter},
	{"PUT", "/api/schedules/pause", noLimiter},
	{"DELETE", "/api/schedules/pause", noLimiter},
	{"GET", "/api/me/memory/", noLimiter},
	{"GET", "/api/me/rate-limits", noLimiter},
	// PRD #1209 M3: the caller's own per-account Codex rate-limit read — an owner-scoped
	// store read, RequireUser, no limiter, like /me/rate-limits beside it.
	{"GET", "/api/me/codex-rate-limits", noLimiter},
	// PRD #3254: the effective-settings view. Owner-scoped reads of the caller's own state, no
	// forge or provider call, no token spend → noLimiter, like /me/settings.
	{"GET", "/api/me/effective-settings", noLimiter},
	// PRD #3264 M3: the caller's own restricted template list (ListMyAgentTemplates), an
	// owner-scoped store read, no spend, no forge call.
	{"GET", "/api/me/agent-templates", noLimiter},
	{"GET", "/api/me/secrets/", noLimiter},
	{"GET", "/api/me/secrets/{kind}/{id}/dependents", noLimiter},
	{"GET", "/api/me/settings/", noLimiter},
	// Issue #4784: per-user module documents, cookie-only local DB reads and writes, no
	// forge call and no spend -> noLimiter.
	{"GET", "/api/modules/{module_id}/user-data/", noLimiter},
	{"PUT", "/api/modules/{module_id}/user-data/", noLimiter},
	{"DELETE", "/api/modules/{module_id}/user-data/", noLimiter},
	{"GET", "/api/me/slack/", noLimiter},
	{"GET", "/api/me/slack/prefs", noLimiter},
	// PRD #1349 M5: the owner-wide custody hold list + aggregate. Owner-scoped RequireUser read,
	// no forge call, no token spend → noLimiter, like the owner recovery-archive reads.
	{"GET", "/api/recovery/holds", noLimiter},
	{"GET", "/api/repos/", noLimiter},
	{"GET", "/api/repos/{id}/board", noLimiter},
	{"GET", "/api/repos/{id}/board/prefs", noLimiter},
	// GitHub Projects v2 sync status read (issue #534, PRD #364 follow-up): relocated
	// from the admin READ group to owner-or-admin /repos (D4). A read of the stored
	// projection, no forge call → noLimiter.
	{"GET", "/api/repos/{id}/github-project-sync", noLimiter},
	// PRD #576 M1 owner-type read for the Adopt-first Provision nudge: a lazy forge
	// round-trip on the same owner-or-admin group as the sibling routes → noLimiter.
	{"GET", "/api/repos/{id}/github-project-sync/owner-type", noLimiter},
	// PRD #557 board-access visibility read: a lazy forge round-trip on the same
	// owner-or-admin group as the sibling routes → noLimiter, like the sibling reads.
	{"GET", "/api/repos/{id}/github-project-sync/visibility", noLimiter},
	{"GET", "/api/repos/{id}/issues/{iid}", limForge},
	// PRD #1255 M2a forge views: read-only open-pulls and CI-runs reads. Each proxies
	// the repo's forge on demand (ListMergeRequestRefs/ListChecks/ListWorkflowRuns), so it
	// carries the per-user forge budget, like GET /{id}/issues/{iid} above it.
	{"GET", "/api/repos/{id}/pulls", limForge},
	{"GET", "/api/repos/{id}/pulls/{iid}", limForge},
	{"GET", "/api/repos/{id}/ci/runs", limForge},
	{"GET", "/api/repos/{id}/ci/runs/{run_id}", limForge},
	{"GET", "/api/repos/{id}/tool-profile", noLimiter},
	{"GET", "/api/repos/{id}/env", noLimiter},
	{"GET", "/api/me/env/", noLimiter},
	// Issue #3811: owner-only bounded local history reads, no forge call or token spend.
	{"GET", "/api/cross-checks", noLimiter},
	{"GET", "/api/cross-checks/availability", noLimiter},
	{"POST", "/api/evals", noLimiter},
	{"GET", "/api/evals/publication/{repo}", noLimiter},
	{"PUT", "/api/evals/publication/{repo}", noLimiter},
	{"POST", "/api/evals/publication/verify-cleanup/{publication-id}", limForge},
	{"GET", "/api/evals/{id}", noLimiter},
	{"POST", "/api/evals/{id}/confirm", noLimiter},
	{"GET", "/api/evals/{id}/holdout", noLimiter},
	{"PUT", "/api/evals/{id}/holdout", noLimiter},
	{"POST", "/api/evals/{id}/holdout/verify", noLimiter},
	{"GET", "/api/evals/{id}/trials/{trial}/patch", noLimiter},
	// Issue #4809 M2: owner-scoped local reads and state changes, no forge call or token spend.
	{"GET", "/api/evals", noLimiter},
	{"GET", "/api/evals/{id}/report", noLimiter},
	{"GET", "/api/evals/compare", noLimiter},
	{"PUT", "/api/evals/weights", noLimiter},
	{"POST", "/api/evals/{id}/cancel", noLimiter},
	{"POST", "/api/evals/{id}/extend", noLimiter},
	{"DELETE", "/api/evals/{id}", noLimiter},
	{"GET", "/api/runs/", noLimiter},
	{"GET", "/api/runs/{id}", noLimiter},
	// PRD #1296 M2 owner recovery-archive routes. noLimiter — owner-scoped DB reads/writes
	// with no forge call and no token spend (the streaming download is bounded by the
	// recovery service's own per-process concurrency cap, not a per-user limiter).
	{"GET", "/api/runs/{id}/archives", noLimiter},
	// PRD #1906 M3: the owner read of a research run's source log. Owner-scoped, no forge
	// call, no spend → noLimiter, like the archives list.
	{"GET", "/api/runs/{id}/fetches", noLimiter},
	{"GET", "/api/runs/{id}/archives/{captureID}/download", noLimiter},
	{"DELETE", "/api/runs/{id}/archives/{captureID}", noLimiter},
	// PRD #1349 M5: the exact owner custody-hold DISCARD, in the same RequireUser /runs group
	// and same owner-or-404 gate as the archive DELETE above. Owner-scoped, no forge call, no
	// token spend → noLimiter; the ?confirm=discard mutation gate is the handler's, not a limiter.
	{"DELETE", "/api/runs/{id}/recovery-holds/{holdID}", noLimiter},
	// Issue #2545: the owner held-publication list and early expiry, in the same RequireUser /runs
	// group and owner-or-404 gate as the hold DISCARD above. Local DB read and write, no forge
	// call (the sweeper pass deletes the refs) and no spend -> noLimiter.
	{"GET", "/api/runs/{id}/held-publications", noLimiter},
	{"POST", "/api/runs/{id}/held-publications/expire", noLimiter},
	{"GET", "/api/runs/{id}/inputs", noLimiter},
	{"GET", "/api/runs/{id}/lead-config", noLimiter},
	{"GET", "/api/runs/{id}/messages", noLimiter},
	{"GET", "/api/runs/{id}/review", noLimiter},
	// PRD #400 M4a: the handoff task diff-review read. No limiter — a plain owner-or-admin
	// read, no forge write, no token spend, matching the /review read above it.
	{"GET", "/api/runs/{id}/task-review", noLimiter},
	{"GET", "/api/runs/{id}/review/recommendations/{recID}/issue-draft", noLimiter},
	{"GET", "/api/skills/", noLimiter},
	{"GET", "/api/skills/{id}", noLimiter},
	{"GET", "/api/tool-allowlist/", noLimiter},
	{"GET", "/api/usage", noLimiter},
	{"GET", "/api/analytics/options", noLimiter},
	{"GET", "/api/analytics/spend", noLimiter},
	{"GET", "/api/analytics/capacity", noLimiter},
	{"GET", "/api/analytics/reliability", noLimiter},
	{"GET", "/api/analytics/quality", noLimiter},
	{"GET", "/api/analytics/flow", noLimiter},
	// PRD #1907 M3 (D15): the stable external API's whoami. The per-user limiter (v1Limiter
	// since PRD #1908 D-B) is mounted on the whole /api/v1 subtree after RequireV1Caller
	// (routes_v1.go), so it keys on the caller's user, not the token: minting more tokens
	// buys no budget.
	{"GET", "/api/v1/whoami", limV1},
	// PRD #1909 M2: the input-file upload rides only the subtree's per-user v1Limiter; the byte
	// quotas (workersvc.JobFiles.Reserve) bound what a caller can store.
	{"POST", "/api/v1/files", limV1},
	// PRD #1909 M5: the job-file reads (the listing above and the download) ride only the subtree's
	// per-user v1Limiter, like the other jobs:read routes.
	{"GET", "/api/v1/files/{id}", limV1},
	// PRD #1908 M5: the jobs endpoints. Every /api/v1 route inherits v1Limiter from the
	// subtree's r.Use; the create additionally rides authLimiter per user (D-B).
	{"GET", "/api/v1/jobs", limV1},
	{"POST", "/api/v1/jobs", limAuthAndV1},
	{"GET", "/api/v1/jobs/{id}", limV1},
	{"POST", "/api/v1/jobs/{id}/cancel", limV1},
	{"GET", "/api/v1/jobs/{id}/files", limV1},
	{"GET", "/api/v1/jobs/{id}/messages", limV1},
	{"GET", "/api/v1/jobs/{id}/result", limV1},
	{"GET", "/api/vault/status", noLimiter},
	{"GET", "/api/version", noLimiter},
	{"GET", "/api/worker/chat/runs", noLimiter},
	{"GET", "/api/worker/chat/runs/{id}", noLimiter},
	{"GET", "/api/worker/chat/runs/{id}/messages", noLimiter},
	{"GET", "/api/worker/runs/{id}/follow-ups", noLimiter},
	{"GET", "/api/worker/runs/{id}/forge/issues", noLimiter},
	{"GET", "/api/worker/runs/{id}/forge/issues/{iid}", noLimiter},
	{"GET", "/api/worker/runs/{id}/forge/issues/{iid}/label-events", noLimiter},
	{"GET", "/api/worker/runs/{id}/forge/latest-pipeline", noLimiter},
	{"GET", "/api/worker/runs/{id}/forge/merge-requests/{iid}", noLimiter},
	{"GET", "/api/worker/runs/{id}/forge/pipelines/{pipeline_id}/jobs", noLimiter},
	{"GET", "/api/worker/runs/{id}/inputs", noLimiter},
	{"GET", "/api/worker/runs/{id}/eval-wall", noLimiter},
	{"GET", "/api/worker/runs/{id}/memory", noLimiter},
	{"GET", "/api/worker/runs/{id}/decisions-memo", noLimiter},
	{"GET", "/api/worker/runs/{id}/interrupted-calls", noLimiter},
	{"GET", "/api/worker/runs/{id}/message-gaps", noLimiter},
	{"GET", "/api/worker/runs/{id}/orphan-classification", noLimiter},
	{"GET", "/api/worker/runs/{id}/ownership", noLimiter},
	{"GET", "/api/worker/runs/{id}/recovery-holds", noLimiter},
	{"POST", "/api/worker/terminal-rejections", noLimiter},
	{"GET", "/api/worker/runs/{id}/terminal-rejection-custody", noLimiter},
	{"GET", "/api/worker/runs/{id}/trace", noLimiter},
	{"GET", "/api/workers/", noLimiter},
	{"GET", "/api/workers/hosted/config", noLimiter},
	{"GET", "/api/ws", noLimiter},
	{"PATCH", "/api/admin/users/{id}", noLimiter},
	{"PATCH", "/api/me/providers/{id}/key/enabled", noLimiter},
	{"PATCH", "/api/me/providers/{id}/endpoint", noLimiter},
	{"PATCH", "/api/me/providers/{id}", noLimiter},
	// PRD #1907 M4: admin edit of a product's description / enabled flag — cookie-only
	// admin DB write → noLimiter.
	{"PATCH", "/api/admin/products/{id}", noLimiter},
	{"PATCH", "/api/me/secrets/anthropic_token/{id}", noLimiter},
	{"PATCH", "/api/me/secrets/{kind}/{id}/enabled", noLimiter},
	// PRD #1147 M1 codex credential patches (rename / set-default / replace): owner-scoped
	// DB writes, no forge call, no spendable mint → noLimiter, like the anthropic PATCH above.
	{"PATCH", "/api/me/secrets/codex_auth/{id}", noLimiter},
	{"PATCH", "/api/me/secrets/openai_api_key/{id}", noLimiter},
	// The auto-selection pool toggle (PRD #111 M2, D13). noLimiter, and the choice
	// is deliberate rather than inherited: the credential-surface limiter (limAuth)
	// exists for routes that MINT, REVEAL or ENUMERATE standing credentials, and
	// this does none of those — it flips a boolean on a row the caller already owns.
	// Abusing it costs the attacker a write and gains them nothing they could not
	// already do with the cookie-only PATCH beside it. It sits under RequireUser
	// like PATCH /api/workers/{id} below, which is the same class and is likewise
	// unlimited.
	{"PATCH", "/api/me/secrets/anthropic_token/{id}/auto-eligible", noLimiter},
	{"PATCH", "/api/me/secrets/codex_auth/{id}/auto-eligible", noLimiter},
	{"PATCH", "/api/repos/{id}", noLimiter},
	// Expedite/undo a queued run's priority (PRD #320 M3): one owner-scoped, queued-only
	// UPDATE of runs.priority, no token spend, no forge write, no status touch → noLimiter.
	{"PATCH", "/api/runs/{id}/priority", noLimiter},
	// Schedule edit (PRD #241 M4): owner-scoped DB update, no forge → noLimiter.
	{"PATCH", "/api/schedules/{id}", noLimiter},
	{"PATCH", "/api/workers/{id}", noLimiter},
	{"POST", "/api/workers/{id}/cordon", noLimiter},
	{"DELETE", "/api/workers/{id}/cordon", noLimiter},
	// PRD #66 M8 (D8): admin per-repo guardrail override set — an admin-only,
	// unscoped-by-id DB write, no forge call → noLimiter.
	{"POST", "/api/admin/repos/{id}/guardrail-override", noLimiter},
	// issue #1432 M3: admin approve/reject of a member guardrail-override request. Both
	// are admin writes — a DB-only decision write plus (on approve) the audited per-repo
	// override set — with no forge call → noLimiter, like the other admin writes.
	{"POST", "/api/admin/override-requests/{id}/approve", noLimiter},
	{"POST", "/api/admin/override-requests/{id}/reject", noLimiter},
	// PRD #602 M4: agent-source "Sync now" + approve-and-apply — cookie-only admin
	// writes, no per-user forge/model spend → noLimiter.
	{"POST", "/api/admin/agent-source/sync", noLimiter},
	{"POST", "/api/admin/agent-source/apply", noLimiter},
	// PRD #702 M2: resolve the latest semver tag for a typed, unsaved source URL —
	// cookie-only admin, single bounded ls-remote round trip, no per-user spend → noLimiter.
	{"POST", "/api/admin/agent-source/resolve-latest", noLimiter},
	// PRD #702 M4: ls-remote the configured source and persist remote facts — cookie-only
	// admin, single bounded ls-remote round trip, no per-user forge/model spend → noLimiter.
	{"POST", "/api/admin/agent-source/update-check", noLimiter},
	// PRD #836 M3: "Check now" — cookie-only admin, a single bounded GitHub round trip,
	// no per-user forge/model spend → noLimiter, like the agent-source update-check above.
	{"POST", "/api/admin/release-check", noLimiter},
	// PRD #836 M6: snooze the escalation banner — cookie-only admin, a single local
	// app_settings upsert (no egress, no forge/model spend) → noLimiter, like the
	// release-check "Check now" above.
	{"POST", "/api/admin/release-check/snooze", noLimiter},
	// PRD #1484 D2: snooze the admin Danger health banner for the current episode, per
	// admin — cookie-only admin, a single local per-(episode, caller) upsert (no egress, no
	// forge/model spend) → noLimiter, like the release-check snooze above.
	{"POST", "/api/admin/health/snooze", noLimiter},
	// PRD #1907 M4: register a product and admin-revoke one product token (D8) —
	// cookie-only admin DB writes, no forge call → noLimiter.
	{"POST", "/api/admin/products", noLimiter},
	{"POST", "/api/admin/products/{id}/skills/apply", noLimiter},
	{"POST", "/api/admin/products/{id}/skills/sync", noLimiter},
	{"POST", "/api/admin/product-tokens/{id}/revoke", noLimiter},
	// PRD #1910 M1: rotate a product's OAuth client secret — a cookie-only admin DB write → noLimiter.
	{"POST", "/api/admin/products/{id}/oauth/secret", noLimiter},
	// PRD #1184 M3: the admin "All users" FILE issue write — files a coordinate's newest open
	// occurrence through the owner filer's forge path (claim-first → CreateIssue → settle). A
	// forge WRITE, so it carries forgeLimiter.PerUserMiddleware like the owner
	// POST /api/runs/{id}/review/recommendations/{recID}/issue → limForge, and unlike the
	// cookie-only, no-forge admin disposition writes it sits beside.
	{"POST", "/api/admin/judge/recommendations/issue", limForge},
	{"POST", "/api/agent-templates/", noLimiter},
	{"POST", "/api/agent-templates/{id}/reset", noLimiter},
	{"POST", "/api/auth/cli/approve", limAuth},
	// PRD #1910 M2: approve rides the per-user auth limiter like /cli/approve; deny does not.
	{"POST", "/api/oauth/requests/{id}/approve", limAuth},
	{"POST", "/api/oauth/requests/{id}/deny", noLimiter},
	{"POST", "/api/auth/cli/deny", noLimiter},
	{"POST", "/api/auth/cli/poll", noLimiter},
	{"POST", "/api/auth/cli/start", noLimiter},
	{"POST", "/api/auth/login", noLimiter},
	{"POST", "/api/auth/logout", noLimiter},
	{"POST", "/api/auth/register", noLimiter},
	// PRD #3989: the public account-reset routes ride the PER-IP auth limiter, so they read
	// as noLimiter here; TestResetLinkRoutesAreBehindThePerIPAuthLimiter pins the mount.
	{"POST", "/api/auth/reset/preview", noLimiter},
	{"POST", "/api/auth/reset/redeem", noLimiter},
	{"POST", "/api/chats/", limChat},
	// PRD #322 M1: cancel from a chat card is an emergency stop with no forge call, so it
	// carries NO per-user limiter (mounted like /{id}/end), NOT the forge budget the
	// start-run card carries.
	{"POST", "/api/chats/cancel-requests", noLimiter},
	{"POST", "/api/chats/run-requests", limForge},
	// PRD #322 M3: steer from a chat card enqueues a follow_up the worker consumes, so it
	// induces agent spend and rides the per-user chat limiter (like /{id}/messages), NOT
	// the forge budget the start-run card carries and NOT unlimited like cancel.
	{"POST", "/api/chats/steer-requests", limChat},
	{"POST", "/api/chats/{id}/continue", limChat},
	{"POST", "/api/chats/{id}/end", noLimiter},
	{"POST", "/api/chats/{id}/messages", limChat},
	// noLimiter, and this is a reasoned choice rather than the default (PRD #113 M4).
	// The per-user limiters key on the authenticated USER, and a controller request has
	// no user in context — it carries the fleet-scoped bearer credential, so
	// PerUserMiddleware cannot apply at all rather than being merely unhelpful. What is
	// left would be a per-IP budget, which is meaningless here: there is exactly one
	// controller principal, on a fixed ~10s cadence, dialing from a pod CIDR that is a
	// trusted proxy by construction. The real bounds on this endpoint are the ones that
	// fit it — a 1 MiB body cap and an explicit 512-entry cap — not a request rate.
	// Same reasoning, same answer as GET /api/controller/poll above.
	// PRD #333 M5: filing a forge issue from a finding is a forge WRITE on the caller's
	// connection, so it carries the per-user forge budget, mirroring the recommendation
	// file route below.
	{"POST", "/api/findings/issue", limForge},
	{"POST", "/api/findings/filing-operations/{operation-id}/release", noLimiter},
	{"POST", "/api/findings/{id}/issue", limForge},
	// PRD #333 M5: dismissing a finding is a LOCAL write — no forge call, no spend — so it
	// carries no per-user limiter, like the recommendation disposition write.
	{"POST", "/api/findings/{id}/dismiss", noLimiter},
	// PRD #1183 M3: bulk dismiss and undo-dismiss are LOCAL writes too — no forge call, no
	// spend — so neither carries a per-user limiter.
	{"POST", "/api/findings/dismiss", noLimiter},
	{"DELETE", "/api/findings/{id}/dismiss", noLimiter},
	// Issue #1723: human Mark done (single, bulk) and undo of either verdict are LOCAL writes
	// too — no forge call, no spend — so none carries a per-user limiter.
	{"POST", "/api/findings/{id}/done", noLimiter},
	{"POST", "/api/findings/done", noLimiter},
	{"DELETE", "/api/findings/{id}/disposition", noLimiter},
	{"POST", "/api/controller/status", noLimiter},
	// The holdout controller uses fleet authority and workers use an exact
	// attempt-bound identity. Neither surface carries a per-user limiter.
	{"GET", "/api/controller/holdouts", noLimiter},
	{"POST", "/api/controller/holdouts/{attemptID}/reserve", noLimiter},
	{"GET", "/api/controller/holdouts/{attemptID}/provision", noLimiter},
	{"POST", "/api/controller/holdouts/{attemptID}/provision", noLimiter},
	{"POST", "/api/controller/holdouts/{attemptID}/transition", noLimiter},
	{"GET", "/api/holdout-worker/{attemptID}/artifact", noLimiter},
	{"POST", "/api/holdout-worker/{attemptID}/artifact-verified", noLimiter},
	{"GET", "/api/holdout-worker/{attemptID}/bundle", noLimiter},
	{"POST", "/api/holdout-worker/{attemptID}/claim", noLimiter},
	{"POST", "/api/holdout-worker/{attemptID}/launch", noLimiter},
	{"POST", "/api/holdout-worker/{attemptID}/result", noLimiter},
	{"POST", "/api/holdout-worker/{attemptID}/stage-verified", noLimiter},
	// Controller cordon control-write (PRD #422 M4): a fleet-scoped controller-only
	// route behind RequireController, not a per-user credential, so no per-user
	// limiter — like the poll and status routes above.
	{"POST", "/api/controller/workers/{workerID}/drain", noLimiter},
	{"POST", "/api/controller/workers/{workerID}/dind-maintenance", noLimiter},
	// PRD #4205: controller hibernation report. Fleet-scoped controller-only route behind
	// RequireController, no per-user credential, so no per-user limiter — like /drain above.
	{"POST", "/api/controller/workers/{workerID}/hibernation", noLimiter},
	// Controller uncordon control-write (issue #458): same fleet-scoped controller-only
	// route (same path, DELETE) behind RequireController, so no per-user limiter either.
	{"DELETE", "/api/controller/workers/{workerID}/drain", noLimiter},
	{"POST", "/api/chats/{id}/proposals/{pid}/confirm", limForge},
	{"POST", "/api/chats/{id}/proposals/{pid}/dismiss", noLimiter},
	{"POST", "/api/forge/connections/", noLimiter},
	// The App route mints an installation token upstream, so it rides the same
	// per-user forge budget as the other proxying routes.
	{"POST", "/api/forge/connections/github-app", limForge},
	{"POST", "/api/forge/connections/{id}/privilege-check", limForge},
	{"POST", "/api/forge/connections/{id}/verify", limForge},
	{"POST", "/api/issue-trackers/connections/", limForge},
	{"POST", "/api/me/cli-tokens/", noLimiter},
	{"POST", "/api/me/cli-tokens/revoke-all", noLimiter},
	// PRD #3254: start-preview is a read that takes a token choice in a body; it writes nothing.
	{"POST", "/api/me/effective-settings/start-preview", noLimiter},
	// PRD #3254 M3: schedule-preview is the same kind of read (a draft or a schedule id in the body).
	{"POST", "/api/me/effective-settings/schedule-preview", noLimiter},
	{"POST", "/api/me/providers/", noLimiter},
	{"POST", "/api/me/providers/{id}/retire", noLimiter},
	{"POST", "/api/me/providers/{id}/test", noLimiter},
	// PRD #1907 M5: the product-token MINT rides the credential-surface limiter per user
	// (a (pattern, user) bucket), on top of the handler's per-product cap (D15).
	{"POST", "/api/me/product-tokens/", limAuth},
	{"POST", "/api/me/secrets/anthropic_token", noLimiter},
	// PRD #1147 M1 codex credential creates: owner-scoped DB write, no forge call, no
	// spendable mint (M1 ships dark) → noLimiter, exactly like the anthropic create above.
	{"POST", "/api/me/secrets/codex_auth", noLimiter},
	{"POST", "/api/me/secrets/openai_api_key", noLimiter},
	// Issue #1988: credential Test makes a provider call, but it rate-limits INSIDE
	// TestMySecret (per credential and per owner, keyed explicitly; see
	// secret_test_limits_test.go), not through a mounted per-user limiter → noLimiter.
	{"POST", "/api/me/secrets/{kind}/{id}/test", noLimiter},
	{"POST", "/api/me/slack/test-dm", limSlackDM},
	{"POST", "/api/repos/{id}/ci-fix-runs", limForge},
	// GitHub Projects v2 sync adopt + autonomous provision (issue #534, PRD #364
	// follow-up): relocated from /admin to owner-or-admin /repos (D4). Adopt/provision
	// make forge calls but are infrequent manual actions, not user-spammable proxying,
	// so they wear no per-user limiter → noLimiter, as in the admin write group they left.
	{"POST", "/api/me/env/{name}/disable", limAuth},
	{"POST", "/api/me/env/{name}/enable", limAuth},
	{"POST", "/api/repos/{id}/env/{name}/disable", limAuth},
	{"POST", "/api/repos/{id}/env/{name}/enable", limAuth},
	{"POST", "/api/repos/{id}/github-project-sync", noLimiter},
	{"POST", "/api/repos/{id}/github-project-sync/provision", noLimiter},
	// PRD #576 M3 Resync: re-seed an already-linked board; infrequent manual action in
	// the same owner-or-admin write group → noLimiter.
	{"POST", "/api/repos/{id}/github-project-sync/resync", noLimiter},
	// PRD #576 M6 auto-create columns: create a fresh uzi-owned Status field on the
	// adopted board; infrequent manual action in the same owner-or-admin write group → noLimiter.
	{"POST", "/api/repos/{id}/github-project-sync/autocreate-columns", noLimiter},
	// PRD #557 board-access grant (Reader): same owner-or-admin write group → noLimiter.
	{"POST", "/api/repos/{id}/github-project-sync/collaborators", noLimiter},
	{"POST", "/api/repos/{id}/issues", limForge},
	{"POST", "/api/repos/{id}/issues/{iid}/move", limForge},
	// Promote (PRD #102 Decision 15, PRD #764) writes one label to the forge, the
	// same shape and cost as the move route above it.
	{"POST", "/api/repos/{id}/issues/{iid}/promote", limForge},
	{"POST", "/api/repos/{id}/runs", limForge},
	// Schedule create (PRD #241 M4): validates config + computes next_fire, no forge
	// read → noLimiter (unlike run-now, which fires through the seam).
	{"POST", "/api/repos/{id}/schedules", noLimiter},
	// Enable a default scheduled job (PRD #589 M2): computes next_fire from the catalog
	// cron and inserts, no forge read → noLimiter (mirrors schedule create).
	{"POST", "/api/repos/{id}/schedule-catalog/{slug}", noLimiter},
	// Sweep-label guardrail (PRD #589 M4): both read/write the repo's forge
	// (ListLabels / EnsureLabels), so they carry the per-user forge budget like the
	// other forge-proxying repo routes.
	{"POST", "/api/repos/{id}/labels/check", limForge},
	{"POST", "/api/repos/{id}/labels/ensure", limForge},
	// Request an admin guardrail-override (issue #1432): a web-only member action that
	// re-runs the LIVE guard (GuardRepo) to snapshot the current findings and enforce
	// waivability server-side, so it carries the per-user forge budget like the other
	// forge-proxying repo routes.
	{"POST", "/api/repos/{id}/override-request", limForge},
	// Default-schedule catalog list (PRD #589 M2): reads the embedded catalog + the
	// owner's enablement rows, no forge → noLimiter.
	{"GET", "/api/schedule-catalog", noLimiter},
	// Reset a default schedule (PRD #589 M2): recomputes next_fire from the catalog cron
	// and updates editable fields, no forge read → noLimiter.
	{"POST", "/api/schedules/{id}/reset", noLimiter},
	// Clone a schedule (PRD #589 M3): owner-scoped DB copy, recomputes next_fire from the
	// copied timing, no forge read → noLimiter.
	{"POST", "/api/schedules/{id}/clone", noLimiter},
	// Add a repo to a custom schedule (PRD #636 M1): owner-scoped transactional DB copy
	// (coalesce group + insert sibling), no forge read → noLimiter.
	{"POST", "/api/schedules/{id}/add-repo", noLimiter},
	// Schedule preview (PRD #241 M4): pure next-fire computation, no forge → noLimiter.
	{"POST", "/api/schedules/preview", noLimiter},
	// Run-now (PRD #241 M4): fires through the seam (forge GetIssue), so it carries the
	// per-user forge limiter, matching CreateRun's posture.
	{"POST", "/api/schedules/{id}/run-now", limForge},
	{"POST", "/api/repos/{id}/sync", limForge},
	// Task/handoff run (PRD #400): the create path pushes the same per-user forge
	// budget as the other run creators (runs, ci-fix-runs).
	{"POST", "/api/repos/{id}/task-runs", limForge},
	{"POST", "/api/runs/{id}/inputs", noLimiter},
	// PRD #400 Decision 6: the task dispatch gate. No limiter — no token spend, no
	// forge write, mirroring CreateRunInput's posture.
	{"POST", "/api/runs/{id}/dispatch", noLimiter},
	{"POST", "/api/runs/{id}/rejudge", limJudge},
	// Manually resume a pool_wait hold (PRD #754 M5): one owner-scoped, pool_wait-only
	// UPDATE of runs (status → queued), no token spend, no forge write → noLimiter,
	// mirroring the priority verb's posture.
	{"POST", "/api/runs/{id}/resume-now", noLimiter},
	// Per-run credential switch (PRD #1247 M4): one owner-scoped override write plus, for a
	// parked run, an early-promote UPDATE of runs (→ queued) — no token spend, no forge
	// write → noLimiter, mirroring resume-now's posture. (D6 warnings read the owner's own
	// candidate gauge, still no forge call.)
	{"POST", "/api/runs/{id}/credential", noLimiter},
	// Owner completion decision (PRD #1226 M5, D7): one owner-scoped resume of a
	// completion-blocked run (paused → queued via ResumePausedRun, or delivering the decision
	// to the live worker) plus an audit/guidance input row — no token spend, no forge write →
	// noLimiter, mirroring resume-now's posture.
	{"POST", "/api/runs/{id}/completion/decision", noLimiter},
	{"POST", "/api/runs/{id}/review/recommendations/{recID}/issue", limForge},
	// On-demand MR rework (PRD #1202): reads the MR's review comments off the forge on
	// every call, so it carries the per-user forge limiter, like ci-fix-runs.
	{"POST", "/api/runs/{id}/rework", limForge},
	// Issue #4628: fresh resume preview and start prove the evidence's prerequisite commits on the
	// forge, so both carry the per-user forge limiter, like rework above.
	{"GET", "/api/runs/{id}/fresh-resume", limForge},
	{"POST", "/api/runs/{id}/fresh-resume", limForge},
	{"POST", "/api/skills/", noLimiter},
	{"POST", "/api/skills/{id}/reset", noLimiter},
	{"POST", "/api/tool-allowlist/", noLimiter},
	{"POST", "/api/vault/disable", limAuth},
	{"POST", "/api/vault/enable", limAuth},
	{"POST", "/api/vault/lock", noLimiter},
	{"POST", "/api/vault/passphrase", limAuth},
	{"POST", "/api/vault/unlock", limAuth},
	{"POST", "/api/worker/heartbeat", noLimiter},
	// PRD #4208 M1: bounded (1.25 MiB / 8 KiB) strict decode, one write each per hibernation attempt.
	{"POST", "/api/worker/hibernation/inventory", noLimiter},
	{"POST", "/api/worker/hibernation/exclusion-final", noLimiter},
	{"POST", "/api/worker/register", noLimiter},
	{"POST", "/api/worker/runs/claim", noLimiter},
	// PRD #1171 M1: the Codex credential release/refresh bridge. Bearer-only, scoped to
	// the worker's own run; the coordinated refresher bounds contention itself and neither
	// touches the forge → noLimiter, matching the other worker /runs/{id}/... writes.
	// Worker-only transactional reservation/history writes; no forge or token spend.
	{"POST", "/api/worker/runs/{id}/eval-wall", noLimiter},
	{"POST", "/api/worker/runs/{id}/memory/reserve", noLimiter},
	{"POST", "/api/worker/runs/{id}/memory/outcome", noLimiter},
	// Rides proposalLimiter.PerWorkerMiddleware (read as noLimiter by this per-USER probe);
	// TestSemanticWorkerWritesUseWorkerLimiter proves its worker bucket.
	{"POST", "/api/worker/runs/{id}/memory/settlement", noLimiter},
	{"POST", "/api/worker/runs/{id}/codex/refresh", noLimiter},
	{"POST", "/api/worker/runs/{id}/codex/admission-signal", noLimiter},
	{"POST", "/api/worker/runs/{id}/codex/operation-admission", noLimiter},
	// Authenticated, run-scoped advisory telemetry: no forge call or token spend.
	{"POST", "/api/worker/runs/{id}/forge-clone-success", noLimiter},
	// Rides proposalLimiter.PerWorkerMiddleware (per-WORKER), which this per-USER probe reads as noLimiter.
	{"POST", "/api/worker/runs/{id}/publication-intent", noLimiter},
	{"POST", "/api/worker/runs/{id}/codex/release", noLimiter},
	// PRD #1226 M2: the completion-interlock permit-issue and same-lead attempt endpoints.
	// Worker-authenticated, scoped to the worker's own run, no forge call → noLimiter, matching
	// the other worker /runs/{id}/... writes; both are bounded server-side (the permit is
	// idempotent, the attempt log is pruned to N) rather than by a per-user limiter.
	{"POST", "/api/worker/runs/{id}/completion/attempt", noLimiter},
	{"POST", "/api/worker/runs/{id}/completion/hold", noLimiter},
	{"POST", "/api/worker/runs/{id}/completion/permit", noLimiter},
	// Worker-authenticated metadata read, claim-generation fenced and bounded like the
	// worker forge reads; it deliberately has no per-user session limiter.
	{"POST", "/api/worker/runs/{id}/publication-context", noLimiter},
	// PRD #1497 M1: the wall-clock PARK report, a worker-authenticated write scoped to the worker's
	// own run with no forge call → noLimiter, exactly like the completion/hold report beside it (both
	// are fenced server-side, not by a per-user limiter).
	{"POST", "/api/worker/runs/{id}/wall-park", noLimiter},
	{"POST", "/api/worker/runs/{id}/iteration-park", noLimiter},
	{"POST", "/api/worker/runs/{id}/pause", noLimiter},
	// issue #3194: the base-attestation HOLD report, fenced server-side like the wall park above.
	{"POST", "/api/worker/runs/{id}/base-attestation-hold", noLimiter},
	{"POST", "/api/worker/runs/{id}/phase-switch-hold", noLimiter},
	{"POST", "/api/worker/runs/{id}/repo-agent-source-hold", noLimiter},
	// PRD #333 M2: the incidental-findings capture route. It rides
	// proposalLimiter.PerWorkerMiddleware (a per-WORKER, IP-fallback mount), which this
	// per-USER probe reads as noLimiter — same as the proposals route below it.
	{"POST", "/api/worker/runs/{id}/findings", noLimiter},
	// PRD #700 M4: the mr_rework run's MR-thread write-back (reply + resolve). Worker-
	// authenticated and scoped to the worker's own run, with the Decision-11 snapshot
	// scope check enforced in the handler; no per-user limiter → noLimiter, matching the
	// worker forge READ routes above.
	{"POST", "/api/worker/runs/{id}/forge/mr-threads/reply", noLimiter},
	{"POST", "/api/worker/runs/{id}/forge/mr-threads/resolve", noLimiter},
	// PRD #1296 M2 worker recovery-archive routes. noLimiter — worker-authenticated,
	// run/hold-scoped, no forge call and no token spend; the upload's cost is bounded by the
	// recovery service's per-process concurrent-upload cap, not a per-user limiter.
	{"GET", "/api/worker/runs/{id}/archives/{captureID}", noLimiter},
	{"POST", "/api/worker/runs/{id}/archives/release", noLimiter},
	{"POST", "/api/worker/runs/{id}/archives/reserve", noLimiter},
	{"POST", "/api/worker/runs/{id}/archives/{captureID}/upload", noLimiter},
	{"POST", "/api/worker/runs/{id}/archives/{captureID}/reconcile", noLimiter},
	// Issue #2625: the archive redundancy claim. Worker-authenticated; a claim that passes the
	// local checks spends the OWNER's forge quota (a summary, a branch head and one compare per
	// distinct commit), so it rides proposalLimiter.PerWorkerMiddleware (a per-WORKER, IP-fallback
	// mount), which this per-USER probe reads as noLimiter, like /settle below. A refused claim is
	// also memoized for an hour, so a looping worker is answered without any forge call.
	{"POST", "/api/worker/runs/{id}/archives/{captureID}/redundancy", noLimiter},
	// Issue #1582 M1: the worker predecessor-hold settle. Worker-authenticated; a call that
	// reaches the proof spends the OWNER's forge quota (one branch-head read plus up to three
	// compares, up to six on Forgejo, which compares both directions per candidate), so it
	// rides proposalLimiter.PerWorkerMiddleware (a per-WORKER, IP-fallback mount), which this
	// per-USER probe reads as noLimiter, like /findings and /proposals.
	// TestRecoverySettleIsRateLimitedLiveDB proves the mount through the real WorkerRoutes.
	{"POST", "/api/worker/runs/{id}/recovery-holds/{holdID}/settle", noLimiter},
	// Issue #1751 M2: the live predecessor-hold settle, mounted exactly like /settle above.
	{"POST", "/api/worker/runs/{id}/recovery-holds/{holdID}/settle-live", noLimiter},
	{"POST", "/api/worker/runs/{id}/inputs/ack", noLimiter},
	{"POST", "/api/worker/runs/{id}/inputs/applied", noLimiter},
	{"POST", "/api/worker/runs/{id}/inputs/included", noLimiter},
	{"POST", "/api/worker/runs/{id}/inputs/discarded", noLimiter},
	{"POST", "/api/worker/runs/{id}/memory", noLimiter},
	{"POST", "/api/worker/runs/{id}/decisions-memo", noLimiter},
	{"POST", "/api/worker/runs/{id}/lead-config", noLimiter},
	{"POST", "/api/worker/runs/{id}/codex-catalog-default", noLimiter},
	{"POST", "/api/worker/runs/{id}/messages", noLimiter},
	{"POST", "/api/worker/runs/{id}/usage", noLimiter},
	{"POST", "/api/worker/runs/{id}/proposals", noLimiter},
	{"POST", "/api/worker/runs/{id}/publish", noLimiter},
	// Issue #2545 step A: the failed run's held-work upload. Worker-authenticated, no per-user
	// limiter; shared global and per-worker slots bound it (AcquireHeldPublishSlot).
	{"POST", "/api/worker/runs/{id}/held-publication", noLimiter},
	// Issue #4007: the terminal-preservation upload, worker-authenticated and unlimited like the held-work upload above.
	{"POST", "/api/worker/runs/{id}/terminal-preservation", noLimiter},
	{"POST", "/api/worker/runs/{id}/eval-artifact", noLimiter},
	{"GET", "/api/worker/runs/{id}/eval-grade-input", noLimiter},
	{"POST", "/api/worker/runs/{id}/eval-grade-result", noLimiter},
	// PRD #4416 M2: the run-env redact maintenance read. Worker-authenticated, no per-user limiter.
	{"GET", "/api/worker/runs/{id}/run-env-redact", noLimiter},
	{"POST", "/api/worker/runs/{id}/review", noLimiter},
	// PRD #400 M4a: the review run's diff-findings POST. Worker-authenticated, no per-user
	// limiter, matching the judge's worker review POST above it.
	{"POST", "/api/worker/runs/{id}/task-review", noLimiter},
	// PRD #1908: the job runner's structured result POST, worker-authenticated and unlimited like task-review.
	{"POST", "/api/worker/runs/{id}/job-result", noLimiter},
	// PRD #1909 M3: the worker input-file download, worker-authenticated and unlimited like job-result.
	{"GET", "/api/worker/runs/{id}/files/{fileID}", noLimiter},
	// PRD #1909 M4: the worker output-file upload, worker-authenticated and unlimited like the download above (bounded by the upload slots).
	{"POST", "/api/worker/runs/{id}/files", noLimiter},
	{"POST", "/api/worker/runs/{id}/state", noLimiter},
	// Issue #4201: the in-place credential switch apply rides proposalLimiter.PerWorkerMiddleware
	// (per-WORKER), which this per-USER probe reads as noLimiter.
	{"POST", "/api/worker/runs/{id}/credential-switch/apply", noLimiter},
	{"POST", "/api/worker/runs/{id}/credential-switch/codex/preflight", noLimiter},
	// Bounded local lifecycle report, no forge/provider I/O; both actual router
	// chains are also pinned by TestPolicyHoldRouteHasNoRateLimiter.
	{"POST", "/api/worker/runs/{id}/policy-hold", noLimiter},
	// Same bounded local lifecycle class as policy-hold: a 1 KiB per-generation verification record.
	{"POST", "/api/worker/runs/{id}/policy-recovery-verified", noLimiter},
	// Semantic planning uses worker authentication and claim-generation fences.
	// Writes ride proposalLimiter.PerWorkerMiddleware; this per-USER table reads
	// them as noLimiter. TestSemanticWorkerWritesUseWorkerLimiter proves their worker buckets.
	{"POST", "/api/worker/runs/{id}/semantic/candidate", noLimiter},
	// Rides proposalLimiter.PerWorkerMiddleware, which this per-USER probe reads as noLimiter.
	{"POST", "/api/worker/runs/{id}/semantic/observation", noLimiter},
	{"GET", "/api/worker/runs/{id}/semantic/coverage", noLimiter},
	{"POST", "/api/worker/runs/{id}/semantic/coverage/reserve", noLimiter},
	{"POST", "/api/worker/runs/{id}/semantic/coverage/settle", noLimiter},
	{"POST", "/api/worker/runs/{id}/semantic/coverage/publish", noLimiter},
	// Worker-authenticated, generation-fenced, stage-dispatched cross-check protocol.
	{"POST", "/api/worker/runs/{id}/cross-checks", noLimiter},
	// Owned-worker dispositions are bounded and write-once, like the verdict callback.
	{"POST", "/api/worker/runs/{id}/cross-checks/code/dispositions", noLimiter},
	// Owned-worker status polling spends no provider or forge quota, like plan status.
	{"GET", "/api/worker/runs/{id}/cross-checks/code/latest", noLimiter},
	{"GET", "/api/worker/runs/{id}/cross-checks/plan/latest", noLimiter},
	{"GET", "/api/worker/runs/{id}/cross-checks/plan/{round}", noLimiter},
	{"POST", "/api/worker/runs/{id}/cross-check-verdict", noLimiter},
	// PRD #362 M1: the run-lane executor posts its intent/plan summaries back. Worker
	// writes scoped to the worker's own run, no forge call → noLimiter. Bounded by the
	// intent idempotency + the plan stale-write guard rather than a per-user limiter.
	{"POST", "/api/worker/runs/{id}/summary/intent", noLimiter},
	{"POST", "/api/worker/runs/{id}/summary/plan", noLimiter},
	// PRD #1798: stage rides proposalLimiter.PerWorkerMiddleware (read as noLimiter by this
	// per-USER probe, like /proposals and /findings); TestWorkerPrDescriptionStageIsRateLimitedLiveDB
	// drives that mount through the real WorkerRoutes. Bind/lookup/ack are unlimited.
	{"POST", "/api/worker/runs/{id}/pr-description/stage", noLimiter},
	{"POST", "/api/worker/runs/{id}/pr-description/bind", noLimiter},
	{"POST", "/api/worker/runs/{id}/pr-description/lookup", noLimiter},
	{"POST", "/api/worker/runs/{id}/pr-description/ack", noLimiter},
	// Issue #4628: the fresh resume destination routes. The bundle stream rides
	// proposalLimiter.PerWorkerMiddleware (read as noLimiter by this per-USER probe); abandon, seeded
	// and state are fenced local DB calls with no forge call or token spend, so unlimited.
	{"GET", "/api/worker/runs/{id}/fresh-resume/{frid}/bundle", noLimiter},
	{"POST", "/api/worker/runs/{id}/fresh-resume/{frid}/abandon", noLimiter},
	{"POST", "/api/worker/runs/{id}/fresh-resume/{frid}/seeded", noLimiter},
	{"GET", "/api/worker/runs/{id}/fresh-resume/{frid}/state", noLimiter},
	{"POST", "/api/workers/", noLimiter},
	{"POST", "/api/workers/hosted", limHosted},
	// PRD #685 M1: admin upload of a branding logo — cookie-only admin write, raw body
	// off the JSON PUT cap (Risk R4), no forge call → noLimiter, like the settings PUT
	// beside it.
	{"PUT", "/api/admin/branding/logo/{slot}", noLimiter},
	// PRD #1184 M2: admin cross-user Mark done — a cookie-only admin local upsert
	// (set_via='admin', ON CONFLICT DO NOTHING), no forge call and no token spend → noLimiter.
	{"PUT", "/api/admin/judge/recommendations/disposition", noLimiter},
	{"PUT", "/api/admin/settings", noLimiter},
	{"PUT", "/api/admin/holdout-images/{digest}", noLimiter},
	{"DELETE", "/api/admin/holdout-images/{digest}", noLimiter},
	{"PUT", "/api/admin/maintenance", noLimiter},
	// PRD #4205: admin hibernate/wake — cookie-only admin DB state transitions
	// (wsvc.HibernateWorker/WakeWorker), no forge/kube call and no token spend; the controller
	// acts later via its poll → noLimiter, like PUT /api/admin/maintenance.
	{"POST", "/api/admin/workers/{id}/hibernate", noLimiter},
	{"POST", "/api/admin/workers/{id}/wake", noLimiter},
	{"PUT", "/api/admin/users/{id}/ci-autofix", noLimiter},
	// PRD #1976 M1: allow one site list for a product — a cookie-only admin DB write → noLimiter.
	{"PUT", "/api/admin/products/{id}/egress-profiles/{name}", noLimiter},
	// PRD #1910 M1: set a product's OAuth redirect URIs and scopes — a cookie-only admin DB write → noLimiter.
	{"PUT", "/api/admin/products/{id}/oauth", noLimiter},
	{"PUT", "/api/admin/users/{id}/judge", noLimiter},
	{"PUT", "/api/agent-templates/allocations", noLimiter},
	{"PUT", "/api/agent-templates/{id}", noLimiter},
	{"PUT", "/api/agent-templates/{id}/skills", noLimiter},
	{"PUT", "/api/forge/connections/{id}", limForge},
	{"PUT", "/api/me/autopilot", noLimiter},
	// Consent update reads credentials and worker availability without spending tokens.
	{"PUT", "/api/me/cross-check", noLimiter},
	// PRD #71: a single boolean UPDATE on the caller's own users row, spends no
	// Anthropic token at toggle time — noLimiter, matching /me/autopilot beside it.
	{"PUT", "/api/me/ci-autofix", noLimiter},
	// issue #916: the AI-attribution opt-out. A single boolean UPDATE on the caller's
	// own users row, spends no Anthropic token at toggle time — noLimiter, matching
	// /me/ci-autofix and /me/autopilot beside it.
	{"PUT", "/api/me/attribution", noLimiter},
	// PRD #649: a single boolean UPDATE on the caller's own users row (the ephemeral
	// auto-provisioning opt-in), spends no Anthropic token at toggle time —
	// noLimiter, matching /me/ci-autofix and /me/autopilot beside it.
	{"PUT", "/api/me/ephemeral-workers", noLimiter},
	// PRD #35 Decision 7. noLimiter, and the choice is deliberate rather than
	// inherited from the neighbours: this is a single boolean UPDATE on the caller's
	// own users row. It spends no Anthropic token, makes no forge call, sends no DM,
	// and mints nothing — none of the three things the per-user limiters exist to
	// bound. Cookie+CSRF already gates it, matching /me/autopilot beside it.
	{"PUT", "/api/me/wait-on-limit", noLimiter},
	// PRD #1020: the early-limit-reset alert consent toggle
	// (SetUserNotifyEarlyReset). Same shape as /me/wait-on-limit above: a single
	// boolean UPDATE on the caller's own users row. It spends no Anthropic token,
	// makes no forge call, sends no DM at toggle time, and mints nothing — none of
	// the three things the per-user limiters exist to bound. Cookie+CSRF gates it.
	{"PUT", "/api/me/notify-early-reset", noLimiter},
	// PRD #3522: the weekly usage reserve (SetUsageReserve). One owner-scoped UPDATE of two
	// columns, no spend, no forge write, no fan-out: the same shape as /me/notify-early-reset.
	{"PUT", "/api/me/usage-reserve", noLimiter},
	// PRD #4123 M2: the weekly-limit warning margin (SetWeeklyWarningMargin). One owner-scoped UPDATE
	// of one column: the same shape as /me/usage-reserve.
	{"PUT", "/api/me/weekly-warning-margin", noLimiter},
	{"PUT", "/api/me/codex-account-mode", noLimiter},
	{"PUT", "/api/me/harness-overflow", noLimiter},
	// PRD #3264: the model and effort defaults (PutMyModelSettings). One bounded body, one transaction
	// on the caller's own users row, no spend, no forge write, no fan-out: like /me/usage-reserve.
	{"PUT", "/api/me/model-settings", noLimiter},
	// PRD #3264 M3: pin-only write to the caller's own user template (PutMyAgentTemplateModelPins):
	// one bounded body, one transaction on one row, no spend, no forge write.
	{"PUT", "/api/me/agent-templates/{id}/model-pins", noLimiter},
	// PRD #46: the run-judge consent toggle (SetJudgeEnabled). A single boolean
	// UPDATE on the caller's own users row, spends no Anthropic token at toggle time
	// — noLimiter, matching /me/autopilot and /me/ci-autofix beside it. Its route
	// pattern collides with the Route("/me/judge") read subrouter; chi < 5.3.2
	// dropped this colliding handler from chi.Walk's enumeration (it still SERVED,
	// verified 200 on both versions), so this row was invisible until the v5.3.2
	// bump (PR go-chi/chi#1148) made Walk report it.
	{"PUT", "/api/me/judge", noLimiter},
	{"PUT", "/api/me/judge/recommendations/disposition", noLimiter},
	{"PUT", "/api/me/secrets/anthropic_token", noLimiter},
	{"PUT", "/api/me/settings/", noLimiter},
	{"PUT", "/api/me/slack/notify", noLimiter},
	{"PUT", "/api/me/slack/prefs", noLimiter},
	{"PUT", "/api/me/slack/override", limSlackDM},
	{"PUT", "/api/repos/{id}", noLimiter},
	{"PUT", "/api/repos/{id}/board/columns", noLimiter},
	// Its OWN limiter (PRD #102 M5), not limForge and not none. The route makes zero
	// forge calls, so the forge budget would be the wrong pocket; but it renumbers a
	// whole board in a transaction and rebuilds the board on every request, so bare
	// was the wrong answer too — and "give it its own" is what this codebase has
	// already decided five times over.
	//
	// An earlier version of this comment justified it with "every other board WRITE
	// route carries limForge". That is false in both directions and was struck: the row
	// directly above is PUT board/columns with noLimiter, and ConfigureColumns DOES make
	// forge calls (ForgeForConnection then EnsureLabels). The decision stands on its own
	// merits above; it never needed that claim.
	{"PUT", "/api/repos/{id}/board/order", limBoardOrder},
	{"PUT", "/api/repos/{id}/board/prefs", noLimiter},
	// PRD #557 board-access visibility write: same owner-or-admin group → noLimiter.
	{"PUT", "/api/repos/{id}/github-project-sync/visibility", noLimiter},
	// PRD #4173 M4: the repo link reads the issue tracker (token, projects, tags).
	{"PUT", "/api/repos/{id}/issue-tracker-link", limForge},
	// PRD #4173 M5: the State mapping reads the issue tracker's States on both verbs.
	{"GET", "/api/repos/{id}/issue-tracker-link/states", limForge},
	{"PUT", "/api/repos/{id}/issue-tracker-link/states", limForge},
	{"PUT", "/api/repos/{id}/tool-profile", noLimiter},
	{"PUT", "/api/me/env/{name}", limAuth},
	{"PUT", "/api/repos/{id}/env/{name}", limAuth},
	// PRD #35 Decision 7, the per-run toggle. noLimiter for the same reason as
	// /me/wait-on-limit: one owner-scoped boolean UPDATE, no spend, no forge write,
	// and it cannot even change the run's status. Contrast /runs/{id}/rejudge above,
	// which carries limJudge precisely because it MINTS a token-spending run.
	// PRD #841 M2, the per-run MR-rework toggle. noLimiter for the same reason as
	// wait-on-limit above: one owner-scoped nullable-boolean UPDATE, no spend, no forge
	// write, and no status change. Unlike wait-on-limit it is mounted on RequireUser (D3),
	// but the limiter dimension is the same.
	{"PUT", "/api/runs/{id}/mr-rework", noLimiter},
	{"PUT", "/api/runs/{id}/ci-autofix", noLimiter},
	{"PUT", "/api/runs/{id}/wait-on-limit", noLimiter},
	{"PUT", "/api/runs/{id}/review/recommendations/{recID}/disposition", noLimiter},
	{"PUT", "/api/skills/{id}", noLimiter},
	{"PUT", "/api/tool-allowlist/{id}", noLimiter},
}

// newProbeLimiters builds one limiter per Routes parameter, each with a DISTINCT
// budget equal to its 1-based position. The budget is the identity channel: a probe
// that gets exactly k requests through before a 429 has found limiter k, so this
// test reddens when a route carries the WRONG limiter, not merely when it carries
// none.
//
// Function identity could not do that, and the precise boundary is measured rather
// than assumed: a reflect pointer compare sees the METHOD but not the RECEIVER.
// Measured — PerUserMiddleware's pointer differs from both PerWorkerMiddleware's and
// the IP-keyed Middleware's, so reflect can tell those three apart; but two limiters
// with different receivers share one PerUserMiddleware pointer, and comparing every
// walked middleware against reflect.ValueOf(ls[0].PerUserMiddleware).Pointer() tagged
// all 24 mounts equal though they carry SIX different instances. A bound-method
// value's code pointer is the receiver-independent wrapper and the receiver is not
// reachable through the reflect API. So reflect could have named the method; only
// driving the middleware names the instance.
func newProbeLimiters() []*mw.Limiter {
	ls := make([]*mw.Limiter, len(limiterNames))
	for i := range ls {
		// An hour-long window: no bucket may reset in the middle of a probe.
		ls[i] = mw.NewLimiter(i+1, time.Hour, nil)
	}
	return ls
}

// probeSentinel is the status the probe's innermost handler writes. It must be a
// code no middleware in this router produces, so "the request reached the end of
// the chain" is never confused with "a middleware answered it".
const probeSentinel = http.StatusTeapot

// probeCeiling bounds the requests one probe sends. Above the largest budget
// newProbeLimiters hands out, so every one of our limiters fires inside it.
const probeCeiling = len(limiterNames) + 2

// prober numbers probes so each gets a private limiter bucket. Not safe for
// concurrent use; the tests here are sequential.
type prober struct{ n int }

// probe drives ONE middleware in isolation and reports the budget it enforces
// (0 = not a rate limiter) and whether it keys per-user.
//
// Isolation is deliberate: driving the whole chain would need a valid session
// cookie, a CSRF token and a live store for every route in the table, and a route
// that 401s or 404s BEFORE reaching the limiter would then hand back a green that
// proves nothing. Driving the middleware alone means a probe that fails to reach
// the limiter cannot be mistaken for a probe that reached it and passed: every
// classification here is backed by an observed 429, or by no 429 at all.
func (p *prober) probe(m func(http.Handler) http.Handler) (budget int, perUser bool) {
	p.n++
	// Unique to this probe, so no two probes can share a bucket in any keying.
	path := fmt.Sprintf("/__limiter-probe__/%d", p.n)
	first := store.User{ID: uuid.New()}
	second := store.User{ID: uuid.New()}

	reached := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(probeSentinel)
	})
	chain := m(reached)

	// The probe request carries no cookie and no Authorization header, so every auth
	// middleware in this router rejects it on its first branch, before it touches the
	// (nil) store — which is what makes it safe to drive them all. A middleware that
	// grew a nil-dereference on that path would panic here rather than fail quietly.
	call := func(user store.User) int {
		rctx := chi.NewRouteContext()
		rctx.RoutePatterns = []string{path}
		req := httptest.NewRequest(http.MethodPost, path, nil)
		ctx := context.WithValue(req.Context(), chi.RouteCtxKey, rctx)
		rec := httptest.NewRecorder()
		chain.ServeHTTP(rec, req.WithContext(mw.ContextWithUser(ctx, user)))
		return rec.Code
	}

	for i := 0; i < probeCeiling; i++ {
		switch call(first) {
		case probeSentinel:
			budget++
		case http.StatusTooManyRequests:
			if budget == 0 {
				return 0, false // rejected before it ever passed: not one of ours
			}
			// The discriminator between the keyings, and the reason a mount can be
			// named rather than merely detected. PerUserMiddleware keys on (route
			// pattern, user id), so a second user on the same pattern, path and IP gets
			// a fresh bucket and is let through. Middleware keys on (path, client IP),
			// and PerWorkerMiddleware falls back to the client IP when no worker is in
			// context — under both, the second user is still over budget.
			return budget, call(second) == probeSentinel
		default:
			return 0, false // an auth or CSRF middleware: it answers every probe request
		}
	}
	return 0, false // never rejected inside the ceiling: not one of our limiters
}

// perUserLimiterOn names the per-user limiter mounted on one route's middleware
// chain, or noLimiter if there is none.
func (p *prober) perUserLimiterOn(mws []func(http.Handler) http.Handler) (string, error) {
	var found []string
	for _, m := range mws {
		budget, perUser := p.probe(m)
		if budget == 0 || !perUser {
			continue
		}
		if budget > len(limiterNames) {
			return "", fmt.Errorf("probed a per-user budget of %d, above the %d limiters "+
				"newProbeLimiters hands out — the probe has lost track of identity", budget, len(limiterNames))
		}
		name := limiterNames[budget-1]
		if slices.Contains(found, name) {
			return "", fmt.Errorf("the per-user limiter %s is mounted twice on one route", name)
		}
		found = append(found, name)
	}
	if len(found) == 0 {
		return noLimiter, nil
	}
	if len(found) > 2 {
		return "", fmt.Errorf("%d per-user limiters mounted (%v); this test allows at most the one documented pair (%s)", len(found), found, limAuthAndV1)
	}
	// Joined in limiterNames order, so the spelling does not depend on mount order.
	slices.SortFunc(found, func(a, b string) int {
		return slices.Index(limiterNames[:], a) - slices.Index(limiterNames[:], b)
	})
	return strings.Join(found, "+"), nil
}

func describeLimiter(name string) string {
	if name == noLimiter {
		return "noLimiter"
	}
	return name
}

// TestEveryRouteCarriesItsExpectedPerUserLimiter walks the route table built by the
// real Routes constructor and pins, for every route, which per-user limiter is
// mounted on it.
//
// It guards BOTH directions, which is the difference between catching regressions
// and catching omissions:
//   - a route that LOSES its .With(<limiter>.PerUserMiddleware) reddens by name;
//   - a route that carries the WRONG limiter reddens with both names;
//   - a route ADDED without a limiter reddens as "not in wantRouteMounts", because
//     the table enumerates the whole API rather than only the limited routes;
//   - a route removed or renamed reddens as listed-but-absent.
//
// What it does NOT pin: the per-IP authLimiter.Middleware mounts (see the note on
// wantRouteMounts), and the limiters' real production budgets (this test substitutes
// its own).
//
// It DOES catch the most plausible maintenance error of all, which is worth naming
// because it looks like a fix rather than a regression: swapping a route's
// PerUserMiddleware for the same limiter's IP-keyed Middleware. Measured on
// /repos/{id}/sync — `forgeLimiter.PerUserMiddleware` -> `forgeLimiter.Middleware`
// compiles, keeps a limiter on the route, and still reddens here with "per-user
// limiter is noLimiter, want forgeLimiter", because the probe's second-user
// discriminator refuses to credit an IP-keyed bucket as per-user protection. A
// reader who assumed "some limiter is present" was the property would have called
// that a false positive; it is the point.
//
// On REORDERS, measured rather than reasoned — an earlier version of this comment
// claimed this test was blind to all of them, and that was wrong:
//   - reordering Routes' PARAMETERS does redden it (16 routes report the wrong
//     limiter), because this test binds budget to name positionally while the body
//     binds name to behaviour, so the two disagree. It reads as sixteen broken
//     mounts rather than one renamed parameter, which is why
//     TestRoutesLimiterParametersAreNamedInLimiterNamesOrder also exists.
//   - reordering main's ARGUMENTS is genuinely invisible here, because this test
//     builds its own call with its own ordering and never reads main's.
//     TestRoutesCallSitePassesLimitersInLimiterNamesOrder covers that one.
//
// ChatCreateRoutePattern must be the REAL mounted pattern of POST /chats, and it
// must carry the chat limiter. The Slack chat opener (PRD #191 Decision 9) composes
// its shared-budget key from this constant, so a route rename that left the constant
// stale would silently split the web/Slack budget in two. This walks the real router
// (not wantRouteMounts) so the pin cannot become a tautology.
func TestChatCreateRoutePatternMatchesMount(t *testing.T) {
	limiters := newProbeLimiters()
	h := &Handler{cfg: config.Config{WorkerHostingEnabled: true}}
	router := h.Routes(limiters[0], limiters[1], limiters[2], limiters[3],
		limiters[4], limiters[5], limiters[6], limiters[7], limiters[8], limiters[9], limiters[10])
	routes := router.(chi.Routes)

	p := &prober{}
	var found bool
	if err := chi.Walk(routes, func(method, pattern string, _ http.Handler, mws ...func(http.Handler) http.Handler) error {
		if method != "POST" || pattern != ChatCreateRoutePattern {
			return nil
		}
		found = true
		got, err := p.perUserLimiterOn(mws)
		if err != nil {
			t.Errorf("%s %s: %v", method, pattern, err)
			return nil
		}
		if got != limChat {
			t.Errorf("POST %s carries %s, want the chat limiter — the Slack opener keys off this route",
				ChatCreateRoutePattern, describeLimiter(got))
		}
		return nil
	}); err != nil {
		t.Fatalf("walk the route table: %v", err)
	}
	if !found {
		t.Fatalf("ChatCreateRoutePattern %q is not a mounted POST route — the Slack chat opener would draw from a bucket the web page never touches", ChatCreateRoutePattern)
	}
}

func TestEveryRouteCarriesItsExpectedPerUserLimiter(t *testing.T) {
	limiters := newProbeLimiters()
	// Hosting on and a fetcher token configured, so the controller and fetcher control
	// routes exist and the table is unconditional.
	h := &Handler{cfg: config.Config{WorkerHostingEnabled: true, FetcherTokenSHA256: make([]byte, 32)}}
	router := h.Routes(limiters[0], limiters[1], limiters[2], limiters[3],
		limiters[4], limiters[5], limiters[6], limiters[7], limiters[8], limiters[9], limiters[10])

	routes, ok := router.(chi.Routes)
	if !ok {
		t.Fatalf("Routes returned %T, which does not implement chi.Routes — the walk cannot run", router)
	}

	want := make(map[string]string, len(wantRouteMounts))
	for _, m := range wantRouteMounts {
		key := m.method + " " + m.pattern
		if _, dup := want[key]; dup {
			t.Fatalf("wantRouteMounts lists %s twice", key)
		}
		want[key] = m.limiter
	}

	p := &prober{}
	seen := make(map[string]bool, len(want))
	if err := chi.Walk(routes, func(method, pattern string, _ http.Handler, mws ...func(http.Handler) http.Handler) error {
		key := method + " " + pattern
		seen[key] = true

		got, err := p.perUserLimiterOn(mws)
		if err != nil {
			t.Errorf("%s: %v", key, err)
			return nil
		}
		expected, listed := want[key]
		if !listed {
			t.Errorf("route %s is not listed in wantRouteMounts (it currently mounts %s). "+
				"Add a row for it, choosing the per-user limiter it needs or noLimiter if it "+
				"deliberately needs none — that decision is the point of this test.",
				key, describeLimiter(got))
			return nil
		}
		if got != expected {
			t.Errorf("route %s: per-user limiter is %s, want %s",
				key, describeLimiter(got), describeLimiter(expected))
		}
		return nil
	}); err != nil {
		t.Fatalf("walk the route table: %v", err)
	}

	missing := make([]string, 0)
	for key := range want {
		if !seen[key] {
			missing = append(missing, key)
		}
	}
	sort.Strings(missing)
	for _, key := range missing {
		t.Errorf("route %s is listed in wantRouteMounts but is not in the router — "+
			"it was removed or renamed; update the table.", key)
	}
}

// TestOAuthAuthorizeIsBehindThePerIPAuthLimiter pins PRD #1910 D1's rule that the unauthenticated
// GET /api/oauth/authorize is fronted by authLimiter's per-IP Middleware. wantRouteMounts cannot
// say it: it reads per-USER mounts only, so this route is a noLimiter row there. The request goes
// through the real h.Routes with a budget of one (newProbeLimiters gives authLimiter exactly 1):
// the first request from an address reaches the handler (no client_id, so it dies at the fixed
// error page before touching a store, which this Handler does not have) and the second from the
// same address is a 429. A different address has its own budget.
func TestOAuthAuthorizeIsBehindThePerIPAuthLimiter(t *testing.T) {
	limiters := newProbeLimiters()
	h := &Handler{cfg: config.Config{}}
	router := h.Routes(limiters[0], limiters[1], limiters[2], limiters[3],
		limiters[4], limiters[5], limiters[6], limiters[7], limiters[8], limiters[9], limiters[10])

	get := func(remote string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/oauth/authorize", nil)
		req.RemoteAddr = remote
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	if rec := get("192.0.2.10:4000"); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Cannot connect") {
		t.Fatalf("first request = %d %q, want the fixed 400 error page from the handler", rec.Code, rec.Body.String())
	}
	if rec := get("192.0.2.10:4001"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second request from the same address = %d, want 429 from authLimiter", rec.Code)
	}
	if rec := get("192.0.2.11:4000"); rec.Code != http.StatusBadRequest {
		t.Fatalf("first request from another address = %d, want 400: the budget is per IP", rec.Code)
	}
}

// TestResetLinkRoutesAreBehindThePerIPAuthLimiter pins PRD #3989: the unauthenticated POST
// /api/auth/reset/preview and /redeem are fronted by authLimiter's per-IP Middleware. The
// probe budget is one request per address, and a malformed body dies in the handler before any
// store (this Handler has none), so the first request is the handler's 400 and the second from
// the same address is the limiter's 429.
func TestResetLinkRoutesAreBehindThePerIPAuthLimiter(t *testing.T) {
	for _, path := range []string{"/api/auth/reset/preview", "/api/auth/reset/redeem"} {
		t.Run(path, func(t *testing.T) {
			limiters := newProbeLimiters()
			h := &Handler{cfg: config.Config{}}
			router := h.Routes(limiters[0], limiters[1], limiters[2], limiters[3],
				limiters[4], limiters[5], limiters[6], limiters[7], limiters[8], limiters[9], limiters[10])
			post := func(remote string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{"))
				req.RemoteAddr = remote
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				return rec
			}
			if rec := post("192.0.2.20:4000"); rec.Code != http.StatusBadRequest {
				t.Fatalf("first request = %d, want the handler's 400", rec.Code)
			}
			if rec := post("192.0.2.20:4001"); rec.Code != http.StatusTooManyRequests {
				t.Fatalf("second request from the same address = %d, want 429 from authLimiter", rec.Code)
			}
			if rec := post("192.0.2.21:4000"); rec.Code != http.StatusBadRequest {
				t.Fatalf("first request from another address = %d, want 400: the budget is per IP", rec.Code)
			}
		})
	}
}

// TestOAuthTokenIsBehindThePerIPOAuthLimiter pins PRD #1910 D7: the unauthenticated POST
// /api/oauth/token is fronted by oauthLimiter's per-IP Middleware (wantRouteMounts reads per-USER
// mounts only, so the route is a noLimiter row there). The request goes through the real h.Routes
// with oauthLimiter's probe budget (newProbeLimiters gives the limiter at index len-1 a budget of
// len): every request up to the budget reaches the handler (no Content-Type, so it dies with
// invalid_request before any store, which this Handler does not have), the next one from the same
// address is the limiter's 429, which still carries Cache-Control: no-store and Pragma: no-cache,
// and another address has its own budget.
func TestOAuthTokenIsBehindThePerIPOAuthLimiter(t *testing.T) {
	limiters := newProbeLimiters()
	budget := len(limiterNames) // the oauth limiter is the last one: budget = its position + 1
	if limiterNames[budget-1] != limOAuth {
		t.Fatalf("limiterNames[%d] = %q, want %q", budget-1, limiterNames[budget-1], limOAuth)
	}
	h := &Handler{cfg: config.Config{}}
	router := h.Routes(limiters[0], limiters[1], limiters[2], limiters[3],
		limiters[4], limiters[5], limiters[6], limiters[7], limiters[8], limiters[9], limiters[10])

	post := func(remote string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/oauth/token", nil)
		req.RemoteAddr = remote
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	for i := 0; i < budget; i++ {
		if rec := post("192.0.2.10:4000"); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_request") {
			t.Fatalf("request %d = %d %q, want the handler's 400 invalid_request", i+1, rec.Code, rec.Body.String())
		}
	}
	rec := post("192.0.2.10:4001")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("request %d from the same address = %d, want 429 from oauthLimiter", budget+1, rec.Code)
	}
	// The refusal is OAuth-shaped (RFC 6749 section 5.2 JSON), not the generic limiter body, and tells
	// the product when to retry.
	if body := strings.TrimSpace(rec.Body.String()); body != `{"error":"temporarily_unavailable"}` {
		t.Fatalf("the limiter's 429 body = %q, want the OAuth-shaped temporarily_unavailable", body)
	}
	if ra := rec.Header().Get("Retry-After"); ra == "" {
		t.Fatal("the limiter's 429 has no Retry-After")
	}
	if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Pragma") != "no-cache" {
		t.Fatalf("the limiter's 429 lacks the no-store headers: %v", rec.Header())
	}
	if rec := post("192.0.2.11:4000"); rec.Code != http.StatusBadRequest {
		t.Fatalf("first request from another address = %d, want 400: the budget is per IP", rec.Code)
	}
}

// TestOAuthRevokeIsBehindThePerIPOAuthLimiter is the same pin for POST /api/oauth/revoke (PRD #1910 M4).
func TestOAuthRevokeIsBehindThePerIPOAuthLimiter(t *testing.T) {
	limiters := newProbeLimiters()
	budget := len(limiterNames) // the oauth limiter is the last one: budget = its position + 1
	if limiterNames[budget-1] != limOAuth {
		t.Fatalf("limiterNames[%d] = %q, want %q", budget-1, limiterNames[budget-1], limOAuth)
	}
	h := &Handler{cfg: config.Config{}}
	router := h.Routes(limiters[0], limiters[1], limiters[2], limiters[3],
		limiters[4], limiters[5], limiters[6], limiters[7], limiters[8], limiters[9], limiters[10])

	post := func(remote string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/oauth/revoke", nil)
		req.RemoteAddr = remote
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	for i := 0; i < budget; i++ {
		if rec := post("192.0.2.10:4000"); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_request") {
			t.Fatalf("request %d = %d %q, want the handler's 400 invalid_request", i+1, rec.Code, rec.Body.String())
		}
	}
	rec := post("192.0.2.10:4001")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("request %d from the same address = %d, want 429 from oauthLimiter", budget+1, rec.Code)
	}
	// The refusal is OAuth-shaped (RFC 6749 section 5.2 JSON), not the generic limiter body, and tells
	// the product when to retry.
	if body := strings.TrimSpace(rec.Body.String()); body != `{"error":"temporarily_unavailable"}` {
		t.Fatalf("the limiter's 429 body = %q, want the OAuth-shaped temporarily_unavailable", body)
	}
	if ra := rec.Header().Get("Retry-After"); ra == "" {
		t.Fatal("the limiter's 429 has no Retry-After")
	}
	if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Pragma") != "no-cache" {
		t.Fatalf("the limiter's 429 lacks the no-store headers: %v", rec.Header())
	}
	if rec := post("192.0.2.11:4000"); rec.Code != http.StatusBadRequest {
		t.Fatalf("first request from another address = %d, want 400: the budget is per IP", rec.Code)
	}
}

// TestLimiterProbeTellsTheMountKindsApart is the positive control on the
// instrument. Without it, the file above could go green for the wrong reason: a
// probe that classified everything as noLimiter would still redden 24 rows, but a
// probe whose per-user discriminator was inverted, or which mistook the IP-keyed
// Middleware for the per-user one, would pass quietly on a tree where the mounts
// had been swapped. These cases pin exactly what probe can distinguish.
func TestLimiterProbeTellsTheMountKindsApart(t *testing.T) {
	const budget = 3
	l := mw.NewLimiter(budget, time.Hour, nil)
	passThrough := func(next http.Handler) http.Handler { return next }
	rejectAll := func(http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		})
	}

	// One prober for the whole test: it is what keeps each subtest on its own
	// bucket in the shared limiter.
	p := &prober{}
	for _, tc := range []struct {
		name        string
		mw          func(http.Handler) http.Handler
		wantBudget  int
		wantPerUser bool
	}{
		{"PerUserMiddleware is keyed per user", l.PerUserMiddleware, budget, true},
		{"Middleware is keyed per IP", l.Middleware, budget, false},
		{"PerWorkerMiddleware falls back to the IP with no worker in context", l.PerWorkerMiddleware, budget, false},
		{"a pass-through middleware enforces nothing", passThrough, 0, false},
		{"a middleware that answers every request is not a limiter", rejectAll, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotBudget, gotPerUser := p.probe(tc.mw)
			if gotBudget != tc.wantBudget || gotPerUser != tc.wantPerUser {
				t.Errorf("probe = (budget %d, perUser %v), want (budget %d, perUser %v)",
					gotBudget, gotPerUser, tc.wantBudget, tc.wantPerUser)
			}
		})
	}
}

// TestLimiterNamesCoverEveryRoutesLimiterParameter guards the position-to-name
// mapping that makes a probed budget readable as an identity, at RUNTIME: adding or
// dropping a limiter parameter shifts every position after it, silently relabelling
// mounts, and this fails instead.
//
// reflect cannot see a REORDER of two existing parameters: it knows their types, not
// their names. A source parse can, so the two order checks live next door
// (TestRoutesLimiterParametersAreNamedInLimiterNamesOrder for the signature,
// TestRoutesCallSitePassesLimitersInLimiterNamesOrder for main's arguments) rather
// than being left as a declared gap.
//
// This one is still worth keeping alongside them: it pins count and type as the
// RUNNING program sees them, where the parses read source text. A disagreement
// between the two would mean a parse had matched something other than the Routes
// this package actually calls — which is the failure mode a source-reading test has
// and a reflect-reading test does not.
func TestLimiterNamesCoverEveryRoutesLimiterParameter(t *testing.T) {
	sig := reflect.TypeOf((*Handler).Routes)
	gotParams := sig.NumIn() - 1 // less the receiver
	if gotParams != len(limiterNames) {
		t.Fatalf("Routes takes %d limiters but limiterNames has %d entries; the "+
			"position-to-name mapping is wrong and every probed identity with it", gotParams, len(limiterNames))
	}
	limiterType := reflect.TypeOf((*mw.Limiter)(nil))
	for i := 1; i < sig.NumIn(); i++ {
		if sig.In(i) != limiterType {
			t.Errorf("Routes parameter %d is %s, want %s", i, sig.In(i), limiterType)
		}
	}
}

// routesLimiterParamNames parses this package's non-test source and returns the
// names of Routes' *mw.Limiter parameters in declaration order.
//
// It scans the directory rather than naming handler.go, so moving Routes to another
// file in the package does not redden this test for the wrong reason. It fails when
// it finds no Routes at all: a parse that matched nothing would otherwise return an
// empty list and compare equal to nothing, which is the shape of a check that cannot
// fail.
func routesLimiterParamNames(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(".") // go test runs with the package dir as cwd
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	fset := token.NewFileSet()
	var decl *ast.FuncDecl
	var declIn string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || fn.Name.Name != "Routes" {
				continue
			}
			if decl != nil {
				t.Fatalf("found a Routes method in both %s and %s; this test does not know which one runs", declIn, name)
			}
			decl, declIn = fn, name
		}
	}
	if decl == nil {
		t.Fatal("parsed this package's source and found no Routes method — the check matched nothing, which is a failure and not a pass")
	}

	var names []string
	for _, field := range decl.Type.Params.List {
		// Grouped parameters (`a, b, c *mw.Limiter`) are ONE Field carrying several
		// Names, which is exactly how Routes declares its limiters — so the names must
		// come from Field.Names, not from one name per Field.
		star, ok := field.Type.(*ast.StarExpr)
		if !ok {
			continue
		}
		sel, ok := star.X.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Limiter" {
			continue
		}
		if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "mw" {
			continue
		}
		for _, n := range field.Names {
			names = append(names, n.Name)
		}
	}
	return names
}

// TestRoutesLimiterParametersAreNamedInLimiterNamesOrder pins the SIGNATURE half of
// the position-to-name mapping: Routes' limiter parameters, by name, in order.
//
// Swapping two of them COMPILES — both names stay declared and the body still
// references both — so no build step sees it. The walk test does redden (measured:
// 16 routes report the wrong limiter), because it binds budget to name positionally
// while the body binds name to behaviour, and the two then disagree. But it reddens
// as a spray of route mismatches that reads like sixteen broken mounts. This test
// names the actual cause in two lines, which is the difference between a failure you
// can act on and one you have to diagnose.
//
// It is one of a PAIR. See TestRoutesCallSitePassesLimitersInLimiterNamesOrder for
// the half that the walk test genuinely cannot see.
func TestRoutesLimiterParametersAreNamedInLimiterNamesOrder(t *testing.T) {
	got := routesLimiterParamNames(t)
	want := limiterNames[:]
	if len(got) != len(want) {
		t.Fatalf("Routes declares %d *mw.Limiter parameters %v, limiterNames has %d %v", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("Routes parameter %d is named %q but limiterNames[%d] is %q — "+
				"a probed budget of %d would be reported as %q while the mount actually "+
				"uses %q. Reorder limiterNames to match the signature, or undo the signature change.",
				i+1, got[i], i, want[i], i+1, want[i], got[i])
		}
	}
}

// routesCallSiteArgNames parses the server's main package and returns the
// identifiers passed to h.Routes(...), in argument order.
//
// It fails rather than returning nothing when the call cannot be found or when an
// argument is not a plain identifier: a parse that silently matched nothing would
// compare equal to nothing and pass.
func routesCallSiteArgNames(t *testing.T) []string {
	t.Helper()
	// Relative to this package's directory, which is go test's cwd. If main moves,
	// this fails loudly and someone repoints it — the alternative is a check that
	// quietly stops checking.
	const mainPath = "../../cmd/server/main.go"
	file, err := parser.ParseFile(token.NewFileSet(), mainPath, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", mainPath, err)
	}

	var calls []*ast.CallExpr
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Routes" {
			calls = append(calls, call)
		}
		return true
	})
	if len(calls) != 1 {
		t.Fatalf("found %d .Routes(...) calls in %s, want exactly 1 — this test no longer knows which call wires the server", len(calls), mainPath)
	}

	names := make([]string, 0, len(calls[0].Args))
	for i, arg := range calls[0].Args {
		id, ok := arg.(*ast.Ident)
		if !ok {
			t.Fatalf("%s: argument %d to Routes is not a plain identifier (%T); this test can only read named variables", mainPath, i+1, arg)
		}
		names = append(names, id.Name)
	}
	return names
}

// TestRoutesCallSitePassesLimitersInLimiterNamesOrder pins the half that nothing
// else reaches: the order main passes its limiter variables in.
//
// This is the hole worth having. MEASURED: swapping the first two arguments at
// main.go's call site, leaving the signature untouched, compiles and leaves the
// ENTIRE api suite green — exit 0, 41 packages ok, zero failures — while forge
// routes run on the auth budget and vice versa in production. Every other check here
// is blind to it by construction: the walk test builds its own call with its own
// ordering, reflect sees the signature, and the signature parse sees the signature.
// Only the call site says which real limiter lands in which slot.
//
// Note what this pins and what it does not: that the ARGUMENT NAMES are in
// limiterNames order. It does not verify that the variable called forgeLimiter was
// constructed with the forge budget — that binding is main's own, a few lines up,
// and no test here reads it.
func TestRoutesCallSitePassesLimitersInLimiterNamesOrder(t *testing.T) {
	got := routesCallSiteArgNames(t)
	want := limiterNames[:]
	if len(got) != len(want) {
		t.Fatalf("main passes %d arguments to Routes %v, limiterNames has %d %v", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("main passes %q as Routes argument %d, but limiterNames[%d] is %q — "+
				"the running server mounts %q where every mount in this package's table says %q.",
				got[i], i+1, i, want[i], got[i], want[i])
		}
	}
}

// limiterConfigFields declares which config field each limiter is CONSTRUCTED from.
// It is the third and last link in the chain, and the one that reaches furthest from
// this package: limiterNames pins the parameter and argument NAMES, and this pins
// what the name was built out of.
//
// AN EXPLICIT TABLE, NOT A NAME-STEM CONVENTION, and that choice was measured rather
// than assumed — see TestEachLimiterIsBuiltFromItsOwnConfigField for the experiment
// and the numbers. Seven of the eight do follow the stem convention
// (forgeLimiter <- ForgeRateLimitMax), authLimiter is the standing exception
// (RateLimitMax, no stem), and a convention with a permanent exception is one rename
// away from needing a second.
var limiterConfigFields = map[string]string{
	limAuth:       "RateLimitMax",
	limForge:      "ForgeRateLimitMax",
	limSlackDM:    "SlackDMRateLimitMax",
	limChat:       "ChatRateLimitMax",
	limProposal:   "ProposalRateLimitMax",
	limJudge:      "JudgeRateLimitMax",
	limHosted:     "HostedRateLimitMax",
	limCLIPoll:    "CLIPollRateLimitMax",
	limBoardOrder: "BoardOrderRateLimitMax",
	limV1:         "V1RateLimitMax",
	limOAuth:      "OAuthRateLimitMax",
}

// limiterConstruction is one `x := mw.NewLimiter(cfg.Y, …)` found in main.
type limiterConstruction struct {
	variable    string
	configField string
}

// parseLimiterConstructions reads main's limiter constructions: the variable name on
// the left and the cfg field supplying its BUDGET (the first argument) on the right.
//
// A construction whose budget argument is not a plain cfg.Field is reported rather
// than skipped — skipping is how a parse quietly stops covering the thing it names.
func parseLimiterConstructions(t *testing.T) []limiterConstruction {
	t.Helper()
	const mainPath = "../../cmd/server/main.go"
	file, err := parser.ParseFile(token.NewFileSet(), mainPath, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", mainPath, err)
	}

	var out []limiterConstruction
	ast.Inspect(file, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok || len(assign.Lhs) != 1 || len(assign.Rhs) != 1 {
			return true
		}
		call, ok := assign.Rhs[0].(*ast.CallExpr)
		if !ok {
			return true
		}
		fn, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || fn.Sel.Name != "NewLimiter" {
			return true
		}
		if pkg, ok := fn.X.(*ast.Ident); !ok || pkg.Name != "mw" {
			return true
		}
		lhs, ok := assign.Lhs[0].(*ast.Ident)
		if !ok {
			t.Errorf("%s: an mw.NewLimiter result is assigned to something other than a plain identifier (%T)", mainPath, assign.Lhs[0])
			return true
		}
		if len(call.Args) == 0 {
			t.Errorf("%s: %s is built by an mw.NewLimiter call with no arguments", mainPath, lhs.Name)
			return true
		}
		sel, ok := call.Args[0].(*ast.SelectorExpr)
		if !ok {
			t.Errorf("%s: %s's budget argument is %T, not a cfg field; this test can only read cfg.Field", mainPath, lhs.Name, call.Args[0])
			return true
		}
		if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "cfg" {
			t.Errorf("%s: %s's budget argument does not come from cfg", mainPath, lhs.Name)
			return true
		}
		out = append(out, limiterConstruction{variable: lhs.Name, configField: sel.Sel.Name})
		return true
	})
	return out
}

// TestEachLimiterIsBuiltFromItsOwnConfigField closes the last link: that the variable
// NAMED forgeLimiter is CONSTRUCTED from the forge budget. Without it,
// `forgeLimiter := mw.NewLimiter(cfg.ChatRateLimitMax, …)` — an ordinary copy-paste
// slip — is invisible everywhere: it compiles, every mount test stays green because
// the name and the position are both still right, and forge routes silently run on
// the chat budget.
//
// WHY A DECLARED TABLE RATHER THAN A NAME-STEM RULE. Both were built and run; this
// is the measurement, not a preference.
//
// A stem rule ("variable fooLimiter must take a cfg field starting Foo") needs a
// standing exception for authLimiter, which takes RateLimitMax and has no stem. Two
// things were then measured against it:
//   - Case-SENSITIVE, it needs a SECOND exception on the unmodified tree:
//     cliPollLimiter takes cfg.CLIPollRateLimitMax, and a naive capitalisation of the
//     variable stem yields "CliPoll", which is not a prefix of "CLIPoll". Go
//     initialisms break the transform before any refactor happens.
//   - Case-INSENSITIVE — the strongest form, and green on the unmodified tree — it
//     still reddens on a LEGITIMATE rename. Renaming forgeLimiter to
//     forgeProxyLimiter keeps the binding perfectly correct, and the rule reports
//     "cfg.ForgeRateLimitMax does not start with forgeproxy". A correct refactor
//     would have to buy an exception.
//
// The same rename under THIS table is green, and costs zero edits here — the map is
// keyed by the limForge CONSTANT, so a rename flows through the one constant edit
// that limiterNames already requires, while the config field it declares is
// unchanged because the config field genuinely did not change. That is the whole
// argument: an exact declaration tracks what actually moved, and never argues with a
// name.
//
// WHAT THIS CHAIN DOES AND DOES NOT PIN, stated because "the budget is verified" is
// the wrong conclusion to draw from three green tests:
//   - PINNED: the parameter names (signature parse), the argument names at main's
//     call site, and the cfg field each variable's budget is read from.
//   - NOT PINNED, and this is the honest end of the chain: that the forge budget is
//     the RIGHT budget for forge routes. cfg.ForgeRateLimitMax could be set to 1 or
//     to 10000 and every test here stays green. Nothing mechanical can answer that
//     question; it is a product judgement, and the chain stops at the name.
func TestEachLimiterIsBuiltFromItsOwnConfigField(t *testing.T) {
	got := parseLimiterConstructions(t)

	byVar := make(map[string]string, len(got))
	for _, c := range got {
		if prev, dup := byVar[c.variable]; dup {
			t.Errorf("main builds %s twice (from %s and %s)", c.variable, prev, c.configField)
			continue
		}
		byVar[c.variable] = c.configField
	}

	// The declaration must cover exactly the limiters the rest of this file knows
	// about, so the table cannot drift away from limiterNames unnoticed.
	if len(limiterConfigFields) != len(limiterNames) {
		t.Fatalf("limiterConfigFields declares %d limiters, limiterNames has %d", len(limiterConfigFields), len(limiterNames))
	}
	for _, name := range limiterNames {
		want, declared := limiterConfigFields[name]
		if !declared {
			t.Errorf("limiterConfigFields has no entry for %s", name)
			continue
		}
		field, built := byVar[name]
		if !built {
			t.Errorf("main does not build %s with mw.NewLimiter — either it moved, or this parse "+
				"has stopped seeing it; a missing construction is a failure here, not a skip", name)
			continue
		}
		if field != want {
			t.Errorf("main builds %s from cfg.%s, but limiterConfigFields declares cfg.%s — "+
				"the routes that mount %s would run on the wrong budget",
				name, field, want, name)
		}
	}
}

// TestOAuthRoutesAreNoStoreOnEveryMethod pins PRD #1910 D7: Cache-Control: no-store and Pragma:
// no-cache come from middleware on the whole /api/oauth route group, so a GET (405) or any other
// method on the token path carries them as well as the POST.
func TestOAuthRoutesAreNoStoreOnEveryMethod(t *testing.T) {
	limiters := newProbeLimiters()
	h := &Handler{cfg: config.Config{}}
	router := h.Routes(limiters[0], limiters[1], limiters[2], limiters[3],
		limiters[4], limiters[5], limiters[6], limiters[7], limiters[8], limiters[9], limiters[10])
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete, http.MethodPost} {
		for _, path := range []string{"/api/oauth/token", "/api/oauth/revoke"} {
			req := httptest.NewRequest(method, path, nil)
			req.RemoteAddr = "192.0.2.77:4000"
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Pragma") != "no-cache" {
				t.Errorf("%s %s = %d with headers %v, want no-store and no-cache", method, path, rec.Code, rec.Header())
			}
		}
	}
}
