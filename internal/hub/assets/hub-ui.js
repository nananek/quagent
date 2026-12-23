// quagent hub の共通 UI ユーティリティ。CSP でインライン script を使えないため
// 外部ファイルにし、画面固有のスクリプトより先に読み込む。
"use strict";

(function () {
  // el は要素を作る。cls が空ならクラスを付けず、text が null / undefined なら
  // 本文を設定しない (空文字や 0 はそのまま設定する)。
  function el(tag, cls, text) {
    const e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text != null) e.textContent = text;
    return e;
  }

  // errorBody は失敗応答の本文を読む。truncate が true なら 300 文字で切り詰める。
  async function errorBody(res, truncate = true) {
    try {
      const t = String((await res.text()) || "").trim();
      if (truncate && t.length > 300) return t.slice(0, 300) + "…";
      return t;
    } catch (e) {
      return "";
    }
  }

  // formatDateTime は日時を ja-JP のフル日時 (24 時間表記) で整形する。
  // empty を省略すると空入力は "—"、不正な日時は入力そのものになる。
  // empty を渡すと空入力・不正な日時をその値へフォールバックする (イメージ画面)。
  function formatDateTime(v, empty) {
    if (empty === undefined) {
      if (!v) return "—";
      const d = new Date(v);
      if (isNaN(d.getTime())) return String(v);
      return d.toLocaleString("ja-JP", { hour12: false });
    }
    const d = new Date(v);
    if (isNaN(d.getTime())) return v || empty;
    return d.toLocaleString("ja-JP", { hour12: false });
  }

  // postJSON は same-origin へ JSON を POST する fetch の薄いラッパー。
  // body を省略したときは Content-Type と本文を付けない。HTTP エラーは
  // 呼び出し側で扱う。
  function postJSON(path, body) {
    const init = { method: "POST", credentials: "same-origin" };
    if (body !== undefined) {
      init.headers = { "Content-Type": "application/json" };
      init.body = JSON.stringify(body);
    }
    return fetch(path, init);
  }

  window.quagentUI = { el, errorBody, formatDateTime, postJSON };
})();
