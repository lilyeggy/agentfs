package lab01

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func pathTestTree() *Tree {
	return rawTree(
		mkFile("a.txt", "A", 0o644, 1),
		mkDir("dir", 0o755, 1, mkFile("inner.txt", "INNER", 0o644, 1)),
		mkDir("etc", 0o755, 1, mkFile("passwd", "workspace-passwd", 0o644, 1)),
		mkDir("sub", 0o755, 1,
			mkSymlink("rel", "../a.txt"),
			mkSymlink("up", "../../../../etc/passwd"),
			mkSymlink("abs2", "/dir/inner.txt"),
		),
		mkSymlink("link", "dir/inner.txt"),
		mkSymlink("dirlink", "dir"),
		mkSymlink("abs", "/etc/passwd"),
		mkSymlink("abs_missing", "/etc/shadow"),
		mkSymlink("absdot", "/../secret"),
		mkSymlink("dangling", "no/such/file"),
		mkSymlink("empty", ""),
		mkSymlink("self", "self"),
		mkSymlink("s1", "s2"),
		mkSymlink("s2", "s3"),
		mkSymlink("s3", "a.txt"),
		mkSymlink("loopa", "loopb"),
		mkSymlink("loopb", "loopa"),
	)
}

// ---- NormPath ----

func TestNormPath(t *testing.T) {
	valid := []struct {
		in, want string
	}{
		{"", ""},
		{".", ""},
		{"/", ""},
		{"///", ""},
		{"a.txt", "a.txt"},
		{"/a.txt", "a.txt"},
		{"///a//b/./c", "a/b/c"},
		{"a/b/", "a/b"},
		{"a/./b/../c", "a/c"},
		{"/.agent/state.json", ".agent/state.json"},
		{"a/..", ""},
		{"a/b/../../c", "c"},
		{".../file", ".../file"}, // "..." is an ordinary name
		{".hidden/x", ".hidden/x"},
	}
	for _, tc := range valid {
		got, err := NormPath(tc.in)
		if err != nil {
			t.Errorf("NormPath(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("NormPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	invalid := []string{
		"..",
		"../x",
		"a/../../b",
		"a/../..",
		"a/..//..",
		"/../x",
		"a\x00b",
		"\x00",
	}
	for _, in := range invalid {
		got, err := NormPath(in)
		if !errors.Is(err, ErrInvalidPath) {
			t.Errorf("NormPath(%q) = %q, err=%v; want ErrInvalidPath", in, got, err)
		}
	}
}

// ---- ResolvePath: basic traversal ----

func TestResolvePathBasic(t *testing.T) {
	root := pathTestTree()

	cases := []struct {
		rel       string
		follow    bool
		wantPath  string
		wantEntry string // entry name; "" means nil entry expected
		wantType  string
	}{
		{"a.txt", true, "a.txt", "a.txt", TypeFile},
		{"dir/inner.txt", true, "dir/inner.txt", "inner.txt", TypeFile},
		{"dir/../a.txt", true, "a.txt", "a.txt", TypeFile},
		{"dir//inner.txt", true, "dir/inner.txt", "inner.txt", TypeFile},
		{"dir/", true, "dir", "dir", TypeDir},
		{"dir/./inner.txt", true, "dir/inner.txt", "inner.txt", TypeFile},
		{"missing.txt", true, "missing.txt", "", ""},
		{"dir/missing/x", true, "dir/missing/x", "", ""},
		{"nope/../../a.txt", true, "a.txt", "a.txt", TypeFile},
		{"", true, "", "", ""},
		{".", true, "", "", ""},
		{"/", true, "", "", ""},
	}
	for _, tc := range cases {
		canon, e, err := ResolvePath(root, tc.rel, tc.follow)
		if err != nil {
			t.Errorf("ResolvePath(%q, follow=%v) error: %v", tc.rel, tc.follow, err)
			continue
		}
		if canon != tc.wantPath {
			t.Errorf("ResolvePath(%q, follow=%v) canonical = %q, want %q", tc.rel, tc.follow, canon, tc.wantPath)
		}
		if tc.wantEntry == "" {
			if e != nil {
				t.Errorf("ResolvePath(%q, follow=%v) entry = %+v, want nil", tc.rel, tc.follow, e)
			}
			continue
		}
		if e == nil {
			t.Errorf("ResolvePath(%q, follow=%v) entry = nil, want %q", tc.rel, tc.follow, tc.wantEntry)
			continue
		}
		if e.Name != tc.wantEntry || e.Type != tc.wantType {
			t.Errorf("ResolvePath(%q, follow=%v) entry = %s/%s, want %s/%s", tc.rel, tc.follow, e.Name, e.Type, tc.wantEntry, tc.wantType)
		}
	}

	// Walking through a regular file is an error.
	if _, _, err := ResolvePath(root, "a.txt/child", true); !errors.Is(err, ErrInvalidPath) {
		t.Errorf("a.txt/child: err=%v, want ErrInvalidPath", err)
	}
	if _, _, err := ResolvePath(root, "dir/inner.txt/x/y", false); !errors.Is(err, ErrInvalidPath) {
		t.Errorf("dir/inner.txt/x/y: err=%v, want ErrInvalidPath", err)
	}
}

// ---- ResolvePath: symlinks ----

func TestResolvePathSymlinks(t *testing.T) {
	root := pathTestTree()

	// Final symlink: not followed when followFinal=false, followed when true.
	canon, e, err := ResolvePath(root, "link", false)
	if err != nil || canon != "link" || e == nil || e.Type != TypeSymlink {
		t.Fatalf("link follow=false: canon=%q e=%+v err=%v", canon, e, err)
	}
	canon, e, err = ResolvePath(root, "link", true)
	if err != nil || canon != "dir/inner.txt" || e == nil || e.Name != "inner.txt" {
		t.Fatalf("link follow=true: canon=%q e=%+v err=%v", canon, e, err)
	}

	// Intermediate symlink is followed even when followFinal=false.
	canon, e, err = ResolvePath(root, "dirlink/inner.txt", false)
	if err != nil || canon != "dir/inner.txt" || e == nil || e.Name != "inner.txt" {
		t.Fatalf("dirlink/inner.txt: canon=%q e=%+v err=%v", canon, e, err)
	}

	// Relative symlink target is resolved from the symlink's parent dir.
	canon, e, err = ResolvePath(root, "sub/rel", true)
	if err != nil || canon != "a.txt" || e == nil || e.Name != "a.txt" {
		t.Fatalf("sub/rel: canon=%q e=%+v err=%v", canon, e, err)
	}
	canon, e, err = ResolvePath(root, "sub/rel", false)
	if err != nil || canon != "sub/rel" || e == nil || e.Type != TypeSymlink {
		t.Fatalf("sub/rel follow=false: canon=%q e=%+v err=%v", canon, e, err)
	}

	// Chained symlinks.
	canon, e, err = ResolvePath(root, "s1", true)
	if err != nil || canon != "a.txt" || e == nil || e.Name != "a.txt" {
		t.Fatalf("s1 chain: canon=%q e=%+v err=%v", canon, e, err)
	}

	// Symlink + ".." combination.
	canon, e, err = ResolvePath(root, "dirlink/../a.txt", true)
	if err != nil || canon != "a.txt" || e == nil || e.Name != "a.txt" {
		t.Fatalf("dirlink/../a.txt: canon=%q e=%+v err=%v", canon, e, err)
	}

	// Dangling symlink: canonical target, no entry, no error.
	canon, e, err = ResolvePath(root, "dangling", true)
	if err != nil || canon != "no/such/file" || e != nil {
		t.Fatalf("dangling: canon=%q e=%+v err=%v", canon, e, err)
	}

	// Empty target yields ("", nil, nil).
	canon, e, err = ResolvePath(root, "empty", true)
	if err != nil || canon != "" || e != nil {
		t.Fatalf("empty target: canon=%q e=%+v err=%v", canon, e, err)
	}

	// A symlink to a regular file cannot be used as an intermediate directory.
	if _, _, err := ResolvePath(root, "link/..", true); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("link/..: err=%v, want ErrInvalidPath", err)
	}
	if _, _, err := ResolvePath(root, "link/x", true); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("link/x: err=%v, want ErrInvalidPath", err)
	}
}

// ---- ResolvePath: symlink loops and the 40-expansion limit ----

func buildChain(n int) *Tree {
	entries := []*Entry{mkFile("target.txt", "T", 0o644, 1)}
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("s%d", i)
		target := "target.txt"
		if i+1 < n {
			target = fmt.Sprintf("s%d", i+1)
		}
		entries = append(entries, mkSymlink(name, target))
	}
	return rawTree(entries...)
}

func TestResolvePathSymlinkLoop(t *testing.T) {
	root := pathTestTree()

	if _, _, err := ResolvePath(root, "self", true); !errors.Is(err, ErrTooManySymlinks) {
		t.Fatalf("self loop: err=%v, want ErrTooManySymlinks", err)
	}
	if _, _, err := ResolvePath(root, "loopa", true); !errors.Is(err, ErrTooManySymlinks) {
		t.Fatalf("mutual loop: err=%v, want ErrTooManySymlinks", err)
	}
	// The final symlink is not followed when followFinal=false, so no loop.
	canon, e, err := ResolvePath(root, "self", false)
	if err != nil || canon != "self" || e == nil || e.Type != TypeSymlink {
		t.Fatalf("self follow=false: canon=%q e=%+v err=%v", canon, e, err)
	}
	// An intermediate self loop is still detected.
	if _, _, err := ResolvePath(root, "self/x", false); !errors.Is(err, ErrTooManySymlinks) {
		t.Fatalf("self/x: err=%v, want ErrTooManySymlinks", err)
	}

	// Boundary: exactly MaxSymlinkExpansions (40) is allowed, 41 is rejected.
	okTree := buildChain(MaxSymlinkExpansions)
	canon, e, err = ResolvePath(okTree, "s0", true)
	if err != nil || canon != "target.txt" || e == nil || e.Name != "target.txt" {
		t.Fatalf("chain of %d: canon=%q e=%+v err=%v", MaxSymlinkExpansions, canon, e, err)
	}
	tooLong := buildChain(MaxSymlinkExpansions + 1)
	if _, _, err := ResolvePath(tooLong, "s0", true); !errors.Is(err, ErrTooManySymlinks) {
		t.Fatalf("chain of %d: err=%v, want ErrTooManySymlinks", MaxSymlinkExpansions+1, err)
	}
}

// ---- ResolvePath: containment (no escape from the workspace root) ----

func TestResolvePathContainment(t *testing.T) {
	root := pathTestTree()
	workspacePasswd, _ := lookupParts(root, []string{"etc", "passwd"})
	if workspacePasswd == nil {
		t.Fatal("test setup: etc/passwd missing")
	}

	cases := []struct {
		rel      string
		wantPath string
		wantNil  bool
	}{
		// Absolute targets restart at the workspace root, never at host "/".
		{"abs", "etc/passwd", false},
		{"abs_missing", "etc/shadow", true},
		{"absdot", "secret", true},
		{"sub/abs2", "dir/inner.txt", false},
		// ".." clamps at the workspace root.
		{"sub/up", "etc/passwd", false},
		// Raw ".." input also clamps in ResolvePath (NormPath rejects it earlier).
		{"../../../../etc/passwd", "etc/passwd", false},
	}
	for _, tc := range cases {
		canon, e, err := ResolvePath(root, tc.rel, true)
		if err != nil {
			t.Errorf("ResolvePath(%q): unexpected error %v", tc.rel, err)
			continue
		}
		if canon != tc.wantPath {
			t.Errorf("ResolvePath(%q) = %q, want %q", tc.rel, canon, tc.wantPath)
		}
		if strings.HasPrefix(canon, "/") || strings.Contains(canon, "..") {
			t.Errorf("ResolvePath(%q) returned non-contained canonical path %q", tc.rel, canon)
		}
		if tc.wantNil {
			if e != nil {
				t.Errorf("ResolvePath(%q) entry = %+v, want nil", tc.rel, e)
			}
			continue
		}
		if e == nil {
			t.Errorf("ResolvePath(%q) entry = nil", tc.rel)
			continue
		}
		// The resolved entry must be the workspace's own object, never a host file.
		if tc.rel == "abs" || tc.rel == "sub/up" || tc.rel == "../../../../etc/passwd" {
			if e != workspacePasswd {
				t.Errorf("ResolvePath(%q) resolved to a different entry than workspace etc/passwd", tc.rel)
			}
		}
	}
}
