package slacksvc

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"
)

// These tests use only symbols that exist without the Retry-After hold on install discovery, so
// they compile on (and fail against) the code before it.

// replyRateLimited makes method answer HTTP 429 with a Retry-After header of seconds.
func replyRateLimited(s *homeSlackServer, method, seconds string) {
	s.on(method, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", seconds)
		w.WriteHeader(http.StatusTooManyRequests)
	})
}

// A bots.info 429 for a token with no cached key must hold the next discovery of that token: the
// second InstallClient makes no Slack call.
func TestInstallClientRateLimitedDiscoveryIsNotRepeatedInsideRetryAfter(t *testing.T) {
	s := newHomeSlackServer(t)
	s.reply("auth.test", authTestGrid)
	replyRateLimited(s, "bots.info", "17")
	p, _ := homePosterOver(t, s, nil)
	ctx := context.Background()

	if _, _, err := p.InstallClient(ctx); err == nil {
		t.Fatal("first call: want the rate limit error")
	}
	if _, _, err := p.InstallClient(ctx); err == nil {
		t.Fatal("second call: want an error while Slack's Retry-After holds")
	}
	if a, b := s.count("auth.test"), s.count("bots.info"); a != 1 || b != 1 {
		t.Fatalf("two calls inside Retry-After made auth.test=%d bots.info=%d requests, want 1 and 1", a, b)
	}
}

// Two queued hook clears share the token: one rate limited discovery must serve both, so the drain
// makes one auth.test and one bots.info call in total.
//
// The poster here keeps its real clock while the publisher's clock is the fake one fixed at
// 2026-12-01 (the base-compatible helpers cannot inject the poster's clock). The test therefore
// relies on the real wall clock being later than that fake instant plus the 17s Retry-After: the
// hold's deadline then lies in the publisher's future, so the publisher's wake for the held clears is
// not yet due and the drain stops instead of retrying discovery.
func TestHomeRateLimitedDiscoveryIsSharedByQueuedClears(t *testing.T) {
	e := newHPEnv(t)
	s := newHomeSlackServer(t)
	s.reply("auth.test", authTestGrid)
	replyRateLimited(s, "bots.info", "17")
	poster, _ := homePosterOver(t, s, nil)
	pub, err := newHomePublisher(e.cfg, &hpDiscoveryAPI{hpSlack: e.slack, poster: poster})
	if err != nil {
		t.Fatalf("newHomePublisher: %v", err)
	}
	e.pub = pub

	e.pub.LinkChanged([]string{"U2", "U3"}, uuid.Nil)
	e.drain()

	if a, b := s.count("auth.test"), s.count("bots.info"); a != 1 || b != 1 {
		t.Fatalf("two queued clears made auth.test=%d bots.info=%d requests, want 1 and 1", a, b)
	}
}

// hpDiscoveryAPI runs the production poster's install discovery over real HTTP, then hands the
// rest of the Home surface to the fake workspace.
type hpDiscoveryAPI struct {
	*hpSlack
	poster *slackPoster
}

var _ homeAPI = (*hpDiscoveryAPI)(nil)

func (a *hpDiscoveryAPI) InstallClient(ctx context.Context) (*homeClient, string, error) {
	if _, _, err := a.poster.InstallClient(ctx); err != nil {
		return nil, "", err
	}
	return a.hpSlack.InstallClient(ctx)
}
