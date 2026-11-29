package main

import "github.com/vtmocanu/uzi/api/internal/slacksvc"

// newSlackInbound builds the InboundHandler the Slack socket manager receives: an
// *slacksvc.Interactive, so the dialer can lane gate/question presses and answer
// modal submissions (PRD #4847 module 1). mux is the block-action fan-out; limiter is
// the flood window shared with the Replier; views routes modal submissions by callback_id
// (the Answer modal registers uzi_answer); poster supplies the ephemeral notices and, being
// the production poster, the modal opener.
func newSlackInbound(mux slacksvc.InboundMux, limiter *slacksvc.Limiter, views slacksvc.ViewRouter, poster slacksvc.Poster) *slacksvc.Interactive {
	return slacksvc.NewInteractive(mux, limiter, views, poster)
}
