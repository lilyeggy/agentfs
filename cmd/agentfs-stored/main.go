// Command agentfs-stored runs the standalone AgentFS storage server. It owns
// the local SQLite database (WAL, synchronous=FULL) and exposes the
// /v1/storage/ HTTP protocol to stateless agentfsd compute nodes.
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

	"agentfs/pkg/storage"
	"agentfs/pkg/storage/remote"
)

func main() {
	addr := flag.String("addr", ":8791", "HTTP listen address")
	dbPath := flag.String("db", "agentfs-storage.db", "SQLite database path")
	flag.Parse()

	st, err := storage.Open(*dbPath)
	if err != nil {
		log.Fatalf("agentfs-stored: open storage %s: %v", *dbPath, err)
	}

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		_ = st.Close()
		log.Fatalf("agentfs-stored: listen %s: %v", *addr, err)
	}
	httpSrv := &http.Server{
		Handler:           remote.NewHandler(st),
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("agentfs-stored: listening on %s (db=%s)", ln.Addr(), *dbPath)

	errCh := make(chan error, 1)
	go func() {
		errCh <- httpSrv.Serve(ln)
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	select {
	case sig := <-sigCh:
		log.Printf("agentfs-stored: received signal %v, shutting down", sig)
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("agentfs-stored: HTTP server error: %v", err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(ctx); err != nil {
		log.Printf("agentfs-stored: HTTP shutdown: %v", err)
	}
	if err := st.Close(); err != nil {
		log.Printf("agentfs-stored: close storage: %v", err)
	}
}
