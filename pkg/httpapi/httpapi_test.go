package httpapi_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"agentfs/pkg/core"
	"agentfs/pkg/httpapi"
	"agentfs/pkg/storage"
)

type testEnv struct {
	t      *testing.T
	dbPath string
	mgr    *core.Manager
	srv    *httptest.Server
}

func newEnv(t *testing.T) *testEnv {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "agentfs.db")
	e := &testEnv{t: t, dbPath: dbPath}
	e.start()
	t.Cleanup(e.stop)
	return e
}

func (e *testEnv) start() {
	e.t.Helper()
	st, err := storage.Open(e.dbPath)
	if err != nil {
		e.t.Fatalf("storage.Open: %v", err)
	}
	mgr, err := core.NewManager(st)
	if err != nil {
		_ = st.Close()
		e.t.Fatalf("core.NewManager: %v", err)
	}
	e.mgr = mgr
	e.srv = httptest.NewServer(httpapi.New(mgr))
}

func (e *testEnv) stop() {
	if e.srv != nil {
		e.srv.Close()
		e.srv = nil
	}
	if e.mgr != nil {
		_ = e.mgr.Close()
		e.mgr = nil
	}
}

func (e *testEnv) restart() {
	e.t.Helper()
	e.stop()
	e.start()
}

type resp struct {
	status int
	header http.Header
	body   []byte
}

func (e *testEnv) do(method, path string, body []byte, headers map[string]string) resp {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, e.srv.URL+path, rd)
	if err != nil {
		e.t.Fatalf("NewRequest: %v", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer r.Body.Close()
	data, err := io.ReadAll(r.Body)
	if err != nil {
		e.t.Fatalf("read response: %v", err)
	}
	return resp{status: r.StatusCode, header: r.Header, body: data}
}

func (e *testEnv) json(method, path string, v any, headers map[string]string) resp {
	e.t.Helper()
	var body []byte
	if v != nil {
		var err error
		body, err = json.Marshal(v)
		if err != nil {
			e.t.Fatal(err)
		}
		if headers == nil {
			headers = map[string]string{}
		}
		if _, ok := headers["Content-Type"]; !ok {
			headers["Content-Type"] = "application/json"
		}
	}
	return e.do(method, path, body, headers)
}

func decodeMap(t *testing.T, r resp) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(r.body, &m); err != nil {
		t.Fatalf("decode body %q: %v", r.body, err)
	}
	return m
}

func wantStatus(t *testing.T, r resp, status int) {
	t.Helper()
	if r.status != status {
		t.Fatalf("status = %d want %d body=%s", r.status, status, r.body)
	}
}

func wantCode(t *testing.T, r resp, status int, code string) map[string]any {
	t.Helper()
	if r.status != status {
		t.Fatalf("status = %d want %d body=%s", r.status, status, r.body)
	}
	m := decodeMap(t, r)
	if m["code"] != code {
		t.Fatalf("code = %v want %s body=%s", m["code"], code, r.body)
	}
	if _, ok := m["error"].(string); !ok {
		t.Fatalf("error message missing: %s", r.body)
	}
	return m
}

func sha256hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func qpath(rel string) string {
	return url.QueryEscape(rel)
}

func TestWorkspacesAndFileEndpoints(t *testing.T) {
	e := newEnv(t)

	// 0. healthz
	r := e.do(http.MethodGet, "/healthz", nil, nil)
	wantStatus(t, r, 200)
	if m := decodeMap(t, r); m["ok"] != true {
		t.Fatalf("healthz = %s", r.body)
	}

	// 1. create workspace
	r = e.json(http.MethodPost, "/v1/workspaces", map[string]any{"id": "w1", "readonly_prefixes": []string{"/.agent"}}, nil)
	wantStatus(t, r, 200)
	ws := decodeMap(t, r)
	if ws["id"] != "w1" || ws["generation"].(float64) != 1 || ws["created_at"].(float64) <= 0 {
		t.Fatalf("create ws = %s", r.body)
	}
	wantCode(t, e.json(http.MethodPost, "/v1/workspaces", map[string]any{"id": "w1"}, nil), 409, "workspace_exists")
	wantCode(t, e.json(http.MethodPost, "/v1/workspaces", map[string]any{"id": "bad id"}, nil), 400, "invalid_workspace_id")
	wantCode(t, e.do(http.MethodPost, "/v1/workspaces", []byte("{bad"), map[string]string{"Content-Type": "application/json"}), 400, "bad_request")

	// 2. list sorted
	wantStatus(t, e.json(http.MethodPost, "/v1/workspaces", map[string]any{"id": "w0"}, nil), 200)
	r = e.do(http.MethodGet, "/v1/workspaces", nil, nil)
	wantStatus(t, r, 200)
	var list struct {
		Workspaces []core.WorkspaceInfo `json:"workspaces"`
	}
	if err := json.Unmarshal(r.body, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Workspaces) != 2 || list.Workspaces[0].ID != "w0" || list.Workspaces[1].ID != "w1" {
		t.Fatalf("list = %s", r.body)
	}

	// 3. get workspace
	r = e.do(http.MethodGet, "/v1/workspaces/w1", nil, nil)
	wantStatus(t, r, 200)
	if decodeMap(t, r)["id"] != "w1" {
		t.Fatalf("get ws = %s", r.body)
	}
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/nope", nil, nil), 404, "workspace_not_found")
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/bad%20id", nil, nil), 400, "invalid_workspace_id")

	// 7. PUT file (auto parents, default mode 0644, generation 2)
	r = e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath("a/b.txt"), []byte("hello"), nil)
	wantStatus(t, r, 200)
	put := decodeMap(t, r)
	etagHello := sha256hex([]byte("hello"))
	if put["path"] != "a/b.txt" || put["bytes"].(float64) != 5 || put["etag"] != etagHello || put["generation"].(float64) != 2 {
		t.Fatalf("put = %s", r.body)
	}
	if r.header.Get("ETag") != etagHello {
		t.Fatalf("put ETag header = %q want %q", r.header.Get("ETag"), etagHello)
	}

	// 6. read file
	r = e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("a/b.txt"), nil, nil)
	wantStatus(t, r, 200)
	if string(r.body) != "hello" || r.header.Get("ETag") != etagHello || r.header.Get("X-Mode") != "0644" {
		t.Fatalf("read body=%q headers=%v", r.body, r.header)
	}
	if _, err := strconv.ParseInt(r.header.Get("X-Mtime"), 10, 64); err != nil {
		t.Fatalf("X-Mtime = %q", r.header.Get("X-Mtime"))
	}

	// mode set on overwrite, preserved when omitted
	r = e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath("a/b.txt"), []byte("v2"), map[string]string{"X-Mode": "0755"})
	wantStatus(t, r, 200)
	r = e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("a/b.txt"), nil, nil)
	if r.header.Get("X-Mode") != "0755" || string(r.body) != "v2" {
		t.Fatalf("after mode write: body=%q mode=%q", r.body, r.header.Get("X-Mode"))
	}
	etagV2 := r.header.Get("ETag")
	r = e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath("a/b.txt"), []byte("v3"), nil)
	wantStatus(t, r, 200)
	r = e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("a/b.txt"), nil, nil)
	if r.header.Get("X-Mode") != "0755" {
		t.Fatalf("mode reset on overwrite: %q", r.header.Get("X-Mode"))
	}
	etagV3 := r.header.Get("ETag")
	if etagV3 == etagV2 || etagV3 != sha256hex([]byte("v3")) {
		t.Fatalf("etagV3 = %q", etagV3)
	}
	wantCode(t, e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath("a/b.txt"), []byte("x"), map[string]string{"X-Mode": "not-a-mode"}), 400, "bad_request")

	// CAS on PUT
	r = e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath("a/b.txt"), []byte("x"), map[string]string{"If-Match": "stale"})
	m := wantCode(t, r, 409, "precondition_failed")
	if m["current_etag"] != etagV3 || r.header.Get("ETag") != etagV3 {
		t.Fatalf("stale If-Match conflict = %s header=%q", r.body, r.header.Get("ETag"))
	}
	r = e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath("a/b.txt"), []byte("v4"), map[string]string{"If-Match": `W/"` + etagV3 + `"`})
	wantStatus(t, r, 200)
	etagV4 := decodeMap(t, r)["etag"].(string)
	if etagV4 != sha256hex([]byte("v4")) {
		t.Fatalf("fresh If-Match etag = %q", etagV4)
	}
	r = e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath("a/b.txt"), []byte("x"), map[string]string{"If-None-Match": "*"})
	m = wantCode(t, r, 409, "precondition_failed")
	if m["current_etag"] != etagV4 {
		t.Fatalf("If-None-Match conflict = %s", r.body)
	}
	r = e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath("created.txt"), []byte("new"), map[string]string{"If-None-Match": "*"})
	wantStatus(t, r, 200)
	r = e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath("missing.txt"), []byte("x"), map[string]string{"If-Match": "*"})
	m = wantCode(t, r, 409, "precondition_failed")
	if _, present := m["current_etag"]; present {
		t.Fatalf("missing-target conflict should omit current_etag: %s", r.body)
	}
	if r.header.Get("ETag") != "" {
		t.Fatalf("missing-target conflict ETag header = %q", r.header.Get("ETag"))
	}

	// path validation and read errors
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("a"), nil, nil), 400, "is_dir")
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("nope"), nil, nil), 404, "not_found")
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("../escape"), nil, nil), 400, "invalid_path")
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/w1/read?path=bad%00name", nil, nil), 400, "invalid_path")
	wantCode(t, e.do(http.MethodPut, "/v1/workspaces/w1/file?path=", []byte("x"), nil), 400, "invalid_path")
	wantCode(t, e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath("a"), []byte("x"), nil), 409, "is_dir")

	// 8. list / 9. tree
	r = e.do(http.MethodGet, "/v1/workspaces/w1/list?path=", nil, nil)
	wantStatus(t, r, 200)
	var entries struct {
		Entries []core.EntryInfo `json:"entries"`
	}
	if err := json.Unmarshal(r.body, &entries); err != nil {
		t.Fatal(err)
	}
	if len(entries.Entries) != 2 || entries.Entries[0].Path != "a" || entries.Entries[1].Path != "created.txt" {
		t.Fatalf("list root = %s", r.body)
	}
	if entries.Entries[0].Type != "dir" || entries.Entries[0].Mode != "0755" {
		t.Fatalf("dir entry = %+v", entries.Entries[0])
	}
	r = e.do(http.MethodGet, "/v1/workspaces/w1/list?path="+qpath("a"), nil, nil)
	wantStatus(t, r, 200)
	entries.Entries = nil
	_ = json.Unmarshal(r.body, &entries)
	if len(entries.Entries) != 1 || entries.Entries[0].Path != "a/b.txt" || entries.Entries[0].Name != "b.txt" || entries.Entries[0].Mode != "0755" {
		t.Fatalf("list a = %s", r.body)
	}
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/w1/list?path="+qpath("a/b.txt"), nil, nil), 400, "not_a_dir")
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/w1/list?path="+qpath("nope"), nil, nil), 404, "not_found")

	r = e.do(http.MethodGet, "/v1/workspaces/w1/tree?path=", nil, nil)
	wantStatus(t, r, 200)
	entries.Entries = nil
	_ = json.Unmarshal(r.body, &entries)
	var paths []string
	for _, en := range entries.Entries {
		paths = append(paths, en.Path)
	}
	if strings.Join(paths, ",") != "a,a/b.txt,created.txt" {
		t.Fatalf("tree root paths = %v", paths)
	}
	r = e.do(http.MethodGet, "/v1/workspaces/w1/tree?path="+qpath("a"), nil, nil)
	entries.Entries = nil
	_ = json.Unmarshal(r.body, &entries)
	if len(entries.Entries) != 1 || entries.Entries[0].Path != "a/b.txt" {
		t.Fatalf("tree a = %s", r.body)
	}
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/w1/tree?path="+qpath("a/b.txt"), nil, nil), 400, "not_a_dir")
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/w1/tree?path="+qpath("nope"), nil, nil), 404, "not_found")

	// 10. delete
	wantCode(t, e.json(http.MethodPost, "/v1/workspaces/w1/delete", map[string]any{"path": "a", "recursive": false}, nil), 409, "dir_not_empty")
	wantCode(t, e.json(http.MethodPost, "/v1/workspaces/w1/delete", map[string]any{"path": "", "recursive": true}, nil), 400, "invalid_path")
	wantCode(t, e.json(http.MethodPost, "/v1/workspaces/w1/delete", map[string]any{"path": "nope", "recursive": false}, nil), 404, "not_found")
	r = e.json(http.MethodPost, "/v1/workspaces/w1/delete", map[string]any{"path": "a", "recursive": true}, nil)
	wantStatus(t, r, 200)
	if decodeMap(t, r)["deleted"] != true {
		t.Fatalf("delete = %s", r.body)
	}
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("a/b.txt"), nil, nil), 404, "not_found")
	wantStatus(t, e.json(http.MethodPost, "/v1/workspaces/w1/delete", map[string]any{"path": "created.txt"}, nil), 200)
	wantCode(t, e.json(http.MethodPost, "/v1/workspaces/w1/delete", map[string]any{"path": "created.txt"}, nil), 404, "not_found")

	// 11. move: preserve mode/mtime, overwrite semantics, root/readonly errors.
	wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath("bin/calc.sh"), []byte("#!/bin/sh\n"), map[string]string{"X-Mode": "0755"}), 200)
	// Pin a known mtime through the core layer so the test can assert preservation.
	if err := e.mgr.SetAttr("w1", "bin/calc.sh", core.SetAttrOptions{Mtime: ptrInt64(123456789)}); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath("dest/old.txt"), []byte("old"), nil), 200)
	r = e.json(http.MethodPost, "/v1/workspaces/w1/move", map[string]any{"from": "bin/calc.sh", "to": "moved/calc2.sh", "overwrite": false}, nil)
	wantStatus(t, r, 200)
	if decodeMap(t, r)["moved"] != true {
		t.Fatalf("move = %s", r.body)
	}
	r = e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("moved/calc2.sh"), nil, nil)
	wantStatus(t, r, 200)
	if r.header.Get("X-Mode") != "0755" || r.header.Get("X-Mtime") != "123456789" || string(r.body) != "#!/bin/sh\n" {
		t.Fatalf("moved file headers=%v body=%q", r.header, r.body)
	}
	wantCode(t, e.json(http.MethodPost, "/v1/workspaces/w1/move", map[string]any{"from": "moved/calc2.sh", "to": "dest/old.txt"}, nil), 409, "already_exists")
	wantStatus(t, e.json(http.MethodPost, "/v1/workspaces/w1/move", map[string]any{"from": "moved/calc2.sh", "to": "dest/old.txt", "overwrite": true}, nil), 200)
	r = e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("dest/old.txt"), nil, nil)
	if r.header.Get("X-Mode") != "0755" || r.header.Get("X-Mtime") != "123456789" {
		t.Fatalf("overwrite move did not preserve: headers=%v", r.header)
	}
	wantCode(t, e.json(http.MethodPost, "/v1/workspaces/w1/move", map[string]any{"from": "nope", "to": "x"}, nil), 404, "not_found")
	wantCode(t, e.json(http.MethodPost, "/v1/workspaces/w1/move", map[string]any{"from": "", "to": "x"}, nil), 400, "invalid_path")
	wantCode(t, e.json(http.MethodPost, "/v1/workspaces/w1/move", map[string]any{"from": "x", "to": ""}, nil), 400, "invalid_path")
	wantCode(t, e.json(http.MethodPost, "/v1/workspaces/w1/move", map[string]any{"from": "dest", "to": "dest/inside"}, nil), 400, "invalid_path")

	// readonly_prefix enforcement on file/delete/move.
	wantCode(t, e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath(".agent/state.json"), []byte(`{}`), nil), 403, "readonly_prefix")
	wantCode(t, e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath(".agent/x.txt"), []byte(`x`), nil), 403, "readonly_prefix")
	wantCode(t, e.json(http.MethodPost, "/v1/workspaces/w1/delete", map[string]any{"path": ".agent/state.json"}, nil), 403, "readonly_prefix")
	wantCode(t, e.json(http.MethodPost, "/v1/workspaces/w1/delete", map[string]any{"path": ".agent", "recursive": true}, nil), 403, "readonly_prefix")
	wantCode(t, e.json(http.MethodPost, "/v1/workspaces/w1/move", map[string]any{"from": ".agent/state.json", "to": "state.json"}, nil), 403, "readonly_prefix")
	wantCode(t, e.json(http.MethodPost, "/v1/workspaces/w1/move", map[string]any{"from": "dest/old.txt", "to": ".agent/state.json", "overwrite": true}, nil), 403, "readonly_prefix")

	// unknown route / wrong method use JSON envelope
	wantCode(t, e.do(http.MethodGet, "/nope", nil, nil), 404, "not_found")
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/w1/file?path=x", nil, nil), 405, "method_not_allowed")
	wantCode(t, e.do(http.MethodDelete, "/healthz", nil, nil), 405, "method_not_allowed")
}

func ptrInt64(v int64) *int64 { return &v }

func TestStateEndpoints(t *testing.T) {
	e := newEnv(t)
	wantStatus(t, e.json(http.MethodPost, "/v1/workspaces", map[string]any{"id": "w1", "readonly_prefixes": []string{"/.agent"}}, nil), 200)
	wantStatus(t, e.json(http.MethodPost, "/v1/workspaces", map[string]any{"id": "w2"}, nil), 200)

	// GET missing state -> 200 "{}" with no ETag header.
	r := e.do(http.MethodGet, "/v1/workspaces/w1/state", nil, nil)
	wantStatus(t, r, 200)
	if string(r.body) != "{}" || r.header.Get("ETag") != "" {
		t.Fatalf("missing state body=%q etag=%q", r.body, r.header.Get("ETag"))
	}
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/nope/state", nil, nil), 404, "workspace_not_found")

	// PUT create-only with If-None-Match: *.
	state1 := []byte(`{"phase":"planning","nested":{"a":1},"agent":"test"}`)
	r = e.do(http.MethodPut, "/v1/workspaces/w1/state", state1, map[string]string{"Content-Type": "application/json", "If-None-Match": "*"})
	wantStatus(t, r, 200)
	canonical1 := []byte(`{"agent":"test","nested":{"a":1},"phase":"planning"}`)
	if !bytes.Equal(r.body, canonical1) {
		t.Fatalf("canonical put = %s want %s", r.body, canonical1)
	}
	etag0 := r.header.Get("ETag")
	if etag0 != sha256hex(canonical1) {
		t.Fatalf("etag0 = %q want %q", etag0, sha256hex(canonical1))
	}

	// Second create-only conflicts with current_etag.
	r = e.do(http.MethodPut, "/v1/workspaces/w1/state", []byte(`{"phase":"hijack"}`), map[string]string{"Content-Type": "application/json", "If-None-Match": "*"})
	m := wantCode(t, r, 409, "state_conflict")
	if m["current_etag"] != etag0 || r.header.Get("ETag") != etag0 {
		t.Fatalf("state conflict = %s header=%q want=%q", r.body, r.header.Get("ETag"), etag0)
	}

	// GET returns canonical bytes + same ETag.
	r = e.do(http.MethodGet, "/v1/workspaces/w1/state", nil, nil)
	wantStatus(t, r, 200)
	if !bytes.Equal(r.body, canonical1) || r.header.Get("ETag") != etag0 {
		t.Fatalf("get state body=%s etag=%q want=%q", r.body, r.header.Get("ETag"), etag0)
	}

	// PATCH merge with fresh If-Match.
	r = e.do(http.MethodPatch, "/v1/workspaces/w1/state", []byte(`{"phase":"editing","nested":{"b":2},"step":1}`), map[string]string{"Content-Type": "application/json", "If-Match": etag0})
	wantStatus(t, r, 200)
	canonical2 := []byte(`{"agent":"test","nested":{"a":1,"b":2},"phase":"editing","step":1}`)
	if !bytes.Equal(r.body, canonical2) {
		t.Fatalf("patched = %s want %s", r.body, canonical2)
	}
	etag1 := r.header.Get("ETag")
	if etag1 != sha256hex(canonical2) || etag1 == etag0 {
		t.Fatalf("etag1 = %q", etag1)
	}

	// Stale If-Match conflicts with latest etag.
	r = e.do(http.MethodPatch, "/v1/workspaces/w1/state", []byte(`{"step":2}`), map[string]string{"Content-Type": "application/json", "If-Match": etag0})
	m = wantCode(t, r, 409, "state_conflict")
	if m["current_etag"] != etag1 || r.header.Get("ETag") != etag1 {
		t.Fatalf("stale patch = %s header=%q", r.body, r.header.Get("ETag"))
	}

	// PATCH null deletes keys and nested objects merge (RFC 7396).
	r = e.do(http.MethodPatch, "/v1/workspaces/w1/state", []byte(`{"nested":{"a":null,"c":3},"step":null}`), map[string]string{"Content-Type": "application/json", "If-Match": etag1})
	wantStatus(t, r, 200)
	canonical3 := []byte(`{"agent":"test","nested":{"b":2,"c":3},"phase":"editing"}`)
	if !bytes.Equal(r.body, canonical3) {
		t.Fatalf("merge patch = %s want %s", r.body, canonical3)
	}
	etag2 := r.header.Get("ETag")
	if etag2 == etag1 || etag2 != sha256hex(canonical3) {
		t.Fatalf("etag2 = %q want %q", etag2, sha256hex(canonical3))
	}

	// If-Match: * works on existing state; If-Match on missing conflicts without current_etag.
	r = e.do(http.MethodPut, "/v1/workspaces/w1/state", []byte(`{"x":1}`), map[string]string{"Content-Type": "application/json", "If-Match": "*"})
	wantStatus(t, r, 200)
	etag3 := r.header.Get("ETag")
	if string(r.body) != `{"x":1}` {
		t.Fatalf("put If-Match * = %s", r.body)
	}
	r = e.do(http.MethodPut, "/v1/workspaces/w2/state", []byte(`{"x":1}`), map[string]string{"Content-Type": "application/json", "If-Match": "some-etag"})
	m = wantCode(t, r, 409, "state_conflict")
	if _, present := m["current_etag"]; present {
		t.Fatalf("missing-state conflict should omit current_etag: %s", r.body)
	}

	// State API bypasses readonly_prefix; generic file API still cannot write it.
	r = e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath(".agent/state.json"), nil, nil)
	wantStatus(t, r, 200)
	if string(r.body) != `{"x":1}` || r.header.Get("ETag") != etag3 {
		t.Fatalf("read state via file API = %s etag=%q", r.body, r.header.Get("ETag"))
	}
	wantCode(t, e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath(".agent/state.json"), []byte(`{"hack":true}`), nil), 403, "readonly_prefix")
	r = e.do(http.MethodGet, "/v1/workspaces/w1/state", nil, nil)
	if string(r.body) != `{"x":1}` {
		t.Fatalf("state changed by readonly attempt: %s", r.body)
	}

	// Invalid bodies.
	for _, body := range []string{"", "null", "[]", "not json", `"str"`} {
		r = e.do(http.MethodPut, "/v1/workspaces/w1/state", []byte(body), map[string]string{"Content-Type": "application/json"})
		wantCode(t, r, 400, "bad_request")
		r = e.do(http.MethodPatch, "/v1/workspaces/w1/state", []byte(body), map[string]string{"Content-Type": "application/json"})
		wantCode(t, r, 400, "bad_request")
	}

	// 8MB limit.
	big := append([]byte(`{"big":"`), bytes.Repeat([]byte("a"), 8<<20)...)
	big = append(big, []byte(`"}`)...)
	r = e.do(http.MethodPut, "/v1/workspaces/w1/state", big, map[string]string{"Content-Type": "application/json"})
	wantCode(t, r, 413, "too_large")
	wantCode(t, e.do(http.MethodPost, "/v1/workspaces/w1/state", []byte(`{}`), nil), 405, "method_not_allowed")
}

func TestCloneDeleteAndRestart(t *testing.T) {
	e := newEnv(t)
	wantStatus(t, e.json(http.MethodPost, "/v1/workspaces", map[string]any{"id": "w1", "readonly_prefixes": []string{"/.agent"}}, nil), 200)
	wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath("dir/script.sh"), []byte("echo hi\n"), map[string]string{"X-Mode": "0755"}), 200)
	wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath("keep.txt"), []byte("v1"), nil), 200)
	r := e.do(http.MethodPut, "/v1/workspaces/w1/state", []byte(`{"phase":"base"}`), map[string]string{"Content-Type": "application/json"})
	wantStatus(t, r, 200)
	stateETag := r.header.Get("ETag")
	_, metaBefore, err := e.mgr.Read("w1", "dir/script.sh")
	if err != nil {
		t.Fatal(err)
	}

	// 5. clone
	r = e.json(http.MethodPost, "/v1/workspaces/w1/clone", map[string]any{"id": "w2"}, nil)
	wantStatus(t, r, 200)
	cl := decodeMap(t, r)
	if cl["id"] != "w2" || cl["generation"].(float64) != 1 {
		t.Fatalf("clone = %s", r.body)
	}
	if len(cl) != 2 {
		t.Fatalf("clone response has extra fields: %s", r.body)
	}
	wantCode(t, e.json(http.MethodPost, "/v1/workspaces/w1/clone", map[string]any{"id": "w2"}, nil), 409, "workspace_exists")
	wantCode(t, e.json(http.MethodPost, "/v1/workspaces/missing/clone", map[string]any{"id": "w3"}, nil), 404, "workspace_not_found")
	wantCode(t, e.json(http.MethodPost, "/v1/workspaces/w1/clone", map[string]any{"id": "bad id"}, nil), 400, "invalid_workspace_id")

	// Clone sees source content/mode/state and inherits readonly_prefixes.
	r = e.do(http.MethodGet, "/v1/workspaces/w2/read?path="+qpath("dir/script.sh"), nil, nil)
	wantStatus(t, r, 200)
	if string(r.body) != "echo hi\n" || r.header.Get("X-Mode") != "0755" || r.header.Get("ETag") != metaBefore.ETag {
		t.Fatalf("clone read = %q headers=%v", r.body, r.header)
	}
	r = e.do(http.MethodGet, "/v1/workspaces/w2/state", nil, nil)
	if r.header.Get("ETag") != stateETag || string(r.body) != `{"phase":"base"}` {
		t.Fatalf("clone state = %s etag=%q", r.body, r.header.Get("ETag"))
	}
	wantCode(t, e.do(http.MethodPut, "/v1/workspaces/w2/file?path="+qpath(".agent/x"), []byte("x"), nil), 403, "readonly_prefix")

	// COW independence.
	wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath("keep.txt"), []byte("w1-new"), nil), 200)
	r = e.do(http.MethodGet, "/v1/workspaces/w2/read?path="+qpath("keep.txt"), nil, nil)
	if string(r.body) != "v1" {
		t.Fatalf("clone saw w1 change: %q", r.body)
	}
	wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/w2/file?path="+qpath("w2-only.txt"), []byte("two"), nil), 200)
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("w2-only.txt"), nil, nil), 404, "not_found")

	// 4. delete workspace
	wantStatus(t, e.json(http.MethodPost, "/v1/workspaces", map[string]any{"id": "w3"}, nil), 200)
	r = e.do(http.MethodDelete, "/v1/workspaces/w3", nil, nil)
	wantStatus(t, r, 200)
	if decodeMap(t, r)["deleted"] != true {
		t.Fatalf("delete ws = %s", r.body)
	}
	wantCode(t, e.do(http.MethodDelete, "/v1/workspaces/w3", nil, nil), 404, "workspace_not_found")
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/w3", nil, nil), 404, "workspace_not_found")

	// Restart daemon (reopen SQLite + manager + HTTP server): data, mode, state and clone survive.
	e.restart()
	r = e.do(http.MethodGet, "/v1/workspaces", nil, nil)
	wantStatus(t, r, 200)
	if !strings.Contains(string(r.body), `"id":"w1"`) || !strings.Contains(string(r.body), `"id":"w2"`) || strings.Contains(string(r.body), `"id":"w3"`) {
		t.Fatalf("workspaces after restart = %s", r.body)
	}
	r = e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("dir/script.sh"), nil, nil)
	wantStatus(t, r, 200)
	if string(r.body) != "echo hi\n" || r.header.Get("X-Mode") != "0755" || r.header.Get("ETag") != metaBefore.ETag {
		t.Fatalf("w1 file after restart = %q headers=%v", r.body, r.header)
	}
	r = e.do(http.MethodGet, "/v1/workspaces/w1/state", nil, nil)
	if r.header.Get("ETag") != stateETag || string(r.body) != `{"phase":"base"}` {
		t.Fatalf("w1 state after restart = %s etag=%q", r.body, r.header.Get("ETag"))
	}
	r = e.do(http.MethodGet, "/v1/workspaces/w2/read?path="+qpath("w2-only.txt"), nil, nil)
	if string(r.body) != "two" {
		t.Fatalf("w2 file after restart = %q", r.body)
	}
	r = e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("keep.txt"), nil, nil)
	if string(r.body) != "w1-new" {
		t.Fatalf("w1 keep after restart = %q", r.body)
	}
	wantCode(t, e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath(".agent/x"), []byte("x"), nil), 403, "readonly_prefix")
	// New writes after restart work and bump generation.
	r = e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath("post-restart.txt"), []byte("ok"), nil)
	wantStatus(t, r, 200)
	if decodeMap(t, r)["generation"].(float64) <= 1 {
		t.Fatalf("generation after restart write = %s", r.body)
	}
}

func TestCrossFaceVisibility(t *testing.T) {
	e := newEnv(t)
	wantStatus(t, e.json(http.MethodPost, "/v1/workspaces", map[string]any{"id": "w1", "readonly_prefixes": []string{"/.agent"}}, nil), 200)

	// Mount-side (direct core) write is immediately visible through HTTP.
	res, err := e.mgr.Write("w1", "from-core.txt", []byte("core-data"), core.WriteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r := e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("from-core.txt"), nil, nil)
	wantStatus(t, r, 200)
	if string(r.body) != "core-data" || r.header.Get("ETag") != res.ETag {
		t.Fatalf("HTTP after core write = %q etag=%q want=%q", r.body, r.header.Get("ETag"), res.ETag)
	}

	// HTTP write is immediately visible through core (mount-side read).
	r = e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath("from-http.txt"), []byte("http-data"), nil)
	wantStatus(t, r, 200)
	data, meta, err := e.mgr.Read("w1", "from-http.txt")
	if err != nil || string(data) != "http-data" || meta.ETag != decodeMap(t, r)["etag"] {
		t.Fatalf("core after HTTP write = %q meta=%+v err=%v", data, meta, err)
	}

	// State visibility both ways.
	_, etag, err := e.mgr.PutState("w1", map[string]any{"from": "core"}, "", "*")
	if err != nil {
		t.Fatal(err)
	}
	r = e.do(http.MethodGet, "/v1/workspaces/w1/state", nil, nil)
	if r.header.Get("ETag") != etag || string(r.body) != `{"from":"core"}` {
		t.Fatalf("HTTP state after core PutState = %s etag=%q want=%q", r.body, r.header.Get("ETag"), etag)
	}
	r = e.do(http.MethodPatch, "/v1/workspaces/w1/state", []byte(`{"from":"http","n":1}`), map[string]string{"Content-Type": "application/json", "If-Match": etag})
	wantStatus(t, r, 200)
	body, etag2, err := e.mgr.GetState("w1")
	if err != nil || string(body) != `{"from":"http","n":1}` || etag2 != r.header.Get("ETag") {
		t.Fatalf("core state after HTTP patch = %s etag=%q err=%v", body, etag2, err)
	}
}

func TestFileBodyLimit64MB(t *testing.T) {
	e := newEnv(t)
	wantStatus(t, e.json(http.MethodPost, "/v1/workspaces", map[string]any{"id": "w1"}, nil), 200)
	tooBig := bytes.Repeat([]byte("a"), (64<<20)+1)
	r := e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath("big.bin"), tooBig, nil)
	wantCode(t, r, 413, "too_large")
	// The failed write must not leave a file behind or bump generation.
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("big.bin"), nil, nil), 404, "not_found")
	info, err := e.mgr.GetWorkspace("w1")
	if err != nil || info.Generation != 1 {
		t.Fatalf("generation after rejected write = %+v err=%v", info, err)
	}
}
