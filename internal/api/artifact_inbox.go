package api

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"

	"ok-gobot/internal/storage"
)

const maxArtifactRequestBytes = 64 * 1024

// ArtifactInbox is the storage behind /api/mission/artifacts.
type ArtifactInbox interface {
	SaveInboxArtifact(artifact storage.InboxArtifact) (storage.InboxArtifact, error)
	SearchInboxArtifacts(chatID int64, query, kind, source, tag string, limit int) ([]storage.InboxArtifact, error)
	SearchAllInboxArtifacts(query, kind, source, tag string, limit int) ([]storage.InboxArtifact, error)
}

func (s *APIServer) artifactInbox() ArtifactInbox {
	if s.inbox != nil {
		return s.inbox
	}
	if s.bot != nil {
		if store := s.bot.GetStore(); store != nil {
			return store
		}
	}
	return nil
}

// handleMissionArtifacts searches the artifact inbox (GET) or saves an item (POST).
func (s *APIServer) handleMissionArtifacts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	inbox := s.artifactInbox()
	if inbox == nil {
		writeJSONError(w, "Store not available", http.StatusInternalServerError)
		return
	}
	if r.Method == http.MethodPost {
		saveMissionArtifact(w, r, inbox)
		return
	}
	listMissionArtifacts(w, r, inbox)
}

func listMissionArtifacts(w http.ResponseWriter, r *http.Request, inbox ArtifactInbox) {
	params := r.URL.Query()
	kind := strings.ToLower(strings.TrimSpace(params.Get("kind")))
	if kind != "" && !storage.IsInboxKind(kind) {
		writeJSONError(w, "kind must be link, image, file or note", http.StatusBadRequest)
		return
	}
	limit := 50
	if n, err := strconv.Atoi(params.Get("limit")); err == nil && n > 0 && n <= 200 {
		limit = n
	}

	var items []storage.InboxArtifact
	var err error
	if raw := params.Get("chat_id"); raw != "" {
		chatID, parseErr := strconv.ParseInt(raw, 10, 64)
		if parseErr != nil || chatID == 0 {
			writeJSONError(w, "chat_id must be a non-zero integer", http.StatusBadRequest)
			return
		}
		items, err = inbox.SearchInboxArtifacts(chatID, params.Get("q"), kind, params.Get("source"), params.Get("tag"), limit)
	} else {
		items, err = inbox.SearchAllInboxArtifacts(params.Get("q"), kind, params.Get("source"), params.Get("tag"), limit)
	}
	if err != nil {
		log.Printf("[api] list artifacts: %v", err)
		writeJSONError(w, "Failed to list artifacts", http.StatusInternalServerError)
		return
	}
	writeJSON(w, items)
}

func saveMissionArtifact(w http.ResponseWriter, r *http.Request, inbox ArtifactInbox) {
	if !requireJSON(w, r) {
		return
	}
	var req struct {
		ChatID int64    `json:"chat_id"`
		Kind   string   `json:"kind"`
		Title  string   `json:"title"`
		URI    string   `json:"uri"`
		Source string   `json:"source"`
		Tags   []string `json:"tags"`
		Note   string   `json:"note"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxArtifactRequestBytes)).Decode(&req); err != nil {
		writeJSONError(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	if req.Kind == "" {
		req.Kind = storage.InboxKindNote
		if req.URI != "" {
			req.Kind = storage.InboxKindLink
		}
	}

	saved, err := inbox.SaveInboxArtifact(storage.InboxArtifact{
		ChatID: req.ChatID,
		Kind:   req.Kind,
		Title:  req.Title,
		URI:    req.URI,
		Source: req.Source,
		Tags:   req.Tags,
		Note:   req.Note,
	})
	if errors.Is(err, storage.ErrInvalidInboxArtifact) {
		writeJSONError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err != nil {
		log.Printf("[api] save artifact: %v", err)
		writeJSONError(w, "Failed to save artifact", http.StatusInternalServerError)
		return
	}
	writeJSON(w, saved)
}
