package core

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"agentfs/pkg/storage"
)

func openTestSQL(t *testing.T, dbPath string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("PRAGMA busy_timeout = 10000"); err != nil {
		_ = db.Close()
		t.Fatalf("busy_timeout: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func blobSizes(t *testing.T, db *sql.DB, ns string) map[string]int64 {
	t.Helper()
	rows, err := db.Query(`SELECT hash, length(data) FROM objects WHERE ns = ? AND kind = 'blob'`, ns)
	if err != nil {
		t.Fatalf("query blobs: %v", err)
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var h string
		var n int64
		if err := rows.Scan(&h, &n); err != nil {
			t.Fatal(err)
		}
		out[h] = n
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func treeHashSet(t *testing.T, db *sql.DB, ns string) map[string]bool {
	t.Helper()
	rows, err := db.Query(`SELECT hash FROM objects WHERE ns = ? AND kind = 'tree'`, ns)
	if err != nil {
		t.Fatalf("query trees: %v", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			t.Fatal(err)
		}
		out[h] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func deterministicData(seed int64, n int) []byte {
	r := rand.New(rand.NewSource(seed))
	b := make([]byte, n)
	_, _ = r.Read(b)
	return b
}

func entryOf(t *testing.T, m *Manager, wsID, rel string) *Entry {
	t.Helper()
	w := mustWorkspace(t, m, wsID)
	w.mu.RLock()
	_, e, err := resolvePath(w.root, rel, true)
	w.mu.RUnlock()
	if err != nil || e == nil {
		t.Fatalf("resolve %s: e=%v err=%v", rel, e, err)
	}
	cp := *e
	return &cp
}

func TestSmallFileBoundaryAndNoInlineChunks(t *testing.T) {
	m, dbPath := openTestManager(t)
	if _, err := m.CreateWorkspace("w1", nil); err != nil {
		t.Fatal(err)
	}

	// 0 bytes: single empty blob.
	if _, err := m.Write("w1", "empty.bin", []byte{}, WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	e := entryOf(t, m, "w1", "empty.bin")
	if e.BlobHash == "" || e.BlobHash != sha256Hex(nil) || e.ManifestHash != "" || len(e.Chunks) != 0 || e.ContentHash != e.BlobHash || e.Size != 0 {
		t.Fatalf("empty entry = %+v", e)
	}
	if data, meta, err := m.Read("w1", "empty.bin"); err != nil || len(data) != 0 || meta.Size != 0 {
		t.Fatalf("empty read = %q meta=%+v err=%v", data, meta, err)
	}

	// Exactly 256KiB: single blob.
	exactData := deterministicData(1, SmallFileThreshold)
	if _, err := m.Write("w1", "exact.bin", exactData, WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	e = entryOf(t, m, "w1", "exact.bin")
	if e.BlobHash == "" || e.BlobHash != sha256Hex(exactData) || e.ManifestHash != "" || len(e.Chunks) != 0 {
		t.Fatalf("exact threshold entry = %+v", e)
	}
	if data, _, err := m.Read("w1", "exact.bin"); err != nil || !bytes.Equal(data, exactData) {
		t.Fatalf("exact read mismatch err=%v", err)
	}

	// 256KiB + 1: manifest v2, no inline chunks.
	overData := deterministicData(2, SmallFileThreshold+1)
	if _, err := m.Write("w1", "over.bin", overData, WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	e = entryOf(t, m, "w1", "over.bin")
	if e.BlobHash != "" || e.ManifestHash == "" || len(e.Chunks) != 0 {
		t.Fatalf("over threshold entry = %+v", e)
	}
	w := mustWorkspace(t, m, "w1")
	man, err := w.loadManifest(e.ManifestHash, e.Name)
	if err != nil {
		t.Fatalf("loadManifest: %v", err)
	}
	if man.Version != 2 || man.Size != int64(len(overData)) || man.SHA256 != sha256Hex(overData) {
		t.Fatalf("manifest = %+v", man)
	}
	var sum int64
	for _, c := range man.Chunks {
		sum += c.Size
		if c.Size <= 0 || c.Size > CDCMax {
			t.Fatalf("chunk size %d out of bounds", c.Size)
		}
	}
	if sum != man.Size || len(man.Chunks) < 2 {
		t.Fatalf("manifest chunks=%d sum=%d size=%d", len(man.Chunks), sum, man.Size)
	}
	if data, _, err := m.Read("w1", "over.bin"); err != nil || !bytes.Equal(data, overData) {
		t.Fatalf("over read mismatch err=%v", err)
	}

	// New tree JSON must never contain inline "chunks".
	treeData, _ := w.root.encode()
	if strings.Contains(string(treeData), `"chunks"`) {
		t.Fatalf("new tree JSON embeds chunks: %s", treeData)
	}
	db := openTestSQL(t, dbPath)
	rows, err := db.Query(`SELECT data FROM objects WHERE ns = 'w1' AND kind = 'tree'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), `"chunks"`) {
			t.Fatalf("persisted new tree embeds chunks: %s", raw)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestCDCDedupAfterHeadInsert(t *testing.T) {
	m, dbPath := openTestManager(t)
	if _, err := m.CreateWorkspace("w1", nil); err != nil {
		t.Fatal(err)
	}
	// 16MB deterministic pseudo-random data with repeated text patterns mixed in.
	aData := deterministicData(42, 16<<20)
	pattern := bytes.Repeat([]byte("agentfs repeated text pattern 0123456789 "), 1024)
	for off := 512 << 10; off+len(pattern) <= len(aData); off += 1 << 20 {
		copy(aData[off:], pattern)
	}

	if _, err := m.Write("w1", "a.bin", aData, WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	db := openTestSQL(t, dbPath)
	before := blobSizes(t, db, "w1")
	var beforeBytes int64
	for _, n := range before {
		beforeBytes += n
	}

	insert := deterministicData(99, 1024)
	bData := make([]byte, 0, len(aData)+len(insert))
	bData = append(bData, insert...)
	bData = append(bData, aData...)
	res, err := m.Write("w1", "b.bin", bData, WriteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.ETag != sha256Hex(bData) {
		t.Fatalf("b.bin etag mismatch")
	}
	after := blobSizes(t, db, "w1")
	var newBlobBytes int64
	newCount := 0
	for h, n := range after {
		if _, ok := before[h]; !ok {
			newBlobBytes += n
			newCount++
		}
	}
	ratio := float64(newBlobBytes) / float64(len(aData))
	t.Logf("CDC dedup: new blob objects=%d new blob bytes=%d ratio=%.4f%%", newCount, newBlobBytes, ratio*100)
	if ratio >= 0.05 {
		t.Fatalf("new blob bytes %d is %.2f%% of original %d, want < 5%%", newBlobBytes, ratio*100, len(aData))
	}
	got, meta, err := m.Read("w1", "b.bin")
	if err != nil || !bytes.Equal(got, bData) || meta.ETag != res.ETag {
		t.Fatalf("b.bin read mismatch err=%v", err)
	}
}

func TestTreeWriteAmplification(t *testing.T) {
	m, dbPath := openTestManager(t)
	if _, err := m.CreateWorkspace("treeamp", nil); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	content := []byte("x")
	contentHash := sha256Hex(content)
	fileEntry := func(name string) *Entry {
		return &Entry{
			Name:        name,
			Type:        TypeFile,
			Mode:        0o644,
			Mtime:       now,
			Size:        1,
			BlobHash:    contentHash,
			ContentHash: contentHash,
		}
	}
	root := newTree()
	const groups = 40
	const subdirs = 50 // 2000 directories total
	for i := 0; i < groups; i++ {
		d := newTree()
		for j := 0; j < subdirs; j++ {
			// Unique file names keep every directory tree hash distinct.
			fname := fmt.Sprintf("f%d_%d.txt", i, j)
			sd := newTree().withEntry(fname, fileEntry(fname))
			d = d.withEntry(fmt.Sprintf("s%d", j), &Entry{
				Name:  fmt.Sprintf("s%d", j),
				Type:  TypeDir,
				Mode:  0o755,
				Mtime: now,
				Dir:   sd,
			})
		}
		root = root.withEntry(fmt.Sprintf("d%d", i), &Entry{
			Name:  fmt.Sprintf("d%d", i),
			Type:  TypeDir,
			Mode:  0o755,
			Mtime: now,
			Dir:   d,
		})
	}
	w := mustWorkspace(t, m, "treeamp")
	w.mu.Lock()
	err := w.commitLocked(root, []pendingObject{{hash: contentHash, kind: storage.KindBlob, data: content}})
	w.mu.Unlock()
	if err != nil {
		t.Fatalf("initial bulk commit: %v", err)
	}

	db := openTestSQL(t, dbPath)
	before := treeHashSet(t, db, "treeamp")
	if len(before) < groups*subdirs {
		t.Fatalf("initial tree objects = %d, want >= %d", len(before), groups*subdirs)
	}
	rel := "d17/s23/f17_23.txt"
	if _, err := m.Write("treeamp", rel, []byte("changed"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	after := treeHashSet(t, db, "treeamp")
	newTrees := 0
	for h := range after {
		if !before[h] {
			newTrees++
		}
	}
	depth := strings.Count(rel, "/")
	t.Logf("tree write amplification: path depth=%d new tree objects=%d", depth, newTrees)
	if newTrees == 0 || newTrees > depth+2 || newTrees >= 10 {
		t.Fatalf("new tree objects = %d, want <= depth+2 (%d) and < 10", newTrees, depth+2)
	}
}

func TestRangeReadCorrectnessAndAmplification(t *testing.T) {
	m, dbPath := openTestManager(t)
	if _, err := m.CreateWorkspace("rng", nil); err != nil {
		t.Fatal(err)
	}
	const bigSize = 32<<20 + 12345
	data := deterministicData(777, bigSize)
	res, err := m.Write("rng", "big.bin", data, WriteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	e := entryOf(t, m, "rng", "big.bin")
	w := mustWorkspace(t, m, "rng")
	man, err := w.loadManifest(e.ManifestHash, e.Name)
	if err != nil {
		t.Fatal(err)
	}
	if len(man.Chunks) < 50 {
		t.Fatalf("expected many CDC chunks, got %d", len(man.Chunks))
	}

	check := func(offset, length int64, want []byte) {
		t.Helper()
		got, meta, err := m.ReadRange("rng", "big.bin", offset, length)
		if err != nil {
			t.Fatalf("ReadRange(%d,%d): %v", offset, length, err)
		}
		if meta.Size != int64(len(data)) || meta.ETag != res.ETag {
			t.Fatalf("ReadRange meta = %+v", meta)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("ReadRange(%d,%d) mismatch: got %d bytes want %d", offset, length, len(got), len(want))
		}
	}

	// Cross the first chunk boundary.
	b0 := man.Chunks[0].Size
	check(b0-100, 200, data[b0-100:b0+100])
	// Exact chunk boundary and inside a later chunk.
	check(b0, 1, data[b0:b0+1])
	check(b0, man.Chunks[1].Size, data[b0:b0+man.Chunks[1].Size])
	// Tail clamped to EOF.
	check(int64(len(data))-500, 1000, data[len(data)-500:])
	// Empty cases.
	for _, tc := range []struct{ off, length int64 }{
		{int64(len(data)), 100},
		{int64(len(data)) + 1, 100},
		{123, 0},
		{0, 0},
	} {
		got, meta, err := m.ReadRange("rng", "big.bin", tc.off, tc.length)
		if err != nil || len(got) != 0 || meta.Size != int64(len(data)) {
			t.Fatalf("ReadRange(%d,%d) = %d bytes meta=%+v err=%v", tc.off, tc.length, len(got), meta, err)
		}
	}
	// Negative offset/length -> 400.
	_, _, err = m.ReadRange("rng", "big.bin", -1, 10)
	wantErr(t, err, 400, "invalid_range")
	_, _, err = m.ReadRange("rng", "big.bin", 0, -1)
	wantErr(t, err, 400, "invalid_range")
	// Random ranges match full slicing.
	r := rand.New(rand.NewSource(5))
	for i := 0; i < 20; i++ {
		off := r.Int63n(int64(len(data)))
		n := int64(1 + r.Intn(5000))
		end := off + n
		if end > int64(len(data)) {
			end = int64(len(data))
		}
		check(off, n, data[off:end])
	}

	// Single-blob small file range.
	small := []byte("0123456789abcdef")
	if _, err := m.Write("rng", "small.bin", small, WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		off, length int64
		want        []byte
	}{
		{3, 5, small[3:8]},
		{10, 100, small[10:]},
		{16, 5, []byte{}},
		{0, 0, []byte{}},
	} {
		got, meta, err := m.ReadRange("rng", "small.bin", tc.off, tc.length)
		if err != nil || !bytes.Equal(got, tc.want) || meta.Size != int64(len(small)) {
			t.Fatalf("small ReadRange(%d,%d) = %q meta=%+v err=%v", tc.off, tc.length, got, meta, err)
		}
	}

	// Read amplification: 4KB inside a middle chunk fetches only that chunk.
	mid := len(man.Chunks) / 2
	var chunkStart int64
	for i := 0; i < mid; i++ {
		chunkStart += man.Chunks[i].Size
	}
	off := chunkStart + 100
	m.ResetReadStats()
	got, _, err := m.ReadRange("rng", "big.bin", off, 4096)
	if err != nil || !bytes.Equal(got, data[off:off+4096]) {
		t.Fatalf("amplification ReadRange mismatch err=%v", err)
	}
	blobBytes := m.BlobReadBytes()
	totalBytes := m.ObjectReadBytes()
	t.Logf("range 4KB read: blob bytes fetched=%d total object bytes=%d", blobBytes, totalBytes)
	if blobBytes >= 300*1024 {
		t.Fatalf("Range 4KB fetched %d blob bytes, want < 300KB", blobBytes)
	}
	if blobBytes < 4096 {
		t.Fatalf("blob bytes fetched = %d, want >= 4096", blobBytes)
	}

	// Tamper a chunk blob in SQLite and verify integrity errors on ReadRange.
	tamperHash := man.Chunks[1].Hash
	orig, ok, err := m.Store().GetObject("rng", tamperHash)
	if err != nil || !ok {
		t.Fatalf("get tamper target: ok=%v err=%v", ok, err)
	}
	corrupt := append([]byte(nil), orig.Data...)
	corrupt[0] ^= 0xff
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	db := openTestSQL(t, dbPath)
	if _, err := db.Exec(`UPDATE objects SET data = ? WHERE ns = 'rng' AND hash = ?`, corrupt, tamperHash); err != nil {
		t.Fatalf("tamper update: %v", err)
	}
	_ = db.Close()
	st2, err := storage.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	m2, err := NewManager(st2)
	if err != nil {
		_ = st2.Close()
		t.Fatal(err)
	}
	defer m2.Close()
	_, _, err = m2.ReadRange("rng", "big.bin", man.Chunks[0].Size+10, 100)
	if err == nil || !strings.Contains(err.Error(), "integrity") {
		t.Fatalf("tampered chunk ReadRange err = %v, want integrity error", err)
	}
	if _, _, err := m2.Read("rng", "big.bin"); err == nil {
		t.Fatal("tampered chunk full Read should fail")
	}
}

func TestLegacyFormatsReadAndRangeAfterReopen(t *testing.T) {
	m, dbPath := openTestManager(t)
	if _, err := m.CreateWorkspace("legacy", nil); err != nil {
		t.Fatal(err)
	}
	inlineData := deterministicData(11, ChunkSize+12345)
	manifestData := deterministicData(22, ChunkSize+9999)

	chunkHashes := func(data []byte) []string {
		var out []string
		for off := 0; off < len(data); off += ChunkSize {
			end := off + ChunkSize
			if end > len(data) {
				end = len(data)
			}
			out = append(out, sha256Hex(data[off:end]))
		}
		return out
	}
	inlineChunks := chunkHashes(inlineData)
	manifestChunks := chunkHashes(manifestData)
	manifest := manifestObj{
		Size:   int64(len(manifestData)),
		SHA256: sha256Hex(manifestData),
		Chunks: manifestChunks,
	}
	manifestRaw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	manifestHash := hashDomain("meta", manifestRaw)

	// Hand-build an old-style tree JSON with inline "chunks" and a v1 manifest
	// entry (no blob_hash / manifest_hash differences).
	tj := treeJSON{Entries: []treeEntryJSON{
		{
			Name:        "inline.bin",
			Type:        TypeFile,
			Mode:        0o644,
			Mtime:       100,
			Size:        int64(len(inlineData)),
			Chunks:      inlineChunks,
			ContentHash: sha256Hex(inlineData),
		},
		{
			Name:         "manifest.bin",
			Type:         TypeFile,
			Mode:         0o644,
			Mtime:        100,
			Size:         int64(len(manifestData)),
			ManifestHash: manifestHash,
			ContentHash:  sha256Hex(manifestData),
		},
	}}
	treeRaw, err := json.Marshal(tj)
	if err != nil {
		t.Fatal(err)
	}
	treeHash := hashDomain("tree", treeRaw)

	// Persist legacy objects and point the branch/meta at the legacy root.
	oldHead, ok, err := m.Store().GetBranch("legacy", BranchMain)
	if err != nil || !ok {
		t.Fatalf("get branch ok=%v err=%v", ok, err)
	}
	metaObj, ok, err := m.Store().GetObject("legacy", storage.MetaHash)
	if err != nil || !ok {
		t.Fatalf("get meta ok=%v err=%v", ok, err)
	}
	var meta wsMeta
	if err := json.Unmarshal(metaObj.Data, &meta); err != nil {
		t.Fatal(err)
	}
	newGen := meta.Generation + 1
	commitRaw, _ := json.Marshal(commitObj{Parent: oldHead, Tree: treeHash, Generation: newGen})
	commitHash := hashDomain("commit", commitRaw)
	meta.Generation = newGen
	meta.TreeHash = treeHash
	meta.Head = commitHash
	meta.ParentCommit = oldHead
	metaRaw, _ := json.Marshal(meta)

	err = m.Store().WithTx("legacy", func(tx *storage.Tx) error {
		putBlobs := func(data []byte, hashes []string) error {
			for i, h := range hashes {
				off := i * ChunkSize
				end := off + ChunkSize
				if end > len(data) {
					end = len(data)
				}
				if _, err := tx.PutObjectIfAbsent(storage.Object{Hash: h, Kind: storage.KindBlob, Data: data[off:end]}); err != nil {
					return err
				}
			}
			return nil
		}
		if err := putBlobs(inlineData, inlineChunks); err != nil {
			return err
		}
		if err := putBlobs(manifestData, manifestChunks); err != nil {
			return err
		}
		if _, err := tx.PutObjectIfAbsent(storage.Object{Hash: manifestHash, Kind: storage.KindMeta, Data: manifestRaw}); err != nil {
			return err
		}
		if _, err := tx.PutObjectIfAbsent(storage.Object{Hash: treeHash, Kind: storage.KindTree, Data: treeRaw}); err != nil {
			return err
		}
		if _, err := tx.PutObjectIfAbsent(storage.Object{Hash: commitHash, Kind: storage.KindCommit, Data: commitRaw}); err != nil {
			return err
		}
		if err := tx.PutObject(storage.Object{Hash: storage.MetaHash, Kind: storage.KindMeta, Data: metaRaw}); err != nil {
			return err
		}
		swapped, err := tx.CASBranch(BranchMain, oldHead, commitHash)
		if err != nil {
			return err
		}
		if !swapped {
			return errBranchCAS
		}
		return nil
	})
	if err != nil {
		t.Fatalf("persist legacy objects: %v", err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}

	st2, err := storage.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	m2, err := NewManager(st2)
	if err != nil {
		_ = st2.Close()
		t.Fatal(err)
	}
	defer m2.Close()

	// loadTree still populates legacy Entry.Chunks for old inline data.
	ie := entryOf(t, m2, "legacy", "inline.bin")
	if len(ie.Chunks) != len(inlineChunks) || ie.BlobHash != "" || ie.ManifestHash != "" {
		t.Fatalf("legacy inline entry = %+v", ie)
	}
	me := entryOf(t, m2, "legacy", "manifest.bin")
	if me.ManifestHash != manifestHash || len(me.Chunks) != 0 {
		t.Fatalf("legacy manifest entry = %+v", me)
	}

	for _, tc := range []struct {
		path string
		data []byte
	}{
		{"inline.bin", inlineData},
		{"manifest.bin", manifestData},
	} {
		got, meta, err := m2.Read("legacy", tc.path)
		if err != nil || !bytes.Equal(got, tc.data) || meta.ETag != sha256Hex(tc.data) {
			t.Fatalf("legacy full Read %s mismatch err=%v", tc.path, err)
		}
		ranges := []struct{ off, length int64 }{
			{0, int64(len(tc.data))},
			{100, 500},
			{ChunkSize - 100, 200}, // crosses the legacy 4MiB chunk boundary
			{int64(len(tc.data)) - 300, 1000},
			{int64(len(tc.data)), 10},
			{10, 0},
		}
		for _, rg := range ranges {
			got, meta, err := m2.ReadRange("legacy", tc.path, rg.off, rg.length)
			if err != nil {
				t.Fatalf("legacy ReadRange %s (%d,%d): %v", tc.path, rg.off, rg.length, err)
			}
			if meta.Size != int64(len(tc.data)) {
				t.Fatalf("legacy ReadRange meta size = %d want %d", meta.Size, len(tc.data))
			}
			want := tc.data[rg.off:min64(rg.off+rg.length, int64(len(tc.data)))]
			if !bytes.Equal(got, want) {
				t.Fatalf("legacy ReadRange %s (%d,%d) mismatch got=%d want=%d", tc.path, rg.off, rg.length, len(got), len(want))
			}
		}
	}
}

// TestLegacyInlineChunksSurviveDirectoryReencode is a regression test for old
// inline-chunks entries (only Entry.Chunks set, no BlobHash/ManifestHash): when
// a sibling in the same directory changes (or the inline file's mode changes),
// re-encoding the directory must keep the legacy chunks array so the file is
// still readable after a restart.
func TestLegacyInlineChunksSurviveDirectoryReencode(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, m *Manager)
		verify func(t *testing.T, m *Manager)
	}{
		{
			name: "sibling-write",
			mutate: func(t *testing.T, m *Manager) {
				t.Helper()
				if _, err := m.Write("legacy", "dir/sibling.txt", []byte("updated sibling"), WriteOptions{}); err != nil {
					t.Fatalf("Write sibling: %v", err)
				}
			},
			verify: func(t *testing.T, m *Manager) {
				t.Helper()
				got, _, err := m.Read("legacy", "dir/sibling.txt")
				if err != nil || string(got) != "updated sibling" {
					t.Fatalf("sibling after restart = %q err=%v", got, err)
				}
			},
		},
		{
			name: "setattr-mode",
			mutate: func(t *testing.T, m *Manager) {
				t.Helper()
				mode := uint32(0o600)
				if err := m.SetAttr("legacy", "dir/inline.bin", SetAttrOptions{Mode: &mode}); err != nil {
					t.Fatalf("SetAttr mode: %v", err)
				}
			},
			verify: func(t *testing.T, m *Manager) {
				t.Helper()
				_, meta, err := m.Read("legacy", "dir/inline.bin")
				if err != nil || meta.Mode != "0600" {
					t.Fatalf("inline meta after restart = %+v err=%v", meta, err)
				}
			},
		},
	}
	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, dbPath := openTestManager(t)
			if _, err := m.CreateWorkspace("legacy", nil); err != nil {
				t.Fatal(err)
			}
			data := deterministicData(int64(200+idx), ChunkSize+12345)
			inlineChunks := make([]string, 0, 2)
			for off := 0; off < len(data); off += ChunkSize {
				end := off + ChunkSize
				if end > len(data) {
					end = len(data)
				}
				inlineChunks = append(inlineChunks, sha256Hex(data[off:end]))
			}
			if len(inlineChunks) != 2 {
				t.Fatalf("expected 2 legacy chunks, got %d", len(inlineChunks))
			}
			sibling := []byte("old sibling")
			siblingHash := sha256Hex(sibling)

			dirTJ := treeJSON{Entries: []treeEntryJSON{
				{
					Name:        "inline.bin",
					Type:        TypeFile,
					Mode:        0o644,
					Mtime:       100,
					Size:        int64(len(data)),
					Chunks:      inlineChunks,
					ContentHash: sha256Hex(data),
				},
				{
					Name:        "sibling.txt",
					Type:        TypeFile,
					Mode:        0o644,
					Mtime:       100,
					Size:        int64(len(sibling)),
					BlobHash:    siblingHash,
					ContentHash: siblingHash,
				},
			}}
			dirRaw, err := json.Marshal(dirTJ)
			if err != nil {
				t.Fatal(err)
			}
			dirHash := hashDomain("tree", dirRaw)
			rootTJ := treeJSON{Entries: []treeEntryJSON{
				{
					Name:     "dir",
					Type:     TypeDir,
					Mode:     0o755,
					Mtime:    100,
					TreeHash: dirHash,
				},
			}}
			rootRaw, err := json.Marshal(rootTJ)
			if err != nil {
				t.Fatal(err)
			}
			rootHash := hashDomain("tree", rootRaw)

			oldHead, ok, err := m.Store().GetBranch("legacy", BranchMain)
			if err != nil || !ok {
				t.Fatalf("get branch ok=%v err=%v", ok, err)
			}
			metaObj, ok, err := m.Store().GetObject("legacy", storage.MetaHash)
			if err != nil || !ok {
				t.Fatalf("get meta ok=%v err=%v", ok, err)
			}
			var wsMetaDoc wsMeta
			if err := json.Unmarshal(metaObj.Data, &wsMetaDoc); err != nil {
				t.Fatal(err)
			}
			newGen := wsMetaDoc.Generation + 1
			commitRaw, _ := json.Marshal(commitObj{Parent: oldHead, Tree: rootHash, Generation: newGen})
			commitHash := hashDomain("commit", commitRaw)
			wsMetaDoc.Generation = newGen
			wsMetaDoc.TreeHash = rootHash
			wsMetaDoc.Head = commitHash
			wsMetaDoc.ParentCommit = oldHead
			metaRaw, _ := json.Marshal(wsMetaDoc)

			err = m.Store().WithTx("legacy", func(tx *storage.Tx) error {
				for i, h := range inlineChunks {
					off := i * ChunkSize
					end := off + ChunkSize
					if end > len(data) {
						end = len(data)
					}
					if _, err := tx.PutObjectIfAbsent(storage.Object{Hash: h, Kind: storage.KindBlob, Data: data[off:end]}); err != nil {
						return err
					}
				}
				if _, err := tx.PutObjectIfAbsent(storage.Object{Hash: siblingHash, Kind: storage.KindBlob, Data: sibling}); err != nil {
					return err
				}
				if _, err := tx.PutObjectIfAbsent(storage.Object{Hash: dirHash, Kind: storage.KindTree, Data: dirRaw}); err != nil {
					return err
				}
				if _, err := tx.PutObjectIfAbsent(storage.Object{Hash: rootHash, Kind: storage.KindTree, Data: rootRaw}); err != nil {
					return err
				}
				if _, err := tx.PutObjectIfAbsent(storage.Object{Hash: commitHash, Kind: storage.KindCommit, Data: commitRaw}); err != nil {
					return err
				}
				if err := tx.PutObject(storage.Object{Hash: storage.MetaHash, Kind: storage.KindMeta, Data: metaRaw}); err != nil {
					return err
				}
				swapped, err := tx.CASBranch(BranchMain, oldHead, commitHash)
				if err != nil {
					return err
				}
				if !swapped {
					return errBranchCAS
				}
				return nil
			})
			if err != nil {
				t.Fatalf("persist legacy objects: %v", err)
			}
			if err := m.Close(); err != nil {
				t.Fatal(err)
			}

			// First NewManager reopen: legacy inline file must be readable.
			st1, err := storage.Open(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			m1, err := NewManager(st1)
			if err != nil {
				_ = st1.Close()
				t.Fatal(err)
			}
			if got, meta, err := m1.Read("legacy", "dir/inline.bin"); err != nil || !bytes.Equal(got, data) || meta.ETag != sha256Hex(data) {
				_ = m1.Close()
				t.Fatalf("initial legacy read after reopen mismatch err=%v", err)
			}
			tc.mutate(t, m1)

			// The re-encoded directory tree object must still carry the legacy
			// chunks array for inline.bin.
			w1 := mustWorkspace(t, m1, "legacy")
			w1.mu.RLock()
			_, dirEntry, err := resolvePath(w1.root, "dir", true)
			var newDirHash string
			if err == nil && dirEntry != nil && dirEntry.Dir != nil {
				_, newDirHash = dirEntry.Dir.encode()
			}
			w1.mu.RUnlock()
			if err != nil || dirEntry == nil || newDirHash == "" {
				_ = m1.Close()
				t.Fatalf("resolve dir after mutate: entry=%v err=%v", dirEntry, err)
			}
			dirObj, ok, err := m1.Store().GetObject("legacy", newDirHash)
			if err != nil || !ok || dirObj.Kind != storage.KindTree {
				_ = m1.Close()
				t.Fatalf("new dir tree object missing ok=%v err=%v", ok, err)
			}
			var newDirTJ treeJSON
			if err := json.Unmarshal(dirObj.Data, &newDirTJ); err != nil {
				_ = m1.Close()
				t.Fatalf("decode new dir tree: %v", err)
			}
			foundInline := false
			for _, row := range newDirTJ.Entries {
				if row.Name != "inline.bin" {
					continue
				}
				foundInline = true
				if len(row.Chunks) != len(inlineChunks) {
					_ = m1.Close()
					t.Fatalf("re-encoded inline entry chunks = %v, want %v", row.Chunks, inlineChunks)
				}
				for i := range inlineChunks {
					if row.Chunks[i] != inlineChunks[i] {
						_ = m1.Close()
						t.Fatalf("re-encoded inline chunk[%d] = %s, want %s", i, row.Chunks[i], inlineChunks[i])
					}
				}
			}
			if !foundInline {
				_ = m1.Close()
				t.Fatalf("inline.bin missing from re-encoded dir tree: %s", dirObj.Data)
			}
			if err := m1.Close(); err != nil {
				t.Fatal(err)
			}

			// Second NewManager reopen: full Read and cross-chunk ReadRange.
			st2, err := storage.Open(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			m2, err := NewManager(st2)
			if err != nil {
				_ = st2.Close()
				t.Fatal(err)
			}
			defer m2.Close()

			e := entryOf(t, m2, "legacy", "dir/inline.bin")
			if e.BlobHash != "" || e.ManifestHash != "" || len(e.Chunks) != len(inlineChunks) || e.ContentHash != sha256Hex(data) {
				t.Fatalf("legacy inline entry after restart = %+v", e)
			}
			got, meta, err := m2.Read("legacy", "dir/inline.bin")
			if err != nil || !bytes.Equal(got, data) || meta.ETag != sha256Hex(data) || meta.Size != int64(len(data)) {
				t.Fatalf("full Read after restart mismatch err=%v", err)
			}
			crossOff := int64(ChunkSize - 100)
			part, meta, err := m2.ReadRange("legacy", "dir/inline.bin", crossOff, 200)
			if err != nil || !bytes.Equal(part, data[crossOff:crossOff+200]) || meta.Size != int64(len(data)) || meta.ETag != sha256Hex(data) {
				t.Fatalf("cross-chunk ReadRange after restart mismatch err=%v", err)
			}
			tailOff := int64(len(data) - 300)
			tail, meta, err := m2.ReadRange("legacy", "dir/inline.bin", tailOff, 1000)
			if err != nil || !bytes.Equal(tail, data[tailOff:]) || meta.Size != int64(len(data)) {
				t.Fatalf("tail ReadRange after restart mismatch err=%v", err)
			}
			tc.verify(t, m2)
		})
	}
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

func TestAppendAndTruncateAcrossThresholds(t *testing.T) {
	m, _ := openTestManager(t)
	if _, err := m.CreateWorkspace("w1", nil); err != nil {
		t.Fatal(err)
	}

	// > 256KiB (CDC manifest) then append and truncate below threshold.
	base := deterministicData(31, 300*1024)
	if _, err := m.Write("w1", "f300.bin", base, WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if e := entryOf(t, m, "w1", "f300.bin"); e.ManifestHash == "" || e.BlobHash != "" {
		t.Fatalf("300KB entry = %+v", e)
	}
	tail := deterministicData(32, 100*1024)
	res, err := m.Append("w1", "f300.bin", tail, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := append(append([]byte{}, base...), tail...)
	if res.ETag != sha256Hex(want) {
		t.Fatalf("append etag mismatch")
	}
	got, meta, err := m.Read("w1", "f300.bin")
	if err != nil || !bytes.Equal(got, want) || meta.ETag != sha256Hex(want) {
		t.Fatalf("append read mismatch err=%v", err)
	}
	if err := m.Truncate("w1", "f300.bin", 200*1024); err != nil {
		t.Fatal(err)
	}
	want = want[:200*1024]
	if e := entryOf(t, m, "w1", "f300.bin"); e.BlobHash == "" || e.ManifestHash != "" || len(e.Chunks) != 0 {
		t.Fatalf("truncated below threshold entry = %+v", e)
	}
	got, meta, err = m.Read("w1", "f300.bin")
	if err != nil || !bytes.Equal(got, want) || meta.ETag != sha256Hex(want) || meta.Size != int64(len(want)) {
		t.Fatalf("truncate read mismatch err=%v", err)
	}

	// > 4MiB (CDC manifest) append and truncate.
	bigBase := deterministicData(33, ChunkSize+5000)
	if _, err := m.Write("w1", "f4m.bin", bigBase, WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	bigTail := deterministicData(34, 300*1024)
	res, err = m.Append("w1", "f4m.bin", bigTail, nil)
	if err != nil {
		t.Fatal(err)
	}
	bigWant := append(append([]byte{}, bigBase...), bigTail...)
	if res.ETag != sha256Hex(bigWant) {
		t.Fatalf("4MiB append etag mismatch")
	}
	got, meta, err = m.Read("w1", "f4m.bin")
	if err != nil || !bytes.Equal(got, bigWant) || meta.ETag != sha256Hex(bigWant) {
		t.Fatalf("4MiB append read mismatch err=%v", err)
	}
	if err := m.Truncate("w1", "f4m.bin", ChunkSize+123); err != nil {
		t.Fatal(err)
	}
	bigWant = bigWant[:ChunkSize+123]
	got, meta, err = m.Read("w1", "f4m.bin")
	if err != nil || !bytes.Equal(got, bigWant) || meta.ETag != sha256Hex(bigWant) || meta.Size != int64(len(bigWant)) {
		t.Fatalf("4MiB truncate read mismatch err=%v", err)
	}
}
