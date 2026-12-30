package storage

import (
	"bytes"
	"errors"
	"path/filepath"
	"sync"
	"testing"
)

func openTestStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, path
}

func TestOpenPragmasAndSchema(t *testing.T) {
	s, _ := openTestStore(t)
	var mode string
	if err := s.db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal_mode=%q err=%v", mode, err)
	}
	var syncMode int
	if err := s.db.QueryRow("PRAGMA synchronous").Scan(&syncMode); err != nil || syncMode != 2 {
		t.Fatalf("synchronous=%d err=%v", syncMode, err)
	}
	for _, table := range []string{"objects", "branches"} {
		var name string
		err := s.db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&name)
		if err != nil || name != table {
			t.Fatalf("table %s missing: %v", table, err)
		}
	}
}

func TestObjectAndBranchCASAndReopen(t *testing.T) {
	s, path := openTestStore(t)

	// Transactional multi-object write + branch create.
	err := s.WithTx("w1", func(tx *Tx) error {
		if err := tx.PutObject(Object{Hash: "b1", Kind: KindBlob, Data: []byte("hello")}); err != nil {
			return err
		}
		if err := tx.PutObject(Object{Hash: "t1", Kind: KindTree, Data: []byte("tree")}); err != nil {
			return err
		}
		if err := tx.PutObject(Object{Hash: "c1", Kind: KindCommit, Data: []byte("commit")}); err != nil {
			return err
		}
		ok, err := tx.CASBranch("main", "", "c1")
		if err != nil || !ok {
			return errors.New("create branch failed")
		}
		// Creating again with oldHead == "" must fail.
		if ok, err := tx.CASBranch("main", "", "c2"); err != nil || ok {
			return errors.New("duplicate branch create should fail")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WithTx: %v", err)
	}

	// Objects are namespace isolated.
	if _, ok, err := s.GetObject("w2", "b1"); err != nil || ok {
		t.Fatalf("w2 sees w1 object: ok=%v err=%v", ok, err)
	}
	obj, ok, err := s.GetObject("w1", "b1")
	if err != nil || !ok || obj.Kind != KindBlob || string(obj.Data) != "hello" {
		t.Fatalf("GetObject = %+v ok=%v err=%v", obj, ok, err)
	}
	head, ok, err := s.GetBranch("w1", "main")
	if err != nil || !ok || head != "c1" {
		t.Fatalf("GetBranch = %q ok=%v err=%v", head, ok, err)
	}

	// Wrong oldHead CAS fails; right one succeeds.
	if ok, err := s.CASBranch("w1", "main", "wrong", "c2"); err != nil || ok {
		t.Fatalf("wrong CAS: ok=%v err=%v", ok, err)
	}
	if ok, err := s.CASBranch("w1", "main", "c1", "c2"); err != nil || !ok {
		t.Fatalf("right CAS: ok=%v err=%v", ok, err)
	}
	// Namespace isolation for branches.
	if _, ok, err := s.GetBranch("w2", "main"); err != nil || ok {
		t.Fatalf("w2 branch leaked: ok=%v err=%v", ok, err)
	}

	// Metadata listing.
	if err := s.PutObject("w1", Object{Hash: MetaHash, Kind: KindMeta, Data: []byte(`{"id":"w1"}`)}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutObject("w2", Object{Hash: MetaHash, Kind: KindMeta, Data: []byte(`{"id":"w2"}`)}); err != nil {
		t.Fatal(err)
	}
	metas, err := s.ListWorkspaceMetas()
	if err != nil || len(metas) != 2 || metas[0].NS != "w1" || metas[1].NS != "w2" || !bytes.Contains(metas[1].Data, []byte("w2")) {
		t.Fatalf("metas = %+v err=%v", metas, err)
	}

	// Reopen and verify persistence.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()
	obj, ok, err = s2.GetObject("w1", "t1")
	if err != nil || !ok || string(obj.Data) != "tree" {
		t.Fatalf("reopened object = %+v ok=%v err=%v", obj, ok, err)
	}
	head, ok, err = s2.GetBranch("w1", "main")
	if err != nil || !ok || head != "c2" {
		t.Fatalf("reopened branch = %q ok=%v err=%v", head, ok, err)
	}
}

func TestTxRollbackLeavesNoPartialState(t *testing.T) {
	s, _ := openTestStore(t)
	boom := errors.New("boom")
	err := s.WithTx("w1", func(tx *Tx) error {
		if err := tx.PutObject(Object{Hash: "b1", Kind: KindBlob, Data: []byte("x")}); err != nil {
			return err
		}
		if ok, err := tx.CASBranch("main", "", "c1"); err != nil || !ok {
			return errors.New("branch create failed")
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	if _, ok, _ := s.GetObject("w1", "b1"); ok {
		t.Fatal("object survived rollback")
	}
	if _, ok, _ := s.GetBranch("w1", "main"); ok {
		t.Fatal("branch survived rollback")
	}
}

func TestConcurrentBranchCASOnlyOneWinner(t *testing.T) {
	s, _ := openTestStore(t)
	if ok, err := s.CASBranch("w1", "main", "", "c0"); err != nil || !ok {
		t.Fatalf("create branch: ok=%v err=%v", ok, err)
	}
	const workers = 16
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ok, err := s.CASBranch("w1", "main", "c0", "c1")
			if err != nil {
				t.Errorf("CASBranch: %v", err)
				return
			}
			if ok {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("wins = %d, want 1", wins)
	}
}

func TestPutObjectIfAbsentAndUpsert(t *testing.T) {
	s, _ := openTestStore(t)
	err := s.WithTx("w1", func(tx *Tx) error {
		inserted, err := tx.PutObjectIfAbsent(Object{Hash: "b1", Kind: KindBlob, Data: []byte("first")})
		if err != nil || !inserted {
			return errors.New("first PutObjectIfAbsent should insert")
		}
		inserted, err = tx.PutObjectIfAbsent(Object{Hash: "b1", Kind: KindBlob, Data: []byte("second")})
		if err != nil || inserted {
			return errors.New("duplicate PutObjectIfAbsent should skip")
		}
		// PutObject keeps upsert semantics for the fixed workspace meta key.
		if err := tx.PutObject(Object{Hash: MetaHash, Kind: KindMeta, Data: []byte("m1")}); err != nil {
			return err
		}
		if err := tx.PutObject(Object{Hash: MetaHash, Kind: KindMeta, Data: []byte("m2")}); err != nil {
			return err
		}
		if _, err := tx.PutObjectIfAbsent(Object{Hash: "", Kind: KindBlob}); err == nil {
			return errors.New("empty hash should fail")
		}
		if _, err := tx.PutObjectIfAbsent(Object{Hash: "x", Kind: ""}); err == nil {
			return errors.New("empty kind should fail")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WithTx: %v", err)
	}
	obj, ok, err := s.GetObject("w1", "b1")
	if err != nil || !ok || string(obj.Data) != "first" {
		t.Fatalf("b1 = %+v ok=%v err=%v, want original data", obj, ok, err)
	}
	meta, ok, err := s.GetObject("w1", MetaHash)
	if err != nil || !ok || string(meta.Data) != "m2" {
		t.Fatalf("meta = %+v ok=%v err=%v, want upserted data", meta, ok, err)
	}
}

func TestValidation(t *testing.T) {
	s, _ := openTestStore(t)
	if err := s.PutObject("", Object{Hash: "h", Kind: KindBlob}); err == nil {
		t.Fatal("empty ns should fail")
	}
	if err := s.PutObject("w", Object{Hash: "", Kind: KindBlob}); err == nil {
		t.Fatal("empty hash should fail")
	}
	if err := s.PutObject("w", Object{Hash: "h", Kind: ""}); err == nil {
		t.Fatal("empty kind should fail")
	}
	if err := s.WithTx("w", func(tx *Tx) error { return nil }); err != nil {
		t.Fatal(err)
	}
}
