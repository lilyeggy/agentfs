package core

import (
	"path"
	"regexp"
	"sort"
	"strings"
)

var workspaceIDRe = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)

// ValidWorkspaceID reports whether id matches [a-zA-Z0-9._-]+.
func ValidWorkspaceID(id string) bool { return workspaceIDRe.MatchString(id) }

// ValidBranchName reports whether name is a valid branch name: 1..128 bytes
// from [a-zA-Z0-9._/-], not starting or ending with "/", and containing
// neither ".." nor "//". Names such as "agent/1" are allowed.
func ValidBranchName(name string) bool {
	if len(name) < 1 || len(name) > 128 {
		return false
	}
	if strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") {
		return false
	}
	if strings.Contains(name, "..") || strings.Contains(name, "//") {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' || c == '/'
		if !ok {
			return false
		}
	}
	return true
}

func errInvalidBranchName(name string) error {
	return errf(400, "invalid_branch_name", "invalid branch name: %q", name)
}

// NormPath normalises a workspace-relative slash path. "" and "." are the
// root (returned as ""). Leading slashes are treated as relative to the
// workspace root. NUL bytes and paths that escape the root via ".." are
// rejected with code invalid_path.
func NormPath(rel string) (string, error) {
	if strings.ContainsRune(rel, 0) {
		return "", errInvalidPath("path contains NUL")
	}
	p := path.Clean(strings.TrimLeft(rel, "/"))
	if p == "." {
		return "", nil
	}
	if p == ".." || strings.HasPrefix(p, "../") {
		return "", errInvalidPath("path escapes workspace root: %s", rel)
	}
	return p, nil
}

// NormalizeReadonly normalises readonly_prefixes to clean relative paths
// (e.g. "/.agent" -> ".agent"), dropping empty/root entries and deduplicating.
func NormalizeReadonly(prefixes []string) ([]string, error) {
	out := make([]string, 0, len(prefixes))
	seen := make(map[string]bool, len(prefixes))
	for _, raw := range prefixes {
		p, err := NormPath(raw)
		if err != nil {
			return nil, err
		}
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	sort.Strings(out)
	return out, nil
}

func hitsReadonly(prefixes []string, p string) bool {
	if p == "" {
		return false
	}
	for _, pre := range prefixes {
		if p == pre || strings.HasPrefix(p, pre+"/") {
			return true
		}
	}
	return false
}

func parentOf(p string) string {
	i := strings.LastIndex(p, "/")
	if i < 0 {
		return ""
	}
	return p[:i]
}

func baseOf(p string) string {
	i := strings.LastIndex(p, "/")
	if i < 0 {
		return p
	}
	return p[i+1:]
}

func splitPath(p string) []string {
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

func joinPath(parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "/")
}

func childPath(parent, name string) string {
	if parent == "" {
		return name
	}
	return parent + "/" + name
}

// NormalizeETag strips weak prefixes, whitespace and quotes, matching the
// reference workspace.normalizeETag.
func NormalizeETag(v string) string {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "W/")
	v = strings.TrimPrefix(v, "w/")
	v = strings.Trim(v, `"`)
	return v
}
