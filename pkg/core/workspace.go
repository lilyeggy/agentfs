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
	Parent      string `json:"parent"`
	Tree        string `json:"tree"`
	Generation  int64  `json:"generation"`
	MergeParent string `json:"merge_parent,omitempty"`
}

// branchState is the live state of one branch. All branches of a workspace
// are protected by Workspace.mu; roots and entries are immutable snapshots.
type branchState struct {
	name       string
	root       *Tree
	head       string
	generation int64

	// lease cache is this Manager's view of the branch lease; only accessed
	// while holding Workspace.mu.
	leaseOwner     string
	leaseEpoch     int64
	leaseExpiresAt int64
}

// readStats counts bytes returned by object reads for diagnostics/tests.
type readStats struct {
	total atomic.Int64 // all objects (blobs, meta/manifests, trees, commits)
	blob  atomic.Int64 // kind=blob objects only
}

// Manager owns all live workspaces and the underlying object store.
type Manager struct {
	store storage.Backend
	mu    sync.RWMutex
	ws    map[string]*Workspace
	reads readStats

	ownerID       string
	leaseTTL      time.Duration
	leaseBlocking bool
	nowMs         func() int64
	closed        bool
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

// Workspace is one live COW tree per branch. Mutations take mu.Lock, persist
// blobs, trees, commit, (main-only) meta and the branch CAS in a single SQLite
// transaction, then atomically swap that branch's root/head/generation. Reads
// take mu.RLock briefly to snapshot the immutable branch root.
type Workspace struct {
	m         *Manager
	id        string
	objectNS  string // namespace that owns the shared base objects (clone source chain)
	readonly  []string
	createdAt float64

	mu       sync.RWMutex
	branches map[string]*branchState

	// root/head/generation are compatibility mirrors of the main branch.
	root       *Tree
	head       string
	generation int64
}

func (w *Workspace) syncMainAliasLocked() {
	if bs := w.branches[BranchMain]; bs != nil {
		w.root = bs.root
		w.head = bs.head
		w.generation = bs.generation
	}
}

// branchLocked returns the named branch. Caller must hold w.mu.
func (w *Workspace) branchLocked(name string) (*branchState, error) {
	bs, ok := w.branches[name]
	if !ok {
		return nil, errf(404, "branch_not_found", "branch not found: %s", name)
	}
	return bs, nil
}

// NewManager opens the workspace manager and rebuilds every workspace's live
// tree from the branch heads and metadata stored in SQLite.
func NewManager(store storage.Backend, opts ...Option) (*Manager, error) {
	if store == nil {
		return nil, errors.New("core: nil storage")
	}
	if s, ok := store.(*storage.Store); ok && s == nil {
		return nil, errors.New("core: nil storage")
	}
	m := &Manager{
		store:         store,
		ws:            map[string]*Workspace{},
		ownerID:       newOwnerID(),
		leaseTTL:      defaultLeaseTTL,
		leaseBlocking: true,
		nowMs:         func() int64 { return time.Now().UnixMilli() },
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	if m.ownerID == "" {
		m.ownerID = newOwnerID()
	}
	if m.leaseTTL <= 0 {
		m.leaseTTL = defaultLeaseTTL
	}
	if m.nowMs == nil {
		m.nowMs = func() int64 { return time.Now().UnixMilli() }
	}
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
		recs, err := store.ListBranches(id)
		if err != nil {
			return nil, err
		}
		branches := make(map[string]*branchState, len(recs))
		hasMain := false
		for _, rec := range recs {
			snap, err := m.loadBranchSnapshotAtHead(id, objectNS, rec.Name, rec.Head, &meta)
			if err != nil {
				return nil, err
			}
			if rec.Name == BranchMain {
				hasMain = true
			}
			branches[rec.Name] = &branchState{
				name:       rec.Name,
				root:       snap.root,
				head:       snap.head,
				generation: snap.generation,
			}
		}
		if !hasMain {
			return nil, fmt.Errorf("core: workspace %s has metadata but no main branch", id)
		}
		readonly, err := NormalizeReadonly(meta.ReadonlyPrefixes)
		if err != nil {
			return nil, fmt.Errorf("core: workspace %s readonly prefixes: %w", id, err)
		}
		w := &Workspace{
			m:         m,
			id:        id,
			objectNS:  objectNS,
			readonly:  readonly,
			createdAt: meta.CreatedAt,
			branches:  branches,
		}
		w.syncMainAliasLocked()
		m.ws[id] = w
	}
	return m, nil
}

type branchSnapshot struct {
	root       *Tree
	head       string
	generation int64
	treeHash   string
}

// loadBranchSnapshot reloads a branch's latest head/root/generation from
// storage. Main's generation is aligned with wsMeta using the same rule as
// NewManager. It is used when a writer takes over a branch lease with a new
// epoch so stale in-memory state cannot overwrite another node's commits.
func (m *Manager) loadBranchSnapshot(id, objectNS, name string, meta *wsMeta) (branchSnapshot, error) {
	head, ok, err := m.store.GetBranch(id, name)
	if err != nil {
		return branchSnapshot{}, err
	}
	if !ok {
		return branchSnapshot{}, errf(404, "branch_not_found", "branch not found: %s", name)
	}
	return m.loadBranchSnapshotAtHead(id, objectNS, name, head, meta)
}

func (m *Manager) loadBranchSnapshotAtHead(id, objectNS, name, head string, meta *wsMeta) (branchSnapshot, error) {
	getObj := func(hash string) (string, []byte, bool, error) {
		obj, ok, err := m.getObjectFor(id, objectNS, hash)
		if err != nil || !ok {
			return "", nil, ok, err
		}
		return obj.Kind, obj.Data, true, nil
	}
	kind, cdata, ok, err := getObj(head)
	if err != nil {
		return branchSnapshot{}, err
	}
	if !ok || kind != storage.KindCommit {
		return branchSnapshot{}, fmt.Errorf("core: workspace %s branch %s head commit %s missing or wrong kind", id, name, head)
	}
	var co commitObj
	if err := json.Unmarshal(cdata, &co); err != nil {
		return branchSnapshot{}, fmt.Errorf("core: decode commit %s: %w", head, err)
	}
	root, err := loadTree(co.Tree, getObj)
	if err != nil {
		return branchSnapshot{}, fmt.Errorf("core: load tree for %s branch %s: %w", id, name, err)
	}
	gen := co.Generation
	if name == BranchMain {
		if meta == nil {
			obj, ok, err := m.store.GetObject(id, storage.MetaHash)
			if err != nil {
				return branchSnapshot{}, err
			}
			if !ok || obj.Kind != storage.KindMeta {
				return branchSnapshot{}, errInternal("workspace %s metadata missing", id)
			}
			var mmeta wsMeta
			if err := json.Unmarshal(obj.Data, &mmeta); err != nil {
				return branchSnapshot{}, fmt.Errorf("core: decode metadata for %s: %w", id, err)
			}
			meta = &mmeta
		}
		gen = meta.Generation
		if gen < 1 {
			gen = 1
		}
	}
	return branchSnapshot{root: root, head: head, generation: gen, treeHash: co.Tree}, nil
}

// Close releases all branch leases still held by this Manager and then closes
// the underlying store. It is idempotent: repeated calls return nil.
func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	type heldLease struct {
		ns     string
		branch string
		owner  string
		epoch  int64
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	var held []heldLease
	for id, w := range m.ws {
		w.mu.Lock()
		for _, bs := range w.branches {
			if bs.leaseOwner == m.ownerID && bs.leaseEpoch > 0 {
				held = append(held, heldLease{ns: id, branch: bs.name, owner: bs.leaseOwner, epoch: bs.leaseEpoch})
				bs.leaseOwner = ""
				bs.leaseEpoch = 0
				bs.leaseExpiresAt = 0
			}
		}
		w.mu.Unlock()
	}
	store := m.store
	m.mu.Unlock()
	if store == nil {
		return nil
	}
	var releaseErr error
	for _, h := range held {
		err := store.RunTx(h.ns, func(tx storage.TxOps) error {
			_, err := storage.ReleaseLease(tx, h.branch, h.owner, h.epoch)
			return err
		})
		if err != nil && releaseErr == nil {
			releaseErr = err
		}
	}
	closeErr := store.Close()
	if releaseErr != nil {
		return releaseErr
	}
	return closeErr
}

// Store exposes the underlying storage for tests and diagnostics. It returns
// nil when the Manager was constructed with a non-*storage.Store Backend
// wrapper; production code must use the Backend interface instead.
func (m *Manager) Store() *storage.Store {
	s, _ := m.store.(*storage.Store)
	return s
}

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
	gen := int64(1)
	if bs := w.branches[BranchMain]; bs != nil {
		gen = bs.generation
	}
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

	err = m.store.RunTx(id, func(tx storage.TxOps) error {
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
		m:         m,
		id:        id,
		objectNS:  id,
		readonly:  readonly,
		createdAt: createdAt,
		branches: map[string]*branchState{
			BranchMain: {name: BranchMain, root: root, head: commitHash, generation: 1},
		},
	}
	w.syncMainAliasLocked()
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
	srcMain := src.branches[BranchMain]
	if srcMain == nil {
		src.mu.RUnlock()
		return WorkspaceInfo{}, errf(404, "branch_not_found", "branch not found: %s", BranchMain)
	}
	root := srcMain.root
	head := srcMain.head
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

	err := m.store.RunTx(newID, func(tx storage.TxOps) error {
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
		m:         m,
		id:        newID,
		objectNS:  objectNS,
		readonly:  readonly,
		createdAt: createdAt,
		branches: map[string]*branchState{
			BranchMain: {name: BranchMain, root: root, head: commitHash, generation: 1},
		},
	}
	w.syncMainAliasLocked()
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
func putTreeObjects(tx storage.TxOps, oldRoot, newRoot *Tree) error {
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

// commitLocked is the compatibility entry point used by existing callers/tests
// to commit to the main branch. Caller must hold w.mu for writing.
func (w *Workspace) commitLocked(newRoot *Tree, pending []pendingObject) error {
	bs := w.branches[BranchMain]
	if bs == nil {
		return errf(404, "branch_not_found", "branch not found: %s", BranchMain)
	}
	ticket, err := w.m.ensureLeaseLockedNoWait(w, bs)
	if err != nil {
		return err
	}
	return w.commitBranchLocked(bs, ticket, newRoot, pending, "")
}

// commitBranchLocked persists newRoot and its pending blobs/manifests, the
// commit object, main-only workspace metadata and the branch CAS in one
// transaction, then atomically publishes the new root and bumps generation.
// Caller must hold w.mu for writing and bs must still be the live branch.
func (w *Workspace) commitBranchLocked(bs *branchState, ticket leaseTicket, newRoot *Tree, pending []pendingObject, mergeParent string) error {
	err := w.commitBranchRawLocked(bs, ticket, newRoot, pending, mergeParent)
	if err != nil {
		if errors.Is(err, errBranchCAS) {
			return errInternal("branch head changed concurrently for workspace %s", w.id)
		}
		return err
	}
	return nil
}

// commitBranchRawLocked is commitBranchLocked without translating a CAS
// mismatch, so MergeBranch can report branch_head_moved instead.
func (w *Workspace) commitBranchRawLocked(bs *branchState, ticket leaseTicket, newRoot *Tree, pending []pendingObject, mergeParent string) error {
	if bs == nil || w.branches[bs.name] != bs {
		name := ""
		if bs != nil {
			name = bs.name
		}
		return errf(404, "branch_not_found", "branch not found: %s", name)
	}
	newGen := bs.generation + 1
	_, treeHash := newRoot.encode()
	commitData, _ := json.Marshal(commitObj{Parent: bs.head, Tree: treeHash, Generation: newGen, MergeParent: mergeParent})
	commitHash := hashDomain("commit", commitData)
	var metaData []byte
	if bs.name == BranchMain {
		meta := wsMeta{
			ID:               w.id,
			ObjectNS:         w.objectNS,
			ReadonlyPrefixes: w.readonly,
			CreatedAt:        w.createdAt,
			Generation:       newGen,
			TreeHash:         treeHash,
			Head:             commitHash,
			ParentCommit:     bs.head,
		}
		metaData, _ = json.Marshal(meta)
	}

	err := w.m.store.RunTx(w.id, func(tx storage.TxOps) error {
		if err := storage.CheckLease(tx, bs.name, ticket.owner, ticket.epoch, w.m.nowMs()); err != nil {
			return err
		}
		for _, p := range pending {
			if _, err := tx.PutObjectIfAbsent(storage.Object{Hash: p.hash, Kind: p.kind, Data: p.data}); err != nil {
				return err
			}
		}
		if err := putTreeObjects(tx, bs.root, newRoot); err != nil {
			return err
		}
		if _, err := tx.PutObjectIfAbsent(storage.Object{Hash: commitHash, Kind: storage.KindCommit, Data: commitData}); err != nil {
			return err
		}
		if bs.name == BranchMain {
			if err := tx.PutObject(storage.Object{Hash: storage.MetaHash, Kind: storage.KindMeta, Data: metaData}); err != nil {
				return err
			}
		}
		ok, err := tx.CASBranch(bs.name, bs.head, commitHash)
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
			return errLeaseFenced(bs.name)
		}
		return err
	}
	bs.root = newRoot
	bs.head = commitHash
	bs.generation = newGen
	if bs.name == BranchMain {
		w.syncMainAliasLocked()
	}
	return nil
}
