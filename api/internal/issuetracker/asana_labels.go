package issuetracker

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	"github.com/vtmocanu/uzi/api/internal/forge"
)

// labelName maps the bound gid to its stored name, even after a rename. An
// ordinary tag cannot stand in for eligibility by borrowing that name.
func (a *asana) labelName(tag asRef) string {
	switch {
	case tag.GID == a.eligibility.ID:
		return a.eligibility.Name
	case tag.Name == a.eligibility.Name:
		return ""
	default:
		return tag.Name
	}
}

func (a *asana) checkLabelNames(names []string) error {
	for _, name := range names {
		if labelNameProblem(name) {
			return a.red.sentinel(ErrInvalidLabelName, 0, "name is empty, too long, or has a brace or control character")
		}
	}
	return nil
}

// tagsToAdd returns one tag per requested label missing from the task. A nil
// attachment map is used when ensuring workspace labels or creating a task.
func (a *asana) tagsToAdd(ctx context.Context, names []string, attached map[string][]string) ([]asRef, error) {
	if err := a.checkLabelNames(names); err != nil {
		return nil, err
	}
	var tags []asRef
	seen := map[string]bool{}
	var ordinary map[string]string
	for _, name := range names {
		if seen[name] || len(attached[name]) != 0 {
			continue
		}
		seen[name] = true
		if name == a.eligibility.Name {
			tags = append(tags, asRef{GID: a.eligibility.ID, Name: name})
			continue
		}
		var err error
		if ordinary == nil {
			ordinary, err = a.workspaceTagGIDs(ctx)
			if err != nil {
				return nil, err
			}
		}
		id := ordinary[name]
		if id == "" {
			id, err = a.createTag(ctx, name)
			if err != nil {
				return nil, err
			}
		}
		tags = append(tags, asRef{GID: id, Name: name})
	}
	return tags, nil
}

// workspaceTagGIDs picks a stable gid for attaching an ordinary label when
// several listed tags share its name.
func (a *asana) workspaceTagGIDs(ctx context.Context) (map[string]string, error) {
	tags, err := a.workspaceTags(ctx)
	if err != nil {
		return nil, err
	}
	byName := make(map[string]string, len(tags))
	for _, tag := range tags {
		if tag.GID == a.eligibility.ID {
			continue
		}
		id := byName[tag.Name]
		if id == "" || len(tag.GID) < len(id) || (len(tag.GID) == len(id) && tag.GID < id) {
			byName[tag.Name] = tag.GID
		}
	}
	return byName, nil
}

func (a *asana) createTag(ctx context.Context, name string) (string, error) {
	var tag asData[asTag]
	_, _, err := a.do(ctx, asCall{
		method: http.MethodPost,
		path:   []string{"tags"},
		data:   map[string]string{"name": name, "workspace": a.workspace},
		query:  url.Values{"opt_fields": {"gid,name,workspace.gid"}},
		limit:  objectBytes,
		prov:   forge.ResponseSuccess,
	}, &tag)
	if err != nil {
		return "", err
	}
	if tag.Data.Workspace == nil || tag.Data.Workspace.GID != a.workspace {
		return "", a.red.sentinel(ErrWorkspaceMismatch, 0, "created tag")
	}
	if !ValidIDFor(KindAsana, tag.Data.GID) || tag.Data.Name != name || tag.Data.GID == a.eligibility.ID {
		return "", a.fail("asana: unexpected tag in create response")
	}
	return tag.Data.GID, nil
}

func (a *asana) EnsureLabels(ctx context.Context, projectID int64, labels []forge.Label) error {
	if err := a.requireProject(projectID); err != nil {
		return err
	}
	names := make([]string, 0, len(labels))
	for _, l := range labels {
		names = append(names, l.Name)
	}
	_, err := a.tagsToAdd(ctx, names, nil)
	return err
}

func (a *asana) UpdateIssueLabels(ctx context.Context, projectID, iid int64, add, remove []string) error {
	const fields = taskGuardFields + ",tags.gid,tags.name"
	task, err := a.resolveTask(ctx, projectID, iid, fields)
	if err != nil {
		return err
	}
	if err := a.checkLabelNames(remove); err != nil {
		return err
	}
	if task.Tags == nil {
		return a.fail("asana: task response missing tags")
	}
	attached := make(map[string][]string, len(task.Tags))
	for _, tag := range task.Tags {
		if tag.GID != a.eligibility.ID && tag.Name == "" {
			return a.fail("asana: task response missing tag name")
		}
		name := a.labelName(tag)
		attached[name] = append(attached[name], tag.GID)
	}
	tags, err := a.tagsToAdd(ctx, add, attached)
	if err != nil {
		return err
	}
	change := func(op, id string, checks taskWriteChecks) error {
		guard := a.taskWriteGuard(ctx, task.GID, checks)
		return a.writeTask(ctx, http.MethodPost, []string{"tasks", task.GID, op}, map[string]string{"tag": id}, guard)
	}
	for _, tag := range tags {
		if err := change("addTag", tag.GID, taskWriteChecks{}); err != nil {
			return err
		}
		attached[tag.Name] = []string{tag.GID}
	}
	for _, name := range remove {
		for _, id := range attached[name] {
			// The eligibility tag is known by gid alone, whatever its live name.
			var checks taskWriteChecks
			if id != a.eligibility.ID {
				checks.removeTag = asRef{GID: id, Name: name}
			}
			if err := change("removeTag", id, checks); err != nil && !errors.Is(err, errTagNotAttached) {
				return err
			}
		}
		delete(attached, name)
	}
	return nil
}
