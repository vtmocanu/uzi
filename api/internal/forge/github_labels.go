package forge

// github_labels.go is the GitHub label seam: ListLabels, listRepoLabels,
// EnsureLabels, UpdateIssueLabels, and ListIssueLabelEvents.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	gh "github.com/google/go-github/v92/github"
	"github.com/google/uuid"
)

func (g *github) ListLabels(ctx context.Context, projectID int64) ([]Label, error) {
	slug, err := g.repoSlugFor(ctx, projectID)
	if err != nil {
		return nil, err
	}
	labels, err := g.listRepoLabels(ctx, slug)
	if err != nil {
		return nil, err
	}
	out := make([]Label, 0, len(labels))
	for _, l := range labels {
		if l != nil {
			out = append(out, Label{Name: l.Name, Color: l.Color, NodeID: l.NodeID})
		}
	}
	return out, nil
}

func (g *github) listBoundedLabels(ctx context.Context, repoPath string) ([]Label, error) {
	labels, err := githubDraftPages[*gh.Label](ctx, g, repoPath+"/labels", url.Values{})
	if err != nil {
		return nil, err
	}
	out := make([]Label, 0, len(labels))
	for _, l := range labels {
		if l == nil || l.Name == "" {
			return nil, ErrDraftEvidence
		}
		out = append(out, Label{Name: l.Name, Color: l.Color, NodeID: l.NodeID})
	}
	return out, nil
}

// listRepoLabels returns every label on a repo, paginated internally. GitHub
// (unlike Forgejo) keys label writes by NAME, so the driver needs no name→id
// resolution for EnsureLabels' missing-set computation.
func (g *github) listRepoLabels(ctx context.Context, slug repoSlug) ([]*gh.Label, error) {
	opt := &gh.ListOptions{PerPage: githubPerPage}
	wrap := func(e error) error { return g.wrapErr("list labels", e) }
	return paginate(wrap, func(page int) ([]*gh.Label, int, error) {
		opt.Page = page
		state := newResponseLimitState(draftPageBytes)
		labels, resp, err := g.client.Issues.ListLabels(withResponseLimit(ctx, state), slug.owner, slug.repo, opt)
		if state.overflow.Load() {
			return nil, 0, state.err()
		}
		if err != nil {
			return nil, 0, err
		}
		return labels, resp.NextPage, nil
	})
}

func (g *github) EnsureLabels(ctx context.Context, projectID int64, labels []Label) error {
	slug, err := g.repoSlugFor(ctx, projectID)
	if err != nil {
		return err
	}
	existing, err := g.listRepoLabels(ctx, slug)
	if err != nil {
		return err
	}
	have := make(map[string]struct{}, len(existing))
	for _, l := range existing {
		if l != nil {
			have[l.Name] = struct{}{}
		}
	}
	for _, l := range labels {
		if _, ok := have[l.Name]; ok {
			continue
		}
		// GitHub requires a 6-hex color with NO leading '#'; uzi's callers pass
		// "#rrggbb", so strip the '#' and default an empty one.
		color := strings.TrimPrefix(l.Color, "#")
		if color == "" {
			color = githubDefaultLabelColor
		}
		req := gh.CreateIssueLabelRequest{Name: l.Name, Color: &color}
		if _, _, err := g.client.Issues.CreateLabel(ctx, slug.owner, slug.repo, req); err != nil {
			return g.wrapErr(fmt.Sprintf("create label %q", l.Name), err)
		}
	}
	return nil
}

func (g *github) UpdateIssueLabels(ctx context.Context, projectID, issueIID int64, add, remove []string) error {
	if len(add) == 0 && len(remove) == 0 {
		return nil
	}
	slug, err := g.repoSlugFor(ctx, projectID)
	if err != nil {
		return err
	}
	num, err := ghNum(issueIID)
	if err != nil {
		return g.wrapErr("update issue labels", err)
	}
	// Apply the delta without replacing a stale snapshot of unrelated labels.
	// This is non-atomic: a failed removal or addition leaves earlier removals
	// applied, with no compensation. Additions run last, so overlap adds win.
	// Each supplied removal gets one DELETE and at most one verification Get;
	// the first failure aborts the remaining delta. Requests use the client timeout
	// and caller context. The Forge interface is unchanged.
	for _, name := range remove {
		_, err := g.client.Issues.RemoveLabelForIssue(ctx, slug.owner, slug.repo, num, url.PathEscape(name))
		if err == nil {
			continue
		}
		// Inspect the raw status before wrapErr redacts the error chain. A 404
		// alone cannot distinguish an absent label from an unreadable issue.
		var responseErr *gh.ErrorResponse
		if errors.As(err, &responseErr) && responseErr.Response != nil && responseErr.Response.StatusCode == http.StatusNotFound {
			issue, _, readErr := g.client.Issues.Get(ctx, slug.owner, slug.repo, num)
			if readErr == nil && issue != nil && issue.GetNumber() == num {
				present := false
				for _, label := range issue.Labels {
					if label != nil && label.Name == name {
						present = true
						break
					}
				}
				if !present {
					continue
				}
			}
		}
		return g.wrapErr(fmt.Sprintf("update issue labels: remove %q", name), err)
	}
	if len(add) > 0 {
		if _, _, err := g.client.Issues.AddLabelsToIssue(ctx, slug.owner, slug.repo, num, add); err != nil {
			return g.wrapErr("update issue labels: add", err)
		}
	}
	return nil
}

func (g *github) ListIssueLabelEvents(ctx context.Context, projectID, issueIID int64) ([]LabelEvent, error) {
	slug, err := g.repoSlugFor(ctx, projectID)
	if err != nil {
		return nil, err
	}
	// GET /issues/{n}/events is well-typed in go-github (unlike Forgejo's timeline,
	// which needed a hand-parse): each IssueEvent carries event, actor, created_at,
	// and a single label object. "labeled"→add, "unlabeled"→remove; other events are
	// skipped. Chronological (oldest first), matching the GitLab driver. Paginated.
	num, err := ghNum(issueIID)
	if err != nil {
		return nil, g.wrapErr("list issue label events", err)
	}
	opt := &gh.ListOptions{PerPage: githubPerPage}
	wrap := func(e error) error { return g.wrapErr("list issue label events", e) }
	return paginate(wrap, func(page int) ([]LabelEvent, int, error) {
		opt.Page = page
		events, resp, err := g.client.Issues.ListIssueEvents(ctx, slug.owner, slug.repo, num, opt)
		if err != nil {
			return nil, 0, err
		}
		var items []LabelEvent
		for _, e := range events {
			if e == nil {
				continue
			}
			var action string
			switch e.GetEvent() {
			case "labeled":
				action = "add"
			case "unlabeled":
				action = "remove"
			default:
				continue
			}
			ev := LabelEvent{
				ID:        e.GetID(),
				Action:    action,
				CreatedAt: e.GetCreatedAt().Time,
			}
			if l := e.GetLabel(); l != nil {
				ev.LabelName = l.Name
			}
			if a := e.GetActor(); a != nil {
				ev.Username = a.GetLogin()
			}
			items = append(items, ev)
		}
		return items, resp.NextPage, nil
	})
}

// AddEvaluationLabel applies an existing label by its immutable GraphQL ID.
// If it is deleted between the list and mutation, GitHub can only reject that
// ID. The mutation has no path that creates a repository label.
func (g *github) AddEvaluationLabel(ctx context.Context, repo DraftRepository, expected DraftMergeRequest) error {
	if !expected.Draft || expected.State != MRStateOpened || expected.Merged ||
		expected.PublicationID == uuid.Nil || expected.SourceRepositoryID != repo.ID || expected.TargetRepositoryID != repo.ID {
		return ErrDraftEvidence
	}
	r, err := g.draftRoute(ctx, repo)
	if err != nil {
		return err
	}
	labels, err := g.listBoundedLabels(ctx, "repos/"+r.FullName)
	if err != nil {
		return err
	}
	var id string
	for _, label := range labels {
		if label.Name != evaluationLabel {
			continue
		}
		if id != "" || label.NodeID == "" {
			return ErrDraftEvidence
		}
		id = label.NodeID
	}
	if id == "" {
		return nil
	}
	pr, err := g.getDraftAt(ctx, repo, r, expected.IID)
	if err != nil {
		return err
	}
	if !sameDraftEvidence(pr, expected) {
		return ErrDraftEvidence
	}
	return g.addDraftLabelByID(ctx, pr.NodeID, id)
}
