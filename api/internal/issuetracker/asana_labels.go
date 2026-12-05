package issuetracker

import (
	"context"
	"net/http"
	"net/url"

	"github.com/vtmocanu/uzi/api/internal/forge"
)

// resolveTagGIDs looks up both sets in one workspace listing. On a write it creates
// missing adds and refuses ambiguous names before creating anything. Missing removes
// and ambiguous read filters stay unresolved. The eligibility name always uses its bound gid.
func (a *asana) resolveTagGIDs(ctx context.Context, add, remove []string, write bool) (map[string]string, error) {
	ids := map[string]string{}
	var others []string
	for _, names := range [][]string{add, remove} {
		for _, n := range names {
			if labelNameProblem(n) {
				return nil, a.red.sentinel(ErrInvalidLabelName, 0, "name is empty, too long, or has a brace or control character")
			}
			if n == a.eligibility.Name {
				ids[n] = a.eligibility.ID
			} else {
				others = append(others, n)
			}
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
		if t.GID != a.eligibility.ID {
			byName[t.Name] = append(byName[t.Name], t.GID)
		}
	}
	for _, n := range others {
		switch matches := byName[n]; len(matches) {
		case 0:
		case 1:
			ids[n] = matches[0]
		default:
			if write {
				return nil, a.fail("asana: more than one workspace tag is named %s", quoteName(n))
			}
		}
	}
	if write {
		for _, n := range add {
			if _, ok := ids[n]; ok {
				continue
			}
			id, err := a.createTag(ctx, n)
			if err != nil {
				return nil, err
			}
			ids[n] = id
		}
	}
	return ids, nil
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
	_, err := a.resolveTagGIDs(ctx, names, nil, true)
	return err
}

func (a *asana) UpdateIssueLabels(ctx context.Context, projectID, iid int64, add, remove []string) error {
	const fields = taskGuardFields + ",tags.gid"
	task, err := a.resolveTask(ctx, projectID, iid, fields)
	if err != nil {
		return err
	}
	ids, err := a.resolveTagGIDs(ctx, add, remove, true)
	if err != nil {
		return err
	}
	present := make(map[string]bool, len(task.Tags))
	for _, tag := range task.Tags {
		present[tag.GID] = true
	}
	guard := a.taskWriteGuard(ctx, task.GID, false)
	for _, delta := range []struct {
		names []string
		op    string
	}{{add, "addTag"}, {remove, "removeTag"}} {
		for _, n := range delta.names {
			id := ids[n]
			if id == "" {
				continue
			}
			adding := delta.op == "addTag"
			if present[id] == adding {
				continue
			}
			if err := a.writeTask(ctx, http.MethodPost, []string{"tasks", task.GID, delta.op}, map[string]string{"tag": id}, guard); err != nil {
				return err
			}
			present[id] = adding
		}
	}
	return nil
}
