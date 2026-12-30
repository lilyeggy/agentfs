/* AgentFS 交互式教程 — 本地引擎（零依赖、离线可用） */
(function () {
  'use strict';

  var STORAGE_KEY = 'agentfs-tutorial-progress-v1';
  var chapters = [];
  var progress = loadProgress();

  function loadProgress() {
    try {
      var raw = localStorage.getItem(STORAGE_KEY);
      if (!raw) return { chapters: {} };
      var p = JSON.parse(raw);
      if (!p || typeof p !== 'object' || !p.chapters || typeof p.chapters !== 'object') return { chapters: {} };
      return p;
    } catch (e) {
      return { chapters: {} };
    }
  }

  function saveProgress() {
    try { localStorage.setItem(STORAGE_KEY, JSON.stringify(progress)); } catch (e) { /* file:// 某些浏览器禁用存储时忽略 */ }
  }

  function chapterState(id) {
    if (!progress.chapters[id]) {
      progress.chapters[id] = { visited: false, completed: false, quizAnswers: {} };
    }
    var st = progress.chapters[id];
    if (!st.quizAnswers || typeof st.quizAnswers !== 'object') st.quizAnswers = {};
    return st;
  }

  function esc(s) {
    return String(s == null ? '' : s)
      .replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;')
      .replace(/"/g, '&quot;').replace(/'/g, '&#39;');
  }

  var toastTimer = null;
  function showToast(msg) {
    var t = document.getElementById('toast');
    if (!t) return;
    t.textContent = msg;
    t.classList.add('show');
    clearTimeout(toastTimer);
    toastTimer = setTimeout(function () { t.classList.remove('show'); }, 1700);
  }

  function registerChapter(def) {
    chapters.push(def);
  }

  /* ---------------- DOM helpers ---------------- */

  function section(parent, num, title, intro) {
    var sec = document.createElement('section');
    sec.className = 'section';
    sec.innerHTML = '<div class="section-head"><span class="section-num">' + esc(num) + '</span><div>' +
      '<h2>' + title + '</h2>' +
      (intro ? '<p class="section-intro">' + intro + '</p>' : '') +
      '</div></div>';
    parent.appendChild(sec);
    return sec;
  }

  function subsection(parent, title, desc) {
    var sub = document.createElement('div');
    sub.className = 'subsection';
    sub.innerHTML = '<h3>' + title + '</h3>' + (desc ? '<div class="sub-desc">' + desc + '</div>' : '');
    parent.appendChild(sub);
    return sub;
  }

  function callout(parent, type, title, html) {
    var c = document.createElement('div');
    c.className = 'callout callout-' + (type || 'info');
    c.innerHTML = (title ? '<div class="callout-title">' + title + '</div>' : '') + html;
    parent.appendChild(c);
    return c;
  }

  function badge(text, tone) {
    return '<span class="badge badge-' + (tone || 'gray') + '">' + text + '</span>';
  }

  var PRINCIPLES = [
    {
      tag: '支柱 1 · 存是存，算是算',
      title: 'FS 是独立持久的状态本体，沙箱是计算临时工',
      desc: 'Agent 的文件与状态长久住在 FS 里，不依附任何沙箱或 microVM 的生死。只有必须跑命令时才临时借一台沙箱挂载上来；用完即毁，状态一分不少留在 FS。'
    },
    {
      tag: '支柱 2 · 访问像上下文',
      title: 'HTTP API 是一等入口，FUSE 是计算侧的兼容投影',
      desc: 'Agent / 未来 Runtime 大部分时间不开沙箱，直接通过 API 读写文件与 /state（像访问上下文一样）。FUSE + virtiofs 是为了让沙箱里不改代码的 Linux 程序也能碰到同一份状态。'
    },
    {
      tag: '支柱 3 · 文件系统抽象',
      title: '做上层文件系统抽象，不是网盘，也不是底层内核 FS',
      desc: '核心是对外提供目录命名空间、mode/mtime、软链接、原子 rename、COW 版本/克隆、跨平面一致性与访问边界。SQLite 两张表只是底层实现手段，未来可换 PostgreSQL 等后端。'
    },
    {
      tag: '支柱 4 · 解耦与分权',
      title: 'Workspace 生死独立于 VM，控制面与计算面分权',
      desc: 'Workspace 有独立的生命周期（创建/克隆/快照/删除）。.agent 状态账本对计算面（guest）只读（EROFS），只能由控制面经 /state 接口走 ETag CAS 修改。'
    }
  ];

  function constitution(parent) {
    var wrap = document.createElement('div');
    wrap.className = 'card constitution-card';
    wrap.innerHTML =
      '<div class="constitution-title">四条理念宪法（整门课的主轴）</div>' +
      '<div class="constitution-sub">单人项目可以适当砍功能，但这四根柱子不能丢——丢了，AgentFS 就退化成一个普通的目录树或带版本的网盘。</div>' +
      '<div class="principles-grid">' +
      PRINCIPLES.map(function (p) {
        return '<div class="principle-card"><span class="principle-tag">' + esc(p.tag) + '</span>' +
          '<div class="principle-title">' + p.title + '</div>' +
          '<div class="principle-desc">' + p.desc + '</div></div>';
      }).join('') + '</div>';
    parent.appendChild(wrap);
    return wrap;
  }

  function ideaBox(parent, spec) {
    var box = document.createElement('div');
    box.className = 'idea-box';
    box.innerHTML =
      '<div class="idea-head">' + badge('理念回扣', 'green') +
      (spec.pillar ? '<span class="idea-pillar">' + spec.pillar + '</span>' : '') + '</div>' +
      '<div class="idea-grid">' +
      '<div><div class="idea-label">在存算分离里解决什么</div><div>' + spec.why + '</div></div>' +
      '<div><div class="idea-label">如果只有沙箱本地目录（copyDir）会怎样</div><div>' + spec.without + '</div></div>' +
      '</div>';
    parent.appendChild(box);
    return box;
  }

  /* ---------------- stepper ---------------- */

  function stepper(parent, config) {
    var state = { index: 0 };
    var root = document.createElement('div');
    root.className = 'stepper';
    parent.appendChild(root);

    function render() {
      var steps = config.steps;
      var step = steps[state.index];
      var dots = steps.map(function (s, i) {
        var cls = 'sdot' + (i === state.index ? ' active' : (i < state.index ? ' done' : ''));
        return '<button type="button" class="' + cls + '" data-i="' + i + '" title="' + esc(s.label || s.title || ('第 ' + (i + 1) + ' 步')) + '">' + (i + 1) + '</button>';
      }).join('');
      root.innerHTML =
        '<div class="stepper-head"><div class="stepper-title">' + (config.title || '') + '</div>' +
        '<div class="stepper-count">第 ' + (state.index + 1) + ' / ' + steps.length + ' 步</div></div>' +
        '<div class="stepper-dots" role="tablist">' + dots + '</div>' +
        '<div class="step-panel">' +
        '<div class="step-title">' + (step.title || '') + '</div>' +
        '<div class="step-body">' + (step.html || '') + '</div>' +
        '</div>' +
        '<div class="stepper-controls">' +
        '<button type="button" class="btn" data-act="prev"' + (state.index === 0 ? ' disabled' : '') + '>← 上一步</button>' +
        '<button type="button" class="btn btn-primary" data-act="next"' + (state.index === steps.length - 1 ? ' disabled' : '') + '>下一步 →</button>' +
        '<button type="button" class="btn btn-ghost" data-act="reset"' + (state.index === 0 ? ' disabled' : '') + '>重置</button>' +
        '<span class="stepper-hint">' + (config.note || '') + '</span>' +
        '</div>';

      root.querySelectorAll('.sdot').forEach(function (b) {
        b.addEventListener('click', function () {
          state.index = parseInt(b.getAttribute('data-i'), 10) || 0;
          render();
        });
      });
      var prev = root.querySelector('[data-act="prev"]');
      var next = root.querySelector('[data-act="next"]');
      var reset = root.querySelector('[data-act="reset"]');
      prev.addEventListener('click', function () { if (state.index > 0) { state.index--; render(); } });
      next.addEventListener('click', function () { if (state.index < steps.length - 1) { state.index++; render(); } });
      reset.addEventListener('click', function () { state.index = 0; render(); });
    }

    render();
    return root;
  }

  /* ---------------- code card ---------------- */

  function codeCard(parent, spec) {
    // 真实源码卡片默认折叠：先看图和能力说明，需要核对时再展开。
    // 传 { open: true } 可强制默认展开（例如命令速查卡）。
    var fold = spec.open !== true;
    var card;
    var head;
    if (fold) {
      card = document.createElement('details');
      card.className = 'code-card card code-fold';
      head = document.createElement('summary');
      head.className = 'code-head';
      head.innerHTML = '<span class="code-toggle"></span>' +
        '<span class="code-path">' + esc(spec.path) + '</span>' +
        '<span class="code-lines">' + esc(spec.lines) + '</span>' +
        (spec.title ? '<span class="code-title">' + spec.title + '</span>' : '');
    } else {
      card = document.createElement('div');
      card.className = 'code-card card';
      head = document.createElement('div');
      head.className = 'code-head';
      head.innerHTML = '<span class="code-path">' + esc(spec.path) + '</span>' +
        '<span class="code-lines">' + esc(spec.lines) + '</span>' +
        (spec.title ? '<span class="code-title">' + spec.title + '</span>' : '');
    }
    card.appendChild(head);
    var pre = document.createElement('pre');
    var code = document.createElement('code');
    code.textContent = spec.code;
    pre.appendChild(code);
    card.appendChild(pre);
    if (spec.note) {
      var note = document.createElement('div');
      note.className = 'code-note';
      note.innerHTML = spec.note;
      card.appendChild(note);
    }
    parent.appendChild(card);
    return card;
  }

  /* ---------------- capability contract card ---------------- */

  function capability(parent, spec) {
    var card = document.createElement('div');
    card.className = 'cap-card card';
    var inv = (spec.invariants || []).map(function (x) { return '<li>' + x + '</li>'; }).join('');
    card.innerHTML =
      '<div class="cap-head">' +
      '<span class="cap-tag">能力契约卡</span>' +
      '<span class="cap-name">' + spec.name + '</span>' +
      '</div>' +
      '<div class="cap-grid">' +
      '<div class="cap-cell"><div class="cap-label">谁在什么场景用</div><div>' + spec.story + '</div></div>' +
      '<div class="cap-cell"><div class="cap-label">输入 → 输出</div><div>' + spec.io + '</div></div>' +
      '<div class="cap-cell"><div class="cap-label">必须守住的不变量</div><ul>' + inv + '</ul></div>' +
      '<div class="cap-cell"><div class="cap-label">在系统里的位置</div><div>' + spec.where + '</div></div>' +
      '</div>' +
      (spec.lab ? '<div class="cap-lab"><b>你会在哪里亲手实现：</b>' + spec.lab + '</div>' : '');
    parent.appendChild(card);
    return card;
  }

  /* ---------------- compare table (5 fixed dimensions) ---------------- */

  var DEFAULT_DIMS = ['方案怎么工作', '保证了什么不变量', '代价与风险', '本次真实实验 / 基准数据', '什么时候选它 / 何时换方案'];

  function compare(parent, spec) {
    var dims = spec.dimensions || DEFAULT_DIMS;
    var wrap = document.createElement('div');
    wrap.className = 'compare card';
    wrap.innerHTML = '<div class="compare-head"><h3>' + spec.title + '</h3>' + (spec.intro ? '<p>' + spec.intro + '</p>' : '') + '</div>';
    var scroller = document.createElement('div');
    scroller.className = 'compare-scroll';
    var table = document.createElement('table');
    table.className = 'compare-table';

    var thead = '<thead><tr><th class="dim-col">对比维度</th>';
    spec.options.forEach(function (o) {
      thead += '<th class="' + (o.current ? 'is-current' : '') + '">' +
        '<div class="opt-name">' + o.name + '</div>' +
        (o.current ? badge('当前方案', 'green') : '') +
        (o.tag ? ' ' + badge(o.tag, 'gray') : '') +
        '</th>';
    });
    thead += '</tr></thead>';

    var tbody = '<tbody>';
    dims.forEach(function (d, di) {
      tbody += '<tr><th class="dim-col"><span class="dim-num">' + (di + 1) + '</span>' + d + '</th>';
      spec.options.forEach(function (o) {
        tbody += '<td class="' + (o.current ? 'is-current' : '') + '">' + (o.cells[di] || '') + '</td>';
      });
      tbody += '</tr>';
    });
    tbody += '</tbody>';
    table.innerHTML = thead + tbody;
    scroller.appendChild(table);
    wrap.appendChild(scroller);
    parent.appendChild(wrap);
    return wrap;
  }

  /* ---------------- quiz ---------------- */

  function quiz(parent, ctx, questions) {
    var wrap = document.createElement('div');
    wrap.className = 'quiz';
    parent.appendChild(wrap);
    var st = ctx.getState();

    function render() {
      wrap.innerHTML = '';
      var answeredCount = 0;
      var correctCount = 0;
      questions.forEach(function (q, qi) {
        var key = q.id || ('q' + qi);
        var chosen = st.quizAnswers[key];
        var answered = typeof chosen === 'number';
        if (answered) {
          answeredCount++;
          if (chosen === q.answer) correctCount++;
        }
        var card = document.createElement('div');
        card.className = 'quiz-q card';
        card.innerHTML = '<div class="q-head"><span class="q-num">Q' + (qi + 1) + '</span><span class="q-prompt">' + q.prompt + '</span></div>';
        var opts = document.createElement('div');
        opts.className = 'q-opts';
        q.options.forEach(function (o, oi) {
          var btn = document.createElement('button');
          btn.type = 'button';
          btn.className = 'q-opt';
          btn.innerHTML = '<span class="opt-letter">' + String.fromCharCode(65 + oi) + '</span><span>' + o.text + '</span>';
          if (answered) {
            btn.disabled = true;
            if (oi === q.answer) btn.classList.add('correct');
            if (chosen === oi) {
              btn.classList.add('chosen');
              if (oi !== q.answer) btn.classList.add('wrong');
            }
          }
          btn.addEventListener('click', function () {
            if (typeof st.quizAnswers[key] === 'number') return;
            st.quizAnswers[key] = oi;
            ctx.save();
            render();
          });
          opts.appendChild(btn);
        });
        card.appendChild(opts);
        if (answered) {
          var exp = document.createElement('div');
          exp.className = 'q-explain ' + (chosen === q.answer ? 'ok' : 'bad');
          exp.innerHTML = '<strong>' + (chosen === q.answer ? '✓ 答对了' : '✗ 再想想') + '</strong>' + q.explain;
          card.appendChild(exp);
        }
        wrap.appendChild(card);
      });

      var score = document.createElement('div');
      score.className = 'quiz-score';
      var total = questions.length;
      var msg = '已答 ' + answeredCount + ' / ' + total + '，答对 ' + correctCount + ' 题';
      if (answeredCount === total) {
        msg += correctCount === total ? ' — 全对，漂亮！' : ' — 点开错题的解析再看一眼，然后可以重做。';
      }
      score.innerHTML = '<span>' + msg + '</span>';
      if (answeredCount > 0) {
        var redo = document.createElement('button');
        redo.type = 'button';
        redo.className = 'btn btn-ghost';
        redo.textContent = '重做本章小测';
        redo.addEventListener('click', function () {
          st.quizAnswers = {};
          ctx.save();
          render();
        });
        score.appendChild(redo);
      }
      wrap.appendChild(score);
    }

    render();
    return wrap;
  }

  /* ---------------- hints ---------------- */

  function hints(parent, list) {
    var wrap = document.createElement('div');
    wrap.className = 'hints';
    list.forEach(function (h) {
      var d = document.createElement('details');
      d.className = 'hint hint-' + String(h.level || 'l1').toLowerCase();
      d.innerHTML = '<summary><span class="hint-badge">' + esc(h.level || 'L1') + '</span>' + h.title + '</summary>' +
        '<div class="hint-body">' + h.html + '</div>';
      wrap.appendChild(d);
    });
    parent.appendChild(wrap);
    return wrap;
  }

  /* ---------------- chapter footer ---------------- */

  function footer(parent, ctx, opts) {
    opts = opts || {};
    var st = ctx.getState();
    var wrap = document.createElement('div');
    wrap.className = 'chapter-footer';
    var left = document.createElement('div');
    var btn = document.createElement('button');
    btn.type = 'button';
    btn.className = 'btn ' + (st.completed ? 'btn-success' : 'btn-primary');
    btn.textContent = st.completed ? '✓ 本章已完成（点击取消）' : '标记本章完成';
    btn.addEventListener('click', function () {
      var next = !ctx.getState().completed;
      ctx.markCompleted(next);
      if (next) {
        showToast('已标记完成，进度保存在本机');
      }
      renderFooterButton();
      if (opts.onComplete) opts.onComplete(next);
    });
    function renderFooterButton() {
      var done = !!ctx.getState().completed;
      btn.className = 'btn ' + (done ? 'btn-success' : 'btn-primary');
      btn.textContent = done ? '✓ 本章已完成（点击取消）' : '标记本章完成';
    }
    left.appendChild(btn);
    if (opts.note) {
      var note = document.createElement('div');
      note.className = 'footer-note';
      note.style.marginTop = '8px';
      note.innerHTML = opts.note;
      left.appendChild(note);
    }
    wrap.appendChild(left);
    var right = document.createElement('div');
    right.style.display = 'flex';
    right.style.gap = '8px';
    right.style.flexWrap = 'wrap';
    if (opts.prevHref) {
      var prev = document.createElement('a');
      prev.className = 'btn btn-ghost';
      prev.href = opts.prevHref;
      prev.textContent = '← ' + (opts.prevLabel || '上一章');
      right.appendChild(prev);
    }
    if (opts.nextHref) {
      var next = document.createElement('a');
      next.className = 'btn btn-primary';
      next.href = opts.nextHref;
      next.textContent = (opts.nextLabel || '下一章') + ' →';
      right.appendChild(next);
    }
    wrap.appendChild(right);
    parent.appendChild(wrap);
    return wrap;
  }

  /* ---------------- nav / routing ---------------- */

  function renderNav(activeId) {
    var nav = document.getElementById('nav');
    var box = document.getElementById('progress-box');
    var available = chapters.filter(function (c) { return c.available !== false; });
    var done = available.filter(function (c) { return chapterState(c.id).completed; }).length;
    var visited = available.filter(function (c) { return chapterState(c.id).visited; }).length;
    var pct = available.length ? Math.round(done / available.length * 100) : 0;
    box.innerHTML = '<div class="progress-top"><span>学习进度</span><strong>' + done + ' / ' + available.length + ' 完成</strong></div>' +
      '<div class="progress-bar"><div class="progress-fill" style="width:' + pct + '%"></div></div>' +
      '<div class="progress-sub">已打开 ' + visited + ' 章 · 进度只存在本机浏览器</div>';

    nav.innerHTML = '';
    available.forEach(function (c) {
      var st = chapterState(c.id);
      var a = document.createElement('a');
      a.href = '#/' + c.id;
      a.className = 'nav-item' + (c.id === activeId ? ' active' : '');
      var dotCls = 'nav-dot' + (st.completed ? ' done' : (st.visited ? ' visited' : ''));
      a.innerHTML = '<span class="' + dotCls + '">' + (st.completed ? '✓' : '') + '</span>' +
        '<span class="nav-text"><span class="nav-title">' + c.navTitle + '</span>' +
        '<span class="nav-sub">' + (c.navSub || '') + '</span></span>';
      nav.appendChild(a);
    });
    var locked = document.createElement('div');
    locked.className = 'nav-locked';
    locked.innerHTML = '<div class="nav-locked-title">后续章节（待更新）</div>' +
      ['第 2 章 · 内存活树 / COW / 路径安全',
        '第 3 章 · ETag / CAS / merge-patch',
        '第 4 章 · 克隆 / 删除 / 分块 / 缺口',
        '第 5 章 · HTTP API v0 与 RPC 对比',
        '第 6 章 · FUSE 投影与安全攻防',
        '第 7 章 · 并发 / 崩溃恢复 / 性能体检',
        '第 8 章 · 沙箱接入复盘与契约补全',
        '第 9 章 · ovnfs / LayerFS 横向对比'
      ].map(function (t) { return '<div class="nav-locked-item">' + t + '</div>'; }).join('');
    nav.appendChild(locked);
  }

  function makeCtx(chapter, onUpdate) {
    var st = chapterState(chapter.id);
    return {
      chapterId: chapter.id,
      getState: function () { return st; },
      save: function () { saveProgress(); onUpdate(); },
      markCompleted: function (v) {
        st.completed = (v !== false);
        saveProgress();
        onUpdate();
      },
      toast: showToast
    };
  }

  function renderChapter(ch) {
    var app = document.getElementById('app');
    var st = chapterState(ch.id);
    st.visited = true;
    saveProgress();
    renderNav(ch.id);
    document.title = ch.navTitle + ' · AgentFS 拆解课';
    app.innerHTML = '';
    var ctx = makeCtx(ch, function () { renderNav(ch.id); });
    ch.render(app, ctx);
    window.scrollTo(0, 0);
  }

  function route() {
    var hash = (location.hash || '#/map').replace(/^#\/?/, '');
    var id = hash || 'map';
    var ch = chapters.filter(function (c) { return c.id === id; })[0];
    if (!ch) {
      var first = chapters.filter(function (c) { return c.available !== false; })[0];
      if (first) {
        location.hash = '#/' + first.id;
        return;
      }
      return;
    }
    if (ch.available === false) {
      renderNav('');
      var app = document.getElementById('app');
      app.innerHTML = '<div class="card" style="padding:24px"><h2>' + ch.navTitle + '</h2><p>本章尚未更新，按你的学习节奏一章一章来。</p><p><a class="btn btn-primary" href="#/map">回到全景图</a></p></div>';
      return;
    }
    renderChapter(ch);
  }

  function boot() {
    window.addEventListener('hashchange', route);
    route();
  }

  window.TUTORIAL = {
    registerChapter: registerChapter,
    boot: boot,
    section: section,
    subsection: subsection,
    callout: callout,
    badge: badge,
    constitution: constitution,
    ideaBox: ideaBox,
    stepper: stepper,
    codeCard: codeCard,
    capability: capability,
    compare: compare,
    quiz: quiz,
    hints: hints,
    footer: footer,
    esc: esc,
    toast: showToast
  };
})();
