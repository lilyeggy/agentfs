package core

import (
	"errors"
	"testing"
)

func TestBranchCheckWriteAccessAndContainedLinkTarget(t *testing.T) {
	m, _ := openTestManager(t)
	if _, err := m.CreateWorkspace("w1", []string{"/.agent"}); err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	if _, err := m.Write("w1", "ok.txt", []byte("main ok"), WriteOptions{}); err != nil {
		t.Fatalf("write main ok.txt: %v", err)
	}
	if _, _, err := m.PutState("w1", map[string]any{"phase": "main"}, "", ""); err != nil {
		t.Fatalf("write main state: %v", err)
	}
	if err := m.Symlink("w1", "ok.txt", "ln"); err != nil {
		t.Fatalf("symlink main ln: %v", err)
	}
	if _, err := m.ForkBranch("w1", "b1", BranchMain); err != nil {
		t.Fatalf("ForkBranch: %v", err)
	}
	b1, err := m.Branch("w1", "b1")
	if err != nil {
		t.Fatalf("Branch(b1): %v", err)
	}
	main, err := m.Branch("w1", BranchMain)
	if err != nil {
		t.Fatalf("Branch(main): %v", err)
	}

	// Replace the inherited symlink so the same name resolves to a different
	// target in main and b1.
	if err := b1.Delete("ln", false); err != nil {
		t.Fatalf("delete inherited b1 ln: %v", err)
	}
	if err := b1.Symlink(".agent/state.json", "ln"); err != nil {
		t.Fatalf("symlink b1 ln: %v", err)
	}
	if _, err := b1.Write("sub/ok.txt", []byte("branch ok"), WriteOptions{}); err != nil {
		t.Fatalf("write b1 sub/ok.txt: %v", err)
	}
	if _, _, err := b1.PutState(map[string]any{"phase": "b1"}, "", ""); err != nil {
		t.Fatalf("write b1 state: %v", err)
	}

	if err := main.CheckWriteAccess("ln"); err != nil {
		t.Fatalf("main.CheckWriteAccess(ln) = %v, want nil", err)
	}
	if err := b1.CheckWriteAccess("ln"); err == nil {
		t.Fatal("b1.CheckWriteAccess(ln) = nil, want readonly_prefix")
	} else {
		wantErr(t, err, 403, "readonly_prefix")
	}
	if err := b1.CheckWriteAccess("sub/ok.txt"); err != nil {
		t.Fatalf("b1.CheckWriteAccess(sub/ok.txt) = %v, want nil", err)
	}
	if err := b1.CheckWriteAccess(".agent/state.json"); err == nil {
		t.Fatal("b1.CheckWriteAccess(.agent/state.json) = nil, want readonly_prefix")
	} else {
		wantErr(t, err, 403, "readonly_prefix")
	}
	// Manager.CheckWriteAccess still resolves main's tree.
	if err := m.CheckWriteAccess("w1", "ln"); err != nil {
		t.Fatalf("Manager.CheckWriteAccess(ln) = %v, want nil", err)
	}

	got, err := b1.ContainedLinkTarget("ln")
	if err != nil || got != ".agent/state.json" {
		t.Fatalf("b1.ContainedLinkTarget(ln) = %q, %v; want .agent/state.json", got, err)
	}
	gotMain, err := main.ContainedLinkTarget("ln")
	if err != nil || gotMain != "ok.txt" {
		t.Fatalf("main.ContainedLinkTarget(ln) = %q, %v; want ok.txt", gotMain, err)
	}
	if got == gotMain {
		t.Fatalf("branch and main link targets unexpectedly equal: %q", got)
	}
	if got, err := m.ContainedLinkTarget("w1", "ln"); err != nil || got != "ok.txt" {
		t.Fatalf("Manager.ContainedLinkTarget(ln) = %q, %v; want ok.txt", got, err)
	}
	if _, err := b1.ContainedLinkTarget("ok.txt"); err == nil {
		t.Fatal("b1.ContainedLinkTarget(ok.txt) = nil error, want not_symlink")
	} else {
		wantErr(t, err, 400, "not_symlink")
	}
	if _, err := b1.ContainedLinkTarget("missing.txt"); err == nil {
		t.Fatal("b1.ContainedLinkTarget(missing.txt) = nil error, want not_found")
	} else {
		wantErr(t, err, 404, "not_found")
	}

	if err := m.DeleteBranch("w1", "b1", ""); err != nil {
		t.Fatalf("DeleteBranch: %v", err)
	}
	if err := b1.CheckWriteAccess("sub/ok.txt"); err == nil {
		t.Fatal("deleted branch CheckWriteAccess = nil, want branch_not_found")
	} else {
		wantErr(t, err, 404, "branch_not_found")
	}
	var linkErr error
	if _, linkErr = b1.ContainedLinkTarget("ln"); linkErr == nil {
		t.Fatal("deleted branch ContainedLinkTarget = nil, want branch_not_found")
	} else {
		wantErr(t, linkErr, 404, "branch_not_found")
	}
	// Ensure both helpers return *Error as expected by errnoOf.
	var ce *Error
	if !errors.As(linkErr, &ce) || ce.Code != "branch_not_found" {
		t.Fatalf("expected *Error branch_not_found, got %v", linkErr)
	}
}
