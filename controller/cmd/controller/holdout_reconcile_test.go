package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestHoldoutLoopDrainsPagesAndRepeats(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var logs bytes.Buffer
		log := slog.New(slog.NewTextHandler(&logs, nil))
		privateErr := errors.New("private upstream details")
		steps := []struct {
			after, next string
			err         error
			elapsed     time.Duration
		}{
			{"", "a", errors.Join(privateErr, errors.New("duplicate evidence")), 0},
			{"a", "b", nil, 0},
			{"b", "c", nil, 0},
			{"c", "", nil, 0},
			{"", "a", nil, 5 * time.Second},
			{"a", "a", privateErr, 5 * time.Second},
			{"a", "a", nil, 6 * time.Second},
			{"a", "", privateErr, 8 * time.Second},
			{"a", "a", privateErr, 12 * time.Second},
			{"a", "b", nil, 17 * time.Second},
			{"b", "b", privateErr, 17 * time.Second},
			{"b", "", nil, 18 * time.Second},
			{"", "", nil, 23 * time.Second},
		}
		calls := 0
		runHoldoutReconcile(ctx, time.Minute, func(_ context.Context, after string) (string, error) {
			if calls >= len(steps) {
				t.Fatalf("unexpected reconcile call after %q", after)
			}
			step := steps[calls]
			if elapsed := time.Since(start); after != step.after || elapsed != step.elapsed {
				t.Fatalf("call %d: cursor %q at %s, want %q at %s", calls, after, elapsed, step.after, step.elapsed)
			}
			calls++
			if calls == len(steps) {
				cancel()
			}
			return step.next, step.err
		}, log)
		if calls != len(steps) {
			t.Fatalf("ran %d calls, want %d", calls, len(steps))
		}
		if output := logs.String(); !strings.Contains(output, "holdout work page completed with item errors") ||
			!strings.Contains(output, "holdout reconcile failed without cursor progress") || strings.Contains(output, privateErr.Error()) {
			t.Fatalf("unexpected reconcile log: %s", output)
		}
	})
}
