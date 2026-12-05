package main

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vtmocanu/uzi/api/internal/slacksvc"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// translateAnswerErr is the one place workersvc's answer outcomes become slacksvc's. Every
// COMMIT failure shape must read as uncertain, whatever it wraps.
func TestTranslateAnswerErr(t *testing.T) {
	commit := func(cause error) error {
		return fmt.Errorf("%w: %w", workersvc.ErrCommitUncertain, cause)
	}
	boom := errors.New("boom")
	for _, tc := range []struct {
		name string
		in   error
		want error
	}{
		{"nil", nil, nil},
		{"stale", workersvc.ErrStaleAnswer, slacksvc.ErrAnswerStale},
		{"not awaiting", workersvc.ErrRunNotAwaitingInput, slacksvc.ErrNotAwaitingInput},
		{"invalid", fmt.Errorf("%w: too long", workersvc.ErrInvalidAnswer), slacksvc.ErrAnswerInvalid},
		{"already submitted", workersvc.ErrAnswerAlreadySubmitted, slacksvc.ErrAnswerAlreadySubmitted},
		{"card replaced", workersvc.ErrAnswerCardReplaced, slacksvc.ErrAnswerCardReplaced},
		{"commit plain", commit(boom), slacksvc.ErrAnswerUncertain},
		{"commit rollback", commit(pgx.ErrTxCommitRollback), slacksvc.ErrAnswerUncertain},
		{"commit pg error", commit(&pgconn.PgError{Code: "40001"}), slacksvc.ErrAnswerUncertain},
		{"commit wrapping a stale-looking cause", commit(workersvc.ErrStaleAnswer), slacksvc.ErrAnswerUncertain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := translateAnswerErr(tc.in); !errors.Is(got, tc.want) && got != tc.want {
				t.Fatalf("translateAnswerErr(%v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
	typed := &workersvc.AnswerTotalTooLongError{Total: 40250, Limit: 40000, Largest: 1, Count: 1}
	got := translateAnswerErr(typed)
	var tl *slacksvc.AnswerTotalTooLongError
	if !errors.As(got, &tl) || tl.Total != 40250 || tl.Limit != 40000 || !errors.Is(got, slacksvc.ErrAnswerInvalid) {
		t.Fatalf("typed total-too-long = %v, want *slacksvc.AnswerTotalTooLongError{40250, 40000} wrapping ErrAnswerInvalid", got)
	}
	if got := translateAnswerErr(commit(typed)); !errors.Is(got, slacksvc.ErrAnswerUncertain) {
		t.Fatalf("commit-uncertain wrapping the typed error = %v, want ErrAnswerUncertain", got)
	}
	if got := translateAnswerErr(boom); got != boom {
		t.Fatalf("an unrelated error must pass through unchanged, got %v", got)
	}
}
