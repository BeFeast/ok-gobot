package api

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"

	"ok-gobot/internal/agent"
)

type profileEntry struct {
	Name           string   `json:"name"`
	Description    string   `json:"description"`
	RoleSummary    string   `json:"role_summary"`
	Model          string   `json:"model"`
	Think          string   `json:"think"` // empty = global default
	AllowedTools   []string `json:"allowed_tools"`
	ToolsetSummary string   `json:"toolset_summary"`
	Active         bool     `json:"active"`
	Blessed        bool     `json:"blessed"`
}

func newProfileEntry(profile *agent.AgentProfile, active bool) profileEntry {
	return profileEntry{
		Name:           profile.Name,
		Description:    profile.Description,
		RoleSummary:    profile.RoleSummary,
		Model:          profile.Model,
		Think:          profile.Think,
		AllowedTools:   append([]string{}, profile.AllowedTools...),
		ToolsetSummary: profile.ToolsetSummary(),
		Active:         active,
		Blessed:        profile.Blessed,
	}
}

// handleMissionProfiles lists configured and blessed profiles. With chat_id
// the active flag marks that chat's profile, otherwise the default one.
func (s *APIServer) handleMissionProfiles(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	switcher := s.profileSwitcher()
	if switcher == nil {
		writeJSONError(w, "Agent profiles not available", http.StatusInternalServerError)
		return
	}

	active := switcher.Registry.Default()
	if raw := strings.TrimSpace(r.URL.Query().Get("chat_id")); raw != "" {
		chatID, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || chatID == 0 {
			writeJSONError(w, "chat_id must be a non-zero integer", http.StatusBadRequest)
			return
		}
		if active, err = switcher.Active(chatID); err != nil {
			log.Printf("[api] read active profile: %v", err)
			writeJSONError(w, "Failed to read the active profile", http.StatusInternalServerError)
			return
		}
	}

	names := switcher.Registry.List()
	entries := make([]profileEntry, 0, len(names))
	for _, name := range names {
		profile := switcher.Registry.Get(name)
		entries = append(entries, newProfileEntry(profile, profile == active))
	}
	writeJSON(w, entries)
}

// ProfileSelectRequest selects the active profile of a chat.
type ProfileSelectRequest struct {
	ChatID  int64  `json:"chat_id"`
	Profile string `json:"profile"`
}

// handleMissionProfileSelect switches a chat to the named profile.
func (s *APIServer) handleMissionProfileSelect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !requireJSON(w, r) {
		return
	}
	var req ProfileSelectRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	if req.ChatID == 0 {
		writeJSONError(w, "chat_id is required", http.StatusBadRequest)
		return
	}
	if req.Profile == "" {
		writeJSONError(w, "profile is required", http.StatusBadRequest)
		return
	}
	switcher := s.profileSwitcher()
	if switcher == nil {
		writeJSONError(w, "Agent profiles not available", http.StatusInternalServerError)
		return
	}

	profile, err := switcher.Select(req.ChatID, req.Profile)
	if errors.Is(err, agent.ErrUnknownProfile) {
		writeJSONError(w, "Unknown profile", http.StatusNotFound)
		return
	}
	if err != nil {
		log.Printf("[api] select profile: %v", err)
		writeJSONError(w, "Failed to switch profile", http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]interface{}{
		"success": true,
		"chat_id": req.ChatID,
		"profile": newProfileEntry(profile, true),
	})
}
