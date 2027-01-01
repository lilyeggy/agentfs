//go:build linux

package fsfuse

import (
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"agentfs/pkg/core"
	"agentfs/pkg/httpapi"
	"agentfs/pkg/storage"
)

// TestFuseBranchIntegration exercises the independent branch FUSE mount alongside
// the global main mount. Umask is process-global, so this test must not be parallel.
func TestFuseBranchIntegration(t *testing.T) {
	if _, err := os.Stat("/dev/fuse"); err != nil {
		t.Skipf("FUSE unavailable: /dev/fuse: %v", err)
	}
	oldMask := syscall.Umask(0o22)
	defer syscall.Umask(oldMask)

	base := t.TempDir()
	store, err := storage.Open(filepath.Join(base, "agentfs.db"))
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	mgr, err := core.NewManager(store)
	if err != nil {
		_ = store.Close()
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	if _, err := mgr.CreateWorkspace("w1", []string{"/.agent"}); err != nil {
		t.Fatalf("create w1: %v", err)
	}
	if _, err := mgr.CreateWorkspace("w2", nil); err != nil {
		t.Fatalf("create w2: %v", err)
	}
	if _, err := mgr.Write("w1", "base.txt", []byte("from main\n"), core.WriteOptions{}); err != nil {
		t.Fatalf("write w1 base.txt: %v", err)
	}
	if _, err := mgr.Write("w2", "w2.txt", []byte("w2 only\n"), core.WriteOptions{}); err != nil {
		t.Fatalf("write w2.txt: %v", err)
	}
	mainRoot := filepath.Join(base, "mnt-main")
	branchRoot := filepath.Join(base, "mnt-branches")
	mainSrv, err := Mount(mgr, mainRoot, false)
	if err != nil {
		t.Fatalf("Mount: %v", err)
	}
	t.Cleanup(func() { _ = mainSrv.Unmount() })
	branchSrv, err := MountBranch(mgr, branchRoot, false)
	if err != nil {
		t.Fatalf("MountBranch: %v", err)
	}
	t.Cleanup(func() { _ = branchSrv.Unmount() })

	httpSrv := httptest.NewServer(httpapi.New(mgr))
	t.Cleanup(httpSrv.Close)
	api := httpSrv.URL + "/v1/workspaces"
	putState := doHTTP(t, "PUT", api+"/w1/state", `{"phase":"init"}`, map[string]string{"Content-Type": "application/json"})
	if putState.status != 200 {
		t.Fatalf("PUT state: status=%d body=%s", putState.status, putState.body)
	}

	createBranch := func(ws, name, from string) {
		t.Helper()
		res := doHTTP(t, "POST", api+"/"+ws+"/branches", fmt.Sprintf(`{"name":%q,"from":%q}`, name, from), map[string]string{"Content-Type": "application/json"})
		if res.status != 200 {
			t.Fatalf("POST branches %s/%s: status=%d body=%s", ws, name, res.status, res.body)
		}
	}
	readBranch := func(ws, branch, rel string) httpResult {
		t.Helper()
		u := api + "/" + ws + "/read?path=" + url.QueryEscape(rel)
		if branch != "" {
			u += "&branch=" + url.QueryEscape(branch)
		}
		return doHTTP(t, "GET", u, "", nil)
	}
	putBranch := func(ws, branch, rel, body string) {
		t.Helper()
		u := api + "/" + ws + "/file?path=" + url.QueryEscape(rel)
		if branch != "" {
			u += "&branch=" + url.QueryEscape(branch)
		}
		res := doHTTP(t, "PUT", u, body, nil)
		if res.status != 200 {
			t.Fatalf("PUT %s/%s/%s: status=%d body=%s", ws, branch, rel, res.status, res.body)
		}
	}
	dirNames := func(path string) map[string]bool {
		t.Helper()
		ents, err := os.ReadDir(path)
		if err != nil {
			t.Fatalf("ReadDir %s: %v", path, err)
		}
		out := make(map[string]bool, len(ents))
		for _, e := range ents {
			out[e.Name()] = true
		}
		return out
	}
	assertFile := func(path, want string) {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil || string(data) != want {
			t.Fatalf("ReadFile %s = %q, err=%v; want %q", path, data, err, want)
		}
	}

	feat := filepath.Join(branchRoot, "w1", "feature%2Flogin")
	mainBranch := filepath.Join(branchRoot, "w1", "main")
	mainFuse := filepath.Join(mainRoot, "w1")

	t.Run("layout and slash branch name encoding", func(t *testing.T) {
		createBranch("w1", "feature/login", "main")
		top := dirNames(branchRoot)
		if !top["w1"] || !top["w2"] {
			t.Fatalf("branch mount root entries = %v, want w1 and w2", top)
		}
		w1Branches := dirNames(filepath.Join(branchRoot, "w1"))
		if !w1Branches["main"] || !w1Branches["feature%2Flogin"] {
			t.Fatalf("w1 branch entries = %v, want main and feature%%2Flogin", w1Branches)
		}
		assertFile(filepath.Join(mainBranch, "base.txt"), "from main\n")
		assertFile(filepath.Join(mainFuse, "base.txt"), "from main\n")
		assertFile(filepath.Join(feat, "base.txt"), "from main\n")
		res := readBranch("w1", "feature/login", "base.txt")
		if res.status != 200 || string(res.body) != "from main\n" {
			t.Fatalf("HTTP feature/login base.txt: status=%d body=%q", res.status, res.body)
		}
		// %2f (lowercase hex) must decode to the same branch name.
		assertFile(filepath.Join(branchRoot, "w1", "feature%2flogin", "base.txt"), "from main\n")
		// Invalid branch components and missing branches are ENOENT.
		_, err := os.ReadFile(filepath.Join(branchRoot, "w1", "feature%2Fbad%ZZ"))
		expectErrno(t, err, syscall.ENOENT, "invalid escape")
		_, err = os.ReadFile(filepath.Join(branchRoot, "w1", "missing%2Fbranch", "base.txt"))
		expectErrno(t, err, syscall.ENOENT, "missing branch")
	})

	t.Run("branch write isolation and FUSE to HTTP visibility", func(t *testing.T) {
		runShell(t, branchRoot, "printf 'feat new\\n' > w1/feature%2Flogin/new.txt && printf 'more\\n' >> w1/feature%2Flogin/new.txt")
		assertFile(filepath.Join(feat, "new.txt"), "feat new\nmore\n")
		res := readBranch("w1", "feature/login", "new.txt")
		if res.status != 200 || string(res.body) != "feat new\nmore\n" {
			t.Fatalf("HTTP read of FUSE branch write: status=%d body=%q", res.status, res.body)
		}
		if _, err := os.Stat(filepath.Join(mainBranch, "new.txt")); !os.IsNotExist(err) {
			t.Fatalf("new.txt leaked into branch mount main: %v", err)
		}
		if _, err := os.Stat(filepath.Join(mainFuse, "new.txt")); !os.IsNotExist(err) {
			t.Fatalf("new.txt leaked into main FUSE: %v", err)
		}
		res = readBranch("w1", "", "new.txt")
		if res.status != 404 {
			t.Fatalf("HTTP main read of branch-only file: status=%d body=%s", res.status, res.body)
		}

		runShell(t, branchRoot, "printf '#!/bin/sh\\necho feat-calc\\n' > w1/feature%2Flogin/calc.sh && chmod 0755 w1/feature%2Flogin/calc.sh")
		if out := runShell(t, feat, "./calc.sh"); out != "feat-calc\n" {
			t.Fatalf("executing branch calc.sh printed %q", out)
		}
		res = readBranch("w1", "feature/login", "calc.sh")
		if res.status != 200 || string(res.body) != "#!/bin/sh\necho feat-calc\n" {
			t.Fatalf("HTTP read of calc.sh: status=%d body=%q", res.status, res.body)
		}
		if got := res.header.Get("X-Mode"); got != "0755" {
			t.Fatalf("calc.sh mode = %q, want 0755", got)
		}
		// cat reads the branch's own content, not main's.
		if out := runShell(t, branchRoot, "cat w1/feature%2Flogin/base.txt"); out != "from main\n" {
			t.Fatalf("cat branch base.txt = %q", out)
		}
	})

	t.Run("HTTP to FUSE immediate visibility", func(t *testing.T) {
		putBranch("w1", "feature/login", "from-http.txt", "via http branch\n")
		assertFile(filepath.Join(feat, "from-http.txt"), "via http branch\n")
		if _, err := os.Stat(filepath.Join(mainFuse, "from-http.txt")); !os.IsNotExist(err) {
			t.Fatalf("HTTP branch write leaked into main FUSE: %v", err)
		}
	})

	t.Run("branch readonly prefix and symlink containment", func(t *testing.T) {
		assertFile(filepath.Join(feat, ".agent", "state.json"), `{"phase":"init"}`)
		expectErrno(t, os.WriteFile(filepath.Join(feat, ".agent", "state.json"), []byte(`{}`), 0o644), syscall.EROFS, "write branch state file")
		expectErrno(t, os.WriteFile(filepath.Join(feat, ".agent", "new.txt"), []byte("x"), 0o644), syscall.EROFS, "create file in branch .agent")
		expectErrno(t, os.Mkdir(filepath.Join(feat, ".agent", "sub"), 0o755), syscall.EROFS, "mkdir in branch .agent")

		for _, target := range []string{"/etc/passwd", "../../../../etc/passwd"} {
			link := filepath.Join(feat, "escape-"+strings.ReplaceAll(strings.ReplaceAll(target, "/", "_"), ".", "dot"))
			if err := os.Symlink(target, link); err != nil {
				t.Fatalf("symlink %s: %v", target, err)
			}
			got, err := os.Readlink(link)
			if err != nil || strings.HasPrefix(got, "/") || strings.Contains(got, "dotpasswd") || strings.Contains(got, "etc_passwd") {
				t.Fatalf("readlink(%s) = %q err=%v, want contained relative target", target, got, err)
			}
			data, err := os.ReadFile(link)
			if !os.IsNotExist(err) {
				t.Fatalf("follow symlink %s: got %q err=%v, want host /etc/passwd unreachable", target, data, err)
			}
			if err := os.Remove(link); err != nil {
				t.Fatalf("remove test symlink %s: %v", link, err)
			}
		}
	})

	t.Run("exact errno virtual container protection", func(t *testing.T) {
		createBranch("w2", "empty/br", "main")
		emptyBranch := filepath.Join(branchRoot, "w2", "empty%2Fbr")

		expectErrno(t, os.Rename(filepath.Join(mainBranch, "base.txt"), filepath.Join(feat, "moved.txt")), syscall.EXDEV, "cross-branch rename")
		expectErrno(t, os.Rename(filepath.Join(feat, "base.txt"), filepath.Join(branchRoot, "w2", "main", "moved.txt")), syscall.EXDEV, "cross-workspace rename")
		expectErrno(t, syscall.Mkdir(filepath.Join(branchRoot, "newtop"), 0o755), syscall.EPERM, "mkdir at branch mount root")
		expectErrno(t, syscall.Mkdir(filepath.Join(branchRoot, "w1", "newbranch"), 0o755), syscall.EPERM, "mkdir in ws branch container")
		expectErrno(t, syscall.Rmdir(emptyBranch), syscall.EPERM, "rmdir empty branch root")
		expectErrno(t, os.Remove(filepath.Join(branchRoot, "w1", "main")), syscall.EPERM, "unlink on ws branch container is EPERM")
		expectErrno(t, os.Chmod(emptyBranch, 0o700), syscall.EPERM, "chmod branch root")
		expectErrno(t, os.Chmod(filepath.Join(branchRoot, "w1"), 0o700), syscall.EPERM, "chmod ws branch container")
		expectErrno(t, os.Chmod(branchRoot, 0o700), syscall.EPERM, "chmod mount root")
		expectErrno(t, os.Rename(filepath.Join(branchRoot, "w1", "main"), filepath.Join(branchRoot, "w1", "main-renamed")), syscall.EPERM, "rename branch directory itself")
		// Open on virtual directory returns EISDIR; O_WRONLY reaches node.Open
		// directly instead of being short-circuited by the kernel's directory check.
		fd, err := syscall.Open(filepath.Join(branchRoot, "w1"), syscall.O_WRONLY, 0)
		if err == nil {
			_ = syscall.Close(fd)
		}
		expectErrno(t, err, syscall.EISDIR, "open ws branch container")
		fd, err = syscall.Open(emptyBranch, syscall.O_WRONLY, 0)
		if err == nil {
			_ = syscall.Close(fd)
		}
		expectErrno(t, err, syscall.EISDIR, "open branch root")

		// Inside a branch root all normal operations work.
		if err := os.Mkdir(filepath.Join(emptyBranch, "sub"), 0o755); err != nil {
			t.Fatalf("mkdir inside branch root: %v", err)
		}
		if err := os.WriteFile(filepath.Join(emptyBranch, "sub", "a.txt"), []byte("inside\n"), 0o644); err != nil {
			t.Fatalf("create file inside branch subdir: %v", err)
		}
		assertFile(filepath.Join(emptyBranch, "sub", "a.txt"), "inside\n")
		if err := os.WriteFile(filepath.Join(emptyBranch, "r1.txt"), []byte("one"), 0o644); err != nil {
			t.Fatalf("write r1.txt: %v", err)
		}
		if err := os.WriteFile(filepath.Join(emptyBranch, "r2.txt"), []byte("two"), 0o644); err != nil {
			t.Fatalf("write r2.txt: %v", err)
		}
		runShell(t, branchRoot, "mv w2/empty%2Fbr/r1.txt w2/empty%2Fbr/r2.txt")
		assertFile(filepath.Join(emptyBranch, "r2.txt"), "one")
		if _, err := os.Stat(filepath.Join(emptyBranch, "r1.txt")); !os.IsNotExist(err) {
			t.Fatalf("r1.txt exists after rename overwrite: %v", err)
		}
	})

	t.Run("HTTP dynamic branch creation and deletion", func(t *testing.T) {
		createBranch("w1", "fresh/br", "main")
		if !dirNames(filepath.Join(branchRoot, "w1"))["fresh%2Fbr"] {
			t.Fatalf("new branch not visible in FUSE")
		}
		fresh := filepath.Join(branchRoot, "w1", "fresh%2Fbr")
		if err := os.WriteFile(filepath.Join(fresh, "note.txt"), []byte("fresh"), 0o644); err != nil {
			t.Fatalf("write in fresh branch: %v", err)
		}
		res := readBranch("w1", "fresh/br", "note.txt")
		if res.status != 200 || string(res.body) != "fresh" {
			t.Fatalf("HTTP read fresh branch: status=%d body=%q", res.status, res.body)
		}
		res = doHTTP(t, "DELETE", api+"/w1/branches?name="+url.QueryEscape("fresh/br"), "", nil)
		if res.status != 200 {
			t.Fatalf("DELETE branch: status=%d body=%s", res.status, res.body)
		}
		if dirNames(filepath.Join(branchRoot, "w1"))["fresh%2Fbr"] {
			t.Fatalf("deleted branch still visible in FUSE")
		}
		_, err = os.ReadFile(filepath.Join(fresh, "note.txt"))
		expectErrno(t, err, syscall.ENOENT, "read file in deleted branch")
	})

	t.Run("dual mounts coexist and unmount cleanly", func(t *testing.T) {
		if err := os.WriteFile(filepath.Join(mainFuse, "main-only.txt"), []byte("main only\n"), 0o644); err != nil {
			t.Fatalf("write main-only.txt: %v", err)
		}
		assertFile(filepath.Join(mainBranch, "main-only.txt"), "main only\n")
		res := readBranch("w1", "", "main-only.txt")
		if res.status != 200 || string(res.body) != "main only\n" {
			t.Fatalf("HTTP main read: status=%d body=%q", res.status, res.body)
		}
		if _, err := os.Stat(filepath.Join(feat, "main-only.txt")); !os.IsNotExist(err) {
			t.Fatalf("main-only.txt leaked into feature branch: %v", err)
		}

		if err := mainSrv.Unmount(); err != nil {
			t.Fatalf("unmount main: %v", err)
		}
		if err := branchSrv.Unmount(); err != nil {
			t.Fatalf("unmount branch: %v", err)
		}
		// Repeated Unmount must be safe (t.Cleanup calls it again).
		if err := mainSrv.Unmount(); err != nil {
			t.Fatalf("repeat unmount main: %v", err)
		}
		if err := branchSrv.Unmount(); err != nil {
			t.Fatalf("repeat unmount branch: %v", err)
		}
		data, err := os.ReadFile("/proc/self/mountinfo")
		if err != nil {
			t.Fatalf("read /proc/self/mountinfo: %v", err)
		}
		for _, mp := range []string{mainRoot, branchRoot} {
			for _, line := range strings.Split(string(data), "\n") {
				fields := strings.Fields(line)
				if len(fields) > 4 && fields[4] == mp {
					t.Fatalf("mountpoint %s still present in /proc/self/mountinfo: %s", mp, line)
				}
			}
		}
	})
}
