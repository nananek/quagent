// quagent hub のテーマ状態。CSP でインライン script を使えないため外部ファイルにし、
// app.js より先に読み込んで描画前に配色を確定する (ライトとダークのちらつき防止)。
// 保存値は "auto" / "light" / "dark"。auto は CSS の prefers-color-scheme に任せる。
"use strict";

(function () {
  const KEY = "quagent-theme";
  const MODES = ["auto", "light", "dark"];
  const THEME_UI = {
    auto: { label: "◐", title: "テーマ: システムに合わせる" },
    light: { label: "☀", title: "テーマ: ライト" },
    dark: { label: "☾", title: "テーマ: ダーク" },
  };

  function read() {
    try {
      const v = localStorage.getItem(KEY);
      if (MODES.indexOf(v) >= 0) return v;
    } catch (e) {
      // ストレージが使えない環境 (プライベートモードなど) は自動にフォールバックする。
    }
    return "auto";
  }

  function apply(mode) {
    const root = document.documentElement;
    if (mode === "auto") root.removeAttribute("data-theme");
    else root.setAttribute("data-theme", mode);
  }

  function resolved(mode) {
    if (mode === "auto") {
      return window.matchMedia && window.matchMedia("(prefers-color-scheme: light)").matches
        ? "light"
        : "dark";
    }
    return mode;
  }

  function renderButton(button) {
    if (!button) return;
    const ui = THEME_UI[read()] || THEME_UI.auto;
    button.textContent = ui.label;
    button.title = ui.title;
    button.setAttribute("aria-label", ui.title + " (クリックで切り替え)");
  }

  // テーマボタンの表示とクリック時の循環・保存・適用を共通化する。
  // handlers.onChange は切り替え後に、handlers.onSystemChange があれば OS の
  // 配色変更時 (auto のときだけ) に呼ばれる。
  function initButton(button, handlers) {
    if (!button) return;
    handlers = handlers || {};
    renderButton(button);
    button.addEventListener("click", () => {
      const next = MODES[(MODES.indexOf(read()) + 1) % MODES.length];
      try { localStorage.setItem(KEY, next); } catch (e) { /* 保存できない環境では無視 */ }
      apply(next);
      renderButton(button);
      if (handlers.onChange) handlers.onChange();
    });
    if (handlers.onSystemChange && window.matchMedia) {
      const mq = window.matchMedia("(prefers-color-scheme: light)");
      const onChange = () => {
        if (read() !== "auto") return;
        handlers.onSystemChange();
      };
      if (mq.addEventListener) mq.addEventListener("change", onChange);
      else if (mq.addListener) mq.addListener(onChange);
    }
  }

  window.quagentTheme = {
    KEY: KEY,
    MODES: MODES,
    read: read,
    apply: apply,
    resolved: resolved,
    initButton: initButton,
  };
  apply(read());
})();
