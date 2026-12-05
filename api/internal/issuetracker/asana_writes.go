package issuetracker

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"

	"github.com/vtmocanu/uzi/api/internal/forge"
)

const taskGuardFields = "gid,workspace.gid,memberships.project.gid"

// taskWriteGuard checks the live task immediately before each HTTP mutation.
// An ordinary column move also needs positive evidence the task is still open.
func (a *asana) taskWriteGuard(ctx context.Context, gid string, requireOpen bool) func() error {
	return func() error {
		fields := taskGuardFields
		if requireOpen {
			fields += ",completed"
		}
		task, err := a.readTask(ctx, gid, fields)
		if err != nil {
			return err
		}
		if requireOpen {
			if task.Completed == nil {
				return a.fail("asana: task response missing completion state")
			}
			if *task.Completed {
				return a.red.sentinel(ErrIssueResolved, 0, "")
			}
		}
		return nil
	}
}

func (a *asana) writeTask(ctx context.Context, method string, path []string, data any, guard func() error) error {
	_, _, err := a.do(ctx, asCall{
		method: method, path: path, data: data,
		beforeSend: guard, limit: objectBytes, prov: forge.ResponseSuccess,
	}, nil)
	return err
}

// targetState checks the live sections before a state write. Section names and
// their uniqueness can change after the mapping was saved.
func (a *asana) targetState(ctx context.Context, name string, closing bool) (string, error) {
	if name == "" {
		return "", a.red.sentinel(ErrStateMappingUnset, 0, "")
	}
	secs, err := a.sections(ctx, a.project.ID)
	if err != nil {
		return "", err
	}
	if err := a.checkSectionNames(secs); err != nil {
		return "", fmt.Errorf("%w: %w", ErrStateNotAllowed, err)
	}
	if closing {
		if name == completedStateName {
			return completedStateID, nil
		}
	} else {
		for _, s := range secs {
			if s.Name == name && !stateNameProblem(name) {
				return s.GID, nil
			}
		}
	}
	return "", a.red.sentinel(ErrStateNotAllowed, 0, "no state allowed for this role named "+quoteName(name))
}

func (a *asana) MoveToColumn(ctx context.Context, projectID, iid int64, move forge.ColumnMove) error {
	gid, err := a.taskGID(ctx, projectID, iid)
	if err != nil {
		return err
	}
	// A task outside the binding is gone even if its old mapping is unusable.
	// Recheck after section discovery, which can span several requests.
	guard := a.taskWriteGuard(ctx, gid, !move.Reopen)
	if err := guard(); err != nil {
		return err
	}
	name := a.openState
	if move.Column != "" {
		name = a.columnStates[move.Column]
		if name == "" {
			return a.red.sentinel(ErrColumnNotMapped, 0, "")
		}
	}
	target, err := a.targetState(ctx, name, false)
	if err != nil {
		return err
	}
	// Place first so an unsuccessful move leaves a closed task closed. If the
	// completion write fails, a retry can safely place it in the same section.
	if err := a.writeTask(ctx, http.MethodPost, []string{"sections", target, "addTask"}, map[string]string{"task": gid}, guard); err != nil {
		return err
	}
	if move.Reopen {
		return a.setCompleted(ctx, gid, false)
	}
	return nil
}

func (a *asana) setCompleted(ctx context.Context, gid string, completed bool) error {
	return a.writeTask(ctx, http.MethodPut, []string{"tasks", gid}, map[string]bool{"completed": completed}, a.taskWriteGuard(ctx, gid, false))
}

func (a *asana) SetIssueState(ctx context.Context, projectID, iid int64, state forge.IssueState) error {
	if state == forge.StateOpened {
		return a.MoveToColumn(ctx, projectID, iid, forge.ColumnMove{Reopen: true})
	}
	task, err := a.resolveTask(ctx, projectID, iid, taskGuardFields)
	if err != nil {
		return err
	}
	if state != forge.StateClosed {
		return a.fail("asana: state must be opened or closed")
	}
	if _, err := a.targetState(ctx, a.closedState, true); err != nil {
		return err
	}
	return a.setCompleted(ctx, task.GID, true)
}

// CreateIssue sets the project and its open section in the create-only
// memberships field (A12). One POST avoids a second write that could leave a
// created task in the wrong section. Allocation still follows creation (A1).
func (a *asana) CreateIssue(ctx context.Context, projectID int64, title, description string, labels []string) (forge.Issue, error) {
	if err := a.requireProject(projectID); err != nil {
		return forge.Issue{}, err
	}
	section, err := a.targetState(ctx, a.openState, false)
	if err != nil {
		return forge.Issue{}, err
	}
	ids, err := a.resolveTagGIDs(ctx, labels, nil, true)
	if err != nil {
		return forge.Issue{}, err
	}
	tags := make([]string, 0, len(ids))
	for _, l := range labels {
		if id := ids[l]; !slices.Contains(tags, id) {
			tags = append(tags, id)
		}
	}
	var out asData[asTask]
	_, _, err = a.do(ctx, asCall{
		method: http.MethodPost,
		path:   []string{"tasks"},
		query:  url.Values{"opt_fields": {taskFields}},
		data: map[string]any{
			"workspace":   a.workspace,
			"memberships": []map[string]string{{"project": a.project.ID, "section": section}},
			"name":        title,
			"notes":       description,
			"tags":        tags,
		},
		limit: objectBytes,
		prov:  forge.ResponseIssueSuccess,
	}, &out)
	if err != nil {
		return forge.Issue{}, err
	}
	task := out.Data
	if err := a.checkTask(task); err != nil {
		return forge.Issue{}, err
	}
	if !a.inWorkspace(task) {
		return forge.Issue{}, a.red.sentinel(ErrWorkspaceMismatch, 0, "created task")
	}
	if m := a.membership(task); m == nil || m.Section == nil || m.Section.GID != section {
		return forge.Issue{}, a.fail("asana: created task is outside the requested project or section")
	}
	numbers, err := a.refs.Numbers(ctx, []string{task.GID})
	if err != nil {
		return forge.Issue{}, a.red.error(err)
	}
	iid := numbers[task.GID]
	if iid < 1 {
		return forge.Issue{}, a.fail("asana: created task was not given a number")
	}
	return a.toIssue(task, iid), nil
}

func (a *asana) CreateIssueNote(ctx context.Context, projectID, iid int64, body string) (forge.IssueNote, error) {
	gid, err := a.taskGID(ctx, projectID, iid)
	if err != nil {
		return forge.IssueNote{}, err
	}
	var story asData[asStory]
	_, _, err = a.do(ctx, asCall{
		method:     http.MethodPost,
		path:       []string{"tasks", gid, "stories"},
		data:       map[string]string{"text": body},
		beforeSend: a.taskWriteGuard(ctx, gid, false),
		query:      url.Values{"opt_fields": {"gid,text,resource_subtype"}},
		limit:      objectBytes,
		prov:       forge.ResponseSuccess,
	}, &story)
	if err != nil {
		return forge.IssueNote{}, err
	}
	if !ValidIDFor(KindAsana, story.Data.GID) || story.Data.ResourceSubtype != commentSubtype {
		return forge.IssueNote{}, a.fail("asana: create story did not return a comment")
	}
	return forge.IssueNote{Body: story.Data.Text}, nil
}
