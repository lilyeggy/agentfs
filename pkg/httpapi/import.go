package httpapi

import (
	"net/http"

	"agentfs/pkg/core"
)

func (s *Server) importWorkspace(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID               string   `json:"id"`
		SourceDir        string   `json:"source_dir"`
		ReadonlyPrefixes []string `json:"readonly_prefixes"`
		Ignore           []string `json:"ignore"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.ID == "" {
		writeError(w, &core.Error{Status: http.StatusBadRequest, Code: "bad_request", Message: "id is required"})
		return
	}
	if req.SourceDir == "" {
		writeError(w, &core.Error{Status: http.StatusBadRequest, Code: "bad_request", Message: "source_dir is required"})
		return
	}
	res, err := s.mgr.ImportLocalDir(req.ID, req.SourceDir, core.ImportOptions{
		ReadonlyPrefixes: req.ReadonlyPrefixes,
		Ignore:           req.Ignore,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) exportWorkspace(w http.ResponseWriter, r *http.Request, id string) {
	var req struct {
		Branch    string `json:"branch"`
		TargetDir string `json:"target_dir"`
		Overwrite bool   `json:"overwrite"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.TargetDir == "" {
		writeError(w, &core.Error{Status: http.StatusBadRequest, Code: "bad_request", Message: "target_dir is required"})
		return
	}
	res, err := s.mgr.ExportBranch(id, req.Branch, req.TargetDir, req.Overwrite)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
