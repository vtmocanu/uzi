package workersvc

import (
	"fmt"
	"strings"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/issueinput"
)

// The plan checker claim carries the lead run's frozen issue-comment snapshot; the code
// checker never does, and the candidate digest never moves with it.
func TestPlanCrossCheckIssueCommentsLiveDB(t *testing.T) {
	v2 := issueinput.SnapshotVersion
	for _, tc := range []struct {
		name, snapshot string
		check          func(t *testing.T, s *IssueCommentsSnapshot)
	}{
		{"v2 eligible", fmt.Sprintf(`{"version":%d,"comments":[{"author_username":"alice","author_forge_user_id":7,"created_at":"2026-01-01T00:00:00Z","body":"hello"}]}`, v2),
			func(t *testing.T, s *IssueCommentsSnapshot) {
				if len(s.Comments) != 1 || s.Comments[0].Body != "hello" || s.Unknown || s.Withheld {
					t.Fatalf("snapshot: %+v", s)
				}
			}},
		{"mixed", fmt.Sprintf(`{"version":%d,"withheld":true,"unknown":true,"comments":[`+
			`{"author_username":"alice","created_at":"2026-01-01T00:00:00Z","body":"ok"},`+
			`{"author_username":"mallory","created_at":"2026-01-02T00:00:00Z","body":"[Issue content withheld]","reason":"author_not_eligible"}]}`, v2),
			func(t *testing.T, s *IssueCommentsSnapshot) {
				if !s.Withheld || !s.Unknown || len(s.Comments) != 2 || s.Comments[1].Reason != "author_not_eligible" || s.Comments[0].Body != "ok" {
					t.Fatalf("snapshot: %+v", s)
				}
			}},
		{"legacy", `{"comments":[{"author_username":"alice","created_at":"2026-01-01T00:00:00Z","body":"legacy body"}]}`,
			func(t *testing.T, s *IssueCommentsSnapshot) {
				if !s.Unknown || len(s.Comments) != 1 || s.Comments[0].Body != "[Issue content withheld]" {
					t.Fatalf("snapshot: %+v", s)
				}
			}},
		{"unknown empty", fmt.Sprintf(`{"version":%d,"unknown":true,"comments":[]}`, v2),
			func(t *testing.T, s *IssueCommentsSnapshot) {
				if !s.Unknown || s.Comments == nil || len(s.Comments) != 0 {
					t.Fatalf("snapshot: %+v", s)
				}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCheckerCustodyFixture(t, "plan", "claude", "cross_check", false)
			f.env.exec("UPDATE runs SET issue_comments=$2::jsonb WHERE id=$1", f.lead, tc.snapshot)
			var stored string
			if err := f.env.pool.QueryRow(f.env.ctx, "SELECT encode(candidate_digest,'hex') FROM cross_checks WHERE checker_run_id=$1", f.child).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			p := f.claim(t)
			if p.IssueComments == nil {
				t.Fatal("plan checker claim missing lead issue comments")
			}
			tc.check(t, p.IssueComments)
			raw, err := MarshalCrossCheckClaim(p)
			if err != nil || !strings.Contains(string(raw), `"issue_comments"`) {
				t.Fatalf("marshalled plan claim lacks issue_comments: %v", err)
			}
			if p.CrossCheck.CandidateDigest != stored {
				t.Fatalf("candidate digest %s moved from stored %s", p.CrossCheck.CandidateDigest, stored)
			}
		})
	}

	t.Run("code child carries no comments", func(t *testing.T) {
		f := newCheckerCustodyFixture(t, "code", "codex", "cross_check", false)
		f.env.exec("UPDATE runs SET issue_comments=$2::jsonb WHERE id=$1", f.lead,
			fmt.Sprintf(`{"version":%d,"comments":[{"author_username":"alice","body":"hi"}]}`, v2))
		p := f.claim(t)
		if p.CrossCheck == nil || p.CrossCheck.Stage != "code" || p.IssueComments != nil {
			t.Fatalf("code claim: %+v comments=%+v", p.CrossCheck, p.IssueComments)
		}
	})
}
