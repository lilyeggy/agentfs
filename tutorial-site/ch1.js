(function () {
  'use strict';
  var T = window.TUTORIAL;

  function flowRow(active) {
    var boxes = [
      ['① HTTP putFile', '路径参数 / If-Match / 64MiB 上限'],
      ['② core.Write', 'w.mu.Lock · resolvePath · buildFileObjects · mutateParent'],
      ['③ commitLocked', 'WithTx(w.id) · writeMu · BEGIN'],
      ['④ SQLite 事务', 'PutObject… · CASBranch · COMMIT']
    ];
    return '<div class="diagram"><div class="dlabel">写请求路径</div><div class="drow">' +
      boxes.map(function (b, i) {
        return '<div class="dcol"><div class="dbox' + (i === active ? ' active' : (i < active ? ' done' : '')) + '"><span class="dbox-title">' + b[0] + '</span><span class="dbox-sub">' + b[1] + '</span></div></div>';
      }).join('<div class="darrow">→</div>') +
      '</div></div>';
  }

  function txOps(getCls, banner) {
    var ops = [
      ['PutObject(pending blobs)', '新文件内容 / 大文件分块 / manifest 对象'],
      ['putTreeObjects(newRoot)', '递归写入整棵树的 tree 对象'],
      ['PutObject(commit)', 'parent / tree / generation'],
      ['PutObject(__workspace__ meta)', 'kind=meta · generation / head / object_ns'],
      ['CASBranch("main", oldHead, newHead)', 'UPDATE … WHERE ns=? AND name=? AND head=?']
    ];
    return '<div class="diagram"><div class="dlabel">同一个 WithTx 事务内（顺序执行）</div>' +
      ops.map(function (o, i) {
        var cls = getCls ? getCls(i) : '';
        return '<div class="dbox mono ' + cls + '" style="margin-bottom:6px"><span class="dbox-title">' + (i + 1) + '. ' + o[0] + '</span><span class="dbox-sub">' + o[1] + '</span></div>';
      }).join('') +
      (banner ? '<div class="dnote">' + banner + '</div>' : '') + '</div>';
  }

  function queueVisual(step) {
    var aCls = step === 0 ? '' : (step === 1 ? 'active' : (step >= 2 ? 'done' : ''));
    var bCls = step === 0 ? 'dim' : (step === 2 ? 'active' : (step >= 3 ? 'done' : 'dim'));
    var rCls = step === 3 ? 'active' : (step === 4 ? 'warn' : 'dim');
    return '<div class="diagram"><div class="dlabel">进程内排队示意（database/sql 连接池大小 = 1）</div><div class="drow">' +
      '<div class="dcol"><div class="dbox ' + aCls + '"><span class="dbox-title">写请求 A</span><span class="dbox-sub">writeMu.Lock → Begin → … → Commit → Unlock</span></div></div>' +
      '<div class="dcol"><div class="dbox ' + bCls + '"><span class="dbox-title">写请求 B</span><span class="dbox-sub">' + (step >= 2 ? '在 writeMu.Lock() 上阻塞排队' : '还没到 / 等待中') + '</span></div></div>' +
      '<div class="dcol"><div class="dbox ' + rCls + '"><span class="dbox-title">读请求 R</span><span class="dbox-sub">' + (step >= 3 ? '同样要拿那唯一一条 SQLite 连接' : '只读 RLock 内存树时很快，但查 blob 仍要连接') + '</span></div></div>' +
      '</div><div class="dnote">' + (step === 4 ? '单连接下「按 ns 分锁」不能自动提速：连接只有一条，所有 SQL 仍然排队。第 7 章会用 benchmark 实测。' : '同一时刻只有一个事务在用连接。') + '</div></div>';
  }

  function nsDiagram(step) {
    var w1;
    if (step === 0) {
      w1 = [
        { n: 'tree0', s: '空根目录 tree', c: 'active' },
        { n: 'commit0', s: 'parent="" · tree=tree0 · gen=1', c: 'active' },
        { n: 'meta0', s: '__workspace__ · object_ns=w1', c: 'active' },
        { n: 'branch main', s: 'head=commit0', c: 'active' }
      ];
    } else {
      w1 = [
        { n: 'blob_a', s: 'kind=blob · a.txt 的内容', c: (step === 3 || step === 6) ? 'active' : (step === 5 ? 'dim' : '') },
        { n: 'tree1', s: 'kind=tree · 根目录（含 a.txt）', c: (step === 3 || step === 6) ? 'active' : (step === 5 ? 'dim' : '') },
        { n: 'commit1', s: 'kind=commit · parent=commit0 · tree=tree1', c: step === 5 ? 'dim' : '' },
        { n: 'meta1', s: 'kind=meta · object_ns=w1', c: step === 5 ? 'danger' : '' },
        { n: 'branch main', s: 'head=commit1', c: step === 5 ? 'danger' : '' }
      ];
    }
    var w2 = [];
    if (step >= 2) {
      w2.push({ n: 'commit2', s: 'parent=commit1 · tree=tree1 · gen=1', c: step === 2 ? 'active' : '' });
      w2.push({ n: 'meta2', s: '__workspace__ · object_ns=w1', c: (step === 2 || step === 3 || step === 6) ? 'active' : '' });
      w2.push({ n: 'branch main', s: 'head=commit2', c: step === 2 ? 'active' : '' });
    }
    if (step >= 4) {
      w2.push({ n: 'blob_b', s: 'kind=blob · b.txt 的内容', c: step === 4 ? 'active' : '' });
      w2.push({ n: 'tree2', s: 'kind=tree · a.txt 指针 + b.txt', c: step === 4 ? 'active' : '' });
      w2.push({ n: 'commit3', s: 'parent=commit2 · tree=tree2 · gen=2', c: step === 4 ? 'active' : '' });
      w2.push({ n: 'meta3', s: '__workspace__ · object_ns=w1 · gen=2', c: step === 4 ? 'active' : '' });
    }
    function col(title, items, emptyText) {
      var body = items.length ? items.map(function (it) {
        return '<div class="dbox mono ' + it.c + '" style="margin-bottom:5px"><span class="dbox-title">' + it.n + '</span><span class="dbox-sub">' + it.s + '</span></div>';
      }).join('') : '<div class="dbox dim"><span class="dbox-sub">' + emptyText + '</span></div>';
      return '<div class="dcol"><div class="dlabel">' + title + '</div>' + body + '</div>';
    }
    var note = '';
    if (step === 3) note = '读 w2/a.txt：SELECT … WHERE ns=\'w2\' AND hash=blob_a → 无行 → 回退 SELECT … WHERE ns=\'w1\' → 命中 blob_a。';
    if (step === 5) note = 'DeleteWorkspace("w1")：删 branches(ns=w1) 与 objects(ns=w1, hash=__workspace__)；其余对象保留（无 GC）。';
    if (step === 6) note = 'w2 的 branch/meta 还在，blob_a 还在 ns=w1 → 回退读取仍成功。';
    if (step === 7) note = '代价：ns=w1 里的 blob/tree/commit 已无 workspace 引用，但永不回收。';
    return '<div class="diagram"><div class="dlabel">SQLite 两张表的逻辑视图（ns = workspace id）</div><div class="drow">' +
      col('ns = w1（源）', w1, '（空）') +
      col('ns = w2（clone）', w2, '（尚未创建）') +
      '</div>' + (note ? '<div class="dnote">' + note + '</div>' : '') + '</div>';
  }

  function render(root, ctx) {
    root.innerHTML =
      '<header class="chapter-header">' +
      '<div class="kicker">第 1 章 · 持久化存储层（M0）</div>' +
      '<h1>一张表、一个事务、一把锁：AgentFS 的地基</h1>' +
      '<p class="lede">「存是存，算是算」落到代码里，第一条就是：<b>FS 必须拥有自己的、脱离沙箱也能长久活下来的持久存储</b>。这一章只盯住 <code>pkg/storage/storage.go</code> 和它对上层暴露的 5 个核心操作：<code>WithTx</code>、<code>GetObject</code>、<code>PutObject</code>、<code>GetBranch</code>、<code>CASBranch</code>。注意：SQLite 只是当前的存储引擎实现，不是 AgentFS 的身份——身份是上面那层「带版本与 CAS 的文件系统语义」。</p>' +
      '<div class="chips">' +
      '<span class="chip">核心文件 <b>pkg/storage/storage.go（362 行）</b></span>' +
      '<span class="chip">本次实测 <b>go test -count=1 -v ./pkg/storage/ → 5/5 PASS · ok 0.323s</b></span>' +
      '<span class="chip">平台 <b>Windows 10 · Go 1.27.5</b></span>' +
      '</div></header>';

    /* ---------------- 能力契约卡 ---------------- */
    T.capability(root, {
      name: '原子、可恢复的持久化存储',
      story: 'Agent 正在写文件时，daemon 可能被 kill -9，也可能两个请求同时想更新同一个分支。重启后用户必须看到「完整的旧版本」或「完整的新版本」，绝不能是半成品；并发更新同一个分支时只能有一个成功。',
      io: '输入：<code>WithTx(ns, fn)</code> 里的一个回调（在回调里写对象、读对象、CAS 分支头）→ 输出：要么回调里的所有修改一起提交（COMMIT），要么什么都不留下（ROLLBACK）。',
      invariants: [
        '对象写入与分支头更新在<b>同一个事务</b>里生效：要么全成，要么全无',
        '<code>CASBranch</code> 只有 <code>RowsAffected()==1</code> 才算成功，否则整个事务回滚',
        '回调返回错误或中途退出时，defer 里的 <code>Rollback</code> 撤销事务内所有写入',
        'COMMIT 返回后即使立刻崩溃，重启也能从 WAL 读回同样的数据'
      ],
      where: '<code>pkg/storage/storage.go</code>：<code>Open</code>（L42-62）、<code>WithTx</code>（L144-172）、<code>PutObject</code>（L192-208）、<code>CASBranch</code>（L228-256）；上层调用方是 <code>pkg/core/workspace.go</code> 的 <code>commitLocked</code>（L420-471）。',
      lab: '<a href="#/lab01">Lab 1</a> 里你写的不可变树操作，在真实系统里就是被这一层包进事务的；后面的 Lab 5 会让你亲手对比「每次提交同步落盘」和「攒批延迟写」。'
    });

    T.ideaBox(root, {
      pillar: '回扣第 1 条理念 · 存是存，算是算：为什么必须先有这层原子持久化',
      why: '沙箱（microVM）是借来的计算工人，随时会被创建、销毁、杀掉，rootfs 用完即弃。Agent 跨天、跨任务积累的状态和中间产物必须有一个<b>不依赖任何 VM 存活</b>的家。这一层的 <code>WithTx</code> 保证：就算写一半 <code>kill -9</code> daemon 或干掉沙箱，重启后读到的也只会是完整的旧状态或完整的新状态。同时把存储收敛成 5 个操作，也是为了以后从 SQLite 换到 PostgreSQL 时，上层的文件系统语义不用重写。',
      without: '如果没有这层独立持久化，状态只活在沙箱本地目录里（copyDir 拷进拷出）：沙箱一销毁状态就丢，想跨天续跑就得整目录打包搬运；并发写一半崩溃会留下半截文件；两个 Agent 抢同一份工作目录时没有任何 CAS 能告诉你「分支头已经被别人推进了」。'
    });

    /* ================= ① 分步交互图 ================= */
    var s1 = T.section(root, '①', '分步交互图：一次写入如何原子落盘',
      '先看图和场景，不急着看代码：真实源码卡片已默认折叠，想核对时再点「▸ 展开真实代码」。所有图都对应真实代码路径，每一步都可以点「上一步 / 下一步 / 重置」反复看。');

    T.stepper(s1, {
      title: '主流程：从 HTTP 写请求到 SQLite COMMIT（8 步）',
      note: '对应 pkg/httpapi/httpapi.go + pkg/core/file.go + pkg/core/workspace.go + pkg/storage/storage.go',
      steps: [
        {
          label: 'HTTP 入口',
          title: '第 1 步 · HTTP 入口：只做格式与大小校验，不碰存储',
          html: '<p><code>PUT /v1/workspaces/w1/file?path=notes/a.txt</code> 进入 <code>httpapi.ServeHTTP</code> → <code>putFile</code>。请求体被 <code>http.MaxBytesReader</code> 限制在 64MiB；<code>If-Match</code> / <code>If-None-Match</code> 头原样传给 core。此时还没有任何锁和数据库操作。</p>' + flowRow(0)
        },
        {
          label: 'core 内存准备',
          title: '第 2 步 · core.Write：锁内算出新树，全部在内存',
          html: '<p><code>w.mu.Lock()</code> 只锁住这一个 workspace；<code>resolvePath</code> 解析软链接并检查 <code>If-Match</code>；<code>buildFileObjects</code> 对内容算 SHA-256（≤4MiB 存一个 blob，超过则按 4MiB 定长分块 + manifest）；<code>mutateParent</code> 用 COW 只复制路径上的目录节点，得到新的不可变 <code>newRoot</code>。此刻 SQLite 还没有任何变化，其他读者仍读旧 root。</p>' + flowRow(1)
        },
        {
          label: 'commitLocked 计算',
          title: '第 3 步 · commitLocked：算出 commit / meta，准备进事务',
          html: '<p><code>newGen = generation + 1</code>；<code>treeHash = newRoot</code> 的域分离哈希（<code>tree\\x00</code> + 规范化 JSON）；commit 对象是 <code>{parent: w.head, tree: treeHash, generation: newGen}</code>；meta 记录 <code>object_ns</code>、<code>generation</code>、<code>tree_hash</code>、<code>head</code>、<code>parent_commit</code>。然后调用 <code>store.WithTx(w.id, ...)</code>。</p>' + flowRow(1)
        },
        {
          label: 'WithTx BEGIN',
          title: '第 4 步 · WithTx 开始：writeMu 排队 + BEGIN',
          html: '<p><code>WithTx</code> 先 <code>writeMu.Lock()</code>（进程内所有写事务串行），再 <code>s.db.Begin()</code>。defer 里挂一个 <code>committed</code> 标志：只要函数没走到 <code>tx.Commit()</code>，退出时必定 <code>tx.Rollback()</code>。</p>' + flowRow(2) + txOps(function (i) { return i === 0 ? 'active' : 'dim'; }, '事务刚打开，还没有写任何对象。')
        },
        {
          label: '事务内写对象',
          title: '第 5 步 · 事务内按顺序写：blob → tree → commit → meta',
          html: '<p>顺序有讲究：先写内容对象，再写指向它们的 tree，再写指向 root tree 的 commit，最后写 meta。注意 <code>putTreeObjects</code> 会递归写入整棵树的 tree 对象（包括没变的子树）——这就是第 7 章要量化的写放大。这些 INSERT 都还在事务里，尚未提交。</p>' + flowRow(2) + txOps(function (i) { return i < 3 ? 'done' : (i === 3 ? 'active' : 'dim'); }, '事务未提交前，崩溃会让这些写入全部消失。')
        },
        {
          label: 'CASBranch',
          title: '第 6 步 · CASBranch：用 WHERE head=oldHead 做最后一道保险',
          html: '<p>SQL 是条件更新：<code>UPDATE branches SET head=? WHERE ns=? AND name=? AND head=?</code>。<code>RowsAffected()==1</code> 才算成功；返回 false 时上层抛 <code>errBranchCAS</code>，整个事务回滚。创建分支（<code>oldHead==""</code>）用 <code>INSERT … ON CONFLICT DO NOTHING</code>，同样靠 <code>RowsAffected()==1</code> 判断唯一赢家。</p>' + flowRow(2) + txOps(function (i) { return i < 4 ? 'done' : 'active'; }, 'CASBranch 成功（rows=1）→ 继续 COMMIT；失败（rows=0）→ 返回错误 → defer Rollback。')
        },
        {
          label: 'COMMIT',
          title: '第 7 步 · COMMIT：WAL + synchronous=FULL 之后才算「已持久」',
          html: '<p><code>tx.Commit()</code> 返回 nil 时，SQLite 已在 <code>synchronous=FULL</code> 下把 WAL 刷到持久存储（代价是每次提交有 fsync 级开销）。在这之前崩溃，事务不生效；在这之后崩溃，重启能从 WAL 恢复。</p>' + flowRow(3) + txOps(function () { return 'done'; }, '<span class="dpill ok">已提交</span> objects 与 branches 两张表现在同时可见。')
        },
        {
          label: '发布内存状态',
          title: '第 8 步 · 发布内存状态并返回；kill -9 后也能重建',
          html: '<p>只有 COMMIT 成功后，才执行 <code>w.root = newRoot; w.head = commitHash; w.generation = newGen</code> 并释放 <code>w.mu</code>，返回 200 与新的 ETag/generation。之后任何时刻 kill -9，重启 <code>NewManager</code> 会读 <code>__workspace__</code> meta 与 <code>branches</code> head，沿 commit → tree 对象重建整棵树；blob 按需懒加载。</p>' + flowRow(1)
        }
      ]
    });

    T.stepper(s1, {
      title: '事务回滚：失败为什么不会留下半成品（5 步）',
      note: '对应 pkg/storage/storage.go:158-163 与 storage_test.go:125-146',
      steps: [
        {
          title: '第 1 步 · BEGIN：事务开始',
          html: '<p><code>s.db.Begin()</code> 开启事务。此时 <code>committed=false</code>，defer 已经挂好回滚逻辑。</p>' + txOps(function () { return 'dim'; }, '还没有任何写入。')
        },
        {
          title: '第 2 步 · 在事务里写 blob / tree / commit',
          html: '<p>这些 <code>INSERT</code> 只对当前事务可见。即使此刻数据库崩溃，SQLite 也不会让未提交事务落盘生效。</p>' + txOps(function (i) { return i < 3 ? 'done' : 'dim'; }, '事务尚未 COMMIT。')
        },
        {
          title: '第 3 步 · 第 5 步出错：CASBranch 返回 false 或业务返回错误',
          html: '<p>回调返回非 nil 错误 → <code>WithTx</code> 直接 return，不会执行 <code>tx.Commit()</code>。例如测试里在写完对象和分支后返回 <code>boom</code>。</p>' + txOps(function (i) { return i < 4 ? 'done' : 'danger'; }, '<span class="dpill bad">返回错误</span> 函数提前退出，committed 仍是 false。')
        },
        {
          title: '第 4 步 · defer 触发 Rollback：整个事务撤销',
          html: '<p>defer 里 <code>if !committed { _ = tx.Rollback() }</code> 执行。事务内写入的对象和分支行全部消失，数据库回到事务前状态——<b>要么全成，要么全无</b>。</p>' + txOps(function () { return 'dim'; }, '<span class="dpill ok">已回滚</span> 查询 <code>objects(ns=w1, hash=b1)</code> 与 <code>branches(ns=w1, name=main)</code> 都返回不存在。')
        },
        {
          title: '第 5 步 · 真实测试验证',
          html: '<p><code>TestTxRollbackLeavesNoPartialState</code> 在事务里写 <code>b1</code> 并建分支 <code>main</code>，然后返回 <code>boom</code>；断言对象与分支都不存在。本次 Windows 实测：</p>' +
            '<div class="term"><span class="cmt">$ go test -count=1 -v ./pkg/storage/</span>\n=== RUN   TestTxRollbackLeavesNoPartialState\n<span class="ok">--- PASS: TestTxRollbackLeavesNoPartialState (0.03s)</span>\n<span class="ok">ok  \tagentfs/pkg/storage\t0.323s</span></div>'
        }
      ]
    });

    T.stepper(s1, {
      title: 'CASBranch：并发时 SQL 如何保证只有一个赢家（6 步）',
      note: '存储层原语；真实 daemon 中同一 workspace 还被 w.mu 串行化',
      steps: [
        {
          title: '初始状态：branches 表里只有一行',
          html: '<div class="diagram"><div class="dlabel">branches 表</div><div class="dbox mono"><span class="dbox-title">ns=w1 · name=main · head=c0</span></div></div>'
        },
        {
          title: '两个写者都读到 oldHead = c0',
          html: '<div class="diagram"><div class="drow"><div class="dcol"><div class="dbox"><span class="dbox-title">写者 A</span><span class="dbox-sub">读 branch → oldHead=c0</span></div></div><div class="dcol"><div class="dbox"><span class="dbox-title">写者 B</span><span class="dbox-sub">读 branch → oldHead=c0</span></div></div></div><div class="dnote">两者都准备把 main 从 c0 推进到各自的新 commit。</div></div>'
        },
        {
          title: 'A 执行 CASBranch：命中 1 行 → 成功',
          html: '<div class="diagram"><div class="dbox mono active"><span class="dbox-title">UPDATE branches SET head = \'c1\'</span><span class="dbox-sub">WHERE ns=\'w1\' AND name=\'main\' AND head=\'c0\'  →  RowsAffected = 1</span></div><div class="dnote">branches 表现在是 head=c1。A 的 CAS 返回 true。</div></div>'
        },
        {
          title: 'B 执行同一 SQL：0 行命中 → 失败',
          html: '<div class="diagram"><div class="dbox mono danger"><span class="dbox-title">UPDATE branches SET head = \'c2\'</span><span class="dbox-sub">WHERE ns=\'w1\' AND name=\'main\' AND head=\'c0\'  →  RowsAffected = 0（当前 head 已是 c1）</span></div><div class="dnote">CASBranch 返回 false。B 不会覆盖 A 的提交。</div></div>'
        },
        {
          title: '上层：false → errBranchCAS → 事务回滚',
          html: '<p><code>commitLocked</code> 收到 <code>ok=false</code> 后返回 <code>errBranchCAS</code>，整个 <code>WithTx</code> 回滚，B 写入的新 blob/tree/commit 全部撤销，内存 root 不变。报告 7 也记录了一个边界：若 workspace 已被删除而某 goroutine 还在等锁，CAS 失败会返回 500 <code>internal_error</code>，但不会产生数据损坏。</p><div class="callout callout-info"><div class="callout-title">为什么同一进程里还要 CAS？</div>当前同一 workspace 的写已经被 <code>w.mu</code> 串行化，所以进程内不会真撞车；但 <code>CASBranch</code> 让存储层本身就能防止「读到旧 head 的写者覆盖新提交」，为将来多进程/多 daemon 或上层 bug 兜底。</div>'
        },
        {
          title: '真实并发测试：16 个 goroutine 只有一个赢家',
          html: '<p><code>TestConcurrentBranchCASOnlyOneWinner</code>（<code>storage_test.go:148-177</code>）先建分支 head=c0，然后 16 个 goroutine 同时 CAS <code>c0→c1</code>，断言 <code>wins == 1</code>。本次实测：</p>' +
            '<div class="term"><span class="cmt">$ go test -count=1 -v ./pkg/storage/</span>\n=== RUN   TestConcurrentBranchCASOnlyOneWinner\n<span class="ok">--- PASS: TestConcurrentBranchCASOnlyOneWinner (0.03s)</span>\n<span class="ok">ok  \tagentfs/pkg/storage\t0.323s</span></div>'
        }
      ]
    });

    T.stepper(s1, {
      title: 'ns（命名空间）与 Clone 的 ObjectNS 回退（8 步）',
      note: '对应 pkg/core/workspace.go:153-166、311-386；pkg/storage/storage.go:316-329',
      steps: [
        {
          title: '第 1 步 · 创建 w1：所有对象都在 ns=w1',
          html: '<p>workspace id 同时就是对象命名空间 <code>ns</code>。初始空树、commit、meta（固定 key <code>__workspace__</code>，kind=meta）和 main 分支在同一个事务里写入，全部带 <code>ns=w1</code>。</p>' + nsDiagram(0)
        },
        {
          title: '第 2 步 · 写入 a.txt：新对象继续落 ns=w1',
          html: '<p><code>blob_a</code>、<code>tree1</code>、<code>commit1</code>、<code>meta1</code> 都写在 <code>ns=w1</code>；<code>branches(ns=w1, main)</code> 指向 <code>commit1</code>。<code>meta1.object_ns</code> 仍是 <code>w1</code>。</p>' + nsDiagram(1)
        },
        {
          title: '第 3 步 · clone w1 → w2：只写 3 条小记录',
          html: '<p><code>CloneWorkspace</code> 在 <code>ns=w2</code> 的事务里只写：新 commit（<code>parent=commit1</code>、<code>tree=tree1</code>、<code>generation=1</code>）、新 meta（<code>object_ns=w1</code>、<code>head=commit2</code>、<code>parent_commit=commit1</code>）、以及 <code>branches(ns=w2, main→commit2)</code>。<b>没有任何 blob 或 tree 被复制</b>，所以是 O(1)。</p>' + nsDiagram(2)
        },
        {
          title: '第 4 步 · 读 w2/a.txt：先查自身 ns，未命中回退源 ns',
          html: '<p><code>getObjectFor(ns=w2, objectNS=w1, hash=blob_a)</code> 先执行 <code>SELECT … WHERE ns=\'w2\' AND hash=\'blob_a\'</code> → 无行；因为 <code>objectNS != ns</code>，再查 <code>ns=\'w1\'</code> → 命中。这就是「ObjectNS 回退」的全部秘密。</p>' + nsDiagram(3)
        },
        {
          title: '第 5 步 · 写 w2/b.txt：新对象落 ns=w2，w1 不受影响',
          html: '<p>新 <code>blob_b</code>、<code>tree2</code>、<code>commit3</code>、<code>meta3</code> 都写在 <code>ns=w2</code>；<code>tree2</code> 通过指针共享未变的子树（COW），所以 w1 的 <code>tree1</code> 完全不变。<code>meta3.object_ns</code> 仍是 <code>w1</code>。</p>' + nsDiagram(4)
        },
        {
          title: '第 6 步 · 删除 w1：只删分支行和 meta，对象保留',
          html: '<p><code>DeleteWorkspace("w1")</code> 在 <code>ns=w1</code> 的事务里执行 <code>DELETE FROM branches WHERE ns=\'w1\'</code> 和 <code>DELETE FROM objects WHERE ns=\'w1\' AND hash=\'__workspace__\'</code>。其余对象（blob/tree/commit）原样保留——这是「无 GC」的刻意设计。</p>' + nsDiagram(5)
        },
        {
          title: '第 7 步 · 再读 w2/a.txt：clone 仍然存活',
          html: '<p>w2 自己的 branch/meta 还在；读 <code>a.txt</code> 时自身 ns 没有 <code>blob_a</code>，回退到 <code>objectNS=w1</code>，<code>blob_a</code> 没被删，所以照常命中。重启后 <code>NewManager</code> 也按同样逻辑重建 w2。</p>' + nsDiagram(6)
        },
        {
          title: '第 8 步 · 代价：垃圾永不回收',
          html: '<p>如果 w1 的 <code>blob_a</code>/<code>tree1</code>/<code>commit1</code> 再也没有任何 workspace 引用，它们仍永久占空间。要回收必须引入引用计数或 mark-sweep GC；当前为了「clone 在源删除/重启后仍可读」刻意不做。</p>' + nsDiagram(7)
        }
      ]
    });

    T.stepper(s1, {
      title: 'writeMu + MaxOpenConns(1)：为什么写是全局串行的（5 步）',
      note: '对应 pkg/storage/storage.go:34-38、50-54、144-152',
      steps: [
        {
          title: '第 1 步 · 只开一条 SQLite 连接',
          html: '<p><code>db.SetMaxOpenConns(1)</code> 和 <code>SetMaxIdleConns(1)</code> 把连接池锁死为 1 条。注释写得很直白：PRAGMA（WAL/FULL）就设在这条连接上；所有查询共用它，省掉读写之间的 <code>SQLITE_BUSY</code> 重试。代价是 database/sql 层面所有 SQL 串行使用这一条连接。</p>' + queueVisual(0)
        },
        {
          title: '第 2 步 · 写请求 A 进入 WithTx',
          html: '<p>A 先拿 <code>writeMu.Lock()</code>，再 <code>Begin()</code>，执行对象写入与 CASBranch，最后 <code>Commit()</code> 并释放 <code>writeMu</code>。同一时刻只有一个写事务在跑。</p>' + queueVisual(1)
        },
        {
          title: '第 3 步 · 写请求 B 到达：阻塞在 writeMu 上',
          html: '<p>B 不管写的是不是同一个 workspace，都要在 <code>writeMu.Lock()</code> 上等 A 完成。所以当前写吞吐是全局串行的，不只是 per-workspace。</p>' + queueVisual(2)
        },
        {
          title: '第 4 步 · 读请求也走同一条连接',
          html: '<p>读路径在 <code>RLock</code> 下解析内存树很快；但只要要读 blob（<code>store.GetObject</code>）或任何 SQL，就要从连接池拿那唯一一条连接，因此也会排在写事务后面。这是当前性能瓶颈之一，第 7 章会量化。</p>' + queueVisual(3)
        },
        {
          title: '第 5 步 · 为什么保留 ns 参数？',
          html: '<p>正确性上，<code>writeMu</code> 让进程内不会有两个写事务交错，实现极其简单。<code>ns</code> 作为参数贯穿每个事务和每条 SQL（<code>WHERE ns = ?</code>），是为将来「按 workspace 分片」留接口：如果每个 ns 一个独立 Store/连接池，就能并行写。但在当前 <code>MaxOpenConns(1)</code> 下，只把全局锁改成 per-ns 锁<b>不会自动提速</b>——必须改连接池并实测（第 7 章 Lab 4/benchmark 会用数据说话）。</p>' + queueVisual(4)
        }
      ]
    });

    /* ================= ② 真实代码导览 ================= */
    var s2 = T.section(root, '②', '真实代码导览：逐行看懂存储层',
      '每条都是真实源码（行号已核对），片段均 ≤25 行。建议对照本地文件一起看。');

    T.subsection(s2, 'A. 表结构与连接设置', '两张表撑起整个系统；所有 SQL 都集中在这个包里。');

    T.codeCard(s2, {
      path: 'pkg/storage/storage.go', lines: 'L90-105', title: '两张表 + 一个索引',
      code: `\tstmts := []string{
\t\t\`CREATE TABLE IF NOT EXISTS objects (
\t\t\tns   TEXT NOT NULL,
\t\t\thash TEXT NOT NULL,
\t\t\tkind TEXT NOT NULL,
\t\t\tdata BLOB NOT NULL,
\t\t\tPRIMARY KEY (ns, hash)
\t\t)\`,
\t\t\`CREATE TABLE IF NOT EXISTS branches (
\t\t\tns   TEXT NOT NULL,
\t\t\tname TEXT NOT NULL,
\t\t\thead TEXT NOT NULL,
\t\t\tPRIMARY KEY (ns, name)
\t\t)\`,
\t\t\`CREATE INDEX IF NOT EXISTS idx_objects_kind ON objects (kind)\`,
\t}`,
      note: '<b>objects：</b>主键 <code>(ns, hash)</code>，同一内容在不同 ns 各存一份；<code>kind</code> 是 blob/tree/commit/meta；<code>data</code> 直接存字节。<b>branches：</b>主键 <code>(ns, name)</code>，<code>head</code> 指向一个 commit 对象的 hash。注意 workspace 元数据不是单独一张表，而是 objects 里固定 key <code>__workspace__</code> 的 meta 对象。'
    });

    T.codeCard(s2, {
      path: 'pkg/storage/storage.go', lines: 'L64-74', title: 'PRAGMA：busy_timeout / WAL / synchronous=FULL',
      code: `func (s *Store) init() error {
\tpragmas := []string{
\t\t"PRAGMA busy_timeout = 10000",
\t\t"PRAGMA journal_mode = WAL",
\t\t"PRAGMA synchronous = FULL",
\t}
\tfor _, p := range pragmas {
\t\tif _, err := s.db.Exec(p); err != nil {
\t\t\treturn fmt.Errorf("storage: %s: %w", p, err)
\t\t}
\t}`,
      note: 'L75-89 还会把 <code>journal_mode</code> 和 <code>synchronous</code> 读回来校验：必须是 <code>wal</code> 和 <code>2</code>（FULL），否则启动失败。WAL 让读写不互相阻塞；FULL 让每次 COMMIT 都 fsync WAL，崩溃后已确认事务不丢。'
    });

    T.codeCard(s2, {
      path: 'pkg/storage/storage.go', lines: 'L46-54', title: '为什么是 MaxOpenConns(1)',
      code: `\tdb, err := sql.Open("sqlite", path)
\tif err != nil {
\t\treturn nil, fmt.Errorf("storage: open %s: %w", path, err)
\t}
\t// A single connection keeps PRAGMAs (WAL/FULL) on the one connection that
\t// serves every query and removes SQLITE_BUSY retries between readers and
\t// writers. Write transactions are additionally serialised by writeMu.
\tdb.SetMaxOpenConns(1)
\tdb.SetMaxIdleConns(1)`,
      note: 'PRAGMA 是连接级设置；如果连接池有多条连接，新建的连接未必带上这些 PRAGMA。锁死 1 条连接最省心，也意味着所有 SQL（包括读）共用一条连接。'
    });

    T.subsection(s2, 'B. 单事务、回滚与 CAS', '这是 M0 的核心：五个操作里最重要的两个是 WithTx 和 CASBranch。');

    T.codeCard(s2, {
      path: 'pkg/storage/storage.go', lines: 'L144-163', title: 'WithTx（上）：校验 ns、全局写锁、BEGIN、挂回滚',
      code: `func (s *Store) WithTx(ns string, fn func(tx *Tx) error) error {
\tif ns == "" {
\t\treturn errors.New("storage: empty namespace")
\t}
\tif fn == nil {
\t\treturn errors.New("storage: nil transaction callback")
\t}
\ts.writeMu.Lock()
\tdefer s.writeMu.Unlock()

\ttx, err := s.db.Begin()
\tif err != nil {
\t\treturn fmt.Errorf("storage: begin tx for %s: %w", ns, err)
\t}
\tcommitted := false
\tdefer func() {
\t\tif !committed {
\t\t\t_ = tx.Rollback()
\t\t}
\t}()`,
      note: '每个 <code>Tx</code> 结构体只带一个 <code>ns</code>（<code>Tx{tx, ns}</code>），所以<b>业务代码不可能在一个事务里写两个 namespace</b>——不是靠约定，而是 API 签名上就没给这个能力。'
    });

    T.codeCard(s2, {
      path: 'pkg/storage/storage.go', lines: 'L164-172', title: 'WithTx（下）：回调出错不提交，成功才 COMMIT',
      code: `\tif err := fn(&Tx{tx: tx, ns: ns}); err != nil {
\t\treturn err
\t}
\tif err := tx.Commit(); err != nil {
\t\treturn fmt.Errorf("storage: commit tx for %s: %w", ns, err)
\t}
\tcommitted = true
\treturn nil
}`,
      note: '回调返回错误 → 直接 return → defer 看到 <code>!committed</code> → Rollback。只有 <code>tx.Commit()</code> 成功后才把 <code>committed</code> 置 true。'
    });

    T.codeCard(s2, {
      path: 'pkg/storage/storage.go', lines: 'L236-256', title: 'CASBranch：条件 UPDATE / 幂等 INSERT + RowsAffected',
      code: `\tif oldHead == "" {
\t\tres, err = tx.tx.Exec(
\t\t\t\`INSERT INTO branches (ns, name, head) VALUES (?, ?, ?)
\t\t\t ON CONFLICT(ns, name) DO NOTHING\`,
\t\t\ttx.ns, name, newHead,
\t\t)
\t} else {
\t\tres, err = tx.tx.Exec(
\t\t\t\`UPDATE branches SET head = ? WHERE ns = ? AND name = ? AND head = ?\`,
\t\t\tnewHead, tx.ns, name, oldHead,
\t\t)
\t}
\tif err != nil {
\t\treturn false, fmt.Errorf("storage: cas branch %s/%s: %w", tx.ns, name, err)
\t}
\tn, err := res.RowsAffected()
\tif err != nil {
\t\treturn false, fmt.Errorf("storage: cas branch rows: %w", err)
\t}
\treturn n == 1, nil
}`,
      note: '<code>oldHead == ""</code> 表示「分支必须不存在」的创建语义，用 <code>ON CONFLICT DO NOTHING</code> 保证并发创建只有一个成功；否则用带 <code>AND head = oldHead</code> 的 UPDATE，<code>RowsAffected()==1</code> 才算赢。'
    });

    T.codeCard(s2, {
      path: 'pkg/storage/storage.go', lines: 'L192-208', title: 'PutObject：按 (ns, hash) upsert',
      code: `func (tx *Tx) PutObject(obj Object) error {
\tif err := validateObject(obj); err != nil {
\t\treturn err
\t}
\tif obj.Data == nil {
\t\tobj.Data = []byte{}
\t}
\t_, err := tx.tx.Exec(
\t\t\`INSERT INTO objects (ns, hash, kind, data) VALUES (?, ?, ?, ?)
\t\t ON CONFLICT(ns, hash) DO UPDATE SET kind = excluded.kind, data = excluded.data\`,
\t\ttx.ns, obj.Hash, obj.Kind, obj.Data,
\t)
\tif err != nil {
\t\treturn fmt.Errorf("storage: put object %s/%s: %w", tx.ns, obj.Hash, err)
\t}
\treturn nil
}`,
      note: '内容寻址对象在实践中不可变；upsert 是为了固定 key <code>__workspace__</code> 的 meta 可以原地更新。也正因为是 upsert，<code>putTreeObjects</code> 重复写未变化的 tree 不会报错，但会产生写入开销。'
    });

    T.codeCard(s2, {
      path: 'pkg/storage/storage.go', lines: 'L175-187', title: 'GetObject：每条查询都带 ns 条件',
      code: `func (tx *Tx) GetObject(hash string) (Object, bool, error) {
\tobj := Object{Hash: hash}
\terr := tx.tx.QueryRow(
\t\t\`SELECT kind, data FROM objects WHERE ns = ? AND hash = ?\`, tx.ns, hash,
\t).Scan(&obj.Kind, &obj.Data)
\tif errors.Is(err, sql.ErrNoRows) {
\t\treturn Object{}, false, nil
\t}
\tif err != nil {
\t\treturn Object{}, false, fmt.Errorf("storage: get object %s/%s: %w", tx.ns, hash, err)
\t}
\treturn obj, true, nil
}`,
      note: '「未找到」用 <code>(Object{}, false, nil)</code> 表示，不是错误；上层 <code>getObjectFor</code> 正是靠这个 <code>ok=false</code> 决定是否回退到 <code>objectNS</code>。'
    });

    T.codeCard(s2, {
      path: 'pkg/storage/storage_test.go', lines: 'L125-146', title: '回滚测试：返回 boom 后对象与分支都不存在',
      code: `func TestTxRollbackLeavesNoPartialState(t *testing.T) {
\ts, _ := openTestStore(t)
\tboom := errors.New("boom")
\terr := s.WithTx("w1", func(tx *Tx) error {
\t\tif err := tx.PutObject(Object{Hash: "b1", Kind: KindBlob, Data: []byte("x")}); err != nil {
\t\t\treturn err
\t\t}
\t\tif ok, err := tx.CASBranch("main", "", "c1"); err != nil || !ok {
\t\t\treturn errors.New("branch create failed")
\t\t}
\t\treturn boom
\t})
\tif !errors.Is(err, boom) {
\t\tt.Fatalf("err = %v", err)
\t}
\tif _, ok, _ := s.GetObject("w1", "b1"); ok {
\t\tt.Fatal("object survived rollback")
\t}
\tif _, ok, _ := s.GetBranch("w1", "main"); ok {
\t\tt.Fatal("branch survived rollback")
\t}
}`,
      note: '这个测试不依赖崩溃注入，直接在事务回调里返回错误，验证 Rollback 路径。真实 kill -9 的崩溃测试在 <code>pkg/core/crash_test.go</code>，第 7 章展开。'
    });

    T.subsection(s2, 'C. ns 边界、Clone 与 ObjectNS 回退', '这一组决定「克隆为什么是 O(1)」以及「删除源后 clone 为什么还活着」。放到存算分离里看：<code>ns</code> 边界就是「每个 Agent / 每个任务的逻辑工作区彼此隔离」的存储表达；O(1) clone 则让你能给一个任务瞬间拉出一支探索分支去沙箱里试，试坏了直接丢弃，完全不用为每次试错 <code>copyDir</code> 或新建一份存储。');

    T.codeCard(s2, {
      path: 'pkg/core/workspace.go', lines: 'L30-39', title: 'wsMeta：object_ns 是克隆回退的关键字段',
      code: `type wsMeta struct {
\tID               string   \`json:"id"\`
\tObjectNS         string   \`json:"object_ns"\`
\tReadonlyPrefixes []string \`json:"readonly_prefixes"\`
\tCreatedAt        float64  \`json:"created_at"\`
\tGeneration       int64    \`json:"generation"\`
\tTreeHash         string   \`json:"tree_hash"\`
\tHead             string   \`json:"head"\`
\tParentCommit     string   \`json:"parent_commit,omitempty"\`
}`,
      note: 'meta 以固定 key <code>__workspace__</code> 存在 workspace 自己的 ns 里。非克隆的 <code>object_ns == id</code>；克隆的 <code>object_ns</code> 指向源的 ns。'
    });

    T.codeCard(s2, {
      path: 'pkg/core/workspace.go', lines: 'L153-166', title: 'getObjectFor：先查自己，再回退 objectNS',
      code: `func (m *Manager) getObjectFor(ns, objectNS, hash string) (storage.Object, bool, error) {
\tobj, ok, err := m.store.GetObject(ns, hash)
\tif err != nil || ok {
\t\treturn obj, ok, err
\t}
\tif objectNS != "" && objectNS != ns {
\t\treturn m.store.GetObject(objectNS, hash)
\t}
\treturn storage.Object{}, false, nil
}

func (w *Workspace) getObject(hash string) (storage.Object, bool, error) {
\treturn w.m.getObjectFor(w.id, w.objectNS, hash)
}`,
      note: '只有一层回退：如果 w2 是 w1 的 clone，<code>objectNS=w1</code>；如果 w3 再 clone w2，代码里 <code>objectNS := src.objectNS</code> 会让 w3 直接指向 <code>w1</code>，所以不会形成长链。'
    });

    T.codeCard(s2, {
      path: 'pkg/core/workspace.go', lines: 'L352-367', title: 'CloneWorkspace 的事务：只写 commit + meta + branch',
      code: `\terr := m.store.WithTx(newID, func(tx *storage.Tx) error {
\t\tif err := tx.PutObject(storage.Object{Hash: commitHash, Kind: storage.KindCommit, Data: commitData}); err != nil {
\t\t\treturn err
\t\t}
\t\tif err := tx.PutObject(storage.Object{Hash: storage.MetaHash, Kind: storage.KindMeta, Data: metaData}); err != nil {
\t\t\treturn err
\t\t}
\t\tok, err := tx.CASBranch(BranchMain, "", commitHash)
\t\tif err != nil {
\t\t\treturn err
\t\t}
\t\tif !ok {
\t\t\treturn errBranchCAS
\t\t}
\t\treturn nil
\t})`,
      note: '注意事务的 ns 是 <code>newID</code>：clone 自己的 commit/meta/branch 都写在 <code>ns=w2</code>；源对象靠回退读，不需要在事务里碰 <code>ns=w1</code>。这正是「禁止跨 ns 事务」下还能做 O(1) clone 的原因。'
    });

    T.codeCard(s2, {
      path: 'pkg/core/workspace.go', lines: 'L437-460', title: 'commitLocked：普通提交把 5 类写入包进一个事务',
      code: `\terr := w.m.store.WithTx(w.id, func(tx *storage.Tx) error {
\t\tfor _, p := range pending {
\t\t\tif err := tx.PutObject(storage.Object{Hash: p.hash, Kind: p.kind, Data: p.data}); err != nil {
\t\t\t\treturn err
\t\t\t}
\t\t}
\t\tif err := putTreeObjects(tx, newRoot); err != nil {
\t\t\treturn err
\t\t}
\t\tif err := tx.PutObject(storage.Object{Hash: commitHash, Kind: storage.KindCommit, Data: commitData}); err != nil {
\t\t\treturn err
\t\t}
\t\tif err := tx.PutObject(storage.Object{Hash: storage.MetaHash, Kind: storage.KindMeta, Data: metaData}); err != nil {
\t\t\treturn err
\t\t}
\t\tok, err := tx.CASBranch(BranchMain, w.head, commitHash)
\t\tif err != nil {
\t\t\treturn err
\t\t}
\t\tif !ok {
\t\t\treturn errBranchCAS
\t\t}
\t\treturn nil
\t})`,
      note: '这段就是第 ① 部分动画的代码原文。事务成功后才在 L467-469 执行 <code>w.root = newRoot; w.head = commitHash; w.generation = newGen</code>。'
    });

    T.codeCard(s2, {
      path: 'pkg/core/workspace.go', lines: 'L396-414', title: 'putTreeObjects：每次递归写整棵树（写放大来源）',
      code: `func putTreeObjects(tx *storage.Tx, t *Tree) error {
\tdata, hash := t.encode()
\tif err := tx.PutObject(storage.Object{Hash: hash, Kind: storage.KindTree, Data: data}); err != nil {
\t\treturn err
\t}
\tfor _, name := range t.sortedNames() {
\t\te := t.entries[name]
\t\tif e.Type == TypeDir {
\t\t\tif e.Dir == nil {
\t\t\t\tif err := putTreeObjects(tx, newTree()); err != nil {
\t\t\t\t\treturn err
\t\t\t\t}
\t\t\t} else if err := putTreeObjects(tx, e.Dir); err != nil {
\t\t\t\treturn err
\t\t\t}
\t\t}
\t}
\treturn nil
}`,
      note: '哪怕只改了一个文件，也会遍历并 upsert 整棵树的所有目录节点。upsert 幂等所以语义正确，但对象写入次数随目录数线性增长。Lab 4 会让你改成「只收集哈希变化的路径节点」。'
    });

    T.codeCard(s2, {
      path: 'pkg/storage/storage.go', lines: 'L316-329', title: 'DeleteWorkspace：只删 branch 行与 meta，对象保留',
      code: `func (s *Store) DeleteWorkspace(ns string) error {
\tif ns == "" {
\t\treturn errors.New("storage: empty namespace")
\t}
\treturn s.WithTx(ns, func(tx *Tx) error {
\t\tif _, err := tx.tx.Exec(\`DELETE FROM branches WHERE ns = ?\`, tx.ns); err != nil {
\t\t\treturn fmt.Errorf("storage: delete branches %s: %w", tx.ns, err)
\t\t}
\t\tif _, err := tx.tx.Exec(\`DELETE FROM objects WHERE ns = ? AND hash = ?\`, tx.ns, MetaHash); err != nil {
\t\t\treturn fmt.Errorf("storage: delete meta %s: %w", tx.ns, err)
\t\t}
\t\treturn nil
\t})
}`,
      note: '删除也是单事务（branch 行 + meta 一起删）。对象保留让 clone 在源删除后仍可读，也意味着磁盘只增不减。'
    });

    T.codeCard(s2, {
      path: 'pkg/core/workspace.go', lines: 'L221-239', title: 'CreateWorkspace：初始 tree/commit/meta/branch 同一事务',
      code: `\terr = m.store.WithTx(id, func(tx *storage.Tx) error {
\t\tif err := tx.PutObject(storage.Object{Hash: treeHash, Kind: storage.KindTree, Data: treeData}); err != nil {
\t\t\treturn err
\t\t}
\t\tif err := tx.PutObject(storage.Object{Hash: commitHash, Kind: storage.KindCommit, Data: commitData}); err != nil {
\t\t\treturn err
\t\t}
\t\tif err := tx.PutObject(storage.Object{Hash: storage.MetaHash, Kind: storage.KindMeta, Data: metaData}); err != nil {
\t\t\treturn err
\t\t}
\t\tok, err := tx.CASBranch(BranchMain, "", commitHash)
\t\tif err != nil {
\t\t\treturn err
\t\t}
\t\tif !ok {
\t\t\treturn errBranchCAS
\t\t}
\t\treturn nil
\t})`,
      note: '初始 commit 的 parent 为空，generation=1；<code>CASBranch(BranchMain, "", commitHash)</code> 同时充当「同名 workspace 不存在」的并发检查。'
    });

    /* ================= ③ 对比实验室 ================= */
    var s3 = T.section(root, '③', '改造前后 & 多方案对比实验室',
      '所有对比都按五栏：怎么工作 / 不变量 / 代价与风险 / 真实数据 / 何时选它。没有实测的一律标「未验证」。');

    T.callout(s3, 'success', '本次真实实验记录（Windows 10 · Go 1.27.5）',
      '<div class="term"><span class="cmt">$ go test -count=1 -v ./pkg/storage/</span>\n=== RUN   TestOpenPragmasAndSchema\n<span class="ok">--- PASS: TestOpenPragmasAndSchema (0.03s)</span>\n=== RUN   TestObjectAndBranchCASAndReopen\n<span class="ok">--- PASS: TestObjectAndBranchCASAndReopen (0.02s)</span>\n=== RUN   TestTxRollbackLeavesNoPartialState\n<span class="ok">--- PASS: TestTxRollbackLeavesNoPartialState (0.03s)</span>\n=== RUN   TestConcurrentBranchCASOnlyOneWinner\n<span class="ok">--- PASS: TestConcurrentBranchCASOnlyOneWinner (0.03s)</span>\n=== RUN   TestValidation\n<span class="ok">--- PASS: TestValidation (0.02s)</span>\n<span class="ok">ok  \tagentfs/pkg/storage\t0.323s</span></div>' +
      '<p style="margin:8px 0 0">完整测试套件：<code>go test -count=1 ./...</code> → core 3.960s / fsfuse 1.196s / httpapi 2.842s / storage 1.367s，全部 ok。WSL2 上的结果未在本次会话复跑。</p>');

    T.compare(s3, {
      title: '改造前后：逐条自动提交 vs WithTx 单事务原子提交',
      intro: '这是 M0 最核心的一个决定：多个对象 + 分支指针必须作为一个原子单位切换。',
      options: [
        {
          name: '改造前（假想对照）· 每条 SQL 自动提交', tag: '未在本项目使用',
          cells: [
            '每个 <code>PutObject</code> 自己一个事务（autocommit），最后再单独执行 <code>CASBranch</code>；没有外层事务包裹。',
            '只有单条语句原子；多对象提交没有「全成/全无」保证。崩溃在中间会留下孤儿 blob/tree；若先改 branch 再写对象，重启会指向缺失对象。',
            '出错/崩溃后需要人工或后台清理孤儿；恢复逻辑复杂；无法保证 branch 与对象同一时刻切换。',
            '<span class="data-todo">未验证（对照推演）</span>：项目从 M0 起就是单事务，没有该版本的实测数据。可用 storage 接口手工拆开验证。',
            '<b>何时可能选：</b>只追加日志、允许孤儿/人工修复、或每次只写一个对象。<br><b>何时换回事务：</b>只要出现「多个对象要一起生效」——本项目的树 + commit + branch 就属于这种。'
          ]
        },
        {
          name: '改造后（当前）· WithTx 单事务', current: true,
          cells: [
            'pending blobs + <code>putTreeObjects</code> + commit + meta + <code>CASBranch</code> 全部在一个 <code>WithTx</code> 里；回调失败 defer <code>Rollback</code>。',
            '原子性：objects 与 branches 要么同时生效，要么都看不到；branch CAS 与对象写入同事务；崩溃重启只看到已提交状态。',
            '事务持有 <code>writeMu</code> 的时间更长（大文件多分块、大树写放大时更明显）；全局串行；WAL 增长需要 checkpoint。',
            '<span class="data-good">本次实测</span>：<code>TestTxRollbackLeavesNoPartialState</code> PASS 0.03s；<code>TestConcurrentBranchCASOnlyOneWinner</code> PASS 0.03s；storage 包 ok 0.323s。<br>崩溃场景由 <code>pkg/core/crash_test.go</code> 真实 kill 验证（本次 core 包 3.960s 内通过）。',
            '<b>何时选它：</b>默认方案，任何需要多对象一致切换的场景。<br><b>优化方向：</b>不是放弃事务，而是缩短事务内的写入量（只写变化的 tree 节点，Lab 4）或批量合并（Lab 5 的 write-behind）。'
          ]
        }
      ]
    });

    T.compare(s3, {
      title: '核心对比 1 · 存储后端：SQLite WAL（当前）vs 目录+元数据DB vs PostgreSQL vs S3',
      intro: '当前选 SQLite 是为了单人 v1 的正确性与零运维；storage 只暴露 5 个方法且每个事务都带 ns，是给未来换后端留的口子。',
      options: [
        {
          name: 'SQLite WAL（当前）', current: true, tag: 'modernc.org/sqlite · 纯 Go',
          cells: [
            '单个数据库文件（伴随 <code>-wal</code>/<code>-shm</code>）；纯 Go 驱动无 CGO；两张表 <code>objects(ns,hash,kind,data)</code> / <code>branches(ns,name,head)</code>；<code>MaxOpenConns(1)</code> + <code>writeMu</code> 串行写；WAL + <code>synchronous=FULL</code>。',
            'ACID 事务（单事务多对象原子）；COMMIT 返回后已确认写不丢；<code>CASBranch</code> 条件更新原子；每个事务限定一个 ns，SQL 全带 ns 条件。',
            '全局写串行（所有 workspace 共用一个 <code>writeMu</code> 和一条连接）；单机单进程；多 daemon 直写同一 DB 时内存树缓存不同步；大 blob 整块读进内存；无 GC。',
            '<span class="data-good">本次实测</span>：<code>go test -count=1 -v ./pkg/storage/</code> 5/5 PASS，ok 0.323s；<code>go test -count=1 ./...</code> 全绿（core 3.960s / fsfuse 1.196s / httpapi 2.842s / storage 1.367s）。单次提交延迟未单独做 benchmark → <span class="data-todo">未测</span>。',
            '<b>何时选它：</b>单人、单机、单 daemon，需要事务/CAS/崩溃恢复，写频率中低。<br><b>换 PG 的信号：</b>需要多 daemon/多机共享、水平扩展、行级锁/复制/备份，或写吞吐被全局串行卡死。<br><b>换对象存储的信号：</b>海量冷数据/大文件、跨区域分发、存储成本敏感。'
          ]
        },
        {
          name: '普通目录文件 + 元数据 DB', tag: '未实现',
          cells: [
            '文件内容直接落本地目录（写临时文件 + <code>rename</code> 原子替换），路径/版本/哈希等元数据放 SQLite 或 JSON；virtiofsd 可直接导出目录。',
            '单文件 rename 原子；大文件可 mmap/sendfile；元数据 DB 可做路径级 CAS。',
            '目录与元数据 DB 双写，中间崩溃会不一致；权限/软链接逃逸要靠 OS 与挂载层；克隆需要硬链接/reflink 或整目录复制；跨面实时一致性与快照难；需要自己补版本/只读前缀/GC。',
            '<span class="data-todo">未验证</span>（本项目未实现，未跑基准）。可参考：沙箱本地模式 <code>copyDir</code> 递归复制普通文件（跳过 symlink、写 0644、丢 mtime），见 <code>../agent_sandbox/internal/workspace/workspace.go:542-570</code>；其耗时随总字节数线性增长。',
            '<b>何时选它：</b>必须与现有 POSIX 工具/目录导出深度兼容，或文件极大不想进 DB，且团队愿意自己补齐版本、CAS、克隆与 GC。<br><b>何时换回对象表：</b>一旦需要 O(1) clone、统一版本与崩溃一致的多文件提交。'
          ]
        },
        {
          name: 'PostgreSQL', tag: '未实现',
          cells: [
            '同样用 <code>objects</code>/<code>branches</code> 表（增加 workspace 列或分 schema）；blob 存 <code>bytea</code>/large object，或元数据在 PG、blob 在 S3；多 daemon 共享连接池；MVCC + 行锁。',
            'ACID、跨进程/跨机并发写、复制与备份成熟；<code>CASBranch</code> 可用同样的 <code>UPDATE … WHERE head=?</code>；事务隔离级别可调。',
            '要运维一个数据库；大 blob 进出 <code>bytea</code> 的内存/网络开销；每次写多一次网络往返；全局写放大在网络上更贵；需要重写 <code>storage.Store</code> 的 5 个方法并处理连接池。',
            '<span class="data-todo">未验证</span>（本机无 PG，未跑基准）。验证方法：用容器起 PG，实现 storage 接口，复用 <code>storage_test.go</code> 并补并发写 benchmark。',
            '<b>何时选它：</b>多 daemon/多机、高可用、需要按 workspace 分片或 SQL 查询。<br><b>何时不选：</b>单人本地单进程——多一个服务要运维，收益只是「以后可能用得上」。'
          ]
        },
        {
          name: 'S3 对象存储', tag: '未实现',
          cells: [
            'blob 按 hash 存对象键（PUT/GET），tree/commit/branch 放数据库或另一前缀；本地缓存热数据；一致性靠条件写或外部 DB。',
            '对象不可变、按内容寻址天然契合 CAS；容量近乎无限、按量计费、跨区域耐久。',
            '每次小文件读写一次网络 RTT（毫秒级到几十毫秒），不适合高频小文件与目录元数据；跨对象无事务；需要本地缓存、生命周期与 GC；FUSE/virtiofs 延迟高。',
            '<span class="data-todo">未验证</span>（本机无 S3，未跑基准）。',
            '<b>何时选它：</b>大文件/归档/跨机分发，或「S3 存 blob + PG 存元数据 + 本地 NVMe 缓存」的冷热分层。<br><b>何时不选：</b>把 S3 当作实时挂载的唯一后端——小文件元数据操作会很难受。'
          ]
        }
      ]
    });

    T.compare(s3, {
      title: '核心对比 2 · 持久化时机：同步提交（当前）vs write-behind vs 纯内存',
      intro: 'FR-4.9 要求「写确认后的持久性级别明确并文档化」。当前选择最保守的同步提交；Lab 5 会让你亲手实现 write-behind 并量出丢窗口。',
      options: [
        {
          name: '每次变更同步 SQLite 事务（当前）', current: true,
          cells: [
            '每次 HTTP 写 = 一个 <code>WithTx</code>，<code>synchronous=FULL</code> 提交返回后才回 200。注意 FUSE 面是「写先缓冲在 handle，Flush/Fsync/Release 时提交」（第 6 章），不是每次 write syscall 都提交。',
            '已确认写不丢（kill -9 后仍能读到）；generation 单调递增；HTTP 与 FUSE 写同一份内存树，跨面立即可见。',
            '每次提交有 fsync 级开销；全局 <code>writeMu</code> 串行；写密集小文件吞吐受限。',
            '<span class="data-good">本次实测</span>：<code>pkg/storage</code> 5/5 PASS（0.323s）；<code>pkg/core</code> 含 <code>crash_test.go</code> 真实 <code>Process.Kill()</code> 测试通过（core 3.960s）。单次提交延迟未单独基准 → <span class="data-todo">未测</span>。',
            '<b>何时选它：</b>正确性优先、写频率中低（Agent 改文件/写 state）、要求已确认写不丢。<br><b>何时换：</b>写吞吐成为瓶颈且能接受文档化的丢窗口。'
          ]
        },
        {
          name: 'write-behind：内存立即生效 + 后台 100~200ms 批量落盘', tag: '未实现 · Lab 5',
          cells: [
            '写立即改内存活树并返回；后台 goroutine 每 100~200ms 把一批变更合并成一个事务提交；显式 <code>Fsync</code>/flush 强制立即落盘。',
            '读己之写立即可见；崩溃最多丢一个窗口（约 100~200ms）内已确认的写；批量提交摊薄 fsync 成本。',
            '崩溃窗口必须在契约里写清（FR-4.9）；跨进程/多 daemon 看不到未落盘状态；需要处理批量合并、关闭时 drain、显式 fsync。',
            '<span class="data-todo">未验证</span>（当前代码未实现）。Lab 5 会让你亲手实现，并用「杀子进程」测出真实窗口与吞吐。',
            '<b>何时选它：</b>写密集、能接受明确文档化的丢窗口，关键写配合显式 fsync。<br><b>何时不选：</b>不能向调用方解释「刚返回 200 但可能丢」。'
          ]
        },
        {
          name: '纯内存定期落盘', tag: '未实现',
          cells: [
            '全部状态在内存树里，每隔几秒/几分钟或关闭时整体快照写盘。',
            '只在进程存活期间一致；崩溃丢全部未落盘写。',
            '风险最高，不满足「写确认后持久」的承诺；不适合作为 Agent workspace 的唯一策略。',
            '<span class="data-todo">未验证</span>（未实现）。',
            '<b>何时选它：</b>可重建的缓存/临时数据。<br><b>何时不选：</b>任何 Agent 产出或状态文档。'
          ]
        }
      ]
    });

    T.compare(s3, {
      title: '核心对比 4 · 克隆与隔离：copyDir vs COW+ObjectNS（当前）vs 全局对象池+GC vs Git worktree',
      intro: '这一组决定克隆的时间/空间成本，以及删除与 GC 的复杂度。',
      options: [
        {
          name: '沙箱 copyDir（本地模式）', tag: 'agent_sandbox · 只读核实',
          cells: [
            '<code>../agent_sandbox/internal/workspace/workspace.go:542-570</code>：递归 <code>os.ReadDir</code>，目录 <code>MkdirAll(0755)</code>，只复制普通文件（跳过 symlink），<code>os.WriteFile(dp, data, 0o644)</code>。',
            '与源完全物理独立；不复制 symlink，避免把外部目标内容带进来。',
            'O(总字节数) 时间与空间；文件权限固定 0644（丢可执行位）、不保留 mtime；大工作区克隆慢；没有版本/快照语义。',
            '<span class="data-todo">未验证</span>（本次未运行沙箱测试）；代码事实已核实（行号如上）。',
            '<b>何时选它：</b>小目录、一次性隔离、可接受丢权限位/mtime。<br><b>何时换：</b>工作区变大、需要保留权限/mtime、需要 O(1) 克隆。'
          ]
        },
        {
          name: 'AgentFS COW + ObjectNS 回退（当前）', current: true,
          cells: [
            'clone 只写 1 个 commit（parent=源 head、tree=源 root hash）+ 1 个 meta（object_ns=源）+ 1 行 branch，O(1)；读先查自身 ns 再回退源 ns；写落自身 ns。',
            '克隆瞬间是源某一时刻的一致视图；源后续写不影响 clone，clone 写不影响源；源被删除后 clone 仍可读（无 GC）。',
            '无 GC → 空间只增不减；<code>object_ns</code> 单层回退（clone 的 clone 直接指向最初源 ns）；删除/回收需要引用计数或 mark-sweep；单 daemon 内存树。',
            '<span class="data-good">本次实测</span>：<code>go test -count=1 ./pkg/core/</code> 通过（含 <code>TestMoveDeleteCloneAndRestart</code>、<code>TestConcurrentCloneWithSourceWrites</code>，core 3.960s）。clone 单次耗时未单独 benchmark → <span class="data-todo">未测</span>；代码可数：事务内 2 个 PutObject + 1 次 CASBranch。',
            '<b>何时选它：</b>需要 O(1) 克隆、隔离读写、源删除后 clone 存活，且暂时能接受空间不回收。<br><b>何时换：</b>磁盘被孤儿对象占满、需要删除回收 → 引入引用计数或 mark-sweep GC。'
          ]
        },
        {
          name: '全局共享对象池 + 引用计数 GC', tag: '未实现',
          cells: [
            '所有 workspace 共用一个全局 ns（或全局 hash 表）；clone 只增加引用计数；删除 workspace 时递减，归零回收对象；GC 也可用 mark-sweep。',
            '跨 workspace 按 hash 去重（相同内容只存一份）；删除后能回收空间；天然支持跨空间共享。',
            '引用计数在崩溃/并发下难维护（需要与事务一起持久化）；GC 与读写并发需要标记-清除或快照隔离；ns 边界消失后隔离性变弱（全靠 key 校验）；实现复杂度高。',
            '<span class="data-todo">未验证</span>（未实现，未跑基准）。',
            '<b>何时选它：</b>多 workspace 大量重复内容、存储成本敏感、愿意承担后台 GC 与引用计数复杂度。<br><b>何时不选：</b>单人 v1 还在迭代语义——先把 clone/快照/恢复做对，再考虑回收。'
          ]
        },
        {
          name: 'Git worktree / branch', tag: '参考方案',
          cells: [
            '用 git 对象库 + worktree/branch 表示克隆；每个 worktree 一个工作目录；branch 提交链记录历史；git gc/prune 回收。',
            '历史可追溯，diff/merge 工具成熟；git 对象按 hash 全局去重；clone 可共享对象库。',
            '每个 worktree 仍要把文件树落到工作目录（非 O(1) 空间/时间）；git 模型对二进制大文件与高频小写不友好；GC 需 gc/prune；作为在线 FS 服务直接挂载需要额外 overlay 层。',
            '<span class="data-todo">未验证</span>（未在本项目实测）。',
            '<b>何时选它：</b>需要完整 git 工作流（diff/merge/PR）或把对象库当冷存储/导出格式。<br><b>何时不选：</b>需要毫秒级在线挂载与 HTTP 版本契约。'
          ]
        }
      ]
    });

    /* ================= ④ 小测 ================= */
    var s4 = T.section(root, '④', '即时反馈小测', '5 道题，点选即判。答错可以看解析后重做。');
    T.quiz(s4, ctx, [
      {
        prompt: '<code>WithTx</code> 里 <code>writeMu.Lock()</code> 的作用是什么？',
        options: [
          { text: '防止进程内两个写事务交错，并配合单连接 SQLite 保证简单正确' },
          { text: '让并发写并行执行，提高吞吐' },
          { text: '保护只读内存树的 RLock' },
          { text: '替代 SQLite 自己的事务' }
        ],
        answer: 0,
        explain: '<code>writeMu</code> 让写事务全局串行；SQLite 事务本身仍负责原子性与回滚。它不会提速；恰恰是当前写吞吐的瓶颈之一。'
      },
      {
        prompt: '<code>journal_mode=WAL</code> + <code>synchronous=FULL</code> 意味着什么？',
        options: [
          { text: '提交返回前事务日志已刷到持久存储，崩溃后已确认事务不丢' },
          { text: '写入永远不需要 fsync，所以最快' },
          { text: '读操作不需要锁' },
          { text: '可以省略事务直接写对象' }
        ],
        answer: 0,
        explain: 'WAL 让读写不互相阻塞；FULL 让每次 COMMIT 都 fsync WAL。代价是写延迟，收益是 COMMIT 返回即持久。'
      },
      {
        prompt: '为什么删掉源 workspace 后，clone 还能读到文件？',
        options: [
          { text: 'clone 创建时复制了所有 blob' },
          { text: 'clone 的 meta.object_ns 指向源 ns，读取未命中自身 ns 时回退到源 ns；且 DeleteWorkspace 保留对象不回收' },
          { text: 'SQLite 外键级联删除' },
          { text: 'FUSE 缓存了文件内容' }
        ],
        answer: 1,
        explain: '<code>getObjectFor</code> 先查自身 ns，再回退 <code>objectNS</code>；<code>DeleteWorkspace</code> 只删 branch 行与 meta 对象。代价就是垃圾永不回收。'
      },
      {
        prompt: '为什么存储层不允许一个事务跨两个 namespace（比如同时改 w1 和 w2）？',
        options: [
          { text: '没有原因，只是忘了支持' },
          { text: '保持「单事务单 ns」边界，便于未来按 ns 分片/独立路由，也避免克隆的 ObjectNS 回退模型复杂化' },
          { text: '因为 SQLite 不支持多表事务' },
          { text: '因为 CASBranch 会因此失效' }
        ],
        answer: 1,
        explain: '每个 <code>Tx</code> 只带一个 <code>ns</code>，所有 SQL 都带 <code>ns</code> 条件。这让每个 workspace 的数据可以独立路由/分片；跨 ns 事务会破坏这个扩展空间。'
      },
      {
        prompt: '关于 <code>putTreeObjects</code> 的写放大，哪个说法正确？',
        options: [
          { text: '它只写哈希发生变化的 tree 节点' },
          { text: '它每次提交递归写入整棵树的所有 tree 节点，即使子树没变；upsert 幂等但会产生额外写入' },
          { text: '它只写 root tree 一个对象' },
          { text: '它只写 blob，不写 tree' }
        ],
        answer: 1,
        explain: '<code>putTreeObjects</code> 对每个目录节点调用 <code>PutObject</code>；未变化的子树 hash 相同，upsert 不改变数据但仍执行 SQL。Lab 4 会把它优化成只收集变化路径。'
      }
    ]);

    T.footer(root, ctx, {
      prevHref: '#/ch0', prevLabel: '第 0 章 · 全景地图',
      nextHref: '#/lab01', nextLabel: 'Lab 1 · COW 树与路径安全',
      note: '接下来进入 Lab 1：亲手实现 <code>WithEntry</code> / <code>WithoutEntry</code> / <code>MutateParent</code> / <code>NormPath</code> / <code>ResolvePath</code>，测试与 benchmark 已经替你写好。'
    });
  }

  T.registerChapter({
    id: 'ch1',
    navTitle: '第 1 章 · 存储层（M0）',
    navSub: 'WAL · 单事务 · CASBranch · ns 与 Clone',
    render: render
  });
})();
