package workersvc

import (
	"encoding/json"
	"log/slog"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/vtmocanu/uzi/api/internal/issueinput"
)

// maxIssueCommentsBytes bounds the stored/rendered comment thread, in the spirit
// of handler.MaxForgeBodyBytes (32768). Measured over the sum of comment bodies.
const maxIssueCommentsBytes = 32768

// maxIssueCommentsCount bounds claim and review-comment metadata.
const maxIssueCommentsCount = 200

// IssueCommentSnapshot is one human comment captured at run creation (PRD #381 D7).
type IssueCommentSnapshot struct {
	AuthorUsername    string    `json:"author_username"`
	AuthorForgeUserID int64     `json:"author_forge_user_id"`
	CreatedAt         time.Time `json:"created_at"`
	Body              string    `json:"body"`
	Reason            string    `json:"reason,omitempty"`
}

// IssueCommentsSnapshot is the structured JSONB stored in runs.issue_comments and
// carried on the claim. Truncated is set whenever the thread was clipped to fit the
// bounds: older comments dropped by the count or byte cap, or a single over-cap
// newest body trimmed in place — i.e. the agent is not seeing the whole thread.
type IssueCommentsSnapshot struct {
	Version   int                    `json:"version,omitempty"`
	Withheld  bool                   `json:"withheld,omitempty"`
	Unknown   bool                   `json:"unknown,omitempty"`
	Comments  []IssueCommentSnapshot `json:"comments"`
	Truncated bool                   `json:"truncated"`
}

// truncateCommentBody caps s at maxIssueCommentsBytes without splitting a UTF-8 rune,
// trimming any partial trailing rune left by the byte-boundary slice. It mirrors
// handler.truncateForgeBody's rune-safe cut so a single over-cap comment body never
// ships an invalid-UTF-8 fragment.
func truncateCommentBody(s string) string {
	if len(s) <= maxIssueCommentsBytes {
		return s
	}
	b := []byte(s)[:maxIssueCommentsBytes]
	for len(b) > 0 {
		if r, size := utf8.DecodeLastRune(b); r == utf8.RuneError && size <= 1 {
			b = b[:len(b)-1]
			continue
		}
		break
	}
	return string(b)
}

// replayIssueComments decodes a run's stored issue-comments snapshot for a claim.
// A malformed column degrades to nil-and-log rather than failing the claim, matching
// the milestone decode: the column is data a prior write left, not an invariant of
// the claim. Empty raw yields nil. A null or missing comments list is normalised to
// an empty non-nil slice so the wire never carries "comments":null.
func replayIssueComments(runID uuid.UUID, raw []byte) *IssueCommentsSnapshot {
	if len(raw) == 0 {
		return nil
	}
	var snap IssueCommentsSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		slog.Error("workersvc: decode run issue comments", "run_id", runID, "error", err)
		return nil
	}
	// Legacy snapshots have no permission classification. Never refetch or
	// unlock their bodies during claim/resume.
	if snap.Version != issueinput.SnapshotVersion {
		snap.Unknown = true
		for i := range snap.Comments {
			snap.Comments[i].Body = issueinput.Placeholder
			snap.Comments[i].Reason = issueinput.Unknown
		}
	}
	if len(snap.Comments) > maxIssueCommentsCount {
		snap.Comments = snap.Comments[len(snap.Comments)-maxIssueCommentsCount:]
		snap.Truncated = true
	}
	total := 0
	start := len(snap.Comments)
	for i := len(snap.Comments) - 1; i >= 0; i-- {
		if total+len(snap.Comments[i].Body) > maxIssueCommentsBytes {
			if start == len(snap.Comments) {
				snap.Comments[i].Body = truncateCommentBody(snap.Comments[i].Body)
				start = i
			}
			snap.Truncated = true
			break
		}
		total += len(snap.Comments[i].Body)
		start = i
	}
	snap.Comments = snap.Comments[start:]
	for i := range snap.Comments {
		snap.Comments[i].AuthorUsername = issueinput.AuthorName(snap.Comments[i].AuthorUsername)
	}
	if snap.Comments == nil {
		snap.Comments = []IssueCommentSnapshot{}
	}
	snap.Version = issueinput.SnapshotVersion
	return &snap
}
