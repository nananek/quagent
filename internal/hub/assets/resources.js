// quagent hub のリソースページ。ホストの CPU・メモリ・ストレージを
// /api/resources からポーリングして表示する。測れなかった項目は「不明」と出す。
"use strict";

(function () {
  const listEl = document.getElementById("resources-list");
  if (!listEl) return;
  const statusEl = document.getElementById("resources-status");
  const errorEl = document.getElementById("resources-error");
  const POLL_MS = 5000;

  function el(tag, cls, text) {
    const e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text != null) e.textContent = text;
    return e;
  }

  function fmtBytes(n) {
    if (n == null) return "不明";
    const units = ["B", "KiB", "MiB", "GiB", "TiB"];
    let v = n;
    let i = 0;
    while (v >= 1024 && i < units.length - 1) {
      v /= 1024;
      i++;
    }
    return (i === 0 ? String(v) : v.toFixed(1)) + " " + units[i];
  }

  function fmtPercent(p) {
    return p == null ? "不明" : p.toFixed(1) + " %";
  }

  function field(dl, name, value) {
    dl.appendChild(el("dt", null, name));
    dl.appendChild(el("dd", null, value));
  }

  function card(title) {
    const c = el("section", "card");
    c.appendChild(el("h3", null, title));
    const dl = el("dl", "resource-fields");
    c.appendChild(dl);
    return { card: c, dl: dl };
  }

  function render(data) {
    listEl.textContent = "";

    const cpu = data.cpu || {};
    const cpuCard = card("CPU");
    field(cpuCard.dl, "使用率", fmtPercent(cpu.percent));
    if (cpu.loadavg) {
      field(cpuCard.dl, "ロードアベレージ (1 / 5 / 15 分)",
        cpu.loadavg.map(function (v) { return v.toFixed(2); }).join(" / "));
    }
    if (cpu.cores) {
      field(cpuCard.dl, "論理 CPU 数", String(cpu.cores));
    }
    listEl.appendChild(cpuCard.card);

    const mem = data.memory || {};
    const memCard = card("メモリ");
    field(memCard.dl, "使用率", fmtPercent(mem.percent));
    field(memCard.dl, "使用量", fmtBytes(mem.used_bytes) + " / " + fmtBytes(mem.total_bytes));
    field(memCard.dl, "利用可能", fmtBytes(mem.available_bytes));
    listEl.appendChild(memCard.card);

    const diskCard = card("ストレージ");
    const disks = data.disks || [];
    disks.forEach(function (d) {
      field(diskCard.dl, d.label + " (" + d.path + ")",
        fmtPercent(d.percent) + " — 空き " + fmtBytes(d.free_bytes) + " / " + fmtBytes(d.total_bytes));
    });
    if (disks.length === 0) {
      field(diskCard.dl, "対象", "不明");
    }
    listEl.appendChild(diskCard.card);

    if (data.updated_at) {
      const d = new Date(data.updated_at);
      statusEl.textContent = "最終更新: " +
        (isNaN(d.getTime()) ? data.updated_at : d.toLocaleTimeString("ja-JP", { hour12: false }));
    }
  }

  async function load() {
    try {
      const res = await fetch("/api/resources", { credentials: "same-origin" });
      if (!res.ok) {
        throw new Error("リソースを取得できませんでした (" + res.status + ")");
      }
      errorEl.hidden = true;
      render(await res.json());
    } catch (e) {
      errorEl.textContent = e && e.message ? e.message : "リソースを取得できませんでした。";
      errorEl.hidden = false;
    }
  }

  load();
  setInterval(load, POLL_MS);
})();
