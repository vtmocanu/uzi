package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/httpx"
	"github.com/vtmocanu/uzi/api/internal/issueinput"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// schedulePatch preserves the explicit keys so a sparse provider repair cannot
// accidentally take the full replacement path, or swallow a deliberately null field.
type schedulePatch struct {
	apitypes.ScheduleRequest
	keys map[string]json.RawMessage
}

func (p *schedulePatch) UnmarshalJSON(b []byte) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p.ScheduleRequest); err != nil {
		return err
	}
	return json.Unmarshal(b, &p.keys)
}

func (p schedulePatch) has(field string) bool {
	for key := range p.keys {
		if strings.EqualFold(key, field) {
			return true
		}
	}
	return false
}

func (p schedulePatch) providerOnly(cur store.RunSchedule) bool {
	if !p.Provider.Present {
		return false
	}
	for key := range p.keys {
		switch strings.ToLower(key) {
		case "provider", "enabled":
		case "run_at":
			if !sameScheduleRunAt(cur, p.RunAt) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func sameScheduleRunAt(cur store.RunSchedule, requested *time.Time) bool {
	return cur.Timing == "once" && cur.RunAt.Valid && (requested == nil || cur.RunAt.Time.Equal(*requested))
}

func sameScheduleTarget(cur store.RunSchedule, merged apitypes.ScheduleRequest) bool {
	if merged.Target != cur.Target {
		return false
	}
	switch cur.Target {
	case "issue":
		return cur.IssueIid.Valid && merged.IssueIID != nil && cur.IssueIid.Int64 == *merged.IssueIID
	case "sweep":
		// Sweep matching uses label containment, so order and duplicates do not affect identity.
		stored := nonBlankLabels(scheduleLabelsToSlice(cur.Labels))
		requested := nonBlankLabels(merged.Labels)
		slices.Sort(stored)
		slices.Sort(requested)
		return slices.Equal(slices.Compact(stored), slices.Compact(requested))
	default:
		return false // only issue and sweep schedules support provider repairs
	}
}

func providerScheduleTarget(target string) bool { return target == "issue" || target == "sweep" }

func writeUnsupportedScheduleProvider(w http.ResponseWriter) {
	httpx.ErrorReason(w, http.StatusBadRequest, "provider is only valid for issue and sweep schedules", "provider_schedule_target_unsupported")
}

func scheduleProviderValue(s store.RunSchedule) *string {
	if s.ProviderChoiceMode.String == "vendor_only" {
		v := "none"
		return &v
	}
	return uuidPtrValue(s.ProviderChoiceID)
}

type scheduleProviderColumns struct {
	mode   pgtype.Text
	id     pgtype.UUID
	engine workersvc.Harness
}

func scheduleHasToken(s store.RunSchedule, req apitypes.ScheduleRequest) bool {
	if req.CredentialOverride.Present {
		v := req.CredentialOverride.Value
		return v != nil && v.Mode != workersvc.CredentialOverrideModeInherit
	}
	return s.CredentialOverrideMode.Valid && s.CredentialOverrideMode.String != ""
}

// Save uses cached issue labels while holding the schedule lock. Dispatch will
// recheck the fresh forge capture in the same path that creates the issue run.
func scheduleProviderCapture(ctx context.Context, q *store.Queries, sched store.RunSchedule) (*issueinput.Capture, int64, error) {
	if sched.Target != "issue" || !sched.IssueIid.Valid {
		return nil, 0, nil
	}
	repo, err := q.GetRepoForUser(ctx, store.GetRepoForUserParams{ID: sched.RepoID, UserID: sched.UserID})
	if err != nil {
		return nil, 0, err
	}
	iid := sched.IssueIid.Int64
	issue, err := q.GetIssueByIID(ctx, store.GetIssueByIIDParams{RepoID: sched.RepoID, ForgeIssueIid: iid})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, repo.ForgeProjectID, nil // schedules can be set before the issue is cached
	}
	if err != nil {
		return nil, 0, err
	}
	return &issueinput.Capture{ProjectID: repo.ForgeProjectID, Issue: forge.Issue{IID: iid, Labels: scheduleLabelsToSlice(issue.Labels)}}, repo.ForgeProjectID, nil
}

func (h *Handler) resolveScheduleProvider(w http.ResponseWriter, r *http.Request, q *store.Queries, sched store.RunSchedule, req apitypes.ScheduleRequest, validateStored bool) (scheduleProviderColumns, bool) {
	cols := scheduleProviderColumns{mode: sched.ProviderChoiceMode, id: sched.ProviderChoiceID}
	if !providerScheduleTarget(sched.Target) {
		if req.Provider.Present || cols.mode.Valid {
			writeUnsupportedScheduleProvider(w)
			return cols, false
		}
		return cols, true
	}

	value := req.Provider.Value
	if !req.Provider.Present {
		if !validateStored || !cols.id.Valid {
			return cols, true
		}
		value = scheduleProviderValue(sched)
	}
	if value == nil {
		return scheduleProviderColumns{}, true
	}
	if workersvc.IsVendorOnlyProviderChoice(*value) {
		return scheduleProviderColumns{mode: pgtype.Text{String: "vendor_only", Valid: true}}, true
	}
	ctx := r.Context()
	capture, projectID, err := scheduleProviderCapture(ctx, q, sched)
	if err != nil {
		h.writeStartRunError(w, r, err)
		return cols, false
	}
	var explicit *workersvc.Harness
	if sched.Harness.Valid {
		pin := workersvc.Harness(sched.Harness.String)
		explicit = &pin
	}
	var model *string
	if sched.Model.Valid {
		model = &sched.Model.String
	}
	chosen, err := h.wsvc.ResolveScheduleProviderOn(ctx, q, sched.UserID, *value, explicit, capture, projectID, sched.IssueIid.Int64, scheduleHasToken(sched, req), model, sched.OverrideSubagentModel)
	if err != nil {
		h.writeStartRunError(w, r, err)
		return cols, false
	}
	return scheduleProviderColumns{mode: pgtype.Text{String: "named", Valid: true}, id: pgtype.UUID{Bytes: chosen.ID(), Valid: true}, engine: chosen.Engine()}, true
}

func applyScheduleProvider(s store.RunSchedule, cols scheduleProviderColumns) store.RunSchedule {
	s.ProviderChoiceMode, s.ProviderChoiceID = cols.mode, cols.id
	return s
}
