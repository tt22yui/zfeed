// 竹简 zfeed — 设置页：订阅源与分组的管理，原生 JS，无框架、无构建链。
//
// 只做下面这些事：
// 1. 改标题（PATCH title）
// 2. 改抓取间隔（PATCH intervalMin）
// 3. 改缓存上限（PATCH maxEntries）
// 4. 改所属分组（PATCH folderId，0 = 移出分组）
// 5. 刷单个源（POST /refresh）
// 6. 删源（DELETE，先过原生 dialog 确认）
// 7. 新建分组（POST /api/folders）
// 8. 改分组名（PATCH /api/folders/{id}）
// 9. 调分组顺序（POST /api/folders/{id}/move）
// 10. 删分组（DELETE，同样先过 dialog 确认）
// 11. 轻提示
// 12. 阅读偏好（localStorage）：打开文章自动展开全文、无图模式
// 13. 外观偏好（localStorage）：浅色 / 深色 / 跟随系统
// 14. 手动清理文章（POST /api/entries/purge：清理已读 / 清空全部）
// 15. 导入 OPML（读文件 → POST /api/opml）
// 16. 导出 OPML（纯 <a href="/api/opml" download>，本文件不参与）
// 17. 输入框自动填充守卫在 autofill.js（本文件不参与）
//
// 行的 HTML 全部由服务端模板产出，这里只改 value / textContent / class，
// 不拼任何结构（CSP 也禁掉了内联脚本与 eval）。
//
// 与后端的约定（改之前先读 internal/server/api.go、internal/server/folders_api.go）：
//   PATCH  /api/feeds/{id}          → {feed: {...}}  返回更新后的整行，直接拿来刷行
//   DELETE /api/feeds/{id}          → {ok: true}
//   POST   /api/feeds/{id}/refresh  → {inserted: n}  不返回 feed
//   POST   /api/folders             → 201 {id,name,position,…}（新建的组一定是空的，计数为 0）
//   PATCH  /api/folders/{id}        → {…}（已回读过 FeedCount / UnreadCount）
//   DELETE /api/folders/{id}        → {deleted: true}  源不删，靠外键 ON DELETE SET NULL 解绑
//   POST   /api/folders/{id}/move   → {folders: [...]}  整段顺序重排后的全量列表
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

  // 与 internal/store/folders.go 的 MaxFolderNameLen 一致（按 rune 算）。
  // 输入框上的 maxlength 只挡得住键盘输入，粘贴与拖放由这里再挡一道。
  var FOLDER_NAME_MAX = 64;

  // 重载后要显示的提示。
  var FLASH_KEY = "zfeed.settings.flash";

  var tbody = document.querySelector("#feeds-table tbody");
  var dialog = document.getElementById("feed-delete-dialog");
  var dialogText = document.getElementById("feed-delete-text");
  var confirmButton = dialog ? dialog.querySelector('[data-action="confirm-delete"]') : null;

  // 分组面板的三样东西：表格行（改名/排序/删除）、底部新建输入框、删除确认框。
  // 全部允许为 null：模板与 JS 是分开部署的，旧模板配新 JS 时不该整页报错。
  var folderTbody = document.querySelector("#folders-table tbody");
  var folderNewName = document.getElementById("folder-new-name");
  var folderCreateButton = document.querySelector('[data-action="folder-create"]');
  var folderDialog = document.getElementById("folder-delete-dialog");
  var folderDialogText = document.getElementById("folder-delete-text");
  var folderConfirmButton = folderDialog ? folderDialog.querySelector('[data-action="confirm-folder-delete"]') : null;

  // 同一个源同时只允许一个写请求在飞；键是 feed id。
  // 用 Object.create(null) 而不是 {}：别让 __proto__ 之类的键名生效。
  var busy = Object.create(null);

  // 分组行同理，键是 folder id。两张表分开记：id 空间不同，
  // 共用一个 map 会让「源 3 在飞」把「分组 3」也一起锁住。
  var folderBusy = Object.create(null);

  // 等待确认删除的行。
  var pendingDelete = null;
  var pendingFolderDelete = null;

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

  // 禁用整行：输入框、下拉与按钮都改不到数据，也不会给出「点了没反应」的错觉。
  function setBusy(row, on) {
    var id = feedID(row);
    if (on) busy[id] = true;
    else delete busy[id];

    var controls = row.querySelectorAll("input, button, select");
    for (var i = 0; i < controls.length; i++) controls[i].disabled = on;
  }

  /* ---------- 分组行的小工具 ---------- */

  // 与 rowOf 同构，只是把 data-feed-id 换成 data-folder-id。
  // 两张表的行不会互相嵌套，所以不需要更聪明的判断。
  function folderRowOf(el) {
    var node = el;
    while (node && node !== document) {
      if (node.getAttribute && node.getAttribute("data-folder-id")) return node;
      node = node.parentNode;
    }
    return null;
  }

  function folderID(row) {
    return Number(row.getAttribute("data-folder-id"));
  }

  // 分组行里可禁用的不只有 input/button —— 顺带算上 select，
  // 将来分组表加下拉时不会漏（源表那条下拉另有自己的锁）。
  function setFolderBusy(row, on) {
    var id = folderID(row);
    if (on) folderBusy[id] = true;
    else delete folderBusy[id];

    var controls = row.querySelectorAll("input, button, select");
    for (var i = 0; i < controls.length; i++) controls[i].disabled = on;
  }

  // 后端按 rune 计长（internal/store/folders.go 的 MaxFolderNameLen），
  // 这里也按码点数，别用 String.length —— 那数的是 UTF-16 码元，
  // 一个 emoji 会算成 2，前后端就会对「64 个字符」给出不同答案。
  function charCount(text) {
    return Array.from(text).length;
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

  /* ---------- 分组：新建 / 改名 / 排序 / 删除 ---------- */

  // 新建分组。
  //
  // 空名与超长在本地先拦一道：省一次往返，也让错误提示贴着输入框出现。
  // 但**不能**只靠本地判断 —— 名字归一化（TrimSpace + rune 计长）在服务端
  // （internal/store/folders.go 的 normalizeFolderName）才是权威，
  // 这里只是提前反馈，后端 400 仍然要照常兜底（见 .catch）。
  function createFolder() {
    if (!folderNewName) return;

    var name = String(folderNewName.value || "").trim();
    if (!name) {
      toast("分组名不能为空");
      folderNewName.focus();
      return;
    }
    if (charCount(name) > FOLDER_NAME_MAX) {
      toast("分组名最长 " + FOLDER_NAME_MAX + " 个字符");
      folderNewName.focus();
      return;
    }

    if (folderCreateButton) folderCreateButton.disabled = true;

    apiJSON("POST", "/api/folders", { name: name })
      .then(function () {
        // 分组面板要多一行、左栏也要多一节，「存储」里的分组数也变了：
        // 三处数字全在服务端渲染，整页重取最省事也不会漏。
        flashAndReload("已建分组");
      })
      .catch(function (err) {
        toast(err.message || "新建分组失败");
        if (folderCreateButton) folderCreateButton.disabled = false;
      });
  }

  // 改分组名：与源的标题同风格 —— change 提交，回车即失焦。
  //
  // 与 commitTitle 的唯一区别是不重载：改名不动任何计数（FeedCount / UnreadCount
  // 都按 id 关联，名字只影响显示）。设置页没有左栏，所以连侧栏都不用刷。
  function commitFolderName(input) {
    var row = folderRowOf(input);
    if (!row) return;

    var next = String(input.value || "").trim();
    var origin = String(input.defaultValue || "").trim();

    if (next === origin) {
      input.value = input.defaultValue;
      return;
    }
    if (!next) {
      input.value = input.defaultValue;
      toast("分组名不能为空");
      return;
    }
    if (charCount(next) > FOLDER_NAME_MAX) {
      input.value = input.defaultValue;
      toast("分组名最长 " + FOLDER_NAME_MAX + " 个字符");
      return;
    }

    var id = folderID(row);
    if (folderBusy[id]) return;

    setFolderBusy(row, true);
    apiJSON("PATCH", "/api/folders/" + id, { name: next })
      .then(function (data) {
        // 以服务端归一化后的名字为准（可能被 trim 过），别把用户输入当真理。
        var saved = data && typeof data.name === "string" ? data.name : next;
        input.value = saved;
        input.defaultValue = saved;
        toast("已改名");
      })
      .catch(function (err) {
        input.value = input.defaultValue;
        toast(err.message || "改名失败");
      })
      .then(function () {
        setFolderBusy(row, false);
      });
  }

  // 上移 / 下移：position 由服务端按当前顺序整体重写，
  // 前端把两行调换只会得到一份和服务端不一样的顺序，所以一律整页重取。
  // 越界移动（已在顶部还上移）是幂等的：服务端回 200、顺序不变，这里也会重载一次，
  // 代价只是一次刷新，比在前端猜「我是不是已经在顶部」可靠。
  function moveFolder(row, direction) {
    var id = folderID(row);
    if (folderBusy[id]) return;

    setFolderBusy(row, true);
    apiJSON("POST", "/api/folders/" + id + "/move", { direction: direction })
      .then(function () {
        flashAndReload("已调整顺序");
      })
      .catch(function (err) {
        toast(err.message || "调整顺序失败");
        setFolderBusy(row, false);
      });
  }

  function closeFolderDialog() {
    if (!folderDialog) return;
    if (typeof folderDialog.close === "function") folderDialog.close();
    else folderDialog.removeAttribute("open");
  }

  // 删分组必须二次确认，且文案要把「源不会被删」说清楚：
  // 这是全站唯一一个「删了之后东西还在、只是归位变了」的破坏性操作，
  // 用户很容易以为连源一起没了。
  function askDeleteFolder(row) {
    if (folderBusy[folderID(row)]) return;

    pendingFolderDelete = row;
    var input = fieldInput(row, "folder-name");
    var name = input ? String(input.value || "").trim() : "";
    if (folderDialogText) {
      folderDialogText.textContent =
        "删除分组「" + (name || "这个分组") + "」？里面的订阅源不会被删除，会变成未分组。";
    }

    if (folderDialog) {
      if (typeof folderDialog.showModal === "function") folderDialog.showModal();
      else folderDialog.setAttribute("open", "");
    }
  }

  function confirmDeleteFolder() {
    var row = pendingFolderDelete;
    pendingFolderDelete = null;
    closeFolderDialog();
    if (!row) return;

    var id = folderID(row);
    if (folderBusy[id]) return;

    setFolderBusy(row, true);
    if (folderConfirmButton) folderConfirmButton.disabled = true;

    apiJSON("DELETE", "/api/folders/" + id, undefined)
      .then(function (data) {
        if (data && data.deleted === false) throw new Error("删除分组失败");
        // 删完源变未分组：分组面板、订阅源表的分组下拉、左栏全都要重画。
        flashAndReload("已删除分组，源已变为未分组");
      })
      .catch(function (err) {
        setFolderBusy(row, false);
        toast(err.message || "删除分组失败");
        if (folderConfirmButton) folderConfirmButton.disabled = false;
      });
  }

  /* ---------- 源改分组 ---------- */

  // 下拉的「服务端确认值」不能读 defaultValue —— 那是 input 才有的属性。
  // 模板给选中项写了 selected 属性，用户改选之后这个属性仍在原选项上
  // （改的是 selectedness，不是属性），所以 option[selected] 永远是基线，正好能用。
  function selectedFolderID(select) {
    var option = select.querySelector("option[selected]");
    return option ? Number(option.value) : 0;
  }

  // 源改分组：folderId=0 就是「移出分组」（库里写 NULL，
  // 接口层只拒绝负数，见 internal/server/api.go 的 handlePatchFeed）。
  //
  // 不复用 patchFeed：那条路上的 applyFeed 只认 feed 自带的几个字段，
  // 而分组变化影响的是**别的表**（分组的源数/未读、左栏分组树），
  // 响应里的 feed 一个数字都没变，就地刷行会留下一屏旧数字。
  function assignFolder(row, select) {
    var id = feedID(row);
    if (busy[id]) return;

    var origin = selectedFolderID(select);
    var next = Number(select.value);
    if (!isFinite(next) || next < 0 || Math.floor(next) !== next) {
      select.value = String(origin);
      toast("分组选择不合法");
      return;
    }
    if (next === origin) return;

    setBusy(row, true);
    apiJSON("PATCH", "/api/feeds/" + id, { folderId: next })
      .then(function () {
        flashAndReload("已分组");
      })
      .catch(function (err) {
        // 选中态得还原，否则下拉会显示一个没生效的分组。
        select.value = String(origin);
        setBusy(row, false);
        toast(err.message || "改分组失败");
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

  function bindFolderName(input) {
    input.addEventListener("change", function () {
      commitFolderName(input);
    });
    // 回车当失焦：change 随后由 blur 触发，不会重复提交（与 bindTitle 同）。
    input.addEventListener("keydown", function (event) {
      if (event.key === "Enter") {
        event.preventDefault();
        input.blur();
      }
    });
  }

  function bindFolderSelect(select) {
    select.addEventListener("change", function () {
      var row = rowOf(select);
      if (row) assignFolder(row, select);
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

    // 分组下拉：选完就提交，没有「保存」按钮（与这一页其它就地编辑一致）
    var selects = tbody.querySelectorAll("select[data-field]");
    for (var j = 0; j < selects.length; j++) {
      if (selects[j].getAttribute("data-field") === "folderId") bindFolderSelect(selects[j]);
    }
  }

  if (folderTbody) {
    // 与订阅源表同一套委托写法：按钮在行内，行上有 data-folder-id。
    folderTbody.addEventListener("click", function (event) {
      var node = event.target;
      while (node && node !== folderTbody) {
        if (node.getAttribute && node.getAttribute("data-action")) break;
        node = node.parentNode;
      }
      if (!node || node === folderTbody) return;

      var row = folderRowOf(node);
      if (!row) return;

      var action = node.getAttribute("data-action");
      if (action === "folder-up") moveFolder(row, "up");
      else if (action === "folder-down") moveFolder(row, "down");
      else if (action === "folder-delete") askDeleteFolder(row);
    });

    var nameInputs = folderTbody.querySelectorAll('input[data-field="folder-name"]');
    for (var k = 0; k < nameInputs.length; k++) bindFolderName(nameInputs[k]);
  }

  // 新建分组：按钮与回车两条入口，都归到 createFolder。
  // 回车不靠 blur/change —— 这个输入框没有 change 语义（它不在某一行里）。
  if (folderCreateButton) folderCreateButton.addEventListener("click", createFolder);

  if (folderNewName) {
    folderNewName.addEventListener("keydown", function (event) {
      if (event.key === "Enter") {
        event.preventDefault();
        createFolder();
      }
    });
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

  // 删分组的确认框：结构与删源那个完全一致，只是文案与后果不同。
  // 两个 dialog 各自一套监听，不抽公共函数 —— 一抽就会把两套 pendingXxx
  // 合并成一个「当前待删对象」，而这两个框在页面上是可以先后打开的。
  if (folderDialog) {
    var cancelFolder = folderDialog.querySelector('[data-action="cancel-folder-delete"]');
    if (cancelFolder) {
      cancelFolder.addEventListener("click", function () {
        pendingFolderDelete = null;
        closeFolderDialog();
      });
    }
    if (folderConfirmButton) folderConfirmButton.addEventListener("click", confirmDeleteFolder);

    folderDialog.addEventListener("click", function (event) {
      if (event.target === folderDialog) {
        pendingFolderDelete = null;
        closeFolderDialog();
      }
    });
    folderDialog.addEventListener("close", function () {
      pendingFolderDelete = null;
    });
  }

  /* ---------- 阅读偏好：打开文章时自动展开全文 ---------- */

  // 键值与 app.js 的 AUTO_FULLTEXT_KEY 必须一致：只在「关」的时候写 "off"，
  // 键不存在（或被隐私模式挡住读不到）一律视为开。
  // 之所以放 localStorage：它同样只是「这台浏览器要不要发这个请求」，
  // 而且「源只给摘要」是每篇文章各自的属性，服务端已经判过，
  // 不需要再为它新增一套 settings 读写。
  var AUTO_FULLTEXT_KEY = "zfeed.autoFullText";

  function readAutoFullText() {
    try {
      return window.localStorage.getItem(AUTO_FULLTEXT_KEY) !== "off";
    } catch (e) {
      return true;
    }
  }

  function writeAutoFullText(enabled) {
    try {
      if (enabled) window.localStorage.removeItem(AUTO_FULLTEXT_KEY);
      else window.localStorage.setItem(AUTO_FULLTEXT_KEY, "off");
    } catch (e) {
      /* 存不下就算了：下次进设置页会回到默认（开） */
    }
  }

  var autoFullTextCheck = document.querySelector('[data-pref="autoFullText"]');
  if (autoFullTextCheck) {
    autoFullTextCheck.checked = readAutoFullText();
    autoFullTextCheck.addEventListener("change", function () {
      writeAutoFullText(autoFullTextCheck.checked);
      toast(autoFullTextCheck.checked ? "已开启：打开文章时自动展开全文" : "已关闭：打开文章时自动展开全文");
    });
  }

  /* ---------- 阅读偏好：无图模式 ---------- */

  // 与自动全文相反的一把键：默认**关**，所以只在开启时写 "on"
  // （理由见 theme.js 的 IMAGES_KEY：两种方向都只是让「缺失的键」等于默认值）。
  //
  // 真正的落地在 theme.js 的 zfeedImages：它负责加 / 去 <html class="no-images">，
  // 而且必须首帧生效（否则图片会先画出来再被藏掉，流量也已经出去了）。
  // 这里只做两件事——按存储回填复选框、点击时调 zfeedImages.set 并提示。
  // 不在本文件重复一套读写：两份实现迟早会漂，而无图开关错一次就是「图片全没」。
  var NO_IMAGES_KEY = "zfeed.noImages";

  function readNoImages() {
    if (window.zfeedImages && window.zfeedImages.get) return window.zfeedImages.get();
    try {
      return window.localStorage.getItem(NO_IMAGES_KEY) === "on";
    } catch (e) {
      return false;
    }
  }

  function writeNoImages(on) {
    if (window.zfeedImages && window.zfeedImages.set) {
      window.zfeedImages.set(on);
      return;
    }
    // theme.js 没加载成功时的兜底：至少让下一次进入页面生效。
    try {
      if (on) window.localStorage.setItem(NO_IMAGES_KEY, "on");
      else window.localStorage.removeItem(NO_IMAGES_KEY);
    } catch (e) {
      /* 存不下也照样给提示，用户至少知道自己点了什么 */
    }
    document.documentElement.classList.toggle("no-images", !!on);
  }

  var noImagesCheck = document.querySelector('[data-pref="noImages"]');
  if (noImagesCheck) {
    // 模板里没写 checked（默认关），这里按真实存储值纠正。
    noImagesCheck.checked = readNoImages();
    noImagesCheck.addEventListener("change", function () {
      writeNoImages(noImagesCheck.checked);
      toast(noImagesCheck.checked ? "已开启：正文与列表都不显示图片" : "已关闭：恢复显示图片");
    });
  }

  /* ---------- 导入 OPML ---------- */

  // 文件上限与后端 internal/server/opml.go 的 maxOPMLBody 一致。
  // 前端先拦一道只是省掉一次注定被拒的上传，权威判断仍在后端。
  var OPML_MAX_BYTES = 5 * 1024 * 1024;

  var opmlFile = document.getElementById("opml-file");
  var opmlButton = document.querySelector('[data-action="import-opml"]');

  function importOPML() {
    if (!opmlFile || !opmlFile.files || !opmlFile.files.length) {
      toast("先选择一个 OPML 文件");
      return;
    }
    var file = opmlFile.files[0];
    if (file.size > OPML_MAX_BYTES) {
      toast("OPML 文件超过 5MB 上限");
      return;
    }

    if (opmlButton) opmlButton.disabled = true;

    var reader = new FileReader();
    reader.onerror = function () {
      toast("读取文件失败");
      if (opmlButton) opmlButton.disabled = false;
    };
    reader.onload = function () {
      var text = typeof reader.result === "string" ? reader.result : "";
      apiJSON("POST", "/api/opml", { opml: text })
        .then(function (data) {
          var r = data || {};
          var imported = typeof r.imported === "number" ? r.imported : 0;
          var skipped = typeof r.skipped === "number" ? r.skipped : 0;
          var failed = typeof r.failed === "number" ? r.failed : 0;
          // 整页重取：订阅源表、分组树、「存储」里的数字全都变了。
          // 提示靠 sessionStorage 跨重载保留。
          flashAndReload("导入完成：新增 " + imported + "，跳过 " + skipped + "，失败 " + failed);
        })
        .catch(function (err) {
          toast(err.message || "导入失败");
          if (opmlButton) opmlButton.disabled = false;
        });
    };
    reader.readAsText(file);
  }

  if (opmlButton) opmlButton.addEventListener("click", importOPML);

  /* ---------- 手动清理文章 ---------- */

  // 两个都不可撤销，所以各配一个原生 dialog 二次确认（不做 window.confirm：
  // 与删源 / 删分组那两处保持同一套观感，也顺手拿到焦点陷阱）。
  //
  // 确认文案里的「将删除 N 篇」读按钮上的 data-purge-count —— 那个数由服务端
  // 用**与删除完全相同的口径**算出来（清理已读 = is_read=1 AND is_starred=0），
  // 所以确认框承诺的数量不会跟真删的对不上。删完仍然以响应里的 deleted 为准。
  var purgeReadDialog = document.getElementById("purge-read-dialog");
  var purgeReadText = document.getElementById("purge-read-text");
  var purgeAllDialog = document.getElementById("purge-all-dialog");
  var purgeAllText = document.getElementById("purge-all-text");

  // 正在进行的模式（"read" / "all"）。请求期间两个入口都禁掉：
  // 第一批还没删完就再点一次，只会得到两个都不准的 deleted。
  var purging = false;

  function purgeTrigger(mode) {
    return document.querySelector('[data-action="' + (mode === "all" ? "purge-all" : "purge-read") + '"]');
  }

  function openPurgeDialog(mode) {
    if (purging) return;

    var trigger = purgeTrigger(mode);
    var count = trigger ? parseInt(trigger.getAttribute("data-purge-count") || "", 10) : NaN;

    // 库里确实没什么可删：直接提示，不必让用户走一遍确认再看到一个 0。
    if (!isNaN(count) && count === 0) {
      toast("没有可清理的文章");
      return;
    }

    var dialogEl = mode === "all" ? purgeAllDialog : purgeReadDialog;
    var textEl = mode === "all" ? purgeAllText : purgeReadText;
    var total = isNaN(count) ? "" : String(count);

    if (textEl) {
      if (mode === "all") {
        textEl.textContent =
          "将清空 " + (total || "全部") + " 篇文章（含星标与未读）。订阅源与分组不受影响。此操作不可撤销。";
      } else {
        textEl.textContent =
          "将删除 " + (total || "全部") + " 篇已读文章，星标文章会保留。此操作不可撤销。";
      }
    }

    if (dialogEl) {
      if (typeof dialogEl.showModal === "function") dialogEl.showModal();
      else dialogEl.setAttribute("open", "");
    }
  }

  function closePurgeDialog(dialogEl) {
    if (!dialogEl) return;
    if (typeof dialogEl.close === "function") dialogEl.close();
    else dialogEl.removeAttribute("open");
  }

  function runPurge(mode) {
    if (purging) return;
    purging = true;

    closePurgeDialog(mode === "all" ? purgeAllDialog : purgeReadDialog);

    var readBtn = purgeTrigger("read");
    var allBtn = purgeTrigger("all");
    if (readBtn) readBtn.disabled = true;
    if (allBtn) allBtn.disabled = true;

    apiJSON("POST", "/api/entries/purge", { mode: mode })
      .then(function (data) {
        var deleted = data && typeof data.deleted === "number" ? data.deleted : 0;
        if (deleted === 0) {
          // 数量是删之前算的，期间可能被裁旧删光了：不上报重载，只说明一声。
          toast("没有可清理的文章");
          purging = false;
          if (readBtn) readBtn.disabled = false;
          if (allBtn) allBtn.disabled = false;
          return;
        }
        // 文章总数、左栏计数、按钮上的 data-purge-count 全都变了，
        // 只能让服务端重渲一屏。提示靠 sessionStorage 跨重载保留。
        flashAndReload(mode === "all" ? "已清空 " + deleted + " 篇" : "已清理 " + deleted + " 篇");
      })
      .catch(function (err) {
        toast(err.message || "清理失败");
        purging = false;
        if (readBtn) readBtn.disabled = false;
        if (allBtn) allBtn.disabled = false;
      });
  }

  // 清理相关的按钮都用委托：两个面板按钮 + 两个 dialog 里的四颗按钮，
  // 逐个绑定要写六次，而且将来加「只清未读」时不用再改这里。
  document.addEventListener("click", function (event) {
    var node = event.target instanceof Element ? event.target : null;
    if (!node) return;
    var trigger = node.closest("[data-action]");
    if (!trigger) return;

    switch (trigger.getAttribute("data-action")) {
      case "purge-read":
        openPurgeDialog("read");
        break;
      case "purge-all":
        openPurgeDialog("all");
        break;
      case "cancel-purge":
        closePurgeDialog(purgeReadDialog);
        closePurgeDialog(purgeAllDialog);
        break;
      case "confirm-purge-read":
        runPurge("read");
        break;
      case "confirm-purge-all":
        runPurge("all");
        break;
    }
  });

  // 点遮罩关闭：事件目标是 dialog 本身说明点在了 backdrop 上（与删源那个同）。
  // 不用额外处理 pending 状态：runPurge 由 dialog 里的确认按钮直接发起，
  // 关掉对话框就等于放弃这次操作。
  [purgeReadDialog, purgeAllDialog].forEach(function (dialogEl) {
    if (!dialogEl) return;
    dialogEl.addEventListener("click", function (event) {
      if (event.target === dialogEl) closePurgeDialog(dialogEl);
    });
  });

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