// quagent hub の承認待ちページ。全セッションの承認待ちをポーリングで集め、
// セッション画面の承認パネルと同じ選択肢で判断を送る (POST /api/approvals/decide)。
"use strict";

(function () {
  const ui = window.quagentUI;
  const { el, postJSON } = ui;
  const listEl = document.getElementById("approvals-list");
  if (!listEl) return;
  const statusEl = document.getElementById("approvals-status");
  const errorEl = document.getElementById("approvals-error");
  const POLL_MS = 3000;
  const LABEL_ACTION = { launch: "起動", terminate: "終了" };

  // id -> { sig, el }。内容が変わらないカードは作り直さない (入力中の質問を消さない)。
  const cards = new Map();

  function formatTime(rfc3339) {
    const d = new Date(rfc3339);
    if (isNaN(d.getTime())) return rfc3339 || "";
    return d.toLocaleTimeString("ja-JP", { hour12: false });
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
    postJSON("/api/approvals/decide", Object.assign({ id: entry.id }, body))
      .then(async (res) => {
        if (!res.ok) {
          const detail = await ui.errorBody(res, false);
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
        return "PR の作成: " + (s.branch || "") + " → " + (s.base || "") +
          (s.from_branch ? " (起動元: " + s.from_branch + ")" : "");
      case "dockerrequest":
        return "Docker イメージの取得";
      case "batchrequest":
        if (s.batch_metadata) return "メタデータ参照の許可 (" + (s.batch_ecosystem || "") + ")";
        return "パッケージの一括取得 (" + (s.batch_ecosystem || "") + ", " +
          ((s.batch_items || []).length) + " 件)";
      case "clip":
        return "クリップボードへの書き込み (" + (s.size || 0) + " バイト)";
      case "notice":
        return ui.noticeTitle(s.notice_kind);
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
    const appendDecisions = () => {
      if (!Array.isArray(entry.decisions) || entry.decisions.length === 0) return;
      const r = buttons();
      for (const d of entry.decisions) {
        const cls = d.style || null;
        if (d.status === "question") {
          addButton(r, d.label, cls, () => openQuestion(card, entry));
        } else if (d.kind) {
          addButton(r, d.label, cls, () => decide(d.status, d.kind));
        } else {
          addButton(r, d.label, cls, () => decide(d.status));
        }
      }
    };

    switch (entry.kind) {
      case "request": {
        appendDomains(card, s.domains);
        appendReason(card, s.reason, "理由: ");
        appendDecisions();
        break;
      }
      case "relaxrequest": {
        appendReason(card, s.reason, "理由: ");
        const detail = [];
        if (s.relax_headers && s.relax_headers.length) detail.push("ヘッダ: " + s.relax_headers.join(", "));
        if (s.relax_methods && s.relax_methods.length) detail.push("メソッド: " + s.relax_methods.join(", "));
        if (s.allow_body) detail.push("リクエストボディの送信を許可");
        if (detail.length) card.appendChild(el("div", "reason", detail.join("\n")));
        appendDecisions();
        break;
      }
      case "prrequest": {
        appendReason(card, s.repo, "リポジトリ: ");
        if (s.from_branch) appendReason(card, s.from_branch, "起動元ブランチ: ");
        appendReason(card, s.title);
        appendReason(card, s.body);
        appendReason(card, s.note, "備考: ");
        appendDecisions();
        break;
      }
      case "dockerrequest": {
        card.appendChild(el("div", "reason",
          (s.docker_registry || "") + "/" + (s.docker_repository || "") + ":" + (s.docker_reference || "")));
        appendDecisions();
        break;
      }
      case "batchrequest": {
        if (s.batch_metadata) {
          card.appendChild(el("div", "reason",
            "依存関係の解決のため、上流レジストリへパッケージ情報を問い合わせます。取得した名前はログに残ります。"));
          appendDecisions();
          break;
        }
        const items = s.batch_items || [];
        if (items.length) {
          card.appendChild(el("div", "reason",
            items.map((i) => i.name + (i.version ? "@" + i.version : "")).join(", ")));
        }
        appendDecisions();
        break;
      }
      case "clip": {
        appendReason(card, s.text);
        appendDecisions();
        break;
      }
      case "notice": {
        const interactive = !!s.notice_interactive && Array.isArray(s.notice_inputs) && s.notice_inputs.length > 0;
        card.appendChild(el("div", "reason", interactive ? "回答待ち" : "通知 (回答不要)"));
        ui.appendNoticeFields(card, s.notice_fields);
        if (interactive) {
          card.appendChild(ui.buildNoticeForm(s.notice_inputs, (answer) => {
            sendDecision(card, entry, { status: "approved", notice_answer: answer });
          }));
        }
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
        appendDecisions();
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
