package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"agentfs/pkg/storage"
)

const (
	maxTextMergeBytes  = 1 << 20
	maxLCSCells        = 2_000_000
	maxMergeAncestors  = 100_000
	mergeReasonAddAdd  = "add_add"
	mergeReasonType    = "type_conflict"
	mergeReasonModDel  = "modify_delete"
	mergeReasonContent = "content_conflict"
	mergeReasonMode    = "mode_conflict"
)

// MergeResult is returned by MergeBranch and the HTTP merge endpoint.
type MergeResult struct {
	Merged      bool       `json:"merged"`
	Head        string     `json:"head"`
	Generation  int64      `json:"generation"`
	SrcBranch   string     `json:"src_branch"`
	DstBranch   string     `json:"dst_branch"`
	FastForward bool       `json:"fast_forward,omitempty"`
	Conflicts   []Conflict `json:"conflicts,omitempty"`
}

func mergeConflictError(conflicts []Conflict) error {
	return &Error{
		Status:    409,
		Code:      "merge_conflict",
		Message:   fmt.Sprintf("merge conflict on %d path(s)", len(conflicts)),
		Conflicts: conflicts,
	}
}

func normalizeConflicts(in []Conflict) []Conflict {
	if len(in) == 0 {
		return nil
	}
	sort.Slice(in, func(i, j int) bool {
		if in[i].Path != in[j].Path {
			return in[i].Path < in[j].Path
		}
		return in[i].Reason < in[j].Reason
	})
	out := make([]Conflict, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, c := range in {
		if seen[c.Path] {
			continue
		}
		seen[c.Path] = true
		out = append(out, c)
	}
	return out
}

// MergeBranch performs a minimal three-way merge of srcBranch into dstBranch
// (dstBranch empty defaults to "main") inside one workspace.
//
// Fast paths: an identical head or an ancestor source is a no-op; an ancestor
// destination is a fast-forward that only moves the branch ref. Otherwise the
// trees are merged in memory, all conflicts are collected before any write,
// and conflicts return 409 merge_conflict with no objects/commits/meta written.
// The destination branch lease is acquired only when a fast-forward or merge
// commit is actually needed; source branches are never leased for reading.
func (m *Manager) MergeBranch(id, srcBranch, dstBranch, expectedDstHead string) (MergeResult, error) {
	w, err := m.lookupWorkspace(id)
	if err != nil {
		return MergeResult{}, err
	}
	if !ValidBranchName(srcBranch) {
		return MergeResult{}, errInvalidBranchName(srcBranch)
	}
	if dstBranch == "" {
		dstBranch = BranchMain
	}
	if !ValidBranchName(dstBranch) {
		return MergeResult{}, errInvalidBranchName(dstBranch)
	}
	for {
		res, needLease, err := m.mergeAttemptLocked(w, srcBranch, dstBranch, expectedDstHead)
		if err != nil {
			return MergeResult{}, err
		}
		if !needLease {
			return res, nil
		}
		if err := m.ensureBranchLeaseRefreshed(w, dstBranch); err != nil {
			return MergeResult{}, err
		}
	}
}

// mergeAttemptLocked performs one merge attempt under w.mu. When a write is
// required but the destination lease is not fresh, it returns needLease=true
// without writing so the caller can acquire/refresh the lease and retry.
func (m *Manager) mergeAttemptLocked(w *Workspace, srcBranch, dstBranch, expectedDstHead string) (MergeResult, bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	src, ok := w.branches[srcBranch]
	if !ok {
		return MergeResult{}, false, errf(404, "branch_not_found", "branch not found: %s", srcBranch)
	}
	dst, ok := w.branches[dstBranch]
	if !ok {
		return MergeResult{}, false, errf(404, "branch_not_found", "branch not found: %s", dstBranch)
	}
	if expectedDstHead != "" && expectedDstHead != dst.head {
		return MergeResult{}, false, errf(409, "branch_head_moved", "branch %s head is %s, expected %s", dstBranch, dst.head, expectedDstHead)
	}

	srcHead, dstHead := src.head, dst.head
	noop := MergeResult{
		Merged:     false,
		Head:       dstHead,
		Generation: dst.generation,
		SrcBranch:  srcBranch,
		DstBranch:  dstBranch,
	}
	if srcHead == dstHead {
		return noop, false, nil
	}

	commits := make(map[string]commitObj)
	load := func(hash string) (commitObj, error) {
		if co, ok := commits[hash]; ok {
			return co, nil
		}
		co, err := w.loadCommit(hash)
		if err != nil {
			return commitObj{}, err
		}
		commits[hash] = co
		return co, nil
	}
	ancestors, err := collectMergeAncestors(load, srcHead)
	if err != nil {
		return MergeResult{}, false, err
	}
	baseHash, err := findMergeBase(load, ancestors, dstHead)
	if err != nil {
		return MergeResult{}, false, err
	}
	if baseHash == "" {
		return MergeResult{}, false, errf(500, "merge_base_not_found", "no common ancestor for %s and %s", srcBranch, dstBranch)
	}
	if baseHash == srcHead {
		return noop, false, nil
	}
	if baseHash == dstHead {
		srcCommit, err := load(srcHead)
		if err != nil {
			return MergeResult{}, false, err
		}
		ticket, fresh := m.freshLeaseTicketLocked(dst)
		if !fresh {
			return MergeResult{}, true, nil
		}
		res, err := w.fastForwardLocked(dst, src, ticket, srcCommit)
		return res, false, err
	}

	baseCommit, err := load(baseHash)
	if err != nil {
		return MergeResult{}, false, err
	}
	baseRoot, err := w.loadMergeTree(baseCommit.Tree)
	if err != nil {
		return MergeResult{}, false, err
	}

	var pending []pendingObject
	var conflicts []Conflict
	mergedRoot, err := w.mergeTrees(baseRoot, dst.root, src.root, "", &pending, &conflicts)
	if err != nil {
		return MergeResult{}, false, err
	}
	conflicts = normalizeConflicts(conflicts)
	if len(conflicts) > 0 {
		return MergeResult{}, false, mergeConflictError(conflicts)
	}
	ticket, fresh := m.freshLeaseTicketLocked(dst)
	if !fresh {
		return MergeResult{}, true, nil
	}
	if err := w.commitBranchRawLocked(dst, ticket, mergedRoot, pending, srcHead); err != nil {
		if errors.Is(err, errBranchCAS) {
			return MergeResult{}, false, errf(409, "branch_head_moved", "branch %s head changed concurrently", dstBranch)
		}
		return MergeResult{}, false, err
	}
	return MergeResult{
		Merged:     true,
		Head:       dst.head,
		Generation: dst.generation,
		SrcBranch:  srcBranch,
		DstBranch:  dstBranch,
	}, false, nil
}

// fastForwardLocked moves dst to src's head without creating a commit. The
// caller holds w.mu for writing and has already ensured a dst lease ticket.
func (w *Workspace) fastForwardLocked(dst, src *branchState, ticket leaseTicket, srcCommit commitObj) (MergeResult, error) {
	oldDstHead := dst.head
	newGen := srcCommit.Generation
	if newGen < dst.generation {
		newGen = dst.generation
	}
	var metaData []byte
	if dst.name == BranchMain {
		meta := wsMeta{
			ID:               w.id,
			ObjectNS:         w.objectNS,
			ReadonlyPrefixes: w.readonly,
			CreatedAt:        w.createdAt,
			Generation:       newGen,
			TreeHash:         srcCommit.Tree,
			Head:             src.head,
			ParentCommit:     oldDstHead,
		}
		metaData, _ = json.Marshal(meta)
	}
	err := w.m.store.RunTx(w.id, func(tx storage.TxOps) error {
		if err := storage.CheckLease(tx, dst.name, ticket.owner, ticket.epoch, w.m.nowMs()); err != nil {
			return err
		}
		if dst.name == BranchMain {
			if err := tx.PutObject(storage.Object{Hash: storage.MetaHash, Kind: storage.KindMeta, Data: metaData}); err != nil {
				return err
			}
		}
		ok, err := tx.CASBranch(dst.name, oldDstHead, src.head)
		if err != nil {
			return err
		}
		if !ok {
			return errBranchCAS
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, storage.ErrLeaseFenced) {
			w.clearLeaseCacheLocked(dst)
			return MergeResult{}, errLeaseFenced(dst.name)
		}
		if errors.Is(err, errBranchCAS) {
			return MergeResult{}, errf(409, "branch_head_moved", "branch %s head changed concurrently", dst.name)
		}
		return MergeResult{}, err
	}
	dst.head = src.head
	dst.root = src.root
	dst.generation = newGen
	if dst.name == BranchMain {
		w.syncMainAliasLocked()
	}
	return MergeResult{
		Merged:      true,
		Head:        dst.head,
		Generation:  dst.generation,
		SrcBranch:   src.name,
		DstBranch:   dst.name,
		FastForward: true,
	}, nil
}

func collectMergeAncestors(load func(string) (commitObj, error), start string) (map[string]bool, error) {
	ancestors := make(map[string]bool)
	queue := []string{start}
	for len(queue) > 0 {
		h := queue[0]
		queue = queue[1:]
		if h == "" || ancestors[h] {
			continue
		}
		if len(ancestors) >= maxMergeAncestors {
			return nil, errf(500, "merge_base_not_found", "commit history exceeds %d commits", maxMergeAncestors)
		}
		co, err := load(h)
		if err != nil {
			return nil, err
		}
		ancestors[h] = true
		if co.Parent != "" {
			queue = append(queue, co.Parent)
		}
		if co.MergeParent != "" {
			queue = append(queue, co.MergeParent)
		}
	}
	return ancestors, nil
}

// findMergeBase BFSes from start following Parent then MergeParent and returns
// the first commit present in ancestors, or "" when none exists.
func findMergeBase(load func(string) (commitObj, error), ancestors map[string]bool, start string) (string, error) {
	visited := make(map[string]bool)
	queue := []string{start}
	for len(queue) > 0 {
		h := queue[0]
		queue = queue[1:]
		if h == "" || visited[h] {
			continue
		}
		if ancestors[h] {
			return h, nil
		}
		co, err := load(h)
		if err != nil {
			return "", err
		}
		visited[h] = true
		if co.Parent != "" {
			queue = append(queue, co.Parent)
		}
		if co.MergeParent != "" {
			queue = append(queue, co.MergeParent)
		}
	}
	return "", nil
}

func (w *Workspace) loadMergeTree(hash string) (*Tree, error) {
	getObj := func(h string) (string, []byte, bool, error) {
		obj, ok, err := w.getObject(h)
		if err != nil || !ok {
			return "", nil, ok, err
		}
		return obj.Kind, obj.Data, true, nil
	}
	t, err := loadTree(hash, getObj)
	if err != nil {
		return nil, errInternal("load merge tree %s: %v", hash, err)
	}
	return t, nil
}

var emptyMergeTree = newTree()

func treeOrEmpty(t *Tree) *Tree {
	if t == nil {
		return emptyMergeTree
	}
	return t
}

// entryEq compares two non-directory entries ignoring Mtime. Directories are
// compared with dirContentEqual instead.
func entryEq(a, b *Entry) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if a.Type != b.Type {
		return false
	}
	switch a.Type {
	case TypeFile:
		return a.Mode == b.Mode && a.ContentHash == b.ContentHash
	case TypeSymlink:
		return a.Mode == b.Mode && a.LinkTarget == b.LinkTarget
	}
	return false
}

func entryContentEqual(a, b *Entry) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if a.Type != b.Type || a.Mode != b.Mode {
		return false
	}
	switch a.Type {
	case TypeFile:
		return a.ContentHash == b.ContentHash
	case TypeSymlink:
		return a.LinkTarget == b.LinkTarget
	case TypeDir:
		return dirContentEqual(a.Dir, b.Dir)
	}
	return false
}

// dirContentEqual compares directory structure and entry content/mode/link
// target while ignoring Mtimes.
func dirContentEqual(a, b *Tree) bool {
	a = treeOrEmpty(a)
	b = treeOrEmpty(b)
	if len(a.entries) != len(b.entries) {
		return false
	}
	for name, ae := range a.entries {
		be, ok := b.entries[name]
		if !ok || !entryContentEqual(ae, be) {
			return false
		}
	}
	return true
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func mergeDirEntry(bE, oE, tE *Entry, child *Tree, hasBaseDir bool) *Entry {
	baseMode := uint32(0o755)
	if hasBaseDir && bE != nil {
		baseMode = bE.Mode
	}
	mode := oE.Mode
	if oE.Mode != tE.Mode {
		if oE.Mode == baseMode {
			mode = tE.Mode
		} else {
			mode = oE.Mode
		}
	}
	ne := *oE
	ne.Name = oE.Name
	ne.Type = TypeDir
	ne.Mode = mode
	ne.Mtime = maxInt64(oE.Mtime, tE.Mtime)
	ne.Size = 0
	ne.BlobHash = ""
	ne.Chunks = nil
	ne.ManifestHash = ""
	ne.ContentHash = ""
	ne.LinkTarget = ""
	ne.Dir = child
	return &ne
}

func mergeFileMode(base, ours, theirs uint32) (uint32, bool) {
	switch {
	case ours == theirs:
		return ours, false
	case ours == base:
		return theirs, false
	case theirs == base:
		return ours, false
	default:
		return ours, true
	}
}

// mergeTrees performs the pure in-memory three-way tree merge. baseDir may be
// nil for added paths. New blobs/manifests for text merges are collected in
// pending; every conflict is collected in conflicts instead of stopping early.
func (w *Workspace) mergeTrees(baseDir, oursDir, theirsDir *Tree, prefix string, pending *[]pendingObject, conflicts *[]Conflict) (*Tree, error) {
	baseDir = treeOrEmpty(baseDir)
	oursDir = treeOrEmpty(oursDir)
	theirsDir = treeOrEmpty(theirsDir)
	nameSet := make(map[string]bool)
	for n := range baseDir.entries {
		nameSet[n] = true
	}
	for n := range oursDir.entries {
		nameSet[n] = true
	}
	for n := range theirsDir.entries {
		nameSet[n] = true
	}
	names := make([]string, 0, len(nameSet))
	for n := range nameSet {
		names = append(names, n)
	}
	sort.Strings(names)

	out := newTree()
	for _, name := range names {
		bE := baseDir.entries[name]
		oE := oursDir.entries[name]
		tE := theirsDir.entries[name]
		p := childPath(prefix, name)
		merged, err := w.mergeEntry(bE, oE, tE, p, pending, conflicts)
		if err != nil {
			return nil, err
		}
		if merged != nil {
			out.entries[name] = merged
		}
	}
	return out, nil
}

func (w *Workspace) mergeEntry(bE, oE, tE *Entry, p string, pending *[]pendingObject, conflicts *[]Conflict) (*Entry, error) {
	addConflict := func(reason string) {
		*conflicts = append(*conflicts, Conflict{Path: p, Reason: reason})
	}

	if oE == nil && tE == nil {
		return nil, nil
	}
	if bE == nil {
		// Path absent from base: a single-sided add wins; two adds merge or
		// conflict as add/add.
		if oE == nil {
			return tE, nil
		}
		if tE == nil {
			return oE, nil
		}
		if oE.Type == TypeDir && tE.Type == TypeDir {
			child, err := w.mergeTrees(emptyMergeTree, oE.Dir, tE.Dir, p, pending, conflicts)
			if err != nil {
				return nil, err
			}
			return mergeDirEntry(nil, oE, tE, child, false), nil
		}
		if oE.Type != tE.Type {
			addConflict(mergeReasonType)
			return oE, nil
		}
		if entryEq(oE, tE) {
			return oE, nil
		}
		addConflict(mergeReasonAddAdd)
		return oE, nil
	}

	if oE == nil {
		if entryContentEqual(tE, bE) {
			return nil, nil
		}
		addConflict(mergeReasonModDel)
		return tE, nil
	}
	if tE == nil {
		if entryContentEqual(oE, bE) {
			return nil, nil
		}
		addConflict(mergeReasonModDel)
		return oE, nil
	}

	if oE.Type == TypeDir && tE.Type == TypeDir {
		bDir := emptyMergeTree
		hasBaseDir := bE.Type == TypeDir
		if hasBaseDir {
			bDir = treeOrEmpty(bE.Dir)
		}
		child, err := w.mergeTrees(bDir, oE.Dir, tE.Dir, p, pending, conflicts)
		if err != nil {
			return nil, err
		}
		return mergeDirEntry(bE, oE, tE, child, hasBaseDir), nil
	}

	if oE.Type != TypeDir && tE.Type != TypeDir && entryEq(oE, tE) {
		return oE, nil
	}
	if entryContentEqual(oE, bE) {
		return tE, nil
	}
	if entryContentEqual(tE, bE) {
		return oE, nil
	}

	if oE.Type == TypeFile && tE.Type == TypeFile && bE.Type == TypeFile {
		return w.mergeFiles(bE, oE, tE, p, pending, conflicts)
	}
	addConflict(mergeReasonType)
	return oE, nil
}

func (w *Workspace) mergeFiles(bE, oE, tE *Entry, p string, pending *[]pendingObject, conflicts *[]Conflict) (*Entry, error) {
	mode, modeConflict := mergeFileMode(bE.Mode, oE.Mode, tE.Mode)
	addConflict := func(reason string) {
		*conflicts = append(*conflicts, Conflict{Path: p, Reason: reason})
	}

	var (
		template *Entry
		built    *Entry
	)
	switch {
	case oE.ContentHash == tE.ContentHash:
		template = oE
	case oE.ContentHash == bE.ContentHash:
		template = tE
	case tE.ContentHash == bE.ContentHash:
		template = oE
	default:
		baseData, err := w.readEntryContent(bE)
		if err != nil {
			return nil, err
		}
		oursData, err := w.readEntryContent(oE)
		if err != nil {
			return nil, err
		}
		theirsData, err := w.readEntryContent(tE)
		if err != nil {
			return nil, err
		}
		merged, ok := mergeText3(baseData, oursData, theirsData)
		if !ok {
			addConflict(mergeReasonContent)
			return oE, nil
		}
		info, objs := buildFileObjects(merged)
		*pending = append(*pending, objs...)
		built = &Entry{
			Name:         oE.Name,
			Type:         TypeFile,
			Mode:         mode,
			Mtime:        maxInt64(oE.Mtime, tE.Mtime),
			Size:         info.Size,
			BlobHash:     info.BlobHash,
			ManifestHash: info.ManifestHash,
			ContentHash:  info.ContentHash,
		}
	}
	if modeConflict {
		addConflict(mergeReasonMode)
		return oE, nil
	}
	if built != nil {
		return built, nil
	}
	ne := *template
	ne.Name = oE.Name
	ne.Type = TypeFile
	ne.Mode = mode
	ne.Mtime = maxInt64(oE.Mtime, tE.Mtime)
	ne.Dir = nil
	ne.LinkTarget = ""
	return &ne, nil
}

// ---- text merge3 ----------------------------------------------------------

func textMergeEligible(data []byte) bool {
	if len(data) > maxTextMergeBytes {
		return false
	}
	if !utf8.Valid(data) {
		return false
	}
	return bytes.IndexByte(data, 0) < 0
}

// splitLinesKeepEnds splits s into lines keeping each '\n' terminator. The
// concatenation of the result is always exactly s.
func splitLinesKeepEnds(s string) []string {
	if s == "" {
		return nil
	}
	out := make([]string, 0, strings.Count(s, "\n")+1)
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			out = append(out, s[start:i+1])
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

type textEdit struct {
	start int // base line interval [start,end)
	end   int
	repl  []string
}

func sameRepl(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// diffHunks computes base->side line hunks using common prefix/suffix stripping
// followed by an LCS DP on the remaining middle. It returns false when the DP
// would exceed maxLCSCells.
func diffHunks(base, side []string) ([]textEdit, bool) {
	n, m := len(base), len(side)
	p := 0
	for p < n && p < m && base[p] == side[p] {
		p++
	}
	s := 0
	for s < n-p && s < m-p && base[n-1-s] == side[m-1-s] {
		s++
	}
	mb := base[p : n-s]
	ms := side[p : m-s]
	nb, ns := len(mb), len(ms)
	if nb == 0 && ns == 0 {
		return nil, true
	}
	if nb == 0 {
		repl := append([]string(nil), ms...)
		return []textEdit{{start: p, end: p, repl: repl}}, true
	}
	if ns == 0 {
		return []textEdit{{start: p, end: p + nb}}, true
	}
	if int64(nb)*int64(ns) > maxLCSCells {
		return nil, false
	}
	cols := ns + 1
	dp := make([]int32, (nb+1)*cols)
	for i := nb - 1; i >= 0; i-- {
		for j := ns - 1; j >= 0; j-- {
			if mb[i] == ms[j] {
				dp[i*cols+j] = dp[(i+1)*cols+(j+1)] + 1
			} else {
				a := dp[(i+1)*cols+j]
				b := dp[i*cols+(j+1)]
				if a >= b {
					dp[i*cols+j] = a
				} else {
					dp[i*cols+j] = b
				}
			}
		}
	}

	var hunks []textEdit
	i, j := 0, 0
	curStart := -1
	var curRepl []string
	flush := func(end int) {
		if curStart >= 0 {
			hunks = append(hunks, textEdit{start: p + curStart, end: p + end, repl: curRepl})
			curStart = -1
			curRepl = nil
		}
	}
	for i < nb || j < ns {
		if i < nb && j < ns && mb[i] == ms[j] {
			flush(i)
			i++
			j++
			continue
		}
		if i < nb && (j >= ns || dp[(i+1)*cols+j] >= dp[i*cols+(j+1)]) {
			if curStart < 0 {
				curStart = i
			}
			i++
		} else {
			if curStart < 0 {
				curStart = i
			}
			curRepl = append(curRepl, ms[j])
			j++
		}
	}
	flush(nb)
	return hunks, true
}

// mergeText3 performs a conservative line-level three-way merge. It only
// accepts all-text inputs (<=1MiB, valid UTF-8, no NUL) and returns ok=false
// for ineligible inputs, oversized LCS tables or overlapping edits.
func mergeText3(base, ours, theirs []byte) ([]byte, bool) {
	if !textMergeEligible(base) || !textMergeEligible(ours) || !textMergeEligible(theirs) {
		return nil, false
	}
	bl := splitLinesKeepEnds(string(base))
	ol := splitLinesKeepEnds(string(ours))
	tl := splitLinesKeepEnds(string(theirs))
	oursHunks, ok := diffHunks(bl, ol)
	if !ok {
		return nil, false
	}
	theirsHunks, ok := diffHunks(bl, tl)
	if !ok {
		return nil, false
	}

	// Deduplicate identical hunks (both sides made the exact same edit).
	seen := make(map[string]bool, len(oursHunks)+len(theirsHunks))
	uniq := make([]textEdit, 0, len(oursHunks)+len(theirsHunks))
	addUnique := func(h textEdit) {
		key := strconv.Itoa(h.start) + ":" + strconv.Itoa(h.end) + ":" + strings.Join(h.repl, "\x00")
		if seen[key] {
			return
		}
		seen[key] = true
		uniq = append(uniq, h)
	}
	for _, h := range oursHunks {
		addUnique(h)
	}
	for _, h := range theirsHunks {
		addUnique(h)
	}
	sort.Slice(uniq, func(i, j int) bool {
		if uniq[i].start != uniq[j].start {
			return uniq[i].start < uniq[j].start
		}
		if uniq[i].end != uniq[j].end {
			return uniq[i].end < uniq[j].end
		}
		return strings.Join(uniq[i].repl, "\x00") < strings.Join(uniq[j].repl, "\x00")
	})

	// Reject overlapping edits and two different pure inserts at one point.
	maxEnd := -1
	for i, h := range uniq {
		if h.start < 0 || h.end < h.start || h.end > len(bl) {
			return nil, false
		}
		if h.start < maxEnd {
			return nil, false
		}
		if i > 0 && h.start == h.end {
			prev := uniq[i-1]
			if prev.start == prev.end && prev.start == h.start && !sameRepl(prev.repl, h.repl) {
				return nil, false
			}
		}
		if h.end > maxEnd {
			maxEnd = h.end
		}
	}

	out := make([]string, 0, len(bl)+len(uniq))
	pos := 0
	for _, h := range uniq {
		if h.start < pos {
			return nil, false
		}
		out = append(out, bl[pos:h.start]...)
		out = append(out, h.repl...)
		pos = h.end
	}
	out = append(out, bl[pos:]...)
	return []byte(strings.Join(out, "")), true
}
