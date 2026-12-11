// 竹简 zfeed — 设置页：订阅源、关键字过滤与本机偏好，原生 JS，无框架、无构建链。
//
// 只做下面这些事：
// 1. 改标题（PATCH title）
// 2. 改抓取间隔（PATCH intervalMin，三档下拉，选完即提交）
// 3. 改缓存上限（PATCH maxEntries，四档下拉，选完即提交）
// 4. 删源（DELETE，先过原生 dialog 确认）
// 5. 关键字过滤（POST /api/settings/keywords，每次提交全量数组）
// 6. 轻提示
// 7. 阅读偏好（localStorage）：打开文章自动展开全文、无图模式
// 8. 外观偏好（localStorage）：浅色 / 深色 / 跟随系统
// 9. 手动清理文章（POST /api/entries/purge：清理已读 / 清空全部）
// 10. 导入 OPML（读文件 → POST /api/opml）
// 11. 导出 OPML（纯 <a href="/api/opml" download>，本文件不参与）
// 12. 输入框自动填充守卫在 autofill.js（本文件不参与）
//
// 行的 HTML 全部由服务端模板产出，这里只改 value / textContent / class，
// 不拼任何结构（CSP 也禁掉了内联脚本与 eval）。
//
// 与后端的约定（改之前先读 internal/server/api.go、internal/server/settings_api.go）：
//   PATCH  /api/feeds/{id}            → {feed: {...}}  返回更新后的整行，直接拿来刷行
//   DELETE /api/feeds/{id}            → {ok: true}
//   POST   /api/settings/keywords     → {keywords: [...]}  归一化后的全量真值
//
// 所有写操作都必须带 Content-Type: application/json，否则 csrfGuard 直接 403
// （见 internal/server/middleware.go）——DELETE 没有请求体也一样要带。
//
// 为什么改上限/删源后整页重取，而不是就地改这一行：
//   抓取完 syncjob 会立刻按 max_entries 裁旧（internal/syncjob/syncjob.go），
//   上限调小时 handlePatchFeed 也会同步裁旧（internal/server/api.go），
//   可「存储」面板里的文章总数与本行删除确认文案里写死的数量（data-delete-prompt）
//   都只有服务端渲染得对。前端猜测只会给出错的数字。
//   提示文案通过 sessionStorage 跨重载保留，用户看到的仍然是「已保存」而不是一片空白。
//   PATCH 只改配置、什么都没裁时，响应里的 feed 就是库里的真值，这时只刷本行。

(function () {
  "use strict";

  // 抓取间隔与缓存上限都是档位下拉（<select>），只能在给定 option 里选，
  // 不存在「填了个 37」这种越界值要拦，所以前端不再持有间隔的范围常量
  // —— 权威档位在 internal/store/feeds.go 的 NormalizeInterval / NormalizeMaxEntries。

  // 关键字的两条上限，与 internal/store/settings.go 的
  // MaxKeywordRunes / MaxKeywordCount 一致。前端先拦一道只是省一次注定被拒的往返，
  // 权威判断仍在服务端（它还会做 trim 与大小写去重）。
  var KEYWORD_MAX_RUNES = 64;
  var KEYWORD_MAX_COUNT = 200;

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

  /* ---------- 数字 ---------- */

  // 严格读整数：空串、小数、非数字一律算非法。
  //
  // 值来自 <select> 而不是手填的文本框，理论上只会是 option 里的整数；
  // 仍然校验一遍是因为 select.value 在「没有选中项」时是空串，
  // 而提交一个 NaN 给后端只会换回一个 400，不如退回当前档位不发请求。
  function readSelectInt(select) {
    var raw = String(select.value || "").trim();
    if (raw === "") return NaN;
    var n = Number(raw);
    if (!isFinite(n) || Math.floor(n) !== n) return NaN;
    return n;
  }

  /* ---------- DOM 小工具 ---------- */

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

  /* ---------- 控件读写 ---------- */

  // <select> 没有 defaultValue 这个属性（那是 input 才有的），所以「服务端已确认的值」
  // 改由选中项上的 selected **属性**记住：模板渲染时就写了它，之后每次回写都同步维护。
  // 注意不能用 select.value 当基线 —— 那反映的是用户当前的选择，不是库里的值。
  function selectBaseline(select) {
    var option = select.querySelector("option[selected]");
    return option ? Number(option.value) : NaN;
  }

  // 把选中的 option 上的 selected 属性也一起同步，
  // 让「基线」与「当前值」在回写之后重新一致。
  function setSelectValue(select, value) {
    var text = String(value);
    select.value = text;
    var options = select.options;
    for (var i = 0; i < options.length; i++) {
      if (options[i].value === text) options[i].setAttribute("selected", "selected");
      else options[i].removeAttribute("selected");
    }
  }

  function setValue(row, field, value) {
    var input = fieldInput(row, field);
    if (!input || value === undefined || value === null) return;
    var text = String(value);

    if (input.tagName === "SELECT") {
      setSelectValue(input, text);
      return;
    }
    input.value = text;
    // defaultValue 当「服务端已确认的值」用：回滚与「值没变就不发请求」都靠它。
    input.defaultValue = text;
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
  // 响应里的 entryCount 是 GetFeed 聚合出的库内真值，直接用。
  //
  // 返回 true 表示「文章总数变了」，调用方必须整页重取，不能只刷这一行：
  // 上限调小后 handlePatchFeed 会同步裁旧（internal/server/api.go），库里的文章
  // 少了，可这一行之外还有两处数字在页面别处 ——「存储」面板里的文章总数，
  // 以及本行删除确认文案里写死的数量（data-delete-prompt）。那两处只有服务端
  // 渲染得对，前端不该自己再拼一份文案，所以宁可重取一页。
  //
  // 只读 camelCase：store.Feed 已经带了 json tag（api.go 直接把结构体序列化），
  // 响应键就是 maxEntries / errorCount 这些。之前为兼容未加 tag 的旧实例
  // 还同时认 Go 字段名，现在没有跨版本部署这回事，那份兼容代码只会误导人。
  function applyFeed(row, feed) {
    if (!feed) return false;

    setValue(row, "title", feed.title);
    setValue(row, "intervalMin", feed.intervalMin);
    setValue(row, "maxEntries", feed.maxEntries);

    if (typeof feed.errorCount === "number") {
      setStatus(row, feed.errorCount, feed.lastError || "");
    }

    if (typeof feed.entryCount !== "number") return false;

    // 属性照旧写回去：即使这次变了要重载，重载前那一瞬的确认框也该是新数量。
    var previous = parseInt(row.getAttribute("data-entry-count") || "", 10);
    row.setAttribute("data-entry-count", String(feed.entryCount));
    return !isNaN(previous) && previous !== feed.entryCount;
  }

  /* ---------- 写操作 ---------- */

  // rollback 在失败时恢复控件；成功时一律以服务端返回的值为准。
  function patchFeed(row, payload, rollback) {
    var id = feedID(row);
    if (busy[id]) return;

    // 上限调小会触发服务端同步裁旧（internal/server/api.go 的 handlePatchFeed）。
    //
    // 判断「会不会裁」不能看响应里的 entryCount：响应里的 feed 是 TrimEntries
    // **之前**那次读的快照（UpdateFeed 先返回、裁旧后没有再读一遍），实测把上限
    // 从 200 调到 50、库里真删了 10 行，响应仍然报 entryCount=60。
    // 所以用请求本身判断：新上限比当前上限小，且当前文章数确实超过新上限，
    // 服务端才会真删行。只看前半个条件会让「200 → 100、库里只有 60 篇」
    // 这种什么都不会发生的调整也重载一页，白闪一次。
    var shrinksCap = false;
    if (typeof payload.maxEntries === "number") {
      var capSelect = fieldInput(row, "maxEntries");
      var capPrev = capSelect ? selectBaseline(capSelect) : NaN;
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

  // 档位下拉（抓取间隔 / 缓存上限）：change 即提交。
  //
  // 一个函数服务两个字段，字段名取自 select 自己的 data-field —— 模板里那个属性
  // 已经写明这一列改的是 intervalMin 还是 maxEntries，前端再抄一份字段名只会
  // 多出一处「模板改了名、JS 没跟着改」的机会。
  //
  // 不需要「值没变就不发请求」的判断 —— change 只在用户真的换了一档时触发，
  // 程序性的 setSelectValue 不会派发事件。
  // 也不需要在本地校验范围：option 里只有合法档位，选不出别的值。
  //
  // 提交后的真值以后端响应为准：后端同样会把值吸附到合法档位（例如老库里的
  // 45 分钟），applyFeed 用响应里的 feed 回写这一行，select 的选中项与
  // selected 属性因此重新对齐。
  function commitNumberSelect(select) {
    var row = rowOf(select);
    if (!row) return;

    var field = select.getAttribute("data-field");
    if (!field) return;

    var next = readSelectInt(select);
    if (isNaN(next) || next <= 0) {
      // 读歪了就退回服务端确认过的那一档，不提交。
      setSelectValue(select, selectBaseline(select));
      return;
    }

    var payload = {};
    payload[field] = next;

    patchFeed(row, payload, function () {
      setSelectValue(select, selectBaseline(select));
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

  // 档位下拉（抓取间隔 / 缓存上限）：change 即提交。
  // 没有「保存」按钮，与这一页其它就地编辑一致。
  function bindNumberSelect(select) {
    select.addEventListener("change", function () {
      commitNumberSelect(select);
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

      // 操作列现在只有「删除」一个动作（单源刷新按钮已移除）。
      if (node.getAttribute("data-action") === "delete") askDelete(row);
    });

    // 就地编辑的标题输入框。逐行绑定是有意的：这些控件是服务端直出的，
    // 行本身不会被前端重建（只有整页重载会），所以不需要委托。
    //
    // 间隔与上限已经不是输入框了（都是档位下拉），所以这里只剩 title 一种。
    var inputs = tbody.querySelectorAll('input[data-field="title"]');
    for (var i = 0; i < inputs.length; i++) bindTitle(inputs[i]);

    // 两个档位下拉用同一个绑定函数，靠 data-field 区分提交的字段。
    var selects = tbody.querySelectorAll("select[data-field]");
    for (var j = 0; j < selects.length; j++) bindNumberSelect(selects[j]);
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

  /* ---------- 关键字过滤 ---------- */

  // 与订阅源不同，关键字不是「一行一个可编辑字段」，而是一个「标签集合」：
  // 增删都提交**全量数组**，服务端归一化后把真值返回，前端拿它重建标签。
  //
  // 为什么是全会话而不是 POST/DELETE 单条：
  //   1. 归一化只在服务端有一份（trim、按小写去重、保留原始大小写），
  //      单条接口会让前端不得不在本地模拟这套规则才能判断「是不是重复了」，
  //      两份实现迟早会漂；
  //   2. 过滤规则的代价是丢文章，屏幕上显示的关键字必须与库里逐字一致；
  //      用返回值重建是唯一能保证这一点的做法。
  var kwList = document.getElementById("kw-list");
  var kwEmpty = document.getElementById("kw-empty");
  var kwInput = document.getElementById("kw-input");
  var kwAddBtn = document.querySelector('[data-action="kw-add"]');

  // 一次只让一个保存请求在飞：两个并发请求的响应顺序不保证，
  // 先发的后回就会用旧快照盖掉新快照。
  var kwSaving = false;

  function setKwBusy(on) {
    if (kwAddBtn) kwAddBtn.disabled = on;
    if (kwInput) kwInput.disabled = on;
  }

  // 从 DOM 收集当前标签，顺序即提交顺序。
  // 读 data-keyword 而不是子节点的 textContent：删除按钮上那份就是权威副本，
  // 而且不用担心标签内部多出一个装饰性子节点就把文本读脏。
  function collectKeywords() {
    if (!kwList) return [];
    var nodes = kwList.querySelectorAll("[data-keyword]");
    var out = [];
    for (var i = 0; i < nodes.length; i++) {
      var text = String(nodes[i].getAttribute("data-keyword") || "").trim();
      if (text) out.push(text);
    }
    return out;
  }

  // 这里是全文件唯一生成 DOM 结构的地方（其余路径都只改值）。
  // 结构与 templates/settings.html 里的标签逐字对应，且全程用 textContent：
  // 关键字是用户输入，绝不能拼进 innerHTML（CSP 也不允许 eval 那套补救）。
  function buildKeywordChip(keyword) {
    var chip = document.createElement("span");
    chip.className = "kw-chip";

    var text = document.createElement("span");
    text.textContent = keyword;

    var del = document.createElement("button");
    del.type = "button";
    del.className = "kw-del";
    del.setAttribute("data-action", "kw-remove");
    del.setAttribute("data-keyword", keyword);
    del.setAttribute("aria-label", "删除关键词 " + keyword);
    del.textContent = "\u00d7";

    chip.appendChild(text);
    chip.appendChild(del);
    return chip;
  }

  function syncKeywordEmpty() {
    if (!kwEmpty) return;
    var has = !!(kwList && kwList.querySelector(".kw-chip"));
    kwEmpty.hidden = has;
  }

  function renderKeywords(keywords) {
    if (!kwList) return;
    kwList.textContent = "";
    for (var i = 0; i < keywords.length; i++) {
      var keyword = String(keywords[i] || "").trim();
      if (!keyword) continue;
      kwList.appendChild(buildKeywordChip(keyword));
    }
    syncKeywordEmpty();
  }

  // 唯一写入口：POST 全量数组，按响应重建。
  // 失败时什么都不动 —— DOM 里的标签仍然与库里的真值一致，
  // 用户看到的还是「改动没生效」，不会出现屏幕上多了一个库里没有的关键字。
  function saveKeywords(next) {
    if (kwSaving) return;
    kwSaving = true;
    setKwBusy(true);

    apiJSON("POST", "/api/settings/keywords", { keywords: next })
      .then(function (data) {
        var saved = data && data.keywords instanceof Array ? data.keywords : [];
        renderKeywords(saved);
        if (kwInput) kwInput.value = "";
        toast("已保存关键词");
      })
      .catch(function (err) {
        toast(err.message || "保存关键词失败");
      })
      .then(function () {
        kwSaving = false;
        setKwBusy(false);
      });
  }

  // 按码点数计长，别用 String.length：那数的是 UTF-16 码元，
  // 一个 emoji 会算成 2，前端就会比后端早一步拒掉一个合法的 64 字关键词。
  function runeCount(text) {
    return Array.from(text).length;
  }

  function addKeyword() {
    if (!kwInput) return;

    var raw = String(kwInput.value || "").trim();
    if (!raw) return;

    if (runeCount(raw) > KEYWORD_MAX_RUNES) {
      toast("关键词最长 " + KEYWORD_MAX_RUNES + " 个字");
      return;
    }

    var current = collectKeywords();
    if (current.length >= KEYWORD_MAX_COUNT) {
      toast("最多 " + KEYWORD_MAX_COUNT + " 个关键词");
      return;
    }

    // 去重忽略大小写（与后端 NormalizeKeywords 同一规则），
    // 但保留用户这次输入的原始大小写。
    for (var i = 0; i < current.length; i++) {
      if (current[i].toLowerCase() === raw.toLowerCase()) {
        kwInput.value = "";
        toast("「" + raw + "」已存在");
        return;
      }
    }

    current.push(raw);
    saveKeywords(current);
  }

  function removeKeyword(button) {
    var target = String(button.getAttribute("data-keyword") || "");
    if (!target) return;

    var current = collectKeywords();
    var next = [];
    var removed = false;
    for (var i = 0; i < current.length; i++) {
      // 只删第一个同名项：后端保证不重复，这里再兜一层是为了
      // 万一库里真有两份同名标签，点一次叉不该把两条都删掉。
      if (!removed && current[i] === target) {
        removed = true;
        continue;
      }
      next.push(current[i]);
    }
    saveKeywords(next);
  }

  // 委托而不是逐个绑定：标签会被 renderKeywords 整批重建，
  // 挂在标签上的监听器会随节点一起消失。
  document.addEventListener("click", function (event) {
    var node = event.target instanceof Element ? event.target : null;
    if (!node) return;
    var trigger = node.closest("[data-action]");
    if (!trigger) return;

    var action = trigger.getAttribute("data-action");
    if (action === "kw-add") addKeyword();
    else if (action === "kw-remove") removeKeyword(trigger);
  });

  if (kwInput) {
    kwInput.addEventListener("keydown", function (event) {
      if (event.key !== "Enter") return;
      // 阻止默认：输入框一旦被放进 <form>，回车会连带提交表单（整页跳走）。
      event.preventDefault();
      addKeyword();
    });
  }

  // 首屏对齐一次：模板按 .Keywords 渲染好了标签，但空态提示的显隐
  // 只在模板里判过一次，JS 起手再核一遍，避免两边判据不一致时留一块空提示。
  syncKeywordEmpty();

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
  var opmlFileName = document.getElementById("opml-file-name");
  var opmlButton = document.querySelector('[data-action="import-opml"]');

  // 「选择文件」是 label + 一个 visually-hidden 的 file input（见模板注释），
  // 原生控件的按钮外观被彻底藏掉了，所以「选了哪个文件」必须靠这一行文字说清楚：
  // 否则用户点完「选择文件」看不到任何反馈，会以为没选上。
  //
  // 用 textContent 而不是 innerHTML：文件名来自用户磁盘，可以包含任何字符，
  // 拼进 HTML 就是一个注入点（CSP 挡不住标签被当成结构渲染）。
  // 过长的文件名由 CSS（.opml-file-name）省略号截断，这里不截 —— 截断逻辑
  // 放在样式里才能跟着容器宽度自适应。
  function renderOPMLFileName() {
    if (!opmlFileName) return;
    var picked = !!(opmlFile && opmlFile.files && opmlFile.files.length);
    opmlFileName.textContent = picked ? opmlFile.files[0].name : "未选择文件";
  }

  if (opmlFile) opmlFile.addEventListener("change", renderOPMLFileName);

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
          // 整页重取：订阅源表与「存储」里的数字全都变了。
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
  // 与删源那个保持同一套观感，也顺手拿到焦点陷阱）。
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
          "将清空 " + (total || "全部") + " 篇文章（含星标与未读）。订阅源不受影响。此操作不可撤销。";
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