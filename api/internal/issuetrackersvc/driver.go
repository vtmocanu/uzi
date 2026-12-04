package issuetrackersvc

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/issuetracker"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// DriverFor builds a driver for a stored connection. It re-checks the strict
// base URL form and the allowlist against the stored row BEFORE opening the
// token, so removing a host from the allowlist stops use of existing rows
// (fail closed). The token is opened with the row's user, kind and base URL as
// AAD, used only to build the driver, and never returned or logged. binding is
// the empty issuetracker.Binding for a connection-level driver, or all of the
// project, the repository's forge project id and the eligibility tag; a partial
// or malformed one is refused before anything is read. states is the repo's
// stored state mapping, or the zero StateMapping for a connection-level driver.
func (s *Service) DriverFor(ctx context.Context, userID, connID uuid.UUID, binding issuetracker.Binding, states issuetracker.StateMapping) (issuetracker.Driver, error) {
	if issuetracker.ValidBinding(binding) != nil {
		return nil, &Error{Kind: KindBadRequest, Message: "invalid project binding"}
	}
	row, err := s.getRow(ctx, userID, connID)
	if err != nil {
		return nil, err
	}
	return s.driverForRow(userID, connID, row, binding, states)
}

// driverForRow builds the driver from a connection row the caller has already read, so the
// caller knows exactly which base URL, token and workspace the driver uses. LinkRepo relies on
// it: it validates the project and tag with this driver and then compares the same row's
// workspace with the one it locks (review of #4993).
func (s *Service) driverForRow(userID, connID uuid.UUID, row store.IssueTrackerConnection, binding issuetracker.Binding, states issuetracker.StateMapping) (issuetracker.Driver, error) {
	if issuetracker.ValidBinding(binding) != nil {
		return nil, &Error{Kind: KindBadRequest, Message: "invalid project binding"}
	}
	kind, ok := issuetracker.ParseKind(row.Kind)
	if !ok {
		s.log.Error("stored issue tracker connection has an unknown kind", "connection", connID.String(), "kind", row.Kind)
		return nil, internal()
	}
	norm, err := strictBaseURL(row.BaseUrl)
	if err != nil || norm != row.BaseUrl {
		return nil, &Error{Kind: KindBadRequest, Message: "base URL is not valid for an issue tracker connection"}
	}
	if !s.allowed(norm) {
		return nil, &Error{Kind: KindBadRequest, Message: "base URL is not in the allowed issue tracker list"}
	}
	token, err := openToken(s.box, userID, kind, norm, row.TokenCiphertext)
	if err != nil {
		s.log.Error("open issue tracker token", "connection", connID.String(), "error", err)
		return nil, internal()
	}
	// The workspace the connection is bound to confines every call (PRD #4765 SA2, A4).
	// A bound driver of a kind that numbers its own tasks gets the store-backed numbers of
	// this connection and project.
	var refs issuetracker.TaskRefs
	if kind == issuetracker.KindAsana && binding.Project != (issuetracker.ProjectRef{}) {
		tq, ok := s.q.(taskRefQueries)
		if !ok {
			s.log.Error("issue tracker task numbers are not available on this service", "kind", row.Kind)
			return nil, internal()
		}
		refs = &storeTaskRefs{q: tq, connID: connID, project: binding.Project.ID}
	}
	d, err := s.newDriver(kind, issuetracker.Options{
		BaseURL:        norm,
		Token:          token,
		Workspace:      row.WorkspaceID.String,
		TaskRefs:       refs,
		Project:        binding.Project,
		ProjectID:      binding.ProjectID,
		EligibilityTag: binding.EligibilityTag,
		StateField:     states.Field,
		OpenState:      states.Open,
		ClosedState:    states.Closed,
		ColumnStates:   states.Columns,
	})
	if err != nil {
		s.log.Error("build issue tracker driver", "kind", row.Kind, "error", err)
		return nil, internal()
	}
	return d, nil
}

// ListProjects lists the projects the connection's token can see.
func (s *Service) ListProjects(ctx context.Context, userID, connID uuid.UUID) ([]issuetracker.Project, error) {
	d, err := s.DriverFor(ctx, userID, connID, issuetracker.Binding{}, issuetracker.StateMapping{})
	if err != nil {
		return nil, err
	}
	projects, err := d.ListProjects(ctx)
	if err != nil {
		return nil, &Error{Kind: KindBadGateway, Message: "could not list projects: " + err.Error()}
	}
	return projects, nil
}

// ListTags lists the tags the connection's token can see, with their owners and
// sharing settings.
func (s *Service) ListTags(ctx context.Context, userID, connID uuid.UUID) ([]issuetracker.Tag, error) {
	d, err := s.DriverFor(ctx, userID, connID, issuetracker.Binding{}, issuetracker.StateMapping{})
	if err != nil {
		return nil, err
	}
	tags, err := d.ListTags(ctx)
	if err != nil {
		return nil, &Error{Kind: KindBadGateway, Message: "could not list tags: " + err.Error()}
	}
	return tags, nil
}

// StateMachineRefusal is the reason a project whose State field is run by a state machine
// is refused: at link, on the state mapping, and on a board move of a linked repo. cause is
// the driver's error; the remedy it carries (issuetracker.WithRemedy) names the fix in that
// issue tracker, with a kind-neutral fallback (PRD #4765 A1).
func StateMachineRefusal(short string, cause error) string {
	remedy := issuetracker.RemedyOf(cause)
	if remedy == "" {
		remedy = "remove the state-machine rule from the State field in the issue tracker"
	}
	return "project " + short + " uses a state-machine workflow on its State field; uzi needs a plain State field. " +
		"Link a project with a plain State field, or " + remedy + "."
}

// StateFieldUnreadableRefusal is the reason a project whose State field uzi cannot read as
// a plain State field is refused: at link, on the states GET and PUT, and on a board move
// of a linked repo. cause is the driver's error, which names the issue.
func StateFieldUnreadableRefusal(short string, cause error) string {
	return "uzi could not read project " + short + "'s State field as a plain State field (" + cause.Error() + "). " +
		"The connection's account may not be allowed to see the State field, or the project has no field by that name. " +
		stateFieldUnreadableRemedy(cause)
}

// StateNamesAmbiguousRefusal is the reason a project whose board columns uzi cannot tell
// apart by name is refused (PRD #4765 A5): at link and on the states GET and PUT. cause is
// the driver's error, which names the clashing name and carries the fix.
func StateNamesAmbiguousRefusal(short string, cause error) string {
	remedy := issuetracker.RemedyOf(cause)
	if remedy == "" {
		remedy = "Rename the clashing column in the issue tracker."
	}
	return "project " + short + " has board columns uzi cannot tell apart (" + cause.Error() + "); uzi matches them by name. " + remedy
}

// stateFieldUnreadableRemedy is the remedy cause carries, or a kind-neutral one.
func stateFieldUnreadableRemedy(cause error) string {
	if remedy := issuetracker.RemedyOf(cause); remedy != "" {
		return remedy
	}
	return "Let that account see the State field in the issue tracker, or link a project whose State field it can read."
}

// checkStateField runs the driver's State field check: a state machine is a Conflict
// with StateMachineRefusal, a State field the connection cannot read as a plain one is a
// Conflict with StateFieldUnreadableRefusal (the read succeeded and what YouTrack returned
// refuses it), and any other failure, a failed read included, a BadGateway naming the project.
func checkStateField(ctx context.Context, d issuetracker.Driver, project issuetracker.ProjectRef) error {
	err := d.CheckStateField(ctx, project)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, issuetracker.ErrStateMachineField):
		return &Error{Kind: KindConflict, Message: StateMachineRefusal(project.ShortName, err)}
	case errors.Is(err, issuetracker.ErrStateFieldUnreadable):
		return &Error{Kind: KindConflict, Message: StateFieldUnreadableRefusal(project.ShortName, err)}
	case errors.Is(err, issuetracker.ErrStateNamesAmbiguous):
		return &Error{Kind: KindConflict, Message: StateNamesAmbiguousRefusal(project.ShortName, err)}
	case errors.Is(err, issuetracker.ErrWorkspaceMismatch):
		return &Error{Kind: KindBadRequest, Message: "project " + project.ShortName + " is outside the workspace this connection is bound to"}
	default:
		return &Error{Kind: KindBadGateway, Message: "could not check project " + project.ShortName + "'s State field: " + err.Error()}
	}
}
