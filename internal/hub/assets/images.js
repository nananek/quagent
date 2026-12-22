// quagent hub のイメージ管理ページ。レシピとイメージの一覧をポーリングで
// 集め、更新 (焼き込み) の開始と削除を行う (POST /api/images/build,
// POST /api/images/remove)。進捗は一覧の応答に含まれる build.log で追う。
"use strict";

(function () {
  const listEl = document.getElementById("images-list");
  if (!listEl) return;
  const statusEl = document.getElementById("images-status");
  const errorEl = document.getElementById("images-error");
  const buildPanel = document.getElementById("image-build-panel");
  const buildStatusEl = document.getElementById("image-build-status");
  const buildLogEl = document.getElementById("image-build-log");
  const dialog = document.getElementById("image-remove-dialog");
  const dialogMessage = document.getElementById("image-remove-message");
  const POLL_MS = 3000;

  let lastSig = "";
  let pendingRemove = null;
  let buildSeen = false;

  function el(tag, cls, text) {
    const e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text != null) e.textContent = text;
    return e;
  }

  function formatSize(bytes) {
    if (!bytes) return "0 GiB";
    return (bytes / (1024 * 1024 * 1024)).toFixed(1) + " GiB";
  }

  function formatTime(rfc3339) {
    const d = new Date(rfc3339);
    if (isNaN(d.getTime())) return rfc3339 || "";
    return d.toLocaleString("ja-JP", { hour12: false });
  }

  async function errorBody(res) {
    try {
      return (await res.text()).trim();
    } catch (e) {
      return "";
    }
  }

  function showError(text) {
    if (!errorEl) return;
    if (text) {
      errorEl.hidden = false;
      errorEl.textContent = text;
    } else {
      errorEl.hidden = true;
      errorEl.textContent = "";
    }
  }

  async function postJSON(path, body) {
    const res = await fetch(path, {
      method: "POST",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body),
    });
    if (!res.ok) {
      const detail = await errorBody(res);
      throw new Error(detail || ("操作できませんでした (" + res.status + ")"));
    }
    return res;
  }

  function startBuild(recipe, refresh, statusNode) {
    postJSON("/api/images/build", { recipe: recipe, refresh: refresh })
      .then(() => {
        if (statusNode) statusNode.textContent = "更新を開始しました。進捗は下に出ます。";
        buildSeen = true;
        load();
      })
      .catch((e) => {
        if (statusNode) statusNode.textContent = e.message || "更新を開始できませんでした。";
      });
  }

  function askRemove(img) {
    pendingRemove = img;
    if (!dialog || typeof dialog.showModal !== "function") {
      if (window.confirm(img.name + " を削除しますか？")) doRemove(img);
      return;
    }
    dialogMessage.textContent = img.name + " を削除します。";
    dialog.showModal();
  }

  function doRemove(img) {
    postJSON("/api/images/remove", { name: img.name })
      .then(() => load())
      .catch((e) => showError(e.message || "削除できませんでした。"));
  }

  if (dialog) {
    document.getElementById("image-remove-cancel").addEventListener("click", () => dialog.close());
    document.getElementById("image-remove-confirm").addEventListener("click", () => {
      dialog.close();
      if (pendingRemove) doRemove(pendingRemove);
      pendingRemove = null;
    });
  }

  function buildRecipeCard(recipe, buildRunning) {
    const card = el("div", "card");
    const title = recipe.description
      ? recipe.name + " — " + recipe.description
      : recipe.name;
    card.appendChild(el("h3", null, title));
    if (recipe.details) card.appendChild(el("div", "reason", recipe.details));
    card.appendChild(el("div", "reason", "レシピの出所: " + (recipe.source || "")));

    if (!recipe.images || recipe.images.length === 0) {
      card.appendChild(el("div", "reason", "焼いたイメージはまだありません。"));
    } else {
      const list = el("ul", "image-list");
      for (const img of recipe.images) {
        const row = el("li", "image-row");
        const meta = [formatTime(img.built), formatSize(img.size)];
        if (img.version) meta.push("版数 " + img.version);
        if (img.firmware) meta.push(img.firmware);
        const label = el("span", "image-meta", img.name + " (" + meta.join(", ") + ")");
        row.appendChild(label);
        if (img.latest) row.appendChild(el("span", "badge", "最新"));
        if (img.in_use) row.appendChild(el("span", "badge", "使用中"));
        const btn = el("button", "danger", "削除");
        btn.type = "button";
        btn.disabled = !!(img.latest || img.in_use || buildRunning);
        if (img.latest) btn.title = "最新のイメージは削除できません";
        if (img.in_use) btn.title = "使用中のイメージは削除できません";
        btn.addEventListener("click", () => askRemove(img));
        row.appendChild(btn);
        list.appendChild(row);
      }
      card.appendChild(list);
    }

    const row = el("div", "row");
    const status = el("span", "status");
    const refreshLabel = el("label", "image-refresh");
    const refreshBox = document.createElement("input");
    refreshBox.type = "checkbox";
    refreshLabel.append(refreshBox, document.createTextNode(" クラウドイメージを取り直す"));
    const buildBtn = el("button", "primary", "更新");
    buildBtn.type = "button";
    buildBtn.disabled = !!buildRunning;
    buildBtn.addEventListener("click", () => {
      buildBtn.disabled = true;
      startBuild(recipe.name, refreshBox.checked, status);
    });
    row.append(buildBtn, refreshLabel, status);
    card.appendChild(row);
    return card;
  }

  function renderBuild(build) {
    if (!buildPanel) return;
    const has = !!(build && (build.state || build.running));
    if (!has && !buildSeen) {
      buildPanel.hidden = true;
      return;
    }
    buildPanel.hidden = false;
    let text = "";
    if (build.running) text = (build.recipe || "") + " のイメージを更新しています…";
    else if (build.state === "succeeded") text = (build.recipe || "") + " のイメージを更新しました。";
    else if (build.state === "failed") text = (build.recipe || "") + " のイメージ更新に失敗しました: " + (build.error || "");
    if (buildStatusEl) buildStatusEl.textContent = text;
    if (buildLogEl) {
      const log = build.log || "";
      if (buildLogEl.textContent !== log) {
        buildLogEl.textContent = log;
        buildLogEl.scrollTop = buildLogEl.scrollHeight;
      }
    }
  }

  function render(data) {
    renderBuild(data.build || {});
    const sig = JSON.stringify(data.recipes || []) + "|" + (data.build && data.build.running ? "1" : "0");
    if (sig === lastSig) return;
    lastSig = sig;
    const nodes = [];
    for (const recipe of data.recipes || []) {
      nodes.push(buildRecipeCard(recipe, !!(data.build && data.build.running)));
    }
    if (nodes.length === 0) {
      nodes.push(el("p", "reason empty", "レシピがありません。"));
    }
    listEl.replaceChildren(...nodes);
  }

  async function load() {
    try {
      const res = await fetch("/api/images", { credentials: "same-origin" });
      if (!res.ok) throw new Error("イメージを取得できませんでした (" + res.status + ")");
      const data = await res.json();
      render(data);
      if (statusEl) statusEl.textContent = "";
      showError("");
    } catch (e) {
      if (statusEl) statusEl.textContent = "";
      showError("イメージを取得できませんでした。再試行しています…");
    }
  }

  load();
  setInterval(load, POLL_MS);
})();
