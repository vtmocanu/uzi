package evalsvc

import (
	"strings"
	"testing"
	"time"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func TestPublicationCIAttribution(t *testing.T) {
	head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	pr := forge.DraftMergeRequest{
		ID: 101, IID: 2, SourceRepositoryID: 42, TargetRepositoryID: 42,
		SourceRef: "refs/heads/uzi/eval/a", TargetRef: "refs/heads/main", HeadSHA: head, BaseSHA: base,
	}
	match := forge.DraftCheckPullRequest{
		ID: 101, IID: 2, SourceRepositoryID: 42, TargetRepositoryID: 42,
		SourceRef: "refs/heads/uzi/eval/a", TargetRef: "refs/heads/main", HeadSHA: head, BaseSHA: base,
	}
	sibling := match
	sibling.ID, sibling.IID, sibling.SourceRef = 102, 3, "refs/heads/uzi/eval/b"
	moved := match
	moved.BaseSHA = strings.Repeat("c", 40)
	wrongRepo := match
	wrongRepo.SourceRepositoryID++
	run := func(id, app int64, name, conclusion string, prs ...forge.DraftCheckPullRequest) forge.DraftCheckRun {
		return forge.DraftCheckRun{
			ID: id, AppID: app, Name: name, HeadSHA: head, Status: "completed", Conclusion: conclusion, PullRequests: prs,
		}
	}
	for _, tc := range []struct {
		name, state string
		runID       int64
		runs        []forge.DraftCheckRun
	}{
		{"exact", "passed", 1, []forge.DraftCheckRun{run(1, 7, "unit", "success", match)}},
		{"use the exact PR among shared heads", "passed", 1, []forge.DraftCheckRun{
			run(1, 7, "unit", "success", match), run(2, 7, "unit", "failure", sibling),
		}},
		{"same head different PR", "no_evidence", 0, []forge.DraftCheckRun{run(1, 7, "unit", "success", sibling)}},
		{"same head different repository", "no_evidence", 0, []forge.DraftCheckRun{run(1, 7, "unit", "success", wrongRepo)}},
		{"wrong base", "no_evidence", 0, []forge.DraftCheckRun{run(1, 7, "unit", "success", moved)}},
		{"wrong app and name", "no_evidence", 0, []forge.DraftCheckRun{
			run(1, 8, "unit", "success", match), run(2, 7, "Unit", "success", match),
		}},
		{"duplicate runs", "no_evidence", 0, []forge.DraftCheckRun{
			run(1, 7, "unit", "success", match), run(2, 7, "unit", "success", match),
		}},
		{"conflicting association", "no_evidence", 0, []forge.DraftCheckRun{run(1, 7, "unit", "success", moved, match)}},
		{"missing association", "no_evidence", 0, []forge.DraftCheckRun{run(1, 7, "unit", "success")}},
		{"skipped", "no_evidence", 0, []forge.DraftCheckRun{run(1, 7, "unit", "skipped", match)}},
		{"failure", "failed", 1, []forge.DraftCheckRun{run(1, 7, "unit", "failure", match)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state, id := attributePublicationCheck(pr, store.EvalTrialCheck{AppID: 7, CheckName: "unit"}, tc.runs)
			if state != tc.state || id.Int64 != tc.runID || id.Valid != (tc.runID > 0) {
				t.Fatalf("state=%s run=%+v, want %s/%d", state, id, tc.state, tc.runID)
			}
		})
	}
}

func TestPublicationCIBackoff(t *testing.T) {
	for i, bounds := range [][2]int{{15, 20}, {30, 40}, {60, 80}, {90, 120}, {90, 120}} {
		low, high := publicationCIDelay(int32(i), 1), publicationCIDelay(int32(i), 0)
		if low != time.Duration(bounds[0])*time.Second || high != time.Duration(bounds[1])*time.Second {
			t.Fatalf("attempt %d bounds %s..%s, want %v seconds", i, low, high, bounds)
		}
	}
}
