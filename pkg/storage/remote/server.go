package remote

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"agentfs/pkg/storage"
)

const maxRequestBody = 256 << 20

type server struct {
	backend storage.Backend
}

// NewHandler returns an http.Handler exposing b over the /v1/storage/ HTTP
// protocol. It accepts the storage.Backend interface so tests can inject
// wrappers/faults; a *storage.Store satisfies it directly.
func NewHandler(b storage.Backend) http.Handler {
	return &server{backend: b}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "response serialization failed")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"code": code, "message": message})
}

func writeMethodNotAllowed(w http.ResponseWriter) {
	writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
}

func decodeBody(w http.ResponseWriter, r *http.Request, out any) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBody))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeError(w, http.StatusRequestEntityTooLarge, "too_large", "request body too large")
			return false
		}
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return false
	}
	if err := json.Unmarshal(body, out); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON body")
		return false
	}
	return true
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/v1/storage/healthz":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
	case "/v1/storage/tx":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w)
			return
		}
		s.handleTx(w, r)
	case "/v1/storage/object":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w)
			return
		}
		s.handleGetObject(w, r)
	case "/v1/storage/branch":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w)
			return
		}
		s.handleGetBranch(w, r)
	case "/v1/storage/branches":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w)
			return
		}
		s.handleListBranches(w, r)
	case "/v1/storage/metas":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w)
			return
		}
		s.handleListMetas(w, r)
	case "/v1/storage/delete-workspace":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w)
			return
		}
		s.handleDeleteWorkspace(w, r)
	case "/v1/storage/lease/acquire":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w)
			return
		}
		s.handleAcquireLease(w, r)
	case "/v1/storage/lease/release":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w)
			return
		}
		s.handleReleaseLease(w, r)
	case "/v1/storage/lease":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w)
			return
		}
		s.handleGetLease(w, r)
	default:
		writeError(w, http.StatusNotFound, "not_found", "unknown endpoint")
	}
}

func validateWireObject(wo *wireObject) error {
	if wo == nil {
		return fmt.Errorf("%w: object is required", errBadRequest)
	}
	if wo.Hash == "" {
		return fmt.Errorf("%w: object hash is empty", errBadRequest)
	}
	if wo.Kind == "" {
		return fmt.Errorf("%w: object kind is empty", errBadRequest)
	}
	return nil
}

func applyOp(tx storage.TxOps, ns string, op txOp) error {
	switch op.Type {
	case opCheckLease:
		if op.Branch == "" {
			return fmt.Errorf("%w: check_lease branch is empty", errBadRequest)
		}
		return storage.CheckLease(tx, op.Branch, op.Owner, op.Epoch, op.NowMs)
	case opPut:
		if err := validateWireObject(op.Object); err != nil {
			return err
		}
		return tx.PutObject(op.Object.toStorage())
	case opPutIfAbsent:
		if err := validateWireObject(op.Object); err != nil {
			return err
		}
		_, err := tx.PutObjectIfAbsent(op.Object.toStorage())
		return err
	case opCASBranch:
		if op.Name == "" || op.NewHead == "" {
			return fmt.Errorf("%w: cas_branch name and new_head must be non-empty", errBadRequest)
		}
		ok, err := tx.CASBranch(op.Name, op.OldHead, op.NewHead)
		if err != nil {
			return err
		}
		if !ok {
			return errBatchCAS
		}
		return nil
	case opDeleteBranch:
		if op.Name == "" || op.ExpectedHead == "" {
			return fmt.Errorf("%w: delete_branch_cas name and expected_head must be non-empty", errBadRequest)
		}
		ok, err := tx.DeleteBranchCAS(op.Name, op.ExpectedHead)
		if err != nil {
			return err
		}
		if !ok {
			return errBatchCAS
		}
		return nil
	case opPutLease:
		if op.Branch == "" {
			return fmt.Errorf("%w: put_lease branch is empty", errBadRequest)
		}
		return tx.PutLease(storage.LeaseRecord{
			NS:        ns,
			Branch:    op.Branch,
			Owner:     op.Owner,
			Epoch:     op.Epoch,
			ExpiresAt: op.ExpiresAt,
		})
	default:
		return fmt.Errorf("%w: unknown op type %q", errBadRequest, op.Type)
	}
}

func (s *server) handleTx(w http.ResponseWriter, r *http.Request) {
	var req txRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if req.NS == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "ns is required")
		return
	}
	err := s.backend.RunTx(req.NS, func(tx storage.TxOps) error {
		for _, op := range req.Ops {
			if err := applyOp(tx, req.NS, op); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		writeJSON(w, http.StatusOK, map[string]any{})
		return
	}
	switch {
	case errors.Is(err, storage.ErrLeaseFenced):
		writeError(w, http.StatusConflict, "lease_fenced", err.Error())
	case errors.Is(err, errBatchCAS):
		writeError(w, http.StatusConflict, "branch_cas_failed", "branch compare-and-swap failed")
	case errors.Is(err, errBadRequest):
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
	default:
		writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
	}
}

func (s *server) handleGetObject(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ns, hash := q.Get("ns"), q.Get("hash")
	if ns == "" || hash == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "ns and hash are required")
		return
	}
	obj, ok, err := s.backend.GetObject(ns, hash)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "object not found")
		return
	}
	if obj.Hash == "" {
		obj.Hash = hash
	}
	writeJSON(w, http.StatusOK, toWireObject(obj))
}

func (s *server) handleGetBranch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ns, name := q.Get("ns"), q.Get("name")
	if ns == "" || name == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "ns and name are required")
		return
	}
	head, ok, err := s.backend.GetBranch(ns, name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "branch not found")
		return
	}
	writeJSON(w, http.StatusOK, branchResponse{Head: head})
}

func (s *server) handleListBranches(w http.ResponseWriter, r *http.Request) {
	ns := r.URL.Query().Get("ns")
	if ns == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "ns is required")
		return
	}
	recs, err := s.backend.ListBranches(ns)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	resp := branchesResponse{Branches: make([]wireBranch, 0, len(recs))}
	for _, rec := range recs {
		resp.Branches = append(resp.Branches, wireBranch{Name: rec.Name, Head: rec.Head})
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *server) handleListMetas(w http.ResponseWriter, r *http.Request) {
	recs, err := s.backend.ListWorkspaceMetas()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	resp := metasResponse{Metas: make([]wireMeta, 0, len(recs))}
	for _, rec := range recs {
		resp.Metas = append(resp.Metas, wireMeta{NS: rec.NS, Data: rec.Data})
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *server) handleDeleteWorkspace(w http.ResponseWriter, r *http.Request) {
	var req nsRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if req.NS == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "ns is required")
		return
	}
	if err := s.backend.DeleteWorkspace(req.NS); err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (s *server) handleAcquireLease(w http.ResponseWriter, r *http.Request) {
	var req acquireLeaseRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if req.NS == "" || req.Branch == "" || req.Owner == "" || req.TTLMs <= 0 {
		writeError(w, http.StatusBadRequest, "bad_request", "ns, branch, owner and positive ttl_ms are required")
		return
	}
	res, err := s.backend.AcquireLease(req.NS, req.Branch, req.Owner, req.TTLMs, req.NowMs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	lease := res.Lease
	if lease.NS == "" {
		lease.NS = req.NS
	}
	writeJSON(w, http.StatusOK, acquireLeaseResponse{
		Granted:      res.Granted,
		EpochChanged: res.EpochChanged,
		Lease:        toWireLease(lease),
	})
}

func (s *server) handleReleaseLease(w http.ResponseWriter, r *http.Request) {
	var req releaseLeaseRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if req.NS == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "ns is required")
		return
	}
	released, err := s.backend.ReleaseLease(req.NS, req.Branch, req.Owner, req.Epoch)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, releaseLeaseResponse{Released: released})
}

func (s *server) handleGetLease(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ns, branch := q.Get("ns"), q.Get("branch")
	if ns == "" || branch == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "ns and branch are required")
		return
	}
	var (
		rec storage.LeaseRecord
		ok  bool
	)
	err := s.backend.RunTx(ns, func(tx storage.TxOps) error {
		var err error
		rec, ok, err = tx.GetLease(branch)
		return err
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "lease not found")
		return
	}
	if rec.NS == "" {
		rec.NS = ns
	}
	if rec.Branch == "" {
		rec.Branch = branch
	}
	writeJSON(w, http.StatusOK, leaseResponse{Lease: toWireLease(rec)})
}
