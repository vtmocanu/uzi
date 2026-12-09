package forge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	gitea "code.gitea.io/sdk/gitea"
	"golang.org/x/mod/semver"
)

// forgejoMinVersion is the lowest Forgejo release uzi supports (D4). Below it the
// CI-fix loop's job-logs route (GET /repos/{o}/{r}/actions/jobs/{job_id}/logs) is
// absent — it first shipped in v16.0.0. The gate is checked in VerifyToken, never
// in New (see the version-gate note there), and is a FEATURE gate, never a
// security control: GET /api/v1/version is public, unauthenticated, and
// self-reported, so nothing security-relevant may hang on it (D4 L2).
const forgejoMinVersion = "v16.0.0"

// forgejoPerPage is the requested pagination page size for every list call. 50 is
// Forgejo's default MAX_RESPONSE_ITEMS, and the server clamps a larger request
// down to that setting. The SDK loops follow the Link header (resp.NextPage), so
// the exact size only trades round-trips, except ListMergeRequestComments' review
// loop, which does not: Forgejo v16/v17 send no Link header for pull reviews, so
// that loop ends on X-Total-Count and the effective page size instead. The
// hand-rolled issue-timeline loop (ListIssueLabelEvents) gets no Link header and
// ends only on an empty page, since a lowered setting makes every page shorter
// than this.
const forgejoPerPage = 50

// forgejoDefaultLabelColor is used when EnsureLabels is handed a label with no
// color. uzi's callers always pin one (board columns, PromoteLabelColor), but
// Forgejo's CreateLabel rejects an empty color outright (its client-side
// validator requires a 6-hex value). GitLab's label-create API likewise requires
// a color, so all three drivers supply a neutral default rather than fail a
// label create.
const forgejoDefaultLabelColor = "#ededed"

// forgejo is the Forgejo REST driver, built on code.gitea.io/sdk/gitea (D5):
// Forgejo ships a +gitea-1.22.0 compatibility surface, and the gitea SDK carries
// the Actions runs/jobs/logs and issue-timeline endpoints forgejo-sdk lacks.
//
// The SDK's context is client-scoped (c.ctx), so a single long-lived client would
// leak one request's cancellation across the next (D5's W1). The driver therefore
// holds no *gitea.Client: it builds a fresh one per call over a shared, timeout-
// bounded *http.Client (client), each bound to that call's context. This is not a
// data-race workaround — the SDK mutex-guards c.ctx — only a cancellation-scoping
// one.
//
// The uzi Forge interface addresses repos by a numeric projectID, but every gitea
// SDK method takes an owner/repo pair, so the driver resolves id → slug via GET
// /repositories/{id} and caches it for the driver's (short) lifetime — a driver
// is rebuilt per ForgeForConnection call, so a rename cannot go stale across
// operations.
type forgejo struct {
	baseURL string
	token   string
	client  *http.Client
	redact  redactor
	// ancClient is the redirect-refusing client for the ancestry surface's raw GETs
	// (BranchHead / CompareAncestry, issue #1582 M1). See ancestryClient.
	ancClient *http.Client

	mu    sync.RWMutex
	slugs map[int64]repoSlug
}

// The driver implements both halves of the Forge contract (PRD #4173).
var (
	_ IssueTracker = (*forgejo)(nil)
	_ CodeHost     = (*forgejo)(nil)
)

// repoSlug is a repo's owner/name pair, the addressing the gitea SDK needs.
type repoSlug struct {
	owner string
	repo  string
}

// newForgejo builds a Forgejo driver against baseURL using token, with a bounded
// per-call HTTP timeout. baseURL is assumed allowlist-checked by the caller (the
// SSRF guard lives in config). No network call happens here — the version gate
// runs in VerifyToken, so a bad version surfaces to the user rather than as a
// generic "could not initialize forge client".
func newForgejo(baseURL, token string, timeout time.Duration) *forgejo {
	// Same timeout and redirect guard as timeoutClient, plus a response-size cap:
	// the gitea SDK buffers whole bodies, so a hostile forge must not be able to
	// stream an unbounded one.
	client := timeoutClient(timeout)
	client.Transport = ciRepairTransport{base: cappedTransport{base: client.Transport}}
	return &forgejo{
		baseURL:   strings.TrimSuffix(baseURL, "/"),
		token:     token,
		client:    client,
		redact:    newRedactor(token),
		ancClient: ancestryClient(timeout),
		slugs:     map[int64]repoSlug{},
	}
}

// newClient builds a per-call gitea client bound to ctx. SetGiteaVersion("")
// skips NewClient's own GET /version round-trip (the driver does its own version
// gate in VerifyToken); SetHTTPClient shares the driver's timeout client so the
// per-call construction is cheap.
func (f *forgejo) newClient(ctx context.Context) (*gitea.Client, error) {
	c, err := gitea.NewClient(f.baseURL,
		gitea.SetToken(f.token),
		gitea.SetHTTPClient(f.client),
		gitea.SetContext(ctx),
		gitea.SetGiteaVersion(""),
	)
	if err != nil {
		// A NewClient failure here can only come from the base URL (the version
		// round-trip is disabled); route it through the redactor in case the token
		// ever appears.
		return nil, f.wrapErr("new client", err)
	}
	return c, nil
}

// wrapErr adds op context and routes the error through the PAT redactor so no
// error this driver surfaces can carry the token. A nil error passes through as
// nil. HTTP status must be supplied separately for gitea SDK response errors.
func (f *forgejo) wrapErr(op string, err error) error {
	return f.wrapErrStatus(op, err, 0)
}

func (f *forgejo) wrapErrStatus(op string, err error, status int) error {
	if err == nil {
		return nil
	}
	return f.redact.errorStatus(fmt.Errorf("forgejo: %s: %w", op, err), status)
}

// repoSlugFor resolves a numeric projectID to its owner/repo pair, caching the
// result for the driver's lifetime. GET /repositories/{id} always returns the
// CURRENT path, so a cached slug can only go stale within a single short-lived
// driver — acceptable, and a stale slug surfaces as a redacted 404, not silent
// corruption.
func (f *forgejo) repoSlugFor(c *gitea.Client, projectID int64) (repoSlug, error) {
	f.mu.RLock()
	s, ok := f.slugs[projectID]
	f.mu.RUnlock()
	if ok {
		return s, nil
	}
	r, resp, err := c.GetRepoByID(projectID)
	if err != nil {
		status := 0
		if resp != nil && resp.Response != nil {
			status = resp.StatusCode
		}
		return repoSlug{}, f.wrapErrStatus(fmt.Sprintf("resolve repo %d", projectID), err, status)
	}
	if r == nil || r.Owner == nil {
		return repoSlug{}, fmt.Errorf("forgejo: resolve repo %d: incomplete repository payload", projectID)
	}
	s = repoSlug{owner: r.Owner.UserName, repo: r.Name}
	f.mu.Lock()
	f.slugs[projectID] = s
	f.mu.Unlock()
	return s, nil
}

// checkForgejoVersion applies the D4a gate: strict SemVer 2.0.0 against the
// forgejoMinVersion floor. Forgejo strips the leading "v" that x/mod/semver
// requires, so we add it back; build metadata (+gitea-1.22.0) is ignored by the
// comparison (SemVer §10) and a prerelease (-dev-N) sorts below the release and
// is refused (§11.3). An unparseable version refuses: the gate is a feature gate
// (buys and costs no security, D4 L2), so refusing is purely the safer failure
// mode — one clear error at connect beats a bare 404 mid-run.
//
// The error wraps ErrForgeVersionUnsupported (so a privcheck consumer can
// errors.Is it — see that sentinel's doc) and is NOT routed through redact.error,
// which would sever the Unwrap chain that errors.Is walks. But the reported
// version is the server's self-reported, UNTRUSTED string, so the interpolated
// value alone is scrubbed with the value-based string redactor: a hostile instance
// that holds the PAT and reflects it into /version (`{"version":"<token>"}` →
// unparseable → refused) cannot leak it through this error.
func (f *forgejo) checkForgejoVersion(reported string) error {
	min := strings.TrimPrefix(forgejoMinVersion, "v")
	// Parse from the raw value; interpolate only the scrubbed value into the message.
	v := "v" + strings.TrimPrefix(strings.TrimSpace(reported), "v")
	safe := f.redact.string(reported)
	if !semver.IsValid(v) {
		return fmt.Errorf("forgejo: server reports an unrecognized version %q; uzi requires Forgejo %s or newer: %w", safe, min, ErrForgeVersionUnsupported)
	}
	if semver.Compare(v, forgejoMinVersion) < 0 {
		return fmt.Errorf("forgejo: server version %q is below the required Forgejo %s: %w", safe, min, ErrForgeVersionUnsupported)
	}
	return nil
}

func (f *forgejo) ListProjects(ctx context.Context) ([]Project, error) {
	c, err := f.newClient(ctx)
	if err != nil {
		return nil, err
	}
	// GET /user/repos has no minimum-permission filter (unlike GitLab's
	// min_access_level), so a read-only repo comes back and must be dropped
	// client-side: the picker only offers repos the bot can actually push to.
	opt := gitea.ListReposOptions{ListOptions: gitea.ListOptions{Page: 1, PageSize: forgejoPerPage}}
	wrap := func(e error) error { return f.wrapErr("list projects", e) }
	return paginate(wrap, func(page int) ([]Project, int, error) {
		opt.Page = page
		repos, resp, err := c.ListMyRepos(opt)
		if err != nil {
			return nil, 0, err
		}
		var items []Project
		for _, r := range repos {
			if r == nil || r.Permissions == nil || !r.Permissions.Push {
				continue
			}
			items = append(items, Project{
				ForgeProjectID:    r.ID,
				PathWithNamespace: r.FullName,
				WebURL:            r.HTMLURL,
				DefaultBranch:     r.DefaultBranch,
			})
		}
		return items, resp.NextPage, nil
	})
}

// sameNameSet reports whether two name sets are equal.
func sameNameSet(a, b map[string]struct{}) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

// rawGetLimited is THE raw-GET helper for the three endpoints uzi cannot drive
// through the gitea SDK: the issue timeline (whose SDK type mis-models the label
// field), token introspection (whose SDK method imposes a client-side BasicAuth
// gate — both D5/M4), and the job log endpoint (whose SDK method
// GetRepoActionJobLogs buffers the whole body into memory before the driver sees
// its size). It performs an authenticated GET against {baseURL}/api/v1{path} using
// the driver's shared timeout client. Successful reads stop at the caller's
// limit. Non-2xx bodies are read to completion through cappedTransport's smaller
// error cap; a read failure discards partial bytes before redaction so a token
// split at a boundary cannot escape as a partial echo. Every error is routed
// through the PAT redactor.
func (f *forgejo) rawGetLimited(ctx context.Context, path string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.baseURL+"/api/v1"+path, nil)
	if err != nil {
		return nil, f.wrapErr("build request", err)
	}
	req.Header.Set("Authorization", "token "+f.token)
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, f.wrapErr(fmt.Sprintf("request %s", path), err)
	}
	defer func() { _ = resp.Body.Close() }()
	var reader io.Reader = resp.Body
	if resp.StatusCode/100 == 2 {
		reader = io.LimitReader(resp.Body, limit)
	}
	body, err := io.ReadAll(reader)
	if err != nil {
		return nil, f.wrapErrStatus("read response", err, resp.StatusCode)
	}
	if resp.StatusCode/100 != 2 {
		return body, f.wrapErrStatus(fmt.Sprintf("GET %s", path), fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(body))), resp.StatusCode)
	}
	return body, nil
}

// forgejoPatchErrBodyLimit bounds the successful PATCH response read; its body
// is discarded. Non-2xx reads use cappedTransport's error cap instead.
const forgejoPatchErrBodyLimit = 1 << 20

// patchIssue PATCHes a single issue with a caller-supplied struct, marshalling
// ONLY the fields that struct carries. It exists to sidestep the gitea SDK's
// gitea.EditIssueOption, whose Title field is a plain `string` tagged
// `json:"title"` with NO `omitempty`: marshalling that struct ALWAYS emits a
// "title" key, so any edit that goes through it round-trips (and can clobber) the
// title, and an empty Title wipes it outright. A field-only PATCH omits "title"
// entirely, so a field the caller does not send — including a title edited
// concurrently by someone else — survives untouched (no read, no TOCTOU).
//
// Auth and redaction mirror rawGetLimited: the shared timeout client, the
// "token " Authorization header, a caller-limited successful read, and a full
// transport-capped non-2xx read. Read failures discard partial bytes and retain
// HTTP status classification through f.wrapErrStatus before redaction.
func (f *forgejo) patchIssue(ctx context.Context, slug repoSlug, issueIID int64, op string, payload any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return f.wrapErr(op, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch,
		f.baseURL+"/api/v1"+fmt.Sprintf("/repos/%s/%s/issues/%d", slug.owner, slug.repo, issueIID),
		bytes.NewReader(body))
	if err != nil {
		return f.wrapErr(op, err)
	}
	req.Header.Set("Authorization", "token "+f.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := f.client.Do(req)
	if err != nil {
		return f.wrapErr(op, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var reader io.Reader = resp.Body
	if resp.StatusCode/100 == 2 {
		reader = io.LimitReader(resp.Body, forgejoPatchErrBodyLimit)
	}
	respBody, err := io.ReadAll(reader)
	if err != nil {
		return f.wrapErrStatus(op, err, resp.StatusCode)
	}
	if resp.StatusCode/100 != 2 {
		return f.wrapErrStatus(op, fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody))), resp.StatusCode)
	}
	return nil
}
