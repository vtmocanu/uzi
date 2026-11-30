package forge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	gh "github.com/google/go-github/v92/github"
	"github.com/google/uuid"
)

const (
	evaluationDraftNotice       = "Evaluation draft. Do not merge."
	evaluationLabel             = "uzi-eval"
	draftPageLimit              = 10
	draftPageBytes              = 2 << 20
	draftErrorBytes       int64 = 4 << 10
)

var githubRepoSegment = regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)

type githubDraftRepo struct {
	ID            int64
	Visibility    RepositoryVisibility
	Private       *bool
	Permissions   struct{ Admin, Maintain, Push bool }
	Name          string
	DefaultBranch string `json:"default_branch"`
	FullName      string `json:"full_name"`
	WebURL        string `json:"html_url"`
	Owner         struct{ Login string }
}

func (r githubDraftRepo) valid(id int64) bool {
	owner := r.Owner.Login
	if id <= 0 || r.ID != id || !githubRepoSegment.MatchString(owner) ||
		!githubRepoSegment.MatchString(r.Name) || owner == "." || owner == ".." ||
		r.Name == "." || r.Name == ".." || r.FullName != owner+"/"+r.Name || r.Private == nil {
		return false
	}
	switch r.Visibility {
	case RepositoryPublic:
		return !*r.Private
	case RepositoryPrivate, RepositoryInternal:
		return *r.Private
	}
	return false
}

func (g *github) lookupDraftRepository(ctx context.Context, id int64) (githubDraftRepo, error) {
	if id <= 0 {
		return githubDraftRepo{}, ErrDraftEvidence
	}
	var r githubDraftRepo
	_, err := g.draftREST(ctx, http.MethodGet, "repositories/"+strconv.FormatInt(id, 10), nil, http.StatusOK, objectResponseBytes, &r)
	if err != nil {
		return githubDraftRepo{}, err
	}
	if !r.valid(id) {
		return githubDraftRepo{}, ErrDraftEvidence
	}
	return r, nil
}

func (g *github) ResolveDraftRepository(ctx context.Context, id int64) (DraftRepository, error) {
	r, err := g.lookupDraftRepository(ctx, id)
	if err != nil {
		return DraftRepository{}, err
	}
	target := "refs/heads/" + r.DefaultBranch
	if _, ok := draftBranch(target); !ok {
		return DraftRepository{}, ErrDraftEvidence
	}
	return DraftRepository{ID: id, Visibility: r.Visibility, Path: r.FullName, TargetRef: target}, nil
}

// draftRoute checks both the numeric lookup and the slug it returned. Every
// operation repeats the check. A rename or slug reassignment after this check
// remains possible, so PR results also have to prove their repository IDs.
func (g *github) draftRoute(ctx context.Context, repo DraftRepository) (githubDraftRepo, error) {
	r, err := g.lookupDraftRepository(ctx, repo.ID)
	if err != nil {
		return githubDraftRepo{}, err
	}
	if !r.matchesDraftScope(repo) {
		return githubDraftRepo{}, ErrDraftEvidence
	}
	var routed githubDraftRepo
	_, err = g.draftREST(ctx, http.MethodGet, "repos/"+r.FullName, nil, http.StatusOK, objectResponseBytes, &routed)
	if err != nil {
		return githubDraftRepo{}, err
	}
	if !routed.valid(repo.ID) || routed.FullName != r.FullName || !routed.matchesDraftScope(repo) {
		return githubDraftRepo{}, ErrDraftEvidence
	}
	return r, nil
}

func (r githubDraftRepo) matchesDraftScope(repo DraftRepository) bool {
	return r.Visibility == repo.Visibility &&
		(repo.Path == "" || r.FullName == repo.Path) &&
		(repo.TargetRef == "" || "refs/heads/"+r.DefaultBranch == repo.TargetRef)
}

// LookupDraftTargetHead reads the specific branch observed for admission.
func (g *github) LookupDraftTargetHead(ctx context.Context, repo DraftRepository) (string, error) {
	branch, ok := draftBranch(repo.TargetRef)
	if !ok || repo.Path == "" {
		return "", ErrDraftEvidence
	}
	r, err := g.draftRoute(ctx, repo)
	if err != nil {
		return "", err
	}
	head, err := g.branchHeadAt(ctx, "repos/"+r.FullName, branch)
	if err != nil {
		return "", err
	}
	if _, err := g.draftRoute(ctx, repo); err != nil {
		return "", err
	}
	return head, nil
}

// ResolveEvalGitURL binds Git routing to the same fresh numeric and slug
// lookups used for draft writes, and to the driver's actual API origin.
func (g *github) ResolveEvalGitURL(ctx context.Context, repo DraftRepository, apiOrigin string) (string, error) {
	api, err := url.Parse(g.client.BaseURL())
	if err != nil || !strings.EqualFold(api.Scheme+"://"+api.Host, apiOrigin) || api.Scheme != "https" {
		return "", ErrDraftEvidence
	}
	r, err := g.draftRoute(ctx, repo)
	if err != nil {
		return "", err
	}
	if !r.Permissions.Push && !r.Permissions.Maintain && !r.Permissions.Admin {
		return "", ErrDraftEvidence
	}
	web, err := url.Parse(r.WebURL)
	if err != nil || web.Scheme != "https" || web.User != nil || web.RawPath != "" ||
		web.RawQuery != "" || web.ForceQuery || web.Fragment != "" || web.Path != "/"+r.FullName {
		return "", ErrDraftEvidence
	}
	wantHost := strings.ToLower(api.Host)
	switch {
	case wantHost == "api.github.com":
		wantHost = "github.com"
	case isGHECloudAPIHost(api):
		wantHost = strings.TrimPrefix(wantHost, "api.")
	}
	if !strings.EqualFold(web.Host, wantHost) {
		return "", ErrDraftEvidence
	}
	web.Path += ".git"
	return web.String(), nil
}

func isGHECloudAPIHost(api *url.URL) bool {
	tenantHost, ok := strings.CutPrefix(strings.ToLower(api.Hostname()), "api.")
	return ok && strings.HasSuffix(tenantHost, ".ghe.com")
}

type githubDraftSide struct {
	Ref, SHA string
	Repo     *struct{ ID int64 }
}

type githubDraftPR struct {
	ID, Number    int64
	NodeID        string `json:"node_id"`
	HTMLURL       string `json:"html_url"`
	Head, Base    *githubDraftSide
	Draft, Merged *bool
	State         string
	Body          *string
	MergedAt      json.RawMessage `json:"merged_at"`
	CreatedAt     time.Time       `json:"created_at"`
}

func draftBranch(ref string) (string, bool) {
	branch, ok := strings.CutPrefix(ref, "refs/heads/")
	return branch, ok && branch != "" && !strings.HasPrefix(branch, "-") && branch != "@" &&
		!strings.ContainsAny(branch, " ~^:?*[\\") && !strings.Contains(branch, "..") &&
		!strings.Contains(branch, "@{") && !strings.HasSuffix(branch, ".") &&
		!strings.ContainsFunc(branch, func(r rune) bool { return r < ' ' || r == 127 }) &&
		validDraftBranchComponents(branch)
}

func validDraftBranchComponents(branch string) bool {
	for part := range strings.SplitSeq(branch, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

const draftMarkerPrefix = "<!-- uzi-eval-publication: "

func draftMarker(id uuid.UUID) string { return draftMarkerPrefix + id.String() + " -->" }

func draftPublicationID(body *string) uuid.UUID {
	if body == nil || strings.Count(*body, draftMarkerPrefix) != 1 {
		return uuid.Nil
	}
	for line := range strings.SplitSeq(*body, "\n") {
		value, found := strings.CutPrefix(line, draftMarkerPrefix)
		if !found {
			continue
		}
		value, found = strings.CutSuffix(value, " -->")
		if id, err := uuid.Parse(value); found && err == nil && line == draftMarker(id) {
			return id
		}
	}
	return uuid.Nil
}

func (p githubDraftPR) evidence(repo DraftRepository) (DraftMergeRequest, error) {
	if p.ID <= 0 || p.Number <= 0 || strings.TrimSpace(p.NodeID) == "" || !validDraftWebURL(p.HTMLURL) ||
		p.CreatedAt.IsZero() || p.Draft == nil || p.Head == nil || p.Base == nil ||
		p.Head.Repo == nil || p.Head.Repo.ID <= 0 || p.Base.Repo == nil || p.Base.Repo.ID != repo.ID ||
		!isCommitSHA(p.Head.SHA) || !isCommitSHA(p.Base.SHA) {
		return DraftMergeRequest{}, ErrDraftEvidence
	}
	source, target := "refs/heads/"+p.Head.Ref, "refs/heads/"+p.Base.Ref
	_, sourceValid := draftBranch(source)
	_, targetValid := draftBranch(target)
	if !sourceValid || !targetValid {
		return DraftMergeRequest{}, ErrDraftEvidence
	}
	merged, err := p.mergeFact()
	if err != nil {
		return DraftMergeRequest{}, err
	}
	state := MRStateOpened
	switch {
	case p.State == "closed" && merged:
		state = MRStateMerged
	case p.State == "closed":
		state = MRStateClosed
	case p.State != "open" || merged:
		return DraftMergeRequest{}, ErrDraftEvidence
	}
	return DraftMergeRequest{
		ID: p.ID, IID: p.Number, NodeID: p.NodeID, WebURL: p.HTMLURL,
		SourceRepositoryID: p.Head.Repo.ID, TargetRepositoryID: p.Base.Repo.ID,
		SourceRef: source, TargetRef: target, HeadSHA: p.Head.SHA, BaseSHA: p.Base.SHA,
		State: state, Draft: *p.Draft, Merged: merged, PublicationID: draftPublicationID(p.Body),
		CreatedAt: p.CreatedAt.UTC(),
	}, nil
}

func validDraftWebURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") &&
		u.Hostname() != "" && u.User == nil && u.RawQuery == "" && !u.ForceQuery && u.Fragment == ""
}

// GitHub's list response has merged_at but omits merged. An explicit null
// merged_at is distinct from the server omitting all merge evidence.
func (p githubDraftPR) mergeFact() (bool, error) {
	if len(p.MergedAt) == 0 {
		if p.Merged == nil {
			return false, ErrDraftEvidence
		}
		return *p.Merged, nil
	}
	var mergedAt *time.Time
	if err := json.Unmarshal(p.MergedAt, &mergedAt); err != nil ||
		(mergedAt != nil && mergedAt.IsZero()) || (p.Merged != nil && *p.Merged != (mergedAt != nil)) {
		return false, ErrDraftEvidence
	}
	return mergedAt != nil, nil
}

func (g *github) CreateDraftMergeRequest(ctx context.Context, repo DraftRepository, in DraftMergeRequestInput) (DraftMergeRequest, error) {
	head, headOK := draftBranch(in.SourceRef)
	base, baseOK := draftBranch(in.TargetRef)
	if !headOK || !baseOK || head == base || !isCommitSHA(in.HeadSHA) || in.PublicationID == uuid.Nil {
		return DraftMergeRequest{}, ErrDraftEvidence
	}
	r, err := g.draftRoute(ctx, repo)
	if err != nil {
		return DraftMergeRequest{}, err
	}
	payload := map[string]any{
		"title": evaluationDraftNotice, "body": evaluationDraftNotice + "\n\n" + draftMarker(in.PublicationID),
		"draft": true, "head": r.Owner.Login + ":" + head, "head_repo": r.Name, "base": base,
	}
	var pr githubDraftPR
	_, err = g.draftREST(ctx, http.MethodPost, "repos/"+r.FullName+"/pulls", payload, http.StatusCreated, objectResponseBytes, &pr)
	if err != nil {
		return DraftMergeRequest{}, err
	}
	got, err := pr.evidence(repo)
	if err != nil || got.SourceRepositoryID != repo.ID || got.SourceRef != in.SourceRef ||
		got.TargetRef != in.TargetRef || got.HeadSHA != in.HeadSHA || got.PublicationID != in.PublicationID ||
		!got.Draft || got.State != MRStateOpened {
		return DraftMergeRequest{}, ErrDraftEvidence
	}
	return got, nil
}

func (g *github) GetDraftMergeRequest(ctx context.Context, repo DraftRepository, iid int64) (DraftMergeRequest, error) {
	r, err := g.draftRoute(ctx, repo)
	if err != nil {
		return DraftMergeRequest{}, err
	}
	return g.getDraftAt(ctx, repo, r, iid)
}

func (g *github) getDraftAt(ctx context.Context, repo DraftRepository, r githubDraftRepo, iid int64) (DraftMergeRequest, error) {
	if iid <= 0 {
		return DraftMergeRequest{}, ErrDraftEvidence
	}
	var pr githubDraftPR
	_, err := g.draftREST(ctx, http.MethodGet, draftPullPath(r, iid), nil, http.StatusOK, objectResponseBytes, &pr)
	if err != nil {
		return DraftMergeRequest{}, err
	}
	got, err := pr.evidence(repo)
	if err != nil || got.IID != iid {
		return DraftMergeRequest{}, ErrDraftEvidence
	}
	return got, nil
}

func draftPullPath(r githubDraftRepo, iid int64) string {
	return "repos/" + r.FullName + "/pulls/" + strconv.FormatInt(iid, 10)
}

func (g *github) ListMergeRequestsBySourceHead(ctx context.Context, repo DraftRepository, sourceRef string) ([]DraftMergeRequest, error) {
	head, ok := draftBranch(sourceRef)
	if !ok {
		return nil, ErrDraftEvidence
	}
	r, err := g.draftRoute(ctx, repo)
	if err != nil {
		return nil, err
	}
	query := url.Values{"state": {"all"}, "head": {r.Owner.Login + ":" + head}}
	rows, err := githubDraftPages[githubDraftPR](ctx, g, "repos/"+r.FullName+"/pulls", query)
	if err != nil {
		return nil, err
	}
	seen := make(map[int64]bool, len(rows))
	var out []DraftMergeRequest
	for _, row := range rows {
		if row.ID <= 0 || row.Number <= 0 || seen[row.Number] || row.Head == nil || row.Head.Ref == "" {
			return nil, ErrDraftEvidence
		}
		seen[row.Number] = true
		if row.Head.Ref != head {
			continue
		}
		if row.Head.Repo == nil || row.Head.Repo.ID <= 0 {
			return nil, ErrDraftEvidence
		}
		if row.Head.Repo.ID != repo.ID {
			continue
		}
		got, err := row.evidence(repo)
		if err != nil {
			return nil, ErrDraftEvidence
		}
		out = append(out, got)
	}
	// Recheck the routing before treating the pages as complete for this slug.
	after, err := g.draftRoute(ctx, repo)
	if err != nil {
		return nil, err
	}
	if after.FullName != r.FullName {
		return nil, ErrDraftEvidence
	}
	return out, nil
}

func (g *github) CloseMergeRequest(ctx context.Context, repo DraftRepository, expected DraftMergeRequest) (DraftMergeRequest, error) {
	if !expected.Draft || expected.Merged || expected.State != MRStateOpened ||
		expected.PublicationID == uuid.Nil || expected.SourceRepositoryID != repo.ID || expected.TargetRepositoryID != repo.ID {
		return DraftMergeRequest{}, ErrDraftEvidence
	}
	r, err := g.draftRoute(ctx, repo)
	if err != nil {
		return DraftMergeRequest{}, err
	}
	current, err := g.getDraftAt(ctx, repo, r, expected.IID)
	if err != nil {
		return DraftMergeRequest{}, err
	}
	if !sameDraftEvidence(current, expected) {
		return DraftMergeRequest{}, ErrDraftEvidence
	}
	if err := g.closeDraftByID(ctx, current.NodeID); err != nil {
		return DraftMergeRequest{}, err
	}
	got, err := g.GetDraftMergeRequest(ctx, repo, expected.IID)
	expected.State = MRStateClosed
	if err != nil || !sameDraftEvidence(got, expected) {
		return DraftMergeRequest{}, ErrDraftEvidence
	}
	return got, nil
}

func sameDraftEvidence(a, b DraftMergeRequest) bool {
	// The same PR can acquire a new URL after a repository rename.
	a.WebURL, b.WebURL = "", ""
	a.CreatedAt, b.CreatedAt = a.CreatedAt.UTC(), b.CreatedAt.UTC()
	return a == b
}

func githubDraftPages[T any](ctx context.Context, g *github, path string, query url.Values) ([]T, error) {
	query.Set("per_page", strconv.Itoa(githubPerPage))
	last := 0
	return paginateLimits(func(err error) error { return err }, func(page int) ([]T, int, error) {
		query.Set("page", strconv.Itoa(page))
		var rows []T
		h, err := g.draftREST(ctx, http.MethodGet, path+"?"+query.Encode(), nil, http.StatusOK, draftPageBytes, &rows)
		if err != nil {
			return nil, 0, err
		}
		next, err := draftNextPage(h, page, &last)
		if err != nil || rows == nil || len(rows) > githubPerPage || (len(rows) == 0 && next != 0) {
			return nil, 0, ErrDraftEvidence
		}
		return rows, next, nil
	}, draftPageLimit*githubPerPage, draftPageLimit, nil)
}

func draftNextPage(h http.Header, current int, knownLast *int) (int, error) {
	next, last := 0, 0
	for _, line := range h.Values("Link") {
		for item := range strings.SplitSeq(line, ",") {
			address, params, ok := strings.Cut(strings.TrimSpace(item), ">")
			_, attrs, err := mime.ParseMediaType("link" + params)
			if !ok || !strings.HasPrefix(address, "<") || err != nil || attrs["rel"] == "" {
				return 0, ErrDraftEvidence
			}
			rels := strings.Fields(attrs["rel"])
			for _, rel := range rels {
				if rel != "next" && rel != "last" {
					continue
				}
				u, err := url.Parse(address[1:])
				if err != nil {
					return 0, ErrDraftEvidence
				}
				query, err := url.ParseQuery(u.RawQuery)
				if err != nil || len(query["page"]) != 1 {
					return 0, ErrDraftEvidence
				}
				page, err := strconv.Atoi(query.Get("page"))
				if err != nil || page < current {
					return 0, ErrDraftEvidence
				}
				switch rel {
				case "next":
					if next != 0 || page != current+1 {
						return 0, ErrDraftEvidence
					}
					next = page
				case "last":
					if last != 0 {
						return 0, ErrDraftEvidence
					}
					last = page
				}
			}
		}
	}
	if last != 0 {
		if *knownLast != 0 && *knownLast != last {
			return 0, ErrDraftEvidence
		}
		*knownLast = last
	}
	if (*knownLast > current && next == 0) || (*knownLast != 0 && (current > *knownLast || next > *knownLast)) {
		return 0, ErrDraftEvidence
	}
	return next, nil
}

func (g *github) draftREST(ctx context.Context, method, path string, input any, want int, limit int64, out any) (http.Header, error) {
	req, err := g.client.NewRequest(ctx, method, path, input)
	if err != nil {
		return nil, g.wrapErr("draft request", err)
	}
	return g.draftHTTP(req, want, limit, out)
}

func (g *github) draftHTTP(req *http.Request, want int, limit int64, out any) (http.Header, error) {
	req.Header.Set("Authorization", "Bearer "+g.token)
	resp, err := g.ancClient.Do(req)
	if err != nil {
		return nil, g.wrapErr("draft request", err)
	}
	if resp.StatusCode != want {
		limit = draftErrorBytes
	}
	if declaresContentEncoding(resp.Header) {
		_ = resp.Body.Close()
		return nil, errors.New("github: draft response has unsupported content encoding")
	}
	// net/http has already decompressed its negotiated gzip responses.
	body, err := readBoundedBody(resp.Body, limit)
	if err != nil {
		return nil, g.wrapErr("draft response", err)
	}
	if resp.StatusCode != want {
		resp.Body = io.NopCloser(bytes.NewReader(body))
		responseErr := gh.CheckResponse(resp)
		var githubErr *gh.ErrorResponse
		if want == http.StatusCreated && errors.As(responseErr, &githubErr) && definiteDraftRefusal(resp.StatusCode, body) {
			return nil, ErrDraftRefused
		}
		if responseErr == nil {
			responseErr = fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
		}
		return nil, g.wrapErr("draft request", responseErr)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return nil, g.wrapErr("decode draft response", err)
	}
	return resp.Header, nil
}

func definiteDraftRefusal(status int, body []byte) bool {
	if status != http.StatusForbidden && status != http.StatusUnprocessableEntity {
		return false
	}
	const refusal = "Draft pull requests are not supported in this repository."
	var payload struct {
		Message string
		Errors  []struct{ Resource, Field, Code, Message string }
	}
	if json.Unmarshal(body, &payload) != nil {
		return false
	}
	if payload.Message == refusal && len(payload.Errors) == 0 {
		return true
	}
	if status == http.StatusUnprocessableEntity && len(payload.Errors) == 1 {
		e := payload.Errors[0]
		return e.Resource == "PullRequest" && (e.Field == "" || e.Field == "draft") &&
			e.Code == "custom" && e.Message == refusal
	}
	return false
}
