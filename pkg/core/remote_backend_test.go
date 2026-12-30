package core

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"agentfs/pkg/storage"
	"agentfs/pkg/storage/remote"
)

func newCoreRemoteServer(t *testing.T) (*storage.Store, *httptest.Server, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "remote-core.db")
	st, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	srv := httptest.NewServer(remote.NewHandler(st))
	t.Cleanup(func() {
		srv.Close()
		_ = st.Close()
	})
	return st, srv, dbPath
}

func newCoreRemoteManager(t *testing.T, baseURL string, opts ...Option) *Manager {
	t.Helper()
	client := remote.New(baseURL)
	m, err := NewManager(client, opts...)
	if err != nil {
		_ = client.Close()
		t.Fatalf("NewManager(remote): %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

func remoteBranchByName(t *testing.T, m *Manager, id, name string) BranchInfo {
	t.Helper()
	list, err := m.ListBranches(id)
	if err != nil {
		t.Fatalf("ListBranches(%s): %v", id, err)
	}
	for _, b := range list {
		if b.Name == name {
			return b
		}
	}
	t.Fatalf("branch %s not found in %+v", name, list)
	return BranchInfo{}
}

func remoteServerLease(t *testing.T, st *storage.Store, ns, branch string) (storage.LeaseRecord, bool) {
	t.Helper()
	var (
		rec storage.LeaseRecord
		ok  bool
	)
	if err := st.RunTx(ns, func(tx storage.TxOps) error {
		var err error
		rec, ok, err = tx.GetLease(branch)
		return err
	}); err != nil {
		t.Fatalf("read server lease %s/%s: %v", ns, branch, err)
	}
	return rec, ok
}

func TestRemoteStorageFullCoreFlow(t *testing.T) {
	st, srv, _ := newCoreRemoteServer(t)
	m := newCoreRemoteManager(t, srv.URL, WithOwnerID("node-full"), WithLeaseBlocking(false), WithLeaseTTL(30*time.Second))
	if m.Store() != nil {
		t.Fatal("Store() must be nil for a remote Backend")
	}

	if _, err := m.CreateWorkspace("w", []string{"/.agent"}); err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	_, err := m.CreateWorkspace("w", nil)
	wantErr(t, err, 409, "workspace_exists")
	if _, err := m.Write("w", "small.txt", []byte("small-remote"), WriteOptions{}); err != nil {
		t.Fatalf("Write small: %v", err)
	}
	data, _, err := m.Read("w", "small.txt")
	if err != nil || string(data) != "small-remote" {
		t.Fatalf("Read small = %q err=%v", data, err)
	}

	big := deterministicData(42, 400*1024)
	if _, err := m.Write("w", "dir/big.bin", big, WriteOptions{}); err != nil {
		t.Fatalf("Write big: %v", err)
	}
	part, meta, err := m.ReadRange("w", "dir/big.bin", 1000, 5000)
	if err != nil {
		t.Fatalf("ReadRange: %v", err)
	}
	if meta.Size != int64(len(big)) || !bytes.Equal(part, big[1000:6000]) {
		t.Fatalf("ReadRange mismatch size=%d len=%d", meta.Size, len(part))
	}

	if _, err := m.ForkBranch("w", "agent/x", BranchMain); err != nil {
		t.Fatalf("ForkBranch agent/x: %v", err)
	}
	_, err = m.ForkBranch("w", "agent/x", BranchMain)
	wantErr(t, err, 409, "branch_exists")
	brX, err := m.Branch("w", "agent/x")
	if err != nil {
		t.Fatalf("Branch agent/x: %v", err)
	}
	if _, err := brX.Write("branch-only.txt", []byte("from-branch"), WriteOptions{}); err != nil {
		t.Fatalf("branch write: %v", err)
	}
	if _, err := m.Write("w", "main-only.txt", []byte("from-main"), WriteOptions{}); err != nil {
		t.Fatalf("main write: %v", err)
	}
	mergeRes, err := m.MergeBranch("w", "agent/x", BranchMain, "")
	if err != nil {
		t.Fatalf("MergeBranch clean: %v", err)
	}
	if !mergeRes.Merged || mergeRes.FastForward {
		t.Fatalf("clean merge result = %+v", mergeRes)
	}
	for path, want := range map[string]string{
		"branch-only.txt": "from-branch",
		"main-only.txt":   "from-main",
		"small.txt":       "small-remote",
	} {
		got, _, err := m.Read("w", path)
		if err != nil || string(got) != want {
			t.Fatalf("after merge read %s = %q err=%v, want %q", path, got, err, want)
		}
	}

	if _, err := m.ForkBranch("w", "agent/conflict", BranchMain); err != nil {
		t.Fatalf("ForkBranch conflict: %v", err)
	}
	if _, err := m.Write("w", "conflict.txt", []byte("ours"), WriteOptions{}); err != nil {
		t.Fatalf("main conflict write: %v", err)
	}
	brC, err := m.Branch("w", "agent/conflict")
	if err != nil {
		t.Fatalf("Branch conflict: %v", err)
	}
	if _, err := brC.Write("conflict.txt", []byte("theirs"), WriteOptions{}); err != nil {
		t.Fatalf("branch conflict write: %v", err)
	}
	_, err = m.MergeBranch("w", "agent/conflict", BranchMain, "")
	wantErr(t, err, 409, "merge_conflict")
	if got, _, err := m.Read("w", "conflict.txt"); err != nil || string(got) != "ours" {
		t.Fatalf("main conflict.txt after conflict = %q err=%v", got, err)
	}
	if got, _, err := brC.Read("conflict.txt"); err != nil || string(got) != "theirs" {
		t.Fatalf("branch conflict.txt = %q err=%v", got, err)
	}

	if _, _, err := m.PutState("w", map[string]any{"phase": "one", "n": 1}, "", ""); err != nil {
		t.Fatalf("PutState: %v", err)
	}
	if _, _, err := m.PatchState("w", map[string]any{"n": 2}, "", ""); err != nil {
		t.Fatalf("PatchState: %v", err)
	}
	state, _, err := m.GetState("w")
	if err != nil || !bytes.Contains(state, []byte(`"phase":"one"`)) || !bytes.Contains(state, []byte(`"n":2`)) {
		t.Fatalf("GetState = %s err=%v", state, err)
	}

	// Delete both non-main branches using expected heads and check listing.
	for _, name := range []string{"agent/x", "agent/conflict"} {
		info := remoteBranchByName(t, m, "w", name)
		err := m.DeleteBranch("w", name, "stale-head")
		wantErr(t, err, 409, "branch_head_moved")
		if _, err := m.Branch("w", name); err != nil {
			t.Fatalf("branch %s disappeared after failed delete: %v", name, err)
		}
		if err := m.DeleteBranch("w", name, info.Head); err != nil {
			t.Fatalf("DeleteBranch(%s): %v", name, err)
		}
	}
	branches, err := m.ListBranches("w")
	if err != nil {
		t.Fatalf("ListBranches: %v", err)
	}
	if len(branches) != 1 || branches[0].Name != BranchMain {
		t.Fatalf("branches after delete = %+v", branches)
	}

	// Confirm the objects really live in the server-side SQLite database.
	head, ok, err := st.GetBranch("w", BranchMain)
	if err != nil || !ok || head == "" {
		t.Fatalf("server GetBranch main = %q ok=%v err=%v", head, ok, err)
	}
	commitObj, ok, err := st.GetObject("w", head)
	if err != nil || !ok || commitObj.Kind != storage.KindCommit {
		t.Fatalf("server head commit = %+v ok=%v err=%v", commitObj, ok, err)
	}
	metaObj, ok, err := st.GetObject("w", storage.MetaHash)
	if err != nil || !ok || metaObj.Kind != storage.KindMeta {
		t.Fatalf("server meta = %+v ok=%v err=%v", metaObj, ok, err)
	}
	serverBranches, err := st.ListBranches("w")
	if err != nil || len(serverBranches) != 1 || serverBranches[0].Name != BranchMain {
		t.Fatalf("server ListBranches = %+v err=%v", serverBranches, err)
	}
}

func TestRemoteStorageCloneNamespaceFallback(t *testing.T) {
	st, srv, _ := newCoreRemoteServer(t)
	m := newCoreRemoteManager(t, srv.URL, WithOwnerID("node-clone"), WithLeaseBlocking(false), WithLeaseTTL(30*time.Second))
	if _, err := m.CreateWorkspace("src", nil); err != nil {
		t.Fatalf("CreateWorkspace src: %v", err)
	}
	content := []byte("only-in-src-object-namespace")
	if _, err := m.Write("src", "src-only.txt", content, WriteOptions{}); err != nil {
		t.Fatalf("Write src: %v", err)
	}
	if _, err := m.CloneWorkspace("src", "dst"); err != nil {
		t.Fatalf("CloneWorkspace: %v", err)
	}
	// Small files are stored as one blob keyed by SHA-256(content). The clone
	// writes no copy into dst's namespace, so the remote 404 -> ok=false
	// fallback is what makes this read succeed.
	sum := sha256.Sum256(content)
	blobHash := hex.EncodeToString(sum[:])
	if _, ok, err := st.GetObject("dst", blobHash); err != nil || ok {
		t.Fatalf("blob unexpectedly present in dst namespace: ok=%v err=%v", ok, err)
	}
	if _, ok, err := st.GetObject("src", blobHash); err != nil || !ok {
		t.Fatalf("blob missing from src namespace: ok=%v err=%v", ok, err)
	}
	got, _, err := m.Read("dst", "src-only.txt")
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("Read dst fallback = %q err=%v", got, err)
	}
}

func TestRemoteStorageDualNodeLeaseAndFencing(t *testing.T) {
	st, srv, _ := newCoreRemoteServer(t)
	m1 := newCoreRemoteManager(t, srv.URL, WithOwnerID("node-a"), WithLeaseBlocking(false), WithLeaseTTL(30*time.Second))
	if _, err := m1.CreateWorkspace("w", nil); err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	m2 := newCoreRemoteManager(t, srv.URL, WithOwnerID("node-b"), WithLeaseBlocking(false), WithLeaseTTL(30*time.Second))
	if m1.Store() != nil || m2.Store() != nil {
		t.Fatal("Store() must be nil for remote managers")
	}

	if _, err := m1.Write("w", "a.txt", []byte("from-a"), WriteOptions{}); err != nil {
		t.Fatalf("m1 write: %v", err)
	}
	headBefore, ok, err := st.GetBranch("w", BranchMain)
	if err != nil || !ok {
		t.Fatalf("server GetBranch before: ok=%v err=%v", ok, err)
	}
	_, err = m2.Write("w", "b.txt", []byte("from-b"), WriteOptions{})
	wantErr(t, err, 409, "lease_held")
	headAfterDenied, ok, err := st.GetBranch("w", BranchMain)
	if err != nil || !ok || headAfterDenied != headBefore {
		t.Fatalf("main head changed after lease_held: before=%s after=%s ok=%v err=%v", headBefore, headAfterDenied, ok, err)
	}
	if _, _, err := m2.Read("w", "b.txt"); err == nil {
		t.Fatal("denied m2 write should not be visible")
	}

	// Explicitly release node-a's auto-acquired lease, then node-b takes over
	// with epoch+1 and must reload the server snapshot before writing.
	info, err := m1.AcquireBranchLease("w", BranchMain, "node-a", 30*time.Second)
	if err != nil {
		t.Fatalf("AcquireBranchLease node-a: %v", err)
	}
	if err := m1.ReleaseBranchLease("w", BranchMain, "node-a", info.Epoch); err != nil {
		t.Fatalf("ReleaseBranchLease node-a: %v", err)
	}
	if _, err := m2.Write("w", "b.txt", []byte("from-b"), WriteOptions{}); err != nil {
		t.Fatalf("m2 takeover write: %v", err)
	}
	headAfter, ok, err := st.GetBranch("w", BranchMain)
	if err != nil || !ok || headAfter == headBefore {
		t.Fatalf("main head after takeover = %s (before=%s) ok=%v err=%v", headAfter, headBefore, ok, err)
	}
	// m2's cache was loaded before m1's write; only the EpochChanged snapshot
	// reload can make a.txt visible to m2's read.
	if got, _, err := m2.Read("w", "a.txt"); err != nil || string(got) != "from-a" {
		t.Fatalf("m2 Read a.txt after takeover = %q err=%v", got, err)
	}
	if got, _, err := m2.Read("w", "b.txt"); err != nil || string(got) != "from-b" {
		t.Fatalf("m2 Read b.txt after takeover = %q err=%v", got, err)
	}
	if got, _, err := m2.Read("w", "a.txt"); err != nil || string(got) != "from-a" {
		t.Fatalf("m2 Read a.txt = %q err=%v", got, err)
	}
	lease, found := remoteServerLease(t, st, "w", BranchMain)
	if !found || lease.Owner != "node-b" || lease.Epoch != info.Epoch+1 {
		t.Fatalf("server lease after takeover = %+v found=%v, want owner node-b epoch %d", lease, found, info.Epoch+1)
	}
}

func TestRemoteStorageStatelessRestart(t *testing.T) {
	t.Run("graceful close and restart", func(t *testing.T) {
		st, srv, _ := newCoreRemoteServer(t)
		m1 := newCoreRemoteManager(t, srv.URL, WithOwnerID("grace-a"), WithLeaseBlocking(false), WithLeaseTTL(30*time.Second))
		if _, err := m1.CreateWorkspace("w", nil); err != nil {
			t.Fatalf("CreateWorkspace: %v", err)
		}
		if _, err := m1.Write("w", "file.txt", []byte("persisted-grace"), WriteOptions{}); err != nil {
			t.Fatalf("Write: %v", err)
		}
		if _, err := m1.ForkBranch("w", "agent/g", BranchMain); err != nil {
			t.Fatalf("ForkBranch: %v", err)
		}
		br, err := m1.Branch("w", "agent/g")
		if err != nil {
			t.Fatalf("Branch: %v", err)
		}
		if _, err := br.Write("branch.txt", []byte("branch-grace"), WriteOptions{}); err != nil {
			t.Fatalf("branch Write: %v", err)
		}
		if _, _, err := m1.PutState("w", map[string]any{"phase": "grace", "n": 7}, "", ""); err != nil {
			t.Fatalf("PutState: %v", err)
		}
		if err := m1.Close(); err != nil {
			t.Fatalf("m1.Close: %v", err)
		}
		// Graceful Close releases all leases it held.
		if lease, found := remoteServerLease(t, st, "w", BranchMain); found && lease.Owner != "" {
			t.Fatalf("lease still held after graceful Close: %+v", lease)
		}
		if lease, found := remoteServerLease(t, st, "w", "agent/g"); found && lease.Owner != "" {
			t.Fatalf("branch lease still held after graceful Close: %+v", lease)
		}

		m2 := newCoreRemoteManager(t, srv.URL, WithOwnerID("grace-b"), WithLeaseBlocking(false), WithLeaseTTL(30*time.Second))
		list := m2.ListWorkspaces()
		if len(list) != 1 || list[0].ID != "w" {
			t.Fatalf("ListWorkspaces after restart = %+v", list)
		}
		if got, _, err := m2.Read("w", "file.txt"); err != nil || string(got) != "persisted-grace" {
			t.Fatalf("Read main after restart = %q err=%v", got, err)
		}
		br2, err := m2.Branch("w", "agent/g")
		if err != nil {
			t.Fatalf("Branch agent/g after restart: %v", err)
		}
		if got, _, err := br2.Read("branch.txt"); err != nil || string(got) != "branch-grace" {
			t.Fatalf("Read branch after restart = %q err=%v", got, err)
		}
		state, _, err := m2.GetState("w")
		if err != nil || !bytes.Contains(state, []byte(`"phase":"grace"`)) || !bytes.Contains(state, []byte(`"n":7`)) {
			t.Fatalf("GetState after restart = %s err=%v", state, err)
		}
	})

	t.Run("crash leaves lease until expiry then new node takes over", func(t *testing.T) {
		st, srv, _ := newCoreRemoteServer(t)
		ttl := 800 * time.Millisecond
		c1 := remote.New(srv.URL)
		m1, err := NewManager(c1, WithOwnerID("crash-a"), WithLeaseBlocking(false), WithLeaseTTL(ttl))
		if err != nil {
			_ = c1.Close()
			t.Fatalf("NewManager m1: %v", err)
		}
		if _, err := m1.CreateWorkspace("w", nil); err != nil {
			t.Fatalf("CreateWorkspace: %v", err)
		}
		// Open m2 before m1 writes so m2's in-memory snapshot is stale and the
		// epoch-takeover reload is required to preserve m1's data.
		m2 := newCoreRemoteManager(t, srv.URL, WithOwnerID("crash-b"), WithLeaseTTL(ttl))

		if _, err := m1.Write("w", "before.txt", []byte("survived-crash"), WriteOptions{}); err != nil {
			t.Fatalf("m1 Write before: %v", err)
		}
		if _, err := m1.Write("w", "second.txt", []byte("second-file"), WriteOptions{}); err != nil {
			t.Fatalf("m1 Write second: %v", err)
		}
		if _, _, err := m1.PutState("w", map[string]any{"phase": "crash", "n": 9}, "", ""); err != nil {
			t.Fatalf("m1 PutState: %v", err)
		}

		// Simulate a crashed compute process: close only the HTTP transport
		// (dropping idle connections) without calling Manager.Close, so no
		// ReleaseLease RPC is sent.
		if err := c1.Close(); err != nil {
			t.Fatalf("c1.Close: %v", err)
		}
		leaseBefore, found := remoteServerLease(t, st, "w", BranchMain)
		if !found || leaseBefore.Owner != "crash-a" || leaseBefore.Epoch != 1 || leaseBefore.ExpiresAt == 0 {
			t.Fatalf("lease after simulated crash = %+v found=%v", leaseBefore, found)
		}

		if _, err := m2.Write("w", "after.txt", []byte("from-new-node"), WriteOptions{}); err != nil {
			t.Fatalf("m2 takeover Write: %v", err)
		}
		leaseAfter, found := remoteServerLease(t, st, "w", BranchMain)
		if !found || leaseAfter.Owner != "crash-b" || leaseAfter.Epoch != leaseBefore.Epoch+1 {
			t.Fatalf("lease after takeover = %+v found=%v", leaseAfter, found)
		}
		for path, want := range map[string]string{
			"before.txt": "survived-crash",
			"second.txt": "second-file",
			"after.txt":  "from-new-node",
		} {
			got, _, err := m2.Read("w", path)
			if err != nil || string(got) != want {
				t.Fatalf("m2 Read %s = %q err=%v, want %q", path, got, err, want)
			}
		}
		state, _, err := m2.GetState("w")
		if err != nil || !bytes.Contains(state, []byte(`"phase":"crash"`)) || !bytes.Contains(state, []byte(`"n":9`)) {
			t.Fatalf("m2 GetState = %s err=%v", state, err)
		}
		// m1's committed objects are really in the server SQLite DB.
		head, ok, err := st.GetBranch("w", BranchMain)
		if err != nil || !ok {
			t.Fatalf("server GetBranch: ok=%v err=%v", ok, err)
		}
		if obj, ok, err := st.GetObject("w", head); err != nil || !ok || obj.Kind != storage.KindCommit {
			t.Fatalf("server head commit = %+v ok=%v err=%v", obj, ok, err)
		}
	})
}
