package core

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"agentfs/pkg/storage"
)

func hexSHA(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func openFreshManager(t *testing.T, dbPath string) *Manager {
	t.Helper()
	st, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("storage.Open(%s): %v", dbPath, err)
	}
	m, err := NewManager(st)
	if err != nil {
		_ = st.Close()
		t.Fatalf("NewManager: %v", err)
	}
	return m
}

func TestConcurrentWritesDifferentFiles(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "stress.db")
	m := openFreshManager(t, dbPath)
	if _, err := m.CreateWorkspace("stress", nil); err != nil {
		t.Fatalf("create workspace: %v", err)
	}

	const writers = 8
	const filesPerWriter = 8
	const readers = 4

	contentFor := func(g, j int) []byte {
		return []byte(fmt.Sprintf("writer=%d file=%d payload=%s\n", g, j, strings.Repeat("x", 100+g*10+j)))
	}

	var stopReaders atomic.Bool
	var wg sync.WaitGroup
	errCh := make(chan error, writers+readers)

	for r := 0; r < readers; r++ {
		wg.Add(1)
		go func(r int) {
			defer wg.Done()
			for !stopReaders.Load() {
				// Reads must never fail or observe corrupt trees while writes
				// are in flight.
				if list, err := m.List("stress", ""); err != nil {
					errCh <- fmt.Errorf("reader %d List: %w", r, err)
					return
				} else if len(list) > writers {
					errCh <- fmt.Errorf("reader %d List returned %d entries", r, len(list))
					return
				}
				if tree, err := m.Tree("stress", ""); err != nil {
					errCh <- fmt.Errorf("reader %d Tree: %w", r, err)
					return
				} else if len(tree) > writers+writers*filesPerWriter {
					errCh <- fmt.Errorf("reader %d Tree returned %d entries", r, len(tree))
					return
				}
				g := r % writers
				for j := 0; j < filesPerWriter; j++ {
					rel := fmt.Sprintf("g%d/f%d.txt", g, j)
					data, meta, err := m.Read("stress", rel)
					if err != nil {
						var ce *Error
						if errors.As(err, &ce) && ce.Code == "not_found" {
							continue
						}
						errCh <- fmt.Errorf("reader %d Read %s: %w", r, rel, err)
						return
					}
					want := contentFor(g, j)
					if !bytes.Equal(data, want) {
						errCh <- fmt.Errorf("reader %d Read %s: content mismatch (len %d vs %d)", r, rel, len(data), len(want))
						return
					}
					if meta.ETag != hexSHA(data) {
						errCh <- fmt.Errorf("reader %d Read %s: etag %s != sha256", r, rel, meta.ETag)
						return
					}
				}
				if _, err := m.GetWorkspace("stress"); err != nil {
					errCh <- fmt.Errorf("reader %d GetWorkspace: %w", r, err)
					return
				}
			}
		}(r)
	}

	var writeWG sync.WaitGroup
	for g := 0; g < writers; g++ {
		writeWG.Add(1)
		go func(g int) {
			defer writeWG.Done()
			for j := 0; j < filesPerWriter; j++ {
				rel := fmt.Sprintf("g%d/f%d.txt", g, j)
				data := contentFor(g, j)
				res, err := m.Write("stress", rel, data, WriteOptions{})
				if err != nil {
					errCh <- fmt.Errorf("writer %d %s: %w", g, rel, err)
					return
				}
				if res.ETag != hexSHA(data) || res.Bytes != len(data) {
					errCh <- fmt.Errorf("writer %d %s: bad result %+v", g, rel, res)
					return
				}
			}
		}(g)
	}
	writeWG.Wait()
	stopReaders.Store(true)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	ws, err := m.GetWorkspace("stress")
	if err != nil {
		t.Fatalf("GetWorkspace: %v", err)
	}
	wantGen := int64(1 + writers*filesPerWriter)
	if ws.Generation != wantGen {
		t.Fatalf("generation = %d, want %d", ws.Generation, wantGen)
	}
	list, err := m.List("stress", "")
	if err != nil || len(list) != writers {
		t.Fatalf("root list = %d entries, err=%v; want %d", len(list), err, writers)
	}
	tree, err := m.Tree("stress", "")
	if err != nil {
		t.Fatalf("Tree: %v", err)
	}
	if len(tree) != writers+writers*filesPerWriter {
		t.Fatalf("tree has %d entries, want %d", len(tree), writers+writers*filesPerWriter)
	}
	for g := 0; g < writers; g++ {
		for j := 0; j < filesPerWriter; j++ {
			rel := fmt.Sprintf("g%d/f%d.txt", g, j)
			data, meta, err := m.Read("stress", rel)
			if err != nil {
				t.Fatalf("final Read %s: %v", rel, err)
			}
			if !bytes.Equal(data, contentFor(g, j)) || meta.ETag != hexSHA(data) {
				t.Fatalf("final content/etag mismatch for %s", rel)
			}
		}
	}

	// Rebuild from SQLite: every committed write must be present and the
	// generation must be recovered from the branch head/commit chain.
	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	m2 := openFreshManager(t, dbPath)
	defer m2.Close()
	ws2, err := m2.GetWorkspace("stress")
	if err != nil {
		t.Fatalf("GetWorkspace after reopen: %v", err)
	}
	if ws2.Generation != wantGen {
		t.Fatalf("recovered generation = %d, want %d", ws2.Generation, wantGen)
	}
	for g := 0; g < writers; g++ {
		for j := 0; j < filesPerWriter; j++ {
			rel := fmt.Sprintf("g%d/f%d.txt", g, j)
			data, meta, err := m2.Read("stress", rel)
			if err != nil {
				t.Fatalf("reopened Read %s: %v", rel, err)
			}
			if !bytes.Equal(data, contentFor(g, j)) || meta.ETag != hexSHA(data) {
				t.Fatalf("reopened content/etag mismatch for %s", rel)
			}
		}
	}
}

func TestConcurrentSameFileCASAndLWW(t *testing.T) {
	m, _ := openTestManager(t)
	if _, err := m.CreateWorkspace("cas", nil); err != nil {
		t.Fatalf("create workspace: %v", err)
	}
	seed, err := m.Write("cas", "hot.txt", []byte("seed"), WriteOptions{})
	if err != nil {
		t.Fatalf("seed write: %v", err)
	}

	// Round 1: N writers race with the same If-Match ETag. Exactly one wins
	// and every loser sees precondition_failed with the winner's current_etag.
	const n = 12
	start := make(chan struct{})
	type casOutcome struct {
		content string
		res     PutResult
		err     error
	}
	outcomes := make(chan casOutcome, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			content := fmt.Sprintf("winner-%d", i)
			res, err := m.Write("cas", "hot.txt", []byte(content), WriteOptions{IfMatch: seed.ETag})
			outcomes <- casOutcome{content: content, res: res, err: err}
		}(i)
	}
	close(start)
	wg.Wait()
	close(outcomes)

	var winner *casOutcome
	losers := 0
	for o := range outcomes {
		o := o
		if o.err == nil {
			if winner != nil {
				t.Fatalf("more than one CAS winner: %q and %q", winner.content, o.content)
			}
			winner = &o
			continue
		}
		var ce *Error
		if !errors.As(o.err, &ce) || ce.Code != "precondition_failed" || ce.Status != 409 {
			t.Fatalf("loser error = %v, want 409 precondition_failed", o.err)
		}
		losers++
		// current_etag must be the winner's etag (the only committed value
		// after the seed).
		if ce.CurrentETag == "" || ce.CurrentETag == seed.ETag {
			t.Fatalf("loser current_etag = %q, want winner etag", ce.CurrentETag)
		}
	}
	if winner == nil || losers != n-1 {
		t.Fatalf("winners=%v losers=%d, want 1 winner and %d losers", winner != nil, losers, n-1)
	}
	winETag := hexSHA([]byte(winner.content))
	if winner.res.ETag != winETag {
		t.Fatalf("winner etag = %s, want %s", winner.res.ETag, winETag)
	}
	data, meta, err := m.Read("cas", "hot.txt")
	if err != nil || string(data) != winner.content || meta.ETag != winETag {
		t.Fatalf("final after CAS: content=%q etag=%s err=%v", data, meta.ETag, err)
	}
	ws, _ := m.GetWorkspace("cas")
	if ws.Generation != 3 {
		t.Fatalf("generation after CAS round = %d, want 3", ws.Generation)
	}

	// Verify each loser's current_etag equals the winner's etag by re-running
	// with a stale etag after the fact.
	_, err = m.Write("cas", "hot.txt", []byte("stale"), WriteOptions{IfMatch: seed.ETag})
	wantErr(t, err, 409, "precondition_failed")
	var ce *Error
	errors.As(err, &ce)
	if ce.CurrentETag != winETag {
		t.Fatalf("stale write current_etag = %s, want %s", ce.CurrentETag, winETag)
	}

	// Round 2: unconditional writers (last-writer-wins) with concurrent
	// readers validating content/etag consistency.
	const lwwWriters = 8
	const writesEach = 5
	valid := make(map[string]bool)
	var mu sync.Mutex
	for g := 0; g < lwwWriters; g++ {
		for i := 0; i < writesEach; i++ {
			valid[fmt.Sprintf("lww-%d-%d", g, i)] = true
		}
	}
	var stop atomic.Bool
	var rwg sync.WaitGroup
	rerr := make(chan error, 4)
	for r := 0; r < 4; r++ {
		rwg.Add(1)
		go func(r int) {
			defer rwg.Done()
			for !stop.Load() {
				data, meta, err := m.Read("cas", "hot.txt")
				if err != nil {
					rerr <- fmt.Errorf("reader %d: %w", r, err)
					return
				}
				if meta.ETag != hexSHA(data) || meta.Size != int64(len(data)) {
					rerr <- fmt.Errorf("reader %d: inconsistent snapshot etag=%s size=%d len=%d", r, meta.ETag, meta.Size, len(data))
					return
				}
				mu.Lock()
				ok := valid[string(data)] || string(data) == winner.content
				mu.Unlock()
				if !ok {
					rerr <- fmt.Errorf("reader %d: unexpected content %q", r, data)
					return
				}
			}
		}(r)
	}
	var wwg sync.WaitGroup
	werr := make(chan error, lwwWriters)
	for g := 0; g < lwwWriters; g++ {
		wwg.Add(1)
		go func(g int) {
			defer wwg.Done()
			for i := 0; i < writesEach; i++ {
				content := fmt.Sprintf("lww-%d-%d", g, i)
				if _, err := m.Write("cas", "hot.txt", []byte(content), WriteOptions{}); err != nil {
					werr <- fmt.Errorf("lww writer %d: %w", g, err)
					return
				}
			}
		}(g)
	}
	wwg.Wait()
	stop.Store(true)
	rwg.Wait()
	close(werr)
	close(rerr)
	for err := range werr {
		t.Fatal(err)
	}
	for err := range rerr {
		t.Fatal(err)
	}
	data, meta, err = m.Read("cas", "hot.txt")
	if err != nil {
		t.Fatalf("final LWW read: %v", err)
	}
	mu.Lock()
	ok := valid[string(data)]
	mu.Unlock()
	if !ok || meta.ETag != hexSHA(data) {
		t.Fatalf("final LWW content %q not among written values or etag mismatch", data)
	}
	ws, _ = m.GetWorkspace("cas")
	wantGen := int64(3 + lwwWriters*writesEach)
	if ws.Generation != wantGen {
		t.Fatalf("generation after LWW = %d, want %d", ws.Generation, wantGen)
	}
}

func TestConcurrentCloneWithSourceWrites(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "clone-race.db")
	m := openFreshManager(t, dbPath)
	if _, err := m.CreateWorkspace("src", nil); err != nil {
		t.Fatalf("create src: %v", err)
	}
	const nfiles = 12
	const rounds = 8
	content := func(round, i int) []byte {
		return []byte(fmt.Sprintf("v%d-file%d-%s", round, i, strings.Repeat("z", 64+i)))
	}
	for i := 0; i < nfiles; i++ {
		if _, err := m.Write("src", fmt.Sprintf("f%02d.txt", i), content(0, i), WriteOptions{}); err != nil {
			t.Fatalf("seed write %d: %v", i, err)
		}
	}

	errCh := make(chan error, 2)
	var writerWG sync.WaitGroup
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		for round := 1; round <= rounds; round++ {
			for i := 0; i < nfiles; i++ {
				if _, err := m.Write("src", fmt.Sprintf("f%02d.txt", i), content(round, i), WriteOptions{}); err != nil {
					errCh <- fmt.Errorf("source write round %d file %d: %w", round, i, err)
					return
				}
			}
		}
	}()

	const clones = 10
	cloneNames := make([]string, 0, clones)
	var cloneWG sync.WaitGroup
	cloneWG.Add(1)
	go func() {
		defer cloneWG.Done()
		for c := 0; c < clones; c++ {
			name := fmt.Sprintf("c%d", c)
			if _, err := m.CloneWorkspace("src", name); err != nil {
				errCh <- fmt.Errorf("clone %s: %w", name, err)
				return
			}
			info, err := m.GetWorkspace(name)
			if err != nil || info.Generation != 1 {
				errCh <- fmt.Errorf("clone %s info=%+v err=%v", name, info, err)
				return
			}
			// Snapshot must be readable and internally valid even while the
			// source keeps committing.
			for i := 0; i < nfiles; i++ {
				rel := fmt.Sprintf("f%02d.txt", i)
				data, meta, err := m.Read(name, rel)
				if err != nil {
					errCh <- fmt.Errorf("clone %s read %s: %w", name, rel, err)
					return
				}
				if meta.ETag != hexSHA(data) {
					errCh <- fmt.Errorf("clone %s %s etag mismatch", name, rel)
					return
				}
				matched := false
				for r := 0; r <= rounds; r++ {
					if bytes.Equal(data, content(r, i)) {
						matched = true
						break
					}
				}
				if !matched {
					errCh <- fmt.Errorf("clone %s %s has unexpected content %q", name, rel, data)
					return
				}
			}
		}
	}()
	cloneWG.Wait()
	cloneNames = append(cloneNames, func() []string {
		out := make([]string, clones)
		for i := range out {
			out[i] = fmt.Sprintf("c%d", i)
		}
		return out
	}()...)
	writerWG.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// Record clone contents, then mutate one clone and verify the source and
	// other clones are independent.
	before := make(map[string][]byte)
	for _, name := range cloneNames {
		data, _, err := m.Read(name, "f00.txt")
		if err != nil {
			t.Fatalf("read %s/f00.txt: %v", name, err)
		}
		before[name] = data
	}
	srcData, _, err := m.Read("src", "f00.txt")
	if err != nil || !bytes.Equal(srcData, content(rounds, 0)) {
		t.Fatalf("source final f00 = %q err=%v, want %q", srcData, err, content(rounds, 0))
	}
	for _, name := range cloneNames {
		data, _, err := m.Read(name, "f00.txt")
		if err != nil || !bytes.Equal(data, before[name]) {
			t.Fatalf("clone %s f00 changed after source writes: %q vs %q err=%v", name, data, before[name], err)
		}
	}
	if _, err := m.Write("c0", "f00.txt", []byte("clone-modified"), WriteOptions{}); err != nil {
		t.Fatalf("write to clone: %v", err)
	}
	if data, _, _ := m.Read("src", "f00.txt"); !bytes.Equal(data, content(rounds, 0)) {
		t.Fatalf("source changed by clone write: %q", data)
	}
	if data, _, _ := m.Read("c1", "f00.txt"); !bytes.Equal(data, before["c1"]) {
		t.Fatalf("c1 changed by c0 write: %q", data)
	}
	ws, _ := m.GetWorkspace("src")
	if ws.Generation != int64(1+nfiles*(rounds+1)) {
		t.Fatalf("source generation = %d, want %d", ws.Generation, int64(1+nfiles*(rounds+1)))
	}

	// Rebuild all workspaces from SQLite and verify clones still resolve
	// objects through the source object namespace.
	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	m2 := openFreshManager(t, dbPath)
	defer m2.Close()
	for _, name := range cloneNames {
		data, meta, err := m2.Read(name, "f00.txt")
		if err != nil {
			t.Fatalf("reopened read %s/f00.txt: %v", name, err)
		}
		if name == "c0" {
			if string(data) != "clone-modified" || meta.ETag != hexSHA(data) {
				t.Fatalf("reopened c0 f00 = %q etag=%s", data, meta.ETag)
			}
		} else if !bytes.Equal(data, before[name]) {
			t.Fatalf("reopened %s f00 = %q, want %q", name, data, before[name])
		}
		for i := 1; i < nfiles; i++ {
			data, _, err := m2.Read(name, fmt.Sprintf("f%02d.txt", i))
			if err != nil {
				t.Fatalf("reopened read %s f%02d: %v", name, i, err)
			}
			matched := false
			for r := 0; r <= rounds; r++ {
				if bytes.Equal(data, content(r, i)) {
					matched = true
					break
				}
			}
			if !matched {
				t.Fatalf("reopened %s f%02d has unexpected content", name, i)
			}
		}
	}
	if data, _, err := m2.Read("src", "f00.txt"); err != nil || !bytes.Equal(data, content(rounds, 0)) {
		t.Fatalf("reopened source f00 = %q err=%v", data, err)
	}
	// Orphan-free sanity: temp db files exist on disk.
	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("db file missing: %v", err)
	}
}
