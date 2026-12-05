package slacksvc

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
)

// The real poster sends reply_broadcast only for PostThreadBroadcast, and refuses a broadcast with
// no thread before any request is made (#5022).
func TestPosterThreadBroadcastRequest(t *testing.T) {
	var (
		mu    sync.Mutex
		forms []url.Values
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		mu.Lock()
		forms = append(forms, r.PostForm)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"channel":"D1","ts":"1.2"}`))
	}))
	t.Cleanup(srv.Close)
	e := newPaceEnv()
	p := NewPoster(func(context.Context) (string, error) { return "test-bot-token", nil }, srv.Client(), e.b).(*slackPoster)
	p.apiURL = srv.URL
	last := func() url.Values {
		mu.Lock()
		defer mu.Unlock()
		if len(forms) == 0 {
			t.Fatal("no request reached the server")
		}
		return forms[len(forms)-1]
	}

	if _, err := p.PostThreadBroadcast(context.Background(), "D1", "1.0", "done", nil); err != nil {
		t.Fatal(err)
	}
	if f := last(); f.Get("reply_broadcast") != "true" || f.Get("thread_ts") != "1.0" {
		t.Fatalf("broadcast form = %v, want reply_broadcast=true and thread_ts=1.0", f)
	}

	if _, err := p.PostBlocks(context.Background(), "D1", "1.0", "done", nil); err != nil {
		t.Fatal(err)
	}
	if f := last(); f.Has("reply_broadcast") || f.Get("thread_ts") != "1.0" {
		t.Fatalf("a plain threaded PostBlocks must not send reply_broadcast: %v", f)
	}

	mu.Lock()
	before := len(forms)
	mu.Unlock()
	ctx := WithScheduledPacing(context.Background())
	if _, err := p.PostThreadBroadcast(ctx, "D1", "", "done", nil); !errors.Is(err, errEmptyBroadcastThread) {
		t.Fatalf("err = %v, want errEmptyBroadcastThread", err)
	}
	mu.Lock()
	after := len(forms)
	mu.Unlock()
	if after != before {
		t.Fatalf("an empty thread must send no request: %d -> %d", before, after)
	}
	if ScheduledPostFailed(ctx) {
		t.Fatal("a refused broadcast was never tried and must not mark the failed-post slot")
	}
}
