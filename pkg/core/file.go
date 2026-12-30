package core

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"agentfs/pkg/storage"
)

// ChunkSize is the fixed chunk size used for files larger than 4MB. Small
// files are stored as a single blob; large files are stored as fixed chunks
// plus a manifest object so appending/rewriting does not need to re-hash the
// whole file as one object.
const ChunkSize = 4 << 20

// FileMeta is the metadata returned by Read.
type FileMeta struct {
	ETag  string
	Mode  string
	Mtime int64
	Size  int64
}

// EntryInfo is the public listing/stat record for one path.
type EntryInfo struct {
	Path     string `json:"path"`
	Name     string `json:"name"`
	Type     string `json:"type"`
	Size     int64  `json:"size"`
	Mode     string `json:"mode"`
	Mtime    int64  `json:"mtime"`
	ModeBits uint32 `json:"-"`
}

// WriteOptions controls PUT /file and core Write.
type WriteOptions struct {
	Mode        *uint32
	IfMatch     string
	IfNoneMatch string
}

// PutResult is returned by Write and Append.
type PutResult struct {
	Path       string `json:"path"`
	Bytes      int    `json:"bytes"`
	ETag       string `json:"etag"`
	Generation int64  `json:"generation"`
}

// SetAttrOptions controls chmod/truncate/utimes through SetAttr.
type SetAttrOptions struct {
	Mode  *uint32
	Size  *int64
	Mtime *int64
}

type manifestObj struct {
	Size   int64    `json:"size"`
	SHA256 string   `json:"sha256"`
	Chunks []string `json:"chunks"`
}

type fileBlobInfo struct {
	Size         int64
	BlobHash     string
	Chunks       []string
	ManifestHash string
	ContentHash  string
}

func modeString(m uint32) string {
	return fmt.Sprintf("%04o", m&0o777)
}

func makeEntryInfo(path string, e *Entry) EntryInfo {
	size := e.Size
	if e.Type == TypeDir {
		size = 0
	} else if e.Type == TypeSymlink {
		size = int64(len(e.LinkTarget))
	}
	return EntryInfo{
		Path:     path,
		Name:     baseOf(path),
		Type:     e.Type,
		Size:     size,
		Mode:     modeString(e.Mode),
		Mtime:    e.Mtime,
		ModeBits: e.Mode & 0o777,
	}
}

// buildFileObjects splits data into a single blob (<= 4MB) or fixed 4MB
// chunks plus a manifest object (> 4MB). It returns the object records that
// must be inserted in the same transaction as the new tree.
func buildFileObjects(data []byte) (fileBlobInfo, []pendingObject) {
	fullHash := sha256Hex(data)
	if len(data) <= ChunkSize {
		info := fileBlobInfo{
			Size:        int64(len(data)),
			BlobHash:    fullHash,
			ContentHash: fullHash,
		}
		objs := []pendingObject{{hash: fullHash, kind: storage.KindBlob, data: data}}
		return info, objs
	}
	chunks := make([]string, 0, (len(data)+ChunkSize-1)/ChunkSize)
	objs := make([]pendingObject, 0, len(chunks)+1)
	for off := 0; off < len(data); off += ChunkSize {
		end := off + ChunkSize
		if end > len(data) {
			end = len(data)
		}
		part := data[off:end]
		h := sha256Hex(part)
		chunks = append(chunks, h)
		objs = append(objs, pendingObject{hash: h, kind: storage.KindBlob, data: part})
	}
	manifest := manifestObj{Size: int64(len(data)), SHA256: fullHash, Chunks: chunks}
	manifestData, _ := json.Marshal(manifest)
	manifestHash := hashDomain("meta", manifestData)
	objs = append(objs, pendingObject{hash: manifestHash, kind: storage.KindMeta, data: manifestData})
	info := fileBlobInfo{
		Size:         int64(len(data)),
		Chunks:       chunks,
		ManifestHash: manifestHash,
		ContentHash:  fullHash,
	}
	return info, objs
}

func (w *Workspace) readEntryContent(e *Entry) ([]byte, error) {
	if e.Type != TypeFile {
		return nil, errInternal("entry %s is not a file", e.Name)
	}
	var data []byte
	if e.BlobHash != "" {
		obj, ok, err := w.getObject(e.BlobHash)
		if err != nil {
			return nil, err
		}
		if !ok || obj.Kind != storage.KindBlob {
			return nil, errInternal("blob %s missing for %s", e.BlobHash, e.Name)
		}
		data = obj.Data
	} else if len(e.Chunks) > 0 {
		data = make([]byte, 0, e.Size)
		for _, h := range e.Chunks {
			obj, ok, err := w.getObject(h)
			if err != nil {
				return nil, err
			}
			if !ok || obj.Kind != storage.KindBlob {
				return nil, errInternal("chunk %s missing for %s", h, e.Name)
			}
			data = append(data, obj.Data...)
		}
	} else if e.Size == 0 {
		data = []byte{}
	} else {
		return nil, errInternal("file %s has no blob data", e.Name)
	}
	if int64(len(data)) != e.Size || sha256Hex(data) != e.ContentHash {
		return nil, errInternal("blob integrity check failed for %s", e.Name)
	}
	return data, nil
}

func checkFileConditions(exists bool, curETag, ifMatch, ifNoneMatch string) error {
	if ifMatch != "" {
		im := NormalizeETag(ifMatch)
		if !exists {
			return errConflict("")
		}
		if im != "*" && im != curETag {
			return errConflict(curETag)
		}
	}
	if ifNoneMatch != "" {
		inm := NormalizeETag(ifNoneMatch)
		if inm == "*" {
			if exists {
				return errConflict(curETag)
			}
		} else if exists && inm == curETag {
			return errConflict(curETag)
		}
	}
	return nil
}

// CheckWriteAccess reports whether rel (after virtual symlink resolution) is
// writable under the workspace's readonly_prefixes. FUSE uses it on Open to
// return EROFS before creating a writable handle.
func (m *Manager) CheckWriteAccess(id, rel string) error {
	w, err := m.lookupWorkspace(id)
	if err != nil {
		return err
	}
	p, err := NormPath(rel)
	if err != nil {
		return err
	}
	if p == "" {
		return errInvalidPath("path is required")
	}
	if hitsReadonly(w.readonly, p) {
		return errReadonly("path is under a read-only prefix: %s", p)
	}
	w.mu.RLock()
	canonical, _, err := resolvePath(w.root, p, true)
	w.mu.RUnlock()
	if err != nil {
		return err
	}
	if canonical != "" && hitsReadonly(w.readonly, canonical) {
		return errReadonly("path is under a read-only prefix: %s", canonical)
	}
	return nil
}

// Read returns the current content and metadata of a file. It resolves the
// path against the live in-memory root under a read lock, never a stale
// snapshot from SQLite.
func (m *Manager) Read(id, rel string) ([]byte, FileMeta, error) {
	w, err := m.lookupWorkspace(id)
	if err != nil {
		return nil, FileMeta{}, err
	}
	p, err := NormPath(rel)
	if err != nil {
		return nil, FileMeta{}, err
	}
	w.mu.RLock()
	canonical, e, err := resolvePath(w.root, p, true)
	if err != nil {
		w.mu.RUnlock()
		return nil, FileMeta{}, err
	}
	if canonical == "" {
		w.mu.RUnlock()
		return nil, FileMeta{}, errIsDir("path is a directory")
	}
	if e == nil {
		w.mu.RUnlock()
		return nil, FileMeta{}, errNotFound("file not found: %s", canonical)
	}
	if e.Type == TypeDir {
		w.mu.RUnlock()
		return nil, FileMeta{}, errIsDir("path is a directory: %s", canonical)
	}
	if e.Type != TypeFile {
		w.mu.RUnlock()
		return nil, FileMeta{}, errInvalidPath("not a regular file: %s", canonical)
	}
	entryCopy := *e
	w.mu.RUnlock()

	data, err := w.readEntryContent(&entryCopy)
	if err != nil {
		return nil, FileMeta{}, err
	}
	meta := FileMeta{
		ETag:  entryCopy.ContentHash,
		Mode:  modeString(entryCopy.Mode),
		Mtime: entryCopy.Mtime,
		Size:  entryCopy.Size,
	}
	return data, meta, nil
}

// Write atomically replaces (or creates) a file. It preserves the existing
// file's mode when opts.Mode is nil, auto-creates missing parent directories
// with mode 0755, checks If-Match/If-None-Match under the workspace lock, and
// commits blobs + tree + commit + branch in one transaction (generation +1).
func (m *Manager) Write(id, rel string, data []byte, opts WriteOptions) (PutResult, error) {
	w, err := m.lookupWorkspace(id)
	if err != nil {
		return PutResult{}, err
	}
	p, err := NormPath(rel)
	if err != nil {
		return PutResult{}, err
	}
	if p == "" {
		return PutResult{}, errInvalidPath("path is required")
	}
	if hitsReadonly(w.readonly, p) {
		return PutResult{}, errReadonly("path is under a read-only prefix: %s", p)
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	canonical, existing, err := resolvePath(w.root, p, true)
	if err != nil {
		return PutResult{}, err
	}
	if canonical == "" {
		return PutResult{}, errInvalidPath("path is required")
	}
	if hitsReadonly(w.readonly, canonical) {
		return PutResult{}, errReadonly("path is under a read-only prefix: %s", canonical)
	}
	if existing != nil && existing.Type == TypeDir {
		return PutResult{}, errf(409, "is_dir", "path is a directory: %s", canonical)
	}
	exists := existing != nil
	curETag := ""
	if exists {
		if existing.Type != TypeFile {
			return PutResult{}, errInvalidPath("path is not a regular file: %s", canonical)
		}
		curETag = existing.ContentHash
	}
	if err := checkFileConditions(exists, curETag, opts.IfMatch, opts.IfNoneMatch); err != nil {
		return PutResult{}, err
	}

	mode := uint32(0o644)
	if exists {
		mode = existing.Mode
	}
	if opts.Mode != nil {
		mode = *opts.Mode & 0o777
	}
	now := time.Now().Unix()
	info, pending := buildFileObjects(data)
	e := &Entry{
		Name:         baseOf(canonical),
		Type:         TypeFile,
		Mode:         mode,
		Mtime:        now,
		Size:         info.Size,
		BlobHash:     info.BlobHash,
		Chunks:       info.Chunks,
		ManifestHash: info.ManifestHash,
		ContentHash:  info.ContentHash,
	}
	newRoot, err := mutateParent(w.root, splitPath(parentOf(canonical)), now, true, func(parent *Tree) (*Tree, error) {
		return parent.withEntry(baseOf(canonical), e), nil
	})
	if err != nil {
		return PutResult{}, err
	}
	if err := w.commitLocked(newRoot, pending); err != nil {
		return PutResult{}, err
	}
	return PutResult{
		Path:       canonical,
		Bytes:      len(data),
		ETag:       info.ContentHash,
		Generation: w.generation,
	}, nil
}

// Append atomically appends data to the current content of rel (creating the
// file if missing), committing the new content as one generation.
func (m *Manager) Append(id, rel string, data []byte, mode *uint32) (PutResult, error) {
	w, err := m.lookupWorkspace(id)
	if err != nil {
		return PutResult{}, err
	}
	p, err := NormPath(rel)
	if err != nil {
		return PutResult{}, err
	}
	if p == "" {
		return PutResult{}, errInvalidPath("path is required")
	}
	if hitsReadonly(w.readonly, p) {
		return PutResult{}, errReadonly("path is under a read-only prefix: %s", p)
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	canonical, existing, err := resolvePath(w.root, p, true)
	if err != nil {
		return PutResult{}, err
	}
	if canonical == "" {
		return PutResult{}, errInvalidPath("path is required")
	}
	if hitsReadonly(w.readonly, canonical) {
		return PutResult{}, errReadonly("path is under a read-only prefix: %s", canonical)
	}
	if existing != nil && existing.Type == TypeDir {
		return PutResult{}, errf(409, "is_dir", "path is a directory: %s", canonical)
	}
	var base []byte
	modeVal := uint32(0o644)
	if existing != nil {
		if existing.Type != TypeFile {
			return PutResult{}, errInvalidPath("path is not a regular file: %s", canonical)
		}
		base, err = w.readEntryContent(existing)
		if err != nil {
			return PutResult{}, err
		}
		modeVal = existing.Mode
	}
	if mode != nil {
		modeVal = *mode & 0o777
	}
	newData := make([]byte, 0, len(base)+len(data))
	newData = append(newData, base...)
	newData = append(newData, data...)

	now := time.Now().Unix()
	info, pending := buildFileObjects(newData)
	e := &Entry{
		Name:         baseOf(canonical),
		Type:         TypeFile,
		Mode:         modeVal,
		Mtime:        now,
		Size:         info.Size,
		BlobHash:     info.BlobHash,
		Chunks:       info.Chunks,
		ManifestHash: info.ManifestHash,
		ContentHash:  info.ContentHash,
	}
	newRoot, err := mutateParent(w.root, splitPath(parentOf(canonical)), now, true, func(parent *Tree) (*Tree, error) {
		return parent.withEntry(baseOf(canonical), e), nil
	})
	if err != nil {
		return PutResult{}, err
	}
	if err := w.commitLocked(newRoot, pending); err != nil {
		return PutResult{}, err
	}
	return PutResult{
		Path:       canonical,
		Bytes:      len(data),
		ETag:       info.ContentHash,
		Generation: w.generation,
	}, nil
}

// Stat returns metadata for a path. follow controls whether a final symlink is
// followed. The workspace root is reported as a directory.
func (m *Manager) Stat(id, rel string, follow bool) (EntryInfo, error) {
	w, err := m.lookupWorkspace(id)
	if err != nil {
		return EntryInfo{}, err
	}
	p, err := NormPath(rel)
	if err != nil {
		return EntryInfo{}, err
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	if p == "" {
		return EntryInfo{
			Path:     "",
			Name:     "",
			Type:     TypeDir,
			Size:     0,
			Mode:     modeString(0o755),
			Mtime:    int64(w.createdAt),
			ModeBits: 0o755,
		}, nil
	}
	canonical, e, err := resolvePath(w.root, p, follow)
	if err != nil {
		return EntryInfo{}, err
	}
	if canonical == "" {
		return EntryInfo{
			Path:     "",
			Name:     "",
			Type:     TypeDir,
			Size:     0,
			Mode:     modeString(0o755),
			Mtime:    int64(w.createdAt),
			ModeBits: 0o755,
		}, nil
	}
	if e == nil {
		return EntryInfo{}, errNotFound("path not found: %s", canonical)
	}
	return makeEntryInfo(canonical, e), nil
}

func (m *Manager) list(id, rel string, recursive bool) ([]EntryInfo, error) {
	w, err := m.lookupWorkspace(id)
	if err != nil {
		return nil, err
	}
	p, err := NormPath(rel)
	if err != nil {
		return nil, err
	}
	w.mu.RLock()
	defer w.mu.RUnlock()

	canonical, e, err := resolvePath(w.root, p, true)
	if err != nil {
		return nil, err
	}
	var (
		dir    *Tree
		prefix string
	)
	if canonical == "" {
		dir = w.root
		prefix = ""
	} else {
		if e == nil {
			return nil, errNotFound("path not found: %s", canonical)
		}
		if e.Type != TypeDir || e.Dir == nil {
			return nil, errNotDir("path is not a directory: %s", canonical)
		}
		dir = e.Dir
		prefix = canonical
	}

	out := make([]EntryInfo, 0)
	var walk func(t *Tree, base string)
	walk = func(t *Tree, base string) {
		for _, name := range t.sortedNames() {
			ent := t.entries[name]
			full := childPath(base, name)
			out = append(out, makeEntryInfo(full, ent))
			if recursive && ent.Type == TypeDir && ent.Dir != nil {
				walk(ent.Dir, full)
			}
		}
	}
	if recursive {
		walk(dir, prefix)
		sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	} else {
		for _, name := range dir.sortedNames() {
			ent := dir.entries[name]
			out = append(out, makeEntryInfo(childPath(prefix, name), ent))
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	}
	return out, nil
}

// List returns the direct children of rel sorted by path.
func (m *Manager) List(id, rel string) ([]EntryInfo, error) {
	return m.list(id, rel, false)
}

// Tree returns all descendants of rel (excluding rel itself) sorted by path.
func (m *Manager) Tree(id, rel string) ([]EntryInfo, error) {
	return m.list(id, rel, true)
}

// Delete removes a file, symlink or directory. Non-empty directories require
// recursive=true. Deleting the root is rejected with invalid_path.
func (m *Manager) Delete(id, rel string, recursive bool) error {
	w, err := m.lookupWorkspace(id)
	if err != nil {
		return err
	}
	p, err := NormPath(rel)
	if err != nil {
		return err
	}
	if p == "" {
		return errInvalidPath("refusing to delete workspace root")
	}
	if hitsReadonly(w.readonly, p) {
		return errReadonly("path is under a read-only prefix: %s", p)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	canonical, e, err := resolvePath(w.root, p, false)
	if err != nil {
		return err
	}
	if canonical == "" {
		return errInvalidPath("refusing to delete workspace root")
	}
	if hitsReadonly(w.readonly, canonical) {
		return errReadonly("path is under a read-only prefix: %s", canonical)
	}
	if e == nil {
		return errNotFound("path not found: %s", canonical)
	}
	if e.Type == TypeDir && e.Dir != nil && len(e.Dir.entries) > 0 && !recursive {
		return errf(409, "dir_not_empty", "directory not empty: %s", canonical)
	}
	now := time.Now().Unix()
	newRoot, err := mutateParent(w.root, splitPath(parentOf(canonical)), now, false, func(parent *Tree) (*Tree, error) {
		return parent.withoutEntry(baseOf(canonical)), nil
	})
	if err != nil {
		return err
	}
	return w.commitLocked(newRoot, nil)
}

// Move atomically renames from to to (single COW commit, generation +1).
// Missing destination parents are created with mode 0755. The moved entry
// keeps its mode and mtime. overwrite controls replacing an existing target.
func (m *Manager) Move(id, from, to string, overwrite bool) error {
	w, err := m.lookupWorkspace(id)
	if err != nil {
		return err
	}
	fp, err := NormPath(from)
	if err != nil {
		return err
	}
	tp, err := NormPath(to)
	if err != nil {
		return err
	}
	if fp == "" || tp == "" {
		return errInvalidPath("from and to must not be the workspace root")
	}
	if hitsReadonly(w.readonly, fp) || hitsReadonly(w.readonly, tp) {
		return errReadonly("path is under a read-only prefix")
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	fcanon, fe, err := resolvePath(w.root, fp, false)
	if err != nil {
		return err
	}
	tcanon, te, err := resolvePath(w.root, tp, false)
	if err != nil {
		return err
	}
	if fcanon == "" || tcanon == "" {
		return errInvalidPath("from and to must not be the workspace root")
	}
	if hitsReadonly(w.readonly, fcanon) || hitsReadonly(w.readonly, tcanon) {
		return errReadonly("path is under a read-only prefix")
	}
	if fe == nil {
		return errNotFound("source not found: %s", fcanon)
	}
	if fcanon == tcanon {
		return nil
	}
	if fe.Type == TypeDir && strings.HasPrefix(tcanon, fcanon+"/") {
		return errInvalidPath("cannot move a directory into itself")
	}
	if te != nil && !overwrite {
		return errAlreadyExists("destination already exists: %s", tcanon)
	}
	now := time.Now().Unix()

	// 1. Remove the source entry.
	r1, err := mutateParent(w.root, splitPath(parentOf(fcanon)), now, false, func(parent *Tree) (*Tree, error) {
		return parent.withoutEntry(baseOf(fcanon)), nil
	})
	if err != nil {
		return err
	}
	// 2. Remove the destination entry when overwriting.
	r2 := r1
	if te != nil {
		r2, err = mutateParent(r1, splitPath(parentOf(tcanon)), now, false, func(parent *Tree) (*Tree, error) {
			return parent.withoutEntry(baseOf(tcanon)), nil
		})
		if err != nil {
			return err
		}
	}
	// 3. Insert the moved entry at the destination (creating parents).
	moved := *fe
	moved.Name = baseOf(tcanon)
	r3, err := mutateParent(r2, splitPath(parentOf(tcanon)), now, true, func(parent *Tree) (*Tree, error) {
		return parent.withEntry(baseOf(tcanon), &moved), nil
	})
	if err != nil {
		return err
	}
	return w.commitLocked(r3, nil)
}

// Mkdir creates a directory whose parent must already exist.
func (m *Manager) Mkdir(id, rel string, mode uint32) error {
	w, err := m.lookupWorkspace(id)
	if err != nil {
		return err
	}
	p, err := NormPath(rel)
	if err != nil {
		return err
	}
	if p == "" {
		return errInvalidPath("path is required")
	}
	if hitsReadonly(w.readonly, p) {
		return errReadonly("path is under a read-only prefix: %s", p)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	canonical, e, err := resolvePath(w.root, p, false)
	if err != nil {
		return err
	}
	if canonical == "" {
		return errInvalidPath("path is required")
	}
	if hitsReadonly(w.readonly, canonical) {
		return errReadonly("path is under a read-only prefix: %s", canonical)
	}
	if e != nil {
		return errAlreadyExists("path already exists: %s", canonical)
	}
	now := time.Now().Unix()
	ent := &Entry{
		Name:  baseOf(canonical),
		Type:  TypeDir,
		Mode:  mode & 0o777,
		Mtime: now,
		Dir:   newTree(),
	}
	newRoot, err := mutateParent(w.root, splitPath(parentOf(canonical)), now, false, func(parent *Tree) (*Tree, error) {
		return parent.withEntry(baseOf(canonical), ent), nil
	})
	if err != nil {
		return err
	}
	return w.commitLocked(newRoot, nil)
}

// Symlink creates a virtual symlink at linkRel pointing at target. The target
// is stored verbatim and is always resolved inside the workspace virtual tree.
func (m *Manager) Symlink(id, target, linkRel string) error {
	if target == "" || strings.ContainsRune(target, 0) {
		return errInvalidPath("invalid symlink target")
	}
	w, err := m.lookupWorkspace(id)
	if err != nil {
		return err
	}
	p, err := NormPath(linkRel)
	if err != nil {
		return err
	}
	if p == "" {
		return errInvalidPath("path is required")
	}
	if hitsReadonly(w.readonly, p) {
		return errReadonly("path is under a read-only prefix: %s", p)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	canonical, e, err := resolvePath(w.root, p, false)
	if err != nil {
		return err
	}
	if canonical == "" {
		return errInvalidPath("path is required")
	}
	if hitsReadonly(w.readonly, canonical) {
		return errReadonly("path is under a read-only prefix: %s", canonical)
	}
	if e != nil {
		return errAlreadyExists("path already exists: %s", canonical)
	}
	now := time.Now().Unix()
	ent := &Entry{
		Name:       baseOf(canonical),
		Type:       TypeSymlink,
		Mode:       0o777,
		Mtime:      now,
		Size:       int64(len(target)),
		LinkTarget: target,
	}
	newRoot, err := mutateParent(w.root, splitPath(parentOf(canonical)), now, false, func(parent *Tree) (*Tree, error) {
		return parent.withEntry(baseOf(canonical), ent), nil
	})
	if err != nil {
		return err
	}
	return w.commitLocked(newRoot, nil)
}

// Readlink returns the stored target of a symlink without following it.
func (m *Manager) Readlink(id, rel string) (string, error) {
	w, err := m.lookupWorkspace(id)
	if err != nil {
		return "", err
	}
	p, err := NormPath(rel)
	if err != nil {
		return "", err
	}
	if p == "" {
		return "", errInvalidPath("path is required")
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	_, e, err := resolvePath(w.root, p, false)
	if err != nil {
		return "", err
	}
	if e == nil {
		return "", errNotFound("path not found: %s", p)
	}
	if e.Type != TypeSymlink {
		return "", errf(400, "not_symlink", "path is not a symlink: %s", p)
	}
	return e.LinkTarget, nil
}

// ContainedLinkTarget returns the target of the symlink at rel rewritten as a
// path relative to the symlink's parent directory that resolves to the
// workspace-contained target. FUSE uses this instead of the verbatim target so
// the kernel cannot follow an absolute or ".." target outside the workspace
// subtree of the mount.
func (m *Manager) ContainedLinkTarget(id, rel string) (string, error) {
	w, err := m.lookupWorkspace(id)
	if err != nil {
		return "", err
	}
	p, err := NormPath(rel)
	if err != nil {
		return "", err
	}
	if p == "" {
		return "", errInvalidPath("path is required")
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	linkPath, e, err := resolvePath(w.root, p, false)
	if err != nil {
		return "", err
	}
	if e == nil {
		return "", errNotFound("path not found: %s", p)
	}
	if e.Type != TypeSymlink {
		return "", errf(400, "not_symlink", "path is not a symlink: %s", p)
	}
	targetPath, _, err := resolvePath(w.root, linkPath, true)
	if err != nil {
		return "", err
	}
	from := splitPath(parentOf(linkPath))
	to := splitPath(targetPath)
	common := 0
	for common < len(from) && common < len(to) && from[common] == to[common] {
		common++
	}
	out := make([]string, 0, len(from)-common+len(to)-common)
	for i := common; i < len(from); i++ {
		out = append(out, "..")
	}
	out = append(out, to[common:]...)
	if len(out) == 0 {
		return ".", nil
	}
	return strings.Join(out, "/"), nil
}

// SetAttr applies chmod/truncate/utimes in a single COW commit. Unspecified
// fields are preserved.
func (m *Manager) SetAttr(id, rel string, opts SetAttrOptions) error {
	w, err := m.lookupWorkspace(id)
	if err != nil {
		return err
	}
	p, err := NormPath(rel)
	if err != nil {
		return err
	}
	if p == "" {
		return errInvalidPath("cannot change attributes of workspace root")
	}
	if hitsReadonly(w.readonly, p) {
		return errReadonly("path is under a read-only prefix: %s", p)
	}
	if opts.Size != nil && *opts.Size < 0 {
		return errBadRequest("negative size")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	canonical, e, err := resolvePath(w.root, p, true)
	if err != nil {
		return err
	}
	if canonical == "" {
		return errInvalidPath("cannot change attributes of workspace root")
	}
	if hitsReadonly(w.readonly, canonical) {
		return errReadonly("path is under a read-only prefix: %s", canonical)
	}
	if e == nil {
		return errNotFound("path not found: %s", canonical)
	}
	now := time.Now().Unix()
	ne := *e
	changed := false
	var pending []pendingObject

	if opts.Mode != nil {
		if e.Type == TypeDir || e.Type == TypeFile {
			ne.Mode = *opts.Mode & 0o777
			changed = true
		}
	}
	if opts.Size != nil {
		if e.Type == TypeDir {
			return errIsDir("cannot truncate a directory: %s", canonical)
		}
		if e.Type != TypeFile {
			return errInvalidPath("not a regular file: %s", canonical)
		}
		data, err := w.readEntryContent(e)
		if err != nil {
			return err
		}
		newSize := *opts.Size
		if newSize < int64(len(data)) {
			data = data[:newSize]
		} else if newSize > int64(len(data)) {
			grown := make([]byte, newSize)
			copy(grown, data)
			data = grown
		}
		info, objs := buildFileObjects(data)
		ne.Size = info.Size
		ne.BlobHash = info.BlobHash
		ne.Chunks = info.Chunks
		ne.ManifestHash = info.ManifestHash
		ne.ContentHash = info.ContentHash
		ne.Mtime = now
		pending = objs
		changed = true
	}
	if opts.Mtime != nil {
		ne.Mtime = *opts.Mtime
		changed = true
	}
	if !changed {
		return nil
	}
	newRoot, err := mutateParent(w.root, splitPath(parentOf(canonical)), now, false, func(parent *Tree) (*Tree, error) {
		return parent.withEntry(baseOf(canonical), &ne), nil
	})
	if err != nil {
		return err
	}
	return w.commitLocked(newRoot, pending)
}

// Truncate is a convenience wrapper around SetAttr(size).
func (m *Manager) Truncate(id, rel string, size int64) error {
	return m.SetAttr(id, rel, SetAttrOptions{Size: &size})
}
