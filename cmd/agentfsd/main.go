// Command agentfsd runs the AgentFS HTTP API v0 server and, on Linux, the
// global FUSE mount exposing every workspace as a top-level directory.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"agentfs/pkg/core"
	"agentfs/pkg/fsfuse"
	"agentfs/pkg/httpapi"
	"agentfs/pkg/storage"
)

func main() {
	addr := flag.String("addr", ":8790", "HTTP listen address")
	dbPath := flag.String("db", "agentfs.db", "SQLite database path")
	fuseRoot := flag.String("fuse-root", "/run/agentfs", "FUSE mount root (empty string disables FUSE)")
	fuseDebug := flag.Bool("fuse-debug", false, "enable go-fuse debug logging")
	flag.Parse()

	st, err := storage.Open(*dbPath)
	if err != nil {
		log.Fatalf("agentfsd: open storage %s: %v", *dbPath, err)
	}
	mgr, err := core.NewManager(st)
	if err != nil {
		_ = st.Close()
		log.Fatalf("agentfsd: load workspaces: %v", err)
	}

	var fuseSrv *fsfuse.Server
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

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		if fuseSrv != nil {
			_ = fuseSrv.Unmount()
		}
		_ = mgr.Close()
		log.Fatalf("agentfsd: listen %s: %v", *addr, err)
	}
	httpSrv := &http.Server{
		Handler:           httpapi.New(mgr),
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("agentfsd: listening on %s (db=%s)", ln.Addr(), *dbPath)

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
	if err := mgr.Close(); err != nil {
		log.Printf("agentfsd: close storage: %v", err)
	}
}
