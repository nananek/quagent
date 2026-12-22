// quagent hub の設定画面: MCP トークンの発行・一覧・失効。
// トークンの平文は発行直後だけ画面に表示し、ブラウザの保存領域には残さない。
// CSP でインライン script を使えないため外部ファイルにしている。
"use strict";

(function () {
  function errorBody(res) {
    return res.text().then((text) => {
      const t = String(text || "").trim();
      return t.length > 300 ? t.slice(0, 300) + "…" : t;
    }).catch(() => "");
  }

  function formatTime(v) {
    if (!v) return "—";
    const d = new Date(v);
    if (isNaN(d.getTime())) return String(v);
    return d.toLocaleString("ja-JP", { hour12: false });
  }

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
    function el(tag, cls, text) {
      const n = document.createElement(tag);
      if (cls) n.className = cls;
      if (text !== undefined) n.textContent = text;
      return n;
    }

    // 一度だけ表示する平文を画面から消す。発行し直すときと失効したときに呼ぶ。
    function clearIssued() {
      if (tokenValue) tokenValue.value = "";
      if (issuedWrap) issuedWrap.hidden = true;
    }

    if (copyBtn) {
      copyBtn.addEventListener("click", async () => {
        if (!tokenValue || !tokenValue.value) return;
        try {
          if (navigator.clipboard && navigator.clipboard.writeText) {
            await navigator.clipboard.writeText(tokenValue.value);
          } else {
            tokenValue.select();
            document.execCommand("copy");
          }
          setStatus("トークンをコピーしました。", true);
        } catch (e) {
          tokenValue.select();
          setStatus("コピーできませんでした。表示されたトークンを手動で選択してコピーしてください。", false);
        }
      });
    }

    const revokeDialog = document.getElementById("mcp-token-revoke-dialog");
    const revokeMessage = document.getElementById("mcp-token-revoke-message");
    const revokeCancel = document.getElementById("mcp-token-revoke-cancel");
    const revokeConfirm = document.getElementById("mcp-token-revoke-confirm");
    let pendingRevoke = null;
    let revokeBusy = false;

    function closeRevokeDialog() {
      pendingRevoke = null;
      revokeBusy = false;
      if (revokeConfirm) revokeConfirm.disabled = false;
      if (revokeDialog && typeof revokeDialog.close === "function" && revokeDialog.open) {
        revokeDialog.close();
      }
    }

    async function revokeToken(item) {
      clearIssued();
      setStatus("MCP トークンを失効しています…", true);
      try {
        const res = await fetch("/api/mcp-tokens/revoke", {
          method: "POST",
          credentials: "same-origin",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ id: item.id }),
        });
        if (!res.ok) {
          const detail = await errorBody(res);
          setStatus("MCP トークンを失効できませんでした (" + res.status + ")" + (detail ? ": " + detail : ""), false);
          return;
        }
        setStatus("MCP トークン「" + item.name + "」を失効しました。", true);
        await loadTokens();
      } catch (e) {
        setStatus("MCP トークンを失効できませんでした (通信エラー)。", false);
      } finally {
        closeRevokeDialog();
      }
    }

    function openRevokeDialog(item) {
      if (!revokeDialog || typeof revokeDialog.showModal !== "function") {
        if (!window.confirm("MCP トークン「" + item.name + "」を失効しますか？\n失効すると、このトークンを使う MCP クライアントは接続できなくなります。")) return;
        revokeToken(item);
        return;
      }
      pendingRevoke = item;
      revokeBusy = false;
      if (revokeConfirm) revokeConfirm.disabled = false;
      if (revokeMessage) {
        revokeMessage.textContent = "MCP トークン「" + (item.name || "MCP トークン") + "」を失効します。";
      }
      revokeDialog.showModal();
    }

    if (revokeCancel) {
      revokeCancel.addEventListener("click", () => closeRevokeDialog());
    }
    if (revokeConfirm) {
      revokeConfirm.addEventListener("click", () => {
        if (revokeBusy || !pendingRevoke) return;
        revokeBusy = true;
        revokeConfirm.disabled = true;
        revokeToken(pendingRevoke);
      });
    }
    if (revokeDialog) {
      revokeDialog.addEventListener("cancel", (ev) => {
        ev.preventDefault();
        closeRevokeDialog();
      });
    }

    function renderRow(item) {
      const li = el("li", "mcp-token-row");
      const head = el("div", "mcp-token-head");
      head.appendChild(el("span", "mcp-token-name", item.name || "MCP トークン"));
      li.appendChild(head);
      const meta = el("div", "mcp-token-meta");
      meta.appendChild(el("span", null, "識別子: " + (item.prefix || "—")));
      meta.appendChild(el("span", null, "発行: " + formatTime(item.created_at)));
      meta.appendChild(el("span", null, "最終使用: " + (item.last_used_at ? formatTime(item.last_used_at) : "まだ使われていません")));
      li.appendChild(meta);
      const actions = el("div", "mcp-token-actions");
      const revokeBtn = el("button", "danger", "失効…");
      revokeBtn.type = "button";
      revokeBtn.addEventListener("click", () => openRevokeDialog(item));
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
          const res = await fetch("/api/mcp-tokens", {
            method: "POST",
            credentials: "same-origin",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ name: name }),
          });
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
