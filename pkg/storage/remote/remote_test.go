package remote

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"agentfs/pkg/storage"
)

func newRemoteTestServer(t *testing.T) (*storage.Store, *httptest.Server, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "remote.db")
	st, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	srv := httptest.NewServer(NewHandler(st))
	t.Cleanup(func() {
		srv.Close()
		_ = st.Close()
	})
	return st, srv, dbPath
}

func openRemoteSQL(t *testing.T, dbPath string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func remoteCountObjects(t *testing.T, db *sql.DB, ns string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM objects WHERE ns = ?`, ns).Scan(&n); err != nil {
		t.Fatalf("count objects ns=%s: %v", ns, err)
	}
	return n
}

func remoteBranchHead(t *testing.T, db *sql.DB, ns, branch string) (string, bool) {
	t.Helper()
	var head string
	err := db.QueryRow(`SELECT head FROM branches WHERE ns = ? AND name = ?`, ns, branch).Scan(&head)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false
	}
	if err != nil {
		t.Fatalf("read branch %s/%s: %v", ns, branch, err)
	}
	return head, true
}

func TestRemoteBackendContract(t *testing.T) {
	_, srv, _ := newRemoteTestServer(t)
	client := New(srv.URL)
	t.Cleanup(func() { _ = client.Close() })

	resp, err := http.Get(srv.URL + "/v1/storage/healthz")
	if err != nil {
		t.Fatalf("healthz: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != `{"status":"ok"}` {
		t.Fatalf("healthz status=%d body=%s", resp.StatusCode, body)
	}

	if _, ok, err := client.GetObject("w", "missing"); err != nil || ok {
		t.Fatalf("missing GetObject = ok=%v err=%v, want false, nil", ok, err)
	}
	if _, ok, err := client.GetBranch("w", "missing"); err != nil || ok {
		t.Fatalf("missing GetBranch = ok=%v err=%v, want false, nil", ok, err)
	}

	obj := storage.Object{Hash: "h1", Kind: storage.KindBlob, Data: []byte("hello-remote")}
	metaData := []byte(`{"id":"w"}`)
	if err := client.RunTx("w", func(tx storage.TxOps) error {
		if _, err := tx.PutObjectIfAbsent(obj); err != nil {
			return err
		}
		if err := tx.PutObject(storage.Object{Hash: storage.MetaHash, Kind: storage.KindMeta, Data: metaData}); err != nil {
			return err
		}
		ok, err := tx.CASBranch("main", "", "c1")
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("optimistic CAS returned false")
		}
		return nil
	}); err != nil {
		t.Fatalf("RunTx seed: %v", err)
	}
	gotObj, ok, err := client.GetObject("w", "h1")
	if err != nil || !ok || gotObj.Hash != "h1" || gotObj.Kind != storage.KindBlob || string(gotObj.Data) != "hello-remote" {
		t.Fatalf("GetObject = %+v ok=%v err=%v", gotObj, ok, err)
	}
	head, ok, err := client.GetBranch("w", "main")
	if err != nil || !ok || head != "c1" {
		t.Fatalf("GetBranch main = %q ok=%v err=%v", head, ok, err)
	}

	// Branch names containing '/' must survive query/JSON transport intact.
	if err := client.RunTx("w", func(tx storage.TxOps) error {
		ok, err := tx.CASBranch("agent/1", "", "c1")
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("optimistic CAS returned false")
		}
		return nil
	}); err != nil {
		t.Fatalf("RunTx slash branch: %v", err)
	}
	head, ok, err = client.GetBranch("w", "agent/1")
	if err != nil || !ok || head != "c1" {
		t.Fatalf("GetBranch agent/1 = %q ok=%v err=%v", head, ok, err)
	}
	branches, err := client.ListBranches("w")
	if err != nil {
		t.Fatalf("ListBranches: %v", err)
	}
	if len(branches) != 2 || branches[0].Name != "agent/1" || branches[0].Head != "c1" ||
		branches[1].Name != "main" || branches[1].Head != "c1" {
		t.Fatalf("ListBranches = %+v", branches)
	}

	metas, err := client.ListWorkspaceMetas()
	if err != nil {
		t.Fatalf("ListWorkspaceMetas: %v", err)
	}
	if len(metas) != 1 || metas[0].NS != "w" || string(metas[0].Data) != string(metaData) {
		t.Fatalf("ListWorkspaceMetas = %+v", metas)
	}

	res, err := client.AcquireLease("w", "agent/1", "owner1", 1000, 100)
	if err != nil {
		t.Fatalf("AcquireLease initial: %v", err)
	}
	if !res.Granted || !res.EpochChanged || res.Lease.NS != "w" || res.Lease.Branch != "agent/1" ||
		res.Lease.Owner != "owner1" || res.Lease.Epoch != 1 || res.Lease.ExpiresAt != 1100 {
		t.Fatalf("initial lease = %+v", res)
	}
	res, err = client.AcquireLease("w", "agent/1", "owner1", 1000, 200)
	if err != nil {
		t.Fatalf("AcquireLease renew: %v", err)
	}
	if !res.Granted || res.EpochChanged || res.Lease.Epoch != 1 || res.Lease.ExpiresAt != 1200 {
		t.Fatalf("renew lease = %+v", res)
	}
	res, err = client.AcquireLease("w", "agent/1", "owner2", 1000, 300)
	if err != nil {
		t.Fatalf("AcquireLease denied: %v", err)
	}
	if res.Granted || res.EpochChanged || res.Lease.Owner != "owner1" || res.Lease.Epoch != 1 || res.Lease.ExpiresAt != 1200 {
		t.Fatalf("denied lease = %+v", res)
	}
	var gotLease storage.LeaseRecord
	var leaseFound bool
	if err := client.RunTx("w", func(tx storage.TxOps) error {
		var err error
		gotLease, leaseFound, err = tx.GetLease("agent/1")
		return err
	}); err != nil {
		t.Fatalf("staged GetLease: %v", err)
	}
	if !leaseFound || gotLease.Owner != "owner1" || gotLease.Epoch != 1 || gotLease.ExpiresAt != 1200 {
		t.Fatalf("staged GetLease = %+v found=%v", gotLease, leaseFound)
	}
	released, err := client.ReleaseLease("w", "agent/1", "owner2", 1)
	if err != nil || released {
		t.Fatalf("wrong-owner ReleaseLease = %v err=%v", released, err)
	}
	released, err = client.ReleaseLease("w", "agent/1", "owner1", 1)
	if err != nil || !released {
		t.Fatalf("ReleaseLease = %v err=%v", released, err)
	}
	released, err = client.ReleaseLease("w", "agent/1", "owner1", 1)
	if err != nil || released {
		t.Fatalf("second ReleaseLease = %v err=%v", released, err)
	}
	res, err = client.AcquireLease("w", "agent/1", "owner2", 1000, 400)
	if err != nil {
		t.Fatalf("AcquireLease after release: %v", err)
	}
	if !res.Granted || !res.EpochChanged || res.Lease.Epoch != 2 || res.Lease.Owner != "owner2" {
		t.Fatalf("acquire after release = %+v", res)
	}

	if err := client.DeleteWorkspace("w"); err != nil {
		t.Fatalf("DeleteWorkspace: %v", err)
	}
	if _, ok, err := client.GetObject("w", storage.MetaHash); err != nil || ok {
		t.Fatalf("meta after delete = ok=%v err=%v", ok, err)
	}
	if _, ok, err := client.GetObject("w", "h1"); err != nil || !ok {
		t.Fatalf("retained object after delete = ok=%v err=%v", ok, err)
	}
	if _, ok, err := client.GetBranch("w", "main"); err != nil || ok {
		t.Fatalf("branch after delete = ok=%v err=%v", ok, err)
	}
	if list, err := client.ListBranches("w"); err != nil || len(list) != 0 {
		t.Fatalf("ListBranches after delete = %+v err=%v", list, err)
	}
	if metas, err := client.ListWorkspaceMetas(); err != nil || len(metas) != 0 {
		t.Fatalf("ListWorkspaceMetas after delete = %+v err=%v", metas, err)
	}
	if err := client.RunTx("w", func(tx storage.TxOps) error {
		_, leaseFound, err = tx.GetLease("agent/1")
		return err
	}); err != nil {
		t.Fatalf("staged GetLease after delete: %v", err)
	}
	if leaseFound {
		t.Fatal("lease row survived DeleteWorkspace")
	}

	if err := client.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, _, err := client.GetObject("w", "h1"); err == nil {
		t.Fatal("GetObject after Close should fail")
	}
	if _, err := client.ListBranches("w"); err == nil {
		t.Fatal("ListBranches after Close should fail")
	}
}

func TestRemoteRunTxAtomicityAndRollback(t *testing.T) {
	_, srv, dbPath := newRemoteTestServer(t)
	db := openRemoteSQL(t, dbPath)
	client := New(srv.URL)
	t.Cleanup(func() { _ = client.Close() })

	t.Run("callback abort sends no writes", func(t *testing.T) {
		abortErr := errors.New("abort")
		err := client.RunTx("abort", func(tx storage.TxOps) error {
			if _, err := tx.PutObjectIfAbsent(storage.Object{Hash: "a1", Kind: storage.KindBlob, Data: []byte("a")}); err != nil {
				return err
			}
			return abortErr
		})
		if !errors.Is(err, abortErr) {
			t.Fatalf("RunTx err = %v, want abortErr", err)
		}
		if n := remoteCountObjects(t, db, "abort"); n != 0 {
			t.Fatalf("objects after abort = %d, want 0", n)
		}
	})

	t.Run("second CAS failure rolls back earlier put and CAS", func(t *testing.T) {
		if err := client.RunTx("casroll", func(tx storage.TxOps) error {
			ok, err := tx.CASBranch("b1", "", "old")
			if err != nil {
				return err
			}
			if !ok {
				return errors.New("seed CAS optimistic false")
			}
			return nil
		}); err != nil {
			t.Fatalf("seed branch: %v", err)
		}
		err := client.RunTx("casroll", func(tx storage.TxOps) error {
			if _, err := tx.PutObjectIfAbsent(storage.Object{Hash: "newblob", Kind: storage.KindBlob, Data: []byte("new")}); err != nil {
				return err
			}
			ok, err := tx.CASBranch("b1", "old", "mid")
			if err != nil {
				return err
			}
			if !ok {
				return errors.New("first CAS optimistic false")
			}
			ok, err = tx.CASBranch("b1", "wrong", "final")
			if err != nil {
				return err
			}
			if !ok {
				return errors.New("second CAS optimistic false")
			}
			return nil
		})
		if !errors.Is(err, storage.ErrBranchCAS) {
			t.Fatalf("RunTx err = %v, want ErrBranchCAS", err)
		}
		head, ok := remoteBranchHead(t, db, "casroll", "b1")
		if !ok || head != "old" {
			t.Fatalf("branch head after rollback = %q ok=%v, want old", head, ok)
		}
		if obj, ok, err := client.GetObject("casroll", "newblob"); err != nil || ok {
			t.Fatalf("rolled-back object = %+v ok=%v err=%v", obj, ok, err)
		}
		if n := remoteCountObjects(t, db, "casroll"); n != 0 {
			t.Fatalf("objects after CAS rollback = %d, want 0", n)
		}
	})

	t.Run("check_lease failure rolls back earlier put", func(t *testing.T) {
		if err := client.RunTx("leaseroll", func(tx storage.TxOps) error {
			ok, err := tx.CASBranch("b2", "", "h0")
			if err != nil {
				return err
			}
			if !ok {
				return errors.New("seed CAS optimistic false")
			}
			return nil
		}); err != nil {
			t.Fatalf("seed branch: %v", err)
		}
		res, err := client.AcquireLease("leaseroll", "b2", "o1", 10000, 1000)
		if err != nil || !res.Granted || res.Lease.Epoch != 1 {
			t.Fatalf("seed lease = %+v err=%v", res, err)
		}
		err = client.RunTx("leaseroll", func(tx storage.TxOps) error {
			if _, err := tx.PutObjectIfAbsent(storage.Object{Hash: "fencedblob", Kind: storage.KindBlob, Data: []byte("fenced")}); err != nil {
				return err
			}
			return storage.CheckLease(tx, "b2", "o1", 99, 2000)
		})
		if !errors.Is(err, storage.ErrLeaseFenced) {
			t.Fatalf("RunTx err = %v, want ErrLeaseFenced", err)
		}
		head, ok := remoteBranchHead(t, db, "leaseroll", "b2")
		if !ok || head != "h0" {
			t.Fatalf("branch head after fencing = %q ok=%v, want h0", head, ok)
		}
		if obj, ok, err := client.GetObject("leaseroll", "fencedblob"); err != nil || ok {
			t.Fatalf("fenced object = %+v ok=%v err=%v", obj, ok, err)
		}
		if n := remoteCountObjects(t, db, "leaseroll"); n != 0 {
			t.Fatalf("objects after fencing = %d, want 0", n)
		}
	})
}

func TestRemoteConcurrentLeaseAtomicity(t *testing.T) {
	_, srv, _ := newRemoteTestServer(t)
	const n = 16
	clients := make([]*Client, n)
	for i := range clients {
		c := New(srv.URL)
		clients[i] = c
		t.Cleanup(func() { _ = c.Close() })
	}
	type result struct {
		owner string
		res   storage.AcquireLeaseResult
		err   error
	}
	results := make(chan result, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int, c *Client) {
			defer wg.Done()
			owner := fmt.Sprintf("owner-%d", i)
			res, err := c.AcquireLease("lease", "main", owner, 30000, 5000)
			results <- result{owner: owner, res: res, err: err}
		}(i, clients[i])
	}
	wg.Wait()
	close(results)

	var (
		granted int
		winner  result
	)
	for r := range results {
		if r.err != nil {
			t.Fatalf("AcquireLease(%s): %v", r.owner, r.err)
		}
		if r.res.Granted {
			granted++
			winner = r
		} else if r.res.Lease.Owner == "" || r.res.Lease.Epoch == 0 {
			t.Fatalf("denied result has empty lease: %+v", r.res)
		}
	}
	if granted != 1 {
		t.Fatalf("granted count = %d, want exactly 1", granted)
	}
	if !winner.res.EpochChanged || winner.res.Lease.Epoch != 1 || winner.res.Lease.Owner != winner.owner ||
		winner.res.Lease.ExpiresAt != 35000 {
		t.Fatalf("winner lease = %+v", winner.res)
	}

	released, err := clients[0].ReleaseLease("lease", "main", winner.owner, winner.res.Lease.Epoch)
	if err != nil || !released {
		t.Fatalf("ReleaseLease winner = %v err=%v", released, err)
	}
	next, err := clients[0].AcquireLease("lease", "main", "owner-next", 30000, 5001)
	if err != nil {
		t.Fatalf("AcquireLease next: %v", err)
	}
	if !next.Granted || !next.EpochChanged || next.Lease.Epoch != winner.res.Lease.Epoch+1 || next.Lease.Owner != "owner-next" {
		t.Fatalf("next lease = %+v", next)
	}
	oldReleased, err := clients[0].ReleaseLease("lease", "main", winner.owner, winner.res.Lease.Epoch)
	if err != nil || oldReleased {
		t.Fatalf("stale ReleaseLease = %v err=%v, want false, nil", oldReleased, err)
	}
}

func TestRemoteConcurrentRunTxCAS(t *testing.T) {
	_, srv, dbPath := newRemoteTestServer(t)
	db := openRemoteSQL(t, dbPath)
	seed := New(srv.URL)
	t.Cleanup(func() { _ = seed.Close() })
	if err := seed.RunTx("cas", func(tx storage.TxOps) error {
		ok, err := tx.CASBranch("main", "", "base")
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("seed CAS optimistic false")
		}
		return nil
	}); err != nil {
		t.Fatalf("seed branch: %v", err)
	}

	const n = 16
	clients := make([]*Client, n)
	for i := range clients {
		c := New(srv.URL)
		clients[i] = c
		t.Cleanup(func() { _ = c.Close() })
	}
	type result struct {
		i   int
		err error
	}
	results := make(chan result, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int, c *Client) {
			defer wg.Done()
			err := c.RunTx("cas", func(tx storage.TxOps) error {
				obj := storage.Object{
					Hash: fmt.Sprintf("obj-%d", i),
					Kind: storage.KindBlob,
					Data: []byte(fmt.Sprintf("data-%d", i)),
				}
				if _, err := tx.PutObjectIfAbsent(obj); err != nil {
					return err
				}
				ok, err := tx.CASBranch("main", "base", fmt.Sprintf("new-%d", i))
				if err != nil {
					return err
				}
				if !ok {
					return errors.New("optimistic CAS returned false")
				}
				return nil
			})
			results <- result{i: i, err: err}
		}(i, clients[i])
	}
	wg.Wait()
	close(results)

	var (
		successes int
		winner    int
	)
	for r := range results {
		if r.err == nil {
			successes++
			winner = r.i
			continue
		}
		if !errors.Is(r.err, storage.ErrBranchCAS) {
			t.Fatalf("goroutine %d err = %v, want ErrBranchCAS", r.i, r.err)
		}
	}
	if successes != 1 {
		t.Fatalf("CAS successes = %d, want exactly 1", successes)
	}
	head, ok := remoteBranchHead(t, db, "cas", "main")
	wantHead := fmt.Sprintf("new-%d", winner)
	if !ok || head != wantHead {
		t.Fatalf("branch head = %q ok=%v, want %q", head, ok, wantHead)
	}
	if n := remoteCountObjects(t, db, "cas"); n != 1 {
		t.Fatalf("objects after concurrent CAS = %d, want 1 (only winner)", n)
	}
	for i := 0; i < n; i++ {
		_, ok, err := seed.GetObject("cas", fmt.Sprintf("obj-%d", i))
		if err != nil {
			t.Fatalf("GetObject obj-%d: %v", i, err)
		}
		if i == winner && !ok {
			t.Fatalf("winner object obj-%d missing", i)
		}
		if i != winner && ok {
			t.Fatalf("loser object obj-%d survived rollback", i)
		}
	}
}

func TestRemoteHandlerRejectsBadRequests(t *testing.T) {
	_, srv, _ := newRemoteTestServer(t)
	client := New(srv.URL)
	t.Cleanup(func() { _ = client.Close() })

	// Unknown operation type -> 400 bad_request, wrapped as a plain error (not
	// one of the storage sentinels).
	req := txRequest{NS: "w", Ops: []txOp{{Type: "bogus"}}}
	payload, _ := json.Marshal(req)
	resp, err := http.Post(srv.URL+"/v1/storage/tx", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("POST tx: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad op status = %d body=%s", resp.StatusCode, body)
	}
	code, _ := decodeErrorEnvelope(body)
	if code != "bad_request" {
		t.Fatalf("bad op code = %q body=%s", code, body)
	}

	// Local validation errors and plain HTTP/network errors must not look like
	// ErrBranchCAS or ErrLeaseFenced.
	err = client.RunTx("w", func(tx storage.TxOps) error {
		return tx.PutObject(storage.Object{})
	})
	if err == nil {
		t.Fatal("PutObject with empty hash should fail")
	}
	if errors.Is(err, storage.ErrBranchCAS) || errors.Is(err, storage.ErrLeaseFenced) {
		t.Fatalf("local validation error matched storage sentinel: %v", err)
	}

	// A 500 response whose body happens to carry code "lease_fenced" must stay
	// a plain error; only 409 with the matching code maps to the sentinel.
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"code":"lease_fenced","message":"not a real conflict"}`, http.StatusInternalServerError)
	}))
	defer bad.Close()
	badClient := New(bad.URL, WithTimeout(2*time.Second))
	defer badClient.Close()
	err = badClient.RunTx("w", func(tx storage.TxOps) error {
		_, err := tx.PutObjectIfAbsent(storage.Object{Hash: "x", Kind: storage.KindBlob, Data: []byte("x")})
		return err
	})
	if err == nil {
		t.Fatal("expected error from 500 response")
	}
	if errors.Is(err, storage.ErrBranchCAS) || errors.Is(err, storage.ErrLeaseFenced) {
		t.Fatalf("500 response matched storage sentinel: %v", err)
	}

	// Connection failure is likewise a plain error.
	closed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closedURL := closed.URL
	closed.Close()
	netClient := New(closedURL, WithTimeout(2*time.Second))
	defer netClient.Close()
	err = netClient.RunTx("w", func(tx storage.TxOps) error {
		_, err := tx.PutObjectIfAbsent(storage.Object{Hash: "x", Kind: storage.KindBlob, Data: []byte("x")})
		return err
	})
	if err == nil {
		t.Fatal("expected network error from closed server")
	}
	if errors.Is(err, storage.ErrBranchCAS) || errors.Is(err, storage.ErrLeaseFenced) {
		t.Fatalf("network error matched storage sentinel: %v", err)
	}
}
