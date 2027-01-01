# AgentFS

AgentFS is a small content-addressed workspace filesystem for agents. It exposes
workspaces over an HTTP API (v0 contract), a global Linux FUSE mount, and a
single-process daemon (`agentfsd`). Storage is pure-Go SQLite (WAL,
`synchronous=FULL`) with copy-on-write immutable trees, atomic commits,
generation counters and ETags.

## Layout

```
cmd/agentfs-stored/  standalone storage node (HTTP /v1/storage/, owns SQLite)
cmd/agentfsd/        compute/API daemon CLI (local SQLite or remote storage)
pkg/storage/         SQLite storage: objects / branches, CAS, transactions, leases
pkg/storage/remote/  remote storage.Backend HTTP client + server handler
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
| `--db` | `agentfs.db` | SQLite database path in local mode (relative to the working directory); `-wal`/`-shm` sidecars appear next to it. Ignored in remote mode |
| `--fuse-root` | `/run/agentfs` | global FUSE mountpoint; pass `--fuse-root=""` to disable FUSE entirely |
| `--fuse-branch-root` | `""` | opt-in FUSE mountpoint exposing all branches as `<branch-root>/<wsID>/<url.PathEscape(branch)>`; pass `--fuse-root=""` to mount only this |
| `--fuse-debug` | `false` | verbose go-fuse debug logging |
| `--remote-storage` | `""` | non-empty selects remote storage mode with this base URL (for example `http://127.0.0.1:8791`); no local `--db` file is opened or created |
| `--lease-blocking` | `true` | wait boundedly for another owner's unexpired branch lease; `false` returns 409 `lease_held` immediately |
| `--owner-id` | `""` | writer identity for branch leases (empty auto-generates a random id) |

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
| 10 | `POST /v1/workspaces/{id}/delete` | body `{"path","recursive","branch"?}` (or `?branch=`); `{"deleted":true}`; 409 `dir_not_empty`, 403 `readonly_prefix` |
| 11 | `POST /v1/workspaces/{id}/move` | body `{"from","to","overwrite","branch"?}` (or `?branch=`); single atomic commit; 409 `already_exists`, 403 `readonly_prefix` |
| 12 | `GET/PUT/PATCH /v1/workspaces/{id}/state` | fixed `.agent/state.json`, bypasses `readonly_prefixes`; GET missing returns `{}` with no ETag; PUT/PATCH return canonical Go JSON; 409 `state_conflict`; PATCH is RFC 7396 merge patch; 8 MB body limit |
| 13 | `GET /v1/workspaces/{id}/branches` | 200 `{"branches":[{name,head,generation,tree_hash},...]}` sorted by name |
| 14 | `POST /v1/workspaces/{id}/branches` | body `{"name","from"}` (`from` optional, defaults to `main`; branch name or commit hash); 200 `{name,head,generation,tree_hash}`; O(1) fork; 409 `branch_exists`, 400 `invalid_branch_name`, 404 `branch_not_found`/400 `invalid_commit` |
| 15 | `DELETE /v1/workspaces/{id}/branches?name=&expected_head=` | `{"deleted":true,"name":...}`; 409 `branch_delete_forbidden` (main), 404 `branch_not_found`, 409 `branch_head_moved`; objects are retained |
| 16 | `POST /v1/workspaces/{id}/merge` | body `{"src_branch","dst_branch","expected_dst_head"}` (`dst_branch` defaults to `main`); 200 `{"merged","head","generation","src_branch","dst_branch","fast_forward"?, "conflicts"?}`; 409 `merge_conflict` with `{"conflicts":[{"path","reason"}]}`; 409 `branch_head_moved`, 404 `branch_not_found` |
| 17 | `POST /v1/workspaces/import` | body `{"id","source_dir","readonly_prefixes"?,"ignore"?}`; full local directory import into a new workspace (see below); 200 `ImportResult` (`workspace`, `files`, `dirs`, `symlinks`, `skipped`, `bytes`, `commits`); 409 `workspace_exists`, 400 `invalid_source_dir`/`invalid_workspace_id`/`invalid_path`, 413 `too_large` |
| 18 | `POST /v1/workspaces/{id}/export` | body `{"branch"?,"target_dir","overwrite"?}` (`branch` defaults to `main`); 200 `ExportResult` (`branch`, `head`, `files`, `dirs`, `symlinks`, `bytes`, `target_dir`); 400 `bad_request`/`not_a_dir`, 404 `branch_not_found`/`workspace_not_found`, 409 `target_not_empty`/`already_exists` |

The file/list/tree/read/file/state endpoints accept an optional `branch` query
parameter, and `POST .../delete` and `POST .../move` accept an optional
`branch` either as a query parameter or as a `"branch"` field in the JSON body.
If both are non-empty they must match; otherwise the request fails with 400
`bad_request`. Omitting `branch` (or passing an empty value) keeps the v0
behavior on `main`; naming a branch that does not exist returns 404
`branch_not_found` and never falls back to or writes `main`.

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
  commit + workspace meta + branch CAS) and increments that branch's
  `generation` by one. Only commits to `main` update the `__workspace__`
  metadata object (`head`, `tree_hash`, `generation`, `parent_commit`);
  `WorkspaceInfo.Generation` always reports the `main` branch generation, and
  writes to other branches never overwrite `wsMeta`.
- Branch names are 1..128 bytes from `[a-zA-Z0-9._/-]`, cannot start or end
  with `/`, and cannot contain `..` or `//` (for example `agent/1` is valid).
  Branch names are passed in query parameters or JSON bodies, never in URL
  paths; invalid names return 400 `invalid_branch_name`.
- `POST .../branches` (core `ForkBranch`) only inserts one branch row with a
  create-only CAS; it writes zero blobs, trees, manifests or commits and points
  the new branch directly at the source head commit. All branches of a
  workspace share the same immutable object store and are protected by the
  workspace lock. A snapshot is just a branch reference that is never written
  to (for example `cp-001`); restoring is an O(1) fork from that branch name or
  from its head commit hash.
- Branch file/state operations use the same implementation as `main`
  (`Branch` view handles); readonly prefixes, ETags, If-Match/If-None-Match and
  per-branch `.agent/state.json` apply identically. Deleting a branch requires
  a head CAS (`expected_head`), forbids deleting `main`, invalidates live
  handles (`branch_not_found`) and leaves all objects in place.
- Merging is a minimal three-way merge inside one workspace (no
  cross-workspace merge). The merge base is found over the commit DAG
  following both `parent` and `merge_parent`; a merge commit records
  `parent = old destination head` and `merge_parent = source head`. An
  unchanged destination fast-forwards the branch ref without a new commit, and
  re-merging already-contained history is a no-op (`merged:false`).
- Conflicts are computed over the complete merged tree before any write: a
  conflicting merge returns 409 `merge_conflict` with a sorted, deduplicated
  `conflicts` array (`path`, `reason` in `modify_delete`, `add_add`,
  `type_conflict`, `content_conflict`, `mode_conflict`) and writes no objects,
  trees, commits or metadata, leaving the target head unchanged (no partial
  tree is published). Renames are not tracked at inode level: they are a
  delete of the old path plus an add of the new path.
- Text files are line-merged only when all three versions (base, destination,
  source) are files of at most 1 MiB, valid UTF-8 and contain no NUL byte.
  Edits are computed with an LCS diff (bounded to 2,000,000 DP cells; larger
  cases become `content_conflict`); identical edits deduplicate, non-overlapping
  edits stitch together, and overlapping edits or differing insertions at the
  same line conflict. Binary/invalid-UTF-8/large files and differing mode
  changes also conflict instead of guessing. On success new blobs/manifests
  and only changed tree nodes are written in the same transaction as the merge
  commit and branch CAS.
- Concurrent merges into one destination should pass `expected_dst_head` and
  retry on 409 `branch_head_moved` after refreshing the destination head;
  without the precondition a later merge can still race on the branch CAS and
  fail with `branch_head_moved`.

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
- Non-Linux builds compile a stub whose `Mount` and `MountBranch` return an
  explicit "FUSE is not supported on this platform" error.

### Branch FUSE mount

`--fuse-branch-root` enables a second, independent mount (FsName/Name
`agentfs-branches`) that exposes every branch of every workspace at
`<branch-root>/<wsID>/<url.PathEscape(branch)>`. For example `main` appears as
`main` and `feature/login` appears as `feature%2Flogin`. FUSE `Lookup` resolves
one path component at a time, while `ValidBranchName` allows `/`; `url.PathEscape`
maps valid branch names (charset `[a-zA-Z0-9._/-]`, no `%`) bijectively onto
single FUSE name components, escaping only `/` as `%2F`.

Workspace directories and branch directories appear/disappear dynamically with
the HTTP API (`GET /v1/workspaces`, `GET /v1/workspaces/{id}/branches`). Branch
root contents are live `*core.Branch` views sharing the same `core.Manager` as
`?branch=` HTTP requests, so reads and writes are immediately visible across
both faces. `readonly_prefixes` (`.agent` -> `EROFS`) and symlink containment
(`ContainedLinkTarget`) apply independently to each branch.

The mount root and `<wsID>` containers, as well as each branch root directory
itself, are not writable as virtual objects: `mkdir`/`rmdir`/`unlink`/`chmod`
on them return `EPERM`, and `Open` returns `EISDIR`. Creating/deleting branches
is done only through `/v1/workspaces/{id}/branches`. Files, directories and
symlinks *inside* a branch root behave normally; `rename` within one branch
works, while `rename` across branches or across workspaces returns `EXDEV`.
`--fuse-root` and `--fuse-branch-root` must point to different directories;
either mount failure is non-fatal.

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

## Storage backend interface and branch leases

- `pkg/storage` exposes `storage.Backend` (`RunTx`, `GetObject`, `GetBranch`,
  `ListBranches`, `ListWorkspaceMetas`, `DeleteWorkspace`, `AcquireLease`,
  `ReleaseLease`, `Close`) and `storage.TxOps` (object/branch operations plus
  `GetLease`/`PutLease`). The core `Manager` depends only on `Backend`;
  `NewManager(store, opts...)` accepts `WithOwnerID`, `WithLeaseTTL`,
  `WithLeaseBlocking` and `WithClock`.
- Branch leases live in the separate `branch_leases` table (not `branches`),
  keyed by `(ns, name)` with `owner`, monotonic `epoch` and millisecond
  `expires_at`. Rows are never deleted; release sets `owner=""` and
  `expires_at=0` while keeping `epoch` so epochs are never reused.
- Writes lazily acquire/renew the branch lease before mutating (no background
  goroutine; default TTL 2s). Taking over with a new epoch reloads the branch
  head/root/generation from storage first. Commit, fast-forward merge and branch
  delete call `CheckLease` inside the write transaction before any object write
  or CAS, so stale/expired writers roll back with no partial state.
- `409 lease_held`: another owner holds an unexpired lease for the branch
  (immediate with `WithLeaseBlocking(false)`; default blocking waits boundedly
  up to 10s). `409 lease_fenced`: the writer's owner/epoch/expiry no longer
  matches the current lease row inside the transaction.
- Scope: the agent-facing HTTP API (`pkg/httpapi`) has no lease endpoints yet
  (leases are managed automatically by core writes and by the internal
  `/v1/storage/lease/...` protocol in remote mode), no cross-node real-time
  read-cache invalidation, and the 2s default TTL assumes roughly synchronized
  node local clocks. Transactions use SQLite `_txlock=immediate` so multiple
  Store instances sharing one database file serialize writes without
  busy-snapshot errors.

## 存算分离远端存储模式 (remote storage mode)

```
  +------------------+       +------------------+       +------------------+
  | stateless node A |       | stateless node B |       | stateless node C |
  |    agentfsd      |  ...  |    agentfsd      |  ...  |    agentfsd      |
  +--------+---------+       +--------+---------+       +--------+---------+
           |                          |                          |
           +------------- HTTP /v1/storage/ (JSON RPC) ----------+
                                      |
                         +------------v------------+
                         |     agentfs-stored      |
                         |  remote.NewHandler(st)  |
                         +------------+------------+
                                      |
                         +------------v------------+
                         | local SQLite (WAL,      |
                         | synchronous=FULL,       |
                         | _txlock=immediate)      |
                         +-------------------------+
```

`pkg/storage/remote` implements `storage.Backend` on the compute side
(`remote.Client`, stdlib only) and the matching HTTP handler on the storage
side (`remote.NewHandler(storage.Backend)`). `cmd/agentfs-stored` owns the
SQLite database; any number of `agentfsd --remote-storage URL` compute nodes
can share it. Compute nodes are stateless: they rebuild workspace trees from
the storage server at startup and never open or create a local database file
in remote mode.

### Quick manual demo (three terminals)

Build once:

```sh
go build -o agentfs-stored ./cmd/agentfs-stored
go build -o agentfsd ./cmd/agentfsd
```

Terminal 1 — storage node (owns SQLite WAL/FULL):

```sh
./agentfs-stored --addr 127.0.0.1:8791 --db ./agentfs-storage.db
```

Terminal 2 — compute node A (`--fuse-root=""` disables FUSE on all platforms):

```sh
./agentfsd --addr 127.0.0.1:8790 --remote-storage http://127.0.0.1:8791 \
  --fuse-root="" --lease-blocking=false --owner-id node-a
```

Create a workspace, write/read, fork and merge (agent HTTP API):

```sh
BASE=http://127.0.0.1:8790
curl -sS -X POST "$BASE/v1/workspaces" -H 'Content-Type: application/json' -d '{"id":"demo"}'
curl -sS -X PUT "$BASE/v1/workspaces/demo/file?path=hello.txt" --data-binary 'hello remote'
curl -sS "$BASE/v1/workspaces/demo/read?path=hello.txt"
curl -sS -X POST "$BASE/v1/workspaces/demo/branches" -H 'Content-Type: application/json' \
  -d '{"name":"agent/x","from":"main"}'
curl -sS -X PUT "$BASE/v1/workspaces/demo/file?path=branch.txt&branch=agent/x" --data-binary 'from branch'
curl -sS -X POST "$BASE/v1/workspaces/demo/merge" -H 'Content-Type: application/json' \
  -d '{"src_branch":"agent/x","dst_branch":"main"}'
curl -sS "$BASE/v1/workspaces/demo/read?path=branch.txt"
```

Terminal 3 — compute node B on another port, started after the workspace
exists so its startup workspace discovery sees `demo`:

```sh
./agentfsd --addr 127.0.0.1:8792 --remote-storage http://127.0.0.1:8791 \
  --fuse-root="" --lease-blocking=false --owner-id node-b
curl -sS "http://127.0.0.1:8792/v1/workspaces/demo/read?path=hello.txt"
```

Kill compute node A (for example `kill -9` / close its terminal), start a new
`agentfsd` process pointing at the same `--remote-storage`, and the workspace
data is still readable. With the default `--lease-blocking=true`, a write
waits for the dead node's lease TTL to expire, takes over with a new epoch and
succeeds:

```sh
./agentfsd --addr 127.0.0.1:8790 --remote-storage http://127.0.0.1:8791 \
  --fuse-root="" --owner-id node-a2
curl -sS "http://127.0.0.1:8790/v1/workspaces/demo/read?path=branch.txt"
curl -sS -X PUT "http://127.0.0.1:8790/v1/workspaces/demo/file?path=after.txt" --data-binary 'after restart'
```

### Protocol and design notes

- **Batched atomic commit**: `Client.RunTx` stages callback writes in an
  isolated `stagedTx` and sends one ordered batch to `POST /v1/storage/tx`.
  The server executes every operation inside one `Backend.RunTx` transaction,
  so objects/trees/commits/meta/CAS either all commit or all roll back. A
  callback error or panic sends nothing. `check_lease` is also staged and
  re-executed server-side inside the real transaction, so fencing is atomic
  with the writes and CAS. No network transaction is held open across the
  callback.
- **Atomic lease RPC**: `AcquireLease`/`ReleaseLease` are dedicated
  `Backend` methods mapped to single server-side transactions
  (`/v1/storage/lease/acquire` and `/release`). This avoids a cross-network
  read-modify-write race when several compute nodes contend for the same
  branch lease.
- **Server-side fencing**: every write transaction checks the lease inside the
  storage server's local transaction before objects or branch refs change. A
  stale owner/epoch/expiry returns 409 `lease_fenced`, rolls back all staged
  writes, and leaves the branch head unchanged.
- **Endpoints**: `GET /v1/storage/healthz`, `POST /v1/storage/tx`,
  `GET /v1/storage/object?ns=&hash=`, `GET /v1/storage/branch?ns=&name=`,
  `GET /v1/storage/branches?ns=`, `GET /v1/storage/metas`,
  `POST /v1/storage/delete-workspace`, `POST /v1/storage/lease/acquire`,
  `POST /v1/storage/lease/release`, `GET /v1/storage/lease?ns=&branch=`.
  All parameters travel in query strings or JSON bodies (never path segments),
  so branch names containing `/` (such as `agent/x`) work unchanged.
- **Boundaries**: storage RPCs have no authentication/authorization and should
  only listen on a trusted private network. Lease expiry uses client-supplied
  `now_ms` timestamps (`WithClock`), so clock drift between compute nodes is
  assumed to be small relative to the lease TTL. Between two already-running
  compute nodes, a non-lease-holder's in-memory read view does not observe the
  other node's latest commits in real time; taking over a lease with a new
  epoch reloads the branch snapshot from storage, and a restarted compute node
  reloads everything. Cross-node real-time directory/workspace discovery and
  read-cache invalidation are future work.

## 本地目录导入与导出（LayerFS 式 store 快照）

导入把 `agentfsd` 主机上的一个完整本地目录扫描并写入一个新 workspace 的
content-addressed store（类似 LayerFS 的本地目录快照），导出则把指定分支的
某个提交快照物化回 `agentfsd` 主机上的本地目录。

```sh
BASE=http://127.0.0.1:8790
# 全量导入本地目录（忽略 .git 和 node_modules）
curl -sS -X POST "$BASE/v1/workspaces/import" -H 'Content-Type: application/json' \
  -d '{"id":"repo","source_dir":"/home/me/project","ignore":[".git","node_modules"]}'
# 把 agent/1 分支导出到本地目录（允许覆盖同名文件）
curl -sS -X POST "$BASE/v1/workspaces/repo/export" -H 'Content-Type: application/json' \
  -d '{"branch":"agent/1","target_dir":"/tmp/exported","overwrite":true}'
```

语义与边界：

- `source_dir` / `target_dir` 是 `agentfsd` 进程所在主机的本地路径。远端存储
  模式下，目录扫描、读取和落盘由 compute 节点 `agentfsd` 完成，对象通过
  `remote.Backend` 写入 `agentfs-stored`；存储服务端本身不访问任何本地目录。
- 导入先创建 workspace（已存在返回 409 `workspace_exists`），再只读扫描目录，
  最后分批提交到 `main`。`ignore` 与 `readonly_prefixes` 使用相同的相对前缀
  规范化（如 `"/.git"` -> `".git"`），命中前缀的目录整体跳过。
- 空目录会保留；符号链接按虚拟链接保存（不跟随、允许悬空），指向目录的循环
  链接不会被递归。FIFO、socket、设备等特殊文件不会打开，只记录在
  `skipped`（始终为非 null 的数组，按路径排序）。
- 导入按对象字节分批提交，每批默认上限 32 MiB；单文件上限 128 MiB，超过返回
  413 `too_large`。大于 256 KiB 的文件使用 CDC + manifest v2。去重基于内容哈希
  （`PutObjectIfAbsent`）在**同一对象命名空间（ns）**内生效：同一 workspace 内
  重复写入以及各分支共享相同块不会重复存储；不同新 workspace 默认各自使用独立
  namespace（各自保存一份该命名空间下的对象记录），跨 workspace 的 O(1) 零拷贝
  共享请使用 `CloneWorkspace` 或分支。
- 失败原子性：导入前的参数校验与目录扫描阶段若失败（如超限文件、路径非法、
  源目录不可读），不会创建 workspace，修正后可用同一 id 重试；扫描成功后才创建
  workspace 并进入写入阶段。若进入写入阶段后本地文件发生变动导致读取失败，已
  提交的批次会保留在 `main` 上（预期的部分导入语义）。
- 导出默认 `branch` 为 `main`；目标目录不存在时创建，已存在且非空时默认返回
  409 `target_not_empty`，必须显式 `overwrite:true` 才覆盖同名文件/链接。
  覆盖只替换分支中同路径的普通文件或链接，不会删除目标目录中无关的本地文件
  （如 `keep-me.txt`），也绝不会对目录做递归删除；目标路径类型与分支冲突时
  报错并保留已有内容。
- 导出先在 workspace 读锁下抓取分支的不可变 `root`/`head` 快照，再在锁外遍历
  树和读取对象并写盘，因此导出的是某个提交的完整一致树，不会出现撕裂状态。
- 虚拟符号链接若使用以 `/` 开头的 workspace 绝对目标，导出时会改写成相对链接
  （相对链接所在目录计算），确保解析后仍指向导出目录内部；普通相对链接按原
  目标写出。文件 mode 与 mtime 尽力还原（Unix 上保留可执行位）。

## Implemented vs intentionally cut

Implemented: workspace lifecycle, O(1) COW clone, files/dirs/symlinks,
readonly prefixes, state document with ETag CAS and RFC 7396 merge patch,
same-workspace multi-branch fork/delete with O(1) snapshots and restores,
three-way merge with conflict reporting and fast-forward/no-op paths, CDC
chunked large files with manifest v2 and legacy v1/inline read compatibility,
partial Range reads (core/HTTP/FUSE), storage `Backend`/`TxOps` abstraction,
branch leases with fencing, remote storage backend (`pkg/storage/remote`,
`cmd/agentfs-stored`) with stateless compute nodes, full local directory import
into content-addressed store snapshots and branch export back to local
directories, restart recovery from branch heads + commit chain + main metadata,
Linux FUSE mount, daemon CLI, concurrency, crash-recovery and multi-process
tests.

Intentionally not implemented tonight (per task scope):

- **GC**: deleted workspaces and superseded objects/trees/commits are retained;
  this is what lets clones survive deletion of their source and restart.
- **Cross-namespace transactions**: every transaction is scoped to one
  workspace ID (object namespace); clones share immutable source objects via a
  read fallback to the source object namespace.
- **Cross-workspace merge, cherry-pick/rebase and inode-level rename
  tracking**: branches and merges exist only inside one workspace. Snapshot/restore is modeled as read-only
  branch refs plus `ForkBranch`, not separate endpoints.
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
- `--fuse-root` and `--fuse-branch-root` mount failures are non-fatal so
  HTTP-only environments can still run the daemon.
