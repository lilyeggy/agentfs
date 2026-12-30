package core

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"

	"agentfs/pkg/storage"
)

const (
	defaultLeaseTTL   = 2 * time.Second
	maxLeaseWait      = 10 * time.Second
	leasePollInterval = 50 * time.Millisecond
)

// Option configures a Manager.
type Option func(*Manager)

// WithOwnerID sets the writer identity used for automatic branch leases.
func WithOwnerID(id string) Option { return func(m *Manager) { m.ownerID = id } }

// WithLeaseTTL sets the branch lease duration. Non-positive values keep the
// default 2s TTL.
func WithLeaseTTL(ttl time.Duration) Option { return func(m *Manager) { m.leaseTTL = ttl } }

// WithLeaseBlocking controls whether writes wait (bounded) for another
// owner's unexpired lease (true, default) or immediately return 409 lease_held.
func WithLeaseBlocking(blocking bool) Option {
	return func(m *Manager) { m.leaseBlocking = blocking }
}

// WithClock injects the millisecond clock used for lease timestamps and
// fencing checks. It is intended for deterministic tests.
func WithClock(now func() int64) Option { return func(m *Manager) { m.nowMs = now } }

func newOwnerID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("owner-%d", time.Now().UnixNano())
}

type leaseTicket struct {
	owner string
	epoch int64
}

// LeaseInfo is the public branch lease record.
type LeaseInfo struct {
	Branch    string `json:"branch"`
	Owner     string `json:"owner"`
	Epoch     int64  `json:"epoch"`
	ExpiresAt int64  `json:"expires_at"`
}

func errLeaseHeld(rec storage.LeaseRecord) error {
	return errf(409, "lease_held", "branch %s is leased by %s until %d", rec.Branch, rec.Owner, rec.ExpiresAt)
}

func errLeaseFenced(branch string) error {
	return errf(409, "lease_fenced", "branch %s lease is no longer held by this writer", branch)
}

func (m *Manager) leaseRenewMarginMs() int64 {
	ms := m.leaseTTL.Milliseconds()
	margin := ms / 3
	if margin < 0 {
		margin = 0
	}
	return margin
}

func (m *Manager) hasFreshLeaseLocked(bs *branchState, nowMs int64) bool {
	return bs.leaseOwner == m.ownerID && bs.leaseEpoch > 0 &&
		nowMs+m.leaseRenewMarginMs() < bs.leaseExpiresAt
}

func (m *Manager) freshLeaseTicketLocked(bs *branchState) (leaseTicket, bool) {
	if !m.hasFreshLeaseLocked(bs, m.nowMs()) {
		return leaseTicket{}, false
	}
	return leaseTicket{owner: bs.leaseOwner, epoch: bs.leaseEpoch}, true
}

func (w *Workspace) clearLeaseCacheLocked(bs *branchState) {
	bs.leaseOwner = ""
	bs.leaseEpoch = 0
	bs.leaseExpiresAt = 0
}

// applyLeaseLocked records a granted lease in bs. A new epoch means this
// writer may have been stale (it just took over after expiry or from another
// owner), so the branch snapshot is reloaded from storage before any new
// mutation is computed. Caller must hold w.mu for writing.
func (m *Manager) applyLeaseLocked(w *Workspace, bs *branchState, res storage.AcquireLeaseResult) error {
	if res.EpochChanged {
		snap, err := m.loadBranchSnapshot(w.id, w.objectNS, bs.name, nil)
		if err != nil {
			w.clearLeaseCacheLocked(bs)
			// Best-effort release so a later retry gets a new epoch and retries
			// the snapshot reload instead of renewing an unsynced lease.
			owner, epoch := res.Lease.Owner, res.Lease.Epoch
			_ = m.store.RunTx(w.id, func(tx storage.TxOps) error {
				_, releaseErr := storage.ReleaseLease(tx, bs.name, owner, epoch)
				return releaseErr
			})
			return err
		}
		bs.root = snap.root
		bs.head = snap.head
		bs.generation = snap.generation
		if bs.name == BranchMain {
			w.syncMainAliasLocked()
		}
	}
	bs.leaseOwner = res.Lease.Owner
	bs.leaseEpoch = res.Lease.Epoch
	bs.leaseExpiresAt = res.Lease.ExpiresAt
	return nil
}

func (m *Manager) acquireLeaseOnce(ns, branch string) (storage.AcquireLeaseResult, error) {
	ttlMs := m.leaseTTL.Milliseconds()
	if ttlMs <= 0 {
		ttlMs = 1
	}
	var res storage.AcquireLeaseResult
	err := m.store.RunTx(ns, func(tx storage.TxOps) error {
		var err error
		res, err = storage.AcquireLease(tx, branch, m.ownerID, ttlMs, m.nowMs())
		return err
	})
	return res, err
}

// acquireBranchLeaseWithWait acquires/renews this Manager's lease for branch.
// Any blocking wait sleeps outside Workspace.mu and re-checks that the
// workspace and branch still exist before each retry.
func (m *Manager) acquireBranchLeaseWithWait(w *Workspace, branch string) (storage.AcquireLeaseResult, error) {
	deadline := time.Now().Add(maxLeaseWait)
	for {
		if _, err := m.lookupWorkspace(w.id); err != nil {
			return storage.AcquireLeaseResult{}, err
		}
		w.mu.RLock()
		_, err := w.branchLocked(branch)
		w.mu.RUnlock()
		if err != nil {
			return storage.AcquireLeaseResult{}, err
		}
		res, err := m.acquireLeaseOnce(w.id, branch)
		if err != nil {
			return storage.AcquireLeaseResult{}, err
		}
		if res.Granted {
			return res, nil
		}
		if !m.leaseBlocking {
			return storage.AcquireLeaseResult{}, errLeaseHeld(res.Lease)
		}
		if !time.Now().Before(deadline) {
			return storage.AcquireLeaseResult{}, errLeaseHeld(res.Lease)
		}
		wait := leasePollInterval
		remainMs := res.Lease.ExpiresAt - m.nowMs()
		if remainMs <= 0 {
			wait = 5 * time.Millisecond
		} else if remainMs < int64(wait/time.Millisecond) {
			wait = time.Duration(remainMs)*time.Millisecond + time.Millisecond
		}
		if rem := time.Until(deadline); wait > rem {
			wait = rem
		}
		if wait > 0 {
			time.Sleep(wait)
		}
	}
}

// lockBranchForWrite ensures this Manager holds a fresh lease for branch and
// returns the live branch state and lease ticket with Workspace.mu held for
// writing. If a lease has to be acquired (including a blocking wait), w.mu is
// released while waiting and reacquired after the lease is granted.
func (m *Manager) lockBranchForWrite(w *Workspace, name string) (*branchState, leaseTicket, error) {
	for {
		w.mu.Lock()
		bs, err := w.branchLocked(name)
		if err != nil {
			w.mu.Unlock()
			return nil, leaseTicket{}, err
		}
		if m.hasFreshLeaseLocked(bs, m.nowMs()) {
			return bs, leaseTicket{owner: bs.leaseOwner, epoch: bs.leaseEpoch}, nil
		}
		w.mu.Unlock()

		res, err := m.acquireBranchLeaseWithWait(w, name)
		if err != nil {
			return nil, leaseTicket{}, err
		}
		if _, err := m.lookupWorkspace(w.id); err != nil {
			return nil, leaseTicket{}, err
		}
		w.mu.Lock()
		bs, err = w.branchLocked(name)
		if err != nil {
			w.mu.Unlock()
			return nil, leaseTicket{}, err
		}
		if err := m.applyLeaseLocked(w, bs, res); err != nil {
			w.mu.Unlock()
			return nil, leaseTicket{}, err
		}
		return bs, leaseTicket{owner: bs.leaseOwner, epoch: bs.leaseEpoch}, nil
	}
}

// ensureLeaseLockedNoWait is used by the commitLocked compatibility entry
// point, whose caller already holds w.mu and cannot release it while waiting.
func (m *Manager) ensureLeaseLockedNoWait(w *Workspace, bs *branchState) (leaseTicket, error) {
	if m.hasFreshLeaseLocked(bs, m.nowMs()) {
		return leaseTicket{owner: bs.leaseOwner, epoch: bs.leaseEpoch}, nil
	}
	res, err := m.acquireLeaseOnce(w.id, bs.name)
	if err != nil {
		return leaseTicket{}, err
	}
	if !res.Granted {
		return leaseTicket{}, errLeaseHeld(res.Lease)
	}
	if err := m.applyLeaseLocked(w, bs, res); err != nil {
		return leaseTicket{}, err
	}
	return leaseTicket{owner: bs.leaseOwner, epoch: bs.leaseEpoch}, nil
}

// ensureBranchLeaseRefreshed ensures the branch lease is held and, on a new
// epoch, refreshes the in-memory branch state from storage. It releases w.mu
// before returning; callers that need to recompute under the lock loop.
func (m *Manager) ensureBranchLeaseRefreshed(w *Workspace, branch string) error {
	_, _, err := m.lockBranchForWrite(w, branch)
	if err != nil {
		return err
	}
	w.mu.Unlock()
	return nil
}

// AcquireBranchLease explicitly acquires or renews a branch lease. It is
// non-blocking and returns 409 lease_held when another owner holds an
// unexpired lease. A non-positive ttl uses the Manager default TTL.
//
// If owner equals this Manager's ownerID, the internal automatic lease cache is
// updated so subsequent writes reuse the lease; leases granted to any other
// owner are intentionally not cached and will not be auto-released by Close.
func (m *Manager) AcquireBranchLease(id, branch, owner string, ttl time.Duration) (LeaseInfo, error) {
	w, err := m.lookupWorkspace(id)
	if err != nil {
		return LeaseInfo{}, err
	}
	if branch == "" {
		branch = BranchMain
	}
	if !ValidBranchName(branch) {
		return LeaseInfo{}, errInvalidBranchName(branch)
	}
	if owner == "" {
		return LeaseInfo{}, errBadRequest("lease owner is required")
	}
	w.mu.RLock()
	_, ok := w.branches[branch]
	w.mu.RUnlock()
	if !ok {
		return LeaseInfo{}, errf(404, "branch_not_found", "branch not found: %s", branch)
	}
	if ttl <= 0 {
		ttl = m.leaseTTL
	}
	ttlMs := ttl.Milliseconds()
	if ttlMs <= 0 {
		ttlMs = 1
	}
	var res storage.AcquireLeaseResult
	err = m.store.RunTx(id, func(tx storage.TxOps) error {
		var err error
		res, err = storage.AcquireLease(tx, branch, owner, ttlMs, m.nowMs())
		return err
	})
	if err != nil {
		return LeaseInfo{}, err
	}
	if !res.Granted {
		return LeaseInfo{}, errLeaseHeld(res.Lease)
	}
	if owner == m.ownerID {
		w.mu.Lock()
		if bs, exists := w.branches[branch]; exists {
			if err := m.applyLeaseLocked(w, bs, res); err != nil {
				w.mu.Unlock()
				return LeaseInfo{}, err
			}
		}
		w.mu.Unlock()
	}
	return LeaseInfo{
		Branch:    branch,
		Owner:     res.Lease.Owner,
		Epoch:     res.Lease.Epoch,
		ExpiresAt: res.Lease.ExpiresAt,
	}, nil
}

// ReleaseBranchLease releases a lease only when owner and epoch match the
// current row. A mismatch returns 409 lease_fenced; the epoch is preserved.
func (m *Manager) ReleaseBranchLease(id, branch, owner string, epoch int64) error {
	w, err := m.lookupWorkspace(id)
	if err != nil {
		return err
	}
	if branch == "" {
		branch = BranchMain
	}
	if !ValidBranchName(branch) {
		return errInvalidBranchName(branch)
	}
	w.mu.RLock()
	_, ok := w.branches[branch]
	w.mu.RUnlock()
	if !ok {
		return errf(404, "branch_not_found", "branch not found: %s", branch)
	}
	var released bool
	err = m.store.RunTx(id, func(tx storage.TxOps) error {
		var err error
		released, err = storage.ReleaseLease(tx, branch, owner, epoch)
		return err
	})
	if err != nil {
		return err
	}
	if !released {
		return errLeaseFenced(branch)
	}
	w.mu.Lock()
	if bs, exists := w.branches[branch]; exists && bs.leaseOwner == owner && bs.leaseEpoch == epoch {
		w.clearLeaseCacheLocked(bs)
	}
	w.mu.Unlock()
	return nil
}
