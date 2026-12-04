package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
)

// The daily digest's data source (PRD #4850 M2): slackHomeSource.Digest reads the owner's open
// decisions and 7-day usage through the same request-free viewer reads as the Home, as the owner.
// These tests are red on the base commit because the source has no Digest method there.

// A digest read before the handler is bound is an error that reads nothing: never an empty digest.
func TestSlackDigestSourceBeforeHandlerErrors(t *testing.T) {
	calls := &homeCalls{}
	src, _ := newTestHomeSource(calls, activeUser(false), time.Now())

	data, err := src.Digest(context.Background(), uuid.New())
	if !errors.Is(err, errSlackHomeNoHandler) {
		t.Fatalf("Digest before SetHandler err = %v, want errSlackHomeNoHandler", err)
	}
	if len(data.Decisions) != 0 || !data.ReadAt.IsZero() || len(calls.order) != 0 {
		t.Errorf("an unwired source returned data or read something: %+v %v", data, calls.order)
	}
}

// An inactive owner fails closed, and so does an owner that cannot be loaded.
func TestSlackDigestSourceFailsClosed(t *testing.T) {
	t.Run("inactive", func(t *testing.T) {
		calls := &homeCalls{}
		owner := activeUser(false)
		owner.IsActive = false
		src, _ := newTestHomeSource(calls, owner, time.Now())
		src.SetHandler(fakeHomeReader{calls: calls, decisions: []apitypes.RunListItemDTO{runItem("d1", "awaiting_approval")}})
		data, err := src.Digest(context.Background(), uuid.New())
		if !errors.Is(err, errSlackHomeOwnerInactive) || len(data.Decisions) != 0 || len(calls.viewers) != 0 {
			t.Fatalf("Digest for an inactive owner: err %v, data %+v, reads %v", err, data, calls.order)
		}
	})
	t.Run("unloadable", func(t *testing.T) {
		calls := &homeCalls{}
		src, users := newTestHomeSource(calls, activeUser(false), time.Now())
		boom := errors.New("no such user")
		users.err = boom
		src.users = users
		src.SetHandler(fakeHomeReader{calls: calls})
		if _, err := src.Digest(context.Background(), uuid.New()); !errors.Is(err, boom) || len(calls.viewers) != 0 {
			t.Fatalf("Digest err = %v, reads %v", err, calls.order)
		}
	})
}

// Only the decisions and the usage are read, as the owner (an admin owner is read as a non-admin and
// keeps their id), with the clock taken before both.
func TestSlackDigestSourceReadsDecisionsAndUsageAsTheOwner(t *testing.T) {
	calls := &homeCalls{}
	at := time.Date(2026, 12, 1, 6, 30, 0, 0, time.UTC)
	src, _ := newTestHomeSource(calls, activeUser(true), at)
	src.SetHandler(fakeHomeReader{
		calls:     calls,
		decisions: []apitypes.RunListItemDTO{runItem("d1", "awaiting_approval"), runItem("d2", "awaiting_input")},
		more:      true,
		runs:      []apitypes.RunListItemDTO{runItem("r1", "running")},
		usage:     apitypes.SelfUsageDTO{Last7Days: apitypes.UsageDTO{InputTokens: 4242}},
	})
	owner := uuid.New()

	data, err := src.Digest(context.Background(), owner)
	if err != nil {
		t.Fatalf("Digest err = %v", err)
	}
	if len(data.Decisions) != 2 || data.Decisions[0].ID != "d1" || data.Decisions[1].ID != "d2" || !data.MoreDecisions {
		t.Errorf("decisions = %+v more=%v", data.Decisions, data.MoreDecisions)
	}
	if data.Usage.Last7Days.InputTokens != 4242 || !data.ReadAt.Equal(at) {
		t.Errorf("usage %+v readAt %v", data.Usage, data.ReadAt)
	}
	want := []string{"user", "clock", "decisions", "usage"}
	if len(calls.order) != len(want) {
		t.Fatalf("order = %v, want %v (the run list is not read)", calls.order, want)
	}
	for i, w := range want {
		if calls.order[i] != w {
			t.Fatalf("order = %v, want %v", calls.order, want)
		}
	}
	for i, v := range calls.viewers {
		if v.IsAdmin || v.ID != owner {
			t.Errorf("read %d ran as %+v, want the non-admin owner %v", i, v, owner)
		}
	}
}

func TestSlackDigestSourceReadFailureReturnsNoData(t *testing.T) {
	for _, failAt := range []string{"decisions", "usage"} {
		t.Run(failAt, func(t *testing.T) {
			calls := &homeCalls{}
			src, _ := newTestHomeSource(calls, activeUser(false), time.Now())
			boom := errors.New("read failed: " + failAt)
			src.SetHandler(fakeHomeReader{calls: calls, decisions: []apitypes.RunListItemDTO{runItem("d1", "awaiting_input")}, failAt: failAt, err: boom})
			data, err := src.Digest(context.Background(), uuid.New())
			if !errors.Is(err, boom) || len(data.Decisions) != 0 || !data.ReadAt.IsZero() {
				t.Fatalf("Digest err = %v, data %+v: a failed %s read must return no data", err, data, failAt)
			}
		})
	}
}
