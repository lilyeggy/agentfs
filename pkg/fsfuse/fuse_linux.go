//go:build linux

// Package fsfuse exposes every AgentFS workspace as a top-level directory of
// one global FUSE mount. Workspace directories appear and disappear as the
// HTTP API creates/deletes them; there is no per-workspace mount/unmount.
package fsfuse

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	"agentfs/pkg/core"
)

// Server wraps the running go-fuse server.
type Server struct {
	srv        *fuse.Server
	mountpoint string
}

// Mount mounts the global AgentFS root at mountpoint with AllowOther=true and
// zero attribute/entry/negative cache timeouts so changes written through the
// HTTP API are immediately visible to every FUSE client.
func Mount(mgr *core.Manager, mountpoint string, debug bool) (*Server, error) {
	if mgr == nil {
		return nil, errors.New("fsfuse: nil manager")
	}
	if mountpoint == "" {
		return nil, errors.New("fsfuse: empty mountpoint")
	}
	if err := os.MkdirAll(mountpoint, 0o755); err != nil {
		return nil, fmt.Errorf("fsfuse: mkdir mountpoint: %w", err)
	}
	zero := time.Duration(0)
	a := &agentFS{mgr: mgr, mountedAt: time.Now().Unix()}
	root := &agentNode{a: a}
	opts := &fs.Options{
		MountOptions: fuse.MountOptions{
			AllowOther:    true,
			FsName:        "agentfs",
			Name:          "agentfs",
			Debug:         debug,
			DisableXAttrs: true,
		},
		EntryTimeout:    &zero,
		AttrTimeout:     &zero,
		NegativeTimeout: &zero,
	}
	srv, err := fs.Mount(mountpoint, root, opts)
	if err != nil {
		return nil, fmt.Errorf("fsfuse: mount %s: %w", mountpoint, err)
	}
	return &Server{srv: srv, mountpoint: mountpoint}, nil
}

// Unmount unmounts the FUSE filesystem.
func (s *Server) Unmount() error {
	if s == nil || s.srv == nil {
		return nil
	}
	return s.srv.Unmount()
}

// Wait blocks until the FUSE server exits.
func (s *Server) Wait() {
	if s != nil && s.srv != nil {
		s.srv.Wait()
	}
}

// Mountpoint returns the directory this server is mounted on.
func (s *Server) Mountpoint() string {
	if s == nil {
		return ""
	}
	return s.mountpoint
}

type agentFS struct {
	mgr       *core.Manager
	mountedAt int64
}

type agentNode struct {
	fs.Inode
	a *agentFS
}

// Compile-time interface checks.
var (
	_ fs.NodeLookuper  = (*agentNode)(nil)
	_ fs.NodeReaddirer = (*agentNode)(nil)
	_ fs.NodeGetattrer = (*agentNode)(nil)
	_ fs.NodeSetattrer = (*agentNode)(nil)
	_ fs.NodeOpener    = (*agentNode)(nil)
	_ fs.NodeCreater   = (*agentNode)(nil)
	_ fs.NodeMkdirer   = (*agentNode)(nil)
	_ fs.NodeUnlinker  = (*agentNode)(nil)
	_ fs.NodeRmdirer   = (*agentNode)(nil)
	_ fs.NodeRenamer   = (*agentNode)(nil)
	_ fs.NodeSymlinker = (*agentNode)(nil)
	_ fs.NodeReadlinker = (*agentNode)(nil)
)

func stableIno(path string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(path))
	v := h.Sum64()
	if v < 2 {
		v += 2
	}
	return v
}

func typeBits(t string) uint32 {
	switch t {
	case core.TypeDir:
		return syscall.S_IFDIR
	case core.TypeSymlink:
		return syscall.S_IFLNK
	default:
		return syscall.S_IFREG
	}
}

func fillAttr(a *fuse.Attr, info core.EntryInfo) {
	a.Mode = typeBits(info.Type) | (info.ModeBits & 0o777)
	a.Size = uint64(info.Size)
	a.Mtime = uint64(info.Mtime)
	a.Atime = uint64(info.Mtime)
	a.Ctime = uint64(info.Mtime)
	a.Nlink = 1
	if info.Type == core.TypeDir {
		a.Nlink = 2
	}
	a.Blocks = (uint64(info.Size) + 511) / 512
	a.Blksize = 4096
	a.Uid = 0
	a.Gid = 0
}

func errnoOf(err error) syscall.Errno {
	if err == nil {
		return 0
	}
	var ce *core.Error
	if errors.As(err, &ce) {
		switch ce.Code {
		case "workspace_not_found", "workspace_exists", "invalid_workspace_id":
			return syscall.ENOENT
		case "not_found":
			return syscall.ENOENT
		case "is_dir":
			return syscall.EISDIR
		case "not_a_dir":
			return syscall.ENOTDIR
		case "readonly_prefix":
			return syscall.EROFS
		case "already_exists":
			return syscall.EEXIST
		case "dir_not_empty":
			return syscall.ENOTEMPTY
		case "precondition_failed":
			return syscall.EEXIST
		case "not_symlink":
			return syscall.EINVAL
		case "invalid_path":
			if strings.Contains(ce.Message, "symbolic links") {
				return syscall.ELOOP
			}
			return syscall.EINVAL
		case "too_large":
			return syscall.EFBIG
		case "bad_request":
			return syscall.EINVAL
		default:
			return syscall.EIO
		}
	}
	return syscall.EIO
}

func (n *agentNode) rel() string {
	return n.Path(n.Root())
}

// splitPath splits a node path "w1/a/b" into workspace id and relative path.
// The mount root (""), orphaned inodes and paths without a workspace id are
// rejected.
func splitPath(p string) (wsID, rel string, ok bool) {
	if p == "" || strings.HasPrefix(p, ".go-fuse.") {
		return "", "", false
	}
	if i := strings.IndexByte(p, '/'); i >= 0 {
		wsID, rel = p[:i], p[i+1:]
	} else {
		wsID = p
	}
	if !core.ValidWorkspaceID(wsID) {
		return "", "", false
	}
	return wsID, rel, true
}

func (a *agentFS) rootInfo() core.EntryInfo {
	return core.EntryInfo{
		Type:     core.TypeDir,
		Mode:     "0755",
		ModeBits: 0o755,
		Mtime:    a.mountedAt,
	}
}

func (n *agentNode) statSelf() (core.EntryInfo, syscall.Errno) {
	p := n.rel()
	if p == "" {
		return n.a.rootInfo(), 0
	}
	wsID, rel, ok := splitPath(p)
	if !ok {
		return core.EntryInfo{}, syscall.ENOENT
	}
	info, err := n.a.mgr.Stat(wsID, rel, false)
	if err != nil {
		return core.EntryInfo{}, errnoOf(err)
	}
	return info, 0
}

func (n *agentNode) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, '/') || strings.ContainsRune(name, 0) {
		return nil, syscall.ENOENT
	}
	p := n.rel()
	if p == "" {
		// Top-level directories are workspace ids.
		info, err := n.a.mgr.GetWorkspace(name)
		if err != nil {
			return nil, errnoOf(err)
		}
		ent := core.EntryInfo{
			Path:     "",
			Name:     name,
			Type:     core.TypeDir,
			Mode:     "0755",
			ModeBits: 0o755,
			Mtime:    int64(info.CreatedAt),
		}
		fillAttr(&out.Attr, ent)
		child := &agentNode{a: n.a}
		return n.NewInode(ctx, child, fs.StableAttr{Mode: syscall.S_IFDIR, Ino: stableIno(name)}), 0
	}
	wsID, rel, ok := splitPath(p)
	if !ok {
		return nil, syscall.ENOENT
	}
	childRel := name
	if rel != "" {
		childRel = rel + "/" + name
	}
	info, err := n.a.mgr.Stat(wsID, childRel, false)
	if err != nil {
		return nil, errnoOf(err)
	}
	fillAttr(&out.Attr, info)
	childPath := p + "/" + name
	child := &agentNode{a: n.a}
	return n.NewInode(ctx, child, fs.StableAttr{Mode: typeBits(info.Type), Ino: stableIno(childPath)}), 0
}

func (n *agentNode) Readdir(ctx context.Context) (fs.DirStream, syscall.Errno) {
	p := n.rel()
	entries := make([]fuse.DirEntry, 0)
	if p == "" {
		for _, ws := range n.a.mgr.ListWorkspaces() {
			entries = append(entries, fuse.DirEntry{
				Name: ws.ID,
				Mode: syscall.S_IFDIR,
				Ino:  stableIno(ws.ID),
			})
		}
		return fs.NewListDirStream(entries), 0
	}
	wsID, rel, ok := splitPath(p)
	if !ok {
		return nil, syscall.ENOENT
	}
	list, err := n.a.mgr.List(wsID, rel)
	if err != nil {
		return nil, errnoOf(err)
	}
	for _, e := range list {
		entries = append(entries, fuse.DirEntry{
			Name: e.Name,
			Mode: typeBits(e.Type),
			Ino:  stableIno(p + "/" + e.Name),
		})
	}
	return fs.NewListDirStream(entries), 0
}

func (n *agentNode) Getattr(ctx context.Context, f fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	info, errno := n.statSelf()
	if errno != 0 {
		return errno
	}
	fillAttr(&out.Attr, info)
	if h, ok := f.(*fileHandle); ok && h != nil {
		if sz, ok := h.dirtySize(); ok {
			out.Attr.Size = uint64(sz)
		}
	}
	return 0
}

func (n *agentNode) Setattr(ctx context.Context, f fs.FileHandle, in *fuse.SetAttrIn, out *fuse.AttrOut) syscall.Errno {
	p := n.rel()
	if p == "" {
		return syscall.EPERM
	}
	wsID, rel, ok := splitPath(p)
	if !ok || rel == "" {
		return syscall.EPERM
	}
	opts := core.SetAttrOptions{}
	if mode, ok := in.GetMode(); ok {
		m := mode & 0o777
		opts.Mode = &m
	}
	if size, ok := in.GetSize(); ok {
		if size > math.MaxInt64 {
			return syscall.EFBIG
		}
		if h, ok := f.(*fileHandle); ok && h != nil && h.writable && !h.appendMode {
			if err := n.a.mgr.CheckWriteAccess(wsID, rel); err != nil {
				return errnoOf(err)
			}
			if e := h.truncate(int64(size)); e != 0 {
				return e
			}
		} else {
			s := int64(size)
			opts.Size = &s
		}
	}
	if mt, ok := in.GetMTime(); ok {
		sec := mt.Unix()
		opts.Mtime = &sec
	}
	if opts.Mode != nil || opts.Size != nil || opts.Mtime != nil {
		if err := n.a.mgr.SetAttr(wsID, rel, opts); err != nil {
			return errnoOf(err)
		}
	}
	info, err := n.a.mgr.Stat(wsID, rel, false)
	if err != nil {
		return errnoOf(err)
	}
	fillAttr(&out.Attr, info)
	if h, ok := f.(*fileHandle); ok && h != nil {
		if sz, ok := h.dirtySize(); ok {
			out.Attr.Size = uint64(sz)
		}
	}
	return 0
}

func isWritableFlags(flags uint32) bool {
	access := flags & syscall.O_ACCMODE
	return access == syscall.O_WRONLY || access == syscall.O_RDWR
}

// newWritableHandle loads the current content into the handle buffer. O_TRUNC
// truncates immediately (visible cross-face) and O_APPEND accumulates data to
// be atomically appended on Flush.
func (a *agentFS) newWritableHandle(wsID, rel string, flags uint32, node *agentNode) (*fileHandle, syscall.Errno) {
	if err := a.mgr.CheckWriteAccess(wsID, rel); err != nil {
		return nil, errnoOf(err)
	}
	data, _, err := a.mgr.Read(wsID, rel)
	if err != nil {
		return nil, errnoOf(err)
	}
	h := &fileHandle{
		a:          a,
		node:       node,
		writable:   true,
		appendMode: flags&syscall.O_APPEND != 0,
	}
	if flags&syscall.O_TRUNC != 0 {
		if err := a.mgr.Truncate(wsID, rel, 0); err != nil {
			return nil, errnoOf(err)
		}
		data = nil
	}
	if !h.appendMode {
		h.buf = make([]byte, len(data))
		copy(h.buf, data)
	}
	return h, 0
}

func (n *agentNode) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	p := n.rel()
	if p == "" {
		return nil, 0, syscall.EISDIR
	}
	wsID, rel, ok := splitPath(p)
	if !ok || rel == "" {
		return nil, 0, syscall.EISDIR
	}
	if isWritableFlags(flags) {
		h, errno := n.a.newWritableHandle(wsID, rel, flags, n)
		if errno != 0 {
			return nil, 0, errno
		}
		return h, fuse.FOPEN_DIRECT_IO, 0
	}
	// Read-only open: verify the path is a regular file now.
	if _, _, err := n.a.mgr.Read(wsID, rel); err != nil {
		return nil, 0, errnoOf(err)
	}
	h := &fileHandle{a: n.a, node: n}
	return h, fuse.FOPEN_DIRECT_IO, 0
}

func (n *agentNode) Create(ctx context.Context, name string, flags uint32, mode uint32, out *fuse.EntryOut) (*fs.Inode, fs.FileHandle, uint32, syscall.Errno) {
	parentPath := n.rel()
	if parentPath == "" {
		return nil, nil, 0, syscall.EPERM
	}
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, '/') || strings.ContainsRune(name, 0) {
		return nil, nil, 0, syscall.EINVAL
	}
	wsID, parentRel, ok := splitPath(parentPath)
	if !ok {
		return nil, nil, 0, syscall.ENOENT
	}
	childRel := name
	if parentRel != "" {
		childRel = parentRel + "/" + name
	}
	if err := n.a.mgr.CheckWriteAccess(wsID, childRel); err != nil {
		return nil, nil, 0, errnoOf(err)
	}
	childPath := parentPath + "/" + name

	// Existing target: O_EXCL -> EEXIST, otherwise open it (and maybe truncate).
	if _, err := n.a.mgr.Stat(wsID, childRel, false); err == nil {
		if flags&syscall.O_EXCL != 0 {
			return nil, nil, 0, syscall.EEXIST
		}
		child := &agentNode{a: n.a}
		inode := n.NewInode(ctx, child, fs.StableAttr{Mode: syscall.S_IFREG, Ino: stableIno(childPath)})
		info, serr := n.a.mgr.Stat(wsID, childRel, false)
		if serr != nil {
			return nil, nil, 0, errnoOf(serr)
		}
		fillAttr(&out.Attr, info)
		if !isWritableFlags(flags) {
			return inode, &fileHandle{a: n.a, node: child}, fuse.FOPEN_DIRECT_IO, 0
		}
		h, e := n.a.newWritableHandle(wsID, childRel, flags, child)
		if e != 0 {
			return nil, nil, 0, e
		}
		return inode, h, fuse.FOPEN_DIRECT_IO, 0
	}

	perm := mode & 0o777
	if mode == 0 {
		perm = 0o644
	}
	if _, err := n.a.mgr.Write(wsID, childRel, []byte{}, core.WriteOptions{Mode: &perm, IfNoneMatch: "*"}); err != nil {
		return nil, nil, 0, errnoOf(err)
	}
	info, err := n.a.mgr.Stat(wsID, childRel, false)
	if err != nil {
		return nil, nil, 0, errnoOf(err)
	}
	child := &agentNode{a: n.a}
	inode := n.NewInode(ctx, child, fs.StableAttr{Mode: syscall.S_IFREG, Ino: stableIno(childPath)})
	fillAttr(&out.Attr, info)
	if !isWritableFlags(flags) {
		return inode, &fileHandle{a: n.a, node: child}, fuse.FOPEN_DIRECT_IO, 0
	}
	h := &fileHandle{
		a:          n.a,
		node:       child,
		writable:   true,
		appendMode: flags&syscall.O_APPEND != 0,
	}
	return inode, h, fuse.FOPEN_DIRECT_IO, 0
}

func (n *agentNode) Mkdir(ctx context.Context, name string, mode uint32, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	parentPath := n.rel()
	if parentPath == "" {
		return nil, syscall.EPERM
	}
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, '/') || strings.ContainsRune(name, 0) {
		return nil, syscall.EINVAL
	}
	wsID, parentRel, ok := splitPath(parentPath)
	if !ok {
		return nil, syscall.ENOENT
	}
	childRel := name
	if parentRel != "" {
		childRel = parentRel + "/" + name
	}
	if err := n.a.mgr.Mkdir(wsID, childRel, mode&0o777); err != nil {
		return nil, errnoOf(err)
	}
	info, err := n.a.mgr.Stat(wsID, childRel, false)
	if err != nil {
		return nil, errnoOf(err)
	}
	childPath := parentPath + "/" + name
	child := &agentNode{a: n.a}
	inode := n.NewInode(ctx, child, fs.StableAttr{Mode: syscall.S_IFDIR, Ino: stableIno(childPath)})
	fillAttr(&out.Attr, info)
	return inode, 0
}

func (n *agentNode) removeChild(name string, wantDir bool) syscall.Errno {
	parentPath := n.rel()
	if parentPath == "" {
		return syscall.EPERM
	}
	wsID, parentRel, ok := splitPath(parentPath)
	if !ok {
		return syscall.ENOENT
	}
	childRel := name
	if parentRel != "" {
		childRel = parentRel + "/" + name
	}
	info, err := n.a.mgr.Stat(wsID, childRel, false)
	if err != nil {
		return errnoOf(err)
	}
	if wantDir && info.Type != core.TypeDir {
		return syscall.ENOTDIR
	}
	if !wantDir && info.Type == core.TypeDir {
		return syscall.EISDIR
	}
	if err := n.a.mgr.Delete(wsID, childRel, false); err != nil {
		return errnoOf(err)
	}
	return 0
}

func (n *agentNode) Unlink(ctx context.Context, name string) syscall.Errno {
	return n.removeChild(name, false)
}

func (n *agentNode) Rmdir(ctx context.Context, name string) syscall.Errno {
	return n.removeChild(name, true)
}

func (n *agentNode) Rename(ctx context.Context, name string, newParent fs.InodeEmbedder, newName string, flags uint32) syscall.Errno {
	if flags != 0 {
		return syscall.EINVAL
	}
	np, ok := newParent.(*agentNode)
	if !ok {
		return syscall.EXDEV
	}
	p1 := n.rel()
	p2 := np.rel()
	if p1 == "" || p2 == "" {
		return syscall.EXDEV
	}
	ws1, rel1, ok1 := splitPath(p1)
	ws2, rel2, ok2 := splitPath(p2)
	if !ok1 || !ok2 || ws1 != ws2 {
		return syscall.EXDEV
	}
	from := name
	if rel1 != "" {
		from = rel1 + "/" + name
	}
	to := newName
	if rel2 != "" {
		to = rel2 + "/" + newName
	}
	if err := n.a.mgr.Move(ws1, from, to, true); err != nil {
		return errnoOf(err)
	}
	return 0
}

func (n *agentNode) Symlink(ctx context.Context, target, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	parentPath := n.rel()
	if parentPath == "" {
		return nil, syscall.EPERM
	}
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, '/') || strings.ContainsRune(name, 0) {
		return nil, syscall.EINVAL
	}
	wsID, parentRel, ok := splitPath(parentPath)
	if !ok {
		return nil, syscall.ENOENT
	}
	childRel := name
	if parentRel != "" {
		childRel = parentRel + "/" + name
	}
	if err := n.a.mgr.Symlink(wsID, target, childRel); err != nil {
		return nil, errnoOf(err)
	}
	info, err := n.a.mgr.Stat(wsID, childRel, false)
	if err != nil {
		return nil, errnoOf(err)
	}
	childPath := parentPath + "/" + name
	child := &agentNode{a: n.a}
	inode := n.NewInode(ctx, child, fs.StableAttr{Mode: syscall.S_IFLNK, Ino: stableIno(childPath)})
	fillAttr(&out.Attr, info)
	return inode, 0
}

func (n *agentNode) Readlink(ctx context.Context) ([]byte, syscall.Errno) {
	p := n.rel()
	wsID, rel, ok := splitPath(p)
	if !ok || rel == "" {
		return nil, syscall.EINVAL
	}
	// Return a workspace-contained relative target rather than the verbatim
	// stored target: the kernel resolves symlinks itself, so an absolute or
	// ".."-escaping target would otherwise leave the workspace. The rewritten
	// target still points at the same virtual-tree entry.
	target, err := n.a.mgr.ContainedLinkTarget(wsID, rel)
	if err != nil {
		return nil, errnoOf(err)
	}
	return []byte(target), 0
}

const maxFuseFileSize = 256 << 20

type fileHandle struct {
	a    *agentFS
	node *agentNode

	mu         sync.Mutex
	writable   bool
	appendMode bool
	buf        []byte
	dirty      bool
}

var (
	_ fs.FileReader  = (*fileHandle)(nil)
	_ fs.FileWriter  = (*fileHandle)(nil)
	_ fs.FileFlusher = (*fileHandle)(nil)
	_ fs.FileFsyncer = (*fileHandle)(nil)
	_ fs.FileReleaser = (*fileHandle)(nil)
)

func (h *fileHandle) path() (wsID, rel string, errno syscall.Errno) {
	if h.node == nil {
		return "", "", syscall.EIO
	}
	p := h.node.rel()
	if p == "" {
		return "", "", syscall.EISDIR
	}
	wsID, rel, ok := splitPath(p)
	if !ok || rel == "" {
		return "", "", syscall.ENOENT
	}
	return wsID, rel, 0
}

func (h *fileHandle) dirtySize() (int64, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.writable && !h.appendMode && h.dirty {
		return int64(len(h.buf)), true
	}
	return 0, false
}

func (h *fileHandle) Read(ctx context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	if off < 0 {
		return nil, syscall.EINVAL
	}
	h.mu.Lock()
	if h.writable && !h.appendMode && h.dirty {
		if off >= int64(len(h.buf)) {
			h.mu.Unlock()
			return fuse.ReadResultData(nil), 0
		}
		n := copy(dest, h.buf[off:])
		h.mu.Unlock()
		return fuse.ReadResultData(dest[:n]), 0
	}
	h.mu.Unlock()

	wsID, rel, e := h.path()
	if e != 0 {
		return nil, e
	}
	data, _, err := h.a.mgr.Read(wsID, rel)
	if err != nil {
		return nil, errnoOf(err)
	}
	if off >= int64(len(data)) {
		return fuse.ReadResultData(nil), 0
	}
	n := copy(dest, data[off:])
	return fuse.ReadResultData(dest[:n]), 0
}

func (h *fileHandle) Write(ctx context.Context, data []byte, off int64) (uint32, syscall.Errno) {
	if !h.writable {
		return 0, syscall.EBADF
	}
	if off < 0 {
		return 0, syscall.EINVAL
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.appendMode {
		if int64(len(h.buf))+int64(len(data)) > maxFuseFileSize {
			return 0, syscall.EFBIG
		}
		h.buf = append(h.buf, data...)
		h.dirty = true
		return uint32(len(data)), 0
	}
	end := off + int64(len(data))
	if end < 0 || end > maxFuseFileSize {
		return 0, syscall.EFBIG
	}
	if end > int64(len(h.buf)) {
		grow := make([]byte, end)
		copy(grow, h.buf)
		h.buf = grow
	}
	copy(h.buf[off:end], data)
	h.dirty = true
	return uint32(len(data)), 0
}

func (h *fileHandle) truncate(size int64) syscall.Errno {
	if size < 0 {
		return syscall.EINVAL
	}
	if size > maxFuseFileSize {
		return syscall.EFBIG
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if int64(len(h.buf)) > size {
		h.buf = h.buf[:size]
	} else if int64(len(h.buf)) < size {
		grow := make([]byte, size)
		copy(grow, h.buf)
		h.buf = grow
	}
	h.dirty = true
	return 0
}

// flushLocked commits the buffered content to SQLite (via core.Write/Append)
// before returning, so HTTP clients immediately observe the new content,
// ETag and generation. Caller holds h.mu.
func (h *fileHandle) flushLocked() syscall.Errno {
	if !h.dirty {
		return 0
	}
	wsID, rel, e := h.path()
	if e != 0 {
		return e
	}
	if h.appendMode {
		if _, err := h.a.mgr.Append(wsID, rel, h.buf, nil); err != nil {
			return errnoOf(err)
		}
		h.buf = nil
		h.dirty = false
		return 0
	}
	if _, err := h.a.mgr.Write(wsID, rel, h.buf, core.WriteOptions{}); err != nil {
		return errnoOf(err)
	}
	h.dirty = false
	return 0
}

func (h *fileHandle) Flush(ctx context.Context) syscall.Errno {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.flushLocked()
}

func (h *fileHandle) Fsync(ctx context.Context, flags uint32) syscall.Errno {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.flushLocked()
}

func (h *fileHandle) Release(ctx context.Context) syscall.Errno {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.flushLocked()
}
