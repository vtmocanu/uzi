package issuetracker

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/vtmocanu/uzi/api/internal/forge"
)

// maxListedWorkspaces bounds how many workspaces an ErrWorkspaceRequired message names.
const maxListedWorkspaces = 20

// userFields is what users/me is asked for.
const userFields = "gid,name,email,workspaces.gid,workspaces.name"

func (a *asana) fetchUser(ctx context.Context) (asanaUser, error) {
	var out asData[asanaUser]
	_, _, err := a.do(ctx, asCall{
		path:  []string{"users", "me"},
		query: url.Values{"opt_fields": {userFields}},
		limit: objectBytes,
		prov:  forge.ResponseSuccess,
	}, &out)
	if err != nil {
		return asanaUser{}, err
	}
	if !ValidIDFor(KindAsana, out.Data.GID) {
		return asanaUser{}, a.fail("asana: account with a malformed id in the response")
	}
	return out.Data, nil
}

// VerifyToken implements Driver. It reads users/me and decides the workspace the
// connection is bound to (PRD #4765 A4): the one named in Options.Workspace, which must be
// among the account's; or, with none named, the account's only workspace. An account with
// several workspaces and none named is ErrWorkspaceRequired, listing them; there is no
// listing before the token is stored.
func (a *asana) VerifyToken(ctx context.Context) (Account, error) {
	u, err := a.fetchUser(ctx)
	if err != nil {
		return Account{}, err
	}
	var valid []asRef
	for _, w := range u.Workspaces {
		if ValidIDFor(KindAsana, w.GID) {
			valid = append(valid, w)
		}
	}
	var ws string
	switch {
	case a.workspace != "":
		for _, w := range valid {
			if w.GID == a.workspace {
				ws = w.GID
			}
		}
		if ws == "" {
			return Account{}, a.red.sentinel(ErrWorkspaceUnknown, 0, "")
		}
	case len(valid) == 1:
		ws = valid[0].GID
	case len(valid) == 0:
		return Account{}, a.fail("asana: the account belongs to no workspace")
	default:
		return Account{}, a.red.sentinel(ErrWorkspaceRequired, 0, workspaceChoices(valid))
	}
	login := strings.TrimSpace(u.Email)
	if login == "" {
		login = strings.TrimSpace(u.Name)
	}
	if login == "" {
		login = u.GID
	}
	return Account{ID: u.GID, Login: login, Workspace: ws}, nil
}

// workspaceChoices renders the workspaces a connect request may name: gid and name.
func workspaceChoices(ws []asRef) string {
	parts := make([]string, 0, len(ws))
	for i, w := range ws {
		if i == maxListedWorkspaces {
			parts = append(parts, "...")
			break
		}
		parts = append(parts, fmt.Sprintf("%s (%s)", w.GID, quoteName(w.Name)))
	}
	return strings.Join(parts, ", ")
}

// connAccountID returns the gid of the account the token belongs to, asking Asana once
// and keeping the answer for the driver's lifetime. A failed lookup is not kept.
func (a *asana) connAccountID(ctx context.Context) (string, error) {
	a.accountMu.Lock()
	defer a.accountMu.Unlock()
	if a.account != nil {
		return a.account.GID, nil
	}
	u, err := a.fetchUser(ctx)
	if err != nil {
		return "", err
	}
	a.account = &u
	return u.GID, nil
}

// MapsAuthor reports whether author is the connection's own account (PRD #4765 A10): the
// gid of users/me, compared exactly. An empty author never maps, so a task or story with
// no creator (a form, a rule, an integration) is unmapped. The consumer declares the
// interface (issueinput.AuthorMapper); the assertion in the tests only guards the method.
func (a *asana) MapsAuthor(ctx context.Context, author string) (bool, error) {
	if author == "" {
		return false, nil
	}
	id, err := a.connAccountID(ctx)
	if err != nil {
		return false, err
	}
	return id == author, nil
}

// IssueTextMapped is always false on Asana (PRD #4765 A10), once the task is known to be
// in the bound project: a task's stories cannot prove who wrote its current title and
// body, because Asana consolidates some stories and an author can delete their own, so
// a third party's edit can leave no trace. The verdict is therefore permission_unknown,
// which lets a manual start proceed, lets a scheduled start plan, and keeps a scheduled
// plan waiting for a person.
func (a *asana) IssueTextMapped(ctx context.Context, projectID, issueIID int64) (bool, error) {
	if _, err := a.resolveTask(ctx, projectID, issueIID, taskFields); err != nil {
		return false, err
	}
	return false, nil
}
