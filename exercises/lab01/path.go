package lab01

import (
	"errors"
	"strings"
)

// NormPath normalises a user-supplied workspace-relative slash path.
// "" and "." are the workspace root, returned as "".
// Leading slashes are treated as relative to the workspace root.
// It rejects NUL bytes and any path that escapes the root via ".."
// with ErrInvalidPath. Internal "." and duplicate slashes are cleaned,
// and a trailing slash is removed.
func NormPath(rel string) (string, error) {
	// TODO(4/5): normalise and reject escaping paths.
	// Hints:
	//   - reject strings containing a NUL byte;
	//   - treat the input as relative (strip leading "/");
	//   - use path.Clean, then reject ".." and anything starting with "../";
	//   - path.Clean returns "." for the root: map that to "".
	_ = strings.TrimLeft
	return "", errors.New("TODO: implement NormPath")
}

// ResolvePath resolves rel inside the virtual tree.
//
// Rules (identical in spirit to pkg/core/path.go):
//   - Empty components and "." are skipped; ".." pops one component and
//     clamps at the workspace root (it never escapes the root).
//   - Intermediate symlinks are always followed. The final symlink is
//     followed only when followFinal is true.
//   - A symlink target starting with "/" restarts resolution at the
//     workspace root; any other target is resolved relative to the
//     symlink's parent directory (the components already resolved).
//   - Following more than MaxSymlinkExpansions symlinks returns
//     ErrTooManySymlinks.
//   - If a component that still has path left after it is not a directory,
//     resolution returns ErrInvalidPath.
//   - A missing path is not an error: ResolvePath returns the canonical
//     path that would be created and a nil entry.
//   - A symlink with an empty target yields ("", nil, nil).
//
// It returns the canonical relative path (no ".", "..", or duplicate
// slashes) and the final entry (nil when the resolved path does not exist).
func ResolvePath(root *Tree, rel string, followFinal bool) (string, *Entry, error) {
	// TODO(5/5): implement the virtual path resolver.
	// Suggested structure (from pkg/core/tree.go resolvePath):
	//   - split rel into a queue of components;
	//   - keep a resolved slice of canonical components;
	//   - pop components one at a time:
	//       * skip "" and ".";
	//       * "..": pop resolved if non-empty;
	//       * look up the component in treeAt(root, resolved);
	//       * if the directory or the entry is missing, append the remaining
	//         queue to resolved (applying ".." pops as you go) and stop;
	//       * determine isFinal: no non-empty, non-"." component left in queue;
	//       * if entry is a symlink and (followFinal || !isFinal):
	//           count expansions; if > MaxSymlinkExpansions return
	//           ErrTooManySymlinks; handle empty target; reset resolved on an
	//           absolute target; prepend the target components to the queue;
	//           continue;
	//       * append the component to resolved;
	//       * if !isFinal and entry is not a directory -> ErrInvalidPath;
	//   - if resolved is empty return "", nil, nil;
	//   - canonical = strings.Join(resolved, "/"); look up the final entry.
	_ = lookupParts
	_ = treeAt
	return "", nil, errors.New("TODO: implement ResolvePath")
}
