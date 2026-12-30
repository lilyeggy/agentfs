package lab01

import (
	"fmt"
	"testing"
)

// buildDirEntry builds a balanced directory tree:
// each directory has f.txt plus `breadth` subdirectories until depth hits 0.
func buildDirEntry(name string, depth, breadth int) *Entry {
	entries := map[string]*Entry{
		"f.txt": mkFile("f.txt", "v0", 0o644, 1),
	}
	if depth > 0 {
		for i := 0; i < breadth; i++ {
			n := fmt.Sprintf("d%d", i)
			entries[n] = buildDirEntry(n, depth-1, breadth)
		}
	}
	return &Entry{Name: name, Type: TypeDir, Mode: 0o755, Mtime: 1, Dir: &Tree{entries: entries}}
}

// deepCopyTree is the naive baseline: copy every directory and every entry.
func deepCopyTree(t *Tree) *Tree {
	nt := &Tree{entries: make(map[string]*Entry, len(t.entries))}
	for k, e := range t.entries {
		ne := *e
		if e.Type == TypeDir && e.Dir != nil {
			ne.Dir = deepCopyTree(e.Dir)
		}
		nt.entries[k] = &ne
	}
	return nt
}

// BenchmarkMutateParentCOW: copy only the 5 directories on the path.
func BenchmarkMutateParentCOW(b *testing.B) {
	root := buildDirEntry("root", 5, 4).Dir
	parts := []string{"d0", "d0", "d0", "d0", "d0"}
	leaf := mkFile("leaf.txt", "v1", 0o644, 100)
	b.ReportAllocs()
	b.ResetTimer()
	var sink *Tree
	for i := 0; i < b.N; i++ {
		nr, err := MutateParent(root, parts, 100, false, func(p *Tree) (*Tree, error) {
			nt := p.clone()
			nt.entries["leaf.txt"] = leaf
			return nt, nil
		})
		if err != nil {
			b.Fatal(err)
		}
		sink = nr
	}
	_ = sink
}

// BenchmarkMutateParentDeepCopy: naive baseline that copies the whole tree.
func BenchmarkMutateParentDeepCopy(b *testing.B) {
	root := buildDirEntry("root", 5, 4).Dir
	parts := []string{"d0", "d0", "d0", "d0", "d0"}
	leaf := mkFile("leaf.txt", "v1", 0o644, 100)
	b.ReportAllocs()
	b.ResetTimer()
	var sink *Tree
	for i := 0; i < b.N; i++ {
		nr := deepCopyTree(root)
		cur := nr
		for _, p := range parts {
			cur = cur.entries[p].Dir
		}
		cur.entries["leaf.txt"] = leaf
		sink = nr
	}
	_ = sink
}

// BenchmarkResolvePath: resolve a path that crosses one symlink.
func BenchmarkResolvePath(b *testing.B) {
	root := pathTestTree()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := ResolvePath(root, "dirlink/inner.txt", true); err != nil {
			b.Fatal(err)
		}
	}
}
