# AgentFS 通宵开发报告（OVERNIGHT_REPORT）

## 1. 概要

在 `C:\Users\123\Desktop\自学\agent_fs\agentfs` 从零完成了 AgentFS：

- Go 1.27.5 + `github.com/hanwen/go-fuse/v2 v2.12.1` + `modernc.org/sqlite v1.64.0`（纯 Go，无 CGO）。
- SQLite WAL + `synchronous=FULL`，`objects` / `branches` 两张表，5 个核心存储操作（`WithTx`、`GetObject`、`PutObject`、`GetBranch`、`CASBranch`），事务不跨 namespace。
- 每 workspace 内存 COW 目录树，写入走 COW 路径 + 原子替换；commit 链持久化，重启从 branch head / meta / trees 重建，blob 懒加载。
- HTTP API v0 全部 13 组端点（含 `/state` 的 ETag CAS 与 RFC 7396 merge patch、`readonly_prefixes`、`clone` O(1) COW）。
- Linux FUSE 全局挂载（`AllowOther=true`、零缓存超时、`FOPEN_DIRECT_IO`、Flush/Fsync/Release 同步提交）；非 Linux 为显式报错 stub。
- `cmd/agentfsd` daemon、`scripts/run-demo.sh`、`scripts/run-demo.ps1`、`scripts/smoke.sh`。
- M4 并发压力测试与崩溃恢复测试（真实硬杀子进程），README 与 ovnfs 未修改（已用 `git -C ../ovnfs status --short` 确认干净）。

**重要：所有测试、构建、脚本均真实执行过；下面结果均为实际输出。唯一没有在本机验证的是“真实裸机 Linux / KVM 下的 FUSE”，FUSE 在 WSL2 Ubuntu 24.04（Linux 6.18.58.1-microsoft-standard-WSL2，`/dev/fuse` 可用，`/etc/fuse.conf` 已含 `user_allow_other`）中真实挂载并通过集成测试与端到端脚本。Windows 上 FUSE 只验证了 stub。**

## 2. 环境与工具链

- 主平台：Windows 10 Pro 10.0.19045，Git Bash（MSYS）与 PowerShell 5.1。
- Windows 原 PATH 中没有 Go。已下载官方 `go1.27.5.windows-amd64.zip` 到任务私有目录：
  `C:\Users\123\AppData\Local\Temp\go-toolchain-win\go\bin\go.exe`（未写入系统 PATH；每条命令临时 `export PATH="/tmp/go-toolchain-win/go/bin:$PATH"`）。
- Windows 有 gcc（conda-forge 16.2.0），`go test -race` 可用并已实际运行。
- WSL：`Ubuntu-24.04`（uid 1000，`/dev/fuse` 为 `crw-rw-rw-`，`fusermount3` 存在，`/etc/fuse.conf` 中 `user_allow_other` 已开启；无 passwordless sudo，未修改系统配置）。
- WSL 内下载了 Linux 官方 Go 到任务私有持久目录 `~/.agentfs-overnight/go`（`/tmp` 在 WSL 调用之间会被清空，因此项目副本、GOCACHE、GOMODCACHE 也放在 `~/.agentfs-overnight/`）。WSL 中未修改系统 PATH。
- 项目仅通过 `tar` 同步到 WSL 的 `~/.agentfs-overnight/proj` 进行 Linux 构建/测试，未在仓库内产生构建产物。

## 3. 里程碑与提交（本地 git，未 push、未开 PR）

| 里程碑 | 提交 | 说明 |
| --- | --- | --- |
| M0 | `55e0e86` | SQLite 存储层：WAL、`objects`/`branches`、`WithTx`/CAS、回滚与并发 CAS 测试 |
| M1 | `fe3de9c` | COW core（workspace/file/state/symlink/chunk/restart）+ HTTP API v0 + 集成测试（含 core↔HTTP 跨面可见） |
| M2 | `d0627c4` | Linux FUSE 挂载、非 Linux stub、`agentfsd` CLI、三个 demo/smoke 脚本、真实 FUSE 集成测试 |
| M3 | 无独立提交（自检在 `d0627c4` 上执行，修复并入后续提交） | `go vet ./...`、`go test -race ./...`、脚本无前台挂起验证；未触发“同一错误连续 3 轮失败回滚”（没有持续 3 轮的错误） |
| M4 | `5acfeb5` | 并发压力测试、崩溃恢复测试、HTTP 并发测试、`DeleteWorkspace` 与提交锁串行化、`README.md` |
| 最终文档 | 本文件所在提交（`git log -1 -- OVERNIGHT_REPORT.md`） | `OVERNIGHT_REPORT.md` |

## 4. 实际执行的构建/测试命令与结果

### 4.1 最终状态（提交 `5acfeb5` 之后）

Windows（Git Bash，PATH 指向下载的 Go）：

```sh
cd /c/Users/123/Desktop/自学/agent_fs/agentfs
export PATH="/tmp/go-toolchain-win/go/bin:$PATH"
go version        # go version go1.27.5 windows/amd64
go build ./...    # BUILD_OK
go vet ./...      # VET_OK
go test -count=1 ./...
```

实际输出：

```
?   	agentfs/cmd/agentfsd	[no test files]
ok  	agentfs/pkg/core	2.938s
ok  	agentfs/pkg/fsfuse	0.226s
ok  	agentfs/pkg/httpapi	2.033s
ok  	agentfs/pkg/storage	0.546s
```

```sh
go test -race -count=1 ./...
```

实际输出：

```
?   	agentfs/cmd/agentfsd	[no test files]
ok  	agentfs/pkg/core	5.771s
ok  	agentfs/pkg/fsfuse	1.218s
ok  	agentfs/pkg/httpapi	4.052s
ok  	agentfs/pkg/storage	1.522s
```

WSL Linux（`wsl.exe -d Ubuntu-24.04 -- bash ...`，PATH 指向 `~/.agentfs-overnight/go/bin`，项目在 `~/.agentfs-overnight/proj`）：

```sh
go version        # go version go1.27.5 linux/amd64
go build ./...    # BUILD_OK
go vet ./...      # VET_OK
go test -count=1 ./...
```

实际输出：

```
?   	agentfs/cmd/agentfsd	[no test files]
ok  	agentfs/pkg/core	3.812s
ok  	agentfs/pkg/fsfuse	0.486s
ok  	agentfs/pkg/httpapi	2.546s
ok  	agentfs/pkg/storage	0.432s
```

```sh
go test -race -count=1 ./...
```

实际输出：

```
?   	agentfs/cmd/agentfsd	[no test files]
ok  	agentfs/pkg/core	7.473s
ok  	agentfs/pkg/fsfuse	2.151s
ok  	agentfs/pkg/httpapi	7.479s
ok  	agentfs/pkg/storage	1.818s
```

```sh
go test -count=3 ./pkg/fsfuse/
```

实际输出：

```
ok  	agentfs/pkg/fsfuse	1.366s
```

FUSE 集成测试详细运行（WSL，提交 `d0627c4` 后首次通过，`5acfeb5` 后回归仍通过）：

```sh
go test -count=1 -v ./pkg/fsfuse/
```

实际输出摘要：

```
=== RUN   TestFuseIntegration
--- PASS: TestFuseIntegration (0.37s)
    --- PASS: TestFuseIntegration/dynamic_workspace_dirs (0.01s)
    --- PASS: TestFuseIntegration/shell_write_immediately_visible_over_HTTP (0.04s)
    --- PASS: TestFuseIntegration/chmod_+x_and_execute (0.02s)
    --- PASS: TestFuseIntegration/append_operator (0.02s)
    --- PASS: TestFuseIntegration/readonly_prefix_EROFS_and_state_bypass (0.02s)
    --- PASS: TestFuseIntegration/symlink_containment (0.04s)
    --- PASS: TestFuseIntegration/mkdir_rename_truncate_chmod_utimes (0.08s)
PASS
ok  	agentfs/pkg/fsfuse	0.373s
```

M3 首次自检（提交 `d0627c4` 上）也全部通过：
Windows `go test -race -count=1 ./...`：core 11.241s、fsfuse 9.162s、httpapi 10.177s、storage 8.406s；
WSL `go test -race -count=1 ./...`：core 4.559s、fsfuse 2.484s、httpapi 4.984s、storage 2.430s。

### 4.2 端到端脚本（全部真实运行，退出码 0）

Windows Git Bash：

```sh
timeout 180 bash scripts/smoke.sh
# == [1/8] ... == [8/8] verify persistence after crash/restart ==
# SMOKE PASS   (EXIT=0)
# 覆盖：build/start/create/写文件+mode 0755/state CAS 冲突 409 state_conflict/新 PATCH/
#       clone COW 独立性/kill -9 daemon 重启同 DB/文件、ETag、mode、state、clone、readonly 403
PORT=18790 timeout 180 bash scripts/run-demo.sh
# ... == 7. readonly_prefix check ... 403 ... == DEMO PASS ==   (EXIT=0)
PORT=18790 powershell.exe -NoProfile -ExecutionPolicy Bypass -File scripts/run-demo.ps1
# ... 200 {"id":"w1",...} ... 403 {"code":"readonly_prefix",...} == DEMO PASS ==
```

WSL Linux：

```sh
timeout 180 bash scripts/smoke.sh
# SMOKE PASS   (EXIT=0)
```

WSL Linux 真实 daemon + FUSE 端到端（临时脚本，不在仓库内；内容为：build `agentfsd`，以 `--fuse-root` 临时目录启动，POST 创建 `w1`（readonly `/.agent`），经挂载点 `mkdir/printf/chmod +x/执行 ./run.sh/>> 追加`，curl 立即读取验证，HTTP PUT `/state` 后经 FUSE 读取，`echo >`/`touch`/`chmod` 写 `.agent` 均失败，`kill -9` daemon 并重新挂载同一 DB 后验证文件、state、可执行脚本仍在）：

```
== health: {"ok":true} ==
== shell write through FUSE, immediate HTTP visibility ==
exec ok: fuse-exec-ok
append ok
== HTTP state write visible through FUSE; readonly EROFS ==
state + EROFS ok
== kill -9 daemon, remount same DB, verify persistence ==
persistence ok: fuse-exec-ok
FUSE E2E PASS   (EXIT=0)
```

最终检查（Windows）：`netstat` 无 8790/18790/18791/18792/18893 监听，`tasklist` 无 `agentfsd` 残留；`git status --short` 干净；`git -C ../ovnfs status --short` 为空（ovnfs 未修改）。

### 4.3 开发过程中真实遇到的失败与修复（均如实记录）

1. **Go 不在 PATH**：搜索常见路径未找到；联网下载官方 Go 1.27.5 到任务私有目录后解决。
2. **Windows 下 `go mod tidy` 移除了 go-fuse**（Linux build tag 文件在 Windows 不参与编译）：在 WSL 中 `go get github.com/hanwen/go-fuse/v2@v2.12.1` + `go mod tidy`，将 `go.mod`/`go.sum` 同步回项目；之后 Windows/Linux 构建都通过。
3. **WSL `/tmp` 在两次 `wsl.exe` 调用间被清空**：导致首次 Linux 工具链/项目副本丢失；改用 `~/.agentfs-overnight/` 持久目录。
4. **`scripts/run-demo.ps1` 报 `DEMO FAIL: daemon did not become ready`**：原因是 `Send-Req` 的 `[string]$Body = $null` 在 PowerShell 中变成空字符串，GET 请求也被附加了空 `ByteArrayContent` 导致异常；改为无类型 `$Body = $null` 后 `DEMO PASS`。
5. **`scripts/smoke.sh` 在 MSYS Git Bash 下 shebang 被路径转换破坏**：改为把请求 JSON 写入临时文件并用 `--data-binary "@$TMP/scriptN"` 传递，`SMOKE PASS`。
6. **FUSE 符号链接逃逸风险（写集成测试时发现）**：最初 FUSE `Readlink` 直接返回存储的绝对/`..` 目标，内核可能自行解析到宿主路径。新增 `core.ContainedLinkTarget`，将 FUSE `readlink` 改写为“从链接父目录到工作区内解析目标”的相对路径（绝对目标从 workspace 根重启、`..` 在根截断）；测试验证 `/etc/passwd` 链接读取返回 ENOENT 且 `readlink` 为 `etc/passwd`，`../../../../etc/passwd` 为 `../etc/passwd`，循环链接返回 ELOOP。核心 API 的存储目标与 `core.Readlink` 仍保持原样。
7. **新增测试首次编译/断言错误**：`Generation` 为 `int64` 导致的类型不匹配；崩溃测试误期望 clone 包含 clone 之后写入的 `big.bin`（已改为断言 clone 中 `not_found`）；`PutState` 后 generation 期望值少算 1。均修正后全绿。
8. **M2 前代码审查修正**：`errnoOf` 中 `workspace_exists` 重复 case 在 Linux 编译前已去除；`DeleteWorkspace` 在 M4 中增加 `w.mu` 锁，避免与同 workspace 提交交错。
9. **“同一错误失败 3 轮即回滚到上一个绿色提交”**：本次没有任何错误连续失败 3 轮，未触发回滚；所有里程碑提交时测试均为绿色。

## 5. 服务启动方式、默认端口与数据库位置

```sh
cd C:\Users\123\Desktop\自学\agent_fs\agentfs
# 若 go 不在 PATH：
#   Windows Git Bash: export PATH="/tmp/go-toolchain-win/go/bin:$PATH"
#   PowerShell:       $env:Path = "C:\Users\123\AppData\Local\Temp\go-toolchain-win\go\bin;$env:Path"

go build -o agentfsd.exe ./cmd/agentfsd
.\agentfsd.exe --addr 127.0.0.1:8790 --db .\agentfs.db --fuse-root=""
```

- 默认监听：`--addr` 默认 `:8790`（即所有接口的 8790 端口；本地访问 `http://127.0.0.1:8790`）。
- 默认数据库：`--db` 默认 `agentfs.db`，相对**启动时工作目录**；同目录会出现 `agentfs.db-wal`、`agentfs.db-shm`（`.gitignore` 已排除 `*.db`、`*.db-wal`、`*.db-shm`）。
- FUSE：`--fuse-root` 默认 `/run/agentfs`；传 `--fuse-root=""`（Git Bash 下 `--fuse-root=` 也可）禁用 FUSE。`--fuse-debug` 开启 go-fuse 调试日志。非 Linux 或挂载失败只记录 warning，HTTP 继续服务。
- 启动日志示例（真实）：`agentfsd: FUSE disabled by --fuse-root=""`、`agentfsd: listening on 127.0.0.1:8790 (db=...)`。
- 优雅退出：`SIGINT`/`SIGTERM`（Windows 控制台中断/终止）触发 HTTP Shutdown（5s 超时）、FUSE Unmount、数据库 Close。

## 6. 模糊点决策记录（最小实现 + 正确性优先 + 默认兼容）

1. **ETag**：无引号小写 SHA-256 hex（与 `agent_sandbox/internal/workspace/state.go` 的 `etagHex` 一致）；HTTP 响应头 `ETag` 与 JSON `etag`/`current_etag` 同格式。
2. **缺失 state**：`GET /state` 返回 200 `{}` 且不带 ETag；`PUT/PATCH` 输出 Go `json.Marshal(map[string]any)` 的规范排序 JSON；请求体必须是 JSON 对象，空体/null/数组/非对象 400 `bad_request`；8 MB 上限（超限 413 `too_large`）。
3. **Clone O(1)**：每个 workspace 有 `ObjectNS`（根属主）。clone 只写一个新的 commit（parent=源 head、tree=源 root hash、generation=1）和 meta（`ObjectNS` 指向源），新 branch 行在 clone 自己的 ns；对象读取先查自身 ns，未命中回退到 `ObjectNS`。因此 clone 共享不可变对象、后续写新对象落在自身 ns、源删除后 clone 仍可读（无 GC）。
4. **删除 workspace**：只删该 ns 的 branch 行与 `__workspace__` meta 对象，保留对象（支持 clone 存活与无 GC 设计）。
5. **哈希域分离**：blob=sha256(data)（同时是 ETag）；tree=`sha256("tree\x00"+canonical json)`；commit=`sha256("commit\x00"+json)`；manifest=`sha256("meta\x00"+json)`；workspace meta 对象 key 固定 `__workspace__`、kind=`meta`。
6. **大文件**：≤4 MiB 单 blob；>4 MiB 固定 4 MiB 分块 + manifest 对象（kind `meta`）；读取校验长度与整体 sha256。
7. **FUSE 符号链接**：存储目标原样保存在虚拟树；FUSE `readlink(2)` 返回工作区内包含的相对目标（防内核逃逸）；核心 `Readlink`/API 语义不变。
8. **FUSE 缓存一致性**：`EntryTimeout`/`AttrTimeout`/`NegativeTimeout` = 0，`FOPEN_DIRECT_IO`，写缓冲在 handle 中，`Flush`/`Fsync`/`Release` 同步调用 core 提交（append 用 `Append`，非 append 用 `Write`），因此 `echo x > f` 返回后 HTTP 立即看到新内容/ETag/generation。
9. **只读前缀**：`NormalizeReadonly` 做相对化、去空、去重、排序；命中判断 `p==prefix || strings.HasPrefix(p, prefix+"/")`；通用 file/delete/move（含解析后规范路径）拒绝 403 `readonly_prefix`；`/state` 绕过；FUSE 映射为 `EROFS`（包括对前缀目录本身的 chmod/utimes/rename/unlink/rmdir/mkdir/symlink）。
10. **FUSE 挂载失败非致命**：daemon 继续提供 HTTP（便于 Windows/macOS/无 `/dev/fuse` 环境）；非 Linux `fsfuse.Mount` 返回显式 `ErrUnsupported`（"FUSE is not supported on this platform"）。
11. **错误映射**：未命中路由 404 `not_found`、方法不对 405 `method_not_allowed`；错误 JSON 始终有 `error`、`code`；`current_etag` 仅冲突且存在当前对象时出现在顶层并同时写 `ETag` 响应头。
12. **文件大小限制**：HTTP PUT 64 MiB（`http.MaxBytesReader`，超限 413 `too_large`）；FUSE 单 handle 上限 256 MiB（超限 `EFBIG`）；state 8 MiB。
13. **默认 mode**：新文件 0644、覆盖无 `X-Mode` 保留原 mode、自动建父目录 0755、目录默认 0755、符号链接 0777；`mtime` 秒级；FUSE `Setattr` 的 truncate 更新 mtime，显式 mtime 优先。
14. **并发/锁**：每 workspace `sync.RWMutex`；写操作在锁内构建新 root + 待写对象，单事务写 blob/tree/commit/meta + CAS branch，提交成功后原子替换内存 root/head/generation；读操作只在 `RLock` 下解析当前 root。存储层 `WithTx` 用全局 `writeMu` 串行化（单进程单连接，`MaxOpenConns(1)`，`busy_timeout=10000`）。
15. **HTTP 路由**：手写路由而非第三方框架；`/state` 与 `/file` 等路径参数统一走 `NormPath`（拒绝 NUL、越界 `..`，空/`.` 表示根）。

## 7. 已知缺陷、限制与未验证部分

**未验证/环境相关：**

- **FUSE 仅在 WSL2 Ubuntu 24.04（内核 6.18.58.1-microsoft-standard-WSL2）真实验证**；真实裸机 Linux、其他内核/发行版、KVM 未验证（KVM 未使用）。Windows/macOS 仅编译并测试了 stub（`ErrUnsupported`），没有真实 FUSE。
- FUSE 集成测试在缺少 `/dev/fuse` 时会 `t.Skip`；本机 WSL 中未跳过，真实通过。
- 多 daemon 同时打开同一 SQLite 文件未设计/未测试（SQLite 本身有锁与 CAS，但内存树缓存不跨进程同步）；默认单进程 daemon。

**功能边界（按任务范围有意砍掉或最小实现）：**

- **无 GC**：删除的 workspace 的 branch/meta 删除，但对象、旧 tree/commit 永久保留；这保证 clone 在源删除/重启后仍可读。
- **无跨 namespace 事务**：`WithTx(ns, fn)` 只允许单 workspace ns；clone 通过对象读取回退共享源对象。
- **无 HTTP Snapshot/Restore**：只实现 clone，没有 snapshot/restore 端点。
- 无 hardlink、xattr、文件锁、uid/gid 映射（FUSE 固定 uid/gid 0，`DisableXAttrs=true`）；`Rename` 仅支持 flags=0（`RENAME_NOREPLACE`/`RENAME_EXCHANGE` 返回 `EINVAL`），跨 workspace rename 返回 `EXDEV`。
- FUSE 写缓冲在内存 handle 中直到 Flush/Fsync/Release；未做 writeback cache，单 handle 上限 256 MiB；对超大数据需走 HTTP（64 MiB/次）或分块写。
- 符号链接最大展开 40 次；核心 API 对循环链接返回 400 `invalid_path`，FUSE 映射为 `ELOOP`。
- `mtime` 为秒级精度（`int64` 秒），HTTP `X-Mtime` 与 FUSE `Attr.Mtime` 同源。
- 性能：全局 `writeMu` 串行化所有提交（单连接 SQLite），高并发写吞吐有限；读路径在内存树 + SQLite 按需读取，每次提交会递归写入所有 tree 对象（包括未变化的子树），对象 upsert 幂等但写放大存在。

**代码审查发现的边界行为（未作为缺陷修复，如实记录）：**

- 若某 workspace 已从 map 中删除，而另一 goroutine 在删除前已取得其指针并在等待 `w.mu`，该次变更在 `CASBranch` 失败后返回 500 `internal_error`（不会产生数据损坏；不会影响其他 workspace）。正常“先 DELETE 后操作”返回 404。
- 文件读取时先 `RLock` 复制 entry 再按内容哈希读 blob；blob 是不可变的且无 GC，因此快照一致；但如果外部手工删除了 SQLite 中 blob 行，读取会返回内部错误（正常路径不会发生）。
- `POST /v1/workspaces/{id}/clone` 的源/目标校验顺序为：源 404 优先、目标 409 次之（与参考 fake FS/客户端测试一致）。

## 8. 早晨验收命令

### Windows（PowerShell 或 Git Bash）

```powershell
cd C:\Users\123\Desktop\自学\agent_fs\agentfs
# 若系统没有 Go，使用通宵下载的任务私有工具链（临时生效，不改系统 PATH）：
$env:Path = "C:\Users\123\AppData\Local\Temp\go-toolchain-win\go\bin;$env:Path"

go version
go build ./...
go vet ./...
go test -count=1 ./...
go test -race -count=1 ./...
powershell -NoProfile -ExecutionPolicy Bypass -File scripts\run-demo.ps1
# Git Bash 下：
bash scripts/smoke.sh
bash scripts/run-demo.sh
```

手动启动与冒烟（HTTP only）：

```powershell
go run ./cmd/agentfsd --addr 127.0.0.1:8790 --db .\agentfs.db --fuse-root=""
# 另开终端：
curl.exe http://127.0.0.1:8790/healthz
# 预期 {"ok":true}；Ctrl+C 退出，临时测试数据库可用 --db 指向临时目录并在之后删除
```

### WSL Linux（真实 FUSE 挂载验收）

```sh
wsl -d Ubuntu-24.04 -- bash -lc '
  export PATH=$HOME/.agentfs-overnight/go/bin:$PATH
  export GOCACHE=$HOME/.agentfs-overnight/gocache GOMODCACHE=$HOME/.agentfs-overnight/gomodcache
  rm -rf ~/agentfs-check && cp -r "/mnt/c/Users/123/Desktop/自学/agent_fs/agentfs" ~/agentfs-check
  cd ~/agentfs-check
  go vet ./... && go test -race -count=1 ./...
'
```

真实 FUSE 手动验收（需 `/dev/fuse` 且 `/etc/fuse.conf` 含 `user_allow_other`，本机已满足）：

```sh
wsl -d Ubuntu-24.04 -- bash -lc '
  export PATH=$HOME/.agentfs-overnight/go/bin:$PATH
  rm -rf ~/agentfs-fuse-check && cp -r "/mnt/c/Users/123/Desktop/自学/agent_fs/agentfs" ~/agentfs-fuse-check
  cd ~/agentfs-fuse-check && go build -o /tmp/agentfsd ./cmd/agentfsd
  mkdir -p /tmp/agentfs-mnt
  /tmp/agentfsd --addr 127.0.0.1:8790 --db /tmp/agentfs-morning.db --fuse-root /tmp/agentfs-mnt
'
# 另开终端：
curl -s http://127.0.0.1:8790/healthz
curl -s -X POST http://127.0.0.1:8790/v1/workspaces -H "Content-Type: application/json" -d "{\"id\":\"w1\",\"readonly_prefixes\":[\"/.agent\"]}"
mkdir -p /tmp/agentfs-mnt/w1/scripts
printf "#!/bin/sh\necho ok\n" > /tmp/agentfs-mnt/w1/scripts/run.sh
chmod +x /tmp/agentfs-mnt/w1/scripts/run.sh
cd /tmp/agentfs-mnt/w1/scripts && ./run.sh        # 预期输出 ok
curl -s "http://127.0.0.1:8790/v1/workspaces/w1/read?path=scripts/run.sh"
printf "a\n" > /tmp/agentfs-mnt/w1/a.txt && printf "b\n" >> /tmp/agentfs-mnt/w1/a.txt
curl -s "http://127.0.0.1:8790/v1/workspaces/w1/read?path=a.txt"   # 预期 a 和 b 两行
echo x > /tmp/agentfs-mnt/w1/.agent/state.json   # 预期 Read-only file system（EROFS）
# 结束 daemon（Ctrl+C 或 kill）；若残留挂载：fusermount3 -u /tmp/agentfs-mnt
```

## 9. 交付文件

```
.gitignore
README.md
OVERNIGHT_REPORT.md
go.mod / go.sum
cmd/agentfsd/main.go
pkg/storage/storage.go, storage_test.go
pkg/core/{errors,path,tree,workspace,file,state}.go
pkg/core/{core_test,concurrency_test,crash_test}.go
pkg/httpapi/httpapi.go, httpapi_test.go, httpapi_concurrency_test.go
pkg/fsfuse/{fuse_linux.go,fuse_linux_test.go,fuse_stub.go,fuse_stub_test.go}
scripts/{run-demo.sh,run-demo.ps1,smoke.sh}
```

所有提交均为本地 commit；未执行 `git push`，未创建 PR。
