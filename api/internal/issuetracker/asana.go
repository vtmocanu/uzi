package issuetracker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/issuesource"
)

// asanaAPIPath is the version prefix of every Asana REST path.
const asanaAPIPath = "/api/1.0"

// maxAsanaShortLen bounds the short name derived from an Asana project's name (PRD #4765 A2).
const maxAsanaShortLen = 10

// asanaNoShortName is the short name of a project whose name has no ASCII letter in it.
const asanaNoShortName = "TASK"

// asana is the Asana driver (PRD #4765). It is bound to one workspace (SA2) and, for a
// repo, to one project and eligibility tag (see Binding). Asana has no per-project task
// number, so tasks are numbered through refs (A1). Every forge.IssueTracker method checks
// its projectID argument against the bound id before any request, as the YouTrack driver
// does, and every per-task method first checks that the task is a member of the bound
// project (A4).
type asana struct {
	baseURL     string // scheme and host, no trailing slash
	host        string // host[:port] of baseURL; a permalink must be on it (SA3)
	token       string
	workspace   string // the connection's workspace gid; "" only on the unbound verifier
	project     ProjectRef
	projectID   int64  // the forge project id the driver answers to
	eligibility TagRef // the eligibility tag; its name always resolves to its gid
	refs        TaskRefs
	client      *http.Client
	red         redactor
	// sleep waits for a Retry-After and returns early with the ctx's error.
	sleep func(ctx context.Context, d time.Duration) error

	// accountMu guards account, the token's own account. It is read from users/me the
	// first time it matters, then kept (see connAccount).
	accountMu sync.Mutex
	account   *asanaUser
}

var (
	_ Driver                       = (*asana)(nil)
	_ issuesource.IssueStateLister = (*asana)(nil)
)

// newAsana is the registry constructor: system roots, default transport.
func newAsana(opts Options) (Driver, error) {
	return buildAsana(opts, nil, nil)
}

// buildAsana validates opts and builds the driver over base, which is nil outside tests;
// sleep replaces the Retry-After wait in tests. A build error never carries the token.
func buildAsana(opts Options, base http.RoundTripper, sleep func(context.Context, time.Duration) error) (*asana, error) {
	baseURL, err := strictBaseURL(opts.BaseURL)
	if err != nil {
		return nil, err
	}
	if err := ValidateToken(opts.Token); err != nil {
		return nil, err
	}
	b := Binding{Project: opts.Project, ProjectID: opts.ProjectID, EligibilityTag: opts.EligibilityTag}
	if err := ValidBinding(b); err != nil {
		return nil, err
	}
	if opts.Workspace != "" && !ValidIDFor(KindAsana, opts.Workspace) {
		return nil, errors.New("issuetracker: invalid workspace id")
	}
	if opts.Project != (ProjectRef{}) {
		if !ValidIDFor(KindAsana, opts.Project.ID) || !ValidIDFor(KindAsana, opts.EligibilityTag.ID) {
			return nil, errors.New("issuetracker: invalid project or eligibility tag id")
		}
		// A bound driver answers only inside its workspace, and cannot number a task
		// without refs (PRD #4765 A1, SA2): neither default is safe.
		if opts.Workspace == "" {
			return nil, errors.New("issuetracker: a driver bound to a project needs its workspace")
		}
		if opts.TaskRefs == nil {
			return nil, errors.New("issuetracker: a driver bound to a project needs task refs")
		}
	}
	u, err := url.Parse(baseURL)
	if err != nil {
		return nil, errors.New("issuetracker: base URL is not a valid URL")
	}
	if sleep == nil {
		sleep = sleepCtx
	}
	return &asana{
		baseURL:     baseURL,
		host:        strings.ToLower(u.Host),
		token:       opts.Token,
		workspace:   opts.Workspace,
		project:     opts.Project,
		projectID:   opts.ProjectID,
		eligibility: opts.EligibilityTag,
		refs:        opts.TaskRefs,
		client:      newHTTPClient(opts.Timeout, base),
		red:         newRedactor(opts.Token),
		sleep:       sleep,
	}, nil
}

// sleepCtx waits d or until ctx ends.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// requireProject is the guard every forge.IssueTracker method starts with, before any
// request: the bound project, ErrProjectNotBound for an unbound driver, or
// ErrProjectMismatch when projectID is not the bound one.
func (a *asana) requireProject(projectID int64) (ProjectRef, error) {
	if a.project == (ProjectRef{}) {
		return ProjectRef{}, a.red.sentinel(ErrProjectNotBound, 0, "")
	}
	if projectID != a.projectID {
		return ProjectRef{}, a.red.sentinel(ErrProjectMismatch, 0, "")
	}
	return a.project, nil
}

// requireWorkspace refuses a call of a driver built without a workspace: only
// VerifyToken may run before a workspace is chosen.
func (a *asana) requireWorkspace() error {
	if a.workspace == "" {
		return a.fail("asana: the connection has no workspace")
	}
	return nil
}

// fail returns a redacted error built from a format.
func (a *asana) fail(format string, args ...any) error {
	return a.red.error(fmt.Errorf(format, args...))
}

// asanaTagVerdicts is Asana's tag judgment for a link: a tag belongs to the workspace,
// not to a user, so the connection's account and everyone else in the workspace can
// apply it. The second half was confirmed on a real workspace (PRD #4765 Decision Log,
// the live checks).
func asanaTagVerdicts(Tag, Account) (accountCanApply, othersCanApply bool) {
	return true, true
}

// asanaShortName derives the key prefix of a project from its name (PRD #4765 A2): its
// ASCII letters and digits, upper-cased, starting at the first letter, at most
// maxAsanaShortLen characters, or asanaNoShortName when nothing is left.
func asanaShortName(name string) string {
	var b strings.Builder
	for _, c := range name {
		switch {
		case c >= 'a' && c <= 'z':
			c -= 'a' - 'A'
		case c >= 'A' && c <= 'Z', c >= '0' && c <= '9' && b.Len() > 0:
		default:
			continue
		}
		b.WriteRune(c)
		if b.Len() == maxAsanaShortLen {
			break
		}
	}
	if b.Len() == 0 {
		return asanaNoShortName
	}
	return b.String()
}

// safePermalink returns raw when it is a link uzi may store and show for a task (PRD
// #4765 SA3): https, on the Asana host the connection talks to, no credentials, no
// control or invisible character, no fragment; otherwise "".
func (a *asana) safePermalink(raw string) string {
	if raw == "" || len(raw) > 2048 {
		return ""
	}
	for _, c := range raw {
		if InvisibleRune(c) || unicode.IsSpace(c) || c > unicode.MaxASCII {
			return ""
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" || u.Fragment != "" ||
		strings.ToLower(u.Host) != a.host || !strings.HasPrefix(u.Path, "/") {
		return ""
	}
	return raw
}

// notOffered is the error of a write the Asana driver does not offer (yet): it is the
// seam's permanent skip, so a caller logs and moves on instead of retrying (PRD #4765
// A3, A6, A11).
func (a *asana) notOffered(what string) error {
	return fmt.Errorf("asana: %s: %w", what, issuesource.ErrIssueWriteNotOffered)
}

// The writes of milestone A3 and the two that are never offered on Asana. Each refuses
// before any request.

func (a *asana) EnsureLabels(context.Context, int64, []forge.Label) error {
	return a.notOffered("ensure labels")
}

func (a *asana) CreateIssue(context.Context, int64, string, string, []string) (forge.Issue, error) {
	return forge.Issue{}, a.notOffered("create issue")
}

func (a *asana) UpdateIssueLabels(context.Context, int64, int64, []string, []string) error {
	return a.notOffered("update issue labels")
}

func (a *asana) MoveToColumn(context.Context, int64, int64, forge.ColumnMove) error {
	return a.notOffered("move to column")
}

// UpdateIssueDescription is never offered on Asana: writing notes flattens the rich-text
// body (PRD #4765 A11, confirmed live).
func (a *asana) UpdateIssueDescription(context.Context, int64, int64, string) error {
	return a.notOffered("update issue description")
}

func (a *asana) SetIssueState(context.Context, int64, int64, forge.IssueState) error {
	return a.notOffered("set issue state")
}

// ListIssueLabelEvents is not offered on Asana: only autopilot reads label events, and
// autopilot is not offered on a linked repo (PRD #4765 A6).
func (a *asana) ListIssueLabelEvents(context.Context, int64, int64) ([]forge.LabelEvent, error) {
	return nil, a.notOffered("list issue label events")
}

func (a *asana) CreateIssueNote(context.Context, int64, int64, string) (forge.IssueNote, error) {
	return forge.IssueNote{}, a.notOffered("create issue note")
}
