package httpapi_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"agentfs/pkg/core"
)

func httpBranchList(t *testing.T, e *testEnv, id string) []core.BranchInfo {
	t.Helper()
	r := e.do(http.MethodGet, "/v1/workspaces/"+id+"/branches", nil, nil)
	wantStatus(t, r, 200)
	var out struct {
		Branches []core.BranchInfo `json:"branches"`
	}
	if err := json.Unmarshal(r.body, &out); err != nil {
		t.Fatalf("decode branches %s: %v", r.body, err)
	}
	return out.Branches
}

func httpBranchInfo(t *testing.T, e *testEnv, id, name string) core.BranchInfo {
	t.Helper()
	for _, b := range httpBranchList(t, e, id) {
		if b.Name == name {
			return b
		}
	}
	t.Fatalf("branch %s not found in workspace %s", name, id)
	return core.BranchInfo{}
}

func TestHTTPBranchesAndIsolation(t *testing.T) {
	e := newEnv(t)
	wantStatus(t, e.json(http.MethodPost, "/v1/workspaces", map[string]any{"id": "w1"}, nil), 200)
	wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath("main.txt"), []byte("main"), nil), 200)
	wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath("shared.txt"), []byte("main-shared"), nil), 200)

	// List starts with only main.
	list := httpBranchList(t, e, "w1")
	if len(list) != 1 || list[0].Name != "main" || list[0].Head == "" || list[0].Generation < 1 || list[0].TreeHash == "" {
		t.Fatalf("initial branches = %+v", list)
	}
	mainInfo := list[0]

	// Create from main (from omitted), duplicate and validation errors.
	r := e.json(http.MethodPost, "/v1/workspaces/w1/branches", map[string]any{"name": "agent-a"}, nil)
	wantStatus(t, r, 200)
	var info core.BranchInfo
	if err := json.Unmarshal(r.body, &info); err != nil {
		t.Fatal(err)
	}
	if info.Name != "agent-a" || info.Head != mainInfo.Head || info.Generation != mainInfo.Generation || info.TreeHash != mainInfo.TreeHash {
		t.Fatalf("agent-a info = %+v, main = %+v", info, mainInfo)
	}
	wantCode(t, e.json(http.MethodPost, "/v1/workspaces/w1/branches", map[string]any{"name": "agent-a"}, nil), 409, "branch_exists")
	wantCode(t, e.json(http.MethodPost, "/v1/workspaces/w1/branches", map[string]any{"name": "bad name"}, nil), 400, "invalid_branch_name")
	wantCode(t, e.json(http.MethodPost, "/v1/workspaces/w1/branches", map[string]any{"name": "x", "from": "missing"}, nil), 404, "branch_not_found")
	wantStatus(t, e.json(http.MethodPost, "/v1/workspaces/w1/branches", map[string]any{"name": "agent/b", "from": "agent-a"}, nil), 200)

	list = httpBranchList(t, e, "w1")
	if len(list) != 3 || list[0].Name != "agent-a" || list[1].Name != "agent/b" || list[2].Name != "main" {
		t.Fatalf("branches = %+v", list)
	}

	// PUT/read isolation, including branch-only files.
	r = e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath("shared.txt")+"&branch=agent-a", []byte("branch-a"), nil)
	wantStatus(t, r, 200)
	if decodeMap(t, r)["generation"].(float64) != float64(mainInfo.Generation+1) {
		t.Fatalf("branch put generation = %s (main gen %d)", r.body, mainInfo.Generation)
	}
	r = e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("shared.txt")+"&branch=agent-a", nil, nil)
	wantStatus(t, r, 200)
	if string(r.body) != "branch-a" {
		t.Fatalf("agent-a shared = %q", r.body)
	}
	r = e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("shared.txt"), nil, nil)
	wantStatus(t, r, 200)
	if string(r.body) != "main-shared" {
		t.Fatalf("main shared = %q", r.body)
	}
	wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath("branch.txt")+"&branch=agent-a", []byte("only-a"), nil), 200)
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("branch.txt"), nil, nil), 404, "not_found")
	r = e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("branch.txt")+"&branch=agent-a", nil, nil)
	wantStatus(t, r, 200)
	if string(r.body) != "only-a" {
		t.Fatalf("agent-a branch.txt = %q", r.body)
	}

	// list/tree respect branch.
	var entries struct {
		Entries []core.EntryInfo `json:"entries"`
	}
	r = e.do(http.MethodGet, "/v1/workspaces/w1/list?branch=agent-a", nil, nil)
	wantStatus(t, r, 200)
	if err := json.Unmarshal(r.body, &entries); err != nil {
		t.Fatal(err)
	}
	paths := map[string]bool{}
	for _, ent := range entries.Entries {
		paths[ent.Path] = true
	}
	if !paths["branch.txt"] || !paths["shared.txt"] || !paths["main.txt"] {
		t.Fatalf("agent-a list = %s", r.body)
	}
	r = e.do(http.MethodGet, "/v1/workspaces/w1/list", nil, nil)
	wantStatus(t, r, 200)
	if err := json.Unmarshal(r.body, &entries); err != nil {
		t.Fatal(err)
	}
	for _, ent := range entries.Entries {
		if ent.Path == "branch.txt" {
			t.Fatalf("main list leaked branch file: %s", r.body)
		}
	}
	r = e.do(http.MethodGet, "/v1/workspaces/w1/tree?branch=agent-a", nil, nil)
	wantStatus(t, r, 200)
	if err := json.Unmarshal(r.body, &entries); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, ent := range entries.Entries {
		if ent.Path == "branch.txt" {
			found = true
		}
	}
	if !found {
		t.Fatalf("agent-a tree missing branch.txt: %s", r.body)
	}

	// Range reads on a branch.
	wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath("data.txt")+"&branch=agent-a", []byte("abcdefghijklmnopqrstuvwxyz"), nil), 200)
	r = e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("data.txt")+"&branch=agent-a", nil, map[string]string{"Range": "bytes=5-9"})
	wantStatus(t, r, 206)
	if string(r.body) != "fghij" || r.header.Get("Content-Range") != "bytes 5-9/26" {
		t.Fatalf("branch range body=%q headers=%v", r.body, r.header)
	}
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("data.txt"), nil, nil), 404, "not_found")

	// State is per branch.
	r = e.do(http.MethodGet, "/v1/workspaces/w1/state?branch=agent-a", nil, nil)
	wantStatus(t, r, 200)
	if string(r.body) != "{}" || r.header.Get("ETag") != "" {
		t.Fatalf("initial branch state body=%q etag=%q", r.body, r.header.Get("ETag"))
	}
	r = e.json(http.MethodPut, "/v1/workspaces/w1/state?branch=agent-a", map[string]any{"branch": "a", "n": 1}, nil)
	wantStatus(t, r, 200)
	if string(r.body) != `{"branch":"a","n":1}` || r.header.Get("ETag") == "" {
		t.Fatalf("branch state put body=%s etag=%q", r.body, r.header.Get("ETag"))
	}
	r = e.do(http.MethodGet, "/v1/workspaces/w1/state", nil, nil)
	wantStatus(t, r, 200)
	if string(r.body) != "{}" {
		t.Fatalf("main state = %s", r.body)
	}
	wantStatus(t, e.json(http.MethodPut, "/v1/workspaces/w1/state", map[string]any{"main": true}, nil), 200)
	r = e.do(http.MethodGet, "/v1/workspaces/w1/state?branch=agent-a", nil, nil)
	wantStatus(t, r, 200)
	if string(r.body) != `{"branch":"a","n":1}` {
		t.Fatalf("agent-a state after main put = %s", r.body)
	}
	r = e.json(http.MethodPatch, "/v1/workspaces/w1/state?branch=agent-a", map[string]any{"n": 2, "extra": true}, nil)
	wantStatus(t, r, 200)
	if string(r.body) != `{"branch":"a","extra":true,"n":2}` {
		t.Fatalf("agent-a state patch = %s", r.body)
	}
	r = e.do(http.MethodGet, "/v1/workspaces/w1/state", nil, nil)
	wantStatus(t, r, 200)
	if string(r.body) != `{"main":true}` {
		t.Fatalf("main state after branch patch = %s", r.body)
	}

	// delete/move use body branch.
	wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath("del.txt")+"&branch=agent-a", []byte("del"), nil), 200)
	r = e.json(http.MethodPost, "/v1/workspaces/w1/delete", map[string]any{"path": "del.txt", "branch": "agent-a"}, nil)
	wantStatus(t, r, 200)
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("del.txt")+"&branch=agent-a", nil, nil), 404, "not_found")
	wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath("mv-src.txt")+"&branch=agent-a", []byte("mv"), nil), 200)
	r = e.json(http.MethodPost, "/v1/workspaces/w1/move", map[string]any{"from": "mv-src.txt", "to": "mv-dst.txt", "branch": "agent-a"}, nil)
	wantStatus(t, r, 200)
	r = e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("mv-dst.txt")+"&branch=agent-a", nil, nil)
	wantStatus(t, r, 200)
	if string(r.body) != "mv" {
		t.Fatalf("moved branch file = %q", r.body)
	}
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("mv-dst.txt"), nil, nil), 404, "not_found")

	// Missing branch names never fall back to main and never create anything.
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("main.txt")+"&branch=nope", nil, nil), 404, "branch_not_found")
	wantCode(t, e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath("ghost.txt")+"&branch=nope", []byte("x"), nil), 404, "branch_not_found")
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("ghost.txt"), nil, nil), 404, "not_found")
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/w1/list?branch=nope", nil, nil), 404, "branch_not_found")
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/w1/tree?branch=nope", nil, nil), 404, "branch_not_found")
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/w1/state?branch=nope", nil, nil), 404, "branch_not_found")
	wantCode(t, e.json(http.MethodPut, "/v1/workspaces/w1/state?branch=nope", map[string]any{"x": 1}, nil), 404, "branch_not_found")
	wantCode(t, e.json(http.MethodPost, "/v1/workspaces/w1/delete", map[string]any{"path": "main.txt", "branch": "nope"}, nil), 404, "branch_not_found")
	r = e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("main.txt"), nil, nil)
	wantStatus(t, r, 200)
	if string(r.body) != "main" {
		t.Fatalf("failed branch delete touched main: %q", r.body)
	}
	wantCode(t, e.json(http.MethodPost, "/v1/workspaces/w1/move", map[string]any{"from": "main.txt", "to": "x.txt", "branch": "nope"}, nil), 404, "branch_not_found")
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("x.txt"), nil, nil), 404, "not_found")

	// Branch deletion endpoint.
	wantCode(t, e.do(http.MethodDelete, "/v1/workspaces/w1/branches?name=main", nil, nil), 409, "branch_delete_forbidden")
	wantCode(t, e.do(http.MethodDelete, "/v1/workspaces/w1/branches?name=missing", nil, nil), 404, "branch_not_found")
	r = e.json(http.MethodPost, "/v1/workspaces/w1/branches", map[string]any{"name": "del", "from": "main"}, nil)
	wantStatus(t, r, 200)
	delInfo := httpBranchInfo(t, e, "w1", "del")
	wantCode(t, e.do(http.MethodDelete, "/v1/workspaces/w1/branches?name=del&expected_head=wrong", nil, nil), 409, "branch_head_moved")
	if got := httpBranchInfo(t, e, "w1", "del"); got.Head != delInfo.Head {
		t.Fatalf("del branch changed: %+v", got)
	}
	r = e.do(http.MethodDelete, "/v1/workspaces/w1/branches?name=del&expected_head="+delInfo.Head, nil, nil)
	wantStatus(t, r, 200)
	delResp := decodeMap(t, r)
	if delResp["deleted"] != true || delResp["name"] != "del" {
		t.Fatalf("delete branch response = %s", r.body)
	}
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("main.txt")+"&branch=del", nil, nil), 404, "branch_not_found")

	// Omitted branch keeps v0 main behavior for delete/move.
	wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath("v0.txt"), []byte("v0"), nil), 200)
	wantStatus(t, e.json(http.MethodPost, "/v1/workspaces/w1/move", map[string]any{"from": "v0.txt", "to": "v0-moved.txt"}, nil), 200)
	r = e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("v0-moved.txt"), nil, nil)
	wantStatus(t, r, 200)
	if string(r.body) != "v0" {
		t.Fatalf("v0 move read = %q", r.body)
	}
	wantStatus(t, e.json(http.MethodPost, "/v1/workspaces/w1/delete", map[string]any{"path": "v0-moved.txt"}, nil), 200)
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("v0-moved.txt"), nil, nil), 404, "not_found")
}

func TestHTTPMergeSuccessFastForwardAndErrors(t *testing.T) {
	e := newEnv(t)
	wantStatus(t, e.json(http.MethodPost, "/v1/workspaces", map[string]any{"id": "m1"}, nil), 200)
	wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/m1/file?path="+qpath("base.txt"), []byte("base\n"), nil), 200)
	wantStatus(t, e.json(http.MethodPost, "/v1/workspaces/m1/branches", map[string]any{"name": "agent-a", "from": "main"}, nil), 200)
	wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/m1/file?path="+qpath("base.txt")+"&branch=agent-a", []byte("base\nagent\n"), nil), 200)
	wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/m1/file?path="+qpath("agent.txt")+"&branch=agent-a", []byte("agent-file"), nil), 200)
	wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/m1/file?path="+qpath("main.txt"), []byte("main\n"), nil), 200)

	mainBefore := httpBranchInfo(t, e, "m1", "main")
	r := e.json(http.MethodPost, "/v1/workspaces/m1/merge", map[string]any{
		"src_branch":        "agent-a",
		"dst_branch":        "main",
		"expected_dst_head": mainBefore.Head,
	}, nil)
	wantStatus(t, r, 200)
	var res core.MergeResult
	if err := json.Unmarshal(r.body, &res); err != nil {
		t.Fatalf("decode merge result %s: %v", r.body, err)
	}
	if !res.Merged || res.Head == "" || res.Head == mainBefore.Head || res.SrcBranch != "agent-a" || res.DstBranch != "main" || res.Generation <= mainBefore.Generation {
		t.Fatalf("merge result = %+v", res)
	}
	if m := decodeMap(t, r); m["fast_forward"] != nil || m["conflicts"] != nil {
		t.Fatalf("normal merge JSON = %s", r.body)
	}
	if got := httpBranchInfo(t, e, "m1", "main").Head; got != res.Head {
		t.Fatalf("main head = %s, result head = %s", got, res.Head)
	}
	r = e.do(http.MethodGet, "/v1/workspaces/m1/read?path="+qpath("base.txt"), nil, nil)
	wantStatus(t, r, 200)
	if string(r.body) != "base\nagent\n" {
		t.Fatalf("merged base.txt = %q", r.body)
	}
	r = e.do(http.MethodGet, "/v1/workspaces/m1/read?path="+qpath("agent.txt"), nil, nil)
	wantStatus(t, r, 200)
	if string(r.body) != "agent-file" {
		t.Fatalf("merged agent.txt = %q", r.body)
	}

	// Fast-forward then immediate no-op.
	wantStatus(t, e.json(http.MethodPost, "/v1/workspaces/m1/branches", map[string]any{"name": "ff"}, nil), 200)
	wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/m1/file?path="+qpath("ff.txt")+"&branch=ff", []byte("ff"), nil), 200)
	ffInfo := httpBranchInfo(t, e, "m1", "ff")
	r = e.json(http.MethodPost, "/v1/workspaces/m1/merge", map[string]any{"src_branch": "ff"}, nil)
	wantStatus(t, r, 200)
	var ffRes core.MergeResult
	if err := json.Unmarshal(r.body, &ffRes); err != nil {
		t.Fatal(err)
	}
	if !ffRes.Merged || !ffRes.FastForward || ffRes.Head != ffInfo.Head || ffRes.DstBranch != "main" {
		t.Fatalf("fast-forward result = %+v, ff=%+v", ffRes, ffInfo)
	}
	r = e.do(http.MethodGet, "/v1/workspaces/m1/read?path="+qpath("ff.txt"), nil, nil)
	wantStatus(t, r, 200)
	if string(r.body) != "ff" {
		t.Fatalf("ff.txt = %q", r.body)
	}
	r = e.json(http.MethodPost, "/v1/workspaces/m1/merge", map[string]any{"src_branch": "ff", "dst_branch": "main"}, nil)
	wantStatus(t, r, 200)
	var noop core.MergeResult
	if err := json.Unmarshal(r.body, &noop); err != nil {
		t.Fatal(err)
	}
	if noop.Merged || noop.Head != ffInfo.Head || noop.Generation != ffInfo.Generation {
		t.Fatalf("no-op merge result = %+v", noop)
	}

	// expected_dst_head mismatch and missing branches.
	wantStatus(t, e.json(http.MethodPost, "/v1/workspaces/m1/branches", map[string]any{"name": "exp"}, nil), 200)
	wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/m1/file?path="+qpath("exp.txt")+"&branch=exp", []byte("exp"), nil), 200)
	headBefore := httpBranchInfo(t, e, "m1", "main").Head
	wantCode(t, e.json(http.MethodPost, "/v1/workspaces/m1/merge", map[string]any{
		"src_branch":        "exp",
		"dst_branch":        "main",
		"expected_dst_head": "wrong",
	}, nil), 409, "branch_head_moved")
	if got := httpBranchInfo(t, e, "m1", "main").Head; got != headBefore {
		t.Fatalf("main moved after expected mismatch: %s", got)
	}
	wantCode(t, e.json(http.MethodPost, "/v1/workspaces/m1/merge", map[string]any{"src_branch": "missing"}, nil), 404, "branch_not_found")
	wantCode(t, e.json(http.MethodPost, "/v1/workspaces/m1/merge", map[string]any{"src_branch": "agent-a", "dst_branch": "missing"}, nil), 404, "branch_not_found")
	wantCode(t, e.json(http.MethodPost, "/v1/workspaces/m1/merge", map[string]any{"src_branch": "bad name"}, nil), 400, "invalid_branch_name")
}

func TestHTTPMergeConflictJSON(t *testing.T) {
	e := newEnv(t)
	wantStatus(t, e.json(http.MethodPost, "/v1/workspaces", map[string]any{"id": "c1"}, nil), 200)
	for _, p := range []string{"a.txt", "z.txt"} {
		wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/c1/file?path="+qpath(p), []byte("1\n2\n3\n"), nil), 200)
	}
	wantStatus(t, e.json(http.MethodPost, "/v1/workspaces/c1/branches", map[string]any{"name": "agent-a"}, nil), 200)
	for _, p := range []string{"a.txt", "z.txt"} {
		wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/c1/file?path="+qpath(p)+"&branch=agent-a", []byte("1\nagent\n3\n"), nil), 200)
		wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/c1/file?path="+qpath(p), []byte("1\nmain\n3\n"), nil), 200)
	}
	headBefore := httpBranchInfo(t, e, "c1", "main").Head

	r := e.json(http.MethodPost, "/v1/workspaces/c1/merge", map[string]any{"src_branch": "agent-a", "dst_branch": "main"}, nil)
	m := wantCode(t, r, 409, "merge_conflict")
	rawConflicts, ok := m["conflicts"].([]any)
	if !ok || len(rawConflicts) != 2 {
		t.Fatalf("conflicts = %#v body=%s", m["conflicts"], r.body)
	}
	wantPaths := []string{"a.txt", "z.txt"}
	for i, wantPath := range wantPaths {
		entry, ok := rawConflicts[i].(map[string]any)
		if !ok {
			t.Fatalf("conflict[%d] = %#v", i, rawConflicts[i])
		}
		if entry["path"] != wantPath || entry["reason"] != "content_conflict" {
			t.Fatalf("conflict[%d] = %#v, want path=%s content_conflict", i, entry, wantPath)
		}
	}
	if got := httpBranchInfo(t, e, "c1", "main").Head; got != headBefore {
		t.Fatalf("main head changed on conflict: before=%s after=%s", headBefore, got)
	}
	r = e.do(http.MethodGet, "/v1/workspaces/c1/read?path="+qpath("a.txt"), nil, nil)
	wantStatus(t, r, 200)
	if string(r.body) != "1\nmain\n3\n" {
		t.Fatalf("main a.txt changed on conflict: %q", r.body)
	}
}

func TestHTTPDeleteMoveBranchQueryAndConflict(t *testing.T) {
	e := newEnv(t)
	wantStatus(t, e.json(http.MethodPost, "/v1/workspaces", map[string]any{"id": "q1"}, nil), 200)
	for _, name := range []string{"a", "b"} {
		wantStatus(t, e.json(http.MethodPost, "/v1/workspaces/q1/branches", map[string]any{"name": name, "from": "main"}, nil), 200)
	}

	// Query-only delete affects only the named branch.
	wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/q1/file?path="+qpath("del.txt"), []byte("main-del"), nil), 200)
	wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/q1/file?path="+qpath("del.txt")+"&branch=a", []byte("a-del"), nil), 200)
	wantStatus(t, e.json(http.MethodPost, "/v1/workspaces/q1/delete?branch=a", map[string]any{"path": "del.txt"}, nil), 200)
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/q1/read?path="+qpath("del.txt")+"&branch=a", nil, nil), 404, "not_found")
	r := e.do(http.MethodGet, "/v1/workspaces/q1/read?path="+qpath("del.txt"), nil, nil)
	wantStatus(t, r, 200)
	if string(r.body) != "main-del" {
		t.Fatalf("main del.txt after query-only branch delete = %q", r.body)
	}

	// Query-only move affects only the named branch.
	wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/q1/file?path="+qpath("mv.txt"), []byte("main-mv"), nil), 200)
	wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/q1/file?path="+qpath("mv.txt")+"&branch=a", []byte("a-mv"), nil), 200)
	wantStatus(t, e.json(http.MethodPost, "/v1/workspaces/q1/move?branch=a", map[string]any{"from": "mv.txt", "to": "mv-dst.txt"}, nil), 200)
	r = e.do(http.MethodGet, "/v1/workspaces/q1/read?path="+qpath("mv-dst.txt")+"&branch=a", nil, nil)
	wantStatus(t, r, 200)
	if string(r.body) != "a-mv" {
		t.Fatalf("branch a mv-dst.txt = %q", r.body)
	}
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/q1/read?path="+qpath("mv.txt")+"&branch=a", nil, nil), 404, "not_found")
	r = e.do(http.MethodGet, "/v1/workspaces/q1/read?path="+qpath("mv.txt"), nil, nil)
	wantStatus(t, r, 200)
	if string(r.body) != "main-mv" {
		t.Fatalf("main mv.txt after query-only branch move = %q", r.body)
	}
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/q1/read?path="+qpath("mv-dst.txt"), nil, nil), 404, "not_found")

	// Missing and invalid branch names in the query never touch main.
	wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/q1/file?path="+qpath("guard.txt"), []byte("guard"), nil), 200)
	wantCode(t, e.json(http.MethodPost, "/v1/workspaces/q1/delete?branch=nope", map[string]any{"path": "guard.txt"}, nil), 404, "branch_not_found")
	wantCode(t, e.json(http.MethodPost, "/v1/workspaces/q1/move?branch=nope", map[string]any{"from": "guard.txt", "to": "guard-moved.txt"}, nil), 404, "branch_not_found")
	wantCode(t, e.json(http.MethodPost, "/v1/workspaces/q1/delete?branch="+qpath("bad name"), map[string]any{"path": "guard.txt"}, nil), 400, "invalid_branch_name")
	wantCode(t, e.json(http.MethodPost, "/v1/workspaces/q1/move?branch="+qpath("bad name"), map[string]any{"from": "guard.txt", "to": "guard-moved.txt"}, nil), 400, "invalid_branch_name")
	r = e.do(http.MethodGet, "/v1/workspaces/q1/read?path="+qpath("guard.txt"), nil, nil)
	wantStatus(t, r, 200)
	if string(r.body) != "guard" {
		t.Fatalf("main guard.txt changed after bad branch delete/move = %q", r.body)
	}
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/q1/read?path="+qpath("guard-moved.txt"), nil, nil), 404, "not_found")

	// Conflicting query and body branch values return 400 and change nothing.
	wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/q1/file?path="+qpath("c-del.txt"), []byte("main-cdel"), nil), 200)
	wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/q1/file?path="+qpath("c-del.txt")+"&branch=a", []byte("a-cdel"), nil), 200)
	wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/q1/file?path="+qpath("c-del.txt")+"&branch=b", []byte("b-cdel"), nil), 200)
	r = e.json(http.MethodPost, "/v1/workspaces/q1/delete?branch=a", map[string]any{"path": "c-del.txt", "branch": "b"}, nil)
	m := wantCode(t, r, 400, "bad_request")
	msg, _ := m["error"].(string)
	if !strings.Contains(strings.ToLower(msg), "branch") || !strings.Contains(strings.ToLower(msg), "conflict") {
		t.Fatalf("conflicting branch error message = %q", msg)
	}
	for branch, want := range map[string]string{"a": "a-cdel", "b": "b-cdel", "": "main-cdel"} {
		url := "/v1/workspaces/q1/read?path=" + qpath("c-del.txt")
		if branch != "" {
			url += "&branch=" + branch
		}
		r = e.do(http.MethodGet, url, nil, nil)
		wantStatus(t, r, 200)
		if string(r.body) != want {
			t.Fatalf("branch %q c-del.txt after conflict = %q, want %q", branch, r.body, want)
		}
	}

	wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/q1/file?path="+qpath("c-mv.txt"), []byte("main-cmv"), nil), 200)
	wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/q1/file?path="+qpath("c-mv.txt")+"&branch=a", []byte("a-cmv"), nil), 200)
	wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/q1/file?path="+qpath("c-mv.txt")+"&branch=b", []byte("b-cmv"), nil), 200)
	r = e.json(http.MethodPost, "/v1/workspaces/q1/move?branch=a", map[string]any{"from": "c-mv.txt", "to": "c-mv-dst.txt", "branch": "b"}, nil)
	wantCode(t, r, 400, "bad_request")
	for branch, want := range map[string]string{"a": "a-cmv", "b": "b-cmv", "": "main-cmv"} {
		url := "/v1/workspaces/q1/read?path=" + qpath("c-mv.txt")
		if branch != "" {
			url += "&branch=" + branch
		}
		r = e.do(http.MethodGet, url, nil, nil)
		wantStatus(t, r, 200)
		if string(r.body) != want {
			t.Fatalf("branch %q c-mv.txt after conflict = %q, want %q", branch, r.body, want)
		}
		dstURL := "/v1/workspaces/q1/read?path=" + qpath("c-mv-dst.txt")
		if branch != "" {
			dstURL += "&branch=" + branch
		}
		wantCode(t, e.do(http.MethodGet, dstURL, nil, nil), 404, "not_found")
	}

	// Matching query and body branch values are accepted.
	wantStatus(t, e.do(http.MethodPut, "/v1/workspaces/q1/file?path="+qpath("same.txt")+"&branch=a", []byte("same"), nil), 200)
	wantStatus(t, e.json(http.MethodPost, "/v1/workspaces/q1/delete?branch=a", map[string]any{"path": "same.txt", "branch": "a"}, nil), 200)
	wantCode(t, e.do(http.MethodGet, "/v1/workspaces/q1/read?path="+qpath("same.txt")+"&branch=a", nil, nil), 404, "not_found")
}
