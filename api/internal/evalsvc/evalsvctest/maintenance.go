package evalsvctest

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// MaintainUntil waits for a successful maintenance pass and a test-specific
// state. Maintenance may defer a contended item to a later tick.
func MaintainUntil(ctx context.Context, maintain func(context.Context) error, ready func(context.Context) (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()

	for {
		err := maintain(ctx)
		if err == nil {
			done, readErr := ready(ctx)
			if readErr != nil || done {
				return readErr
			}
		} else if !onlyDeadline(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("maintenance did not reach expected state: %w", errors.Join(ctx.Err(), err))
		case <-ticker.C:
		}
	}
}

// A joined error can contain both a retryable timeout and a permanent failure.
func onlyDeadline(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		for _, cause := range causes {
			if !onlyDeadline(cause) {
				return false
			}
		}
		return len(causes) > 0
	}
	if cause := errors.Unwrap(err); cause != nil {
		return onlyDeadline(cause)
	}
	return errors.Is(err, context.DeadlineExceeded)
}
