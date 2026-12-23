const $ = (id) => document.getElementById(id);
const toast = $("toast");
const watchList = $("watchList");
const resultsPanel = $("watchResults");
const resultsBody = $("watchResultsBody");
const PAGE_SIZE = 20;

let toastTimer;
let watches = [];
let selectedId = null;
let selectedResults = [];
let selectedPage = 1;
let selectedCount = -1;

function showToast(msg, isError) {
  toast.textContent = msg;
  toast.classList.toggle("error", !!isError);
  toast.classList.add("show");
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => toast.classList.remove("show"), 1800);
}

function escapeHtml(s) {
  return String(s ?? "")
    .replaceAll("&", "&amp;")
    .replaceAll("<", "&lt;")
    .replaceAll(">", "&gt;")
    .replaceAll('"', "&quot;");
}

function formatSize(n) {
  if (!n || n < 0) return "-";
  const units = ["B", "KB", "MB", "GB", "TB"];
  let i = 0;
  let v = n;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  return (i === 0 ? v : v.toFixed(v >= 10 ? 1 : 2)) + " " + units[i];
}

function formatInterval(sec) {
  const s = Number(sec) || 0;
  if (s < 60) return `${s} 秒`;
  if (s < 3600) return `${Math.round(s / 60)} 分钟`;
  const h = s / 3600;
  return `${Number.isInteger(h) ? h : h.toFixed(1)} 小时`;
}

function modeLabel(mode) {
  switch (String(mode || "smart")) {
    case "local":
      return "本地";
    case "global":
      return "全局";
    case "kad":
      return "KAD";
    default:
      return "智能";
  }
}

function timeAgo(iso) {
  const t = new Date(iso).getTime();
  if (!t) return "未运行";
  const diff = Math.max(0, Date.now() - t);
  const sec = Math.floor(diff / 1000);
  if (sec < 60) return "刚刚";
  const min = Math.floor(sec / 60);
  if (min < 60) return `${min} 分钟前`;
  const hour = Math.floor(min / 60);
  if (hour < 24) return `${hour} 小时前`;
  return new Date(t).toLocaleString("zh-CN", { hour12: false });
}

function timeUntil(iso) {
  const t = new Date(iso).getTime();
  if (!t) return "";
  const diff = t - Date.now();
  if (diff <= 0) return "即将";
  const sec = Math.ceil(diff / 1000);
  if (sec < 60) return `${sec} 秒后`;
  const min = Math.ceil(sec / 60);
  if (min < 60) return `${min} 分钟后`;
  const hour = Math.ceil(min / 60);
  return `${hour} 小时后`;
}

async function copyText(text) {
  try {
    await navigator.clipboard.writeText(text);
    showToast("ed2k 已复制");
  } catch {
    const ta = document.createElement("textarea");
    ta.value = text;
    document.body.appendChild(ta);
    ta.select();
    document.execCommand("copy");
    document.body.removeChild(ta);
    showToast("ed2k 已复制");
  }
}

function renderWatches() {
  if (!watches.length) {
    watchList.innerHTML = `<p class="watch-empty">还没有关注词。输入关键词添加后，后台会按间隔自动补搜。</p>`;
    return;
  }
  watchList.innerHTML = watches
    .map((w) => {
      const selected = w.id === selectedId;
      const error = w.last_error
        ? `<span class="watch-error" title="${escapeHtml(w.last_error)}">错误：${escapeHtml(w.last_error)}</span>`
        : "";
      return `<article class="watch-item${selected ? " is-selected" : ""}" data-id="${escapeHtml(w.id)}">
        <div class="watch-main">
          <div class="watch-head">
            <strong class="watch-query-text">${escapeHtml(w.query)}</strong>
            <span class="mode-badge">${escapeHtml(modeLabel(w.mode))}</span>
            <span class="watch-state ${w.enabled ? "is-on" : "is-off"}">${w.enabled ? "运行中" : "已暂停"}</span>
          </div>
          <div class="watch-meta">
            <span>每 ${escapeHtml(formatInterval(w.interval_sec))}</span>
            <span>累计 ${w.result_count ?? 0} 条</span>
            <span>上次 ${escapeHtml(timeAgo(w.last_run_at))}${w.last_gained ? ` · 新增 +${w.last_gained}` : ""}</span>
            ${w.enabled && w.next_run_at ? `<span>下次 ${escapeHtml(timeUntil(w.next_run_at))}</span>` : ""}
            ${error}
          </div>
        </div>
        <div class="watch-actions">
          <button type="button" class="ghost" data-action="view" data-id="${escapeHtml(w.id)}">查看结果</button>
          <button type="button" class="ghost" data-action="run" data-id="${escapeHtml(w.id)}">立即搜索</button>
          <button type="button" class="ghost" data-action="toggle" data-id="${escapeHtml(w.id)}">${w.enabled ? "暂停" : "启用"}</button>
          <button type="button" class="ghost danger" data-action="delete" data-id="${escapeHtml(w.id)}">删除</button>
        </div>
      </article>`;
    })
    .join("");
}

function rowHtml(r, index) {
  const src = String(r.source || "server").toLowerCase();
  const srcLabel = src === "both" ? "server+kad" : src;
  const name = String(r.filename || "");
  const size = formatSize(r.size);
  const sources = `${r.sources ?? 0}${r.complete_sources ? " / " + r.complete_sources : ""}`;
  return `
    <tr class="result-row">
      <td class="name">
        <span class="name-text" title="${escapeHtml(name)}">${escapeHtml(name)}</span>
        <span class="row-meta">
          <span class="row-meta-size">${escapeHtml(size)}</span>
          <span class="row-meta-sep" aria-hidden="true">·</span>
          <span class="row-meta-sources">${escapeHtml(sources)} 源</span>
          <span class="src-badge src-${escapeHtml(src)}">${escapeHtml(srcLabel)}</span>
        </span>
      </td>
      <td class="num desk-only">${escapeHtml(size)}</td>
      <td class="num desk-only">${escapeHtml(sources)}</td>
      <td class="source desk-only"><span class="src-badge src-${escapeHtml(src)}">${escapeHtml(srcLabel)}</span></td>
      <td class="actions">
        <button type="button" class="ghost copy-btn" data-i="${index}">复制 ed2k</button>
      </td>
    </tr>`;
}

function renderPager(page, totalPages) {
  const into = $("watchPager");
  if (totalPages <= 1) {
    into.innerHTML = "";
    return;
  }
  const buttons = [];
  buttons.push(`<button type="button" class="pager-btn" data-page="${page - 1}" ${page <= 1 ? "disabled" : ""}>上一页</button>`);
  const windowSize = 5;
  let start = Math.max(1, page - Math.floor(windowSize / 2));
  let end = Math.min(totalPages, start + windowSize - 1);
  start = Math.max(1, end - windowSize + 1);
  if (start > 1) {
    buttons.push(`<button type="button" class="pager-btn" data-page="1">1</button>`);
    if (start > 2) buttons.push(`<span class="pager-ellipsis">…</span>`);
  }
  for (let p = start; p <= end; p++) {
    buttons.push(
      `<button type="button" class="pager-btn${p === page ? " is-active" : ""}" data-page="${p}" ${p === page ? "aria-current=\"page\"" : ""}>${p}</button>`
    );
  }
  if (end < totalPages) {
    if (end < totalPages - 1) buttons.push(`<span class="pager-ellipsis">…</span>`);
    buttons.push(`<button type="button" class="pager-btn" data-page="${totalPages}">${totalPages}</button>`);
  }
  buttons.push(`<button type="button" class="pager-btn" data-page="${page + 1}" ${page >= totalPages ? "disabled" : ""}>下一页</button>`);
  into.innerHTML = buttons.join("");
}

function renderSelectedResults() {
  if (!selectedId) {
    resultsPanel.hidden = true;
    resultsBody.innerHTML = "";
    return;
  }
  const watch = watches.find((w) => w.id === selectedId);
  const total = selectedResults.length;
  const totalPages = Math.max(1, Math.ceil(total / PAGE_SIZE));
  if (selectedPage > totalPages) selectedPage = totalPages;
  if (selectedPage < 1) selectedPage = 1;
  const start = (selectedPage - 1) * PAGE_SIZE;
  const slice = selectedResults.slice(start, start + PAGE_SIZE);
  resultsPanel.hidden = false;
  $("watchResultsCount").textContent = watch
    ? `「${watch.query}」累计 ${total} 条 · 第 ${selectedPage}/${totalPages} 页`
    : `累计 ${total} 条`;
  if (!total) {
    resultsBody.innerHTML = `<tr><td colspan="5" class="empty-cell"><div class="empty-state"><strong>暂无累计结果</strong><span>后台补搜完成后会在这里出现；也可以点「立即搜索」。</span></div></td></tr>`;
    renderPager(1, 1);
    return;
  }
  resultsBody.innerHTML = slice.map((r, i) => rowHtml(r, start + i)).join("");
  renderPager(selectedPage, totalPages);
}

async function loadResults(id) {
  try {
    const res = await fetch(`/api/watch/results?id=${encodeURIComponent(id)}`);
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || res.statusText);
    if (selectedId !== id) return;
    selectedResults = Array.isArray(data.results) ? data.results : [];
    selectedCount = selectedResults.length;
    renderSelectedResults();
  } catch (err) {
    showToast(err.message || "加载结果失败", true);
  }
}

async function loadWatches() {
  try {
    const res = await fetch("/api/watch");
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || res.statusText);
    watches = Array.isArray(data.watches) ? data.watches : [];
    if (selectedId && !watches.some((w) => w.id === selectedId)) {
      selectedId = null;
      selectedResults = [];
      selectedCount = -1;
      renderSelectedResults();
    }
    renderWatches();
    if (selectedId) {
      const w = watches.find((x) => x.id === selectedId);
      if (w && (selectedCount !== (w.result_count ?? 0) || selectedCount < 0)) {
        loadResults(selectedId);
      }
    }
  } catch (err) {
    watchList.innerHTML = `<p class="watch-empty error">加载关注列表失败：${escapeHtml(err.message || String(err))}</p>`;
  }
}

$("watchForm").addEventListener("submit", async (e) => {
  e.preventDefault();
  const query = $("watchQuery").value.trim();
  if (!query) return;
  const btn = $("watchAddBtn");
  btn.disabled = true;
  try {
    const res = await fetch("/api/watch", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        query,
        mode: $("watchMode").value || "smart",
        interval_sec: Number($("watchInterval").value || 300),
      }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || res.statusText);
    $("watchQuery").value = "";
    selectedId = data.id;
    selectedResults = [];
    selectedCount = -1;
    selectedPage = 1;
    showToast("已添加关注，首次补搜已在后台开始");
    await loadWatches();
    renderSelectedResults();
  } catch (err) {
    showToast(err.message || "添加关注失败", true);
  } finally {
    btn.disabled = false;
  }
});

watchList.addEventListener("click", async (e) => {
  const btnEl = e.target.closest("button[data-action]");
  if (!btnEl) return;
  const action = btnEl.dataset.action;
  const id = btnEl.dataset.id;
  const watch = watches.find((w) => w.id === id);
  if (action === "view") {
    selectedId = id;
    selectedPage = 1;
    selectedCount = -1;
    renderWatches();
    await loadResults(id);
    resultsPanel.scrollIntoView({ behavior: "smooth", block: "start" });
    return;
  }
  if (action === "run") {
    try {
      const res = await fetch("/api/watch/run", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ id }),
      });
      const data = await res.json();
      if (!res.ok) throw new Error(data.error || res.statusText);
      showToast("已开始后台搜索");
      setTimeout(loadWatches, 1500);
    } catch (err) {
      showToast(err.message || "触发失败", true);
    }
    return;
  }
  if (action === "toggle") {
    try {
      const res = await fetch("/api/watch/toggle", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ id, enabled: !(watch?.enabled ?? true) }),
      });
      const data = await res.json();
      if (!res.ok) throw new Error(data.error || res.statusText);
      await loadWatches();
    } catch (err) {
      showToast(err.message || "切换失败", true);
    }
    return;
  }
  if (action === "delete") {
    const label = watch?.query || "该关注词";
    const ok = await window.RexUI.confirm({
      title: "删除关注词",
      message: `删除「${label}」？累计结果也会一并清空。`,
      confirmText: "删除",
      danger: true,
    });
    if (!ok) return;
    try {
      const res = await fetch(`/api/watch/${encodeURIComponent(id)}`, { method: "DELETE" });
      const data = await res.json();
      if (!res.ok) throw new Error(data.error || res.statusText);
      if (selectedId === id) {
        selectedId = null;
        selectedResults = [];
        selectedCount = -1;
        renderSelectedResults();
      }
      showToast("已删除关注");
      await loadWatches();
    } catch (err) {
      showToast(err.message || "删除失败", true);
    }
  }
});

resultsBody.addEventListener("click", (e) => {
  const copyEl = e.target.closest("button[data-i]");
  if (!copyEl) return;
  const item = selectedResults[Number(copyEl.dataset.i)];
  if (item?.ed2k) copyText(item.ed2k);
  else showToast("无有效 ed2k 链接", true);
});

$("watchPager").addEventListener("click", (e) => {
  const btnEl = e.target.closest("[data-page]");
  if (!btnEl || btnEl.disabled) return;
  selectedPage = Number(btnEl.dataset.page) || 1;
  renderSelectedResults();
  resultsPanel.scrollIntoView({ behavior: "smooth", block: "start" });
});

$("watchCopyAllBtn").addEventListener("click", () => {
  const links = selectedResults.map((r) => r.ed2k).filter(Boolean);
  if (!links.length) {
    showToast("暂无 ed2k 链接", true);
    return;
  }
  copyText(links.join("\n"));
});

loadWatches();
setInterval(loadWatches, 8000);
