package remote

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func procModuleRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	dir := filepath.Dir(file)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("go.mod not found above %s", file)
		}
		dir = parent
	}
}

func procGoBinary(t *testing.T) string {
	t.Helper()
	if p, err := exec.LookPath("go"); err == nil {
		return p
	}
	name := "go"
	if runtime.GOOS == "windows" {
		name = "go.exe"
	}
	p := filepath.Join(runtime.GOROOT(), "bin", name)
	if _, err := os.Stat(p); err == nil {
		return p
	}
	t.Fatalf("go binary not found in PATH or %s", p)
	return ""
}

func procExeName(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

func procBuild(t *testing.T, root, goBin, out, pkg string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, goBin, "build", "-o", out, pkg)
	cmd.Dir = root
	outBytes, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go build %s: %v\n%s", pkg, err, outBytes)
	}
}

func procFreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatalf("release port: %v", err)
	}
	return port
}

type testProc struct {
	t       *testing.T
	name    string
	cmd     *exec.Cmd
	done    chan struct{}
	once    sync.Once
	logPath string
}

func procStart(t *testing.T, name, bin string, args []string, dir, logPath string) *testProc {
	t.Helper()
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatalf("create %s log: %v", name, err)
	}
	cmd := exec.Command(bin, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		t.Fatalf("start %s: %v", name, err)
	}
	p := &testProc{
		t:       t,
		name:    name,
		cmd:     cmd,
		done:    make(chan struct{}),
		logPath: logPath,
	}
	go func() {
		_ = cmd.Wait()
		_ = logFile.Close()
		close(p.done)
	}()
	t.Cleanup(func() { p.Kill() })
	return p
}

// Kill terminates the process and waits for it to exit. It is safe to call
// multiple times (cleanup plus explicit crash simulation).
func (p *testProc) Kill() {
	p.once.Do(func() {
		if p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
		<-p.done
	})
}

func (p *testProc) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (p *testProc) logText() string {
	data, _ := os.ReadFile(p.logPath)
	return string(data)
}

func procWaitHTTP(t *testing.T, p *testProc, url string, deadline time.Duration, wantStatus int) {
	t.Helper()
	client := &http.Client{Timeout: 500 * time.Millisecond}
	defer client.CloseIdleConnections()
	end := time.Now().Add(deadline)
	last := "no attempt"
	for time.Now().Before(end) {
		if p.exited() {
			p.Kill()
			t.Fatalf("%s exited before %s became ready; log:\n%s", p.name, url, p.logText())
		}
		resp, err := client.Get(url)
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == wantStatus {
				return
			}
			last = fmt.Sprintf("status=%d body=%s", resp.StatusCode, body)
		} else {
			last = err.Error()
		}
		time.Sleep(50 * time.Millisecond)
	}
	p.Kill()
	t.Fatalf("%s not ready at %s within %s (last: %s); log:\n%s", p.name, url, deadline, last, p.logText())
}

func procRequest(t *testing.T, method, url string, body []byte) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatalf("build %s %s: %v", method, url, err)
	}
	client := &http.Client{Timeout: 15 * time.Second}
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	data, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read %s %s: %v", method, url, err)
	}
	return resp.StatusCode, data
}

func procAssertNoDBFiles(t *testing.T, dir string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		name := strings.ToLower(d.Name())
		if strings.HasSuffix(name, ".db") || strings.Contains(name, ".db-") || strings.HasSuffix(name, ".db-journal") {
			return fmt.Errorf("unexpected database file in compute workdir: %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestProcRemoteStorageComputeNodes(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping multi-process binary test in -short mode")
	}
	root := procModuleRoot(t)
	goBin := procGoBinary(t)
	binDir := t.TempDir()
	storedBin := filepath.Join(binDir, procExeName("agentfs-stored"))
	daemonBin := filepath.Join(binDir, procExeName("agentfsd"))
	procBuild(t, root, goBin, storedBin, "./cmd/agentfs-stored")
	procBuild(t, root, goBin, daemonBin, "./cmd/agentfsd")

	workRoot := t.TempDir()
	storeDir := filepath.Join(workRoot, "store")
	computeDir := filepath.Join(workRoot, "compute")
	if err := os.MkdirAll(storeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(computeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(storeDir, "storage.db")

	storedPort := procFreePort(t)
	storedAddr := fmt.Sprintf("127.0.0.1:%d", storedPort)
	storedURL := "http://" + storedAddr
	stored := procStart(t, "agentfs-stored", storedBin,
		[]string{"--addr", storedAddr, "--db", dbPath}, root, filepath.Join(workRoot, "stored.log"))
	procWaitHTTP(t, stored, storedURL+"/v1/storage/healthz", 20*time.Second, http.StatusOK)

	c1Port := procFreePort(t)
	c1Addr := fmt.Sprintf("127.0.0.1:%d", c1Port)
	c1URL := "http://" + c1Addr
	c1 := procStart(t, "agentfsd-1", daemonBin,
		[]string{"--addr", c1Addr, "--remote-storage", storedURL, "--fuse-root=", "--lease-blocking=false"},
		computeDir, filepath.Join(workRoot, "agentfsd-1.log"))
	procWaitHTTP(t, c1, c1URL+"/healthz", 20*time.Second, http.StatusOK)

	status, body := procRequest(t, http.MethodPost, c1URL+"/v1/workspaces", []byte(`{"id":"w1"}`))
	if status != http.StatusOK {
		t.Fatalf("create workspace status=%d body=%s; agentfsd log:\n%s", status, body, c1.logText())
	}
	content := []byte("hello-remote-storage")
	status, body = procRequest(t, http.MethodPut, c1URL+"/v1/workspaces/w1/file?path=hello.txt", content)
	if status != http.StatusOK {
		t.Fatalf("write file status=%d body=%s; agentfsd log:\n%s", status, body, c1.logText())
	}
	status, body = procRequest(t, http.MethodGet, c1URL+"/v1/workspaces/w1/read?path=hello.txt", nil)
	if status != http.StatusOK || !bytes.Equal(body, content) {
		t.Fatalf("read file status=%d body=%q want=%q; agentfsd log:\n%s", status, body, content, c1.logText())
	}
	procAssertNoDBFiles(t, computeDir)

	// Hard-kill the first compute node (SIGKILL-like) and start a fresh one
	// against the same storage server.
	c1.Kill()

	c2Port := procFreePort(t)
	c2Addr := fmt.Sprintf("127.0.0.1:%d", c2Port)
	c2URL := "http://" + c2Addr
	c2 := procStart(t, "agentfsd-2", daemonBin,
		[]string{"--addr", c2Addr, "--remote-storage", storedURL, "--fuse-root=", "--lease-blocking=false"},
		computeDir, filepath.Join(workRoot, "agentfsd-2.log"))
	procWaitHTTP(t, c2, c2URL+"/healthz", 20*time.Second, http.StatusOK)

	status, body = procRequest(t, http.MethodGet, c2URL+"/v1/workspaces/w1/read?path=hello.txt", nil)
	if status != http.StatusOK || !bytes.Equal(body, content) {
		t.Fatalf("read after restart status=%d body=%q want=%q; agentfsd log:\n%s", status, body, content, c2.logText())
	}

	// The killed node's lease remains until TTL expiry; retry 409 lease_held
	// until the new compute node takes over and the write succeeds.
	newContent := []byte("written-after-kill")
	deadline := time.Now().Add(10 * time.Second)
	for {
		status, body = procRequest(t, http.MethodPut, c2URL+"/v1/workspaces/w1/file?path=after.txt", newContent)
		if status == http.StatusOK {
			break
		}
		if status == http.StatusConflict && bytes.Contains(body, []byte(`"code":"lease_held"`)) {
			if time.Now().After(deadline) {
				t.Fatalf("write after restart still lease_held after deadline; body=%s log:\n%s", body, c2.logText())
			}
			time.Sleep(100 * time.Millisecond)
			continue
		}
		t.Fatalf("write after restart status=%d body=%s; agentfsd log:\n%s", status, body, c2.logText())
	}
	status, body = procRequest(t, http.MethodGet, c2URL+"/v1/workspaces/w1/read?path=after.txt", nil)
	if status != http.StatusOK || !bytes.Equal(body, newContent) {
		t.Fatalf("read after.txt status=%d body=%q want=%q", status, body, newContent)
	}
	status, body = procRequest(t, http.MethodGet, c2URL+"/v1/workspaces/w1/read?path=hello.txt", nil)
	if status != http.StatusOK || !bytes.Equal(body, content) {
		t.Fatalf("old file lost after restart status=%d body=%q want=%q", status, body, content)
	}
	procAssertNoDBFiles(t, computeDir)
	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("storage server database missing: %v", err)
	}
}
