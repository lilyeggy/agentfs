// Package lab01 is the hands-on exercise for the COW tree and path-safety
// chapters. It is a trimmed-down, self-contained copy of the ideas in
// pkg/core/tree.go and pkg/core/path.go; it never imports or modifies pkg/.
//
// Your job is to implement the five TODO functions in this package:
//
//	tree.go: (*Tree).WithEntry, (*Tree).WithoutEntry, MutateParent
//	path.go: NormPath, ResolvePath
//
// Run `go test ./...` from exercises/lab01 to check your work, and
// `go test -bench=. -benchmem ./...` for the COW vs deep-copy comparison.
package lab01

import (
	"errors"
	"sort"
)

// Entry types in the virtual tree.
const (
	TypeFile    = "file"
	TypeDir     = "dir"
	TypeSymlink = "symlink"
)

// MaxSymlinkExpansions is the maximum number of symlinks followed while
// resolving one path. Exceeding it returns ErrTooManySymlinks.
const MaxSymlinkExpansions = 40

var (
	// ErrInvalidPath means the path is malformed, escapes the workspace, or
	// tries to walk through a non-directory component.
	ErrInvalidPath = errors.New("invalid path")
	// ErrNotFound means a required parent directory does not exist.
	ErrNotFound = errors.New("not found")
	// ErrTooManySymlinks means symlink expansion exceeded MaxSymlinkExpansions.
	ErrTooManySymlinks = errors.New("too many levels of symbolic links")
)

// Entry is one immutable directory entry. Mutations copy the Entry and the
// directory Tree along the path (copy-on-write).
type Entry struct {
	Name        string
	Type        string
	Mode        uint32 // permission bits (0777)
	Mtime       int64  // unix seconds
	Size        int64
	ContentHash string
	LinkTarget  string // symlinks only: stored target, resolved inside the workspace
	Dir         *Tree  // directories only: children
}

// Tree is an immutable directory node. A Tree must never be mutated after it
// has been shared with another root; all mutations return fresh Trees.
type Tree struct {
	entries map[string]*Entry
}

// NewTree returns an empty directory tree.
func NewTree() *Tree {
	return &Tree{entries: map[string]*Entry{}}
}

// Lookup returns the entry stored under name.
func (t *Tree) Lookup(name string) (*Entry, bool) {
	if t == nil {
		return nil, false
	}
	e, ok := t.entries[name]
	return e, ok
}

// Names returns the entry names in sorted order.
func (t *Tree) Names() []string {
	names := make([]string, 0, len(t.entries))
	for n := range t.entries {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// clone returns a new Tree whose entries map is a shallow copy of t's. The
// *Entry pointers are shared: callers must copy an Entry before editing it.
func (t *Tree) clone() *Tree {
	nt := &Tree{entries: make(map[string]*Entry, len(t.entries)+1)}
	for k, v := range t.entries {
		nt.entries[k] = v
	}
	return nt
}

// WithEntry returns a new Tree with name mapped to e. It must not mutate t.
// Untouched entries keep their original *Entry pointers (structural sharing).
func (t *Tree) WithEntry(name string, e *Entry) *Tree {
	// TODO(1/5): copy-on-write insertion.
	// Requirements:
	//   - never mutate t or t.entries;
	//   - the returned *Tree contains every entry of t plus name -> e;
	//   - overwriting an existing name leaves the old tree unchanged;
	//   - untouched entries keep the same *Entry pointer.
	panic("TODO: implement (*Tree).WithEntry")
}

// WithoutEntry returns a new Tree without name. It must not mutate t.
// Removing a name that is not present returns an equivalent new Tree.
func (t *Tree) WithoutEntry(name string) *Tree {
	// TODO(2/5): copy-on-write deletion.
	// Requirements:
	//   - never mutate t or t.entries;
	//   - the returned *Tree does not contain name;
	//   - untouched entries keep the same *Entry pointer.
	panic("TODO: implement (*Tree).WithoutEntry")
}

// MutateParent applies fn to the directory reached by dirParts, creating
// missing directories (mode 0755) when create is true, and returns the new
// root. Only the directories on the path root -> target are copied; every
// sibling subtree is shared with t. Each copied ancestor directory has its
// Mtime set to now; its Mode and other fields are preserved.
//
// dirParts are the components of the parent directory, e.g. for
// "a/b/c.txt" the caller passes []string{"a", "b"}. An empty dirParts means
// the workspace root itself: fn(t) is returned directly.
//
// Errors:
//   - a component exists but is not a directory -> ErrInvalidPath
//   - a component is missing and create is false -> ErrNotFound
//   - fn returns an error -> that error is returned unchanged
func MutateParent(t *Tree, dirParts []string, now int64, create bool, fn func(*Tree) (*Tree, error)) (*Tree, error) {
	// TODO(3/5): recursive copy-on-write path update.
	// Think about:
	//   - base case: len(dirParts) == 0 -> call fn(t);
	//   - copy the current Tree, recurse into the child directory;
	//   - copy the child Entry (never edit *Entry in place!) and set its
	//     Dir to the new child and its Mtime to now;
	//   - when the component is missing: create=false -> ErrNotFound,
	//     create=true -> build a fresh 0755 dir at now and continue.
	return nil, errors.New("TODO: implement MutateParent")
}

// treeAt walks parts from root and returns the directory tree they name.
func treeAt(root *Tree, parts []string) (*Tree, bool) {
	cur := root
	for _, p := range parts {
		e, ok := cur.entries[p]
		if !ok || e.Type != TypeDir || e.Dir == nil {
			return nil, false
		}
		cur = e.Dir
	}
	return cur, true
}

// lookupParts returns the entry named by the final component of parts.
func lookupParts(root *Tree, parts []string) (*Entry, bool) {
	if len(parts) == 0 {
		return nil, false
	}
	t, ok := treeAt(root, parts[:len(parts)-1])
	if !ok {
		return nil, false
	}
	e, ok := t.entries[parts[len(parts)-1]]
	return e, ok
}
