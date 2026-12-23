package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"ok-gobot/internal/skills"
	"ok-gobot/internal/storage"
)

const maxSkillRequestBytes = 16 << 10

// SkillsProvider lists skills and applies operator decisions about them.
type SkillsProvider interface {
	List() ([]skills.SkillInfo, error)
	SetEnabled(name string, enabled bool) (*skills.SkillInfo, error)
	ListProposals(status string) ([]skills.ProposalInfo, error)
	ApproveProposal(id int64, reviewedDigest string) (*skills.ProposalInfo, error)
	RejectProposal(id int64, reason string) (*skills.ProposalInfo, error)
}

// SetSkillsProvider attaches the provider behind the skill endpoints.
func (s *APIServer) SetSkillsProvider(provider SkillsProvider) {
	s.skills = provider
}

func (s *APIServer) registerSkillRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/mission/skills", s.handleMissionSkills)
	mux.HandleFunc("/api/mission/skills/{name}/toggle", s.handleMissionSkillToggle)
	mux.HandleFunc("/api/mission/skill-proposals", s.handleMissionSkillProposals)
	mux.HandleFunc("/api/mission/skill-proposals/{id}/approve", s.handleMissionSkillApprove)
	mux.HandleFunc("/api/mission/skill-proposals/{id}/reject", s.handleMissionSkillReject)
}

// skillsReady checks the method and that a provider is attached.
func (s *APIServer) skillsReady(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method != method {
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return false
	}
	if s.skills == nil {
		writeJSONError(w, "Skill management not available", http.StatusServiceUnavailable)
		return false
	}
	return true
}

// handleMissionSkills lists installed skills.
func (s *APIServer) handleMissionSkills(w http.ResponseWriter, r *http.Request) {
	if !s.skillsReady(w, r, http.MethodGet) {
		return
	}
	list, err := s.skills.List()
	if err != nil {
		writeJSONError(w, "Failed to list skills: "+err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, list)
}

// handleMissionSkillToggle enables or disables one skill.
func (s *APIServer) handleMissionSkillToggle(w http.ResponseWriter, r *http.Request) {
	if !s.skillsReady(w, r, http.MethodPost) {
		return
	}
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if !decodeSkillRequest(w, r, &req) {
		return
	}
	if req.Enabled == nil {
		writeJSONError(w, "enabled is required", http.StatusBadRequest)
		return
	}
	info, err := s.skills.SetEnabled(r.PathValue("name"), *req.Enabled)
	if err != nil {
		writeSkillError(w, err)
		return
	}
	writeJSON(w, info)
}

// handleMissionSkillProposals lists proposals, optionally by status.
func (s *APIServer) handleMissionSkillProposals(w http.ResponseWriter, r *http.Request) {
	if !s.skillsReady(w, r, http.MethodGet) {
		return
	}
	status := r.URL.Query().Get("status")
	switch status {
	case "", storage.SkillProposalPending, storage.SkillProposalApproved, storage.SkillProposalRejected:
	default:
		writeJSONError(w, "status must be pending, approved or rejected", http.StatusBadRequest)
		return
	}
	list, err := s.skills.ListProposals(status)
	if err != nil {
		writeJSONError(w, "Failed to list skill proposals: "+err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, list)
}

// handleMissionSkillApprove audits, installs and enables a proposed skill.
func (s *APIServer) handleMissionSkillApprove(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Digest string `json:"digest"`
	}
	s.decideSkillProposal(w, r, &req, func(id int64) (*skills.ProposalInfo, error) {
		return s.skills.ApproveProposal(id, req.Digest)
	})
}

// handleMissionSkillReject closes a proposal without installing it.
func (s *APIServer) handleMissionSkillReject(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Reason string `json:"reason"`
	}
	s.decideSkillProposal(w, r, &req, func(id int64) (*skills.ProposalInfo, error) {
		return s.skills.RejectProposal(id, req.Reason)
	})
}

func (s *APIServer) decideSkillProposal(w http.ResponseWriter, r *http.Request, req any, decide func(int64) (*skills.ProposalInfo, error)) {
	if !s.skillsReady(w, r, http.MethodPost) {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeJSONError(w, "Invalid proposal ID", http.StatusBadRequest)
		return
	}
	if !decodeSkillRequest(w, r, req) {
		return
	}
	info, err := decide(id)
	if err != nil {
		writeSkillError(w, err)
		return
	}
	writeJSON(w, info)
}

// decodeSkillRequest reads a JSON body. An empty body leaves req unchanged.
// Unknown fields are refused so a misspelled digest cannot be ignored.
func decodeSkillRequest(w http.ResponseWriter, r *http.Request, req any) bool {
	if !requireJSON(w, r) {
		return false
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSkillRequestBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(req); err != nil && !errors.Is(err, io.EOF) {
		writeJSONError(w, "Invalid request body", http.StatusBadRequest)
		return false
	}
	return true
}

func writeSkillError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, skills.ErrSkillNotFound), errors.Is(err, storage.ErrSkillProposalNotFound):
		status = http.StatusNotFound
	case errors.Is(err, storage.ErrSkillProposalNotPending),
		errors.Is(err, skills.ErrAlreadyInstalled),
		errors.Is(err, skills.ErrContentChanged),
		errors.Is(err, skills.ErrDraftUnavailable):
		status = http.StatusConflict
	case errors.Is(err, skills.ErrAuditFailed):
		status = http.StatusUnprocessableEntity
	}
	writeJSONError(w, err.Error(), status)
}
