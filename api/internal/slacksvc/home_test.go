package slacksvc

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

// The PRD's "up to 200 rows" per re-check pass: the number is a contract with the claim query's
// limit, so it is pinned.
func TestHomeRecheckBatchIs200(t *testing.T) {
	if HomeRecheckBatch != 200 {
		t.Fatalf("HomeRecheckBatch = %d, the PRD says up to 200 rows per pass", HomeRecheckBatch)
	}
}

// resetStore resolves every owner to a fixed Slack id.
type resetStore struct{ slackID map[uuid.UUID]string }

func (s resetStore) GetSlackDeliveryForUser(_ context.Context, id uuid.UUID) (pgtype.Text, error) {
	return pgtype.Text{String: s.slackID[id], Valid: true}, nil
}

// resetPoster counts OpenDM calls.
type resetPoster struct{ opens atomic.Int64 }

func (p *resetPoster) OpenDM(_ context.Context, slackUserID string) (string, error) {
	p.opens.Add(1)
	return "D-" + slackUserID, nil
}

func TestDeliveryVerifierResetForgetsEveryCachedDM(t *testing.T) {
	ctx := context.Background()
	a, b := uuid.New(), uuid.New()
	fp := &resetPoster{}
	v := NewDeliveryVerifier(resetStore{slackID: map[uuid.UUID]string{a: "UA", b: "UB"}}, fp, nil)

	for _, o := range []uuid.UUID{a, b, a, b} {
		if _, _, verdict := v.VerifiedDM(ctx, o); verdict != VerdictMatch {
			t.Fatalf("verdict = %v", verdict)
		}
	}
	if got := fp.opens.Load(); got != 2 {
		t.Fatalf("OpenDM calls before Reset = %d, want 2 (one per Slack id, then cached)", got)
	}

	v.Reset()
	v.mu.Lock()
	dm, owners := len(v.dm), len(v.owner)
	v.mu.Unlock()
	if dm != 0 || owners != 0 {
		t.Fatalf("Reset left dm=%d owner=%d entries", dm, owners)
	}
	for _, o := range []uuid.UUID{a, b} {
		ch, id, verdict := v.VerifiedDM(ctx, o)
		if verdict != VerdictMatch || ch == "" || id == "" {
			t.Fatalf("after Reset: (%q, %q, %v)", ch, id, verdict)
		}
	}
	if got := fp.opens.Load(); got != 4 {
		t.Fatalf("OpenDM calls after Reset = %d, want 4 (both DMs resolved again)", got)
	}
	// The verifier is fully usable after a Reset: the new entries cache as before.
	v.VerifiedDM(ctx, a)
	if got := fp.opens.Load(); got != 4 {
		t.Fatalf("OpenDM calls = %d, want the post-Reset DM cached", got)
	}
}

// Reset takes the verifier's lock: concurrent resolves and resets neither race nor corrupt the
// maps (run under -race).
func TestDeliveryVerifierResetIsSafeAgainstConcurrentUse(t *testing.T) {
	ctx := context.Background()
	owners := make([]uuid.UUID, 8)
	ids := map[uuid.UUID]string{}
	for i := range owners {
		owners[i] = uuid.New()
		ids[owners[i]] = "U" + owners[i].String()
	}
	v := NewDeliveryVerifier(resetStore{slackID: ids}, &resetPoster{}, nil)
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				v.VerifiedDM(ctx, owners[i%len(owners)])
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				v.Reset()
			}
		}()
	}
	wg.Wait()
}

// resetInFlightPoster's OpenDM signals entry, then waits for release before answering.
type resetInFlightPoster struct {
	entered chan struct{}
	release chan struct{}
}

func (p *resetInFlightPoster) OpenDM(_ context.Context, slackUserID string) (string, error) {
	p.entered <- struct{}{}
	<-p.release
	return "D-old-" + slackUserID, nil
}

// An OpenDM that started under the old installation and returns after Reset must not refill the
// cache or be handed to the caller: the channel may belong to the previous workspace or app.
func TestDeliveryVerifierResetFencesInFlightOpenDM(t *testing.T) {
	ctx := context.Background()
	a := uuid.New()
	fp := &resetInFlightPoster{entered: make(chan struct{}), release: make(chan struct{})}
	v := NewDeliveryVerifier(resetStore{slackID: map[uuid.UUID]string{a: "UA"}}, fp, nil)

	type result struct {
		ch, id  string
		verdict Verdict
	}
	done := make(chan result, 1)
	go func() {
		ch, id, verdict := v.VerifiedDM(ctx, a)
		done <- result{ch, id, verdict}
	}()
	<-fp.entered // the old-install lookup is in flight
	v.Reset()
	close(fp.release)
	got := <-done
	if got.verdict != VerdictUnknown || got.ch != "" {
		t.Fatalf("in-flight OpenDM across Reset = (%q, %q, %v), want (\"\", \"\", VerdictUnknown)", got.ch, got.id, got.verdict)
	}
	v.mu.Lock()
	dm, owners := len(v.dm), len(v.owner)
	v.mu.Unlock()
	if dm != 0 || owners != 0 {
		t.Fatalf("stale lookup refilled the cache after Reset: dm=%d owner=%d", dm, owners)
	}
}
