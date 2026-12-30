package core

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	defaultImportBatchBytes   int64 = 32 << 20
	defaultImportMaxFileBytes int64 = 128 << 20
)

// ImportOptions configures ImportLocalDir.
type ImportOptions struct {
	ReadonlyPrefixes []string `json:"readonly_prefixes,omitempty"`
	Ignore           []string `json:"ignore,omitempty"` // relative path prefixes, e.g. [".git", "node_modules"]
}

// ImportResult reports what ImportLocalDir persisted.
type ImportResult struct {
	Workspace WorkspaceInfo `json:"workspace"`
	Files     int           `json:"files"`
	Dirs      int           `json:"dirs"`
	Symlinks  int           `json:"symlinks"`
	Skipped   []string      `json:"skipped"` // skipped special files (non-nil, [] when empty)
	Bytes     int64         `json:"bytes"`   // total bytes of imported regular files
	Commits   int           `json:"commits"` // commit batches produced by imported data (excludes initial empty commit)
}

// ExportResult reports what ExportBranch wrote to the local filesystem.
type ExportResult struct {
	Branch    string `json:"branch"` // actual branch name ("" input normalized to "main")
	Head      string `json:"head"`   // exported commit hash
	Files     int    `json:"files"`
	Dirs      int    `json:"dirs"`
	Symlinks  int    `json:"symlinks"`
	Bytes     int64  `json:"bytes"`
	TargetDir string `json:"target_dir"` // absolute cleaned path
}

type importItemKind int

const (
	importItemDir importItemKind = iota
	importItemFile
	importItemSymlink
)

type importItem struct {
	rel     string
	kind    importItemKind
	absPath string
	mode    uint32
	mtime   int64
	size    int64
	target  string // symlink target, slash-separated
}

// ImportLocalDir scans sourceDir and imports it into a new workspace id on the
// main branch. The scan phase is read-only; the import phase commits files in
// batches bounded by defaultImportBatchBytes (32 MiB) and rejects regular files
// larger than defaultImportMaxFileBytes (128 MiB).
func (m *Manager) ImportLocalDir(id, sourceDir string, opts ImportOptions) (ImportResult, error) {
	return m.importLocalDir(id, sourceDir, opts, defaultImportBatchBytes, defaultImportMaxFileBytes)
}

// importLocalDir is the internal implementation with injectable limits for
// tests. batchLimit bounds the object bytes in one commit batch; fileLimit
// bounds a single regular file's size.
func (m *Manager) importLocalDir(id, sourceDir string, opts ImportOptions, batchLimit, fileLimit int64) (ImportResult, error) {
	if batchLimit <= 0 {
		batchLimit = defaultImportBatchBytes
	}
	if fileLimit <= 0 {
		fileLimit = defaultImportMaxFileBytes
	}
	if sourceDir == "" {
		return ImportResult{}, errf(400, "invalid_source_dir", "source_dir is required")
	}
	absSource, err := filepath.Abs(sourceDir)
	if err != nil {
		return ImportResult{}, errf(400, "invalid_source_dir", "invalid source_dir %q: %v", sourceDir, err)
	}
	absSource = filepath.Clean(absSource)
	resolved, err := filepath.EvalSymlinks(absSource)
	if err != nil {
		return ImportResult{}, errf(400, "invalid_source_dir", "invalid source_dir %q: %v", sourceDir, err)
	}
	absSource = filepath.Clean(resolved)
	fi, err := os.Stat(absSource)
	if err != nil || !fi.IsDir() {
		return ImportResult{}, errf(400, "invalid_source_dir", "source_dir is not an existing directory: %s", sourceDir)
	}
	if !ValidWorkspaceID(id) {
		return ImportResult{}, errf(400, "invalid_workspace_id", "invalid workspace id: %s", id)
	}
	if _, err := NormalizeReadonly(opts.ReadonlyPrefixes); err != nil {
		return ImportResult{}, err
	}
	normIgnore, err := NormalizeReadonly(opts.Ignore)
	if err != nil {
		return ImportResult{}, err
	}
	// Fast precheck so an existing id fails before scanning a large directory.
	// Concurrent cross-process creation is still caught atomically by
	// CreateWorkspace after the scan succeeds.
	if _, err := m.lookupWorkspace(id); err == nil {
		return ImportResult{}, errf(409, "workspace_exists", "workspace already exists: %s", id)
	}

	// Phase 1: pure metadata scan. Never open special files; never follow
	// symlinks (WalkDir uses Lstat and only recurses into real directories).
	// Any failure here returns before CreateWorkspace so no workspace or store
	// objects are left behind and the same id can be retried after fixing the
	// source directory.
	var (
		items   []importItem
		skipped = []string{}
	)
	walkErr := filepath.WalkDir(absSource, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relOS, err := filepath.Rel(absSource, p)
		if err != nil {
			return err
		}
		if relOS == "." {
			return nil
		}
		rel, err := NormPath(filepath.ToSlash(relOS))
		if err != nil {
			return err
		}
		if rel == "" {
			return nil
		}
		if hitsReadonly(normIgnore, rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		typ := d.Type()
		switch {
		case d.IsDir():
			info, err := d.Info()
			if err != nil {
				return err
			}
			items = append(items, importItem{
				rel:   rel,
				kind:  importItemDir,
				mode:  0o755,
				mtime: info.ModTime().Unix(),
			})
		case typ&os.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			items = append(items, importItem{
				rel:    rel,
				kind:   importItemSymlink,
				mode:   0o777,
				mtime:  info.ModTime().Unix(),
				target: filepath.ToSlash(target),
			})
		case typ.IsRegular():
			info, err := d.Info()
			if err != nil {
				return err
			}
			size := info.Size()
			if size > fileLimit {
				return errTooLarge("file %s is %d bytes, exceeds limit %d bytes", rel, size, fileLimit)
			}
			mode := uint32(info.Mode().Perm()) & 0o777
			if mode == 0 {
				mode = 0o644
			}
			items = append(items, importItem{
				rel:     rel,
				kind:    importItemFile,
				absPath: p,
				mode:    mode,
				mtime:   info.ModTime().Unix(),
				size:    size,
			})
		default:
			skipped = append(skipped, rel)
		}
		return nil
	})
	if walkErr != nil {
		return ImportResult{}, walkErr
	}
	sort.Slice(items, func(i, j int) bool { return items[i].rel < items[j].rel })
	sort.Strings(skipped)

	// The scan succeeded; only now create the workspace. CreateWorkspace
	// validates readonly prefixes again (idempotent) and atomically rejects a
	// concurrent request that grabbed the same id.
	if _, err := m.CreateWorkspace(id, opts.ReadonlyPrefixes); err != nil {
		return ImportResult{}, err
	}
	w, err := m.lookupWorkspace(id)
	if err != nil {
		return ImportResult{}, err
	}

	// Phase 2: build the COW tree in memory and commit it in batches. root
	// accumulates the complete tree across batches; each flush snapshots root
	// with only that batch's new objects and commitBranchLocked diffs against
	// bs.root to write just the changed tree nodes.
	root := newTree()
	batchPending := make([]pendingObject, 0)
	batchSeen := make(map[string]struct{})
	var (
		batchBytes int64
		dirty      bool
		commits    int
		files      int
		dirs       int
		symlinks   int
		totalBytes int64
	)

	flush := func() error {
		if !dirty && len(batchPending) == 0 {
			return nil
		}
		bs, ticket, err := w.m.lockBranchForWrite(w, BranchMain)
		if err != nil {
			return err
		}
		err = w.commitBranchLocked(bs, ticket, root, batchPending, "")
		w.mu.Unlock()
		if err != nil {
			return err
		}
		commits++
		batchPending = make([]pendingObject, 0)
		batchSeen = make(map[string]struct{})
		batchBytes = 0
		dirty = false
		return nil
	}

	for _, it := range items {
		switch it.kind {
		case importItemDir:
			root, err = importEnsureDir(root, it.rel, it.mode, it.mtime)
			if err != nil {
				return ImportResult{}, err
			}
			dirs++
			dirty = true

		case importItemSymlink:
			e := &Entry{
				Name:       baseOf(it.rel),
				Type:       TypeSymlink,
				Mode:       0o777,
				Mtime:      it.mtime,
				Size:       int64(len(it.target)),
				LinkTarget: it.target,
			}
			root, err = importPutEntry(root, it.rel, e)
			if err != nil {
				return ImportResult{}, err
			}
			symlinks++
			dirty = true

		case importItemFile:
			data, err := os.ReadFile(it.absPath)
			if err != nil {
				return ImportResult{}, fmt.Errorf("import: read %s: %w", it.absPath, err)
			}
			if int64(len(data)) > fileLimit {
				return ImportResult{}, errTooLarge("file %s is %d bytes, exceeds limit %d bytes", it.rel, len(data), fileLimit)
			}
			info, fileObjs := buildFileObjects(data)
			newBytes := importNewObjectBytes(fileObjs, batchSeen)
			if batchBytes+newBytes > batchLimit && len(batchPending) > 0 {
				if err := flush(); err != nil {
					return ImportResult{}, err
				}
				newBytes = importNewObjectBytes(fileObjs, batchSeen)
			}
			e := &Entry{
				Name:         baseOf(it.rel),
				Type:         TypeFile,
				Mode:         it.mode,
				Mtime:        it.mtime,
				Size:         info.Size,
				BlobHash:     info.BlobHash,
				ManifestHash: info.ManifestHash,
				ContentHash:  info.ContentHash,
			}
			root, err = importPutEntry(root, it.rel, e)
			if err != nil {
				return ImportResult{}, err
			}
			dirty = true
			for _, obj := range fileObjs {
				if _, ok := batchSeen[obj.hash]; ok {
					continue
				}
				batchSeen[obj.hash] = struct{}{}
				batchPending = append(batchPending, obj)
				batchBytes += int64(len(obj.data))
			}
			files++
			totalBytes += int64(len(data))
			if batchBytes > batchLimit {
				if err := flush(); err != nil {
					return ImportResult{}, err
				}
			}
		}
	}
	if len(batchPending) > 0 || dirty {
		if err := flush(); err != nil {
			return ImportResult{}, err
		}
	}

	info, err := m.GetWorkspace(id)
	if err != nil {
		return ImportResult{}, err
	}
	return ImportResult{
		Workspace: info,
		Files:     files,
		Dirs:      dirs,
		Symlinks:  symlinks,
		Skipped:   skipped,
		Bytes:     totalBytes,
		Commits:   commits,
	}, nil
}

func importNewObjectBytes(objs []pendingObject, seen map[string]struct{}) int64 {
	var n int64
	for _, obj := range objs {
		if _, ok := seen[obj.hash]; ok {
			continue
		}
		n += int64(len(obj.data))
	}
	return n
}

func importPutEntry(root *Tree, rel string, e *Entry) (*Tree, error) {
	parent := parentOf(rel)
	name := baseOf(rel)
	return mutateParent(root, splitPath(parent), e.Mtime, true, func(t *Tree) (*Tree, error) {
		return t.withEntry(name, e), nil
	})
}

func importEnsureDir(root *Tree, rel string, mode uint32, mtime int64) (*Tree, error) {
	parent := parentOf(rel)
	name := baseOf(rel)
	return mutateParent(root, splitPath(parent), mtime, true, func(t *Tree) (*Tree, error) {
		child := newTree()
		if existing, ok := t.entries[name]; ok {
			if existing.Type != TypeDir {
				return nil, errInvalidPath("path component is not a directory: %s", rel)
			}
			if existing.Dir != nil {
				child = existing.Dir
			}
		}
		e := &Entry{
			Name:  name,
			Type:  TypeDir,
			Mode:  mode,
			Mtime: mtime,
			Size:  0,
			Dir:   child,
		}
		return t.withEntry(name, e), nil
	})
}

// ExportBranch materializes the snapshot of branch into targetDir on the
// machine running this code. The branch snapshot is taken once under the
// workspace read lock; tree walking and object reads happen without holding
// the workspace lock.
func (m *Manager) ExportBranch(id, branch, targetDir string, overwrite bool) (ExportResult, error) {
	br, err := m.Branch(id, branch)
	if err != nil {
		return ExportResult{}, err
	}
	w := br.w
	if targetDir == "" {
		return ExportResult{}, errBadRequest("target_dir is required")
	}
	absTarget, err := filepath.Abs(targetDir)
	if err != nil {
		return ExportResult{}, errBadRequest("invalid target_dir %q: %v", targetDir, err)
	}
	absTarget = filepath.Clean(absTarget)

	if fi, err := os.Stat(absTarget); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return ExportResult{}, err
		}
		if err := os.MkdirAll(absTarget, 0o755); err != nil {
			return ExportResult{}, fmt.Errorf("export: create target dir %s: %w", absTarget, err)
		}
	} else {
		if !fi.IsDir() {
			return ExportResult{}, errf(400, "not_a_dir", "target path is not a directory: %s", absTarget)
		}
		entries, err := os.ReadDir(absTarget)
		if err != nil {
			return ExportResult{}, fmt.Errorf("export: read target dir %s: %w", absTarget, err)
		}
		if len(entries) > 0 && !overwrite {
			return ExportResult{}, errf(409, "target_not_empty", "target directory is not empty: %s", absTarget)
		}
	}

	w.mu.RLock()
	bs, err := w.branchLocked(br.name)
	if err != nil {
		w.mu.RUnlock()
		return ExportResult{}, err
	}
	root := bs.root
	head := bs.head
	w.mu.RUnlock()

	res := ExportResult{
		Branch:    br.name,
		Head:      head,
		TargetDir: absTarget,
	}

	var exportDir func(dir *Tree, prefix string) error
	exportDir = func(dir *Tree, prefix string) error {
		for _, name := range dir.sortedNames() {
			e := dir.entries[name]
			rel := childPath(prefix, name)
			full, err := exportContainedPath(absTarget, rel)
			if err != nil {
				return err
			}
			switch e.Type {
			case TypeDir:
				if err := exportEnsureDir(full, rel); err != nil {
					return err
				}
				res.Dirs++
				child := e.Dir
				if child == nil {
					child = newTree()
				}
				if err := exportDir(child, rel); err != nil {
					return err
				}

			case TypeFile:
				if err := exportCheckFileTarget(full, rel, overwrite); err != nil {
					return err
				}
				data, err := w.readEntryContent(e)
				if err != nil {
					return err
				}
				if err := os.WriteFile(full, data, 0o644); err != nil {
					return fmt.Errorf("export: write file %s: %w", full, err)
				}
				if err := os.Chmod(full, os.FileMode(e.Mode)&0o777); err != nil {
					return fmt.Errorf("export: chmod %s: %w", full, err)
				}
				mt := time.Unix(e.Mtime, 0)
				if err := os.Chtimes(full, mt, mt); err != nil {
					return fmt.Errorf("export: chtimes %s: %w", full, err)
				}
				res.Files++
				res.Bytes += int64(len(data))

			case TypeSymlink:
				if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
					return fmt.Errorf("export: create symlink parent for %s: %w", rel, err)
				}
				if err := exportCheckSymlinkTarget(full, rel, overwrite); err != nil {
					return err
				}
				linkTarget, err := exportLinkTarget(absTarget, full, e.LinkTarget)
				if err != nil {
					return err
				}
				if err := os.Symlink(linkTarget, full); err != nil {
					return fmt.Errorf("export: symlink %s -> %s: %w", rel, linkTarget, err)
				}
				res.Symlinks++

			default:
				return errInternal("export: unknown entry type %q for %s", e.Type, rel)
			}
		}
		return nil
	}
	if err := exportDir(root, ""); err != nil {
		return ExportResult{}, err
	}
	return res, nil
}

func exportContainedPath(base, rel string) (string, error) {
	full := filepath.Join(base, filepath.FromSlash(rel))
	r, err := filepath.Rel(base, full)
	if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", errInvalidPath("export path escapes target directory: %s", rel)
	}
	return full, nil
}

func exportEnsureDir(full, rel string) error {
	fi, err := os.Lstat(full)
	if err == nil {
		if !fi.IsDir() {
			return errf(409, "already_exists", "export target path is not a directory: %s", rel)
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("export: stat %s: %w", full, err)
	}
	if err := os.MkdirAll(full, 0o755); err != nil {
		return fmt.Errorf("export: mkdir %s: %w", full, err)
	}
	return nil
}

func exportCheckFileTarget(full, rel string, overwrite bool) error {
	fi, err := os.Lstat(full)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("export: stat %s: %w", full, err)
	}
	if !fi.Mode().IsRegular() {
		return errf(409, "already_exists", "export target path exists and is not a regular file: %s", rel)
	}
	if !overwrite {
		return errf(409, "already_exists", "export target file already exists: %s", rel)
	}
	return nil
}

func exportCheckSymlinkTarget(full, rel string, overwrite bool) error {
	fi, err := os.Lstat(full)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("export: stat %s: %w", full, err)
	}
	if fi.IsDir() {
		return errf(409, "already_exists", "export target path is a directory: %s", rel)
	}
	if !overwrite {
		return errf(409, "already_exists", "export target path already exists: %s", rel)
	}
	if !fi.Mode().IsRegular() && fi.Mode()&os.ModeSymlink == 0 {
		return errf(409, "already_exists", "export target path has incompatible type: %s", rel)
	}
	if err := os.Remove(full); err != nil {
		return fmt.Errorf("export: remove existing %s: %w", full, err)
	}
	return nil
}

func exportLinkTarget(absTarget, full, stored string) (string, error) {
	if strings.HasPrefix(stored, "/") {
		// Absolute workspace targets restart at the workspace root (with ".."
		// clamped at root). Rewrite to a relative link that points inside the
		// exported target directory rather than the host root.
		cleaned := clampVirtualTarget(stored)
		dest := filepath.Join(absTarget, filepath.FromSlash(cleaned))
		rel, err := filepath.Rel(filepath.Dir(full), dest)
		if err != nil {
			return "", fmt.Errorf("export: compute relative symlink target for %s: %w", stored, err)
		}
		return rel, nil
	}
	return filepath.FromSlash(stored), nil
}

func clampVirtualTarget(target string) string {
	var out []string
	for _, comp := range splitPath(target) {
		switch comp {
		case "", ".":
		case "..":
			if len(out) > 0 {
				out = out[:len(out)-1]
			}
		default:
			out = append(out, comp)
		}
	}
	return joinPath(out)
}
