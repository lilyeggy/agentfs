package core

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentfs/pkg/storage"
)

func openTestManager(t *testing.T) (*Manager, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "agentfs.db")
	st, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	m, err := NewManager(st)
	if err != nil {
		_ = st.Close()
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m, dbPath
}

func wantErr(t *testing.T, err error, status int, code string) *Error {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error %d/%s, got nil", status, code)
	}
	var ce *Error
	if !errors.As(err, &ce) {
		t.Fatalf("expected *core.Error %d/%s, got %T: %v", status, code, err, err)
	}
	if ce.Status != status || ce.Code != code {
		t.Fatalf("error = %d/%s (%s), want %d/%s", ce.Status, ce.Code, ce.Message, status, code)
	}
	return ce
}

func TestWorkspaceLifecycleFilesAndMode(t *testing.T) {
	m, _ := openTestManager(t)

	w, err := m.CreateWorkspace("w1", []string{"/.agent"})
	if err != nil {
		t.Fatal(err)
	}
	if w.ID != "w1" || w.Generation != 1 || w.CreatedAt <= 0 {
		t.Fatalf("created = %+v", w)
	}
	_, err = m.CreateWorkspace("w1", nil)
	wantErr(t, err, 409, "workspace_exists")
	_, err = m.CreateWorkspace("bad id", nil)
	wantErr(t, err, 400, "invalid_workspace_id")

	if _, err := m.CreateWorkspace("w0", nil); err != nil {
		t.Fatal(err)
	}
	list := m.ListWorkspaces()
	if len(list) != 2 || list[0].ID != "w0" || list[1].ID != "w1" {
		t.Fatalf("list = %+v", list)
	}
	if _, err := m.GetWorkspace("missing"); err == nil {
		t.Fatal("missing workspace should fail")
	} else {
		wantErr(t, err, 404, "workspace_not_found")
	}

	// Write creates missing parent directories with mode 0755.
	res, err := m.Write("w1", "a/b.txt", []byte("hello"), WriteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	wantHash := sha256Hex([]byte("hello"))
	if res.ETag != wantHash || res.Bytes != 5 || res.Generation != 2 || res.Path != "a/b.txt" {
		t.Fatalf("write result = %+v", res)
	}
	data, meta, err := m.Read("w1", "a/b.txt")
	if err != nil || string(data) != "hello" || meta.ETag != wantHash || meta.Mode != "0644" || meta.Mtime <= 0 {
		t.Fatalf("read = %q meta=%+v err=%v", data, meta, err)
	}
	dirInfo, err := m.Stat("w1", "a", false)
	if err != nil || dirInfo.Type != TypeDir || dirInfo.Mode != "0755" {
		t.Fatalf("parent dir stat = %+v err=%v", dirInfo, err)
	}

	// Explicit mode, then overwrite without mode must preserve 0755.
	mode755 := uint32(0o755)
	res, err = m.Write("w1", "a/b.txt", []byte("v2"), WriteOptions{Mode: &mode755})
	if err != nil {
		t.Fatal(err)
	}
	if res.Generation != 3 {
		t.Fatalf("generation = %d want 3", res.Generation)
	}
	_, meta, _ = m.Read("w1", "a/b.txt")
	if meta.Mode != "0755" {
		t.Fatalf("mode after explicit write = %s", meta.Mode)
	}
	res, err = m.Write("w1", "a/b.txt", []byte("v3"), WriteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, meta, _ = m.Read("w1", "a/b.txt")
	if meta.Mode != "0755" || meta.ETag != sha256Hex([]byte("v3")) {
		t.Fatalf("overwrite lost mode: %+v", meta)
	}
	if res.Generation != 4 {
		t.Fatalf("generation = %d want 4", res.Generation)
	}

	// CAS conditions.
	ce := wantErr(t, func() error {
		_, err := m.Write("w1", "a/b.txt", []byte("x"), WriteOptions{IfMatch: "stale"})
		return err
	}(), 409, "precondition_failed")
	if ce.CurrentETag != meta.ETag {
		t.Fatalf("current_etag = %q want %q", ce.CurrentETag, meta.ETag)
	}
	ce = wantErr(t, func() error {
		_, err := m.Write("w1", "a/b.txt", []byte("x"), WriteOptions{IfNoneMatch: "*"})
		return err
	}(), 409, "precondition_failed")
	if ce.CurrentETag != meta.ETag {
		t.Fatalf("current_etag = %q want %q", ce.CurrentETag, meta.ETag)
	}
	ce = wantErr(t, func() error {
		_, err := m.Write("w1", "missing.txt", []byte("x"), WriteOptions{IfMatch: "*"})
		return err
	}(), 409, "precondition_failed")
	if ce.CurrentETag != "" {
		t.Fatalf("missing target current_etag = %q", ce.CurrentETag)
	}
	if _, err := m.Write("w1", "a/b.txt", []byte("v4"), WriteOptions{IfMatch: meta.ETag}); err != nil {
		t.Fatalf("fresh If-Match: %v", err)
	}
	if _, err := m.Write("w1", "new.txt", []byte("new"), WriteOptions{IfNoneMatch: "*"}); err != nil {
		t.Fatalf("If-None-Match create: %v", err)
	}
	if _, err := m.Write("w1", "new.txt", []byte("new2"), WriteOptions{IfNoneMatch: "*"}); err == nil {
		t.Fatal("second If-None-Match: * should fail")
	}

	// Invalid paths and read/list/tree errors.
	for _, p := range []string{"../escape", "a/../../escape", "bad\x00name"} {
		_, err := m.Write("w1", p, []byte("x"), WriteOptions{})
		wantErr(t, err, 400, "invalid_path")
	}
	_, err = m.Write("w1", "", []byte("x"), WriteOptions{})
	wantErr(t, err, 400, "invalid_path")
	_, _, err = m.Read("w1", "a")
	wantErr(t, err, 400, "is_dir")
	_, _, err = m.Read("w1", "nope")
	wantErr(t, err, 404, "not_found")
	_, err = m.List("w1", "a/b.txt")
	wantErr(t, err, 400, "not_a_dir")
	_, err = m.List("w1", "nope")
	wantErr(t, err, 404, "not_found")
	_, err = m.Tree("w1", "a/b.txt")
	wantErr(t, err, 400, "not_a_dir")

	entries, err := m.List("w1", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].Path != "a" || entries[1].Path != "new.txt" {
		t.Fatalf("list root = %+v", entries)
	}
	if entries[0].Type != "dir" || entries[0].Mode != "0755" {
		t.Fatalf("dir entry = %+v", entries[0])
	}
	tree, err := m.Tree("w1", "")
	if err != nil {
		t.Fatal(err)
	}
	paths := make([]string, 0, len(tree))
	for _, e := range tree {
		paths = append(paths, e.Path)
	}
	want := []string{"a", "a/b.txt", "new.txt"}
	if strings.Join(paths, ",") != strings.Join(want, ",") {
		t.Fatalf("tree paths = %v want %v", paths, want)
	}
}

func TestStateSemanticsAndReadonly(t *testing.T) {
	m, _ := openTestManager(t)
	if _, err := m.CreateWorkspace("w1", []string{"/.agent"}); err != nil {
		t.Fatal(err)
	}

	// Missing state: 200-style empty object, no ETag.
	body, etag, err := m.GetState("w1")
	if err != nil || string(body) != "{}" || etag != "" {
		t.Fatalf("initial state body=%q etag=%q err=%v", body, etag, err)
	}

	// readonly prefix blocks generic file/delete/move writes.
	_, err = m.Write("w1", ".agent/state.json", []byte(`{}`), WriteOptions{})
	wantErr(t, err, 403, "readonly_prefix")
	_, err = m.Write("w1", ".agent/other.txt", []byte(`x`), WriteOptions{})
	wantErr(t, err, 403, "readonly_prefix")
	_, err = m.Write("w1", ".agent", []byte(`x`), WriteOptions{})
	wantErr(t, err, 403, "readonly_prefix")
	err = m.Delete("w1", ".agent/state.json", false)
	wantErr(t, err, 403, "readonly_prefix")
	err = m.Move("w1", ".agent/state.json", "state.json", true)
	wantErr(t, err, 403, "readonly_prefix")
	err = m.Move("w1", "x.txt", ".agent/state.json", true)
	wantErr(t, err, 403, "readonly_prefix")

	// PutState create-only with If-None-Match: *.
	stObj := map[string]any{"agent": "test", "phase": "planning", "step": 0, "notes": []any{"start"}}
	data, etag0, err := m.PutState("w1", stObj, "", "*")
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `{"agent":"test","notes":["start"],"phase":"planning","step":0}` {
		t.Fatalf("canonical state = %s", data)
	}
	if etag0 != sha256Hex(data) {
		t.Fatalf("etag = %s want %s", etag0, sha256Hex(data))
	}
	body, gotETag, err := m.GetState("w1")
	if err != nil || gotETag != etag0 || !bytes.Equal(body, data) {
		t.Fatalf("get state body=%s etag=%s want %s err=%v", body, gotETag, etag0, err)
	}
	// State lives in the workspace and is readable through generic Read (readonly only blocks writes).
	raw, meta, err := m.Read("w1", ".agent/state.json")
	if err != nil || !bytes.Equal(raw, data) || meta.ETag != etag0 {
		t.Fatalf("generic read state = %s meta=%+v err=%v", raw, meta, err)
	}

	// Second create-only conflicts with current_etag.
	_, _, err = m.PutState("w1", map[string]any{"phase": "hijack"}, "", "*")
	ce := wantErr(t, err, 409, "state_conflict")
	if ce.CurrentETag != etag0 {
		t.Fatalf("state conflict current_etag = %q want %q", ce.CurrentETag, etag0)
	}

	// Patch with fresh If-Match.
	patched, etag1, err := m.PatchState("w1", map[string]any{
		"phase": "editing",
		"step":  1,
		"extra": map[string]any{"a": 1, "b": 2},
	}, etag0, "")
	if err != nil {
		t.Fatal(err)
	}
	if string(patched) != `{"agent":"test","extra":{"a":1,"b":2},"notes":["start"],"phase":"editing","step":1}` {
		t.Fatalf("patched = %s", patched)
	}
	if etag1 != sha256Hex(patched) || etag1 == etag0 {
		t.Fatalf("patched etag = %s", etag1)
	}
	// Stale If-Match conflicts.
	_, _, err = m.PatchState("w1", map[string]any{"step": 2}, etag0, "")
	ce = wantErr(t, err, 409, "state_conflict")
	if ce.CurrentETag != etag1 {
		t.Fatalf("stale patch current_etag = %q want %q", ce.CurrentETag, etag1)
	}
	// Merge patch: nested merge, null deletes.
	merged, etag2, err := m.PatchState("w1", map[string]any{
		"extra": map[string]any{"b": nil, "c": 3},
		"step":  nil,
	}, etag1, "")
	if err != nil {
		t.Fatal(err)
	}
	if string(merged) != `{"agent":"test","extra":{"a":1,"c":3},"notes":["start"],"phase":"editing"}` {
		t.Fatalf("merged = %s", merged)
	}
	if etag2 != sha256Hex(merged) {
		t.Fatalf("merged etag mismatch")
	}
	// If-Match: * requires existence and matches.
	if _, _, err := m.PutState("w1", map[string]any{"x": 1}, "*", ""); err != nil {
		t.Fatalf("If-Match * on existing: %v", err)
	}
	// State writes bumped generation.
	info, _ := m.GetWorkspace("w1")
	if info.Generation != 5 { // create=1, 4 state writes (put, patch, patch, put)
		t.Fatalf("generation = %d want 5", info.Generation)
	}
}

func TestMoveDeleteCloneAndRestart(t *testing.T) {
	m, dbPath := openTestManager(t)
	if _, err := m.CreateWorkspace("w1", []string{"/.agent"}); err != nil {
		t.Fatal(err)
	}
	mode755 := uint32(0o755)
	if _, err := m.Write("w1", "bin/calc.sh", []byte("#!/bin/sh\necho 42\n"), WriteOptions{Mode: &mode755}); err != nil {
		t.Fatal(err)
	}
	mtime := int64(123456789)
	if err := m.SetAttr("w1", "bin/calc.sh", SetAttrOptions{Mtime: &mtime}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Write("w1", "bin/other.txt", []byte("other"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Write("w1", "dest/existing.txt", []byte("old"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}

	// Move preserves mode and mtime, creates destination parents.
	genBefore, _ := m.GetWorkspace("w1")
	if err := m.Move("w1", "bin/calc.sh", "moved/sub/calc2.sh", false); err != nil {
		t.Fatal(err)
	}
	genAfter, _ := m.GetWorkspace("w1")
	if genAfter.Generation != genBefore.Generation+1 {
		t.Fatalf("move generation = %d want %d", genAfter.Generation, genBefore.Generation+1)
	}
	_, meta, err := m.Read("w1", "moved/sub/calc2.sh")
	if err != nil {
		t.Fatal(err)
	}
	if meta.Mode != "0755" || meta.Mtime != mtime {
		t.Fatalf("moved meta = %+v", meta)
	}
	// Move onto existing without overwrite -> already_exists; with overwrite succeeds.
	err = m.Move("w1", "moved/sub/calc2.sh", "dest/existing.txt", false)
	wantErr(t, err, 409, "already_exists")
	if err := m.Move("w1", "moved/sub/calc2.sh", "dest/existing.txt", true); err != nil {
		t.Fatal(err)
	}
	_, meta, _ = m.Read("w1", "dest/existing.txt")
	if meta.Mode != "0755" || meta.Mtime != mtime {
		t.Fatalf("overwritten meta = %+v", meta)
	}
	// Directory move preserves children and their mtime/mode.
	if err := m.Move("w1", "dest", "dest2", false); err != nil {
		t.Fatal(err)
	}
	_, meta, _ = m.Read("w1", "dest2/existing.txt")
	if meta.Mode != "0755" || meta.Mtime != mtime {
		t.Fatalf("dir moved child meta = %+v", meta)
	}
	// Root move/delete invalid; readonly moves blocked; missing source not_found.
	err = m.Move("w1", "", "x", true)
	wantErr(t, err, 400, "invalid_path")
	err = m.Move("w1", "x", "", true)
	wantErr(t, err, 400, "invalid_path")
	err = m.Move("w1", "nope", "x", true)
	wantErr(t, err, 404, "not_found")
	err = m.Move("w1", ".agent", "agent2", true)
	wantErr(t, err, 403, "readonly_prefix")
	err = m.Move("w1", "dest2", ".agent/x", true)
	wantErr(t, err, 403, "readonly_prefix")
	err = m.Move("w1", "dest2", "dest2/inside", true)
	wantErr(t, err, 400, "invalid_path")

	// Delete semantics.
	err = m.Delete("w1", "", true)
	wantErr(t, err, 400, "invalid_path")
	err = m.Delete("w1", "bin", false) // bin has other.txt
	wantErr(t, err, 409, "dir_not_empty")
	if err := m.Delete("w1", "bin", true); err != nil {
		t.Fatal(err)
	}
	_, _, err = m.Read("w1", "bin/other.txt")
	wantErr(t, err, 404, "not_found")
	err = m.Delete("w1", "bin", true)
	wantErr(t, err, 404, "not_found")
	err = m.Delete("w1", ".agent", true)
	wantErr(t, err, 403, "readonly_prefix")

	// State + clone.
	_, etag, err := m.PutState("w1", map[string]any{"phase": "base"}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	clone, err := m.CloneWorkspace("w1", "w2")
	if err != nil {
		t.Fatal(err)
	}
	if clone.ID != "w2" || clone.Generation != 1 {
		t.Fatalf("clone = %+v", clone)
	}
	// Clone preserves content, mode and mtime before either side is modified.
	cloneData, cloneMeta, err := m.Read("w2", "dest2/existing.txt")
	if err != nil || string(cloneData) != "#!/bin/sh\necho 42\n" || cloneMeta.Mode != "0755" || cloneMeta.Mtime != mtime {
		t.Fatalf("clone initial = %q meta=%+v err=%v", cloneData, cloneMeta, err)
	}
	_, err = m.CloneWorkspace("missing", "w3")
	wantErr(t, err, 404, "workspace_not_found")
	_, err = m.CloneWorkspace("w1", "w2")
	wantErr(t, err, 409, "workspace_exists")
	_, err = m.CloneWorkspace("w1", "bad id")
	wantErr(t, err, 400, "invalid_workspace_id")

	// Clone is independent (COW): changes to w1 don't affect w2 and vice versa.
	if _, err := m.Write("w1", "only-w1.txt", []byte("w1"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Write("w2", "dest2/existing.txt", []byte("w2-changed"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.Read("w2", "only-w1.txt"); err == nil {
		t.Fatal("w2 sees post-clone w1 file")
	} else {
		wantErr(t, err, 404, "not_found")
	}
	data, _, err := m.Read("w1", "dest2/existing.txt")
	if err != nil || string(data) != "#!/bin/sh\necho 42\n" {
		t.Fatalf("w1 content changed by w2: %q err=%v", data, err)
	}
	data, _, err = m.Read("w2", "dest2/existing.txt")
	if err != nil || string(data) != "w2-changed" {
		t.Fatalf("w2 content = %q err=%v", data, err)
	}
	// Clone inherits readonly_prefixes and state.
	_, err = m.Write("w2", ".agent/x", []byte("x"), WriteOptions{})
	wantErr(t, err, 403, "readonly_prefix")
	_, etag2, err := m.GetState("w2")
	if err != nil || etag2 != etag {
		t.Fatalf("clone state etag = %q want %q err=%v", etag2, etag, err)
	}
	_, metaW2, _ := m.Read("w2", "dest2/existing.txt")
	if metaW2.Mode != "0755" {
		t.Fatalf("overwrite on clone lost mode: %+v", metaW2)
	}

	// Delete the clone's source (objects are retained; w2 must survive restart).
	if err := m.DeleteWorkspace("w1"); err != nil {
		t.Fatal(err)
	}
	if err := m.DeleteWorkspace("w1"); err == nil {
		t.Fatal("double delete should fail")
	} else {
		wantErr(t, err, 404, "workspace_not_found")
	}
	if _, err := m.Write("w2", "after-delete.txt", []byte("still here"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}

	// Restart: close and reopen SQLite, rebuild live trees from branch heads.
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	st2, err := storage.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	m2, err := NewManager(st2)
	if err != nil {
		t.Fatal(err)
	}
	defer m2.Close()

	if _, err := m2.GetWorkspace("w1"); err == nil {
		t.Fatal("deleted w1 came back after restart")
	} else {
		wantErr(t, err, 404, "workspace_not_found")
	}
	info, err := m2.GetWorkspace("w2")
	if err != nil || info.Generation < 2 {
		t.Fatalf("w2 after restart = %+v err=%v", info, err)
	}
	data, meta, err = m2.Read("w2", "dest2/existing.txt")
	if err != nil || string(data) != "w2-changed" || meta.Mode != "0755" || meta.Mtime <= mtime {
		t.Fatalf("w2 data after restart = %q meta=%+v err=%v", data, meta, err)
	}
	data, meta, err = m2.Read("w2", "after-delete.txt")
	if err != nil || string(data) != "still here" || meta.Mode != "0644" {
		t.Fatalf("w2 new file after restart = %q meta=%+v err=%v", data, meta, err)
	}
	body, gotETag, err := m2.GetState("w2")
	if err != nil || string(body) != `{"phase":"base"}` || gotETag != etag {
		t.Fatalf("w2 state after restart = %q etag=%q want=%q err=%v", body, gotETag, etag, err)
	}
	_, err = m2.Write("w2", ".agent/x", []byte("x"), WriteOptions{})
	wantErr(t, err, 403, "readonly_prefix")
}

func TestLargeFileChunkingAndSetAttr(t *testing.T) {
	m, dbPath := openTestManager(t)
	if _, err := m.CreateWorkspace("w1", nil); err != nil {
		t.Fatal(err)
	}
	// Exactly SmallFileThreshold (256KiB) stays a single blob.
	exact := bytes.Repeat([]byte("a"), SmallFileThreshold)
	if _, err := m.Write("w1", "exact.bin", exact, WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	w := mustWorkspace(t, m, "w1")
	w.mu.RLock()
	_, e, err := resolvePath(w.root, "exact.bin", true)
	w.mu.RUnlock()
	if err != nil || e == nil || e.BlobHash == "" || e.ManifestHash != "" || len(e.Chunks) != 0 {
		t.Fatalf("256KiB file entry = %+v err=%v", e, err)
	}
	// >256KiB uses CDC chunks plus a manifest v2 object (no inline chunks).
	big := make([]byte, SmallFileThreshold*2+12345)
	for i := range big {
		big[i] = byte(i * 31)
	}
	res, err := m.Write("w1", "dir/big.bin", big, WriteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(big)
	if res.ETag != hex.EncodeToString(sum[:]) {
		t.Fatalf("big etag mismatch")
	}
	w.mu.RLock()
	_, e, err = resolvePath(w.root, "dir/big.bin", true)
	w.mu.RUnlock()
	if err != nil || e == nil || len(e.Chunks) != 0 || e.BlobHash != "" || e.ManifestHash == "" {
		t.Fatalf("big entry = %+v err=%v", e, err)
	}
	got, meta, err := m.Read("w1", "dir/big.bin")
	if err != nil || !bytes.Equal(got, big) || meta.Size != int64(len(big)) || meta.ETag != res.ETag {
		t.Fatalf("read big len=%d meta=%+v err=%v", len(got), meta, err)
	}
	// Manifest object exists with kind meta and v2 structure.
	obj, ok, err := w.getObject(e.ManifestHash)
	if err != nil || !ok || obj.Kind != storage.KindMeta {
		t.Fatalf("manifest object = %+v ok=%v err=%v", obj, ok, err)
	}
	var man manifestV2
	if err := json.Unmarshal(obj.Data, &man); err != nil || man.Version != 2 || man.Size != int64(len(big)) || man.SHA256 != res.ETag {
		t.Fatalf("manifest = %+v err=%v", man, err)
	}
	var chunkSum int64
	for _, c := range man.Chunks {
		chunkSum += c.Size
	}
	if len(man.Chunks) < 2 || chunkSum != man.Size {
		t.Fatalf("manifest chunks len=%d sum=%d size=%d", len(man.Chunks), chunkSum, man.Size)
	}

	// SetAttr: chmod preserves content, truncate preserves mode, mtime settable, grow zero-fills.
	if _, err := m.Write("w1", "f.txt", []byte("abcdef"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	mode := uint32(0o751)
	if err := m.SetAttr("w1", "f.txt", SetAttrOptions{Mode: &mode}); err != nil {
		t.Fatal(err)
	}
	data, meta, _ := m.Read("w1", "f.txt")
	if string(data) != "abcdef" || meta.Mode != "0751" {
		t.Fatalf("after chmod = %q %+v", data, meta)
	}
	if err := m.Truncate("w1", "f.txt", 3); err != nil {
		t.Fatal(err)
	}
	data, meta, _ = m.Read("w1", "f.txt")
	if string(data) != "abc" || meta.Mode != "0751" {
		t.Fatalf("after truncate = %q %+v", data, meta)
	}
	mt := int64(424242)
	if err := m.SetAttr("w1", "f.txt", SetAttrOptions{Mtime: &mt}); err != nil {
		t.Fatal(err)
	}
	_, meta, _ = m.Read("w1", "f.txt")
	if meta.Mtime != mt {
		t.Fatalf("mtime = %d want %d", meta.Mtime, mt)
	}
	if err := m.Truncate("w1", "f.txt", 5); err != nil {
		t.Fatal(err)
	}
	data, _, _ = m.Read("w1", "f.txt")
	if !bytes.Equal(data, []byte{'a', 'b', 'c', 0, 0}) {
		t.Fatalf("grown = %v", data)
	}
	// Append atomically appends to latest content.
	if _, err := m.Append("w1", "log.txt", []byte("one\n"), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Append("w1", "log.txt", []byte("two\n"), nil); err != nil {
		t.Fatal(err)
	}
	data, _, _ = m.Read("w1", "log.txt")
	if string(data) != "one\ntwo\n" {
		t.Fatalf("append = %q", data)
	}

	// Reopen and verify chunked file still reads correctly.
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	st2, err := storage.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	m2, err := NewManager(st2)
	if err != nil {
		t.Fatal(err)
	}
	defer m2.Close()
	got, _, err = m2.Read("w1", "dir/big.bin")
	if err != nil || !bytes.Equal(got, big) {
		t.Fatalf("big file after restart len=%d err=%v", len(got), err)
	}
}

func mustWorkspace(t *testing.T, m *Manager, id string) *Workspace {
	t.Helper()
	w, err := m.lookupWorkspace(id)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestSymlinkContainmentAndVirtualResolution(t *testing.T) {
	m, _ := openTestManager(t)
	if _, err := m.CreateWorkspace("w1", []string{"/.agent"}); err != nil {
		t.Fatal(err)
	}
	// Create a real host file outside the workspace; symlinks must never reach it.
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("HOST-SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	abs, _ := filepath.Abs(outside)

	if _, err := m.Write("w1", "a.txt", []byte("virtual-a"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Write("w1", "etc/passwd", []byte("virtual-passwd"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Write("w1", "sub/target.txt", []byte("sub-target"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	// Relative, absolute-to-root, escaping and host-absolute symlinks.
	if err := m.Symlink("w1", "../a.txt", "sub/rel"); err != nil {
		t.Fatal(err)
	}
	if err := m.Symlink("w1", "/a.txt", "abs"); err != nil {
		t.Fatal(err)
	}
	if err := m.Symlink("w1", "../../etc/passwd", "escape"); err != nil {
		t.Fatal(err)
	}
	if err := m.Symlink("w1", strings.ReplaceAll(abs, "\\", "/"), "host"); err != nil {
		t.Fatal(err)
	}
	if err := m.Symlink("w1", ".agent/state.json", "state-alias"); err != nil {
		t.Fatal(err)
	}
	// Loop.
	if err := m.Symlink("w1", "loop2", "loop1"); err != nil {
		t.Fatal(err)
	}
	if err := m.Symlink("w1", "loop1", "loop2"); err != nil {
		t.Fatal(err)
	}

	// Relative symlink resolves inside virtual tree.
	data, _, err := m.Read("w1", "sub/rel")
	if err != nil || string(data) != "virtual-a" {
		t.Fatalf("read sub/rel = %q err=%v", data, err)
	}
	data, _, err = m.Read("w1", "abs")
	if err != nil || string(data) != "virtual-a" {
		t.Fatalf("read abs = %q err=%v", data, err)
	}
	// Escape resolves to virtual /etc/passwd (clamped at root), never the host file.
	data, _, err = m.Read("w1", "escape")
	if err != nil || string(data) != "virtual-passwd" {
		t.Fatalf("read escape = %q err=%v", data, err)
	}
	// Host-absolute path is treated as workspace-absolute; the host secret is not visible.
	_, _, err = m.Read("w1", "host")
	wantErr(t, err, 404, "not_found")
	// Loop -> invalid_path (ELOOP analogue).
	_, _, err = m.Read("w1", "loop1")
	wantErr(t, err, 400, "invalid_path")
	// Readlink returns stored target without following.
	target, err := m.Readlink("w1", "sub/rel")
	if err != nil || target != "../a.txt" {
		t.Fatalf("readlink = %q err=%v", target, err)
	}
	info, err := m.Stat("w1", "sub/rel", false)
	if err != nil || info.Type != TypeSymlink || info.Size != int64(len("../a.txt")) {
		t.Fatalf("lstat symlink = %+v err=%v", info, err)
	}
	// Writing through a symlink writes its target.
	if _, err := m.Write("w1", "abs", []byte("updated-a"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	data, _, _ = m.Read("w1", "a.txt")
	if string(data) != "updated-a" {
		t.Fatalf("symlink write did not update target: %q", data)
	}
	// Writing through a symlink that resolves into a readonly prefix is blocked.
	_, err = m.Write("w1", "state-alias", []byte(`{"x":1}`), WriteOptions{})
	wantErr(t, err, 403, "readonly_prefix")
	// Tree/list show symlink type and don't follow children.
	tree, err := m.Tree("w1", "")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]string{}
	for _, en := range tree {
		found[en.Path] = en.Type
	}
	if found["sub/rel"] != "symlink" || found["abs"] != "symlink" || found["a.txt"] != "file" {
		t.Fatalf("tree = %+v", tree)
	}
	// Symlink creation inside readonly prefix blocked.
	err = m.Symlink("w1", "a.txt", ".agent/link")
	wantErr(t, err, 403, "readonly_prefix")
	// Symlink can't be created over an existing entry.
	err = m.Symlink("w1", "a.txt", "a.txt")
	wantErr(t, err, 409, "already_exists")
	// Deleting the symlink deletes only the link.
	if err := m.Delete("w1", "abs", false); err != nil {
		t.Fatal(err)
	}
	data, _, _ = m.Read("w1", "a.txt")
	if string(data) != "updated-a" {
		t.Fatalf("target changed after deleting link: %q", data)
	}
}

func TestTimestampBumpOnWrite(t *testing.T) {
	m, _ := openTestManager(t)
	if _, err := m.CreateWorkspace("w1", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Write("w1", "f", []byte("1"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	_, meta1, _ := m.Read("w1", "f")
	time.Sleep(1100 * time.Millisecond)
	if _, err := m.Write("w1", "f", []byte("1"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	_, meta2, _ := m.Read("w1", "f")
	if meta2.Mtime <= meta1.Mtime {
		t.Fatalf("mtime did not advance: %d -> %d", meta1.Mtime, meta2.Mtime)
	}
}
