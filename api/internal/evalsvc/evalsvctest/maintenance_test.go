package evalsvctest

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestMaintainUntil(t *testing.T) {
	permanent := errors.New("permanent maintenance failure")
	deadline := fmt.Errorf("query: %w", context.DeadlineExceeded)
	for _, tc := range []struct {
		name      string
		first     error
		wantError error
		wantCalls int
	}{
		{"joined wrapped deadlines retry", errors.Join(deadline, fmt.Errorf("pass: %w", errors.Join(deadline))), nil, 2},
		{"permanent failure stops", permanent, permanent, 1},
		{"wrapped mixed errors stop", fmt.Errorf("pass: %w", errors.Join(deadline, permanent)), permanent, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			err := MaintainUntil(t.Context(), func(context.Context) error {
				calls++
				if calls == 1 {
					return tc.first
				}
				return nil
			}, func(context.Context) (bool, error) {
				if calls == 1 {
					t.Fatal("checked state after an unsuccessful maintenance pass")
				}
				return true, nil
			})
			if !errors.Is(err, tc.wantError) || calls != tc.wantCalls {
				t.Fatalf("MaintainUntil: error=%v calls=%d, want error=%v calls=%d", err, calls, tc.wantError, tc.wantCalls)
			}
		})
	}
}
