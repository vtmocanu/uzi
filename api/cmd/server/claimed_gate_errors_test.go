package main

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vtmocanu/uzi/api/internal/slacksvc"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// translateClaimedGateErr is the one place a claimed Slack gate write becomes success, a
// definite not-written failure or an uncertain commit. EVERY error COMMIT returned is uncertain
// (never definite), whatever its cause; only typed failures raised before COMMIT are definite.
func TestTranslateClaimedGateErr(t *testing.T) {
	uncertain := func(cause error) error { return fmt.Errorf("%w: %w", workersvc.ErrCommitUncertain, cause) }
	boom := errors.New("connection reset")
	mismatch := &workersvc.GateRevisionMismatchError{Expected: 1, Current: 2}

	type want struct {
		success      bool
		notWritten   bool
		uncertain    bool
		unclassified bool
		specific     error
		notSpecific  error
	}
	for name, tc := range map[string]struct {
		in   error
		want want
	}{
		"success":                    {nil, want{success: true}},
		"commit plain":               {uncertain(boom), want{uncertain: true}},
		"commit rollback sentinel":   {uncertain(pgx.ErrTxCommitRollback), want{uncertain: true}},
		"commit pg error":            {uncertain(&pgconn.PgError{Code: "40001"}), want{uncertain: true}},
		"commit lock timeout pg":     {uncertain(&pgconn.PgError{Code: "55P03"}), want{uncertain: true}},
		"uncertain eval refusal":     {uncertain(workersvc.ErrEvalInputNotAllowed), want{uncertain: true}},
		"eval refusal":               {fmt.Errorf("submit: %w", workersvc.ErrEvalInputNotAllowed), want{notWritten: true, specific: workersvc.ErrEvalInputNotAllowed}},
		"commit wrapping a definite": {uncertain(workersvc.ErrRunTerminal), want{uncertain: true}},
		"revision mismatch":          {mismatch, want{notWritten: true, specific: slacksvc.ErrGateRevisionMismatch}},
		"milestones moved":           {workersvc.ErrApprovalMilestonesMoved, want{notWritten: true, notSpecific: slacksvc.ErrGateRevisionMismatch}},
		"claim lost":                 {workersvc.ErrGateClaimLost, want{notWritten: true, specific: slacksvc.ErrGateClaimLost}},
		"delivery invalidated":       {workersvc.ErrGateDeliveryInvalidated, want{notWritten: true, specific: slacksvc.ErrGateDeliveryInvalidated}},
		"revision pending":           {workersvc.ErrPlanRevisionPending, want{notWritten: true, specific: slacksvc.ErrPlanRevisionPending}},
		"revise cap":                 {workersvc.ErrReviseCapReached, want{notWritten: true, specific: slacksvc.ErrReviseCapReached}},
		"invalid selection":          {workersvc.ErrInvalidSelection, want{notWritten: true, specific: slacksvc.ErrSelectionRejected}},
		"tx not started":             {fmt.Errorf("%w: %w", workersvc.ErrGateTxNotStarted, boom), want{notWritten: true}},
		"tx not started deadline":    {fmt.Errorf("%w: %w", workersvc.ErrGateTxNotStarted, context.DeadlineExceeded), want{notWritten: true}},
		"run terminal":               {workersvc.ErrRunTerminal, want{notWritten: true}},
		"run not found":              {workersvc.ErrRunNotFound, want{notWritten: true}},
		"capability unmet":           {workersvc.ErrCapabilityUnmet, want{notWritten: true}},
		"reconciliation required":    {workersvc.ErrReconciliationRequired, want{notWritten: true}},
		"semantic mismatch":          {workersvc.ErrSemanticGateMismatch, want{notWritten: true}},
		"lock_timeout statement":     {&pgconn.PgError{Code: "55P03"}, want{notWritten: true}},
		"statement_timeout":          {&pgconn.PgError{Code: "57014", Message: "canceling statement due to statement timeout"}, want{notWritten: true}},
		"client cancel is unknown":   {&pgconn.PgError{Code: "57014", Message: "canceling statement due to user request"}, want{unclassified: true}},
		"deadline is unknown":        {context.DeadlineExceeded, want{unclassified: true}},
		"transport is unknown":       {boom, want{unclassified: true}},
	} {
		t.Run(name, func(t *testing.T) {
			got := translateClaimedGateErr(tc.in)
			if tc.want.success {
				if got != nil {
					t.Fatalf("got %v, want nil", got)
				}
				return
			}
			isNW := errors.Is(got, slacksvc.ErrGateNotWritten)
			isUnc := errors.Is(got, slacksvc.ErrGateCommitUncertain)
			if isNW != tc.want.notWritten || isUnc != tc.want.uncertain {
				t.Fatalf("got %v: notWritten=%v uncertain=%v, want notWritten=%v uncertain=%v", got, isNW, isUnc, tc.want.notWritten, tc.want.uncertain)
			}
			if tc.want.unclassified && (isNW || isUnc || !errors.Is(got, tc.in)) {
				t.Fatalf("got %v, want the unclassified original %v", got, tc.in)
			}
			if tc.want.specific != nil && !errors.Is(got, tc.want.specific) {
				t.Fatalf("got %v, want it to match %v", got, tc.want.specific)
			}
			if tc.want.notSpecific != nil && errors.Is(got, tc.want.notSpecific) {
				t.Fatalf("got %v, want it NOT to match %v (the claim must be restored, not kept)", got, tc.want.notSpecific)
			}
			if !errors.Is(got, tc.in) && !tc.want.notWritten {
				t.Fatalf("got %v lost its cause %v", got, tc.in)
			}
		})
	}
}
