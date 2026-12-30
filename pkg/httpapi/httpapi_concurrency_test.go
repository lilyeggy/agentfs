package httpapi_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"testing"
)

func rawHTTP(method, url string, body []byte, headers map[string]string) (int, http.Header, []byte, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		return 0, nil, nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer r.Body.Close()
	data, err := io.ReadAll(r.Body)
	if err != nil {
		return 0, nil, nil, err
	}
	return r.StatusCode, r.Header, data, nil
}

func TestConcurrentHTTPStateCASAndFileWrites(t *testing.T) {
	e := newEnv(t)
	r := e.json("POST", "/v1/workspaces", map[string]any{"id": "c"}, nil)
	wantStatus(t, r, 200)

	r = e.do("PUT", "/v1/workspaces/c/state", []byte(`{"n":0}`), map[string]string{"Content-Type": "application/json"})
	wantStatus(t, r, 200)
	baseETag := r.header.Get("ETag")
	if baseETag == "" || baseETag != sha256hex(r.body) {
		t.Fatalf("initial state ETag = %q, body=%s", baseETag, r.body)
	}

	// 16 concurrent PATCH requests with the same If-Match: exactly one wins.
	const n = 16
	type result struct {
		i      int
		status int
		header http.Header
		body   []byte
		err    error
	}
	start := make(chan struct{})
	results := make(chan result, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			body := []byte(fmt.Sprintf(`{"winner":%d}`, i))
			st, h, b, err := rawHTTP("PATCH", e.srv.URL+"/v1/workspaces/c/state", body, map[string]string{
				"Content-Type": "application/json",
				"If-Match":     baseETag,
			})
			results <- result{i: i, status: st, header: h, body: b, err: err}
		}(i)
	}
	close(start)
	wg.Wait()
	close(results)

	winner := -1
	winBody := []byte(nil)
	winETag := ""
	losers := 0
	loserETags := make([]string, 0, n)
	for res := range results {
		if res.err != nil {
			t.Fatalf("request %d error: %v", res.i, res.err)
		}
		if res.status == 200 {
			if winner != -1 {
				t.Fatalf("multiple state CAS winners: %d and %d", winner, res.i)
			}
			winner = res.i
			winBody = res.body
			winETag = res.header.Get("ETag")
			continue
		}
		if res.status != 409 {
			t.Fatalf("loser %d status=%d body=%s", res.i, res.status, res.body)
		}
		var m map[string]any
		if err := json.Unmarshal(res.body, &m); err != nil {
			t.Fatalf("loser %d invalid json %q: %v", res.i, res.body, err)
		}
		if m["code"] != "state_conflict" {
			t.Fatalf("loser %d code=%v body=%s", res.i, m["code"], res.body)
		}
		ce, _ := m["current_etag"].(string)
		if ce == "" || ce == baseETag {
			t.Fatalf("loser %d current_etag=%q", res.i, ce)
		}
		if h := res.header.Get("ETag"); h == "" || h != ce {
			t.Fatalf("loser %d ETag header=%q, current_etag=%q", res.i, h, ce)
		}
		loserETags = append(loserETags, ce)
		losers++
	}
	if winner == -1 || losers != n-1 {
		t.Fatalf("winner=%d losers=%d, want 1 and %d", winner, losers, n-1)
	}
	wantBody := []byte(fmt.Sprintf(`{"n":0,"winner":%d}`, winner))
	if !bytes.Equal(winBody, wantBody) {
		t.Fatalf("winner body = %s, want %s", winBody, wantBody)
	}
	if winETag != sha256hex(winBody) {
		t.Fatalf("winner ETag = %q, want sha256(body)", winETag)
	}
	// Every loser observed the winner's ETag.
	for i, ce := range loserETags {
		if ce != winETag {
			t.Fatalf("loser %d current_etag=%q, want winner etag %q", i, ce, winETag)
		}
	}

	r = e.do("GET", "/v1/workspaces/c/state", nil, nil)
	wantStatus(t, r, 200)
	if !bytes.Equal(r.body, wantBody) || r.header.Get("ETag") != winETag {
		t.Fatalf("state after CAS: body=%s ETag=%q", r.body, r.header.Get("ETag"))
	}
	ws := decodeMap(t, e.do("GET", "/v1/workspaces/c", nil, nil))
	if ws["generation"] != float64(3) {
		t.Fatalf("generation after state CAS = %v, want 3", ws["generation"])
	}

	// Concurrent HTTP file writes and reads.
	const writers = 8
	const filesEach = 5
	var rwg sync.WaitGroup
	stop := make(chan struct{})
	readErr := make(chan error, 4)
	for g := 0; g < 4; g++ {
		rwg.Add(1)
		go func(g int) {
			defer rwg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				st, h, b, err := rawHTTP("GET", e.srv.URL+"/v1/workspaces/c/read?path=hot.txt", nil, nil)
				if err != nil {
					readErr <- err
					return
				}
				if st == 200 {
					if h.Get("ETag") != sha256hex(b) {
						readErr <- fmt.Errorf("read etag %q != sha256 of body", h.Get("ETag"))
						return
					}
				} else if st != 404 {
					readErr <- fmt.Errorf("unexpected read status %d body=%s", st, b)
					return
				}
			}
		}(g)
	}
	writeErr := make(chan error, writers)
	var wwg sync.WaitGroup
	for g := 0; g < writers; g++ {
		wwg.Add(1)
		go func(g int) {
			defer wwg.Done()
			for j := 0; j < filesEach; j++ {
				path := fmt.Sprintf("/v1/workspaces/c/file?path=g%d%%2Ff%d.txt", g, j)
				body := []byte(fmt.Sprintf("http-writer-%d-%d", g, j))
				st, h, b, err := rawHTTP("PUT", e.srv.URL+path, body, nil)
				if err != nil {
					writeErr <- fmt.Errorf("writer %d/%d: %w", g, j, err)
					return
				}
				if st != 200 {
					writeErr <- fmt.Errorf("writer %d/%d status=%d body=%s", g, j, st, b)
					return
				}
				if h.Get("ETag") != sha256hex(body) {
					writeErr <- fmt.Errorf("writer %d/%d ETag=%q", g, j, h.Get("ETag"))
					return
				}
			}
			for k := 0; k < 3; k++ {
				body := []byte(fmt.Sprintf("hot-%d-%d", g, k))
				st, _, b, err := rawHTTP("PUT", e.srv.URL+"/v1/workspaces/c/file?path=hot.txt", body, nil)
				if err != nil || st != 200 {
					writeErr <- fmt.Errorf("hot writer %d/%d status=%d err=%v body=%s", g, k, st, err, b)
					return
				}
			}
		}(g)
	}
	wwg.Wait()
	close(stop)
	rwg.Wait()
	close(writeErr)
	close(readErr)
	for err := range writeErr {
		t.Fatal(err)
	}
	for err := range readErr {
		t.Fatal(err)
	}

	ws = decodeMap(t, e.do("GET", "/v1/workspaces/c", nil, nil))
	wantGen := 3 + writers*(filesEach+3)
	if ws["generation"] != float64(wantGen) {
		t.Fatalf("generation after concurrent HTTP writes = %v, want %d", ws["generation"], wantGen)
	}
	for g := 0; g < writers; g++ {
		for j := 0; j < filesEach; j++ {
			r := e.do("GET", fmt.Sprintf("/v1/workspaces/c/read?path=g%d%%2Ff%d.txt", g, j), nil, nil)
			wantStatus(t, r, 200)
			if string(r.body) != fmt.Sprintf("http-writer-%d-%d", g, j) {
				t.Fatalf("file g%d/f%d = %q", g, j, r.body)
			}
		}
	}
	r = e.do("GET", "/v1/workspaces/c/read?path=hot.txt", nil, nil)
	wantStatus(t, r, 200)
	if r.header.Get("ETag") != sha256hex(r.body) {
		t.Fatalf("hot.txt ETag mismatch")
	}

	// Restart and verify the state and all concurrently written files survive.
	e.restart()
	r = e.do("GET", "/v1/workspaces/c/state", nil, nil)
	wantStatus(t, r, 200)
	if !bytes.Equal(r.body, wantBody) || r.header.Get("ETag") != winETag {
		t.Fatalf("state after restart: body=%s ETag=%q", r.body, r.header.Get("ETag"))
	}
	ws = decodeMap(t, e.do("GET", "/v1/workspaces/c", nil, nil))
	if ws["generation"] != float64(wantGen) {
		t.Fatalf("generation after restart = %v, want %d", ws["generation"], wantGen)
	}
	for g := 0; g < writers; g++ {
		for j := 0; j < filesEach; j++ {
			r := e.do("GET", fmt.Sprintf("/v1/workspaces/c/read?path=g%d%%2Ff%d.txt", g, j), nil, nil)
			wantStatus(t, r, 200)
			if string(r.body) != fmt.Sprintf("http-writer-%d-%d", g, j) {
				t.Fatalf("after restart file g%d/f%d = %q", g, j, r.body)
			}
		}
	}
}
