package forge

// forgejo_forgeview.go is the Forgejo driver's forge-view read seam (PRD #1255 D5/M2b):
// ListMergeRequestRefs, GetMergeRequestSummary, ListChecks, ListWorkflowRuns, and
// their neutral mappers. The summary reads reviews through the driver's raw GET
// helper, not the gitea SDK, and folds them (D6). Where the
// Actions endpoint is absent for the server version, ListWorkflowRuns returns
// ErrForgeVersionUnsupported (the honest degrade path). A per-iid 404 returns
// ErrMergeRequestNotFound directly.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	gitea "code.gitea.io/sdk/gitea"
)

// forgejoReviewsBodyLimit bounds the reviews payload rawGetLimited reads. Far above
// any real PR's reviews (even with large CodeRabbit summary bodies), it only bounds
// a hostile forge streaming an oversized body (the same reasoning as the other
// rawGetLimited call sites).
const forgejoReviewsBodyLimit int64 = 8 << 20 // 8 MiB

// forgejoReview is the subset of a Forgejo pull-review the fold and the detail list
// need, decoded from a raw GET on /pulls/{index}/reviews.
//
// Dismissed is raw on purpose. Forgejo reports a dismissal (by a person, by a push
// that dismisses stale approvals, or by the reviewer's own newer decision) only in
// this field and leaves State at APPROVED or REQUEST_CHANGES. A plain bool would make
// one wrongly typed value fail the whole read, and with it every caller of
// GetMergeRequestSummary. Read it through effectiveState.
type forgejoReview struct {
	User *struct {
		Login string `json:"login"`
	} `json:"user"`
	State       string    `json:"state"`
	SubmittedAt time.Time `json:"submitted_at"`

	Dismissed json.RawMessage `json:"dismissed"`
}

// effectiveState is the review state both readers use: "DISMISSED" when the forge
// says dismissed=true, else the raw state. Any other value (absent, null, false or
// wrongly typed) leaves the review live.
func (r forgejoReview) effectiveState() string {
	if string(r.Dismissed) == "true" {
		return "DISMISSED"
	}
	return r.State
}

// ListMergeRequestRefs lists the repo's open pull requests as cheap refs,
// newest-activity first, in one paginated list call — just IID/HeadSHA/UpdatedAt per
// row, with NO per-PR enrichment (that is GetMergeRequestSummary's job). opts.Limit
// caps the rows collected.
func (f *forgejo) ListMergeRequestRefs(ctx context.Context, projectID int64, opts ListMergeRequestsOptions) ([]MergeRequestRef, error) {
	c, err := f.newClient(ctx)
	if err != nil {
		return nil, err
	}
	slug, err := f.repoSlugFor(c, projectID)
	if err != nil {
		return nil, err
	}
	opt := gitea.ListPullRequestsOptions{
		ListOptions: gitea.ListOptions{Page: 1, PageSize: forgejoPerPage},
		State:       forgejoPRStateParam(opts.State),
		Sort:        "recentupdate",
	}
	if opts.Limit > 0 && opts.Limit < forgejoPerPage {
		opt.PageSize = opts.Limit
	}
	var out []MergeRequestRef
	for page := 0; ; {
		page++
		prs, resp, err := c.ListRepoPullRequests(slug.owner, slug.repo, opt)
		if err != nil {
			return nil, f.wrapErr("list merge requests", err)
		}
		for _, pr := range prs {
			if pr == nil {
				continue
			}
			ref := MergeRequestRef{IID: pr.Index}
			if pr.Head != nil {
				ref.HeadSHA = pr.Head.Sha
			}
			if pr.Updated != nil {
				ref.UpdatedAt = *pr.Updated
			}
			out = append(out, ref)
			if opts.Limit > 0 && len(out) >= opts.Limit {
				return out, nil
			}
		}
		if len(out) > maxForgeItems {
			return nil, f.wrapErr("list merge requests", forgePaginationCapErr("item", maxForgeItems))
		}
		if resp.NextPage == 0 {
			break
		}
		if page >= maxForgePages {
			return nil, f.wrapErr("list merge requests", forgePaginationCapErr("page", maxForgePages))
		}
		opt.Page = resp.NextPage
	}
	return out, nil
}

// GetMergeRequestSummary reads one PR's full neutral summary by iid via
// GetPullRequest, folding the same mergeRequestSummary mapping (incl. the !Mergeable
// conflicts and the raw-GET reviews fold). A 404 (PR absent / raced closed-and-purged)
// is mapped to ErrMergeRequestNotFound BEFORE wrapErr — the redactor would sever the
// Unwrap chain, and the sentinel carries no token material.
func (f *forgejo) GetMergeRequestSummary(ctx context.Context, projectID, iid int64) (MergeRequestSummary, error) {
	c, err := f.newClient(ctx)
	if err != nil {
		return MergeRequestSummary{}, err
	}
	slug, err := f.repoSlugFor(c, projectID)
	if err != nil {
		return MergeRequestSummary{}, err
	}
	pr, resp, err := c.GetPullRequest(slug.owner, slug.repo, iid)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			return MergeRequestSummary{}, ErrMergeRequestNotFound
		}
		return MergeRequestSummary{}, f.wrapErr("get merge request summary", err)
	}
	return f.mergeRequestSummary(ctx, slug, pr)
}

// mergeRequestSummary folds one gitea PullRequest (plus its reviews) into a neutral
// summary. State is Forgejo's PR lifecycle folded onto the MRState* vocabulary (see
// forgejoMRState).
func (f *forgejo) mergeRequestSummary(ctx context.Context, slug repoSlug, pr *gitea.PullRequest) (MergeRequestSummary, error) {
	conflicts := !pr.Mergeable
	s := MergeRequestSummary{
		IID:       pr.Index,
		Title:     pr.Title,
		Draft:     pr.Draft,
		Conflicts: &conflicts,
		State:     forgejoMRState(pr),
		WebURL:    pr.HTMLURL,
	}
	if pr.Poster != nil {
		s.Author = pr.Poster.UserName
	}
	if pr.Head != nil {
		s.SourceBranch = pr.Head.Ref
		s.HeadSHA = pr.Head.Sha
	}
	if pr.Base != nil {
		s.TargetBranch = pr.Base.Ref
	}
	if pr.Additions != nil {
		s.Additions = *pr.Additions
	}
	if pr.Deletions != nil {
		s.Deletions = *pr.Deletions
	}
	if pr.Created != nil {
		s.CreatedAt = *pr.Created
	}
	if pr.Updated != nil {
		s.UpdatedAt = *pr.Updated
	}
	decision, err := f.reviewDecision(ctx, slug, pr)
	if err != nil {
		return MergeRequestSummary{}, err
	}
	s.ReviewDecision = decision
	return s, nil
}

// reviewDecision reads a PR's reviews (raw GET on /pulls/{index}/reviews) and folds
// them with the shared D6 function. Forgejo
// review states map onto the fold's vocabulary: REQUEST_CHANGES → CHANGES_REQUESTED,
// APPROVED → APPROVED, REQUEST_REVIEW → a pending requested reviewer (counted, not a
// decision), and COMMENT/PENDING/UNKNOWN or a dismissed review → no decision.
//
// Each reviewer's latest decision-bearing review is picked BEFORE dismissals are
// applied: Forgejo can supersede an older decision without setting its dismissed flag
// (submitting a pending review clears only the older reviews' official flag), so an
// older live-looking decision must not resurface when the newer one is dismissed.
func (f *forgejo) reviewDecision(ctx context.Context, slug repoSlug, pr *gitea.PullRequest) (ReviewDecision, error) {
	body, err := f.rawGetLimited(ctx, fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews", slug.owner, slug.repo, pr.Index), forgejoReviewsBodyLimit)
	if err != nil {
		return ReviewNone, f.wrapErr("list pull request reviews", err)
	}
	var parsed []forgejoReview
	if err := json.Unmarshal(body, &parsed); err != nil {
		return ReviewNone, f.wrapErr("decode pull request reviews", err)
	}
	author := ""
	if pr.Poster != nil {
		author = pr.Poster.UserName
	}
	latest := forgejoLatestDecisionIndex(parsed)
	reviews := make([]reviewInput, 0, len(parsed))
	requested := 0
	for i, r := range parsed {
		login := ""
		if r.User != nil {
			login = r.User.Login
		}
		state := strings.ToUpper(strings.TrimSpace(r.effectiveState()))
		if forgejoIsDecision(r.State) && latest[strings.TrimSpace(login)] != i {
			state = "SUPERSEDED" // an older decision by this reviewer: no decision
		}
		switch state {
		case "REQUEST_REVIEW":
			requested++
		case "REQUEST_CHANGES":
			reviews = append(reviews, reviewInput{ReviewerLogin: login, State: "CHANGES_REQUESTED", SubmittedAt: r.SubmittedAt})
		case "APPROVED":
			reviews = append(reviews, reviewInput{ReviewerLogin: login, State: "APPROVED", SubmittedAt: r.SubmittedAt})
		default:
			// COMMENT / PENDING / UNKNOWN / DISMISSED carry no decision; the fold ignores them.
			reviews = append(reviews, reviewInput{ReviewerLogin: login, State: "COMMENTED", SubmittedAt: r.SubmittedAt})
		}
	}
	return foldReviewDecision(reviews, requested, author), nil
}

// forgejoIsDecision reports whether a raw Forgejo review state carries a decision.
func forgejoIsDecision(state string) bool {
	s := strings.ToUpper(strings.TrimSpace(state))
	return s == "APPROVED" || s == "REQUEST_CHANGES"
}

// forgejoLatestDecisionIndex maps each reviewer login to the index of their newest
// decision-bearing review by raw state, dismissed or not. Ties resolve to the later
// review in the slice, matching foldReviewDecision.
func forgejoLatestDecisionIndex(parsed []forgejoReview) map[string]int {
	latest := make(map[string]int, len(parsed))
	for i, r := range parsed {
		if r.User == nil || !forgejoIsDecision(r.State) {
			continue
		}
		login := strings.TrimSpace(r.User.Login)
		if prev, ok := latest[login]; ok && r.SubmittedAt.Before(parsed[prev].SubmittedAt) {
			continue
		}
		latest[login] = i
	}
	return latest
}

// ListMergeRequestReviews returns the PR's reviews (oldest-first) as neutral Review
// records for the detail view (PRD #1255 D6), reading the same /pulls/{index}/reviews
// raw endpoint reviewDecision folds. State is Forgejo's raw review state, except that
// a dismissed review reads DISMISSED (see effectiveState).
func (f *forgejo) ListMergeRequestReviews(ctx context.Context, projectID, mrIID int64) ([]Review, error) {
	c, err := f.newClient(ctx)
	if err != nil {
		return nil, err
	}
	slug, err := f.repoSlugFor(c, projectID)
	if err != nil {
		return nil, err
	}
	body, err := f.rawGetLimited(ctx, fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews", slug.owner, slug.repo, mrIID), forgejoReviewsBodyLimit)
	if err != nil {
		return nil, f.wrapErr("list pull request reviews", err)
	}
	var parsed []forgejoReview
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, f.wrapErr("decode pull request reviews", err)
	}
	out := make([]Review, 0, len(parsed))
	for _, r := range parsed {
		login := ""
		if r.User != nil {
			login = r.User.Login
		}
		out = append(out, Review{Author: login, State: r.effectiveState(), SubmittedAt: r.SubmittedAt})
	}
	return out, nil
}

// forgejoPRStateParam maps the neutral state onto gitea's StateType. The zero value
// and "opened" both mean open.
func forgejoPRStateParam(state string) gitea.StateType {
	switch state {
	case "closed":
		return gitea.StateClosed
	case "all":
		return gitea.StateAll
	default:
		return gitea.StateOpen
	}
}

// ListChecks returns the checks for a sha: the commit's external statuses
// (ListStatuses) plus the Actions jobs of every run on that sha, deduped by name
// (Actions jobs win). A 404 from the Actions runs endpoint (feature absent) is
// treated as "no Actions checks", so the external statuses still return.
func (f *forgejo) ListChecks(ctx context.Context, projectID int64, sha string) ([]Check, error) {
	c, err := f.newClient(ctx)
	if err != nil {
		return nil, err
	}
	slug, err := f.repoSlugFor(c, projectID)
	if err != nil {
		return nil, err
	}
	byName := map[string]struct{}{}
	var out []Check

	// Actions jobs across the runs on this sha.
	jobChecks, err := f.actionChecksForSHA(ctx, c, slug, sha)
	if err != nil {
		return nil, err
	}
	for _, ck := range jobChecks {
		if ck.Name == "" {
			continue
		}
		if _, dup := byName[ck.Name]; dup {
			continue
		}
		byName[ck.Name] = struct{}{}
		out = append(out, ck)
	}

	// External commit statuses.
	statusOpt := gitea.ListStatusesOption{ListOptions: gitea.ListOptions{Page: 1, PageSize: forgejoPerPage}}
	wrap := func(e error) error { return f.wrapErr("list checks", e) }
	statusChecks, err := paginate(wrap, func(page int) ([]Check, int, error) {
		statusOpt.Page = page
		statuses, resp, err := c.ListStatuses(slug.owner, slug.repo, sha, statusOpt)
		if err != nil {
			return nil, 0, err
		}
		var items []Check
		for _, st := range statuses {
			if st == nil {
				continue
			}
			items = append(items, checkFromForgejoStatus(st))
		}
		next := 0
		if resp != nil {
			next = resp.NextPage
		}
		return items, next, nil
	})
	if err != nil {
		return nil, err
	}
	for _, ck := range statusChecks {
		if ck.Name == "" {
			continue
		}
		if _, dup := byName[ck.Name]; dup {
			continue
		}
		byName[ck.Name] = struct{}{}
		out = append(out, ck)
	}
	return out, nil
}

// actionChecksForSHA collects the Actions jobs of every run whose head is sha and
// maps each to a neutral Check. It uses the already-resolved client and slug (never
// re-resolving through the projectID) and reads each run's jobs via
// ListRepoActionRunJobs. A 404 on the runs endpoint (Actions unavailable on this
// server) yields no Actions checks rather than an error, so a repo with only
// external statuses still reports them.
func (f *forgejo) actionChecksForSHA(_ context.Context, c *gitea.Client, slug repoSlug, sha string) ([]Check, error) {
	runsOpt := gitea.ListRepoActionRunsOptions{
		ListOptions: gitea.ListOptions{Page: 1, PageSize: forgejoPerPage},
		HeadSHA:     sha,
	}
	var out []Check
	for page := 0; ; {
		page++
		runsOpt.Page = page
		runs, resp, err := c.ListRepoActionRuns(slug.owner, slug.repo, runsOpt)
		if err != nil {
			if resp != nil && resp.StatusCode == http.StatusNotFound {
				return out, nil
			}
			return nil, f.wrapErr("list checks", err)
		}
		if runs != nil {
			for _, r := range runs.WorkflowRuns {
				if r == nil {
					continue
				}
				jobChecks, err := f.actionRunJobChecks(c, slug, r.ID)
				if err != nil {
					return nil, err
				}
				out = append(out, jobChecks...)
			}
		}
		if len(out) > maxForgeItems {
			return nil, f.wrapErr("list checks", forgePaginationCapErr("item", maxForgeItems))
		}
		next := 0
		if resp != nil {
			next = resp.NextPage
		}
		if next == 0 {
			break
		}
		if page >= maxForgePages {
			return nil, f.wrapErr("list checks", forgePaginationCapErr("page", maxForgePages))
		}
	}
	return out, nil
}

// actionRunJobChecks maps one run's Actions jobs to neutral Checks, fully paginated.
func (f *forgejo) actionRunJobChecks(c *gitea.Client, slug repoSlug, runID int64) ([]Check, error) {
	opt := gitea.ListRepoActionJobsOptions{ListOptions: gitea.ListOptions{Page: 1, PageSize: forgejoPerPage}}
	wrap := func(e error) error { return f.wrapErr("list checks", e) }
	return paginate(wrap, func(page int) ([]Check, int, error) {
		opt.Page = page
		jobs, resp, err := c.ListRepoActionRunJobs(slug.owner, slug.repo, runID, opt)
		if err != nil {
			return nil, 0, err
		}
		var items []Check
		if jobs != nil {
			for _, j := range jobs.Jobs {
				if j == nil {
					continue
				}
				items = append(items, checkFromForgejoJob(j))
			}
		}
		next := 0
		if resp != nil {
			next = resp.NextPage
		}
		return items, next, nil
	})
}

// checkFromForgejoJob maps a Forgejo Actions job to a neutral Check. Source is empty
// (a native Actions job has no reporting app slug).
func checkFromForgejoJob(j *gitea.ActionWorkflowJob) Check {
	status, conclusion := forgejoActionStatusToCheck(j.Status)
	return Check{
		Name:        j.Name,
		Status:      status,
		Conclusion:  conclusion,
		WebURL:      j.HTMLURL,
		StartedAt:   j.StartedAt,
		CompletedAt: j.CompletedAt,
	}
}

// checkFromForgejoStatus maps a Forgejo commit status to a neutral Check
// (Source="status").
func checkFromForgejoStatus(s *gitea.Status) Check {
	status, conclusion := forgejoCommitStatusToCheck(string(s.State))
	c := Check{
		Name:        s.Context,
		Status:      status,
		Conclusion:  conclusion,
		Description: s.Description,
		WebURL:      s.TargetURL,
		StartedAt:   s.Created,
		Source:      "status",
	}
	if status == "completed" {
		c.CompletedAt = s.Updated
	}
	return c
}

// forgejoActionStatusToCheck folds a Forgejo Actions status enum (unknown|waiting|
// running|success|failure|cancelled|skipped|blocked) into the neutral (status,
// conclusion) pair.
func forgejoActionStatusToCheck(raw string) (status, conclusion string) {
	switch raw {
	case "waiting", "blocked", "queued", "pending":
		return "queued", ""
	case "running", "in_progress":
		return "in_progress", ""
	case "success":
		return "completed", "success"
	case "failure", "error":
		return "completed", "failure"
	case "cancelled", "canceled":
		return "completed", "cancelled"
	case "skipped":
		return "completed", "skipped"
	default:
		return "completed", "neutral"
	}
}

// forgejoCommitStatusToCheck folds a Forgejo CommitStatusState (pending|success|
// error|failure|warning|skipped) into the neutral (status, conclusion) pair. A
// "warning" is attention (a human should look), not a failure.
func forgejoCommitStatusToCheck(state string) (status, conclusion string) {
	switch state {
	case "pending":
		return "in_progress", ""
	case "success":
		return "completed", "success"
	case "failure", "error":
		return "completed", "failure"
	case "warning":
		return "completed", "action_required"
	case "skipped":
		return "completed", "skipped"
	default:
		return "completed", state
	}
}

// ListWorkflowRuns returns the repo's Actions runs as neutral runs, newest-first
// (the runs endpoint returns id-desc), one page bounded by opts.Limit. A 404 (the
// Actions API is absent on this server version) returns ErrForgeVersionUnsupported —
// the honest "not available on this forge version" degrade path (D5) — rather than a
// guess.
func (f *forgejo) ListWorkflowRuns(ctx context.Context, projectID int64, opts ListWorkflowRunsOptions) ([]WorkflowRun, error) {
	c, err := f.newClient(ctx)
	if err != nil {
		return nil, err
	}
	slug, err := f.repoSlugFor(c, projectID)
	if err != nil {
		return nil, err
	}
	ctx = markCIJSON(ctx)
	c, err = f.newClient(ctx)
	if err != nil {
		return nil, err
	}
	pageSize := forgejoPerPage
	if opts.Limit > 0 && opts.Limit < pageSize {
		pageSize = opts.Limit
	}
	opt := gitea.ListRepoActionRunsOptions{
		ListOptions: gitea.ListOptions{Page: 1, PageSize: pageSize},
		Branch:      opts.Branch,
		Event:       opts.Event,
		Status:      opts.Status,
	}
	runs, resp, err := c.ListRepoActionRuns(slug.owner, slug.repo, opt)
	err = ciReadError(ctx, err)
	if err != nil {
		if !errors.Is(err, ErrCIReadBudget) && resp != nil && resp.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("forgejo: list workflow runs: actions API not available on this server version: %w", ErrForgeVersionUnsupported)
		}
		return nil, f.wrapErr("list workflow runs", err)
	}
	out := []WorkflowRun{}
	if runs != nil {
		if b := ciBudget(ctx); b != nil && len(runs.WorkflowRuns) > pageSize {
			return nil, b.fail("oversized workflow page")
		}
		for _, r := range runs.WorkflowRuns {
			if r == nil {
				if b := ciBudget(ctx); b != nil {
					return nil, b.fail("invalid workflow identity")
				}
				continue
			}
			out = append(out, toForgejoWorkflowRun(r))
			if opts.Limit > 0 && len(out) >= opts.Limit {
				break
			}
		}
	}
	return validateCIWorkflows(ctx, out)
}

// GetWorkflowRun returns one Actions run's header (the neutral WorkflowRun) by its
// Forgejo run id, for the `ci` drill-in. Mirrors ListWorkflowRuns' client/slug
// prelude and reuses toForgejoWorkflowRun so the mapping stays identical to the list
// rows.
//
// A 404 on this single GET is ambiguous: the Actions API may be absent (old server),
// or the run id may simply not exist (deleted, stale). It is resolved by probing the
// runs list, whose 404 does mean "no Actions API" (issue #1343): a 404 there degrades
// to ErrForgeVersionUnsupported; otherwise the run is missing and the original error
// surfaces as a plain redacted forge error, as the GitHub and GitLab drivers do.
func (f *forgejo) GetWorkflowRun(ctx context.Context, projectID, runID int64) (WorkflowRun, error) {
	c, err := f.newClient(ctx)
	if err != nil {
		return WorkflowRun{}, err
	}
	slug, err := f.repoSlugFor(c, projectID)
	if err != nil {
		return WorkflowRun{}, err
	}
	ctx = markCIJSON(ctx)
	c, err = f.newClient(ctx)
	if err != nil {
		return WorkflowRun{}, err
	}
	run, resp, err := c.GetRepoActionRun(slug.owner, slug.repo, runID)
	err = ciReadError(ctx, err)
	if err != nil {
		if !errors.Is(err, ErrCIReadBudget) && resp != nil && resp.StatusCode == http.StatusNotFound && forgejoActionsAPIAbsent(c, slug) {
			if budgetErr := ciReadError(ctx, nil); budgetErr != nil {
				return WorkflowRun{}, budgetErr
			}
			return WorkflowRun{}, fmt.Errorf("forgejo: get workflow run: actions API not available on this server version: %w", ErrForgeVersionUnsupported)
		}
		return WorkflowRun{}, f.wrapErr("get workflow run", ciReadError(ctx, err))
	}
	if run == nil {
		return WorkflowRun{}, validateCIWorkflow(ctx, WorkflowRun{})
	}
	mapped := toForgejoWorkflowRun(run)
	if err := validateCIWorkflow(ctx, mapped); err != nil {
		return WorkflowRun{}, err
	}
	return mapped, nil
}

// forgejoActionsAPIAbsent reports whether the repo's Actions runs list 404s, the
// signal ListWorkflowRuns already treats as "no Actions API on this server version".
// Any other outcome (success, or a different error) means the API exists as far as
// can be told, so the caller does not claim the version degrade.
func forgejoActionsAPIAbsent(c *gitea.Client, slug repoSlug) bool {
	_, resp, err := c.ListRepoActionRuns(slug.owner, slug.repo, gitea.ListRepoActionRunsOptions{
		ListOptions: gitea.ListOptions{Page: 1, PageSize: 1},
	})
	return err != nil && resp != nil && resp.StatusCode == http.StatusNotFound
}

// toForgejoWorkflowRun maps a gitea Actions run to the neutral WorkflowRun. Forgejo
// has no separate workflow-name field, so Name is the workflow file Path; Title is
// the run's display title. The run's Status carries the terminal state (never
// "completed"), so a consumer collapses Status/Conclusion exactly as for Check.
func toForgejoWorkflowRun(r *gitea.ActionWorkflowRun) WorkflowRun {
	wr := WorkflowRun{
		ID:          r.ID,
		WorkflowKey: r.Path,
		Name:        r.Path,
		Number:      r.RunNumber,
		Event:       r.Event,
		Branch:      r.HeadBranch,
		SHA:         r.HeadSha,
		Status:      r.Status,
		Conclusion:  r.Conclusion,
		Title:       r.DisplayTitle,
		WebURL:      r.HTMLURL,
		CreatedAt:   r.StartedAt,
		UpdatedAt:   r.CompletedAt,
		StartedAt:   r.StartedAt,
	}
	switch {
	case r.Actor != nil:
		wr.Actor = r.Actor.UserName
	case r.TriggerActor != nil:
		wr.Actor = r.TriggerActor.UserName
	}
	return wr
}
