package core

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"agentfs/pkg/storage"
)

func crashBigData() []byte {
	n := 5<<20 + 12345
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i % 251)
	}
	return b
}

func crashStreamData(i int) []byte {
	n := 1<<20 + i*4093
	return bytes.Repeat([]byte{byte(0x41 + i%26)}, n)
}

func crashOrphanHash() string {
	return sha256Hex([]byte("orphan-uncommitted"))
}

// TestCrashHelperProcess is not a real test: it is the child process body used
// by the crash recovery tests. It performs writes against the real storage and
// manager, reports acknowledged commits on stdout and then blocks until the
// parent kills it (simulating SIGKILL / power loss).
func TestCrashHelperProcess(t *testing.T) {
	if os.Getenv("AGENTFS_CRASH_HELPER") != "1" {
		return
	}
	dbPath := os.Getenv("AGENTFS_CRASH_DB")
	mode := os.Getenv("AGENTFS_CRASH_MODE")
	fail := func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, format+"\n", args...)
		os.Exit(2)
	}
	st, err := storage.Open(dbPath)
	if err != nil {
		fail("storage.Open: %v", err)
	}
	m, err := NewManager(st)
	if err != nil {
		fail("NewManager: %v", err)
	}

	switch mode {
	case "acked":
		if _, err := m.CreateWorkspace("crash", []string{"/.agent"}); err != nil {
			fail("create: %v", err)
		}
		resA, err := m.Write("crash", "a.txt", []byte("acked-a"), WriteOptions{})
		if err != nil {
			fail("write a.txt: %v", err)
		}
		if _, _, err := m.PutState("crash", map[string]any{"k": "v"}, "", ""); err != nil {
			fail("put state: %v", err)
		}
		if _, err := m.CloneWorkspace("crash", "crash-clone"); err != nil {
			fail("clone: %v", err)
		}
		resBig, err := m.Write("crash", "big.bin", crashBigData(), WriteOptions{})
		if err != nil {
			fail("write big.bin: %v", err)
		}
		// Committed orphan object: written in its own transaction, never
		// referenced by a tree or branch.
		if err := st.WithTx("crash", func(tx *storage.Tx) error {
			return tx.PutObject(storage.Object{Hash: crashOrphanHash(), Kind: storage.KindBlob, Data: []byte("orphan")})
		}); err != nil {
			fail("put orphan: %v", err)
		}
		fmt.Printf("ACK a.txt %s %d\n", resA.ETag, resA.Generation)
		fmt.Printf("ACK big.bin %s %d\n", resBig.ETag, resBig.Generation)
		fmt.Println("READY")
	case "stream":
		if _, err := m.CreateWorkspace("stream", nil); err != nil {
			fail("create: %v", err)
		}
		for i := 0; i < 200; i++ {
			res, err := m.Write("stream", fmt.Sprintf("f%03d.bin", i), crashStreamData(i), WriteOptions{})
			if err != nil {
				fail("write %d: %v", i, err)
			}
			fmt.Printf("ACK %d %s\n", i, res.ETag)
		}
		fmt.Println("DONE")
	default:
		fail("unknown mode %q", mode)
	}
	time.Sleep(time.Hour)
}

type crashHelper struct {
	cmd     *exec.Cmd
	scanner *bufio.Scanner
	stderr  *bytes.Buffer
}

func startCrashHelper(t *testing.T, mode, dbPath string) *crashHelper {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestCrashHelperProcess$")
	cmd.Env = append(os.Environ(),
		"AGENTFS_CRASH_HELPER=1",
		"AGENTFS_CRASH_DB="+dbPath,
		"AGENTFS_CRASH_MODE="+mode,
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	return &crashHelper{cmd: cmd, scanner: sc, stderr: &stderr}
}

// kill terminates the helper with an uncatchable kill (TerminateProcess on
// Windows, SIGKILL on Unix) and waits for it, returning any output lines not
// yet consumed.
func (h *crashHelper) kill(t *testing.T, drain bool) []string {
	t.Helper()
	if h.cmd.Process != nil {
		_ = h.cmd.Process.Kill()
	}
	var rest []string
	if drain {
		for h.scanner.Scan() {
			rest = append(rest, h.scanner.Text())
		}
	}
	_ = h.cmd.Wait()
	return rest
}

func TestCrashRecoveryAckedWritesSurviveKill(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "crash-acked.db")
	h := startCrashHelper(t, "acked", dbPath)
	type ack struct {
		etag string
		gen  int64
	}
	acks := map[string]ack{}
	ready := false
	for h.scanner.Scan() {
		line := h.scanner.Text()
		if line == "READY" {
			ready = true
			break
		}
		if strings.HasPrefix(line, "ACK ") {
			f := strings.Fields(line)
			gen, _ := strconv.ParseInt(f[3], 10, 64)
			acks[f[1]] = ack{etag: f[2], gen: gen}
		}
	}
	if !ready {
		h.kill(t, false)
		t.Fatalf("helper did not reach READY; stderr=%s", h.stderr.String())
	}
	if len(acks) != 2 {
		h.kill(t, false)
		t.Fatalf("got acks %v, want 2", acks)
	}
	h.kill(t, false)

	m := openFreshManager(t, dbPath)
	defer m.Close()

	ws, err := m.GetWorkspace("crash")
	if err != nil {
		t.Fatalf("workspace missing after kill: %v", err)
	}
	if ws.Generation != acks["big.bin"].gen {
		t.Fatalf("recovered generation = %d, want %d", ws.Generation, acks["big.bin"].gen)
	}

	data, meta, err := m.Read("crash", "a.txt")
	if err != nil || string(data) != "acked-a" {
		t.Fatalf("a.txt after kill: %q err=%v", data, err)
	}
	if meta.ETag != acks["a.txt"].etag || meta.ETag != hexSHA(data) {
		t.Fatalf("a.txt etag = %s, acked %s", meta.ETag, acks["a.txt"].etag)
	}

	big := crashBigData()
	data, meta, err = m.Read("crash", "big.bin")
	if err != nil || !bytes.Equal(data, big) {
		t.Fatalf("big.bin after kill: len=%d err=%v", len(data), err)
	}
	if meta.ETag != acks["big.bin"].etag || meta.ETag != hexSHA(big) {
		t.Fatalf("big.bin etag = %s, acked %s", meta.ETag, acks["big.bin"].etag)
	}

	stateBody, stateETag, err := m.GetState("crash")
	if err != nil || string(stateBody) != `{"k":"v"}` || stateETag != hexSHA([]byte(`{"k":"v"}`)) {
		t.Fatalf("state after kill: body=%q etag=%s err=%v", stateBody, stateETag, err)
	}

	// Clone survived the source kill and shares the persisted object namespace.
	// The clone was taken before big.bin was written, so it keeps the earlier
	// snapshot (a.txt and state) and does not contain big.bin.
	if cd, _, err := m.Read("crash-clone", "a.txt"); err != nil || string(cd) != "acked-a" {
		t.Fatalf("clone a.txt after kill: %q err=%v", cd, err)
	}
	_, _, err = m.Read("crash-clone", "big.bin")
	wantErr(t, err, 404, "not_found")
	if cb, _, err := m.GetState("crash-clone"); err != nil || string(cb) != `{"k":"v"}` {
		t.Fatalf("clone state after kill: %q err=%v", cb, err)
	}
	if cw, err := m.GetWorkspace("crash-clone"); err != nil || cw.Generation != 1 {
		t.Fatalf("clone workspace after kill: %+v err=%v", cw, err)
	}

	// readonly_prefixes survived the restart.
	_, err = m.Write("crash", ".agent/state.json", []byte(`{}`), WriteOptions{})
	wantErr(t, err, 403, "readonly_prefix")
	// State endpoints still bypass readonly after restart.
	if _, _, err := m.PutState("crash", map[string]any{"k": "v2"}, stateETag, ""); err != nil {
		t.Fatalf("PutState after restart: %v", err)
	}

	// The orphan object was committed but never referenced; it is present in
	// storage and harmless to workspace reads/tree.
	obj, ok, err := m.Store().GetObject("crash", crashOrphanHash())
	if err != nil || !ok || obj.Kind != storage.KindBlob || string(obj.Data) != "orphan" {
		t.Fatalf("orphan object = %+v ok=%v err=%v", obj, ok, err)
	}
	tree, err := m.Tree("crash", "")
	if err != nil {
		t.Fatalf("Tree after kill: %v", err)
	}
	if len(tree) != 4 {
		t.Fatalf("tree entries after kill = %d (%+v), want 4", len(tree), tree)
	}

	// The recovered database accepts new commits.
	beforePost, err := m.GetWorkspace("crash")
	if err != nil {
		t.Fatalf("GetWorkspace before post write: %v", err)
	}
	res, err := m.Write("crash", "post.txt", []byte("post"), WriteOptions{})
	if err != nil {
		t.Fatalf("write after recovery: %v", err)
	}
	if res.Generation != beforePost.Generation+1 {
		t.Fatalf("generation after post write = %d, want %d", res.Generation, beforePost.Generation+1)
	}
}

func TestCrashRecoveryMidWriteStream(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "crash-stream.db")
	h := startCrashHelper(t, "stream", dbPath)
	acked := map[int]string{}
	killed := false
	for h.scanner.Scan() {
		line := h.scanner.Text()
		if !strings.HasPrefix(line, "ACK ") {
			continue
		}
		f := strings.Fields(line)
		idx, err := strconv.Atoi(f[1])
		if err != nil {
			continue
		}
		acked[idx] = f[2]
		if !killed && len(acked) >= 3 {
			_ = h.cmd.Process.Kill()
			killed = true
		}
	}
	if !killed {
		t.Fatalf("helper ended before kill; stderr=%s", h.stderr.String())
	}
	_ = h.cmd.Wait()
	if len(acked) < 3 {
		t.Fatalf("expected at least 3 acknowledged writes, got %d", len(acked))
	}

	m := openFreshManager(t, dbPath)
	ws, err := m.GetWorkspace("stream")
	if err != nil {
		t.Fatalf("workspace missing after mid-write kill: %v", err)
	}

	// Every acknowledged write must be present and byte-identical.
	for idx, etag := range acked {
		rel := fmt.Sprintf("f%03d.bin", idx)
		data, meta, err := m.Read("stream", rel)
		if err != nil {
			t.Fatalf("acked %s missing after kill: %v", rel, err)
		}
		if !bytes.Equal(data, crashStreamData(idx)) {
			t.Fatalf("acked %s content corrupted after kill", rel)
		}
		if meta.ETag != etag || meta.ETag != hexSHA(data) {
			t.Fatalf("acked %s etag=%s want=%s", rel, meta.ETag, etag)
		}
	}

	// Any file that does exist (including commits completed after the last
	// printed ACK) must be complete and consistent; no partial writes.
	list, err := m.List("stream", "")
	if err != nil {
		t.Fatalf("List after kill: %v", err)
	}
	existing := 0
	for _, e := range list {
		var idx int
		if _, err := fmt.Sscanf(e.Name, "f%03d.bin", &idx); err != nil {
			t.Fatalf("unexpected entry %q after kill", e.Name)
		}
		data, meta, err := m.Read("stream", e.Name)
		if err != nil {
			t.Fatalf("read %s: %v", e.Name, err)
		}
		if !bytes.Equal(data, crashStreamData(idx)) {
			t.Fatalf("%s exists after kill but content is partial/corrupt (len %d, want %d)", e.Name, len(data), len(crashStreamData(idx)))
		}
		if meta.ETag != hexSHA(data) {
			t.Fatalf("%s etag mismatch after kill", e.Name)
		}
		existing++
	}
	if existing < len(acked) {
		t.Fatalf("existing files %d < acked %d", existing, len(acked))
	}
	// Each committed write is one generation bump from the initial commit.
	if ws.Generation != int64(1+existing) {
		t.Fatalf("generation = %d, want %d (1 + %d existing files)", ws.Generation, int64(1+existing), existing)
	}

	// Database is usable after crash recovery.
	res, err := m.Write("stream", "after.txt", []byte("after"), WriteOptions{})
	if err != nil {
		t.Fatalf("write after crash recovery: %v", err)
	}
	if res.Generation != ws.Generation+1 {
		t.Fatalf("post-recovery generation = %d, want %d", res.Generation, ws.Generation+1)
	}
	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen once more: acknowledged writes, post-recovery write and
	// generation all survive.
	m2 := openFreshManager(t, dbPath)
	defer m2.Close()
	ws2, err := m2.GetWorkspace("stream")
	if err != nil || ws2.Generation != ws.Generation+1 {
		t.Fatalf("second reopen workspace=%+v err=%v", ws2, err)
	}
	for idx := range acked {
		data, _, err := m2.Read("stream", fmt.Sprintf("f%03d.bin", idx))
		if err != nil || !bytes.Equal(data, crashStreamData(idx)) {
			t.Fatalf("second reopen acked %d missing/corrupt: err=%v", idx, err)
		}
	}
	if data, _, err := m2.Read("stream", "after.txt"); err != nil || string(data) != "after" {
		t.Fatalf("second reopen after.txt = %q err=%v", data, err)
	}
}
