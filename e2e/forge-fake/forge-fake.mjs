// forge-fake — a tiny stand-in for a forge, used only by the E2E harness. It
// serves, over HTTPS on :443, the subset of the forge REST API that the uzi api
// (issue create/get, token verify, project + issue listing, privilege + branch
// checks, CI) and the uzi worker (merge/pull-request create) actually call, plus
// an introspection endpoint the harness reads to assert what was recorded.
//
// It speaks THREE forge dialects over ONE shared in-memory state, selected by path
// prefix: the GitLab v4 API (`/api/v4/*`), the Forgejo v1 API (`/api/v1/*`, PRD #65),
// and the GitHub v3 API (`/api/v3/*`, PRD #238 — go-github mounts an enterprise base
// under /api/v3). The driver hits whichever matches the connection's forge_type; the
// `/_e2e/*` mutators and the git smart-HTTP handler are forge-agnostic and shared, so
// an issue created through one table is visible through the others. UZI_E2E_FORGE
// selects the lane in run-e2e.sh.
//
// It is deliberately NOT a real forge: there is exactly one project, auth is not
// checked (the harness uses dummy credentials per the testing-credentials
// policy), and everything is in-memory. The git remote itself is a local bare
// repo the worker reaches via a `url.insteadOf` rewrite (see the compose
// overlay), so this service never speaks the git wire protocol.
//
// HTTPS is mandatory: the worker refuses to send the PAT to a non-https GitLab
// base (gitlab.ts), and the api's SSRF allowlist requires https bases — so this
// fake genuinely exercises those guards. The self-signed cert is trusted by the
// api (SSL_CERT_FILE), the worker's fetch (NODE_EXTRA_CA_CERTS), and git
// (GIT_SSL_CAINFO), all wired in the overlay.

import https from "node:https";
import fs from "node:fs";
import { spawn, execFileSync } from "node:child_process";

const PORT = Number(process.env.FORGE_FAKE_PORT || 443);
const CERT = process.env.FORGE_FAKE_CERT || "/certs/cert.pem";
const KEY = process.env.FORGE_FAKE_KEY || "/certs/key.pem";
const STATE_FILE = process.env.FORGE_FAKE_STATE || "/tmp/forge-fake-state.json";
const BASE = process.env.FORGE_FAKE_BASE_URL || "https://forge-fake.e2e";

// The first project (group/repo) is always present; optional projects
// (FORGE_FAKE_PROJECT2 through6) are added only when configured.
// path_with_namespace + web_url must match what the harness seeds
// (UZI_SEED_FORGE_REPOS) and what the worker derives the MR/clone URLs from.
//
// The second project exists solely for the PRD #42 M5 bounded-concurrency
// scenario, which runs two issues on two DIFFERENT repos so a cap-2 worker's two
// runs get independent git bare-caches (no per-repo GitCache serialization). Every
// The four reserved restore projects keep crashed predecessors out of other fixtures' bares.
// resolveProject() still falls back to the first for legacy issue/MR routes.
function makeProject(id, pathWithNamespace) {
  return {
    id,
    path_with_namespace: pathWithNamespace,
    default_branch: "main",
    web_url: `${BASE}/${pathWithNamespace}`,
  };
}
const PROJECTS = [makeProject(1, process.env.FORGE_FAKE_PROJECT || "group/repo")];
for (let id = 2; id <= 6; id++) {
  const configured = process.env[`FORGE_FAKE_PROJECT${id}`];
  if (configured) PROJECTS.push(makeProject(id, configured));
}
const PROJECT = PROJECTS[0]; // back-compat alias for the single-project references

// The GitLab accounts this fake knows by id. 1 is the connection's bot (GET /api/v4/user);
// 2 is the reviewer the mr_rework phase authors its injected notes as (the author_id default
// of POST /_e2e/mrs/:iid/discussions). GET /users/:id and GET .../members/all/:id answer for
// exactly these, so a note by id 2 resolves as a project member with repository access.
const GITLAB_USERS = {
  1: { username: "uzi-bot", name: "uzi bot" },
  2: { username: "reviewer", name: "reviewer" },
};

// resolveProject maps a GitLab `:id` path param — a numeric project id (uzi's
// client-go) OR a url-encoded path_with_namespace (the worker addresses MRs by
// encoded path) — to one of PROJECTS. Falls back to the first project, so a
// single-project run is identical to the pre-multi-project behavior where `:id`
// was ignored entirely.
function resolveProject(idParam) {
  const raw = decodeURIComponent(String(idParam || ""));
  return PROJECTS.find((p) => String(p.id) === raw || p.path_with_namespace === raw) || PROJECTS[0];
}

// --- git smart-HTTP (optional; the E2E_GIT_SMART_HTTP variant) ----------------
// Serves each project's own bare under GIT_ROOT via `git http-backend`, gated on an
// HTTP Basic credential. This lets the harness assert the worker sends
// git-over-HTTPS *Basic* auth (the M6 fix) — which the default local-path remote
// cannot exercise. Dormant in the default harness (the worker never git-talks to
// forge-fake there). Requires git in the image (see Dockerfile).
const GIT_ROOT = process.env.FORGE_FAKE_GIT_ROOT || "/gitroot";
const GIT_EXEC_PATH = (() => {
  try {
    return execFileSync("git", ["--exec-path"], { encoding: "utf8" }).trim();
  } catch {
    return "/usr/lib/git-core";
  }
})();
const GIT_HTTP_BACKEND = `${GIT_EXEC_PATH}/git-http-backend`;
const EXPECT_USER = process.env.FORGE_FAKE_EXPECT_USER || "";
const EXPECT_PAT = process.env.FORGE_FAKE_EXPECT_PAT || "";

// FORGE_FAKE_ISSUE_CONTRACT=1 turns on the issue-tracker contract fidelity the
// default e2e fake deliberately lacks: an in-memory label catalog on GitLab and
// GitHub, issue state/description writes on all three dialects, GitHub's per-label
// add/remove routes, the /_e2e/issues/{iid}/comments mutator, and a 404 for a
// project id the fake does not serve (see missingContractProject). Unset, every
// answer is byte-identical to before (e2e/phases/60-schedules-sweep.sh relies on
// GitLab GET /labels answering [] and POST not persisting).
const ISSUE_CONTRACT = process.env.FORGE_FAKE_ISSUE_CONTRACT === "1";
// missingContractProject is true under ISSUE_CONTRACT for a project id the fake
// does not serve, so the issue tracker contract's ProjectGuard case sees a
// driver that names another project fail instead of landing on PROJECTS[0], the
// way resolveProject() maps an unknown id for every other caller. Without the
// flag it is always false, so the default behavior is unchanged.
function missingContractProject(idParam) {
  if (!ISSUE_CONTRACT) return false;
  const raw = decodeURIComponent(String(idParam || ""));
  return !PROJECTS.some((p) => String(p.id) === raw || p.path_with_namespace === raw);
}
// name -> {id, name, color}; only read or written when ISSUE_CONTRACT is on.
const labelCatalog = /** @type {Record<string, any>} */ ({});
let nextCatalogLabelId = 300;
function catalogLabel(name, color) {
  if (!labelCatalog[name]) labelCatalog[name] = { id: nextCatalogLabelId++, name, color };
  return labelCatalog[name];
}

const state = {
  issues: /** @type {Record<number, any>} */ ({}),
  mrs: /** @type {any[]} */ ([]),
  // Issue comments the autopilot terminal hook + poller post (GitLab "notes"). A
  // flat list carrying issue_iid so the harness can count per issue (PRD #19 M6).
  notes: /** @type {any[]} */ ([]),
  // MR review discussions (PRD #966 M6). Keyed by mr iid -> [rawNote]. The GitLab
  // driver's ListMergeRequestComments GETs /merge_requests/:iid/discussions and
  // flattens each discussion's notes, so the GET route below wraps each stored note
  // in its own single-note discussion. The harness appends via the /_e2e mutator to
  // drive the mr_rework detector (settled review comment above the high-water mark).
  mrNotes: /** @type {Record<number, any[]>} */ ({}),
  // Resource label events per issue (iid -> [event]), the signal the autopilot
  // detector reads to decide "who added the autopilot label, and which
  // application" (ListIssueLabelEvents). GitLab returns them oldest-first with
  // globally-monotonic ids; the fake preserves that (append-only, rising id).
  labelEvents: /** @type {Record<number, any[]>} */ ({}),
  // CI pipelines per ref (PRD #6). Keyed by ref (a branch name); each value is a
  // GitLab-shaped pipeline plus its jobs (with traces). The harness seeds/flips
  // these via the /_e2e/pipelines mutator to drive the CI-status + Fix CI +
  // verification flow. LatestMRPipeline resolves an MR to its source_branch's ref.
  pipelines: /** @type {Record<string, any>} */ ({}),
  // Forgejo Actions workflow runs (PRD #65 M9). A flat list (NOT keyed by ref like
  // GitLab's pipelines) so 2+ runs can exist on ONE branch/sha — the id-DESC
  // ordering the driver's `[0]`-is-newest depends on. The /api/v1 readers return
  // this sorted id DESC; the harness appends via /_e2e/actions-runs.
  forgejoRuns: /** @type {any[]} */ ([]),
  // GitHub Actions workflow runs (PRD #238 M8). A flat list like forgejoRuns —
  // github.com returns runs created_at-DESC (newest first) and the driver takes
  // runs[0], so the /api/v3 reader sorts id DESC. Unlike Forgejo, each run/job
  // carries TWO fields (status + conclusion, D8): the driver collapses them
  // (status until completed, then conclusion), so the fixtures must set BOTH — a
  // failed run is status:"completed" + conclusion:"failure". Appended via
  // /_e2e/github-actions-runs.
  githubRuns: /** @type {any[]} */ ([]),
  // Stable label name -> numeric id map for the Forgejo lane. Forgejo's label
  // writes are keyed by id (ReplaceIssueLabels takes []int), so the fake must
  // assign each label name a stable id and map ids back to names on a PUT.
  forgejoLabelIds: /** @type {Record<string, number>} */ ({}),
  nextIssueIid: 1,
  nextMrIid: 1,
  nextNoteId: 5000,
  nextLabelEventId: 100,
  nextPipelineId: 900,
  nextJobId: 700,
  nextForgejoRunId: 3000,
  nextForgejoJobId: 3500,
  nextForgejoLabelId: 200,
  nextGitHubRunId: 4000,
  nextGitHubJobId: 4500,
  // The version /api/v1/version reports. Default is a D4a-passing release; the
  // harness flips it (via /_e2e/forgejo-version) to a < 16.0.0 string for one
  // assertion, to prove the privilege sweep raises the version-downgrade finding.
  forgejoVersion: "16.0.0+gitea-1.22.0",
};

// PRD #97 M1 — git smart-HTTP request telemetry (NOT persisted; ephemeral per
// container life). The default harness pushes to the SAME bare via a local-path
// insteadOf rewrite, and forge-fake's /gitroot bare IS that same host dir — so
// "the branch is on the bare" cannot by itself distinguish a smart-HTTP push from a
// local one. This counts the Basic-authenticated push/fetch requests that actually
// reached this endpoint, giving the harness a POSITIVE control that the worker's
// git-over-HTTPS Basic push traversed forge-fake (exposed on /_e2e/state).
const gitStats = { receivePackPosts: 0, uploadPackPosts: 0 };

// Injected API faults (NOT persisted; a container recreate clears them). POST /_e2e/faults
// {surface:"create-mr", status, count} makes the next `count` merge/pull-request CREATE
// calls on the GitLab, Forgejo and GitHub routes answer `status`; count 0 clears. Used by
// the publication-park e2e phase to outlast the agent's MR-create retry schedule.
const FAULT_SURFACES = ["create-mr"];
const faults = /** @type {Record<string, {status: number, remaining: number}>} */ ({});

// takeFault(surface) -> the status to answer with, or 0 when no fault is armed. Each
// call that returns a status consumes one of the armed count.
function takeFault(surface) {
  const f = faults[surface];
  if (!f || f.remaining <= 0) return 0;
  f.remaining--;
  return f.status;
}

function persist() {
  try {
    fs.writeFileSync(
      STATE_FILE,
      JSON.stringify(
        { issues: Object.values(state.issues), mrs: state.mrs, notes: state.notes, mrNotes: state.mrNotes, labelEvents: state.labelEvents, pipelines: state.pipelines, forgejoRuns: state.forgejoRuns, githubRuns: state.githubRuns, forgejoLabelIds: state.forgejoLabelIds },
        null,
        2,
      ),
    );
  } catch {
    /* best-effort introspection sink */
  }
}

// Reload persisted state at startup. The fake is in-memory, but when STATE_FILE
// lives on a bind mount (the E2E overlay) this survives a container recreate — so
// the restart-resilience down/up does not make the fake "forget" issues and MRs
// (a real forge doesn't lose them when uzi restarts). Best-effort: a missing or
// corrupt file just means a fresh start.
function load() {
  try {
    const saved = JSON.parse(fs.readFileSync(STATE_FILE, "utf8"));
    for (const issue of saved.issues || []) state.issues[issue.iid] = issue;
    state.mrs = Array.isArray(saved.mrs) ? saved.mrs : [];
    state.notes = Array.isArray(saved.notes) ? saved.notes : [];
    state.mrNotes = saved.mrNotes && typeof saved.mrNotes === "object" ? saved.mrNotes : {};
    state.labelEvents = saved.labelEvents && typeof saved.labelEvents === "object" ? saved.labelEvents : {};
    state.pipelines = saved.pipelines && typeof saved.pipelines === "object" ? saved.pipelines : {};
    state.forgejoRuns = Array.isArray(saved.forgejoRuns) ? saved.forgejoRuns : [];
    state.githubRuns = Array.isArray(saved.githubRuns) ? saved.githubRuns : [];
    state.forgejoLabelIds = saved.forgejoLabelIds && typeof saved.forgejoLabelIds === "object" ? saved.forgejoLabelIds : {};
    state.nextPipelineId = Math.max(899, ...Object.values(state.pipelines).map((p) => p.id)) + 1;
    state.nextForgejoRunId = Math.max(2999, ...state.forgejoRuns.map((r) => r.id)) + 1;
    state.nextForgejoJobId = Math.max(3499, ...state.forgejoRuns.flatMap((r) => (r.jobs || []).map((j) => j.id))) + 1;
    state.nextGitHubRunId = Math.max(3999, ...state.githubRuns.map((r) => r.id)) + 1;
    state.nextGitHubJobId = Math.max(4499, ...state.githubRuns.flatMap((r) => (r.jobs || []).map((j) => j.id))) + 1;
    state.nextForgejoLabelId = Math.max(199, ...Object.values(state.forgejoLabelIds)) + 1;
    state.nextIssueIid = Math.max(0, ...Object.keys(state.issues).map(Number)) + 1;
    state.nextMrIid = Math.max(0, ...state.mrs.map((m) => m.iid)) + 1;
    state.nextNoteId = Math.max(4999, ...state.notes.map((n) => n.id)) + 1;
    state.nextLabelEventId = Math.max(99, ...Object.values(state.labelEvents).flat().map((e) => e.id)) + 1;
    log(
      "reloaded state:",
      Object.keys(state.issues).length, "issue(s),",
      state.mrs.length, "MR(s),",
      state.notes.length, "note(s)",
    );
  } catch {
    /* no prior state (fresh run) — start empty */
  }
}

function log(...args) {
  console.log(new Date().toISOString(), "[forge-fake]", ...args);
}

function makeIssue({ iid, title, description, labels, author, project }) {
  const proj = project || PROJECT;
  return {
    id: 1000 + iid,
    iid,
    project_id: proj.id,
    title,
    description: description ?? "",
    state: "opened",
    labels: labels && labels.length ? labels : ["PRD"],
    web_url: `${proj.web_url}/-/issues/${iid}`,
    // author drives autopilot attribution (the fallback when the label adder is
    // unmapped); default to the bot so the uzi-created issues are unchanged.
    author: { id: author ? 2 : 1, username: author || "uzi-bot" },
    updated_at: new Date().toISOString(),
    created_at: new Date().toISOString(),
  };
}

// --- issue list filtering (PRD #102 M6 / Decision 10) ------------------------
//
// BOTH list handlers used to return every recorded issue and ignore `labels` and
// `state` entirely. The GitLab one even said "the caller filters by label", which is
// false: the drivers send those as query parameters and trust the server, exactly as
// they do against a real forge.
//
// That made the fake unable to fail. M6 adds a second, open-only, no-label fetch and
// unions the two keep-sets, so a fake that returns everything to both fetches would let
// the whole milestone go green while testing nothing — the union would be trivially
// correct because both halves are the same set.
//
// The two vocabularies are deliberately kept apart. GitLab says opened/closed/all;
// Forgejo says open/closed/all. Accepting Forgejo's "open" in the GitLab handler (or
// vice versa) would re-hide the exact driver bug the per-driver translation exists to
// prevent, so each handler recognises only its own forge's spelling.
function issueMatchesLabels(issue, labelsParam) {
  if (!labelsParam) return true;
  const want = String(labelsParam).split(",").map((l) => l.trim()).filter(Boolean);
  const have = new Set(issue.labels || []);
  return want.every((l) => have.has(l)); // AND semantics, like both real forges
}
// GitLab vocabulary: opened | closed | all (default all).
function issueMatchesGitLabState(issue, stateParam) {
  if (!stateParam || stateParam === "all") return true;
  return (issue.state || "opened") === stateParam;
}
// Forgejo vocabulary: open | closed | all (default all). NOTE the missing "ed" — a
// driver that passes uzi's neutral "opened" through lands here and matches NOTHING,
// which is the intended way for that bug to surface in e2e.
function issueMatchesForgejoState(issue, stateParam) {
  if (!stateParam || stateParam === "all") return true;
  const forgejoState = forgejoIssueState(issue.state);
  return forgejoState === stateParam;
}

function readBody(req) {
  return new Promise((resolve) => {
    let buf = "";
    req.on("data", (c) => (buf += c));
    req.on("end", () => {
      try {
        resolve(buf ? JSON.parse(buf) : {});
      } catch {
        resolve({});
      }
    });
  });
}

function send(res, status, body) {
  const payload = body === undefined ? "" : JSON.stringify(body);
  res.writeHead(status, { "Content-Type": "application/json" });
  res.end(payload);
}

// Legacy notes are normalized only when read; shared persisted state stays intact.
function issueComments(project, iid) {
  return state.notes
    .filter((n) => (n.project_id ?? PROJECT.id) === project.id && n.issue_iid === iid)
    .sort((a, b) => Date.parse(a.created_at) - Date.parse(b.created_at) || a.id - b.id)
    .map(toIssueComment);
}

function toIssueComment(note) {
  const author = note.author ?? { id: 1, username: "uzi-bot" };
  return {
    id: note.id, body: note.body,
    user: { id: author.id, login: author.login ?? author.username },
    created_at: note.created_at, updated_at: note.updated_at ?? note.created_at,
  };
}

function sendPage(req, res, url, items, sizeKey, defaultSize, link = true) {
  const positive = (key, fallback) => {
    const raw = url.searchParams.get(key);
    if (raw === null) return fallback;
    return /^[1-9]\d*$/.test(raw) && Number.isSafeInteger(Number(raw)) ? Number(raw) : null;
  };
  const page = positive("page", 1);
  const requestedSize = positive(sizeKey, defaultSize);
  if (page === null || requestedSize === null) return send(res, 400, { message: "pagination must use positive integers" });
  const size = Math.min(requestedSize, 100);
  const start = (page - 1) * size;
  if (link && start + size < items.length) {
    const next = new URL(req.url, `https://${req.headers.host}`);
    next.searchParams.set("page", String(page + 1));
    res.setHeader("Link", `<${next.href}>; rel="next"`);
  }
  return send(res, 200, items.slice(start, start + size));
}

// pipelineInfo strips the internal jobs list to the GitLab PipelineInfo shape the
// list endpoints return (PRD #6).
function pipelineInfo(p) {
  return {
    id: p.id, iid: p.iid, project_id: p.project_id, status: p.status,
    ref: p.ref, sha: p.sha, web_url: p.web_url, created_at: p.created_at, updated_at: p.updated_at,
  };
}

// jobInfo maps an internal job to the GitLab Job shape ListPipelineJobs returns.
function jobInfo(j) {
  return { id: j.id, name: j.name, stage: j.stage, status: j.status, web_url: j.web_url };
}

// labels may arrive as a JSON array or a comma-joined string, depending on the
// client-go version; normalize to an array.
function normLabels(v) {
  if (Array.isArray(v)) return v.map(String);
  if (typeof v === "string" && v.trim()) return v.split(",").map((s) => s.trim());
  return [];
}

// ============================================================================
// Forgejo /api/v1 translation (PRD #65 M9). The Forgejo route table below shares
// the SAME in-memory `state` as the GitLab /api/v4 table — the /_e2e mutators and
// the git smart-HTTP handler are forge-agnostic — but the wire SHAPES differ, so
// these helpers translate a GitLab-shaped state record into what the Forgejo
// driver actually parses. Every shape here mirrors the driver as-built (verified
// against a live 16.0.0 container while writing M2/M4/M5): a PR is an issue with a
// non-null pull_request (R4); an issue's `label` in the timeline is a SINGLE
// object; the token payload carries token_last_eight + scopes and no expiry;
// Actions runs come back id-DESC as {total_count, workflow_runs}.
// ============================================================================

// flabelId assigns each label NAME a stable numeric id (Forgejo keys label writes
// by id). Minted on first sight and persisted, so the catalog, an issue's labels,
// and a ReplaceIssueLabels PUT all agree on the same id for a name.
function flabelId(name) {
  if (state.forgejoLabelIds[name] == null) state.forgejoLabelIds[name] = state.nextForgejoLabelId++;
  return state.forgejoLabelIds[name];
}
// flabelName reverses flabelId (for a ReplaceIssueLabels PUT, which sends ids).
function flabelName(id) {
  for (const [name, n] of Object.entries(state.forgejoLabelIds)) if (n === id) return name;
  return null;
}
// forgejoWebUrl rewrites a GitLab-style web_url into Forgejo's grammar so a card's
// rendered link is forge-honest (/-/issues/N -> /issues/N, /-/merge_requests/N ->
// /pulls/N). Correctness only; both are same-host https.
function forgejoWebUrl(glUrl) {
  return String(glUrl || "").replace("/-/issues/", "/issues/").replace("/-/merge_requests/", "/pulls/");
}
// forgejoIssueState maps the cache's "opened"/"closed" onto Forgejo's "open"/"closed".
function forgejoIssueState(s) {
  return s === "closed" ? "closed" : "open";
}
// toForgejoIssue maps a stored GitLab-shaped issue to a Forgejo issue: `number` for
// the index, `body` for the description, a SINGLE-OBJECT labels array, and an
// explicit null pull_request (this is a real issue, not a PR).
function toForgejoIssue(issue) {
  return {
    id: issue.id,
    number: issue.iid,
    title: issue.title,
    body: issue.description ?? "",
    state: forgejoIssueState(issue.state),
    labels: (issue.labels || []).map((n) => ({ id: flabelId(n), name: n })),
    html_url: forgejoWebUrl(issue.web_url),
    user: { id: issue.author?.id ?? 1, login: issue.author?.username || "uzi-bot" },
    updated_at: issue.updated_at,
    created_at: issue.created_at,
    pull_request: null,
  };
}
// forgejoPRState maps a stored MR's GitLab-style state (opened|closed|merged|locked)
// onto Forgejo's {state, merged}: open -> {open,false}, merged -> {closed,true},
// closed/locked -> {closed,false}. Verified live on 16.0.0.
function forgejoPRState(mrState) {
  if (mrState === "merged") return { state: "closed", merged: true };
  if (mrState === "opened") return { state: "open", merged: false };
  return { state: "closed", merged: false };
}
// mrHeadSha is the placeholder head a PR carries when its source branch is not on
// the bare (a harness-seeded MR with no pushed branch). Real Forgejo keys a PR's runs
// to its head SHA; LatestMRPipeline resolves the PR head then filters runs by it, so
// a harness seeding a run for a PR must use the head the fake reports (fake_state).
function mrHeadSha(sourceBranch) {
  return `sha-${sourceBranch}`;
}
// bareHeadSha resolves a branch tip on the project's bare under GIT_ROOT — the SAME
// host dir the worker pushes to (fakeremote/<repo>.git, lib.sh), so it is the commit a
// real forge would report as the MR/PR head. null when the bare or branch is absent.
function bareHeadSha(projectId, branch) {
  return bareRefSha(projectId, `refs/heads/${branch}`);
}
function bareRefSha(projectId, ref) {
  const project = PROJECTS.find((p) => p.id === projectId) || PROJECT;
  const bare = `${GIT_ROOT}/${project.path_with_namespace.split("/").pop()}.git`;
  try {
    const sha = execFileSync("git", ["--git-dir", bare, "rev-parse", "--verify", "--quiet", "--end-of-options", `${ref}^{commit}`], {
      encoding: "utf8",
      stdio: ["ignore", "pipe", "ignore"],
    }).trim();
    return /^[0-9a-f]{40}$/.test(sha) ? sha : null;
  } catch {
    return null;
  }
}
function bareMergeBase(projectId, refs) {
  const project = PROJECTS.find((p) => p.id === projectId) || PROJECT;
  const bare = `${GIT_ROOT}/${project.path_with_namespace.split("/").pop()}.git`;
  try {
    return execFileSync("git", ["--git-dir", bare, "merge-base", ...refs], {
      encoding: "utf8", stdio: ["ignore", "pipe", "ignore"],
    }).trim();
  } catch {
    return null;
  }
}
function bareComparison(projectId, base, head) {
  if (![base, head].every((ref) => /^[0-9a-f]{40}$/.test(ref))) return null;
  const ancestor = bareMergeBase(projectId, [base, head]);
  if (!ancestor) return null;
  const project = PROJECTS.find((p) => p.id === projectId) || PROJECT;
  const bare = `${GIT_ROOT}/${project.path_with_namespace.split("/").pop()}.git`;
  const total = Number(execFileSync("git", ["--git-dir", bare, "rev-list", "--count", `${base}..${head}`], {
    encoding: "utf8", stdio: ["ignore", "pipe", "ignore"],
  }).trim());
  const status = base === head ? "identical" : ancestor === head ? "behind" : ancestor === base ? "ahead" : "diverged";
  return { status, total_commits: total };
}
function bareRefObject(projectId, ref) {
  const project = PROJECTS.find((p) => p.id === projectId) || PROJECT;
  const bare = `${GIT_ROOT}/${project.path_with_namespace.split("/").pop()}.git`;
  const opts = { encoding: "utf8", stdio: ["ignore", "pipe", "ignore"] };
  try {
    execFileSync("git", ["check-ref-format", ref], opts);
    const sha = execFileSync("git", ["--git-dir", bare, "rev-parse", "--verify", "--quiet", "--end-of-options", ref], opts).trim();
    const type = execFileSync("git", ["--git-dir", bare, "cat-file", "-t", sha], opts).trim();
    return { ref, object: { type, sha } };
  } catch {
    return null;
  }
}
// syncHead refreshes a stored MR's head from the bare, as a real forge tracks pushes
// to the source branch. The completion interlock (PRD #1226 M4) reads the MR/PR head
// and requires it to equal the pushed tip, so a placeholder head fails every
// interlocked run. GitLab carries it as `sha` + `diff_refs.head_sha`; Forgejo/GitHub
// render it as head.sha. An unresolvable branch keeps the last known head; one never
// resolved gets the placeholder and no GitLab sha, so the interlock reads it as unreadable.
function syncHead(mr) {
  const sha = bareHeadSha(mr.project_id, mr.source_branch);
  if (sha) {
    mr.head_sha = sha;
    mr.sha = sha;
    mr.diff_refs = { ...(mr.diff_refs || {}), head_sha: sha };
  } else if (!mr.head_sha) {
    mr.head_sha = mrHeadSha(mr.source_branch);
  }
  return mr;
}
// toForgejoPR maps a stored MR to a Forgejo pull request; head.sha is the synced head.
function toForgejoPR(mr) {
  syncHead(mr);
  const s = forgejoPRState(mr.state);
  return {
    id: mr.id,
    number: mr.iid,
    title: mr.title,
    body: mr.description ?? "",
    state: s.state,
    merged: s.merged,
    html_url: forgejoWebUrl(mr.web_url),
    head: { ref: mr.source_branch, sha: mr.head_sha || mrHeadSha(mr.source_branch) },
    base: { ref: mr.target_branch },
  };
}
// mrToForgejoIssue models an MR as an issue with a non-null pull_request — exactly
// how Forgejo returns PRs on the /issues route. The Forgejo /issues reader emits
// these ALONGSIDE real issues so the driver's R4 filter (pull_request != null) is
// exercised end-to-end: an MR must NEVER reach the board as a card.
function mrToForgejoIssue(mr) {
  const s = forgejoPRState(mr.state);
  return {
    id: mr.id,
    // A distinct high number (NOT mr.iid) so a card leaking here is DETECTABLE: if
    // the driver's R4 filter regressed, this PR would surface as card #(10000+iid),
    // which no real issue ever has. The entry is always dropped (pull_request !=
    // null) before the driver reads its number, so the offset is invisible in
    // practice; it only makes a filter FAILURE visible.
    number: 10000 + mr.iid,
    title: mr.title || `PR ${mr.iid}`,
    body: mr.description ?? "",
    state: s.state,
    labels: [],
    html_url: forgejoWebUrl(mr.web_url),
    user: { id: 1, login: "uzi-bot" },
    updated_at: new Date().toISOString(),
    created_at: new Date().toISOString(),
    pull_request: { merged: s.merged, html_url: forgejoWebUrl(mr.web_url) },
  };
}
// forgejoRunSummary is the {total_count, workflow_runs} shape ListRepoActionRuns
// returns, sorted id DESC (newest first) — the ordering the driver's `[0]`-is-newest
// depends on. Filters by branch and/or head_sha, and honours the driver's limit.
function forgejoRunSummary({ branch, headSha, limit }) {
  let runs = state.forgejoRuns.slice();
  if (branch) runs = runs.filter((r) => r.head_branch === branch);
  if (headSha) runs = runs.filter((r) => r.head_sha === headSha);
  runs.sort((a, b) => b.id - a.id); // id DESC: newest first (models run_list.go ToOrders)
  const total = runs.length;
  if (limit && limit > 0) runs = runs.slice(0, limit);
  return {
    total_count: total,
    workflow_runs: runs.map((r) => ({
      id: r.id,
      head_branch: r.head_branch,
      head_sha: r.head_sha,
      status: r.status,
      html_url: r.html_url,
      started_at: r.started_at,
      completed_at: r.completed_at,
    })),
  };
}

// ============================================================================
// GitHub /api/v3 translation (PRD #238 M8). The GitHub route table below shares
// the SAME in-memory `state` as the /api/v4 (GitLab) and /api/v1 (Forgejo) tables
// — the /_e2e mutators and the git smart-HTTP handler are forge-agnostic — but the
// wire SHAPES differ, so these helpers translate a GitLab-shaped state record into
// what the go-github driver (api/internal/forge/github.go) actually parses. Every
// shape here mirrors the driver's own unit-test mocks (github_test.go): an issue's
// `number` is the iid; a PR is an issue with a NON-NULL pull_request (R4); labels
// are objects with a `name`; issue events carry event/actor/label; Actions runs
// return {total_count, workflow_runs} id-DESC with the TWO fields status+conclusion
// (D8). go-github mounts under /api/v3 via WithEnterpriseURLs, so the route table
// lives there; the /api/v3 prefix is stripped before dispatch.
// ============================================================================

// githubWebUrl rewrites a GitLab-style web_url into GitHub's grammar so a card's
// rendered link is forge-honest (/-/issues/N -> /issues/N, /-/merge_requests/N ->
// /pull/N). Correctness only; both are same-host https.
function githubWebUrl(glUrl) {
  return String(glUrl || "").replace("/-/issues/", "/issues/").replace("/-/merge_requests/", "/pull/");
}
// githubIssueState maps the cache's "opened"/"closed" onto GitHub's "open"/"closed"
// (identical spelling to Forgejo, but kept as its own function so each table owns its
// vocabulary — see the issue-list-filtering note above).
function githubIssueState(s) {
  return s === "closed" ? "closed" : "open";
}
// GitHub issue-state vocabulary: open | closed | all (default all). Mirrors the
// query the driver sends (githubIssueStateParam), which is open/closed/all.
function issueMatchesGitHubState(issue, stateParam) {
  if (!stateParam || stateParam === "all") return true;
  return githubIssueState(issue.state) === stateParam;
}
// toGitHubIssue maps a stored GitLab-shaped issue to a GitHub issue: `number` for the
// index, `body` for the description, label OBJECTS, and — crucially — NO pull_request
// field, so the driver's R4 filter (PullRequestLinks != nil) keeps it as a card.
function toGitHubIssue(issue) {
  return {
    id: issue.id,
    number: issue.iid,
    title: issue.title,
    body: issue.description ?? "",
    state: githubIssueState(issue.state),
    labels: (issue.labels || []).map((n) => ({ id: 1000 + issue.iid, name: n, color: "ededed" })),
    html_url: githubWebUrl(issue.web_url),
    user: { id: issue.author?.id ?? 1, login: issue.author?.username || "uzi-bot" },
    updated_at: issue.updated_at,
    created_at: issue.created_at,
  };
}
// githubPRState maps a stored MR's GitLab-style state (opened|closed|merged|locked)
// onto GitHub's {state, merged}: GitHub has state open/closed with a SEPARATE merged
// bool, so a merged PR is state:"closed" + merged:true (githubMRState folds it back).
function githubPRState(mrState) {
  if (mrState === "merged") return { state: "closed", merged: true };
  if (mrState === "opened") return { state: "open", merged: false };
  return { state: "closed", merged: false };
}
// toGitHubPR maps a stored MR to a GitHub pull request; head.sha is the synced head.
function toGitHubPR(mr) {
  syncHead(mr);
  const s = githubPRState(mr.state);
  return {
    id: mr.id,
    number: mr.iid,
    title: mr.title,
    body: mr.description ?? "",
    state: s.state,
    merged: s.merged,
    html_url: githubWebUrl(mr.web_url),
    head: { ref: mr.source_branch, sha: mr.head_sha || mrHeadSha(mr.source_branch) },
    base: { ref: mr.target_branch },
  };
}
// mrToGitHubIssue models an MR as an issue with a NON-NULL pull_request — exactly how
// GitHub returns PRs on the /issues route. The GitHub /issues reader emits these
// ALONGSIDE real issues so the driver's R4 filter is exercised end-to-end: an MR must
// NEVER reach the board. The distinct high number (10000+iid) makes a filter FAILURE
// visible as card #(10000+iid), which no real issue ever has.
function mrToGitHubIssue(mr) {
  const s = githubPRState(mr.state);
  return {
    id: mr.id,
    number: 10000 + mr.iid,
    title: mr.title || `PR ${mr.iid}`,
    body: mr.description ?? "",
    state: s.state,
    labels: [],
    html_url: githubWebUrl(mr.web_url),
    user: { id: 1, login: "uzi-bot" },
    updated_at: new Date().toISOString(),
    created_at: new Date().toISOString(),
    pull_request: { merged: s.merged, html_url: githubWebUrl(mr.web_url) },
  };
}
// githubRunSummary is the {total_count, workflow_runs} shape ListRepositoryWorkflowRuns
// returns, sorted id DESC (newest first) — the ordering the driver's runs[0]-is-newest
// depends on. Filters by branch and/or head_sha, and honours the driver's per_page.
// Each run carries BOTH status and conclusion (D8): the driver collapses them.
function githubRunSummary({ branch, headSha, perPage }) {
  let runs = state.githubRuns.slice();
  if (branch) runs = runs.filter((r) => r.head_branch === branch);
  if (headSha) runs = runs.filter((r) => r.head_sha === headSha);
  runs.sort((a, b) => b.id - a.id); // id DESC: newest first (github.com returns created_at DESC)
  const total = runs.length;
  if (perPage && perPage > 0) runs = runs.slice(0, perPage);
  return {
    total_count: total,
    workflow_runs: runs.map((r) => ({
      id: r.id,
      head_branch: r.head_branch,
      head_sha: r.head_sha,
      status: r.status,
      conclusion: r.conclusion,
      html_url: r.html_url,
      created_at: r.created_at,
      updated_at: r.updated_at,
    })),
  };
}

// Bridge one request to `git http-backend` (CGI). Streams the request body to
// the backend's stdin and parses its CGI response (headers until a blank line,
// then a binary body) back onto the HTTP response.
function handleGit(req, res, url) {
  if (EXPECT_PAT && !basicAuthOk(req)) {
    res.writeHead(401, { "WWW-Authenticate": 'Basic realm="forge-fake"', "Content-Type": "text/plain" });
    res.end("401 (forge-fake git: missing/invalid HTTP Basic credential)");
    log("git 401", req.method, url.pathname);
    return;
  }
  // PRD #97 M1: past the Basic gate — record the push/fetch so the harness can assert
  // the worker's authenticated git-over-HTTPS op actually reached forge-fake (the
  // local-path bare is the same host dir, so this counter is the only transport signal).
  if (req.method === "POST" && /\/git-receive-pack$/.test(url.pathname)) gitStats.receivePackPosts++;
  if (req.method === "POST" && /\/git-upload-pack$/.test(url.pathname)) gitStats.uploadPackPosts++;
  // Keep the same per-project bare on both transports; aliasing every path to repo.git would
  // make the independent-restore fixture repositories share upstream refs and content.
  const requested = decodeURIComponent(url.pathname.slice(1).split(".git", 1)[0]);
  const project = PROJECTS.find(p => p.path_with_namespace === requested);
  if (!project) {
    // An unknown project must not silently reach another fixture's bare.
    res.writeHead(404, { "Content-Type": "text/plain" });
    res.end("404 (forge-fake git: unknown project)");
    log("git 404 unknown project", req.method, url.pathname);
    return;
  }
  const bareName = project.path_with_namespace.split("/").pop();
  const rest = url.pathname.replace(/^.*?\.git/, "");
  const cgi = spawn(GIT_HTTP_BACKEND, [], {
    env: {
      ...process.env,
      GIT_PROJECT_ROOT: GIT_ROOT,
      GIT_HTTP_EXPORT_ALL: "1",
      PATH_INFO: `/${bareName}.git${rest}`,
      REQUEST_METHOD: req.method || "GET",
      QUERY_STRING: url.search.replace(/^\?/, ""),
      CONTENT_TYPE: req.headers["content-type"] || "",
      CONTENT_LENGTH: req.headers["content-length"] || "",
      REMOTE_USER: EXPECT_USER || "anon",
      REMOTE_ADDR: req.socket.remoteAddress || "127.0.0.1",
      // git gzips the git-upload-pack REQUEST body once the want-list crosses a size
      // threshold (a clone of a many-ref bare does; a tiny one does not, which is why
      // this only bit CI's fuller bare and passed a laptop repro). git-http-backend
      // inflates that body ONLY when HTTP_CONTENT_ENCODING is present; without it,
      // `git upload-pack` reads the gzip magic (1f 8b) as a pktline and dies with
      // "protocol error: bad line length character", surfacing client-side as
      // "the remote end hung up unexpectedly". receive-pack (push) bodies are never
      // gzipped, so phase 20 never hit this. Also forward Git-Protocol so a protocol-v2
      // clone negotiates v2 rather than silently degrading to v0.
      HTTP_CONTENT_ENCODING: req.headers["content-encoding"] || "",
      GIT_PROTOCOL: req.headers["git-protocol"] || "",
    },
  });
  req.pipe(cgi.stdin);
  let buf = Buffer.alloc(0);
  let headersDone = false;
  cgi.stdout.on("data", (d) => {
    if (headersDone) return void res.write(d);
    buf = Buffer.concat([buf, d]);
    let sepLen = 4;
    let idx = buf.indexOf("\r\n\r\n");
    if (idx < 0) {
      idx = buf.indexOf("\n\n");
      sepLen = 2;
    }
    if (idx < 0) return;
    headersDone = true;
    const rawHeaders = buf.slice(0, idx).toString("utf8");
    const body = buf.slice(idx + sepLen);
    let status = 200;
    const outHeaders = {};
    for (const line of rawHeaders.split(/\r?\n/)) {
      const c = line.indexOf(":");
      if (c < 0) continue;
      const k = line.slice(0, c).trim();
      const v = line.slice(c + 1).trim();
      if (k.toLowerCase() === "status") status = parseInt(v, 10) || 200;
      else outHeaders[k] = v;
    }
    res.writeHead(status, outHeaders);
    if (body.length) res.write(body);
  });
  cgi.stdout.on("end", () => res.end());
  cgi.stderr.on("data", (d) => log("git-http-backend:", d.toString().trim()));
  cgi.on("error", (e) => {
    log("git backend spawn error", e.message);
    if (!res.headersSent) res.writeHead(500);
    res.end();
  });
}

// Extract the credential from an `Authorization: <scheme> <credential>` header.
// Returns "" when the header is absent or does not match. The capture starts at a
// non-space (\S) so `\s+` and the capture cannot both match whitespace, avoiding the
// polynomial-backtracking shape CodeQL flags; results are identical for real headers.
// `scheme` is always a caller-supplied literal, so the RegExp interpolation is safe.
function authCredential(req, scheme) {
  const m = new RegExp(`^${scheme}\\s+(\\S.*)$`, "i").exec(req.headers["authorization"] || "");
  return m ? m[1] : "";
}

// The Authorization: Basic credential must decode to EXPECT_USER:EXPECT_PAT. This
// is the regression guard: git-over-HTTPS must send Basic (the M6 auth fix), not
// GitLab's REST-only PRIVATE-TOKEN.
function basicAuthOk(req) {
  const cred = authCredential(req, "Basic");
  if (!cred) return false;
  const decoded = Buffer.from(cred, "base64").toString("utf8");
  const i = decoded.indexOf(":");
  const user = i >= 0 ? decoded.slice(0, i) : "";
  const pass = i >= 0 ? decoded.slice(i + 1) : "";
  if (EXPECT_USER && user !== EXPECT_USER) return false;
  return pass === EXPECT_PAT;
}

const server = https.createServer(
  { cert: fs.readFileSync(CERT), key: fs.readFileSync(KEY) },
  async (req, res) => {
    const method = req.method || "GET";
    const url = new URL(req.url || "/", BASE);
    const path = url.pathname;

    // git smart-HTTP (before the JSON routes): any *.git path.
    if (/\.git(\/|$)/.test(path)) return handleGit(req, res, url);

    // --- introspection (harness reads this to assert recorded state) ---------
    if (method === "GET" && path === "/_e2e/state") {
      return send(res, 200, {
        issues: Object.values(state.issues),
        mrs: state.mrs.map(syncHead), // heads synced from the bare, as the forge API reports them
        notes: state.notes,
        labelEvents: state.labelEvents,
        githubRuns: state.githubRuns,  // PRD #238 M8: canned GitHub Actions runs
        project: PROJECT,
        projects: PROJECTS,
        gitStats,  // PRD #97 M1: smart-HTTP push/fetch counters (positive transport control)
        faults,    // armed fault injections (surface -> {status, remaining})
      });
    }
    // Arm (or clear, with count 0) a fault. Body {surface, status, count}.
    if (method === "POST" && path === "/_e2e/faults") {
      const body = await readBody(req);
      const surface = String(body.surface || "");
      if (!FAULT_SURFACES.includes(surface)) {
        return send(res, 400, { message: `bad fault surface ${JSON.stringify(surface)}` });
      }
      const count = body.count;
      if (!Number.isInteger(count) || count < 0) {
        return send(res, 400, { message: "count must be a non-negative integer" });
      }
      if (count === 0) {
        delete faults[surface];
        log("_e2e fault cleared", surface);
        return send(res, 200, { surface, status: 0, remaining: 0 });
      }
      if (!Number.isInteger(body.status) || body.status < 400 || body.status > 599) {
        return send(res, 400, { message: "status must be an integer 400..599" });
      }
      faults[surface] = { status: body.status, remaining: count };
      log("_e2e fault armed", surface, body.status, "x", count);
      return send(res, 200, { surface, status: body.status, remaining: count });
    }
    if (method === "GET" && (path === "/_e2e/health" || path === "/")) {
      return send(res, 200, { ok: true });
    }

    // Create an issue directly with explicit labels + author — the harness
    // stand-in for a human filing a PRD/autopilot-labelled issue (uzi's own
    // CreateIssue always stamps just the PRD label, so autopilot flows need this).
    // E2E-only, matching the /_e2e/* mutator style.
    if (method === "POST" && path === "/_e2e/issues") {
      const body = await readBody(req);
      const iid = state.nextIssueIid++;
      const issue = makeIssue({
        iid,
        title: body.title || `issue ${iid}`,
        description: body.description,
        labels: normLabels(body.labels),
        author: typeof body.author === "string" ? body.author : "",
      });
      state.issues[iid] = issue;
      state.labelEvents[iid] = state.labelEvents[iid] || [];
      persist();
      log("_e2e issue created", iid, JSON.stringify(issue.title), "labels", JSON.stringify(issue.labels));
      return send(res, 201, issue);
    }

    // Seed a human comment on an issue, visible to all three dialects' comment
    // routes (they share state.notes). Only under FORGE_FAKE_ISSUE_CONTRACT=1.
    const commentEv = ISSUE_CONTRACT && method === "POST" && path.match(/^\/_e2e\/issues\/(\d+)\/comments$/);
    if (commentEv) {
      const body = await readBody(req);
      const iid = Number(commentEv[1]);
      const issue = state.issues[iid];
      if (!issue) return send(res, 404, { message: "404 Not found (no such issue)" });
      const note = {
        id: state.nextNoteId++, project_id: issue.project_id, issue_iid: iid,
        body: String(body.body || ""), created_at: new Date().toISOString(), system: false,
        author: { id: Number(body.id) || 2, username: String(body.username || "reviewer") },
      };
      state.notes.push(note);
      persist();
      log("_e2e comment on issue", iid, "by", note.author.username);
      return send(res, 201, note);
    }

    // Append a resource label event to an issue — the harness stand-in for a
    // human adding/removing a label. The rising id models GitLab's globally-
    // monotonic event ids, so a remove+re-add mints a larger id (the autopilot
    // detector's transition-once retry signal).
    const labelEv = method === "POST" && path.match(/^\/_e2e\/issues\/(\d+)\/label-events$/);
    if (labelEv) {
      const body = await readBody(req);
      const iid = Number(labelEv[1]);
      if (!state.issues[iid]) return send(res, 404, { message: "404 Not found (no such issue)" });
      const action = body.action === "remove" ? "remove" : "add";
      const ev = {
        id: state.nextLabelEventId++,
        action,
        created_at: new Date().toISOString(),
        resource_type: "Issue",
        resource_id: state.issues[iid].id,
        user: { id: 2, username: String(body.username || "") },
        label: { id: 1, name: String(body.label || "") },
      };
      (state.labelEvents[iid] = state.labelEvents[iid] || []).push(ev);
      persist();
      log("_e2e label event", iid, action, ev.label.name, "by", ev.user.username, "id", ev.id);
      return send(res, 201, ev);
    }
    // Flip an ISSUE's state — the harness stand-in for a human closing an issue on
    // the forge (PRD #98 M6/M8b). Mirrors the MR mutator below, and exists for the
    // same reason: uzi never closes an issue itself, it only ever READS the state,
    // so without this route `state` is write-once at creation and the whole
    // filed→closed→Done edge is unreachable from the harness.
    //
    // MEASURED before adding it: makeIssue stamps state:"opened" and NOTHING else in
    // this file assigns issue.state — the GitLab PUT /issues/{iid} handler applies
    // only add_labels/remove_labels by default, and the Forgejo lane has no issue PATCH
    // (both gain state writes only under FORGE_FAKE_ISSUE_CONTRACT=1). So this is a new capability, not a second way to do an existing one.
    //
    // LANE-NEUTRAL BY CONSTRUCTION: it mutates the shared state.issues store, and the
    // Forgejo lane serves the same objects through toForgejoIssue (which maps
    // state via forgejoIssueState). No lane gate is needed here or at the call site.
    //
    // updated_at is bumped because a REAL forge does it on a close — not because
    // anything in the harness needs it. Nothing here reads updated_after: GET /issues
    // returns Object.values(state.issues) wholesale, deliberately, so a reconcile pass
    // cannot evict the cache. That is a fidelity LIMIT of this fake and the phase
    // consuming this route says so at its own site.
    const issueState = method === "POST" && path.match(/^\/_e2e\/issues\/(\d+)\/state$/);
    if (issueState) {
      const body = await readBody(req);
      const want = String(body.state || "");
      if (!["opened", "closed"].includes(want)) {
        return send(res, 400, { message: `bad issue state ${JSON.stringify(want)}` });
      }
      const issue = state.issues[Number(issueState[1])];
      if (!issue) return send(res, 404, { message: "404 Not found (no such issue)" });
      issue.state = want;
      issue.updated_at = new Date().toISOString();
      persist();
      log("issue", issue.iid, "state ->", want);
      return send(res, 200, issue);
    }

    // Flip an MR's state — the harness stand-in for a reviewer closing, reopening,
    // or merging an MR (uzi itself only ever GETs the MR). E2E-only mutator,
    // matching the /_e2e/* introspection style.
    const mrState = method === "POST" && path.match(/^\/_e2e\/mrs\/(\d+)\/state$/);
    if (mrState) {
      const body = await readBody(req);
      const want = String(body.state || "");
      if (!["opened", "closed", "merged", "locked"].includes(want)) {
        return send(res, 400, { message: `bad state ${JSON.stringify(want)}` });
      }
      const mr = state.mrs.find((m) => m.iid === Number(mrState[1]));
      if (!mr) return send(res, 404, { message: "404 Not found (no such MR)" });
      mr.state = want;
      persist();
      log("MR", mr.iid, "state ->", want);
      return send(res, 200, syncHead(mr));
    }

    // Append an MR review discussion note (PRD #966 M6). The mr_rework detector
    // reads these via the discussions route (defined below). Body: {id, body, created_at,
    // author_id, system}. author_id DEFAULTS to 2 (NOT 1) because forge-fake's
    // /api/v4/user returns id 1 (the connection's bot id) and the review assessor
    // (workersvc.ReviewAssessor) drops notes whose author id == the bot id — a
    // bot-authored note is a silent no-fire — so the caller passes a reviewer id
    // explicitly and the default is safe. The assessor also asks the forge whether the
    // author may be trusted with the prompt (author eligibility, issue #2347): id 2 is a
    // GITLAB_USERS member, so GET /users/2 and GET .../members/all/2 answer as an eligible
    // project member; an author id outside GITLAB_USERS is withheld (permission_unknown).
    // E2E-only mutator.
    const mrDiscPost = method === "POST" && path.match(/^\/_e2e\/mrs\/(\d+)\/discussions$/);
    if (mrDiscPost) {
      const iid = Number(mrDiscPost[1]);
      const mr = state.mrs.find((m) => m.iid === iid);
      if (!mr) return send(res, 404, { message: "404 Not found (no such MR)" });
      const body = await readBody(req);
      const note = {
        id: Number.isFinite(body.id) ? Number(body.id) : state.nextNoteId++,
        body: body.body || "",
        created_at: body.created_at || new Date().toISOString(),
        author_id: Number.isFinite(body.author_id) ? Number(body.author_id) : 2,
        author_username: body.author_username || "reviewer",
        system: !!body.system,
      };
      (state.mrNotes[iid] = state.mrNotes[iid] || []).push(note);
      persist();
      log("MR discussion note", iid, "id", note.id, "author", note.author_id, JSON.stringify((note.body || "").slice(0, 48)));
      return send(res, 201, note);
    }

    // Set/flip a ref's pipeline — the harness stand-in for CI running (PRD #6).
    // Body: {ref, status, sha?, jobs?} where jobs is [{name, stage, status, trace}].
    // The id auto-increments (so a re-flip after a fix gets an id > the failure's,
    // which is what the verification "observed id > snapshot id" guard needs); pass
    // id explicitly to pin it. E2E-only mutator.
    if (method === "POST" && path === "/_e2e/pipelines") {
      const body = await readBody(req);
      const ref = String(body.ref || "");
      if (!ref) return send(res, 400, { message: "ref is required" });
      const id = Number.isFinite(body.id) ? body.id : state.nextPipelineId++;
      const jobs = (body.jobs || []).map((j) => ({
        id: state.nextJobId++,
        name: j.name || "job",
        stage: j.stage || "test",
        status: j.status || "failed",
        web_url: `${PROJECT.web_url}/-/jobs/${state.nextJobId}`,
        trace: j.trace || "",
      }));
      state.pipelines[ref] = {
        id,
        iid: id,
        project_id: PROJECT.id,
        ref,
        sha: body.sha || `sha-${id}`,
        status: String(body.status || "failed"),
        web_url: `${PROJECT.web_url}/-/pipelines/${id}`,
        created_at: new Date().toISOString(),
        updated_at: new Date().toISOString(),
        jobs,
      };
      persist();
      log("pipeline set", ref, "->", state.pipelines[ref].status, "#" + id);
      return send(res, 200, state.pipelines[ref]);
    }

    // Append a Forgejo Actions workflow run (PRD #65 M9). Unlike /_e2e/pipelines
    // (one pipeline per ref), this APPENDS, so 2+ runs can share a branch/sha — the
    // id-DESC ordering the driver's [0]-is-newest relies on. Body:
    // {branch?, sha?, status?, id?, jobs?:[{name,status,log}]}. A later append gets a
    // higher auto-id (so a post-fix run outranks the failure), which is what the
    // verification "observed id > snapshot id" guard needs.
    if (method === "POST" && path === "/_e2e/actions-runs") {
      const body = await readBody(req);
      const id = Number.isFinite(body.id) ? body.id : state.nextForgejoRunId++;
      const jobs = (body.jobs || []).map((j) => ({
        id: state.nextForgejoJobId++,
        name: j.name || "build",
        status: j.status || "failure",
        log: j.log ?? j.trace ?? "",
        html_url: `${PROJECT.web_url}/actions/runs/${id}`,
      }));
      const run = {
        id,
        head_branch: String(body.branch || ""),
        head_sha: String(body.sha || ""),
        status: String(body.status || "failure"),
        html_url: `${PROJECT.web_url}/actions/runs/${id}`,
        started_at: new Date().toISOString(),
        completed_at: new Date().toISOString(),
        jobs,
      };
      state.forgejoRuns.push(run);
      persist();
      log("actions run set", run.head_branch || run.head_sha, "->", run.status, "#" + id);
      return send(res, 201, { id, status: run.status });
    }

    // Append a GitHub Actions workflow run (PRD #238 M8). Like /_e2e/actions-runs
    // (Forgejo) this APPENDS, so 2+ runs can share a branch/sha — the id-DESC
    // ordering the driver's runs[0]-is-newest relies on. Body:
    // {branch?, sha?, status?, conclusion?, id?, jobs?:[{name,status,conclusion,log}]}.
    // Defaults model a COMPLETED FAILED run (status:"completed", conclusion:"failure")
    // so the CI-fix loop's IsFailed gate (D8) fires. A later append gets a higher
    // auto-id (a post-fix run outranks the failure), which the verification guard needs.
    if (method === "POST" && path === "/_e2e/github-actions-runs") {
      const body = await readBody(req);
      const id = Number.isFinite(body.id) ? body.id : state.nextGitHubRunId++;
      const jobs = (body.jobs || []).map((j) => ({
        id: state.nextGitHubJobId++,
        name: j.name || "build",
        status: j.status || "completed",
        conclusion: j.conclusion ?? "failure",
        log: j.log ?? j.trace ?? "",
        html_url: `${PROJECT.web_url}/actions/runs/${id}`,
      }));
      const run = {
        id,
        head_branch: String(body.branch || ""),
        head_sha: String(body.sha || ""),
        status: String(body.status || "completed"),
        conclusion: body.conclusion === undefined ? "failure" : body.conclusion,
        html_url: `${PROJECT.web_url}/actions/runs/${id}`,
        created_at: new Date().toISOString(),
        updated_at: new Date().toISOString(),
        jobs,
      };
      state.githubRuns.push(run);
      persist();
      log("github actions run set", run.head_branch || run.head_sha, "->", `${run.status}/${run.conclusion}`, "#" + id);
      return send(res, 201, { id, status: run.status, conclusion: run.conclusion });
    }

    // Set the version /api/v1/version reports (PRD #65 M9): the harness flips it
    // below 16.0.0 to prove the privilege sweep raises the version-downgrade
    // finding, then restores it. Body: {version}.
    if (method === "POST" && path === "/_e2e/forgejo-version") {
      const body = await readBody(req);
      state.forgejoVersion = String(body.version || "16.0.0+gitea-1.22.0");
      log("forgejo version ->", state.forgejoVersion);
      return send(res, 200, { version: state.forgejoVersion });
    }

    // --- Forgejo /api/v1 subset (PRD #65 M9) ----------------------------------
    // Selected by path prefix, over the SAME state as the GitLab table. The driver
    // hits this table when the connection's forge_type is 'forgejo'; the GitLab
    // lane never reaches it, so /api/v4 behaviour is byte-identical.
    if (path === "/api/v1/version") {
      // Default is a D4a-passing release; the harness can flip it below 16.0.0 to
      // exercise the version gate on the sweep (/_e2e/forgejo-version).
      return send(res, 200, { version: state.forgejoVersion });
    }
    if (method === "GET" && path === "/api/v1/user") {
      // GetMyUserInfo (VerifyToken + TokenInfo bot-identify). is_admin is emitted
      // (Forgejo has no omitempty) and false — a compliant non-admin bot.
      return send(res, 200, { id: 1, login: "uzi-bot", is_admin: false });
    }
    if (method === "GET" && path === "/api/v1/users/search") {
      // GetUserByID resolves the bot and recorded reviewer identities.
      const uid = url.searchParams.get("uid");
      const data = uid === "1" ? [{ id: 1, login: "uzi-bot" }]
        : uid === "2" ? [{ id: 2, login: "reviewer" }] : [];
      return send(res, 200, { data });
    }
    const fjTokens = path.match(/^\/api\/v1\/users\/([^/]+)\/tokens$/);
    if (method === "GET" && fjTokens) {
      // TokenInfo (hand-rolled). token_last_eight identifies the authenticating PAT;
      // read it straight off the Authorization header so it always matches whatever
      // PAT the harness uses (M4's fail-safe fires on 0 or >1 matches). No expiry /
      // active field (Forgejo has none) -> the driver sets Active=true, ExpiresAt=0.
      // Scopes are REORDERED vs mint order to exercise D6b's set-compare.
      const pat = authCredential(req, "token");
      const last8 = pat.length >= 8 ? pat.slice(-8) : pat;
      // Over-privileged iff the PAT itself signals it ("overpriv"), so the harness
      // can drive both the compliant seed PAT and a rejected over-privileged one
      // (the save-time scope block, D6b) against one fake — mirroring the GitLab
      // /personal_access_tokens/self behaviour. Forgejo collapses a full write:* set
      // to the single "all" token, which D6b rejects.
      const scopes = pat.includes("overpriv")
        ? ["all"]
        : ["write:issue", "write:repository", "read:user"];
      return send(res, 200, [{ id: 1, name: "uzi-bot", token_last_eight: last8, scopes }]);
    }
    const fjUser = path.match(/^\/api\/v1\/users\/([^/]+)$/);
    if (method === "GET" && fjUser && fjUser[1] !== "search") {
      // UserExists (human_username verify). The fake knows no human accounts, so
      // 404 -> the driver returns (false, nil) -> saved WITH a warning, never a hard
      // reject (the verified-or-warned path, mirroring the GitLab table's empty list).
      return send(res, 404, { message: "user does not exist" });
    }
    const fjRepoById = path.match(/^\/api\/v1\/repositories\/(\d+)$/);
    if (method === "GET" && fjRepoById) {
      // GetRepoByID (the driver resolves a numeric project id -> owner/repo slug).
      if (missingContractProject(fjRepoById[1])) return send(res, 404, { message: "The target couldn't be found." });
      const project = resolveProject(fjRepoById[1]);
      const [owner, ...rest] = project.path_with_namespace.split("/");
      return send(res, 200, {
        id: project.id,
        name: rest.join("/") || project.path_with_namespace,
        full_name: project.path_with_namespace,
        owner: { id: 1, login: owner },
        default_branch: project.default_branch,
        html_url: project.web_url,
        permissions: { admin: false, push: true, pull: true },
      });
    }
    if (method === "GET" && path === "/api/v1/user/repos") {
      // ListProjects. permissions.push=true so the driver's client-side push filter
      // keeps them (a read-only repo would be dropped).
      return send(
        res,
        200,
        PROJECTS.map((p) => ({
          id: p.id,
          name: p.path_with_namespace.split("/").slice(1).join("/"),
          full_name: p.path_with_namespace,
          html_url: p.web_url,
          default_branch: p.default_branch,
          permissions: { admin: false, push: true, pull: true },
        })),
      );
    }

    // Repo-scoped: /api/v1/repos/{owner}/{repo}/<rest>.
    const fjRepo = path.match(/^\/api\/v1\/repos\/([^/]+)\/([^/]+)(\/.*)?$/);
    if (fjRepo) {
      const project = resolveProject(`${fjRepo[1]}/${fjRepo[2]}`);
      const rest = fjRepo[3] || "";
      if (method === "GET" && (rest === "/teams" || rest === "/collaborators")) {
        if (!PROJECTS.some((p) => p.path_with_namespace === `${fjRepo[1]}/${fjRepo[2]}`)) return send(res, 404, { message: "Not Found" });
        return sendPage(req, res, url, rest === "/teams" ? [] : [{ id: 1, login: "uzi-bot" }, { id: 2, login: "reviewer" }], "limit", 50);
      }

      // Issues list. Emits real issues AND every MR as a pull_request issue, so the
      // driver's R4 filter (pull_request != null) is exercised: an MR must never
      // reach the board. The driver also asks type=issues; the client-side filter is
      // the guarantee, so returning both here is the honest stress.
      if (method === "GET" && rest === "/issues") {
        // Honours `labels` and `state` in FORGEJO's vocabulary (open, not opened).
        // The PR half is deliberately unfiltered by state: it exists to exercise the
        // driver's R4 pull_request filter, which must drop them whatever the query said.
        const labelsParam = url.searchParams.get("labels");
        const stateParam = url.searchParams.get("state");
        const issues = Object.values(state.issues)
          .filter((i) => issueMatchesLabels(i, labelsParam) && issueMatchesForgejoState(i, stateParam))
          .map(toForgejoIssue);
        const prs = state.mrs.map(mrToForgejoIssue);
        return send(res, 200, [...issues, ...prs]);
      }
      const fjIssueGet = rest.match(/^\/issues\/(\d+)$/);
      if (method === "GET" && fjIssueGet) {
        const issue = state.issues[Number(fjIssueGet[1])];
        return issue ? send(res, 200, toForgejoIssue(issue)) : send(res, 404, { message: "issue does not exist" });
      }
      if (ISSUE_CONTRACT && method === "PATCH" && fjIssueGet) {
        // EditIssue: body and state ("open"/"closed"), applied only under the contract flag.
        const issue = state.issues[Number(fjIssueGet[1])];
        if (!issue) return send(res, 404, { message: "issue does not exist" });
        const body = await readBody(req);
        if (typeof body.body === "string") issue.description = body.body;
        if (body.state === "open") issue.state = "opened";
        if (body.state === "closed") issue.state = "closed";
        issue.updated_at = new Date().toISOString();
        persist();
        return send(res, 201, toForgejoIssue(issue));
      }
      if (method === "POST" && rest === "/issues") {
        // CreateIssue: body {title, body, labels:[ids]}. Map ids -> names.
        const body = await readBody(req);
        const iid = state.nextIssueIid++;
        const labels = (Array.isArray(body.labels) ? body.labels : []).map((id) => flabelName(Number(id))).filter(Boolean);
        const issue = makeIssue({ iid, title: body.title || `issue ${iid}`, description: body.body, labels, project });
        state.issues[iid] = issue;
        persist();
        log("fj issue created", iid, JSON.stringify(issue.title));
        return send(res, 201, toForgejoIssue(issue));
      }
      // Issue labels: GET current [{id,name}]; PUT replaces the full set by ids
      // (ReplaceIssueLabels). The full-set replace with id<->name mapping is the
      // driver's D3 client-side computation landing here.
      const fjIssueLabels = rest.match(/^\/issues\/(\d+)\/labels$/);
      if (fjIssueLabels) {
        const issue = state.issues[Number(fjIssueLabels[1])];
        if (!issue) return send(res, 404, { message: "issue does not exist" });
        if (method === "GET") {
          return send(res, 200, (issue.labels || []).map((n) => ({ id: flabelId(n), name: n })));
        }
        if (method === "PUT") {
          const body = await readBody(req);
          const names = (Array.isArray(body.labels) ? body.labels : []).map((id) => flabelName(Number(id))).filter(Boolean);
          issue.labels = names;
          issue.updated_at = new Date().toISOString();
          persist();
          log("fj issue", issue.iid, "labels ->", JSON.stringify(issue.labels));
          return send(res, 200, names.map((n) => ({ id: flabelId(n), name: n })));
        }
      }
      // Issue comments (CreateIssueNote). Recorded in the shared notes list so the
      // harness reads them back via /_e2e/state exactly like the GitLab lane.
      const fjNotes = rest.match(/^\/issues\/(\d+)\/comments$/);
      if (method === "GET" && fjNotes) {
        if (!PROJECTS.some((p) => p.path_with_namespace === `${fjRepo[1]}/${fjRepo[2]}`)) return send(res, 404, { message: "Not Found" });
        return sendPage(req, res, url, issueComments(project, Number(fjNotes[1])), "limit", 50);
      }
      if (method === "POST" && fjNotes) {
        const body = await readBody(req);
        const iid = Number(fjNotes[1]);
        const note = { id: state.nextNoteId++, project_id: project.id, issue_iid: iid, body: body.body || "", created_at: new Date().toISOString(), author: { id: 1, username: "uzi-bot" } };
        state.notes.push(note);
        persist();
        log("fj note on issue", iid, JSON.stringify((body.body || "").slice(0, 72)));
        return send(res, 201, toIssueComment(note));
      }
      // Issue timeline (ListIssueLabelEvents). Translate the shared labelEvents into
      // Forgejo timeline entries: type "label", body "1"=add / ""=remove, and a
      // SINGLE-OBJECT label (the shape the driver hand-parses — the SDK's []*Label
      // cannot).
      const fjTimeline = rest.match(/^\/issues\/(\d+)\/timeline$/);
      if (method === "GET" && fjTimeline) {
        // Paged like the real endpoint, which sends no Link header: the driver reads
        // pages until an empty one.
        const evts = state.labelEvents[Number(fjTimeline[1])] || [];
        return sendPage(
          req,
          res,
          url,
          evts.map((e) => ({
            id: e.id,
            type: "label",
            body: e.action === "remove" ? "" : "1",
            user: { id: e.user?.id ?? 2, login: e.user?.username || "" },
            label: { id: flabelId(e.label?.name || ""), name: e.label?.name || "" },
            created_at: e.created_at,
          })),
          "limit",
          50,
          false,
        );
      }
      // Repo label catalog (ListRepoLabels / EnsureLabels). GET returns every known
      // label; POST mints one. The driver resolves label names -> ids here.
      if (rest === "/labels") {
        if (method === "GET") {
          return send(res, 200, Object.keys(state.forgejoLabelIds).map((n) => ({ id: state.forgejoLabelIds[n], name: n, color: "cccccc" })));
        }
        if (method === "POST") {
          const body = await readBody(req);
          const name = String(body.name || "label");
          return send(res, 201, { id: flabelId(name), name, color: (body.color || "#cccccc").replace(/^#/, "") });
        }
      }
      // Branch protection (DefaultBranchProtection, D6). Reader-gated and computed
      // for the caller: compliant fixture = protected, bot cannot push or merge.
      const fjBranch = rest.match(/^\/branches\/(.+)$/);
      if (method === "GET" && fjBranch) {
        const branch = decodeURIComponent(fjBranch[1]);
        const head = bareHeadSha(project.id, branch);
        if (!head) return send(res, 404, { message: "Branch not found" });
        return send(res, 200, {
          name: branch,
          commit: { id: head },
          protected: true,
          user_can_push: false,
          user_can_merge: false,
          effective_branch_protection_name: "",
        });
      }
      const fjRef = rest.match(/^\/git\/refs\/(.+)$/);
      if (method === "GET" && fjRef) {
        const ref = bareRefObject(project.id, `refs/${decodeURIComponent(fjRef[1])}`);
        return ref ? send(res, 200, ref) : send(res, 404, { message: "Ref not found" });
      }
      const fjCompare = rest.match(/^\/compare\/([^.]+)\.\.\.([^.]+)$/);
      if (method === "GET" && fjCompare) {
        // Real Forgejo answers an unavailable merge base with an empty 200.
        // This fake uses 404; the driver treats both as inconclusive, never proof.
        const result = bareComparison(project.id, fjCompare[1], fjCompare[2]);
        return result ? send(res, 200, result) : send(res, 404, { message: "Comparison unavailable" });
      }
      // The admin-gated route the driver must NEVER call (a write bot 403s it). If it
      // ever does, fail loudly rather than pretending it works.
      if (rest.match(/^\/branch_protections\//)) {
        return send(res, 403, { message: "must be repo admin" });
      }
      // Collaborator permission (ProjectRole, D7). The bot is a write collaborator ->
      // RoleWrite, member=true (compliant, no finding).
      const fjPerm = rest.match(/^\/collaborators\/([^/]+)\/permission$/);
      if (method === "GET" && fjPerm) {
        const user = fjPerm[1] === "reviewer" ? { id: 2, login: "reviewer" } : { id: 1, login: "uzi-bot" };
        return send(res, 200, { permission: "write", role_name: "Write", user });
      }

      // Pull requests.
      if (method === "POST" && rest === "/pulls") {
        // CreatePullRequest (the worker opens the PR). 409 on an existing OPEN PR for
        // the same head, so a resumed finish reuses it (matches Forgejo's
        // ErrPullRequestAlreadyExists). head/base are branch names.
        const body = await readBody(req);
        const fault = takeFault("create-mr");
        if (fault) {
          log("fj PR create fault", fault);
          return send(res, fault, { message: `injected fault ${fault}` });
        }
        const dup = state.mrs.find((m) => m.source_branch === body.head && m.target_branch === body.base && m.state === "opened");
        if (dup) {
          log("fj PR create 409 (open PR exists)", dup.iid, body.head);
          return send(res, 409, { message: `pull request already exists for these targets: ${dup.iid}` });
        }
        const iid = state.nextMrIid++;
        const mr = {
          id: 5000 + iid,
          iid,
          project_id: project.id,
          source_branch: body.head,
          target_branch: body.base,
          head_sha: mrHeadSha(body.head),
          title: body.title,
          description: body.body,
          state: "opened",
          web_url: `${project.web_url}/-/merge_requests/${iid}`,
        };
        state.mrs.push(mr);
        persist();
        log("fj PR created", iid, mr.source_branch, "->", mr.target_branch);
        return send(res, 201, toForgejoPR(mr));
      }
      const fjPrByBaseHead = rest.match(/^\/pulls\/([^/]+)\/([^/]+)$/);
      if (method === "GET" && fjPrByBaseHead && !/^\d+$/.test(fjPrByBaseHead[1])) {
        // GetPullRequestByBaseHead (the worker's 409-resume fetch). base/head are
        // branch names. Tolerates finding no open PR (Forgejo's 409 also covers other
        // conflicts) with a 404.
        const base = decodeURIComponent(fjPrByBaseHead[1]);
        const head = decodeURIComponent(fjPrByBaseHead[2]);
        const mr = state.mrs.find((m) => m.source_branch === head && m.target_branch === base && m.state === "opened");
        return mr ? send(res, 200, toForgejoPR(mr)) : send(res, 404, { message: "pull request does not exist" });
      }
      // GetMergeRequestSummary reads reviews even when this fixture has none.
      const fjPrReviews = rest.match(/^\/pulls\/(\d+)\/reviews$/);
      if (method === "GET" && fjPrReviews) {
        const mr = state.mrs.find((m) => m.project_id === project.id && m.iid === Number(fjPrReviews[1]));
        if (!mr) return send(res, 404, { message: "pull request does not exist" });
        // Released Forgejo paginates reviews and sets X-Total-Count but never sends
        // a Link header; the driver's review loop ends on the count, so the fake
        // must emit the count and no Link.
        const items = [];
        res.setHeader("X-Total-Count", String(items.length));
        return sendPage(req, res, url, items, "limit", 50, false);
      }
      const fjPrGet = rest.match(/^\/pulls\/(\d+)$/);
      if (method === "GET" && fjPrGet) {
        // GetMergeRequest / LatestMRPipeline head resolution.
        const mr = state.mrs.find((m) => m.iid === Number(fjPrGet[1]));
        return mr ? send(res, 200, toForgejoPR(mr)) : send(res, 404, { message: "pull request does not exist" });
      }
      if (method === "PATCH" && fjPrGet) {
        // EditPullRequest — the completion interlock's description reconcile (PATCH {body}).
        const mr = state.mrs.find((m) => m.iid === Number(fjPrGet[1]));
        if (!mr) return send(res, 404, { message: "pull request does not exist" });
        const body = await readBody(req);
        if (typeof body.body === "string") mr.description = body.body;
        persist();
        log("fj PR updated", mr.iid);
        return send(res, 200, toForgejoPR(mr));
      }
      const fjPrMerge = rest.match(/^\/pulls\/(\d+)\/merge$/);
      if (method === "POST" && fjPrMerge) {
        const mr = state.mrs.find((m) => m.iid === Number(fjPrMerge[1]));
        if (!mr) return send(res, 404, { message: "pull request does not exist" });
        mr.state = "merged";
        persist();
        log("fj PR merged", mr.iid);
        return send(res, 200, {});
      }

      // Actions (CI-fix loop, canned — Variant A). Runs come back id-DESC.
      if (method === "GET" && rest === "/actions/runs") {
        const limit = Number(url.searchParams.get("limit")) || 0;
        return send(res, 200, forgejoRunSummary({
          branch: url.searchParams.get("branch") || "",
          headSha: url.searchParams.get("head_sha") || "",
          limit,
        }));
      }
      const fjRunJobs = rest.match(/^\/actions\/runs\/(\d+)\/jobs$/);
      if (method === "GET" && fjRunJobs) {
        const run = state.forgejoRuns.find((r) => r.id === Number(fjRunJobs[1]));
        const jobs = run ? run.jobs : [];
        return send(res, 200, {
          total_count: jobs.length,
          jobs: jobs.map((j) => ({ id: j.id, run_id: run.id, name: j.name, status: j.status, html_url: j.html_url })),
        });
      }
      const fjJobLogs = rest.match(/^\/actions\/jobs\/(\d+)\/logs$/);
      if (method === "GET" && fjJobLogs) {
        const job = state.forgejoRuns.flatMap((r) => r.jobs || []).find((j) => j.id === Number(fjJobLogs[1]));
        res.writeHead(200, { "Content-Type": "text/plain" });
        return res.end(job ? job.log : "");
      }
    }

    // --- GitHub /api/v3 subset (PRD #238 M8) ----------------------------------
    // Selected by path prefix, over the SAME state as the GitLab/Forgejo tables.
    // go-github's WithEnterpriseURLs mounts the API under /api/v3 (github.go's
    // newGitHub), so the whole table lives there; we strip the prefix once and
    // dispatch on the remainder. The api's github driver hits this when the
    // connection's forge_type is 'github'; the GitLab lane never reaches it, so
    // /api/v4 behaviour is byte-identical.
    if (path === "/api/v3" || path.startsWith("/api/v3/")) {
      const g = path.replace(/^\/api\/v3/, "") || "/";

      // GetMyUserInfo (VerifyToken) AND TokenInfo (header introspection, D7). The
      // X-OAuth-Scopes header is ALWAYS set so TokenInfo's hand-rolled parse works;
      // the compliant seed PAT grants exactly {repo} (least-privilege). A PAT whose
      // value signals over-privilege ("overpriv"/"workflow") widens the set so a
      // future connect-gate test can drive a rejection, mirroring /api/v4's pattern.
      // NO fine-grained (github_pat_) prefix and a real X-OAuth-Scopes header, so the
      // driver treats the token as an introspectable classic PAT.
      if (method === "GET" && g === "/user") {
        const tok = authCredential(req, "Bearer");
        const scopes = /overpriv|workflow/.test(tok) ? "repo, workflow" : "repo";
        res.writeHead(200, { "Content-Type": "application/json", "X-OAuth-Scopes": scopes });
        return res.end(JSON.stringify({ id: 1, login: "uzi-bot", site_admin: false }));
      }
      if (method === "GET" && g === "/user/1") {
        return send(res, 200, { id: 1, login: "uzi-bot" });
      }
      if (method === "GET" && g === "/user/2") {
        return send(res, 200, { id: 2, login: "reviewer" });
      }
      // UserExists (human_username verify). No human accounts are known, so 404 ->
      // the driver returns (false, nil) -> saved WITH a warning, never a hard reject
      // (the verified-or-warned path, mirroring the other tables' empty/absent user).
      const ghUser = g.match(/^\/users\/([^/]+)$/);
      if (method === "GET" && ghUser) {
        return send(res, 404, { message: "Not Found" });
      }
      // ListProjects. permissions.push=true so the driver's client-side push filter
      // keeps them (a read-only repo would be dropped).
      if (method === "GET" && g === "/user/repos") {
        return send(
          res,
          200,
          PROJECTS.map((p) => ({
            id: p.id,
            name: p.path_with_namespace.split("/").slice(1).join("/"),
            full_name: p.path_with_namespace,
            html_url: p.web_url,
            default_branch: p.default_branch,
            permissions: { admin: false, push: true, pull: true },
          })),
        );
      }
      // GetByID (repoSlugFor resolves a numeric project id -> owner/repo; ProjectRole
      // reads permissions COMPUTED FOR THE BOT). push=true, admin=false -> RoleWrite,
      // member=true (compliant, least-privilege).
      const ghRepoById = g.match(/^\/repositories\/(\d+)$/);
      if (method === "GET" && ghRepoById) {
        if (missingContractProject(ghRepoById[1])) return send(res, 404, { message: "Not Found" });
        const project = resolveProject(ghRepoById[1]);
        const [owner, ...rest] = project.path_with_namespace.split("/");
        return send(res, 200, {
          id: project.id,
          name: rest.join("/") || project.path_with_namespace,
          full_name: project.path_with_namespace,
          owner: { id: 1, login: owner },
          default_branch: project.default_branch,
          html_url: project.web_url,
          permissions: { admin: false, push: true, pull: true },
        });
      }

      // Repo-scoped: /repos/{owner}/{repo}/<rest>.
      const ghRepo = g.match(/^\/repos\/([^/]+)\/([^/]+)(\/.*)?$/);
      if (ghRepo) {
        const project = resolveProject(`${ghRepo[1]}/${ghRepo[2]}`);
        const rest = ghRepo[3] || "";
        if (method === "GET" && rest === "/collaborators") {
          if (!PROJECTS.some((p) => p.path_with_namespace === `${ghRepo[1]}/${ghRepo[2]}`)) return send(res, 404, { message: "Not Found" });
          return sendPage(req, res, url, [{
            id: 1, login: "uzi-bot",
            permissions: { pull: true, triage: false, push: true, maintain: false, admin: false },
          }, {
            id: 2, login: "reviewer",
            permissions: { pull: true, triage: false, push: true, maintain: false, admin: false },
          }], "per_page", 100);
        }

        // Issues list. Emits real issues AND every MR as a pull_request issue, so the
        // driver's R4 filter (PullRequestLinks != nil) is exercised: an MR must never
        // reach the board. Honours `labels` (AND) and `state` in GITHUB's vocabulary
        // (open/closed/all); the PR half is deliberately unfiltered by state — it
        // exists to exercise R4, which must drop them whatever the query said.
        if (method === "GET" && rest === "/issues") {
          const labelsParam = url.searchParams.get("labels");
          const stateParam = url.searchParams.get("state");
          const issues = Object.values(state.issues)
            .filter((i) => issueMatchesLabels(i, labelsParam) && issueMatchesGitHubState(i, stateParam))
            .map(toGitHubIssue);
          const prs = state.mrs.map(mrToGitHubIssue);
          return send(res, 200, [...issues, ...prs]);
        }
        const ghIssueGet = rest.match(/^\/issues\/(\d+)$/);
        if (method === "GET" && ghIssueGet) {
          const issue = state.issues[Number(ghIssueGet[1])];
          return issue ? send(res, 200, toGitHubIssue(issue)) : send(res, 404, { message: "Not Found" });
        }
        if (method === "POST" && rest === "/issues") {
          // CreateIssue: body {title, body, labels:[names]}. GitHub keys labels by
          // NAME (no id resolution, unlike Forgejo).
          const body = await readBody(req);
          const iid = state.nextIssueIid++;
          const labels = Array.isArray(body.labels) ? body.labels.map(String) : [];
          const issue = makeIssue({ iid, title: body.title || `issue ${iid}`, description: body.body, labels, project });
          state.issues[iid] = issue;
          persist();
          log("gh issue created", iid, JSON.stringify(issue.title));
          return send(res, 201, toGitHubIssue(issue));
        }
        if (method === "PATCH" && ghIssueGet) {
          // UpdateIssueDescription (PRD #72 M5). go-github sends body ALONE; apply it.
          const issue = state.issues[Number(ghIssueGet[1])];
          if (!issue) return send(res, 404, { message: "Not Found" });
          const body = await readBody(req);
          if (typeof body.body === "string") issue.description = body.body;
          if (ISSUE_CONTRACT && body.state === "open") issue.state = "opened";
          if (ISSUE_CONTRACT && body.state === "closed") issue.state = "closed";
          issue.updated_at = new Date().toISOString();
          persist();
          log("gh issue", issue.iid, "description updated");
          return send(res, 200, toGitHubIssue(issue));
        }
        // ReplaceLabelsForIssue (UpdateIssueLabels): PUT the full label set by NAME.
        const ghIssueLabels = rest.match(/^\/issues\/(\d+)\/labels$/);
        if (method === "PUT" && ghIssueLabels) {
          const issue = state.issues[Number(ghIssueLabels[1])];
          if (!issue) return send(res, 404, { message: "Not Found" });
          const body = await readBody(req);
          // go-github sends {"labels":[names]} (the SDK wraps the []string).
          const names = Array.isArray(body.labels) ? body.labels.map(String) : normLabels(body);
          issue.labels = names;
          issue.updated_at = new Date().toISOString();
          persist();
          log("gh issue", issue.iid, "labels ->", JSON.stringify(issue.labels));
          return send(res, 200, names.map((n) => ({ id: 1000 + issue.iid, name: n, color: "ededed" })));
        }
        if (ISSUE_CONTRACT && ghIssueLabels && method === "POST") {
          // AddLabelsToIssue: a bare JSON array of names; add, deduplicated.
          const issue = state.issues[Number(ghIssueLabels[1])];
          if (!issue) return send(res, 404, { message: "Not Found" });
          const body = await readBody(req);
          const names = Array.isArray(body) ? body.map(String) : normLabels(body.labels);
          const next = [...(issue.labels || [])];
          for (const n of names) if (!next.includes(n)) next.push(n);
          issue.labels = next;
          issue.updated_at = new Date().toISOString();
          persist();
          return send(res, 200, next.map((n) => ({ id: 1000 + issue.iid, name: n, color: "ededed" })));
        }
        const ghIssueLabel = ISSUE_CONTRACT && method === "DELETE" && rest.match(/^\/issues\/(\d+)\/labels\/(.+)$/);
        if (ghIssueLabel) {
          // RemoveLabelForIssue: remove one label by name, answer the remaining set.
          const issue = state.issues[Number(ghIssueLabel[1])];
          if (!issue) return send(res, 404, { message: "Not Found" });
          const name = decodeURIComponent(ghIssueLabel[2]);
          issue.labels = (issue.labels || []).filter((l) => l !== name);
          issue.updated_at = new Date().toISOString();
          persist();
          return send(res, 200, issue.labels.map((n) => ({ id: 1000 + issue.iid, name: n, color: "ededed" })));
        }
        // Issue comments (CreateIssueNote). Recorded in the shared notes list so the
        // harness reads them back via /_e2e/state exactly like the other lanes.
        const ghComments = rest.match(/^\/issues\/(\d+)\/comments$/);
        if (method === "GET" && ghComments) {
          if (!PROJECTS.some((p) => p.path_with_namespace === `${ghRepo[1]}/${ghRepo[2]}`)) return send(res, 404, { message: "Not Found" });
          return sendPage(req, res, url, issueComments(project, Number(ghComments[1])), "per_page", 100);
        }
        if (method === "POST" && ghComments) {
          const body = await readBody(req);
          const iid = Number(ghComments[1]);
          const note = { id: state.nextNoteId++, project_id: project.id, issue_iid: iid, body: body.body || "", created_at: new Date().toISOString(), author: { id: 1, username: "uzi-bot" } };
          state.notes.push(note);
          persist();
          log("gh note on issue", iid, JSON.stringify((body.body || "").slice(0, 72)));
          return send(res, 201, toIssueComment(note));
        }
        // Issue events (ListIssueLabelEvents). Translate the shared labelEvents into
        // GitHub IssueEvent shape: event "labeled"/"unlabeled", actor.login, label.name.
        const ghEvents = rest.match(/^\/issues\/(\d+)\/events$/);
        if (method === "GET" && ghEvents) {
          const evts = state.labelEvents[Number(ghEvents[1])] || [];
          return send(
            res,
            200,
            evts.map((e) => ({
              id: e.id,
              event: e.action === "remove" ? "unlabeled" : "labeled",
              actor: { id: e.user?.id ?? 2, login: e.user?.username || "" },
              label: { name: e.label?.name || "" },
              created_at: e.created_at,
            })),
          );
        }
        // Repo label catalog (ListLabels / EnsureLabels). GET lists; POST mints one.
        if (rest === "/labels") {
          if (method === "GET") {
            // Defensive: the harness critical path does not depend on a pre-seeded
            // catalog (CreateIssue auto-creates a referenced label on GitHub).
            if (ISSUE_CONTRACT) return send(res, 200, Object.values(labelCatalog));
            return send(res, 200, []);
          }
          if (method === "POST") {
            const body = await readBody(req);
            if (ISSUE_CONTRACT) {
              const color = (body.color || "ededed").replace(/^#/, "");
              return send(res, 201, catalogLabel(String(body.name || "label"), color));
            }
            return send(res, 201, { id: 1, name: body.name || "label", color: (body.color || "ededed").replace(/^#/, "") });
          }
        }
        // Branch (DefaultBranchProtection, D6): `protected` is reader-gated and true
        // for the compliant fixture.
        const ghBranch = rest.match(/^\/branches\/([^/]+)$/);
        if (method === "GET" && ghBranch) {
          const branch = decodeURIComponent(ghBranch[1]);
          const head = bareHeadSha(project.id, branch);
          return head ? send(res, 200, { name: branch, protected: true, commit: { sha: head } })
            : send(res, 404, { message: "Branch not found" });
        }
        const ghRef = rest.match(/^\/git\/ref\/(.+)$/);
        if (method === "GET" && ghRef) {
          const ref = bareRefObject(project.id, `refs/${decodeURIComponent(ghRef[1])}`);
          return ref ? send(res, 200, ref) : send(res, 404, { message: "Ref not found" });
        }
        const ghCompare = rest.match(/^\/compare\/([^.]+)\.\.\.([^.]+)$/);
        if (method === "GET" && ghCompare) {
          const result = bareComparison(project.id, ghCompare[1], ghCompare[2]);
          return result ? send(res, 200, result) : send(res, 404, { message: "Comparison unavailable" });
        }
        // Branch rulesets (ListRulesForBranch, reader-gated). A readable, enforced
        // pull_request rule covers the branch -> the driver reports Can*=false,
        // ProtectionUnverified=false (authoritatively protected: the bot cannot push
        // or merge to main). Shape mirrors github_test.go's branchRoutes fixture.
        const ghRules = rest.match(/^\/rules\/branches\/([^/]+)$/);
        if (method === "GET" && ghRules) {
          return send(res, 200, [{ type: "pull_request", parameters: { required_approving_review_count: 1 } }]);
        }
        // The admin-gated route the driver must NEVER call (a write bot 403s it). If it
        // ever does, fail loudly rather than pretending it works.
        if (rest.match(/^\/branches\/[^/]+\/protection$/)) {
          return send(res, 403, { message: "Must have admin rights to Branches" });
        }

        // Pull requests.
        if (method === "POST" && rest === "/pulls") {
          // CreatePullRequest (the worker opens the PR — its GitHubClient derives
          // <host>/api/v3 for a non-github.com host, which lands here, covered by
          // test:forge-fake-contract; also driven directly by the harness smoke). 422 on an existing OPEN PR for the same
          // head/base — GitHub's generic-validation status, which the worker's
          // driver-declared duplicate set {409,422} catches (R6).
          const body = await readBody(req);
          const fault = takeFault("create-mr");
          if (fault) {
            log("gh PR create fault", fault);
            return send(res, fault, { message: `injected fault ${fault}` });
          }
          const dup = state.mrs.find((m) => m.source_branch === body.head && m.target_branch === body.base && m.state === "opened");
          if (dup) {
            log("gh PR create 422 (open PR exists)", dup.iid, body.head);
            return send(res, 422, { message: `A pull request already exists for ${ghRepo[1]}:${body.head}.` });
          }
          const iid = state.nextMrIid++;
          const mr = {
            id: 5000 + iid,
            iid,
            project_id: project.id,
            source_branch: body.head,
            target_branch: body.base,
            head_sha: mrHeadSha(body.head),
            title: body.title,
            description: body.body,
            state: "opened",
            web_url: `${project.web_url}/-/merge_requests/${iid}`,
          };
          state.mrs.push(mr);
          persist();
          log("gh PR created", iid, mr.source_branch, "->", mr.target_branch);
          return send(res, 201, toGitHubPR(mr));
        }
        if (method === "GET" && rest === "/pulls") {
          // List open PRs filtered by head (`owner:branch`) and base — the worker's
          // 422-resume fetch (findOpenMr). Returns an array; the worker takes [0].
          const headParam = url.searchParams.get("head") || "";
          const baseParam = url.searchParams.get("base") || "";
          const headBranch = headParam.includes(":") ? headParam.split(":").slice(1).join(":") : headParam;
          const list = state.mrs.filter(
            (m) => m.state === "opened" && (headBranch ? m.source_branch === headBranch : true) && (baseParam ? m.target_branch === baseParam : true),
          );
          return send(res, 200, list.map(toGitHubPR));
        }
        // GetMergeRequestSummary always asks for this PR's review stream.
        const ghPrReviews = rest.match(/^\/pulls\/(\d+)\/reviews$/);
        if (method === "GET" && ghPrReviews) {
          const mr = state.mrs.find((m) => m.project_id === project.id && m.iid === Number(ghPrReviews[1]));
          return mr ? sendPage(req, res, url, [], "per_page", 100) : send(res, 404, { message: "Not Found" });
        }
        const ghPrGet = rest.match(/^\/pulls\/(\d+)$/);
        if (method === "GET" && ghPrGet) {
          // GetMergeRequest / LatestMRPipeline head resolution.
          const mr = state.mrs.find((m) => m.iid === Number(ghPrGet[1]));
          return mr ? send(res, 200, toGitHubPR(mr)) : send(res, 404, { message: "Not Found" });
        }
        if (method === "PATCH" && ghPrGet) {
          // Update a pull request — the completion interlock's description reconcile (PATCH {body}).
          const mr = state.mrs.find((m) => m.iid === Number(ghPrGet[1]));
          if (!mr) return send(res, 404, { message: "Not Found" });
          const body = await readBody(req);
          if (typeof body.body === "string") mr.description = body.body;
          persist();
          log("gh PR updated", mr.iid);
          return send(res, 200, toGitHubPR(mr));
        }

        // Actions (CI-fix loop + pipeline badge). Runs come back id-DESC with the two
        // fields status+conclusion (D8). ListRepositoryWorkflowRuns honours branch,
        // head_sha, and per_page.
        if (method === "GET" && rest === "/actions/runs") {
          const perPage = Number(url.searchParams.get("per_page")) || 0;
          return send(res, 200, githubRunSummary({
            branch: url.searchParams.get("branch") || "",
            headSha: url.searchParams.get("head_sha") || "",
            perPage,
          }));
        }
        const ghRunJobs = rest.match(/^\/actions\/runs\/(\d+)\/jobs$/);
        if (method === "GET" && ghRunJobs) {
          const run = state.githubRuns.find((r) => r.id === Number(ghRunJobs[1]));
          const jobs = run ? run.jobs : [];
          return send(res, 200, {
            total_count: jobs.length,
            jobs: jobs.map((j) => ({ id: j.id, name: j.name, status: j.status, conclusion: j.conclusion, html_url: j.html_url })),
          });
        }
        // Job logs (JobLogTail, D5/H5): a 302 to a text/plain blob the FAKE serves
        // itself (the ...\/blob path below). The Location host is forge-fake.e2e (same
        // host) — in-network the api driver's second-hop SSRF guard rejects that
        // private address, which is CORRECT and unit-tested separately; the snapshot
        // swallows the miss (ci_fix.go logs a warning, tail=""). The 302→text/plain
        // SHAPE is what this lane proves, asserted by a direct harness fetch.
        const ghJobLogs = rest.match(/^\/actions\/jobs\/(\d+)\/logs$/);
        if (method === "GET" && ghJobLogs) {
          const loc = `${BASE}/api/v3/repos/${ghRepo[1]}/${ghRepo[2]}/actions/jobs/${ghJobLogs[1]}/logs/blob`;
          res.writeHead(302, { Location: loc });
          return res.end();
        }
        const ghJobLogBlob = rest.match(/^\/actions\/jobs\/(\d+)\/logs\/blob$/);
        if (method === "GET" && ghJobLogBlob) {
          const job = state.githubRuns.flatMap((r) => r.jobs || []).find((j) => j.id === Number(ghJobLogBlob[1]));
          res.writeHead(200, { "Content-Type": "text/plain" });
          return res.end(job ? job.log : "");
        }
      }

      log("unhandled /api/v3", method, path);
      return send(res, 404, { message: "Not Found (forge-fake /api/v3)" });
    }

    // --- GitLab v4 subset -----------------------------------------------------
    // Token verify (api seed + connect): CurrentUser. is_admin is omitted (a
    // compliant, non-admin bot) — GitLab only returns it for an admin caller.
    if (method === "GET" && path === "/api/v4/user") {
      return send(res, 200, { id: 1, username: "uzi-bot", name: "uzi bot" });
    }

    // User lookup (human_username verified-or-warned save, PRD #19 M3): GitLab's
    // ?username= exact filter. The fake knows no human accounts, so it always
    // returns empty — every self-declared username saves WITH a warning (never a
    // hard reject), which is exactly the verified-or-warned path under test.
    if (method === "GET" && path === "/api/v4/users") {
      return send(res, 200, []);
    }

    // User by id (issue #2347): the GitLab driver's RepositoryAuthorEligibility
    // (forge/gitlab_author.go) first resolves the comment author with GET /users/:id and
    // requires id, username and state. Only the accounts in GITLAB_USERS exist; any other
    // id is a 404, which the driver degrades to permission_unknown (the comment is withheld).
    const userById = method === "GET" && path.match(/^\/api\/v4\/users\/(\d+)$/);
    if (userById) {
      const u = GITLAB_USERS[Number(userById[1])];
      if (!u) return send(res, 404, { message: "404 User Not Found" });
      return send(res, 200, { id: Number(userById[1]), username: u.username, name: u.name, state: "active" });
    }

    // Token introspection (PRD #5 privilege check). Over-privileged iff the PAT
    // itself signals it (contains "overpriv"), so the harness can drive both the
    // compliant seed PAT and a rejected over-privileged one against one fake.
    if (method === "GET" && path === "/api/v4/personal_access_tokens/self") {
      const tok = req.headers["private-token"] || "";
      const scopes = tok.includes("overpriv") ? ["api", "sudo"] : ["api"];
      return send(res, 200, { id: 1, name: "uzi-bot", revoked: false, active: true, scopes, expires_at: null });
    }

    // Project listing (api seed / repo discovery). Returns every served project so
    // the seed upserts a repo row per project (only the requested ones are enabled).
    if (method === "GET" && path === "/api/v4/projects") {
      return send(res, 200, PROJECTS);
    }

    // Everything below is scoped to a project: /api/v4/projects/:id/<rest>. :id is
    // numeric (api client-go) or a url-encoded path (worker MR). resolveProject()
    // maps it to a served project (falling back to the first), so issue/MR
    // attribution is per-project when a second project is served and identical to
    // the single-project behavior otherwise.
    const proj = path.match(/^\/api\/v4\/projects\/([^/]+)(\/.*)?$/);
    if (proj) {
      if (missingContractProject(proj[1])) return send(res, 404, { message: "404 Project Not Found" });
      const project = resolveProject(proj[1]);
      const rest = proj[2] || "";

      // Stable-ID evidence cannot use the legacy issue/MR fallback to project 1.
      if (method === "GET" && rest === "") {
        const selected = PROJECTS.find((p) => String(p.id) === proj[1]);
        if (!selected) return send(res, 404, { message: "404 Project Not Found" });
        const parts = selected.path_with_namespace.split("/");
        return send(res, 200, {
          ...selected,
          path: parts.pop(),
          namespace: { full_path: parts.join("/") },
        });
      }

      // Custody publication/settlement proofs must read the same bare the worker
      // pushes to, including checkpoint refs and ancestry, rather than synthetic heads.
      const branchGet = rest.match(/^\/repository\/branches\/([^/]+)$/);
      if (method === "GET" && branchGet) {
        const branch = decodeURIComponent(branchGet[1]);
        const head = bareHeadSha(project.id, branch);
        return head ? send(res, 200, { name: branch, commit: { id: head } })
          : send(res, 404, { message: "404 Branch Not Found" });
      }
      const commitGet = rest.match(/^\/repository\/commits\/([^/]+)$/);
      if (method === "GET" && commitGet) {
        const head = bareRefSha(project.id, decodeURIComponent(commitGet[1]));
        return head ? send(res, 200, { id: head }) : send(res, 404, { message: "404 Commit Not Found" });
      }
      if (method === "GET" && rest === "/repository/merge_base") {
        const refs = url.searchParams.getAll("refs[]");
        if (refs.length !== 2 || refs.some((ref) => !/^[0-9a-f]{40}$/.test(ref)))
          return send(res, 400, { message: "two commit SHAs required" });
        const base = bareMergeBase(project.id, refs);
        return base ? send(res, 200, { id: base }) : send(res, 404, { message: "404 Merge Base Not Found" });
      }

      // Issues.
      const issueGet = rest.match(/^\/issues\/(\d+)$/);
      if (method === "GET" && issueGet) {
        const issue = state.issues[Number(issueGet[1])];
        return issue ? send(res, 200, issue) : send(res, 404, { message: "404 Not found" });
      }
      if (method === "PUT" && issueGet) {
        // UpdateIssue (label moves). Apply add_labels/remove_labels FAITHFULLY so a
        // poller reconcile (GET /issues) reflects the move: both the run-lifecycle
        // automation and the MR-close watcher (PRD #24) move cards forge-first, and
        // the column must survive the next re-sync instead of snapping back.
        const issue = state.issues[Number(issueGet[1])];
        if (!issue) return send(res, 404, { message: "404 Not found" });
        const body = await readBody(req);
        const remove = new Set(normLabels(body.remove_labels));
        const next = (issue.labels || []).filter((l) => !remove.has(l));
        for (const l of normLabels(body.add_labels)) if (!next.includes(l)) next.push(l);
        issue.labels = next;
        if (ISSUE_CONTRACT) {
          if (body.state_event === "close") issue.state = "closed";
          if (body.state_event === "reopen") issue.state = "opened";
          if (typeof body.description === "string") issue.description = body.description;
        }
        issue.updated_at = new Date().toISOString();
        persist();
        log("issue", issue.iid, "labels ->", JSON.stringify(issue.labels));
        return send(res, 200, issue);
      }
      // Resource label events (autopilot detector: who added the autopilot label,
      // and which application). Oldest-first with rising ids (see state.labelEvents).
      const labelEvents = rest.match(/^\/issues\/(\d+)\/resource_label_events$/);
      if (method === "GET" && labelEvents) {
        return send(res, 200, state.labelEvents[Number(labelEvents[1])] || []);
      }

      // Issue notes: GET supplies the input-assessment thread; POST records the
      // bot's pre-run / terminal comments (also inspected via /_e2e/state).
      const notesRoute = rest.match(/^\/issues\/(\d+)\/notes$/);
      if (method === "GET" && notesRoute) {
        const iid = Number(notesRoute[1]);
        const notes = state.notes.filter((n) => n.project_id === project.id && n.issue_iid === iid)
          .sort((a, b) => a.created_at.localeCompare(b.created_at) || a.id - b.id);
        if (url.searchParams.get("sort") !== "asc") notes.reverse();
        const page = Math.max(1, Number(url.searchParams.get("page")) || 1);
        const perPage = Math.max(1, Number(url.searchParams.get("per_page")) || 20);
        const totalPages = Math.max(1, Math.ceil(notes.length / perPage));
        res.setHeader("X-Page", String(page));
        res.setHeader("X-Per-Page", String(perPage));
        res.setHeader("X-Total", String(notes.length));
        res.setHeader("X-Total-Pages", String(totalPages));
        res.setHeader("X-Next-Page", page < totalPages ? String(page + 1) : "");
        return send(res, 200, notes.slice((page - 1) * perPage, page * perPage));
      }
      if (method === "POST" && notesRoute) {
        const body = await readBody(req);
        const iid = Number(notesRoute[1]);
        const note = { id: state.nextNoteId++, project_id: project.id, issue_iid: iid,
          body: body.body || "", created_at: new Date().toISOString(),
          system: false, author: { id: 1, username: "uzi-bot" } };
        state.notes.push(note);
        persist();
        log("note on issue", iid, JSON.stringify((body.body || "").slice(0, 72)));
        return send(res, 201, note);
      }

      if (method === "GET" && rest === "/issues") {
        // ListProjectIssues (poller/sync). Honours `labels` (AND) and `state`, because
        // the driver sends both and trusts the server to apply them — see the helpers
        // above for why returning everything made this fake unable to fail.
        const labelsParam = url.searchParams.get("labels");
        const stateParam = url.searchParams.get("state");
        return send(res, 200, Object.values(state.issues).filter(
          (i) => issueMatchesLabels(i, labelsParam) && issueMatchesGitLabState(i, stateParam),
        ));
      }
      if (method === "POST" && rest === "/issues") {
        const body = await readBody(req);
        const iid = state.nextIssueIid++;
        const labels = normLabels(body.labels);
        const issue = makeIssue({ iid, title: body.title || `issue ${iid}`, description: body.description, labels, project });
        state.issues[iid] = issue;
        persist();
        log("issue created", iid, JSON.stringify(issue.title), "in", project.path_with_namespace);
        return send(res, 201, issue);
      }

      // Privilege check (PRD #5): effective membership + protected-branch shape.
      // Compliant fixtures: the bot is a Developer (30) on a protected default
      // branch whose only push access level is Maintainer (40) — no Developer or
      // per-user push, so the checker reports least-privilege.
      const memberAll = rest.match(/^\/members\/all\/(\d+)$/);
      if (method === "GET" && memberAll) {
        // Shape of an eligible GitLab project member (forge/gitlab_author.go): same id and
        // username as GET /users/:id, state "active", access_level 30 (Developer), at or above
        // the driver's Reporter (20) threshold, no expires_at and no membership_state. The
        // bot (id 1) keeps its original privilege-check answer; an id outside GITLAB_USERS
        // keeps the historical "uzi-bot" username.
        const member = GITLAB_USERS[Number(memberAll[1])];
        return send(res, 200, {
          id: Number(memberAll[1]),
          username: member ? member.username : "uzi-bot",
          state: "active",
          access_level: 30,
        });
      }
      const protBranch = rest.match(/^\/protected_branches\/(.+)$/);
      if (method === "GET" && protBranch) {
        return send(res, 200, {
          id: 1,
          name: decodeURIComponent(protBranch[1]),
          push_access_levels: [{ access_level: 40 }],
        });
      }

      // Labels. On the harness critical path: enabling a repo (the startup seed,
      // the web enable, /server setup) creates the board column labels first, and
      // a refusal here keeps the repo off (PRD #3760).
      if (method === "GET" && rest === "/labels") return send(res, 200, ISSUE_CONTRACT ? Object.values(labelCatalog) : []);
      if (method === "POST" && rest === "/labels") {
        const body = await readBody(req);
        // A handled write that leaves no state; the log line is what the eval
        // zero-forge-writes phase scans for (e2e/lib.sh fake_write_lines).
        log("label created", JSON.stringify(String(body.name || "label")));
        if (ISSUE_CONTRACT) return send(res, 201, catalogLabel(String(body.name || "label"), body.color || "#cccccc"));
        return send(res, 201, { id: 1, name: body.name || "label", color: body.color || "#cccccc" });
      }

      // Pipelines (PRD #6). LatestPipeline: newest branch pipeline for a ref
      // (the driver asks per_page=1, so the single cached pipeline suffices).
      if (method === "GET" && rest === "/pipelines") {
        const ref = url.searchParams.get("ref");
        const p = ref ? state.pipelines[ref] : null;
        return send(res, 200, p ? [pipelineInfo(p)] : []);
      }
      // ListPipelineJobs — only at Fix CI snapshot time.
      const pjobs = rest.match(/^\/pipelines\/(\d+)\/jobs$/);
      if (method === "GET" && pjobs) {
        const p = Object.values(state.pipelines).find((x) => x.id === Number(pjobs[1]));
        return send(res, 200, p ? p.jobs.map(jobInfo) : []);
      }
      // JobLogTail — plain text trace, like GitLab.
      const jtrace = rest.match(/^\/jobs\/(\d+)\/trace$/);
      if (method === "GET" && jtrace) {
        const job = Object.values(state.pipelines)
          .flatMap((x) => x.jobs)
          .find((j) => j.id === Number(jtrace[1]));
        res.writeHead(200, { "Content-Type": "text/plain" });
        return res.end(job ? job.trace : "");
      }
      // LatestMRPipeline — resolve MR -> source_branch -> that ref's pipeline. This
      // is how a fix branch's post-fix pipeline is observed for verification.
      const mrPipes = rest.match(/^\/merge_requests\/(\d+)\/pipelines$/);
      if (method === "GET" && mrPipes) {
        const mr = state.mrs.find((m) => m.iid === Number(mrPipes[1]));
        const p = mr ? state.pipelines[mr.source_branch] : null;
        return send(res, 200, p ? [pipelineInfo(p)] : []);
      }

      // MR review discussions (PRD #966 M6). ListMergeRequestDiscussions: the driver
      // (gitlab.go ListMergeRequestComments) flattens discussion.notes and drops
      // system notes, so each stored raw note is returned as its own single-note
      // discussion. Shapes match go-gitlab byte-for-byte: note id/author.id are JSON
      // numbers (int64), system is a bool, created_at is RFC3339, and a top-level note
      // OMITS `position` (so the driver leaves HeadSHA=="" and the detector's GATE 2 is
      // debounce-only). discussion.id is a string.
      const mrDiscussions = rest.match(/^\/merge_requests\/(\d+)\/discussions$/);
      if (method === "GET" && mrDiscussions) {
        const iid = Number(mrDiscussions[1]);
        const raw = state.mrNotes[iid] || [];
        const discussions = raw.map((n) => ({
          id: `disc-${n.id}`,
          individual_note: false,
          notes: [
            {
              id: n.id,
              body: n.body || "",
              system: !!n.system,
              author: { id: n.author_id, username: n.author_username || "reviewer" },
              created_at: n.created_at,
            },
          ],
        }));
        return send(res, 200, discussions);
      }

      // Merge requests.
      const mrGet = rest.match(/^\/merge_requests\/(\d+)$/);
      if (method === "GET" && mrGet) {
        // Single-MR GET (the MR-close watcher's GetMergeRequest). Returns the MR in
        // ANY state (opened|closed|merged|locked), unlike the list route below which
        // the worker uses and filters to opened.
        const mr = state.mrs.find((m) => m.iid === Number(mrGet[1]));
        return mr ? send(res, 200, syncHead(mr)) : send(res, 404, { message: "404 Not found" });
      }
      if (method === "PUT" && mrGet) {
        // UpdateMergeRequest — the completion interlock's description reconcile (strip or
        // add `Closes #N`, the unverified banner). GitLab rewrites with PUT {description}.
        const mr = state.mrs.find((m) => m.iid === Number(mrGet[1]));
        if (!mr) return send(res, 404, { message: "404 Not found" });
        const body = await readBody(req);
        if (typeof body.description === "string") mr.description = body.description;
        persist();
        log("MR updated", mr.iid);
        return send(res, 200, syncHead(mr));
      }
      if (method === "POST" && rest === "/merge_requests") {
        const body = await readBody(req);
        const fault = takeFault("create-mr");
        if (fault) {
          log("MR create fault", fault);
          return send(res, fault, { message: `injected fault ${fault}` });
        }
        // GitLab returns 409 when an OPEN MR already exists for this
        // source->target branch pair; the worker catches it and reuses the existing
        // MR (findOpenMr) instead of stacking a second one. Emulate that so a ci_fix
        // landing on an agent branch updates the existing MR (PRD #6), not a dupe.
        // Only an OWN-SOURCE MR conflicts: a fork MR into this project on the same
        // branch name (source_project_id differs) does not block our create.
        const dup = state.mrs.find(
          (m) =>
            m.project_id === project.id &&
            (m.source_project_id ?? m.project_id) === project.id &&
            m.source_branch === body.source_branch &&
            m.target_branch === body.target_branch &&
            m.state === "opened",
        );
        if (dup) {
          log("MR create 409 (open MR exists)", dup.iid, body.source_branch);
          return send(res, 409, { message: [`Another open merge request already exists for this source branch: !${dup.iid}`] });
        }
        const iid = state.nextMrIid++;
        const mr = {
          id: 5000 + iid,
          iid,
          project_id: project.id,
          source_branch: body.source_branch,
          target_branch: body.target_branch,
          title: body.title,
          description: body.description,
          state: "opened",
          web_url: `${project.web_url}/-/merge_requests/${iid}`,
        };
        state.mrs.push(mr);
        persist();
        log("MR created", iid, mr.source_branch, "->", mr.target_branch, "in", project.path_with_namespace);
        return send(res, 201, syncHead(mr));
      }
      if (method === "GET" && rest === "/merge_requests") {
        // Project-scoped like GitLab's /projects/:id/merge_requests, and each row carries
        // source_project_id/target_project_id: the worker adopts only an own-project MR.
        // A fixture models a fork MR with its own source_project_id (default: project_id).
        const src = url.searchParams.get("source_branch");
        const tgt = url.searchParams.get("target_branch");
        const list = state.mrs.filter(
          (m) =>
            m.project_id === project.id &&
            (src ? m.source_branch === src : true) &&
            (tgt ? m.target_branch === tgt : true) &&
            m.state === "opened",
        );
        return send(res, 200, list.map((m) => ({ ...syncHead(m), source_project_id: m.source_project_id ?? m.project_id, target_project_id: m.project_id })));
      }
    }

    log("unhandled", method, path);
    send(res, 404, { message: "404 Not found (forge-fake)" });
  },
);

load();
persist();
server.listen(PORT, () =>
  log(`listening on :${server.address().port} (base ${BASE}, projects ${PROJECTS.map((p) => p.path_with_namespace).join(", ")})`),
);
