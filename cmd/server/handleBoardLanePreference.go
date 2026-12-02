package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"velm/internal/auth"
	"velm/internal/db"
)

// boardLanePreferenceKey stores whether the viewer keeps the recently-closed
// lane open on the task board. It lives in the per-user _user_preference table
// beside the theme, overlay and style, so the choice follows the person rather
// than the browser and a page never flashes a lane the viewer had closed.
const boardLanePreferenceKey = "board-closed-lane"

const (
	boardLaneOpenValue   = "open"
	boardLaneClosedValue = "closed"
)

// resolveBoardClosedLaneOpen reports whether the closed lane should start
// expanded. Default is closed: the lane is opt-in.
func resolveBoardClosedLaneOpen(ctx context.Context, userID string) bool {
	if userID == "" {
		return false
	}
	raw, err := db.GetUserPreference(ctx, userID, themePreferenceNamespace, boardLanePreferenceKey)
	if err != nil || raw == nil {
		return false
	}
	trimmed := strings.TrimSpace(string(raw))
	if len(trimmed) >= 2 && trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' {
		trimmed = trimmed[1 : len(trimmed)-1]
	}
	return trimmed == boardLaneOpenValue
}

func normalizeBoardLanePreference(value string) string {
	if strings.EqualFold(strings.TrimSpace(value), boardLaneOpenValue) {
		return boardLaneOpenValue
	}
	return boardLaneClosedValue
}

// handleBoardLanePreference reads (GET) or writes (POST) whether the task
// board's recently-closed lane is open. Modelled on the style preference.
func handleBoardLanePreference(w http.ResponseWriter, r *http.Request) {
	userID := auth.UserIDFromRequest(r)
	if userID == "" {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	switch r.Method {
	case http.MethodGet:
		value := boardLaneClosedValue
		if resolveBoardClosedLaneOpen(r.Context(), userID) {
			value = boardLaneOpenValue
		}
		payload, err := json.Marshal(map[string]string{"value": value})
		if err != nil {
			http.Error(w, "Failed to encode preference", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(payload)
	case http.MethodPost:
		var payload struct {
			Value string `json:"value"`
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			http.Error(w, "Invalid request", http.StatusBadRequest)
			return
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			http.Error(w, "Invalid JSON payload", http.StatusBadRequest)
			return
		}
		value, err := json.Marshal(normalizeBoardLanePreference(payload.Value))
		if err != nil {
			http.Error(w, "Failed to encode preference", http.StatusInternalServerError)
			return
		}
		if err := db.UpsertUserPreference(context.Background(), userID, themePreferenceNamespace, boardLanePreferenceKey, value); err != nil {
			http.Error(w, "Failed to save preference", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}
