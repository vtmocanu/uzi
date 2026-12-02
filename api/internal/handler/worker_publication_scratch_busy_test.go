package handler

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// Issue #4910 D4: a held or terminal upload the broker's disk scratch refused
// (workersvc.ErrBrokerScratchBusy) is answered exactly as an upload that found no slot: the same
// status, the same Retry-After, the same headers and the same body bytes, so a worker cannot tell
// the two apart and retries both the same way.

// requireSameBusyAnswer fails unless got is, byte for byte, the slot refusal want, and want is the
// 429 busy answer it is expected to be (so the comparison cannot pass vacuously).
func requireSameBusyAnswer(t *testing.T, want, got *httptest.ResponseRecorder, what string) {
	t.Helper()
	if want.Code != http.StatusTooManyRequests || want.Header().Get("Retry-After") != "5" ||
		!strings.Contains(want.Body.String(), `"reason":"busy"`) {
		t.Fatalf("the slot refusal is not the busy answer: %d retry=%q body=%q", want.Code, want.Header().Get("Retry-After"), want.Body.String())
	}
	if got.Code != want.Code || !reflect.DeepEqual(got.Header(), want.Header()) || !bytes.Equal(got.Body.Bytes(), want.Body.Bytes()) {
		t.Fatalf("%s: answer = %d %v %q, want the slot refusal %d %v %q",
			what, got.Code, got.Header(), got.Body.String(), want.Code, want.Header(), want.Body.String())
	}
}

func TestWriteHeldErrorAnswersAScratchRefusalAsTheSlotRefusal(t *testing.T) {
	slotFake := newFakeHeldSvc()
	slotFake.slotOK = false
	slot := httptest.NewRecorder()
	heldHandler(slotFake).WorkerRunHeldPublication(slot, heldReq(strings.NewReader("pack")))

	for name, err := range map[string]error{
		"bare":    workersvc.ErrBrokerScratchBusy,
		"wrapped": fmt.Errorf("held publication: %w", workersvc.ErrBrokerScratchBusy),
	} {
		t.Run(name, func(t *testing.T) {
			direct := httptest.NewRecorder()
			writeHeldError(direct, uuid.New(), store.Worker{ID: uuid.New()}, err)
			requireSameBusyAnswer(t, slot, direct, "writeHeldError")

			// Through the route: the service refuses the prepared upload after the body was read.
			f := newFakeHeldSvc()
			f.publish = func(context.Context, workersvc.HeldPublishRequest, []byte) (workersvc.HeldPublishResult, error) {
				return workersvc.HeldPublishResult{}, err
			}
			routed := httptest.NewRecorder()
			heldHandler(f).WorkerRunHeldPublication(routed, heldReq(strings.NewReader("pack")))
			requireSameBusyAnswer(t, slot, routed, "the route")
			if f.releases != 1 {
				t.Fatalf("the slot was released %d times, want once", f.releases)
			}
		})
	}
}

func TestWriteTerminalErrorAnswersAScratchRefusalAsTheSlotRefusal(t *testing.T) {
	slotFake := newFakeTerminalSvc()
	slotFake.slotOK = false
	slot := httptest.NewRecorder()
	terminalHandler(slotFake).WorkerRunTerminalPreservation(slot, termReq(termBody(t, nil)))

	for name, err := range map[string]error{
		"bare":    workersvc.ErrBrokerScratchBusy,
		"wrapped": fmt.Errorf("terminal preservation: %w", workersvc.ErrBrokerScratchBusy),
	} {
		t.Run(name, func(t *testing.T) {
			direct := httptest.NewRecorder()
			writeTerminalError(direct, uuid.New(), store.Worker{ID: uuid.New()}, err)
			requireSameBusyAnswer(t, slot, direct, "writeTerminalError")

			f := newFakeTerminalSvc()
			f.publish = func(context.Context, workersvc.TerminalPublishRequest) (workersvc.TerminalPublishResult, error) {
				return workersvc.TerminalPublishResult{}, err
			}
			routed := httptest.NewRecorder()
			terminalHandler(f).WorkerRunTerminalPreservation(routed, termReq(termBody(t, nil)))
			requireSameBusyAnswer(t, slot, routed, "the route")
			if f.releases != 1 {
				t.Fatalf("the slot was released %d times, want once", f.releases)
			}
		})
	}
}
