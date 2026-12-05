package main

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

// slackTZRefresher builds the handler's prefs-save zone fetch (PRD #4850): it calls refresh, the
// notifier's RefreshUserTZ, unforced and only while the Slack integration is enabled. The bot token
// can outlive a disabled integration, so without this check a quiet-hours save would still call
// Slack's users.info. A failed read of the setting is returned and nothing is fetched.
func slackTZRefresher(
	enabled func(context.Context) (bool, error),
	refresh func(ctx context.Context, userID uuid.UUID, force bool) error,
) func(ctx context.Context, userID uuid.UUID) error {
	return func(ctx context.Context, userID uuid.UUID) error {
		on, err := enabled(ctx)
		if err != nil {
			return fmt.Errorf("read slack enabled: %w", err)
		}
		if !on {
			return nil
		}
		return refresh(ctx, userID, false)
	}
}
