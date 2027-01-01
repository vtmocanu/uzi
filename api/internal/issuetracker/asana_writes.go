package issuetracker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/vtmocanu/uzi/api/internal/forge"
)

const taskGuardFields = "gid,workspace.gid,memberships.project.gid"

type taskWriteChecks struct {
	requireOpen        bool   // ordinary column move
	requireNonApproval bool   // close or reopen, including reopen placement
	reopenSection      string // target section required for the reopen PUT
	removeTag          asRef  // ordinary tag about to be removed, under the name it was requested by
}

// errTagNotAttached reports that the tag to remove has already left the task, so
// no request is needed. It stays in the package: callers match it with errors.Is.
var errTagNotAttached = errors.New("asana: tag is no longer attached")

// taskWriteGuard checks the live task immediately before each HTTP mutation.
func (a *asana) taskWriteGuard(ctx context.Context, gid string, checks taskWriteChecks) func() error {
	fields := taskGuardFields
	if checks.requireOpen {
		fields += ",completed"
	}
	if checks.requireNonApproval {
		fields += ",resource_subtype"
	}
	if checks.reopenSection != "" {
		fields += ",memberships.section.gid"
	}
	if checks.removeTag.GID != "" {
		fields += ",tags.gid,tags.name"
	}
	return func() error {
		task, err := a.readTask(ctx, gid, fields)
		if err != nil {
			return err
		}
		if checks.requireOpen {
			if task.Completed == nil {
				return a.fail("asana: task response missing completion state")
			}
			if *task.Completed {
				return a.red.sentinel(ErrIssueResolved, 0, "")
			}
		}
		if checks.requireNonApproval {
			// Completing an Approval task records an approved verdict in Asana.
			switch task.ResourceSubtype {
			case "approval":
				return WithRemedy(ErrStateNotAllowed, "Change this Approval task's status in Asana.")
			case "":
				return WithRemedy(ErrStateNotAllowed, "Asana did not return the task type. Check the task and change its status in Asana.")
			}
		}
		if checks.reopenSection != "" {
			m := a.membership(task) // readTask verified the bound project membership
			if m.Section == nil || m.Section.GID != checks.reopenSection {
				return WithRemedy(ErrStateNotAllowed, "Asana could not confirm the task is still in the target section. Check its section before retrying the reopen.")
			}
		}
		if checks.removeTag.GID != "" {
			return a.checkTagToRemove(task, checks.removeTag)
		}
		return nil
	}
}

// checkTagToRemove confirms that the task still carries the selected tag under the
// requested name. The write addresses the tag by gid, so after a rename it would
// detach a label nobody asked to remove.
func (a *asana) checkTagToRemove(task asTask, want asRef) error {
	if task.Tags == nil {
		return a.fail("asana: task response missing tags")
	}
	for _, tag := range task.Tags {
		switch {
		case tag.GID != want.GID:
			continue
		case tag.Name == "":
			return a.fail("asana: task response missing tag name")
		case tag.Name != want.Name:
			return a.fail("asana: a tag selected for removal now has a different name; it was not removed")
		}
		return nil
	}
	return errTagNotAttached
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
	guard := a.taskWriteGuard(ctx, gid, taskWriteChecks{requireOpen: !move.Reopen, requireNonApproval: move.Reopen})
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
	// Place first so an unsuccessful move leaves a closed task closed.
	if err := a.writeTask(ctx, http.MethodPost, []string{"sections", target, "addTask"}, map[string]string{"task": gid}, guard); err != nil {
		return err
	}
	if move.Reopen {
		return a.setCompleted(ctx, gid, false, target)
	}
	return nil
}

func (a *asana) setCompleted(ctx context.Context, gid string, completed bool, reopenSection string) error {
	guard := a.taskWriteGuard(ctx, gid, taskWriteChecks{requireNonApproval: true, reopenSection: reopenSection})
	return a.writeTask(ctx, http.MethodPut, []string{"tasks", gid}, map[string]bool{"completed": completed}, guard)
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
	return a.setCompleted(ctx, task.GID, true, "")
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
	resolved, err := a.tagsToAdd(ctx, labels, nil)
	if err != nil {
		return forge.Issue{}, err
	}
	tags := make([]string, 0, len(resolved))
	for _, tag := range resolved {
		tags = append(tags, tag.GID)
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
		beforeSend: a.taskWriteGuard(ctx, gid, taskWriteChecks{}),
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
