package main

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
)

type tzKey struct{}

// The prefs-save zone fetch reaches Slack only while the integration is enabled, with the caller's
// own context and owner and never forced; a failed setting read fetches nothing and is returned.
func TestSlackTZRefresherFetchesOnlyWhileSlackIsEnabled(t *testing.T) {
	owner := uuid.New()
	readErr := errors.New("settings down")
	for _, tc := range []struct {
		name      string
		on        bool
		err       error
		wantCalls int
		wantErr   error
	}{
		{"enabled", true, nil, 1, nil},
		{"disabled", false, nil, 0, nil},
		{"setting unreadable", true, readErr, 0, readErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.WithValue(context.Background(), tzKey{}, tc.name)
			calls := 0
			fn := slackTZRefresher(
				func(context.Context) (bool, error) { return tc.on, tc.err },
				func(got context.Context, user uuid.UUID, force bool) error {
					calls++
					if got.Value(tzKey{}) != tc.name || user != owner || force {
						t.Errorf("refresh(%v, %v, force=%v): want the caller's context, owner %v, unforced", got.Value(tzKey{}), user, force, owner)
					}
					return nil
				})
			err := fn(ctx, owner)
			if calls != tc.wantCalls {
				t.Fatalf("refresh called %d times, want %d", calls, tc.wantCalls)
			}
			if !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && err != nil) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}
