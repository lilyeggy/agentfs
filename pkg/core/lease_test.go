package core

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"agentfs/pkg/storage"
)

type leaseFakeClock struct {
	mu  sync.Mutex
	now int64
}

func (c *leaseFakeClock) Now() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *leaseFakeClock) Advance(ms int64) {
	c.mu.Lock()
	c.now += ms
	c.mu.Unlock()
}

func leaseOpenManager(t *testing.T, dbPath string, opts ...Option) *Manager {
	t.Helper()
	st, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	m, err := NewManager(st, opts...)
	if err != nil {
		_ = st.Close()
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

func leaseDBHead(t *testing.T, db *sql.DB, ns, branch string) string {
	t.Helper()
	var head string
	if err := db.QueryRow(`SELECT head FROM branches WHERE ns = ? AND name = ?`, ns, branch).Scan(&head); err != nil {
		t.Fatalf("read branch head %s/%s: %v", ns, branch, err)
	}
	return head
}

func leaseDBObjects(t *testing.T, db *sql.DB, ns string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM objects WHERE ns = ?`, ns).Scan(&n); err != nil {
		t.Fatalf("count objects %s: %v", ns, err)
	}
	return n
}

func leaseDBLease(t *testing.T, db *sql.DB, ns, branch string) (owner string, epoch int64, expiresAt int64, ok bool) {
	t.Helper()
	err := db.QueryRow(`SELECT owner, epoch, expires_at FROM branch_leases WHERE ns = ? AND name = ?`, ns, branch).
		Scan(&owner, &epoch, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, 0, false
	}
	if err != nil {
		t.Fatalf("read lease %s/%s: %v", ns, branch, err)
	}
	return owner, epoch, expiresAt, true
}

func TestLeaseMutualExclusionNonBlocking(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "lease.db")
	clk := &leaseFakeClock{now: 1_000_000}
	m1 := leaseOpenManager(t, dbPath, WithOwnerID("node1"), WithLeaseBlocking(false), WithClock(clk.Now))
	if _, err := m1.CreateWorkspace("w", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := m1.ForkBranch("w", "b", BranchMain); err != nil {
		t.Fatal(err)
	}
	br1, err := m1.Branch("w", "b")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := br1.Write("x.txt", []byte("x"), WriteOptions{}); err != nil {
		t.Fatalf("node1 write: %v", err)
	}

	m2 := leaseOpenManager(t, dbPath, WithOwnerID("node2"), WithLeaseBlocking(false), WithClock(clk.Now))
	db := openTestSQL(t, dbPath)
	headBefore := leaseDBHead(t, db, "w", "b")
	objBefore := leaseDBObjects(t, db, "w")

	br2, err := m2.Branch("w", "b")
	if err != nil {
		t.Fatal(err)
	}
	_, err = br2.Write("y.txt", []byte("y"), WriteOptions{})
	wantErr(t, err, 409, "lease_held")
	if got := leaseDBHead(t, db, "w", "b"); got != headBefore {
		t.Fatalf("branch head changed after lease_held: before=%s after=%s", headBefore, got)
	}
	if got := leaseDBObjects(t, db, "w"); got != objBefore {
		t.Fatalf("objects changed after lease_held: before=%d after=%d", objBefore, got)
	}
}

func TestLeaseBranchGranularityAndReads(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "lease.db")
	clk := &leaseFakeClock{now: 1_000_000}
	m1 := leaseOpenManager(t, dbPath, WithOwnerID("node1"), WithLeaseBlocking(false), WithClock(clk.Now))
	if _, err := m1.CreateWorkspace("w", nil); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"b1", "b2"} {
		if _, err := m1.ForkBranch("w", name, BranchMain); err != nil {
			t.Fatal(err)
		}
	}
	brB1, err := m1.Branch("w", "b1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := brB1.Write("held.txt", []byte("held"), WriteOptions{}); err != nil {
		t.Fatalf("m1 b1 write: %v", err)
	}

	m2 := leaseOpenManager(t, dbPath, WithOwnerID("node2"), WithLeaseBlocking(false), WithClock(clk.Now))
	brB1m2, err := m2.Branch("w", "b1")
	if err != nil {
		t.Fatal(err)
	}
	brB2m2, err := m2.Branch("w", "b2")
	if err != nil {
		t.Fatal(err)
	}
	brMainm2, err := m2.Branch("w", BranchMain)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := brB2m2.Write("b2.txt", []byte("b2"), WriteOptions{}); err != nil {
		t.Fatalf("m2 b2 write: %v", err)
	}
	if _, err := brMainm2.Write("main.txt", []byte("main"), WriteOptions{}); err != nil {
		t.Fatalf("m2 main write: %v", err)
	}

	// Reads on the branch leased by node1 stay available to node2.
	data, _, err := brB1m2.Read("held.txt")
	if err != nil || string(data) != "held" {
		t.Fatalf("m2 read leased b1 = %q err=%v", data, err)
	}
	if _, err := brB1m2.List(""); err != nil {
		t.Fatalf("m2 list leased b1: %v", err)
	}
	if _, _, err := brB1m2.GetState(); err != nil {
		t.Fatalf("m2 state leased b1: %v", err)
	}
}

func TestLeaseExpiredTakeoverRefreshesCache(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "lease.db")
	clk := &leaseFakeClock{now: 1_000_000}
	ttl := 100 * time.Millisecond
	m1 := leaseOpenManager(t, dbPath, WithOwnerID("node1"), WithLeaseBlocking(false), WithLeaseTTL(ttl), WithClock(clk.Now))
	if _, err := m1.CreateWorkspace("w", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := m1.ForkBranch("w", "b", BranchMain); err != nil {
		t.Fatal(err)
	}
	// Open node2 before node1 commits so node2's in-memory branch is stale.
	m2 := leaseOpenManager(t, dbPath, WithOwnerID("node2"), WithLeaseBlocking(false), WithLeaseTTL(ttl), WithClock(clk.Now))
	br1, err := m1.Branch("w", "b")
	if err != nil {
		t.Fatal(err)
	}
	br2, err := m2.Branch("w", "b")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := br1.Write("a.txt", []byte("A"), WriteOptions{}); err != nil {
		t.Fatalf("node1 write a.txt: %v", err)
	}
	clk.Advance(1000) // past node1's lease expiry
	if _, err := br2.Write("b.txt", []byte("B"), WriteOptions{}); err != nil {
		t.Fatalf("node2 takeover write b.txt: %v", err)
	}
	for name, want := range map[string]string{"a.txt": "A", "b.txt": "B"} {
		data, _, err := br2.Read(name)
		if err != nil || string(data) != want {
			t.Fatalf("node2 read %s = %q err=%v, want %q", name, data, err, want)
		}
	}
	db := openTestSQL(t, dbPath)
	owner, epoch, _, ok := leaseDBLease(t, db, "w", "b")
	if !ok || owner != "node2" || epoch != 2 {
		t.Fatalf("lease row after takeover = owner:%q epoch:%d ok=%v, want node2/2", owner, epoch, ok)
	}
}

func TestLeaseFencingWhitebox(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "lease.db")
	clk := &leaseFakeClock{now: 1_000_000}
	ttl := 100 * time.Millisecond
	m1 := leaseOpenManager(t, dbPath, WithOwnerID("node1"), WithLeaseBlocking(false), WithLeaseTTL(ttl), WithClock(clk.Now))
	if _, err := m1.CreateWorkspace("w", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := m1.ForkBranch("w", "b", BranchMain); err != nil {
		t.Fatal(err)
	}
	br1, err := m1.Branch("w", "b")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := br1.Write("a.txt", []byte("A"), WriteOptions{}); err != nil {
		t.Fatalf("node1 write: %v", err)
	}
	m2 := leaseOpenManager(t, dbPath, WithOwnerID("node2"), WithLeaseBlocking(false), WithLeaseTTL(ttl), WithClock(clk.Now))
	br2, err := m2.Branch("w", "b")
	if err != nil {
		t.Fatal(err)
	}
	clk.Advance(1000)
	if _, err := br2.Write("b.txt", []byte("B"), WriteOptions{}); err != nil {
		t.Fatalf("node2 takeover write: %v", err)
	}

	db := openTestSQL(t, dbPath)
	headBefore := leaseDBHead(t, db, "w", "b")
	objBefore := leaseDBObjects(t, db, "w")

	// Simulate a stalled node1 waking with a forged/far-future local cache so
	// only the in-transaction CheckLease can catch the stale epoch.
	w1 := mustWorkspace(t, m1, "w")
	w1.mu.Lock()
	bs := w1.branches["b"]
	if bs == nil {
		w1.mu.Unlock()
		t.Fatal("branch b missing in node1 memory")
	}
	bs.leaseOwner = "node1"
	bs.leaseEpoch = 1
	bs.leaseExpiresAt = clk.Now() + 1_000_000
	w1.mu.Unlock()

	_, err = br1.Write("c.txt", []byte("C"), WriteOptions{})
	wantErr(t, err, 409, "lease_fenced")
	if got := leaseDBHead(t, db, "w", "b"); got != headBefore {
		t.Fatalf("branch head changed after lease_fenced: before=%s after=%s", headBefore, got)
	}
	if got := leaseDBObjects(t, db, "w"); got != objBefore {
		t.Fatalf("objects changed after lease_fenced: before=%d after=%d", objBefore, got)
	}
	w1.mu.RLock()
	if bs.leaseOwner != "" || bs.leaseEpoch != 0 || bs.leaseExpiresAt != 0 {
		w1.mu.RUnlock()
		t.Fatalf("lease cache not cleared after fencing: %+v", *bs)
	}
	w1.mu.RUnlock()
}

func TestLeaseExplicitAPIs(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "lease.db")
	clk := &leaseFakeClock{now: 1_000_000}
	m1 := leaseOpenManager(t, dbPath, WithOwnerID("node1"), WithLeaseBlocking(false), WithClock(clk.Now))
	if _, err := m1.CreateWorkspace("w", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := m1.ForkBranch("w", "b", BranchMain); err != nil {
		t.Fatal(err)
	}
	m2 := leaseOpenManager(t, dbPath, WithOwnerID("node2"), WithLeaseBlocking(false), WithClock(clk.Now))

	info, err := m1.AcquireBranchLease("w", "b", "ext1", 0)
	if err != nil {
		t.Fatalf("AcquireBranchLease ext1: %v", err)
	}
	if info.Branch != "b" || info.Owner != "ext1" || info.Epoch != 1 || info.ExpiresAt != clk.Now()+defaultLeaseTTL.Milliseconds() {
		t.Fatalf("lease info = %+v", info)
	}
	// External owner must not pollute the automatic lease cache.
	w1 := mustWorkspace(t, m1, "w")
	w1.mu.RLock()
	bs := w1.branches["b"]
	if bs.leaseOwner != "" || bs.leaseEpoch != 0 || bs.leaseExpiresAt != 0 {
		w1.mu.RUnlock()
		t.Fatalf("external lease polluted cache: %+v", *bs)
	}
	w1.mu.RUnlock()

	_, err = m2.AcquireBranchLease("w", "b", "ext2", time.Second)
	wantErr(t, err, 409, "lease_held")
	wantErr(t, m2.ReleaseBranchLease("w", "b", "ext1", 99), 409, "lease_fenced")
	wantErr(t, m2.ReleaseBranchLease("w", "b", "ext2", 1), 409, "lease_fenced")
	_, err = m2.AcquireBranchLease("w", "b", "ext2", time.Second)
	wantErr(t, err, 409, "lease_held")

	if err := m2.ReleaseBranchLease("w", "b", "ext1", 1); err != nil {
		t.Fatalf("ReleaseBranchLease correct: %v", err)
	}
	info2, err := m2.AcquireBranchLease("w", "b", "ext2", time.Second)
	if err != nil {
		t.Fatalf("AcquireBranchLease after release: %v", err)
	}
	if info2.Owner != "ext2" || info2.Epoch != 2 || info2.ExpiresAt != clk.Now()+1000 {
		t.Fatalf("reacquire info = %+v", info2)
	}
	if err := m2.ReleaseBranchLease("w", "b", "ext2", 2); err != nil {
		t.Fatalf("ReleaseBranchLease ext2: %v", err)
	}

	_, err = m2.AcquireBranchLease("w", "missing", "ext", time.Second)
	wantErr(t, err, 404, "branch_not_found")
	_, err = m2.AcquireBranchLease("w", "bad name", "ext", time.Second)
	wantErr(t, err, 400, "invalid_branch_name")
	wantErr(t, m2.ReleaseBranchLease("w", "missing", "ext", 1), 404, "branch_not_found")
	wantErr(t, m2.ReleaseBranchLease("w", "bad name", "ext", 1), 400, "invalid_branch_name")

	// Releasing a live automatic lease fences the old holder's next commit.
	br1, err := m1.Branch("w", "b")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := br1.Write("x.txt", []byte("X"), WriteOptions{}); err != nil {
		t.Fatalf("m1 write after external releases: %v", err)
	}
	if err := m2.ReleaseBranchLease("w", "b", "node1", 3); err != nil {
		t.Fatalf("release node1 lease: %v", err)
	}
	_, err = br1.Write("y.txt", []byte("Y"), WriteOptions{})
	wantErr(t, err, 409, "lease_fenced")
}

func TestManagerCloseIdempotentReleasesLease(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "lease.db")
	clk := &leaseFakeClock{now: 1_000_000}
	m1 := leaseOpenManager(t, dbPath, WithOwnerID("node1"), WithLeaseBlocking(false), WithClock(clk.Now))
	if _, err := m1.CreateWorkspace("w", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := m1.Write("w", "a.txt", []byte("A"), WriteOptions{}); err != nil {
		t.Fatalf("m1 write: %v", err)
	}
	m2 := leaseOpenManager(t, dbPath, WithOwnerID("node2"), WithLeaseBlocking(false), WithClock(clk.Now))
	if _, err := m2.Write("w", "b.txt", []byte("B"), WriteOptions{}); err == nil {
		t.Fatal("m2 write should be blocked by m1 lease")
	} else {
		wantErr(t, err, 409, "lease_held")
	}
	if err := m1.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := m1.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, err := m2.Write("w", "b.txt", []byte("B"), WriteOptions{}); err != nil {
		t.Fatalf("m2 write after m1 Close: %v", err)
	}
	db := openTestSQL(t, dbPath)
	owner, epoch, _, ok := leaseDBLease(t, db, "w", BranchMain)
	if !ok || owner != "node2" || epoch != 2 {
		t.Fatalf("lease after close/reacquire = owner:%q epoch:%d ok=%v, want node2/2", owner, epoch, ok)
	}
}

func TestLeaseFastForwardAndDeleteFencing(t *testing.T) {
	t.Run("fast-forward", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "lease.db")
		clk := &leaseFakeClock{now: 1_000_000}
		ttl := 100 * time.Millisecond
		m1 := leaseOpenManager(t, dbPath, WithOwnerID("node1"), WithLeaseBlocking(false), WithLeaseTTL(ttl), WithClock(clk.Now))
		if _, err := m1.CreateWorkspace("w", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := m1.Write("w", "m.txt", []byte("M"), WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := m1.ForkBranch("w", "src", BranchMain); err != nil {
			t.Fatal(err)
		}
		brSrc, err := m1.Branch("w", "src")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := brSrc.Write("s.txt", []byte("S"), WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		m2 := leaseOpenManager(t, dbPath, WithOwnerID("node2"), WithLeaseBlocking(false), WithLeaseTTL(ttl), WithClock(clk.Now))
		clk.Advance(1000)
		info, err := m2.AcquireBranchLease("w", BranchMain, "node2", time.Second)
		if err != nil || info.Epoch != 2 {
			t.Fatalf("m2 acquire main lease info=%+v err=%v", info, err)
		}
		db := openTestSQL(t, dbPath)
		headBefore := leaseDBHead(t, db, "w", BranchMain)

		w1 := mustWorkspace(t, m1, "w")
		w1.mu.Lock()
		bs := w1.branches[BranchMain]
		bs.leaseOwner = "node1"
		bs.leaseEpoch = 1
		bs.leaseExpiresAt = clk.Now() + 1_000_000
		w1.mu.Unlock()

		_, err = m1.MergeBranch("w", "src", BranchMain, "")
		wantErr(t, err, 409, "lease_fenced")
		if got := leaseDBHead(t, db, "w", BranchMain); got != headBefore {
			t.Fatalf("main head changed after FF fencing: before=%s after=%s", headBefore, got)
		}
		_, _, err = m1.Read("w", "s.txt")
		wantErr(t, err, 404, "not_found")
	})

	t.Run("delete-branch", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "lease.db")
		clk := &leaseFakeClock{now: 1_000_000}
		ttl := 100 * time.Millisecond
		m1 := leaseOpenManager(t, dbPath, WithOwnerID("node1"), WithLeaseBlocking(false), WithLeaseTTL(ttl), WithClock(clk.Now))
		if _, err := m1.CreateWorkspace("w", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := m1.ForkBranch("w", "victim", BranchMain); err != nil {
			t.Fatal(err)
		}
		brVictim, err := m1.Branch("w", "victim")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := brVictim.Write("v.txt", []byte("V"), WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		m2 := leaseOpenManager(t, dbPath, WithOwnerID("node2"), WithLeaseBlocking(false), WithLeaseTTL(ttl), WithClock(clk.Now))
		clk.Advance(1000)
		info, err := m2.AcquireBranchLease("w", "victim", "node2", time.Second)
		if err != nil || info.Epoch != 2 {
			t.Fatalf("m2 acquire victim lease info=%+v err=%v", info, err)
		}
		db := openTestSQL(t, dbPath)
		headBefore := leaseDBHead(t, db, "w", "victim")

		w1 := mustWorkspace(t, m1, "w")
		w1.mu.Lock()
		bs := w1.branches["victim"]
		bs.leaseOwner = "node1"
		bs.leaseEpoch = 1
		bs.leaseExpiresAt = clk.Now() + 1_000_000
		w1.mu.Unlock()

		err = m1.DeleteBranch("w", "victim", "")
		wantErr(t, err, 409, "lease_fenced")
		if got := leaseDBHead(t, db, "w", "victim"); got != headBefore {
			t.Fatalf("victim head changed after delete fencing: before=%s after=%s", headBefore, got)
		}
	})
}

func leaseCommitChainLen(t *testing.T, m *Manager, ns, head string) int {
	t.Helper()
	st := m.Store()
	if st == nil {
		t.Fatal("Manager.Store() is nil")
	}
	count := 0
	for h := head; h != ""; {
		obj, ok, err := st.GetObject(ns, h)
		if err != nil || !ok || obj.Kind != storage.KindCommit {
			t.Fatalf("commit %s missing or wrong kind ok=%v err=%v", h, ok, err)
		}
		var co commitObj
		if err := json.Unmarshal(obj.Data, &co); err != nil {
			t.Fatalf("decode commit %s: %v", h, err)
		}
		count++
		if count > 10000 {
			t.Fatalf("commit chain too long (cycle?) at %s", h)
		}
		h = co.Parent
	}
	return count
}

func TestLeaseConcurrentStress(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "lease-stress.db")
	const iterations = 100
	m1 := leaseOpenManager(t, dbPath, WithOwnerID("node1"), WithLeaseBlocking(false), WithLeaseTTL(30*time.Second))
	if _, err := m1.CreateWorkspace("w", nil); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"b", "b2"} {
		if _, err := m1.ForkBranch("w", name, BranchMain); err != nil {
			t.Fatal(err)
		}
	}
	brB1, err := m1.Branch("w", "b")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := brB1.Write("seed.txt", []byte("seed"), WriteOptions{}); err != nil {
		t.Fatalf("seed write: %v", err)
	}

	m2 := leaseOpenManager(t, dbPath, WithOwnerID("node2"), WithLeaseBlocking(false), WithLeaseTTL(30*time.Second))
	brB2, err := m2.Branch("w", "b")
	if err != nil {
		t.Fatal(err)
	}
	brB2b, err := m2.Branch("w", "b2")
	if err != nil {
		t.Fatal(err)
	}

	errCh := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			name := fmt.Sprintf("f%03d.txt", i)
			if _, err := brB1.Write(name, []byte("node1-"+name), WriteOptions{}); err != nil {
				errCh <- fmt.Errorf("node1 write %s: %w", name, err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			name := fmt.Sprintf("m%03d.txt", i)
			_, err := brB2.Write(name, []byte("node2"), WriteOptions{})
			if err == nil {
				errCh <- fmt.Errorf("node2 write %s unexpectedly acquired held branch lease", name)
				return
			}
			var ce *Error
			if !errors.As(err, &ce) || ce.Code != "lease_held" {
				errCh <- fmt.Errorf("node2 write %s err=%v, want lease_held", name, err)
				return
			}
			b2name := fmt.Sprintf("g%03d.txt", i)
			if _, err := brB2b.Write(b2name, []byte("node2-"+b2name), WriteOptions{}); err != nil {
				errCh <- fmt.Errorf("node2 b2 write %s: %w", b2name, err)
				return
			}
			if _, err := brB2.List(""); err != nil {
				errCh <- fmt.Errorf("node2 list b: %w", err)
				return
			}
		}
	}()
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	db := openTestSQL(t, dbPath)
	headB := leaseDBHead(t, db, "w", "b")
	headB2 := leaseDBHead(t, db, "w", "b2")
	if got := leaseCommitChainLen(t, m1, "w", headB); got != iterations+2 {
		t.Fatalf("branch b commit chain length = %d, want %d", got, iterations+2)
	}
	if got := leaseCommitChainLen(t, m1, "w", headB2); got != iterations+1 {
		t.Fatalf("branch b2 commit chain length = %d, want %d", got, iterations+1)
	}
	if data, _, err := brB1.Read("seed.txt"); err != nil || string(data) != "seed" {
		t.Fatalf("seed.txt after stress = %q err=%v", data, err)
	}
	for i := 0; i < iterations; i++ {
		name := fmt.Sprintf("f%03d.txt", i)
		data, _, err := brB1.Read(name)
		if err != nil || string(data) != "node1-"+name {
			t.Fatalf("branch b %s = %q err=%v", name, data, err)
		}
		b2name := fmt.Sprintf("g%03d.txt", i)
		data, _, err = brB2b.Read(b2name)
		if err != nil || string(data) != "node2-"+b2name {
			t.Fatalf("branch b2 %s = %q err=%v", b2name, data, err)
		}
	}
}
