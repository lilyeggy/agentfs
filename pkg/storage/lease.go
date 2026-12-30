package storage

import (
	"errors"
	"fmt"
)

// LeaseRecord is one branch lease row. ExpiresAt is a Unix millisecond
// timestamp; 0 means the lease is released/free. Epoch is monotonic per
// (namespace, branch) and is never reused, even after release.
type LeaseRecord struct {
	NS        string
	Branch    string
	Owner     string
	Epoch     int64
	ExpiresAt int64
}

// ErrLeaseFenced is returned when a writer no longer holds the current,
// unexpired lease for a branch (wrong owner, stale epoch, released or expired).
var ErrLeaseFenced = errors.New("storage: lease fenced")

// ErrBranchCAS is the shared sentinel for a failed branch compare-and-swap
// (create/update/delete). Local transactions return it directly when core
// detects !ok; remote backends map the server's branch_cas_failed response to
// this same sentinel so core's existing errors.Is checks work unchanged.
var ErrBranchCAS = errors.New("storage: branch CAS failed")

// leaseGuardTx is an optional TxOps extension for remote staged transactions.
// When present, CheckLease records a deferred check_lease operation instead of
// reading the lease row over the network; the server re-executes the real
// CheckLease inside its local transaction for atomic fencing.
type leaseGuardTx interface {
	CheckLeaseGuard(branch, owner string, epoch, nowMs int64) error
}

// AcquireLeaseResult describes the outcome of AcquireLease.
type AcquireLeaseResult struct {
	Granted      bool
	EpochChanged bool
	Lease        LeaseRecord
}

// AcquireLease attempts to grant or renew the lease for branch inside tx.
// Lease rows are never deleted: releasing keeps the row with owner="" and
// expires_at=0 so the epoch keeps increasing across release/reacquire cycles.
//
// Rules:
//   - no row: grant epoch=1, owner=newOwner, expiresAt=nowMs+ttlMs;
//   - same owner and still unexpired: renew expiresAt without changing epoch;
//   - free (owner=="" or expiresAt<=nowMs): grant with epoch+1;
//   - held by another unexpired owner: do not modify, Granted=false.
func AcquireLease(tx TxOps, branch, newOwner string, ttlMs, nowMs int64) (AcquireLeaseResult, error) {
	if tx == nil {
		return AcquireLeaseResult{}, errors.New("storage: nil transaction")
	}
	if branch == "" || newOwner == "" {
		return AcquireLeaseResult{}, errors.New("storage: lease branch and owner must be non-empty")
	}
	if ttlMs <= 0 {
		return AcquireLeaseResult{}, errors.New("storage: lease ttl must be positive")
	}
	rec, ok, err := tx.GetLease(branch)
	if err != nil {
		return AcquireLeaseResult{}, err
	}
	if !ok {
		rec = LeaseRecord{Branch: branch, Owner: newOwner, Epoch: 1, ExpiresAt: nowMs + ttlMs}
		if err := tx.PutLease(rec); err != nil {
			return AcquireLeaseResult{}, err
		}
		stored, found, err := tx.GetLease(branch)
		if err != nil {
			return AcquireLeaseResult{}, err
		}
		if !found {
			return AcquireLeaseResult{}, errors.New("storage: lease row missing after insert")
		}
		return AcquireLeaseResult{Granted: true, EpochChanged: true, Lease: stored}, nil
	}

	unexpired := rec.ExpiresAt > nowMs
	if rec.Owner == newOwner && unexpired {
		rec.ExpiresAt = nowMs + ttlMs
		if err := tx.PutLease(rec); err != nil {
			return AcquireLeaseResult{}, err
		}
		stored, found, err := tx.GetLease(branch)
		if err != nil {
			return AcquireLeaseResult{}, err
		}
		if !found {
			return AcquireLeaseResult{}, errors.New("storage: lease row missing after renew")
		}
		return AcquireLeaseResult{Granted: true, EpochChanged: false, Lease: stored}, nil
	}
	if rec.Owner == "" || !unexpired {
		rec.Owner = newOwner
		rec.Epoch++
		rec.ExpiresAt = nowMs + ttlMs
		if err := tx.PutLease(rec); err != nil {
			return AcquireLeaseResult{}, err
		}
		stored, found, err := tx.GetLease(branch)
		if err != nil {
			return AcquireLeaseResult{}, err
		}
		if !found {
			return AcquireLeaseResult{}, errors.New("storage: lease row missing after grant")
		}
		return AcquireLeaseResult{Granted: true, EpochChanged: true, Lease: stored}, nil
	}
	return AcquireLeaseResult{Granted: false, EpochChanged: false, Lease: rec}, nil
}

// CheckLease verifies that the current lease row for branch is still owned by
// owner, has the expected epoch, and has not expired at nowMs. Any mismatch
// returns ErrLeaseFenced (wrapped for diagnostics).
func CheckLease(tx TxOps, branch, owner string, epoch, nowMs int64) error {
	if tx == nil {
		return errors.New("storage: nil transaction")
	}
	if g, ok := tx.(leaseGuardTx); ok {
		return g.CheckLeaseGuard(branch, owner, epoch, nowMs)
	}
	if owner == "" {
		return fmt.Errorf("%w: empty owner for branch %s", ErrLeaseFenced, branch)
	}
	rec, ok, err := tx.GetLease(branch)
	if err != nil {
		return err
	}
	if !ok || rec.Owner == "" || rec.Owner != owner || rec.Epoch != epoch || rec.ExpiresAt <= nowMs {
		return fmt.Errorf("%w: branch %s owner=%q epoch=%d expires_at=%d", ErrLeaseFenced, branch, rec.Owner, rec.Epoch, rec.ExpiresAt)
	}
	return nil
}

// ReleaseLease clears the lease only when owner and epoch match the current
// row. The row and its epoch are retained (owner="", expires_at=0). It returns
// true when the row was released.
func ReleaseLease(tx TxOps, branch, owner string, epoch int64) (bool, error) {
	if tx == nil {
		return false, errors.New("storage: nil transaction")
	}
	if branch == "" || owner == "" {
		return false, nil
	}
	rec, ok, err := tx.GetLease(branch)
	if err != nil {
		return false, err
	}
	if !ok || rec.Owner != owner || rec.Epoch != epoch {
		return false, nil
	}
	rec.Owner = ""
	rec.ExpiresAt = 0
	if err := tx.PutLease(rec); err != nil {
		return false, err
	}
	return true, nil
}
