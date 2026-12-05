package issuetracker

import (
	"context"
	"time"
)

// ProjectRef identifies the project a connection is bound to.
type ProjectRef struct {
	ID        string
	ShortName string
}

// TagRef identifies a tag by its server-side id and its name.
type TagRef struct {
	ID   string
	Name string
}

// Binding is what ties a driver to one repository's project: the issue
// tracker project, the repository's forge project id the driver answers to, and
// the eligibility tag. Either all three are set or none is; a connection-level
// driver has none (see ValidBinding).
type Binding struct {
	Project        ProjectRef
	ProjectID      int64
	EligibilityTag TagRef
}

// StateMapping is the connection's state configuration as a whole: the State
// field, the open and closed values, and the State each board column maps to.
// Options carries the same four as separate fields.
type StateMapping struct {
	Field   string
	Open    string
	Closed  string
	Columns map[string]string
}

// TaskRefs gives an issue tracker whose tasks have no per-project number one it can
// stand behind (PRD #4765 A1): uzi allocates 1, 2, 3 ... per (connection, project) and
// keeps it. An implementation is already scoped to one connection and project. Every
// method takes a batch and a ctx. The driver allocates in exactly two places
// (ListIssuesWithState and CreateIssue); everything else resolves only.
type TaskRefs interface {
	// Numbers returns the number of each external id, allocating one for an id seen
	// for the first time. The same id always has the same number.
	Numbers(ctx context.Context, externalIDs []string) (map[string]int64, error)
	// Lookup returns the numbers of the external ids that already have one and leaves
	// the others out. It never allocates.
	Lookup(ctx context.Context, externalIDs []string) (map[string]int64, error)
	// External returns the external id a number was allocated to, or
	// ErrTaskRefNotFound.
	External(ctx context.Context, number int64) (string, error)
}

// Options configures a driver. There is deliberately no TLS field: a driver
// trusts the system roots and nothing else (PRD #4173 S3).
type Options struct {
	// BaseURL is the issue tracker's root URL; the caller has already validated it.
	BaseURL string
	// Token is the permanent token. It never appears in a returned error.
	Token string
	// Project is the project the connection is bound to.
	Project ProjectRef
	// ProjectID is the repository's forge project id. Every forge.IssueTracker
	// method refuses a different id with ErrProjectMismatch (PRD #4173 D10).
	ProjectID int64
	// EligibilityTag is the tag that marks an issue as eligible. Its label name
	// always resolves to this id, whoever owns the tag (PRD #4173 D14).
	EligibilityTag TagRef
	// StateField, OpenState and ClosedState map neutral open/closed onto the
	// issue tracker's own state field and values.
	StateField  string
	OpenState   string
	ClosedState string
	// ColumnStates maps a board column label to the State name MoveToColumn
	// writes for it. A column absent from it is refused with ErrColumnNotMapped.
	ColumnStates map[string]string
	// Workspace is the workspace the connection is bound to (Asana, PRD #4765 SA2, A4).
	// Every call of a driver that has one is confined to it. Empty for a kind with none,
	// and for the unbound driver that verifies a token before a workspace is chosen.
	Workspace string
	// TaskRefs numbers tasks for a kind that has no number of its own (Asana). A driver
	// bound to a project refuses construction without it; nil for YouTrack.
	TaskRefs TaskRefs
	// Timeout bounds one HTTP request; zero selects defaultTimeout.
	Timeout time.Duration
}
