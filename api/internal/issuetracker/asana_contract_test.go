package issuetracker_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/issuetracker"
	"github.com/vtmocanu/uzi/api/internal/issuetracker/asanatest"
	"github.com/vtmocanu/uzi/api/internal/issuetracker/issuetrackertest"
)

func TestAsanaContract(t *testing.T) {
	issuetrackertest.RunContract(t, func(t *testing.T) issuetrackertest.Subject {
		srv := asanatest.NewServer(t)
		refs := issuetracker.NewMemoryTaskRefs()
		project := srv.AddProject(srv.WorkspaceGID, "Project")
		open := srv.AddSection(project, "Inbox")
		columns := []string{"column-a", "column-b"}
		mapped := map[string]string{columns[0]: "Doing", columns[1]: "Review"}
		columnBySection := map[string]string{open: ""}
		for col, name := range mapped {
			columnBySection[srv.AddSection(project, name)] = col
		}
		drv, err := issuetracker.NewAsanaOver(issuetracker.Options{
			BaseURL:        srv.URL,
			Token:          srv.Token,
			Workspace:      srv.WorkspaceGID,
			Project:        issuetracker.ProjectRef{ID: project, ShortName: "TEST"},
			ProjectID:      contractProjectID,
			EligibilityTag: issuetracker.TagRef{ID: srv.AddTag(srv.WorkspaceGID, "uzi"), Name: "uzi"},
			TaskRefs:       refs,
			OpenState:      "Inbox",
			ClosedState:    "Completed",
			ColumnStates:   mapped,
		}, srv.Client().Transport)
		if err != nil {
			t.Fatal(err)
		}
		gid := func(t *testing.T, iid int64) string {
			t.Helper()
			g, err := refs.External(t.Context(), iid)
			if err != nil {
				t.Fatal(err)
			}
			return g
		}
		return issuetrackertest.Subject{
			IssueTracker:        drv,
			ProjectID:           contractProjectID,
			OtherProjectID:      contractProjectID + 1,
			WantProjectGuardErr: issuetracker.ErrProjectMismatch,
			NoteIDUnset:         true,
			NoDescriptionUpdate: true,
			HumanAuthor:         srv.OtherUserGID,
			Columns:             columns,
			PlanMove:            func(_ *testing.T, _ int64, column string) forge.ColumnMove { return forge.ColumnMove{Column: column} },
			ColumnOf: func(ctx context.Context, iid int64) (string, error) {
				g, err := refs.External(ctx, iid)
				if err != nil {
					return "", err
				}
				section := srv.TaskSection(g, project)
				col, ok := columnBySection[section]
				if !ok {
					return "", fmt.Errorf("unexpected section %q", section)
				}
				return col, nil
			},
			SeedHumanComment: func(t *testing.T, iid int64, author, body string) {
				srv.AddStory(gid(t, iid), asanatest.Comment, author, body)
			},
			MoveIssue: func(t *testing.T, iid int64) { srv.RemoveFromProject(gid(t, iid), project) },
		}
	})
}
