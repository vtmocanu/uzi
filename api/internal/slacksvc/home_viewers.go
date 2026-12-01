package slacksvc

import "github.com/google/uuid"

// The viewer index (PRD #4848 D4, plan section 5 "Change-triggered publishes"): which owners have a
// populated Home on display under the current installation, so a change to one of their runs
// publishes and a change to anyone else's costs nothing. Process-local and owned by the publisher's
// one goroutine, so it takes no lock.
//
// SET after a definite populated success only (send returned nil, or the open found Slack already
// showing the render): a failed, ambiguous or never-made publish proves nothing about what Slack
// shows. REMOVED, for the Slack id, when a clear is about to be sent for it (one the budget then
// denies included) and when a courtesy view is considered for it (whether or not it is then sent),
// on a fence failure (the link moved), on a hash conflict (Slack's view is not what we think), and
// wholesale on an installation change. KEPT when a re-checked clear is dropped because the current
// link owns the row:
// nothing was sent, so the viewer's Home is untouched. A restart forgets the index: only owners who
// opened Home in this process get change publishes, and the persisted ledger (slack_home_views) is
// what revocation relies on.

// homeViewerCap bounds the index. At the cap the oldest entry is evicted: an evicted owner simply
// gets no change publish until their next open.
const homeViewerCap = 1000

// homeViewer is where one owner's populated Home is shown, as of the publish that set it.
type homeViewer struct {
	install string // the installation key the Home was published under
	slack   string // the Slack id it was published to
	gen     string // the link generation it was built for
	seq     uint64 // when it was set; the eviction order
}

type homeViewers struct {
	byOwner map[uuid.UUID]homeViewer
	seq     uint64
}

func newHomeViewers() *homeViewers {
	return &homeViewers{byOwner: map[uuid.UUID]homeViewer{}}
}

func (v *homeViewers) size() int { return len(v.byOwner) }

func (v *homeViewers) get(owner uuid.UUID) (homeViewer, bool) {
	e, ok := v.byOwner[owner]
	return e, ok
}

// set records that owner's populated Home is on display at (install, slack). Any other owner's entry
// for the same Slack id is stale (the id was relinked) and goes with it.
func (v *homeViewers) set(owner uuid.UUID, install, slack, gen string) {
	v.dropSlack(slack)
	if _, ok := v.byOwner[owner]; !ok && len(v.byOwner) >= homeViewerCap {
		v.evictOldest()
	}
	v.seq++
	v.byOwner[owner] = homeViewer{install: install, slack: slack, gen: gen, seq: v.seq}
}

// dropSlack removes every entry that names slack.
func (v *homeViewers) dropSlack(slack string) {
	for owner, e := range v.byOwner {
		if e.slack == slack {
			delete(v.byOwner, owner)
		}
	}
}

func (v *homeViewers) clear() { clear(v.byOwner) }

func (v *homeViewers) evictOldest() {
	var oldest uuid.UUID
	var least uint64
	first := true
	for owner, e := range v.byOwner {
		if first || e.seq < least {
			oldest, least, first = owner, e.seq, false
		}
	}
	if !first {
		delete(v.byOwner, oldest)
	}
}
