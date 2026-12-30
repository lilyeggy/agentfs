package core

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"agentfs/pkg/storage"
)

func branchTestCount(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("count query %q: %v", query, err)
	}
	return n
}

func branchInfoOf(t *testing.T, m *Manager, id, name string) BranchInfo {
	t.Helper()
	list, err := m.ListBranches(id)
	if err != nil {
		t.Fatalf("ListBranches: %v", err)
	}
	for _, b := range list {
		if b.Name == name {
			return b
		}
	}
	t.Fatalf("branch %s not found in %+v", name, list)
	return BranchInfo{}
}

func readString(t *testing.T, m *Manager, id, branch, rel string) string {
	t.Helper()
	br, err := m.Branch(id, branch)
	if err != nil {
		t.Fatalf("Branch(%s,%s): %v", id, branch, err)
	}
	data, _, err := br.Read(rel)
	if err != nil {
		t.Fatalf("read %s on %s: %v", rel, branch, err)
	}
	return string(data)
}

func TestMergeText3EdgeCases(t *testing.T) {
	mustMerge := func(base, ours, theirs, want string) {
		t.Helper()
		got, ok := mergeText3([]byte(base), []byte(ours), []byte(theirs))
		if !ok {
			t.Fatalf("mergeText3(%q,%q,%q) unexpectedly failed", base, ours, theirs)
		}
		if string(got) != want {
			t.Fatalf("mergeText3(%q,%q,%q) = %q, want %q", base, ours, theirs, got, want)
		}
	}
	mustConflict := func(base, ours, theirs []byte) {
		t.Helper()
		if got, ok := mergeText3(base, ours, theirs); ok {
			t.Fatalf("mergeText3 unexpectedly succeeded with %q", got)
		}
	}

	// Unchanged roundtrip, including missing trailing newline and empty files.
	for _, s := range []string{"", "a", "a\n", "a\nb", "a\nb\n", "\n\n"} {
		mustMerge(s, s, s, s)
	}
	// Single-sided changes and newline-sensitive edits.
	mustMerge("a\nb\n", "a\nB\n", "a\nb\n", "a\nB\n")
	mustMerge("a\nb", "a\nb\n", "a\nb", "a\nb\n")
	// Non-overlapping edits (including adjacent lines) and insertions.
	baseLines := make([]string, 30)
	oursLines := make([]string, 30)
	theirsLines := make([]string, 30)
	for i := range baseLines {
		baseLines[i] = fmt.Sprintf("line%02d\n", i+1)
		oursLines[i] = baseLines[i]
		theirsLines[i] = baseLines[i]
	}
	oursLines[1] = "line02-ours\n"
	theirsLines[19] = "line20-theirs\n"
	mustMerge(strings.Join(baseLines, ""), strings.Join(oursLines, ""), strings.Join(theirsLines, ""), strings.Join(func() []string {
		out := append([]string(nil), baseLines...)
		out[1] = "line02-ours\n"
		out[19] = "line20-theirs\n"
		return out
	}(), ""))
	mustMerge("a\nb\nc\n", "A\nb\nc\n", "a\nB\nc\n", "A\nB\nc\n")
	mustMerge("a\nb\n", "x\na\nb\n", "a\nb\ny\n", "x\na\nb\ny\n")
	// Identical edits on both sides are applied once.
	mustMerge("a\nb\nc\n", "a\nX\nc\n", "a\nX\nc\n", "a\nX\nc\n")

	// Conflicts: same line, different insert at same point, overlap, caps.
	mustConflict([]byte("a\nb\nc\n"), []byte("a\nB1\nc\n"), []byte("a\nB2\nc\n"))
	mustConflict([]byte("a\n"), []byte("x\na\n"), []byte("y\na\n"))
	mustConflict([]byte("a\nb\nc\nd\ne\n"), []byte("a\nX\nd\ne\n"), []byte("a\nY\nc\nd\ne\n"))
	bigBase := make([]string, 2000)
	bigOurs := make([]string, 2000)
	for i := range bigBase {
		bigBase[i] = fmt.Sprintf("base-%04d\n", i)
		bigOurs[i] = fmt.Sprintf("ours-%04d\n", i)
	}
	mustConflict([]byte(strings.Join(bigBase, "")), []byte(strings.Join(bigOurs, "")), []byte(strings.Join(bigBase, "")))
	// Ineligible inputs: >1MiB, invalid UTF-8, NUL.
	big := bytes.Repeat([]byte("a"), (1<<20)+1)
	mustConflict(big, append(append([]byte(nil), big...), 'x'), append(append([]byte(nil), big...), 'y'))
	mustConflict([]byte{0xff, 0x01}, []byte{0xff, 0x02}, []byte{0xff, 0x03})
	mustConflict([]byte("a\x00b"), []byte("a\x00c"), []byte("a\x00d"))
}

func TestBranchForkIsolationAndZeroWrites(t *testing.T) {
	m, dbPath := openTestManager(t)
	if _, err := m.CreateWorkspace("w1", []string{"ro"}); err != nil {
		t.Fatal(err)
	}
	bigData := deterministicData(11, 2<<20)
	if _, err := m.Write("w1", "data/big.bin", bigData, WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Write("w1", "a/b/c.txt", []byte("main-c"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Write("w1", "shared.txt", []byte("main-shared"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}

	db := openTestSQL(t, dbPath)
	beforeObjects := branchTestCount(t, db, `SELECT COUNT(*) FROM objects WHERE ns = 'w1'`)
	beforeBranches := branchTestCount(t, db, `SELECT COUNT(*) FROM branches WHERE ns = 'w1'`)
	mainBefore := branchInfoOf(t, m, "w1", BranchMain)

	info, err := m.ForkBranch("w1", "agent-a", BranchMain)
	if err != nil {
		t.Fatalf("ForkBranch agent-a: %v", err)
	}
	if info.Name != "agent-a" || info.Head != mainBefore.Head || info.Generation != mainBefore.Generation || info.TreeHash != mainBefore.TreeHash {
		t.Fatalf("fork info = %+v, main = %+v", info, mainBefore)
	}
	if got := branchTestCount(t, db, `SELECT COUNT(*) FROM objects WHERE ns = 'w1'`); got != beforeObjects {
		t.Fatalf("fork wrote objects: before=%d after=%d", beforeObjects, got)
	}
	if got := branchTestCount(t, db, `SELECT COUNT(*) FROM branches WHERE ns = 'w1'`); got != beforeBranches+1 {
		t.Fatalf("branches rows = %d, want %d", got, beforeBranches+1)
	}
	var rowHead string
	if err := db.QueryRow(`SELECT head FROM branches WHERE ns = 'w1' AND name = 'agent-a'`).Scan(&rowHead); err != nil || rowHead != mainBefore.Head {
		t.Fatalf("agent-a row head=%q err=%v want=%q", rowHead, err, mainBefore.Head)
	}

	// Slash names and forking from another branch or from a commit hash are
	// all O(1) and write no objects.
	infoB, err := m.ForkBranch("w1", "agent/b", "agent-a")
	if err != nil {
		t.Fatalf("ForkBranch agent/b: %v", err)
	}
	if infoB.Head != mainBefore.Head || infoB.Generation != mainBefore.Generation || infoB.TreeHash != mainBefore.TreeHash {
		t.Fatalf("agent/b info = %+v", infoB)
	}
	fromCommit, err := m.ForkBranch("w1", "from-commit", mainBefore.Head)
	if err != nil {
		t.Fatalf("ForkBranch from commit hash: %v", err)
	}
	if fromCommit.Head != mainBefore.Head || fromCommit.Generation != mainBefore.Generation || fromCommit.TreeHash != mainBefore.TreeHash {
		t.Fatalf("from-commit info = %+v", fromCommit)
	}
	if got := branchTestCount(t, db, `SELECT COUNT(*) FROM objects WHERE ns = 'w1'`); got != beforeObjects {
		t.Fatalf("O(1) forks wrote objects: before=%d after=%d", beforeObjects, got)
	}

	// Name validation and errors.
	invalidNames := []string{"", "bad name", "/lead", "trail/", "a//b", "a..b", strings.Repeat("a", 129)}
	for _, name := range invalidNames {
		_, err := m.ForkBranch("w1", name, BranchMain)
		wantErr(t, err, 400, "invalid_branch_name")
	}
	_, err = m.ForkBranch("w1", "agent-a", BranchMain)
	wantErr(t, err, 409, "branch_exists")
	_, err = m.ForkBranch("w1", "nope", "missing-source")
	wantErr(t, err, 404, "branch_not_found")
	_, err = m.Branch("w1", "bad name")
	wantErr(t, err, 400, "invalid_branch_name")
	_, err = m.Branch("w1", "missing")
	wantErr(t, err, 404, "branch_not_found")

	list, err := m.ListBranches("w1")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, b := range list {
		names = append(names, b.Name)
	}
	if got := strings.Join(names, ","); got != "agent-a,agent/b,from-commit,main" {
		t.Fatalf("branch names = %s", got)
	}

	// Branch writes are isolated from main and from sibling branches.
	brA, err := m.Branch("w1", "agent-a")
	if err != nil {
		t.Fatal(err)
	}
	brB, err := m.Branch("w1", "agent/b")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := brA.Write("agent-a.txt", []byte("A-file"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := brA.Write("shared.txt", []byte("A-shared"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := brA.Write("a/b/c.txt", []byte("A-c"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := brA.Move("agent-a.txt", "moved/a.txt", false); err != nil {
		t.Fatal(err)
	}
	if _, err := brB.Write("shared.txt", []byte("B-shared"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := brB.Write("agent-b.txt", []byte("B-file"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}

	if got := readString(t, m, "w1", BranchMain, "shared.txt"); got != "main-shared" {
		t.Fatalf("main shared = %q", got)
	}
	if got := readString(t, m, "w1", BranchMain, "a/b/c.txt"); got != "main-c" {
		t.Fatalf("main c = %q", got)
	}
	if got := readString(t, m, "w1", BranchMain, "data/big.bin"); !bytes.Equal([]byte(got), bigData) {
		t.Fatalf("main big changed")
	}
	if _, _, err := m.Read("w1", "moved/a.txt"); err == nil {
		t.Fatal("main should not see agent-a moved file")
	}
	if got := readString(t, m, "w1", "agent-a", "shared.txt"); got != "A-shared" {
		t.Fatalf("agent-a shared = %q", got)
	}
	if got := readString(t, m, "w1", "agent-a", "a/b/c.txt"); got != "A-c" {
		t.Fatalf("agent-a c = %q", got)
	}
	if got := readString(t, m, "w1", "agent-a", "moved/a.txt"); got != "A-file" {
		t.Fatalf("agent-a moved = %q", got)
	}
	if got := readString(t, m, "w1", "agent/b", "shared.txt"); got != "B-shared" {
		t.Fatalf("agent/b shared = %q", got)
	}
	if got := readString(t, m, "w1", "agent/b", "agent-b.txt"); got != "B-file" {
		t.Fatalf("agent/b file = %q", got)
	}
	// agent/b was forked before agent-a's writes, so it must not see them.
	if _, _, err := brB.Read("moved/a.txt"); err == nil {
		t.Fatal("agent/b should not see agent-a changes")
	}
	if _, _, err := brA.Read("agent-b.txt"); err == nil {
		t.Fatal("agent-a should not see agent/b changes")
	}

	// readonly_prefixes apply to every branch.
	_, err = brA.Write("ro/x.txt", []byte("x"), WriteOptions{})
	wantErr(t, err, 403, "readonly_prefix")
	_, err = brB.Write("ro/x.txt", []byte("x"), WriteOptions{})
	wantErr(t, err, 403, "readonly_prefix")

	// Main metadata was not overwritten by branch writes.
	metaObj, ok, err := m.Store().GetObject("w1", storage.MetaHash)
	if err != nil || !ok {
		t.Fatalf("get meta ok=%v err=%v", ok, err)
	}
	var meta wsMeta
	if err := json.Unmarshal(metaObj.Data, &meta); err != nil {
		t.Fatal(err)
	}
	if meta.Head != mainBefore.Head || meta.Generation != mainBefore.Generation || meta.TreeHash != mainBefore.TreeHash {
		t.Fatalf("wsMeta changed by branch writes: %+v, main before=%+v", meta, mainBefore)
	}
	mainAfter := branchInfoOf(t, m, "w1", BranchMain)
	if mainAfter != mainBefore {
		t.Fatalf("main changed by branch writes: before=%+v after=%+v", mainBefore, mainAfter)
	}

	// Deleting a branch checks CAS, forbids main, and invalidates handles.
	err = m.DeleteBranch("w1", BranchMain, "")
	wantErr(t, err, 409, "branch_delete_forbidden")
	err = m.DeleteBranch("w1", "missing", "")
	wantErr(t, err, 404, "branch_not_found")
	bInfo := branchInfoOf(t, m, "w1", "agent/b")
	err = m.DeleteBranch("w1", "agent/b", "wrong-head")
	wantErr(t, err, 409, "branch_head_moved")
	if got := branchInfoOf(t, m, "w1", "agent/b"); got.Head != bInfo.Head {
		t.Fatalf("branch moved despite failed delete: %+v", got)
	}
	objectsBeforeDelete := branchTestCount(t, db, `SELECT COUNT(*) FROM objects WHERE ns = 'w1'`)
	if err := m.DeleteBranch("w1", "agent/b", bInfo.Head); err != nil {
		t.Fatalf("DeleteBranch: %v", err)
	}
	if got := branchTestCount(t, db, `SELECT COUNT(*) FROM objects WHERE ns = 'w1'`); got != objectsBeforeDelete {
		t.Fatalf("DeleteBranch removed objects: before=%d after=%d", objectsBeforeDelete, got)
	}
	if _, _, err := brB.Read("agent-b.txt"); err == nil {
		t.Fatal("deleted branch handle should fail")
	} else {
		wantErr(t, err, 404, "branch_not_found")
	}
	if _, err := brB.Write("late.txt", []byte("x"), WriteOptions{}); err == nil {
		t.Fatal("write to deleted branch should fail")
	} else {
		wantErr(t, err, 404, "branch_not_found")
	}
	if got := readString(t, m, "w1", "agent-a", "shared.txt"); got != "A-shared" {
		t.Fatalf("agent-a affected by deleting sibling: %q", got)
	}
}

func TestBranchMergeLoopAndFastForward(t *testing.T) {
	m, dbPath := openTestManager(t)
	if _, err := m.CreateWorkspace("w1", nil); err != nil {
		t.Fatal(err)
	}
	lines := make([]string, 25)
	for i := 1; i <= 25; i++ {
		lines[i-1] = fmt.Sprintf("line%02d\n", i)
	}
	base := strings.Join(lines, "")
	aContent := strings.Replace(base, "line02\n", "line02-A\n", 1)
	bContent := strings.Replace(base, "line20\n", "line20-B\n", 1)
	if _, err := m.Write("w1", "src/a.go", []byte(base), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Write("w1", "old.txt", []byte("old\n"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Write("w1", "keep.txt", []byte("keep\n"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ForkBranch("w1", "agent-a", BranchMain); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ForkBranch("w1", "agent-b", BranchMain); err != nil {
		t.Fatal(err)
	}
	// Advance main so the first merge is a real three-way merge, not a
	// fast-forward.
	if _, err := m.Write("w1", "main.txt", []byte("main\n"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	mainBeforeMerge := branchInfoOf(t, m, "w1", BranchMain)
	aHead := branchInfoOf(t, m, "w1", "agent-a").Head
	bHead := branchInfoOf(t, m, "w1", "agent-b").Head

	brA, err := m.Branch("w1", "agent-a")
	if err != nil {
		t.Fatal(err)
	}
	brB, err := m.Branch("w1", "agent-b")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := brA.Write("src/a.go", []byte(aContent), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := brA.Write("a.txt", []byte("a\n"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	aHead = branchInfoOf(t, m, "w1", "agent-a").Head
	if _, err := brB.Write("src/a.go", []byte(bContent), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := brB.Write("b.txt", []byte("b\n"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := brB.Delete("old.txt", false); err != nil {
		t.Fatal(err)
	}
	bHead = branchInfoOf(t, m, "w1", "agent-b").Head

	resA, err := m.MergeBranch("w1", "agent-a", BranchMain, mainBeforeMerge.Head)
	if err != nil {
		t.Fatalf("merge A: %v", err)
	}
	if !resA.Merged || resA.Head == mainBeforeMerge.Head || resA.Head != branchInfoOf(t, m, "w1", BranchMain).Head {
		t.Fatalf("merge A result = %+v", resA)
	}
	if got := readString(t, m, "w1", BranchMain, "src/a.go"); got != aContent {
		t.Fatalf("main a.go after A merge = %q", got)
	}
	if got := readString(t, m, "w1", BranchMain, "a.txt"); got != "a\n" {
		t.Fatalf("main a.txt = %q", got)
	}
	if got := readString(t, m, "w1", BranchMain, "old.txt"); got != "old\n" {
		t.Fatalf("old.txt changed too early: %q", got)
	}
	obj, ok, err := m.Store().GetObject("w1", resA.Head)
	if err != nil || !ok || obj.Kind != storage.KindCommit {
		t.Fatalf("merge commit object ok=%v err=%v", ok, err)
	}
	var coA commitObj
	if err := json.Unmarshal(obj.Data, &coA); err != nil {
		t.Fatal(err)
	}
	if coA.Parent != mainBeforeMerge.Head || coA.MergeParent != aHead {
		t.Fatalf("merge A commit = %+v, want parent=%s merge_parent=%s", coA, mainBeforeMerge.Head, aHead)
	}

	resB, err := m.MergeBranch("w1", "agent-b", BranchMain, resA.Head)
	if err != nil {
		t.Fatalf("merge B: %v", err)
	}
	if !resB.Merged || resB.Head == resA.Head {
		t.Fatalf("merge B result = %+v", resB)
	}
	gotA := readString(t, m, "w1", BranchMain, "src/a.go")
	if !strings.Contains(gotA, "line02-A\n") || !strings.Contains(gotA, "line20-B\n") {
		t.Fatalf("main a.go missing merged lines:\n%s", gotA)
	}
	if got := readString(t, m, "w1", BranchMain, "b.txt"); got != "b\n" {
		t.Fatalf("main b.txt = %q", got)
	}
	if got := readString(t, m, "w1", BranchMain, "main.txt"); got != "main\n" {
		t.Fatalf("main.txt = %q", got)
	}
	if _, _, err := m.Read("w1", "old.txt"); err == nil {
		t.Fatal("old.txt should be deleted after B merge")
	} else {
		wantErr(t, err, 404, "not_found")
	}
	obj, ok, err = m.Store().GetObject("w1", resB.Head)
	if err != nil || !ok {
		t.Fatalf("merge B commit ok=%v err=%v", ok, err)
	}
	var coB commitObj
	if err := json.Unmarshal(obj.Data, &coB); err != nil {
		t.Fatal(err)
	}
	if coB.Parent != resA.Head || coB.MergeParent != bHead {
		t.Fatalf("merge B commit = %+v, want parent=%s merge_parent=%s", coB, resA.Head, bHead)
	}

	// Second merge of A after new work on A must not treat already-merged
	// changes as conflicts.
	if _, err := brA.Write("a2.txt", []byte("a2\n"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	a2Head := branchInfoOf(t, m, "w1", "agent-a").Head
	resA2, err := m.MergeBranch("w1", "agent-a", BranchMain, resB.Head)
	if err != nil {
		t.Fatalf("second merge A: %v", err)
	}
	if !resA2.Merged {
		t.Fatalf("second merge A result = %+v", resA2)
	}
	if got := readString(t, m, "w1", BranchMain, "a2.txt"); got != "a2\n" {
		t.Fatalf("main a2.txt = %q", got)
	}
	gotA = readString(t, m, "w1", BranchMain, "src/a.go")
	if !strings.Contains(gotA, "line02-A\n") || !strings.Contains(gotA, "line20-B\n") {
		t.Fatalf("second merge lost line changes:\n%s", gotA)
	}
	obj, ok, err = m.Store().GetObject("w1", resA2.Head)
	if err != nil || !ok {
		t.Fatalf("second merge commit ok=%v err=%v", ok, err)
	}
	var coA2 commitObj
	if err := json.Unmarshal(obj.Data, &coA2); err != nil {
		t.Fatal(err)
	}
	if coA2.Parent != resB.Head || coA2.MergeParent != a2Head {
		t.Fatalf("second merge A commit = %+v", coA2)
	}

	// Immediate re-merge is a no-op with no new commit.
	db := openTestSQL(t, dbPath)
	commitCountBefore := branchTestCount(t, db, `SELECT COUNT(*) FROM objects WHERE ns = 'w1' AND kind = 'commit'`)
	mainBeforeNoop := branchInfoOf(t, m, "w1", BranchMain)
	noop, err := m.MergeBranch("w1", "agent-a", BranchMain, "")
	if err != nil {
		t.Fatalf("no-op merge: %v", err)
	}
	if noop.Merged || noop.Head != mainBeforeNoop.Head || noop.Generation != mainBeforeNoop.Generation {
		t.Fatalf("no-op result = %+v, main=%+v", noop, mainBeforeNoop)
	}
	if got := branchTestCount(t, db, `SELECT COUNT(*) FROM objects WHERE ns = 'w1' AND kind = 'commit'`); got != commitCountBefore {
		t.Fatalf("no-op merge wrote a commit: before=%d after=%d", commitCountBefore, got)
	}

	// Fast-forward and no-op on a separate workspace.
	if _, err := m.CreateWorkspace("w2", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Write("w2", "base.txt", []byte("base\n"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	w2Main0 := branchInfoOf(t, m, "w2", BranchMain)
	if _, err := m.ForkBranch("w2", "ff", BranchMain); err != nil {
		t.Fatal(err)
	}
	brFF, err := m.Branch("w2", "ff")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := brFF.Write("ff.txt", []byte("ff\n"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	ffInfo := branchInfoOf(t, m, "w2", "ff")
	ffCommitBefore := branchTestCount(t, db, `SELECT COUNT(*) FROM objects WHERE ns = 'w2' AND kind = 'commit'`)
	ff, err := m.MergeBranch("w2", "ff", BranchMain, "")
	if err != nil {
		t.Fatalf("fast-forward merge: %v", err)
	}
	if !ff.Merged || !ff.FastForward || ff.Head != ffInfo.Head || ff.Generation != ffInfo.Generation {
		t.Fatalf("fast-forward result = %+v, ff=%+v", ff, ffInfo)
	}
	mainFF := branchInfoOf(t, m, "w2", BranchMain)
	if mainFF.Head != ffInfo.Head || mainFF.Generation != ffInfo.Generation || mainFF.TreeHash != ffInfo.TreeHash {
		t.Fatalf("main after fast-forward = %+v, ff=%+v", mainFF, ffInfo)
	}
	if got := readString(t, m, "w2", BranchMain, "ff.txt"); got != "ff\n" {
		t.Fatalf("main ff.txt = %q", got)
	}
	if got := branchTestCount(t, db, `SELECT COUNT(*) FROM objects WHERE ns = 'w2' AND kind = 'commit'`); got != ffCommitBefore {
		t.Fatalf("fast-forward wrote a commit: before=%d after=%d", ffCommitBefore, got)
	}
	w2MetaObj, ok, err := m.Store().GetObject("w2", storage.MetaHash)
	if err != nil || !ok {
		t.Fatalf("w2 meta ok=%v err=%v", ok, err)
	}
	var w2Meta wsMeta
	if err := json.Unmarshal(w2MetaObj.Data, &w2Meta); err != nil {
		t.Fatal(err)
	}
	if w2Meta.Head != ffInfo.Head || w2Meta.Generation != ffInfo.Generation || w2Meta.TreeHash != ffInfo.TreeHash || w2Meta.ParentCommit != w2Main0.Head {
		t.Fatalf("w2 meta after fast-forward = %+v", w2Meta)
	}
	noopFF, err := m.MergeBranch("w2", "ff", BranchMain, "")
	if err != nil {
		t.Fatalf("no-op re-merge: %v", err)
	}
	if noopFF.Merged || noopFF.Head != ffInfo.Head || noopFF.Generation != ffInfo.Generation {
		t.Fatalf("no-op re-merge result = %+v", noopFF)
	}
	if got := branchTestCount(t, db, `SELECT COUNT(*) FROM objects WHERE ns = 'w2' AND kind = 'commit'`); got != ffCommitBefore {
		t.Fatalf("no-op re-merge wrote a commit: before=%d after=%d", ffCommitBefore, got)
	}

	// expected_dst_head mismatch rejects the merge without moving anything.
	if _, err := m.ForkBranch("w2", "expected", BranchMain); err != nil {
		t.Fatal(err)
	}
	brExp, _ := m.Branch("w2", "expected")
	if _, err := brExp.Write("expected.txt", []byte("x"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	err = func() error {
		_, err := m.MergeBranch("w2", "expected", BranchMain, "wrong-head")
		return err
	}()
	wantErr(t, err, 409, "branch_head_moved")
	if got := branchInfoOf(t, m, "w2", BranchMain).Head; got != ffInfo.Head {
		t.Fatalf("main moved after expected mismatch: %s", got)
	}
	_, err = m.MergeBranch("w2", "missing", BranchMain, "")
	wantErr(t, err, 404, "branch_not_found")
	_, err = m.MergeBranch("w2", "ff", "missing-dst", "")
	wantErr(t, err, 404, "branch_not_found")
	_, err = m.MergeBranch("w2", "bad name", BranchMain, "")
	wantErr(t, err, 400, "invalid_branch_name")
}

func assertMergeConflict(t *testing.T, m *Manager, db *sql.DB, id, src, dst string, want []Conflict) {
	t.Helper()
	before := branchInfoOf(t, m, id, dst)
	objBefore := branchTestCount(t, db, `SELECT COUNT(*) FROM objects WHERE ns = ?`, id)
	commitBefore := branchTestCount(t, db, `SELECT COUNT(*) FROM objects WHERE ns = ? AND kind = 'commit'`, id)
	var metaBefore []byte
	if err := db.QueryRow(`SELECT data FROM objects WHERE ns = ? AND hash = ?`, id, storage.MetaHash).Scan(&metaBefore); err != nil {
		t.Fatalf("meta before: %v", err)
	}

	_, err := m.MergeBranch(id, src, dst, "")
	ce := wantErr(t, err, 409, "merge_conflict")
	if len(ce.Conflicts) != len(want) {
		t.Fatalf("conflicts = %+v, want %+v", ce.Conflicts, want)
	}
	for i := range want {
		if ce.Conflicts[i] != want[i] {
			t.Fatalf("conflicts[%d] = %+v, want %+v (all=%+v)", i, ce.Conflicts[i], want[i], ce.Conflicts)
		}
	}
	after := branchInfoOf(t, m, id, dst)
	if after != before {
		t.Fatalf("target branch changed on conflict: before=%+v after=%+v", before, after)
	}
	if got := branchTestCount(t, db, `SELECT COUNT(*) FROM objects WHERE ns = ?`, id); got != objBefore {
		t.Fatalf("conflict wrote objects: before=%d after=%d", objBefore, got)
	}
	if got := branchTestCount(t, db, `SELECT COUNT(*) FROM objects WHERE ns = ? AND kind = 'commit'`, id); got != commitBefore {
		t.Fatalf("conflict wrote commits: before=%d after=%d", commitBefore, got)
	}
	var metaAfter []byte
	if err := db.QueryRow(`SELECT data FROM objects WHERE ns = ? AND hash = ?`, id, storage.MetaHash).Scan(&metaAfter); err != nil {
		t.Fatalf("meta after: %v", err)
	}
	if !bytes.Equal(metaBefore, metaAfter) {
		t.Fatalf("conflict changed wsMeta")
	}
}

func TestBranchMergeConflictMatrix(t *testing.T) {
	t.Run("same line different text", func(t *testing.T) {
		m, dbPath := openTestManager(t)
		if _, err := m.CreateWorkspace("w1", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Write("w1", "x.txt", []byte("a\nb\nc\n"), WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := m.ForkBranch("w1", "agent-a", BranchMain); err != nil {
			t.Fatal(err)
		}
		br, _ := m.Branch("w1", "agent-a")
		if _, err := br.Write("x.txt", []byte("a\nB-agent\nc\n"), WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Write("w1", "x.txt", []byte("a\nB-main\nc\n"), WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		assertMergeConflict(t, m, openTestSQL(t, dbPath), "w1", "agent-a", BranchMain, []Conflict{{Path: "x.txt", Reason: "content_conflict"}})
	})

	t.Run("binary NUL", func(t *testing.T) {
		m, dbPath := openTestManager(t)
		if _, err := m.CreateWorkspace("w1", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Write("w1", "bin.dat", []byte("bin\x00base"), WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := m.ForkBranch("w1", "agent-a", BranchMain); err != nil {
			t.Fatal(err)
		}
		br, _ := m.Branch("w1", "agent-a")
		if _, err := br.Write("bin.dat", []byte("bin\x00agent"), WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Write("w1", "bin.dat", []byte("bin\x00main"), WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		assertMergeConflict(t, m, openTestSQL(t, dbPath), "w1", "agent-a", BranchMain, []Conflict{{Path: "bin.dat", Reason: "content_conflict"}})
	})

	t.Run("delete vs modify", func(t *testing.T) {
		m, dbPath := openTestManager(t)
		if _, err := m.CreateWorkspace("w1", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Write("w1", "f.txt", []byte("v1"), WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := m.ForkBranch("w1", "agent-a", BranchMain); err != nil {
			t.Fatal(err)
		}
		br, _ := m.Branch("w1", "agent-a")
		if err := br.Delete("f.txt", false); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Write("w1", "f.txt", []byte("v2-main"), WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		assertMergeConflict(t, m, openTestSQL(t, dbPath), "w1", "agent-a", BranchMain, []Conflict{{Path: "f.txt", Reason: "modify_delete"}})
	})

	t.Run("add add different content", func(t *testing.T) {
		m, dbPath := openTestManager(t)
		if _, err := m.CreateWorkspace("w1", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Write("w1", "keep.txt", []byte("k"), WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := m.ForkBranch("w1", "agent-a", BranchMain); err != nil {
			t.Fatal(err)
		}
		br, _ := m.Branch("w1", "agent-a")
		if _, err := br.Write("new.txt", []byte("from-agent"), WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Write("w1", "new.txt", []byte("from-main"), WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		assertMergeConflict(t, m, openTestSQL(t, dbPath), "w1", "agent-a", BranchMain, []Conflict{{Path: "new.txt", Reason: "add_add"}})
	})

	t.Run("file to dir type conflict", func(t *testing.T) {
		m, dbPath := openTestManager(t)
		if _, err := m.CreateWorkspace("w1", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Write("w1", "t", []byte("file"), WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := m.ForkBranch("w1", "agent-a", BranchMain); err != nil {
			t.Fatal(err)
		}
		br, _ := m.Branch("w1", "agent-a")
		if err := br.Delete("t", false); err != nil {
			t.Fatal(err)
		}
		if err := br.Mkdir("t", 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := br.Write("t/child.txt", []byte("child"), WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Write("w1", "t", []byte("main-file"), WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		assertMergeConflict(t, m, openTestSQL(t, dbPath), "w1", "agent-a", BranchMain, []Conflict{{Path: "t", Reason: "type_conflict"}})
	})

	t.Run("mode conflict", func(t *testing.T) {
		m, dbPath := openTestManager(t)
		if _, err := m.CreateWorkspace("w1", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Write("w1", "mode.txt", []byte("same"), WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := m.ForkBranch("w1", "agent-a", BranchMain); err != nil {
			t.Fatal(err)
		}
		br, _ := m.Branch("w1", "agent-a")
		agentMode := uint32(0o600)
		mainMode := uint32(0o755)
		if err := br.SetAttr("mode.txt", SetAttrOptions{Mode: &agentMode}); err != nil {
			t.Fatal(err)
		}
		if err := m.SetAttr("w1", "mode.txt", SetAttrOptions{Mode: &mainMode}); err != nil {
			t.Fatal(err)
		}
		assertMergeConflict(t, m, openTestSQL(t, dbPath), "w1", "agent-a", BranchMain, []Conflict{{Path: "mode.txt", Reason: "mode_conflict"}})
	})

	t.Run("multiple conflicts sorted", func(t *testing.T) {
		m, dbPath := openTestManager(t)
		if _, err := m.CreateWorkspace("w1", nil); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{"a.txt", "m.txt", "z.txt"} {
			if _, err := m.Write("w1", p, []byte("1\n2\n3\n"), WriteOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := m.ForkBranch("w1", "agent-a", BranchMain); err != nil {
			t.Fatal(err)
		}
		br, _ := m.Branch("w1", "agent-a")
		for _, p := range []string{"a.txt", "m.txt", "z.txt"} {
			if _, err := br.Write(p, []byte("1\nagent\n3\n"), WriteOptions{}); err != nil {
				t.Fatal(err)
			}
			if _, err := m.Write("w1", p, []byte("1\nmain\n3\n"), WriteOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		assertMergeConflict(t, m, openTestSQL(t, dbPath), "w1", "agent-a", BranchMain, []Conflict{
			{Path: "a.txt", Reason: "content_conflict"},
			{Path: "m.txt", Reason: "content_conflict"},
			{Path: "z.txt", Reason: "content_conflict"},
		})
	})

	t.Run("large text over 1MiB", func(t *testing.T) {
		m, dbPath := openTestManager(t)
		if _, err := m.CreateWorkspace("w1", nil); err != nil {
			t.Fatal(err)
		}
		base := bytes.Repeat([]byte("a"), (1<<20)+100)
		agentData := append(append([]byte(nil), base...), 'A')
		mainData := append(append([]byte(nil), base...), 'M')
		if _, err := m.Write("w1", "big.txt", base, WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := m.ForkBranch("w1", "agent-a", BranchMain); err != nil {
			t.Fatal(err)
		}
		br, _ := m.Branch("w1", "agent-a")
		if _, err := br.Write("big.txt", agentData, WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Write("w1", "big.txt", mainData, WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		assertMergeConflict(t, m, openTestSQL(t, dbPath), "w1", "agent-a", BranchMain, []Conflict{{Path: "big.txt", Reason: "content_conflict"}})
	})

	t.Run("invalid UTF-8", func(t *testing.T) {
		m, dbPath := openTestManager(t)
		if _, err := m.CreateWorkspace("w1", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Write("w1", "bad.txt", []byte{0xff, 0xfe, 0x01, 0x02}, WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := m.ForkBranch("w1", "agent-a", BranchMain); err != nil {
			t.Fatal(err)
		}
		br, _ := m.Branch("w1", "agent-a")
		if _, err := br.Write("bad.txt", []byte{0xff, 0xfe, 0x01, 0x03}, WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Write("w1", "bad.txt", []byte{0xff, 0xfe, 0x01, 0x04}, WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		assertMergeConflict(t, m, openTestSQL(t, dbPath), "w1", "agent-a", BranchMain, []Conflict{{Path: "bad.txt", Reason: "content_conflict"}})
	})
}

func TestBranchSnapshotAndRestore(t *testing.T) {
	m, dbPath := openTestManager(t)
	if _, err := m.CreateWorkspace("w1", nil); err != nil {
		t.Fatal(err)
	}
	bigSnapshot := deterministicData(21, 2<<20)
	if _, err := m.Write("w1", "doc.txt", []byte("snapshot-doc"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Write("w1", "dir/sub.txt", []byte("snapshot-sub"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Write("w1", "big.bin", bigSnapshot, WriteOptions{}); err != nil {
		t.Fatal(err)
	}

	cp, err := m.ForkBranch("w1", "cp-1", BranchMain)
	if err != nil {
		t.Fatalf("snapshot fork: %v", err)
	}

	// Heavily modify main after the snapshot.
	if _, err := m.Write("w1", "doc.txt", []byte("changed-doc"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := m.Delete("w1", "dir/sub.txt", false); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Write("w1", "new.txt", []byte("new-main"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Write("w1", "big.bin", deterministicData(22, 2<<20), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := readString(t, m, "w1", BranchMain, "doc.txt"); got != "changed-doc" {
		t.Fatalf("main doc = %q", got)
	}

	db := openTestSQL(t, dbPath)
	objBeforeRestore := branchTestCount(t, db, `SELECT COUNT(*) FROM objects WHERE ns = 'w1'`)
	r1, err := m.ForkBranch("w1", "restore-1", "cp-1")
	if err != nil {
		t.Fatalf("restore-1 fork: %v", err)
	}
	if r1.Head != cp.Head || r1.Generation != cp.Generation || r1.TreeHash != cp.TreeHash {
		t.Fatalf("restore-1 = %+v, cp = %+v", r1, cp)
	}
	r2, err := m.ForkBranch("w1", "restore-2", cp.Head)
	if err != nil {
		t.Fatalf("restore-2 fork by commit hash: %v", err)
	}
	if r2.Head != cp.Head || r2.Generation != cp.Generation || r2.TreeHash != cp.TreeHash {
		t.Fatalf("restore-2 = %+v, cp = %+v", r2, cp)
	}
	if got := branchTestCount(t, db, `SELECT COUNT(*) FROM objects WHERE ns = 'w1'`); got != objBeforeRestore {
		t.Fatalf("restore forks wrote objects: before=%d after=%d", objBeforeRestore, got)
	}

	for _, branch := range []string{"cp-1", "restore-1", "restore-2"} {
		if got := readString(t, m, "w1", branch, "doc.txt"); got != "snapshot-doc" {
			t.Fatalf("%s doc = %q", branch, got)
		}
		if got := readString(t, m, "w1", branch, "dir/sub.txt"); got != "snapshot-sub" {
			t.Fatalf("%s sub = %q", branch, got)
		}
		br, err := m.Branch("w1", branch)
		if err != nil {
			t.Fatal(err)
		}
		gotBig, _, err := br.Read("big.bin")
		if err != nil || !bytes.Equal(gotBig, bigSnapshot) {
			t.Fatalf("%s big mismatch err=%v", branch, err)
		}
		if _, _, err := br.Read("new.txt"); err == nil {
			t.Fatalf("%s should not see post-snapshot file", branch)
		} else {
			wantErr(t, err, 404, "not_found")
		}
	}
	// Main remains modified and independent.
	if _, _, err := m.Read("w1", "dir/sub.txt"); err == nil {
		t.Fatal("main deletion was reverted by snapshot fork")
	}
	if got := readString(t, m, "w1", BranchMain, "new.txt"); got != "new-main" {
		t.Fatalf("main new.txt = %q", got)
	}
	list, err := m.ListBranches("w1")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, b := range list {
		names = append(names, b.Name)
	}
	if got := strings.Join(names, ","); got != "cp-1,main,restore-1,restore-2" {
		t.Fatalf("branches = %s", got)
	}
}

func TestBranchRestartRecovery(t *testing.T) {
	m, dbPath := openTestManager(t)
	if _, err := m.CreateWorkspace("w1", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Write("w1", "base.txt", []byte("base"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ForkBranch("w1", "agent-a", BranchMain); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ForkBranch("w1", "agent-b", BranchMain); err != nil {
		t.Fatal(err)
	}
	brA, _ := m.Branch("w1", "agent-a")
	brB, _ := m.Branch("w1", "agent-b")
	if _, err := brA.Write("a.txt", []byte("A"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := brB.Write("b.txt", []byte("B"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Write("w1", "m.txt", []byte("M"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	preMain := branchInfoOf(t, m, "w1", BranchMain)
	preA := branchInfoOf(t, m, "w1", "agent-a")
	preB := branchInfoOf(t, m, "w1", "agent-b")
	resA, err := m.MergeBranch("w1", "agent-a", BranchMain, preMain.Head)
	if err != nil {
		t.Fatalf("merge A before restart: %v", err)
	}
	if !resA.Merged {
		t.Fatalf("merge A result = %+v", resA)
	}
	mergeHead := resA.Head
	if err := m.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	st2, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen storage: %v", err)
	}
	m2, err := NewManager(st2)
	if err != nil {
		_ = st2.Close()
		t.Fatalf("reopen manager: %v", err)
	}
	defer m2.Close()

	list, err := m2.ListBranches("w1")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 3 {
		t.Fatalf("branches after restart = %+v", list)
	}
	wantBy := map[string]BranchInfo{
		"main":    {Name: "main", Head: mergeHead, Generation: resA.Generation, TreeHash: branchInfoOf(t, m2, "w1", BranchMain).TreeHash},
		"agent-a": preA,
		"agent-b": preB,
	}
	for _, got := range list {
		want, ok := wantBy[got.Name]
		if !ok {
			t.Fatalf("unexpected branch %+v", got)
		}
		if got.Head != want.Head || got.Generation != want.Generation {
			t.Fatalf("branch %s after restart = %+v, want %+v", got.Name, got, want)
		}
		if got.Name == "agent-a" || got.Name == "agent-b" {
			if got.TreeHash != want.TreeHash {
				t.Fatalf("branch %s tree hash after restart = %s want %s", got.Name, got.TreeHash, want.TreeHash)
			}
		}
	}

	if got := readString(t, m2, "w1", BranchMain, "m.txt"); got != "M" {
		t.Fatalf("main m.txt = %q", got)
	}
	if got := readString(t, m2, "w1", BranchMain, "a.txt"); got != "A" {
		t.Fatalf("main a.txt = %q", got)
	}
	if got := readString(t, m2, "w1", "agent-a", "a.txt"); got != "A" {
		t.Fatalf("agent-a a.txt = %q", got)
	}
	if got := readString(t, m2, "w1", "agent-b", "b.txt"); got != "B" {
		t.Fatalf("agent-b b.txt = %q", got)
	}

	obj, ok, err := m2.Store().GetObject("w1", mergeHead)
	if err != nil || !ok || obj.Kind != storage.KindCommit {
		t.Fatalf("merge commit after restart ok=%v err=%v", ok, err)
	}
	var co commitObj
	if err := json.Unmarshal(obj.Data, &co); err != nil {
		t.Fatal(err)
	}
	if co.Parent != preMain.Head || co.MergeParent != preA.Head {
		t.Fatalf("recovered merge commit = %+v, want parent=%s merge_parent=%s", co, preMain.Head, preA.Head)
	}

	// Second merge works after restart (including the merge-parent DAG).
	brA2, err := m2.Branch("w1", "agent-a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := brA2.Write("a2.txt", []byte("A2"), WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	newA := branchInfoOf(t, m2, "w1", "agent-a")
	resA2, err := m2.MergeBranch("w1", "agent-a", BranchMain, mergeHead)
	if err != nil {
		t.Fatalf("second merge after restart: %v", err)
	}
	if !resA2.Merged {
		t.Fatalf("second merge result = %+v", resA2)
	}
	if got := readString(t, m2, "w1", BranchMain, "a2.txt"); got != "A2" {
		t.Fatalf("main a2.txt = %q", got)
	}
	obj, ok, err = m2.Store().GetObject("w1", resA2.Head)
	if err != nil || !ok {
		t.Fatalf("second merge commit ok=%v err=%v", ok, err)
	}
	var co2 commitObj
	if err := json.Unmarshal(obj.Data, &co2); err != nil {
		t.Fatal(err)
	}
	if co2.Parent != mergeHead || co2.MergeParent != newA.Head {
		t.Fatalf("second merge commit = %+v", co2)
	}

	resB, err := m2.MergeBranch("w1", "agent-b", BranchMain, resA2.Head)
	if err != nil {
		t.Fatalf("merge B after restart: %v", err)
	}
	if !resB.Merged {
		t.Fatalf("merge B result = %+v", resB)
	}
	if got := readString(t, m2, "w1", BranchMain, "b.txt"); got != "B" {
		t.Fatalf("main b.txt = %q", got)
	}
	obj, ok, err = m2.Store().GetObject("w1", resB.Head)
	if err != nil || !ok {
		t.Fatalf("merge B commit ok=%v err=%v", ok, err)
	}
	var co3 commitObj
	if err := json.Unmarshal(obj.Data, &co3); err != nil {
		t.Fatal(err)
	}
	if co3.Parent != resA2.Head || co3.MergeParent != preB.Head {
		t.Fatalf("merge B commit = %+v", co3)
	}
}

func TestBranchConcurrentMergesAndReadWriteDelete(t *testing.T) {
	t.Run("concurrent merges into main", func(t *testing.T) {
		m, _ := openTestManager(t)
		if _, err := m.CreateWorkspace("w1", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Write("w1", "base.txt", []byte("base"), WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		const branches = 16
		for i := 0; i < branches; i++ {
			name := fmt.Sprintf("b%02d", i)
			if _, err := m.ForkBranch("w1", name, BranchMain); err != nil {
				t.Fatalf("fork %s: %v", name, err)
			}
			br, err := m.Branch("w1", name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := br.Write(fmt.Sprintf("files/f%02d.txt", i), []byte(fmt.Sprintf("content-%02d", i)), WriteOptions{}); err != nil {
				t.Fatalf("branch write %s: %v", name, err)
			}
		}

		var wg sync.WaitGroup
		errCh := make(chan error, branches)
		for i := 0; i < branches; i++ {
			name := fmt.Sprintf("b%02d", i)
			wg.Add(1)
			go func(name string) {
				defer wg.Done()
				for attempt := 0; attempt < 200; attempt++ {
					list, err := m.ListBranches("w1")
					if err != nil {
						errCh <- fmt.Errorf("list branches: %w", err)
						return
					}
					head := ""
					for _, b := range list {
						if b.Name == BranchMain {
							head = b.Head
							break
						}
					}
					_, err = m.MergeBranch("w1", name, BranchMain, head)
					if err == nil {
						return
					}
					var ce *Error
					if errors.As(err, &ce) && ce.Code == "branch_head_moved" {
						continue
					}
					errCh <- fmt.Errorf("merge %s attempt %d: %w", name, attempt, err)
					return
				}
				errCh <- fmt.Errorf("merge %s exceeded retry bound", name)
			}(name)
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}

		if got := readString(t, m, "w1", BranchMain, "base.txt"); got != "base" {
			t.Fatalf("base.txt = %q", got)
		}
		for i := 0; i < branches; i++ {
			rel := fmt.Sprintf("files/f%02d.txt", i)
			want := fmt.Sprintf("content-%02d", i)
			if got := readString(t, m, "w1", BranchMain, rel); got != want {
				t.Fatalf("main %s = %q want %q", rel, got, want)
			}
		}
		mainInfo := branchInfoOf(t, m, "w1", BranchMain)
		metaObj, ok, err := m.Store().GetObject("w1", storage.MetaHash)
		if err != nil || !ok {
			t.Fatalf("meta ok=%v err=%v", ok, err)
		}
		var meta wsMeta
		if err := json.Unmarshal(metaObj.Data, &meta); err != nil {
			t.Fatal(err)
		}
		if meta.Head != mainInfo.Head || meta.Generation != mainInfo.Generation || meta.TreeHash != mainInfo.TreeHash {
			t.Fatalf("wsMeta = %+v, main info = %+v", meta, mainInfo)
		}
	})

	t.Run("concurrent branch read write and delete", func(t *testing.T) {
		m, _ := openTestManager(t)
		if _, err := m.CreateWorkspace("w2", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Write("w2", "base.txt", []byte("base"), WriteOptions{}); err != nil {
			t.Fatal(err)
		}
		const branches = 8
		handles := make([]*Branch, branches)
		for i := 0; i < branches; i++ {
			name := fmt.Sprintf("w%02d", i)
			if _, err := m.ForkBranch("w2", name, BranchMain); err != nil {
				t.Fatalf("fork %s: %v", name, err)
			}
			br, err := m.Branch("w2", name)
			if err != nil {
				t.Fatal(err)
			}
			handles[i] = br
		}

		var wg sync.WaitGroup
		errCh := make(chan error, branches*4)
		isBranchGone := func(err error) bool {
			var ce *Error
			return errors.As(err, &ce) && ce.Code == "branch_not_found"
		}
		for i := 0; i < branches; i++ {
			i := i
			wg.Add(2)
			go func() {
				defer wg.Done()
				br := handles[i]
				for round := 0; round < 3; round++ {
					rel := fmt.Sprintf("f%d_%d.txt", i, round)
					if _, err := br.Write(rel, []byte(fmt.Sprintf("v-%d-%d", i, round)), WriteOptions{}); err != nil {
						if isBranchGone(err) {
							return
						}
						errCh <- fmt.Errorf("write %s: %w", rel, err)
						return
					}
				}
			}()
			go func() {
				defer wg.Done()
				br := handles[i]
				for k := 0; k < 15; k++ {
					if _, _, err := br.Read("base.txt"); err != nil {
						if isBranchGone(err) {
							return
						}
						errCh <- fmt.Errorf("read branch %d: %w", i, err)
						return
					}
					if _, err := br.List(""); err != nil {
						if isBranchGone(err) {
							return
						}
						errCh <- fmt.Errorf("list branch %d: %w", i, err)
						return
					}
					if _, err := m.List("w2", ""); err != nil {
						errCh <- fmt.Errorf("main list: %w", err)
						return
					}
				}
			}()
		}
		// Delete the first branch while its writer/reader may still be active.
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := m.DeleteBranch("w2", "w00", ""); err != nil {
				errCh <- fmt.Errorf("delete w00: %w", err)
			}
		}()
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}

		list, err := m.ListBranches("w2")
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range list {
			if b.Name == "w00" {
				t.Fatalf("deleted branch still listed: %+v", list)
			}
		}
		for i := 1; i < branches; i++ {
			for round := 0; round < 3; round++ {
				rel := fmt.Sprintf("f%d_%d.txt", i, round)
				want := fmt.Sprintf("v-%d-%d", i, round)
				got, _, err := handles[i].Read(rel)
				if err != nil || string(got) != want {
					t.Fatalf("branch %d %s = %q err=%v want %q", i, rel, got, err, want)
				}
			}
		}
		if got := readString(t, m, "w2", BranchMain, "base.txt"); got != "base" {
			t.Fatalf("main base = %q", got)
		}
	})
}
