// 竹简 zfeed — 原生 JS，无框架、无构建链。
//
// 只做这几件事：
// 1. 添加订阅（POST /api/feeds）
// 2. 点列表项 → 拉 /partials/reader/{id} 替换阅读区
// 3. 滚到底 → 拉 /partials/entries 追加下一页
// 4. 左栏未读数每 60s 轮询刷新
// 5. 窄屏导航抽屉与轻提示
// 6. 阅读区工具条：已读 / 星标 / 全文抓取（PATCH、POST /api/entries/…）
// 7. 正文滚过 70% 且停留 2s → 静默标已读（可用 localStorage 关掉）
// 8. 左栏 favicon 加载失败时回落到首字母块
// 9. 左栏「全部已读」：按源、按分组（POST /api/entries/mark-read）
//
// 列表项与正文的 HTML 只存在于服务端模板里，这里不拼任何内容结构。
// 唯一的例外是标签文案（textContent）与一个角标 <span> 的增删——
// 那两处都是「改一个已存在节点的值」，不是生成结构。

(function () {
  "use strict";

  var body = document.body;
  var list = document.getElementById("entry-list");
  var reader = document.getElementById("reader");
  var emptyState = document.getElementById("stream-empty");

  /* ---------- 轻提示 ---------- */

  function toast(message) {
    var wrap = document.getElementById("toast-wrap");
    if (!wrap) return;
    var el = document.createElement("div");
    el.className = "toast";
    el.textContent = message;
    wrap.appendChild(el);
    requestAnimationFrame(function () {
      el.classList.add("is-in");
    });
    setTimeout(function () {
      el.classList.remove("is-in");
      setTimeout(function () {
        el.remove();
      }, 220);
    }, 2400);
  }

  /* ---------- 请求封装 ---------- */

  function apiJSON(method, url, payload) {
    var opts = {
      method: method,
      headers: { "Content-Type": "application/json", Accept: "application/json" }
    };
    if (payload !== undefined) opts.body = JSON.stringify(payload);
    return fetch(url, opts).then(function (res) {
      return res
        .json()
        .catch(function () {
          return {};
        })
        .then(function (data) {
          if (!res.ok) {
            var err = new Error((data && data.message) || "请求失败（" + res.status + "）");
            err.code = (data && data.code) || "";
            throw err;
          }
          return data;
        });
    });
  }

  /* ---------- 列表：查询串与分页 ---------- */

  function listQuery(cursor) {
    var q = new URLSearchParams();
    var d = (list && list.dataset) || {};
    if (d.feedId && d.feedId !== "0") q.set("feedId", d.feedId);
    if (d.folderId && d.folderId !== "0") q.set("folderId", d.folderId);
    if (d.unread === "1") q.set("unread", "1");
    if (d.starred === "1") q.set("starred", "1");
    q.set("limit", d.limit || "30");
    if (cursor) q.set("cursor", cursor);
    return q.toString();
  }

  function nextCursor() {
    if (!list) return "";
    var items = list.querySelectorAll("li.item");
    if (!items.length) return "";
    return items[items.length - 1].getAttribute("data-cursor-next") || "";
  }

  function syncStreamState() {
    var hasItems = !!(list && list.querySelector("li.item"));
    if (emptyState) emptyState.hidden = hasItems;
  }

  var loadingMore = false;

  function loadNextPage() {
    var cursor = nextCursor();
    if (!cursor || loadingMore) return;
    loadingMore = true;
    fetch("/partials/entries?" + listQuery(cursor))
      .then(function (res) {
        return res.ok ? res.text() : "";
      })
      .then(function (html) {
        var sentinel = document.getElementById("load-more");
        if (html && html.trim() && sentinel) {
          sentinel.insertAdjacentHTML("beforebegin", html);
        }
        syncStreamState();
      })
      .catch(function () {
        toast("加载更多失败");
      })
      .then(function () {
        loadingMore = false;
      });
  }

  var observer = null;

  function watchSentinel() {
    var sentinel = document.getElementById("load-more");
    if (!sentinel || typeof IntersectionObserver !== "function") return;
    if (observer) observer.disconnect();
    observer = new IntersectionObserver(
      function (entries) {
        for (var i = 0; i < entries.length; i++) {
          if (entries[i].isIntersecting) {
            loadNextPage();
            break;
          }
        }
      },
      { rootMargin: "320px 0px" }
    );
    observer.observe(sentinel);
  }

  // 重新渲染第一页：清空列表后把哨兵重建到末尾，再重新观察。
  function refreshList() {
    if (!list) return;
    fetch("/partials/entries?" + listQuery(""))
      .then(function (res) {
        return res.ok ? res.text() : "";
      })
      .then(function (html) {
        list.innerHTML = html && html.trim() ? html : "";
        var sentinel = document.createElement("li");
        sentinel.className = "load-more";
        sentinel.id = "load-more";
        sentinel.setAttribute("aria-hidden", "true");
        list.appendChild(sentinel);
        syncStreamState();
        watchSentinel();
      })
      .catch(function () {
        toast("刷新列表失败");
      });
  }

  /* ---------- 阅读区 ---------- */

  function openEntry(id) {
    if (!id) return;
    fetch("/partials/reader/" + encodeURIComponent(id), { headers: { Accept: "text/html" } })
      .then(function (res) {
        if (!res.ok) throw new Error("文章读取失败");
        return res.text();
      })
      .then(function (html) {
        if (!reader) return;
        reader.innerHTML = html;
        reader.scrollTop = 0;
        body.classList.add("is-reading");
        syncArticleTools();
        // 必须在 is-reading 之后：窄屏下 .reader 在收起时是 display:none，
        // 先量高度会拿到 0，短文章的「停留 2s 即算读完」就永远起不来。
        armAutoRead();
      })
      .catch(function (err) {
        toast(err.message || "文章读取失败");
      });
  }

  /* ---------- 阅读区工具条 ---------- */

  // 当前文章的状态全部落在 class 上（.article.is-read / .is-starred、按钮 .is-on），
  // 与 CSP 保持一致：不写 inline style，也不挂 inline onclick。
  function articleEl() {
    return reader ? reader.querySelector(".article") : null;
  }

  function articleID() {
    var el = articleEl();
    return el ? el.getAttribute("data-entry-id") || "" : "";
  }

  function setLabel(button, text) {
    var label = button.querySelector(".tool-label");
    if (label) label.textContent = text;
  }

  // 把「当前文章元素上的 class」翻译成按钮的 is-on / aria-pressed / 文案。
  // 服务端首屏已经渲染对了，这里只在状态变化后重新对齐一次。
  function syncArticleTools() {
    var article = articleEl();
    if (!article) return;

    var isRead = article.classList.contains("is-read");
    var isStarred = article.classList.contains("is-starred");

    var readBtn = article.querySelector('[data-action="toggle-read"]');
    if (readBtn) {
      readBtn.classList.toggle("is-on", isRead);
      readBtn.setAttribute("aria-pressed", isRead ? "true" : "false");
      readBtn.setAttribute("title", isRead ? "标为未读" : "标为已读");
      setLabel(readBtn, isRead ? "已读" : "未读");
    }

    var starBtn = article.querySelector('[data-action="toggle-star"]');
    if (starBtn) {
      starBtn.classList.toggle("is-on", isStarred);
      starBtn.setAttribute("aria-pressed", isStarred ? "true" : "false");
      starBtn.setAttribute("title", isStarred ? "取消星标" : "加星标");
    }
  }

  // 列表项：未读状态是 li.is-unread（见 partials/entries.html）。
  function listItemOf(id) {
    if (!list || !id) return null;
    var hit = list.querySelector('[data-entry-id="' + id + '"]');
    return hit ? hit.closest("li") : null;
  }

  // 左栏该源的角标：PATCH 响应里带着这个源的最新未读数，就地改掉。
  // 未读为 0 时模板本来就不渲染 .feed-count，所以这里也要能删/补这个节点。
  function setFeedBadge(feedId, count) {
    if (!feedId || typeof count !== "number") return;
    var item = document.querySelector('#sidebar .feed-item[data-feed-id="' + feedId + '"]');
    if (!item) return;

    var badge = item.querySelector(".feed-count");
    if (count > 0) {
      if (!badge) {
        badge = document.createElement("span");
        badge.className = "feed-count";
        var link = item.querySelector(".feed-link");
        (link || item).appendChild(badge);
      }
      badge.textContent = String(count);
    } else if (badge) {
      badge.remove();
    }
  }

  // 当前列表带着筛选条件时，改完状态这一项可能已经不属于这个列表了：
  // 未读视图里标已读、星标视图里取消星标，都必须把它摘掉，
  // 否则屏幕上的内容跟「未读 / 星标」四个字自相矛盾。
  // 判断条件读 #entry-list 的 data-*（服务端渲染的筛选条件），不猜 URL。
  function dropFromFilteredList(id, patch) {
    var d = (list && list.dataset) || {};
    var leaves =
      (d.unread === "1" && patch.isRead === true) ||
      (d.starred === "1" && patch.isStarred === false);
    if (!leaves) return;

    var li = listItemOf(id);
    if (!li) return;
    li.remove();
    syncStreamState();
  }

  // 用服务端返回的真值回写 DOM。不做乐观更新：
  // 点击到响应之间只有几十毫秒，先改再回滚只会让状态更难对上。
  function applyEntryFlags(id, patch) {
    var article = articleEl();
    if (article && article.getAttribute("data-entry-id") === String(id)) {
      if (typeof patch.isRead === "boolean") article.classList.toggle("is-read", patch.isRead);
      if (typeof patch.isStarred === "boolean") article.classList.toggle("is-starred", patch.isStarred);
      syncArticleTools();
    }

    var li = listItemOf(id);
    if (li && typeof patch.isRead === "boolean") li.classList.toggle("is-unread", !patch.isRead);

    setFeedBadge(patch.feedId, patch.unreadCount);
    dropFromFilteredList(id, patch);
  }

  // 已读 / 星标的唯一写入口。
  //
  // 为什么改完还要再拉一次 /partials/sidebar：左栏「全部 / 未读 / 星标」三个
  // 总数只有服务端算得准（裁旧是物理删除，前端自己加减一会跟库里的真值漂移）。
  // 一个请求换整块，比在这里手算三个数可靠。
  function patchEntry(id, payload) {
    return apiJSON("PATCH", "/api/entries/" + encodeURIComponent(id), payload).then(function (data) {
      applyEntryFlags(id, {
        isRead: data && typeof data.isRead === "boolean" ? data.isRead : undefined,
        isStarred: data && typeof data.isStarred === "boolean" ? data.isStarred : undefined,
        feedId: data && data.feedId ? data.feedId : 0,
        unreadCount: data && typeof data.unreadCount === "number" ? data.unreadCount : undefined
      });
      refreshSidebar();
      return data;
    });
  }

  function toggleRead() {
    var id = articleID();
    var article = articleEl();
    if (!id || !article) return;

    var next = !article.classList.contains("is-read");
    // 手动改过状态后要和自动已读对齐：
    //   - 标成已读：done 置真，滚动自动已读别再补一刀（用户已经表达过意图）；
    //   - 标回未读：把 done 放开并重新评估，用户又读到底时该重新计时。
    autoRead.done = next;

    patchEntry(id, { isRead: next })
      .then(function () {
        if (!next) evaluateAutoRead();
      })
      .catch(function (err) {
        // 请求失败时本地没改任何状态，把 done 还原成文章真实状态。
        autoRead.done = article.classList.contains("is-read");
        toast(err.message || "标记已读失败");
      });
  }

  function toggleStar() {
    var id = articleID();
    var article = articleEl();
    if (!id || !article) return;

    var next = !article.classList.contains("is-starred");
    patchEntry(id, { isStarred: next }).catch(function (err) {
      toast(err.message || "星标失败");
    });
  }

  // 全文抓取：POST 必须带 Content-Type: application/json（无 body 也一样传 {}），
  // 否则 csrfGuard 直接 403 csrf_content_type（见 internal/server/middleware.go）。
  //
  // 失败一个字都不动：源给的摘要必须继续可读（PLAN §2 #8「失败回落到原始摘要」）。
  function fetchContent(button) {
    var id = articleID();
    if (!id || !button) return;

    button.disabled = true;
    apiJSON("POST", "/api/entries/" + encodeURIComponent(id) + "/fetch-content", {})
      .then(function (data) {
        var content = data && typeof data.content === "string" ? data.content : "";
        if (content) replaceArticleBody(content);

        button.classList.add("is-on");
        button.setAttribute("aria-disabled", "true");
        button.setAttribute("title", "已抓取全文");
        setLabel(button, "已抓取全文");
        // disabled 保持为真：抓过的文章再点一次只会白跑一趟。
        toast(data && data.cached ? "使用已缓存的全文" : "已抓取全文");
      })
      .catch(function (err) {
        button.disabled = false;
        toast(err.message || "抓取全文失败");
      });
  }

  // content 是服务端清洗过的正文 HTML（白名单在 internal/sanitize），
  // 这里只负责把它换上去：先清空再插入，不参与任何拼接。
  function replaceArticleBody(content) {
    var bodyEl = reader ? reader.querySelector(".article-body") : null;
    if (!bodyEl) return;
    bodyEl.textContent = "";
    bodyEl.insertAdjacentHTML("afterbegin", content);
    // 正文变长了，滚动进度得重新评估（短文章变长后可能不再算「读完」）。
    evaluateAutoRead();
  }

  /* ---------- 滚动自动已读（PLAN §2 #9） ---------- */

  // 开关存 localStorage：它控制的是「这台浏览器要不要额外发一个 PATCH」，
  // 属于客户端行为而不是账号级配置，跨设备不一致可以接受，
  // 也避免为一比特新增一套 settings 读写 API（设置页同一把键，见 settings.js）。
  // 只在关闭时写 "off"，键不存在（或读不到）一律当开。
  var AUTO_READ_KEY = "zfeed.autoRead";
  var AUTO_READ_RATIO = 0.7;
  var AUTO_READ_DWELL = 2000;

  // 每篇文章只触发一次：done 一旦置真就不再发请求，换文章时整体重置。
  var autoRead = { id: "", timer: 0, done: false };

  function autoReadEnabled() {
    try {
      return window.localStorage.getItem(AUTO_READ_KEY) !== "off";
    } catch (e) {
      return true; // 隐私模式下读不到，按默认（开）处理
    }
  }

  // 阅读进度 0~1。滚动容器是 #reader 本身（app.css 里 .reader 才有 overflow-y），
  // 不是 window；短到滚不动的文章直接算 100%，否则它永远触发不了。
  function readProgress() {
    if (!reader || !reader.clientHeight) return 0; // 窄屏收起时不算读过
    var span = reader.scrollHeight - reader.clientHeight;
    if (span <= 4) return 1;
    var ratio = reader.scrollTop / span;
    return ratio > 1 ? 1 : ratio;
  }

  function stopAutoReadTimer() {
    if (autoRead.timer) window.clearTimeout(autoRead.timer);
    autoRead.timer = 0;
  }

  function resetAutoRead() {
    stopAutoReadTimer();
    autoRead.id = "";
    autoRead.done = false;
  }

  // 换文章时调用：已读的文章没什么要做的，短文章当场把定时器起起来
  // （这类文章根本不会产生 scroll 事件）。
  function armAutoRead() {
    resetAutoRead();
    var id = articleID();
    var article = articleEl();
    if (!id || !article) return;

    autoRead.id = id;
    if (article.classList.contains("is-read")) {
      autoRead.done = true;
      return;
    }
    evaluateAutoRead();
  }

  function evaluateAutoRead() {
    if (!autoRead.id || autoRead.done) return;

    // 比例掉回阈值以下就取消：必须是「停在底部」而不是「路过底部」。
    if (!autoReadEnabled() || readProgress() < AUTO_READ_RATIO) {
      stopAutoReadTimer();
      return;
    }
    if (autoRead.timer) return;
    autoRead.timer = window.setTimeout(fireAutoRead, AUTO_READ_DWELL);
  }

  function fireAutoRead() {
    autoRead.timer = 0;
    if (autoRead.done || !autoRead.id) return;
    // 定时器到期前可能已经滚回去了，再确认一次。
    if (!autoReadEnabled() || readProgress() < AUTO_READ_RATIO) return;

    autoRead.done = true; // 只发一次；失败也不重试，别反复打扰
    var id = autoRead.id;
    patchEntry(id, { isRead: true }).catch(function () {
      // 静默失败：这是后台行为，不该用 toast 打断阅读。
    });
  }

  if (reader) {
    // 直接算，不再用 requestAnimationFrame 攒帧：scroll 事件本身就是按帧合并的，
    // 而 rAF 在没有合成器帧的环境（后台标签、部分 headless）里根本不回调，
    // 那会让「滚到底自动已读」静默失效。这里只读三个布局属性，没有写操作，
    // 不会触发强制重排。
    reader.addEventListener("scroll", evaluateAutoRead);
  }

  /* ---------- 左栏 favicon 回落 ---------- */

  // 图片的 error 事件不冒泡（只在捕获阶段往下传），所以监听必须挂在 window
  // 且 capture = true，否则收不到任何一个 <img> 的加载失败。
  // 命中 .feed-icon 就把它藏起来，露出模板里已经渲染好的首字母块；404 不重试。
  window.addEventListener(
    "error",
    function (event) {
      var node = event.target;
      if (!node || !node.classList || !node.classList.contains("feed-icon")) return;
      node.classList.add("is-broken");
    },
    true
  );

  /* ---------- 左栏 ---------- */

  function currentView() {
    if (location.pathname === "/starred") return "starred";
    var params = new URLSearchParams(location.search);
    // 服务端两种写法都认：?view=unread（侧栏链接、PLAN 里的写法）
    // 与 ?unread=1（filterFromRequest 的通用布尔开关）。
    // 这里跟着双识别，是为了老书签、老链接、以及服务端降级时列表行为都不走样。
    if (params.get("unread") === "1" || params.get("view") === "unread") return "unread";
    return "all";
  }

  // 轮询左栏时要带上当前作用域（源 / 分组）。
  //
  // 左栏的选中态是按「view **加** filter」判的（见 partials/sidebar.html 里
  // 分组行的 is-active），服务端只能从查询串里知道用户在哪个源/哪个组上。
  // 只传 view 的话，60 秒一次轮询就会把高亮换成「全部」——
  // 用户在分组里读着文章，左边那一行会自己暗掉。
  // 取值与 listQuery 同源：读 #entry-list 上服务端渲染的 data-*，不猜 URL。
  function currentScopeQuery() {
    var q = new URLSearchParams();
    var d = (list && list.dataset) || {};
    if (d.feedId && d.feedId !== "0") q.set("feedId", d.feedId);
    if (d.folderId && d.folderId !== "0") q.set("folderId", d.folderId);
    return q;
  }

  function refreshSidebar() {
    var q = currentScopeQuery();
    q.set("view", currentView());
    fetch("/partials/sidebar?" + q.toString())
      .then(function (res) {
        return res.ok ? res.text() : "";
      })
      .then(function (html) {
        var sidebar = document.getElementById("sidebar");
        if (sidebar && html) sidebar.innerHTML = html;
      })
      .catch(function () {
        // 轮询失败静默处理，下一次再试。
      });
  }

  /* ---------- 左栏「全部已读」 ---------- */

  // 当前列表是不是正好在显示这个范围：是这个源、是这个分组，或者正在看「未读」。
  // 判断依据读 #entry-list 上的 data-*（服务端渲染的筛选条件），不猜 URL：
  // 同一份筛选在 ?view=unread 与 ?unread=1 两种写法下都成立。
  function listShowsScope(payload) {
    var d = (list && list.dataset) || {};
    if (d.unread === "1") return true;
    if (payload.feedId) return d.feedId === String(payload.feedId);
    if (payload.folderId) return d.folderId === String(payload.folderId);
    return false;
  }

  // 左栏每条源 / 每个分组右侧的勾按钮 = 「把这一个范围内的文章全部标已读」。
  //
  // 范围只由 payload 里那一个字段决定（internal/server/entries-api 的 handleMarkRead：
  // ids > feedId > folderId > 全库）。注意「一个范围都不给」等于**全库**全部已读，
  // 而 JSON.stringify(NaN) → null 恰好就是「没给」，所以这里必须先校验 id 是正整数：
  // 一个读歪的 data 属性不该有机会把整库未读清空。
  //
  // 成功后无条件刷左栏（未读数变了），列表只在正在看这个范围时才重取：
  // 别的地方标已读不该把用户的滚动位置与已加载的分页重置掉。
  function markAllRead(trigger, payload) {
    var scope = payload.feedId ? payload.feedId : payload.folderId;
    if (!isFinite(scope) || scope <= 0 || Math.floor(scope) !== scope) return;
    if (trigger.disabled) return;

    trigger.disabled = true;
    apiJSON("POST", "/api/entries/mark-read", payload)
      .then(function (data) {
        var updated = data && typeof data.updated === "number" ? data.updated : 0;
        toast(updated > 0 ? "已标记 " + updated + " 篇为已读" : "没有未读文章");
        refreshSidebar();
        if (listShowsScope(payload)) refreshList();
      })
      .catch(function (err) {
        toast(err.message || "标记已读失败");
        // 失败时这一行没变，按钮要能再点一次。
        trigger.disabled = false;
      });
    // 成功路径不再放开按钮：refreshSidebar 会把整块 #sidebar 换成新的 HTML，
    // 这个按钮节点连着自己的 disabled 一起被丢掉，新渲染的按钮本来就是可点的。
  }

  /* ---------- 添加订阅 ---------- */

  var dialog = document.getElementById("add-feed-dialog");

  function openAddFeed() {
    closeSidebar();
    if (!dialog) return;
    if (typeof dialog.showModal === "function") {
      dialog.showModal();
    } else {
      dialog.setAttribute("open", "");
    }
    var input = dialog.querySelector("input[name=url]");
    if (input) input.focus();
  }

  function closeDialog() {
    if (!dialog) return;
    if (typeof dialog.close === "function") {
      dialog.close();
    } else {
      dialog.removeAttribute("open");
    }
  }

  if (dialog) {
    // 点遮罩关闭：事件目标就是 dialog 本身时说明点在了 backdrop 上
    dialog.addEventListener("click", function (event) {
      if (event.target === dialog) closeDialog();
    });
  }

  var form = document.getElementById("add-feed-form");
  if (form) {
    form.addEventListener("submit", function (event) {
      event.preventDefault();
      var input = form.querySelector("input[name=url]");
      var value = (input && input.value ? input.value : "").trim();
      if (!value) return;

      var submit = form.querySelector("button[type=submit]");
      if (submit) submit.disabled = true;
      toast("正在查找订阅源…");

      apiJSON("POST", "/api/feeds", { url: value })
        .then(function (data) {
          closeDialog();
          form.reset();

          var title = data && data.feed && data.feed.title ? data.feed.title : value;
          var inserted = data && typeof data.inserted === "number" ? data.inserted : 0;
          toast(inserted > 0 ? "已添加「" + title + "」，新增 " + inserted + " 篇" : "已添加「" + title + "」，暂无新文章");

          refreshSidebar();
          refreshList();
        })
        .catch(function (err) {
          toast(err.message || "添加失败");
        })
        .then(function () {
          if (submit) submit.disabled = false;
        });
    });
  }

  /* ---------- 全局点击委托 ---------- */

  document.addEventListener("click", function (event) {
    // event.target 可能是 document 本身（点到空白处），它没有 closest。
    var target = event.target instanceof Element ? event.target : null;
    if (!target) return;

    // 列表项：拦下跳转，改为在阅读区展开
    var hit = target.closest("#entry-list [data-entry-id]");
    if (hit) {
      event.preventDefault();
      openEntry(hit.getAttribute("data-entry-id"));
      return;
    }

    var trigger = target.closest("[data-action]");
    if (!trigger) return;

    switch (trigger.dataset.action) {
      case "toggle-sidebar":
        openSidebar();
        break;
      case "close-sidebar":
        closeSidebar();
        break;
      case "add-feed":
        openAddFeed();
        break;
      case "close-dialog":
        closeDialog();
        break;
      case "close-reader":
        body.classList.remove("is-reading");
        // 收起阅读区时把自动已读的状态清掉：定时器不该在看不见的文章上跑。
        resetAutoRead();
        break;
      case "toggle-read":
        toggleRead();
        break;
      case "toggle-star":
        toggleStar();
        break;
      case "fetch-content":
        fetchContent(trigger);
        break;
      // 左栏行尾的两个勾按钮。挂在这条既有的 document 委托上是刻意的：
      // 侧栏每 60s 会被 refreshSidebar 整块换掉，行上的监听器会随节点一起消失，
      // 只有 document（不受 innerHTML 影响）上的委托能活下来。
      // 它俩的 data-action 与下面几个既有动作不重名，也不会落进
      // 「#entry-list [data-entry-id]」那条更早的分支（侧栏没有 data-entry-id）。
      case "mark-feed-read":
        markAllRead(trigger, { feedId: Number(trigger.dataset.feedId || "") });
        break;
      case "mark-folder-read":
        markAllRead(trigger, { folderId: Number(trigger.dataset.folderId || "") });
        break;
      case "refresh-all":
        toast("正在刷新全部订阅源…");
        apiJSON("POST", "/api/refresh", undefined)
          .then(function (data) {
            var inserted = (data && data.inserted) || 0;
            var failed = (data && data.failed) || 0;
            toast(failed > 0 ? "刷新完成，新增 " + inserted + " 篇，" + failed + " 个源失败" : "刷新完成，新增 " + inserted + " 篇");
            refreshSidebar();
            refreshList();
          })
          .catch(function (err) {
            toast(err.message || "刷新失败");
          });
        break;
    }
  });

  /* ---------- 窄屏抽屉 ---------- */

  function openSidebar() {
    body.classList.add("sidebar-open");
  }

  function closeSidebar() {
    body.classList.remove("sidebar-open");
  }

  document.addEventListener("keydown", function (event) {
    if (event.key === "Escape") {
      closeSidebar();
      body.classList.remove("is-reading");
      resetAutoRead();
    }
  });

  /* ---------- 启动 ---------- */

  syncStreamState();
  watchSentinel();
  // 未读数每 60s 轮询一次，不上 SSE / WebSocket（PLAN §6）。
  setInterval(refreshSidebar, 60000);
})();
