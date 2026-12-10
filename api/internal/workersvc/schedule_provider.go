package workersvc

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/issueinput"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// ScheduleProviderSelection holds the definition observed at save or fire preflight.
// The zero value means inherit. A named selection carries the facts needed for
// the run transaction to revalidate the provider binding.
type ScheduleProviderSelection struct {
	choice issueProviderChoice
}

func (s ScheduleProviderSelection) ID() uuid.UUID    { return s.choice.snapshot.ID }
func (s ScheduleProviderSelection) Engine() Harness  { return Harness(s.choice.snapshot.Engine) }
func (s ScheduleProviderSelection) Name() string     { return s.choice.snapshot.Name }
func (s ScheduleProviderSelection) VendorOnly() bool { return s.choice.vendorOnly() }

// ResolveScheduleProviderOn validates an invoked provider choice using ordinary
// reads on q. Pass a capture and its forge identity to check issue labels.
// A nil capture defers label validation to the caller at dispatch. The
// vendor-only choice leaves harness and credential validation to the caller.
func (s *Service) ResolveScheduleProviderOn(ctx context.Context, q *store.Queries, userID uuid.UUID, value string, explicit *Harness, capture *issueinput.Capture, projectID, issueIID int64, tokenOverride bool, model *string, overrideSubagentModel bool) (ScheduleProviderSelection, error) {
	if capture == nil {
		issueIID = 0
	}
	choice, err := resolveIssueProviderChoiceOn(ctx, q, userID, value, explicit, capture, projectID, issueIID, tokenOverride)
	if err != nil {
		return ScheduleProviderSelection{}, err
	}
	if choice.named() {
		run := scheduleProviderModelRun(userID, model, overrideSubagentModel)
		// The same model-only query as the picker checks the entire allocated
		// roster without returning templates or prompt bodies. Use q so a
		// config PATCH already holding a connection never needs a second one.
		models, err := s.checkNamedProviderModels(ctx, q, run, choice.snapshot, true)
		if err != nil {
			return ScheduleProviderSelection{}, err
		}
		if models != nil {
			checkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			refusals, err := readProviderTemplateRefusals(checkCtx, q, userID, []previewProviderMap{{ID: choice.snapshot.ID, Models: models}})
			if err != nil {
				return ScheduleProviderSelection{}, err
			}
			if err := refusals[choice.snapshot.ID]; err != nil {
				return ScheduleProviderSelection{}, err
			}
		}
	}
	return ScheduleProviderSelection{choice: choice}, nil
}

func scheduleProviderModelRun(userID uuid.UUID, model *string, overrideSubagentModel bool) store.Run {
	return store.Run{
		UserID: userID, Kind: runkind.Issue, Model: pgconv.TextPtr(model),
		ModelSource:           pgconv.TextOrNull(string(scheduleModelSource(model))),
		OverrideSubagentModel: overrideSubagentModel,
	}
}

// PreflightScheduleProvider observes the saved choice before discovering
// candidates. A named UUID stays authoritative even if it is now invisible.
func (s *Service) PreflightScheduleProvider(ctx context.Context, sched store.RunSchedule, explicit *Harness, model *string, tokenOverride bool) (ScheduleProviderSelection, error) {
	switch sched.ProviderChoiceMode.String {
	case "":
		return ScheduleProviderSelection{}, nil
	case "vendor_only":
		return ScheduleProviderSelection{choice: issueProviderChoice{mode: issueProviderNone}}, nil
	case "named":
		q, ok := s.q.(*store.Queries)
		if !ok {
			return ScheduleProviderSelection{}, errHarnessStoreUnavailable
		}
		id := uuid.UUID(sched.ProviderChoiceID.Bytes)
		selected, err := s.ResolveScheduleProviderOn(ctx, q, sched.UserID, id.String(), explicit, nil, 0, 0, tokenOverride, model, sched.OverrideSubagentModel)
		if errors.Is(err, ErrIssueProviderNotFound) {
			return ScheduleProviderSelection{}, &ProviderSourceUnusableError{ProviderID: id, Reason: SourceUnusableProviderMissing, Named: true}
		}
		return selected, err
	default:
		return ScheduleProviderSelection{}, ErrOnceFireIdentity
	}
}
