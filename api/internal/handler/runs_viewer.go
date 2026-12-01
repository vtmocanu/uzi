package handler

import (
	"context"
	"log/slog"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// openDecisionsShown is how many open decisions the Slack App Home lists. OpenDecisionsForViewer
// reads one more than this (workersvc.OpenDecisionReturnLimit), so the extra row proves there are more.
const openDecisionsShown = workersvc.OpenDecisionReturnLimit - 1

// OpenDecisionsForViewer reads the runs waiting on viewer's decision (a plan gate or a question),
// oldest wait first, decorated the way the run list is, for the Slack App Home (PRD #4848). It is
// not bounded by RunListForViewer's 200-row page: a gate older than 200 newer runs is still here.
//
// At most workersvc.OpenDecisionReturnLimit items come back, one more than the Home shows. more says
// the Home should point at the full list: more than ten survived, or the store read its whole
// limit of ids so there may be decisions beyond it.
//
// The ids come from workersvc.OpenDecisionRunIDs, which has already dropped plan gates being
// revised. The rows are then read afresh and re-checked, so a run that moved on between the two
// reads, or began revising, is dropped rather than shown as waiting. A failed read is logged and returned.
func (h *Handler) OpenDecisionsForViewer(ctx context.Context, viewer store.User) (items []apitypes.RunListItemDTO, more bool, err error) {
	ctx = mw.ContextWithUser(ctx, viewer)
	ids, fetchedFull, err := h.wsvc.OpenDecisionRunIDs(ctx, viewer.ID)
	if err != nil {
		slog.Error("open decisions", "error", err)
		return nil, false, err
	}
	if len(ids) == 0 {
		return nil, fetchedFull, nil
	}
	read, err := h.wsvc.ListRunsForUserByIDs(ctx, viewer.ID, ids)
	if err != nil {
		slog.Error("open decisions rows", "error", err)
		return nil, false, err
	}
	rows := make([]store.ListRunsForUserRow, 0, len(read))
	for _, row := range read {
		rows = append(rows, store.ListRunsForUserRow(row))
	}
	dtos, err := h.runListCore(ctx, viewer, rows)
	if err != nil {
		return nil, false, err
	}
	waiting := make(map[string]apitypes.RunListItemDTO, len(dtos))
	for _, dto := range dtos {
		if isOpenDecision(dto.RunDTO) {
			waiting[dto.ID] = dto
		}
	}
	// ListRunsForUserByIDs answers newest first; the Home wants the longest wait first.
	items = make([]apitypes.RunListItemDTO, 0, len(ids))
	for _, id := range ids {
		if dto, ok := waiting[id.String()]; ok {
			items = append(items, dto)
		}
	}
	return items, len(items) > openDecisionsShown || fetchedFull, nil
}

// isOpenDecision is whether a decorated run is still waiting on its owner: at the plan gate and
// not being revised (the lead is working then), or at a question.
func isOpenDecision(dto apitypes.RunDTO) bool {
	switch dto.Status {
	case "awaiting_approval":
		return !dto.IsRevising
	case "awaiting_input":
		return true
	default:
		return false
	}
}
