package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/schedsvc"
	"github.com/vtmocanu/uzi/api/internal/schedtmpl"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// schedules_dto.go holds the RunSchedule -> ScheduleDTO mapper and its repo-path
// helper (PRD #1022 file split).

// repoPathFor resolves a schedule's repo path best-effort (owner-scoped), returning ""
// when the repo is gone or no longer owned so the DTO can still render.
func (h *Handler) repoPathFor(ctx context.Context, s store.RunSchedule) string {
	repo, err := h.q.GetRepoForUser(ctx, store.GetRepoForUserParams{ID: s.RepoID, UserID: s.UserID})
	if err != nil {
		return ""
	}
	return repo.PathWithNamespace
}

// scheduleDTOWithLabel is the CONTEXT-AWARE response builder every ScheduleDTO handler
// returns through (PRD #1247 M6, Task 8): it builds the pure scheduleDTO (which sets the
// override MODE from the row) and then, for a PINNED override, resolves the token LABEL
// best-effort via an owner-scoped lookup — the pure mapper has no store to do this, exactly
// like GetRun's credential-label enrichment (runs_lifecycle.go). Applied on GET, list,
// create, patch, clone/add-repo, enable and reset so the resolved label rides EVERY response.
// Best-effort: a missing/renamed/deleted token (or any lookup error) leaves the label nil
// rather than failing the response, mirroring the run-DTO enrichment.
func (h *Handler) scheduleDTOWithLabel(ctx context.Context, s store.RunSchedule, repoPath string) apitypes.ScheduleDTO {
	return h.scheduleDTOWithNames(ctx, s, repoPath, h.scheduleProviderNames(ctx, s.UserID, []store.RunSchedule{s}))
}

func (h *Handler) scheduleProviderNames(ctx context.Context, userID uuid.UUID, schedules []store.RunSchedule) map[uuid.UUID]string {
	if !slices.ContainsFunc(schedules, func(s store.RunSchedule) bool { return s.ProviderChoiceID.Valid }) {
		return nil
	}
	var scheduleID pgtype.UUID
	if len(schedules) == 1 {
		scheduleID = pgtype.UUID{Bytes: schedules[0].ID, Valid: true}
	}
	rows, err := h.q.ListScheduleProviderNames(ctx, store.ListScheduleProviderNamesParams{
		UserID: userID, ScheduleID: scheduleID,
	})
	if err != nil {
		slog.Error("resolve schedule provider names", "error", err)
		return nil
	}
	names := make(map[uuid.UUID]string, len(rows))
	for _, row := range rows {
		names[row.ID] = row.Name
	}
	return names
}

func (h *Handler) scheduleDTOWithNames(ctx context.Context, s store.RunSchedule, repoPath string, names map[uuid.UUID]string) apitypes.ScheduleDTO {
	dto := h.scheduleDTO(s, repoPath)
	// PRD #4173 M6: the issue tracker key of an issue schedule's issue on a linked repo. The
	// pure scheduleDTO has no store, so the project short name is read here, only for a
	// schedule that names an issue. A fire result's candidates stay on #iid (persisted JSON).
	if s.IssueIid.Valid {
		dto.IssueKey = issueKeyFromShort(h.linkedProjectShorts(ctx, s.RepoID)[s.RepoID], s.IssueIid.Int64)
	}
	if dto.CredentialOverride != nil && s.CredentialOverrideSecretID.Valid {
		if meta, err := h.q.GetUserSecretMetaByID(ctx, store.GetUserSecretMetaByIDParams{
			ID:     uuid.UUID(s.CredentialOverrideSecretID.Bytes),
			UserID: s.UserID,
		}); err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				slog.Error("resolve schedule credential override label", "schedule", s.ID.String(), "error", err)
			}
		} else {
			label := meta.Label
			dto.CredentialOverride.Label = &label
		}
	}
	if name, ok := names[uuid.UUID(s.ProviderChoiceID.Bytes)]; s.ProviderChoiceID.Valid && ok {
		dto.ProviderName = &name
	}

	return dto
}

// scheduleDTO builds the response view, computing the next-fires preview (up to 3) for
// a recurring schedule from the same cron logic the modal preview uses.
func (h *Handler) scheduleDTO(s store.RunSchedule, repoPath string) apitypes.ScheduleDTO {
	dto := apitypes.ScheduleDTO{
		ID:              s.ID.String(),
		Provider:        scheduleProviderValue(s),
		RepoID:          s.RepoID.String(),
		RepoPath:        repoPath,
		Target:          s.Target,
		Labels:          scheduleLabelsToSlice(s.Labels),
		Prompt:          s.Prompt.String,
		CIArtifacts:     ciArtifactsFromColumn(s.CiArtifacts),
		CIWorkflows:     ciWorkflowsFromColumn(s.CiWorkflows),
		Timing:          s.Timing,
		CronExpr:        s.CronExpr.String,
		Timezone:        s.Timezone,
		AutoApprove:     s.AutoApprove,
		WaitOnLimit:     s.WaitOnLimit,
		MrReworkEnabled: boolPtrValue(s.MrReworkEnabled),
		Enabled:         s.Enabled,
		Status:          s.Status,
		Origin:          s.Origin,
		Customized:      s.Customized,
		CreatedAt:       s.CreatedAt.Time,
		UpdatedAt:       s.UpdatedAt.Time,
	}
	if s.CatalogSlug.Valid && s.CatalogSlug.String != "" {
		v := s.CatalogSlug.String
		dto.CatalogSlug = &v
	}
	// PRD #1247 M1 (D5): the schedule's per-run credential override. null = inherit
	// (the fired run follows the worker binding); else {mode, label}. The mode is read
	// straight from the row; the pinned-token label is resolved when M6 wires the picker
	// (this pure mapper has no context to read the token row). Null for every schedule
	// until M6, so behaviour is byte-identical to today.
	if s.CredentialOverrideMode.Valid && s.CredentialOverrideMode.String != "" {
		dto.CredentialOverride = &apitypes.CredentialOverrideDTO{Mode: s.CredentialOverrideMode.String}
	}
	// harness (PRD #1429 M4a, D2): nil = implicit (D11 resolves at fire time), a value is the
	// stored pin. Read straight from the row, mirroring credential_override's mode above.
	if s.Harness.Valid && s.Harness.String != "" {
		v := s.Harness.String
		dto.Harness = &v
	}
	// sibling_group_id (PRD #636): a display-only group tag, surfaced as a uuid string only
	// when the row is grouped (nil for a standalone row).
	if s.SiblingGroupID.Valid {
		v := uuid.UUID(s.SiblingGroupID.Bytes).String()
		dto.SiblingGroupID = &v
	}
	// Default-origin resolution (PRD #589 Decision 2): a default row stores NULL
	// prompt/labels/guidance and carries them in the builtin catalog, resolved by
	// catalog_slug. Surface the RESOLVED values here (never persisted) so the modal can show
	// the read-only baked prompt / selector. A gone slug leaves the (empty) columns as-is.
	if s.Origin == "default" && s.CatalogSlug.Valid {
		if job, ok := schedtmpl.BySlug(s.CatalogSlug.String); ok {
			dto.Prompt = job.Prompt
			dto.Labels = job.Labels
			g := job.Guidance
			// Owner-guidance overlay (issue #675): for a SWEEP default the catalog guidance is
			// the BAKED value shown read-only; Guidance is reserved for the owner overlay,
			// populated below from the stored column. For a prompt/other default the baked value
			// still travels through Guidance as before.
			if s.Target == "sweep" {
				dto.BakedGuidance = &g
			} else {
				dto.Guidance = &g
			}
		}
	}
	if s.IssueIid.Valid {
		v := s.IssueIid.Int64
		dto.IssueIID = &v
	}
	if s.RunAt.Valid {
		t := s.RunAt.Time
		dto.RunAt = &t
	}
	if s.NextFireAt.Valid {
		t := s.NextFireAt.Time
		dto.NextFireAt = &t
	}
	if s.LastFiredAt.Valid {
		t := s.LastFiredAt.Time
		dto.LastFiredAt = &t
	}
	if s.CapacityLimit.Valid {
		v := int(s.CapacityLimit.Int32)
		dto.CapacityLimit = &v
	}
	if s.CapacityRoomNeeded.Valid {
		v := int(s.CapacityRoomNeeded.Int32)
		dto.CapacityRoomNeeded = &v
	}
	if s.MaxIssues.Valid {
		v := int(s.MaxIssues.Int32)
		dto.MaxIssues = &v
	}
	if s.Guidance.Valid && s.Guidance.String != "" {
		v := s.Guidance.String
		dto.Guidance = &v
	}
	if s.Model.Valid && s.Model.String != "" {
		v := s.Model.String
		dto.Model = &v
	}
	// output_mode (PRD #929 M1): NULL/empty ⇒ inherit the catalog default (leave nil), a
	// stored value ("mr"/"issues") surfaces as an explicit override. For a default prompt
	// row the seeded resolved value travels through here, so the modal shows the effective
	// mode.
	if s.OutputMode.Valid && s.OutputMode.String != "" {
		v := s.OutputMode.String
		dto.OutputMode = &v
	}
	// override_subagent_model is a plain bool column (never NULL, PRD #305), so always set it.
	dto.RemoveLabelOnDispatch = s.RemoveLabelOnDispatch
	ov := s.OverrideSubagentModel
	dto.OverrideSubagentModel = &ov
	// last_fire is the persisted jsonb summary of the most recent fire (PRD #308 M3). NULL
	// or empty ⇒ never fired, leave nil. A malformed payload is logged and left nil — a
	// bad summary must never fail the whole DTO.
	if len(s.LastFire) > 0 {
		var lf apitypes.LastFire
		if err := json.Unmarshal(s.LastFire, &lf); err != nil {
			slog.Error("unmarshal schedule last_fire", "schedule", s.ID.String(), "error", err)
		} else {
			dto.LastFire = &lf
		}
	}
	// recent_fires (issue #2519): newest-first jsonb array. Always a non-nil slice so it
	// serializes as []. A bad array is logged and treated as empty; a bad element is logged
	// and dropped, so one corrupt entry never hides the rest.
	dto.RecentFires = []apitypes.LastFire{}
	if len(s.RecentFires) > 0 {
		var raws []json.RawMessage
		if err := json.Unmarshal(s.RecentFires, &raws); err != nil {
			slog.Error("unmarshal schedule recent_fires", "schedule", s.ID.String(), "error", err)
		} else {
			fires := make([]apitypes.LastFire, 0, len(raws))
			for i, raw := range raws {
				var lf apitypes.LastFire
				if err := json.Unmarshal(raw, &lf); err != nil {
					slog.Error("unmarshal schedule recent_fires element", "schedule", s.ID.String(), "index", i, "error", err)
					continue
				}
				// A JSON null element unmarshals without error into a zero summary; no writer
				// stores one, so treat it as malformed rather than surface a year-0001 fire.
				if lf.FiredAt.IsZero() {
					slog.Error("schedule recent_fires element has no fired_at", "schedule", s.ID.String(), "index", i)
					continue
				}
				fires = append(fires, lf)
			}
			dto.RecentFires = fires
		}
	}
	if s.Timing == "recurring" && s.CronExpr.Valid {
		if fires, err := schedsvc.NextFires(s.CronExpr.String, s.Timezone, h.clock(), 3); err == nil {
			dto.NextFires = fires
		}
	}
	return dto
}
