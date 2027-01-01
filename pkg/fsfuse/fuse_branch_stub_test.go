//go:build !linux

package fsfuse

import (
	"errors"
	"testing"
)

func TestMountBranchUnsupportedOnNonLinux(t *testing.T) {
	srv, err := MountBranch(nil, t.TempDir(), false)
	if srv != nil {
		t.Fatalf("MountBranch returned non-nil server: %v", srv)
	}
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("MountBranch(nil) on non-Linux = %v, want ErrUnsupported", err)
	}
}
