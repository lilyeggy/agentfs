package core

import (
	"bytes"
	"encoding/json"
	"time"
)

type stateDoc struct {
	exists bool
	etag   string
	raw    []byte
	parsed map[string]any
}

// readStateLocked reads .agent/state.json from root. A missing state document
// is not an error: exists=false, etag="", parsed={}. A state file that is not
// a JSON object yields state_corrupt.
func (w *Workspace) readStateLocked(root *Tree) (stateDoc, error) {
	_, e, err := resolvePath(root, StatePath, true)
	if err != nil {
		return stateDoc{}, err
	}
	if e == nil || e.Type == TypeDir {
		return stateDoc{exists: false, parsed: map[string]any{}}, nil
	}
	if e.Type != TypeFile {
		return stateDoc{}, errf(500, "state_corrupt", "agent state is not a regular file")
	}
	raw, err := w.readEntryContent(e)
	if err != nil {
		return stateDoc{}, err
	}
	parsed := map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &parsed); err != nil || parsed == nil {
			return stateDoc{}, errf(500, "state_corrupt", "agent state is not a JSON object")
		}
	}
	return stateDoc{
		exists: true,
		etag:   sha256Hex(raw),
		raw:    raw,
		parsed: parsed,
	}, nil
}

// GetState returns the raw state JSON and its ETag for branch b. A missing
// state document returns "{}" with an empty ETag.
func (b *Branch) GetState() ([]byte, string, error) {
	w := b.w
	w.mu.RLock()
	bs, err := w.branchLocked(b.name)
	if err != nil {
		w.mu.RUnlock()
		return nil, "", err
	}
	root := bs.root
	w.mu.RUnlock()
	doc, err := w.readStateLocked(root)
	if err != nil {
		return nil, "", err
	}
	if !doc.exists {
		return []byte("{}"), "", nil
	}
	if len(bytes.TrimSpace(doc.raw)) == 0 {
		return []byte("{}"), doc.etag, nil
	}
	return doc.raw, doc.etag, nil
}

func (m *Manager) GetState(id string) ([]byte, string, error) {
	br, err := m.Branch(id, "")
	if err != nil {
		return nil, "", err
	}
	return br.GetState()
}

func checkStateConditions(exists bool, curETag, ifMatch, ifNoneMatch string) error {
	if ifMatch != "" {
		im := NormalizeETag(ifMatch)
		if !exists {
			return errStateConflict("")
		}
		if im != "*" && im != curETag {
			return errStateConflict(curETag)
		}
	}
	if ifNoneMatch != "" {
		inm := NormalizeETag(ifNoneMatch)
		if inm == "*" {
			if exists {
				return errStateConflict(curETag)
			}
		} else if exists && inm == curETag {
			return errStateConflict(curETag)
		}
	}
	return nil
}

// mergePatch implements RFC 7396 JSON merge patch, matching state.go.
func mergePatch(target, patch map[string]any) map[string]any {
	out := make(map[string]any, len(target)+len(patch))
	for k, v := range target {
		if m, ok := v.(map[string]any); ok {
			out[k] = mergePatch(m, map[string]any{})
		} else {
			out[k] = v
		}
	}
	for k, v := range patch {
		if v == nil {
			delete(out, k)
			continue
		}
		if pm, ok := v.(map[string]any); ok {
			if tm, ok := out[k].(map[string]any); ok {
				out[k] = mergePatch(tm, pm)
			} else {
				out[k] = mergePatch(map[string]any{}, pm)
			}
			continue
		}
		out[k] = v
	}
	return out
}

// writeStateLocked writes canonical state bytes to .agent/state.json on bs
// while bypassing readonly_prefixes. Caller holds w.mu for writing.
func (w *Workspace) writeStateLocked(bs *branchState, ticket leaseTicket, data []byte) ([]byte, string, error) {
	canonical, existing, err := resolvePath(bs.root, StatePath, true)
	if err != nil {
		return nil, "", err
	}
	if canonical == "" {
		canonical = StatePath
	}
	if existing != nil && existing.Type == TypeDir {
		return nil, "", errf(409, "is_dir", "state path is a directory")
	}
	mode := uint32(0o644)
	if existing != nil && existing.Type == TypeFile {
		mode = existing.Mode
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
		ManifestHash: info.ManifestHash,
		ContentHash:  info.ContentHash,
	}
	newRoot, err := mutateParent(bs.root, splitPath(parentOf(canonical)), now, true, func(parent *Tree) (*Tree, error) {
		return parent.withEntry(baseOf(canonical), e), nil
	})
	if err != nil {
		return nil, "", err
	}
	if err := w.commitBranchLocked(bs, ticket, newRoot, pending, ""); err != nil {
		return nil, "", err
	}
	return data, info.ContentHash, nil
}

// PutState replaces the whole state document on branch b with canonical JSON
// after checking If-Match / If-None-Match under the workspace lock.
func (b *Branch) PutState(obj map[string]any, ifMatch, ifNoneMatch string) ([]byte, string, error) {
	w := b.w
	if obj == nil {
		obj = map[string]any{}
	}
	data, err := json.Marshal(obj)
	if err != nil {
		return nil, "", errBadRequest("state is not JSON serializable: %v", err)
	}
	bs, ticket, err := w.m.lockBranchForWrite(w, b.name)
	if err != nil {
		return nil, "", err
	}
	defer w.mu.Unlock()
	doc, err := w.readStateLocked(bs.root)
	if err != nil {
		return nil, "", err
	}
	if err := checkStateConditions(doc.exists, doc.etag, ifMatch, ifNoneMatch); err != nil {
		return nil, "", err
	}
	return w.writeStateLocked(bs, ticket, data)
}

func (m *Manager) PutState(id string, obj map[string]any, ifMatch, ifNoneMatch string) ([]byte, string, error) {
	br, err := m.Branch(id, "")
	if err != nil {
		return nil, "", err
	}
	return br.PutState(obj, ifMatch, ifNoneMatch)
}

// PatchState applies an RFC 7396 merge patch atomically on branch b
// (read-merge-write under the workspace lock) with If-Match / If-None-Match.
func (b *Branch) PatchState(patch map[string]any, ifMatch, ifNoneMatch string) ([]byte, string, error) {
	w := b.w
	if patch == nil {
		patch = map[string]any{}
	}
	bs, ticket, err := w.m.lockBranchForWrite(w, b.name)
	if err != nil {
		return nil, "", err
	}
	defer w.mu.Unlock()
	doc, err := w.readStateLocked(bs.root)
	if err != nil {
		return nil, "", err
	}
	if err := checkStateConditions(doc.exists, doc.etag, ifMatch, ifNoneMatch); err != nil {
		return nil, "", err
	}
	merged := mergePatch(doc.parsed, patch)
	data, err := json.Marshal(merged)
	if err != nil {
		return nil, "", errBadRequest("state is not JSON serializable: %v", err)
	}
	return w.writeStateLocked(bs, ticket, data)
}

func (m *Manager) PatchState(id string, patch map[string]any, ifMatch, ifNoneMatch string) ([]byte, string, error) {
	br, err := m.Branch(id, "")
	if err != nil {
		return nil, "", err
	}
	return br.PatchState(patch, ifMatch, ifNoneMatch)
}
