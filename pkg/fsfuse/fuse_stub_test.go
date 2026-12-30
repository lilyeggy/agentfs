//go:build !linux

package fsfuse

import (
	"errors"
	"testing"

	"agentfs/pkg/core"
)

func TestMountUnsupportedOnNonLinux(t *testing.T) {
	if _, err := Mount(nil, t.TempDir(), false); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Mount(nil) on non-Linux = %v, want ErrUnsupported", err)
	}
	// A real manager also yields the explicit unsupported error rather than a
	// nil-pointer panic or a silent success.
	mgr := &core.Manager{}
	if _, err := Mount(mgr, t.TempDir(), false); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Mount on non-Linux = %v, want ErrUnsupported", err)
	}
	s := &Server{}
	if err := s.Unmount(); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Unmount on non-Linux = %v, want ErrUnsupported", err)
	}
	s.Wait() // must be a no-op
}
