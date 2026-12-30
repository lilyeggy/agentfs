package httpapi_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand"
	"net/http"
	"strconv"
	"testing"
)

func httpTestData(seed int64, n int) []byte {
	r := rand.New(rand.NewSource(seed))
	b := make([]byte, n)
	_, _ = r.Read(b)
	return b
}

func TestHTTPRangeRequests(t *testing.T) {
	e := newEnv(t)
	wantStatus(t, e.json(http.MethodPost, "/v1/workspaces", map[string]any{"id": "w1"}, nil), 200)
	data := httpTestData(1, 300*1024)
	etag := sha256hex(data)
	put := e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath("big.bin"), data, map[string]string{"X-Mode": "0640"})
	wantStatus(t, put, 200)
	readURL := "/v1/workspaces/w1/read?path=" + qpath("big.bin")

	// No Range: 200 full body + Accept-Ranges.
	r := e.do(http.MethodGet, readURL, nil, nil)
	wantStatus(t, r, 200)
	if !bytes.Equal(r.body, data) || r.header.Get("Accept-Ranges") != "bytes" ||
		r.header.Get("ETag") != etag || r.header.Get("X-Mode") != "0640" || r.header.Get("X-Mtime") == "" {
		t.Fatalf("full read headers=%v len=%d", r.header, len(r.body))
	}

	// Valid closed range.
	r = e.do(http.MethodGet, readURL, nil, map[string]string{"Range": "bytes=0-4"})
	wantStatus(t, r, 206)
	if string(r.body) != string(data[:5]) || r.header.Get("Content-Range") != fmt.Sprintf("bytes 0-4/%d", len(data)) ||
		r.header.Get("Accept-Ranges") != "bytes" || r.header.Get("ETag") != etag ||
		r.header.Get("X-Mode") != "0640" || r.header.Get("X-Mtime") == "" ||
		r.header.Get("Content-Length") != "5" {
		t.Fatalf("206 headers=%v body=%q", r.header, r.body)
	}

	// Open-ended range and end beyond EOF clamp.
	for _, tc := range []struct {
		hdr        string
		start, end int
	}{
		{"bytes=10-", 10, len(data) - 1},
		{fmt.Sprintf("bytes=%d-", len(data)-7), len(data) - 7, len(data) - 1},
		{fmt.Sprintf("bytes=%d-%d", len(data)-100, len(data)+5000), len(data) - 100, len(data) - 1},
		{fmt.Sprintf("bytes=%d-%d", len(data)-1, len(data)-1), len(data) - 1, len(data) - 1},
	} {
		r = e.do(http.MethodGet, readURL, nil, map[string]string{"Range": tc.hdr})
		wantStatus(t, r, 206)
		wantCR := fmt.Sprintf("bytes %d-%d/%d", tc.start, tc.end, len(data))
		if r.header.Get("Content-Range") != wantCR {
			t.Fatalf("Range %s Content-Range=%q want %q", tc.hdr, r.header.Get("Content-Range"), wantCR)
		}
		if !bytes.Equal(r.body, data[tc.start:tc.end+1]) {
			t.Fatalf("Range %s body mismatch len=%d", tc.hdr, len(r.body))
		}
		if cl := r.header.Get("Content-Length"); cl != strconv.Itoa(tc.end-tc.start+1) {
			t.Fatalf("Range %s Content-Length=%q", tc.hdr, cl)
		}
	}

	// Range crossing a CDC chunk boundary matches full slicing.
	// (Offset near the end of the file is still valid regardless of chunking.)
	crossStart := 200*1024 - 50
	r = e.do(http.MethodGet, readURL, nil, map[string]string{"Range": fmt.Sprintf("bytes=%d-%d", crossStart, crossStart+99)})
	wantStatus(t, r, 206)
	if !bytes.Equal(r.body, data[crossStart:crossStart+100]) {
		t.Fatalf("cross range body mismatch")
	}

	// Unsatisfiable ranges -> 416 with Content-Range bytes */size.
	for _, hdr := range []string{
		fmt.Sprintf("bytes=%d-", len(data)),
		fmt.Sprintf("bytes=%d-%d", len(data), len(data)+10),
		"bytes=50-10",
	} {
		r = e.do(http.MethodGet, readURL, nil, map[string]string{"Range": hdr})
		m := wantCode(t, r, 416, "range_not_satisfiable")
		if _, ok := m["error"].(string); !ok {
			t.Fatalf("416 missing error: %s", r.body)
		}
		if r.header.Get("Content-Range") != fmt.Sprintf("bytes */%d", len(data)) {
			t.Fatalf("416 Range %s Content-Range=%q", hdr, r.header.Get("Content-Range"))
		}
	}

	// Malformed ranges -> 400 invalid_range.
	for _, hdr := range []string{
		"items=0-4",
		"bytes=",
		"bytes=-5",
		"bytes=abc-def",
		"bytes=0-4,6-10",
		"bytes=0-1-2",
		"bytes=--1",
		"bytes=1",
	} {
		r = e.do(http.MethodGet, readURL, nil, map[string]string{"Range": hdr})
		wantCode(t, r, 400, "invalid_range")
	}
}

func TestHTTPAppendTruncateAndReadLarge(t *testing.T) {
	e := newEnv(t)
	wantStatus(t, e.json(http.MethodPost, "/v1/workspaces", map[string]any{"id": "w1"}, nil), 200)

	check := func(path string, want []byte) {
		t.Helper()
		sum := sha256.Sum256(want)
		wantETag := hex.EncodeToString(sum[:])
		r := e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath(path), nil, nil)
		wantStatus(t, r, 200)
		if !bytes.Equal(r.body, want) || r.header.Get("ETag") != wantETag {
			t.Fatalf("%s: len=%d want=%d etag=%q want=%q", path, len(r.body), len(want), r.header.Get("ETag"), wantETag)
		}
		// Range tail also matches.
		rr := e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath(path), nil, map[string]string{"Range": fmt.Sprintf("bytes=%d-", len(want)-10)})
		wantStatus(t, rr, 206)
		if !bytes.Equal(rr.body, want[len(want)-10:]) {
			t.Fatalf("%s tail range mismatch", path)
		}
	}

	// > 256KiB file.
	base := httpTestData(2, 300*1024)
	r := e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath("mid.bin"), base, nil)
	wantStatus(t, r, 200)
	tail := httpTestData(3, 80*1024)
	if _, err := e.mgr.Append("w1", "mid.bin", tail, nil); err != nil {
		t.Fatalf("Append mid: %v", err)
	}
	want := append(append([]byte{}, base...), tail...)
	check("mid.bin", want)
	if err := e.mgr.Truncate("w1", "mid.bin", 100*1024); err != nil {
		t.Fatalf("Truncate mid: %v", err)
	}
	check("mid.bin", want[:100*1024])

	// > 4MiB file.
	bigBase := httpTestData(4, (4<<20)+5000)
	r = e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath("big4m.bin"), bigBase, nil)
	wantStatus(t, r, 200)
	bigTail := httpTestData(5, 200*1024)
	if _, err := e.mgr.Append("w1", "big4m.bin", bigTail, nil); err != nil {
		t.Fatalf("Append big: %v", err)
	}
	bigWant := append(append([]byte{}, bigBase...), bigTail...)
	check("big4m.bin", bigWant)
	truncSize := int64((4 << 20) + 123)
	if err := e.mgr.Truncate("w1", "big4m.bin", truncSize); err != nil {
		t.Fatalf("Truncate big: %v", err)
	}
	check("big4m.bin", bigWant[:truncSize])

	// Sanity: ETag matches sha256 of the full content after truncation.
	_, meta, err := e.mgr.Read("w1", "big4m.bin")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(bigWant[:truncSize])
	if meta.ETag != hex.EncodeToString(sum[:]) || meta.Size != truncSize {
		t.Fatalf("final meta = %+v", meta)
	}
	// Range on a small single-blob file.
	small := []byte("hello range")
	r = e.do(http.MethodPut, "/v1/workspaces/w1/file?path="+qpath("small.txt"), small, nil)
	wantStatus(t, r, 200)
	rr := e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("small.txt"), nil, map[string]string{"Range": "bytes=6-10"})
	wantStatus(t, rr, 206)
	if string(rr.body) != "range" || rr.header.Get("Content-Range") != "bytes 6-10/11" {
		t.Fatalf("small range body=%q headers=%v", rr.body, rr.header)
	}
	// A file with no range still returns 200 and full content.
	rr = e.do(http.MethodGet, "/v1/workspaces/w1/read?path="+qpath("small.txt"), nil, nil)
	wantStatus(t, rr, 200)
	if string(rr.body) != string(small) {
		t.Fatalf("small full body=%q", rr.body)
	}
}
