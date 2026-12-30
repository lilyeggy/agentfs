package httpapi_test

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func httpImportWantFile(t *testing.T, path string, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile %s: %v", path, err)
	}
	if string(got) != want {
		t.Fatalf("file %s = %q want %q", path, got, want)
	}
}

func TestImportHTTPEndpoints(t *testing.T) {
	e := newEnv(t)
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "a", "b", "c.txt"), []byte("hello-http"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "top.txt"), []byte("top"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "ignored"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "ignored", "x.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	r := e.json(http.MethodPost, "/v1/workspaces/import", map[string]any{
		"id":         "w1",
		"source_dir": src,
		"ignore":     []string{"ignored"},
	}, nil)
	wantStatus(t, r, 200)
	m := decodeMap(t, r)
	if m["files"].(float64) != 2 || m["commits"].(float64) != 1 {
		t.Fatalf("import response = %s", r.body)
	}
	ws, ok := m["workspace"].(map[string]any)
	if !ok || ws["id"] != "w1" {
		t.Fatalf("workspace in response = %#v", m["workspace"])
	}

	r = e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("a/b/c.txt"), nil, nil)
	wantStatus(t, r, 200)
	if string(r.body) != "hello-http" {
		t.Fatalf("read body = %q", r.body)
	}
	r = e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("ignored/x.txt"), nil, nil)
	wantStatus(t, r, 404)

	// Duplicate workspace id.
	r = e.json(http.MethodPost, "/v1/workspaces/import", map[string]any{
		"id":         "w1",
		"source_dir": src,
	}, nil)
	wantCode(t, r, 409, "workspace_exists")

	// Missing id / source_dir and nonexistent source.
	r = e.json(http.MethodPost, "/v1/workspaces/import", map[string]any{
		"source_dir": src,
	}, nil)
	wantCode(t, r, 400, "bad_request")
	r = e.json(http.MethodPost, "/v1/workspaces/import", map[string]any{
		"id": "w-nosrc",
	}, nil)
	wantCode(t, r, 400, "bad_request")
	r = e.json(http.MethodPost, "/v1/workspaces/import", map[string]any{
		"id":         "w-missing",
		"source_dir": filepath.Join(t.TempDir(), "does-not-exist"),
	}, nil)
	wantCode(t, r, 400, "invalid_source_dir")

	// Route no-conflict: POST with id "import" is an import when the workspace
	// is absent; GET /v1/workspaces/import then returns the workspace named
	// "import"; a second POST import still routes to import (409 exists).
	r = e.json(http.MethodPost, "/v1/workspaces/import", map[string]any{
		"id":         "import",
		"source_dir": src,
		"ignore":     []string{"ignored"},
	}, nil)
	wantStatus(t, r, 200)
	m = decodeMap(t, r)
	ws, ok = m["workspace"].(map[string]any)
	if !ok || ws["id"] != "import" {
		t.Fatalf("import workspace response = %s", r.body)
	}
	r = e.do(http.MethodGet, "/v1/workspaces/import", nil, nil)
	wantStatus(t, r, 200)
	m = decodeMap(t, r)
	if m["id"] != "import" {
		t.Fatalf("GET /v1/workspaces/import = %s", r.body)
	}
	r = e.json(http.MethodPost, "/v1/workspaces/import", map[string]any{
		"id":         "import",
		"source_dir": src,
	}, nil)
	wantCode(t, r, 409, "workspace_exists")
}

func TestExportHTTPEndpoints(t *testing.T) {
	e := newEnv(t)
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "base.txt"), []byte("main-v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "dir", "nested.txt"), []byte("n1"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := e.json(http.MethodPost, "/v1/workspaces/import", map[string]any{
		"id":         "w",
		"source_dir": src,
	}, nil)
	wantStatus(t, r, 200)

	r = e.json(http.MethodPost, "/v1/workspaces/w/branches", map[string]any{
		"name": "agent/x",
		"from": "main",
	}, nil)
	wantStatus(t, r, 200)
	r = e.do(http.MethodPut, "/v1/workspaces/w/file?branch=agent%2Fx&path="+qpath("base.txt"), []byte("branch-v2"), nil)
	wantStatus(t, r, 200)
	r = e.do(http.MethodPut, "/v1/workspaces/w/file?branch=agent%2Fx&path="+qpath("new.txt"), []byte("branch-only"), nil)
	wantStatus(t, r, 200)

	target := filepath.Join(t.TempDir(), "out")
	r = e.json(http.MethodPost, "/v1/workspaces/w/export", map[string]any{
		"branch":     "agent/x",
		"target_dir": target,
		"overwrite":  false,
	}, nil)
	wantStatus(t, r, 200)
	m := decodeMap(t, r)
	if m["branch"] != "agent/x" || m["head"] == "" || m["target_dir"] != target {
		t.Fatalf("export response = %s", r.body)
	}
	if m["files"].(float64) != 3 || m["dirs"].(float64) != 1 || m["symlinks"].(float64) != 0 {
		t.Fatalf("export counts = %s", r.body)
	}
	httpImportWantFile(t, filepath.Join(target, "base.txt"), "branch-v2")
	httpImportWantFile(t, filepath.Join(target, "new.txt"), "branch-only")
	httpImportWantFile(t, filepath.Join(target, "dir", "nested.txt"), "n1")

	// Non-empty target with overwrite=false.
	if err := os.WriteFile(filepath.Join(target, "base.txt"), []byte("local-old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "keep-me.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	r = e.json(http.MethodPost, "/v1/workspaces/w/export", map[string]any{
		"branch":     "agent/x",
		"target_dir": target,
		"overwrite":  false,
	}, nil)
	wantCode(t, r, 409, "target_not_empty")
	httpImportWantFile(t, filepath.Join(target, "base.txt"), "local-old")

	// overwrite=true replaces same-name files and preserves unrelated files.
	r = e.json(http.MethodPost, "/v1/workspaces/w/export", map[string]any{
		"branch":     "agent/x",
		"target_dir": target,
		"overwrite":  true,
	}, nil)
	wantStatus(t, r, 200)
	httpImportWantFile(t, filepath.Join(target, "base.txt"), "branch-v2")
	httpImportWantFile(t, filepath.Join(target, "new.txt"), "branch-only")
	httpImportWantFile(t, filepath.Join(target, "dir", "nested.txt"), "n1")
	httpImportWantFile(t, filepath.Join(target, "keep-me.txt"), "keep")

	// Empty branch defaults to main.
	targetMain := filepath.Join(t.TempDir(), "out-main")
	r = e.json(http.MethodPost, "/v1/workspaces/w/export", map[string]any{
		"target_dir": targetMain,
	}, nil)
	wantStatus(t, r, 200)
	m = decodeMap(t, r)
	if m["branch"] != "main" || m["files"].(float64) != 2 {
		t.Fatalf("default-branch export = %s", r.body)
	}
	httpImportWantFile(t, filepath.Join(targetMain, "base.txt"), "main-v1")
	if _, err := os.Stat(filepath.Join(targetMain, "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("main export included branch-only file: err=%v", err)
	}

	// Nonexistent branch.
	r = e.json(http.MethodPost, "/v1/workspaces/w/export", map[string]any{
		"branch":     "missing",
		"target_dir": filepath.Join(t.TempDir(), "out-missing"),
	}, nil)
	wantCode(t, r, 404, "branch_not_found")

	// Empty target_dir (and missing target_dir).
	r = e.json(http.MethodPost, "/v1/workspaces/w/export", map[string]any{
		"branch":     "main",
		"target_dir": "",
	}, nil)
	wantCode(t, r, 400, "bad_request")
	r = e.json(http.MethodPost, "/v1/workspaces/w/export", map[string]any{
		"branch": "main",
	}, nil)
	wantCode(t, r, 400, "bad_request")

	// Wrong method on export uses the unified JSON error envelope.
	r = e.do(http.MethodGet, "/v1/workspaces/w/export", nil, nil)
	wantCode(t, r, 405, "method_not_allowed")
}
