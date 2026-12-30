package core

import (
	"encoding/json"
	"errors"
	"sort"

	"agentfs/pkg/storage"
)

// BranchInfo is the public record returned for one branch.
type BranchInfo struct {
	Name       string `json:"name"`
	Head       string `json:"head"`
	Generation int64  `json:"generation"`
	TreeHash   string `json:"tree_hash"`
}

// Branch is a live view of one branch inside a workspace. The branch is
// resolved under the workspace lock on every call, so deleting a branch makes
// existing handles return branch_not_found. A Branch exposes the same file and
// state operations as Manager without the workspace id.
type Branch struct {
	w    *Workspace
	name string
}

// Branch returns a handle for name (empty defaults to "main"). Missing
// branches return 404 branch_not_found; invalid names return 400
// invalid_branch_name.
func (m *Manager) Branch(id, name string) (*Branch, error) {
	w, err := m.lookupWorkspace(id)
	if err != nil {
		return nil, err
	}
	if name == "" {
		name = BranchMain
	}
	if !ValidBranchName(name) {
		return nil, errInvalidBranchName(name)
	}
	w.mu.RLock()
	_, ok := w.branches[name]
	w.mu.RUnlock()
	if !ok {
		return nil, errf(404, "branch_not_found", "branch not found: %s", name)
	}
	return &Branch{w: w, name: name}, nil
}

// loadCommit reads and decodes a commit object using clone-namespace fallback.
func (w *Workspace) loadCommit(hash string) (commitObj, error) {
	obj, ok, err := w.getObject(hash)
	if err != nil {
		return commitObj{}, err
	}
	if !ok || obj.Kind != storage.KindCommit {
		return commitObj{}, errInternal("commit %s missing or wrong kind", hash)
	}
	var co commitObj
	if err := json.Unmarshal(obj.Data, &co); err != nil {
		return commitObj{}, errInternal("decode commit %s: %v", hash, err)
	}
	return co, nil
}

// ForkBranch creates name pointing at the same head commit as from. from
// defaults to "main" and may be another branch name or a commit hash. The
// operation is O(1): no tree, blob or commit objects are written; only one
// branch row is inserted with a create-only CAS.
func (m *Manager) ForkBranch(id, name, from string) (BranchInfo, error) {
	w, err := m.lookupWorkspace(id)
	if err != nil {
		return BranchInfo{}, err
	}
	if !ValidBranchName(name) {
		return BranchInfo{}, errInvalidBranchName(name)
	}
	if from == "" {
		from = BranchMain
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, exists := w.branches[name]; exists {
		return BranchInfo{}, errf(409, "branch_exists", "branch already exists: %s", name)
	}

	var (
		srcRoot *Tree
		srcHead string
		co      commitObj
	)
	if bs, ok := w.branches[from]; ok {
		srcHead = bs.head
		srcRoot = bs.root
		co, err = w.loadCommit(srcHead)
		if err != nil {
			return BranchInfo{}, err
		}
	} else {
		obj, ok, err := w.getObject(from)
		if err != nil {
			return BranchInfo{}, err
		}
		if !ok {
			return BranchInfo{}, errf(404, "branch_not_found", "branch or commit not found: %s", from)
		}
		if obj.Kind != storage.KindCommit {
			return BranchInfo{}, errf(400, "invalid_commit", "object %s is not a commit", from)
		}
		if err := json.Unmarshal(obj.Data, &co); err != nil {
			return BranchInfo{}, errf(400, "invalid_commit", "decode commit %s: %v", from, err)
		}
		getObj := func(hash string) (string, []byte, bool, error) {
			o, ok, err := w.getObject(hash)
			if err != nil || !ok {
				return "", nil, ok, err
			}
			return o.Kind, o.Data, true, nil
		}
		root, err := loadTree(co.Tree, getObj)
		if err != nil {
			return BranchInfo{}, errInternal("load tree for commit %s: %v", from, err)
		}
		srcHead = from
		srcRoot = root
	}

	err = w.m.store.RunTx(w.id, func(tx storage.TxOps) error {
		ok, err := tx.CASBranch(name, "", srcHead)
		if err != nil {
			return err
		}
		if !ok {
			return errBranchCAS
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, errBranchCAS) {
			return BranchInfo{}, errf(409, "branch_exists", "branch already exists: %s", name)
		}
		return BranchInfo{}, err
	}
	w.branches[name] = &branchState{
		name:       name,
		root:       srcRoot,
		head:       srcHead,
		generation: co.Generation,
	}
	return BranchInfo{
		Name:       name,
		Head:       srcHead,
		Generation: co.Generation,
		TreeHash:   co.Tree,
	}, nil
}

// ListBranches returns every branch of a workspace sorted by name.
func (m *Manager) ListBranches(id string) ([]BranchInfo, error) {
	w, err := m.lookupWorkspace(id)
	if err != nil {
		return nil, err
	}
	w.mu.RLock()
	type snapshot struct {
		name       string
		head       string
		generation int64
		root       *Tree
	}
	snaps := make([]snapshot, 0, len(w.branches))
	for _, bs := range w.branches {
		snaps = append(snaps, snapshot{
			name:       bs.name,
			head:       bs.head,
			generation: bs.generation,
			root:       bs.root,
		})
	}
	w.mu.RUnlock()
	out := make([]BranchInfo, 0, len(snaps))
	for _, s := range snaps {
		out = append(out, BranchInfo{
			Name:       s.name,
			Head:       s.head,
			Generation: s.generation,
			TreeHash:   s.root.Hash(),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// DeleteBranch removes a branch row after a head CAS. Deleting main is
// forbidden; objects stay in the content-addressed store (no GC by design).
// expectedHead, when non-empty, must equal the current branch head.
func (m *Manager) DeleteBranch(id, name, expectedHead string) error {
	w, err := m.lookupWorkspace(id)
	if err != nil {
		return err
	}
	if !ValidBranchName(name) {
		return errInvalidBranchName(name)
	}
	if name == BranchMain {
		return errf(409, "branch_delete_forbidden", "the main branch cannot be deleted")
	}
	bs, ticket, err := w.m.lockBranchForWrite(w, name)
	if err != nil {
		return err
	}
	defer w.mu.Unlock()
	if expectedHead != "" && expectedHead != bs.head {
		return errf(409, "branch_head_moved", "branch %s head is %s, expected %s", name, bs.head, expectedHead)
	}
	err = w.m.store.RunTx(w.id, func(tx storage.TxOps) error {
		if err := storage.CheckLease(tx, name, ticket.owner, ticket.epoch, w.m.nowMs()); err != nil {
			return err
		}
		ok, err := tx.DeleteBranchCAS(name, bs.head)
		if err != nil {
			return err
		}
		if !ok {
			return errBranchCAS
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, storage.ErrLeaseFenced) {
			w.clearLeaseCacheLocked(bs)
			return errLeaseFenced(name)
		}
		if errors.Is(err, errBranchCAS) {
			return errf(409, "branch_head_moved", "branch %s head changed concurrently", name)
		}
		return err
	}
	delete(w.branches, name)
	return nil
}
