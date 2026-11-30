package handler

import (
	"slices"
	"testing"
	"time"

	"github.com/vtmocanu/uzi/api/internal/runkind"
)

// Issue #4898: a minimal seam smoke test of supporting_failures through the real router and a
// real database. The full matrix lives in the LiveDB suite that follows it.

// A failed chat run (repo-less) and a failed issue run for one owner: the response reports the
// chat failure in supporting_failures, and every delivery figure still counts only the issue run.
func TestAnalyticsReliabilitySupportingFailuresSmokeLiveDB(t *testing.T) {
	f := newAnFixture(t, 2060)
	owner := f.user(false)
	repo, _ := f.repoOwnedBy(owner, "supsmoke")
	at := f.now.Add(-5 * time.Hour)
	f.relRun(relSeed{user: owner, repo: repo, status: "failed", origin: "agent_failure", created: at})
	chat := f.relRun(relSeed{user: owner, kind: runkind.Chat, status: "failed", origin: "agent_failure", created: at})

	dto, _ := f.rel(owner, "/api/analytics/reliability")
	if !dto.Applicable || dto.Totals.Current.Finished != 1 || dto.Totals.Current.Outcomes.Failed != 1 {
		t.Fatalf("delivery totals = applicable %v %+v, want only the issue run counted", dto.Applicable, dto.Totals.Current)
	}
	sf := dto.SupportingFailures
	if sf == nil {
		t.Fatal("supporting_failures missing from a live response")
	}
	var kinds []string
	for _, k := range sf.Kinds {
		kinds = append(kinds, k.Kind)
	}
	if want := []string{"cross_check", "judge", "chat", "eval_trial", "eval_grade"}; !slices.Equal(kinds, want) {
		t.Fatalf("supporting kinds = %v, want %v in order", kinds, want)
	}
	for _, k := range sf.Kinds {
		if k.Kind != "chat" {
			if k.Finished != 0 || k.Failed != 0 || k.Latest != nil {
				t.Fatalf("kind %s = %+v, want zero counts and no latest", k.Kind, k)
			}
			continue
		}
		if k.Finished != 1 || k.Failed != 1 || k.Latest == nil || k.Latest.RunID != chat.String() ||
			k.Latest.Origin != "agent_failure" || k.Latest.UserID != owner.String() {
			t.Fatalf("chat = %+v latest %+v, want finished 1, failed 1 and the chat run %s", k, k.Latest, chat)
		}
	}
}
