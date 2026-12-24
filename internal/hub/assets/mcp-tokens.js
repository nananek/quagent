// quagent hub の設定画面: MCP トークンの発行・一覧・失効。
// トークンの平文は発行直後だけ画面に表示し、ブラウザの保存領域には残さない。
// CSP でインライン script を使えないため外部ファイルにしている。
"use strict";

(function () {
  const ui = window.quagentUI;
  const { el, errorBody } = ui;
  function initMCPTokens() {
    const panel = document.getElementById("mcp-token-panel");
    if (!panel) return;
    const issueBtn = document.getElementById("mcp-token-issue");
    const nameInput = document.getElementById("mcp-token-name");
    const statusEl = document.getElementById("mcp-token-status");
    const loadingEl = document.getElementById("mcp-token-loading");
    const errorEl = document.getElementById("mcp-token-error");
    const emptyEl = document.getElementById("mcp-token-empty");
    const listWrap = document.getElementById("mcp-token-list-wrap");
    const listEl = document.getElementById("mcp-token-list");
    const issuedWrap = document.getElementById("mcp-token-issued");
    const tokenValue = document.getElementById("mcp-token-value");
    const copyBtn = document.getElementById("mcp-token-copy");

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

    // 一度だけ表示する平文を画面から消す。発行し直すときと失効したときに呼ぶ。
    function clearIssued() {
      if (tokenValue) tokenValue.value = "";
      if (issuedWrap) issuedWrap.hidden = true;
    }

    if (copyBtn) {
      ui.wireCopyButton(copyBtn, {
        getText: () => (tokenValue && tokenValue.value ? tokenValue.value : null),
        fallbackSelect: () => tokenValue.select(),
        selectOnFailure: true,
        feedback: {
          target: "status",
          successText: "トークンをコピーしました。",
          failureText: "コピーできませんでした。表示されたトークンを手動で選択してコピーしてください。",
          showStatus: setStatus,
        },
      });
    }

    async function confirmRevokeToken(item) {
      const result = await ui.confirm({
        title: "MCP トークンを失効しますか？",
        message: "MCP トークン「" + (item.name || "MCP トークン") + "」を失効します。",
        note: "失効すると、このトークンを使う MCP クライアントは接続できなくなります。",
        confirmLabel: "失効する",
        danger: true,
        pendingMessage: "失効しています…",
        onStart: () => {
          clearIssued();
          setStatus("MCP トークンを失効しています…", true);
        },
        onError: (msg) => setStatus(msg, false),
        async action() {
          let res;
          try {
            res = await ui.postJSON("/api/mcp-tokens/revoke", { id: item.id });
          } catch (e) {
            throw new Error("MCP トークンを失効できませんでした (通信エラー)。");
          }
          if (!res.ok) {
            const detail = await errorBody(res);
            throw new Error(
              "MCP トークンを失効できませんでした (" + res.status + ")" +
              (detail ? ": " + detail : "")
            );
          }
        },
      });
      if (result.status !== "confirmed") return;
      setStatus("MCP トークン「" + item.name + "」を失効しました。", true);
      await loadTokens();
    }

    function renderRow(item) {
      const li = el("li", "mcp-token-row");
      const head = el("div", "mcp-token-head");
      head.appendChild(el("span", "mcp-token-name", item.name || "MCP トークン"));
      li.appendChild(head);
      const meta = el("div", "mcp-token-meta");
      meta.appendChild(el("span", null, "識別子: " + (item.prefix || "—")));
      meta.appendChild(el("span", null, "発行: " + ui.formatDateTime(item.created_at)));
      meta.appendChild(el("span", null, "最終使用: " + (item.last_used_at ? ui.formatDateTime(item.last_used_at) : "まだ使われていません")));
      li.appendChild(meta);
      const actions = el("div", "mcp-token-actions");
      const revokeBtn = el("button", "danger", "失効…");
      revokeBtn.type = "button";
      revokeBtn.addEventListener("click", () => confirmRevokeToken(item));
      actions.appendChild(revokeBtn);
      li.appendChild(actions);
      return li;
    }

    function applyTokenList(items) {
      const has = items.length > 0;
      if (emptyEl) emptyEl.hidden = has;
      if (listWrap) listWrap.hidden = !has;
      if (listEl) {
        listEl.textContent = "";
        items.forEach((item) => listEl.appendChild(renderRow(item)));
      }
    }

    async function loadTokens() {
      setLoading(true);
      setLoadError("");
      try {
        const res = await fetch("/api/mcp-tokens", { credentials: "same-origin" });
        if (!res.ok) {
          const detail = await errorBody(res);
          setLoadError("MCP トークンの一覧を取得できませんでした (" + res.status + ")" + (detail ? ": " + detail : ""));
          return;
        }
        const data = await res.json();
        applyTokenList(Array.isArray(data.tokens) ? data.tokens : []);
      } catch (e) {
        setLoadError("MCP トークンの一覧を取得できませんでした (通信エラー)。");
      } finally {
        setLoading(false);
      }
    }

    if (issueBtn) {
      issueBtn.addEventListener("click", async () => {
        const name = nameInput ? String(nameInput.value).trim() : "";
        if (!name) {
          setStatus("トークンの名前を入力してください。", false);
          if (nameInput) nameInput.focus();
          return;
        }
        clearIssued();
        issueBtn.disabled = true;
        setStatus("MCP トークンを発行しています…", true);
        try {
          const res = await ui.postJSON("/api/mcp-tokens", { name: name });
          if (!res.ok) {
            const detail = await errorBody(res);
            setStatus("MCP トークンを発行できませんでした (" + res.status + ")" + (detail ? ": " + detail : ""), false);
            return;
          }
          const data = await res.json();
          if (!data || typeof data.token !== "string" || !data.token) {
            setStatus("MCP トークンを発行できませんでした (応答が不正)。", false);
            return;
          }
          if (tokenValue) tokenValue.value = data.token;
          if (issuedWrap) issuedWrap.hidden = false;
          if (nameInput) nameInput.value = "";
          setStatus("MCP トークン「" + (data.name || name) + "」を発行しました。表示されたトークンを保存してください。", true);
          await loadTokens();
        } catch (e) {
          setStatus("MCP トークンを発行できませんでした (通信エラー)。", false);
        } finally {
          issueBtn.disabled = false;
        }
      });
    }

    loadTokens();
  }

  initMCPTokens();
})();
