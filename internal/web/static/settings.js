// 竹简 zfeed — 设置页的订阅源管理，原生 JS，无框架、无构建链。
//
// 只做八件事：
// 1. 改标题（PATCH title）
// 2. 改抓取间隔（PATCH intervalMin）
// 3. 改缓存上限（PATCH maxEntries）
// 4. 刷单个源（POST /refresh）
// 5. 删源（DELETE，先过原生 dialog 确认）
// 6. 轻提示
// 7. 阅读偏好（localStorage）：正文滚到底自动标已读
// 8. 外观偏好（localStorage）：浅色 / 深色 / 跟随系统
//
// 行的 HTML 全部由服务端模板产出，这里只改 value / textContent / class，
// 不拼任何结构（CSP 也禁掉了内联脚本与 eval）。
//
// 与后端的约定（改之前先读 internal/server/api.go）：
//   PATCH  /api/feeds/{id}         → {feed: {...}}  返回更新后的整行，直接拿来刷行
//   DELETE /api/feeds/{id}         → {ok: true}
//   POST   /api/feeds/{id}/refresh → {inserted: n}  不返回 feed
//
// 所有写操作都必须带 Content-Type: application/json，否则 csrfGuard 直接 403
// （见 internal/server/middleware.go）——DELETE 没有请求体也一样要带。
//
// 为什么刷新/删除后整页重取，而不是就地改这一行：
//   抓取完 syncjob 会立刻按 max_entries 裁旧（internal/syncjob/syncjob.go），
//   「未读 + inserted」在源吃满上限时必然算错（实测：inserted=5，未读 62 → 50）；
//   删源还会改掉「存储」面板里的文章总数。这两个数只有服务端知道，
//   前端猜测只会给出错的数字。提示文案通过 sessionStorage 跨重载保留，
//   用户看到的仍然是「刷新完成，新增 N 篇」而不是一片空白。
//   PATCH 通常只改配置，响应里的 feed 就是库里的真值，这时只刷本行。
//   例外是上限调小：handlePatchFeed 会同步裁旧（internal/server/api.go），
//   文章总数会跟着掉，那一支也得整页重取 —— 判断依据见 applyFeed 的返回值。

(function () {
  "use strict";

  // 与 internal/store/feeds.go 的 ClampInterval / ClampMaxEntries 一致。
  // 后端会夹取，前端只是提前拦掉明显越界的输入，别在这里另定一套范围。
  var INTERVAL_MIN = 5;
  var INTERVAL_MAX = 1440;
  var MAX_ENTRIES_MIN = 50;
  var MAX_ENTRIES_MAX = 5000;

  // 重载后要显示的提示。
  var FLASH_KEY = "zfeed.settings.flash";

  var tbody = document.querySelector("#feeds-table tbody");
  var dialog = document.getElementById("feed-delete-dialog");
  var dialogText = document.getElementById("feed-delete-text");
  var confirmButton = dialog ? dialog.querySelector('[data-action="confirm-delete"]') : null;

  // 同一个源同时只允许一个写请求在飞；键是 feed id。
  // 用 Object.create(null) 而不是 {}：别让 __proto__ 之类的键名生效。
  var busy = Object.create(null);

  // 等待确认删除的行。
  var pendingDelete = null;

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

  // sessionStorage 在隐私模式/被禁用时会抛，包一层；丢了提示不算故障。
  function setFlash(message) {
    try {
      window.sessionStorage.setItem(FLASH_KEY, message);
    } catch (e) {
      /* 存不下就算了 */
    }
  }

  function takeFlash() {
    try {
      var message = window.sessionStorage.getItem(FLASH_KEY);
      if (message) {
        window.sessionStorage.removeItem(FLASH_KEY);
        return message;
      }
    } catch (e) {
      /* 读不到就算了 */
    }
    return "";
  }

  // 提示 → 重载：让服务端把这一屏重新渲染一遍，数字必然是库里的真值。
  function flashAndReload(message) {
    setFlash(message);
    window.location.reload();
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

  /* ---------- 时间与数字 ---------- */

  // 分档与 internal/server/pages.go 的 lastFetchRelText 完全一致。
  // 空串表示从未抓取；解析失败（脏数据）显示破折号。
  function relText(iso) {
    if (!iso) return "从未";
    var t = new Date(iso);
    if (isNaN(t.getTime())) return "—";
    var diff = Date.now() - t.getTime();
    if (diff < 60 * 1000) return "刚刚";
    if (diff < 60 * 60 * 1000) return Math.floor(diff / (60 * 1000)) + " 分钟前";
    if (diff < 24 * 60 * 60 * 1000) return Math.floor(diff / (60 * 60 * 1000)) + " 小时前";
    return Math.floor(diff / (24 * 60 * 60 * 1000)) + " 天前";
  }

  // 严格读整数：空串、小数、"12abc" 一律算非法。
  function readInt(input) {
    var raw = String(input.value || "").trim();
    if (raw === "") return NaN;
    var n = Number(raw);
    if (!isFinite(n) || Math.floor(n) !== n) return NaN;
    return n;
  }

  /* ---------- DOM 小工具 ---------- */

  // 服务端现在给 Feed 加了 json tag，响应键已是 camelCase（title/intervalMin…）。
  // 这里仍同时认 Go 字段名，是为了兼容加了 tag 之前部署的实例：
  // 前后端滚动升级时（还没发新版后端、浏览器里还是新 JS）不至于一下子全读不到值。
  function pick(obj, upper, lower) {
    if (!obj) return undefined;
    if (obj[upper] !== undefined) return obj[upper];
    return obj[lower];
  }

  function rowOf(el) {
    var node = el;
    while (node && node !== document) {
      if (node.getAttribute && node.getAttribute("data-feed-id")) return node;
      node = node.parentNode;
    }
    return null;
  }

  function feedID(row) {
    return Number(row.getAttribute("data-feed-id"));
  }

  function fieldInput(row, field) {
    return row.querySelector('[data-field="' + field + '"]');
  }

  // 禁用整行：输入框与按钮都改不到数据，也不会给出「点了没反应」的错觉。
  function setBusy(row, on) {
    var id = feedID(row);
    if (on) busy[id] = true;
    else delete busy[id];

    var controls = row.querySelectorAll("input, button");
    for (var i = 0; i < controls.length; i++) controls[i].disabled = on;
  }

  function setValue(row, field, value) {
    var input = fieldInput(row, field);
    if (!input || value === undefined || value === null) return;
    var text = String(value);
    input.value = text;
    // defaultValue 当「服务端已确认的值」用：回滚与「值没变就不发请求」都靠它。
    input.defaultValue = text;
  }

  function setUnread(row, count) {
    var el = row.querySelector('[data-role="unread"]');
    if (!el) return;
    el.textContent = String(count);
    if (count === 0) el.classList.add("is-zero");
    else el.classList.remove("is-zero");
  }

  function setLastFetch(row, iso) {
    var el = row.querySelector('[data-role="last-fetch"]');
    if (!el) return;
    el.setAttribute("data-last-fetch", iso || "");
    el.textContent = relText(iso);
    el.title = iso ? iso + " UTC" : "从未抓取";
  }

  function setStatus(row, errorCount, lastError) {
    var el = row.querySelector('[data-role="status"]');
    if (!el) return;
    if (errorCount > 0) {
      el.textContent = "异常 ×" + errorCount;
      el.classList.add("is-bad");
      if (lastError) el.title = lastError;
      else el.removeAttribute("title");
    } else {
      el.textContent = "正常";
      el.classList.remove("is-bad");
      el.removeAttribute("title");
    }
  }

  // 用 PATCH 响应里的 feed 刷新整行。
  // 响应里的 UnreadCount / EntryCount 都是 GetFeed 聚合出的库内真值，直接用。
  //
  // 返回 true 表示「文章总数变了」，调用方必须整页重取，不能只刷这一行：
  // 上限调小后 handlePatchFeed 会同步裁旧（internal/server/api.go），库里的文章
  // 少了，可这一行之外还有两处数字在页面别处 ——「存储」面板里的文章总数，
  // 以及本行删除确认文案里写死的数量（data-delete-prompt）。那两处只有服务端
  // 渲染得对，前端不该自己再拼一份文案，所以宁可重取一页。
  function applyFeed(row, feed) {
    if (!feed) return false;

    setValue(row, "title", pick(feed, "Title", "title"));
    setValue(row, "intervalMin", pick(feed, "IntervalMin", "intervalMin"));
    setValue(row, "maxEntries", pick(feed, "MaxEntries", "maxEntries"));

    var unread = pick(feed, "UnreadCount", "unreadCount");
    if (typeof unread === "number") setUnread(row, unread);

    var lastFetch = pick(feed, "LastFetchAt", "lastFetchAt");
    if (typeof lastFetch === "string") setLastFetch(row, lastFetch);

    var errorCount = pick(feed, "ErrorCount", "errorCount");
    if (typeof errorCount === "number") {
      setStatus(row, errorCount, pick(feed, "LastError", "lastError") || "");
    }

    var entryCount = pick(feed, "EntryCount", "entryCount");
    if (typeof entryCount !== "number") return false;

    // 属性照旧写回去：即使这次变了要重载，重载前那一瞬的确认框也该是新数量。
    var previous = parseInt(row.getAttribute("data-entry-count") || "", 10);
    row.setAttribute("data-entry-count", String(entryCount));
    return !isNaN(previous) && previous !== entryCount;
  }

  /* ---------- 写操作 ---------- */

  // rollback 在失败时恢复输入框；成功时一律以服务端返回的值为准。
  function patchFeed(row, payload, rollback) {
    var id = feedID(row);
    if (busy[id]) return;

    // 上限调小会触发服务端同步裁旧（internal/server/api.go 的 handlePatchFeed）。
    //
    // 判断「会不会裁」不能看响应里的 entryCount：响应里的 feed 是 TrimEntries
    // **之前**那次读的快照（UpdateFeed 先返回、裁旧后没有再读一遍），实测把上限
    // 从 200 调到 50、库里真删了 10 行，响应仍然报 entryCount=60。
    // 所以用请求本身判断：新上限比当前上限小，且当前文章数确实超过新上限，
    // 服务端才会真删行。只看前半个条件会让「500 → 200、库里只有 60 篇」
    // 这种什么都不会发生的调整也重载一页，白闪一次。
    var shrinksCap = false;
    if (typeof payload.maxEntries === "number") {
      var capInput = fieldInput(row, "maxEntries");
      var capPrev = capInput ? parseInt(String(capInput.defaultValue || ""), 10) : NaN;
      var entryCount = parseInt(row.getAttribute("data-entry-count") || "", 10);
      if (!isNaN(capPrev) && payload.maxEntries < capPrev && !isNaN(entryCount) && entryCount > payload.maxEntries) {
        shrinksCap = true;
      }
    }

    setBusy(row, true);
    apiJSON("PATCH", "/api/feeds/" + id, payload)
      .then(function (data) {
        var countsMoved = applyFeed(row, data && data.feed);
        if (shrinksCap || countsMoved) {
          // 数字已经不是库里的真值了，让服务端重渲一屏。
          // 提示靠 sessionStorage 跨重载保留，用户不会只看到一片空白。
          flashAndReload(shrinksCap ? "已保存，文章数已按新上限调整" : "已保存");
          return;
        }
        toast("已保存");
      })
      .catch(function (err) {
        if (typeof rollback === "function") rollback();
        toast(err.message || "保存失败");
      })
      .then(function () {
        setBusy(row, false);
      });
  }

  function commitTitle(input) {
    var row = rowOf(input);
    if (!row) return;

    var next = String(input.value || "").trim();
    var origin = String(input.defaultValue || "").trim();

    if (next === origin) {
      input.value = input.defaultValue;
      return;
    }
    // 后端对空标题回 400 empty_title，本地先拦住，省一次往返。
    if (next === "") {
      input.value = input.defaultValue;
      toast("标题不能为空");
      return;
    }
    patchFeed(row, { title: next }, function () {
      input.value = input.defaultValue;
    });
  }

  function commitNumber(input) {
    var row = rowOf(input);
    if (!row) return;

    var field = input.getAttribute("data-field");
    var next = readInt(input);
    var isInterval = field === "intervalMin";
    var min = isInterval ? INTERVAL_MIN : MAX_ENTRIES_MIN;
    var max = isInterval ? INTERVAL_MAX : MAX_ENTRIES_MAX;

    if (isNaN(next) || next < min || next > max) {
      input.value = input.defaultValue;
      toast(
        isInterval
          ? "间隔需在 " + INTERVAL_MIN + "–" + INTERVAL_MAX + " 分钟之间"
          : "上限需在 " + MAX_ENTRIES_MIN + "–" + MAX_ENTRIES_MAX + " 篇之间"
      );
      return;
    }
    if (next === Number(input.defaultValue)) {
      input.value = input.defaultValue;
      return;
    }

    var payload = {};
    payload[field] = next;
    patchFeed(row, payload, function () {
      input.value = input.defaultValue;
    });
  }

  function refreshFeed(row, button) {
    var id = feedID(row);
    if (busy[id]) return;

    setBusy(row, true);
    // setBusy 之后按钮不再响应点击，改文案只是给个进度反馈。
    button.textContent = "刷新中…";

    apiJSON("POST", "/api/feeds/" + id + "/refresh", {})
      .then(function (data) {
        var inserted = data && typeof data.inserted === "number" ? data.inserted : 0;
        flashAndReload(inserted > 0 ? "刷新完成，新增 " + inserted + " 篇" : "刷新完成，暂无新文章");
      })
      .catch(function (err) {
        toast(err.message || "刷新失败");
        button.textContent = "刷新";
        setBusy(row, false);
      });
  }

  /* ---------- 删除 ---------- */

  function closeDialog() {
    if (!dialog) return;
    if (typeof dialog.close === "function") dialog.close();
    else dialog.removeAttribute("open");
  }

  function askDelete(row) {
    if (busy[feedID(row)]) return;

    pendingDelete = row;
    var input = fieldInput(row, "title");
    var title = input ? String(input.value || "").trim() : "";
    var origin = input ? String(input.defaultValue || "").trim() : "";

    // 文案由服务端渲染在 data-delete-prompt 上（文章总数来自库里的聚合，
    // 前端数列表行数是错的——列表分页）。用户改了名还没提交时，
    // 把旧标题换成输入框里的新标题，别让确认框报一个已经不存在的老名字。
    var prompt = row.getAttribute("data-delete-prompt") || "";
    if (prompt && title && origin && title !== origin) {
      prompt = prompt.split(origin).join(title);
    }
    if (!prompt) {
      prompt = "删除「" + (title || "这个订阅源") + "」及其全部文章？此操作不可撤销。";
    }
    if (dialogText) dialogText.textContent = prompt;

    if (dialog) {
      if (typeof dialog.showModal === "function") dialog.showModal();
      else dialog.setAttribute("open", "");
    }
  }

  function confirmDelete() {
    var row = pendingDelete;
    pendingDelete = null;
    closeDialog();
    if (!row) return;

    var id = feedID(row);
    if (busy[id]) return;

    setBusy(row, true);
    if (confirmButton) confirmButton.disabled = true;

    apiJSON("DELETE", "/api/feeds/" + id, undefined)
      .then(function (data) {
        if (data && data.ok === false) throw new Error("删除失败");
        flashAndReload("已删除");
      })
      .catch(function (err) {
        // 行还在说明没删成功，放开这一行让用户直接重试。
        setBusy(row, false);
        toast(err.message || "删除失败");
        if (confirmButton) confirmButton.disabled = false;
      });
  }

  /* ---------- 事件绑定 ---------- */

  function bindTitle(input) {
    input.addEventListener("change", function () {
      commitTitle(input);
    });
    // 回车就当失焦：change 事件随后由 blur 触发，不会重复提交。
    input.addEventListener("keydown", function (event) {
      if (event.key === "Enter") {
        event.preventDefault();
        input.blur();
      }
    });
  }

  function bindNumber(input) {
    input.addEventListener("change", function () {
      commitNumber(input);
    });
    input.addEventListener("keydown", function (event) {
      if (event.key === "Enter") {
        event.preventDefault();
        input.blur();
      }
    });
  }

  if (tbody) {
    // 操作按钮走事件委托：一行一个监听器太碎。
    tbody.addEventListener("click", function (event) {
      var node = event.target;
      while (node && node !== tbody) {
        if (node.getAttribute && node.getAttribute("data-action")) break;
        node = node.parentNode;
      }
      if (!node || node === tbody) return;

      var row = rowOf(node);
      if (!row) return;

      var action = node.getAttribute("data-action");
      if (action === "refresh") refreshFeed(row, node);
      else if (action === "delete") askDelete(row);
    });

    var inputs = tbody.querySelectorAll("input[data-field]");
    for (var i = 0; i < inputs.length; i++) {
      if (inputs[i].getAttribute("data-field") === "title") bindTitle(inputs[i]);
      else bindNumber(inputs[i]);
    }
  }

  if (dialog) {
    var cancel = dialog.querySelector('[data-action="cancel-delete"]');
    if (cancel) {
      cancel.addEventListener("click", function () {
        pendingDelete = null;
        closeDialog();
      });
    }
    if (confirmButton) confirmButton.addEventListener("click", confirmDelete);

    // 点遮罩关闭：事件目标是 dialog 本身说明点在了 backdrop 上。
    dialog.addEventListener("click", function (event) {
      if (event.target === dialog) {
        pendingDelete = null;
        closeDialog();
      }
    });
    // Esc 关闭时也要清掉待删除的行，否则下次打开会串行。
    dialog.addEventListener("close", function () {
      pendingDelete = null;
    });
  }

  /* ---------- 阅读偏好：正文滚到底自动标已读 ---------- */

  // 为什么放 localStorage 而不是落库（PLAN §2 #9 的「可开关」）：
  // 这个开关决定的是「这台浏览器要不要多发一个 PATCH」，属于客户端行为，
  // 不是账号级配置。跨设备不一致可以接受，也省掉一整套 settings 读写 API
  // （后端目前没有任何 settings 端点，为了一比特新开一个不划算）。
  //
  // 键值与 app.js 里的 AUTO_READ_KEY 必须一致：只在「关」的时候写 "off"，
  // 键不存在（或被隐私模式挡住读不到）一律视为开。
  var AUTO_READ_KEY = "zfeed.autoRead";

  function readAutoRead() {
    try {
      return window.localStorage.getItem(AUTO_READ_KEY) !== "off";
    } catch (e) {
      return true;
    }
  }

  function writeAutoRead(enabled) {
    try {
      if (enabled) window.localStorage.removeItem(AUTO_READ_KEY);
      else window.localStorage.setItem(AUTO_READ_KEY, "off");
    } catch (e) {
      /* 存不下就算了：下次进设置页会回到默认（开） */
    }
  }

  var autoReadCheck = document.querySelector('[data-pref="autoRead"]');
  if (autoReadCheck) {
    // 回填一次：模板里先写 checked（JS 未加载时与默认行为一致），
    // 这里按真实存储值纠正。
    autoReadCheck.checked = readAutoRead();
    autoReadCheck.addEventListener("change", function () {
      writeAutoRead(autoReadCheck.checked);
      toast(autoReadCheck.checked ? "已开启：正文滚到底自动标已读" : "已关闭：正文滚到底自动标已读");
    });
  }

  /* ---------- 外观：浅色 / 深色 / 跟随系统 ---------- */

  // 存储：localStorage["zfeed-theme"] ∈ {light,dark,system}，与 theme.js 同一个键，
  // 不落库（理由与上面的阅读偏好一样：这是「这台设备」的偏好，不是账号配置）。
  //
  // 分工：真正的主题应用、系统实时跟随、meta[theme-color] 都在 theme.js 里
  // （它在 <head> 同步执行，首帧就是最终底色）。这里只负责两件事——
  // 按存储值回填 aria-pressed、点击后写入并让 theme.js 立刻应用。
  // 之所以不在本文件重复一套解析逻辑：两份实现迟早会漂，而主题错一次就是全站错。
  var THEME_KEY = "zfeed-theme";
  var THEME_LABELS = { light: "浅色", dark: "深色", system: "跟随系统" };

  function isThemeChoice(value) {
    return value === "light" || value === "dark" || value === "system";
  }

  function themeChoice() {
    if (window.zfeedTheme && window.zfeedTheme.get) return window.zfeedTheme.get();
    try {
      var stored = window.localStorage.getItem(THEME_KEY);
      return isThemeChoice(stored) ? stored : "system";
    } catch (e) {
      return "system";
    }
  }

  function syncThemeButtons() {
    var current = themeChoice();
    var buttons = document.querySelectorAll("[data-theme-choice]");
    for (var i = 0; i < buttons.length; i++) {
      var on = buttons[i].getAttribute("data-theme-choice") === current;
      buttons[i].setAttribute("aria-pressed", on ? "true" : "false");
    }
  }

  var themeGroup = document.querySelector("[data-theme-group]");
  if (themeGroup) {
    // 事件委托：三个按钮一个监听器，将来加档位不用再动这里。
    themeGroup.addEventListener("click", function (event) {
      var node = event.target;
      while (node && node !== themeGroup) {
        if (node.getAttribute && node.getAttribute("data-theme-choice")) break;
        node = node.parentNode;
      }
      if (!node || node === themeGroup) return;

      var choice = node.getAttribute("data-theme-choice");
      if (!isThemeChoice(choice)) return;

      if (window.zfeedTheme && window.zfeedTheme.set) {
        window.zfeedTheme.set(choice);
      } else {
        // theme.js 没加载成功时的兜底：至少把这一屏切对，别让点击变成没反应。
        try {
          window.localStorage.setItem(THEME_KEY, choice);
        } catch (e) {
          /* 存不下也照样应用 */
        }
        var dark =
          choice === "dark" ||
          (choice === "system" &&
            window.matchMedia &&
            window.matchMedia("(prefers-color-scheme: dark)").matches);
        document.documentElement.setAttribute("data-theme", dark ? "dark" : "light");
      }

      syncThemeButtons();
      toast("外观已切换为「" + THEME_LABELS[choice] + "」");
    });

    // 首次回填：模板里写死的 aria-pressed 只是「无 JS 时的默认档」，
    // 真实存储值在这里纠正。settings.js 是 defer，跑在首帧之前，看不到错态。
    syncThemeButtons();
  }

  // 重载前留下的提示。
  var flash = takeFlash();
  if (flash) toast(flash);
})();