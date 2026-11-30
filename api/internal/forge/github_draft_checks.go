package forge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const draftCheckPageLimit = 3

type githubDraftCheckRun struct {
	ID           int64
	HeadSHA      string `json:"head_sha"`
	Name         string
	Status       string
	Conclusion   string
	App          json.RawMessage
	PullRequests []*struct {
		ID, Number int64
		Head, Base *githubDraftSide
	} `json:"pull_requests"`
}

func (g *github) ListDraftCheckRuns(ctx context.Context, repo DraftRepository, headSHA string) ([]DraftCheckRun, error) {
	if !isCommitSHA(headSHA) {
		return nil, ErrDraftEvidence
	}
	r, err := g.draftRoute(ctx, repo)
	if err != nil {
		return nil, err
	}
	path := "repos/" + r.FullName + "/commits/" + headSHA + "/check-runs"
	runs, err := g.draftCheckPages(ctx, path, headSHA)
	if err != nil {
		return nil, err
	}
	// Recheck the routing after collecting the pages for this repo.
	after, err := g.draftRoute(ctx, repo)
	if err != nil {
		return nil, err
	}
	if after.FullName != r.FullName {
		return nil, ErrDraftEvidence
	}
	return runs, nil
}

func (g *github) draftCheckPages(ctx context.Context, path, headSHA string) ([]DraftCheckRun, error) {
	const limit = draftCheckPageLimit * githubPerPage
	// Each page is a separate read. The pagination checks detect some changes
	// during traversal, while the forge can still change between reads.
	// The latest-only view can hide same-name runs with different PR associations.
	query := url.Values{"filter": {"all"}, "per_page": {strconv.Itoa(githubPerPage)}}
	total, knownLast := -1, 0
	seen := make(map[int64]bool)
	return paginateLimits(func(err error) error { return err }, func(page int) ([]DraftCheckRun, int, error) {
		query.Set("page", strconv.Itoa(page))
		var payload struct {
			TotalCount *int                   `json:"total_count"`
			CheckRuns  []*githubDraftCheckRun `json:"check_runs"`
		}
		h, err := g.draftREST(ctx, http.MethodGet, path+"?"+query.Encode(), nil, http.StatusOK, draftPageBytes, &payload)
		if err != nil {
			return nil, 0, err
		}
		next, err := draftNextPage(h, page, &knownLast)
		if err != nil || payload.TotalCount == nil || payload.CheckRuns == nil ||
			len(payload.CheckRuns) > githubPerPage || (next != 0 && len(payload.CheckRuns) == 0) {
			return nil, 0, ErrDraftEvidence
		}
		count := len(seen) + len(payload.CheckRuns)
		if *payload.TotalCount > limit || knownLast > draftCheckPageLimit ||
			(total >= 0 && *payload.TotalCount != total) ||
			(next == 0 && count != *payload.TotalCount) ||
			(next != 0 && count >= *payload.TotalCount) {
			return nil, 0, ErrDraftEvidence
		}
		total = *payload.TotalCount
		rows := make([]DraftCheckRun, 0, len(payload.CheckRuns))
		for _, raw := range payload.CheckRuns {
			row, err := raw.evidence(headSHA)
			if err != nil || seen[row.ID] {
				return nil, 0, ErrDraftEvidence
			}
			seen[row.ID] = true
			rows = append(rows, row)
		}
		return rows, next, nil
	}, limit, draftCheckPageLimit, nil)
}

func (r *githubDraftCheckRun) evidence(headSHA string) (DraftCheckRun, error) {
	if r == nil || r.ID <= 0 || r.HeadSHA != headSHA || len(r.App) == 0 ||
		strings.TrimSpace(r.Name) == "" || strings.TrimSpace(r.Status) == "" ||
		(r.Status == "completed" && strings.TrimSpace(r.Conclusion) == "") || r.PullRequests == nil {
		return DraftCheckRun{}, ErrDraftEvidence
	}
	var app struct{ ID int64 }
	if string(r.App) != "null" {
		if err := json.Unmarshal(r.App, &app); err != nil || app.ID <= 0 {
			return DraftCheckRun{}, ErrDraftEvidence
		}
	}
	run := DraftCheckRun{
		ID: r.ID, HeadSHA: r.HeadSHA, AppID: app.ID, Name: r.Name,
		Status: r.Status, Conclusion: r.Conclusion,
		PullRequests: make([]DraftCheckPullRequest, 0, len(r.PullRequests)),
	}
	for _, pr := range r.PullRequests {
		if pr == nil || pr.ID <= 0 || pr.Number <= 0 ||
			!validDraftCheckSide(pr.Head) || !validDraftCheckSide(pr.Base) {
			return DraftCheckRun{}, ErrDraftEvidence
		}
		run.PullRequests = append(run.PullRequests, DraftCheckPullRequest{
			ID: pr.ID, IID: pr.Number, SourceRepositoryID: pr.Head.Repo.ID, TargetRepositoryID: pr.Base.Repo.ID,
			SourceRef: "refs/heads/" + pr.Head.Ref, TargetRef: "refs/heads/" + pr.Base.Ref,
			HeadSHA: pr.Head.SHA, BaseSHA: pr.Base.SHA,
		})
	}
	return run, nil
}

func validDraftCheckSide(side *githubDraftSide) bool {
	if side == nil || side.Repo == nil || side.Repo.ID <= 0 || !isCommitSHA(side.SHA) {
		return false
	}
	_, ok := draftBranch("refs/heads/" + side.Ref)
	return ok
}
