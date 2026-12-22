// quagent hub の承認待ちページ。全セッションの承認待ちをポーリングで集め、
// セッション画面の承認パネルと同じ選択肢で判断を送る (POST /api/approvals/decide)。
"use strict";

(function () {
  const listEl = document.getElementById("approvals-list");
  if (!listEl) return;
  const statusEl = document.getElementById("approvals-status");
  const errorEl = document.getElementById("approvals-error");
  const POLL_MS = 3000;
  const LABEL_ACTION = { launch: "起動", terminate: "終了" };

  // id -> { sig, el }。内容が変わらないカードは作り直さない (入力中の質問を消さない)。
  const cards = new Map();

  function el(tag, cls, text) {
    const e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text != null) e.textContent = text;
    return e;
  }

  function formatTime(rfc3339) {
    const d = new Date(rfc3339);
    if (isNaN(d.getTime())) return rfc3339 || "";
    return d.toLocaleTimeString("ja-JP", { hour12: false });
  }

  async function errorBody(res) {
    try {
      return (await res.text()).trim();
    } catch (e) {
      return "";
    }
  }

  function setBusy(card, busy) {
    card.dataset.busy = busy ? "1" : "";
    card.querySelectorAll("button").forEach((b) => {
      b.disabled = busy;
    });
  }

  function setStatus(card, text, ng) {
    const s = card.querySelector(".status");
    if (!s) return;
    s.textContent = text || "";
    s.classList.toggle("ng", !!ng);
  }

  function sendDecision(card, entry, body, onDone) {
    if (card.dataset.busy === "1") return;
    setBusy(card, true);
    setStatus(card, "", false);
    fetch("/api/approvals/decide", {
      method: "POST",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(Object.assign({ id: entry.id }, body)),
    })
      .then(async (res) => {
        if (!res.ok) {
          const detail = await errorBody(res);
          throw new Error(detail || ("判断を送れませんでした (" + res.status + ")"));
        }
        setBusy(card, false);
        setStatus(card, "送信しました。決着すると一覧から消えます。", false);
        if (onDone) onDone();
        load();
      })
      .catch((e) => {
        setBusy(card, false);
        setStatus(card, e && e.message ? e.message : "判断を送れませんでした。", true);
      });
  }

  function addButton(row, label, cls, onclick) {
    const b = el("button", cls || null, label);
    b.type = "button";
    b.addEventListener("click", onclick);
    row.appendChild(b);
    return b;
  }

  // 質問 (問い返し) の入力欄をカードの下に開く。
  function openQuestion(card, entry) {
    const existing = card.querySelector(".question-form");
    if (existing) {
      const input = existing.querySelector("input");
      if (input) input.focus();
      return;
    }
    const form = el("div", "question-form");
    const input = el("input");
    input.type = "text";
    input.placeholder = "エージェントへの質問・指示";
    input.setAttribute("aria-label", "エージェントへの質問・指示");
    const submit = el("button", "primary", "質問を送る");
    submit.type = "button";
    const cancel = el("button", null, "キャンセル");
    cancel.type = "button";
    const send = () => {
      const q = input.value.trim();
      if (!q) {
        input.focus();
        return;
      }
      sendDecision(card, entry, { status: "question", question: q });
    };
    submit.addEventListener("click", send);
    input.addEventListener("keydown", (ev) => {
      if (ev.key === "Enter") {
        ev.preventDefault();
        send();
      }
    });
    cancel.addEventListener("click", () => form.remove());
    form.append(input, submit, cancel);
    card.appendChild(form);
    input.focus();
  }

  function appendDomains(card, domains) {
    if (!domains || !domains.length) return;
    const d = el("div", "reason");
    domains.forEach((x, i) => {
      if (i > 0) d.appendChild(document.createTextNode(" "));
      d.appendChild(el("code", null, x));
    });
    card.appendChild(d);
  }

  function appendReason(card, text, prefix) {
    if (!text) return;
    card.appendChild(el("div", "reason", (prefix || "") + text));
  }

  function cardTitle(entry) {
    const s = entry.summary || {};
    switch (entry.kind) {
      case "request":
        return "接続先の申請";
      case "relaxrequest":
        return "ヘッダ・メソッドの緩和: " + (s.relax_host || "");
      case "prrequest":
        return "PR の作成: " + (s.branch || "") + " → " + (s.base || "");
      case "dockerrequest":
        return "Docker イメージの取得";
      case "batchrequest":
        if (s.batch_metadata) return "メタデータ参照の許可 (" + (s.batch_ecosystem || "") + ")";
        return "パッケージの一括取得 (" + (s.batch_ecosystem || "") + ", " +
          ((s.batch_items || []).length) + " 件)";
      case "clip":
        return "クリップボードへの書き込み (" + (s.size || 0) + " バイト)";
      case "mcp_launch":
      case "mcp_terminate":
        return "MCP からの承認依頼 (" + (LABEL_ACTION[s.action] || s.action || "") + ")";
    }
    return entry.kind || "承認待ち";
  }

  function buildCard(entry) {
    const s = entry.summary || {};
    const card = el("div", "card");
    card.dataset.id = entry.id;
    card.appendChild(el("h3", null, cardTitle(entry)));

    const meta = [];
    if (entry.session_name) meta.push("セッション: " + entry.session_name);
    if (entry.deadline) meta.push("期限: " + formatTime(entry.deadline));
    if (meta.length) card.appendChild(el("div", "reason", meta.join(" / ")));

    let row = null;
    const decide = (status, kind, question) => {
      const body = { status: status };
      if (kind) body.kind = kind;
      if (question) body.question = question;
      sendDecision(card, entry, body);
    };
    const buttons = () => {
      if (!row) row = el("div", "row");
      card.appendChild(row);
      return row;
    };

    switch (entry.kind) {
      case "request": {
        appendDomains(card, s.domains);
        appendReason(card, s.reason, "理由: ");
        const r = buttons();
        addButton(r, "今回だけ", "primary", () => decide("approved", "once"));
        addButton(r, "このセッション中", null, () => decide("approved", "session"));
        addButton(r, "今後ずっと", null, () => decide("approved", "always"));
        addButton(r, "拒否", "danger", () => decide("denied"));
        addButton(r, "質問", null, () => openQuestion(card, entry));
        break;
      }
      case "relaxrequest": {
        appendReason(card, s.reason, "理由: ");
        const detail = [];
        if (s.relax_headers && s.relax_headers.length) detail.push("ヘッダ: " + s.relax_headers.join(", "));
        if (s.relax_methods && s.relax_methods.length) detail.push("メソッド: " + s.relax_methods.join(", "));
        if (s.allow_body) detail.push("リクエストボディの送信を許可");
        if (detail.length) card.appendChild(el("div", "reason", detail.join("\n")));
        const r = buttons();
        addButton(r, "許可", "primary", () => decide("approved", "once"));
        addButton(r, "このセッション中", null, () => decide("approved", "session"));
        addButton(r, "拒否", "danger", () => decide("denied"));
        addButton(r, "質問", null, () => openQuestion(card, entry));
        break;
      }
      case "prrequest": {
        appendReason(card, s.repo, "リポジトリ: ");
        appendReason(card, s.title);
        appendReason(card, s.body);
        const r = buttons();
        addButton(r, "作成", "primary", () => decide("approved"));
        addButton(r, "中止", "danger", () => decide("denied"));
        break;
      }
      case "dockerrequest": {
        card.appendChild(el("div", "reason",
          (s.docker_registry || "") + "/" + (s.docker_repository || "") + ":" + (s.docker_reference || "")));
        const r = buttons();
        addButton(r, "取得", "primary", () => decide("approved"));
        addButton(r, "拒否", "danger", () => decide("denied"));
        break;
      }
      case "batchrequest": {
        if (s.batch_metadata) {
          card.appendChild(el("div", "reason",
            "依存関係の解決のため、上流レジストリへパッケージ情報を問い合わせます。取得した名前はログに残ります。"));
          const r = buttons();
          addButton(r, "この run 中許可", "primary", () => decide("approved", "session"));
          addButton(r, "拒否", "danger", () => decide("denied"));
          break;
        }
        const items = s.batch_items || [];
        if (items.length) {
          card.appendChild(el("div", "reason",
            items.map((i) => i.name + (i.version ? "@" + i.version : "")).join(", ")));
        }
        const r = buttons();
        addButton(r, "取得", "primary", () => decide("approved", "once"));
        addButton(r, "この run 中まとめて許可", null, () => decide("approved", "session"));
        addButton(r, "拒否", "danger", () => decide("denied"));
        break;
      }
      case "clip": {
        appendReason(card, s.text);
        const r = buttons();
        addButton(r, "コピー", "primary", () => decide("approved"));
        addButton(r, "拒否", "danger", () => decide("denied"));
        break;
      }
      case "mcp_launch":
      case "mcp_terminate": {
        const action = s.action || "";
        card.appendChild(el("div", "reason",
          "アクション: " + action + (LABEL_ACTION[action] ? " (" + LABEL_ACTION[action] + ")" : "")));
        card.appendChild(el("div", "reason", "トークン: " + (s.token_name || "")));
        appendReason(card, s.summary, "概要: ");
        if (s.detail) {
          let detail = "";
          try {
            detail = JSON.stringify(s.detail, null, 2);
          } catch (e) {
            detail = String(s.detail);
          }
          card.appendChild(el("div", "reason", "詳細:\n" + detail));
        }
        const r = buttons();
        addButton(r, "承認する", "primary", () => decide("approved"));
        addButton(r, "拒否する", "danger", () => decide("denied"));
        addButton(r, "質問", null, () => openQuestion(card, entry));
        break;
      }
      default: {
        card.appendChild(el("div", "reason", "未知の承認待ちです (" + (entry.kind || "") + ")"));
        break;
      }
    }
    card.appendChild(el("div", "status"));
    return card;
  }

  function render(entries) {
    const ids = new Set(entries.map((e) => e.id));
    for (const [id, cur] of cards) {
      if (!ids.has(id)) {
        cur.el.remove();
        cards.delete(id);
      }
    }
    if (entries.length === 0) {
      for (const child of Array.from(listEl.children)) {
        if (!child.classList.contains("empty")) child.remove();
      }
      if (!listEl.querySelector(".empty")) {
        listEl.appendChild(el("p", "reason empty", "承認待ちはありません。"));
      }
      return;
    }
    const empty = listEl.querySelector(".empty");
    if (empty) empty.remove();
    const ordered = [];
    for (const entry of entries) {
      const sig = JSON.stringify(entry);
      let cur = cards.get(entry.id);
      if (!cur || cur.sig !== sig) {
        const node = buildCard(entry);
        if (cur) cur.el.replaceWith(node);
        cur = { sig: sig, el: node };
        cards.set(entry.id, cur);
      }
      ordered.push(cur.el);
    }
    const same = listEl.children.length === ordered.length &&
      ordered.every((n, i) => listEl.children[i] === n);
    if (!same) listEl.replaceChildren(...ordered);
  }

  async function load() {
    try {
      const res = await fetch("/api/approvals", { credentials: "same-origin" });
      if (!res.ok) throw new Error("承認待ちを取得できませんでした (" + res.status + ")");
      const data = await res.json();
      render(Array.isArray(data.approvals) ? data.approvals : []);
      if (statusEl) statusEl.textContent = "";
      if (errorEl) errorEl.hidden = true;
    } catch (e) {
      if (statusEl) statusEl.textContent = "";
      if (errorEl) {
        errorEl.hidden = false;
        errorEl.textContent = "承認待ちを取得できませんでした。再試行しています…";
      }
    }
  }

  load();
  setInterval(load, POLL_MS);
})();
