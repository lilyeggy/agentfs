package lab01

import (
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
)

// ---- test tree builders (build raw trees so each test targets one function) ----

func mkFile(name, content string, mode uint32, mtime int64) *Entry {
	return &Entry{
		Name:        name,
		Type:        TypeFile,
		Mode:        mode,
		Mtime:       mtime,
		Size:        int64(len(content)),
		ContentHash: content,
	}
}

func mkSymlink(name, target string) *Entry {
	return &Entry{
		Name:       name,
		Type:       TypeSymlink,
		Mode:       0o777,
		Mtime:      1,
		Size:       int64(len(target)),
		LinkTarget: target,
	}
}

func rawTree(children ...*Entry) *Tree {
	m := make(map[string]*Entry, len(children))
	for _, c := range children {
		m[c.Name] = c
	}
	return &Tree{entries: m}
}

func mkDir(name string, mode uint32, mtime int64, children ...*Entry) *Entry {
	return &Entry{
		Name:  name,
		Type:  TypeDir,
		Mode:  mode,
		Mtime: mtime,
		Dir:   rawTree(children...),
	}
}

// ---- WithEntry / WithoutEntry ----

func TestWithEntryCOW(t *testing.T) {
	a := mkFile("a", "A", 0o644, 1)
	b := mkFile("b", "B", 0o644, 1)
	root := rawTree(a, b)

	c := mkFile("c", "C", 0o644, 2)
	nr := root.WithEntry("c", c)

	if nr == root {
		t.Fatal("WithEntry must return a new *Tree, not the receiver")
	}
	if len(root.entries) != 2 {
		t.Fatalf("original tree mutated: has %d entries, want 2", len(root.entries))
	}
	if _, ok := root.Lookup("c"); ok {
		t.Fatal("original tree gained entry c")
	}
	got, ok := nr.Lookup("c")
	if !ok || got != c {
		t.Fatalf("new tree Lookup(c) = %v, %v; want the inserted entry", got, ok)
	}
	ga, ok := nr.Lookup("a")
	if !ok || ga != a {
		t.Fatal("untouched entry a must keep its original *Entry pointer (structural sharing)")
	}
	if gb, _ := nr.Lookup("b"); gb != b {
		t.Fatal("untouched entry b must keep its original *Entry pointer")
	}

	// Overwriting an existing name must leave the original untouched.
	a2 := mkFile("a", "A2", 0o755, 3)
	nr2 := root.WithEntry("a", a2)
	oldA, _ := root.Lookup("a")
	if oldA != a || oldA.Mode != 0o644 {
		t.Fatal("overwrite mutated the original entry")
	}
	newA, _ := nr2.Lookup("a")
	if newA != a2 {
		t.Fatal("overwritten entry not stored in the new tree")
	}
	if nb, _ := nr2.Lookup("b"); nb != b {
		t.Fatal("sibling entry b must still be shared after overwrite")
	}
	if names, want := nr2.Names(), []string{"a", "b"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("Names() = %v, want %v", names, want)
	}
}

func TestWithoutEntryCOW(t *testing.T) {
	a := mkFile("a", "A", 0o644, 1)
	b := mkFile("b", "B", 0o644, 1)
	root := rawTree(a, b)

	nr := root.WithoutEntry("b")
	if nr == root {
		t.Fatal("WithoutEntry must return a new *Tree, not the receiver")
	}
	if _, ok := root.Lookup("b"); !ok {
		t.Fatal("original tree lost entry b")
	}
	if _, ok := nr.Lookup("b"); ok {
		t.Fatal("new tree still contains entry b")
	}
	if ga, _ := nr.Lookup("a"); ga != a {
		t.Fatal("untouched entry a must keep its original *Entry pointer")
	}
	if len(root.entries) != 2 {
		t.Fatalf("original tree mutated: has %d entries, want 2", len(root.entries))
	}

	// Removing a missing name is a no-op on the content.
	nm := root.WithoutEntry("missing")
	if nm == root {
		t.Fatal("WithoutEntry should still return a fresh tree")
	}
	if !reflect.DeepEqual(nm.Names(), []string{"a", "b"}) {
		t.Fatalf("Names() after removing missing = %v", nm.Names())
	}
	if ga, _ := nm.Lookup("a"); ga != a {
		t.Fatal("untouched entry a must keep its original *Entry pointer")
	}
}

// ---- MutateParent ----

func TestMutateParentDeepCOW(t *testing.T) {
	keepB := mkFile("keep.txt", "keep", 0o640, 20)
	oldB := mkDir("b", 0o700, 222, keepB, mkFile("old.txt", "old", 0o644, 21))
	oldA := mkDir("a", 0o750, 111, oldB, mkFile("sibling.txt", "sib", 0o600, 22))
	oldZ := mkDir("z", 0o755, 333, mkFile("z.txt", "z", 0o644, 23))
	root := rawTree(oldA, oldZ)

	newFile := mkFile("new.txt", "new", 0o644, 1000)
	newRoot, err := MutateParent(root, []string{"a", "b"}, 1000, false, func(p *Tree) (*Tree, error) {
		nt := p.clone()
		nt.entries["new.txt"] = newFile
		return nt, nil
	})
	if err != nil {
		t.Fatalf("MutateParent: %v", err)
	}
	if newRoot == root {
		t.Fatal("MutateParent must return a new root")
	}

	// The original tree and every node in it are untouched.
	if _, ok := oldB.Dir.Lookup("new.txt"); ok {
		t.Fatal("original directory was mutated in place")
	}
	if oldA.Mtime != 111 || oldB.Mtime != 222 || oldA.Mode != 0o750 || oldB.Mode != 0o700 {
		t.Fatal("original ancestor entry was mutated in place")
	}
	if len(root.entries) != 2 {
		t.Fatalf("original root mutated: %d entries", len(root.entries))
	}

	// Sibling subtree outside the path is shared, not copied.
	nz, ok := newRoot.Lookup("z")
	if !ok || nz != oldZ {
		t.Fatal("sibling z must be the same *Entry pointer (structural sharing)")
	}

	// Path nodes are copied and their mtimes refreshed; modes are preserved.
	na, ok := newRoot.Lookup("a")
	if !ok {
		t.Fatal("new root lost a")
	}
	if na == oldA {
		t.Fatal("path node a must be a fresh *Entry copy")
	}
	if na.Mode != 0o750 {
		t.Fatalf("a mode = %o, want preserved 0750", na.Mode)
	}
	if na.Mtime != 1000 {
		t.Fatalf("a mtime = %d, want refreshed 1000", na.Mtime)
	}
	if na.Dir == oldA.Dir {
		t.Fatal("a.Dir must be a fresh *Tree")
	}
	nsib, ok := na.Dir.Lookup("sibling.txt")
	if !ok || nsib.Mode != 0o600 || nsib.Mtime != 22 {
		t.Fatal("untouched sibling file lost its mode/mtime")
	}
	nb, ok := na.Dir.Lookup("b")
	if !ok {
		t.Fatal("new a lost b")
	}
	if nb == oldB {
		t.Fatal("path node b must be a fresh *Entry copy")
	}
	if nb.Mode != 0o700 || nb.Mtime != 1000 {
		t.Fatalf("b mode/mtime = %o/%d, want 0700/1000", nb.Mode, nb.Mtime)
	}
	if nkeep, _ := nb.Dir.Lookup("keep.txt"); nkeep != keepB {
		t.Fatal("untouched file keep.txt must keep its original *Entry pointer")
	}
	if nnew, _ := nb.Dir.Lookup("new.txt"); nnew != newFile {
		t.Fatal("new file entry not present in the copied directory")
	}
}

func TestMutateParentRoot(t *testing.T) {
	root := rawTree(mkFile("a", "A", 0o644, 1))
	added := mkFile("b", "B", 0o644, 2)
	called := false
	nr, err := MutateParent(root, nil, 999, false, func(p *Tree) (*Tree, error) {
		called = true
		if p != root {
			t.Fatal("fn must receive the root tree itself when dirParts is empty")
		}
		nt := p.clone()
		nt.entries["b"] = added
		return nt, nil
	})
	if err != nil {
		t.Fatalf("MutateParent(root): %v", err)
	}
	if !called {
		t.Fatal("fn was not called")
	}
	if _, ok := root.Lookup("b"); ok {
		t.Fatal("original root mutated")
	}
	if got, _ := nr.Lookup("b"); got != added {
		t.Fatal("returned tree missing new entry")
	}
	// An explicit empty slice behaves the same as nil.
	called = false
	if _, err := MutateParent(root, []string{}, 1, false, func(p *Tree) (*Tree, error) {
		called = true
		return p, nil
	}); err != nil || !called {
		t.Fatalf("empty dirParts: called=%v err=%v", called, err)
	}
}

func TestMutateParentCreatesMissingDirs(t *testing.T) {
	keep := mkFile("keep", "K", 0o644, 1)
	root := rawTree(keep)
	leaf := mkFile("f.txt", "F", 0o600, 500)
	nr, err := MutateParent(root, []string{"x", "y", "z"}, 500, true, func(p *Tree) (*Tree, error) {
		nt := p.clone()
		nt.entries["f.txt"] = leaf
		return nt, nil
	})
	if err != nil {
		t.Fatalf("MutateParent(create=true): %v", err)
	}
	if len(root.entries) != 1 {
		t.Fatal("original root mutated")
	}
	nx, ok := nr.Lookup("x")
	if !ok || nx.Type != TypeDir || nx.Mode != 0o755 || nx.Mtime != 500 {
		t.Fatalf("created dir x = %+v, want dir 0755 mtime 500", nx)
	}
	ny, ok := nx.Dir.Lookup("y")
	if !ok || ny.Type != TypeDir || ny.Mode != 0o755 || ny.Mtime != 500 {
		t.Fatalf("created dir y = %+v, want dir 0755 mtime 500", ny)
	}
	nz, ok := ny.Dir.Lookup("z")
	if !ok || nz.Type != TypeDir || nz.Mode != 0o755 || nz.Mtime != 500 {
		t.Fatalf("created dir z = %+v, want dir 0755 mtime 500", nz)
	}
	if got, _ := nz.Dir.Lookup("f.txt"); got != leaf {
		t.Fatal("fn result not attached to the created leaf directory")
	}
	if got, _ := nr.Lookup("keep"); got != keep {
		t.Fatal("untouched root entry keep must be shared")
	}

	// Missing directories are an error when create=false.
	if out, err := MutateParent(root, []string{"x"}, 1, false, func(p *Tree) (*Tree, error) {
		return p, nil
	}); !errors.Is(err, ErrNotFound) || out != nil {
		t.Fatalf("missing parent with create=false: out=%v err=%v, want ErrNotFound", out, err)
	}
	// Deeper missing component below an existing directory.
	withA := rawTree(mkDir("a", 0o755, 1))
	if _, err := MutateParent(withA, []string{"a", "missing"}, 1, false, func(p *Tree) (*Tree, error) {
		return p, nil
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deeper missing parent: err=%v, want ErrNotFound", err)
	}
}

func TestMutateParentErrors(t *testing.T) {
	root := rawTree(
		mkFile("f", "F", 0o644, 1),
		mkDir("d", 0o755, 1),
		mkSymlink("sl", "d"),
	)

	// Parent component is a file.
	if _, err := MutateParent(root, []string{"f"}, 1, true, func(p *Tree) (*Tree, error) {
		return p, nil
	}); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("file as parent: err=%v, want ErrInvalidPath", err)
	}
	// Parent component is a symlink (mutation never follows symlinks).
	if _, err := MutateParent(root, []string{"sl"}, 1, true, func(p *Tree) (*Tree, error) {
		return p, nil
	}); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("symlink as parent: err=%v, want ErrInvalidPath", err)
	}
	// fn error is propagated and the original tree is untouched.
	boom := errors.New("boom")
	if _, err := MutateParent(root, []string{"d"}, 1, false, func(p *Tree) (*Tree, error) {
		return nil, boom
	}); !errors.Is(err, boom) {
		t.Fatalf("fn error: got %v, want boom", err)
	}
	if len(root.entries) != 3 {
		t.Fatal("original tree mutated after fn error")
	}
}

func TestMutateParentCopyEntryKeepsOriginal(t *testing.T) {
	orig := mkFile("script.sh", "#!/bin/sh", 0o644, 10)
	root := rawTree(orig)
	nr, err := MutateParent(root, nil, 20, false, func(p *Tree) (*Tree, error) {
		e, ok := p.Lookup("script.sh")
		if !ok {
			t.Fatal("script.sh missing")
		}
		ne := *e // copy the Entry before editing it
		ne.Mode = 0o755
		ne.Mtime = 20
		nt := p.clone()
		nt.entries["script.sh"] = &ne
		return nt, nil
	})
	if err != nil {
		t.Fatalf("MutateParent: %v", err)
	}
	if orig.Mode != 0o644 || orig.Mtime != 10 {
		t.Fatalf("original entry mutated: mode=%o mtime=%d", orig.Mode, orig.Mtime)
	}
	got, _ := nr.Lookup("script.sh")
	if got == orig {
		t.Fatal("edited entry must be a copy, not the shared pointer")
	}
	if got.Mode != 0o755 || got.Mtime != 20 || got.ContentHash != "#!/bin/sh" {
		t.Fatalf("copied entry = %+v", got)
	}
}

// ---- concurrency: immutable snapshots are safe to share ----

func TestCOWConcurrentReadersSeeOldRoot(t *testing.T) {
	base := rawTree(mkDir("a", 0o755, 10, mkDir("b", 0o755, 10, mkFile("c.txt", "v0", 0o644, 10))))
	const readers = 8
	const readsPerReader = 2000
	const writes = 200

	var wg sync.WaitGroup
	errCh := make(chan error, readers+1)

	for r := 0; r < readers; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < readsPerReader; i++ {
				e, ok := lookupParts(base, []string{"a", "b", "c.txt"})
				if !ok || e.ContentHash != "v0" {
					errCh <- fmt.Errorf("reader saw old root change: ok=%v entry=%+v", ok, e)
					return
				}
			}
		}()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < writes; i++ {
			ver := fmt.Sprintf("v%d", i+1)
			mt := int64(i + 1)
			nr, err := MutateParent(base, []string{"a", "b"}, mt, false, func(p *Tree) (*Tree, error) {
				nt := p.clone()
				nt.entries["c.txt"] = mkFile("c.txt", ver, 0o644, mt)
				return nt, nil
			})
			if err != nil {
				errCh <- fmt.Errorf("writer: %w", err)
				return
			}
			got, ok := lookupParts(nr, []string{"a", "b", "c.txt"})
			if !ok || got.ContentHash != ver {
				errCh <- fmt.Errorf("new root has %+v, want %s", got, ver)
				return
			}
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	e, ok := lookupParts(base, []string{"a", "b", "c.txt"})
	if !ok || e.ContentHash != "v0" {
		t.Fatalf("base root changed after concurrent writes: %+v", e)
	}
}
