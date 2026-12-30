package core

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
)

// Entry types in the virtual tree.
const (
	TypeFile    = "file"
	TypeDir     = "dir"
	TypeSymlink = "symlink"
)

// Entry is one immutable directory entry. Mutations copy the Entry and the
// directory Tree along the path (copy-on-write).
type Entry struct {
	Name         string
	Type         string
	Mode         uint32 // permission bits (0777)
	Mtime        int64  // unix seconds
	Size         int64
	BlobHash     string   // small file: sha256(content)
	Chunks       []string // legacy only: sha256 of each fixed-size chunk; preserved only when no blob/manifest hash is set
	ManifestHash string   // large file: hash of the manifest object (kind meta)
	ContentHash  string   // sha256 of the whole content (ETag)
	LinkTarget   string
	Dir          *Tree // directory children, nil for non-directories
}

// Tree is an immutable directory node. A Tree must never be copied by value
// after it has been shared; all mutations create a fresh Tree via clone.
type Tree struct {
	entries map[string]*Entry
	once    sync.Once
	data    []byte
	hash    string
}

func newTree() *Tree {
	return &Tree{entries: map[string]*Entry{}}
}

func (t *Tree) clone() *Tree {
	nt := &Tree{entries: make(map[string]*Entry, len(t.entries)+1)}
	for k, v := range t.entries {
		nt.entries[k] = v
	}
	return nt
}

func (t *Tree) get(name string) (*Entry, bool) {
	e, ok := t.entries[name]
	return e, ok
}

func (t *Tree) withEntry(name string, e *Entry) *Tree {
	nt := t.clone()
	nt.entries[name] = e
	return nt
}

func (t *Tree) withoutEntry(name string) *Tree {
	nt := t.clone()
	delete(nt.entries, name)
	return nt
}

func (t *Tree) sortedNames() []string {
	names := make([]string, 0, len(t.entries))
	for n := range t.entries {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

type treeEntryJSON struct {
	Name         string   `json:"name"`
	Type         string   `json:"type"`
	Mode         uint32   `json:"mode"`
	Mtime        int64    `json:"mtime"`
	Size         int64    `json:"size"`
	BlobHash     string   `json:"blob_hash,omitempty"`
	Chunks       []string `json:"chunks,omitempty"` // legacy inline chunks; encode preserves them only without blob/manifest hash
	ManifestHash string   `json:"manifest_hash,omitempty"`
	ContentHash  string   `json:"content_hash,omitempty"`
	LinkTarget   string   `json:"link_target,omitempty"`
	TreeHash     string   `json:"tree_hash,omitempty"`
}

type treeJSON struct {
	Entries []treeEntryJSON `json:"entries"`
}

// encode serialises the tree deterministically and returns its bytes and
// domain-separated sha256 hash. Entry name/mode/mtime/type/content hash and
// child tree hashes all participate in the hash.
func (t *Tree) encode() ([]byte, string) {
	t.once.Do(func() {
		names := t.sortedNames()
		tj := treeJSON{Entries: make([]treeEntryJSON, 0, len(names))}
		for _, name := range names {
			e := t.entries[name]
			row := treeEntryJSON{
				Name:         name,
				Type:         e.Type,
				Mode:         e.Mode,
				Mtime:        e.Mtime,
				Size:         e.Size,
				BlobHash:     e.BlobHash,
				ManifestHash: e.ManifestHash,
				ContentHash:  e.ContentHash,
				LinkTarget:   e.LinkTarget,
			}
			// Legacy unmigrated inline-chunks entries (no blob/manifest
			// reference) must keep their chunks array in the tree JSON so a
			// re-encoded directory does not orphan their only data reference.
			// New single-blob entries and manifest-backed large files never
			// embed chunks in the tree.
			if len(e.Chunks) > 0 && e.BlobHash == "" && e.ManifestHash == "" {
				row.Chunks = e.Chunks
			}
			if e.Type == TypeDir {
				if e.Dir == nil {
					row.TreeHash = newTree().Hash()
				} else {
					row.TreeHash = e.Dir.Hash()
				}
			}
			tj.Entries = append(tj.Entries, row)
		}
		data, _ := json.Marshal(tj)
		t.data = data
		t.hash = hashDomain("tree", data)
	})
	return t.data, t.hash
}

// Hash returns the canonical tree hash.
func (t *Tree) Hash() string {
	_, h := t.encode()
	return h
}

func hashDomain(domain string, data []byte) string {
	h := sha256.New()
	h.Write([]byte(domain))
	h.Write([]byte{0})
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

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

// resolvePath resolves rel inside the virtual tree, following intermediate
// symlinks always and the final symlink when followFinal is true. Symlink
// targets are interpreted strictly inside the workspace: an absolute target
// restarts at the workspace root and ".." at the root stays at the root.
// It returns the canonical relative path (no symlinks if the target exists)
// and the final entry (nil when the resolved path does not exist).
func resolvePath(root *Tree, rel string, followFinal bool) (string, *Entry, error) {
	if rel == "" {
		return "", nil, nil
	}
	queue := splitPath(rel)
	resolved := make([]string, 0, len(queue))
	expansions := 0

	appendRemaining := func(comp string) {
		resolved = append(resolved, comp)
		for _, c := range queue {
			switch c {
			case "", ".":
			case "..":
				if len(resolved) > 0 {
					resolved = resolved[:len(resolved)-1]
				}
			default:
				resolved = append(resolved, c)
			}
		}
		queue = nil
	}

	for len(queue) > 0 {
		comp := queue[0]
		queue = queue[1:]
		if comp == "" || comp == "." {
			continue
		}
		if comp == ".." {
			if len(resolved) > 0 {
				resolved = resolved[:len(resolved)-1]
			}
			continue
		}

		curTree, ok := treeAt(root, resolved)
		if !ok {
			appendRemaining(comp)
			break
		}
		e, ok := curTree.entries[comp]
		if !ok {
			appendRemaining(comp)
			break
		}
		isFinal := true
		for _, c := range queue {
			if c != "" && c != "." {
				isFinal = false
				break
			}
		}
		if e.Type == TypeSymlink && (followFinal || !isFinal) {
			expansions++
			if expansions > 40 {
				return "", nil, errf(400, "invalid_path", "too many levels of symbolic links: %s", rel)
			}
			target := e.LinkTarget
			if target == "" {
				return "", nil, nil
			}
			if len(target) > 0 && target[0] == '/' {
				resolved = resolved[:0]
			}
			tparts := splitPath(target)
			nq := make([]string, 0, len(tparts)+len(queue))
			nq = append(nq, tparts...)
			nq = append(nq, queue...)
			queue = nq
			continue
		}
		resolved = append(resolved, comp)
		if !isFinal && e.Type != TypeDir {
			return "", nil, errInvalidPath("path component is not a directory: %s", joinPath(resolved))
		}
	}

	if len(resolved) == 0 {
		return "", nil, nil
	}
	canonical := joinPath(resolved)
	e, ok := lookupParts(root, resolved)
	if !ok {
		return canonical, nil, nil
	}
	return canonical, e, nil
}

// mutateParent applies fn to the directory at dirParts, creating missing
// directories (mode 0755) when create is true and refreshing mtimes along the
// copied path. It returns a new root (copy-on-write).
func mutateParent(t *Tree, dirParts []string, now int64, create bool, fn func(*Tree) (*Tree, error)) (*Tree, error) {
	if len(dirParts) == 0 {
		return fn(t)
	}
	name := dirParts[0]
	nt := t.clone()
	if e, ok := t.entries[name]; ok {
		if e.Type != TypeDir || e.Dir == nil {
			return nil, errInvalidPath("parent component is not a directory: %s", name)
		}
		child, err := mutateParent(e.Dir, dirParts[1:], now, create, fn)
		if err != nil {
			return nil, err
		}
		ce := *e
		ce.Dir = child
		ce.Mtime = now
		nt.entries[name] = &ce
		return nt, nil
	}
	if !create {
		return nil, errNotFound("parent directory not found: %s", name)
	}
	newDir := newTree()
	child, err := mutateParent(newDir, dirParts[1:], now, create, fn)
	if err != nil {
		return nil, err
	}
	nt.entries[name] = &Entry{
		Name:  name,
		Type:  TypeDir,
		Mode:  0o755,
		Mtime: now,
		Size:  0,
		Dir:   child,
	}
	return nt, nil
}

// loadTree reconstructs an in-memory tree from a persisted tree object.
// getObj resolves objects with clone-namespace fallback.
func loadTree(hash string, getObj func(string) (kind string, data []byte, ok bool, err error)) (*Tree, error) {
	kind, data, ok, err := getObj(hash)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("core: tree object %s not found", hash)
	}
	if kind != "tree" {
		return nil, fmt.Errorf("core: object %s has kind %q, want tree", hash, kind)
	}
	var tj treeJSON
	if err := json.Unmarshal(data, &tj); err != nil {
		return nil, fmt.Errorf("core: decode tree %s: %w", hash, err)
	}
	t := newTree()
	for _, row := range tj.Entries {
		if row.Name == "" || row.Name == "." || row.Name == ".." || containsSlash(row.Name) {
			return nil, fmt.Errorf("core: tree %s has invalid entry name %q", hash, row.Name)
		}
		e := &Entry{
			Name:         row.Name,
			Type:         row.Type,
			Mode:         row.Mode,
			Mtime:        row.Mtime,
			Size:         row.Size,
			BlobHash:     row.BlobHash,
			Chunks:       row.Chunks,
			ManifestHash: row.ManifestHash,
			ContentHash:  row.ContentHash,
			LinkTarget:   row.LinkTarget,
		}
		switch row.Type {
		case TypeDir:
			child, err := loadTree(row.TreeHash, getObj)
			if err != nil {
				return nil, err
			}
			e.Dir = child
			e.Size = 0
		case TypeFile:
			if row.ContentHash == "" {
				return nil, fmt.Errorf("core: file %s in tree %s has no content hash", row.Name, hash)
			}
		case TypeSymlink:
		default:
			return nil, fmt.Errorf("core: tree %s has unknown entry type %q", hash, row.Type)
		}
		t.entries[row.Name] = e
	}
	// Preserve the persisted bytes and hash of an unchanged loaded tree. This
	// keeps legacy tree hashes stable (and avoids re-encoding subtrees that
	// were never modified) even though new encodes omit the chunks field.
	t.data = data
	t.hash = hash
	t.once.Do(func() {})
	return t, nil
}

func containsSlash(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == '/' {
			return true
		}
	}
	return false
}
