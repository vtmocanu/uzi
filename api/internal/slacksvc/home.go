package slacksvc

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
)

// The Slack App Home dashboard (PRD #4848). This file holds the data contract between the
// publisher and the application layer that reads a viewer's runs; the Slack-facing pieces are in
// home_poster.go (the Web API calls), socket.go (routing app_home_opened) and linker.go (the
// link-change hook).

// HomeRecheckBatch is how many ledger rows one re-check pass claims at most (startup, then every
// five minutes): the PRD's "up to 200 rows". It is the claim query's LIMIT and the size at which
// a repair sweep stops looking for more.
const HomeRecheckBatch = 200

// HomeData is everything one Home render reads for one uzi user. It is not one coherent read: the
// only production implementation (slackHomeSource.Home in cmd/server) reads the open decisions,
// the run list and the usage separately, so a run whose status changes between those reads can
// show in two sections until the next refresh. ReadAt is stamped before the first of them.
type HomeData struct {
	// Decisions are the viewer's open gates and questions, oldest waiting first, at most 11 (the
	// 10 shown plus one to prove there are more). They are not bounded by Runs: an old plan gate
	// still shows when 200 newer runs push it out of the list.
	Decisions []apitypes.RunListItemDTO
	// MoreDecisions reports decisions beyond the ones in Decisions: more than 10 survived the
	// filter, the fetch hit its own limit, or the run list holds a decision Decisions lacks.
	MoreDecisions bool
	// Runs is the viewer's run list as the Runs page returns it (the 200 most recent), newest
	// first.
	Runs []apitypes.RunListItemDTO
	// Usage is the viewer's own consumption, the source of the 7-day stat line.
	Usage apitypes.SelfUsageDTO
	// ReadAt is when the data was read. Windows are measured against it (a run finished within 24
	// hours of ReadAt), never against the render's own clock.
	ReadAt time.Time
}

// HomeSource reads the Home data for one uzi user. The application layer implements it (a
// request-free read over the same queries the web uses), so the publisher never touches handler
// code or an HTTP request.
type HomeSource interface {
	Home(ctx context.Context, ownerID uuid.UUID) (HomeData, error)
}
