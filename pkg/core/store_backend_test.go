package core

import (
	"bytes"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"agentfs/pkg/storage"
)

type wrappedBackend struct {
	storage.Backend
	runTxCalls  atomic.Int64
	getObjCalls atomic.Int64
}

func (b *wrappedBackend) RunTx(ns string, fn func(storage.TxOps) error) error {
	b.runTxCalls.Add(1)
	return b.Backend.RunTx(ns, fn)
}

func (b *wrappedBackend) GetObject(ns, hash string) (storage.Object, bool, error) {
	b.getObjCalls.Add(1)
	return b.Backend.GetObject(ns, hash)
}

func TestCorePersistsOnlyThroughBackendInterface(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "backend.db")
	st, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	wb := &wrappedBackend{Backend: st}
	m, err := NewManager(wb, WithLeaseBlocking(false), WithLeaseTTL(30*time.Second))
	if err != nil {
		_ = st.Close()
		t.Fatalf("NewManager(wrapped): %v", err)
	}
	defer m.Close()
	if m.Store() != nil {
		t.Fatalf("Store() should be nil for a non-*storage.Store wrapper")
	}

	if _, err := m.CreateWorkspace("w1", nil); err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	small := []byte("small-through-backend")
	if _, err := m.Write("w1", "small.txt", small, WriteOptions{}); err != nil {
		t.Fatalf("Write small: %v", err)
	}
	big := bytes.Repeat([]byte("0123456789abcdef"), 20*1024) // 320KiB > SmallFileThreshold
	if _, err := m.Write("w1", "big.bin", big, WriteOptions{}); err != nil {
		t.Fatalf("Write big: %v", err)
	}
	part, meta, err := m.ReadRange("w1", "big.bin", 123, 777)
	if err != nil {
		t.Fatalf("ReadRange: %v", err)
	}
	if meta.Size != int64(len(big)) || !bytes.Equal(part, big[123:900]) {
		t.Fatalf("ReadRange mismatch size=%d got=%d", meta.Size, len(part))
	}
	if _, err := m.ForkBranch("w1", "b1", BranchMain); err != nil {
		t.Fatalf("ForkBranch: %v", err)
	}
	br, err := m.Branch("w1", "b1")
	if err != nil {
		t.Fatalf("Branch: %v", err)
	}
	if _, err := br.Write("branch.txt", []byte("branch"), WriteOptions{}); err != nil {
		t.Fatalf("branch Write: %v", err)
	}
	mergeRes, err := m.MergeBranch("w1", "b1", BranchMain, "")
	if err != nil || !mergeRes.Merged {
		t.Fatalf("MergeBranch: res=%+v err=%v", mergeRes, err)
	}
	if _, _, err := m.PutState("w1", map[string]any{"n": 1}, "", ""); err != nil {
		t.Fatalf("PutState: %v", err)
	}
	if _, _, err := m.PatchState("w1", map[string]any{"extra": true}, "", ""); err != nil {
		t.Fatalf("PatchState: %v", err)
	}
	state, _, err := m.GetState("w1")
	if err != nil || !bytes.Contains(state, []byte(`"extra":true`)) {
		t.Fatalf("GetState = %s err=%v", state, err)
	}
	merged, _, err := m.Read("w1", "branch.txt")
	if err != nil || string(merged) != "branch" {
		t.Fatalf("merged branch.txt = %q err=%v", merged, err)
	}

	if wb.runTxCalls.Load() == 0 {
		t.Fatal("wrapped Backend.RunTx was never called; core bypassed the Backend interface")
	}
	if wb.getObjCalls.Load() == 0 {
		t.Fatal("wrapped Backend.GetObject was never called; core bypassed the Backend interface")
	}
}
