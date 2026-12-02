package main

import (
	"context"
	"net/http"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/slacksvc"
)

// The Slack socket manager must receive an *Interactive (the dialer type-asserts it
// to lane gate/question presses and answer modal submissions); a plain InboundMux
// would silently degrade every submission to an empty ACK.
func TestSlackInboundWiringPassesInteractive(t *testing.T) {
	lim := slacksvc.NewLimiter()
	poster := slacksvc.NewPoster(func(context.Context) (string, error) { return "xoxb-test", nil }, &http.Client{}, nil)
	mux := slacksvc.InboundMux{}

	i := newSlackInbound(mux, lim, slacksvc.ViewRouter{}, poster)
	if i.Limiter != lim {
		t.Error("the Interactive must share the Replier's limiter instance")
	}
	if i.Opener == nil || i.Notices == nil {
		t.Errorf("the production poster must be wired as opener and notices: %+v", i)
	}
	if i.Views == nil {
		t.Error("a view router must be wired")
	}

	// A live run card press (PRD #4846) draws on the per-user flood window in the interactive
	// transport, which reads Interactive.Limiter and nothing else; CardActions holds no limiter. So
	// the window the Interactive holds must be the one the Replier and the question buttons use: a
	// budget spent on the shared instance is spent for the Interactive's card presses too.
	const card = "Ucard"
	spent := 0
	for lim.Allow(card) {
		spent++
	}
	if spent != 20 {
		t.Fatalf("the shared limiter admitted %d events in a window, want its 20-per-minute budget", spent)
	}
	if i.Limiter.Allow(card) {
		t.Error("a card press must draw on the shared limiter passed to newSlackInbound: its budget was spent, yet the Interactive's window admitted another event")
	}
}
