//go:build linux

// Package fsfuse exposes every AgentFS workspace as a top-level directory of
// one global FUSE mount, and optionally every branch of every workspace via a
// second independent mount. Workspace and branch directories appear and
// disappear as the HTTP API creates/deletes them; there is no per-workspace or
// per-branch mount/unmount.
package fsfuse

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"net/url"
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
// HTTP API are immediately visible to every FUSE client. Each workspace's main
// branch is exposed as <mountpoint>/<wsID>.
func Mount(mgr *core.Manager, mountpoint string, debug bool) (*Server, error) {
	return mount(mgr, mountpoint, debug, false)
}

// MountBranch mounts an independent view of every branch of every workspace at
// <mountpoint>/<wsID>/<url.PathEscape(branch)>. It shares the same options and
// live core.Branch views as Mount, but uses a distinct FsName/Name so the two
// mounts can be told apart in /proc/mounts.
func MountBranch(mgr *core.Manager, mountpoint string, debug bool) (*Server, error) {
	return mount(mgr, mountpoint, debug, true)
}

func mount(mgr *core.Manager, mountpoint string, debug, branches bool) (*Server, error) {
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
	name := "agentfs"
	if branches {
		name = "agentfs-branches"
	}
	a := &agentFS{mgr: mgr, mountedAt: time.Now().Unix(), branches: branches}
	root := &agentNode{a: a}
	opts := &fs.Options{
		MountOptions: fuse.MountOptions{
			AllowOther:    true,
			FsName:        name,
			Name:          name,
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
	branches  bool

	// handlesMu guards handles, the registry of live writable non-append file
	// handles keyed by resolved file identity. It is only ever held to
	// snapshot/update the map, never while calling into a handle or core.
	handlesMu sync.Mutex
	handles   map[string]map[*fileHandle]struct{}
}

type agentNode struct {
	fs.Inode
	a *agentFS
}

// Compile-time interface checks.
var (
	_ fs.NodeLookuper   = (*agentNode)(nil)
	_ fs.NodeReaddirer  = (*agentNode)(nil)
	_ fs.NodeGetattrer  = (*agentNode)(nil)
	_ fs.NodeSetattrer  = (*agentNode)(nil)
	_ fs.NodeOpener     = (*agentNode)(nil)
	_ fs.NodeCreater    = (*agentNode)(nil)
	_ fs.NodeMkdirer    = (*agentNode)(nil)
	_ fs.NodeUnlinker   = (*agentNode)(nil)
	_ fs.NodeRmdirer    = (*agentNode)(nil)
	_ fs.NodeRenamer    = (*agentNode)(nil)
	_ fs.NodeSymlinker  = (*agentNode)(nil)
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
		case "branch_not_found", "not_found":
			return syscall.ENOENT
		case "invalid_branch_name":
			return syscall.EINVAL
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

type nodeKind int

const (
	kindMountRoot  nodeKind = iota // ""
	kindBranchList                 // <wsID> in branch mode: virtual branch directory
	kindTree                       // a live core.Branch tree view
)

type resolvedPath struct {
	kind       nodeKind
	wsID       string
	branchName string
	rel        string // relative to the branch root when kind == kindTree
}

// resolveNodePath parses a node path into a virtual container or a branch tree
// view. In main mode <wsID>/... maps to the main branch; in branch mode
// <wsID>/<url.PathEscape(branch)>/... maps to the named branch. Orphaned inodes
// and paths without a valid workspace/branch component are rejected.
func (a *agentFS) resolveNodePath(p string) (resolvedPath, bool) {
	if p == "" {
		return resolvedPath{kind: kindMountRoot}, true
	}
	if strings.HasPrefix(p, ".go-fuse.") {
		return resolvedPath{}, false
	}
	var wsID, rest string
	if i := strings.IndexByte(p, '/'); i >= 0 {
		wsID, rest = p[:i], p[i+1:]
	} else {
		wsID = p
	}
	if !core.ValidWorkspaceID(wsID) {
		return resolvedPath{}, false
	}
	if !a.branches {
		return resolvedPath{kind: kindTree, wsID: wsID, branchName: core.BranchMain, rel: rest}, true
	}
	if rest == "" {
		return resolvedPath{kind: kindBranchList, wsID: wsID}, true
	}
	var escapedBranch, rel string
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		escapedBranch, rel = rest[:i], rest[i+1:]
	} else {
		escapedBranch = rest
	}
	branchName, err := url.PathUnescape(escapedBranch)
	if err != nil || !core.ValidBranchName(branchName) {
		return resolvedPath{}, false
	}
	return resolvedPath{kind: kindTree, wsID: wsID, branchName: branchName, rel: rel}, true
}

// dirPath returns the canonical path used for stable inode numbers. Branch mode
// encodes branch names with url.PathEscape so every component is a single FUSE
// name; main mode keeps the original <wsID>/<rel> paths.
func (a *agentFS) dirPath(rp resolvedPath) string {
	switch rp.kind {
	case kindMountRoot:
		return ""
	case kindBranchList:
		return rp.wsID
	default:
		base := rp.wsID
		if a.branches {
			base += "/" + url.PathEscape(rp.branchName)
		}
		if rp.rel == "" {
			return base
		}
		return base + "/" + rp.rel
	}
}

func (a *agentFS) childPath(rp resolvedPath, name string) string {
	dir := a.dirPath(rp)
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

func (a *agentFS) treeBranch(rp resolvedPath) (*core.Branch, syscall.Errno) {
	br, err := a.mgr.Branch(rp.wsID, rp.branchName)
	if err != nil {
		return nil, errnoOf(err)
	}
	return br, 0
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
	rp, ok := n.a.resolveNodePath(n.rel())
	if !ok {
		return core.EntryInfo{}, syscall.ENOENT
	}
	switch rp.kind {
	case kindMountRoot:
		return n.a.rootInfo(), 0
	case kindBranchList:
		if _, err := n.a.mgr.GetWorkspace(rp.wsID); err != nil {
			return core.EntryInfo{}, errnoOf(err)
		}
		return n.a.rootInfo(), 0
	}
	br, e := n.a.treeBranch(rp)
	if e != 0 {
		return core.EntryInfo{}, e
	}
	info, err := br.Stat(rp.rel, false)
	if err != nil {
		return core.EntryInfo{}, errnoOf(err)
	}
	return info, 0
}

func (n *agentNode) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, '/') || strings.ContainsRune(name, 0) {
		return nil, syscall.ENOENT
	}
	rp, ok := n.a.resolveNodePath(n.rel())
	if !ok {
		return nil, syscall.ENOENT
	}
	switch rp.kind {
	case kindMountRoot:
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
	case kindBranchList:
		// Branch directory names are url.PathEscape-encoded branch names.
		branchName, err := url.PathUnescape(name)
		if err != nil || !core.ValidBranchName(branchName) {
			return nil, syscall.ENOENT
		}
		if _, err := n.a.mgr.Branch(rp.wsID, branchName); err != nil {
			return nil, syscall.ENOENT
		}
		fillAttr(&out.Attr, n.a.rootInfo())
		child := &agentNode{a: n.a}
		childPath := n.a.dirPath(rp) + "/" + url.PathEscape(branchName)
		return n.NewInode(ctx, child, fs.StableAttr{Mode: syscall.S_IFDIR, Ino: stableIno(childPath)}), 0
	}
	br, e := n.a.treeBranch(rp)
	if e != 0 {
		return nil, e
	}
	childRel := name
	if rp.rel != "" {
		childRel = rp.rel + "/" + name
	}
	info, err := br.Stat(childRel, false)
	if err != nil {
		return nil, errnoOf(err)
	}
	fillAttr(&out.Attr, info)
	childPath := n.a.childPath(rp, name)
	child := &agentNode{a: n.a}
	return n.NewInode(ctx, child, fs.StableAttr{Mode: typeBits(info.Type), Ino: stableIno(childPath)}), 0
}

func (n *agentNode) Readdir(ctx context.Context) (fs.DirStream, syscall.Errno) {
	rp, ok := n.a.resolveNodePath(n.rel())
	if !ok {
		return nil, syscall.ENOENT
	}
	entries := make([]fuse.DirEntry, 0)
	switch rp.kind {
	case kindMountRoot:
		for _, ws := range n.a.mgr.ListWorkspaces() {
			entries = append(entries, fuse.DirEntry{
				Name: ws.ID,
				Mode: syscall.S_IFDIR,
				Ino:  stableIno(ws.ID),
			})
		}
		return fs.NewListDirStream(entries), 0
	case kindBranchList:
		list, err := n.a.mgr.ListBranches(rp.wsID)
		if err != nil {
			return nil, errnoOf(err)
		}
		for _, b := range list {
			escaped := url.PathEscape(b.Name)
			entries = append(entries, fuse.DirEntry{
				Name: escaped,
				Mode: syscall.S_IFDIR,
				Ino:  stableIno(n.a.dirPath(rp) + "/" + escaped),
			})
		}
		return fs.NewListDirStream(entries), 0
	}
	br, e := n.a.treeBranch(rp)
	if e != 0 {
		return nil, e
	}
	list, err := br.List(rp.rel)
	if err != nil {
		return nil, errnoOf(err)
	}
	dirPath := n.a.dirPath(rp)
	for _, ent := range list {
		entries = append(entries, fuse.DirEntry{
			Name: ent.Name,
			Mode: typeBits(ent.Type),
			Ino:  stableIno(dirPath + "/" + ent.Name),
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
	rp, ok := n.a.resolveNodePath(n.rel())
	if !ok || rp.kind != kindTree || rp.rel == "" {
		return syscall.EPERM
	}
	br, e := n.a.treeBranch(rp)
	if e != 0 {
		return e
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
		if err := br.CheckWriteAccess(rp.rel); err != nil {
			return errnoOf(err)
		}
		sz := int64(size)
		key := handleKey(rp.wsID, rp.branchName, rp.rel)
		if sz > maxFuseFileSize && n.a.hasWritableHandle(key, f) {
			return syscall.EFBIG
		}
		// Truncate the store immediately so cross-face readers (HTTP,
		// Branch.Read) observe the new size without waiting for handle close.
		if err := br.Truncate(rp.rel, sz); err != nil {
			return errnoOf(err)
		}
		// Drop the stale tail from every live writable handle buffer for this
		// file so a later Write/Flush cannot restore pre-truncate bytes.
		if e := n.a.truncateHandles(key, f, sz); e != 0 {
			return e
		}
	}
	if mt, ok := in.GetMTime(); ok {
		sec := mt.Unix()
		opts.Mtime = &sec
	}
	if opts.Mode != nil || opts.Mtime != nil {
		if err := br.SetAttr(rp.rel, opts); err != nil {
			return errnoOf(err)
		}
	}
	info, err := br.Stat(rp.rel, false)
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

// makeWritableHandle constructs a writable handle, loads data into its buffer
// (append handles only buffer newly appended data) and registers every
// non-append handle so a later Setattr(size) can truncate its buffer.
func (a *agentFS) makeWritableHandle(node *agentNode, wsID, branchName, rel string, flags uint32, data []byte) *fileHandle {
	h := &fileHandle{
		a:          a,
		node:       node,
		writable:   true,
		appendMode: flags&syscall.O_APPEND != 0,
		regKey:     handleKey(wsID, branchName, rel),
	}
	if !h.appendMode {
		h.buf = make([]byte, len(data))
		copy(h.buf, data)
	}
	a.registerWritableHandle(h)
	return h
}

// newWritableHandle loads the current content into the handle buffer. O_TRUNC
// truncates immediately (visible cross-face) and O_APPEND accumulates data to
// be atomically appended on Flush.
func (a *agentFS) newWritableHandle(br *core.Branch, wsID, branchName, rel string, flags uint32, node *agentNode) (*fileHandle, syscall.Errno) {
	if err := br.CheckWriteAccess(rel); err != nil {
		return nil, errnoOf(err)
	}
	data, _, err := br.Read(rel)
	if err != nil {
		return nil, errnoOf(err)
	}
	appendMode := flags&syscall.O_APPEND != 0
	if flags&syscall.O_TRUNC != 0 {
		if err := br.Truncate(rel, 0); err != nil {
			return nil, errnoOf(err)
		}
		data = nil
		if !appendMode {
			// Other live writable handles must not flush pre-truncate bytes.
			if e := a.truncateHandles(handleKey(wsID, branchName, rel), nil, 0); e != 0 {
				return nil, e
			}
		}
	}
	return a.makeWritableHandle(node, wsID, branchName, rel, flags, data), 0
}

func (n *agentNode) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	rp, ok := n.a.resolveNodePath(n.rel())
	if !ok || rp.kind != kindTree || rp.rel == "" {
		return nil, 0, syscall.EISDIR
	}
	br, e := n.a.treeBranch(rp)
	if e != 0 {
		return nil, 0, e
	}
	if isWritableFlags(flags) {
		h, errno := n.a.newWritableHandle(br, rp.wsID, rp.branchName, rp.rel, flags, n)
		if errno != 0 {
			return nil, 0, errno
		}
		return h, fuse.FOPEN_DIRECT_IO, 0
	}
	// Read-only open: verify the path is a regular file now.
	if _, _, err := br.Read(rp.rel); err != nil {
		return nil, 0, errnoOf(err)
	}
	h := &fileHandle{a: n.a, node: n}
	return h, fuse.FOPEN_DIRECT_IO, 0
}

func (n *agentNode) Create(ctx context.Context, name string, flags uint32, mode uint32, out *fuse.EntryOut) (*fs.Inode, fs.FileHandle, uint32, syscall.Errno) {
	rp, ok := n.a.resolveNodePath(n.rel())
	if !ok || rp.kind != kindTree {
		return nil, nil, 0, syscall.EPERM
	}
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, '/') || strings.ContainsRune(name, 0) {
		return nil, nil, 0, syscall.EINVAL
	}
	br, e := n.a.treeBranch(rp)
	if e != 0 {
		return nil, nil, 0, e
	}
	childRel := name
	if rp.rel != "" {
		childRel = rp.rel + "/" + name
	}
	if err := br.CheckWriteAccess(childRel); err != nil {
		return nil, nil, 0, errnoOf(err)
	}
	childPath := n.a.childPath(rp, name)

	// Existing target: O_EXCL -> EEXIST, otherwise open it (and maybe truncate).
	if _, err := br.Stat(childRel, false); err == nil {
		if flags&syscall.O_EXCL != 0 {
			return nil, nil, 0, syscall.EEXIST
		}
		child := &agentNode{a: n.a}
		inode := n.NewInode(ctx, child, fs.StableAttr{Mode: syscall.S_IFREG, Ino: stableIno(childPath)})
		info, serr := br.Stat(childRel, false)
		if serr != nil {
			return nil, nil, 0, errnoOf(serr)
		}
		fillAttr(&out.Attr, info)
		if !isWritableFlags(flags) {
			return inode, &fileHandle{a: n.a, node: child}, fuse.FOPEN_DIRECT_IO, 0
		}
		h, e := n.a.newWritableHandle(br, rp.wsID, rp.branchName, childRel, flags, child)
		if e != 0 {
			return nil, nil, 0, e
		}
		return inode, h, fuse.FOPEN_DIRECT_IO, 0
	}

	perm := mode & 0o777
	if mode == 0 {
		perm = 0o644
	}
	if _, err := br.Write(childRel, []byte{}, core.WriteOptions{Mode: &perm, IfNoneMatch: "*"}); err != nil {
		return nil, nil, 0, errnoOf(err)
	}
	info, err := br.Stat(childRel, false)
	if err != nil {
		return nil, nil, 0, errnoOf(err)
	}
	child := &agentNode{a: n.a}
	inode := n.NewInode(ctx, child, fs.StableAttr{Mode: syscall.S_IFREG, Ino: stableIno(childPath)})
	fillAttr(&out.Attr, info)
	if !isWritableFlags(flags) {
		return inode, &fileHandle{a: n.a, node: child}, fuse.FOPEN_DIRECT_IO, 0
	}
	h := n.a.makeWritableHandle(child, rp.wsID, rp.branchName, childRel, flags, nil)
	return inode, h, fuse.FOPEN_DIRECT_IO, 0
}

func (n *agentNode) Mkdir(ctx context.Context, name string, mode uint32, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	rp, ok := n.a.resolveNodePath(n.rel())
	if !ok || rp.kind != kindTree {
		return nil, syscall.EPERM
	}
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, '/') || strings.ContainsRune(name, 0) {
		return nil, syscall.EINVAL
	}
	br, e := n.a.treeBranch(rp)
	if e != 0 {
		return nil, e
	}
	childRel := name
	if rp.rel != "" {
		childRel = rp.rel + "/" + name
	}
	if err := br.Mkdir(childRel, mode&0o777); err != nil {
		return nil, errnoOf(err)
	}
	info, err := br.Stat(childRel, false)
	if err != nil {
		return nil, errnoOf(err)
	}
	childPath := n.a.childPath(rp, name)
	child := &agentNode{a: n.a}
	inode := n.NewInode(ctx, child, fs.StableAttr{Mode: syscall.S_IFDIR, Ino: stableIno(childPath)})
	fillAttr(&out.Attr, info)
	return inode, 0
}

func (n *agentNode) removeChild(name string, wantDir bool) syscall.Errno {
	rp, ok := n.a.resolveNodePath(n.rel())
	if !ok || rp.kind != kindTree {
		return syscall.EPERM
	}
	br, e := n.a.treeBranch(rp)
	if e != 0 {
		return e
	}
	childRel := name
	if rp.rel != "" {
		childRel = rp.rel + "/" + name
	}
	info, err := br.Stat(childRel, false)
	if err != nil {
		return errnoOf(err)
	}
	if wantDir && info.Type != core.TypeDir {
		return syscall.ENOTDIR
	}
	if !wantDir && info.Type == core.TypeDir {
		return syscall.EISDIR
	}
	if err := br.Delete(childRel, false); err != nil {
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
	r1, ok1 := n.a.resolveNodePath(n.rel())
	r2, ok2 := n.a.resolveNodePath(np.rel())
	if !ok1 || !ok2 {
		return syscall.EXDEV
	}
	if r1.kind == kindBranchList || r2.kind == kindBranchList {
		return syscall.EPERM
	}
	if r1.kind == kindMountRoot || r2.kind == kindMountRoot || r1.wsID != r2.wsID || r1.branchName != r2.branchName {
		return syscall.EXDEV
	}
	br, e := n.a.treeBranch(r1)
	if e != 0 {
		return e
	}
	from := name
	if r1.rel != "" {
		from = r1.rel + "/" + name
	}
	to := newName
	if r2.rel != "" {
		to = r2.rel + "/" + newName
	}
	if err := br.Move(from, to, true); err != nil {
		return errnoOf(err)
	}
	return 0
}

func (n *agentNode) Symlink(ctx context.Context, target, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	rp, ok := n.a.resolveNodePath(n.rel())
	if !ok || rp.kind != kindTree {
		return nil, syscall.EPERM
	}
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, '/') || strings.ContainsRune(name, 0) {
		return nil, syscall.EINVAL
	}
	br, e := n.a.treeBranch(rp)
	if e != 0 {
		return nil, e
	}
	childRel := name
	if rp.rel != "" {
		childRel = rp.rel + "/" + name
	}
	if err := br.Symlink(target, childRel); err != nil {
		return nil, errnoOf(err)
	}
	info, err := br.Stat(childRel, false)
	if err != nil {
		return nil, errnoOf(err)
	}
	childPath := n.a.childPath(rp, name)
	child := &agentNode{a: n.a}
	inode := n.NewInode(ctx, child, fs.StableAttr{Mode: syscall.S_IFLNK, Ino: stableIno(childPath)})
	fillAttr(&out.Attr, info)
	return inode, 0
}

func (n *agentNode) Readlink(ctx context.Context) ([]byte, syscall.Errno) {
	rp, ok := n.a.resolveNodePath(n.rel())
	if !ok || rp.kind != kindTree || rp.rel == "" {
		return nil, syscall.EINVAL
	}
	br, e := n.a.treeBranch(rp)
	if e != 0 {
		return nil, e
	}
	// Return a workspace-contained relative target rather than the verbatim
	// stored target: the kernel resolves symlinks itself, so an absolute or
	// ".."-escaping target would otherwise leave the workspace. The rewritten
	// target still points at the same virtual-tree entry.
	target, err := br.ContainedLinkTarget(rp.rel)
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
	regKey     string
	released   bool
	buf        []byte
	dirty      bool
}

// handleKey returns the registry key for an open file handle. It is computed
// from the resolved identity at handle creation time and stored on the handle,
// so renames (which change node paths) cannot orphan a registration.
func handleKey(wsID, branchName, rel string) string {
	return wsID + "\x00" + branchName + "\x00" + rel
}

// registerWritableHandle records a writable non-append handle so Setattr(size)
// can truncate its in-memory buffer. Append handles are excluded: they buffer
// only newly appended bytes and flush via br.Append.
func (a *agentFS) registerWritableHandle(h *fileHandle) {
	if a == nil || h == nil || !h.writable || h.appendMode || h.regKey == "" {
		return
	}
	a.handlesMu.Lock()
	if a.handles == nil {
		a.handles = make(map[string]map[*fileHandle]struct{})
	}
	set := a.handles[h.regKey]
	if set == nil {
		set = make(map[*fileHandle]struct{})
		a.handles[h.regKey] = set
	}
	set[h] = struct{}{}
	a.handlesMu.Unlock()
}

func (a *agentFS) unregisterWritableHandle(h *fileHandle) {
	if a == nil || h == nil || !h.writable || h.appendMode || h.regKey == "" {
		return
	}
	a.handlesMu.Lock()
	if set := a.handles[h.regKey]; set != nil {
		delete(set, h)
		if len(set) == 0 {
			delete(a.handles, h.regKey)
		}
	}
	a.handlesMu.Unlock()
}

func (a *agentFS) hasWritableHandle(key string, f fs.FileHandle) bool {
	if h, ok := f.(*fileHandle); ok && h != nil && h.writable && !h.appendMode {
		return true
	}
	a.handlesMu.Lock()
	defer a.handlesMu.Unlock()
	return len(a.handles[key]) > 0
}

// truncateHandles snapshots the registered writable non-append handles for key
// (plus f when it is such a handle and not already in the snapshot), releases
// the registry lock, and truncates each handle buffer. Callers must not hold a
// handle mutex: the lock order is registry snapshot first, then h.mu.
func (a *agentFS) truncateHandles(key string, f fs.FileHandle, size int64) syscall.Errno {
	if a == nil {
		return 0
	}
	a.handlesMu.Lock()
	hs := make([]*fileHandle, 0, len(a.handles[key]))
	for h := range a.handles[key] {
		hs = append(hs, h)
	}
	a.handlesMu.Unlock()
	if h, ok := f.(*fileHandle); ok && h != nil && h.writable && !h.appendMode {
		found := false
		for _, x := range hs {
			if x == h {
				found = true
				break
			}
		}
		if !found {
			hs = append(hs, h)
		}
	}
	var first syscall.Errno
	for _, h := range hs {
		if e := h.truncate(size); e != 0 && first == 0 {
			first = e
		}
	}
	return first
}

var (
	_ fs.FileReader   = (*fileHandle)(nil)
	_ fs.FileWriter   = (*fileHandle)(nil)
	_ fs.FileFlusher  = (*fileHandle)(nil)
	_ fs.FileFsyncer  = (*fileHandle)(nil)
	_ fs.FileReleaser = (*fileHandle)(nil)
)

// path resolves the handle's node to the live Branch view and relative path.
// Re-resolving on every read/flush means a branch deleted while a file is open
// returns branch_not_found (ENOENT) instead of touching stale data.
func (h *fileHandle) path() (*core.Branch, string, syscall.Errno) {
	if h.node == nil {
		return nil, "", syscall.EIO
	}
	rp, ok := h.a.resolveNodePath(h.node.rel())
	if !ok || rp.kind != kindTree || rp.rel == "" {
		return nil, "", syscall.EISDIR
	}
	br, e := h.a.treeBranch(rp)
	if e != 0 {
		return nil, "", e
	}
	return br, rp.rel, 0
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

	br, rel, e := h.path()
	if e != 0 {
		return nil, e
	}
	data, _, err := br.ReadRange(rel, off, int64(len(dest)))
	if err != nil {
		return nil, errnoOf(err)
	}
	n := copy(dest, data)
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
	// Preserve h.dirty: the store was already truncated by the caller, so a
	// clean handle must not become dirty and later flush stale bytes over
	// writes made through another handle.
	return 0
}

// flushLocked commits the buffered content to SQLite (via core.Write/Append)
// before returning, so HTTP clients immediately observe the new content,
// ETag and generation. Caller holds h.mu.
func (h *fileHandle) flushLocked() syscall.Errno {
	if !h.dirty {
		return 0
	}
	br, rel, e := h.path()
	if e != 0 {
		return e
	}
	if h.appendMode {
		if _, err := br.Append(rel, h.buf, nil); err != nil {
			return errnoOf(err)
		}
		h.buf = nil
		h.dirty = false
		return 0
	}
	if _, err := br.Write(rel, h.buf, core.WriteOptions{}); err != nil {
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
	if h.released {
		h.mu.Unlock()
		return 0
	}
	h.released = true
	h.mu.Unlock()
	// Unregister without holding h.mu: Setattr snapshots the registry under
	// handlesMu and then calls h.truncate (which takes h.mu), so acquiring
	// handlesMu while holding h.mu would invert the lock order.
	if h.a != nil {
		h.a.unregisterWritableHandle(h)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.flushLocked()
}
