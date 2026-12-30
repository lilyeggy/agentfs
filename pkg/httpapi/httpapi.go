// Package httpapi implements the AgentFS HTTP API v0 using only net/http and
// the platform-independent core layer.
package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"agentfs/pkg/core"
)

const (
	maxFileBody  = 64 << 20
	maxStateBody = 8 << 20
	maxJSONBody  = 1 << 20
)

// Server adapts core.Manager to the HTTP API.
type Server struct {
	mgr *core.Manager
}

// New returns an http.Handler serving the FS HTTP API v0.
func New(mgr *core.Manager) http.Handler {
	return &Server{mgr: mgr}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		http.Error(w, `{"error":"internal serialization error","code":"internal_error"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func writeError(w http.ResponseWriter, err error) {
	var ce *core.Error
	if !errors.As(err, &ce) {
		ce = &core.Error{Status: 500, Code: "internal_error", Message: err.Error()}
	}
	if ce.CurrentETag != "" {
		w.Header().Set("ETag", ce.CurrentETag)
	}
	body := map[string]any{
		"error": ce.Message,
		"code":  ce.Code,
	}
	if ce.CurrentETag != "" {
		body["current_etag"] = ce.CurrentETag
	}
	writeJSON(w, ce.Status, body)
}

func writeMethodNotAllowed(w http.ResponseWriter) {
	writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed", "code": "method_not_allowed"})
}

func writeNotFound(w http.ResponseWriter, msg string) {
	writeJSON(w, http.StatusNotFound, map[string]any{"error": msg, "code": "not_found"})
}

// ServeHTTP dispatches manually so unknown routes and wrong methods also use
// the unified JSON error envelope.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if p == "/healthz" {
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	const prefix = "/v1/workspaces"
	if p != prefix && !strings.HasPrefix(p, prefix+"/") {
		writeNotFound(w, "unknown endpoint")
		return
	}
	rest := strings.TrimPrefix(strings.TrimPrefix(p, prefix), "/")
	if rest == "" {
		switch r.Method {
		case http.MethodPost:
			s.createWorkspace(w, r)
		case http.MethodGet:
			s.listWorkspaces(w, r)
		default:
			writeMethodNotAllowed(w)
		}
		return
	}
	parts := strings.Split(rest, "/")
	id := parts[0]
	if id == "" {
		writeNotFound(w, "unknown endpoint")
		return
	}
	if len(parts) == 1 {
		switch r.Method {
		case http.MethodGet:
			info, err := s.mgr.GetWorkspace(id)
			if err != nil {
				writeError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, info)
		case http.MethodDelete:
			if err := s.mgr.DeleteWorkspace(id); err != nil {
				writeError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
		default:
			writeMethodNotAllowed(w)
		}
		return
	}
	if len(parts) != 2 {
		writeNotFound(w, "unknown endpoint")
		return
	}
	action := parts[1]
	switch action {
	case "clone":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w)
			return
		}
		s.cloneWorkspace(w, r, id)
	case "read":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w)
			return
		}
		s.readFile(w, r, id)
	case "file":
		if r.Method != http.MethodPut {
			writeMethodNotAllowed(w)
			return
		}
		s.putFile(w, r, id)
	case "list":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w)
			return
		}
		s.listEntries(w, r, id, false)
	case "tree":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w)
			return
		}
		s.listEntries(w, r, id, true)
	case "delete":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w)
			return
		}
		s.deleteEntry(w, r, id)
	case "move":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w)
			return
		}
		s.moveEntry(w, r, id)
	case "state":
		s.state(w, r, id)
	default:
		writeNotFound(w, "unknown endpoint")
	}
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, out any) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxJSONBody))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeError(w, &core.Error{Status: 413, Code: "too_large", Message: "request body too large"})
			return false
		}
		writeError(w, &core.Error{Status: 400, Code: "bad_request", Message: err.Error()})
		return false
	}
	if err := json.Unmarshal(body, out); err != nil {
		writeError(w, &core.Error{Status: 400, Code: "bad_request", Message: "invalid JSON body"})
		return false
	}
	return true
}

func (s *Server) createWorkspace(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID               string   `json:"id"`
		ReadonlyPrefixes []string `json:"readonly_prefixes"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	info, err := s.mgr.CreateWorkspace(req.ID, req.ReadonlyPrefixes)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) listWorkspaces(w http.ResponseWriter, r *http.Request) {
	list := s.mgr.ListWorkspaces()
	if list == nil {
		list = []core.WorkspaceInfo{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"workspaces": list})
}

func (s *Server) cloneWorkspace(w http.ResponseWriter, r *http.Request, id string) {
	var req struct {
		ID string `json:"id"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	info, err := s.mgr.CloneWorkspace(id, req.ID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": info.ID, "generation": info.Generation})
}

func (s *Server) readFile(w http.ResponseWriter, r *http.Request, id string) {
	rel := r.URL.Query().Get("path")
	data, meta, err := s.mgr.Read(id, rel)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("ETag", meta.ETag)
	w.Header().Set("X-Mode", meta.Mode)
	w.Header().Set("X-Mtime", strconv.FormatInt(meta.Mtime, 10))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func parseModeHeader(v string) (uint32, error) {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "0o")
	v = strings.TrimPrefix(v, "0O")
	n, err := strconv.ParseUint(v, 8, 32)
	if err != nil {
		return 0, err
	}
	return uint32(n) & 0o777, nil
}

func (s *Server) putFile(w http.ResponseWriter, r *http.Request, id string) {
	rel := r.URL.Query().Get("path")
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxFileBody))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeError(w, &core.Error{Status: 413, Code: "too_large", Message: "request body exceeds 64MB"})
			return
		}
		writeError(w, &core.Error{Status: 400, Code: "bad_request", Message: err.Error()})
		return
	}
	opts := core.WriteOptions{
		IfMatch:     r.Header.Get("If-Match"),
		IfNoneMatch: r.Header.Get("If-None-Match"),
	}
	if xm := r.Header.Get("X-Mode"); xm != "" {
		mode, err := parseModeHeader(xm)
		if err != nil {
			writeError(w, &core.Error{Status: 400, Code: "bad_request", Message: "invalid X-Mode: " + xm})
			return
		}
		opts.Mode = &mode
	}
	res, err := s.mgr.Write(id, rel, body, opts)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("ETag", res.ETag)
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) listEntries(w http.ResponseWriter, r *http.Request, id string, recursive bool) {
	rel := r.URL.Query().Get("path")
	var (
		entries []core.EntryInfo
		err     error
	)
	if recursive {
		entries, err = s.mgr.Tree(id, rel)
	} else {
		entries, err = s.mgr.List(id, rel)
	}
	if err != nil {
		writeError(w, err)
		return
	}
	if entries == nil {
		entries = []core.EntryInfo{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
}

func (s *Server) deleteEntry(w http.ResponseWriter, r *http.Request, id string) {
	var req struct {
		Path      string `json:"path"`
		Recursive bool   `json:"recursive"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if err := s.mgr.Delete(id, req.Path, req.Recursive); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

func (s *Server) moveEntry(w http.ResponseWriter, r *http.Request, id string) {
	var req struct {
		From      string `json:"from"`
		To        string `json:"to"`
		Overwrite bool   `json:"overwrite"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if err := s.mgr.Move(id, req.From, req.To, req.Overwrite); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"moved": true})
}

func decodeStateObject(w http.ResponseWriter, r *http.Request) (map[string]any, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxStateBody))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeError(w, &core.Error{Status: 413, Code: "too_large", Message: "state body exceeds 8MB"})
			return nil, false
		}
		writeError(w, &core.Error{Status: 400, Code: "bad_request", Message: err.Error()})
		return nil, false
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		writeError(w, &core.Error{Status: 400, Code: "bad_request", Message: "request body must be a JSON object"})
		return nil, false
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil || obj == nil {
		writeError(w, &core.Error{Status: 400, Code: "bad_request", Message: "state must be a JSON object"})
		return nil, false
	}
	return obj, true
}

func (s *Server) state(w http.ResponseWriter, r *http.Request, id string) {
	switch r.Method {
	case http.MethodGet:
		data, etag, err := s.mgr.GetState(id)
		if err != nil {
			writeError(w, err)
			return
		}
		if etag != "" {
			w.Header().Set("ETag", etag)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	case http.MethodPut, http.MethodPatch:
		obj, ok := decodeStateObject(w, r)
		if !ok {
			return
		}
		ifMatch := r.Header.Get("If-Match")
		ifNoneMatch := r.Header.Get("If-None-Match")
		var (
			data []byte
			etag string
			err  error
		)
		if r.Method == http.MethodPut {
			data, etag, err = s.mgr.PutState(id, obj, ifMatch, ifNoneMatch)
		} else {
			data, etag, err = s.mgr.PatchState(id, obj, ifMatch, ifNoneMatch)
		}
		if err != nil {
			writeError(w, err)
			return
		}
		w.Header().Set("ETag", etag)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	default:
		writeMethodNotAllowed(w)
	}
}
