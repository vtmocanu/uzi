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
	poster := slacksvc.NewPoster(func(context.Context) (string, error) { return "xoxb-test", nil }, &http.Client{})
	mux := slacksvc.InboundMux{}

	in := newSlackInbound(mux, lim, poster)

	i, ok := in.(*slacksvc.Interactive)
	if !ok {
		t.Fatalf("Config.Inbound must be *slacksvc.Interactive, got %T", in)
	}
	if i.Limiter != lim {
		t.Error("the Interactive must share the Replier's limiter instance")
	}
	if i.Opener == nil || i.Notices == nil {
		t.Errorf("the production poster must be wired as opener and notices: %+v", i)
	}
	if i.Views == nil {
		t.Error("a view router must be wired")
	}
}
