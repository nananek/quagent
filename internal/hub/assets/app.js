// quagent hub のブラウザ側。端末 (xterm.js) と承認パネル (承認待ち / ログ / 履歴) を
// WebSocket で中継する。
"use strict";

(function () {
  const enc = new TextEncoder();
  let consoleWS = null;
  let termWS = null;
  let term = null;
  let terminalStarted = false;
  let approvalsStarted = false;

  // パスキーでログインした運用者は複数のセッションを開けるため、画面が対象
  // セッションの ID を data-session に埋め込む。ワンタイム URL を交換した端末
  // では空で、Cookie に束縛されたセッションが使われる。
  const SESSION_QUERY = (() => {
    const id = document.body && document.body.dataset ? document.body.dataset.session : "";
    return id ? "?session=" + encodeURIComponent(id) : "";
  })();

  // --- 接続状態の表示 ---
  const connEl = document.getElementById("conn");
  const setConn = (ok, text) => {
    if (!connEl) return;
    connEl.hidden = false;
    connEl.className = "conn " + (ok ? "ok" : "ng");
    connEl.textContent = text;
  };

  // --- テーマ ---
  // ライトは Shirasagi (白鷺の姫君) 配色。app.css の変数と同じ値を使う。
  // 端末 (xterm.js) は CSS の変数を読まないため、テーマごとの配色をここに持つ。
  const TERM_THEMES = {
    dark: { background: "#11131a", foreground: "#e6e6e6" },
    light: {
      background: "#f9f8f5",
      foreground: "#243a58",
      cursor: "#9d3e68",
      cursorAccent: "#f9f8f5",
      selectionBackground: "#f0dce5",
      selectionForeground: "#243a58",
      black: "#243a58",
      red: "#9d3e68",
      green: "#28705d",
      yellow: "#8c6b25",
      blue: "#31547f",
      magenta: "#76527e",
      cyan: "#3e7580",
      white: "#eff5f5",
      brightBlack: "#617386",
      brightRed: "#b6517b",
      brightGreen: "#3c8873",
      brightYellow: "#a88232",
      brightBlue: "#4b6f9b",
      brightMagenta: "#91699a",
      brightCyan: "#59919b",
      brightWhite: "#f9f8f5",
    },
  };
  const THEME_UI = {
    auto: { label: "◐", title: "テーマ: システムに合わせる" },
    light: { label: "☀", title: "テーマ: ライト" },
    dark: { label: "☾", title: "テーマ: ダーク" },
  };
  // テーマ状態は theme.js (描画前に読み込む) が持つ。無い場合はダーク固定で続行する。
  const theme = window.quagentTheme || null;
  const themeBtn = document.getElementById("theme-toggle");

  function resolvedTheme() {
    return theme ? theme.resolved(theme.read()) : "dark";
  }

  function applyTermTheme() {
    if (term) term.options.theme = TERM_THEMES[resolvedTheme()] || TERM_THEMES.dark;
  }

  // エージェントの TUI は端末の配色を色問い合わせ (OSC 11) で決める。quagent run が
  // 起動端末の配色を判定できなかったとき、hub がここで送った配色をファイル経由で
  // __attach に渡す (色が tmux クライアントの接続状況で揺れるのを防ぐ)。
  function sendTermTheme() {
    if (termWS && termWS.readyState === WebSocket.OPEN) {
      termWS.send(JSON.stringify({ type: "theme", scheme: resolvedTheme() }));
    }
  }

  function renderThemeButton() {
    if (!themeBtn || !theme) return;
    const ui = THEME_UI[theme.read()] || THEME_UI.auto;
    themeBtn.textContent = ui.label;
    themeBtn.title = ui.title;
    themeBtn.setAttribute("aria-label", ui.title + " (クリックで切り替え)");
  }

  function initTheme() {
    if (!theme || !themeBtn) return;
    renderThemeButton();
    themeBtn.addEventListener("click", () => {
      const next = theme.MODES[(theme.MODES.indexOf(theme.read()) + 1) % theme.MODES.length];
      try { localStorage.setItem(theme.KEY, next); } catch (e) { /* 保存できない環境では無視 */ }
      theme.apply(next);
      renderThemeButton();
      applyTermTheme();
      sendTermTheme();
    });
    // 自動のときは OS の設定変更に追従して端末の配色も切り替える (ページは CSS が追従)。
    if (window.matchMedia) {
      const mq = window.matchMedia("(prefers-color-scheme: light)");
      const onChange = () => {
        if (theme.read() !== "auto") return;
        applyTermTheme();
        sendTermTheme();
      };
      if (mq.addEventListener) mq.addEventListener("change", onChange);
      else if (mq.addListener) mq.addListener(onChange);
    }
  }

  initTheme();

  // --- パスキー管理 (設定画面のパスキーセクション) ---
  // ログイン済みの運用者が、この端末のパスキーを一覧・追加・名前変更・削除する。
  // begin の応答変換と finish の本文組み立てはログイン側と共有する
  // passkey.js (window.quagentPasskey) を使う。
  function errorBody(res) {
    return res.text().then((text) => {
      const t = String(text || "").trim();
      return t.length > 300 ? t.slice(0, 300) + "…" : t;
    }).catch(() => "");
  }

  function formatPasskeyTime(v) {
    if (!v) return "—";
    const d = new Date(v);
    if (isNaN(d.getTime())) return String(v);
    return d.toLocaleString("ja-JP", { hour12: false });
  }

  function initPasskeyRegister() {
    const panel = document.getElementById("passkey-panel");
    if (!panel) return;
    const btn = document.getElementById("passkey-register");
    const statusEl = document.getElementById("register-status");
    const loadingEl = document.getElementById("passkey-loading");
    const errorEl = document.getElementById("passkey-error");
    const emptyEl = document.getElementById("passkey-empty");
    const listWrap = document.getElementById("passkey-list-wrap");
    const listEl = document.getElementById("passkey-list");

    function setStatus(text, ok) {
      if (!statusEl) return;
      statusEl.textContent = text;
      statusEl.classList.toggle("ng", !ok);
    }
    function setLoading(on) {
      if (loadingEl) loadingEl.hidden = !on;
    }
    function setLoadError(text) {
      if (!errorEl) return;
      errorEl.textContent = text || "";
      errorEl.hidden = !text;
    }
    function el(tag, cls, text) {
      const n = document.createElement(tag);
      if (cls) n.className = cls;
      if (text !== undefined) n.textContent = text;
      return n;
    }

    // 削除は一覧の行に常時表示しない。行の「操作」を開いて「削除…」を選び、
    // パスキー名を確認するダイアログで確定してから API を呼ぶ。
    const deleteDialog = document.getElementById("passkey-delete-dialog");
    const deleteMessage = document.getElementById("passkey-delete-message");
    const deleteCancel = document.getElementById("passkey-delete-cancel");
    const deleteConfirm = document.getElementById("passkey-delete-confirm");
    let pendingDelete = null;
    let deleteBusy = false;

    function closeDeleteDialog() {
      pendingDelete = null;
      deleteBusy = false;
      if (deleteConfirm) deleteConfirm.disabled = false;
      if (deleteDialog && typeof deleteDialog.close === "function" && deleteDialog.open) {
        deleteDialog.close();
      }
    }

    async function deletePasskey(item) {
      setStatus("パスキーを削除しています…", true);
      try {
        const res = await fetch("/api/passkeys/delete", {
          method: "POST",
          credentials: "same-origin",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ id: item.id }),
        });
        if (!res.ok) {
          const detail = await errorBody(res);
          setStatus("パスキーを削除できませんでした (" + res.status + ")" + (detail ? ": " + detail : ""), false);
          return;
        }
        setStatus("パスキー「" + item.name + "」を削除しました。", true);
        await loadPasskeys();
      } catch (e) {
        setStatus("パスキーを削除できませんでした (通信エラー)。", false);
      } finally {
        closeDeleteDialog();
      }
    }

    function openDeleteDialog(item) {
      if (!deleteDialog || typeof deleteDialog.showModal !== "function") {
        if (!window.confirm("パスキー「" + item.name + "」を削除しますか？\n削除すると、このパスキーではログインできなくなります。")) return;
        deletePasskey(item);
        return;
      }
      pendingDelete = item;
      deleteBusy = false;
      if (deleteConfirm) deleteConfirm.disabled = false;
      if (deleteMessage) {
        deleteMessage.textContent = "パスキー「" + (item.name || "パスキー") + "」を削除します。";
      }
      deleteDialog.showModal();
    }

    if (deleteCancel) {
      deleteCancel.addEventListener("click", () => closeDeleteDialog());
    }
    if (deleteConfirm) {
      deleteConfirm.addEventListener("click", () => {
        if (deleteBusy || !pendingDelete) return;
        deleteBusy = true;
        deleteConfirm.disabled = true;
        deletePasskey(pendingDelete);
      });
    }
    if (deleteDialog) {
      deleteDialog.addEventListener("cancel", (ev) => {
        ev.preventDefault();
        closeDeleteDialog();
      });
    }

    async function renamePasskey(item) {
      const input = window.prompt("パスキーの名前を入力してください。", item.name || "");
      if (input === null) return;
      const name = String(input).trim();
      if (!name) {
        setStatus("パスキーの名前を入力してください。", false);
        return;
      }
      setStatus("パスキーの名前を変更しています…", true);
      try {
        const res = await fetch("/api/passkeys/rename", {
          method: "POST",
          credentials: "same-origin",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ id: item.id, name: name }),
        });
        if (!res.ok) {
          const detail = await errorBody(res);
          setStatus("パスキーの名前を変更できませんでした (" + res.status + ")" + (detail ? ": " + detail : ""), false);
          return;
        }
        setStatus("パスキーの名前を変更しました。", true);
        await loadPasskeys();
      } catch (e) {
        setStatus("パスキーの名前を変更できませんでした (通信エラー)。", false);
      }
    }

    function renderRow(item) {
      const li = el("li", "passkey-row");
      const head = el("div", "passkey-head");
      head.appendChild(el("span", "passkey-name", item.name || "パスキー"));
      const toggleBtn = el("button", "passkey-toggle", "操作");
      toggleBtn.type = "button";
      toggleBtn.setAttribute("aria-expanded", "false");
      head.appendChild(toggleBtn);
      li.appendChild(head);
      const meta = el("div", "passkey-meta");
      meta.appendChild(el("span", null, "登録: " + formatPasskeyTime(item.created_at)));
      meta.appendChild(el("span", null, "最終使用: " + (item.last_used_at ? formatPasskeyTime(item.last_used_at) : "まだ使われていません")));
      if (item.transports && item.transports.length) {
        meta.appendChild(el("span", null, "transports: " + item.transports.join(", ")));
      }
      li.appendChild(meta);
      const actions = el("div", "passkey-actions");
      actions.hidden = true;
      const renameBtn = el("button", null, "名前変更");
      renameBtn.type = "button";
      renameBtn.addEventListener("click", () => renamePasskey(item));
      const deleteBtn = el("button", "danger", "削除…");
      deleteBtn.type = "button";
      deleteBtn.addEventListener("click", () => openDeleteDialog(item));
      actions.appendChild(renameBtn);
      actions.appendChild(deleteBtn);
      li.appendChild(actions);
      toggleBtn.addEventListener("click", () => {
        actions.hidden = !actions.hidden;
        toggleBtn.setAttribute("aria-expanded", actions.hidden ? "false" : "true");
      });
      return li;
    }

    function applyPasskeyList(items) {
      const has = items.length > 0;
      if (emptyEl) emptyEl.hidden = has;
      if (listWrap) listWrap.hidden = !has;
      if (listEl) {
        listEl.textContent = "";
        items.forEach((item) => listEl.appendChild(renderRow(item)));
      }
      if (btn) {
        btn.textContent = has ? "追加で登録" : "パスキーを登録";
        btn.classList.toggle("primary", !has);
      }
    }

    async function loadPasskeys() {
      setLoading(true);
      setLoadError("");
      try {
        const res = await fetch("/api/passkeys", { credentials: "same-origin" });
        if (!res.ok) {
          const detail = await errorBody(res);
          setLoadError("パスキーの一覧を取得できませんでした (" + res.status + ")" + (detail ? ": " + detail : ""));
          return;
        }
        const data = await res.json();
        applyPasskeyList(Array.isArray(data.passkeys) ? data.passkeys : []);
      } catch (e) {
        setLoadError("パスキーの一覧を取得できませんでした (通信エラー)。");
      } finally {
        setLoading(false);
      }
    }

    if (!btn) {
      loadPasskeys();
      return;
    }
    if (!window.PublicKeyCredential || !navigator.credentials) {
      btn.disabled = true;
      btn.title = "このブラウザはパスキーに対応していません";
      setStatus("このブラウザはパスキーに対応していません。", false);
      loadPasskeys();
      return;
    }
    const passkey = window.quagentPasskey;
    btn.addEventListener("click", async () => {
      btn.disabled = true;
      setStatus("パスキーの登録を準備しています…", true);
      try {
        const begin = await fetch("/api/webauthn/register/begin", {
          method: "POST",
          credentials: "same-origin",
          headers: { "Content-Type": "application/json" },
        });
        if (!begin.ok) {
          const detail = await errorBody(begin);
          setStatus("パスキーの登録を開始できませんでした (" + begin.status + ")" + (detail ? ": " + detail : ""), false);
          return;
        }
        const optionsJSON = await begin.json();
        const publicKey = passkey.decodeCreationOptions(optionsJSON.publicKey || optionsJSON);
        setStatus("認証器でパスキーを作成しています…", true);
        const cred = await navigator.credentials.create({ publicKey: publicKey });
        if (!cred) {
          setStatus("パスキーの作成がキャンセルされました。", false);
          return;
        }
        setStatus("パスキーを保存しています…", true);
        const finish = await fetch("/api/webauthn/register/finish", {
          method: "POST",
          credentials: "same-origin",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify(passkey.encodeAttestation(cred)),
        });
        if (finish.ok) {
          setStatus("パスキーを登録しました。次回からパスキーでログインできます。", true);
          await loadPasskeys();
          return;
        }
        const detail = await errorBody(finish);
        setStatus("パスキーを登録できませんでした (" + finish.status + ")" + (detail ? ": " + detail : ""), false);
      } catch (e) {
        if (e && e.name === "NotAllowedError") {
          setStatus("パスキーの操作がキャンセルまたはタイムアウトしました。", false);
        } else if (e && e.name === "InvalidStateError") {
          setStatus("この端末には既にパスキーが登録されています。", false);
        } else {
          setStatus("パスキーを登録できませんでした (通信エラー)。", false);
        }
      } finally {
        btn.disabled = false;
      }
    });
    loadPasskeys();
  }
  initPasskeyRegister();

  // --- セッション詳細と終了操作 ---
  function formatDetailTime(v) {
    if (!v) return "—";
    const d = new Date(v);
    if (isNaN(d.getTime())) return String(v);
    return d.toLocaleString("ja-JP", { hour12: false });
  }

  function stateLabel(state) {
    return state === "terminating" ? "終了処理中" : "実行中";
  }

  function versionLabel(status) {
    switch (status) {
      case "match": return "一致";
      case "mismatch": return "不一致";
      case "unknown": return "申告なし";
    }
    return status || "不明";
  }

  function closeDialog(dialog) {
    if (!dialog) return;
    if (typeof dialog.close === "function" && dialog.open) dialog.close();
    else dialog.removeAttribute("open");
  }

  function showElement(el, on) {
    if (el) el.hidden = !on;
  }

  // 詳細の項目は構造化された操作画面と端末画面のダイアログで共有する。
  // 値は textContent で入れる (サーバー由来の文字列を HTML として解釈しない)。
  function applyDetailFields(data) {
    const set = (name, value) => {
      const el = document.getElementById(name);
      if (el) el.textContent = value === undefined || value === null || value === "" ? "—" : String(value);
    };
    set("detail-name", data.name || data.id);
    set("detail-state", stateLabel(data.state));
    set("detail-repo", data.repo);
    set("detail-agent", data.agent === "none" ? "none (自動起動しない)" : data.agent);
    set("detail-remote", data.remote_login === "true" ? "有効" : "無効");
    set("detail-started", formatDetailTime(data.started_at));
    set("detail-run-id", data.run_id || data.id);
    set("detail-version",
      "hub " + (data.hub_version || "?") +
      " / run " + (data.run_version ? data.run_version : "申告なし") +
      " (" + versionLabel(data.version_status) + ")");
    const remoteFields = document.getElementById("remote-fields");
    if (remoteFields) {
      const hasRemote = Boolean(data.remote_hostname || data.remote_dns || data.remote_ips || data.remote_ssh);
      remoteFields.hidden = !hasRemote;
      set("remote-hostname", data.remote_hostname);
      set("remote-dns", data.remote_dns);
      set("remote-ips", data.remote_ips);
      set("remote-ssh", data.remote_ssh);
    }
  }

  function syncTerminateButton(btn, data) {
    if (btn && data && data.state === "terminating") {
      btn.disabled = true;
      btn.textContent = "終了処理中…";
    }
  }

  // 終了の確認ダイアログ (native <dialog>)。一覧・端末画面・構造化された操作画面で
  // 共有する。キャンセルと Esc は何もせず閉じ、通信中は確定を無効にして二重送信を防ぐ。
  let terminateDialogUI = null;
  function getTerminateDialog() {
    if (terminateDialogUI) return terminateDialogUI;
    const dialog = document.getElementById("terminate-dialog");
    if (!dialog) return null;
    const messageEl = document.getElementById("terminate-message");
    const statusEl = document.getElementById("terminate-dialog-status");
    const cancelBtn = document.getElementById("terminate-cancel");
    const confirmBtn = document.getElementById("terminate-confirm");
    let pending = null;
    let busy = false;

    function setStatus(text, ok) {
      if (!statusEl) return;
      statusEl.textContent = text || "";
      statusEl.classList.toggle("ng", !ok);
    }
    function resetButtons() {
      if (confirmBtn) confirmBtn.disabled = false;
      if (cancelBtn) cancelBtn.disabled = false;
    }
    function close() {
      pending = null;
      busy = false;
      resetButtons();
      closeDialog(dialog);
    }
    function open(job) {
      if (busy || dialog.open) return;
      // showModal が無いブラウザでは確認をモーダルにできないため、実行しない。
      if (typeof dialog.showModal !== "function") return;
      pending = job;
      resetButtons();
      setStatus("", true);
      if (messageEl) {
        messageEl.textContent = "セッション「" + (job.name || job.id) + "」のエージェントを終了します。";
      }
      dialog.showModal();
    }
    async function confirm() {
      if (busy || !pending) return;
      const job = pending;
      busy = true;
      if (confirmBtn) confirmBtn.disabled = true;
      if (cancelBtn) cancelBtn.disabled = true;
      if (job.trigger) job.trigger.disabled = true;
      if (job.onStart) job.onStart();
      setStatus("終了を要求しています…", true);
      try {
        const res = await fetch("/api/sessions/" + encodeURIComponent(job.id) + "/terminate", {
          method: "POST",
          credentials: "same-origin",
        });
        if (!res.ok) {
          const detail = await errorBody(res);
          const msg = "エージェントを終了できませんでした (" + res.status + ")" + (detail ? ": " + detail : "");
          busy = false;
          if (job.trigger) job.trigger.disabled = false;
          resetButtons();
          setStatus(msg, false);
          if (job.onError) job.onError(msg);
          return;
        }
        const data = await res.json();
        busy = false;
        close();
        if (job.onSuccess) job.onSuccess(data, job.id);
      } catch (e) {
        const msg = "エージェントを終了できませんでした (通信エラー)。";
        busy = false;
        if (job.trigger) job.trigger.disabled = false;
        resetButtons();
        setStatus(msg, false);
        if (job.onError) job.onError(msg);
      }
    }
    if (cancelBtn) {
      cancelBtn.addEventListener("click", () => {
        if (!busy) close();
      });
    }
    if (confirmBtn) confirmBtn.addEventListener("click", confirm);
    dialog.addEventListener("cancel", (ev) => {
      ev.preventDefault();
      if (!busy) close();
    });
    terminateDialogUI = { open: open };
    return terminateDialogUI;
  }

  // セッション一覧の「終了」ボタン。端末画面と同じ API を呼び、成功したら行を消す。
  function initListTerminate() {
    const dialog = getTerminateDialog();
    if (!dialog) return;
    const buttons = document.querySelectorAll("#session-list button[data-terminate]");
    buttons.forEach((btn) => {
      btn.addEventListener("click", () => {
        const id = btn.dataset.terminate || "";
        const name = btn.dataset.name || id;
        dialog.open({
          id: id,
          name: name,
          trigger: btn,
          onSuccess: () => {
            const li = btn.closest("li");
            if (li) li.remove();
          },
        });
      });
    });
  }

  // 端末画面 (index.html) の詳細ダイアログ。詳細は既存の GET /api/sessions/<ID>
  // から取得し、構造化された操作画面と同じ項目を同じ formatter で埋める。
  function initTerminalDetails() {
    const openBtn = document.getElementById("session-details-open");
    const detailsDialog = document.getElementById("session-details-dialog");
    if (openBtn && detailsDialog) {
      const id = (document.body && document.body.dataset ? document.body.dataset.session : "") || "";
      const loadingEl = document.getElementById("detail-loading");
      const missingEl = document.getElementById("detail-missing");
      const errorEl = document.getElementById("detail-error");
      const errorMsgEl = document.getElementById("detail-error-message");
      const contentEl = document.getElementById("detail-content");
      const retryBtn = document.getElementById("detail-retry");
      const closeBtn = document.getElementById("session-details-close");
      const terminateBtn = document.getElementById("session-terminate");
      let requestSeq = 0;

      async function loadDetail() {
        const seq = ++requestSeq;
        showElement(loadingEl, true);
        showElement(missingEl, false);
        showElement(errorEl, false);
        showElement(contentEl, false);
        try {
          const res = await fetch("/api/sessions/" + encodeURIComponent(id), {
            credentials: "same-origin",
          });
          if (seq !== requestSeq) return;
          if (res.status === 404) {
            showElement(loadingEl, false);
            showElement(missingEl, true);
            return;
          }
          if (!res.ok) {
            const detail = await errorBody(res);
            showElement(loadingEl, false);
            showElement(errorEl, true);
            if (errorMsgEl) {
              errorMsgEl.textContent = "セッションの詳細を取得できませんでした (" + res.status + ")" +
                (detail ? ": " + detail : "");
            }
            return;
          }
          const data = await res.json();
          if (seq !== requestSeq) return;
          applyDetailFields(data);
          showElement(loadingEl, false);
          showElement(contentEl, true);
          syncTerminateButton(terminateBtn, data);
        } catch (e) {
          if (seq !== requestSeq) return;
          showElement(loadingEl, false);
          showElement(errorEl, true);
          if (errorMsgEl) errorMsgEl.textContent = "セッションの詳細を取得できませんでした (通信エラー)。";
        }
      }

      function openDetails() {
        if (!detailsDialog.open) {
          if (typeof detailsDialog.showModal === "function") detailsDialog.showModal();
          else detailsDialog.setAttribute("open", "");
        }
        loadDetail();
      }

      openBtn.addEventListener("click", openDetails);
      if (closeBtn) closeBtn.addEventListener("click", () => closeDialog(detailsDialog));
      if (retryBtn) retryBtn.addEventListener("click", () => loadDetail());
      detailsDialog.addEventListener("cancel", (ev) => {
        ev.preventDefault();
        closeDialog(detailsDialog);
      });
    }

    const terminateBtn = document.getElementById("session-terminate");
    const terminateDialog = getTerminateDialog();
    if (terminateBtn && terminateDialog) {
      terminateBtn.addEventListener("click", () => {
        const id = terminateBtn.dataset.terminate ||
          (document.body && document.body.dataset ? document.body.dataset.session : "") || "";
        const name = terminateBtn.dataset.name || id;
        terminateDialog.open({
          id: id,
          name: name,
          trigger: terminateBtn,
          onSuccess: (data) => {
            applyDetailFields(data);
            syncTerminateButton(terminateBtn, data);
            terminateBtn.disabled = true;
            terminateBtn.textContent = "終了処理中…";
          },
        });
      });
    }
  }

  // 構造化されたセッション操作画面 (session_detail.html)。詳細は API から読み、
  // 読み込み中・対象なし (404)・取得失敗を出し分ける。終了後は登録が消えるまで
  // ポーリングし、404 になったら「終了しました」に切り替える。
  function initSessionDetail() {
    const root = document.getElementById("session-detail");
    if (!root) return;
    const id = root.dataset.session || (document.body && document.body.dataset ? document.body.dataset.session : "") || "";
    const loadingEl = document.getElementById("detail-loading");
    const missingEl = document.getElementById("detail-missing");
    const missingMsgEl = document.getElementById("detail-missing-message");
    const errorEl = document.getElementById("detail-error");
    const errorMsgEl = document.getElementById("detail-error-message");
    const contentEl = document.getElementById("detail-content");
    const retryBtn = document.getElementById("detail-retry");
    const terminateBtn = document.getElementById("session-terminate");
    const terminateStatus = document.getElementById("terminate-status");
    const terminateDialog = getTerminateDialog();
    let pollTimer = null;

    function stopPolling() {
      if (pollTimer) {
        clearInterval(pollTimer);
        pollTimer = null;
      }
    }
    function renderDetail(data) {
      applyDetailFields(data);
      const subRepo = document.getElementById("subnav-repo");
      if (subRepo) subRepo.textContent = data.repo || "";
      const subState = document.getElementById("subnav-state");
      if (subState) subState.textContent = data.state || "";
      syncTerminateButton(terminateBtn, data);
    }
    // 戻り値は "ok" / "gone" (対象なし) / "error"。
    async function fetchDetail(showLoading) {
      if (showLoading) {
        showElement(loadingEl, true);
        showElement(missingEl, false);
        showElement(errorEl, false);
        showElement(contentEl, false);
      }
      try {
        const res = await fetch("/api/sessions/" + encodeURIComponent(id), {
          credentials: "same-origin",
        });
        if (res.status === 404) {
          showElement(loadingEl, false);
          showElement(errorEl, false);
          showElement(contentEl, false);
          showElement(missingEl, true);
          return "gone";
        }
        if (!res.ok) {
          const detail = await errorBody(res);
          showElement(loadingEl, false);
          showElement(missingEl, false);
          showElement(contentEl, false);
          showElement(errorEl, true);
          if (errorMsgEl) {
            errorMsgEl.textContent = "セッションの詳細を取得できませんでした (" + res.status + ")" +
              (detail ? ": " + detail : "");
          }
          return "error";
        }
        const data = await res.json();
        showElement(loadingEl, false);
        showElement(errorEl, false);
        showElement(missingEl, false);
        showElement(contentEl, true);
        renderDetail(data);
        startTerminalComponent();
        startApprovalsOnce();
        startRemoteHistoryOnce(id);
        return "ok";
      } catch (e) {
        showElement(loadingEl, false);
        showElement(missingEl, false);
        showElement(contentEl, false);
        showElement(errorEl, true);
        if (errorMsgEl) errorMsgEl.textContent = "セッションの詳細を取得できませんでした (通信エラー)。";
        return "error";
      }
    }

    if (retryBtn) retryBtn.addEventListener("click", () => fetchDetail(true));
    if (terminateBtn && terminateDialog) {
      terminateBtn.addEventListener("click", () => {
        terminateDialog.open({
          id: id,
          name: terminateBtn.dataset.name || id,
          trigger: terminateBtn,
          onStart: () => {
            if (terminateStatus) {
              terminateStatus.classList.remove("ng");
              terminateStatus.textContent = "終了を要求しています…";
            }
          },
          onSuccess: (data) => {
            terminateBtn.disabled = true;
            terminateBtn.textContent = "終了処理中…";
            renderDetail(data);
            if (terminateStatus) terminateStatus.textContent = "終了を要求しました。セッションの終了を待っています…";
            stopPolling();
            pollTimer = setInterval(async () => {
              const result = await fetchDetail(false);
              if (result === "gone") {
                stopPolling();
                if (missingMsgEl) missingMsgEl.textContent = "セッションを終了しました。";
              }
            }, 500);
          },
          onError: (msg) => {
            if (terminateStatus) {
              terminateStatus.classList.add("ng");
              terminateStatus.textContent = msg;
            }
          },
        });
      });
    }
    // 詳細と起動ログは常時表示せず、ボタンからダイアログで開く。
    const detailsDialog = document.getElementById("session-details-dialog");
    const detailsOpenBtn = document.getElementById("session-details-open");
    const detailsCloseBtn = document.getElementById("session-details-close");
    if (detailsDialog && detailsOpenBtn) {
      detailsOpenBtn.addEventListener("click", () => {
        fetchDetail(false);
        if (!detailsDialog.open) detailsDialog.showModal();
      });
    }
    if (detailsDialog && detailsCloseBtn) {
      detailsCloseBtn.addEventListener("click", () => detailsDialog.close());
    }
    // ログダイアログ。host.log (全セッション) と run.log (ヘッドレスな run)
    // の末尾を API から取り、開いている間は定期的に更新する。
    const logDialog = document.getElementById("session-log-dialog");
    const logOpenBtn = document.getElementById("session-log-open");
    const logCloseBtn = document.getElementById("session-log-close");
    const logHostEl = document.getElementById("session-log-host");
    const logRunEl = document.getElementById("session-log-run");
    const logRunSection = document.getElementById("session-log-run-section");
    const logStatusEl = document.getElementById("session-log-status");
    let logTimer = null;
    function renderLogLines(el, lines, emptyText) {
      if (!el) return;
      const atBottom = el.scrollTop + el.clientHeight >= el.scrollHeight - 24;
      el.replaceChildren();
      if (!lines || lines.length === 0) {
        if (emptyText) {
          const p = document.createElement("p");
          p.className = "reason";
          p.textContent = emptyText;
          el.appendChild(p);
        }
        return;
      }
      lines.forEach((line) => {
        const div = document.createElement("div");
        div.textContent = line;
        el.appendChild(div);
      });
      if (atBottom) el.scrollTop = el.scrollHeight;
    }
    async function loadSessionLog() {
      try {
        const res = await fetch("/api/sessions/" + encodeURIComponent(id) + "/logs", {
          credentials: "same-origin",
        });
        if (!res.ok) {
          if (logStatusEl) logStatusEl.textContent = "ログを取得できませんでした (" + res.status + ")";
          return;
        }
        const data = await res.json();
        renderLogLines(logHostEl, data.host_log, "ホストの記録はまだありません。");
        if (logRunSection) logRunSection.hidden = !(data.run_log && data.run_log.length > 0);
        renderLogLines(logRunEl, data.run_log, "");
        if (logStatusEl) logStatusEl.textContent = "";
      } catch (e) {
        if (logStatusEl) logStatusEl.textContent = "ログを取得できませんでした (通信エラー)。";
      }
    }
    if (logDialog && logOpenBtn) {
      logOpenBtn.addEventListener("click", () => {
        if (!logDialog.open) logDialog.showModal();
        loadSessionLog();
        if (logTimer) clearInterval(logTimer);
        logTimer = setInterval(loadSessionLog, 3000);
      });
      logDialog.addEventListener("close", () => {
        if (logTimer) { clearInterval(logTimer); logTimer = null; }
      });
    }
    if (logDialog && logCloseBtn) {
      logCloseBtn.addEventListener("click", () => logDialog.close());
    }
    const startupDialog = document.getElementById("startup-dialog");
    const startupOpenBtn = document.getElementById("startup-open");
    const startupCloseBtn = document.getElementById("startup-dialog-close");
    const startupCopyBtn = document.getElementById("startup-dialog-copy");
    const startupStatusEl = document.getElementById("startup-dialog-status");
    const startupLogEl = document.getElementById("startup-dialog-log");
    let startupTimer = null;
    let startupLogText = "";
    async function loadStartupLog() {
      try {
        const res = await fetch("/api/startup/" + encodeURIComponent(id), {
          credentials: "same-origin",
        });
        if (!res.ok) {
          if (startupStatusEl) startupStatusEl.textContent = "起動ログを取得できませんでした (" + res.status + ")";
          return;
        }
        const state = await res.json();
        startupLogText = state.log || "";
        if (startupLogEl) startupLogEl.textContent = startupLogText || "（起動ログはありません）";
        if (startupStatusEl) {
          startupStatusEl.textContent =
            state.state === "running" ? "起動しました。" :
            state.state === "failed" ? ("起動に失敗しました。" + (state.error ? " " + state.error : "")) :
            state.state === "starting" ? "起動中です…" :
            "このセッションの起動ログは保存されていません。";
        }
        if (state.state !== "starting" && startupTimer) {
          clearInterval(startupTimer);
          startupTimer = null;
        }
      } catch (e) {
        if (startupStatusEl) startupStatusEl.textContent = "起動ログを取得できませんでした (通信エラー)。";
      }
    }
    if (startupDialog && startupOpenBtn) {
      startupOpenBtn.addEventListener("click", () => {
        if (!startupDialog.open) startupDialog.showModal();
        loadStartupLog();
        if (startupTimer) clearInterval(startupTimer);
        startupTimer = setInterval(loadStartupLog, 1000);
      });
      startupDialog.addEventListener("close", () => {
        if (startupTimer) {
          clearInterval(startupTimer);
          startupTimer = null;
        }
      });
    }
    if (startupDialog && startupCloseBtn) {
      startupCloseBtn.addEventListener("click", () => startupDialog.close());
    }
    if (startupCopyBtn) {
      startupCopyBtn.addEventListener("click", async () => {
        try {
          await navigator.clipboard.writeText(startupLogText);
          startupCopyBtn.textContent = "コピーしました";
        } catch (e) {
          startupCopyBtn.textContent = "コピーできません";
        }
        setTimeout(() => { startupCopyBtn.textContent = "ログをコピー"; }, 1500);
      });
    }
    fetchDetail(true);
  }
  // --- 起動ログ ---
  // hub が記録した起動ログをポーリングで読み、成功したら操作画面へ移る。
  // 失敗したときは画面に留まり、見出し・状態・全文のログを読めるまま残す。
  function initStartup() {
    const panel = document.getElementById("startup-panel");
    if (!panel) return;
    const id = panel.dataset.session ||
      (document.body && document.body.dataset ? document.body.dataset.session : "") || "";
    const headingEl = document.getElementById("startup-heading");
    const statusEl = document.getElementById("startup-status");
    const errorEl = document.getElementById("startup-error");
    const logEl = document.getElementById("startup-log");
    const copyBtn = document.getElementById("startup-copy");
    const openLink = document.getElementById("startup-open-session");
    const intervalMs = 500;
    let timer = null;
    let done = false;
    let lastLog = null;
    let copied = "";

    function stop() {
      done = true;
      if (timer) {
        clearInterval(timer);
        timer = null;
      }
    }
    function setText(el, text) {
      if (el) el.textContent = text;
    }
    function updateLog(text, placeholder) {
      const s = String(text || "");
      if (s === lastLog) return;
      lastLog = s;
      copied = s;
      if (logEl) logEl.textContent = s || placeholder;
    }
    function render(state) {
      if (done) return;
      switch (state.state) {
        case "starting": {
          panel.classList.remove("failed", "running");
          setText(headingEl, "セッションを起動しています…");
          setText(statusEl, "起動ログを読み込んでいます…");
          if (errorEl) errorEl.hidden = true;
          if (openLink) openLink.hidden = true;
          updateLog(state.log, "（起動ログを待っています…）");
          break;
        }
        case "running": {
          panel.classList.remove("failed");
          panel.classList.add("running");
          setText(headingEl, "起動しました");
          setText(statusEl, "セッション画面へ移動します…");
          if (errorEl) errorEl.hidden = true;
          updateLog(state.log, "（起動ログはありません）");
          stop();
          const dest = state.session_url || ("/sessions/" + encodeURIComponent(id));
          location.replace(dest);
          break;
        }
        case "failed": {
          stop();
          panel.classList.remove("running");
          panel.classList.add("failed");
          setText(headingEl, "起動に失敗しました");
          setText(statusEl, "起動ログを確認してください。");
          if (errorEl) {
            errorEl.hidden = false;
            errorEl.textContent = state.error || "起動に失敗しました。";
          }
          if (openLink) openLink.hidden = true;
          updateLog(state.log, "（起動ログはありません）");
          break;
        }
        case "unavailable":
        default: {
          stop();
          setText(headingEl, "起動ログはありません");
          setText(statusEl, "このセッションの起動ログは保存されていません。");
          if (errorEl) errorEl.hidden = true;
          updateLog("", "（起動ログはありません）");
          if (openLink) {
            openLink.hidden = !state.session_exists;
            if (state.session_exists) {
              openLink.href = state.session_url || ("/sessions/" + encodeURIComponent(id));
            }
          }
          break;
        }
      }
    }
    async function poll() {
      if (done) return;
      try {
        const res = await fetch("/api/startup/" + encodeURIComponent(id), {
          credentials: "same-origin",
        });
        if (!res.ok) {
          const detail = await errorBody(res);
          setText(statusEl, "起動ログを取得できませんでした (" + res.status + ")" +
            (detail ? ": " + detail : ""));
          return;
        }
        const state = await res.json();
        render(state);
      } catch (e) {
        setText(statusEl, "起動ログを取得できませんでした (通信エラー)。再試行しています…");
      }
    }
    if (copyBtn) {
      copyBtn.addEventListener("click", async () => {
        try {
          if (navigator.clipboard && navigator.clipboard.writeText) {
            await navigator.clipboard.writeText(copied);
          } else if (logEl) {
            const range = document.createRange();
            range.selectNodeContents(logEl);
            const sel = window.getSelection();
            sel.removeAllRanges();
            sel.addRange(range);
            document.execCommand("copy");
          }
          copyBtn.textContent = "コピーしました";
          setTimeout(() => { copyBtn.textContent = "ログをコピー"; }, 1500);
        } catch (e) {
          copyBtn.textContent = "コピーできません";
        }
      });
    }
    poll();
    timer = setInterval(poll, intervalMs);
  }

  // --- 端末 ---
  // 端末はセッション操作画面のコンポーネント。xterm.js が同梱されていない場合は
  // 端末ビューだけを諦める (承認パネルは動かす)。古い端末画面 (index.html) では
  // ページ読み込み時に開始し、操作画面では詳細の取得に成功してから開始する。
  function startTerminalComponent() {
    const target = document.getElementById("terminal");
    if (!target || terminalStarted) return;
    terminalStarted = true;
    if (typeof Terminal === "undefined" || typeof FitAddon === "undefined") {
      target.innerHTML =
        '<p class="notice">端末表示ライブラリ (xterm.js) が同梱されていません。' +
        "internal/hub/assets に xterm.js / addon-fit.js / xterm.css を配置してください " +
        "(Makefile の hub-assets を参照)。承認パネルは利用できます。</p>";
      setConn(false, "端末なし");
      return;
    }
    initTerminal();
  }

  // ブラウザからの入力を端末へ送る。1 メッセージが WebSocket の読み込み上限
  // (1 MiB) を超えないよう、base64 化する前のバイト列を分割する。分割しても
  // ペイン側では連続したバイト列として届く (貼り付けのマーカーもそのまま通る)。
  const INPUT_CHUNK = 128 * 1024;

  function sendInput(str) {
    if (!termWS || termWS.readyState !== WebSocket.OPEN) return;
    const bytes = enc.encode(str);
    for (let off = 0; off < bytes.length; off += INPUT_CHUNK) {
      const chunk = bytes.subarray(off, off + INPUT_CHUNK);
      let bin = "";
      for (const b of chunk) bin += String.fromCharCode(b);
      termWS.send(JSON.stringify({ type: "input", data: btoa(bin) }));
    }
  }

  function initTerminal() {
    term = new Terminal({
      convertEol: false,
      cursorBlink: true,
      scrollback: 5000,
      fontFamily: 'Menlo, Consolas, "DejaVu Sans Mono", monospace',
      fontSize: 13,
      theme: TERM_THEMES[resolvedTheme()] || TERM_THEMES.dark,
    });
    const fit = new FitAddon.FitAddon();
    term.loadAddon(fit);
    term.open(document.getElementById("terminal"));

    const noticeEl = document.getElementById("terminal-notice");
    const retryBtn = document.getElementById("terminal-retry");
    let reconnectTimer = null;

    function showTerminalNotice(text) {
      if (noticeEl) {
        noticeEl.textContent = text || "";
        noticeEl.hidden = !text;
      }
      if (retryBtn) retryBtn.hidden = !text;
    }

    function termFit() {
      try { fit.fit(); } catch (e) { /* 表示前は失敗しうる */ }
      if (termWS && termWS.readyState === WebSocket.OPEN) {
        termWS.send(JSON.stringify({ type: "resize", cols: term.cols, rows: term.rows }));
      }
    }

    function connectTerminal() {
      if (reconnectTimer) {
        clearTimeout(reconnectTimer);
        reconnectTimer = null;
      }
      const proto = location.protocol === "https:" ? "wss:" : "ws:";
      const ws = new WebSocket(proto + "//" + location.host + "/api/terminal" + SESSION_QUERY);
      ws.binaryType = "arraybuffer";
      termWS = ws;
      ws.onopen = () => {
        showTerminalNotice("");
        setConn(true, "接続済み");
        termFit();
        sendTermTheme();
      };
      ws.onmessage = (ev) => {
        if (typeof ev.data === "string") term.write(ev.data);
        else term.write(new Uint8Array(ev.data));
      };
      ws.onclose = (ev) => {
        termWS = null;
        if (ev && ev.code === 4001) {
          setConn(false, "使用中");
          showTerminalNotice(ev.reason || "このセッションの端末は別のブラウザで使用中です。");
          return;
        }
        setConn(false, "切断 (再接続中…)");
        showTerminalNotice("");
        reconnectTimer = setTimeout(connectTerminal, 1500);
      };
      ws.onerror = () => ws.close();
    }

    if (retryBtn) {
      retryBtn.addEventListener("click", () => {
        showTerminalNotice("");
        connectTerminal();
      });
    }

    term.onData(sendInput);

    window.addEventListener("resize", termFit);
    window.addEventListener("orientationchange", () => setTimeout(termFit, 200));
    // 読み込み直後はレイアウト (CSS) やフォントの確定前に fit してしまい、端末の
    // 大きさが 0 に近いままで表示されないことがある (リロードで直るのは資産が
    // キャッシュされて確定が早いため)。確定した時点と要素の大きさの変化で fit し直す。
    if (window.ResizeObserver) {
      const ro = new ResizeObserver(() => termFit());
      ro.observe(document.getElementById("terminal"));
    }
    window.addEventListener("load", termFit);
    if (document.fonts && document.fonts.ready) document.fonts.ready.then(termFit);
    connectTerminal();
    setTimeout(termFit, 100);
  }

  // --- 承認パネル ---
  const listEl = document.getElementById("approval-list");
  const logEl = document.getElementById("log-list");
  const histEl = document.getElementById("history-list");
  const cards = new Map(); // key -> 承認待ちカードの要素
  const infos = new Map(); // key -> 申請メッセージ (決着時に履歴を作る)

  const MAX_LOGS = 1000;
  const MAX_HISTORY = 200;

  let activeTab = "pending";
  let unreadLogs = 0;

  function el(tag, cls, text) {
    const e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text != null) e.textContent = text;
    return e;
  }

  // --- タブ ---
  const tabButtons = Array.from(document.querySelectorAll("#tabs .tab"));

  function showTab(name) {
    activeTab = name;
    tabButtons.forEach((b) => {
      const on = b.dataset.tab === name;
      b.classList.toggle("active", on);
      b.setAttribute("aria-selected", on ? "true" : "false");
    });
    listEl.hidden = name !== "pending";
    logEl.hidden = name !== "logs";
    histEl.hidden = name !== "history";
    if (name === "logs") {
      unreadLogs = 0;
      logEl.scrollTop = logEl.scrollHeight;
    }
    updateBadges();
  }

  function updateBadges() {
    const set = (id, n) => {
      const e = document.getElementById(id);
      if (e) e.textContent = n > 0 ? String(n) : "";
    };
    set("badge-pending", cards.size);
    set("badge-logs", unreadLogs);
    set("badge-history", histEl.childElementCount);
  }

  tabButtons.forEach((b) => b.addEventListener("click", () => showTab(b.dataset.tab)));

  // --- ログ ---
  // 制御文字 (端末の表示を乱す) を落とす。改行とタブは残す。
  function sanitizeLog(s) {
    return String(s).replace(/[\u0000-\u0008\u000B\u000C\u000E-\u001F\u007F]/g, "");
  }

  function appendLog(text) {
    logEl.appendChild(el("div", "logline", sanitizeLog(text)));
    while (logEl.childElementCount > MAX_LOGS) logEl.removeChild(logEl.firstChild);
    if (activeTab === "logs") {
      logEl.scrollTop = logEl.scrollHeight;
    } else {
      unreadLogs++;
      updateBadges();
    }
  }

  // --- 承認待ちカード ---
  function clearEmpty() {
    const p = listEl.querySelector("p.reason");
    if (p) p.remove();
  }

  function showEmpty() {
    if (cards.size === 0 && !listEl.querySelector("p.reason")) {
      const p = el("p", "reason", "承認待ちはありません。");
      listEl.appendChild(p);
    }
  }

  function makeCard(key, msg, title) {
    clearEmpty();
    // 合流で内容が増えた申請は同じ key で再送される。古いカードを差し替える。
    const old = cards.get(key);
    if (old) old.remove();
    const card = el("div", "card");
    card.appendChild(el("h3", null, title));
    listEl.prepend(card);
    cards.set(key, card);
    infos.set(key, msg);
    // 新しい申請は承認待ちタブへ切り替える (TUI と同じ挙動)。
    if (activeTab !== "pending") showTab("pending");
    updateBadges();
    return card;
  }

  function button(card, label, cls, onclick) {
    const b = el("button", cls, label);
    b.addEventListener("click", onclick);
    card.querySelector(".row").appendChild(b);
    return b;
  }

  function decide(type, id, status, kind, question, revision) {
    const body = { type: type, id: id, status: status };
    if (kind) body.kind = kind;
    if (question) body.question = question;
    if (revision) body.batch_revision = revision;
    consoleWS.send(JSON.stringify(body));
  }

  // --- 履歴 ---
  function targetOf(m) {
    switch (m.type) {
      case "request":
        return (m.domains || []).join(", ");
      case "relaxrequest": {
        const d = [m.relax_host || ""];
        if (m.relax_methods && m.relax_methods.length) d.push("(" + m.relax_methods.join(",") + ")");
        return d.join(" ");
      }
      case "prrequest":
        return (m.branch || "") + " → " + (m.base || "") + ": " + (m.title || "");
      case "dockerrequest":
        return (m.docker_registry || "") + "/" + (m.docker_repository || "") + ":" + (m.docker_reference || "");
      case "batchrequest":
        if (m.batch_metadata) return "[" + (m.batch_ecosystem || "") + "] メタデータ参照";
        return "[" + (m.batch_ecosystem || "") + "] " + ((m.batch_items || []).length) + " 個のパッケージ";
      case "clip":
        return "クリップボード (" + (m.size || 0) + " バイト)";
    }
    return "";
  }

  function resultOf(m, s) {
    const kind = { once: "今回のみ", session: "このセッション", always: "以後確認しない" }[s.kind];
    if (s.status === "approved") {
      switch (m.type) {
        case "prrequest": return "承認して push した";
        case "dockerrequest": return "承認して取得した";
        case "batchrequest":
          if (m.batch_metadata) return "メタデータ参照を許可した";
          return s.kind === "session" ? "この run 中まとめて承認" : "承認して取得した";
        case "clip": return s.text || "コピーを許可した";
        default: return "許可" + (kind ? " (" + kind + ")" : "");
      }
    }
    if (s.status === "timeout") {
      switch (m.type) {
        case "prrequest": return "時間切れ (push しなかった)";
        case "dockerrequest":
        case "batchrequest": return "時間切れ (取得しなかった)";
        default: return "時間切れ (拒否扱い)";
      }
    }
    if (s.status === "question") return "質問を返した";
    switch (m.type) {
      case "prrequest": return "拒否 (push しなかった)";
      case "dockerrequest":
      case "batchrequest": return "拒否 (取得しなかった)";
      default: return "拒否";
    }
  }

  function addHistory(m, s) {
    if (!m) return;
    const row = el("div", "histrow");
    row.appendChild(el("span", "histtime", new Date().toLocaleTimeString("ja-JP", { hour12: false })));
    row.appendChild(el("span", "histtarget", targetOf(m)));
    row.appendChild(el("span", "histresult", resultOf(m, s)));
    histEl.prepend(row);
    while (histEl.childElementCount > MAX_HISTORY) histEl.removeChild(histEl.lastChild);
    updateBadges();
  }

  function settle(key, s) {
    const card = cards.get(key);
    if (!card) return;
    const info = infos.get(key);
    cards.delete(key);
    infos.delete(key);
    card.remove();
    addHistory(info, s);
    showEmpty();
    updateBadges();
  }

  function domainList(domains) {
    if (!domains || !domains.length) return el("div");
    const d = el("div", "reason");
    domains.forEach((x) => {
      const c = el("code", null, x);
      d.appendChild(c);
      d.appendChild(document.createTextNode(" "));
    });
    return d;
  }

  function renderApproval(m) {
    switch (m.type) {
      case "request": {
        const key = "req:" + m.id;
        const card = makeCard(key, m, "接続先の申請");
        card.appendChild(domainList(m.domains));
        if (m.reason) card.appendChild(el("div", "reason", "理由: " + m.reason));
        card.appendChild(el("div", "row"));
        button(card, "今回だけ", "primary", () => decide("decide", m.id, "approved", "once"));
        button(card, "このセッション中", null, () => decide("decide", m.id, "approved", "session"));
        button(card, "今後ずっと", null, () => decide("decide", m.id, "approved", "always"));
        button(card, "拒否", "danger", () => decide("decide", m.id, "denied"));
        button(card, "質問", null, () => {
          const q = prompt("エージェントへの質問・指示");
          if (q) decide("decide", m.id, "question", null, q);
        });
        break;
      }
      case "relaxrequest": {
        const key = "relax:" + m.id;
        const card = makeCard(key, m, "ヘッダ・メソッドの緩和: " + (m.relax_host || ""));
        if (m.reason) card.appendChild(el("div", "reason", "理由: " + m.reason));
        const detail = [];
        if (m.relax_headers && m.relax_headers.length) detail.push("ヘッダ: " + m.relax_headers.join(", "));
        if (m.relax_methods && m.relax_methods.length) detail.push("メソッド: " + m.relax_methods.join(", "));
        if (m.allow_body) detail.push("リクエストボディの送信を許可");
        if (detail.length) card.appendChild(el("div", "reason", detail.join("\n")));
        card.appendChild(el("div", "row"));
        button(card, "許可", "primary", () => decide("relaxdecide", m.id, "approved"));
        button(card, "拒否", "danger", () => decide("relaxdecide", m.id, "denied"));
        break;
      }
      case "prrequest": {
        const key = "pr:" + m.id;
        const card = makeCard(key, m, "PR の作成: " + m.branch + " → " + m.base);
        card.appendChild(el("div", "reason", m.title || ""));
        if (m.body) card.appendChild(el("div", "reason", m.body));
        card.appendChild(el("div", "row"));
        button(card, "作成", "primary", () => decide("prdecide", m.id, "approved"));
        button(card, "中止", "danger", () => decide("prdecide", m.id, "denied"));
        break;
      }
      case "dockerrequest": {
        const key = "docker:" + m.id;
        const card = makeCard(key, m, "Docker イメージの取得");
        card.appendChild(el("div", "reason", m.docker_registry + "/" + m.docker_repository + ":" + m.docker_reference));
        card.appendChild(el("div", "row"));
        button(card, "取得", "primary", () => decide("dockerdecide", m.id, "approved"));
        button(card, "拒否", "danger", () => decide("dockerdecide", m.id, "denied"));
        break;
      }
      case "batchrequest": {
        const key = "batch:" + m.id;
        const n = (m.batch_items || []).length;
        if (m.batch_metadata) {
          const card = makeCard(key, m, "メタデータ参照の許可 (" + (m.batch_ecosystem || "") + ")");
          card.appendChild(el("div", "reason",
            "依存関係の解決のため、上流レジストリへパッケージ情報を問い合わせます。取得した名前はログに残ります。"));
          card.appendChild(el("div", "row"));
          button(card, "この run 中許可", "primary", () => decide("batchdecide", m.id, "approved", "session", null, m.batch_revision));
          button(card, "拒否", "danger", () => decide("batchdecide", m.id, "denied", null, null, m.batch_revision));
          break;
        }
        const card = makeCard(key, m, "パッケージの一括取得 (" + (m.batch_ecosystem || "") + ", " + n + " 件)");
        if (n) {
          const names = m.batch_items.map((i) => i.name + (i.version ? "@" + i.version : "")).join(", ");
          card.appendChild(el("div", "reason", names));
        }
        card.appendChild(el("div", "row"));
        button(card, "取得", "primary", () => decide("batchdecide", m.id, "approved", "once", null, m.batch_revision));
        button(card, "この run 中まとめて許可", null, () => decide("batchdecide", m.id, "approved", "session", null, m.batch_revision));
        button(card, "拒否", "danger", () => decide("batchdecide", m.id, "denied", null, null, m.batch_revision));
        break;
      }
      case "clip": {
        const key = "clip:" + m.id;
        const card = makeCard(key, m, "クリップボードへの書き込み (" + (m.size || 0) + " バイト)");
        if (m.text) card.appendChild(el("div", "reason", m.text));
        card.appendChild(el("div", "row"));
        button(card, "コピー", "primary", () => decide("clipdecide", m.id, "approved"));
        button(card, "拒否", "danger", () => decide("clipdecide", m.id, "denied"));
        break;
      }
      // 決着
      case "settled": settle("req:" + m.id, m); break;
      case "relaxsettled": settle("relax:" + m.id, m); break;
      case "prsettled": settle("pr:" + m.id, m); break;
      case "dockersettled": settle("docker:" + m.id, m); break;
      case "batchsettled": settle("batch:" + m.id, m); break;
      case "clipsettled": settle("clip:" + m.id, m); break;
      // ログ
      case "log":
        appendLog(m.text);
        break;
    }
  }

  function connectConsole() {
    const proto = location.protocol === "https:" ? "wss:" : "ws:";
    const ws = new WebSocket(proto + "//" + location.host + "/api/console" + SESSION_QUERY);
    consoleWS = ws;
    ws.onmessage = (ev) => {
      try { renderApproval(JSON.parse(ev.data)); } catch (e) { /* 壊れたメッセージは無視 */ }
    };
    ws.onclose = () => {
      consoleWS = null;
      setTimeout(connectConsole, 1500);
    };
    ws.onerror = () => ws.close();
  }

  // remote agent の SSH コマンド履歴。run が書き出すスナップショットを hub が
  // API で返し、ここでは時刻とコマンドを HTML として流す (値は textContent で
  // 入れる)。新しい順ではなく実行順に積み、末尾へ追随する。
  // コマンド全文のモーダル。長いコマンドはカード側で折り返して高さを抑え、
  // 省略したときはその旨を明示する。全文はモーダルで、行番号は論理行ごとに
  // 付け、折り返しても番号がずれない形にする (行を flex の行にして番号の
  // セルを分ける)。
  let historyDialogText = "";
  function openHistoryDialog(entry) {
    const dialog = document.getElementById("history-dialog");
    if (!dialog) return;
    historyDialogText = entry.command || "";
    const timeEl = document.getElementById("history-dialog-time");
    if (timeEl) timeEl.textContent = entry.at ? new Date(entry.at).toLocaleString() : "";
    const linesEl = document.getElementById("history-dialog-lines");
    if (linesEl) {
      linesEl.replaceChildren();
      historyDialogText.split("\n").forEach((line, i) => {
        const row = document.createElement("div");
        row.className = "cmd-line";
        const no = document.createElement("span");
        no.className = "cmd-lineno";
        no.textContent = String(i + 1);
        const code = document.createElement("code");
        code.textContent = line;
        row.append(no, code);
        linesEl.appendChild(row);
      });
    }
    if (!dialog.open) dialog.showModal();
  }
  function wireHistoryDialogOnce() {
    const closeBtn = document.getElementById("history-dialog-close");
    if (closeBtn) {
      closeBtn.addEventListener("click", () => {
        const dialog = document.getElementById("history-dialog");
        if (dialog) dialog.close();
      });
    }
    const copyBtn = document.getElementById("history-dialog-copy");
    if (copyBtn) {
      copyBtn.addEventListener("click", async () => {
        try {
          await navigator.clipboard.writeText(historyDialogText);
          copyBtn.textContent = "コピーしました";
        } catch (e) {
          copyBtn.textContent = "コピーできません";
        }
        setTimeout(() => { copyBtn.textContent = "コピー"; }, 1500);
      });
    }
  }

  let remoteHistoryStarted = false;
  function startRemoteHistoryOnce(id) {
    const list = document.getElementById("remote-history");
    if (!list || remoteHistoryStarted) return;
    remoteHistoryStarted = true;
    wireHistoryDialogOnce();
    const status = document.getElementById("remote-history-status");
    let lastJSON = "";
    async function load() {
      try {
        const res = await fetch("/api/sessions/" + encodeURIComponent(id) + "/history", {
          credentials: "same-origin",
        });
        if (!res.ok) {
          if (status) status.textContent = "履歴を取得できませんでした (" + res.status + ")。再試行しています…";
          return;
        }
        const data = await res.json();
        const entries = Array.isArray(data.entries) ? data.entries : [];
        const key = JSON.stringify(entries);
        if (key === lastJSON) return;
        lastJSON = key;
        list.replaceChildren();
        for (const e of entries) {
          const li = document.createElement("li");
          const btn = document.createElement("button");
          btn.type = "button";
          btn.className = "history-card";
          btn.setAttribute("aria-haspopup", "dialog");
          const time = document.createElement("time");
          time.textContent = e.at ? new Date(e.at).toLocaleTimeString() : "";
          const code = document.createElement("code");
          const full = e.command || "";
          code.textContent = full;
          btn.append(time, code);
          if (full.split("\n").length > 3 || full.length > 240) {
            const more = document.createElement("span");
            more.className = "history-more";
            more.textContent = "一部を省略しています（クリックで全文）";
            btn.appendChild(more);
          }
          btn.addEventListener("click", () => openHistoryDialog(e));
          li.appendChild(btn);
          list.appendChild(li);
        }
        if (status) {
          status.textContent = entries.length ? "" : "まだコマンドは実行されていません。";
        }
        list.scrollTop = list.scrollHeight;
      } catch (err) {
        if (status) status.textContent = "履歴を取得できませんでした (通信エラー)。再試行しています…";
      }
    }
    load();
    setInterval(load, 3000);
  }

  function startApprovalsOnce() {
    if (approvalsStarted) return;
    if (!document.getElementById("approval-list")) return;
    approvalsStarted = true;
    connectConsole();
  }

  // リモートリポジトリからの起動。一覧のボタンからダイアログを開き、
  // POST /api/launch が返した起動ログ画面へ遷移する。
  function initLaunch() {
    const openBtn = document.getElementById("launch-open");
    const dialog = document.getElementById("launch-dialog");
    if (!openBtn || !dialog) return;
    const urlsEl = document.getElementById("launch-urls");
    const agentEl = document.getElementById("launch-agent");
    const statusEl = document.getElementById("launch-status");
    const submitBtn = document.getElementById("launch-submit");
    const cancelBtn = document.getElementById("launch-cancel");
    const presetsEl = document.getElementById("launch-presets");
    const allowedEl = document.getElementById("launch-allowed");
    let busy = false;
    let optionsLoaded = false;
    let toolsAvailable = false;
    async function loadLaunchOptions() {
      if (optionsLoaded) return;
      optionsLoaded = true;
      try {
        const res = await fetch("/api/launch/options", { credentials: "same-origin" });
        if (!res.ok) return;
        const data = await res.json();
        const defaults = Array.isArray(data.default_urls) ? data.default_urls : [];
        if (presetsEl && defaults.length > 0) {
          presetsEl.hidden = false;
          defaults.forEach((u) => {
            const label = document.createElement("label");
            const box = document.createElement("input");
            box.type = "checkbox";
            box.className = "launch-preset";
            box.value = u;
            const span = document.createElement("span");
            span.textContent = u;
            label.append(box, span);
            presetsEl.appendChild(label);
          });
        }
        const hosts = Array.isArray(data.allowed_hosts) ? data.allowed_hosts : [];
        if (allowedEl) {
          allowedEl.textContent = hosts.length > 0
            ? "許可ホスト: " + hosts.join(", ")
            : "許可ホストが未設定です。設定 remote_repos.allowed_hosts が必要です。";
        }
        const toolList = Array.isArray(data.tools) ? data.tools : [];
        const toolsField = document.getElementById("launch-tools-field");
        const toolsBox = document.getElementById("launch-tools");
        if (toolsField && toolsBox && toolList.length > 0) {
          toolsAvailable = true;
          toolsField.hidden = false;
          toolList.forEach((t) => {
            const label = document.createElement("label");
            const box = document.createElement("input");
            box.type = "checkbox";
            box.className = "launch-tool";
            box.value = t.name;
            box.checked = !!t.enabled;
            const span = document.createElement("span");
            span.textContent = t.name;
            label.append(box, span);
            toolsBox.appendChild(label);
          });
        }
        const recipeList = Array.isArray(data.recipes) ? data.recipes : [];
        const imageEl = document.getElementById("launch-image");
        if (imageEl && recipeList.length > 0) {
          imageEl.textContent = "";
          recipeList.forEach((r) => {
            const opt = document.createElement("option");
            opt.value = r.name;
            opt.textContent = r.label || r.name;
            if (!r.built && r.name !== data.default_recipe) opt.disabled = true;
            imageEl.appendChild(opt);
          });
          if (data.default_recipe) imageEl.value = data.default_recipe;
        }
      } catch (e) {
        // 材料が取れなくても自由入力で起動は続けられる。
      }
    }
    openBtn.addEventListener("click", () => {
      if (!dialog.open) dialog.showModal();
      loadLaunchOptions();
    });
    if (cancelBtn) {
      cancelBtn.addEventListener("click", () => {
        if (!busy) dialog.close();
      });
    }
    if (submitBtn) {
      submitBtn.addEventListener("click", async () => {
        if (busy) return;
        const presetUrls = Array.from(document.querySelectorAll(".launch-preset:checked"))
          .map((b) => b.value);
        const typedUrls = (urlsEl ? urlsEl.value : "")
          .split("\n")
          .map((u) => u.trim())
          .filter((u) => u !== "");
        const urls = Array.from(new Set(presetUrls.concat(typedUrls)));
        if (urls.length === 0) {
          if (statusEl) statusEl.textContent = "リポジトリ URL を入力してください。";
          return;
        }
        busy = true;
        submitBtn.disabled = true;
        if (statusEl) {
          statusEl.classList.remove("ng");
          statusEl.textContent = "起動しています…";
        }
        try {
          const num = (id) => {
            const el = document.getElementById(id);
            const v = el ? parseInt(el.value, 10) : NaN;
            return Number.isFinite(v) && v > 0 ? v : 0;
          };
          const checked = (id) => {
            const el = document.getElementById(id);
            return !!(el && el.checked);
          };
          let tools = "";
          if (toolsAvailable) {
            const checkedTools = Array.from(document.querySelectorAll(".launch-tool:checked"))
              .map((b) => b.value);
            tools = checkedTools.length > 0 ? checkedTools.join(",") : "none";
          }
          const imageEl = document.getElementById("launch-image");
          const res = await fetch("/api/launch", {
            method: "POST",
            credentials: "same-origin",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({
              urls: urls,
              agent: agentEl ? agentEl.value : "",
              remote: checked("launch-remote"),
              image: imageEl ? imageEl.value : "",
              cpus: num("launch-cpus"),
              mem_mib: num("launch-mem"),
              tools: tools,
              nested_virt: checked("launch-nested"),
              pr_approval_off: !checked("launch-pr-approval"),
            }),
          });
          if (!res.ok) {
            const detail = await errorBody(res);
            throw new Error(detail || ("起動できませんでした (" + res.status + ")"));
          }
          const data = await res.json();
          if (data.startup_url) {
            location.assign(data.startup_url);
            return;
          }
          throw new Error("起動応答に起動ログ画面の URL がありません。");
        } catch (e) {
          busy = false;
          submitBtn.disabled = false;
          if (statusEl) {
            statusEl.classList.add("ng");
            statusEl.textContent = e && e.message ? e.message : "起動できませんでした。";
          }
        }
      });
    }
  }

  initLaunch();
  initListTerminate();
  initSessionDetail();
  initTerminalDetails();
  initStartup();
  // 古い端末画面 (index.html) はページ読み込み時に端末と承認パネルを開始する。
  // 操作画面 (session_detail.html) は詳細の取得に成功してから開始する。
  if (!document.getElementById("session-detail")) {
    startTerminalComponent();
    startApprovalsOnce();
  }
})();
