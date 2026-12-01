package slacksvc

import (
	"context"
	"sync"
	"testing"
)

// afterViews is a view handler that also implements AfterResponder and records what the
// transport had already done when it was told the ACK went out.
type afterViews struct {
	respond func() ViewResponse
	ack     *fakeAcker
	mu      sync.Mutex
	acksAtA []int
	offers  []NoticeOffer
}

func (a *afterViews) HandleViewSubmission(context.Context, ViewSubmission) ViewResponse {
	return a.respond()
}

func (a *afterViews) AfterResponse(_ context.Context, _ ViewSubmission, offer NoticeOffer) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.acksAtA = append(a.acksAtA, a.ack.count("e1"))
	a.offers = append(a.offers, offer)
}

func (a *afterViews) calls() int { a.mu.Lock(); defer a.mu.Unlock(); return len(a.acksAtA) }

// The lane item tells an AfterResponder once the ACK went out, also when the handler panicked
// (the recovered panic still ACKs empty, then the hook runs), and hands it the process worker's offer.
func TestSubmissionAfterResponseRunsAfterTheACKEvenOnAPanic(t *testing.T) {
	for _, tc := range []struct {
		name    string
		respond func() ViewResponse
	}{
		{"normal", func() ViewResponse { return ViewResponse{} }},
		{"panic", func() ViewResponse { panic("handler blew up") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ack := &fakeAcker{}
			views := &afterViews{respond: tc.respond, ack: ack}
			i := &Interactive{Views: views}
			d := newDeps(t, i)
			handleInteractive(context.Background(), ack, d, req("e1"), submitCB("U1", callbackRevise, "feedback"))
			eventually(t, "the AfterResponse hook", func() bool { return views.calls() == 1 })
			views.mu.Lock()
			defer views.mu.Unlock()
			if views.acksAtA[0] != 1 {
				t.Fatalf("the hook ran with %d ACKs sent, want it after exactly 1", views.acksAtA[0])
			}
			if views.offers[0] == nil {
				t.Fatal("the hook must receive the async notice offer")
			}
		})
	}
}

// The offer reaches a process-lifetime worker that runs the job and survives a panicking one.
func TestNoticeOfferRunsJobsOnTheProcessWorker(t *testing.T) {
	i := &Interactive{}
	offer := i.NoticeOffer()
	done := make(chan struct{})
	if !offer(func(context.Context) { panic("job blew up") }) {
		t.Fatal("the first offer must be accepted")
	}
	if !offer(func(context.Context) { close(done) }) {
		t.Fatal("the second offer must be accepted")
	}
	eventually(t, "the second job to run after the first panicked", func() bool {
		select {
		case <-done:
			return true
		default:
			return false
		}
	})
}
