// 竹简 zfeed — 主题（浅色 / 深色 / 跟随系统），原生 JS，无依赖。
//
// 为什么是一个独立文件而不是模板里的内联 <script>：
//   CSP 是 script-src 'self'（internal/server/middleware.go），内联脚本会被
//   浏览器直接拒掉（控制台报 "Refused to execute inline script"）。
//   要让首帧就是正确底色，只能用一个放在 <head>、**不带 defer/async** 的
//   外部脚本：同步脚本会阻塞解析直到执行完，天然发生在样式表生效之前，
//   效果与内联一致，又不用给 CSP 开 'unsafe-inline' 或维护脚本 hash。
//   代价是多一次同源请求（几百字节，且走 /static 的 304 缓存）。
//
// 存储：localStorage["zfeed-theme"] ∈ {light, dark, system}，不落数据库。
// 单用户本地应用，主题是「这台设备」的偏好，跨设备不一致可以接受，
// 也为它单开一张表 / 一个接口不划算。
//
// 本文件做四件事，且**不依赖 DOM 结构**（模板里只需一个 data-theme 属性）：
//   1. 解析三档 → 算成 light / dark
//   2. 写到 <html data-theme> + style.color-scheme + meta[theme-color]
//   3. 模式为 system 时监听系统切换
//   4. 「无图模式」：按 localStorage 给 <html> 加 / 去 no-images（同样必须首帧生效）
//
// 主题与无图是两个互不相干的浏览器偏好，共用这个文件只是因为它们都需要
// 「在 <head> 同步执行」这一条硬约束——多一个同步请求不值得，合并代价最小。
(function () {
  "use strict";

  var KEY = "zfeed-theme";

  // meta[theme-color] 的两个值，必须与 app.css 里 --bg 的浅 / 深取值一致，
  // 否则手机状态栏会和页面底色差一档。
  var BG_LIGHT = "#faf9f6";
  var BG_DARK = "#141413";

  // 读当前选择。键不存在 = 从没选过 = system（默认档）；
  // 存储被隐私模式挡住时也退回 system，不抛错。
  function read() {
    try {
      var v = window.localStorage.getItem(KEY);
      return v === "light" || v === "dark" ? v : "system";
    } catch (e) {
      return "system";
    }
  }

  function systemPrefersDark() {
    if (!window.matchMedia) return false;
    return window.matchMedia("(prefers-color-scheme: dark)").matches;
  }

  // 三档 → 一个布尔。light/dark 是显式选择，不看系统；system 才看。
  function isDark(choice) {
    if (choice === "dark") return true;
    if (choice === "light") return false;
    return systemPrefersDark();
  }

  // 唯一的应用点：CSS 只认 html[data-theme]，这里只管这一个属性。
  function apply() {
    var dark = isDark(read());
    var root = document.documentElement;
    root.setAttribute("data-theme", dark ? "dark" : "light");
    // 与 CSS 里的 color-scheme 同值：滚动条、原生控件、输入光标一起变深。
    // CSS 已经有同名声明，这里再加一道，避免脚本被拦时整页控件仍是浅色。
    root.style.colorScheme = dark ? "dark" : "light";
    var meta = document.querySelector('meta[name="theme-color"]');
    if (meta) meta.setAttribute("content", dark ? BG_DARK : BG_LIGHT);
  }

  // 系统切换只对 system 档生效：手动选了浅色/深色的人不希望被系统覆盖。
  function onSchemeChange() {
    if (read() === "system") apply();
  }

  if (window.matchMedia) {
    var mq = window.matchMedia("(prefers-color-scheme: dark)");
    if (mq.addEventListener) mq.addEventListener("change", onSchemeChange);
    else if (mq.addListener) mq.addListener(onSchemeChange); // Safari < 14
  }

  // 给 settings.js 的接口：读当前档位、写入并立刻生效。
  window.zfeedTheme = {
    get: read,
    set: function (choice) {
      var next = choice === "light" || choice === "dark" ? choice : "system";
      try {
        // system 也显式写进去（而不是删键）：三档在存储里都是可见的值，
        // 排查问题时一眼看得出用户选过什么。
        window.localStorage.setItem(KEY, next);
      } catch (e) {
        /* 存不下也照样把这一屏切对 */
      }
      apply();
      return next;
    }
  };

  /* ---------- 无图模式（设置页「阅读」面板，浏览器偏好） ---------- */

  // 为什么放在这个文件里、而且与主题一样在 <head> 同步执行：
  //   「无图」必须在首帧就生效。若等到 app.js（defer）才加 class，
  //   列表缩略图与正文图片会先按正常样式画出来、开始下载，然后才被藏掉——
  //   用户看到一次闪现，流量也已经出去了。
  //
  // 存储：localStorage["zfeed.noImages"]，默认关。与 zfeed.autoFullText 的约定相反：
  //   那个默认开、只在关时写 "off"；这个默认关，所以只在开时写 "on"。
  //   两种方向都是「让缺失的键等于默认值」，区别只在于默认值是哪一头。
  var IMAGES_KEY = "zfeed.noImages";
  var NO_IMAGES_CLASS = "no-images";

  // 读当前开关。存储被隐私模式挡住时按默认（关）处理，不抛错。
  function readNoImages() {
    try {
      return window.localStorage.getItem(IMAGES_KEY) === "on";
    } catch (e) {
      return false;
    }
  }

  // 唯一的应用点：CSS 只认 html.no-images，这里只管这一个 class。
  function applyNoImages() {
    document.documentElement.classList.toggle(NO_IMAGES_CLASS, readNoImages());
  }

  // 给 settings.js 的接口，形制与 zfeedTheme 一致：get 读、set 写并立刻生效。
  window.zfeedImages = {
    get: readNoImages,
    set: function (on) {
      var next = !!on;
      try {
        // 关掉时删键而不是写 "off"：默认值就是关，留着 "off" 只会让存储里
        // 多一个和「从没设置过」等价的值，排查时反而要多想一步。
        if (next) window.localStorage.setItem(IMAGES_KEY, "on");
        else window.localStorage.removeItem(IMAGES_KEY);
      } catch (e) {
        /* 存不下也照样把这一屏切对 */
      }
      applyNoImages();
      return next;
    }
  };

  applyNoImages();
  apply();
})();
