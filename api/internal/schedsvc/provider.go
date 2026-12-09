package schedsvc

import (
	"errors"

	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

var errOnceProviderHeld = errors.New("schedule: chosen provider is unavailable")

func providerTarget(s store.RunSchedule) bool { return s.Target == "issue" || s.Target == "sweep" }
func vendorOnly(s store.RunSchedule) bool     { return s.ProviderChoiceMode.String == "vendor_only" }
func namedProvider(s store.RunSchedule) bool  { return s.ProviderChoiceMode.String == "named" }

// Named provider refusals are schedule-wide. Label conflicts stay on the
// candidate and infrastructure failures stay retryable.
func namedProviderSkip(err error) (Skip, bool) {
	var unusable *workersvc.ProviderSourceUnusableError
	switch {
	case errors.As(err, &unusable):
		return Skip{Reason: SkipProviderSourceUnusable, Detail: unusable.Reason}, true
	case errors.Is(err, workersvc.ErrIssueProviderModeUnsupported):
		return Skip{Reason: SkipProviderSourceUnusable, Detail: workersvc.ErrIssueProviderModeUnsupported.Error()}, true
	case errors.Is(err, workersvc.ErrIssueProviderTokenConflict):
		return Skip{Reason: SkipProviderSourceUnusable, Detail: workersvc.ErrIssueProviderTokenConflict.Error()}, true
	case errors.Is(err, workersvc.ErrIssueProviderHarnessConflict):
		return Skip{Reason: SkipProviderSourceUnusable, Detail: workersvc.ErrIssueProviderHarnessConflict.Error()}, true
	}
	switch reason, _ := skipReasonForErr(err); reason {
	case SkipProviderSourceUnusable, SkipProviderModelUnmapped, SkipProviderLaneUnsupported,
		SkipProviderBindingStale, SkipProviderDestinationNotAllowed, SkipProviderNotGranted:
		return Skip{Reason: reason}, true
	}
	return Skip{}, false
}

func finalizeProviderFire(s store.RunSchedule, tick bool, out FireOutcome, err error) (FireOutcome, error) {
	if !namedProvider(s) {
		return out, err
	}
	skip, ok := namedProviderSkip(err)
	if !ok {
		return out, err
	}
	if s.Target == "issue" {
		iid := s.IssueIid.Int64
		skip.IssueIID = &iid
	}
	out.Skips = append(out.Skips, skip)
	out.Matched = len(out.Started) + len(out.Skips)
	if tick && s.Timing == "once" {
		return out, errOnceProviderHeld
	}
	return out, nil
}
