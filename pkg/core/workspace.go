package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"agentfs/pkg/storage"
)

const (
	// BranchMain is the branch name whose head tracks the workspace root.
	BranchMain = "main"
	// StatePath is the agent state document inside every workspace.
	StatePath = ".agent/state.json"
)

var errBranchCAS = errors.New("core: branch CAS failed")

// WorkspaceInfo is the public workspace record returned by the HTTP API.
type WorkspaceInfo struct {
	ID         string  `json:"id"`
	Generation int64   `json:"generation"`
	CreatedAt  float64 `json:"created_at"`
}

type wsMeta struct {
	ID               string   `json:"id"`
	ObjectNS         string   `json:"object_ns"`
	ReadonlyPrefixes []string `json:"readonly_prefixes"`
	CreatedAt        float64  `json:"created_at"`
	Generation       int64    `json:"generation"`
	TreeHash         string   `json:"tree_hash"`
	Head             string   `json:"head"`
	ParentCommit     string   `json:"parent_commit,omitempty"`
}

type commitObj struct {
	Parent     string `json:"parent"`
	Tree       string `json:"tree"`
	Generation int64  `json:"generation"`
}

// readStats counts bytes returned by object reads for diagnostics/tests.
type readStats struct {
	total atomic.Int64 // all objects (blobs, meta/manifests, trees, commits)
	blob  atomic.Int64 // kind=blob objects only
}

// Manager owns all live workspaces and the underlying object store.
type Manager struct {
	store *storage.Store
	mu    sync.RWMutex
	ws    map[string]*Workspace
	reads readStats
}

// ObjectReadBytes returns the total object bytes fetched through this manager
// since the last ResetReadStats.
func (m *Manager) ObjectReadBytes() int64 { return m.reads.total.Load() }

// BlobReadBytes returns the kind=blob bytes fetched through this manager since
// the last ResetReadStats.
func (m *Manager) BlobReadBytes() int64 { return m.reads.blob.Load() }

// ResetReadStats zeroes the internal object read counters.
func (m *Manager) ResetReadStats() {
	m.reads.total.Store(0)
	m.reads.blob.Store(0)
}

// Workspace is one live COW tree. Mutations take mu.Lock, persist blobs,
// trees, commit, meta and the branch CAS in a single SQLite transaction, then
// atomically swap root/head/generation. Reads take mu.RLock.
type Workspace struct {
	m         *Manager
	id        string
	objectNS  string // namespace that owns the shared base objects (clone source chain)
	readonly  []string
	createdAt float64

	mu         sync.RWMutex
	root       *Tree
	generation int64
	head       string
}

// NewManager opens the workspace manager and rebuilds every workspace's live
// tree from the branch heads and metadata stored in SQLite.
func NewManager(store *storage.Store) (*Manager, error) {
	if store == nil {
		return nil, errors.New("core: nil storage")
	}
	m := &Manager{store: store, ws: map[string]*Workspace{}}
	metas, err := store.ListWorkspaceMetas()
	if err != nil {
		return nil, err
	}
	for _, rec := range metas {
		id := rec.NS
		var meta wsMeta
		if err := json.Unmarshal(rec.Data, &meta); err != nil {
			return nil, fmt.Errorf("core: decode metadata for %s: %w", id, err)
		}
		objectNS := meta.ObjectNS
		if objectNS == "" {
			objectNS = id
		}
		head, ok, err := store.GetBranch(id, BranchMain)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("core: workspace %s has metadata but no main branch", id)
		}
		getObj := func(hash string) (string, []byte, bool, error) {
			obj, ok, err := m.getObjectFor(id, objectNS, hash)
			if err != nil || !ok {
				return "", nil, ok, err
			}
			return obj.Kind, obj.Data, true, nil
		}
		kind, cdata, ok, err := getObj(head)
		if err != nil {
			return nil, err
		}
		if !ok || kind != storage.KindCommit {
			return nil, fmt.Errorf("core: workspace %s head commit %s missing or wrong kind", id, head)
		}
		var co commitObj
		if err := json.Unmarshal(cdata, &co); err != nil {
			return nil, fmt.Errorf("core: decode commit %s: %w", head, err)
		}
		root, err := loadTree(co.Tree, getObj)
		if err != nil {
			return nil, fmt.Errorf("core: load tree for %s: %w", id, err)
		}
		readonly, err := NormalizeReadonly(meta.ReadonlyPrefixes)
		if err != nil {
			return nil, fmt.Errorf("core: workspace %s readonly prefixes: %w", id, err)
		}
		gen := meta.Generation
		if gen < 1 {
			gen = 1
		}
		m.ws[id] = &Workspace{
			m:          m,
			id:         id,
			objectNS:   objectNS,
			readonly:   readonly,
			createdAt:  meta.CreatedAt,
			root:       root,
			generation: gen,
			head:       head,
		}
	}
	return m, nil
}

// Close closes the underlying SQLite store.
func (m *Manager) Close() error {
	if m == nil || m.store == nil {
		return nil
	}
	return m.store.Close()
}

// Store exposes the underlying storage for tests and diagnostics.
func (m *Manager) Store() *storage.Store { return m.store }

func (m *Manager) getObjectFor(ns, objectNS, hash string) (storage.Object, bool, error) {
	obj, ok, err := m.store.GetObject(ns, hash)
	if err != nil || ok {
		if ok {
			m.reads.total.Add(int64(len(obj.Data)))
			if obj.Kind == storage.KindBlob {
				m.reads.blob.Add(int64(len(obj.Data)))
			}
		}
		return obj, ok, err
	}
	if objectNS != "" && objectNS != ns {
		obj, ok, err = m.store.GetObject(objectNS, hash)
		if err == nil && ok {
			m.reads.total.Add(int64(len(obj.Data)))
			if obj.Kind == storage.KindBlob {
				m.reads.blob.Add(int64(len(obj.Data)))
			}
		}
		return obj, ok, err
	}
	return storage.Object{}, false, nil
}

func (w *Workspace) getObject(hash string) (storage.Object, bool, error) {
	return w.m.getObjectFor(w.id, w.objectNS, hash)
}

func (m *Manager) lookupWorkspace(id string) (*Workspace, error) {
	if !ValidWorkspaceID(id) {
		return nil, errf(400, "invalid_workspace_id", "invalid workspace id: %s", id)
	}
	m.mu.RLock()
	w, ok := m.ws[id]
	m.mu.RUnlock()
	if !ok {
		return nil, errf(404, "workspace_not_found", "workspace not found: %s", id)
	}
	return w, nil
}

func (w *Workspace) info() WorkspaceInfo {
	w.mu.RLock()
	gen := w.generation
	w.mu.RUnlock()
	return WorkspaceInfo{ID: w.id, Generation: gen, CreatedAt: w.createdAt}
}

// CreateWorkspace creates a new empty workspace and persists its initial
// root tree, commit, metadata and main branch atomically.
func (m *Manager) CreateWorkspace(id string, readonlyPrefixes []string) (WorkspaceInfo, error) {
	if !ValidWorkspaceID(id) {
		return WorkspaceInfo{}, errf(400, "invalid_workspace_id", "invalid workspace id: %s", id)
	}
	readonly, err := NormalizeReadonly(readonlyPrefixes)
	if err != nil {
		return WorkspaceInfo{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.ws[id]; ok {
		return WorkspaceInfo{}, errf(409, "workspace_exists", "workspace already exists: %s", id)
	}

	now := time.Now()
	createdAt := float64(now.UnixNano()) / 1e9
	root := newTree()
	treeData, treeHash := root.encode()
	commitData, _ := json.Marshal(commitObj{Parent: "", Tree: treeHash, Generation: 1})
	commitHash := hashDomain("commit", commitData)
	meta := wsMeta{
		ID:               id,
		ObjectNS:         id,
		ReadonlyPrefixes: readonly,
		CreatedAt:        createdAt,
		Generation:       1,
		TreeHash:         treeHash,
		Head:             commitHash,
	}
	metaData, _ := json.Marshal(meta)

	err = m.store.WithTx(id, func(tx *storage.Tx) error {
		if _, err := tx.PutObjectIfAbsent(storage.Object{Hash: treeHash, Kind: storage.KindTree, Data: treeData}); err != nil {
			return err
		}
		if _, err := tx.PutObjectIfAbsent(storage.Object{Hash: commitHash, Kind: storage.KindCommit, Data: commitData}); err != nil {
			return err
		}
		if err := tx.PutObject(storage.Object{Hash: storage.MetaHash, Kind: storage.KindMeta, Data: metaData}); err != nil {
			return err
		}
		ok, err := tx.CASBranch(BranchMain, "", commitHash)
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
			return WorkspaceInfo{}, errf(409, "workspace_exists", "workspace already exists: %s", id)
		}
		return WorkspaceInfo{}, err
	}
	w := &Workspace{
		m:          m,
		id:         id,
		objectNS:   id,
		readonly:   readonly,
		createdAt:  createdAt,
		root:       root,
		generation: 1,
		head:       commitHash,
	}
	m.ws[id] = w
	return WorkspaceInfo{ID: id, Generation: 1, CreatedAt: createdAt}, nil
}

// ListWorkspaces returns all workspaces sorted by id.
func (m *Manager) ListWorkspaces() []WorkspaceInfo {
	m.mu.RLock()
	ws := make([]*Workspace, 0, len(m.ws))
	for _, w := range m.ws {
		ws = append(ws, w)
	}
	m.mu.RUnlock()
	out := make([]WorkspaceInfo, 0, len(ws))
	for _, w := range ws {
		out = append(out, w.info())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// GetWorkspace returns one workspace record.
func (m *Manager) GetWorkspace(id string) (WorkspaceInfo, error) {
	w, err := m.lookupWorkspace(id)
	if err != nil {
		return WorkspaceInfo{}, err
	}
	return w.info(), nil
}

// DeleteWorkspace removes a workspace's metadata and branch rows. Objects are
// retained (no GC by design), so existing clones keep working.
func (m *Manager) DeleteWorkspace(id string) error {
	if !ValidWorkspaceID(id) {
		return errf(400, "invalid_workspace_id", "invalid workspace id: %s", id)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	w, ok := m.ws[id]
	if !ok {
		return errf(404, "workspace_not_found", "workspace not found: %s", id)
	}
	// Serialize with in-flight commits for this workspace so a delete cannot
	// remove the branch row between a commit's object writes and its CAS.
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := m.store.DeleteWorkspace(id); err != nil {
		return err
	}
	delete(m.ws, id)
	return nil
}

// CloneWorkspace creates newID as an O(1) copy-on-write clone of srcID. The
// new workspace shares the source's immutable root tree pointer and object
// namespace; only a tiny commit + metadata record are written.
func (m *Manager) CloneWorkspace(srcID, newID string) (WorkspaceInfo, error) {
	if !ValidWorkspaceID(srcID) {
		return WorkspaceInfo{}, errf(400, "invalid_workspace_id", "invalid workspace id: %s", srcID)
	}
	if !ValidWorkspaceID(newID) {
		return WorkspaceInfo{}, errf(400, "invalid_workspace_id", "invalid workspace id: %s", newID)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	src, ok := m.ws[srcID]
	if !ok {
		return WorkspaceInfo{}, errf(404, "workspace_not_found", "workspace not found: %s", srcID)
	}
	if _, ok := m.ws[newID]; ok {
		return WorkspaceInfo{}, errf(409, "workspace_exists", "workspace already exists: %s", newID)
	}

	src.mu.RLock()
	root := src.root
	head := src.head
	objectNS := src.objectNS
	readonly := append([]string(nil), src.readonly...)
	rootHash := root.Hash()
	src.mu.RUnlock()

	now := time.Now()
	createdAt := float64(now.UnixNano()) / 1e9
	commitData, _ := json.Marshal(commitObj{Parent: head, Tree: rootHash, Generation: 1})
	commitHash := hashDomain("commit", commitData)
	meta := wsMeta{
		ID:               newID,
		ObjectNS:         objectNS,
		ReadonlyPrefixes: readonly,
		CreatedAt:        createdAt,
		Generation:       1,
		TreeHash:         rootHash,
		Head:             commitHash,
		ParentCommit:     head,
	}
	metaData, _ := json.Marshal(meta)

	err := m.store.WithTx(newID, func(tx *storage.Tx) error {
		if _, err := tx.PutObjectIfAbsent(storage.Object{Hash: commitHash, Kind: storage.KindCommit, Data: commitData}); err != nil {
			return err
		}
		if err := tx.PutObject(storage.Object{Hash: storage.MetaHash, Kind: storage.KindMeta, Data: metaData}); err != nil {
			return err
		}
		ok, err := tx.CASBranch(BranchMain, "", commitHash)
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
			return WorkspaceInfo{}, errf(409, "workspace_exists", "workspace already exists: %s", newID)
		}
		return WorkspaceInfo{}, err
	}
	w := &Workspace{
		m:          m,
		id:         newID,
		objectNS:   objectNS,
		readonly:   readonly,
		createdAt:  createdAt,
		root:       root,
		generation: 1,
		head:       commitHash,
	}
	m.ws[newID] = w
	return WorkspaceInfo{ID: newID, Generation: 1, CreatedAt: createdAt}, nil
}

// pendingObject is a new blob or manifest to insert in the same transaction
// as the new tree, commit and branch CAS.
type pendingObject struct {
	hash string
	kind string
	data []byte
}

// putTreeObjects writes newRoot's directory tree objects using PutObjectIfAbsent.
// oldRoot is the previous root (may be nil); unchanged subtrees (same effective
// child tree hash) are skipped so a single-file edit only writes the tree
// objects along the modified path instead of the whole tree.
func putTreeObjects(tx *storage.Tx, oldRoot, newRoot *Tree) error {
	data, hash := newRoot.encode()
	if _, err := tx.PutObjectIfAbsent(storage.Object{Hash: hash, Kind: storage.KindTree, Data: data}); err != nil {
		return err
	}
	for _, name := range newRoot.sortedNames() {
		e := newRoot.entries[name]
		if e.Type != TypeDir {
			continue
		}
		newChild := e.Dir
		if newChild == nil {
			newChild = newTree()
		}
		var oldChild *Tree
		if oldRoot != nil {
			if oe, ok := oldRoot.entries[name]; ok && oe.Type == TypeDir {
				oldChild = oe.Dir
				if oldChild == nil {
					oldChild = newTree()
				}
			}
		}
		newHash := newChild.Hash()
		oldHash := ""
		if oldChild != nil {
			oldHash = oldChild.Hash()
		}
		if oldHash == newHash {
			continue
		}
		if err := putTreeObjects(tx, oldChild, newChild); err != nil {
			return err
		}
	}
	return nil
}

// commitLocked persists newRoot and its pending blobs/manifests, the commit
// object, the updated workspace metadata and the branch CAS in one
// transaction, then atomically publishes the new root and bumps generation.
// Caller must hold w.mu for writing.
func (w *Workspace) commitLocked(newRoot *Tree, pending []pendingObject) error {
	newGen := w.generation + 1
	_, treeHash := newRoot.encode()
	commitData, _ := json.Marshal(commitObj{Parent: w.head, Tree: treeHash, Generation: newGen})
	commitHash := hashDomain("commit", commitData)
	meta := wsMeta{
		ID:               w.id,
		ObjectNS:         w.objectNS,
		ReadonlyPrefixes: w.readonly,
		CreatedAt:        w.createdAt,
		Generation:       newGen,
		TreeHash:         treeHash,
		Head:             commitHash,
		ParentCommit:     w.head,
	}
	metaData, _ := json.Marshal(meta)

	err := w.m.store.WithTx(w.id, func(tx *storage.Tx) error {
		for _, p := range pending {
			if _, err := tx.PutObjectIfAbsent(storage.Object{Hash: p.hash, Kind: p.kind, Data: p.data}); err != nil {
				return err
			}
		}
		if err := putTreeObjects(tx, w.root, newRoot); err != nil {
			return err
		}
		if _, err := tx.PutObjectIfAbsent(storage.Object{Hash: commitHash, Kind: storage.KindCommit, Data: commitData}); err != nil {
			return err
		}
		if err := tx.PutObject(storage.Object{Hash: storage.MetaHash, Kind: storage.KindMeta, Data: metaData}); err != nil {
			return err
		}
		ok, err := tx.CASBranch(BranchMain, w.head, commitHash)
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
			return errInternal("branch head changed concurrently for workspace %s", w.id)
		}
		return err
	}
	w.root = newRoot
	w.head = commitHash
	w.generation = newGen
	return nil
}
