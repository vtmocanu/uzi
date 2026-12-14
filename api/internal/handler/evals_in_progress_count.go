package handler

import (
	"log/slog"
	"net/http"

	"github.com/vtmocanu/uzi/api/internal/httpx"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
)

// EvalsInProgressCount serves the count behind the Evals nav badge (#5139): the
// caller's running and grading evals (drafts excluded).
//
// Owner-scoped by the query's owner_user_id filter. It is deliberately NOT behind
// requireEvalService: it is a plain DB read, so the badge still answers when the eval
// service is unavailable. Because it skips that wrapper it sets Cache-Control:
// no-store itself, like the eval API.
//
// Mounted on RequireUser so a CLI token can read it too.
func (h *Handler) EvalsInProgressCount(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	count, err := h.q.CountInProgressEvalsForOwner(r.Context(), user.ID)
	if err != nil {
		slog.Error("count in-progress evals", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"count": count})
}
