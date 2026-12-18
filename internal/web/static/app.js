// 竹简 zfeed — 原生 JS，无框架、无构建链。
//
// 只做这几件事：
// 1. 点列表项 → 拉 /partials/reader/{id} 替换阅读区，并静默把这篇标为已读
// 2. 滚到底 → 拉 /partials/entries 追加下一页
// 3. 左栏未读数每 60s 轮询刷新
// 4. 窄屏导航抽屉与轻提示
// 5. 阅读区工具条：已读 / 星标 / 全文抓取 / 图片开关（PATCH、POST /api/entries/…）
// 6. 打开「只给了摘要」的文章时自动抓一次全文（固定行为，没有开关）
// 7. 左栏 favicon 加载失败时回落到首字母块
// 8. 左栏「全部已读」：按源（唯一入口是右键菜单，见第 9 条）
// 9. 右键菜单：左栏订阅源 → 全部标为已读；中间栏列表 → 刷新当前列表
// 10. 三栏分栏线：左右拖拽 / 方向键调宽，双击恢复默认（宽度的存取在 theme.js 的 zfeedLayout）
//
// 「添加订阅」不在本文件里：那条流程已经搬进设置页（static/settings.js），
// 左栏顶上的「+」换成了设置图标。
//
// 已读机制（2026-12-11 定稿）：**打开即已读，没有开关**。
// 之前那套「正文滚过 70% 且停留 2s 才算读过」已整套删除：它要求用户停在底部，
// 短文章与「打开扫一眼就走了」的阅读方式都对不上，还给前端留了一个定时器 +
// 滚动监听 + 一次性标记的状态机。现在唯一的判定就是「点开了这篇」。
// 代价是「点错一篇也会标已读」，靠工具条的「未读」一键改回来即可。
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
  //
  // 「500」与「真空列表」必须分开处理：非 2xx 时直接 throw 落到下面的 catch，
  // DOM 一个字符都不动（只弹提示）；只有 200 + 空 body 才是「这个视图确实没有文章」，
  // 那种合法状态才清空列表。之前用 `res.ok ? res.text() : ""` 把两者折成同一个
  // 空串，一次 500 就会把屏幕上的文章全抹掉、还没有任何提示 —— 数据没丢，
  // 但用户会以为文章全没了。
  function refreshList() {
    if (!list) return;
    fetch("/partials/entries?" + listQuery(""))
      .then(function (res) {
        if (!res.ok) throw new Error("refresh failed");
        return res.text();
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
        // 打开即已读：必须在 syncArticleTools 之后，让按钮标签跟着新状态走。
        markOpenedAsRead(id);
        // 自动抓全文与已读是两件独立的事：前者往库里补正文，后者改一个状态位。
        // 两个请求都异步，这里的先后只决定发起顺序，谁也不等谁。
        armAutoFullText();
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

  /* ---------- 阅读区工具条：图片开关 ---------- */

  // 默认行为跟随设置页的「无图模式」。键与 theme.js 的 IMAGES_KEY、
  // settings.js 的 NO_IMAGES_KEY 是同一把（zfeed.noImages，值 "on" 表示无图）。
  //
  // 这里只读、从不写：工具条那颗按钮改的是「当前这一篇」的临时覆盖，
  // 不写 localStorage 也不写库。改默认行为请去设置页 —— 两处都能写同一把键的话，
  // 用户会分不清「我关的是这篇还是全部」。
  var NO_IMAGES_KEY = "zfeed.noImages";

  // 读不到存储（隐私模式 / 被禁用）按 false，即「显示图片」：
  // 宁可多显示，也不要凭空把正文里的图片藏掉。
  function imagesHiddenByDefault() {
    try {
      return window.localStorage.getItem(NO_IMAGES_KEY) === "on";
    } catch (e) {
      return false;
    }
  }

  // 当前这一篇的图片到底显不显示：文章上的覆盖 class 优先，没覆盖就看默认值。
  // 与 app.css 里那两条规则同构，改任何一边都要对齐另一边。
  function articleImagesVisible(article) {
    if (!article) return true;
    if (article.classList.contains("images-force-show")) return true;
    if (article.classList.contains("images-force-hide")) return false;
    return !imagesHiddenByDefault();
  }

  // 把「图片当前可见」翻译成按钮的文案 / title / 两个图标的显隐。
  //
  // 两个 SVG 都常驻 DOM，这里只切 style.display：SVG 上的 hidden 属性在部分浏览器
  // 不生效（它没有 HTML 元素那套呈现规则），display 没有这个问题。
  // 用 style 属性是 CSP 下唯一可行的做法，与右键菜单定位同一条理由：
  // style-src 'self' 只拦 <style> 与 style="" 的属性解析，CSSOM 直接赋值不受影响。
  //
  // 刻意**不设 aria-pressed**：这颗按钮的文案是动作（关闭图片 / 加载图片），
  // 不是状态，读屏会把它念成「关闭图片，已按下」，让人以为再按一次是取消按下。
  // 状态由图标与文案本身表达；aria-pressed 只留给文案是状态的那两颗（已读 / 星标）。
  function syncImagesButton(article) {
    var btn = article.querySelector('[data-action="toggle-images"]');
    if (!btn) return;

    var visible = articleImagesVisible(article);
    setLabel(btn, visible ? "关闭图片" : "加载图片");
    btn.setAttribute("title", visible ? "仅为当前文章关闭图片" : "仅为当前文章加载图片");

    var showIcon = btn.querySelector(".tool-img-show");
    var hideIcon = btn.querySelector(".tool-img-hide");
    if (showIcon) showIcon.style.display = visible ? "" : "none";
    if (hideIcon) hideIcon.style.display = visible ? "none" : "";
  }

  // 点一下图片开关：只影响当前这一篇。
  //
  // 覆盖 class 只在「目标状态与默认值不同」时才加，相同时两个 class 都摘掉 ——
  // 这样再点一次等于「恢复跟随设置」，而不是在文章上留一个与设置同向的死覆盖
  // （那样用户之后去设置页改无图模式，这一篇会莫名其妙不跟着走）。
  //
  // 不做任何持久化：openEntry 会整块替换阅读区的 DOM，覆盖随旧节点一起消失。
  // button 参数只用于确认它确实属于当前文章（工具条与正文是一起换的，
  // 万一将来多一条更快的异步路径换了工具条，也不该改到别的文章上）。
  function toggleArticleImages(button) {
    var article = articleEl();
    if (!button || !article || !article.contains(button)) return;

    var target = !articleImagesVisible(article);
    article.classList.remove("images-force-show", "images-force-hide");
    if (target !== !imagesHiddenByDefault()) {
      article.classList.add(target ? "images-force-show" : "images-force-hide");
    }
    syncArticleTools();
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

    // 图片按钮的显隐由「默认值 + 覆盖 class」共同决定，与上面两个只读文章状态的
    // 按钮不同，所以抽成单独一个函数，免得这里塞进第三段几乎一样的赋值。
    syncImagesButton(article);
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
  //
  // opts.keepInList 为真时**不**把这一项从筛选列表里摘掉。唯一的使用者是
  // 「打开即已读」：在「未读」视图里点开一篇，如果立刻把它从列表里删掉，
  // 用户右手刚点完，左手那一条就没了，连标题都来不及看清。这里只更新它的
  // is-unread class（视觉上从加粗变常规）与左栏未读数，行留到下次刷新才消失。
  function applyEntryFlags(id, patch, opts) {
    var article = articleEl();
    if (article && article.getAttribute("data-entry-id") === String(id)) {
      if (typeof patch.isRead === "boolean") article.classList.toggle("is-read", patch.isRead);
      if (typeof patch.isStarred === "boolean") article.classList.toggle("is-starred", patch.isStarred);
      syncArticleTools();
    }

    var li = listItemOf(id);
    if (li && typeof patch.isRead === "boolean") li.classList.toggle("is-unread", !patch.isRead);

    setFeedBadge(patch.feedId, patch.unreadCount);
    if (opts && opts.keepInList) return;
    dropFromFilteredList(id, patch);
  }

  // 已读 / 星标的唯一写入口。
  //
  // 为什么改完还要再拉一次 /partials/sidebar：左栏「全部 / 未读 / 星标」三个
  // 总数只有服务端算得准（裁旧是物理删除，前端自己加减一会跟库里的真值漂移）。
  // 一个请求换整块，比在这里手算三个数可靠。
  function patchEntry(id, payload, opts) {
    return apiJSON("PATCH", "/api/entries/" + encodeURIComponent(id), payload).then(function (data) {
      applyEntryFlags(
        id,
        {
          isRead: data && typeof data.isRead === "boolean" ? data.isRead : undefined,
          isStarred: data && typeof data.isStarred === "boolean" ? data.isStarred : undefined,
          feedId: data && data.feedId ? data.feedId : 0,
          unreadCount: data && typeof data.unreadCount === "number" ? data.unreadCount : undefined
        },
        opts
      );
      refreshSidebar();
      return data;
    });
  }

  // 打开文章即标已读。
  //
  // 已经是已读的直接返回（绝大多数重新打开的文章走这里，省一次 PATCH）。
  // 失败只在 console 留痕、不弹 toast：打开一篇文章是我们的默认动作，
  // 后台补一个状态位失败不该用提示条打断阅读 —— 用户没做错任何事。
  //
  // keepInList 的理由见 applyEntryFlags：列表项要留到下次刷新。
  function markOpenedAsRead(id) {
    if (!id) return;
    var article = articleEl();
    if (!article || article.getAttribute("data-entry-id") !== String(id)) return;
    if (article.classList.contains("is-read")) return;

    patchEntry(id, { isRead: true }, { keepInList: true }).catch(function (err) {
      if (window.console && window.console.warn) {
        window.console.warn("打开即已读失败：", err && err.message ? err.message : err);
      }
    });
  }

  // 手动点工具条的「已读 / 未读」。与「打开即已读」分开写：
  // 这条是用户的显式动作，失败必须让他知道（toast），且要按当前视图规则摘行
  // （未读视图里标已读，这一行就该消失）。
  function toggleRead() {
    var id = articleID();
    var article = articleEl();
    if (!id || !article) return;

    var next = !article.classList.contains("is-read");
    patchEntry(id, { isRead: next }).catch(function (err) {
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
  //
  // silent 是给「自动展开」用的：那条路径每打开一篇就跑一次，成功与失败都提示
  // 会变成连篇打扰，所以静默模式只在 console 里留痕。手动点按钮仍走原来的提示。
  function fetchContent(button, silent) {
    var id = articleID();
    if (!id || !button) return Promise.resolve();

    // 抓取期间用户可能已经点开另一篇：那时 reader 里换成了别人的 DOM，
    // 把这一篇的正文插进去就等于给新文章贴旧内容。所有回写前都要核对 id。
    function stillCurrent() {
      return articleID() === String(id);
    }

    button.disabled = true;
    return apiJSON("POST", "/api/entries/" + encodeURIComponent(id) + "/fetch-content", {})
      .then(function (data) {
        if (!stillCurrent()) return;

        var content = data && typeof data.content === "string" ? data.content : "";
        if (content) replaceArticleBody(content);

        button.classList.add("is-on");
        button.setAttribute("aria-disabled", "true");
        button.setAttribute("title", "已抓取全文");
        setLabel(button, "已抓取全文");
        // 抓到了就不再自动触发：数据属性是前端判断依据，删掉它比留一个 true 更明确。
        var article = articleEl();
        if (article) article.removeAttribute("data-auto-fulltext");
        // disabled 保持为真：抓过的文章再点一次只会白跑一趟。
        if (!silent) toast(data && data.cached ? "使用已缓存的全文" : "已抓取全文");
      })
      .catch(function (err) {
        if (!stillCurrent()) return;
        // 静默模式失败也不弹提示：摘要还在，用户没有损失，不需要为后台行为分心。
        if (silent) {
          if (window.console && window.console.warn) {
            window.console.warn("自动展开全文失败：", err && err.message ? err.message : err);
          }
          button.disabled = false;
          return;
        }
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
  }

  /* ---------- 打开文章时自动展开全文（PLAN §2 #8） ---------- */

  // 这是固定行为，没有开关：以前有一把 localStorage["zfeed.autoFullText"]
  // 让用户能关掉，但「源只给摘要」是每篇文章各自的属性，服务端已经判过
  // （needsAutoFullText → data-auto-fulltext），能抓就该抓；关掉它只是把
  // 「摘要只有两行」留给用户自己承受。设置页对应的开关已一并删除。
  //
  // 这里刻意**不存**任何「这篇已经抓过」的状态。
  //
  // 曾经有过 autoFullText = { id, done } 两个字段，但 done 在发请求的同一行就被置真、
  // 唯一的读取点是「换文章时整体重置」，等于一个永远为真的假闸门 —— 它写了但从没起过
  // 作用，读代码的人却会以为重复打开不会重复请求。现在按事实来：
  //   - 判定「这篇值不值得抓」全在服务端（needsAutoFullText → data-auto-fulltext），
  //     前端没有第二份判断，也就不需要记住判过了什么；
  //   - armAutoFullText 只在 openEntry 里调用一次，没有重复触发的路径；
  //   - 重开同一篇时后端已有缓存正文（entries.content），fetch-content 直接回
  //     cached:true，不会真的再抓一遍原站 —— 去重是后端的职责，不该在前端再抄一份。
  //
  // 换文章后调用一次。服务端已经判定过「这篇值不值得抓」（needsAutoFullText：
  // 没有缓存正文、有 http(s) 原文地址、摘要短或写着「阅读全文」），这里只按它给的
  // 数据属性走，不重复判断一遍摘要长短 —— 判定逻辑只该有一份。
  //
  // 按钮 disabled 时要跳过：那表示这篇已经有正文了（模板按 Entry.Content 禁用）。
  function armAutoFullText() {
    var article = articleEl();
    var id = articleID();
    if (!article || !id) return;
    if (article.getAttribute("data-auto-fulltext") !== "1") return;

    var button = article.querySelector('[data-action="fetch-content"]');
    if (!button || button.disabled) return;

    // 静默模式：成功不弹「已抓取全文」，失败只在 console 留痕。
    // 否则每打开一篇带导语的文章都要弹一次，正读着正文时非常吵。
    fetchContent(button, true);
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

  // 轮询左栏时要带上当前作用域（源）。
  //
  // 左栏的选中态是按「view **加** filter」判的（见 partials/sidebar.html 里
  // 源行的 is-active 与 nav-item 的 is-active），服务端只能从查询串里知道
  // 用户在哪个源上。只传 view 的话，60 秒一次轮询就会把高亮换成「全部」——
  // 用户在某个源里读着文章，左边那一行会自己暗掉。
  // 取值与 listQuery 同源：读 #entry-list 上服务端渲染的 data-*，不猜 URL。
  function currentScopeQuery() {
    var q = new URLSearchParams();
    var d = (list && list.dataset) || {};
    if (d.feedId && d.feedId !== "0") q.set("feedId", d.feedId);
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

  // 当前列表是不是正好在显示这个范围：是这个源，或者正在看「未读」。
  // 判断依据读 #entry-list 上的 data-*（服务端渲染的筛选条件），不猜 URL：
  // 同一份筛选在 ?view=unread 与 ?unread=1 两种写法下都成立。
  function listShowsScope(payload) {
    var d = (list && list.dataset) || {};
    if (d.unread === "1") return true;
    if (payload.feedId) return d.feedId === String(payload.feedId);
    return false;
  }

  // 「把这一个源的文章全部标已读」。
  //
  // 入口只剩一个：左栏订阅源行上的右键菜单（行尾那颗勾按钮已删）。
  //
  // 范围只由 payload 里那一个字段决定（internal/server/entries_api.go 的
  // handleMarkRead：ids > feedId > 全库）。注意「一个范围都不给」等于**全库**
  // 全部已读，而 JSON.stringify(NaN) → null 恰好就是「没给」，所以这里必须先
  // 校验 id 是正整数：一个读歪的 data 属性不该有机会把整库未读清空。
  //
  // 成功后无条件刷左栏（未读数变了），列表只在正在看这个范围时才重取：
  // 别的地方标已读不该把用户的滚动位置与已加载的分页重置掉。
  //
  // 返回 Promise 是给右键菜单用的：那个入口不在 #sidebar 里，不会被
  // refreshSidebar 的重建顺手换掉，只能自己放开 disabled。
  function markAllRead(trigger, payload) {
    var scope = payload.feedId;
    if (!isFinite(scope) || scope <= 0 || Math.floor(scope) !== scope) return Promise.resolve();
    if (trigger.disabled) return Promise.resolve();

    trigger.disabled = true;
    return apiJSON("POST", "/api/entries/mark-read", payload)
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
        throw err;
      });
    // 成功路径不再放开按钮：refreshSidebar 会把整块 #sidebar 换成新的 HTML，
    // 这个按钮节点连着自己的 disabled 一起被丢掉，新渲染的按钮本来就是可点的。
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
      case "close-reader":
        body.classList.remove("is-reading");
        // 这里不需要做任何清理：自动全文是一次性的（openEntry 里发完就不再挂着），
        // 「打开即已读」同理 —— 收起阅读区只改视觉状态。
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
      // 图片开关：只改当前这一篇（默认行为来自设置页的无图模式）。
      case "toggle-images":
        toggleArticleImages(trigger);
        break;
      // 右键菜单里的「全部标为已读」—— 这是「按源全部已读」现在唯一的入口。
      // 菜单节点不在 #sidebar 里、不会被 refreshSidebar 整块换掉，
      // 所以这里要自己把 disabled 放开（从前行内按钮靠重建节点复位）。
      case "ctx-mark-read":
        var ctxID = ctxFeedID;
        hideCtxMenu();
        if (ctxID > 0) {
          markAllRead(trigger, { feedId: ctxID }).then(
            function () {
              trigger.disabled = false;
            },
            function () {
              trigger.disabled = false;
            }
          );
        }
        break;
      // 中间栏列表的右键「刷新」：直接复用 refreshList()，没有第二份请求逻辑。
      // 成功不给 toast —— 列表整块重渲染本身就是反馈（真没变化时也说明就是最新）；
      // 失败由 refreshList 内部统一 toast("刷新列表失败")，这里不重复提示。
      // 只重取第一页，不动当前筛选与阅读区：右键不该顺手改掉用户正在看的东西。
      case "ctx-refresh-list":
        hideCtxMenu();
        refreshList();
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

  /* ---------- 右键菜单（左栏订阅源 / 中间栏文章列表） ---------- */

  // 为什么挂在 document 而不是被右键的节点上：#sidebar 每 60s 被 refreshSidebar
  // 用 innerHTML 整块换掉，#entry-list 在刷新与翻页时也会重建，挂在行内的监听器
  // 会随节点一起消失；只有 document 不受 innerHTML 影响。命中判定用 closest 往上找。
  //
  // 不做移动端长按：左栏的「全部标为已读」在触屏上确实没有入口，
  // 但列表的「刷新」可以用浏览器自带的下拉刷新整页重载（同一份数据，
  // 只是连左栏一起重取一次）。长按要自己实现计时 + 移动取消 + 与滚动手势抢事件，
  // 属于重复入口、收益很低。
  // 两个菜单共用这一段取舍。
  var feedMenu = document.getElementById("feed-ctx-menu");
  var listMenu = document.getElementById("list-ctx-menu");

  // 左栏菜单当前指向的源 id。侧栏重建 DOM 不影响它 —— 它是纯数字，不引用节点。
  var ctxFeedID = 0;

  // 两个菜单只有一个会显示，所以一个 hide 管两个：不清干净就会留下幽灵菜单。
  function hideCtxMenu() {
    if (feedMenu) feedMenu.hidden = true;
    if (listMenu) listMenu.hidden = true;
    ctxFeedID = 0;
  }

  // 把菜单摆到 (x, y)：只负责定位，不管显隐与「记哪个源」——
  // 两个菜单的定位规则完全一样，抽出来避免抄第二份边界计算。
  function placeCtxMenu(menu, x, y) {
    if (!menu) return;

    var margin = 8;
    // 先显示再量尺寸：hidden 时 offsetWidth/Height 都是 0，量不出真实边框盒。
    // 直接量 getBoundingClientRect 而不是预估宽度，文案改长了也不会错位。
    var rect = menu.getBoundingClientRect();
    var left = x;
    var top = y;
    // 视口边界翻转：贴近右/下边缘时改成向左/向上展开，避免菜单被截掉一半。
    if (left + rect.width + margin > window.innerWidth) left = Math.max(margin, x - rect.width);
    if (top + rect.height + margin > window.innerHeight) top = Math.max(margin, y - rect.height);

    // 用 style 属性而不是 class 定位：坐标是运行时的任意值，class 表达不了。
    // CSP style-src 'self' 只拦 <style> 与 style="" 属性解析，
    // CSSOM 直接赋属性（theme.js 也在用）不受影响。
    menu.style.left = left + "px";
    menu.style.top = top + "px";
  }

  // 显示 menu 并关掉另一个。先 hideCtxMenu 是对的：它清 ctxFeedID，
  // 所以调用方要在它之后再把这次的目标 id 写回去。
  function showCtxMenu(menu, x, y) {
    if (!menu) return;
    hideCtxMenu();
    menu.hidden = false;
    placeCtxMenu(menu, x, y);
  }

  document.addEventListener("contextmenu", function (event) {
    var target = event.target instanceof Element ? event.target : null;
    if (!target) return;

    // 优先级：左栏订阅源行 > 中间栏列表。两者结构上不重叠（侧栏不在 #entry-list 里，
    // 列表行没有 .feed-item），但顺序写死更抗以后的结构变动。
    var item = target.closest("#sidebar .feed-item");
    if (item) {
      var feedId = Number(item.getAttribute("data-feed-id") || "");
      // 读歪的 data 属性不许有机会调用「按源已读」：id 必须是正整数。
      if (!isFinite(feedId) || feedId <= 0 || Math.floor(feedId) !== feedId) {
        hideCtxMenu();
        return;
      }
      event.preventDefault();
      showCtxMenu(feedMenu, event.clientX, event.clientY);
      // 放在 showCtxMenu 之后：它内部的 hideCtxMenu 会先清空 ctxFeedID。
      ctxFeedID = feedId;
      return;
    }

    // 中间栏：列出条目、空列表的空白区、滚动条内边距都算 —— 用
    // closest("#entry-list") 而不是 closest("li.item")，列表空的时候右键才有菜单。
    if (target.closest("#entry-list")) {
      event.preventDefault();
      showCtxMenu(listMenu, event.clientX, event.clientY);
      return;
    }

    // 右键别处：不接管浏览器原生菜单，但把我们这个关掉，避免它留在屏幕上。
    hideCtxMenu();
  });

  // 点任意位置、滚动（含 #entry-list 自己的滚动容器，所以用捕获）、
  // 窗口尺寸变化都要收起菜单。单独注册一个监听器而不塞进主委托：
  // 主委托在「点列表项」等分支里会提前 return，漏掉关闭就会留一个幽灵菜单。
  document.addEventListener("click", hideCtxMenu);
  window.addEventListener("scroll", hideCtxMenu, true);
  window.addEventListener("resize", hideCtxMenu);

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
      hideCtxMenu();
      body.classList.remove("is-reading");
    }
  });

  /* ---------- 三栏分栏拖拽 ---------- */

  // 宽度计算、上下限、localStorage 读写全在 theme.js 的 window.zfeedLayout 里：
  // 那份逻辑必须在 <head> 同步执行才能避免刷新时先闪一帧默认宽度，这里只负责
  // 指针 / 键盘交互，不复制第二份夹取规则。
  function initResizers() {
    var layout = window.zfeedLayout;
    var handles = document.querySelectorAll(".splitter[data-resizer]");
    if (!layout || !handles.length) return;

    var i;
    for (i = 0; i < handles.length; i++) {
      bindResizer(handles[i], layout, syncResizers);
    }
    syncResizers();
    // theme.js 的 resize 监听先注册（<head> 先跑），这里排在它后面，
    // 读到的已经是按新视口夹过的宽度；这里只负责把 aria-valuenow 对齐。
    window.addEventListener("resize", syncResizers);

    function syncResizers() {
      var w = layout.get();
      for (var j = 0; j < handles.length; j++) {
        var handle = handles[j];
        var which = handle.getAttribute("data-resizer");
        var value = Math.round(which === "sidebar" ? w.sidebar : w.stream);
        handle.setAttribute("aria-valuenow", String(value));
      }
    }
  }

  function bindResizer(handle, layout, syncResizers) {
    var which = handle.getAttribute("data-resizer");
    var drag = null;

    function widthOf(w) {
      return which === "sidebar" ? w.sidebar : w.stream;
    }

    // 按「拖动的是哪一条线」把新宽度放回语义位置：左线改 sidebar，右线改 stream。
    function applyWidth(next, other, persist) {
      if (which === "sidebar") return layout.set(next, other, persist);
      return layout.set(other, next, persist);
    }

    function onPointerMove(event) {
      if (!drag || event.pointerId !== drag.pointerId) return;
      var delta = event.clientX - drag.startX;
      if (delta !== 0) drag.moved = true;
      applyWidth(drag.startWidth + delta, drag.otherWidth, false);
      syncResizers();
    }

    function finishDrag(event) {
      if (!drag) return;
      if (event && event.pointerId !== undefined && event.pointerId !== drag.pointerId) return;
      var pointerId = drag.pointerId;
      var moved = drag.moved;
      drag = null;
      handle.classList.remove("is-dragging");
      body.classList.remove("is-resizing");
      if (handle.releasePointerCapture && handle.hasPointerCapture && handle.hasPointerCapture(pointerId)) {
        handle.releasePointerCapture(pointerId);
      }
      // 拖拽过程中不写 localStorage，松手才落盘当前（已夹过的）宽度；
      // 只是点了一下没拖动就不必写。
      if (moved) {
        var w = layout.get();
        layout.set(w.sidebar, w.stream, true);
      }
      syncResizers();
    }

    handle.addEventListener("pointerdown", function (event) {
      if (event.button !== undefined && event.button !== 0) return;
      var w = layout.get();
      drag = {
        pointerId: event.pointerId,
        startX: event.clientX,
        startWidth: widthOf(w),
        otherWidth: which === "sidebar" ? w.stream : w.sidebar,
        moved: false
      };
      handle.classList.add("is-dragging");
      body.classList.add("is-resizing");
      if (handle.setPointerCapture) handle.setPointerCapture(event.pointerId);
    });
    handle.addEventListener("pointermove", onPointerMove);
    handle.addEventListener("pointerup", function (event) {
      onPointerMove(event);
      finishDrag(event);
    });
    handle.addEventListener("pointercancel", finishDrag);
    handle.addEventListener("lostpointercapture", finishDrag);

    // 双击恢复两栏默认宽度（240 / 380）。
    handle.addEventListener("dblclick", function () {
      layout.reset(true);
      syncResizers();
    });

    // 键盘：左右方向键每次 16px，按住 Shift 每次 48px；与拖拽走同一套上下限。
    handle.addEventListener("keydown", function (event) {
      if (event.key !== "ArrowLeft" && event.key !== "ArrowRight") return;
      var step = event.shiftKey ? 48 : 16;
      var dir = event.key === "ArrowRight" ? 1 : -1;
      var w = layout.get();
      applyWidth(widthOf(w) + dir * step, which === "sidebar" ? w.stream : w.sidebar, true);
      syncResizers();
      event.preventDefault();
    });
  }

  /* ---------- 启动 ---------- */

  syncStreamState();
  initResizers();
  watchSentinel();
  // 未读数每 60s 轮询一次，不上 SSE / WebSocket（PLAN §6）。
  setInterval(refreshSidebar, 60000);
})();
