//go:build linux

package fsfuse

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"agentfs/pkg/core"
	"agentfs/pkg/httpapi"
	"agentfs/pkg/storage"
)

func runShell(t *testing.T, dir, script string) string {
	t.Helper()
	cmd := exec.Command("sh", "-c", script)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sh -c %q in %s failed: %v\n%s", script, dir, err, out)
	}
	return string(out)
}

func expectErrno(t *testing.T, err error, want syscall.Errno, what string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected error %v, got nil", what, want)
	}
	if !errors.Is(err, want) {
		t.Fatalf("%s: expected %v, got %v", what, want, err)
	}
}

type httpResult struct {
	status int
	body   []byte
	header http.Header
}

func doHTTP(t *testing.T, method, url, body string, headers map[string]string) httpResult {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return httpResult{status: resp.StatusCode, body: data, header: resp.Header}
}

func sha256hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestFuseIntegration(t *testing.T) {
	if _, err := os.Stat("/dev/fuse"); err != nil {
		t.Skipf("FUSE unavailable: /dev/fuse: %v", err)
	}
	base := t.TempDir()
	dbPath := filepath.Join(base, "agentfs.db")
	mount := filepath.Join(base, "mnt")
	if err := os.MkdirAll(mount, 0o755); err != nil {
		t.Fatalf("mkdir mountpoint: %v", err)
	}
	store, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	mgr, err := core.NewManager(store)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	if _, err := mgr.CreateWorkspace("w1", []string{"/.agent"}); err != nil {
		t.Fatalf("create w1: %v", err)
	}
	if _, err := mgr.CreateWorkspace("w2", nil); err != nil {
		t.Fatalf("create w2: %v", err)
	}

	srv, err := Mount(mgr, mount, false)
	if err != nil {
		t.Fatalf("FUSE mount failed (user_allow_other required for AllowOther): %v", err)
	}
	mounted := true
	defer func() {
		if mounted {
			_ = srv.Unmount()
		}
	}()

	httpSrv := httptest.NewServer(httpapi.New(mgr))
	defer httpSrv.Close()
	api := httpSrv.URL + "/v1/workspaces"

	w1 := filepath.Join(mount, "w1")
	w2 := filepath.Join(mount, "w2")

	t.Run("dynamic workspace dirs", func(t *testing.T) {
		ents, err := os.ReadDir(mount)
		if err != nil {
			t.Fatalf("readdir mount root: %v", err)
		}
		names := map[string]bool{}
		for _, e := range ents {
			names[e.Name()] = true
		}
		if !names["w1"] || !names["w2"] {
			t.Fatalf("mount root entries = %v, want w1 and w2", names)
		}
		if _, err := mgr.CreateWorkspace("w3", nil); err != nil {
			t.Fatalf("create w3: %v", err)
		}
		fi, err := os.Stat(filepath.Join(mount, "w3"))
		if err != nil || !fi.IsDir() {
			t.Fatalf("new workspace w3 not visible: %v", err)
		}
		if err := mgr.DeleteWorkspace("w3"); err != nil {
			t.Fatalf("delete w3: %v", err)
		}
		if _, err := os.Stat(filepath.Join(mount, "w3")); !os.IsNotExist(err) {
			t.Fatalf("deleted workspace w3 still visible: %v", err)
		}
	})

	t.Run("shell write immediately visible over HTTP", func(t *testing.T) {
		runShell(t, mount, "mkdir -p w1/dir && printf 'hello fuse\\n' > w1/dir/a.txt")
		res := doHTTP(t, "GET", api+"/w1/read?path=dir/a.txt", "", nil)
		if res.status != 200 || string(res.body) != "hello fuse\n" {
			t.Fatalf("HTTP read after shell write: status=%d body=%q", res.status, res.body)
		}
		if got := res.header.Get("ETag"); got != sha256hex([]byte("hello fuse\n")) {
			t.Fatalf("ETag = %q, want sha256 hex of content", got)
		}
		if got := res.header.Get("X-Mode"); got != "0644" {
			t.Fatalf("X-Mode = %q, want 0644", got)
		}

		// HTTP write visible immediately through FUSE.
		res = doHTTP(t, "PUT", api+"/w1/file?path=from-http.txt", "via http\n", nil)
		if res.status != 200 {
			t.Fatalf("HTTP PUT: status=%d body=%s", res.status, res.body)
		}
		data, err := os.ReadFile(filepath.Join(w1, "from-http.txt"))
		if err != nil || string(data) != "via http\n" {
			t.Fatalf("FUSE read after HTTP write: %q err=%v", data, err)
		}

		// Each shell write commits and bumps generation.
		info, err := mgr.GetWorkspace("w1")
		if err != nil {
			t.Fatalf("GetWorkspace: %v", err)
		}
		genBefore := info.Generation
		runShell(t, mount, "printf 'x' > w1/dup.txt")
		info2, _ := mgr.GetWorkspace("w1")
		if info2.Generation <= genBefore {
			t.Fatalf("generation did not increase after shell write: %d -> %d", genBefore, info2.Generation)
		}
		if data, err := os.ReadFile(filepath.Join(w1, "dup.txt")); err != nil || string(data) != "x" {
			t.Fatalf("dup.txt = %q err=%v", data, err)
		}
	})

	t.Run("chmod +x and execute", func(t *testing.T) {
		runShell(t, mount, "printf '#!/bin/sh\\necho calc-ok\\n' > w1/calc.sh")
		runShell(t, mount, "chmod +x w1/calc.sh")
		st, err := mgr.Stat("w1", "calc.sh", false)
		if err != nil {
			t.Fatalf("Stat calc.sh: %v", err)
		}
		if st.Mode != "0755" {
			t.Fatalf("calc.sh mode = %s, want 0755", st.Mode)
		}
		out := runShell(t, w1, "./calc.sh")
		if out != "calc-ok\n" {
			t.Fatalf("executing calc.sh through FUSE printed %q", out)
		}
	})

	t.Run("append operator", func(t *testing.T) {
		runShell(t, mount, "printf 'line1\\n' > w1/app.txt && printf 'line2\\n' >> w1/app.txt")
		res := doHTTP(t, "GET", api+"/w1/read?path=app.txt", "", nil)
		if res.status != 200 || string(res.body) != "line1\nline2\n" {
			t.Fatalf("after >> HTTP read: status=%d body=%q", res.status, res.body)
		}
		// Append to a file created over HTTP preserves its mode.
		doHTTP(t, "PUT", api+"/w1/file?path=app2.txt", "a\n", map[string]string{"X-Mode": "0600"})
		runShell(t, mount, "printf 'b\\n' >> w1/app2.txt")
		res = doHTTP(t, "GET", api+"/w1/read?path=app2.txt", "", nil)
		if string(res.body) != "a\nb\n" || res.header.Get("X-Mode") != "0600" {
			t.Fatalf("app2 after >>: body=%q mode=%q", res.body, res.header.Get("X-Mode"))
		}
	})

	t.Run("readonly prefix EROFS and state bypass", func(t *testing.T) {
		res := doHTTP(t, "PUT", api+"/w1/state", `{"phase":"planning"}`, map[string]string{"Content-Type": "application/json"})
		if res.status != 200 {
			t.Fatalf("PUT state: status=%d body=%s", res.status, res.body)
		}
		// Reading the readonly prefix through FUSE is allowed.
		data, err := os.ReadFile(filepath.Join(w1, ".agent", "state.json"))
		if err != nil || string(data) != `{"phase":"planning"}` {
			t.Fatalf("read state through FUSE: %q err=%v", data, err)
		}
		now := time.Now()
		expectErrno(t, os.WriteFile(filepath.Join(w1, ".agent", "state.json"), []byte(`{}`), 0o644), syscall.EROFS, "write existing state file")
		expectErrno(t, os.WriteFile(filepath.Join(w1, ".agent", "new.txt"), []byte("x"), 0o644), syscall.EROFS, "create file in .agent")
		expectErrno(t, os.Mkdir(filepath.Join(w1, ".agent", "sub"), 0o755), syscall.EROFS, "mkdir in .agent")
		expectErrno(t, os.Chmod(filepath.Join(w1, ".agent"), 0o700), syscall.EROFS, "chmod .agent dir")
		expectErrno(t, os.Chmod(filepath.Join(w1, ".agent", "state.json"), 0o600), syscall.EROFS, "chmod state file")
		expectErrno(t, os.Chtimes(filepath.Join(w1, ".agent"), now, now), syscall.EROFS, "utimes .agent dir")
		expectErrno(t, os.Chtimes(filepath.Join(w1, ".agent", "state.json"), now, now), syscall.EROFS, "utimes state file")
		expectErrno(t, os.Rename(filepath.Join(w1, ".agent", "state.json"), filepath.Join(w1, "state.json")), syscall.EROFS, "rename out of .agent")
		expectErrno(t, os.Rename(filepath.Join(w1, ".agent"), filepath.Join(w1, "agentmoved")), syscall.EROFS, "rename .agent dir")
		expectErrno(t, os.Rename(filepath.Join(w1, "dir", "a.txt"), filepath.Join(w1, ".agent", "a.txt")), syscall.EROFS, "rename into .agent")
		expectErrno(t, os.Remove(filepath.Join(w1, ".agent", "state.json")), syscall.EROFS, "unlink state file")
		expectErrno(t, os.Remove(filepath.Join(w1, ".agent")), syscall.EROFS, "rmdir .agent dir")
		expectErrno(t, os.Symlink("x", filepath.Join(w1, ".agent", "link")), syscall.EROFS, "symlink in .agent")
		expectErrno(t, os.Truncate(filepath.Join(w1, ".agent", "state.json"), 0), syscall.EROFS, "truncate state file")

		// The state is intact and state endpoints still bypass readonly.
		res = doHTTP(t, "PATCH", api+"/w1/state", `{"step":2}`, map[string]string{"Content-Type": "application/json"})
		if res.status != 200 || string(res.body) != `{"phase":"planning","step":2}` {
			t.Fatalf("PATCH state: status=%d body=%s", res.status, res.body)
		}
		data, err = os.ReadFile(filepath.Join(w1, ".agent", "state.json"))
		if err != nil || string(data) != `{"phase":"planning","step":2}` {
			t.Fatalf("state after PATCH through FUSE: %q err=%v", data, err)
		}
	})

	t.Run("symlink containment", func(t *testing.T) {
		// An absolute host path stays inside the workspace.
		if err := os.Symlink("/etc/passwd", filepath.Join(w1, "escape")); err != nil {
			t.Fatalf("symlink escape: %v", err)
		}
		if _, err := os.ReadFile(filepath.Join(w1, "escape")); !os.IsNotExist(err) {
			t.Fatalf("absolute symlink escaped workspace or wrong error: %v", err)
		}
		if got, err := os.Readlink(filepath.Join(w1, "escape")); err != nil || got != "etc/passwd" {
			t.Fatalf("readlink escape = %q err=%v, want contained relative target", got, err)
		}

		// Absolute target pointing at an existing workspace file resolves.
		if err := os.Symlink("/dir/a.txt", filepath.Join(w1, "abslink")); err != nil {
			t.Fatalf("symlink abslink: %v", err)
		}
		if data, err := os.ReadFile(filepath.Join(w1, "abslink")); err != nil || string(data) != "hello fuse\n" {
			t.Fatalf("read abslink: %q err=%v", data, err)
		}
		if got, err := os.Readlink(filepath.Join(w1, "abslink")); err != nil || got != "dir/a.txt" {
			t.Fatalf("readlink abslink = %q err=%v", got, err)
		}

		// ".." escaping the workspace root clamps at the workspace root.
		if err := os.Symlink("../../../../etc/passwd", filepath.Join(w1, "dir", "escape2")); err != nil {
			t.Fatalf("symlink escape2: %v", err)
		}
		if _, err := os.ReadFile(filepath.Join(w1, "dir", "escape2")); !os.IsNotExist(err) {
			t.Fatalf("dotdot symlink escaped workspace or wrong error: %v", err)
		}
		if got, err := os.Readlink(filepath.Join(w1, "dir", "escape2")); err != nil || got != "../etc/passwd" {
			t.Fatalf("readlink escape2 = %q err=%v", got, err)
		}

		// Symlink chain and symlink to a directory.
		if err := os.Symlink("abslink", filepath.Join(w1, "chain")); err != nil {
			t.Fatalf("symlink chain: %v", err)
		}
		if data, err := os.ReadFile(filepath.Join(w1, "chain")); err != nil || string(data) != "hello fuse\n" {
			t.Fatalf("read chain: %q err=%v", data, err)
		}
		if err := os.Symlink("/dir", filepath.Join(w1, "dirlink")); err != nil {
			t.Fatalf("symlink dirlink: %v", err)
		}
		if data, err := os.ReadFile(filepath.Join(w1, "dirlink", "a.txt")); err != nil || string(data) != "hello fuse\n" {
			t.Fatalf("read through dirlink: %q err=%v", data, err)
		}

		// Symlink loop yields ELOOP, never a hang.
		if err := os.Symlink("loop2", filepath.Join(w1, "loop1")); err != nil {
			t.Fatalf("symlink loop1: %v", err)
		}
		if err := os.Symlink("loop1", filepath.Join(w1, "loop2")); err != nil {
			t.Fatalf("symlink loop2: %v", err)
		}
		if _, err := os.ReadFile(filepath.Join(w1, "loop1")); !errors.Is(err, syscall.ELOOP) {
			t.Fatalf("read loop1: expected ELOOP, got %v", err)
		}
	})

	t.Run("mkdir rename truncate chmod utimes", func(t *testing.T) {
		if err := os.Mkdir(filepath.Join(w1, "newdir"), 0o755); err != nil {
			t.Fatalf("mkdir newdir: %v", err)
		}
		runShell(t, mount, "mv w1/dir/a.txt w1/newdir/b.txt")
		res := doHTTP(t, "GET", api+"/w1/read?path=newdir/b.txt", "", nil)
		if res.status != 200 || string(res.body) != "hello fuse\n" {
			t.Fatalf("read moved file: status=%d body=%q", res.status, res.body)
		}
		res = doHTTP(t, "GET", api+"/w1/read?path=dir/a.txt", "", nil)
		if res.status != 404 {
			t.Fatalf("old path after mv: status=%d body=%s", res.status, res.body)
		}

		runShell(t, mount, "chmod 600 w1/newdir/b.txt")
		st, err := mgr.Stat("w1", "newdir/b.txt", false)
		if err != nil || st.Mode != "0600" {
			t.Fatalf("stat after chmod: %+v err=%v", st, err)
		}

		if err := os.Truncate(filepath.Join(w1, "newdir", "b.txt"), 5); err != nil {
			t.Fatalf("truncate to 5: %v", err)
		}
		res = doHTTP(t, "GET", api+"/w1/read?path=newdir/b.txt", "", nil)
		if string(res.body) != "hello" {
			t.Fatalf("after truncate(5): %q", res.body)
		}
		if err := os.Truncate(filepath.Join(w1, "newdir", "b.txt"), 8); err != nil {
			t.Fatalf("truncate grow to 8: %v", err)
		}
		res = doHTTP(t, "GET", api+"/w1/read?path=newdir/b.txt", "", nil)
		if string(res.body) != "hello\x00\x00\x00" {
			t.Fatalf("after truncate grow: %q", res.body)
		}

		t0 := time.Unix(1700000000, 0)
		if err := os.Chtimes(filepath.Join(w1, "newdir", "b.txt"), t0, t0); err != nil {
			t.Fatalf("chtimes: %v", err)
		}
		st, err = mgr.Stat("w1", "newdir/b.txt", false)
		if err != nil || st.Mtime != 1700000000 {
			t.Fatalf("mtime after chtimes = %d (err=%v), want 1700000000", st.Mtime, err)
		}

		// Rename overwrite and cross-workspace EXDEV.
		doHTTP(t, "PUT", api+"/w1/file?path=r1.txt", "one", nil)
		doHTTP(t, "PUT", api+"/w1/file?path=r2.txt", "two", nil)
		runShell(t, mount, "mv w1/r1.txt w1/r2.txt")
		res = doHTTP(t, "GET", api+"/w1/read?path=r2.txt", "", nil)
		if string(res.body) != "one" {
			t.Fatalf("after rename overwrite r2 = %q", res.body)
		}
		expectErrno(t, os.Rename(filepath.Join(w1, "r2.txt"), filepath.Join(w2, "r2.txt")), syscall.EXDEV, "rename across workspaces")
		expectErrno(t, os.Mkdir(filepath.Join(mount, "newtop"), 0o755), syscall.EPERM, "mkdir at mount root")

		// Unlink/rmdir through FUSE.
		runShell(t, mount, "rm w1/newdir/b.txt && rmdir w1/newdir")
		if _, err := mgr.Stat("w1", "newdir", false); err == nil {
			t.Fatalf("newdir still exists after rmdir")
		}

		// Create in w2 is isolated from w1.
		runShell(t, mount, "printf 'only w2' > w2/only.txt")
		if _, err := os.Stat(filepath.Join(w1, "only.txt")); !os.IsNotExist(err) {
			t.Fatalf("w2 file leaked into w1: %v", err)
		}
		if data, err := os.ReadFile(filepath.Join(w2, "only.txt")); err != nil || string(data) != "only w2" {
			t.Fatalf("w2/only.txt = %q err=%v", data, err)
		}
		res = doHTTP(t, "GET", api+"/w2/read?path=only.txt", "", nil)
		if res.status != 200 || string(res.body) != "only w2" {
			t.Fatalf("HTTP w2 only.txt: status=%d body=%q", res.status, res.body)
		}
	})

	// Unmount and make sure the mountpoint is no longer a FUSE mount.
	if err := srv.Unmount(); err != nil {
		t.Fatalf("unmount: %v", err)
	}
	mounted = false
	if _, err := os.Stat(filepath.Join(mount, "w1")); !os.IsNotExist(err) {
		t.Fatalf("mount still active after unmount: %v", err)
	}
}
