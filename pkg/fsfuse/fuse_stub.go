//go:build !linux

// Package fsfuse provides the Linux FUSE mount front-end. On non-Linux
// platforms it compiles to a stub that reports FUSE as unsupported so the
// rest of the service (storage, core, HTTP API) stays portable.
package fsfuse

import (
	"errors"

	"agentfs/pkg/core"
)

// ErrUnsupported is returned by Mount on platforms without FUSE support.
var ErrUnsupported = errors.New("FUSE is not supported on this platform")

// Server is a stub on non-Linux platforms.
type Server struct{}

// Mount always fails with ErrUnsupported on non-Linux platforms.
func Mount(mgr *core.Manager, mountpoint string, debug bool) (*Server, error) {
	return nil, ErrUnsupported
}

// MountBranch always fails with ErrUnsupported on non-Linux platforms.
func MountBranch(mgr *core.Manager, mountpoint string, debug bool) (*Server, error) {
	return nil, ErrUnsupported
}

// Unmount returns ErrUnsupported.
func (s *Server) Unmount() error { return ErrUnsupported }

// Wait is a no-op on non-Linux platforms.
func (s *Server) Wait() {}
