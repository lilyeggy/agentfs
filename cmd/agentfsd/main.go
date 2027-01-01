// Command agentfsd runs the AgentFS HTTP API v0 server and, on Linux, the
// global FUSE mount exposing every workspace as a top-level directory.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"agentfs/pkg/core"
	"agentfs/pkg/fsfuse"
	"agentfs/pkg/httpapi"
	"agentfs/pkg/storage"
	"agentfs/pkg/storage/remote"
)

func main() {
	addr := flag.String("addr", ":8790", "HTTP listen address")
	dbPath := flag.String("db", "agentfs.db", "SQLite database path (local storage mode)")
	fuseRoot := flag.String("fuse-root", "/run/agentfs", "FUSE mount root (empty string disables FUSE)")
	fuseBranchRoot := flag.String("fuse-branch-root", "", "FUSE branch mount root exposing <branch-root>/<wsID>/<url.PathEscape(branch)> (empty string disables branch FUSE)")
	fuseDebug := flag.Bool("fuse-debug", false, "enable go-fuse debug logging")
	remoteStorage := flag.String("remote-storage", "", "remote storage base URL (non-empty selects remote mode; no local --db file is created)")
	leaseBlocking := flag.Bool("lease-blocking", true, "wait boundedly when another owner holds a branch lease (false returns 409 lease_held immediately)")
	ownerID := flag.String("owner-id", "", "writer identity used for branch leases (empty auto-generates)")
	flag.Parse()

	var (
		backend storage.Backend
		mode    string
	)
	if *remoteStorage != "" {
		backend = remote.New(*remoteStorage)
		mode = fmt.Sprintf("remote storage (url=%s)", *remoteStorage)
	} else {
		st, err := storage.Open(*dbPath)
		if err != nil {
			log.Fatalf("agentfsd: open storage %s: %v", *dbPath, err)
		}
		backend = st
		mode = fmt.Sprintf("local sqlite (db=%s)", *dbPath)
	}
	log.Printf("agentfsd: storage: %s", mode)

	opts := []core.Option{core.WithLeaseBlocking(*leaseBlocking)}
	if *ownerID != "" {
		opts = append(opts, core.WithOwnerID(*ownerID))
	}
	mgr, err := core.NewManager(backend, opts...)
	if err != nil {
		_ = backend.Close()
		log.Fatalf("agentfsd: load workspaces: %v", err)
	}

	if *fuseRoot != "" && *fuseBranchRoot != "" {
		a, err := filepath.Abs(*fuseRoot)
		if err != nil {
			log.Fatalf("agentfsd: resolve --fuse-root: %v", err)
		}
		b, err := filepath.Abs(*fuseBranchRoot)
		if err != nil {
			log.Fatalf("agentfsd: resolve --fuse-branch-root: %v", err)
		}
		if filepath.Clean(a) == filepath.Clean(b) {
			log.Fatalf("agentfsd: --fuse-root and --fuse-branch-root must differ")
		}
	}

	var fuseSrv, fuseBranchSrv *fsfuse.Server
	if *fuseRoot != "" {
		srv, err := fsfuse.Mount(mgr, *fuseRoot, *fuseDebug)
		if err != nil {
			log.Printf("agentfsd: FUSE disabled (%v)", err)
		} else {
			fuseSrv = srv
			log.Printf("agentfsd: FUSE mounted at %s", *fuseRoot)
		}
	} else {
		log.Printf("agentfsd: FUSE disabled by --fuse-root=\"\"")
	}
	if *fuseBranchRoot != "" {
		srv, err := fsfuse.MountBranch(mgr, *fuseBranchRoot, *fuseDebug)
		if err != nil {
			log.Printf("agentfsd: branch FUSE disabled (%v)", err)
		} else {
			fuseBranchSrv = srv
			log.Printf("agentfsd: branch FUSE mounted at %s", *fuseBranchRoot)
		}
	}

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		if fuseSrv != nil {
			_ = fuseSrv.Unmount()
		}
		if fuseBranchSrv != nil {
			_ = fuseBranchSrv.Unmount()
		}
		_ = mgr.Close()
		log.Fatalf("agentfsd: listen %s: %v", *addr, err)
	}
	httpSrv := &http.Server{
		Handler:           httpapi.New(mgr),
		ReadHeaderTimeout: 10 * time.Second,
	}
	if *remoteStorage != "" {
		log.Printf("agentfsd: listening on %s (remote storage url=%s)", ln.Addr(), *remoteStorage)
	} else {
		log.Printf("agentfsd: listening on %s (db=%s)", ln.Addr(), *dbPath)
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- httpSrv.Serve(ln)
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	select {
	case sig := <-sigCh:
		log.Printf("agentfsd: received signal %v, shutting down", sig)
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("agentfsd: HTTP server error: %v", err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(ctx); err != nil {
		log.Printf("agentfsd: HTTP shutdown: %v", err)
	}
	if fuseSrv != nil {
		if err := fuseSrv.Unmount(); err != nil {
			log.Printf("agentfsd: FUSE unmount: %v", err)
		}
	}
	if fuseBranchSrv != nil {
		if err := fuseBranchSrv.Unmount(); err != nil {
			log.Printf("agentfsd: branch FUSE unmount: %v", err)
		}
	}
	if err := mgr.Close(); err != nil {
		log.Printf("agentfsd: close storage: %v", err)
	}
}
