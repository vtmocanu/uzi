package workersvc

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/vtmocanu/uzi/api/internal/issueinput"
)

func TestReplayIssueCommentsEmptyAndMalformed(t *testing.T) {
	id := uuid.New()
	for name, raw := range map[string][]byte{"nil": nil, "empty": {}, "malformed": []byte(`{"version":`)} {
		if got := replayIssueComments(id, raw); got != nil {
			t.Errorf("%s: want nil, got %+v", name, got)
		}
	}
}

func TestReplayIssueCommentsLegacyBecomesPlaceholder(t *testing.T) {
	raw := []byte(`{"comments":[{"author_username":"alice","body":"secret body"}]}`)
	got := replayIssueComments(uuid.New(), raw)
	if got == nil || !got.Unknown || got.Version != issueinput.SnapshotVersion || len(got.Comments) != 1 {
		t.Fatalf("legacy replay: %+v", got)
	}
	if c := got.Comments[0]; c.Body != issueinput.Placeholder || c.Reason != issueinput.Unknown || c.AuthorUsername != "alice" {
		t.Fatalf("legacy comment: %+v", c)
	}
}

func TestReplayIssueCommentsNullCommentsNormalisedToEmpty(t *testing.T) {
	for _, raw := range []string{`{"version":2,"comments":null}`, `{"version":2}`} {
		got := replayIssueComments(uuid.New(), []byte(raw))
		if got == nil || got.Comments == nil || len(got.Comments) != 0 {
			t.Fatalf("%s: %+v", raw, got)
		}
		out, err := json.Marshal(got)
		if err != nil || !strings.Contains(string(out), `"comments":[]`) {
			t.Fatalf("%s: wire %s %v", raw, out, err)
		}
	}
}

func TestReplayIssueCommentsPreservesClassification(t *testing.T) {
	raw := []byte(`{"version":2,"withheld":true,"unknown":true,"comments":[` +
		`{"author_username":"bob","body":"kept","reason":"author_not_eligible"}]}`)
	got := replayIssueComments(uuid.New(), raw)
	if got == nil || !got.Withheld || !got.Unknown || got.Truncated || len(got.Comments) != 1 {
		t.Fatalf("v2 replay: %+v", got)
	}
	if c := got.Comments[0]; c.Body != "kept" || c.Reason != issueinput.NotEligible {
		t.Fatalf("v2 comment: %+v", c)
	}
}

func TestReplayIssueCommentsCountCap(t *testing.T) {
	var cs []IssueCommentSnapshot
	for i := 0; i < maxIssueCommentsCount+5; i++ {
		cs = append(cs, IssueCommentSnapshot{AuthorUsername: "u", Body: "b"})
	}
	cs[len(cs)-1].Body = "newest"
	raw, _ := json.Marshal(IssueCommentsSnapshot{Version: issueinput.SnapshotVersion, Comments: cs})
	got := replayIssueComments(uuid.New(), raw)
	if got == nil || len(got.Comments) != maxIssueCommentsCount || !got.Truncated || got.Comments[len(got.Comments)-1].Body != "newest" {
		t.Fatalf("count cap: %+v", got)
	}
}

func TestReplayIssueCommentsByteCap(t *testing.T) {
	// Distinct bodies, so keeping the older large comment cannot pass for the newest.
	older := "older:" + strings.Repeat("x", maxIssueCommentsBytes/2+1)
	newest := "newest:" + strings.Repeat("z", maxIssueCommentsBytes/2+1)
	raw, _ := json.Marshal(IssueCommentsSnapshot{Version: issueinput.SnapshotVersion, Comments: []IssueCommentSnapshot{
		{Body: "old"}, {Body: older}, {Body: newest}}})
	got := replayIssueComments(uuid.New(), raw)
	if got == nil || !got.Truncated || len(got.Comments) != 1 || got.Comments[0].Body != newest {
		t.Fatalf("byte cap: want only the newest comment intact, got %+v", got)
	}
	// Nonuniform over-cap body: the retained text must be its PREFIX, not its tail.
	head := strings.Repeat("h", maxIssueCommentsBytes)
	huge := head + strings.Repeat("t", 10)
	raw, _ = json.Marshal(IssueCommentsSnapshot{Version: issueinput.SnapshotVersion, Comments: []IssueCommentSnapshot{{Body: huge}}})
	got = replayIssueComments(uuid.New(), raw)
	if got == nil || !got.Truncated || len(got.Comments) != 1 || got.Comments[0].Body != head {
		t.Fatalf("single over-cap body: want the %d-byte prefix, got %+v", maxIssueCommentsBytes, got)
	}
}
