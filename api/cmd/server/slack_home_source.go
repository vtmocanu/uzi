package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/handler"
	"github.com/vtmocanu/uzi/api/internal/slacksvc"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// The Slack App Home data source (PRD #4848): the application-layer half of slacksvc.HomeSource,
// read through the handler's request-free viewer methods so the Home shows exactly what the web
// Runs page and the usage page show the same owner.

var (
	// errSlackHomeNoHandler is what a Home read returns before SetHandler ran. The publisher is
	// constructed ahead of the Slack manager and the handler after it, so a read in that window must
	// fail rather than answer with an empty Home.
	errSlackHomeNoHandler = errors.New("slack home: the run reader is not wired yet")
	// errSlackHomeOwnerInactive is what a Home read returns for a deactivated owner: no run data is
	// read for an account that may no longer see it.
	errSlackHomeOwnerInactive = errors.New("slack home: the owner is not active")
)

// slackHomeUsers is the one store read the source makes. *store.Queries implements it.
type slackHomeUsers interface {
	GetUserByID(ctx context.Context, id uuid.UUID) (store.User, error)
}

// slackHomeReader is the three request-free handler reads one Home render takes. *handler.Handler
// implements it; each takes the viewer as an argument and scopes every query to viewer.ID.
type slackHomeReader interface {
	RunListForViewer(ctx context.Context, viewer store.User) ([]apitypes.RunListItemDTO, error)
	OpenDecisionsForViewer(ctx context.Context, viewer store.User) ([]apitypes.RunListItemDTO, bool, error)
	SelfUsageForViewer(ctx context.Context, viewer store.User) (apitypes.SelfUsageDTO, error)
}

var (
	_ slackHomeUsers      = (*store.Queries)(nil)
	_ slackHomeReader     = (*handler.Handler)(nil)
	_ slacksvc.HomeSource = (*slackHomeSource)(nil)
	// The daily digest reads the owner's open decisions and usage through the same source (PRD #4850).
	_ slacksvc.DigestSource = (*slackHomeSource)(nil)
)

// slackHomeSource is the slacksvc.HomeSource. It loads the owner and reads the Home data as that
// owner, never widened to an admin's view. The handler does not exist yet when the source is built
// (the publisher it feeds must be constructed before the Slack manager captures its handlers), so
// SetHandler binds it later, before the publisher's goroutine starts; a read before that errors.
type slackHomeSource struct {
	users slackHomeUsers
	// now is the clock ReadAt is taken from.
	now func() time.Time

	mu     sync.RWMutex
	reader slackHomeReader
}

// newSlackHomeSource is a source over users with no run reader bound yet.
func newSlackHomeSource(users slackHomeUsers) *slackHomeSource {
	return &slackHomeSource{users: users, now: time.Now}
}

// SetHandler binds the run reader. Call it once, after the handler is built and before the
// publisher's Run and the notifier's Run (whose digest scheduler reads through the same source) start.
func (s *slackHomeSource) SetHandler(r slackHomeReader) {
	s.mu.Lock()
	s.reader = r
	s.mu.Unlock()
}

func (s *slackHomeSource) runReader() slackHomeReader {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.reader
}

// Home reads one owner's Home data. It returns an error and no data when the run reader is not
// bound, the owner cannot be loaded, the owner is not active, or any of the three reads fails: a
// partial Home would show a section as empty that is really unread. The handler logs each failing
// read's cause itself.
//
// ReadAt is the clock reading taken BEFORE the three reads, so the data is never older than the
// instant it is stamped with: the "Updated" stamp can understate how fresh the view is, never
// overstate it, and the 24-hour finished window opens a moment earlier rather than later.
func (s *slackHomeSource) Home(ctx context.Context, ownerID uuid.UUID) (slacksvc.HomeData, error) {
	reader, owner, err := s.viewer(ctx, ownerID)
	if err != nil {
		return slacksvc.HomeData{}, err
	}
	readAt := s.now()
	decisions, more, err := reader.OpenDecisionsForViewer(ctx, owner)
	if err != nil {
		return slacksvc.HomeData{}, fmt.Errorf("read open decisions: %w", err)
	}
	runs, err := reader.RunListForViewer(ctx, owner)
	if err != nil {
		return slacksvc.HomeData{}, fmt.Errorf("read run list: %w", err)
	}
	usage, err := reader.SelfUsageForViewer(ctx, owner)
	if err != nil {
		return slacksvc.HomeData{}, fmt.Errorf("read self usage: %w", err)
	}
	return slacksvc.HomeData{
		Decisions:     decisions,
		MoreDecisions: more,
		Runs:          runs,
		Usage:         usage,
		ReadAt:        readAt,
	}, nil
}

// Digest reads what one owner's daily digest renders besides its own tables: the open decisions and
// the 7-day usage (PRD #4850), as the owner, never widened to an admin's view. Like Home it returns an
// error and no data when the run reader is not bound, the owner cannot be loaded or is not active, or
// either read fails: a digest with a section silently empty would claim nothing waits. ReadAt is taken
// before the reads, so the waiting ages rendered from it never overstate how long something has waited.
func (s *slackHomeSource) Digest(ctx context.Context, ownerID uuid.UUID) (slacksvc.DigestData, error) {
	reader, owner, err := s.viewer(ctx, ownerID)
	if err != nil {
		return slacksvc.DigestData{}, err
	}
	readAt := s.now()
	decisions, more, err := reader.OpenDecisionsForViewer(ctx, owner)
	if err != nil {
		return slacksvc.DigestData{}, fmt.Errorf("read open decisions: %w", err)
	}
	usage, err := reader.SelfUsageForViewer(ctx, owner)
	if err != nil {
		return slacksvc.DigestData{}, fmt.Errorf("read self usage: %w", err)
	}
	return slacksvc.DigestData{Decisions: decisions, MoreDecisions: more, Usage: usage, ReadAt: readAt}, nil
}

// viewer is the bound run reader and the loaded, active owner as a viewer: never an admin's view (an
// admin sees every user's runs, and the Home and the digest are the owner's own).
func (s *slackHomeSource) viewer(ctx context.Context, ownerID uuid.UUID) (slackHomeReader, store.User, error) {
	reader := s.runReader()
	if reader == nil {
		return nil, store.User{}, errSlackHomeNoHandler
	}
	owner, err := s.users.GetUserByID(ctx, ownerID)
	if err != nil {
		return nil, store.User{}, fmt.Errorf("load home owner: %w", err)
	}
	if !owner.IsActive {
		return nil, store.User{}, errSlackHomeOwnerInactive
	}
	owner.IsAdmin = false
	return reader, owner, nil
}
