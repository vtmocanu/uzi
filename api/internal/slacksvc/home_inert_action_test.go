package slacksvc

import (
	"context"
	"fmt"
	"reflect"
	"testing"
)

// A Home URL button opens its link in the client, and Slack also reports the press as a block
// action. Nothing may act on it: it is acknowledged, and every handler of the production mux
// ignores it. The dependencies below are tripwires (an embedded nil interface panics on any
// call), so a handler that reaches for its store, its submitter or Slack fails the test.

type tripGateStore struct{ GateStore }

type tripPlanSubmitter struct{ PlanGateSubmitter }

type tripLinkerStore struct{ LinkerStore }

type tripChatStore struct{ ChatActionStore }

type tripChatSubmitter struct{ ChatActionSubmitter }

type tripQuestionStore struct{ QuestionStore }

type tripQuestionSubmitter struct{ QuestionSubmitter }

type tripQuestionPoster struct{ QuestionPoster }

type tripPoster struct{ Poster }

// homeConsumers are the block-action consumers of the production mux (cmd/server: the linker,
// the gatekeeper, the chat actions and the question actions), each over tripwire dependencies.
func homeConsumers() map[string]InboundHandler {
	return map[string]InboundHandler{
		"linker":      NewLinker(tripLinkerStore{}, tripPoster{}, nil),
		"gatekeeper":  NewGatekeeper(tripGateStore{}, tripPlanSubmitter{}, tripPoster{}, nil),
		"chatactions": NewChatActions(tripChatStore{}, tripChatSubmitter{}, tripPoster{}, nil, nil),
		"questions":   NewQuestionActions(tripQuestionStore{}, tripQuestionSubmitter{}, tripQuestionPoster{}, nil, nil, nil),
	}
}

// homePress runs one handler on one press and reports a panic (a touched dependency) instead of
// crashing the run.
func homePress(h InboundHandler, a BlockAction) (acted any) {
	defer func() { acted = recover() }()
	h.HandleBlockAction(context.Background(), a)
	return nil
}

func TestHomeOpenIsIgnoredByEveryBlockActionConsumer(t *testing.T) {
	values := map[string]string{
		"no value":    "",
		"a run id":    homeID(1),
		"a gate-ish":  `{"run_id":"` + homeID(1) + `","question_id":"q1","digest":"d"}`,
		"free text":   "approve",
		"a long blob": fmt.Sprintf("%0500d", 7),
	}
	for name, h := range homeConsumers() {
		for vn, v := range values {
			t.Run(name+"/"+vn, func(t *testing.T) {
				a := BlockAction{SlackUserID: "U1", ActionID: ActionHomeOpen, Value: v, ChannelID: "D1", MessageTS: "1700000000.000100", TriggerID: "trig"}
				if acted := homePress(h, a); acted != nil {
					t.Fatalf("%s acted on %s (it touched a dependency: %v)", name, ActionHomeOpen, acted)
				}
			})
		}
	}
}

// Slack reports the press of a URL button as an ordinary block action: the transport
// acknowledges it before anything runs and hands it to the mux inline, never on a user lane.
func TestHomeOpenIsAckedFirstAndRoutedInline(t *testing.T) {
	log := &eventLog{}
	var mux InboundMux
	mux = append(mux, funcInbound(func(_ context.Context, a BlockAction) { log.add("handle:" + a.ActionID) }))
	for _, name := range []string{"linker", "gatekeeper", "chatactions", "questions"} {
		mux = append(mux, homeConsumers()[name])
	}
	d := newDeps(t, &Interactive{Mux: mux})
	ack := &fakeAcker{log: log}

	var panicked any
	func() {
		defer func() { panicked = recover() }()
		handleInteractive(context.Background(), ack, d, req("e1"), pressCB("U1", ActionHomeOpen))
	}()
	if panicked != nil {
		t.Fatalf("a consumer acted on the press: %v", panicked)
	}
	if got, want := log.all(), []string{"ack:e1", "handle:" + ActionHomeOpen}; !reflect.DeepEqual(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
	if n := ack.count("e1"); n != 1 {
		t.Fatalf("envelope acked %d times, want once", n)
	}
	if !lanesIdle(d) {
		t.Fatal("a Home URL press must not touch a user lane")
	}
}

// No handler's own action namespace claims the Home action id.
func TestHomeOpenIsInNoHandlersNamespace(t *testing.T) {
	if ActionHomeOpen != "slack_home_open" {
		t.Fatalf("ActionHomeOpen = %q", ActionHomeOpen)
	}
	if isLanedAction(ActionHomeOpen) || isGateAction(ActionHomeOpen) || isQuestionAction(ActionHomeOpen) || isChatAction(ActionHomeOpen) {
		t.Fatal("the Home action id is claimed by a handler's namespace")
	}
	for _, id := range []string{ActionLinkConfirm, ActionLinkReject} {
		if id == ActionHomeOpen {
			t.Fatalf("%s collides with the Home action id", id)
		}
	}
}
