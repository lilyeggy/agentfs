//go:build linux

package fsfuse

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"agentfs/pkg/core"
	"agentfs/pkg/storage"
)

// runBash runs bash with the test binary's working directory (never inside a
// FUSE mount): during vfork the child touches its cwd before exec, and a FUSE
// cwd would deadlock against the in-process FUSE server under GC.
func runBash(t *testing.T, script string) (string, error) {
	t.Helper()
	cmd := exec.Command("bash", "-c", script)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func mustBash(t *testing.T, script string) string {
	t.Helper()
	out, err := runBash(t, script)
	if err != nil {
		t.Fatalf("bash -c %q failed: %v\n%s", script, err, out)
	}
	return out
}

func mountpointActive(mp string) bool {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 4 && fields[4] == mp {
			return true
		}
	}
	return false
}

// unmountServer unmounts srv and, only if that fails or leaves the exact
// mountpoint mounted, lazily unmounts that exact mountpoint as a last resort.
func unmountServer(srv *Server, mp string) error {
	err := srv.Unmount()
	if err == nil && !mountpointActive(mp) {
		return nil
	}
	out, ferr := exec.Command("fusermount3", "-u", "-z", mp).CombinedOutput()
	if mountpointActive(mp) {
		if err != nil {
			return fmt.Errorf("unmount %s: %v (fallback fusermount3: %v: %s)", mp, err, ferr, out)
		}
		return fmt.Errorf("mountpoint %s still active after Unmount (fallback fusermount3: %v: %s)", mp, ferr, out)
	}
	return err
}

// TestFuseSetattrTruncate verifies that truncating a file (shell `>` overwrite,
// python "w", os.Truncate/ftruncate while another writable handle is open, or
// growing a file) never leaves stale tail bytes from an open handle's buffer.
func TestFuseSetattrTruncate(t *testing.T) {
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
	if _, err := mgr.ForkBranch("w1", "feature/login", "main"); err != nil {
		t.Fatalf("fork feature/login: %v", err)
	}

	mainRoot := filepath.Join(base, "mnt-main")
	branchRoot := filepath.Join(base, "mnt-branches")
	mainSrv, err := Mount(mgr, mainRoot, false)
	if err != nil {
		t.Fatalf("Mount: %v", err)
	}
	mainMounted := true
	t.Cleanup(func() {
		if mainMounted {
			_ = unmountServer(mainSrv, mainRoot)
		}
	})
	branchSrv, err := MountBranch(mgr, branchRoot, false)
	if err != nil {
		t.Fatalf("MountBranch: %v", err)
	}
	branchMounted := true
	t.Cleanup(func() {
		if branchMounted {
			_ = unmountServer(branchSrv, branchRoot)
		}
	})

	branch := func(name string) *core.Branch {
		t.Helper()
		br, err := mgr.Branch("w1", name)
		if err != nil {
			t.Fatalf("Branch(w1, %q): %v", name, err)
		}
		return br
	}
	seed := func(br *core.Branch, rel, content string) {
		t.Helper()
		if _, err := br.Write(rel, []byte(content), core.WriteOptions{}); err != nil {
			t.Fatalf("seed %q: %v", rel, err)
		}
	}

	type target struct {
		name   string
		prefix string
		dir    string
		branch string
	}
	targets := []target{
		{name: "main mount", prefix: "mainfuse", dir: filepath.Join(mainRoot, "w1"), branch: "main"},
		{name: "branch mount main", prefix: "brmain", dir: filepath.Join(branchRoot, "w1", "main"), branch: "main"},
		{name: "branch mount feature", prefix: "brfeat", dir: filepath.Join(branchRoot, "w1", "feature%2Flogin"), branch: "feature/login"},
	}

	for _, tg := range targets {
		tg := tg
		t.Run(tg.name, func(t *testing.T) {
			br := branch(tg.branch)

			t.Run("shell overwrite shorter", func(t *testing.T) {
				name := tg.prefix + "-ov.txt"
				seed(br, name, "from-branch-login")
				if tg.branch != "main" {
					seed(branch("main"), name, "from-branch-login")
				}
				mustBash(t, fmt.Sprintf("echo -n vm-overwrite > %q", filepath.Join(tg.dir, name)))
				got, _, err := br.Read(name)
				if err != nil || string(got) != "vm-overwrite" {
					t.Fatalf("br.Read(%s) = %q err=%v; want %q", name, got, err, "vm-overwrite")
				}
				data, err := os.ReadFile(filepath.Join(tg.dir, name))
				if err != nil || string(data) != "vm-overwrite" {
					t.Fatalf("os.ReadFile(%s) = %q err=%v; want %q", name, data, err, "vm-overwrite")
				}
				if tg.branch != "main" {
					mainData, _, err := branch("main").Read(name)
					if err != nil || string(mainData) != "from-branch-login" {
						t.Fatalf("main branch %s = %q err=%v; want untouched %q", name, mainData, err, "from-branch-login")
					}
				}
			})

			t.Run("python open w shorter", func(t *testing.T) {
				if _, err := exec.LookPath("python3"); err != nil {
					t.Skipf("python3 unavailable: %v", err)
				}
				name := tg.prefix + "-py.txt"
				seed(br, name, "0123456789abcdef")
				path := filepath.Join(tg.dir, name)
				cmd := exec.Command("python3", "-c", "import sys; open(sys.argv[1], 'w').write('short')", path)
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("python3 write failed: %v\n%s", err, out)
				}
				got, _, err := br.Read(name)
				if err != nil || string(got) != "short" {
					t.Fatalf("br.Read(%s) = %q err=%v; want %q", name, got, err, "short")
				}
				data, err := os.ReadFile(path)
				if err != nil || string(data) != "short" {
					t.Fatalf("os.ReadFile(%s) = %q err=%v; want %q", name, data, err, "short")
				}
			})

			t.Run("truncate while open handle", func(t *testing.T) {
				name := tg.prefix + "-trunc-open.txt"
				seed(br, name, "0123456789abcdef")
				path := filepath.Join(tg.dir, name)
				f, err := os.OpenFile(path, os.O_WRONLY, 0)
				if err != nil {
					t.Fatalf("OpenFile(%s): %v", path, err)
				}
				closed := false
				defer func() {
					if !closed {
						_ = f.Close()
					}
				}()
				if err := os.Truncate(path, 4); err != nil {
					t.Fatalf("os.Truncate(4): %v", err)
				}
				// Store truncation must be visible immediately, before the open handle closes.
				got, _, err := br.Read(name)
				if err != nil || string(got) != "0123" {
					t.Fatalf("immediate br.Read after Truncate(4) = %q err=%v; want %q", got, err, "0123")
				}
				data, err := os.ReadFile(path)
				if err != nil || string(data) != "0123" {
					t.Fatalf("immediate os.ReadFile after Truncate(4) = %q err=%v; want %q", data, err, "0123")
				}
				if _, err := f.WriteAt([]byte("XY"), 0); err != nil {
					t.Fatalf("WriteAt(0, XY): %v", err)
				}
				if err := f.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
				closed = true
				got, _, err = br.Read(name)
				if err != nil || string(got) != "XY23" {
					t.Fatalf("final br.Read after Truncate(4)+WriteAt(0, XY) = %q err=%v; want %q", got, err, "XY23")
				}
				data, err = os.ReadFile(path)
				if err != nil || string(data) != "XY23" {
					t.Fatalf("final os.ReadFile = %q err=%v; want %q", data, err, "XY23")
				}
			})

			t.Run("truncate zero then shell write", func(t *testing.T) {
				name := tg.prefix + "-trunc-zero.txt"
				seed(br, name, "0123456789abcdef")
				path := filepath.Join(tg.dir, name)
				mustBash(t, fmt.Sprintf("truncate -s 0 %q", path))
				got, _, err := br.Read(name)
				if err != nil || len(got) != 0 {
					t.Fatalf("after truncate -s 0: br.Read = %q err=%v; want empty", got, err)
				}
				mustBash(t, fmt.Sprintf("echo -n abc > %q", path))
				got, _, err = br.Read(name)
				if err != nil || string(got) != "abc" {
					t.Fatalf("after truncate -s 0 + shell write: br.Read = %q err=%v; want %q", got, err, "abc")
				}
				data, err := os.ReadFile(filepath.Join(tg.dir, name))
				if err != nil || string(data) != "abc" {
					t.Fatalf("os.ReadFile = %q err=%v; want %q", data, err, "abc")
				}
			})

			t.Run("grow zero fills", func(t *testing.T) {
				// Path-based truncate (f == nil) while a writable handle is open.
				name := tg.prefix + "-grow-nil.txt"
				seed(br, name, "0123456789abcdef")
				path := filepath.Join(tg.dir, name)
				f, err := os.OpenFile(path, os.O_WRONLY, 0)
				if err != nil {
					t.Fatalf("OpenFile(%s): %v", path, err)
				}
				closed := false
				defer func() {
					if !closed {
						_ = f.Close()
					}
				}()
				if err := os.Truncate(path, 20); err != nil {
					t.Fatalf("os.Truncate(20): %v", err)
				}
				want := "0123456789abcdef\x00\x00\x00\x00"
				got, _, err := br.Read(name)
				if err != nil || string(got) != want {
					t.Fatalf("immediate br.Read after grow to 20 = %q err=%v; want %q", got, err, want)
				}
				data, err := os.ReadFile(path)
				if err != nil || string(data) != want {
					t.Fatalf("immediate os.ReadFile after grow to 20 = %q err=%v; want %q", data, err, want)
				}
				if err := f.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
				closed = true
				got, _, err = br.Read(name)
				if err != nil || string(got) != want {
					t.Fatalf("final br.Read after grow to 20 = %q err=%v; want %q", got, err, want)
				}
				data, err = os.ReadFile(path)
				if err != nil || string(data) != want {
					t.Fatalf("final os.ReadFile after grow to 20 = %q err=%v; want %q", data, err, want)
				}

				// fd-based ftruncate (f != nil) on an open writable handle.
				name2 := tg.prefix + "-grow-fd.txt"
				seed(br, name2, "abc")
				path2 := filepath.Join(tg.dir, name2)
				f2, err := os.OpenFile(path2, os.O_WRONLY, 0)
				if err != nil {
					t.Fatalf("OpenFile(%s): %v", path2, err)
				}
				closed2 := false
				defer func() {
					if !closed2 {
						_ = f2.Close()
					}
				}()
				if err := f2.Truncate(8); err != nil {
					t.Fatalf("f2.Truncate(8): %v", err)
				}
				want2 := "abc\x00\x00\x00\x00\x00"
				got, _, err = br.Read(name2)
				if err != nil || string(got) != want2 {
					t.Fatalf("immediate br.Read after ftruncate grow to 8 = %q err=%v; want %q", got, err, want2)
				}
				if err := f2.Close(); err != nil {
					t.Fatalf("Close f2: %v", err)
				}
				closed2 = true
				got, _, err = br.Read(name2)
				if err != nil || string(got) != want2 {
					t.Fatalf("final br.Read after ftruncate grow to 8 = %q err=%v; want %q", got, err, want2)
				}
				data, err = os.ReadFile(path2)
				if err != nil || string(data) != want2 {
					t.Fatalf("final os.ReadFile after ftruncate grow to 8 = %q err=%v; want %q", data, err, want2)
				}
			})

			t.Run("readonly state and branch root", func(t *testing.T) {
				const wantState = `{"phase":"planning"}`
				if _, _, err := br.PutState(map[string]any{"phase": "planning"}, "", ""); err != nil {
					t.Fatalf("PutState: %v", err)
				}
				statePath := filepath.Join(tg.dir, ".agent", "state.json")
				out, err := runBash(t, fmt.Sprintf("echo hack > %q", statePath))
				if err == nil {
					t.Fatalf("shell write to readonly state succeeded: %q", out)
				}
				if !strings.Contains(out, "Read-only file system") {
					t.Fatalf("shell write to readonly state: err=%v out=%q; want Read-only file system (EROFS)", err, out)
				}
				expectErrno(t, os.WriteFile(statePath, []byte("hack"), 0o644), syscall.EROFS, "write readonly state")
				state, _, err := br.GetState()
				if err != nil || string(state) != wantState {
					t.Fatalf("GetState after readonly attempt = %q err=%v; want %q", state, err, wantState)
				}
				data, err := os.ReadFile(filepath.Join(tg.dir, ".agent", "state.json"))
				if err != nil || string(data) != wantState {
					t.Fatalf("FUSE state.json = %q err=%v; want %q", data, err, wantState)
				}
				expectErrno(t, os.Chmod(tg.dir, 0o700), syscall.EPERM, "chmod branch/workspace root")
			})

			t.Run("concurrent overwrite and truncate", func(t *testing.T) {
				const nfiles = 3
				const workers = 6
				const iters = 8
				files := make([]string, nfiles)
				for i := range files {
					files[i] = fmt.Sprintf("%s-conc-%d.txt", tg.prefix, i)
					seed(br, files[i], "seed-content-0123456789")
				}
				own := make([]string, workers)
				for w := range own {
					own[w] = fmt.Sprintf("%s-conc-own-%d.txt", tg.prefix, w)
					seed(br, own[w], "seed-own-0123456789")
				}
				errCh := make(chan error, workers)
				var wg sync.WaitGroup
				for w := 0; w < workers; w++ {
					wg.Add(1)
					go func(w int) {
						defer wg.Done()
						for i := 0; i < iters; i++ {
							name := files[(w+i)%nfiles]
							if i%2 == 1 {
								name = own[w]
							}
							path := filepath.Join(tg.dir, name)
							switch w % 3 {
							case 0:
								// Equivalent to shell `echo -n payload > file`:
								// O_WRONLY|O_CREATE|O_TRUNC open then a short write.
								payload := fmt.Sprintf("v%d-%d", w, i)
								if err := os.WriteFile(path, []byte(payload), 0o644); err != nil {
									errCh <- fmt.Errorf("worker %d write %s: %v", w, name, err)
									return
								}
							case 1:
								if err := os.Truncate(path, int64((w+i)%7)); err != nil {
									errCh <- fmt.Errorf("worker %d truncate %s: %v", w, name, err)
									return
								}
							default:
								f, err := os.OpenFile(path, os.O_WRONLY, 0)
								if err != nil {
									errCh <- fmt.Errorf("worker %d open %s: %v", w, name, err)
									return
								}
								if err := f.Truncate(int64((w + i) % 5)); err != nil {
									_ = f.Close()
									errCh <- fmt.Errorf("worker %d ftruncate %s: %v", w, name, err)
									return
								}
								if _, err := f.WriteAt([]byte(fmt.Sprintf("z%d", i)), 0); err != nil {
									_ = f.Close()
									errCh <- fmt.Errorf("worker %d writeat %s: %v", w, name, err)
									return
								}
								if err := f.Close(); err != nil {
									errCh <- fmt.Errorf("worker %d close %s: %v", w, name, err)
									return
								}
							}
						}
					}(w)
				}
				wg.Wait()
				close(errCh)
				for err := range errCh {
					t.Fatalf("concurrent op failed: %v", err)
				}
				for _, name := range append(append([]string{}, files...), own...) {
					if _, _, err := br.Read(name); err != nil {
						t.Fatalf("br.Read(%s) after concurrency: %v", name, err)
					}
					data, err := os.ReadFile(filepath.Join(tg.dir, name))
					if err != nil {
						t.Fatalf("os.ReadFile(%s) after concurrency: %v", name, err)
					}
					if len(data) > 64 {
						t.Fatalf("os.ReadFile(%s) unexpectedly large (%d bytes) after concurrency", name, len(data))
					}
				}
			})
		})
	}

	if err := unmountServer(branchSrv, branchRoot); err != nil {
		t.Fatalf("unmount branch: %v", err)
	}
	branchMounted = false
	if err := unmountServer(mainSrv, mainRoot); err != nil {
		t.Fatalf("unmount main: %v", err)
	}
	mainMounted = false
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
}
