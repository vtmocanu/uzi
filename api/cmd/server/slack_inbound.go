package main

import "github.com/vtmocanu/uzi/api/internal/slacksvc"

// newSlackInbound builds the InboundHandler the Slack socket manager receives: an
// *slacksvc.Interactive, so the dialer can lane gate/question presses and answer
// modal submissions (PRD #4847 module 1). mux is the block-action fan-out; limiter is
// the flood window shared with the Replier; poster supplies the ephemeral notices and,
// being the production poster, the modal opener. The view router starts empty: the
// answer and gate modal responders register their callback_ids on it as they land.
func newSlackInbound(mux slacksvc.InboundMux, limiter *slacksvc.Limiter, poster slacksvc.Poster) slacksvc.InboundHandler {
	return slacksvc.NewInteractive(mux, limiter, slacksvc.ViewRouter{}, poster)
}
