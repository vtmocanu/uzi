package forge

import (
	"errors"
	"time"

	"github.com/google/uuid"
)

var (
	ErrUnsupported = errors.New("forge: operation unsupported")
	// ErrDraftRefused means GitHub explicitly rejected draft creation.
	// Any other create error requires reconciliation before retry or cleanup.
	ErrDraftRefused  = errors.New("forge: draft pull requests refused")
	ErrDraftEvidence = errors.New("forge: incomplete or conflicting draft evidence")
)

// DraftRepository carries the immutable repository ID and observed publication scope.
// A nonempty path or target constrains fresh routing checks.
type DraftRepository struct {
	ID         int64
	Visibility RepositoryVisibility
	Path       string
	TargetRef  string
}

type RepositoryVisibility string

const (
	RepositoryPublic   RepositoryVisibility = "public"
	RepositoryPrivate  RepositoryVisibility = "private"
	RepositoryInternal RepositoryVisibility = "internal"
)

// DraftMergeRequestInput uses fully qualified refs in the same repository.
type DraftMergeRequestInput struct {
	SourceRef, TargetRef string
	HeadSHA              string
	PublicationID        uuid.UUID
}

// DraftMergeRequest is positive GitHub PR evidence. PublicationID is nil when
// the body carries no single canonical publication marker. State and Draft
// describe observed values, including for closed or undrafted PRs.
type DraftMergeRequest struct {
	ID, IID                                int64
	NodeID, WebURL                         string
	SourceRepositoryID, TargetRepositoryID int64
	SourceRef, TargetRef                   string
	HeadSHA, BaseSHA                       string
	State                                  string
	Draft, Merged                          bool
	PublicationID                          uuid.UUID
	CreatedAt                              time.Time
}

// DraftCheckRun preserves the forge's per-run identity and state. PullRequests
// lists the associations reported on the run, including associations to other
// PRs on the same commit. Eval evidence requires an independent draft read.
type DraftCheckRun struct {
	ID, AppID                         int64
	HeadSHA, Name, Status, Conclusion string
	PullRequests                      []DraftCheckPullRequest
}

// DraftCheckPullRequest is a PR association from a check run. Refs are fully qualified.
type DraftCheckPullRequest struct {
	ID, IID                                int64
	SourceRepositoryID, TargetRepositoryID int64
	SourceRef, TargetRef                   string
	HeadSHA, BaseSHA                       string
}
