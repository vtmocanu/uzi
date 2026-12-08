package main

import (
	"context"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/slacksvc"
)

// The gateSubmitter adapter must satisfy everything the Slack handlers take: the gatekeeper, the
// modal handler and the replier through PlanGateSubmitter (which embeds the claim seam), and the
// notifier's reconciliation through GateClaimer.
var (
	_ slacksvc.PlanGateSubmitter = gateSubmitter{}
	_ slacksvc.GateClaimer       = gateSubmitter{}
	_ slacksvc.ViewHandler       = (*slacksvc.GateModals)(nil)
	_ slacksvc.ModalOpener       = (*slacksvc.Interactive)(nil)
)

type tagHandler struct{ tag string }

func (h tagHandler) HandleViewSubmission(context.Context, slacksvc.ViewSubmission) slacksvc.ViewResponse {
	return slacksvc.ViewResponse{ResponseAction: "errors", Errors: map[string]string{h.tag: h.tag}}
}

// Each modal's callback_id reaches its own handler; the two gate modals share one.
func TestSlackViewRouterRegistersEveryModal(t *testing.T) {
	r := slackViewRouter(tagHandler{"q"}, tagHandler{"g"})
	for callback, want := range map[string]string{
		slacksvc.CallbackAnswer: "q",
		slacksvc.CallbackRevise: "g",
		slacksvc.CallbackReject: "g",
	} {
		resp := r.HandleViewSubmission(context.Background(), slacksvc.ViewSubmission{CallbackID: callback})
		if resp.Errors[want] != want {
			t.Errorf("callback %q routed to %+v, want handler %q", callback, resp, want)
		}
	}
	if resp := r.HandleViewSubmission(context.Background(), slacksvc.ViewSubmission{CallbackID: "uzi_unknown"}); resp.ResponseAction != "" || len(resp.Errors) != 0 {
		t.Errorf("an unknown callback closes the modal: %+v", resp)
	}
}
