(function () {
  'use strict';
  var T = window.TUTORIAL;

  function layerStack(active) {
    var layers = [
      ['使用者（两种角色）', 'Agent / Runtime（走 HTTP API） · 沙箱内 Linux 程序（经 virtiofs → FUSE）', 'API 是面向 Agent 的一等直连；挂载面是给计算侧 POSIX 程序的投影'],
      ['入口 / 投影层', 'pkg/httpapi（HTTP 一等入口） · pkg/fsfuse（FUSE 投影回调）', 'HTTP 做参数校验与 JSON 错误；FUSE 把内核 Lookup/Read/Write 翻译成 core 调用'],
      ['能力层 core', 'pkg/core · Manager / Tree / Entry', 'workspace 生命周期、COW 树、路径与软链接边界、ETag CAS、merge-patch、只读前缀'],
      ['存储接口层 storage', 'pkg/storage · WithTx / PutObject / CASBranch', '一个事务里写对象 + 条件更新分支头；ns 边界给未来换后端/分片留路'],
      ['持久化实现', 'SQLite（当前实现） · objects 表 + branches 表', 'WAL + synchronous=FULL，重启后可恢复；SQLite 是手段不是身份']
    ];
    return '<div class="diagram"><div class="dlabel">AgentFS 代码内部的五层调用栈（钻进仓库看实现时才用这张图）</div>' +
      layers.map(function (l, i) {
        var cls = 'dbox' + (i === active ? ' active' : (i < active ? ' done' : ''));
        return '<div class="drow" style="margin-top:' + (i ? '6px' : '0') + '">' +
          '<div class="dcol"><div class="' + cls + '"><span class="dbox-title">' + l[0] + '</span>' +
          '<span class="dbox-sub">' + l[1] + '</span></div></div>' +
          '<div class="dcol"><div class="dbox"><span class="dbox-title" style="font-weight:500">' + l[2] + '</span></div></div></div>';
      }).join('') +
      '<div class="dnote">技术上 HTTP 和 FUSE 汇入同一个 <code>core.Manager</code>（所以不会各写各的）；但架构角色不同：Agent 直连优先走 HTTP API，沙箱里的普通命令才走 FUSE 投影。注意沙箱走 FUSE 时，中间还隔着「guest 内 virtiofs 驱动 → 宿主机 virtiofsd → 宿主机 FUSE（/dev/fuse）」三层转发；纯 API 路径不经过它们。</div></div>';
  }

  /* ---------- 可交互存算分离模拟器 ---------- */

  function createArchSim(container) {
    var sim = { cur: null };
    var S;

    function initialState() {
      return {
        gen: 1,
        stateVer: 1,
        stateText: '{"phase":"init"}',
        outLog: null,
        vm: 'none',          // none | mounted | broken
        vmEverUsed: 0,       // 本工作区累计借过几台沙箱跑任务
        daemonsKilled: 0,
        highlight: 'fs',
        note: '一开始只有 FS 在工作区 w1 里存着初始状态。沙箱还不存在——但文件已经可以正常读写。',
        logs: ['初始化：AgentFS 独立运行，w1 已在内存活树中（generation=1），并已持久写入 SQLite（WAL）。当前没有任何沙箱在跑。']
      };
    }

    function log(msg) {
      S.logs.unshift(msg);
      if (S.logs.length > 30) S.logs.pop();
    }

    function apiWriteState(actor) {
      S.gen += 1;
      S.stateVer += 1;
      S.stateText = '{"phase":"step-' + S.stateVer + '"}';
      S.highlight = actor === 'api' ? 'api' : 'fs';
      log((actor === 'api' ? '【纯 API】' : '【写入】') + 'PUT/PATCH /v1/workspaces/w1/state 成功（走 CAS + merge-patch）：.agent/state.json 更新为第 ' + S.stateVer + ' 版，generation → ' + S.gen + '，单事务落盘 SQLite。');
      S.note = S.vm === 'mounted'
        ? '注意：沙箱此刻正挂着 /workspace！但因为两边读写的是 FS 里同一棵活树，guest 下一次 cat .agent/state.json 立刻就是新版本。'
        : '没有开任何沙箱，状态修改已经完成并持久化。这就是「Agent 访问文件像访问上下文一样简单」。';
    }

    function borrowVmAndRun() {
      var hadVm = S.vm === 'mounted';
      S.vm = 'mounted';
      if (!hadVm) S.vmEverUsed += 1;
      S.gen += 1;
      S.outLog = 'run#' + S.vmEverUsed + ' ok (exit 0)';
      S.highlight = 'vm';
      if (hadVm) {
        log('【借沙箱跑命令】复用已挂载 /workspace 的 microVM 执行 python app.py：写入 out.log，经 guest virtiofs → virtiofsd → 宿主机 FUSE → core 提交（Flush/Release），generation → ' + S.gen + '。');
      } else {
        log('【借沙箱跑命令】sandboxd 从预热池取一台 microVM → 起 virtiofsd --shared-dir=/run/agentfs/w1 --cache=never → CH vm.add-fs 热插 + guest mount -t virtiofs 到 /workspace → 执行 python app.py，写出 out.log（generation → ' + S.gen + '）。');
      }
      S.note = '跑命令时读写的不是 VM 本地临时盘，而是穿过 virtiofs + FUSE 直达 FS 同一棵活树。所以 out.log 不是「沙箱的私有文件」，而是已经进了 FS 的状态。';
    }

    function destroyVm() {
      if (S.vm === 'none') {
        S.note = '现在本来就没有沙箱——纯 API 路径下，没有计算资源也可以一直读写状态。';
        return;
      }
      S.vm = 'none';
      S.highlight = 'fs';
      log('【销毁沙箱】关闭挂载、停掉 virtiofsd、销毁这台 microVM（rootfs 里的临时东西全没了）。回头看中间：out.log、.agent/state.json、generation=' + S.gen + ' 原封不动！');
      S.note = '这就是「存算分离」最直观的一刻：计算临时工下班走了，工作成果和状态账本全部留在 FS 这个长期状态本体里。';
    }

    function killRestartDaemon() {
      S.daemonsKilled += 1;
      S.highlight = 'fs';
      var hadVm = S.vm !== 'none';
      if (hadVm) S.vm = 'broken';
      log('【kill -9 agentfsd 再重启】进程被硬杀 → 重启打开同一个 agentfs.db：已提交的数据（generation=' + S.gen + '、state 第 ' + S.stateVer + ' 版、out.log ' + (S.outLog ? '在' : '暂无') + '）从 SQLite WAL 完整恢复，内存活树由 commit/tree 重建、blob 懒加载。' + (hadVm ? ' 但原来挂着的沙箱挂载通道随旧进程断开（vm 标记为「挂载失联」）。' : ''));
      S.note = hadVm
        ? 'FS 数据本身一点没丢；但「进程重启时已挂载 guest 怎么办」是另一层问题：联调报告 §7.8 指出 FUSE 挂载会随进程退出失效，沙箱目前没有自动重挂逻辑（标为未自动恢复边界）。'
        : '没有挂载中的沙箱时，agentfsd 重启对用户完全透明：数据从 SQLite 完整回来，不需要任何 VM 参与恢复。';
    }

    var presets = {
      A: [
        { title: '路径 A · 第 1 步：初始只有独立运行的 FS（0 台沙箱）', run: function () { S = initialState(); S.highlight = 'fs'; S.note = 'Agent 的任务材料本来就在 FS 里，已经持久化在 SQLite。看下方：沙箱区域为空，没有任何 VM。'; } },
        { title: '路径 A · 第 2 步：不开沙箱，直接改 /state（像更新上下文）', run: function () { apiWriteState('api'); } },
        { title: '路径 A · 第 3 步：再推进一次进度', run: function () { apiWriteState('api'); } },
        { title: '路径 A · 小结：全程 0 台 microVM', run: function () { S.highlight = 'api'; S.note = '整个任务用到了 0 台 microVM、0 次 virtiofs 挂载。累计借过的沙箱数依然是 ' + S.vmEverUsed + '。纯文件/状态操作不该为了「够到文件」而付一台虚拟机的成本。'; log('【路径 A 小结】累计借用沙箱次数 = ' + S.vmEverUsed + '。Agent 像读写上下文一样完成了状态推进。'); } }
      ],
      B: [
        { title: '路径 B · 第 1 步：FS 里已有状态，沙箱还没出生', run: function () { S = initialState(); S.note = '准备跑 python 了。文件和 .agent/state.json 本来就在 FS 里，不是在 VM 里。'; } },
        { title: '路径 B · 第 2 步：API 先给任务写好初始状态', run: function () { apiWriteState('api'); } },
        { title: '路径 B · 第 3 步：借一台 microVM，热插挂载跑命令', run: borrowVmAndRun },
        { title: '路径 B · 第 4 步：API 立即读到沙箱刚写的产物', run: function () { S.highlight = 'api'; S.note = '不用进沙箱 cat，也不用等沙箱同步目录：直接 GET /read?path=out.log 读到的就是 FS 活树里的最新内容。'; log('【纯 API 读回】GET /v1/workspaces/w1/read?path=out.log → 200，内容 "' + (S.outLog || '') + '"，ETag 已是新内容哈希，generation=' + S.gen + '。'); } },
        { title: '路径 B · 第 5 步：销毁沙箱，验证状态还在', run: destroyVm },
        { title: '路径 B · 第 6 步：bonus —— 把 FS 进程也杀掉再重启', run: killRestartDaemon }
      ]
    };
    var activePreset = null;
    var presetIdx = 0;
    var currentTitle = '';

    function escHtml(s) {
      return String(s).replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;');
    }

    function render() {
      var apiOn = S.highlight === 'api';
      var fsOn = S.highlight === 'fs';
      var vmOn = S.highlight === 'vm';
      var vmBandCls = 'arch-band' + (vmOn ? ' active' : '') + (S.vm === 'mounted' ? ' live' : '') + (S.vm === 'none' ? ' dimmed' : '') + (S.vm === 'broken' ? ' dead' : '');
      var vmBadge = S.vm === 'mounted'
        ? '<span class="badge badge-green">microVM 存活 · /workspace 已挂载</span>'
        : (S.vm === 'broken'
          ? '<span class="badge badge-amber">VM 还在，但 FUSE 通道已失联（需重挂）</span>'
          : '<span class="badge">当前没有沙箱（0 台 microVM）</span>');

      var fsOutLogHtml = S.outLog ? escHtml(S.outLog) : '（尚未生成）';
      var vmOutLogHtml = S.vm === 'mounted'
        ? (S.outLog ? escHtml(S.outLog) : '（还没有）')
        : (S.vm === 'broken' ? '（挂载失联，读不到）' : '（沙箱不存在）');

      var btnAText = activePreset === 'A'
        ? '▶ 路径 A 下一步（' + (presetIdx + 1) + '/' + presets.A.length + '）· 再点重播'
        : '▶ 演示路径 A：纯 API（0 沙箱）';
      var btnBText = activePreset === 'B'
        ? '▶ 路径 B 下一步（' + (presetIdx + 1) + '/' + presets.B.length + '）· 再点重播'
        : '▶ 演示路径 B：借沙箱跑代码';
      container.innerHTML =
        '<div class="arch-ctrls">' +
        '<button type="button" class="btn ' + (activePreset === 'A' ? 'btn-primary' : 'btn-ghost') + '" data-preset="A">' + btnAText + '</button>' +
        '<button type="button" class="btn ' + (activePreset === 'B' ? 'btn-primary' : 'btn-ghost') + '" data-preset="B">' + btnBText + '</button>' +
        '<button type="button" class="btn btn-ghost" data-act="reset">重置演示</button>' +
        '</div>' +
        '<div class="arch-board">' +
        /* 上层 */
        '<div class="arch-band' + (apiOn ? ' active' : '') + '">' +
        '<div class="arch-band-h"><span>上层使用者：未来的 Agent Runtime / Agent 本身</span><span class="badge badge-blue">目标：访问文件像访问上下文一样</span></div>' +
        '<div class="arch-cols">' +
        '<div class="dbox' + (apiOn ? ' active' : '') + '"><span class="dbox-title">路径 ① HTTP API 直连（一等入口）</span><span class="dbox-sub">GET/PUT /file · GET/PATCH /state · POST /clone —— 不需要开沙箱</span></div>' +
        '<div class="dbox' + (vmOn ? ' active' : '') + '"><span class="dbox-title">路径 ② 下发「跑命令」任务给沙箱</span><span class="dbox-sub">仅当必须执行代码/CLI 时才走：sandboxd /exec → Attach → virtiofs</span></div>' +
        '</div></div>' +

        '<div class="arch-link">▼ HTTP API（纯 API 直达，不经过任何 VM）&nbsp;&nbsp;│&nbsp;&nbsp;▼ 仅路径 ② 触发下方热插挂载</div>' +

        /* 中层 FS */
        '<div class="arch-band live' + (fsOn ? ' active' : '') + '" style="' + (fsOn ? 'border-color:var(--accent);box-shadow:0 0 0 3px color-mix(in srgb, var(--accent) 16%, transparent)' : '') + '">' +
        '<div class="arch-band-h"><span>中层：AgentFS —— 独立、持久、带版本的 Agent 状态本体（存）</span><span class="badge badge-green">SQLite WAL + FULL 持久化</span></div>' +
        '<div class="arch-cols">' +
        '<div class="dbox' + (S.stateVer > 1 ? ' done' : '') + '"><span class="dbox-title">.agent/state.json（账本）</span><span class="dbox-sub mono">' + escHtml(S.stateText) + '</span><span class="dbox-sub">第 ' + S.stateVer + ' 版 · guest 在挂载面只读（EROFS），只能经 /state 写</span></div>' +
        '<div class="dbox' + (S.outLog ? ' done' : '') + '"><span class="dbox-title">out.log（工作产物）</span><span class="dbox-sub mono">' + fsOutLogHtml + '</span><span class="dbox-sub">不管是 API 写的还是沙箱写的，都存在这同一棵 COW 活树里</span></div>' +
        '<div class="dbox"><span class="dbox-title">工作区 w1 版本计数</span><span class="dbox-sub">generation = <b>' + S.gen + '</b>（每次成功提交 +1）</span><span class="dbox-sub">进程内累计被 kill 重启次数：' + S.daemonsKilled + '（已提交数据均恢复）</span></div>' +
        '</div>' +
        '<div class="drow" style="margin-top:8px">' +
        '<div class="dcol"><div class="dbox"><span class="dbox-title">出口 1：HTTP API v0</span><span class="dbox-sub">给 Agent / Runtime / sandboxd 控制面用</span></div></div>' +
        '<div class="dcol"><div class="dbox"><span class="dbox-title">出口 2：FUSE 投影 /run/agentfs/w1</span><span class="dbox-sub">导出给宿主机 virtiofsd 用（--shared-dir 指这里），不是最终目的本身</span></div></div>' +
        '</div></div>' +

        '<div class="arch-link">' + (S.vm === 'mounted' ? '▲ virtiofs 数据面：guest 读写 /workspace → virtiofsd 读写 FUSE 目录 → 落到上面同一个 FS 活树' : '⛁ 下方暂无活跃挂载通道 —— 上层的 HTTP API 依然照常工作') + '</div>' +

        /* 下层沙箱 */
        '<div class="' + vmBandCls + '">' +
        '<div class="arch-band-h"><span>下层：Sandbox / microVM —— 按需借来的计算临时工（算）</span>' + vmBadge + '</div>' +
        (S.vm === 'none'
          ? '<div class="dbox dim"><span class="dbox-title">（空）</span><span class="dbox-sub">没有沙箱在跑，FS 照样提供服务。预热池里的裸 VM 只是待命资源，不属于任何工作区。</span></div>'
          : '<div class="arch-cols">' +
            '<div class="dbox"><span class="dbox-title">/workspace（virtiofs 投影）</span><span class="dbox-sub">.agent/state.json → ' + escHtml(S.stateText) + '</span><span class="dbox-sub">out.log → ' + vmOutLogHtml + '</span></div>' +
            '<div class="dbox"><span class="dbox-title">rootfs 系统盘（临时）</span><span class="dbox-sub">Cloud Hypervisor microVM 本地盘；VM 一销毁就丢弃，<b>不是状态的家</b></span></div>' +
            '<div class="dbox"><span class="dbox-title">vsock + guest agent</span><span class="dbox-sub">只传 exec 命令与 stdout/exit code（控制通道），不传文件本体</span></div>' +
            '</div>') +
        '</div>' +
        '</div>' +

        /* 自由操作按钮 */
        '<div style="font-weight:700;font-size:13px;margin:10px 0 6px;">自由操作（随便点，观察中间 FS 怎么变、下层沙箱怎么来来去去）：</div>' +
        '<div class="arch-ctrls">' +
        '<button type="button" class="btn btn-ghost" data-free="api">API 改一次 /state（不开沙箱）</button>' +
        '<button type="button" class="btn btn-primary" data-free="vm">借沙箱挂载并跑 python</button>' +
        '<button type="button" class="btn btn-ghost" data-free="killvm">销毁沙箱 VM（看 FS 变没变）</button>' +
        '<button type="button" class="btn btn-ghost" data-free="killfs">kill -9 agentfsd 再重启</button>' +
        '</div>' +

        '<div class="callout callout-info" style="margin:8px 0 10px;"><div class="callout-title">' + escHtml(currentTitle || (activePreset ? activePresetTitle() : '当前观察')) + '</div>' + escHtml(S.note) + '</div>' +
        '<div class="dlabel">事件流水（最新在最上面；仅教学模拟，真实数字以代码与实测为准）：</div>' +
        '<div class="arch-log">' + S.logs.map(escHtml).join('\n\n') + '</div>';

      function activePresetTitle() {
        if (!activePreset || activePreset === 'free') return '';
        var arr = presets[activePreset];
        return arr[presetIdx] ? arr[presetIdx].title : '';
      }

      container.querySelectorAll('[data-preset]').forEach(function (b) {
        b.addEventListener('click', function () {
          var id = b.getAttribute('data-preset');
          if (activePreset === id) {
            presetIdx = (presetIdx + 1) % presets[id].length;
          } else {
            activePreset = id;
            presetIdx = 0;
          }
          var step = presets[id][presetIdx];
          step.run();
          currentTitle = step.title;
          render();
        });
      });
      container.querySelector('[data-act="reset"]').addEventListener('click', function () {
        activePreset = null;
        currentTitle = '';
        S = initialState();
        render();
      });
      container.querySelectorAll('[data-free]').forEach(function (b) {
        b.addEventListener('click', function () {
          activePreset = 'free';
          currentTitle = '';
          var k = b.getAttribute('data-free');
          if (k === 'api') apiWriteState('api');
          else if (k === 'vm') borrowVmAndRun();
          else if (k === 'killvm') destroyVm();
          else if (k === 'killfs') killRestartDaemon();
          render();
        });
      });
    }

    S = initialState();
    render();
    return sim;
  }

  function render(root, ctx) {
    root.innerHTML =
      '<header class="chapter-header">' +
      '<div class="kicker">开始之前 · 全景图（存算分离版）</div>' +
      '<h1>AgentFS 是独立持久的「Agent 状态本体」，沙箱只是按需借来的计算工人</h1>' +
      '<p class="lede">这一页先把<b>大图景</b>立对，再去钻代码。你要看清三件事：<b>为什么 FS 必须是主体而不是沙箱的附属文件夹？什么时候 Agent 直接走 API、什么时候才借沙箱挂载？我们后面要写的核心代码在大图里站在哪？</b></p>' +
      '<div class="chips">' +
      '<span class="chip">定位 <b>独立持久的 Agent 状态文件系统</b></span>' +
      '<span class="chip">一等入口 <b>HTTP API（像访问上下文）</b></span>' +
      '<span class="chip">计算投影 <b>FUSE → virtiofsd → /workspace</b></span>' +
      '<span class="chip">内部地基 <b>COW 不可变树 + SQLite 事务</b></span>' +
      '</div></header>';

    /* ---------- ① 理念宪法 ---------- */
    var s1 = T.section(root, '①', '先立四根柱子：我们的文件系统到底要做什么',
      '这四条是整套系统的「宪法」。后面每拆一个机制，都要问一句：它是在服务这四条，还是把它做成了一个普通目录树？');
    T.constitution(root);

    s1.innerHTML +=
      '<table class="simple-table">' +
      '<tr><th style="width:33%">容易走偏的窄化理解（普通 FS 视角）</th><th>我们的理念（存算分离视角）</th></tr>' +
      '<tr><td>「FS 就是沙箱里改代码用的目录树，主要帮人回滚和防逃逸。」</td><td><b>FS 是状态本体，沙箱是临时工。</b>状态先住在 FS 里、长久活着；沙箱只是需要算力时临时借来挂载它的计算资源。回滚/分叉/版本只是这个状态本体提供的能力，不是它的全部身份。</td></tr>' +
      '<tr><td>「HTTP 和 FUSE 就是两个平级入口，用哪个都行。」</td><td><b>主次分明：</b>HTTP API 面向 Agent / Runtime 的一等语义入口（不开沙箱、像访问上下文）；FUSE 是面向沙箱内 POSIX 程序的投影出口，让没改过的 Linux 命令也能读写同一份状态。</td></tr>' +
      '<tr><td>「底层是 SQLite 两张表，所以它本质是个 KV 存储/网盘。」</td><td><b>做的是上层文件系统抽象。</b>对上是命名空间、目录/文件元数据（mode/mtime）、软链接、原子 rename、COW 版本、跨平面一致性；SQLite 只是当前选的单机持久实现，可换 PostgreSQL 等后端。</td></tr>' +
      '<tr><td>「只读前缀和防逃逸就是一道防黑客的门禁。」</td><td><b>更是控制面与计算面的分权边界。</b>防路径逃逸是底线；<code>readonly_prefixes</code>（如 <code>.agent</code>）保证沙箱里干活的代码不能篡改自己的状态账本，账本只能由控制面走 <code>/state</code> + CAS 写。</td></tr>' +
      '</table>';

    /* ---------- ② 存算分离大图模拟器 ---------- */
    var s2 = T.section(root, '②', '存 / 算分离全景大图：亲手点一点，看「存」和「算」怎么分开',
      '先点「演示路径 A」或「演示路径 B」，再连续点同一个按钮播放后续步骤（按钮上会显示第几步/共几步），然后用下面的自由按钮随便折腾——重点试试「销毁沙箱 VM」和「kill -9 agentfsd 再重启」，看中间的 FS 怎么反应。');

    var simWrap = document.createElement('div');
    s2.appendChild(simWrap);
    createArchSim(simWrap);

    T.callout(s2, 'success', '两条路径对照，把理念记死',
      '<b>路径 A（纯 API，不开沙箱）：</b>Agent 读写文件、更新 <code>/state</code>、克隆分叉——全程 0 台 microVM。这是「像访问上下文一样访问文件」的日常。<br>' +
      '<b>路径 B（借沙箱跑代码）：</b>只有当必须执行 <code>python app.py</code> 这类命令时才借一台 microVM，通过 <code>virtiofsd → FUSE</code> 把 FS 的同一个工作区投影成 <code>/workspace</code>。产物写回 FS 活树，<b>沙箱用完即毁，状态留在 FS</b>。');

    /* ---------- ③ 三种生命周期 ---------- */
    var s3 = T.section(root, '③', '三种生命周期解耦：谁死了，谁还活着？',
      '「独立存在」不是一句口号，而是三张不同的命：Workspace 的命、agentfsd 进程的命、microVM 的命。把这三者分开看，才不会把文件系统做成沙箱的附属品。');

    s3.innerHTML +=
      '<table class="simple-table">' +
      '<tr><th>主体</th><th>怎么出生 / 怎么没</th><th>它没了，其他两个受什么影响</th><th>已验证的真实代码边界（不吹过头）</th></tr>' +
      '<tr><td><b>Workspace w1</b><br>（逻辑状态空间）</td><td>由 API 创建（<code>POST /v1/workspaces</code>）或 Clone；由删除请求移除；<b>跟沙箱开不开机无关</b>。</td><td>删掉 w1 后：FUSE 下 <code>/run/agentfs/w1</code> 目录动态消失；已挂载 guest 再访问会拿不到；但它的 clone 因共享不可变对象仍可读（当前无 GC）。</td><td><b>注意职责分层：</b>「被挂载时拒绝删除（409 <code>workspace_in_use</code>）」目前是 <b>sandboxd 层</b>拦的（<code>../agent_sandbox/internal/httpapi/httpapi.go:175</code>），不是 <code>agentfsd</code> 自己知道谁挂了它。若客户端绕过 sandboxd 直接调 agentfs 的 <code>DELETE /v1/workspaces/{id}</code>，会绕过这层保护（联调报告 §7.7 标为未测边界）。</td></tr>' +
      '<tr><td><b>agentfsd 进程</b><br>（FS 服务守护进程）</td><td>独立启动的 Go 进程（<code>cmd/agentfsd/main.go</code>），监听 HTTP、可选挂载全局 FUSE。</td><td><code>kill -9</code> 后已提交数据不丢，重启从 SQLite 恢复。但正在挂载它的 microVM 会断掉底层 FUSE 通道。</td><td>存储层 <code>crash_test.go</code>（子进程硬杀恢复）与沙箱联调中的优雅停机恢复已验证；但「agentfsd 被杀重启时已挂载 guest 自动恢复」<b>未实现也未验证</b>（联调报告 §7.8：guest 大概率 I/O 错误，沙箱无自动重挂）。</td></tr>' +
      '<tr><td><b>microVM / 沙箱</b><br>（计算临时工）</td><td>预热池提前拉起的裸机或热视图 VM；用完 Detach、归还或销毁。</td><td><b>它的生死完全不影响 Workspace 和 FS 里已提交的数据。</b>rootfs 本地盘丢了也无所谓，因为工作区不在 rootfs 里。</td><td>沙箱本地模式数据在宿主机 <code>data/workspaces/&lt;id&gt;</code>；FS 模式（<code>-fs-url</code>）下 <code>sandboxd</code> 通过 <code>internal/fsclient</code> 走 HTTP，virtiofsd 共享 <code>&lt;mount-root&gt;/&lt;wsID&gt;</code>（<code>../agent_sandbox/internal/app/app.go:71,105-107</code>）。</td></tr>' +
      '</table>';

    T.ideaBox(s3, {
      pillar: '支柱 1 & 4 · 存算解耦 + 控制面/计算面分工',
      why: 'Workspace 的生命周期不再绑在 VM 上：一个工作区可以先被纯 API 写入初始材料，挂进 A 沙箱跑一半，销毁 A 后隔一小时再挂进 B 沙箱继续跑，或者同时克隆出 w2 让另一台沙箱并行试错。',
      without: '只用沙箱本地目录时，工作区就是宿主机上某个目录；克隆靠 <code>copyDir</code> 整目录拷贝（<code>../agent_sandbox/internal/workspace/workspace.go:542</code>，跳过软链接、权限写死 0644、丢 mtime）；跨机器移动工作区更是要整套搬目录。'
    });

    /* ---------- ④ 代码内部五层（原图保留并放到正确位置） ---------- */
    var s4 = T.section(root, '④', '钻进 AgentFS 内部：代码实现的五层调用栈',
      '注意：下面这张图回答的是「代码怎么调用」，不是「系统在架构里的位置」。记住刚才的大图：先有独立的 FS 状态本体，才有这些内部零件。');

    T.stepper(s4, {
      title: '分层走一遍：一次写请求在代码里穿过哪五层（5 步）',
      note: '对应 pkg/httpapi、pkg/fsfuse、pkg/core、pkg/storage、SQLite',
      steps: [
        { label: '使用者', title: '第 1 层 · 使用者：两种角色，两种优先路径', html: '<p><b>角色 A（首选 API）：</b>Agent / 未来 Runtime 直接发 <code>PUT /v1/workspaces/{ws}/file?path=src/main.go</code>，不开沙箱。<br><b>角色 B（计算投影）：</b>沙箱里的 Linux 命令执行 <code>echo hi &gt; /workspace/src/main.go</code>，请求经 guest virtiofs → virtiofsd → 宿主机 FUSE 到达 AgentFS。</p>' + layerStack(0) },
        { label: '入口/投影层', title: '第 2 层 · 入口与投影：HTTP 参数校验 / FUSE 回调翻译', html: '<p>HTTP 入口（<code>pkg/httpapi</code>）按路径前缀 <code>/v1/workspaces</code> 分发，限制请求体大小，把 <code>If-Match</code> 等头传给 core；FUSE 入口（<code>pkg/fsfuse</code>）把内核的 Lookup/Getattr/Read/Write 回调翻译成 core 调用，并把业务错误映射成 errno（如只读前缀映射成 <code>EROFS</code>）。两层都不直接碰 SQL。</p>' + layerStack(1) },
        { label: '能力层 core', title: '第 3 层 · 能力层 core：路径边界 + COW 树 + 版本与事务编排', html: '<p>先 <code>NormPath</code> / <code>resolvePath</code> 把路径约束在工作区内并解析软链接；检查 <code>readonly_prefixes</code> 和 <code>If-Match</code>；对内容算哈希；用 <code>mutateParent</code> 只复制路径上的目录节点得到新树；最后把 blob、tree、commit、meta 和分支头放进同一个事务提交，原子替换内存 root。</p>' + layerStack(2) },
        { label: '存储层 storage', title: '第 4 层 · 存储接口层 storage：5 个方法、一个事务、ns 边界', html: '<p><code>WithTx(ns, fn)</code> 拿进程内 <code>writeMu</code> 并 <code>BEGIN</code>；<code>PutObject</code> 写不可变对象；<code>CASBranch</code> 用 <code>WHERE head=旧值</code> 条件更新分支头；任何一步失败整体回滚。接口只有 5 个核心操作且事务限定单 <code>ns</code>，这是为了把上层文件语义和底层 SQLite 解耦（未来换 PostgreSQL 不用改 core）。</p>' + layerStack(3) },
        { label: '持久化', title: '第 5 层 · 持久化实现：SQLite WAL + synchronous=FULL', html: '<p><code>objects(ns, hash, kind, data)</code> 按内容哈希存 blob/tree/commit/meta；<code>branches(ns, name, head)</code> 记录每个工作区当前分支头指向哪个 commit。WAL + <code>synchronous=FULL</code> 保证 COMMIT 返回即落盘。再次强调：这是「怎么存得稳」的底层答案，不是 AgentFS 的对外身份。</p>' + layerStack(4) }
      ]
    });

    /* ---------- ⑤ 能力地图（改造前后 + 理念列） ---------- */
    var s5 = T.section(root, '⑤', '改造前后与能力地图：每个能力服务哪条理念、去哪学',
      '对照「沙箱原来的本地目录模式」看每一项改造的意义。状态列只链接已经做好的页面；标「待更新」的章节还没有页面，不做假链接。');

    s5.innerHTML +=
      '<div class="callout callout-info"><div class="callout-title">改造的真实参照系</div>' +
      'AgentFS 不是在 ovnfs 上打补丁，而是新写的独立服务，用来替换沙箱原来的「本地目录工作区」抽象。沙箱仓库已预留 FS 模式：<code>sandboxd -fs-url &lt;agentfs地址&gt; -mount-root &lt;FUSE根目录&gt;</code>（<code>../agent_sandbox/cmd/sandboxd/main.go:54-55</code>）。2026-12-30 已在裸机 KVM 服务器上完成联调（详见 <a href="#/ch0">第 0 章</a> 的现状边界）。</div>' +
      '<table class="simple-table">' +
      '<tr><th>改造点</th><th>改造前：沙箱本地目录模式</th><th>改造后：AgentFS 外部 FS 模式</th><th>服务哪条理念</th><th>去哪学 / 亲手做</th></tr>' +
      '<tr><td>状态存哪</td><td>宿主机 <code>data/workspaces/&lt;id&gt;</code> 普通目录</td><td>独立 <code>agentfsd</code> + SQLite（WAL/FULL）+ 内存 COW 活树；<code>kill -9</code> 重启可恢复</td><td>存是存，算是算</td><td><a href="#/ch1">第 1 章</a>（已可学）</td></tr>' +
      '<tr><td>不开沙箱访问</td><td>要走 sandboxd 工作区文件接口或碰宿主机目录</td><td>13 组 HTTP API v0：直接读写文件、列目录、clone、<code>/state</code> CAS/merge-patch</td><td>访问像上下文</td><td>第 5 章（待更新）· <a href="#/ch1">第 1 章</a>事务基础</td></tr>' +
      '<tr><td>并发与版本</td><td>只有 <code>state.json</code> 有 ETag，且本地挂载下 guest 可绕过直接改</td><td>所有文件 ETag（内容 SHA-256）+ generation；条件写冲突返回 <b>409</b> 与 <code>current_etag</code>；<code>/state</code> 服务端原子 merge-patch</td><td>跨面共享不互相覆盖</td><td>第 3 章（待更新）</td></tr>' +
      '<tr><td><code>.agent</code> 分权</td><td>本地目录模式下 guest 可直接改写账本</td><td><code>readonly_prefixes</code>：通用写/删/移 403 <code>readonly_prefix</code>，FUSE 返回 <code>EROFS</code>；仅 <code>/state</code> 走 CAS 豁免</td><td>控制面/计算面分权</td><td>第 3、6 章（待更新）· KVM 已联调验证</td></tr>' +
      '<tr><td>克隆分叉</td><td><code>copyDir</code> 全量复制，丢可执行位/mtime、跳过软链接</td><td>O(1) COW Clone（复用源树根 + <code>ObjectNS</code> 读回退），保留权限/mtime；代价是暂无 GC</td><td>零成本试错分叉</td><td>第 4 章（待更新）· 第 1 章 ns 部分</td></tr>' +
      '<tr><td>挂进沙箱</td><td>本地真实目录直接给 virtiofsd</td><td>全局 FUSE <code>/run/agentfs/&lt;ws_id&gt;</code>（TTL=0 + DIRECT_IO）→ virtiofsd <code>--cache=never</code> → guest <code>/workspace</code></td><td>状态投影给临时算力</td><td>第 6、8 章（待更新）· KVM 已联调验证</td></tr>' +
      '<tr><td>路径与软链接边界</td><td>软链接可直接指向宿主机路径；路径靠 OS 目录解析</td><td><code>NormPath</code> + 虚拟软链接解析（40 次上限）+ FUSE <code>Readlink</code> 改写为包含式相对路径</td><td>多工作区安全隔离底线</td><td><a href="#/lab01">Lab 1</a>（现在就能写）</td></tr>' +
      '<tr><td>尚未补齐的合同缺口</td><td colspan="2">对照 <code>FILESYSTEM_REQUIREMENTS.md</code>：HTTP 尚无 Snapshot/Restore、Range 读取、Append 端点；<code>DELETE/MOVE</code> 尚未接 <code>If-Match</code>（FR-4.4）；无 GC（FR-5.4）；FR-7.3 延迟缺统计级基准。</td><td>诚实面对单人砍掉的范围</td><td><a href="#/ch0">第 0 章</a>现状边界</td></tr>' +
      '</table>';

    /* ---------- ⑥ 为什么这样拆 & 怎么用 ---------- */
    var s6 = T.section(root, '⑥', '为什么从 ovnfs 走到自研 AgentFS？为什么先写 Lab 1？',
      '两个最常见的疑问一次说清。');

    T.compare(s6, {
      title: '一句话定位对比：ovnfs vs AgentFS（详细代码对比见第 0 章）',
      intro: '两者不是「谁淘汰谁」，而是抽象起点不同。详细五栏对比（含真实代码行号）在<a href="#/ch0">第 0 章对比实验室</a>。',
      dimensions: ['解决什么问题', '状态依附于谁', '主要使用方式', '为什么选 / 不选'],
      options: [
        {
          name: 'ovnfs（只读参考）', tag: 'checkout / land 工作流',
          cells: [
            '给已有文件夹或 git 仓库开隔离 checkout，改完做 diff / apply / land。',
            '天然依附于某个已存在的宿主机源目录或 git 仓库及其提交语义。',
            '跨平台挂载（Linux FUSE / macOS NFS / Windows SMB），git 对象与 pack 存储。',
            '当你要围绕现有代码库做分支试改再合回时很合适；但它不是一个「脱离源目录、脱离沙箱独立存在的 HTTP 状态文件系统」。'
          ]
        },
        {
          name: 'AgentFS（本项目）', current: true, tag: '存算分离的状态本体',
          cells: [
            '做 Agent 的长期状态层：工作区独立创建/克隆/版本化，既能 API 直连也能投影进临时沙箱。',
            '<b>不依附</b>于任何源目录、git 仓库或沙箱生命周期；自己就是持久事实来源（SQLite + 不可变对象）。',
            '<b>HTTP API 一等直连</b> + Linux 全局 FUSE 投影（供 virtiofsd 导出给 microVM）。',
            '把存算分离贯彻到文件系统层；单人可维护、按需砍功能（如 v1 暂无 GC），但架构主轴完整。'
          ]
        }
      ]
    });

    T.ideaBox(s6, {
      pillar: 'Lab 1 为什么先写 COW 树与路径解析',
      why: '你在 Lab 1 写的 <code>WithEntry / WithoutEntry / MutateParent</code> 是「零成本克隆分叉、拍快照不改旧状态」的发动机；<code>NormPath / ResolvePath</code> 则保证无论请求从 HTTP API 还是沙箱挂载进来，都只在这一方工作区的命名空间里活动。',
      without: '如果每次改文件都深拷贝整棵树、或者路径/软链接能逃出工作区，那么「多租户共享一套独立 FS」「随时开分支试错」「跨平面安全挂载」这三件事全都不成立。'
    });

    T.footer(root, ctx, {
      nextHref: '#/ch0', nextLabel: '第 0 章 · 里程碑与现状边界',
      note: '建议顺序：全景图（本页）→ 第 0 章（M0–M4 里程碑与真实验证边界）→ 第 1 章（存储层）+ Lab 1。'
    });
  }

  T.registerChapter({
    id: 'map',
    navTitle: '全景图 · 先看这里',
    navSub: '存算分离定位 · 生命周期解耦 · 能力地图',
    render: render
  });
})();
