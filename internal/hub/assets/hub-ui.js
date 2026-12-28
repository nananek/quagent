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

  function closeDialog(dialog) {
    if (!dialog) return;
    if (typeof dialog.close === "function" && dialog.open) dialog.close();
    else dialog.removeAttribute("open");
  }

  let confirmDialogEl = null;
  let confirmDialogReady = false;
  let confirmState = null;

  function setConfirmStatus(text, ok) {
    const statusEl = document.getElementById("confirm-dialog-status");
    if (!statusEl) return;
    statusEl.textContent = text || "";
    statusEl.classList.toggle("ng", !ok);
  }

  function resetConfirmButtons() {
    const cancelBtn = document.getElementById("confirm-dialog-cancel");
    const confirmBtn = document.getElementById("confirm-dialog-confirm");
    if (cancelBtn) cancelBtn.disabled = false;
    if (confirmBtn) confirmBtn.disabled = false;
  }

  function setConfirmButtonsDisabled(disabled) {
    const cancelBtn = document.getElementById("confirm-dialog-cancel");
    const confirmBtn = document.getElementById("confirm-dialog-confirm");
    if (cancelBtn) cancelBtn.disabled = disabled;
    if (confirmBtn) confirmBtn.disabled = disabled;
  }

  async function runConfirmAction() {
    const state = confirmState;
    if (!state || state.busy) return;
    const options = state.options;
    state.busy = true;
    setConfirmButtonsDisabled(true);
    if (options.trigger) options.trigger.disabled = true;
    setConfirmStatus(options.pendingMessage || "", true);
    try {
      if (typeof options.onStart === "function") options.onStart();
      const value = await options.action();
      confirmState = null;
      closeDialog(confirmDialogEl);
      state.resolve({ status: "confirmed", value: value });
    } catch (e) {
      const message = (e && e.message) ? String(e.message) : "操作できませんでした。";
      state.busy = false;
      resetConfirmButtons();
      if (options.trigger) options.trigger.disabled = false;
      setConfirmStatus(message, false);
      if (typeof options.onError === "function") options.onError(message);
    }
  }

  function cancelConfirm() {
    const state = confirmState;
    if (!state || state.busy) return;
    confirmState = null;
    closeDialog(confirmDialogEl);
    resetConfirmButtons();
    state.resolve({ status: "cancelled" });
  }

  function ensureConfirmDialog() {
    if (confirmDialogReady) return confirmDialogEl;
    const dialog = document.getElementById("confirm-dialog");
    confirmDialogEl = dialog;
    confirmDialogReady = true;
    if (!dialog || typeof dialog.showModal !== "function") return dialog;
    const cancelBtn = document.getElementById("confirm-dialog-cancel");
    const confirmBtn = document.getElementById("confirm-dialog-confirm");
    if (cancelBtn) cancelBtn.addEventListener("click", cancelConfirm);
    if (confirmBtn) confirmBtn.addEventListener("click", runConfirmAction);
    dialog.addEventListener("cancel", (ev) => {
      ev.preventDefault();
      cancelConfirm();
    });
    return dialog;
  }

  async function confirmFallback(options) {
    const text = [options.title, options.message, options.note].filter(Boolean).join("\n");
    if (!window.confirm(text)) return { status: "cancelled" };
    if (options.trigger) options.trigger.disabled = true;
    try {
      if (typeof options.onStart === "function") options.onStart();
      const value = await options.action();
      return { status: "confirmed", value: value };
    } catch (e) {
      const message = (e && e.message) ? String(e.message) : "操作できませんでした。";
      if (options.trigger) options.trigger.disabled = false;
      if (typeof options.onError === "function") options.onError(message);
      return { status: "failed", message: message };
    }
  }

  function confirmDialog(options) {
    const opts = options || {};
    const dialog = ensureConfirmDialog();
    if (!dialog || typeof dialog.showModal !== "function") {
      return confirmFallback(opts);
    }
    return new Promise((resolve) => {
      if (confirmState || dialog.open) {
        resolve({ status: "cancelled" });
        return;
      }
      confirmState = { options: opts, resolve: resolve, busy: false };
      const titleEl = document.getElementById("confirm-dialog-title");
      const messageEl = document.getElementById("confirm-dialog-message");
      const noteEl = document.getElementById("confirm-dialog-note");
      const cancelBtn = document.getElementById("confirm-dialog-cancel");
      const confirmBtn = document.getElementById("confirm-dialog-confirm");
      if (titleEl) titleEl.textContent = opts.title || "";
      if (messageEl) messageEl.textContent = opts.message || "";
      if (noteEl) {
        noteEl.textContent = opts.note || "";
        noteEl.hidden = !opts.note;
      }
      if (cancelBtn) cancelBtn.textContent = opts.cancelLabel || "キャンセル";
      if (confirmBtn) {
        confirmBtn.textContent = opts.confirmLabel || "OK";
        confirmBtn.classList.toggle("danger", !!opts.danger);
      }
      resetConfirmButtons();
      setConfirmStatus("", true);
      dialog.showModal();
    });
  }

  function wireCopyButton(button, options) {
    if (!button || !options) return;
    const feedback = options.feedback || {};
    const initialLabel = button.textContent;
    let resetTimer = null;
    button.addEventListener("click", async () => {
      const text = typeof options.getText === "function" ? options.getText() : "";
      if (text === null || text === undefined) return;
      let ok = false;
      try {
        if (navigator.clipboard && navigator.clipboard.writeText) {
          await navigator.clipboard.writeText(text);
        } else if (typeof options.fallbackSelect === "function") {
          options.fallbackSelect();
          document.execCommand("copy");
        } else {
          throw new Error("clipboard unavailable");
        }
        ok = true;
      } catch (e) {
        ok = false;
        if (options.selectOnFailure && typeof options.fallbackSelect === "function") {
          options.fallbackSelect();
        }
      }
      if (feedback.target === "status" && typeof feedback.showStatus === "function") {
        feedback.showStatus(ok ? feedback.successText : feedback.failureText, ok);
      } else {
        button.textContent = ok ? feedback.successText : feedback.failureText;
      }
      const resetMs = typeof feedback.resetMs === "number"
        ? feedback.resetMs
        : (feedback.target === "status" ? 0 : 1500);
      const resetOnFailure = feedback.resetOnFailure !== false;
      if (resetTimer) {
        clearTimeout(resetTimer);
        resetTimer = null;
      }
      if (resetMs > 0 && (ok || resetOnFailure)) {
        resetTimer = setTimeout(() => {
          resetTimer = null;
          if (feedback.target === "status" && typeof feedback.showStatus === "function") {
            feedback.showStatus("", true);
          } else {
            const resetText = feedback.resetText !== undefined ? feedback.resetText : initialLabel;
            button.textContent = resetText;
          }
        }, resetMs);
      }
    });
  }

  function noticeTitle(kind) {
    switch (String(kind || "").trim()) {
      case "question":
        return "opencode: 質問";
      case "websearch":
        return "opencode: Web 検索の許可";
      default:
        return "opencode: 入力待ち";
    }
  }

  function appendNoticeFields(card, fields) {
    if (!Array.isArray(fields)) return;
    for (const f of fields) {
      if (!f) continue;
      const label = String(f.label || "").trim();
      const text = String(f.text || "");
      const line = label ? label + ": " + text : text;
      if (line.trim()) card.appendChild(el("div", "reason", line));
    }
  }

  function noticeOptionValue(opt) {
    const label = String((opt && opt.label) || "").trim();
    const value = String((opt && opt.value) || "").trim();
    return value || label;
  }

  function noticeOptionLabel(opt) {
    const label = String((opt && opt.label) || "").trim();
    const value = String((opt && opt.value) || "").trim();
    return label || value;
  }

  // buildNoticeForm は NoticeInput の一覧から回答フォームを組み立て、送信時に
  // 項目キー -> 入力文字列の map を onSubmit へ渡す。検証と型変換はサーバー側の
  // console.ParseNoticeAnswer に任せ、ここでは入力部品だけを作る。
  function buildNoticeForm(inputs, onSubmit) {
    const form = el("form", "notice-form");
    form.noValidate = true;
    const getters = [];
    for (const input of inputs || []) {
      if (!input || !input.key) continue;
      const key = String(input.key);
      const field = el("label", "notice-field");
      const labelText = String(input.label || key).trim() || key;
      const requiredMark = input.required ? " *" : "";
      field.appendChild(el("span", "notice-label", labelText + requiredMark));
      const options = Array.isArray(input.options) ? input.options.filter((opt) => noticeOptionValue(opt) !== "") : [];
      const typ = String(input.type || "string").trim() || "string";
      let getter = null;

      if (options.length > 0) {
        const select = document.createElement("select");
        select.name = key;
        if (input.multiple) select.multiple = true;
        if (!input.multiple) {
          const blank = document.createElement("option");
          blank.value = "";
          blank.textContent = "選択してください";
          select.appendChild(blank);
        }
        for (const opt of options) {
          const o = document.createElement("option");
          o.value = noticeOptionValue(opt);
          o.textContent = noticeOptionLabel(opt);
          select.appendChild(o);
        }
        field.appendChild(select);
        let custom = null;
        if (input.custom) {
          custom = document.createElement("input");
          custom.type = "text";
          custom.name = key + "__custom";
          custom.maxLength = 500;
          custom.placeholder = input.multiple ? "自由入力 (カンマ区切り、任意)" : "自由入力 (任意)";
          custom.setAttribute("aria-label", labelText + " 自由入力");
          field.appendChild(custom);
        }
        getter = () => {
          const selected = Array.from(select.selectedOptions || [])
            .map((o) => String(o.value || "").trim())
            .filter(Boolean);
          const customText = custom ? String(custom.value || "").trim() : "";
          if (input.multiple) {
            const parts = selected.slice();
            if (customText) {
              const split = customText.split(/[,、\n\r]+/).map((x) => x.trim()).filter(Boolean);
              parts.push(...split);
            }
            return parts.join(",");
          }
          if (customText) return customText;
          return selected[0] || "";
        };
      } else {
        const text = document.createElement("input");
        text.type = "text";
        text.name = key;
        text.maxLength = 500;
        text.setAttribute("aria-label", labelText);
        if (typ === "boolean") text.placeholder = "true / false";
        else if (typ === "number") text.placeholder = "数値";
        else if (typ === "integer") text.placeholder = "整数";
        else if (typ === "multiselect") text.placeholder = "カンマ区切りで入力";
        else text.placeholder = "入力";
        field.appendChild(text);
        getter = () => String(text.value || "").trim();
      }
      form.appendChild(field);
      getters.push({ key: key, get: getter });
    }
    const submit = el("button", "primary", "回答を送信");
    submit.type = "submit";
    const row = el("div", "row");
    row.appendChild(submit);
    form.appendChild(row);
    form.addEventListener("submit", (ev) => {
      ev.preventDefault();
      const raw = {};
      for (const item of getters) {
        raw[item.key] = item.get();
      }
      if (typeof onSubmit === "function") onSubmit(raw);
    });
    return form;
  }

  window.quagentUI = {
    el,
    errorBody,
    formatDateTime,
    postJSON,
    confirm: confirmDialog,
    wireCopyButton,
    noticeTitle,
    appendNoticeFields,
    buildNoticeForm,
  };
})();
