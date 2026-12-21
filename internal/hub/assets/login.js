// quagent hub のログイン画面。パスワードログインとパスキー (WebAuthn) ログインを扱う。
// CSP でインライン script を使えないため外部ファイルにしている。
"use strict";

(function () {
  const statusEl = document.getElementById("login-status");
  function setStatus(text, ok) {
    if (!statusEl) return;
    statusEl.textContent = text;
    statusEl.classList.toggle("ng", !ok);
  }

  // --- テーマ (index.html の app.js と同じ流儀) ---
  const theme = window.quagentTheme || null;
  const themeBtn = document.getElementById("theme-toggle");
  const THEME_UI = {
    auto: { label: "◐", title: "テーマ: システムに合わせる" },
    light: { label: "☀", title: "テーマ: ライト" },
    dark: { label: "☾", title: "テーマ: ダーク" },
  };
  function renderThemeButton() {
    if (!themeBtn || !theme) return;
    const ui = THEME_UI[theme.read()] || THEME_UI.auto;
    themeBtn.textContent = ui.label;
    themeBtn.title = ui.title;
    themeBtn.setAttribute("aria-label", ui.title + " (クリックで切り替え)");
  }
  if (theme && themeBtn) {
    renderThemeButton();
    themeBtn.addEventListener("click", () => {
      const next = theme.MODES[(theme.MODES.indexOf(theme.read()) + 1) % theme.MODES.length];
      try { localStorage.setItem(theme.KEY, next); } catch (e) { /* 保存できない環境では無視 */ }
      theme.apply(next);
      renderThemeButton();
    });
  }

  // --- パスワードログイン ---
  const form = document.getElementById("password-login");
  if (form) {
    form.addEventListener("submit", async (ev) => {
      ev.preventDefault();
      const username = form.elements.username.value;
      const password = form.elements.password.value;
      setStatus("ログイン中…", true);
      try {
        const res = await fetch("/api/password/login", {
          method: "POST",
          credentials: "same-origin",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ username: username, password: password }),
        });
        if (res.ok) {
          location.replace("/");
          return;
        }
        if (res.status === 429) {
          setStatus("試行が多すぎます。しばらくしてからどうぞ。", false);
        } else {
          setStatus("ユーザー名またはパスワードが違います。", false);
        }
      } catch (e) {
        setStatus("ログインできませんでした (通信エラー)。", false);
      }
    });
  }

  // --- パスキーログイン ---
  function fromB64url(s) {
    let b64 = String(s).replace(/-/g, "+").replace(/_/g, "/");
    while (b64.length % 4) b64 += "=";
    const bin = atob(b64);
    const out = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
    return out.buffer;
  }

  function toB64url(buf) {
    const bytes = new Uint8Array(buf);
    let bin = "";
    for (let i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i]);
    return btoa(bin).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
  }

  function decodeRequestOptions(opts) {
    const out = Object.assign({}, opts);
    out.challenge = fromB64url(opts.challenge);
    if (opts.allowCredentials) {
      out.allowCredentials = opts.allowCredentials.map((c) =>
        Object.assign({}, c, { id: fromB64url(c.id) })
      );
    }
    return out;
  }

  function encodeAssertion(cred) {
    const r = cred.response;
    const response = {
      clientDataJSON: toB64url(r.clientDataJSON),
      authenticatorData: toB64url(r.authenticatorData),
      signature: toB64url(r.signature),
    };
    if (r.userHandle) response.userHandle = toB64url(r.userHandle);
    return {
      id: cred.id,
      rawId: toB64url(cred.rawId),
      type: cred.type,
      response: response,
    };
  }

  const passkeyBtn = document.getElementById("passkey-login");
  if (passkeyBtn) {
    if (!window.PublicKeyCredential || !navigator.credentials) {
      passkeyBtn.disabled = true;
      passkeyBtn.title = "このブラウザはパスキーに対応していません";
    } else {
      passkeyBtn.addEventListener("click", async () => {
        passkeyBtn.disabled = true;
        setStatus("パスキーを確認しています…", true);
        try {
          const begin = await fetch("/api/webauthn/login/begin", {
            method: "POST",
            credentials: "same-origin",
            headers: { "Content-Type": "application/json" },
          });
          if (begin.status === 409) {
            setStatus("パスキーがまだ登録されていません。パスワードでログインしてください。", false);
            return;
          }
          if (!begin.ok) {
            setStatus("パスキーログインを開始できませんでした。", false);
            return;
          }
          const optionsJSON = await begin.json();
          const publicKey = decodeRequestOptions(optionsJSON.publicKey || optionsJSON);
          const cred = await navigator.credentials.get({ publicKey: publicKey });
          if (!cred) {
            setStatus("パスキーの操作がキャンセルされました。", false);
            return;
          }
          const finish = await fetch("/api/webauthn/login/finish", {
            method: "POST",
            credentials: "same-origin",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify(encodeAssertion(cred)),
          });
          if (finish.ok) {
            location.replace("/");
            return;
          }
          setStatus("パスキーでログインできませんでした。", false);
        } catch (e) {
          if (e && e.name === "NotAllowedError") {
            setStatus("パスキーの操作がキャンセルまたはタイムアウトしました。", false);
          } else {
            setStatus("パスキーでログインできませんでした。", false);
          }
        } finally {
          passkeyBtn.disabled = false;
        }
      });
    }
  }
})();
