(function () {
  'use strict';
  var T = window.TUTORIAL;

  function timeline(active) {
    var items = [
      ['M0', '存储层', '55e0e86'],
      ['M1', 'COW core + HTTP API', 'fe3de9c'],
      ['M2', 'FUSE + daemon', 'd0627c4'],
      ['M3', '自检（无独立提交）', '—'],
      ['M4', '并发 + 崩溃恢复', '5acfeb5'],
      ['文档', 'OVERNIGHT_REPORT', '25696ea']
    ];
    return '<div class="diagram"><div class="dlabel">里程碑时间线</div><div class="drow">' +
      items.map(function (it, i) {
        var cls = 'dbox' + (i === active ? ' active' : (i < active ? ' done' : ' dim'));
        return '<div class="dcol"><div class="' + cls + '"><span class="dbox-title">' + it[0] + ' · ' + it[1] + '</span><span class="dbox-sub">' + it[2] + '</span></div></div>';
      }).join('') +
      '</div><div class="dnote">顺序不是随意的：先能持久地存 → 再有语义和 API → 再投影成挂载 → 最后用真实并发与硬杀来验收。</div></div>';
  }

  function layersVisual(active) {
    var boxes = [
      ['HTTP API（一等直连）', 'pkg/httpapi · 手写路由 · JSON 错误'],
      ['core 内存活树', 'pkg/core · COW root · w.mu'],
      ['storage 事务', 'pkg/storage · WithTx · CASBranch'],
      ['SQLite', 'objects / branches · WAL + FULL']
    ];
    var row1 = boxes.map(function (b, i) {
      return '<div class="dcol"><div class="dbox' + (i === active ? ' active' : (i < active ? ' done' : '')) + '"><span class="dbox-title">' + b[0] + '</span><span class="dbox-sub">' + b[1] + '</span></div></div>';
    }).join('<div class="darrow">→</div>');
    var fuseCls = 'dbox' + (active === 4 ? ' active' : '');
    return '<div class="diagram"><div class="dlabel">两个出口汇入同一个 core：HTTP API 一等直连，FUSE 投影给计算侧</div>' +
      '<div class="drow">' + row1 + '</div>' +
      '<div class="drow" style="margin-top:12px"><div class="dcol"><div class="' + fuseCls + '"><span class="dbox-title">FUSE 投影（Linux）</span><span class="dbox-sub">/run/agentfs/&lt;ws_id&gt; → 供 virtiofsd / 本机程序 → core.Manager</span></div></div><div class="darrow">↘</div><div class="dcol"><div class="dbox"><span class="dbox-title">同一棵内存活树 + 同一个 SQLite</span><span class="dbox-sub">HTTP 与 FUSE 不是两份数据互相同步，而是读写同一个状态本体</span></div></div></div>' +
      '<div class="dnote">Windows 上 FUSE 只编译 stub：Mount 返回 ErrUnsupported，HTTP API 照常独立工作（纯 API 模式完全不依赖 FUSE）。</div></div>';
  }

  function render(root, ctx) {
    root.innerHTML =
      '<header class="chapter-header">' +
      '<div class="kicker">第 0 章 · 全景地图</div>' +
      '<h1>每个里程碑到底加了什么，现状边界在哪</h1>' +
      '<p class="lede">先用 5 分钟看清全局：M0–M4 每个提交是在给「独立持久的 Agent 状态文件系统」搭哪块拼图、为什么按这个顺序、哪些能力已经验证到哪一步。后面的章节会沿着这张地图逐个拆开。</p>' +
      '<div class="chips">' +
      '<span class="chip">仓库 <b>agentfs</b></span>' +
      '<span class="chip">提交 <b>55e0e86 → 5acfeb5</b></span>' +
      '<span class="chip">本次实测 <b>Windows 10 · Go 1.27.5</b></span>' +
      '<span class="chip">主测试 <b>go test -count=1 ./... 全绿</b></span>' +
      '</div></header>';

    T.callout(root, 'info', '先看全景图',
      '如果还没看过 <a href="#/map">全景图</a>，强烈建议先去走一遍新版全景图里的<b>「存 / 算分离模拟器」</b>和<b>「四条理念宪法」</b>。本页讲的是「实现这个状态本体的里程碑顺序」和「真机验证边界」。源码卡片默认折叠，需要核对时点「▸ 展开真实代码」。');

    T.ideaBox(root, {
      pillar: '第 0 章总锚点 · 里程碑顺序服务存算分离',
      why: 'M0–M4 的顺序不是随便堆功能：<b>M0 先让 FS 脱离沙箱也能原子持久存</b>（独立存在的地基）→ <b>M1 长出目录/版本/CAS/HTTP API</b>（Agent 直接读写语义）→ <b>M2 再投影成 FUSE 挂载并封装 daemon</b>（给计算侧的兼容出口）→ <b>M4 用真并发与 kill -9 验收</b>（证明持久承诺不是空话）。',
      without: '如果按「给沙箱做个目录挂载工具」的窄思路排期，很容易先做 FUSE 挂载、最后才补持久层和 HTTP 契约——那样做出来的东西离开了挂载场景就立不住，又会退回沙箱附属目录。'
    });

    /* ---------------- ① 分步交互图 ---------------- */
    var s1 = T.section(root, '①', '分步交互图：从 M0 到 M4',
      '点「下一步」逐个看提交的改动文件、引入的能力和「为什么是现在」。');

    T.stepper(s1, {
      title: '五个里程碑：每一步只解决一个问题',
      note: '数据来自 git show --stat，未删改',
      steps: [
        {
          label: 'M0 存储层',
          title: 'M0 · 55e0e86 — 先把「原子、可重启恢复」的地基打好',
          html:
            '<p><b>新增文件（git show --stat）：</b></p>' +
            '<table class="simple-table"><tr><th>文件</th><th>行数</th><th>作用</th></tr>' +
            '<tr><td><code>pkg/storage/storage.go</code></td><td>+344</td><td>SQLite 打开/PRAGMA、objects/branches 表、WithTx、CASBranch</td></tr>' +
            '<tr><td><code>pkg/storage/storage_test.go</code></td><td>+193</td><td>PRAGMA/表结构、对象与分支 CAS、回滚、并发只有一赢家</td></tr>' +
            '<tr><td><code>go.mod</code> / <code>go.sum</code> / <code>.gitignore</code></td><td>+17 / +50 / +20</td><td>引入纯 Go SQLite（modernc.org/sqlite），忽略 *.db</td></tr></table>' +
            '<p><b>引入的能力：</b>WAL + <code>synchronous=FULL</code>；<code>objects(ns,hash,kind,data)</code> 与 <code>branches(ns,name,head)</code>；<code>WithTx</code> 单事务；<code>CASBranch</code> 条件更新；回滚不留半成品。</p>' +
            '<p><b>为什么先做它：</b>存算分离的前提是 FS 自己就是一个靠得住的「长期状态仓库」，而不是沙箱内存或临时目录的映射。先把「写进去的东西要么全成、要么全无，脱离沙箱 kill -9 后重启仍能读回来」钉死，上面的目录树和 HTTP API 才有意义。</p>' +
            timeline(0)
        },
        {
          label: 'M1 core+HTTP',
          title: 'M1 · fe3de9c — 给对象加上「路径、树、版本、CAS」的语义',
          html:
            '<p><b>新增/修改（10 个文件，+3928 行）：</b></p>' +
            '<table class="simple-table"><tr><th>文件</th><th>行数</th><th>作用</th></tr>' +
            '<tr><td><code>pkg/core/tree.go</code></td><td>+380</td><td>不可变 <code>Tree</code>/<code>Entry</code>、COW 复制、<code>resolvePath</code>、<code>mutateParent</code>、<code>loadTree</code></td></tr>' +
            '<tr><td><code>pkg/core/path.go</code></td><td>+110</td><td><code>NormPath</code> 防越界、<code>readonly_prefixes</code> 归一化、ETag 规范化</td></tr>' +
            '<tr><td><code>pkg/core/workspace.go</code></td><td>+466</td><td>Workspace 生命周期、COW 提交 <code>commitLocked</code>、O(1) <code>CloneWorkspace</code>、ObjectNS 回退</td></tr>' +
            '<tr><td><code>pkg/core/file.go</code></td><td>+877</td><td>Read/Write/Append/Stat/List/Tree/Delete/Move/Mkdir/Symlink/SetAttr、4MiB 分块</td></tr>' +
            '<tr><td><code>pkg/core/state.go</code></td><td>+214</td><td><code>.agent/state.json</code> 的 ETag CAS 与 RFC 7396 merge-patch</td></tr>' +
            '<tr><td><code>pkg/core/errors.go</code></td><td>+72</td><td>带 HTTP status / 业务 code 的 typed error</td></tr>' +
            '<tr><td><code>pkg/httpapi/httpapi.go</code></td><td>+412</td><td>手写路由，13 组端点、统一错误 JSON</td></tr>' +
            '<tr><td><code>pkg/core/core_test.go</code> + <code>httpapi_test.go</code></td><td>+740 +639</td><td>语义与 HTTP 集成测试</td></tr>' +
            '<tr><td><code>pkg/storage/storage.go</code></td><td>+18</td><td>补 <code>DeleteWorkspace</code>（只删 branch 与 meta，对象保留）</td></tr></table>' +
            '<p><b>为什么现在做：</b>M0 只存「哈希 → 字节」。Agent 真正需要的是「路径 → 文件/目录/软链接、版本号、条件写、只读前缀、克隆」。把这些语义放进 core，HTTP 和后面的 FUSE 就能共用同一套实现。</p>' +
            timeline(1)
        },
        {
          label: 'M2 FUSE+daemon',
          title: 'M2 · d0627c4 — 把同一份 core 投影成 POSIX 目录和独立 daemon',
          html:
            '<p><b>新增/修改（11 个文件，+1885 行）：</b></p>' +
            '<table class="simple-table"><tr><th>文件</th><th>行数</th><th>作用</th></tr>' +
            '<tr><td><code>pkg/fsfuse/fuse_linux.go</code></td><td>+822</td><td>全局 FUSE 挂载（Linux build tag）：Lookup/Readdir/Getattr/Open/Read/Write/Create/Mkdir/Unlink/Rmdir/Rename/Setattr/Readlink/Symlink/Flush/Fsync/Release</td></tr>' +
            '<tr><td><code>pkg/fsfuse/fuse_linux_test.go</code></td><td>+404</td><td>真实挂载集成测试（WSL2 验证）</td></tr>' +
            '<tr><td><code>pkg/fsfuse/fuse_stub.go</code> + test</td><td>+29 +27</td><td>非 Linux 显式返回 ErrUnsupported</td></tr>' +
            '<tr><td><code>cmd/agentfsd/main.go</code></td><td>+97</td><td>daemon：打开 DB → NewManager → 可选 FUSE → HTTP → 信号优雅退出</td></tr>' +
            '<tr><td><code>scripts/run-demo.sh / .ps1 / smoke.sh</code></td><td>+416</td><td>端到端演示与 kill -9 冒烟脚本</td></tr>' +
            '<tr><td><code>pkg/core/file.go</code></td><td>+80</td><td>为 FUSE 增加 <code>CheckWriteAccess</code>、<code>Append</code>、<code>ContainedLinkTarget</code> 等</td></tr></table>' +
            '<p><b>为什么现在做：</b>先让 HTTP API 这套面向 Agent 的契约稳定，再做 FUSE 投影，FUSE 就只是 core 的一层薄翻译，不需要另写一套存储逻辑。之所以确定「零缓存超时 + FOPEN_DIRECT_IO + Flush 时同步提交」，是为了保证「API 改完沙箱立刻可见、沙箱写完 API 立刻可见」——宁可牺牲本地缓存速度，也不破坏跨平面一致性。</p>' +
            timeline(2)
        },
        {
          label: 'M3 自检',
          title: 'M3 · 没有独立提交 — 用一整个窗口做自检，而不是堆功能',
          html:
            '<p><b>做了什么：</b>在 <code>d0627c4</code> 上跑 <code>go vet ./...</code>、<code>go test -race ./...</code>、三个脚本无前台挂起验证；发现的问题并入后续提交。</p>' +
            '<p><b>为什么单独留一个检查点：</b>功能刚连起来时最容易「能跑但数据错」。自检窗口专门找竞态、脚本挂起和跨面不一致；它没有新功能，所以不需要独立 commit。</p>' +
            '<div class="callout callout-info"><div class="callout-title">小知识</div>报告里记录的规则是「同一错误连续 3 轮失败才回滚到上一个绿色提交」。这次没有任何错误连续失败 3 轮，所以没触发回滚；M3 只是检查点。</div>' +
            timeline(3)
        },
        {
          label: 'M4 并发/崩溃',
          title: 'M4 · 5acfeb5 — 用真实并发和真实杀进程来验收「原子提交」',
          html:
            '<p><b>新增/修改（5 个文件，+1347 行）：</b></p>' +
            '<table class="simple-table"><tr><th>文件</th><th>行数</th><th>作用</th></tr>' +
            '<tr><td><code>pkg/core/concurrency_test.go</code></td><td>+527</td><td>并发写不同文件、同文件 CAS/LWW、clone 与源并发写</td></tr>' +
            '<tr><td><code>pkg/core/crash_test.go</code></td><td>+378</td><td>启动真实子进程写数据并 ack，<code>Process.Kill()</code> 后重开 DB 验证已确认写不丢</td></tr>' +
            '<tr><td><code>pkg/httpapi/httpapi_concurrency_test.go</code></td><td>+261</td><td>HTTP 层并发 state CAS 与文件写</td></tr>' +
            '<tr><td><code>pkg/core/workspace.go</code></td><td>+6 / -1</td><td><code>DeleteWorkspace</code> 加 <code>w.mu</code>，避免与在途提交交错</td></tr>' +
            '<tr><td><code>README.md</code></td><td>+175</td><td>契约、默认决策、已知限制</td></tr></table>' +
            '<p><b>为什么最后做：</b>只有功能齐了，才能用并发压测和硬杀去证明「单事务 + 内存 root 原子替换」不是口号。崩溃测试的做法：测试二进制把自己当子进程再启动（<code>-test.run=^TestCrashHelperProcess$</code>），子进程每写完一条就打印 ACK，父进程收到 2 条 ACK 后直接 <code>Process.Kill()</code>，再重新 <code>Open</code> 同一个 DB 验证文件内容、ETag、generation 与 clone 都在。</p>' +
            timeline(4)
        },
        {
          label: '文档',
          title: '25696ea — 把实测结果、踩坑、默认决策和未验证边界写清楚',
          html:
            '<p><b>新增：</b><code>OVERNIGHT_REPORT.md</code>（+339 行）：环境、每个提交的测试输出、端到端脚本、8 条踩坑与修复、14 条默认决策、已知限制、早晨验收命令。</p>' +
            '<p><b>为什么重要：</b>这份报告把「哪些真的跑过、在哪个平台跑的、哪些没验证」写成了可核查的事实。本教程里的每条「实测」都会注明平台和命令；跑不了的会明确写「未验证」。</p>' +
            '<div class="callout callout-success"><div class="callout-title">记住这条依赖链</div>storage（原子持久）→ core（树/版本语义）→ HTTP 与 FUSE（两个视图）→ 并发/崩溃测试（验收）。后面每章都挂在这条链上。</div>' +
            timeline(5)
        }
      ]
    });

    T.stepper(s1, {
      title: '一次 API 写请求穿过的四层，以及 FUSE 投影面如何共用 core',
      note: '细节在第 1、2、5、6 章展开',
      steps: [
        {
          title: '第 1 站 · HTTP 入口：手写路由把请求交给 handler',
          html: '<p><code>PUT /v1/workspaces/{id}/file?path=...</code> 进入 <code>pkg/httpapi/httpapi.go</code> 的 <code>ServeHTTP</code>，按路径拆出 <code>id</code> 和 action（<code>file</code>），分给 <code>putFile</code>。请求体用 <code>http.MaxBytesReader</code> 限制 64MiB；错误统一写成 <code>{"error","code","current_etag"?}</code>。</p>' + layersVisual(0)
        },
        {
          title: '第 2 站 · core 层：在内存里算出新 root，但还没落盘',
          html: '<p><code>core.Write</code> 先 <code>NormPath</code>、查 <code>readonly_prefixes</code>，再拿该 workspace 的 <code>w.mu.Lock()</code>；锁内 <code>resolvePath</code> 解析路径和 <code>If-Match</code>，<code>buildFileObjects</code> 算内容哈希，<code>mutateParent</code> 用 COW 只复制变更路径上的目录节点，得到一个新的不可变 <code>root</code>。</p>' + layersVisual(1)
        },
        {
          title: '第 3 站 · storage 层：把所有对象和一个 CAS 包进同一个事务',
          html: '<p><code>commitLocked</code> 调 <code>store.WithTx(w.id, ...)</code>：先拿全局 <code>writeMu</code>，<code>BEGIN</code>，依次 <code>PutObject</code> 新 blob/分块、<code>putTreeObjects</code> 写 tree 对象、commit 对象、<code>__workspace__</code> meta，最后 <code>CASBranch("main", oldHead, newHead)</code>，成功后 <code>COMMIT</code>。</p>' + layersVisual(2)
        },
        {
          title: '第 4 站 · SQLite：两张表 + WAL + FULL 落盘',
          html: '<p><code>objects</code> 表以 <code>(ns, hash)</code> 为主键，<code>branches</code> 表以 <code>(ns, name)</code> 为主键。WAL 让读写不互相阻塞，<code>synchronous=FULL</code> 让每次提交在返回前把日志刷到持久存储；所以事务一旦 COMMIT 返回，kill -9 后重启还能重建出同一棵树。</p>' + layersVisual(3)
        },
        {
          title: '投影面 · FUSE：给沙箱 / POSIX 程序用的兼容出口',
          html: '<p>Linux 上 <code>fsfuse.Mount</code> 把 <code>core.Manager</code> 挂成全局 FUSE；每个 workspace 是挂载点下的一级动态目录 <code>/run/agentfs/&lt;ws_id&gt;</code>。这个目录的主要消费者是 <b>sandboxd 启动的 virtiofsd</b>（它把这个 FUSE 目录导出成 microVM 里的 <code>/workspace</code>），其次是宿主机上的调试程序。FUSE 的 Lookup/Read/Write 直接调用同一套 core 方法，所以 HTTP 写完后沙箱 guest 立即可见，反之亦然。</p>' + layersVisual(4)
        }
      ]
    });

    T.stepper(s1, {
      title: '现状边界：本机实测 / 联调报告已验证 / 未实现 / 未验证',
      note: '诚实标注比「看起来全能」重要；把「沙箱联调已跑通」和「生产级指标全达标」分清',
      steps: [
        {
          label: '本机实测',
          title: '本次真实运行（Windows 10 · Go 1.27.5）',
          html:
            '<p>在 agentfs 仓库根目录执行 <code>go test -count=1 ./...</code>，真实输出：</p>' +
            '<div class="term">?   \tagentfs/cmd/agentfsd\t[no test files]\n<span class="ok">ok  \tagentfs/pkg/core\t3.960s</span>\n<span class="ok">ok  \tagentfs/pkg/fsfuse\t1.196s</span>\n<span class="ok">ok  \tagentfs/pkg/httpapi\t2.842s</span>\n<span class="ok">ok  \tagentfs/pkg/storage\t1.367s</span></div>' +
            '<p>覆盖：存储层 PRAGMA/回滚/并发 CAS、COW 树与文件语义、HTTP 13 组端点、崩溃子进程 kill、以及非 Linux 的 FUSE stub。注意：Windows 上的 FUSE 是占位 stub，<b>不代表挂载能力在本机验证过</b>。</p>'
        },
        {
          label: '真实 FUSE 测试',
          title: '真实 FUSE 测试：WSL2 历史验证 + 裸机 KVM 联调报告验证',
          html:
            '<p><b>WSL2（历史记录，本次未重跑）：</b>OVERNIGHT_REPORT 4.1 记录 WSL2 Ubuntu 24.04 中 <code>TestFuseIntegration</code> 7 个子测试 PASS（动态目录、写后 HTTP 立即可见、chmod +x 执行、追加、EROFS、软链接包含、rename/chmod 等）。</p>' +
            '<p><b>裸机 KVM 宿主机（联调报告已验证）：</b><code>../agent_sandbox/AGENTFS_INTEGRATION.md</code> §5.2.A 记录了在裸机 Linux 6.8 服务器上跑 <code>TestFuseIntegration</code>，<b>8 个子测试全 PASS</b>（0.126s）。注意一个环境细节：服务器非登录 shell 默认 <code>umask 0002</code>，不显式设 <code>umask 022</code> 时，两个硬编码断言 <code>0644</code>/<code>0755</code> 的用例会因得到 <code>0664</code>/<code>0775</code> 而失败（数据与只读语义本身正常）——这是测试对调用方 umask 的假设。</p>'
        },
        {
          label: '沙箱已联调',
          title: '沙箱接入现状（2026-12-30 更新）：已在裸机 KVM 跑通，不再是「未接入」',
          html:
            '<p>早期任务背景里写过「还没接进 sandboxd」——<b>这已经过时了</b>。<code>../agent_sandbox</code> 当前在分支 <code>feat/agentfs-m4-integration</code>（提交 <code>f3e1dc9</code>），根目录 <code>AGENTFS_INTEGRATION.md</code> 记录了真实联调结果。本教程已通读该报告并核对了源码参数；因本机 Windows 无 <code>/dev/kvm</code>，未在本机重跑 KVM。</p>' +
            '<p><b>怎么接的（控制面/挂载面各走各的）：</b></p>' +
            '<ul>' +
            '<li><code>sandboxd</code> 新增 <code>-fs-url</code> 和 <code>-mount-root</code> 参数（<code>../agent_sandbox/cmd/sandboxd/main.go:54-55</code>）；传了 <code>-fs-url</code> 就不扫描本地工作区目录，改用 <code>workspace.NewFSStore</code>（底层走 <code>internal/fsclient</code> 调 AgentFS HTTP API），并 <code>mgr.SetMountRoot(opts.MountRoot)</code>（<code>../agent_sandbox/internal/app/app.go:69-74,104-108</code>）。</li>' +
            '<li><code>internal/fsclient</code> 适配层<b>零代码改动</b>就对接上了 AgentFS M4：路由、字段、无引号 ETag、不存在 state 返回 <code>200 {}</code> 无 ETag、409 <code>state_conflict</code> 顶层 <code>current_etag</code> 全部天然对齐。</li>' +
            '<li>挂载面：virtiofsd 仍由 sandboxd 照旧拉起，<code>--shared-dir=&lt;mount-root&gt;/&lt;wsID&gt;</code>、<code>--cache=never</code>（<code>../agent_sandbox/internal/runtime/cloudhypervisor.go:535-538</code>）；热视图缓存 key 改为 <code>(spec, workspaceID)</code>（<code>../agent_sandbox/internal/pool/pool.go:23,189</code>）；建工作区时固定传 <code>readonly_prefixes:["/.agent"]</code>（<code>../agent_sandbox/internal/workspace/workspace.go:182</code>）。</li>' +
            '</ul>' +
            '<table class="simple-table"><tr><th>联调验收项（真实 agentfsd + KVM microVM）</th><th>结果</th></tr>' +
            '<tr><td>真实 <code>sandboxd</code> 二进制 E2E（开 <code>cpu.small=3,cpu.large=1</code> 预热池 + 热视图）</td><td><b>20/20 PASS</b></td></tr>' +
            '<tr><td>FS 模式下 7 个 <code>TestRealVM*</code>（含新增 <code>TestRealVMFSAgentStateReadonly</code>）与 <code>TestDeterministicAgentRealVM</code></td><td><b>全部 PASS</b>（compute 包 14.011s）</td></tr>' +
            '<tr><td>跨四层只读强制（guest 经 virtiofs→virtiofsd→FUSE→core）</td><td>guest <code>echo</code> 覆盖、<code>touch</code> 新建 <code>.agent</code> 文件全部 <b>EROFS</b>；失败后 ETag 不变；API 通用 <code>/file</code> 写 <code>.agent</code> 返回 <b>403 readonly_prefix</b></td></tr>' +
            '<tr><td>跨面实时双向可见</td><td>API <code>PATCH /state</code> 后，<b>同一台已挂载 VM 内</b>立即 <code>cat</code> 到新值；guest 写 <code>normal.txt</code>、<code>chmod +x</code> 执行脚本、<code>>></code> 追加，API 均立即读到</td></tr>' +
            '<tr><td>生命周期与清理</td><td>删除工作区走 sandboxd 时若有挂载返回 <b>409 workspace_in_use</b>（<code>internal/httpapi/httpapi.go:175</code>），正常删除触发 <code>EvictHotWorkspace</code> 并清理 FUSE 目录、池子补齐无槽位泄漏；agentfsd 优雅停机重启后文件+state 完整恢复</td></tr></table>' +
            '<p style="margin-top:8px"><b>联调报告里的单次耗时样本（仅供体感，非均值/p99）：</b>FS 模式通用预热池命中 <code>attach_ms=59.33ms</code>；热视图命中 <code>attach_ms=0.47ms</code> / <code>0.6ms</code>；本地模式冷启动对照 <code>attach_ms=1194.6ms</code>。报告 §7.3 明确声明<b>未跑 <code>cmd/bench</code> 做统计级基准</b>，所以 FR-7.3 的「热挂载 ≤50ms 量级、首输出不显著慢于 ~35–40ms 基线」还不能据此宣称已验收。</p>'
        },
        {
          label: '明确未实现',
          title: '明确未实现（对照 README 与 FILESYSTEM_REQUIREMENTS.md 逐条核实）',
          html:
            '<ul>' +
            '<li><b>GC（FR-5.4）：</b>删除 workspace 只删 branch 行与 meta 对象，旧 blob/tree/commit 永久保留（这正是 clone 在源删除后仍可读的原因）。</li>' +
            '<li><b>跨 namespace 事务：</b>每个事务只属于一个 workspace ns；clone 用 <code>ObjectNS</code> 回退共享源对象。</li>' +
            '<li><b>HTTP Snapshot / Restore（FR-5.1/5.2）：</b>只有 clone，没有拍快照与按快照恢复端点。</li>' +
            '<li><b>条件写未铺满全树（FR-4.4）：</b>已核实 <code>httpapi.go</code>：只有 <code>PUT /file</code>（L274-277）和 <code>/state</code>（L389-390）读取 <code>If-Match</code>/<code>If-None-Match</code>；<code>DELETE</code>（L316-329）与 <code>move</code>（L331-345）只收 JSON body，<b>不接条件头</b>。</li>' +
            '<li><b>HTTP Range / Append（FR-3）：</b><code>GET /read</code>（L236-249）整文件返回，忽略 <code>Range</code> 头；HTTP 层没有 Append 端点（<code>core.Append</code> 有实现，供 FUSE/内部调用）。</li>' +
            '<li><b>FR-4.8 锁粒度：</b>存储层全局 <code>writeMu</code> + 单连接串行写，工作区内还有 <code>w.mu</code> 互斥，未达到路径/文件级并行写。</li>' +
            '<li><b>hardlink、xattr、文件锁、uid/gid 映射：</b>v0 契约外，FUSE 固定 uid/gid 0 且禁用 xattr。</li>' +
            '<li><b>FUSE 写缓存/读缓存：</b>故意关闭（<code>FOPEN_DIRECT_IO</code> + 零超时），换取跨面立即可见。</li>' +
            '</ul>'
        },
        {
          label: '联调未覆盖边界',
          title: '联调报告 §7 如实声明的未验证边界（别把「跑通联调」当成「生产完备」）',
          html:
            '<ul>' +
            '<li><b>真实 LLM Agent 未跑：</b>跑的是确定性脚本 Agent（<code>TestDeterministicAgentRealVM</code>），不是接真实大模型的 Agent CLI。</li>' +
            '<li><b>同文件多 VM 并发写未压测：</b>多写者测试并发写的是不同文件；多个 VM 同时改同一个文件时，FUSE 是「每句柄内存缓冲 + Flush/Release 整体提交」，冲突粒度未压测。</li>' +
            '<li><b>mmap 执行编译型 ELF 未测：</b>确定性 Agent 跑的是 <code>#!/bin/sh</code> 脚本（解释器读文件），未验证在 <code>FOPEN_DIRECT_IO</code> + virtiofsd <code>--cache=never</code> 下直接 mmap 执行二进制。</li>' +
            '<li><b>绕过 sandboxd 直改 agentfs 的风险：</b>若外部客户端直接对 agentfs 删除并同名重建 Workspace，已缓存热视图是否异常未测；绕过 sandboxd 直删挂载中的 Workspace 也不会触发 sandboxd 的 <code>workspace_in_use</code> 保护。</li>' +
            '<li><b>agentfsd 被杀时已挂载 guest 的行为：</b>未验证自动恢复；FUSE 通道随旧进程断开，guest 挂载点大概率 I/O 错误，sandboxd 无自动重挂逻辑。</li>' +
            '<li><b>性能基准、多写者多 daemon、鉴权与配额：</b>无统计级冷热延迟/首输出基准；未测多个 sandboxd 同时压同一个 agentfsd；HTTP API 无鉴权（联调只绑 127.0.0.1）；无 GC、未测接近 64MiB/256MiB 上限的大文件。</li>' +
            '</ul>'
        },
        {
          label: '完全未验证',
          title: '完全未验证项（标「未验证」，提供后续实验路径）',
          html:
            '<ul>' +
            '<li>FR-7.3 统计级性能指标：冷/热挂载拆分耗时（<code>virtiofsd_ms</code> / <code>hotplug_ms</code> / <code>mount_ms</code>）均值与 p99、exec 首输出对比基线、小文件高并发吞吐。</li>' +
            '<li>多个 <code>agentfsd</code> 同时打开同一个 SQLite 文件（内存活树缓存不跨进程同步，架构上当前只允许单 daemon）。</li>' +
            '<li>PostgreSQL / S3 等替代存储后端的实现与性能。</li>' +
            '<li>跨机挂载（FR-7.5，Compute 与存储不在同一宿主机）。</li>' +
            '</ul><p>第 7、8 章会给出可执行 benchmark 与 KVM 复跑脚本（结果 JSON 可导回网页），绝不拿估算冒充实测。</p>'
        }
      ]
    });

    /* ---------------- ② 真实代码导览 ---------------- */
    var s2 = T.section(root, '②', '真实代码导览：先认门牌号',
      '每条都给出真实文件路径、函数和行号（已用 Read/sed 核对）。先看入口与骨架，细节留到后续章节。');

    T.codeCard(s2, {
      path: 'cmd/agentfsd/main.go', lines: 'L30-51', title: '进程启动：存储 → Manager → 可选 FUSE → HTTP',
      code: `\tst, err := storage.Open(*dbPath)
\tif err != nil {
\t\tlog.Fatalf("agentfsd: open storage %s: %v", *dbPath, err)
\t}
\tmgr, err := core.NewManager(st)
\tif err != nil {
\t\t_ = st.Close()
\t\tlog.Fatalf("agentfsd: load workspaces: %v", err)
\t}

\tvar fuseSrv *fsfuse.Server
\tif *fuseRoot != "" {
\t\tsrv, err := fsfuse.Mount(mgr, *fuseRoot, *fuseDebug)
\t\tif err != nil {
\t\t\tlog.Printf("agentfsd: FUSE disabled (%v)", err)
\t\t} else {
\t\t\tfuseSrv = srv
\t\t\tlog.Printf("agentfsd: FUSE mounted at %s", *fuseRoot)
\t\t}
\t} else {
\t\tlog.Printf("agentfsd: FUSE disabled by --fuse-root=\\"\\"")
\t}`,
      note: 'FUSE 挂载失败只打 warning 不退出，所以无 /dev/fuse 的环境（包括 Windows、无权限 Linux）仍能只跑 HTTP。'
    });

    T.codeCard(s2, {
      path: 'pkg/storage/storage.go', lines: 'L42-62', title: 'storage.Open：单连接 + PRAGMA + 建表',
      code: `func Open(path string) (*Store, error) {
\tif path == "" {
\t\treturn nil, errors.New("storage: empty database path")
\t}
\tdb, err := sql.Open("sqlite", path)
\tif err != nil {
\t\treturn nil, fmt.Errorf("storage: open %s: %w", path, err)
\t}
\t// A single connection keeps PRAGMAs (WAL/FULL) on the one connection that
\t// serves every query and removes SQLITE_BUSY retries between readers and
\t// writers. Write transactions are additionally serialised by writeMu.
\tdb.SetMaxOpenConns(1)
\tdb.SetMaxIdleConns(1)

\ts := &Store{db: db, path: path}
\tif err := s.init(); err != nil {
\t\t_ = db.Close()
\t\treturn nil, err
\t}
\treturn s, nil
}`,
      note: '第 1 章会拆开讲：为什么是 <b>1 条连接</b>、为什么还要 <code>writeMu</code>、以及它对并发吞吐的影响。'
    });

    T.codeCard(s2, {
      path: 'pkg/httpapi/httpapi.go', lines: 'L81-104', title: '手写路由：/v1/workspaces 前缀分发',
      code: `\tconst prefix = "/v1/workspaces"
\tif p != prefix && !strings.HasPrefix(p, prefix+"/") {
\t\twriteNotFound(w, "unknown endpoint")
\t\treturn
\t}
\trest := strings.TrimPrefix(strings.TrimPrefix(p, prefix), "/")
\tif rest == "" {
\t\tswitch r.Method {
\t\tcase http.MethodPost:
\t\t\ts.createWorkspace(w, r)
\t\tcase http.MethodGet:
\t\t\ts.listWorkspaces(w, r)
\t\tdefault:
\t\t\twriteMethodNotAllowed(w)
\t\t}
\t\treturn
\t}
\tparts := strings.Split(rest, "/")
\tid := parts[0]
\tif id == "" {
\t\twriteNotFound(w, "unknown endpoint")
\t\treturn
\t}
\tif len(parts) == 1 {`,
      note: '后面的 <code>len(parts)==1</code> 分支处理单个 workspace 的 GET/DELETE；再往后 <code>switch action</code> 分发 clone/read/file/list/tree/delete/move/state（L128-175）。没有第三方路由框架。'
    });

    T.codeCard(s2, {
      path: 'pkg/core/workspace.go', lines: 'L311-334', title: 'CloneWorkspace 的开头：只在源锁内抓一个 root 指针',
      code: `func (m *Manager) CloneWorkspace(srcID, newID string) (WorkspaceInfo, error) {
\tif !ValidWorkspaceID(srcID) {
\t\treturn WorkspaceInfo{}, errf(400, "invalid_workspace_id", "invalid workspace id: %s", srcID)
\t}
\tif !ValidWorkspaceID(newID) {
\t\treturn WorkspaceInfo{}, errf(400, "invalid_workspace_id", "invalid workspace id: %s", newID)
\t}
\tm.mu.Lock()
\tdefer m.mu.Unlock()
\tsrc, ok := m.ws[srcID]
\tif !ok {
\t\treturn WorkspaceInfo{}, errf(404, "workspace_not_found", "workspace not found: %s", srcID)
\t}
\tif _, ok := m.ws[newID]; ok {
\t\treturn WorkspaceInfo{}, errf(409, "workspace_exists", "workspace already exists: %s", newID)
\t}

\tsrc.mu.RLock()
\troot := src.root
\thead := src.head
\tobjectNS := src.objectNS
\treadonly := append([]string(nil), src.readonly...)
\trootHash := root.Hash()
\tsrc.mu.RUnlock()`,
      note: '克隆不复制任何 blob：只把源的 <code>root</code> 指针、<code>head</code>、<code>objectNS</code> 抓下来，后面写 1 个 commit + 1 个 meta + 1 行 branch。第 1 章会讲 ObjectNS 回退。'
    });

    T.codeCard(s2, {
      path: 'pkg/fsfuse/fuse_linux.go', lines: 'L42-62', title: 'Mount：全局挂载 + 零缓存超时',
      code: `\tif err := os.MkdirAll(mountpoint, 0o755); err != nil {
\t\treturn nil, fmt.Errorf("fsfuse: mkdir mountpoint: %w", err)
\t}
\tzero := time.Duration(0)
\ta := &agentFS{mgr: mgr, mountedAt: time.Now().Unix()}
\troot := &agentNode{a: a}
\topts := &fs.Options{
\t\tMountOptions: fuse.MountOptions{
\t\t\tAllowOther:    true,
\t\t\tFsName:        "agentfs",
\t\t\tName:          "agentfs",
\t\t\tDebug:         debug,
\t\t\tDisableXAttrs: true,
\t\t},
\t\tEntryTimeout:    &zero,
\t\tAttrTimeout:     &zero,
\t\tNegativeTimeout: &zero,
\t}
\tsrv, err := fs.Mount(mountpoint, root, opts)
\tif err != nil {
\t\treturn nil, fmt.Errorf("fsfuse: mount %s: %w", mountpoint, err)`,
      note: '零超时意味着内核几乎不缓存属性/目录项，HTTP 改完 FUSE 立刻能看见；代价是每次路径解析都可能回用户态（第 6、7 章展开）。'
    });

    T.codeCard(s2, {
      path: 'pkg/core/crash_test.go', lines: 'L112-132', title: '崩溃测试怎么「真杀」：把自己作为子进程启动',
      code: `func startCrashHelper(t *testing.T, mode, dbPath string) *crashHelper {
\tt.Helper()
\tcmd := exec.Command(os.Args[0], "-test.run=^TestCrashHelperProcess$")
\tcmd.Env = append(os.Environ(),
\t\t"AGENTFS_CRASH_HELPER=1",
\t\t"AGENTFS_CRASH_DB="+dbPath,
\t\t"AGENTFS_CRASH_MODE="+mode,
\t)
\tstdout, err := cmd.StdoutPipe()
\tif err != nil {
\t\tt.Fatalf("stdout pipe: %v", err)
\t}
\tvar stderr bytes.Buffer
\tcmd.Stderr = &stderr
\tif err := cmd.Start(); err != nil {
\t\tt.Fatalf("start helper: %v", err)
\t}
\tsc := bufio.NewScanner(stdout)
\tsc.Buffer(make([]byte, 64*1024), 1024*1024)
\treturn &crashHelper{cmd: cmd, scanner: sc, stderr: &stderr}
}`,
      note: '父进程通过 stdout 读子进程的 ACK 行；<code>crashHelper.kill</code>（L137-148）调用 <code>h.cmd.Process.Kill()</code>（L140，Windows 是 TerminateProcess，Unix 是 SIGKILL，进程无法捕获或清理），然后 <code>openFreshManager</code> 重新打开同一个 DB 验证。'
    });

    T.subsection(s2, '只读参考：ovnfs 是怎么存和挂的', '来自 <code>../ovnfs</code> 的真实代码（只读，未修改、未运行）。');
    T.codeCard(s2, {
      path: '../ovnfs/store/store.go', lines: 'L1-17', title: 'ovnfs 存储：git 格式对象 + pack 文件 + loose 对象',
      code: `// Package store keeps git-format objects (blobs and trees) content-addressed
// under one directory, without git's "<type> <len>\\x00" header. Objects up to
// cloneFile bytes are appended, zstd-compressed where that shrinks them, to
// pack files indexed by sorted, memory-mapped index files (see index.go). Larger blobs stay loose when reflinked, or
// use content-defined packed chunks when copying; loose blobs contain exactly
// the file's bytes and can be cloned into a checkout. Ids are Git SHA-1 ids,
// so a snapshot tree built
// here is byte-identical to the one git would write.
//
// On-disk layout:
//
//\t<dir>/packs/<n>.pack            appended object frames (see pack.go)
//\t<dir>/packs/<n>.idx             index of a sealed (full) pack
//\t<dir>/packs/<g>.midx            index merged from the indexes of many sealed packs
//\t<dir>/objects/<2 hex>/<38 hex>  loose object body, read-only (0444)
//\t<dir>/tmp/<unique>              private staging files, renamed into objects
//\t<dir>/epoch                     token Sweep replaces before it removes objects`,
      note: '注意与 AgentFS 的区别：ovnfs 的对象 ID 是 git SHA-1，落盘是 pack/loose 文件；AgentFS 是 SHA-256 存在 SQLite 的 objects 表里。'
    });
    T.codeCard(s2, {
      path: '../ovnfs/store/pack.go', lines: 'L26-47', title: 'ovnfs 的 pack 帧格式（44 字节头）',
      code: `// Pack frame layout, integers little-endian:
//
//\t0  CRC-32C (Castagnoli) of bytes 4 to the end of the frame
//\t4  object id, 20 raw bytes
//\t24 flags (compression, typed delta, chunk, or manifest; see constants below)
//\t25 3 zero bytes
//\t28 content length, uint32
//\t32 payload length, uint32
//\t36 freshness when appended, int64 Unix nanoseconds
//\t44 payload: the content, zstd-compressed when frameZstd is set; with
//\t   frameDelta, the raw id of the base object followed by the content
//\t   compressed with the base's content as zstd raw dictionary
//\t   (frameTree selects Git tree rather than blob hash verification).
//\t   frameChunk selects the private chunk hash domain; frameManifest stores
//\t   a uint64 total followed by (20-byte id, uint64 length) references.
//\t   frameInternal selects private manifest nodes rather than blob roots.
//\t   A manifest's header content length is zero; its uint64 total supports
//\t   files larger than the pack header's uint32 length.
const (
\tframeHeader = 44
\t// frameZstd marks a payload compressed as one zstd frame.
\tframeZstd = 1 << 0`,
      note: 'ovnfs 已经做到 zstd 压缩、delta 压缩、内容定义分块（frameChunk）和 manifest 树。这是第 4 章讲 CDC 时的现实参照，但它服务的是 git 工作流，不是 HTTP 契约。'
    });
    T.codeCard(s2, {
      path: '../ovnfs/fuse/fuse.go', lines: 'L1-11', title: 'ovnfs 挂载：一个挂载点列出所有 checkout，TTL=1s',
      code: `// Package fuse serves the export root over the Linux kernel's FUSE protocol:
// the root lists checkouts read-only and each checkout below it is fully writable.
package fuse

import "time"

// TTL bounds how long the kernel caches entries and attributes; it is short
// because a checkout's overlay changes underneath on snapshot, fork, and removal.
const TTL = time.Second

// Options tunes one FUSE mount.`,
      note: '结构上和 AgentFS 很像（全局挂载、一级目录是 workspace/checkout），但 ovnfs 允许内核缓存 1 秒，而 AgentFS 选 0 秒换跨面立即可见。'
    });

    T.codeCard(s2, {
      path: '../agent_sandbox/internal/app/app.go', lines: 'L69-74, L104-108（两段拼接，略去中间无关行）', title: '沙箱怎么切到外部 FS：一个 -fs-url 参数，换掉 Store 与挂载根',
      code: `\tif opts.FSBaseURL != "" {
\t\t// External FS mode: no local data directory is scanned or created.
\t\tstore = workspace.NewFSStore(opts.FSBaseURL, opts.MountRoot)
\t} else {
\t\tstore, err = workspace.NewStore(dataDir)
\t\t...
\t}
    // ...中间略...
\tif opts.FSBaseURL != "" {
\t\t// FS mode: virtiofsd shares <MountRoot>/<ws.ID> instead of the local
\t\t// workspace directory. Local mode keeps mountSource == ws.Path.
\t\tmgr.SetMountRoot(opts.MountRoot)
\t}`,
      note: '看这段就明白存算分离在沙箱侧怎么落地：<b>sandboxd 的控制面不再读写本地目录</b>（NewFSStore 走 fsclient HTTP），<b>挂载面只把 virtiofsd 的共享目录根指到 FUSE</b>。中间内部细节被 <code>internal/fsclient</code> 和路径解析器挡住了，所以接入时 fsclient 零改动。'
    });

    T.codeCard(s2, {
      path: '../agent_sandbox/internal/httpapi/httpapi.go', lines: 'L173-178', title: '删除工作区时的两层职责：谁负责拦 workspace_in_use？（真实源码）',
      code: `\tif s.app.Manager != nil {
\t\tif s.app.Manager.HasAttachedWorkspace(id) {
\t\t\treturn apierr.Newf(409, "workspace_in_use", "workspace %s still has attached computes; detach them first", id)
\t\t}
\t\ts.app.Manager.EvictHotWorkspace(id)
\t}`,
      note: '<b>上方是逐字真实源码：</b>「有计算挂载时拒绝删除」是 <b>sandboxd 编排层</b>的职责，不在 agentfs core 里。agentfs 只管自己状态的原子删除。理解这一点，就理解了存算分离下「跨服务不变量由控制面维护，存储服务管自身一致性」的分工；同时也解释了为什么绕过 sandboxd 直调 agentfs DELETE 有风险。'
    });

    /* ---------------- ③ 对比实验室 ---------------- */
    var s3 = T.section(root, '③', '对比实验室：为什么新写 AgentFS，而不是直接改 ovnfs',
      '五栏固定：怎么工作 / 不变量 / 代价与风险 / 真实数据 / 何时选它。ovnfs 一列只基于只读代码，未运行其测试或基准。');

    T.compare(s3, {
      title: 'AgentFS vs ovnfs：定位不同，不是谁替代谁',
      intro: 'ovnfs 是把已有文件夹/git 仓库开成隔离 checkout、改完 diff/apply/land 的工具；AgentFS 是存算分离架构里独立持久的 Agent 状态文件系统（HTTP API 一等直连 + 版本/CAS + 只读前缀 + O(1) clone，FUSE 作为投影出口供 virtiofsd 挂进 microVM）。抽象起点不同，不是谁替代谁。',
      options: [
        {
          name: 'AgentFS（当前项目）', current: true, tag: 'Go · SQLite + FUSE',
          cells: [
            '定位：独立持久的 Agent 状态本体。Go 单进程 <code>agentfsd</code>，不依附任何 git 仓库或源目录；<code>objects(ns,hash,kind,data)</code> + <code>branches(ns,name,head)</code> 存 SQLite（WAL + FULL）；每 workspace 一棵内存 COW 活树；<b>HTTP API v0 是一等直连入口</b>（13 组端点），Linux 全局 FUSE（<code>/run/agentfs/&lt;ws_id&gt;</code>）作为投影出口供 virtiofsd 导出进 microVM。',
            '每个写 = 一个 SQLite 事务（blob/tree/commit/meta + CASBranch）；ns 隔离每个 workspace；clone 为 O(1) 共享不可变对象（ObjectNS 回退）；路径 ETag 与 <code>.agent/state.json</code> ETag CAS；<code>readonly_prefixes</code> 在 core 与 FUSE 双处拦截。',
            '全局 <code>writeMu</code> + 单连接让写串行；<code>putTreeObjects</code> 每次递归写整棵树（写放大）；无 GC（空间只增不减）；无 Snapshot/Restore API；FUSE 零缓存每次 IO 走全链路；真实 FUSE 只在 WSL2 验证过。',
            '<span class="data-good">本次实测（Windows 10 · Go 1.27.5）</span>：<code>go test -count=1 ./...</code> 全绿 — core 3.960s / fsfuse 1.196s / httpapi 2.842s / storage 1.367s。<br>WSL2 FUSE 集成测试为报告历史记录，本次未复跑。<br>裸机 KVM 性能：<span class="data-todo">未验证</span>。',
            '<b>选它：</b>你要的是「存算分离的 Agent 状态层」：不开沙箱就能像访问上下文一样通过 HTTP 读写状态与文件，需要算力时再经 virtiofs 挂载进临时 microVM，并要求 O(1) clone、跨面 CAS、控制面独占 <code>.agent</code>。<br><b>何时改选 ovnfs：</b>你的真实需求本来就是「围绕一个已有 git 仓库/代码目录开隔离 checkout，改完 diff/apply/land 合回去」，或者要 NFS/SMB 跨平台挂载已有 checkout。'
          ]
        },
        {
          name: 'ovnfs（只读参考）', tag: 'Go · git 对象 + pack',
          cells: [
            'git 格式对象（blob/tree，SHA-1）存 pack 文件（zstd 压缩、delta、chunk/manifest 帧）与 loose 对象（<code>store/store.go:1-17</code>）；checkout 用 COW overlay 层覆盖在源文件夹上（<code>overlay/</code>）；一个 daemon 用一个挂载暴露所有 checkout（Linux FUSE，macOS NFS，Windows SMB/WinFsp，README L12-14），支持 snapshot/fork/attach、diff/apply/land、grep/glob。',
            'git 对象不可变、按内容寻址，与 git 字节级一致；源文件夹在 apply 之前不被写；checkout 有私有 git 目录；内核缓存 TTL=1s（<code>fuse/fuse.go:9</code>），因为 overlay 会在 snapshot/fork/remove 时变化。',
            '面向「给已有文件夹/git 仓库开临时 checkout 再合回」，而不是「不依附源目录、长期独立存在的 Agent 状态服务」：没有 HTTP API v0、路径 ETag、<code>.agent/state.json</code> 控制面 CAS、<code>readonly_prefixes</code> 契约；模型更重（pack/delta/overlay/git 语义）；跨平台挂载依赖 NFS/SMB/WinFsp。',
            '<span class="data-todo">未验证</span>：本次只读代码，未运行 <code>../ovnfs</code> 的测试或 benchmark（遵守只读铁律）。若要对比，可在其目录外复制一份后运行 <code>go test ./...</code> 与 <code>ovnfs bench</code>。',
            '<b>选它：</b>你关心的是代码仓库级工作流（checkout → agent 改 → diff/apply/land），或跨机器 attach 同一个 checkout，或已有 git 仓库不想复制。<br><b>不选它：</b>你需要的是存算分离的 FS 服务契约（HTTP API + 版本/CAS + 只读状态 + virtiofsd 导出），以及完全掌控每个存储细节的教学项目。'
          ]
        }
      ]
    });

    var s3b = T.subsection(s3, '一张边界清单', '把「已验证」「历史记录」「未实现」「未验证」分开看，避免把没跑过的当成能力。');
    s3b.innerHTML +=
      '<table class="simple-table"><tr><th>类别</th><th>内容</th><th>证据 / 位置</th></tr>' +
      '<tr><td>' + T.badge('本次本机实测', 'green') + '</td><td>storage/core/httpapi 全部测试、FUSE stub、crash_test 真杀子进程、rollback 与并发 CAS</td><td>本机 Windows <code>go test -count=1 ./...</code> 输出；<code>pkg/storage/storage_test.go</code>、<code>pkg/core/crash_test.go</code></td></tr>' +
      '<tr><td>' + T.badge('联调报告已验证 · 已核源码未复跑', 'blue') + '</td><td>裸机 KVM 上真实 agentfsd + virtiofsd + microVM：sandboxd E2E 20/20、FS 模式 7 个 TestRealVM* 全 PASS、.agent 跨四层 EROFS、API↔挂载实时互见；裸机 TestFuseIntegration 8/8（需 umask 022）</td><td><code>../agent_sandbox/AGENTFS_INTEGRATION.md</code>（分支 <code>feat/agentfs-m4-integration</code>，提交 <code>f3e1dc9</code>）；对应源码行号已核对。本机 Windows 无 /dev/kvm，未在本机重跑</td></tr>' +
      '<tr><td>' + T.badge('历史记录 · 未复跑', 'gray') + '</td><td>WSL2 上 OVERNIGHT_REPORT 4.1/4.2 记录的 FUSE 集成与 E2E</td><td><code>OVERNIGHT_REPORT.md</code> 4.1/4.2（本教程本次会话未进 WSL 重跑，后续裸机 KVM 已独立验证过 FUSE 能力）</td></tr>' +
      '<tr><td>' + T.badge('明确未实现', 'amber') + '</td><td>GC、跨 ns 事务、HTTP Snapshot/Restore、DELETE/move 的 If-Match（FR-4.4）、HTTP Range/Append、路径级并行写锁（FR-4.8）、hardlink/xattr/uid 映射、FUSE 缓存</td><td><code>README.md:139-159</code>；已核实 <code>pkg/httpapi/httpapi.go:236-345</code></td></tr>' +
      '<tr><td>' + T.badge('未验证 / 未测', 'red') + '</td><td>FR-7.3 统计级延迟与首输出基准、同文件多 VM 并发写压测、mmap 执行 ELF、绕过 sandboxd 直删/重建热视图影响、agentfsd 被杀时已挂载 guest 自动恢复、多 sandboxd 并发压测、多 daemon 共享 DB、PG/S3 后端、跨机挂载</td><td><code>AGENTFS_INTEGRATION.md</code> §7 第 1–11 条</td></tr>' +
      '</table>';

    /* ---------------- ④ 小测 ---------------- */
    var s4 = T.section(root, '④', '即时反馈小测', '点选即判，解析会告诉你为什么。答错可以重做本章小测。');
    T.quiz(s4, ctx, [
      {
        prompt: '为什么 M0 先做存储层，而不是先写 HTTP API？',
        options: [
          { text: '因为先要有能原子提交、重启可恢复的对象/分支存储，上层的树和 API 才有可靠地基' },
          { text: '因为 HTTP 库在 Go 里不好安装' },
          { text: '因为 SQLite 必须先写测试才能建表' },
          { text: '因为 FUSE 必须早于 API 实现' }
        ],
        answer: 0,
        explain: 'M0 交付的是「对象/分支表 + WithTx 单事务 + CASBranch + 回滚测试」。后面的 COW 树、版本、克隆都建立在「一次提交要么全成要么全无」之上。'
      },
      {
        prompt: '下列哪一项在 M4 之后仍然没有实现？',
        options: [
          { text: 'O(1) 的 COW 克隆' },
          { text: '`.agent/state.json` 的 ETag CAS 与 merge-patch' },
          { text: 'HTTP Snapshot / Restore 端点与对象 GC' },
          { text: 'Linux FUSE 的零缓存超时与 FOPEN_DIRECT_IO' }
        ],
        answer: 2,
        explain: 'README 的「Intentionally not implemented」明确写了：无 GC、无 HTTP Snapshot/Restore、无跨 ns 事务。clone 有，但快照/恢复端点没有。'
      },
      {
        prompt: 'AgentFS 与 ovnfs 的核心定位差异，哪种说法最准确？',
        options: [
          { text: 'AgentFS 用 git pack 存对象，ovnfs 用 SQLite 存对象' },
          { text: 'ovnfs 提供 HTTP API v0 的 ETag/CAS workspace 契约' },
          { text: 'AgentFS 面向「给 Agent 的带版本/CAS/只读前缀的 workspace 存储服务」，ovnfs 面向「给已有文件夹或 git 仓库开 COW checkout 再 diff/apply/land」' },
          { text: '两者都只支持 Windows 平台' }
        ],
        answer: 2,
        explain: '从真实代码看：AgentFS 是 SQLite 对象表 + HTTP API v0 + 全局 FUSE；ovnfs 是 git 格式 pack/loose 对象 + overlay checkout + 跨平台挂载（FUSE/NFS/SMB/WinFsp）。定位不同。'
      },
      {
        prompt: '关于沙箱接入的现状，哪个说法符合仓库与联调报告的事实？',
        options: [
          { text: 'agent_sandbox 仓库完全没提过 agentfs，现在仍是未接入状态' },
          { text: 'sandboxd 已支持 -fs-url / -mount-root 外部 FS 模式，联调报告在裸机 KVM 上 E2E 20/20 通过；但报告 §7 仍列有未跑统计级延迟基准等边界，本机未重跑 KVM' },
          { text: '本机 Windows/WSL2 有 /dev/kvm，microVM 已全部在本机跑过基准' },
          { text: 'agentfsd 进程被杀重启时，已挂载 guest 会自动重挂、业务完全无感' }
        ],
        answer: 1,
        explain: '已核实 ../agent_sandbox（feat/agentfs-m4-integration）：sandboxd 通过 -fs-url/-mount-root 接入 AgentFS，fsclient 零改动，联调报告 E2E 20/20 PASS。但本机无 /dev/kvm 未重跑，且报告 §7 明确未验证统计级延迟基准与 agentfsd 崩溃时已挂载 guest 的自动恢复。'
      },
      {
        prompt: '下面哪项是本次会话在 Windows 上没有真正跑过的？',
        options: [
          { text: '`go test -count=1 ./...` 里的存储层回滚测试' },
          { text: '`go test -count=1 ./...` 里的 crash_test 子进程 kill 测试' },
          { text: '真实 Linux FUSE 挂载集成测试' },
          { text: '非 Linux 的 FUSE stub 测试' }
        ],
        answer: 2,
        explain: '本次 Windows 运行了全部 Go 测试（含 crash_test 与 FUSE stub），但真实 FUSE 挂载只能在 Linux 上跑；WSL2 为历史报告记录，裸机 KVM 的 8/8 结果来自沙箱联调报告。'
      },
      {
        id: 'idea-constitution',
        prompt: '在存算分离理念下，对 AgentFS 与沙箱的关系，哪种理解最准确？',
        options: [
          { text: 'FS 是沙箱工作目录的加强版网盘，沙箱跑起来产生了文件它才有意义' },
          { text: 'FS 是独立持久的 Agent 状态本体；HTTP API 是一等入口供 Agent 像访问上下文一样直连，FUSE/virtiofs 是给沙箱里必须跑命令的程序用的兼容投影' },
          { text: '既然最终都要进沙箱执行命令，所有文件读写都应该走 guest 挂载面，HTTP API 只是调试工具' },
          { text: '目录树本身就是存算分离的全部目标，只要能把目录树挂进 VM 就算完成' }
        ],
        answer: 1,
        explain: '存算分离的核心是「存是存，算是算」：状态长久住在 FS，沙箱只是按需借用、用完即毁的计算工人。因此不开沙箱、像访问上下文一样直连的 HTTP API 是一等入口；FUSE 投影是为了兼容沙箱内未改写的 POSIX 程序。'
      },
      {
        id: 'fr-44-gap',
        prompt: '对照需求文档 FR-4.4（PUT/DELETE/MOVE/PATCH 支持条件写），当前 AgentFS HTTP 层的真实情况是什么？',
        options: [
          { text: '所有写接口都已支持 If-Match，没有差距' },
          { text: '连 PUT /file 都不支持 If-Match' },
          { text: '目前只有 PUT /file 和 PUT/PATCH /state 读取了 If-Match / If-None-Match；DELETE 和 move 还没接条件头' },
          { text: '条件写失败时统一返回 412 Precondition Failed' }
        ],
        answer: 2,
        explain: '已核对 pkg/httpapi/httpapi.go：putFile（L275-276）与 state（L389-390）读了条件头，deleteEntry（L316-329）与 moveEntry（L331-345）只解析 JSON body；且失败返回 409（带 current_etag），不是 412。这是后续要补的契约缺口之一。'
      }
    ]);

    T.footer(root, ctx, {
      nextHref: '#/ch1', nextLabel: '第 1 章 · 持久化存储层',
      note: '下一步：钻进 M0，看 SQLite 表结构、WAL、单事务、CASBranch 和 ns 边界。'
    });
  }

  T.registerChapter({
    id: 'ch0',
    navTitle: '第 0 章 · 全景地图',
    navSub: 'M0–M4 各自加了什么 · 现状边界',
    render: render
  });
})();
