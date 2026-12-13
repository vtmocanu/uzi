package workersvc

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/agenttmpl"
	"github.com/vtmocanu/uzi/api/internal/leadcfg"
)

// Read only the preference matching the run's frozen harness. Callers retain
// their existing strict (ordinary) or best-effort (judge) lookup error posture.
func (s *Service) readUserDefaultEffort(ctx context.Context, userID uuid.UUID, harness Harness) (pgtype.Text, error) {
	if harness == HarnessCodex {
		return s.q.GetUserDefaultCodexEffort(ctx, userID)
	}
	return s.q.GetUserDefaultEffort(ctx, userID)
}

// resolveHarnessEffortPtr resolves the ordinary per-harness effort preference to
// the claim's default_effort: nil (key omitted) exactly when the owner chose
// Runtime default, else the resolved level.
func resolveHarnessEffortPtr(harness Harness, value pgtype.Text) *string {
	return effortResolutionPtr(agenttmpl.ResolveHarnessEffort(string(harness), textPtr(value)))
}

// resolveHarnessEffortBuiltin reports whether the level resolveHarnessEffortPtr ships for value is uzi's own
// built-in default (issue #5115): true only for a shipped level whose resolution source is builtin. An
// explicit stored level, and the owner's `runtime` choice (which ships no level), are never built-in. The
// worker lets a provider model-map level replace a built-in default and never an explicit choice.
func resolveHarnessEffortBuiltin(harness Harness, value pgtype.Text) bool {
	return effortResolutionBuiltin(agenttmpl.ResolveHarnessEffort(string(harness), textPtr(value)))
}

// effortResolutionBuiltin is the shared predicate of resolveHarnessEffortBuiltin and the task-review flag.
func effortResolutionBuiltin(r agenttmpl.EffortResolution) bool {
	return r.Mode == agenttmpl.EffortModeExplicit && r.Source == agenttmpl.EffortSourceBuiltin
}

// effortSourceBuiltin reports whether a shipped lead-lane effort came from the built-in default. A nil
// effort ships no level, so there is nothing for a model map to replace.
func effortSourceBuiltin(effort *string, source leadcfg.EffortSource) bool {
	return effort != nil && source == leadcfg.EffortSourceBuiltin
}

// effortResolutionPtr is the one mapping from a resolution to the claim's default_effort: nil
// (key omitted) for the runtime default, else the resolved level. resolveHarnessEffortPtr and
// resolveLeadEffort both go through it.
func effortResolutionPtr(r agenttmpl.EffortResolution) *string {
	if r.Mode == agenttmpl.EffortModeRuntimeDefault {
		return nil
	}
	level := r.Level
	return &level
}
