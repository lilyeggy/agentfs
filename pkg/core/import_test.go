package core

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func importTestWriteFile(t *testing.T, path string, data []byte, mode os.FileMode, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatalf("WriteFile %s: %v", path, err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("Chmod %s: %v", path, err)
	}
	if !mtime.IsZero() {
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatalf("Chtimes %s: %v", path, err)
		}
	}
}

func importTestRepeated(seed int64, unitSize, total int) []byte {
	unit := deterministicData(seed, unitSize)
	out := make([]byte, total)
	for off := 0; off < total; off += len(unit) {
		copy(out[off:], unit)
	}
	return out
}

func importTestWantFile(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile %s: %v", path, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("file %s content mismatch: got %d bytes sha=%s want %d bytes sha=%s",
			path, len(got), sha256Hex(got), len(want), sha256Hex(want))
	}
}

func importTestCanSymlink(t *testing.T) bool {
	t.Helper()
	dir := t.TempDir()
	err := os.Symlink("target", filepath.Join(dir, "link"))
	return err == nil
}

func TestImportLocalDirBasicRoundtrip(t *testing.T) {
	m, dbPath := openTestManager(t)
	src := t.TempDir()

	small := []byte("hello import roundtrip\n")
	exact := deterministicData(101, SmallFileThreshold)
	large := importTestRepeated(102, 64*1024, SmallFileThreshold*2+12345)
	script := []byte("#!/bin/sh\necho hi\n")
	mtime := time.Unix(1700000123, 0)

	importTestWriteFile(t, filepath.Join(src, "a", "b", "c.txt"), small, 0o644, mtime)
	importTestWriteFile(t, filepath.Join(src, "exact.bin"), exact, 0o644, mtime)
	importTestWriteFile(t, filepath.Join(src, "large.bin"), large, 0o644, mtime)
	scriptPath := filepath.Join(src, "bin", "run.sh")
	importTestWriteFile(t, scriptPath, script, 0o755, mtime)
	if err := os.MkdirAll(filepath.Join(src, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}

	res, err := m.ImportLocalDir("w1", src, ImportOptions{})
	if err != nil {
		t.Fatalf("ImportLocalDir: %v", err)
	}
	if res.Workspace.ID != "w1" {
		t.Fatalf("workspace = %+v", res.Workspace)
	}
	if res.Files != 4 || res.Dirs != 4 || res.Symlinks != 0 {
		t.Fatalf("counts = files:%d dirs:%d symlinks:%d", res.Files, res.Dirs, res.Symlinks)
	}
	if res.Skipped == nil || len(res.Skipped) != 0 {
		t.Fatalf("Skipped = %#v, want non-nil empty", res.Skipped)
	}
	wantBytes := int64(len(small) + len(exact) + len(large) + len(script))
	if res.Bytes != wantBytes {
		t.Fatalf("Bytes = %d want %d", res.Bytes, wantBytes)
	}
	if res.Commits != 1 {
		t.Fatalf("Commits = %d want 1", res.Commits)
	}

	got, meta, err := m.Read("w1", "a/b/c.txt")
	if err != nil || !bytes.Equal(got, small) {
		t.Fatalf("Read a/b/c.txt = %q err=%v", got, err)
	}
	if meta.Size != int64(len(small)) || meta.ETag != sha256Hex(small) {
		t.Fatalf("meta a/b/c.txt = %+v", meta)
	}

	eExact := entryOf(t, m, "w1", "exact.bin")
	if eExact.Size != int64(len(exact)) || eExact.BlobHash != sha256Hex(exact) || eExact.ManifestHash != "" || eExact.ContentHash != sha256Hex(exact) {
		t.Fatalf("exact entry = %+v", eExact)
	}
	eLarge := entryOf(t, m, "w1", "large.bin")
	if eLarge.Size != int64(len(large)) || eLarge.ManifestHash == "" || eLarge.ContentHash != sha256Hex(large) {
		t.Fatalf("large entry = %+v", eLarge)
	}

	got, meta, err = m.Read("w1", "large.bin")
	if err != nil || !bytes.Equal(got, large) {
		t.Fatalf("Read large.bin len=%d err=%v", len(got), err)
	}
	if meta.Size != int64(len(large)) {
		t.Fatalf("large meta = %+v", meta)
	}
	part, rmeta, err := m.ReadRange("w1", "large.bin", 1000, 5000)
	if err != nil || !bytes.Equal(part, large[1000:6000]) {
		t.Fatalf("ReadRange large.bin len=%d err=%v", len(part), err)
	}
	if rmeta.Size != int64(len(large)) {
		t.Fatalf("range meta = %+v", rmeta)
	}

	eSmall := entryOf(t, m, "w1", "a/b/c.txt")
	if diff := eSmall.Mtime - mtime.Unix(); diff < -2 || diff > 2 {
		t.Fatalf("small mtime = %d want ~%d", eSmall.Mtime, mtime.Unix())
	}
	srcInfo, err := os.Stat(scriptPath)
	if err != nil {
		t.Fatal(err)
	}
	wantMode := uint32(srcInfo.Mode().Perm()) & 0o777
	if wantMode == 0 {
		wantMode = 0o644
	}
	eScript := entryOf(t, m, "w1", "bin/run.sh")
	if eScript.Mode != wantMode {
		t.Fatalf("script mode = %04o want %04o", eScript.Mode, wantMode)
	}
	if runtime.GOOS != "windows" && eScript.Mode != 0o755 {
		t.Fatalf("script mode on unix = %04o want 0755", eScript.Mode)
	}
	if diff := eScript.Mtime - mtime.Unix(); diff < -2 || diff > 2 {
		t.Fatalf("script mtime = %d want ~%d", eScript.Mtime, mtime.Unix())
	}

	st, err := m.Stat("w1", "empty", true)
	if err != nil || st.Type != TypeDir {
		t.Fatalf("Stat empty = %+v err=%v", st, err)
	}
	emptyList, err := m.List("w1", "empty")
	if err != nil || len(emptyList) != 0 {
		t.Fatalf("List empty = %+v err=%v", emptyList, err)
	}
	rootList, err := m.List("w1", "")
	if err != nil {
		t.Fatal(err)
	}
	var rootNames []string
	for _, e := range rootList {
		rootNames = append(rootNames, e.Name)
	}
	wantRoot := []string{"a", "bin", "empty", "exact.bin", "large.bin"}
	if strings.Join(rootNames, ",") != strings.Join(wantRoot, ",") {
		t.Fatalf("root list = %v want %v", rootNames, wantRoot)
	}
	tree, err := m.Tree("w1", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(tree) != 8 {
		t.Fatalf("Tree entries = %d want 8: %+v", len(tree), tree)
	}
	treeSizes := map[string]int64{}
	for _, e := range tree {
		treeSizes[e.Path] = e.Size
	}
	if treeSizes["a/b/c.txt"] != int64(len(small)) || treeSizes["exact.bin"] != int64(len(exact)) || treeSizes["large.bin"] != int64(len(large)) || treeSizes["bin/run.sh"] != int64(len(script)) {
		t.Fatalf("tree sizes = %+v", treeSizes)
	}

	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	m2 := openFreshManager(t, dbPath)
	defer m2.Close()
	got, meta, err = m2.Read("w1", "large.bin")
	if err != nil || !bytes.Equal(got, large) {
		t.Fatalf("reopened Read large.bin len=%d err=%v", len(got), err)
	}
	if meta.ETag != sha256Hex(large) {
		t.Fatalf("reopened etag = %s", meta.ETag)
	}
	st2, err := m2.Stat("w1", "bin/run.sh", true)
	if err != nil || st2.Type != TypeFile || st2.Size != int64(len(script)) {
		t.Fatalf("reopened Stat script = %+v err=%v", st2, err)
	}
	tree2, err := m2.Tree("w1", "")
	if err != nil || len(tree2) != len(tree) {
		t.Fatalf("reopened Tree len=%d err=%v", len(tree2), err)
	}
}

func TestImportLocalDirSymlinksAndLoop(t *testing.T) {
	if !importTestCanSymlink(t) {
		t.Skip("host does not permit creating symlinks")
	}
	m, _ := openTestManager(t)
	src := t.TempDir()
	importTestWriteFile(t, filepath.Join(src, "sub", "file.txt"), []byte("target"), 0o644, time.Unix(1700000200, 0))
	if err := os.Symlink("file.txt", filepath.Join(src, "sub", "link")); err != nil {
		t.Skipf("symlink file: %v", err)
	}
	if err := os.Symlink("..", filepath.Join(src, "sub", "loop")); err != nil {
		t.Skipf("symlink loop: %v", err)
	}
	if err := os.Symlink("missing-target", filepath.Join(src, "dangling")); err != nil {
		t.Skipf("symlink dangling: %v", err)
	}

	res, err := m.ImportLocalDir("wsym", src, ImportOptions{})
	if err != nil {
		t.Fatalf("ImportLocalDir symlinks: %v", err)
	}
	if res.Files != 1 || res.Symlinks != 3 || res.Dirs != 1 {
		t.Fatalf("counts = files:%d symlinks:%d dirs:%d", res.Files, res.Symlinks, res.Dirs)
	}
	for rel, want := range map[string]string{
		"sub/link": "file.txt",
		"sub/loop": "..",
		"dangling": "missing-target",
	} {
		got, err := m.Readlink("wsym", rel)
		if err != nil || got != want {
			t.Fatalf("Readlink %s = %q err=%v want %q", rel, got, err, want)
		}
	}
	got, _, err := m.Read("wsym", "sub/link")
	if err != nil || string(got) != "target" {
		t.Fatalf("Read via symlink = %q err=%v", got, err)
	}
	// WalkDir must not follow the loop symlink; reaching this point without
	// hanging or recursing proves it was treated as a leaf entry.
	st, err := m.Stat("wsym", "sub/loop", false)
	if err != nil || st.Type != TypeSymlink {
		t.Fatalf("Stat loop = %+v err=%v", st, err)
	}
}

func TestImportLocalDirDedup(t *testing.T) {
	m, dbPath := openTestManager(t)
	src := t.TempDir()
	small := []byte("same small content")
	large := importTestRepeated(103, 64*1024, SmallFileThreshold*2+12345)
	importTestWriteFile(t, filepath.Join(src, "small.bin"), small, 0o644, time.Unix(1700000300, 0))
	importTestWriteFile(t, filepath.Join(src, "copy-small.bin"), small, 0o644, time.Unix(1700000300, 0))
	importTestWriteFile(t, filepath.Join(src, "large.bin"), large, 0o644, time.Unix(1700000300, 0))
	importTestWriteFile(t, filepath.Join(src, "copy-large.bin"), large, 0o644, time.Unix(1700000300, 0))

	if _, err := m.ImportLocalDir("w1", src, ImportOptions{}); err != nil {
		t.Fatalf("import w1: %v", err)
	}
	if _, err := m.ImportLocalDir("w2", src, ImportOptions{}); err != nil {
		t.Fatalf("import w2: %v", err)
	}
	for _, rel := range []string{"small.bin", "copy-small.bin", "large.bin", "copy-large.bin"} {
		e1 := entryOf(t, m, "w1", rel)
		e2 := entryOf(t, m, "w2", rel)
		if e1.BlobHash != e2.BlobHash || e1.ManifestHash != e2.ManifestHash || e1.ContentHash != e2.ContentHash || e1.Size != e2.Size {
			t.Fatalf("hash mismatch for %s: w1=%+v w2=%+v", rel, e1, e2)
		}
	}
	eSmall := entryOf(t, m, "w1", "small.bin")
	eSmallCopy := entryOf(t, m, "w1", "copy-small.bin")
	if eSmall.BlobHash == "" || eSmall.BlobHash != eSmallCopy.BlobHash {
		t.Fatalf("duplicate small files did not dedupe: %+v vs %+v", eSmall, eSmallCopy)
	}
	eLarge := entryOf(t, m, "w1", "large.bin")
	eCopy := entryOf(t, m, "w1", "copy-large.bin")
	if eLarge.ManifestHash == "" || eLarge.ManifestHash != eCopy.ManifestHash || eLarge.ContentHash != eCopy.ContentHash {
		t.Fatalf("duplicate large files did not dedupe: %+v vs %+v", eLarge, eCopy)
	}
	db := openTestSQL(t, dbPath)
	smallHash := entryOf(t, m, "w1", "small.bin").BlobHash
	for _, ns := range []string{"w1", "w2"} {
		if n := branchTestCount(t, db, `SELECT COUNT(*) FROM objects WHERE ns = ? AND kind = 'blob' AND hash = ?`, ns, smallHash); n != 1 {
			t.Fatalf("blob rows in %s for %s = %d want 1", ns, smallHash, n)
		}
	}
	if n := branchTestCount(t, db, `SELECT COUNT(*) FROM objects WHERE ns = 'w1' AND kind = 'blob' AND hash = ?`, eLarge.ManifestHash); n > 1 {
		t.Fatalf("manifest hash counted as blob rows: %d", n)
	}
}

func TestImportLocalDirIgnoreAndSkipped(t *testing.T) {
	m, _ := openTestManager(t)
	src := t.TempDir()
	importTestWriteFile(t, filepath.Join(src, ".git", "config"), []byte("git"), 0o644, time.Unix(1700000400, 0))
	importTestWriteFile(t, filepath.Join(src, "node_modules", "pkg", "index.js"), []byte("js"), 0o644, time.Unix(1700000400, 0))
	importTestWriteFile(t, filepath.Join(src, "src", "main.go"), []byte("package main\n"), 0o644, time.Unix(1700000400, 0))

	opts := ImportOptions{Ignore: []string{"/.git", "node_modules"}}
	res, err := m.ImportLocalDir("w1", src, opts)
	if err != nil {
		t.Fatalf("ImportLocalDir: %v", err)
	}
	if res.Files != 1 || res.Dirs != 1 || res.Symlinks != 0 || res.Skipped == nil || len(res.Skipped) != 0 {
		t.Fatalf("result = %+v", res)
	}
	if _, err := m.Stat("w1", ".git", true); err == nil {
		t.Fatal(".git should be ignored")
	} else {
		wantErr(t, err, 404, "not_found")
	}
	if _, err := m.Stat("w1", "node_modules", true); err == nil {
		t.Fatal("node_modules should be ignored")
	} else {
		wantErr(t, err, 404, "not_found")
	}
	got, _, err := m.Read("w1", "src/main.go")
	if err != nil || string(got) != "package main\n" {
		t.Fatalf("Read src/main.go = %q err=%v", got, err)
	}

	if runtime.GOOS != "windows" {
		fifoPath := filepath.Join(src, "pipe")
		if err := exec.Command("mkfifo", fifoPath).Run(); err == nil {
			res2, err := m.ImportLocalDir("w2", src, opts)
			if err != nil {
				t.Fatalf("ImportLocalDir with fifo: %v", err)
			}
			if res2.Skipped == nil || len(res2.Skipped) != 1 || res2.Skipped[0] != "pipe" {
				t.Fatalf("Skipped = %#v want [pipe]", res2.Skipped)
			}
			if res2.Files != 1 {
				t.Fatalf("Files with fifo = %d want 1", res2.Files)
			}
			if _, err := m.Stat("w2", "pipe", false); err == nil {
				t.Fatal("fifo must not be imported")
			} else {
				wantErr(t, err, 404, "not_found")
			}
		} else {
			t.Logf("mkfifo unavailable; skipping special-file assertion")
		}
	} else {
		t.Log("Windows: skipping FIFO special-file assertion")
	}

	_, err = m.ImportLocalDir("w-badignore", src, ImportOptions{Ignore: []string{"../escape"}})
	wantErr(t, err, 400, "invalid_path")
	_, err = m.GetWorkspace("w-badignore")
	wantErr(t, err, 404, "workspace_not_found")
}

func TestImportLocalDirBatchingAndFileLimit(t *testing.T) {
	m, dbPath := openTestManager(t)
	src := t.TempDir()
	files := map[string][]byte{}
	for i := 0; i < 6; i++ {
		size := (10 + i*4) * 1024
		rel := fmt.Sprintf("f%02d.bin", i)
		data := deterministicData(int64(200+i), size)
		files[rel] = data
		importTestWriteFile(t, filepath.Join(src, rel), data, 0o644, time.Unix(1700000500+int64(i), 0))
	}
	if err := os.MkdirAll(filepath.Join(src, "emptydir"), 0o755); err != nil {
		t.Fatal(err)
	}

	res, err := m.importLocalDir("batch", src, ImportOptions{}, 64<<10, 1<<20)
	if err != nil {
		t.Fatalf("batched import: %v", err)
	}
	if res.Commits <= 1 {
		t.Fatalf("Commits = %d want > 1", res.Commits)
	}
	if res.Files != len(files) || res.Bytes <= 0 {
		t.Fatalf("result = %+v", res)
	}

	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	m2 := openFreshManager(t, dbPath)
	defer m2.Close()
	for rel, want := range files {
		got, meta, err := m2.Read("batch", rel)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("reloaded Read %s len=%d err=%v", rel, len(got), err)
		}
		if meta.ETag != sha256Hex(want) {
			t.Fatalf("reloaded etag %s = %s", rel, meta.ETag)
		}
	}
	if st, err := m2.Stat("batch", "emptydir", true); err != nil || st.Type != TypeDir {
		t.Fatalf("emptydir stat = %+v err=%v", st, err)
	}

	// fileLimit failure during the scan phase must not create a workspace or
	// leave any objects behind.
	srcLimit := t.TempDir()
	importTestWriteFile(t, filepath.Join(srcLimit, "small.txt"), []byte("ok"), 0o644, time.Unix(1700000600, 0))
	importTestWriteFile(t, filepath.Join(srcLimit, "big.bin"), bytes.Repeat([]byte("x"), 4096), 0o644, time.Unix(1700000600, 0))
	db := openTestSQL(t, dbPath)

	_, err = m2.importLocalDir("limit", srcLimit, ImportOptions{}, 64<<10, 1024)
	wantErr(t, err, 413, "too_large")
	if limitObjs := branchTestCount(t, db, `SELECT COUNT(*) FROM objects WHERE ns = ?`, "limit"); limitObjs != 0 {
		t.Fatalf("limit workspace objects = %d want 0", limitObjs)
	}
	_, err = m2.GetWorkspace("limit")
	wantErr(t, err, 404, "workspace_not_found")
	// Previously committed batches remain intact after the failed import.
	got, _, err := m2.Read("batch", "f00.bin")
	if err != nil || !bytes.Equal(got, files["f00.bin"]) {
		t.Fatalf("batch workspace damaged after limit failure: err=%v", err)
	}
}

func TestImportLocalDirValidationAndConflict(t *testing.T) {
	m, _ := openTestManager(t)
	src := t.TempDir()
	importTestWriteFile(t, filepath.Join(src, "new.txt"), []byte("new"), 0o644, time.Unix(1700000700, 0))

	if _, err := m.CreateWorkspace("orig", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Write("orig", "orig.txt", []byte("original"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	before, err := m.GetWorkspace("orig")
	if err != nil {
		t.Fatal(err)
	}
	_, err = m.ImportLocalDir("orig", src, ImportOptions{})
	wantErr(t, err, 409, "workspace_exists")
	after, err := m.GetWorkspace("orig")
	if err != nil {
		t.Fatal(err)
	}
	if after.Generation != before.Generation {
		t.Fatalf("existing workspace modified: generation %d -> %d", before.Generation, after.Generation)
	}
	got, _, err := m.Read("orig", "orig.txt")
	if err != nil || string(got) != "original" {
		t.Fatalf("original file changed: %q err=%v", got, err)
	}
	_, _, err = m.Read("orig", "new.txt")
	wantErr(t, err, 404, "not_found")

	_, err = m.ImportLocalDir("w-empty", "", ImportOptions{})
	wantErr(t, err, 400, "invalid_source_dir")
	_, err = m.ImportLocalDir("w-missing", filepath.Join(t.TempDir(), "does-not-exist"), ImportOptions{})
	wantErr(t, err, 400, "invalid_source_dir")
	srcFile := filepath.Join(t.TempDir(), "not-a-dir.txt")
	if err := os.WriteFile(srcFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = m.ImportLocalDir("w-file", srcFile, ImportOptions{})
	wantErr(t, err, 400, "invalid_source_dir")
	_, err = m.ImportLocalDir("bad id", src, ImportOptions{})
	wantErr(t, err, 400, "invalid_workspace_id")

	// Readonly prefixes are forwarded to CreateWorkspace.
	if _, err := m.ImportLocalDir("w-ro", src, ImportOptions{ReadonlyPrefixes: []string{"/new.txt"}}); err != nil {
		t.Fatalf("import readonly workspace: %v", err)
	}
	err = m.CheckWriteAccess("w-ro", "new.txt")
	wantErr(t, err, 403, "readonly_prefix")
}

func TestExportBranchIsolationOverwriteAndConflicts(t *testing.T) {
	m, _ := openTestManager(t)
	src := t.TempDir()
	importTestWriteFile(t, filepath.Join(src, "base.txt"), []byte("v1"), 0o644, time.Unix(1700000800, 0))
	importTestWriteFile(t, filepath.Join(src, "dir", "nested.txt"), []byte("n1"), 0o644, time.Unix(1700000800, 0))
	if _, err := m.ImportLocalDir("w", src, ImportOptions{}); err != nil {
		t.Fatalf("ImportLocalDir: %v", err)
	}

	target1 := filepath.Join(t.TempDir(), "out-main-1")
	res, err := m.ExportBranch("w", "", target1, false)
	if err != nil {
		t.Fatalf("ExportBranch main: %v", err)
	}
	if res.Branch != BranchMain || res.Head == "" || res.Files != 2 || res.Dirs != 1 || res.Symlinks != 0 {
		t.Fatalf("export result = %+v", res)
	}
	if res.TargetDir != target1 {
		t.Fatalf("TargetDir = %q want %q", res.TargetDir, target1)
	}
	if res.Bytes != int64(len("v1")+len("n1")) {
		t.Fatalf("Bytes = %d", res.Bytes)
	}
	importTestWantFile(t, filepath.Join(target1, "base.txt"), []byte("v1"))
	importTestWantFile(t, filepath.Join(target1, "dir", "nested.txt"), []byte("n1"))

	if _, err := m.ForkBranch("w", "agent/1", BranchMain); err != nil {
		t.Fatalf("ForkBranch: %v", err)
	}
	br, err := m.Branch("w", "agent/1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := br.Write("base.txt", []byte("v2-branch"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := br.Write("new.txt", []byte("branch-only"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}

	targetMain2 := filepath.Join(t.TempDir(), "out-main-2")
	resMain, err := m.ExportBranch("w", "main", targetMain2, false)
	if err != nil {
		t.Fatalf("ExportBranch main after fork: %v", err)
	}
	if resMain.Head != res.Head {
		t.Fatalf("main head changed without main writes: %s -> %s", res.Head, resMain.Head)
	}
	importTestWantFile(t, filepath.Join(targetMain2, "base.txt"), []byte("v1"))
	importTestWantFile(t, filepath.Join(targetMain2, "dir", "nested.txt"), []byte("n1"))
	if _, err := os.Stat(filepath.Join(targetMain2, "new.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("main export leaked branch file: err=%v", err)
	}

	targetBranch := filepath.Join(t.TempDir(), "out-branch")
	resBranch, err := m.ExportBranch("w", "agent/1", targetBranch, false)
	if err != nil {
		t.Fatalf("ExportBranch agent/1: %v", err)
	}
	if resBranch.Branch != "agent/1" || resBranch.Files != 3 || resBranch.Dirs != 1 || resBranch.Head == resMain.Head {
		t.Fatalf("branch export result = %+v", resBranch)
	}
	importTestWantFile(t, filepath.Join(targetBranch, "base.txt"), []byte("v2-branch"))
	importTestWantFile(t, filepath.Join(targetBranch, "new.txt"), []byte("branch-only"))
	importTestWantFile(t, filepath.Join(targetBranch, "dir", "nested.txt"), []byte("n1"))

	merge, err := m.MergeBranch("w", "agent/1", BranchMain, "")
	if err != nil || !merge.Merged {
		t.Fatalf("MergeBranch = %+v err=%v", merge, err)
	}
	targetMerged := filepath.Join(t.TempDir(), "out-merged")
	resMerged, err := m.ExportBranch("w", "main", targetMerged, false)
	if err != nil {
		t.Fatalf("ExportBranch merged: %v", err)
	}
	if resMerged.Files != 3 {
		t.Fatalf("merged Files = %d want 3", resMerged.Files)
	}
	importTestWantFile(t, filepath.Join(targetMerged, "base.txt"), []byte("v2-branch"))
	importTestWantFile(t, filepath.Join(targetMerged, "new.txt"), []byte("branch-only"))
	importTestWantFile(t, filepath.Join(targetMerged, "dir", "nested.txt"), []byte("n1"))

	// Non-empty target without overwrite must fail before writing anything.
	nonEmpty := t.TempDir()
	importTestWriteFile(t, filepath.Join(nonEmpty, "keep-me.txt"), []byte("keep"), 0o644, time.Time{})
	importTestWriteFile(t, filepath.Join(nonEmpty, "base.txt"), []byte("existing"), 0o644, time.Time{})
	_, err = m.ExportBranch("w", "main", nonEmpty, false)
	wantErr(t, err, 409, "target_not_empty")
	importTestWantFile(t, filepath.Join(nonEmpty, "keep-me.txt"), []byte("keep"))
	importTestWantFile(t, filepath.Join(nonEmpty, "base.txt"), []byte("existing"))
	if _, err := os.Stat(filepath.Join(nonEmpty, "new.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed export wrote new.txt: err=%v", err)
	}

	// overwrite=true replaces same-name files but preserves unrelated files.
	importTestWriteFile(t, filepath.Join(nonEmpty, "dir", "nested.txt"), []byte("old-nested"), 0o644, time.Time{})
	resOver, err := m.ExportBranch("w", "main", nonEmpty, true)
	if err != nil {
		t.Fatalf("overwrite export: %v", err)
	}
	if resOver.Files != 3 {
		t.Fatalf("overwrite Files = %d want 3", resOver.Files)
	}
	importTestWantFile(t, filepath.Join(nonEmpty, "keep-me.txt"), []byte("keep"))
	importTestWantFile(t, filepath.Join(nonEmpty, "base.txt"), []byte("v2-branch"))
	importTestWantFile(t, filepath.Join(nonEmpty, "new.txt"), []byte("branch-only"))
	importTestWantFile(t, filepath.Join(nonEmpty, "dir", "nested.txt"), []byte("n1"))

	// Type conflict: existing regular file where branch has a directory.
	conflict1 := t.TempDir()
	importTestWriteFile(t, filepath.Join(conflict1, "dir"), []byte("i am a file"), 0o644, time.Time{})
	_, err = m.ExportBranch("w", "main", conflict1, true)
	if err == nil {
		t.Fatal("export should fail when target has file where branch has dir")
	}
	importTestWantFile(t, filepath.Join(conflict1, "dir"), []byte("i am a file"))

	// Type conflict: existing directory where branch has a file.
	conflict2 := t.TempDir()
	importTestWriteFile(t, filepath.Join(conflict2, "base.txt", "inside", "x"), []byte("x"), 0o644, time.Time{})
	_, err = m.ExportBranch("w", "main", conflict2, true)
	if err == nil {
		t.Fatal("export should fail when target has dir where branch has file")
	}
	fi, err := os.Stat(filepath.Join(conflict2, "base.txt"))
	if err != nil || !fi.IsDir() {
		t.Fatalf("conflict2 base.txt dir lost: fi=%v err=%v", fi, err)
	}
	importTestWantFile(t, filepath.Join(conflict2, "base.txt", "inside", "x"), []byte("x"))

	fileTarget := filepath.Join(t.TempDir(), "notdir")
	if err := os.WriteFile(fileTarget, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = m.ExportBranch("w", "main", fileTarget, false)
	wantErr(t, err, 400, "not_a_dir")
	_, err = m.ExportBranch("w", "main", "", false)
	wantErr(t, err, 400, "bad_request")
	_, err = m.ExportBranch("w", "missing", filepath.Join(t.TempDir(), "out"), false)
	wantErr(t, err, 404, "branch_not_found")

	if importTestCanSymlink(t) {
		if err := m.Mkdir("w", "deep", 0o755); err != nil {
			t.Fatalf("Mkdir deep: %v", err)
		}
		if err := m.Symlink("w", "/dir/nested.txt", "deep/abs-link"); err != nil {
			t.Fatalf("Symlink abs: %v", err)
		}
		if err := m.Symlink("w", "dir/nested.txt", "rel-link"); err != nil {
			t.Fatalf("Symlink rel: %v", err)
		}
		if err := m.Symlink("w", "missing.txt", "dangling"); err != nil {
			t.Fatalf("Symlink dangling: %v", err)
		}
		targetSym := filepath.Join(t.TempDir(), "out-sym")
		resSym, err := m.ExportBranch("w", "main", targetSym, false)
		if err != nil {
			t.Fatalf("ExportBranch symlinks: %v", err)
		}
		if resSym.Symlinks != 3 || resSym.Files != 3 || resSym.Dirs != 2 {
			t.Fatalf("symlink export result = %+v", resSym)
		}
		absLink := filepath.Join(targetSym, "deep", "abs-link")
		fi, err := os.Lstat(absLink)
		if err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("abs-link not symlink: fi=%v err=%v", fi, err)
		}
		gotTarget, err := os.Readlink(absLink)
		if err != nil {
			t.Fatal(err)
		}
		if filepath.IsAbs(gotTarget) {
			t.Fatalf("exported absolute symlink target = %q, want relative", gotTarget)
		}
		if filepath.Clean(gotTarget) != filepath.Join("..", "dir", "nested.txt") {
			t.Fatalf("absolute symlink rewritten to %q, want %q", gotTarget, filepath.Join("..", "dir", "nested.txt"))
		}
		importTestWantFile(t, absLink, []byte("n1"))
		gotRel, err := os.Readlink(filepath.Join(targetSym, "rel-link"))
		if err != nil || gotRel != filepath.FromSlash("dir/nested.txt") {
			t.Fatalf("rel-link target = %q err=%v", gotRel, err)
		}
		gotDangling, err := os.Readlink(filepath.Join(targetSym, "dangling"))
		if err != nil || gotDangling != filepath.FromSlash("missing.txt") {
			t.Fatalf("dangling target = %q err=%v", gotDangling, err)
		}
	} else {
		t.Log("host does not permit symlinks; skipping symlink export assertions")
	}
}

func TestImportExportRemoteBackend(t *testing.T) {
	st, srv, dbPath := newCoreRemoteServer(t)
	m := newCoreRemoteManager(t, srv.URL, WithOwnerID("node-import"), WithLeaseBlocking(false), WithLeaseTTL(30*time.Second))
	if m.Store() != nil {
		t.Fatal("Store() must be nil for a remote Backend")
	}
	src := t.TempDir()
	small := []byte("remote-small")
	large := importTestRepeated(104, 64*1024, SmallFileThreshold*2+12345)
	importTestWriteFile(t, filepath.Join(src, "small.txt"), small, 0o644, time.Unix(1700000900, 0))
	importTestWriteFile(t, filepath.Join(src, "large.bin"), large, 0o644, time.Unix(1700000900, 0))

	res, err := m.ImportLocalDir("rw", src, ImportOptions{})
	if err != nil {
		t.Fatalf("remote ImportLocalDir: %v", err)
	}
	if res.Files != 2 || res.Commits != 1 {
		t.Fatalf("remote import result = %+v", res)
	}
	if matches, _ := filepath.Glob(filepath.Join(src, "*.db")); len(matches) != 0 {
		t.Fatalf("local .db unexpectedly created: %v", matches)
	}
	db := openTestSQL(t, dbPath)
	if n := branchTestCount(t, db, `SELECT COUNT(*) FROM objects WHERE ns = 'rw' AND kind = 'blob'`); n == 0 {
		t.Fatal("remote server SQLite has no blobs for imported workspace")
	}
	if n := branchTestCount(t, db, `SELECT COUNT(*) FROM objects WHERE ns = 'rw' AND kind = 'commit'`); n < 2 {
		t.Fatalf("remote server commits = %d want >= 2", n)
	}
	got, meta, err := m.Read("rw", "large.bin")
	if err != nil || !bytes.Equal(got, large) || meta.ETag != sha256Hex(large) {
		t.Fatalf("remote Read large len=%d err=%v", len(got), err)
	}
	part, _, err := m.ReadRange("rw", "large.bin", 500, 1500)
	if err != nil || !bytes.Equal(part, large[500:2000]) {
		t.Fatalf("remote ReadRange len=%d err=%v", len(part), err)
	}

	// Lease/isolation: m holds main's lease; another owner cannot write it.
	rec, ok := remoteServerLease(t, st, "rw", BranchMain)
	if !ok || rec.Owner != "node-import" {
		t.Fatalf("server main lease = %+v ok=%v", rec, ok)
	}
	m2 := newCoreRemoteManager(t, srv.URL, WithOwnerID("other-node"), WithLeaseBlocking(false), WithLeaseTTL(30*time.Second))
	_, err = m2.Write("rw", "denied.txt", []byte("no"), WriteOptions{})
	wantErr(t, err, 409, "lease_held")

	if _, err := m.ForkBranch("rw", "agent/1", BranchMain); err != nil {
		t.Fatalf("remote ForkBranch: %v", err)
	}
	br, err := m.Branch("rw", "agent/1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := br.Write("branch.txt", []byte("from-branch"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := br.Write("small.txt", []byte("remote-small-branch"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Write("rw", "main.txt", []byte("from-main"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	mergeRes, err := m.MergeBranch("rw", "agent/1", BranchMain, "")
	if err != nil || !mergeRes.Merged {
		t.Fatalf("remote MergeBranch = %+v err=%v", mergeRes, err)
	}

	target := filepath.Join(t.TempDir(), "remote-export")
	exp, err := m.ExportBranch("rw", "main", target, false)
	if err != nil {
		t.Fatalf("remote ExportBranch main: %v", err)
	}
	if exp.Files != 4 || exp.Branch != BranchMain {
		t.Fatalf("remote export result = %+v", exp)
	}
	importTestWantFile(t, filepath.Join(target, "small.txt"), []byte("remote-small-branch"))
	importTestWantFile(t, filepath.Join(target, "large.bin"), large)
	importTestWantFile(t, filepath.Join(target, "branch.txt"), []byte("from-branch"))
	importTestWantFile(t, filepath.Join(target, "main.txt"), []byte("from-main"))

	if err := m.Close(); err != nil {
		t.Fatalf("Close remote manager: %v", err)
	}
	m3 := newCoreRemoteManager(t, srv.URL, WithOwnerID("node-reopen"), WithLeaseBlocking(false), WithLeaseTTL(30*time.Second))
	got, _, err = m3.Read("rw", "small.txt")
	if err != nil || string(got) != "remote-small-branch" {
		t.Fatalf("reopened remote Read = %q err=%v", got, err)
	}
	target2 := filepath.Join(t.TempDir(), "remote-export-2")
	exp2, err := m3.ExportBranch("rw", "agent/1", target2, false)
	if err != nil {
		t.Fatalf("reopened remote ExportBranch: %v", err)
	}
	if exp2.Branch != "agent/1" || exp2.Files != 3 {
		t.Fatalf("reopened export result = %+v", exp2)
	}
	importTestWantFile(t, filepath.Join(target2, "small.txt"), []byte("remote-small-branch"))
	importTestWantFile(t, filepath.Join(target2, "large.bin"), large)
	importTestWantFile(t, filepath.Join(target2, "branch.txt"), []byte("from-branch"))
}

func TestImportExportConcurrency(t *testing.T) {
	m, _ := openTestManager(t)
	const (
		importers = 4
		rounds    = 15
	)

	// Initial snapshot workspace: gen=0 and payload p0.
	snapSrc := t.TempDir()
	importTestWriteFile(t, filepath.Join(snapSrc, "gen.txt"), []byte("0"), 0o644, time.Unix(1700001000, 0))
	importTestWriteFile(t, filepath.Join(snapSrc, "payloads", "p0.txt"), deterministicData(900, 2048), 0o644, time.Unix(1700001000, 0))
	if _, err := m.ImportLocalDir("snap", snapSrc, ImportOptions{}); err != nil {
		t.Fatalf("snap import: %v", err)
	}

	type impJob struct {
		id    string
		src   string
		files map[string][]byte
	}
	jobs := make([]impJob, importers)
	for i := range jobs {
		src := t.TempDir()
		files := map[string][]byte{}
		for j := 0; j < 3; j++ {
			rel := fmt.Sprintf("d%d/f%d.bin", j, j)
			data := deterministicData(int64(1000+i*10+j), 8*1024+i*1024)
			files[rel] = data
			importTestWriteFile(t, filepath.Join(src, filepath.FromSlash(rel)), data, 0o644, time.Unix(1700001000+int64(j), 0))
		}
		jobs[i] = impJob{id: fmt.Sprintf("w%d", i), src: src, files: files}
	}
	targets := make([]string, rounds)
	for i := range targets {
		targets[i] = filepath.Join(t.TempDir(), fmt.Sprintf("out-%d", i))
	}

	var wg sync.WaitGroup
	errCh := make(chan error, importers+2)

	for _, job := range jobs {
		job := job
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := m.ImportLocalDir(job.id, job.src, ImportOptions{}); err != nil {
				errCh <- fmt.Errorf("import %s: %w", job.id, err)
			}
		}()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		br, err := m.Branch("snap", BranchMain)
		if err != nil {
			errCh <- fmt.Errorf("writer branch: %w", err)
			return
		}
		for i := 1; i <= rounds; i++ {
			data := deterministicData(int64(900+i), 2048)
			if _, err := br.Write(fmt.Sprintf("payloads/p%d.txt", i), data, WriteOptions{}); err != nil {
				errCh <- fmt.Errorf("writer payload %d: %w", i, err)
				return
			}
			if _, err := br.Write("gen.txt", []byte(strconv.Itoa(i)), WriteOptions{}); err != nil {
				errCh <- fmt.Errorf("writer gen %d: %w", i, err)
				return
			}
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i, target := range targets {
			if _, err := m.ExportBranch("snap", BranchMain, target, false); err != nil {
				errCh <- fmt.Errorf("export %d: %w", i, err)
				return
			}
			genBytes, err := os.ReadFile(filepath.Join(target, "gen.txt"))
			if err != nil {
				errCh <- fmt.Errorf("export %d read gen: %w", i, err)
				return
			}
			gen, err := strconv.Atoi(strings.TrimSpace(string(genBytes)))
			if err != nil || gen < 0 || gen > rounds {
				errCh <- fmt.Errorf("export %d bad gen %q: %v", i, genBytes, err)
				return
			}
			for j := 0; j <= gen; j++ {
				got, err := os.ReadFile(filepath.Join(target, "payloads", fmt.Sprintf("p%d.txt", j)))
				if err != nil {
					errCh <- fmt.Errorf("export %d gen=%d missing payload %d: %w", i, gen, j, err)
					return
				}
				want := deterministicData(int64(900+j), 2048)
				if !bytes.Equal(got, want) {
					errCh <- fmt.Errorf("export %d gen=%d payload %d torn", i, gen, j)
					return
				}
			}
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	for _, job := range jobs {
		rels := make([]string, 0, len(job.files))
		for rel := range job.files {
			rels = append(rels, rel)
		}
		sort.Strings(rels)
		for _, rel := range rels {
			got, meta, err := m.Read(job.id, rel)
			if err != nil || !bytes.Equal(got, job.files[rel]) || meta.ETag != sha256Hex(job.files[rel]) {
				t.Fatalf("workspace %s read %s len=%d err=%v", job.id, rel, len(got), err)
			}
		}
	}
	gotGen, _, err := m.Read("snap", "gen.txt")
	if err != nil || string(gotGen) != strconv.Itoa(rounds) {
		t.Fatalf("final gen = %q err=%v", gotGen, err)
	}
	gotLast, _, err := m.Read("snap", fmt.Sprintf("payloads/p%d.txt", rounds))
	if err != nil || !bytes.Equal(gotLast, deterministicData(int64(900+rounds), 2048)) {
		t.Fatalf("final payload missing/wrong: err=%v", err)
	}
}

func TestImportLocalDirSymlinkRoot(t *testing.T) {
	if !importTestCanSymlink(t) {
		t.Skip("host does not permit creating symlinks")
	}
	m, _ := openTestManager(t)
	realDir := t.TempDir()
	rootData := []byte("root-file-content")
	nestedData := []byte("nested-file-content")
	importTestWriteFile(t, filepath.Join(realDir, "root.txt"), rootData, 0o644, time.Unix(1700001100, 0))
	importTestWriteFile(t, filepath.Join(realDir, "sub", "nested.txt"), nestedData, 0o644, time.Unix(1700001100, 0))

	linkDir := filepath.Join(t.TempDir(), "real-link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Skipf("symlink not permitted: %v", err)
	}
	res, err := m.ImportLocalDir("ws-link-root", linkDir, ImportOptions{})
	if err != nil {
		t.Fatalf("ImportLocalDir via symlink root: %v", err)
	}
	if res.Files != 2 || res.Commits != 1 {
		t.Fatalf("symlink-root result = %+v", res)
	}
	got, _, err := m.Read("ws-link-root", "root.txt")
	if err != nil || !bytes.Equal(got, rootData) {
		t.Fatalf("Read root.txt = %q err=%v", got, err)
	}
	got, _, err = m.Read("ws-link-root", "sub/nested.txt")
	if err != nil || !bytes.Equal(got, nestedData) {
		t.Fatalf("Read sub/nested.txt = %q err=%v", got, err)
	}

	dangling := filepath.Join(t.TempDir(), "dangling-link")
	if err := os.Symlink(filepath.Join(t.TempDir(), "missing-target"), dangling); err != nil {
		t.Logf("dangling symlink creation failed, skipping dangling case: %v", err)
		return
	}
	_, err = m.ImportLocalDir("ws-dangling-root", dangling, ImportOptions{})
	wantErr(t, err, 400, "invalid_source_dir")
	_, err = m.GetWorkspace("ws-dangling-root")
	wantErr(t, err, 404, "workspace_not_found")
}

func TestImportLocalDirScanFailureLeavesNoWorkspace(t *testing.T) {
	m, dbPath := openTestManager(t)
	src := t.TempDir()
	bigPath := filepath.Join(src, "huge.sparse")
	f, err := os.Create(bigPath)
	if err != nil {
		t.Fatalf("create sparse file: %v", err)
	}
	if err := f.Truncate((128 << 20) + (1 << 20)); err != nil {
		_ = f.Close()
		t.Fatalf("truncate sparse file: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close sparse file: %v", err)
	}

	// Existing workspace id with an oversized source: the in-memory precheck
	// reports workspace_exists before scanning.
	if _, err := m.CreateWorkspace("ws-existing-big", nil); err != nil {
		t.Fatal(err)
	}
	_, err = m.ImportLocalDir("ws-existing-big", src, ImportOptions{})
	wantErr(t, err, 409, "workspace_exists")

	// Public API uses the default 128 MiB file limit; scan failure must not
	// create a workspace or any objects.
	_, err = m.ImportLocalDir("ws-scan-fail", src, ImportOptions{})
	wantErr(t, err, 413, "too_large")
	_, err = m.GetWorkspace("ws-scan-fail")
	var ce *Error
	if !errors.As(err, &ce) || ce.Status != 404 {
		t.Fatalf("GetWorkspace after scan failure = %v, want *Error status 404", err)
	}
	db := openTestSQL(t, dbPath)
	if n := branchTestCount(t, db, `SELECT COUNT(*) FROM objects WHERE ns = ?`, "ws-scan-fail"); n != 0 {
		t.Fatalf("objects left after scan failure = %d want 0", n)
	}

	// Fix the source directory and retry with the same id.
	if err := os.Remove(bigPath); err != nil {
		t.Fatalf("remove sparse file: %v", err)
	}
	small := []byte("retry-after-fixing-source")
	importTestWriteFile(t, filepath.Join(src, "small.txt"), small, 0o644, time.Unix(1700001200, 0))
	res, err := m.ImportLocalDir("ws-scan-fail", src, ImportOptions{})
	if err != nil {
		t.Fatalf("retry ImportLocalDir: %v", err)
	}
	if res.Files != 1 || res.Commits != 1 {
		t.Fatalf("retry result = %+v", res)
	}
	got, _, err := m.Read("ws-scan-fail", "small.txt")
	if err != nil || !bytes.Equal(got, small) {
		t.Fatalf("Read retried small.txt = %q err=%v", got, err)
	}
}
