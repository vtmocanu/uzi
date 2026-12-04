package issuetracker

import (
	"context"
	"net/url"

	"github.com/vtmocanu/uzi/api/internal/forge"
)

// completedStateName is the synthetic closed State of every Asana project (PRD #4765 A5):
// completion is a boolean on the task, not a section, so it is offered as a State that is
// resolved and closable by name.
const completedStateName = "Completed"

// completedStateID is the ID of that synthetic State.
const completedStateID = "completed"

// ListProjects implements Driver. It lists the workspace's projects that are not
// archived; each carries the short name derived from its name (PRD #4765 A2).
func (a *asana) ListProjects(ctx context.Context) ([]Project, error) {
	if err := a.requireWorkspace(); err != nil {
		return nil, err
	}
	wire, err := asanaList[asProject](ctx, a, []string{"projects"}, url.Values{
		"workspace":  {a.workspace},
		"archived":   {"false"},
		"opt_fields": {"gid,name,archived,workspace.gid"},
	})
	if err != nil {
		return nil, err
	}
	out := make([]Project, 0, len(wire))
	for _, p := range wire {
		if !ValidIDFor(KindAsana, p.GID) {
			return nil, a.fail("asana: project with a malformed id in the response")
		}
		// Asked for the workspace's projects only; one the response places elsewhere, or
		// does not place at all (workspace absent or null), is left out rather than offered
		// (SA2, review of #4993): only a positive workspace match is evidence.
		if p.Archived || p.Workspace == nil || p.Workspace.GID != a.workspace {
			continue
		}
		out = append(out, Project{ID: p.GID, ShortName: asanaShortName(p.Name), Name: p.Name})
	}
	return out, nil
}

// workspaceTags lists the workspace's tags in the server's order.
func (a *asana) workspaceTags(ctx context.Context) ([]asRef, error) {
	if err := a.requireWorkspace(); err != nil {
		return nil, err
	}
	type tagWire struct {
		asRef
		Workspace *asRef `json:"workspace"`
	}
	wire, err := asanaList[tagWire](ctx, a, []string{"tags"}, url.Values{
		"workspace":  {a.workspace},
		"opt_fields": {"gid,name,workspace.gid"},
	})
	if err != nil {
		return nil, err
	}
	out := make([]asRef, 0, len(wire))
	for _, t := range wire {
		if !ValidIDFor(KindAsana, t.GID) {
			return nil, a.fail("asana: tag with a malformed id in the response")
		}
		// A tag the link binds becomes the repo's permanent eligibility tag, and the link
		// does not check it again, so only a positive workspace match admits it: a tag whose
		// workspace is absent or null is left out (review of #4993).
		if t.Workspace == nil || t.Workspace.GID != a.workspace {
			continue
		}
		out = append(out, t.asRef)
	}
	return out, nil
}

// ListTags implements Driver. An Asana tag belongs to the workspace, so it has no owner
// and no sharing settings to report.
func (a *asana) ListTags(ctx context.Context) ([]Tag, error) {
	tags, err := a.workspaceTags(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Tag, 0, len(tags))
	for _, t := range tags {
		out = append(out, Tag{ID: t.GID, Name: t.Name})
	}
	return out, nil
}

// resolveTagGIDs maps label names to tag gids without creating any (PRD #4765 A6). The
// eligibility name is the stored eligibility tag's gid, whatever other tag carries the
// name. Any other name is the workspace tag that bears it, only when exactly one does: a
// name two tags share cannot be told apart, so it is left out of the result.
func (a *asana) resolveTagGIDs(ctx context.Context, names []string) (map[string]string, error) {
	ids := make(map[string]string, len(names))
	var others []string
	for _, n := range names {
		if n == a.eligibility.Name {
			ids[n] = a.eligibility.ID
		} else {
			others = append(others, n)
		}
	}
	if len(others) == 0 {
		return ids, nil
	}
	tags, err := a.workspaceTags(ctx)
	if err != nil {
		return nil, err
	}
	byName := map[string][]string{}
	for _, t := range tags {
		if t.GID != a.eligibility.ID && t.Name != a.eligibility.Name {
			byName[t.Name] = append(byName[t.Name], t.GID)
		}
	}
	for _, n := range others {
		if g := byName[n]; len(g) == 1 {
			ids[n] = g[0]
		}
	}
	return ids, nil
}

// ListLabels implements forge.IssueTracker: the stored eligibility name first, then the
// workspace tags uzi can address by name (a name borne by one tag only), each once.
func (a *asana) ListLabels(ctx context.Context, projectID int64) ([]forge.Label, error) {
	if err := a.requireProject(projectID); err != nil {
		return nil, err
	}
	tags, err := a.workspaceTags(ctx)
	if err != nil {
		return nil, err
	}
	count := map[string]int{}
	for _, t := range tags {
		count[t.Name]++
	}
	out := []forge.Label{{Name: a.eligibility.Name}}
	seen := map[string]bool{a.eligibility.Name: true}
	for _, t := range tags {
		if t.GID == a.eligibility.ID || seen[t.Name] || count[t.Name] != 1 || labelNameProblem(t.Name) {
			continue
		}
		seen[t.Name] = true
		out = append(out, forge.Label{Name: t.Name})
	}
	return out, nil
}

// sections lists the board columns of a project: its sections, in order, by gid and
// name. The project must be in the connection's workspace (PRD #4765 SA2), checked first.
func (a *asana) sections(ctx context.Context, projectID string) ([]asRef, error) {
	if err := a.requireWorkspace(); err != nil {
		return nil, err
	}
	if !ValidIDFor(KindAsana, projectID) {
		return nil, a.fail("asana: invalid project id")
	}
	var p asData[asProject]
	_, _, err := a.do(ctx, asCall{
		path:  []string{"projects", projectID},
		query: url.Values{"opt_fields": {"gid,workspace.gid"}},
		limit: objectBytes,
		prov:  forge.ResponseSuccess,
	}, &p)
	if err != nil {
		return nil, err
	}
	if p.Data.Workspace == nil || p.Data.Workspace.GID != a.workspace {
		return nil, a.red.sentinel(ErrWorkspaceMismatch, 0, "project")
	}
	secs, err := asanaList[asRef](ctx, a, []string{"projects", projectID, "sections"}, url.Values{"opt_fields": {"gid,name"}})
	if err != nil {
		return nil, err
	}
	for _, s := range secs {
		if !ValidIDFor(KindAsana, s.GID) {
			return nil, a.fail("asana: section with a malformed id in the response")
		}
	}
	return secs, nil
}

// ListStates implements Driver. The States are the project's sections, each openable and
// in the project's order, and the one synthetic State Completed, resolved and closable
// (PRD #4765 A5). A section whose name stateNameProblem refuses is left out. The caller
// has run CheckStateField: this lists names as they are, duplicates included.
func (a *asana) ListStates(ctx context.Context, projectID string) ([]State, error) {
	secs, err := a.sections(ctx, projectID)
	if err != nil {
		return nil, err
	}
	out := make([]State, 0, len(secs)+1)
	for _, s := range secs {
		if stateNameProblem(s.Name) {
			continue
		}
		out = append(out, State{ID: s.GID, Name: s.Name, Ordinal: len(out)})
	}
	return append(out, State{ID: completedStateID, Name: completedStateName, Resolved: true, Ordinal: len(out)}), nil
}

// asanaStateRemedy is the fix CheckStateField attaches to ErrStateNamesAmbiguous.
const asanaStateRemedy = "Rename the section in Asana so that every section of the project has its own name and none is called Completed."

// CheckStateField implements Driver. Asana has no state machine to refuse; what uzi
// cannot work with is columns it cannot tell apart, since States are matched by name
// (PRD #4765 A5). A project with two sections of one name, or one named like the
// synthetic Completed State, is ErrStateNamesAmbiguous, naming the clash and carrying the
// fix; nothing is written. A project outside the workspace is ErrWorkspaceMismatch.
func (a *asana) CheckStateField(ctx context.Context, project ProjectRef) error {
	if err := ValidProjectRef(project); err != nil {
		return err
	}
	if project == (ProjectRef{}) {
		return a.fail("asana: no project to check")
	}
	secs, err := a.sections(ctx, project.ID)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, s := range secs {
		if stateNameProblem(s.Name) {
			continue
		}
		if normaliseStateName(s.Name) == normaliseStateName(completedStateName) {
			return WithRemedy(a.red.sentinel(ErrStateNamesAmbiguous, 0, "a section is named "+quoteName(s.Name)+", which uzi uses for finished tasks"), asanaStateRemedy)
		}
		if seen[s.Name] {
			return WithRemedy(a.red.sentinel(ErrStateNamesAmbiguous, 0, "two sections are named "+quoteName(s.Name)), asanaStateRemedy)
		}
		seen[s.Name] = true
	}
	return nil
}
