// Package remote implements the AgentFS remote storage protocol: an HTTP
// storage server handler (NewHandler) and a storage.Backend client (Client).
// It uses only the Go standard library.
package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"agentfs/pkg/storage"
)

const (
	defaultTimeout   = 60 * time.Second
	maxResponseBytes = 256 << 20
)

// Option configures a Client.
type Option func(*Client)

// WithHTTPClient overrides the HTTP client used for storage RPCs.
func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) {
		if hc != nil {
			c.httpClient = hc
		}
	}
}

// WithTimeout sets the per-request timeout. The default is 60s so large CDC
// commit batches can complete; non-positive values leave the default intact.
func WithTimeout(d time.Duration) Option {
	return func(c *Client) {
		if d > 0 {
			c.timeout = d
		}
	}
}

func defaultHTTPClient() *http.Client {
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          200,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	return &http.Client{Transport: tr, Timeout: defaultTimeout}
}

// Client is a storage.Backend that talks to a remote agentfs-stored server over
// HTTP. It is safe for concurrent use; every RunTx creates an isolated staged
// transaction, so no network transaction is held open across callbacks.
type Client struct {
	baseURL    string
	httpClient *http.Client
	timeout    time.Duration

	closed    atomic.Bool
	closeOnce sync.Once
}

var _ storage.Backend = (*Client)(nil)

// New constructs a remote storage client for baseURL (for example
// "http://127.0.0.1:8791").
func New(baseURL string, opts ...Option) *Client {
	c := &Client{
		baseURL:    strings.TrimRight(baseURL, "/"),
		httpClient: defaultHTTPClient(),
		timeout:    defaultTimeout,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

// Close marks the client closed and closes idle HTTP connections. It is
// idempotent; calls on the backend after Close return an error.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		if c.httpClient != nil {
			c.httpClient.CloseIdleConnections()
		}
	})
	return nil
}

func (c *Client) checkOpen() error {
	if c == nil || c.closed.Load() {
		return errors.New("remote: client closed")
	}
	return nil
}

func (c *Client) doJSON(method, path string, q url.Values, body any) (int, []byte, error) {
	if err := c.checkOpen(); err != nil {
		return 0, nil, err
	}
	var payload []byte
	if body != nil {
		var err error
		payload, err = json.Marshal(body)
		if err != nil {
			return 0, nil, fmt.Errorf("remote: encode request %s %s: %w", method, path, err)
		}
	}
	u := c.baseURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	ctx := context.Background()
	var cancel context.CancelFunc
	if c.timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rdr)
	if err != nil {
		return 0, nil, fmt.Errorf("remote: build request %s %s: %w", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("remote: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("remote: read response %s %s: %w", method, path, err)
	}
	if len(data) > maxResponseBytes {
		return resp.StatusCode, nil, fmt.Errorf("remote: response too large for %s %s", method, path)
	}
	return resp.StatusCode, data, nil
}

func statusError(op string, status int, data []byte) error {
	code, msg := decodeErrorEnvelope(data)
	if msg == "" {
		msg = strings.TrimSpace(string(data))
	}
	if code != "" {
		return fmt.Errorf("remote: %s: status %d (%s): %s", op, status, code, msg)
	}
	return fmt.Errorf("remote: %s: status %d: %s", op, status, msg)
}

func (c *Client) submitTx(ns string, ops []txOp) error {
	status, data, err := c.doJSON(http.MethodPost, "/v1/storage/tx", nil, txRequest{NS: ns, Ops: ops})
	if err != nil {
		return err
	}
	if status == http.StatusOK {
		return nil
	}
	code, msg := decodeErrorEnvelope(data)
	if status == http.StatusConflict {
		switch code {
		case "lease_fenced":
			return fmt.Errorf("%w: %s", storage.ErrLeaseFenced, msg)
		case "branch_cas_failed":
			return fmt.Errorf("%w: %s", storage.ErrBranchCAS, msg)
		}
	}
	return statusError("tx", status, data)
}

// RunTx stages fn's writes locally and submits them as one atomic batch. If fn
// returns an error (or panics), nothing is sent to the server. A callback with
// no write operations returns nil without an HTTP request.
func (c *Client) RunTx(ns string, fn func(storage.TxOps) error) error {
	if err := c.checkOpen(); err != nil {
		return err
	}
	if ns == "" {
		return errors.New("storage: empty namespace")
	}
	if fn == nil {
		return errors.New("storage: nil transaction callback")
	}
	staged := newStagedTx(c, ns)
	if err := fn(staged); err != nil {
		return err
	}
	if len(staged.ops) == 0 {
		return nil
	}
	return c.submitTx(ns, staged.ops)
}

type branchOverlay struct {
	head   string
	exists bool
}

// stagedTx is a single RunTx callback's isolated TxOps implementation. It
// records ordered write operations for one batch POST and keeps an in-memory
// overlay so reads within the same callback see its own writes.
type stagedTx struct {
	c  *Client
	ns string

	ops      []txOp
	objects  map[string]storage.Object
	branches map[string]branchOverlay
	leases   map[string]storage.LeaseRecord
}

var _ storage.TxOps = (*stagedTx)(nil)

func newStagedTx(c *Client, ns string) *stagedTx {
	return &stagedTx{
		c:        c,
		ns:       ns,
		objects:  make(map[string]storage.Object),
		branches: make(map[string]branchOverlay),
		leases:   make(map[string]storage.LeaseRecord),
	}
}

func validateObject(obj storage.Object) error {
	if obj.Hash == "" {
		return errors.New("storage: object hash is empty")
	}
	if obj.Kind == "" {
		return errors.New("storage: object kind is empty")
	}
	return nil
}

func (st *stagedTx) GetObject(hash string) (storage.Object, bool, error) {
	if obj, ok := st.objects[hash]; ok {
		return obj, true, nil
	}
	return st.c.GetObject(st.ns, hash)
}

func (st *stagedTx) PutObject(obj storage.Object) error {
	if err := validateObject(obj); err != nil {
		return err
	}
	if obj.Data == nil {
		obj.Data = []byte{}
	}
	wo := toWireObject(obj)
	st.ops = append(st.ops, txOp{Type: opPut, Object: &wo})
	st.objects[obj.Hash] = obj
	return nil
}

func (st *stagedTx) PutObjectIfAbsent(obj storage.Object) (bool, error) {
	if err := validateObject(obj); err != nil {
		return false, err
	}
	if obj.Data == nil {
		obj.Data = []byte{}
	}
	wo := toWireObject(obj)
	st.ops = append(st.ops, txOp{Type: opPutIfAbsent, Object: &wo})
	if _, ok := st.objects[obj.Hash]; !ok {
		st.objects[obj.Hash] = obj
	}
	// Optimistic: the server executes the real INSERT ... DO NOTHING and the
	// core layer ignores this return value.
	return true, nil
}

func (st *stagedTx) GetBranch(name string) (string, bool, error) {
	if bo, ok := st.branches[name]; ok {
		if !bo.exists {
			return "", false, nil
		}
		return bo.head, true, nil
	}
	return st.c.GetBranch(st.ns, name)
}

func (st *stagedTx) CASBranch(name, oldHead, newHead string) (bool, error) {
	if name == "" || newHead == "" {
		return false, errors.New("storage: branch name and new head must be non-empty")
	}
	st.ops = append(st.ops, txOp{Type: opCASBranch, Name: name, OldHead: oldHead, NewHead: newHead})
	st.branches[name] = branchOverlay{head: newHead, exists: true}
	return true, nil
}

func (st *stagedTx) DeleteBranchCAS(name, expectedHead string) (bool, error) {
	if name == "" || expectedHead == "" {
		return false, errors.New("storage: branch name and expected head must be non-empty")
	}
	st.ops = append(st.ops, txOp{Type: opDeleteBranch, Name: name, ExpectedHead: expectedHead})
	st.branches[name] = branchOverlay{exists: false}
	return true, nil
}

func (st *stagedTx) GetLease(branch string) (storage.LeaseRecord, bool, error) {
	if branch == "" {
		return storage.LeaseRecord{}, false, errors.New("storage: empty lease branch")
	}
	if rec, ok := st.leases[branch]; ok {
		return rec, true, nil
	}
	return st.c.getLease(st.ns, branch)
}

func (st *stagedTx) PutLease(rec storage.LeaseRecord) error {
	if rec.Branch == "" {
		return errors.New("storage: empty lease branch")
	}
	rec.NS = st.ns
	st.ops = append(st.ops, txOp{
		Type:      opPutLease,
		Branch:    rec.Branch,
		Owner:     rec.Owner,
		Epoch:     rec.Epoch,
		ExpiresAt: rec.ExpiresAt,
	})
	st.leases[rec.Branch] = rec
	return nil
}

// CheckLeaseGuard records a deferred lease check for server-side execution
// inside the real storage transaction.
func (st *stagedTx) CheckLeaseGuard(branch, owner string, epoch, nowMs int64) error {
	if owner == "" {
		return fmt.Errorf("%w: empty owner for branch %s", storage.ErrLeaseFenced, branch)
	}
	if branch == "" {
		return errors.New("storage: empty lease branch")
	}
	st.ops = append(st.ops, txOp{
		Type:   opCheckLease,
		Branch: branch,
		Owner:  owner,
		Epoch:  epoch,
		NowMs:  nowMs,
	})
	return nil
}

// GetObject reads one object from the remote backend. A missing object is
// (Object{}, false, nil), never an error, so core clone-namespace fallback and
// missing-object handling work identically to local storage.
func (c *Client) GetObject(ns, hash string) (storage.Object, bool, error) {
	q := url.Values{}
	q.Set("ns", ns)
	q.Set("hash", hash)
	status, data, err := c.doJSON(http.MethodGet, "/v1/storage/object", q, nil)
	if err != nil {
		return storage.Object{}, false, err
	}
	switch status {
	case http.StatusOK:
		var wo wireObject
		if err := json.Unmarshal(data, &wo); err != nil {
			return storage.Object{}, false, fmt.Errorf("remote: decode object: %w", err)
		}
		if wo.Hash == "" {
			return storage.Object{}, false, errors.New("remote: object response missing hash")
		}
		return wo.toStorage(), true, nil
	case http.StatusNotFound:
		return storage.Object{}, false, nil
	default:
		return storage.Object{}, false, statusError("get object", status, data)
	}
}

// GetBranch reads a branch head from the remote backend. A missing branch is
// ("", false, nil).
func (c *Client) GetBranch(ns, name string) (string, bool, error) {
	q := url.Values{}
	q.Set("ns", ns)
	q.Set("name", name)
	status, data, err := c.doJSON(http.MethodGet, "/v1/storage/branch", q, nil)
	if err != nil {
		return "", false, err
	}
	switch status {
	case http.StatusOK:
		var resp branchResponse
		if err := json.Unmarshal(data, &resp); err != nil {
			return "", false, fmt.Errorf("remote: decode branch: %w", err)
		}
		return resp.Head, true, nil
	case http.StatusNotFound:
		return "", false, nil
	default:
		return "", false, statusError("get branch", status, data)
	}
}

// ListBranches returns all branch rows in ns ordered by name.
func (c *Client) ListBranches(ns string) ([]storage.BranchRecord, error) {
	q := url.Values{}
	q.Set("ns", ns)
	status, data, err := c.doJSON(http.MethodGet, "/v1/storage/branches", q, nil)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, statusError("list branches", status, data)
	}
	var resp branchesResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("remote: decode branches: %w", err)
	}
	out := make([]storage.BranchRecord, 0, len(resp.Branches))
	for _, b := range resp.Branches {
		out = append(out, storage.BranchRecord{Name: b.Name, Head: b.Head})
	}
	return out, nil
}

// ListWorkspaceMetas returns every workspace metadata record.
func (c *Client) ListWorkspaceMetas() ([]storage.MetaRecord, error) {
	status, data, err := c.doJSON(http.MethodGet, "/v1/storage/metas", nil, nil)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, statusError("list workspace metas", status, data)
	}
	var resp metasResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("remote: decode metas: %w", err)
	}
	out := make([]storage.MetaRecord, 0, len(resp.Metas))
	for _, m := range resp.Metas {
		out = append(out, storage.MetaRecord{NS: m.NS, Data: m.Data})
	}
	return out, nil
}

// DeleteWorkspace removes workspace metadata, branches and leases remotely.
func (c *Client) DeleteWorkspace(ns string) error {
	status, data, err := c.doJSON(http.MethodPost, "/v1/storage/delete-workspace", nil, nsRequest{NS: ns})
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return statusError("delete workspace", status, data)
	}
	return nil
}

// AcquireLease atomically acquires or renews a branch lease on the server.
func (c *Client) AcquireLease(ns, branch, owner string, ttlMs, nowMs int64) (storage.AcquireLeaseResult, error) {
	req := acquireLeaseRequest{NS: ns, Branch: branch, Owner: owner, TTLMs: ttlMs, NowMs: nowMs}
	status, data, err := c.doJSON(http.MethodPost, "/v1/storage/lease/acquire", nil, req)
	if err != nil {
		return storage.AcquireLeaseResult{}, err
	}
	if status != http.StatusOK {
		return storage.AcquireLeaseResult{}, statusError("acquire lease", status, data)
	}
	var resp acquireLeaseResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return storage.AcquireLeaseResult{}, fmt.Errorf("remote: decode acquire lease: %w", err)
	}
	lease := resp.Lease.toStorage()
	if lease.NS == "" {
		lease.NS = ns
	}
	return storage.AcquireLeaseResult{
		Granted:      resp.Granted,
		EpochChanged: resp.EpochChanged,
		Lease:        lease,
	}, nil
}

// ReleaseLease atomically releases a branch lease when owner and epoch match.
func (c *Client) ReleaseLease(ns, branch, owner string, epoch int64) (bool, error) {
	req := releaseLeaseRequest{NS: ns, Branch: branch, Owner: owner, Epoch: epoch}
	status, data, err := c.doJSON(http.MethodPost, "/v1/storage/lease/release", nil, req)
	if err != nil {
		return false, err
	}
	if status != http.StatusOK {
		return false, statusError("release lease", status, data)
	}
	var resp releaseLeaseResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return false, fmt.Errorf("remote: decode release lease: %w", err)
	}
	return resp.Released, nil
}

func (c *Client) getLease(ns, branch string) (storage.LeaseRecord, bool, error) {
	q := url.Values{}
	q.Set("ns", ns)
	q.Set("branch", branch)
	status, data, err := c.doJSON(http.MethodGet, "/v1/storage/lease", q, nil)
	if err != nil {
		return storage.LeaseRecord{}, false, err
	}
	switch status {
	case http.StatusOK:
		var resp leaseResponse
		if err := json.Unmarshal(data, &resp); err != nil {
			return storage.LeaseRecord{}, false, fmt.Errorf("remote: decode lease: %w", err)
		}
		lease := resp.Lease.toStorage()
		if lease.NS == "" {
			lease.NS = ns
		}
		return lease, true, nil
	case http.StatusNotFound:
		return storage.LeaseRecord{}, false, nil
	default:
		return storage.LeaseRecord{}, false, statusError("get lease", status, data)
	}
}
