# AgentFS

AgentFS is a small content-addressed workspace filesystem for agents. It exposes
workspaces over an HTTP API (v0 contract), a global Linux FUSE mount, and a
single-process daemon (`agentfsd`). Storage is pure-Go SQLite (WAL,
`synchronous=FULL`) with copy-on-write immutable trees, atomic commits,
generation counters and ETags.

## Layout

```
cmd/agentfsd/        daemon CLI (HTTP + optional FUSE mount)
pkg/storage/         SQLite storage: objects / branches, CAS, transactions
pkg/core/            COW tree, workspaces, files, state, clone, symlinks
pkg/httpapi/         HTTP API v0 handler
pkg/fsfuse/          Linux FUSE mount (fuse_linux.go) + non-Linux stub
scripts/             run-demo.sh, run-demo.ps1, smoke.sh
```

## Requirements

- Go 1.27.5 (toolchain used for all builds and tests in this repo).
- Linux FUSE tests additionally need `/dev/fuse`, `fusermount3` (or
  `fusermount`) and `user_allow_other` in `/etc/fuse.conf` because the mount
  uses `AllowOther=true`. The non-FUSE tests and the daemon with
  `--fuse-root=""` work on Windows, macOS and Linux.

## Build and run

```sh
go build -o agentfsd ./cmd/agentfsd
./agentfsd --addr 127.0.0.1:8790 --db ./agentfs.db --fuse-root /run/agentfs
```

Flags:

| Flag | Default | Meaning |
| --- | --- | --- |
| `--addr` | `:8790` | HTTP listen address |
| `--db` | `agentfs.db` | SQLite database path (relative to the working directory); `-wal`/`-shm` sidecars appear next to it |
| `--fuse-root` | `/run/agentfs` | global FUSE mountpoint; pass `--fuse-root=""` to disable FUSE entirely |
| `--fuse-debug` | `false` | verbose go-fuse debug logging |

If mounting FUSE fails (non-Linux, missing `/dev/fuse`, permissions), the
daemon logs a warning and keeps serving HTTP. `SIGINT`/`SIGTERM` trigger a
graceful HTTP shutdown, FUSE unmount and database close.

## HTTP API (v0)

Base URL defaults to `http://127.0.0.1:8790`. Errors are JSON
`{"error":msg,"code":code}`; conflicts add a top-level `current_etag` and an
`ETag` header when a current object exists. Workspace IDs match
`[a-zA-Z0-9._-]+`.

| # | Method & path | Behavior |
| --- | --- | --- |
| 0 | `GET /healthz` | `{"ok":true}` |
| 1 | `POST /v1/workspaces` | body `{"id","readonly_prefixes"}`; 200 `{"id","generation":1,"created_at"}`; 409 `workspace_exists` |
| 2 | `GET /v1/workspaces` | `{"workspaces":[...]}` sorted by id |
| 3 | `GET /v1/workspaces/{id}` | workspace record or 404 `workspace_not_found` |
| 4 | `DELETE /v1/workspaces/{id}` | `{"deleted":true}` or 404 |
| 5 | `POST /v1/workspaces/{id}/clone` | body `{"id"}`; 200 `{"id","generation":1}`; O(1) COW, copies `readonly_prefixes`, independent afterwards |
| 6 | `GET /v1/workspaces/{id}/read?path=` | raw bytes; headers `ETag`, `X-Mode`, `X-Mtime`, `Accept-Ranges: bytes`; supports `Range: bytes=start-end` / `bytes=start-` -> 206 + `Content-Range`, 416 `range_not_satisfiable` (`Content-Range: bytes */size`), 400 `invalid_range`; dir 400 `is_dir`; missing 404 `not_found` |
| 7 | `PUT /v1/workspaces/{id}/file?path=` | raw body (limit 64 MB), `If-Match`/`If-None-Match`/`X-Mode`; 200 `{"path","bytes","etag","generation"}` + `ETag` header |
| 8 | `GET /v1/workspaces/{id}/list?path=` | direct children `{"entries":[{path,name,type,size,mode,mtime}]}` sorted by path |
| 9 | `GET /v1/workspaces/{id}/tree?path=` | recursive descendants sorted by path |
| 10 | `POST /v1/workspaces/{id}/delete` | body `{"path","recursive"}`; `{"deleted":true}`; 409 `dir_not_empty`, 403 `readonly_prefix` |
| 11 | `POST /v1/workspaces/{id}/move` | body `{"from","to","overwrite"}`; single atomic commit; 409 `already_exists`, 403 `readonly_prefix` |
| 12 | `GET/PUT/PATCH /v1/workspaces/{id}/state` | fixed `.agent/state.json`, bypasses `readonly_prefixes`; GET missing returns `{}` with no ETag; PUT/PATCH return canonical Go JSON; 409 `state_conflict`; PATCH is RFC 7396 merge patch; 8 MB body limit |

Details:

- Paths are slash-separated and relative to the workspace root (`""` or `.`).
  NUL bytes and paths escaping the root are rejected with 400 `invalid_path`.
- `readonly_prefixes` are normalized relative (for example `/.agent` becomes
  `.agent`). Generic file/delete/move operations hitting a prefix are rejected
  with 403 `readonly_prefix`; only the `/state` endpoints bypass it.
- ETags are unquoted lowercase SHA-256 hex of the content, matching
  `agent_sandbox/internal/workspace/state.go`. `If-Match` accepts the exact ETag
  (weak prefixes/quotes are normalized) or `*`; `If-None-Match` supports `*` for
  create-only writes. Failed preconditions return 409 `precondition_failed`
  with `current_etag`/`ETag` only when the target already exists.
- Overwrites without `X-Mode` preserve the existing mode; new files default to
  0644 and auto-created parent directories to 0755.
- Files of at most 256 KiB (including empty files) are stored as one blob.
  Larger files are split with a gear-hash content-defined chunking scheme
  (minimum 16 KiB, average 64 KiB, maximum 256 KiB) and referenced by a
  `version: 2` JSON manifest object (`{"version":2,"size","sha256","chunks":[{"hash","size"}]}`).
  Inserting bytes near the start of a large file only changes the chunks
  around the edit; unchanged chunks deduplicate in the content-addressed store.
  Content hashes are verified on read.
- Legacy data remains readable: v1 manifests without a `version` field (fixed
  4 MiB chunks) and old tree entries with an inline `chunks` array are decoded
  on read; new tree JSON never embeds chunk lists. Range reads fetch only the
  chunks intersecting the requested interval and verify each fetched chunk
  without reassembling or re-hashing the whole file.
- Immutable objects (blobs, trees, manifests, commits) are inserted with
  `INSERT ... ON CONFLICT DO NOTHING`; only the fixed `__workspace__` metadata
  key is upserted. Tree commits write only directory nodes whose effective hash
  changed, so editing one deep file writes O(path depth) tree objects instead
  of rewriting every directory in the workspace.
- Every successful mutation is one SQLite transaction (objects + trees +
  commit + workspace meta + branch CAS) and increments `generation` by one.

## FUSE behavior (Linux)

The global mount at `--fuse-root` exposes each workspace ID as a top-level
directory (workspace dirs appear/disappear dynamically). It is mounted with
`AllowOther=true`, `EntryTimeout`/`AttrTimeout`/`NegativeTimeout` = 0 and
`FOPEN_DIRECT_IO`, so HTTP and FUSE see each other's changes immediately.

- Implemented: Lookup, Readdir, Getattr, Open (read/write/trunc/O_APPEND),
  Read, Write, Create, Mkdir, Unlink, Rmdir, Rename (single core Move), Setattr
  (mode/size/mtime), Readlink/Symlink, Flush/Fsync/Release.
- Writes are buffered in the file handle and committed synchronously before
  Flush/Fsync/Release returns, so a completed shell command such as
  `echo x > file` is immediately visible over HTTP with the new ETag.
- Writes/creates/chmod/utimes/rename/unlink/rmdir under a readonly prefix
  (including the prefix directory itself) fail with `EROFS`; reads are allowed.
- Symlinks are virtual-tree-only. `readlink(2)` returns a workspace-contained
  relative target computed from the virtual resolution (absolute targets
  restart at the workspace root and `..` clamps at the root), so the kernel
  cannot follow a link outside the workspace subtree.
- Non-Linux builds compile a stub whose `Mount` returns an explicit
  "FUSE is not supported on this platform" error.

## Testing

```sh
go vet ./...
go test ./...
go test -race ./...
```

The FUSE integration test (`pkg/fsfuse/fuse_linux_test.go`) runs only on Linux
and is skipped if `/dev/fuse` is absent; it mounts to a temporary directory and
exercises shell read/write, `chmod +x` + execution, `>>` append, EROFS on
`.agent`, symlink containment, mkdir/rename/truncate/utimes and HTTP<->FUSE
visibility. Concurrency and crash-recovery tests live in
`pkg/core/concurrency_test.go`, `pkg/core/crash_test.go` and
`pkg/httpapi/httpapi_concurrency_test.go`.

End-to-end scripts (start a daemon on a temp DB/port, clean up on exit):

```sh
bash scripts/smoke.sh        # create -> write -> state CAS -> clone -> kill -9 -> restart -> verify
bash scripts/run-demo.sh     # HTTP-only walkthrough printing DEMO PASS
powershell -File scripts/run-demo.ps1   # Windows demo (needs go on PATH)
```

Ports: `smoke.sh` uses `AGENTFS_SMOKE_PORT` (default 18791); `run-demo.sh` and
`run-demo.ps1` use `PORT` (default 8790).

## Implemented vs intentionally cut

Implemented: workspace lifecycle, O(1) COW clone, files/dirs/symlinks,
readonly prefixes, state document with ETag CAS and RFC 7396 merge patch,
CDC chunked large files with manifest v2 and legacy v1/inline read
compatibility, partial Range reads (core/HTTP/FUSE), restart recovery from
branch head + commit chain + meta, Linux FUSE mount, daemon CLI, concurrency
and crash-recovery tests.

Intentionally not implemented tonight (per task scope):

- **GC**: deleted workspaces and superseded objects/trees/commits are retained;
  this is what lets clones survive deletion of their source and restart.
- **Cross-namespace transactions**: every transaction is scoped to one
  workspace ID (object namespace); clones share immutable source objects via a
  read fallback to the source object namespace.
- **HTTP Snapshot/Restore**: only clone is provided; there are no snapshot or
  restore endpoints.
- **Hard links, xattrs, locks, file owners**: not part of the v0 contract;
  attributes report uid/gid 0 and xattrs are disabled in FUSE.
- **FUSE writeback/read caching**: deliberately disabled (`FOPEN_DIRECT_IO`,
  zero timeouts) in favor of cross-face immediate visibility.

## Default decisions made overnight

- The workspace metadata object uses the fixed object key `__workspace__` and
  `kind=meta`; commits/trees/blobs use domain-separated hashes
  (`commit\x00`, `tree\x00`, `meta\x00`, plain SHA-256 for blobs/ETags).
- Clone writes a new commit whose parent is the source head and whose tree is
  the source root hash, with `generation=1`; object reads fall back from the
  clone namespace to the source object namespace.
- `GET .../state` on a missing state returns 200 `{}` with no `ETag`, matching
  the reference `workspace/state.go` contract.
- `/state` PUT/PATCH bodies must be JSON objects; canonical output is Go
  `json.Marshal` of `map[string]any` (sorted keys).
- Symlink `readlink` through FUSE is rewritten to a contained relative target
  (the stored target remains verbatim in the virtual tree and core `Readlink`).
- `--fuse-root` mount failure is non-fatal so HTTP-only environments can still
  run the daemon.
