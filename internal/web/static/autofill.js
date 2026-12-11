// 竹简 zfeed — 输入框自动填充守卫，原生 JS，无依赖。
//
// 为什么需要它：Chrome（以及部分基于 Chromium 的浏览器）会**忽略**
// `autocomplete="off"`。只要它认为一组输入框像「地址 / 用户名 / 邮箱」，
// 就会在页面加载后把上次存的值硬塞进来，甚至弹一个下拉遮住页面。
// 「添加订阅」那个输入框填 URL，正是最容易被误判成地址栏的形状。
//
// 现在被广泛验证有效的对抗手段是 readonly：只读输入框不参与自动填充的候选集。
// 于是这里的做法是——
//   1. 模板上直接写 readonly（首帧就是只读，不给自动填充留解析窗口）；
//   2. 用户聚焦时立刻去掉 readonly（否则根本没法输入）；
//   3. 失焦时再加回来（下次加载继续防）。
//
// 用 focusin / focusout 委托而不是逐个绑定：设置页的行由服务端渲染，
// 「新建分组」之类的输入框也可能在将来动态出现，一个 document 监听器覆盖全部。
//
// 关于移动端键盘：readonly 输入框在 iOS Safari / Android Chrome 上仍是可聚焦的
// （disabled 才不行），聚焦后同步移除 readonly，键盘照常弹出。若某些输入法
// 因为「聚焦那一刻还是只读」而没弹键盘，用户再点一次即可——这是已知取舍。
//
// 哪些输入框参与：带 data-no-autofill 的文本 / 数字类输入框。
// type=file 与 checkbox 不参与：readonly 对它们没有意义，还会破坏原生交互。
(function () {
  "use strict";

  var SELECTOR = "input[data-no-autofill]";

  // 这几类控件的 readonly 语义不同（file 无 readonly，checkbox 上设置会被忽略
  // 但属性会出现在 DOM 里，容易误导后来人），所以显式排除。
  var EXCLUDED_TYPES = {
    file: true,
    checkbox: true,
    radio: true,
    submit: true,
    button: true,
    reset: true,
    hidden: true,
    range: true,
    color: true
  };

  function guardable(input) {
    if (!input || input.tagName !== "INPUT") return false;
    var type = (input.getAttribute("type") || "text").toLowerCase();
    return !EXCLUDED_TYPES[type];
  }

  function lock(input) {
    if (!guardable(input)) return;
    // 只加属性、不碰 value：用户在输入过程中失焦，已输入的内容必须留着。
    input.setAttribute("readonly", "readonly");
  }

  function unlock(input) {
    if (!guardable(input)) return;
    input.removeAttribute("readonly");
  }

  // 捕获阶段不必要：focusin / focusout 本来就会冒泡（与 focus / blur 不同）。
  document.addEventListener("focusin", function (event) {
    var target = event.target;
    if (target && target.matches && target.matches(SELECTOR)) unlock(target);
  });

  document.addEventListener("focusout", function (event) {
    var target = event.target;
    if (target && target.matches && target.matches(SELECTOR)) lock(target);
  });

  // 首帧兜底：模板里已经写了 readonly，这里再补一遍，防止将来有人加输入框忘了写。
  // 注意 change 是**先于** blur / focusout 触发的，所以设置页那几个
  // 「change 即提交」的输入框（标题、分组名、间隔、上限）不受影响：
  // 提交时输入框仍是可编辑状态，等它读完了 value 我们才把 readonly 加回去。
  function armAll() {
    var inputs = document.querySelectorAll(SELECTOR);
    for (var i = 0; i < inputs.length; i++) {
      var input = inputs[i];
      // 正在输的那个不能锁：脚本被 defer 到时用户可能已经在打字了。
      if (input === document.activeElement) continue;
      lock(input);
    }
  }

  armAll();
})();
