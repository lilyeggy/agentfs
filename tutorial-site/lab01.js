(function () {
  'use strict';
  var T = window.TUTORIAL;
  var OUT_KEY = 'agentfs-lab01-output-v1';

  function render(root, ctx) {
    root.innerHTML =
      '<header class="chapter-header">' +
      '<div class="kicker">Lab 1 · 对应第 1 章（并预告第 2 章）</div>' +
      '<h1>亲手实现：COW 目录树与防逃逸路径解析</h1>' +
      '<p class="lede">目标不是「让测试变绿」而已，而是亲手写出支撑「文件系统抽象」的两个核心机制：<b>不可变树的路径复制</b>（旧版本永不被改，所以零成本分支、回滚、O(1) clone 才成立）和<b>限定在 namespace 内的虚拟路径解析</b>（把 Agent 看到的世界收敛在这个工作区的命名空间里，而不是宿主机的目录树）。测试、benchmark、故事演示都已就绪，你只写 5 个函数。</p>' +
      '<div class="chips">' +
      '<span class="chip">目录 <b>exercises/lab01/</b></span>' +
      '<span class="chip">平台 <b>Windows 可跑（独立 Go module）</b></span>' +
      '<span class="chip">测试 <b>13 个（含 -race 并发测试）</b></span>' +
      '<span class="chip">Benchmark <b>3 个</b></span>' +
      '</div></header>';

    var hero = document.createElement('div');
    hero.className = 'lab-hero';
    hero.innerHTML = '<b>规则：</b>只改 <code>exercises/lab01/tree.go</code> 和 <code>exercises/lab01/path.go</code> 里的 TODO 函数；不要改 <code>*_test.go</code>（那是裁判）；不要动 <code>pkg/</code> 主代码。写完先自己跑测试，再把输出贴到页面底部，我会逐行 review；有错我会先讲原因和反例，让你自己改。';
    root.appendChild(hero);

    T.capability(root, {
      name: '不可变目录树（COW）+ 防逃逸的虚拟路径解析',
      story: 'Agent 通过 HTTP 或 FUSE 写一个文件、读一个路径。它可能传 <code>../../etc/passwd</code>，工作区里也可能有软链接指向 <code>/etc/passwd</code>；同时旧快照必须原样保留，写新版本不能把整棵树复制一遍。',
      io: '输入：旧树根 + 路径 / 新条目 → 输出：新树根（旧树根完全不变）或「规范路径 + 目标条目 / 错误」。',
      invariants: [
        '写操作<b>永不修改</b>传入的旧树和旧 <code>*Entry</code>：旧快照、并发读者始终看到旧版本',
        '只复制路径上经过的目录节点，兄弟子树共享同一个指针（O(路径深度)，不是 O(整棵树)）',
        '任何路径解析结果都在工作区内：<code>..</code> 在根截断，绝对软链接目标从工作区根重新开始，软链接展开超过 40 次报错',
        '路径中段不是目录返回 <code>ErrInvalidPath</code>；最终目标不存在不算错（返回规范路径 + nil 条目）'
      ],
      where: '真实代码：<code>pkg/core/tree.go</code> 的 <code>withEntry</code>（L61-65）、<code>withoutEntry</code>（L67-71）、<code>resolvePath</code>（L186）、<code>mutateParent</code>（L279-316）；<code>pkg/core/path.go</code> 的 <code>NormPath</code>（L19）。调用方如 <code>pkg/core/file.go</code> 的写文件流程（L203 <code>NormPath</code> → L214 <code>resolvePath</code> → L343 <code>mutateParent</code>）。',
      lab: '就是本 Lab：<code>tree.go</code> 和 <code>path.go</code> 里的 5 个 TODO 函数。做完后跑 <code>go run ./cmd/demo</code>，能亲眼看到「旧版本不变、docs 子树复用、软链接逃不出去」。'
    });

    T.ideaBox(root, {
      pillar: '回扣第 3 条理念 · 文件系统抽象：分支试错与命名空间边界',
      why: 'Agent 做事经常要「分岔试错」：同一个任务拉出两条路线，一条在临时沙箱里跑坏了就丢掉，好路线留下。COW 不可变树让每次修改只复制路径上的几个目录节点，旧版本零拷贝保留——所以回滚、clone 才便宜到可以随便用。而限定在 workspace 内的路径解析（虚拟根、软链接改写）则是给「不同任务/不同 Agent 共享一套 FS」划清命名空间边界，让上面一层看到的始终是「一个文件系统」，而不是宿主机裸目录。',
      without: '如果没有 COW 树，每次给 Agent 开分支或做回滚就得 <code>copyDir</code> 整目录甚至另起一台沙箱拷环境，版本一多又慢又占盘；如果没有虚拟根路径收敛，Agent 传入的相对路径或软链接就可能越过工作区边界碰到其他任务或宿主机文件。'
    });

    /* ---------- 1. 任务 ---------- */
    var s1 = T.section(root, '①', '你要实现的 5 个函数', '骨架里给了 <code>NewTree</code>、<code>Lookup</code>、<code>Names</code>、<code>clone</code>、<code>treeAt</code>、<code>lookupParts</code> 作为辅助，其余 5 个留给你。');
    var grid = document.createElement('div');
    grid.className = 'func-grid';
    [
      ['(*Tree).WithEntry', 'tree.go', '返回包含新 entry 的新树，绝不修改原树；未触碰的 entry 保持原指针（结构共享）。'],
      ['(*Tree).WithoutEntry', 'tree.go', '返回删除了指定名字的新树，绝不修改原树；删除不存在的名字也要返回新树。'],
      ['MutateParent', 'tree.go', '沿 dirParts 递归复制路径上的目录节点；只复制路径、共享兄弟子树；缺失目录按 create 决定新建 0755 或返回 ErrNotFound；复制祖先 Entry 时刷新 Mtime、保留 Mode。'],
      ['NormPath', 'path.go', '用户输入路径归一化：去前导斜杠、path.Clean、拒绝 NUL、拒绝任何逃出根目录的 ".."，根返回 ""。'],
      ['ResolvePath', 'path.go', '虚拟路径解析：中间软链接必跟随、末尾软链接按 followFinal；绝对目标从 workspace 根重启；".." 在根截断；最多展开 40 次软链接（第 41 次返回 ErrTooManySymlinks）；路径中段不是目录返回 ErrInvalidPath；不存在不算错（返回 canonical + nil entry）。']
    ].forEach(function (f) {
      var d = document.createElement('div');
      d.className = 'func-card';
      d.innerHTML = '<div class="fn-name">' + T.esc(f[0]) + '</div><div class="fn-file">' + T.esc(f[1]) + '</div><p>' + f[2] + '</p>';
      grid.appendChild(d);
    });
    s1.appendChild(grid);

    T.callout(s1, 'info', '建议顺序（三个检查点，做完一个就跑一次测试）', '不要 5 个函数一起写。按下面的检查点逐个来：每个检查点只跑对应的测试，全绿了再进下一个；最后跑 <code>go run ./cmd/demo</code> 看能力真的生效。');

    var cp = document.createElement('table');
    cp.className = 'simple-table';
    cp.innerHTML =
      '<tr><th>检查点</th><th>写什么</th><th>跑哪条命令验收</th><th>通过后你应该能说出</th></tr>' +
      '<tr><td><b>A · 不可变树</b></td><td><code>WithEntry</code>、<code>WithoutEntry</code></td><td><code>go test -count=1 -run \'TestWithEntryCOW|TestWithoutEntryCOW\' ./...</code></td><td>「每次修改都返回新树，旧树和未触碰的条目指针原封不动」</td></tr>' +
      '<tr><td><b>B · COW 路径复制</b></td><td><code>MutateParent</code></td><td><code>go test -count=1 -run \'TestMutateParent|TestCOWConcurrent\' ./...</code></td><td>「只复制路径上的目录节点，兄弟子树共享；修改 entry 前先复制 <code>*e</code>」</td></tr>' +
      '<tr><td><b>C · 路径安全</b></td><td><code>NormPath</code>、<code>ResolvePath</code></td><td><code>go test -count=1 -run \'TestNormPath|TestResolvePath\' ./...</code></td><td>「.. 在根截断、绝对软链接目标从根重启、最多展开 40 次、路径中段不是目录报错」</td></tr>' +
      '<tr><td><b>终点</b></td><td>5 个全部完成</td><td><code>go test -count=1 -race ./...</code> + <code>go run ./cmd/demo</code> + benchmark</td><td>13 个测试全绿；demo 打印「旧版本不变、docs 复用、逃逸被拦」；COW 比深拷贝快约两个数量级</td></tr>';
    s1.appendChild(cp);

    /* ---------- 2. 怎么跑 ---------- */
    var s2 = T.section(root, '②', '怎么跑测试、故事演示与 benchmark', '本机系统 PATH 没有 Go，需要临时把工具链加进 PATH。以下命令在 Git Bash 下执行。');

    T.codeCard(s2, {
      path: 'exercises/lab01', lines: 'Git Bash（Windows）', title: '测试与演示命令（默认展开）', open: true,
      code: `cd "C:/Users/123/Desktop/自学/agent_fs/agentfs/exercises/lab01"
export PATH="/c/Users/123/AppData/Local/Temp/go-toolchain-win/go/bin:$PATH"

go vet ./...
go test -count=1 ./...                 # 全部 13 个测试
go test -count=1 -race ./...           # 竞态检测
go run ./cmd/demo                      # 故事演示：版本共享 + 路径安全
go test -run '^$' -bench=. -benchmem ./...   # benchmark`,
      note: '刚拿到骨架时测试会失败（TODO panic 或返回 TODO error），<code>go run ./cmd/demo</code> 会打印「✗ 还有函数没实现」后退出，这是预期的。全部实现后应为 13 个测试 PASS（<code>-race</code> 也通过），demo 跑完整故事，benchmark 输出三行数据。'
    });

    T.callout(s2, 'warn', '如果 Go 工具链不见了', '工具链在 <code>C:\\Users\\123\\AppData\\Local\\Temp\\go-toolchain-win\\go\\bin</code>（Temp 目录可能被清理）。如果 <code>go.exe</code> 不存在，告诉我，我会重新从 Go 官方下载解压到持久目录并更新教程里的路径。');

    var demoDesc = document.createElement('div');
    demoDesc.className = 'subsection';
    demoDesc.innerHTML = '<h3>故事演示：<code>go run ./cmd/demo</code> 会给你看什么</h3>' +
      '<div class="sub-desc"><code>exercises/lab01/cmd/demo/main.go</code> 用你写的 5 个函数演一遍真实场景：建工作区 → 拍快照 v1 → 改 <code>src/main.go</code> 得到 v2 → 检查 <code>docs</code> 子树是否复用 → 在 v2 里删除文件得到 v3 → 验证 v1/v2 不受影响 → 用 <code>../</code> 和软链接尝试逃逸。下面是参考实现的真实输出（Windows · Go 1.27.5，在临时副本上运行）：</div>' +
      '<div class="term">[3] v1 与 v2 的共享情况（COW 是否生效）：\n' +
      '    docs 子树被复用（同一个 *Entry 指针）：true\n' +
      '    src  目录被复制（新的 *Entry 指针）：  true\n' +
      '    v1 的 src/main.go 内容仍是：          main-v1\n' +
      '    v2 的 src/main.go 内容已是：          main-v2\n\n' +
      '[4] 在 v2 里删除 src/main.go 得到 v3：\n' +
      '    v3 里 src/main.go 存在？               false\n' +
      '    v1 里 src/main.go 还在？               true（内容 main-v1）\n' +
      '    v2 里 src/main.go 还在？               true（内容 main-v2）\n\n' +
      '[5] 路径安全（边界）：\n' +
      '    NormPath("../secret.txt") 被拒绝？     true（invalid path: path escapes workspace root: ../secret.txt）\n' +
      '    passwd-link -> /etc/passwd 解析为：    "etc/passwd"（内容 workspace-only）\n' +
      '    ../../../../etc/passwd 解析为：        "etc/passwd"（内容 workspace-only）\n' +
      '    软链接循环 loop-a -> loop-b -> loop-a： true（too many levels of symbolic links: loop-a）</div>' +
      '<div class="dnote">demo 只调用你实现的导出函数，不改任何测试；如果它报错，先看是哪个函数还没写。</div>';
    s2.appendChild(demoDesc);

    var tbl = document.createElement('table');
    tbl.className = 'simple-table';
    tbl.innerHTML =
      '<tr><th>测试文件</th><th>测试函数</th><th>它抓什么错</th></tr>' +
      '<tr><td rowspan="8"><code>tree_test.go</code></td><td><code>TestWithEntryCOW</code></td><td>是否修改原树、未触碰 entry 是否保持指针共享、覆盖写是否保留旧树</td></tr>' +
      '<tr><td><code>TestWithoutEntryCOW</code></td><td>删除是否修改原树、删不存在的名字是否安全</td></tr>' +
      '<tr><td><code>TestMutateParentDeepCOW</code></td><td>深路径只复制路径节点、兄弟子树共享、祖先 mtime 刷新、mode/字段保留</td></tr>' +
      '<tr><td><code>TestMutateParentRoot</code></td><td>dirParts 为空时直接调用 fn(root)</td></tr>' +
      '<tr><td><code>TestMutateParentCreatesMissingDirs</code></td><td>create=true 自动建 0755 目录链；create=false 返回 ErrNotFound</td></tr>' +
      '<tr><td><code>TestMutateParentErrors</code></td><td>父组件是文件/软链接 → ErrInvalidPath；fn 错误原样返回</td></tr>' +
      '<tr><td><code>TestMutateParentCopyEntryKeepsOriginal</code></td><td>修改 entry 前必须先复制 <code>*e</code>，不能原地改共享指针</td></tr>' +
      '<tr><td><code>TestCOWConcurrentReadersSeeOldRoot</code></td><td>8 个读者并发读旧 root，写者连续生成 200 个新 root；配合 <code>-race</code> 抓原地修改</td></tr>' +
      '<tr><td rowspan="5"><code>path_test.go</code></td><td><code>TestNormPath</code></td><td>归一化、前导斜杠、NUL、<code>..</code> 逃逸（含 <code>a/../../b</code>）</td></tr>' +
      '<tr><td><code>TestResolvePathBasic</code></td><td>普通路径、缺失路径（nil entry 不算错）、穿过普通文件报错、<code>.</code>/<code>..</code>/空组件</td></tr>' +
      '<tr><td><code>TestResolvePathSymlinks</code></td><td>末尾软链接跟随规则、中间软链接必跟随、相对目标、链式软链接、悬空链接、空目标</td></tr>' +
      '<tr><td><code>TestResolvePathSymlinkLoop</code></td><td>自环/互环；<b>边界</b>：40 次展开通过、41 次返回 ErrTooManySymlinks；followFinal=false 不展开末尾链接</td></tr>' +
      '<tr><td><code>TestResolvePathContainment</code></td><td>绝对目标 <code>/etc/passwd</code> 重定向到 workspace 内 <code>etc/passwd</code>；<code>../../../../etc/passwd</code> 在根截断；结果绝不以 <code>/</code> 开头或含 <code>..</code></td></tr>';
    s2.appendChild(tbl);

    /* ---------- 3. benchmark ---------- */
    var s3 = T.section(root, '③', 'Benchmark：COW 路径复制 vs 深拷贝整棵树', 'benchmark 由我写好：树深 5 层、每层 4 个兄弟目录（共 1365 个目录），每次只修改最深层的一个文件。');

    var bt = document.createElement('table');
    bt.className = 'simple-table';
    bt.innerHTML =
      '<tr><th>Benchmark</th><th>做了什么</th><th>参考实现实测（Windows · i7-11700 · Go 1.27.5）</th></tr>' +
      '<tr><td><code>BenchmarkMutateParentCOW</code></td><td>只复制路径上的 5 个目录节点</td><td><b>1879 ns/op · 2064 B/op · 23 allocs/op</b></td></tr>' +
      '<tr><td><code>BenchmarkMutateParentDeepCopy</code></td><td>朴素基线：复制整棵 1365 目录的树</td><td><b>393130 ns/op · 622507 B/op · 6824 allocs/op</b></td></tr>' +
      '<tr><td><code>BenchmarkResolvePath</code></td><td>解析 <code>dirlink/inner.txt</code>（跨一个软链接）</td><td><b>184.5 ns/op · 96 B/op · 4 allocs/op</b></td></tr>';
    s3.appendChild(bt);
    T.callout(s3, 'info', '数据口径', '以上是教练用<b>参考实现</b>在临时副本上真实跑出的结果（命令：<code>go test -run \'^$\' -bench=. -benchmem -benchtime=200x ./...</code>）。你的实现只要思路对，数量级应该接近；机器不同数字会变，重点看 <b>ns/op 与 allocs/op 的比例</b>（约 200 倍时间差、约 300 倍分配次数差）。如果你写成了原地修改或每次深拷贝，这里会立刻暴露。');

    /* ---------- 4. hints ---------- */
    var s4 = T.section(root, '④', '三级提示（默认全部折叠）', '先自己写。卡住超过 10 分钟再看 L1；L3 是完整参考实现，点开前请确认你真的想好了。');

    T.hints(s4, [
      {
        level: 'L1', title: '思路方向：五个函数分别在考什么',
        html:
          '<ul>' +
          '<li><b>WithEntry / WithoutEntry：</b>先 <code>clone()</code> 得到新 map，再写入或 <code>delete</code>；永远不要碰原 <code>t.entries</code>。</li>' +
          '<li><b>MutateParent：</b>递归函数。参数是「当前目录树 + 剩余路径组件」。空组件时调用 <code>fn(t)</code>；否则先复制当前树，再处理第一个组件：已存在就递归进它的 <code>Dir</code>，把返回的子节点装进<b>复制后的 Entry</b>（<code>ce := *e</code>）并刷新 <code>ce.Mtime = now</code>；不存在时看 <code>create</code>。</li>' +
          '<li><b>NormPath：</b>先拒绝 NUL；<code>strings.TrimLeft(rel, "/")</code> 后交给 <code>path.Clean</code>；<code>"."</code> 变 <code>""</code>；以 <code>".."</code> 开头或等于 <code>".."</code> 的一律拒绝。</li>' +
          '<li><b>ResolvePath：</b>维护两个切片：<code>queue</code>（待处理组件）和 <code>resolved</code>（已解析的规范组件）。逐个弹出处理；遇到软链接且需要跟随（中间组件或 followFinal）时，把目标组件<b>插到队列最前面</b>，绝对目标先清空 <code>resolved</code>；计数超过 40 就报错。</li>' +
          '</ul>'
      },
      {
        level: 'L2', title: '关键步骤伪代码 / 易错点',
        html:
          '<p><b>MutateParent 伪代码：</b></p>' +
          '<pre><code>if len(dirParts) == 0 { return fn(t) }\nname := dirParts[0]\nnt := t.clone()\nif e, ok := t.entries[name]; ok {\n    if e.Type != TypeDir || e.Dir == nil { return ErrInvalidPath }\n    child, err := MutateParent(e.Dir, dirParts[1:], now, create, fn)\n    if err != nil { return nil, err }\n    ce := *e            // 必须复制 Entry！\n    ce.Dir = child\n    ce.Mtime = now\n    nt.entries[name] = &ce\n    return nt, nil\n}\nif !create { return ErrNotFound }\nnewDir := NewTree()\nchild, err := MutateParent(newDir, dirParts[1:], now, create, fn)\nif err != nil { return nil, err }\nnt.entries[name] = &Entry{Name: name, Type: TypeDir, Mode: 0o755, Mtime: now, Dir: child}\nreturn nt, nil</code></pre>' +
          '<p><b>ResolvePath 伪代码：</b></p>' +
          '<pre><code>queue := split(rel); resolved := []string{}\nfor len(queue) &gt; 0 {\n    comp := pop(queue)\n    if comp == "" || comp == "." { continue }\n    if comp == ".." { pop(resolved); continue }\n    cur, ok := treeAt(root, resolved)\n    if !ok { appendRemaining(comp); break }\n    e, ok := cur.entries[comp]\n    if !ok { appendRemaining(comp); break }\n    isFinal := no non-empty/non-"." components left in queue\n    if e.Type == TypeSymlink &amp;&amp; (followFinal || !isFinal) {\n        expansions++\n        if expansions &gt; 40 { return ErrTooManySymlinks }\n        if e.LinkTarget == "" { return "", nil, nil }\n        if strings.HasPrefix(e.LinkTarget, "/") { resolved = resolved[:0] }\n        queue = append(split(e.LinkTarget), queue...)\n        continue\n    }\n    resolved = append(resolved, comp)\n    if !isFinal &amp;&amp; e.Type != TypeDir { return ErrInvalidPath }\n}\ncanonical = join(resolved); e = lookupParts(root, resolved)\nreturn canonical, e, nil</code></pre>' +
          '<p><b>最容易踩的坑：</b></p>' +
          '<ul>' +
          '<li>直接改 <code>e.Dir = child</code> 或 <code>e.Mtime = now</code>：原树被改，<code>TestMutateParentDeepCOW</code> 与 <code>-race</code> 并发测试会抓你。</li>' +
          '<li><code>WithEntry</code> 覆盖已有名字时忘了先 clone：原 map 被改。</li>' +
          '<li><code>..</code> 在根目录时：<code>resolved</code> 为空就直接忽略，不要 panic 或留下空组件。</li>' +
          '<li>把「目标不存在」当错误：<code>ResolvePath</code> 找不到最终 entry 时返回 <code>(canonical, nil, nil)</code>。</li>' +
          '<li><code>isFinal</code> 判断：队列里只剩 <code>""</code> 或 <code>"."</code> 仍算 final；但只剩 <code>".."</code> 不算 final（所以 <code>link/..</code> 会把文件当目录而报错）。</li>' +
          '<li>软链接展开计数：40 次通过、第 41 次失败，写 <code>&gt; 40</code> 而不是 <code>&gt;= 40</code>。</li>' +
          '<li>忘记处理绝对目标：<code>/etc/passwd</code> 必须先清空 <code>resolved</code> 再从根解析，否则会拼成 <code>dir/etc/passwd</code>。</li>' +
          '<li><code>appendRemaining</code> 里后续组件仍可能包含 <code>..</code>，要一边追加一边弹出。</li>' +
          '</ul>'
      },
      {
        level: 'L3', title: '参考实现（完整代码，点开前请三思）',
        html:
          '<p><b>tree.go：</b></p>' +
          '<pre><code>func (t *Tree) WithEntry(name string, e *Entry) *Tree {\n    nt := t.clone()\n    nt.entries[name] = e\n    return nt\n}\n\nfunc (t *Tree) WithoutEntry(name string) *Tree {\n    nt := t.clone()\n    delete(nt.entries, name)\n    return nt\n}\n\nfunc MutateParent(t *Tree, dirParts []string, now int64, create bool, fn func(*Tree) (*Tree, error)) (*Tree, error) {\n    if len(dirParts) == 0 {\n        return fn(t)\n    }\n    name := dirParts[0]\n    nt := t.clone()\n    if e, ok := t.entries[name]; ok {\n        if e.Type != TypeDir || e.Dir == nil {\n            return nil, fmt.Errorf("%w: parent component is not a directory: %s", ErrInvalidPath, name)\n        }\n        child, err := MutateParent(e.Dir, dirParts[1:], now, create, fn)\n        if err != nil {\n            return nil, err\n        }\n        ce := *e\n        ce.Dir = child\n        ce.Mtime = now\n        nt.entries[name] = &ce\n        return nt, nil\n    }\n    if !create {\n        return nil, fmt.Errorf("%w: parent directory not found: %s", ErrNotFound, name)\n    }\n    newDir := NewTree()\n    child, err := MutateParent(newDir, dirParts[1:], now, create, fn)\n    if err != nil {\n        return nil, err\n    }\n    nt.entries[name] = &Entry{\n        Name:  name,\n        Type:  TypeDir,\n        Mode:  0o755,\n        Mtime: now,\n        Size:  0,\n        Dir:   child,\n    }\n    return nt, nil\n}</code></pre>' +
          '<p><b>path.go（需要 import <code>fmt</code>、<code>path</code>、<code>strings</code>）：</b></p>' +
          '<pre><code>func NormPath(rel string) (string, error) {\n    if strings.ContainsRune(rel, 0) {\n        return "", fmt.Errorf("%w: path contains NUL", ErrInvalidPath)\n    }\n    p := path.Clean(strings.TrimLeft(rel, "/"))\n    if p == "." {\n        return "", nil\n    }\n    if p == ".." || strings.HasPrefix(p, "../") {\n        return "", fmt.Errorf("%w: path escapes workspace root: %s", ErrInvalidPath, rel)\n    }\n    return p, nil\n}\n\nfunc splitPath(p string) []string {\n    if p == "" {\n        return nil\n    }\n    return strings.Split(p, "/")\n}\n\nfunc joinPath(parts []string) string {\n    if len(parts) == 0 {\n        return ""\n    }\n    return strings.Join(parts, "/")\n}\n\nfunc ResolvePath(root *Tree, rel string, followFinal bool) (string, *Entry, error) {\n    if rel == "" {\n        return "", nil, nil\n    }\n    queue := splitPath(rel)\n    resolved := make([]string, 0, len(queue))\n    expansions := 0\n\n    appendRemaining := func(comp string) {\n        resolved = append(resolved, comp)\n        for _, c := range queue {\n            switch c {\n            case "", ".":\n            case "..":\n                if len(resolved) &gt; 0 {\n                    resolved = resolved[:len(resolved)-1]\n                }\n            default:\n                resolved = append(resolved, c)\n            }\n        }\n        queue = nil\n    }\n\n    for len(queue) &gt; 0 {\n        comp := queue[0]\n        queue = queue[1:]\n        if comp == "" || comp == "." {\n            continue\n        }\n        if comp == ".." {\n            if len(resolved) &gt; 0 {\n                resolved = resolved[:len(resolved)-1]\n            }\n            continue\n        }\n        curTree, ok := treeAt(root, resolved)\n        if !ok {\n            appendRemaining(comp)\n            break\n        }\n        e, ok := curTree.entries[comp]\n        if !ok {\n            appendRemaining(comp)\n            break\n        }\n        isFinal := true\n        for _, c := range queue {\n            if c != "" &amp;&amp; c != "." {\n                isFinal = false\n                break\n            }\n        }\n        if e.Type == TypeSymlink &amp;&amp; (followFinal || !isFinal) {\n            expansions++\n            if expansions &gt; MaxSymlinkExpansions {\n                return "", nil, fmt.Errorf("%w: %s", ErrTooManySymlinks, rel)\n            }\n            target := e.LinkTarget\n            if target == "" {\n                return "", nil, nil\n            }\n            if len(target) &gt; 0 &amp;&amp; target[0] == '/' {\n                resolved = resolved[:0]\n            }\n            tparts := splitPath(target)\n            nq := make([]string, 0, len(tparts)+len(queue))\n            nq = append(nq, tparts...)\n            nq = append(nq, queue...)\n            queue = nq\n            continue\n        }\n        resolved = append(resolved, comp)\n        if !isFinal &amp;&amp; e.Type != TypeDir {\n            return "", nil, fmt.Errorf("%w: path component is not a directory: %s", ErrInvalidPath, joinPath(resolved))\n        }\n    }\n\n    if len(resolved) == 0 {\n        return "", nil, nil\n    }\n    canonical := joinPath(resolved)\n    e, ok := lookupParts(root, resolved)\n    if !ok {\n        return canonical, nil, nil\n    }\n    return canonical, e, nil\n}</code></pre>' +
          '<p style="margin-top:8px">这份参考实现已在临时副本上跑过 <code>go test -count=1 -race -v ./...</code>：13/13 PASS（ok 2.787s）。</p>'
      }
    ]);

    /* ---------- 5. 自查 & 输出 ---------- */
    var s5 = T.section(root, '⑤', '交作业前自查 & 保存输出', '完成后把测试与 benchmark 输出贴到下面，保存在本机浏览器里，下次会话直接给我看。');

    var check = document.createElement('div');
    check.className = 'callout callout-success';
    check.innerHTML = '<div class="callout-title">自查清单</div><ul>' +
      '<li>13 个测试全部 PASS，<code>go test -race -count=1 ./...</code> 也 PASS；</li>' +
      '<li><code>go run ./cmd/demo</code> 完整跑完，输出里 <code>docs 子树被复用：true</code>、<code>v1 里 src/main.go 还在：true</code>、逃逸路径全部被拦；</li>' +
      '<li>没有改任何 <code>*_test.go</code>，也没有改 <code>pkg/</code>；</li>' +
      '<li><code>BenchmarkMutateParentCOW</code> 的 allocs/op 明显小于 DeepCopy（参考约 23 vs 6824）；</li>' +
      '<li>我能用自己的话解释：为什么 <code>TestCOWConcurrentReadersSeeOldRoot</code> 不需要给树加锁也不会 data race。</li></ul>';
    s5.appendChild(check);

    var outWrap = document.createElement('div');
    outWrap.className = 'card';
    outWrap.style.padding = '14px 16px';
    outWrap.innerHTML = '<div style="font-weight:750;margin-bottom:6px">你的测试 / benchmark 输出（仅保存在本机 localStorage）</div>' +
      '<textarea id="lab01-out" class="outbox" placeholder="$ go test -count=1 -v ./...&#10;...&#10;$ go test -run \'^$\' -bench=. -benchmem ./...&#10;..."></textarea>' +
      '<div style="display:flex;gap:8px;align-items:center;margin-top:8px"><button type="button" class="btn" id="lab01-save">保存到本机</button><span id="lab01-saved" style="font-size:12px;color:var(--muted)"></span></div>';
    s5.appendChild(outWrap);
    var ta = outWrap.querySelector('#lab01-out');
    var saved = outWrap.querySelector('#lab01-saved');
    try {
      var prev = localStorage.getItem(OUT_KEY);
      if (prev) {
        ta.value = prev;
        saved.textContent = '已载入上次保存的输出';
      }
    } catch (e) { /* ignore */ }
    outWrap.querySelector('#lab01-save').addEventListener('click', function () {
      try {
        localStorage.setItem(OUT_KEY, ta.value);
        saved.textContent = '已保存（' + new Date().toLocaleTimeString() + '）';
        T.toast('输出已保存在本机');
      } catch (e) {
        saved.textContent = '浏览器禁用了本地存储，请直接复制粘贴给教练';
      }
    });

    T.footer(root, ctx, {
      prevHref: '#/ch1', prevLabel: '第 1 章 · 存储层',
      note: '写完告诉我一声，我会跑测试（必要时 Windows + WSL 双跑 <code>-race</code>）和 benchmark，并逐行 review。'
    });
  }

  T.registerChapter({
    id: 'lab01',
    navTitle: 'Lab 1 · COW 树与路径安全',
    navSub: '5 个 TODO · 13 测试 · 3 benchmark',
    render: render
  });
})();
