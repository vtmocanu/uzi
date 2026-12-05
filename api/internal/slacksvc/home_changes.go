package slacksvc

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Change-triggered publishes (PRD #4848 module 3 trigger (b), D4, plan section 5 "Change-triggered
// publishes"). The notifier marks a run for every markCard above Telemetry (a state, health,
// gate/question or decision mark), for the card sweep's status, terminal and invalidated marks and
// for an anchor invalidation, and not for a retry, wake or link-confirm mark (markCardAfter, WakeAt,
// OnLinkConfirmed); MarkRun is the only way in, and it only enqueues. Everything else runs on the
// publisher's goroutine:
//
//	mark -> owner and kind (one store read) -> viewer index -> one coalesced change job per Slack id
//
// A mark whose run is gone, is of a kind the Runs page never lists, or belongs to an owner who has
// no populated Home on display in this process (the viewer index) ends there: only owners who opened
// Home since the process started get change publishes, and a restart forgets them until they open
// again. Changes are best-effort: a mark dropped for lack of room, or a change that could not be
// published, is repaired by the owner's next open.
//
// A change job is a homeOpenJob of kind homeRefreshChange: Telemetry priority, no event hash, spaced
// like any populated publish (one Home read or publish per homeSpacing per Slack id, so a burst of
// changes is one publish of the latest state), skipped when the render equals the last published
// one. It carries the install, Slack id, owner and link generation of the viewer-index entry it came
// from. It never replaces or downgrades an open: a pending open for the same (install, Slack id)
// renders the current state anyway, so the change is dropped.

// MarkRun records that something about runID changed that a Home should show. It never blocks and is
// safe from any goroutine: the id joins a de-duplicated set of at most homeInputCap, and a mark that
// does not fit is dropped and counted (the next open repairs it).
func (p *HomePublisher) MarkRun(runID uuid.UUID) {
	if runID == uuid.Nil {
		return
	}
	p.mu.Lock()
	if _, ok := p.marks.get(runID); !ok {
		if p.marks.size() >= homeInputCap {
			p.markDrops++
		} else {
			p.marks.put(runID, runID)
		}
	}
	p.mu.Unlock()
	p.signal()
}

// takeMark removes and returns the oldest pending mark. It also reports, at Debug and once per
// change, that marks were dropped for lack of room.
func (p *HomePublisher) takeMark() (uuid.UUID, bool) {
	p.mu.Lock()
	id, ok := p.marks.takeFirst(func(uuid.UUID) bool { return true })
	drops := p.markDrops
	p.mu.Unlock()
	if drops != p.loggedMarkDrops {
		p.loggedMarkDrops = drops
		p.log.Debug("slacksvc: home change marks dropped: no room", "dropped", drops)
	}
	return id, ok
}

// resolveMark turns one mark into at most one pending change job.
func (p *HomePublisher) resolveMark(ctx context.Context, runID uuid.UUID) {
	if p.viewers.size() == 0 {
		return // nobody has a populated Home on display: there is nothing a change could refresh
	}
	row, err := db(ctx, func(c context.Context) (store.GetRunOwnerForSlackHomeRow, error) {
		return p.store.GetRunOwnerForSlackHome(c, runID)
	})
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) { // no row: the run is gone and the mark is stale
			p.warn("home run owner read failed", err)
		}
		return
	}
	if !runkind.Listed(row.Kind) {
		return // the Runs page never lists it, so no Home row can change
	}
	v, ok := p.viewers.get(row.UserID)
	if !ok {
		return
	}
	p.queueChange(row.UserID, v)
}

// queueChange makes the change job of v's (install, Slack id) carry owner's latest state: one pending
// change per Slack id, the newest owner and generation winning, its wake kept. A pending open for the
// same key drops it.
func (p *HomePublisher) queueChange(owner uuid.UUID, v homeViewer) {
	key := homeOpenKey{origin: v.install, slack: v.slack}
	if p.openPending(key) {
		return
	}
	if j, ok := p.changes.get(key); ok {
		j.owner, j.gen = owner, v.gen
		return
	}
	if p.changes.size() >= homeInputCap {
		p.changeDrops++
		p.log.Debug("slacksvc: home change dropped: queue full", "dropped", p.changeDrops)
		return
	}
	p.changes.put(key, &homeOpenJob{
		kind: homeRefreshChange, origin: v.install, slack: v.slack, owner: owner, gen: v.gen,
		arrivedAt: p.now(),
	})
}

func (p *HomePublisher) openPending(key homeOpenKey) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.opens.get(key)
	return ok
}

// takeChange removes and returns the first ready change job. A change whose Slack id has an open
// pending is dropped on the way: the open renders the current state.
func (p *HomePublisher) takeChange(now time.Time) *homeOpenJob {
	for {
		j, ok := p.changes.takeFirst(func(j *homeOpenJob) bool { return !j.readyAt.After(now) })
		if !ok {
			return nil
		}
		if !p.openPending(homeOpenKey{origin: j.origin, slack: j.slack}) {
			return j
		}
	}
}

// deferChange keeps j pending with a wake. A newer change for the same key supersedes it.
func (p *HomePublisher) deferChange(j *homeOpenJob, at time.Time) {
	j.readyAt = at
	key := homeOpenKey{origin: j.origin, slack: j.slack}
	if _, ok := p.changes.get(key); !ok {
		p.changes.put(key, j)
	}
}

// runChange runs one change job: bind the installation, drop a job built under another one BEFORE
// any resolve or Home read (its generation and Slack id mean nothing here), then refresh. Like an
// open, a change is dropped when there is no bot token to publish with.
func (p *HomePublisher) runChange(ctx context.Context, j *homeOpenJob) {
	b, err := p.bind(ctx)
	if err != nil {
		if at, ok := p.installDeferredWake(err); ok {
			p.deferChange(j, at)
			return
		}
		if p.bindFailed(err) {
			return
		}
		p.deferChange(j, p.failAt(&j.fails))
		return
	}
	if j.origin != b.key {
		p.originDrops++
		p.log.Debug("slacksvc: home change for another installation dropped", "dropped", p.originDrops)
		return
	}
	if at := p.refresh(ctx, b, j); !at.IsZero() {
		p.deferChange(j, at)
	}
}
