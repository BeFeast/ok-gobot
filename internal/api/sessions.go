package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"ok-gobot/internal/bot"
	"ok-gobot/internal/storage"
)

// maxSessionUpdateBody bounds the body of a session metadata update.
const maxSessionUpdateBody = 16 << 10

// SetSessionDirectory attaches the directory used by the sessions endpoint.
// Without one the endpoint uses the bot's.
func (s *APIServer) SetSessionDirectory(directory *bot.SessionDirectory) {
	s.sessions = directory
}

func (s *APIServer) sessionDirectory() *bot.SessionDirectory {
	if s.sessions != nil || s.bot == nil {
		return s.sessions
	}
	return s.bot.SessionDirectory()
}

// handleMissionSessions lists sessions (GET) and updates the name, pin and
// context budget of one session (PATCH or POST).
func (s *APIServer) handleMissionSessions(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodPatch, http.MethodPost:
	default:
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	directory := s.sessionDirectory()
	if directory == nil {
		writeJSONError(w, "Session store not available", http.StatusInternalServerError)
		return
	}
	if r.Method != http.MethodGet {
		updateMissionSession(w, r, directory)
		return
	}
	sessions, err := directory.List()
	if err != nil {
		writeJSONError(w, "Failed to list sessions: "+err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, sessions)
}

func updateMissionSession(w http.ResponseWriter, r *http.Request, directory *bot.SessionDirectory) {
	if !requireJSON(w, r) {
		return
	}
	// A missing or null field stays unchanged.
	var req struct {
		SessionKey    string  `json:"session_key"`
		Name          *string `json:"name"`
		Pinned        *bool   `json:"pinned"`
		ContextBudget *int    `json:"context_budget"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSessionUpdateBody))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		writeJSONError(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.SessionKey) == "" {
		writeJSONError(w, "session_key is required", http.StatusBadRequest)
		return
	}
	if req.Name == nil && req.Pinned == nil && req.ContextBudget == nil {
		writeJSONError(w, "name, pinned or context_budget is required", http.StatusBadRequest)
		return
	}

	session, err := directory.Find(req.SessionKey)
	if err != nil {
		writeJSONError(w, "Failed to read session: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if session == nil {
		writeJSONError(w, "Session not found", http.StatusNotFound)
		return
	}
	err = directory.Store.UpdateSessionMeta(session.SessionKey, storage.SessionMetaPatch{
		Name: req.Name, Pinned: req.Pinned, ContextBudget: req.ContextBudget,
	})
	if errors.Is(err, storage.ErrInvalidSessionMeta) {
		writeJSONError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err != nil {
		writeJSONError(w, "Failed to update session: "+err.Error(), http.StatusInternalServerError)
		return
	}
	updated, err := directory.Find(session.SessionKey)
	if err != nil {
		writeJSONError(w, "Failed to read session: "+err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, updated)
}
