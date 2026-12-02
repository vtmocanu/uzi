package handler

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/httpx"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/store"
)

type patchUserRequest struct {
	IsActive bool `json:"is_active"`
}

// ListUsers returns all users (admin only).
func (h *Handler) ListUsers(w http.ResponseWriter, r *http.Request) {
	users, err := h.q.ListUsers(r.Context())
	if err != nil {
		slog.Error("list users", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	out := make([]apitypes.UserDTO, 0, len(users))
	for _, u := range users {
		out = append(out, toDTO(u))
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"users": out})
}

// PatchUser activates or deactivates a user (admin only). Deactivation bumps
// the target's token_version, killing all their live sessions. An admin cannot
// deactivate their own account (self-lockout guard).
func (h *Handler) PatchUser(w http.ResponseWriter, r *http.Request) {
	actor, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}

	id, ok := httpx.PathUUID(w, r, "id", "user")
	if !ok {
		return
	}

	var req patchUserRequest
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if !req.IsActive && id == actor.ID {
		httpx.Error(w, http.StatusBadRequest, "you cannot deactivate your own account")
		return
	}

	arg := store.SetUserActiveParams{ID: id, IsActive: req.IsActive}
	var user store.User
	var err error
	if h.vault != nil {
		user, err = h.vault.SetUserActive(r.Context(), arg)
	} else {
		user, err = h.setUserActiveSuperseding(r.Context(), arg)
	}
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httpx.Error(w, http.StatusNotFound, "user not found")
		} else {
			// The commit may have landed unconfirmed. No Slack id is known, so tell the Slack App
			// Home only whose rows to re-check.
			h.slackLinkChanged(id)
			slog.Warn("activation failed", "phase", "set active", "owner", id)
			httpx.Error(w, http.StatusServiceUnavailable, "account change could not be confirmed; retry")
		}
		return
	}
	// Deactivation ends this user's Home; reactivation may restore it. The Home's re-check decides
	// which, so both directions report the user's Slack id.
	h.slackLinkChanged(id, textValue(user.SlackResolvedID))
	httpx.JSON(w, http.StatusOK, map[string]any{"user": toDTO(user)})
}
