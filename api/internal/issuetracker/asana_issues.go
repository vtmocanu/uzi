package issuetracker

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/issuesource"
)

const (
	// taskListFields is what a listing asks of each task: no notes, so a pass stays small.
	taskListFields = "gid,name,completed,modified_at,permalink_url,created_by.gid,workspace.gid," +
		"memberships.project.gid,memberships.section.gid,memberships.section.name,tags.gid,tags.name"
	// taskFields adds the plain-text body. The driver never reads html_notes (PRD #4765 A11).
	taskFields = taskListFields + ",notes"
	// storyFields is what the comment listing asks of each story.
	storyFields = "gid,resource_subtype,created_at,created_by.gid,text"
	// commentSubtype marks a story a person wrote; every other story is Asana's own log.
	commentSubtype = "comment_added"
)

// inBoundProject reports whether the task is a member of the bound project.
func (a *asana) inBoundProject(t asTask) bool {
	return a.membership(t) != nil
}

// membership returns the task's membership in the bound project, or nil.
func (a *asana) membership(t asTask) *asMembership {
	for i := range t.Memberships {
		if m := &t.Memberships[i]; m.Project != nil && m.Project.GID == a.project.ID {
			return m
		}
	}
	return nil
}

// inWorkspace reports whether the task is confirmed to lie in the connection's workspace
// (PRD #4765 SA2); a response that does not say is not.
func (a *asana) inWorkspace(t asTask) bool {
	return t.Workspace != nil && t.Workspace.GID == a.workspace
}

// checkTask refuses a task whose gid is not well formed or that carries more nested
// entries than the ceiling allows; those gids end up in request paths and stored rows.
func (a *asana) checkTask(t asTask) error {
	if !ValidIDFor(KindAsana, t.GID) {
		return a.fail("asana: task with a malformed id in the response")
	}
	if len(t.Tags) > maxNestedItems || len(t.Memberships) > maxNestedItems {
		return a.fail("asana: a task carries more nested entries than the ceiling allows")
	}
	for _, tag := range t.Tags {
		if !ValidIDFor(KindAsana, tag.GID) {
			return a.fail("asana: task tag with a malformed id in the response")
		}
	}
	return nil
}

// toIssue maps a wire task, already known to be in the bound project and workspace, to
// the neutral type under number iid. Its labels follow the read side of the tag rules: the
// eligibility tag by gid under the stored name, any other tag under its own name when
// labelNameProblem allows it and it does not borrow the eligibility name.
func (a *asana) toIssue(t asTask, iid int64) forge.Issue {
	issue := forge.Issue{
		IID:         iid,
		Title:       t.Name,
		State:       string(forge.StateOpened),
		Labels:      make([]string, 0, len(t.Tags)),
		Description: t.Notes,
		WebURL:      a.safePermalink(t.PermalinkURL),
		UpdatedAt:   parseAsanaTime(t.ModifiedAt),
		Assignees:   []int64{},
	}
	if t.isCompleted() {
		issue.State = string(forge.StateClosed)
	}
	if t.CreatedBy != nil && ValidIDFor(KindAsana, t.CreatedBy.GID) {
		issue.Author = t.CreatedBy.GID
	}
	for _, tag := range t.Tags {
		name := a.labelName(tag)
		if !labelNameProblem(name) && !slices.Contains(issue.Labels, name) {
			issue.Labels = append(issue.Labels, name)
		}
	}
	return issue
}

// stateName is the State a task is in: Completed once completed, else its section in the
// bound project (never another project's), "" when it has none or the name is refused.
func (a *asana) stateName(t asTask) string {
	if t.isCompleted() {
		return completedStateName
	}
	if m := a.membership(t); m != nil && m.Section != nil && !stateNameProblem(m.Section.Name) {
		return m.Section.Name
	}
	return ""
}

// ListIssues implements forge.IssueTracker. It lists the bound project's tasks that carry
// every requested tag name (the eligibility tag when none is given), and it only resolves
// numbers: a task with none is left out, so a read on behalf of an agent, a digest or a
// findings check never writes a row (PRD #4765 A1, A7).
func (a *asana) ListIssues(ctx context.Context, projectID int64, opts forge.ListIssuesOptions) ([]forge.Issue, error) {
	stated, err := a.list(ctx, projectID, opts, false)
	if err != nil {
		return nil, err
	}
	out := make([]forge.Issue, 0, len(stated))
	for _, s := range stated {
		out = append(out, s.Issue)
	}
	return out, nil
}

// ListIssuesWithState implements issuesource.IssueStateLister. It is the listing the
// linked sync runs, and with CreateIssue the only place a task is numbered (PRD #4765
// A1): every task of the bound project that carries the tag gets its number here. A task
// that left the project is filtered out before it is numbered.
func (a *asana) ListIssuesWithState(ctx context.Context, projectID int64, opts forge.ListIssuesOptions) ([]issuesource.StatedIssue, error) {
	return a.list(ctx, projectID, opts, true)
}

// list pages the bound tag for eligibility queries. For ordinary labels alone
// it pages every tag named by the first label, sharing the paging ceilings
// across tags before filtering tasks or dropping duplicates.
func (a *asana) list(ctx context.Context, projectID int64, opts forge.ListIssuesOptions, allocate bool) ([]issuesource.StatedIssue, error) {
	if err := a.requireProject(projectID); err != nil {
		return nil, err
	}
	if err := a.requireWorkspace(); err != nil {
		return nil, err
	}
	if err := a.checkLabelNames(opts.Labels); err != nil {
		return nil, err
	}
	tagIDs, err := a.listingTagGIDs(ctx, opts.Labels)
	if err != nil {
		return nil, err
	}
	var matched []asTask
	seen := map[string]bool{}
	visit := func(page []asTask) bool {
		for _, t := range page {
			if a.matches(t, opts) && !seen[t.GID] {
				seen[t.GID] = true
				matched = append(matched, t)
			}
		}
		return false
	}
	var totals asanaPageTotals
	for _, id := range tagIDs {
		if err := asanaPages(ctx, a, &totals, []string{"tags", id, "tasks"}, url.Values{"opt_fields": {taskListFields}}, visit); err != nil {
			return nil, err
		}
	}
	for _, t := range matched {
		if err := a.checkTask(t); err != nil {
			return nil, err
		}
	}
	gids := make([]string, 0, len(matched))
	for _, t := range matched {
		gids = append(gids, t.GID)
	}
	var numbers map[string]int64
	switch {
	case len(gids) == 0:
		numbers = map[string]int64{}
	case allocate:
		numbers, err = a.refs.Numbers(ctx, gids)
	default:
		numbers, err = a.refs.Lookup(ctx, gids)
	}
	if err != nil {
		return nil, a.red.error(err)
	}
	type numbered struct {
		task asTask
		iid  int64
	}
	var kept []numbered
	for _, t := range matched {
		if iid := numbers[t.GID]; iid >= 1 {
			kept = append(kept, numbered{t, iid})
		} else if allocate {
			return nil, a.fail("asana: a task was not given a number")
		}
	}
	slices.SortStableFunc(kept, func(x, y numbered) int {
		return cmp.Or(parseAsanaTime(x.task.ModifiedAt).Compare(parseAsanaTime(y.task.ModifiedAt)), cmp.Compare(x.iid, y.iid))
	})
	if opts.Limit > 0 && len(kept) > opts.Limit {
		kept = kept[:opts.Limit]
	}
	out := make([]issuesource.StatedIssue, 0, len(kept))
	for _, k := range kept {
		out = append(out, issuesource.StatedIssue{Issue: a.toIssue(k.task, k.iid), State: a.stateName(k.task)})
	}
	return out, nil
}

func (a *asana) listingTagGIDs(ctx context.Context, labels []string) ([]string, error) {
	if len(labels) == 0 || slices.Contains(labels, a.eligibility.Name) {
		return []string{a.eligibility.ID}, nil
	}
	tags, err := a.workspaceTags(ctx)
	if err != nil {
		return nil, err
	}
	var ids []string
	seen := map[string]bool{}
	for _, tag := range tags {
		if a.labelName(tag) == labels[0] && !seen[tag.GID] {
			seen[tag.GID] = true
			ids = append(ids, tag.GID)
		}
	}
	return ids, nil
}

// matches is the client-side filter of a listing: the task is in the connection's
// workspace and the bound project, carries every requested label, and matches
// the state and the update instant.
func (a *asana) matches(t asTask, opts forge.ListIssuesOptions) bool {
	if !a.inWorkspace(t) || !a.inBoundProject(t) {
		return false
	}
	for _, l := range opts.Labels {
		if !slices.ContainsFunc(t.Tags, func(tag asRef) bool { return a.labelName(tag) == l }) {
			return false
		}
	}
	switch opts.State {
	case forge.StateOpened:
		if t.isCompleted() {
			return false
		}
	case forge.StateClosed:
		if !t.isCompleted() {
			return false
		}
	}
	return opts.UpdatedAfter == nil || !parseAsanaTime(t.ModifiedAt).Before(*opts.UpdatedAfter)
}

// taskGID resolves the repo-local number. An unknown number or a different
// forge project is refused before contacting Asana.
func (a *asana) taskGID(ctx context.Context, projectID, issueIID int64) (string, error) {
	if err := a.requireProject(projectID); err != nil {
		return "", err
	}
	if err := a.requireWorkspace(); err != nil {
		return "", err
	}
	notFound := func(err error) (string, error) { return "", &forge.IssueNotFoundError{Err: err} }
	if issueIID <= 0 {
		return notFound(a.fail("asana: issue number %d is out of range", issueIID))
	}
	gid, err := a.refs.External(ctx, issueIID)
	if errors.Is(err, ErrTaskRefNotFound) {
		return notFound(a.fail("asana: issue number %d is unknown", issueIID))
	}
	if err != nil {
		return "", a.red.error(err)
	}
	if !ValidIDFor(KindAsana, gid) {
		return "", a.fail("asana: stored task id is malformed")
	}
	return gid, nil
}

func (a *asana) resolveTask(ctx context.Context, projectID, issueIID int64, fields string) (asTask, error) {
	gid, err := a.taskGID(ctx, projectID, issueIID)
	if err != nil {
		return asTask{}, err
	}
	return a.readTask(ctx, gid, fields)
}

// readTask requires a current membership in the bound project and workspace
// (A4). It runs again before replaying a per-task write after a 429.
func (a *asana) readTask(ctx context.Context, gid, fields string) (asTask, error) {
	notFound := func(err error) (asTask, error) { return asTask{}, &forge.IssueNotFoundError{Err: err} }
	var out asData[asTask]
	status, _, err := a.do(ctx, asCall{
		path:  []string{"tasks", gid},
		query: url.Values{"opt_fields": {fields}},
		limit: objectBytes,
		prov:  forge.ResponseIssueSuccess,
	}, &out)
	if err != nil {
		if status == http.StatusNotFound {
			return notFound(err)
		}
		return asTask{}, err
	}
	t := out.Data
	switch {
	case t.GID != gid:
		return notFound(a.fail("asana: task read back under a different id"))
	case !a.inWorkspace(t):
		return notFound(a.red.sentinel(ErrWorkspaceMismatch, 0, "task"))
	case !a.inBoundProject(t):
		return notFound(a.fail("asana: the task is not in the bound project"))
	}
	if err := a.checkTask(t); err != nil {
		return asTask{}, err
	}
	return t, nil
}

// GetIssue implements forge.IssueTracker. issueIID is the number uzi allocated to the task.
func (a *asana) GetIssue(ctx context.Context, projectID, issueIID int64) (forge.Issue, error) {
	t, err := a.resolveTask(ctx, projectID, issueIID, taskFields)
	if err != nil {
		return forge.Issue{}, err
	}
	return a.toIssue(t, issueIID), nil
}

// ListIssueComments implements forge.IssueTracker: the task's comments (the stories of
// subtype comment_added), oldest first. The author is the creator's gid as text, which is
// what MapsAuthor compares; a story with no creator has an empty author and so maps nobody
// (PRD #4765 A9, A10). IDs are 0, as on YouTrack.
func (a *asana) ListIssueComments(ctx context.Context, projectID, issueIID int64) ([]forge.IssueComment, error) {
	t, err := a.resolveTask(ctx, projectID, issueIID, taskListFields)
	if err != nil {
		return nil, err
	}
	stories, err := asanaList[asStory](ctx, a, []string{"tasks", t.GID, "stories"}, url.Values{"opt_fields": {storyFields}})
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(stories, func(x, y asStory) int {
		return parseAsanaTime(x.CreatedAt).Compare(parseAsanaTime(y.CreatedAt))
	})
	out := []forge.IssueComment{}
	for _, s := range stories {
		if s.ResourceSubtype != commentSubtype {
			continue
		}
		author := ""
		if s.CreatedBy != nil && ValidIDFor(KindAsana, s.CreatedBy.GID) {
			author = s.CreatedBy.GID
		}
		out = append(out, forge.IssueComment{AuthorUsername: author, Body: s.Text, CreatedAt: parseAsanaTime(s.CreatedAt)})
	}
	return out, nil
}
