const $ = (id) => document.getElementById(id);
const tbody = $("tbody");
const btn = $("btn");
const toast = $("toast");
const resultsPanel = $("resultsPanel");
const PAGE_SIZE = 20;
const TABS_KEY = "p2psearch.tabs.v1";
const ACTIVE_TAB_KEY = "p2psearch.activeTab.v1";
const HISTORY_KEY = "p2psearch.history.v1";
const MAX_TABS = 8;
const MAX_TAB_RESULTS = 800;
const MAX_HISTORY = 15;
const LIVE_MAX_ROWS = 80;
const MAX_LIVE_RESULTS = 5000;

let toastTimer;
let searchDefaults = { wait: 25, limit: 0 };
let lastResults = [];
let currentPage = 1;
let offline115 = { enabled: false, configured: false, wp_path_id: "0", wp_path_name: "根目录" };
let liveActive = false;      // tbody currently holds streaming rows, not a page
let filterType = "all";
let filterMinSources = 0;
let filterSize = "all";
let filterExt = "";
let filterExclude = "";
let sortBy = "default";
let clusterEnabled = false;
let filterStrict = false;
const expandedClusters = new Set();
let filterTokenCache = { query: null, tokens: [] };

let tabs = [];
let activeTabId = null;
let searchHistory = [];
let saveTimer;

function setSearchModeValue(mode) {
  const input = $("searchMode");
  if (!input) return;
  input.value = mode || "smart";
  if (window.RexUI) window.RexUI.syncSelect(input);
}

/* ---------- tabs & history persistence ---------- */

function normalizeTab(t) {
  const jobId = String(t.jobId || "");
  let state = String(t.state || "");
  if ((state === "RUNNING" || state === "QUEUED") && !jobId) state = "STOPPED";
  return {
    id: String(t.id),
    query: String(t.query || ""),
    mode: String(t.mode || "smart"),
    results: Array.isArray(t.results) ? t.results : [],
    state,
    count: Number(t.count || 0),
    elapsed_ms: Number(t.elapsed_ms || 0),
    strategy: String(t.strategy || ""),
    diagnostics: t.diagnostics || null,
    error: String(t.error || ""),
    updatedAt: Number(t.updatedAt || Date.now()),
    jobId,
  };
}

function activeTab() {
  return tabs.find((t) => t.id === activeTabId) || null;
}

function loadTabs() {
  try {
    const raw = JSON.parse(localStorage.getItem(TABS_KEY) || "[]");
    if (Array.isArray(raw)) tabs = raw.filter((t) => t && t.id && t.query).map(normalizeTab);
  } catch {
    tabs = [];
  }
  if (tabs.length > MAX_TABS) tabs = tabs.slice(tabs.length - MAX_TABS);
  activeTabId = localStorage.getItem(ACTIVE_TAB_KEY) || (tabs[tabs.length - 1]?.id ?? null);
  if (!tabs.some((t) => t.id === activeTabId)) {
    activeTabId = tabs[tabs.length - 1]?.id ?? null;
  }
}

function saveTabsNow() {
  clearTimeout(saveTimer);
  try {
    const slim = tabs.map((t) => ({
      id: t.id,
      query: t.query,
      mode: t.mode,
      results: Array.isArray(t.results) ? t.results.slice(0, MAX_TAB_RESULTS) : [],
      state: t.state,
      count: t.count,
      elapsed_ms: t.elapsed_ms,
      strategy: t.strategy,
      diagnostics: t.diagnostics,
      error: t.error,
      updatedAt: t.updatedAt,
      jobId: t.jobId || "",
    }));
    localStorage.setItem(TABS_KEY, JSON.stringify(slim));
    if (activeTabId) localStorage.setItem(ACTIVE_TAB_KEY, activeTabId);
    else localStorage.removeItem(ACTIVE_TAB_KEY);
  } catch {
    /* localStorage quota or disabled */
  }
}

function saveTabsSoon() {
  clearTimeout(saveTimer);
  saveTimer = setTimeout(saveTabsNow, 400);
}

function loadHistory() {
  try {
    const raw = JSON.parse(localStorage.getItem(HISTORY_KEY) || "[]");
    if (Array.isArray(raw)) searchHistory = raw.filter((x) => typeof x === "string" && x.trim()).slice(0, MAX_HISTORY);
  } catch {
    searchHistory = [];
  }
}

function saveHistory() {
  try {
    localStorage.setItem(HISTORY_KEY, JSON.stringify(searchHistory.slice(0, MAX_HISTORY)));
  } catch {
    /* ignore */
  }
}

function pushHistory(q) {
  const query = String(q || "").trim();
  if (!query) return;
  searchHistory = [query, ...searchHistory.filter((x) => x !== query)].slice(0, MAX_HISTORY);
  saveHistory();
  renderHistory();
}

function renderHistory() {
  const row = $("historyRow");
  const list = $("historyList");
  if (!row || !list) return;
  if (searchHistory.length === 0) {
    row.hidden = true;
    list.innerHTML = "";
    return;
  }
  row.hidden = false;
  list.innerHTML = searchHistory
    .map((q) => `<button type="button" class="history-chip" data-history="${escapeHtml(q)}">${escapeHtml(q)}</button>`)
    .join("");
}

function renderTabs() {
  const el = $("searchTabs");
  if (!el) return;
  if (tabs.length === 0) {
    el.hidden = true;
    el.innerHTML = "";
    return;
  }
  el.hidden = false;
  el.innerHTML = tabs
    .map((t) => {
      const active = t.id === activeTabId;
      const count = Array.isArray(t.results) ? t.results.length : t.count || 0;
      const running = t.state === "RUNNING" || t.state === "QUEUED" ? " is-running" : "";
      return `<div class="search-tab${active ? " is-active" : ""}${running}" role="tab" aria-selected="${active}" data-tab="${escapeHtml(t.id)}">
        <span class="tab-query" title="${escapeHtml(t.query)}">${escapeHtml(t.query)}</span>
        <span class="tab-count">${count}</span>
        <button type="button" class="tab-close" data-close-tab="${escapeHtml(t.id)}" aria-label="关闭标签">×</button>
      </div>`;
    })
    .join("");
}

function restoreActiveTab() {
  const tab = activeTab();
  renderTabs();
  if (!tab) {
    syncSearchControls();
    return;
  }
  lastResults = tab.results || [];
  $("q").value = tab.query || "";
  setSearchModeValue(tab.mode || "smart");
  currentPage = 1;
  liveActive = false;
  expandedClusters.clear();
  if (lastResults.length > 0) renderPage();
  else if (tabIsBusy(tab)) {
    hideToolbar();
    tbody.innerHTML = skeletonRows(5);
  }
  syncSearchControls();
}

function renderTabEmpty(tab) {
  if (!tab) {
    renderInitialEmpty();
    return;
  }
  if (tab.error) {
    tbody.innerHTML = emptyState("搜索失败", tab.error);
    return;
  }
  if (tab.state && tab.state !== "RUNNING") {
    tbody.innerHTML = emptyState("没有匹配结果", `状态：${tab.state}。可换关键词、切换搜索模式，或到设置里检查服务器连接。`);
    return;
  }
  renderInitialEmpty();
}

function activateTab(id) {
  if (id === activeTabId) return;
  const tab = tabs.find((t) => t.id === id);
  if (!tab) return;
  activeTabId = id;
  lastResults = tab.results || [];
  $("q").value = tab.query || "";
  setSearchModeValue(tab.mode || "smart");
  currentPage = 1;
  liveActive = false;
  expandedClusters.clear();
  renderTabs();
  saveTabsNow();
  syncSearchControls();
  if (lastResults.length > 0) renderPage();
  else if (tabIsBusy(tab)) {
    hideToolbar();
    tbody.innerHTML = skeletonRows(5);
  } else {
    hideToolbar();
    renderTabEmpty(tab);
  }
}

function closeTab(id) {
  const idx = tabs.findIndex((t) => t.id === id);
  if (idx < 0) return;
  const closing = tabs[idx];
  cancelTabJob(closing);
  tabs.splice(idx, 1);
  if (activeTabId === id) {
    const next = tabs[Math.min(idx, tabs.length - 1)] || null;
    activeTabId = next ? next.id : null;
    if (next) {
      lastResults = next.results || [];
      $("q").value = next.query || "";
      setSearchModeValue(next.mode || "smart");
      currentPage = 1;
      liveActive = false;
      expandedClusters.clear();
      if (lastResults.length > 0) renderPage();
      else {
        hideToolbar();
        renderTabEmpty(next);
      }
    } else {
      lastResults = [];
      currentPage = 1;
      liveActive = false;
      hideToolbar();
      renderInitialEmpty();
    }
  }
  syncSearchControls();
  renderTabs();
  saveTabsNow();
}

/* ---------- result filtering, sorting & clustering ---------- */

function fileExt(r) {
  const ext = String(r.extension || "").toLowerCase().replace(/^\./, "");
  if (ext) return ext;
  const name = String(r.filename || "").toLowerCase();
  const i = name.lastIndexOf(".");
  return i >= 0 ? name.slice(i + 1) : "";
}

function normalizeForFilter(s) {
  return String(s || "").toLowerCase().replace(/[^a-z0-9\u4e00-\u9fff]+/g, "");
}

function activeQueryTokens() {
  const query = String(activeTab()?.query || $("q").value || "");
  if (filterTokenCache.query === query) return filterTokenCache.tokens;
  const tokens = query
    .split(/[\s,;，、；|｜/\\"'()（）[\]{}]+/)
    .map(normalizeForFilter)
    .filter(Boolean);
  filterTokenCache = { query, tokens: [...new Set(tokens)] };
  return filterTokenCache.tokens;
}

function matchesFilters(r) {
  if (filterStrict) {
    const tokens = activeQueryTokens();
    if (tokens.length) {
      const name = normalizeForFilter(r.filename);
      if (!tokens.every((t) => name.includes(t))) return false;
    }
  }
  if (filterMinSources > 0 && (r.sources || 0) < filterMinSources) return false;
  if (filterSize !== "all") {
    const size = Number(r.size) || 0;
    if (filterSize === "lt100" && !(size > 0 && size < 100 * 1024 * 1024)) return false;
    if (filterSize === "100to1g" && !(size >= 100 * 1024 * 1024 && size < 1024 * 1024 * 1024)) return false;
    if (filterSize === "1gto4g" && !(size >= 1024 * 1024 * 1024 && size < 4 * 1024 * 1024 * 1024)) return false;
    if (filterSize === "gt4g" && !(size >= 4 * 1024 * 1024 * 1024)) return false;
  }
  if (filterExt) {
    const wanted = filterExt
      .toLowerCase()
      .split(/[,\s]+/)
      .map((s) => s.replace(/^\./, ""))
      .filter(Boolean);
    if (wanted.length && !wanted.includes(fileExt(r))) return false;
  }
  if (filterExclude) {
    const words = filterExclude.toLowerCase().split(/[,\s]+/).filter(Boolean);
    const name = String(r.filename || "").toLowerCase();
    if (words.some((w) => name.includes(w))) return false;
  }
  if (filterType === "all") return true;
  const ext = fileExt(r);
  if (filterType === "video") {
    return /^(mkv|mp4|avi|rmvb|wmv|flv|mov|ts|m2ts|mpg|mpeg|vob)$/.test(ext);
  }
  if (filterType === "archive") {
    return /^(zip|rar|7z|tar|gz|bz2|iso|torrent)$/.test(ext);
  }
  if (filterType === "doc") {
    return /^(pdf|doc|docx|xls|xlsx|ppt|pptx|txt|epub|mobi)$/.test(ext);
  }
  return true;
}

function baseFiltered() {
  return lastResults.filter(matchesFilters);
}

function sortedResults(rows) {
  const arr = rows.slice();
  switch (sortBy) {
    case "sources":
      arr.sort((a, b) => (b.sources || 0) - (a.sources || 0) || (b.complete_sources || 0) - (a.complete_sources || 0));
      break;
    case "complete":
      arr.sort((a, b) => (b.complete_sources || 0) - (a.complete_sources || 0) || (b.sources || 0) - (a.sources || 0));
      break;
    case "sizeDesc":
      arr.sort((a, b) => (b.size || 0) - (a.size || 0));
      break;
    case "sizeAsc":
      arr.sort((a, b) => (a.size || 0) - (b.size || 0));
      break;
    case "name":
      arr.sort((a, b) => String(a.filename || "").localeCompare(String(b.filename || ""), "zh-CN"));
      break;
    default:
      break;
  }
  return arr;
}

function clusterKeyFor(name) {
  let s = String(name || "").toLowerCase();
  s = s.replace(/\.[a-z0-9]{2,6}$/, "");
  return s.replace(/[^a-z0-9\u4e00-\u9fff]+/g, "");
}

function buildDisplayRows() {
  const rows = sortedResults(baseFiltered());
  if (!clusterEnabled) {
    return rows.map((item) => ({
      item,
      clusterKey: "",
      clusterSize: 1,
      variants: [item],
      isChild: false,
      isRep: true,
    }));
  }
  const groups = new Map();
  const order = [];
  for (const r of rows) {
    const key = clusterKeyFor(r.filename) || r.hash || r.filename || "";
    if (!groups.has(key)) {
      groups.set(key, []);
      order.push(key);
    }
    groups.get(key).push(r);
  }
  const out = [];
  for (const key of order) {
    const items = groups.get(key);
    if (items.length === 1) {
      out.push({ item: items[0], clusterKey: key, clusterSize: 1, variants: items, isChild: false, isRep: true });
      continue;
    }
    const sorted = items.slice().sort((a, b) =>
      (b.sources || 0) - (a.sources || 0) ||
      (b.complete_sources || 0) - (a.complete_sources || 0) ||
      (b.size || 0) - (a.size || 0)
    );
    const rep = sorted[0];
    if (expandedClusters.has(key)) {
      for (const it of sorted) {
        out.push({ item: it, clusterKey: key, clusterSize: items.length, variants: sorted, isChild: it !== rep, isRep: it === rep });
      }
    } else {
      out.push({ item: rep, clusterKey: key, clusterSize: items.length, variants: sorted, isChild: false, isRep: true });
    }
  }
  return out;
}

function pageCount(display) {
  const n = (display || buildDisplayRows()).length;
  return Math.max(1, Math.ceil(n / PAGE_SIZE));
}

/* ---------- rendering ---------- */

function showToast(msg, isError) {
  toast.textContent = msg;
  toast.classList.toggle("error", !!isError);
  toast.classList.add("show");
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => toast.classList.remove("show"), 1800);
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

function escapeHtml(s) {
  return String(s)
    .replaceAll("&", "&amp;")
    .replaceAll("<", "&lt;")
    .replaceAll(">", "&gt;")
    .replaceAll('"', "&quot;");
}

function emptyState(title, detail, extraHtml) {
  const extra = extraHtml ? `<div class="empty-actions">${extraHtml}</div>` : "";
  return `<tr><td colspan="5" class="empty-cell"><div class="empty-state"><strong>${escapeHtml(title)}</strong><span>${escapeHtml(detail)}</span>${extra}</div></td></tr>`;
}

function skeletonRows(n = 5) {
  return Array.from({ length: n }, () => `
    <tr class="skeleton-row result-row" aria-hidden="true">
      <td class="name">
        <span class="skel w-name"></span>
        <span class="row-meta"><span class="skel w-sm"></span><span class="skel w-src"></span></span>
      </td>
      <td class="num desk-only"><span class="skel w-sm"></span></td>
      <td class="num desk-only"><span class="skel w-sm"></span></td>
      <td class="source desk-only"><span class="skel w-src"></span></td>
      <td class="actions"><span class="skel w-btn"></span></td>
    </tr>`).join("");
}

function hideToolbar() {
  $("resultsToolbar").hidden = true;
  $("resultsCount").classList.remove("is-live");
  const panel = $("filtersPanel");
  if (panel) panel.hidden = true;
  const toggle = $("filterToggleBtn");
  if (toggle) toggle.setAttribute("aria-expanded", "false");
}

function activeFilterCount() {
  let n = 0;
  if (filterType !== "all") n++;
  if (filterMinSources > 0) n++;
  if (filterSize !== "all") n++;
  if (sortBy !== "default") n++;
  if (filterExt) n++;
  if (filterExclude) n++;
  if (clusterEnabled) n++;
  if (filterStrict) n++;
  return n;
}

function updateFilterBadge() {
  const badge = $("filterBadge");
  const toggle = $("filterToggleBtn");
  if (!badge || !toggle) return;
  const n = activeFilterCount();
  badge.hidden = n === 0;
  badge.textContent = String(n);
  toggle.classList.toggle("has-filters", n > 0);
}

function setToolbarVisible(show) {
  $("resultsToolbar").hidden = !show;
}

function renderPager(into, page, totalPages) {
  if (totalPages <= 1) {
    into.innerHTML = "";
    return;
  }
  const buttons = [];
  buttons.push(
    `<button type="button" class="pager-btn" data-page="${page - 1}" ${page <= 1 ? "disabled" : ""}>上一页</button>`
  );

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
    buttons.push(
      `<button type="button" class="pager-btn" data-page="${totalPages}">${totalPages}</button>`
    );
  }

  buttons.push(
    `<button type="button" class="pager-btn" data-page="${page + 1}" ${page >= totalPages ? "disabled" : ""}>下一页</button>`
  );
  into.innerHTML = buttons.join("");
}

function updateToolbar(displayArg) {
  const all = lastResults.length;
  if (all === 0) {
    hideToolbar();
    return;
  }
  const display = displayArg || buildDisplayRows();
  const total = display.length;
  const totalPages = pageCount(display);
  if (currentPage > totalPages) currentPage = totalPages;
  if (currentPage < 1) currentPage = 1;

  const from = total === 0 ? 0 : (currentPage - 1) * PAGE_SIZE + 1;
  const to = Math.min(currentPage * PAGE_SIZE, total);
  let label =
    totalPages > 1
      ? `显示 ${total} 条 · 第 ${from}–${to} 条 · 第 ${currentPage}/${totalPages} 页`
      : `显示 ${total} 条`;
  if (total !== all) label += `（共 ${all}）`;
  if (offline115.configured) {
    label += ` · 115 → ${folderShortName(offline115)}`;
  }

  $("resultsCount").classList.remove("is-live");
  $("resultsCount").textContent = label;
  renderPager($("pager"), currentPage, totalPages);
  setToolbarVisible(true);
}

const PHASE_LABEL = {
  "server": "服务器",
  "kad": "KAD",
  "server+kad": "服务器 + KAD",
  "settling": "收敛",
  "enrich": "补搜",
};

// showLiveProgress renders the in-flight status in the same toolbar the
// finished result count uses, so nothing jumps when the search completes.
function showLiveProgress(p) {
  const n = p.count ?? lastResults.length;
  if (n === 0) return;
  const el = $("resultsCount");
  el.classList.add("is-live");
  $("pager").innerHTML = "";
  const phase = PHASE_LABEL[p.phase] || "检索";
  const secs = ((p.elapsed_ms || 0) / 1000).toFixed(1);
  const hasNew = Array.isArray(p.delta) && p.delta.length > 0;
  let liveNote;
  if (p.phase === "enrich") {
    liveNote = hasNew ? "继续补搜中" : "补搜中 · 暂无新增";
  } else {
    liveNote = hasNew ? "持续搜索中" : "等待更多 · 暂无新增";
  }
  el.textContent = `${phase} · 已找到 ${n} 条 · ${secs}s · ${liveNote}`;
  setToolbarVisible(true);
}

// appendLiveRows adds only the newly arrived hits, so the table grows without
// re-rendering (and without a flicker) while the search is running.
function appendLiveRows(delta) {
  if (!delta || delta.length === 0) return;
  const wasLive = liveActive;
  const start = lastResults.length;
  for (let i = 0; i < delta.length && lastResults.length < MAX_LIVE_RESULTS; i++) {
    lastResults.push(delta[i]);
  }
  if (!wasLive) {
    liveActive = true;
    const preview = lastResults.slice(0, LIVE_MAX_ROWS);
    tbody.innerHTML = preview.map((r, i) => rowHtml(r, i, true)).join("");
    return;
  }
  if (start >= LIVE_MAX_ROWS) return;
  const chunk = delta.slice(0, LIVE_MAX_ROWS - start);
  if (chunk.length === 0) return;
  tbody.insertAdjacentHTML(
    "beforeend",
    chunk.map((r, i) => rowHtml(r, start + i, true)).join("")
  );
}

function folderShortName(st) {
  const full = String(st?.wp_path_name || "").trim();
  if (!full) {
    return st?.wp_path_id === "0" || !st?.wp_path_id ? "根目录" : "文件夹";
  }
  const parts = full.split(/\s*\/\s*/).filter(Boolean);
  return parts[parts.length - 1] || full;
}

function canOffline() {
  return !!(offline115.enabled && offline115.configured);
}

function rowHtml(r, absIndex, live, entry) {
  const src = String(r.source || "server").toLowerCase();
  const srcLabel = src === "both" ? "server+kad" : src;
  const offlineBtn = canOffline()
    ? `<button type="button" class="ghost offline-btn" data-offline="${absIndex}">转存 115</button>`
    : "";
  const name = String(r.filename || "");
  const size = formatSize(r.size);
  const sources = `${r.sources ?? 0}${r.complete_sources ? " / " + r.complete_sources : ""}`;
  const clusterSize = entry?.clusterSize || 1;
  const clusterBadge =
    clusterSize > 1
      ? `<span class="cluster-badge" title="相似文件名共 ${clusterSize} 个">相似 ×${clusterSize}</span>`
      : "";
  const expanded = entry && clusterSize > 1 && expandedClusters.has(entry.clusterKey);
  const clusterBtn =
    clusterSize > 1 && !entry.isChild
      ? `<button type="button" class="ghost cluster-toggle" data-cluster="${escapeHtml(entry.clusterKey)}">${expanded ? "收起" : `展开 +${clusterSize - 1}`}</button>`
      : "";
  const rowClass = `result-row${live ? " live-in" : ""}${entry?.isChild ? " cluster-child" : ""}`;
  return `
    <tr class="${rowClass}">
      <td class="name">
        <span class="name-text" title="${escapeHtml(name)}">${escapeHtml(name)}</span>
        <span class="row-meta">
          <span class="row-meta-size">${escapeHtml(size)}</span>
          <span class="row-meta-sep" aria-hidden="true">·</span>
          <span class="row-meta-sources">${escapeHtml(sources)} 源</span>
          <span class="src-badge src-${escapeHtml(src)}">${escapeHtml(srcLabel)}</span>
          ${clusterBadge}
        </span>
      </td>
      <td class="num desk-only">${escapeHtml(size)}</td>
      <td class="num desk-only">${escapeHtml(sources)}</td>
      <td class="source desk-only"><span class="src-badge src-${escapeHtml(src)}">${escapeHtml(srcLabel)}</span></td>
      <td class="actions">
        ${clusterBtn}
        <button type="button" class="ghost copy-btn" data-i="${absIndex}">复制 ed2k</button>
        ${offlineBtn}
      </td>
    </tr>`;
}

function renderPage() {
  if (lastResults.length === 0) {
    hideToolbar();
    return;
  }
  const display = buildDisplayRows();
  if (display.length === 0) {
    tbody.innerHTML = emptyState("没有匹配过滤条件", "可切换「全部类型」或放宽过滤条件。");
    updateToolbar(display);
    return;
  }
  const totalPages = pageCount(display);
  if (currentPage > totalPages) currentPage = totalPages;
  const start = (currentPage - 1) * PAGE_SIZE;
  const slice = display.slice(start, start + PAGE_SIZE);
  tbody.innerHTML = slice
    .map((entry) => {
      const absIndex = lastResults.indexOf(entry.item);
      return rowHtml(entry.item, absIndex >= 0 ? absIndex : 0, false, entry);
    })
    .join("");
  updateToolbar(display);
}

function applyResultFilters() {
  filterType = $("filterType")?.value || "all";
  filterMinSources = Number($("filterMinSources")?.value || 0) || 0;
  filterSize = $("filterSize")?.value || "all";
  sortBy = $("sortBy")?.value || "default";
  filterExt = $("filterExt")?.value.trim() || "";
  filterExclude = $("filterExclude")?.value.trim() || "";
  clusterEnabled = !!$("clusterToggle")?.checked;
  filterStrict = !!$("filterStrict")?.checked;
  currentPage = 1;
  expandedClusters.clear();
  updateFilterBadge();
  if (!liveActive && lastResults.length > 0) renderPage();
}

$("filterToggleBtn").addEventListener("click", () => {
  const panel = $("filtersPanel");
  const toggle = $("filterToggleBtn");
  if (!panel || !toggle) return;
  const open = panel.hidden;
  panel.hidden = !open;
  toggle.setAttribute("aria-expanded", open ? "true" : "false");
});

$("resetFiltersBtn").addEventListener("click", () => {
  const setSelect = (id, value) => {
    const input = $(id);
    if (!input) return;
    input.value = value;
    if (window.RexUI) window.RexUI.syncSelect(input);
  };
  setSelect("filterType", "all");
  setSelect("filterMinSources", "0");
  setSelect("filterSize", "all");
  setSelect("sortBy", "default");
  const ext = $("filterExt");
  if (ext) ext.value = "";
  const exclude = $("filterExclude");
  if (exclude) exclude.value = "";
  const cluster = $("clusterToggle");
  if (cluster) cluster.checked = false;
  const strict = $("filterStrict");
  if (strict) strict.checked = false;
  applyResultFilters();
});

$("filterType").addEventListener("change", applyResultFilters);
$("filterMinSources").addEventListener("change", applyResultFilters);
$("filterSize").addEventListener("change", applyResultFilters);
$("sortBy").addEventListener("change", applyResultFilters);
$("clusterToggle").addEventListener("change", applyResultFilters);
$("filterStrict").addEventListener("change", applyResultFilters);

let filterTextTimer;
function onFilterTextInput() {
  clearTimeout(filterTextTimer);
  filterTextTimer = setTimeout(applyResultFilters, 250);
}
$("filterExt").addEventListener("input", onFilterTextInput);
$("filterExclude").addEventListener("input", onFilterTextInput);

// One delegated listener survives every re-render, so streaming updates do not
// have to re-bind buttons on each appended row.
tbody.addEventListener("click", (e) => {
  const clusterEl = e.target.closest("button[data-cluster]");
  if (clusterEl) {
    const key = clusterEl.dataset.cluster;
    if (expandedClusters.has(key)) expandedClusters.delete(key);
    else expandedClusters.add(key);
    if (!liveActive) renderPage();
    return;
  }
  const copyEl = e.target.closest("button[data-i]");
  if (copyEl) {
    const item = lastResults[Number(copyEl.dataset.i)];
    if (item?.ed2k) copyText(item.ed2k, copyEl);
    else showToast("无有效 ed2k 链接", true);
    return;
  }
  const offEl = e.target.closest("button[data-offline]");
  if (offEl) {
    const item = lastResults[Number(offEl.dataset.offline)];
    if (item?.ed2k) pushOffline([item.ed2k], offEl);
    else showToast("无有效 ed2k 链接", true);
  }
});

function goToPage(page) {
  const totalPages = pageCount();
  const next = Math.min(totalPages, Math.max(1, page));
  if (next === currentPage) return;
  currentPage = next;
  renderPage();
  resultsPanel.scrollIntoView({ behavior: "smooth", block: "start" });
}

function onPagerClick(e) {
  const btnEl = e.target.closest("[data-page]");
  if (!btnEl || btnEl.disabled) return;
  goToPage(Number(btnEl.dataset.page));
}

$("pager").addEventListener("click", onPagerClick);

/* ---------- tabs & history events ---------- */

$("searchTabs").addEventListener("click", (e) => {
  const closeEl = e.target.closest("[data-close-tab]");
  if (closeEl) {
    closeTab(closeEl.dataset.closeTab);
    return;
  }
  const tabEl = e.target.closest("[data-tab]");
  if (tabEl) activateTab(tabEl.dataset.tab);
});

$("historyList").addEventListener("click", (e) => {
  const chip = e.target.closest("[data-history]");
  if (!chip) return;
  const q = chip.dataset.history;
  $("q").value = q;
  startSearch(q, $("searchMode").value || "smart");
});

$("clearHistoryBtn").addEventListener("click", () => {
  searchHistory = [];
  saveHistory();
  renderHistory();
  showToast("已清空搜索历史");
});

/* ---------- 115 offline ---------- */

async function loadOffline115() {
  try {
    const res = await fetch("/api/115/status");
    if (!res.ok) return;
    offline115 = await res.json();
  } catch {
    offline115 = { enabled: false, configured: false, wp_path_id: "0", wp_path_name: "根目录" };
  }
}

async function pushOffline(urls, button) {
  if (!canOffline()) {
    showOfflineResult(false, "请先在设置中配置 115 网盘");
    return;
  }
  const prev = button ? button.textContent : "";
  if (button) {
    button.disabled = true;
    button.textContent = "转存中…";
  }
  try {
    const res = await fetch("/api/115/offline", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ urls }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || res.statusText);
    const okN = data.ok_count ?? 0;
    const total = data.count ?? urls.length;
    if (okN > 0) {
      const msg =
        okN === total
          ? "已加入 115 离线任务。"
          : `部分成功：${okN}/${total} 已加入离线任务。`;
      showOfflineResult(true, msg);
      if (button) {
        button.classList.add("copied");
        button.textContent = "已转存";
      }
    } else {
      const msg = data.results?.[0]?.message || "转存失败，请检查 Cookie 或配额。";
      showOfflineResult(false, msg);
      if (button) button.textContent = prev;
    }
  } catch (err) {
    showOfflineResult(false, err.message || String(err));
    if (button) button.textContent = prev;
  } finally {
    if (button) {
      button.disabled = false;
      if (button.textContent === "转存中…") button.textContent = prev;
      setTimeout(() => {
        if (button.classList.contains("copied")) {
          button.classList.remove("copied");
          button.textContent = prev || "转存 115";
        }
      }, 1400);
    }
  }
}

function showOfflineResult(ok, message) {
  const dialog = $("offlineDialog");
  const title = $("offlineDialogTitle");
  const msg = $("offlineDialogMsg");
  dialog.classList.toggle("is-ok", !!ok);
  dialog.classList.toggle("is-error", !ok);
  title.textContent = ok ? "转存成功" : "转存失败";
  msg.textContent = message || (ok ? "已加入 115 离线任务。" : "请稍后重试。");
  if (!dialog.open) dialog.showModal();
}

$("offlineDialogOk").addEventListener("click", () => {
  const dialog = $("offlineDialog");
  if (dialog.open) dialog.close();
});

$("offlineDialog").addEventListener("click", (e) => {
  if (e.target === $("offlineDialog")) $("offlineDialog").close();
});

/* ---------- diagnostics ---------- */

async function loadDiagnostics() {
  const body = $("diagBody");
  if (body) body.innerHTML = `<p class="diag-loading">加载中…</p>`;
  try {
    const res = await fetch("/api/diagnostics");
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || res.statusText);
    renderDiagnostics(data);
  } catch (err) {
    if (body) body.innerHTML = `<p class="diag-error">诊断失败：${escapeHtml(err.message || String(err))}</p>`;
  }
}

function renderDiagnostics(data) {
  const st = data.status || {};
  const ls = data.last_search;
  const servers = Array.isArray(st.servers_detail) ? st.servers_detail : [];
  let html = "";

  html += `<section class="diag-section"><h3>网络</h3><div class="diag-grid">
    <div><span>就绪</span><strong>${st.ready ? "是" : "否"}</strong></div>
    <div><span>High / Low ID</span><strong>${st.id_class === "HIGH_ID" ? "High ID" : st.id_class === "LOW_ID" ? "Low ID" : "未知"}${st.client_id ? ` (${st.client_id})` : ""}</strong></div>
    <div><span>TCP / UDP 端口</span><strong>${st.tcp_port ?? "-"} / ${st.udp_port ?? "-"}</strong></div>
    <div><span>已连服务器</span><strong>${st.connected_count ?? 0} / ${st.configured_count ?? 0}</strong></div>
    <div><span>KAD 节点</span><strong>${st.dht_enabled ? (st.dht_nodes ?? 0) : "关闭"}</strong></div>
    <div><span>代理</span><strong>${st.proxy ? escapeHtml(st.proxy) : "直连"}</strong></div>
  </div></section>`;

  html += `<section class="diag-section"><h3>服务器状态（${servers.length}）</h3>`;
  if (!servers.length) {
    html += `<p class="diag-empty">暂无已连接的服务器。</p>`;
  } else {
    html += `<div class="diag-table-wrap"><table class="diag-table"><thead><tr><th>地址</th><th>名称</th><th>ID</th><th>用户</th><th>文件</th><th>UDP</th></tr></thead><tbody>${servers
      .map(
        (s) => `<tr><td class="mono">${escapeHtml(s.address || "-")}</td><td>${escapeHtml(s.name || "-")}</td><td>${escapeHtml(s.id_class || "-")}</td><td>${s.users ?? "-"}</td><td>${s.files ?? "-"}</td><td>${s.udp_stats_valid ? `${s.udp_users ?? 0} / ${s.udp_files ?? 0}` : "-"}</td></tr>`
      )
      .join("")}</tbody></table></div>`;
  }
  html += `</section>`;

  html += `<section class="diag-section"><h3>最近一次搜索</h3>`;
  if (!ls) {
    html += `<p class="diag-empty">本次运行还没有搜索记录。</p>`;
  } else {
    const d = ls.diagnostics || {};
    const hits = d.server_hits ? Object.entries(d.server_hits) : [];
    html += `<div class="diag-grid">
      <div><span>关键词</span><strong>${escapeHtml(ls.query || "-")}</strong></div>
      <div><span>模式 / 范围</span><strong>${escapeHtml(ls.mode || "-")} / ${escapeHtml(d.scope || "-")}</strong></div>
      <div><span>状态 / 条数</span><strong>${escapeHtml(ls.state || "-")} · ${ls.count ?? 0} 条</strong></div>
      <div><span>耗时</span><strong>${((ls.elapsed_ms || 0) / 1000).toFixed(1)}s</strong></div>
      <div><span>补搜轮次</span><strong>${d.enrich_passes ?? 0}${Array.isArray(d.charsets) && d.charsets.length ? " · " + escapeHtml(d.charsets.join("/")) : ""}</strong></div>
      <div><span>结果来源</span><strong>服务器 ${d.server_results ?? 0} · KAD ${d.kad_results ?? 0} · 双源 ${d.both_results ?? 0}</strong></div>
      <div><span>Global UDP</span><strong>${d.global_targets ?? 0} 目标 · 原始 ${d.global_hits ?? 0} 条</strong></div>
      <div><span>KAD 节点</span><strong>${d.kad_nodes ?? 0}</strong></div>
    </div>`;
    if (hits.length) {
      html += `<h4>各服务器原始返回</h4><div class="diag-table-wrap"><table class="diag-table"><thead><tr><th>服务器</th><th>原始条数</th></tr></thead><tbody>${hits
        .map(([addr, n]) => `<tr><td class="mono">${escapeHtml(addr)}</td><td>${n}</td></tr>`)
        .join("")}</tbody></table></div>`;
    }
    if (ls.error) html += `<p class="diag-error">${escapeHtml(ls.error)}</p>`;
  }
  html += `</section>`;

  const body = $("diagBody");
  if (body) body.innerHTML = html;
}

function openDiagnostics() {
  const dialog = $("diagDialog");
  if (!dialog.open) dialog.showModal();
  loadDiagnostics();
}

$("diagBtn").addEventListener("click", openDiagnostics);
$("diagRefreshBtn").addEventListener("click", loadDiagnostics);
$("diagCloseBtn").addEventListener("click", () => {
  const dialog = $("diagDialog");
  if (dialog.open) dialog.close();
});
$("diagDialog").addEventListener("click", (e) => {
  if (e.target === $("diagDialog")) $("diagDialog").close();
});

/* ---------- watch quick add ---------- */

$("watchBtn").addEventListener("click", async () => {
  const query = $("q").value.trim();
  if (!query) {
    showToast("先输入关键词", true);
    return;
  }
  const mode = $("searchMode").value || "smart";
  const btnEl = $("watchBtn");
  btnEl.disabled = true;
  try {
    const res = await fetch("/api/watch", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ query, mode, interval_sec: 300 }),
    });
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || res.statusText);
    showToast("已加入关注，后台每 5 分钟补搜");
    btnEl.textContent = "已关注";
    setTimeout(() => {
      btnEl.textContent = "关注此词";
    }, 1500);
  } catch (err) {
    showToast(err.message || "加入关注失败", true);
  } finally {
    btnEl.disabled = false;
  }
});

/* ---------- config & status ---------- */

async function loadDefaults() {
  try {
    const res = await fetch("/api/config");
    if (!res.ok) return;
    const cfg = await res.json();
    if (cfg.default_wait_sec > 0) {
      searchDefaults.wait = Math.min(cfg.default_wait_sec, 30);
    }
    if (typeof cfg.default_limit === "number") searchDefaults.limit = cfg.default_limit;
    if (cfg.offline_115) offline115 = cfg.offline_115;
  } catch {
    /* keep defaults */
  }
  await loadOffline115();
}

function renderInitialEmpty() {
  const tip = "输入关键词后，会在已连接的 ED2K 服务器与 KAD 中查询。";
  const extra = canOffline()
    ? ""
    : `<a class="ghost empty-link" href="/settings">配置 115 一键离线转存</a>`;
  tbody.innerHTML = emptyState("还没有结果", tip, extra);
}

async function refreshStatus() {
  try {
    const res = await fetch("/api/status");
    const data = await res.json();
    const ok = !!data.ready;
    const searching = !!data.searching;
    $("readyDot").classList.toggle("ok", ok && !searching);
    $("readyDot").classList.toggle("searching", searching);
    $("readyText").textContent = ok ? (searching ? "搜索中" : "就绪") : "未就绪";
    $("brandSignal").classList.toggle("live", ok);
    $("dhtNodes").textContent = data.dht_enabled ? (data.dht_nodes ?? 0) : "关闭";
    $("serverCount").textContent = data.connected_count ?? "-";
    const idEl = $("idClass");
    if (idEl) {
      const cls = data.id_class || "";
      idEl.textContent = cls === "HIGH_ID" ? "High" : cls === "LOW_ID" ? "Low" : "-";
      idEl.title = cls ? `${cls}${data.client_id ? " · " + data.client_id : ""}` : "";
    }
  } catch {
    $("readyDot").classList.remove("ok", "searching");
    $("readyText").textContent = "无法连接";
    $("brandSignal").classList.remove("live");
  }
}

async function copyText(text, button) {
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
  if (button) {
    const prev = button.textContent;
    button.classList.add("copied");
    button.textContent = "已复制";
    setTimeout(() => {
      button.classList.remove("copied");
      button.textContent = prev;
    }, 1200);
  }
}

function renderResults(data) {
  liveActive = false;
  lastResults = Array.isArray(data.results) ? data.results : lastResults;
  currentPage = 1;
  expandedClusters.clear();
  if (lastResults.length === 0) {
    hideToolbar();
    const running = String(data.state || "").toUpperCase() === "RUNNING";
    const detail = running
      ? "搜索超时结束时仍在进行，暂未收到结果。可再搜一次，或到设置里加大「默认等待」。"
      : `状态：${data.state || "-"}。可换关键词，或到设置里检查服务器连接。`;
    const extra = canOffline()
      ? ""
      : `<a class="ghost empty-link" href="/settings">配置 115 一键离线转存</a>`;
    tbody.innerHTML = emptyState("没有匹配结果", detail, extra);
    return;
  }
  renderPage();
}

function tabIsBusy(tab) {
  return !!tab && (tab.state === "QUEUED" || tab.state === "RUNNING");
}

function syncSearchControls() {
  const tab = activeTab();
  const busy = tabIsBusy(tab);
  btn.disabled = false;
  if (busy) btn.setAttribute("aria-busy", "true");
  else btn.removeAttribute("aria-busy");
  btn.textContent = busy ? "新搜索" : "搜索";
  const stopBtn = $("stopBtn");
  if (stopBtn) {
    stopBtn.hidden = !busy;
    stopBtn.disabled = false;
    stopBtn.textContent = "停止";
  }
  resultsPanel.setAttribute("aria-busy", busy ? "true" : "false");
}

function cancelTabJob(tab) {
  if (!tab) return;
  if (tab._ctrl) {
    try {
      tab._ctrl.abort();
    } catch {
      /* ignore */
    }
    tab._ctrl = null;
  }
  const id = tab.jobId;
  tab.jobId = "";
  if (id && tabIsBusy(tab)) {
    fetch(`/api/search/jobs/${encodeURIComponent(id)}/cancel`, { method: "POST" }).catch(() => {});
  }
}

$("stopBtn").addEventListener("click", async () => {
  const tab = activeTab();
  if (!tab || !tabIsBusy(tab)) return;
  tab.stopRequested = true;
  const stopBtn = $("stopBtn");
  if (stopBtn) {
    stopBtn.disabled = true;
    stopBtn.textContent = "停止中…";
  }
  try {
    if (tab.jobId) {
      const res = await fetch(`/api/search/jobs/${encodeURIComponent(tab.jobId)}/cancel`, { method: "POST" });
      if (!res.ok) throw new Error("cancel failed");
    } else if (tab._ctrl) {
      tab._ctrl.abort();
      if (tabs.includes(tab) && tab.stopRequested) finalizeStoppedTab(tab);
    }
  } catch {
    if (tab._ctrl) tab._ctrl.abort();
    if (tabs.includes(tab) && tab.stopRequested) finalizeStoppedTab(tab);
  }
});

function parseSSEFrame(raw) {
  let event = "message";
  const dataLines = [];
  for (const line of raw.split(/\r?\n/)) {
    if (line === "" || line.startsWith(":")) continue; // blank line or comment
    if (line.startsWith("event:")) event = line.slice(6).trim();
    else if (line.startsWith("data:")) dataLines.push(line.slice(5).replace(/^ /, ""));
  }
  if (dataLines.length === 0) return null;
  const text = dataLines.join("\n");
  let data = text;
  try {
    data = JSON.parse(text);
  } catch {
    /* leave as raw text */
  }
  return { event, data };
}

// Frames are separated by a blank line. Matching the separator directly (rather
// than normalising line endings chunk by chunk) keeps a "\r\n\r\n" that TCP
// split across two reads from being missed.
const SSE_FRAME_SEP = /\r?\n\r?\n/;

// readJobStream subscribes to a search job's SSE stream and dispatches each
// frame. Returns true when a terminal (done/error) event was seen.
async function readJobStream(jobId, signal, onEvent) {
  const res = await fetch(`/api/search/jobs/${encodeURIComponent(jobId)}/stream`, {
    headers: { Accept: "text/event-stream" },
    signal,
  });
  if (!res.ok) {
    let msg = `${res.status} ${res.statusText}`;
    try {
      const d = await res.json();
      if (d.error) msg = d.error;
    } catch {
      /* non-JSON error body */
    }
    const err = new Error(msg);
    err.status = res.status;
    throw err;
  }
  if (!res.body || typeof res.body.getReader !== "function") {
    // Fallback for browsers without streaming fetch.
    const r = await fetch(`/api/search/jobs/${encodeURIComponent(jobId)}`, { signal });
    const d = await r.json();
    if (!r.ok) {
      const err = new Error(d.error || `${r.status} ${r.statusText}`);
      err.status = r.status;
      throw err;
    }
    if (d.status === "failed") {
      onEvent("error", { status: d.status, error: d.error || "搜索失败" });
    } else {
      const rr = await fetch(`/api/search/jobs/${encodeURIComponent(jobId)}/results`, { signal });
      const results = await rr.json();
      onEvent("done", {
        job_id: jobId,
        status: d.status,
        response: {
          query: d.query,
          mode: d.mode,
          state: d.status === "canceled" ? "STOPPED" : "FINISHED",
          count: results.count ?? (results.results || []).length,
          limit: d.limit,
          elapsed_ms: d.elapsed_ms,
          results: results.results || [],
          strategy: d.strategy,
          diagnostics: d.diagnostics,
          error: d.error || "",
        },
      });
    }
    return true;
  }

  const reader = res.body.getReader();
  const decoder = new TextDecoder();
  let buf = "";
  let finished = false;
  const handle = (raw) => {
    const frame = parseSSEFrame(raw);
    if (!frame) return;
    if (frame.event === "open" || frame.event === "progress") {
      onEvent(frame.event, frame.data);
    } else if (frame.event === "done") {
      finished = true;
      onEvent("done", frame.data);
    } else if (frame.event === "error") {
      finished = true;
      onEvent("error", frame.data);
    }
  };
  while (true) {
    const { value, done } = await reader.read();
    if (done) break;
    buf += decoder.decode(value, { stream: true });
    let m;
    while ((m = SSE_FRAME_SEP.exec(buf)) !== null) {
      handle(buf.slice(0, m.index));
      buf = buf.slice(m.index + m[0].length);
    }
  }
  if (buf.trim()) handle(buf);
  return finished;
}

function applyJobDone(tab, data) {
  const resp = data?.response || data || {};
  const results = Array.isArray(resp.results) ? resp.results : tab.results || [];
  const stoppedByUser = !!tab.stopRequested || data?.status === "canceled";
  tab.stopRequested = false;
  tab.jobId = "";
  tab._ctrl = null;
  tab.results = results;
  tab.state = resp.state || (data?.status === "canceled" ? "STOPPED" : "FINISHED");
  tab.count = resp.count ?? results.length;
  tab.elapsed_ms = resp.elapsed_ms ?? tab.elapsed_ms;
  tab.strategy = resp.strategy || "";
  tab.diagnostics = resp.diagnostics || null;
  tab.error = resp.error || "";
  tab.updatedAt = Date.now();
  if (activeTabId === tab.id) {
    lastResults = results;
    liveActive = false;
    renderResults(resp);
    if (stoppedByUser) {
      showToast(resp.count > 0 ? `已停止搜索 · ${resp.count} 条` : "已停止搜索");
    } else if (resp.count > 0) {
      showToast(`搜索完成 · ${resp.count} 条 · ${resp.elapsed_ms} ms`);
    } else {
      showToast("没有匹配结果", true);
    }
  }
  renderTabs();
  saveTabsNow();
  syncSearchControls();
  refreshStatus();
}

function applyJobError(tab, data) {
  const busy = data?.status === 409;
  const stoppedByUser = !!tab.stopRequested;
  tab.stopRequested = false;
  tab.jobId = "";
  tab._ctrl = null;
  if (stoppedByUser) {
    tab.state = "STOPPED";
    tab.error = "";
  } else {
    tab.state = "ERROR";
    const full = data?.status === 429;
    tab.error = busy
      ? "已有搜索正在进行，请稍后重试。"
      : full
        ? "搜索队列已满，请稍后重试。"
        : data?.error || "未知错误";
  }
  tab.updatedAt = Date.now();
  if (activeTabId === tab.id) {
    liveActive = false;
    if (stoppedByUser) {
      if ((tab.results || []).length > 0) {
        renderResults({
          results: tab.results,
          state: "STOPPED",
          count: tab.results.length,
          elapsed_ms: tab.elapsed_ms,
        });
      } else {
        hideToolbar();
        tbody.innerHTML = emptyState("已停止搜索", "未找到结果前已手动停止。");
      }
      showToast("已停止搜索");
    } else {
      hideToolbar();
      tbody.innerHTML = emptyState(busy ? "搜索进行中" : "搜索失败", tab.error);
      showToast(busy ? "已有搜索正在进行" : "搜索失败", true);
    }
  }
  renderTabs();
  saveTabsNow();
  syncSearchControls();
  refreshStatus();
}

function finalizeStoppedTab(tab) {
  if (!tab) return;
  tab.stopRequested = false;
  tab.jobId = "";
  tab._ctrl = null;
  tab.state = "STOPPED";
  tab.error = "";
  tab.count = (tab.results || []).length;
  tab.updatedAt = Date.now();
  if (activeTabId === tab.id) {
    liveActive = false;
    if ((tab.results || []).length > 0) {
      renderResults({
        results: tab.results,
        state: "STOPPED",
        count: tab.results.length,
        elapsed_ms: tab.elapsed_ms,
      });
    } else {
      hideToolbar();
      tbody.innerHTML = emptyState("已停止搜索", "未找到结果前已手动停止。");
    }
    showToast("已停止搜索");
  }
  renderTabs();
  saveTabsNow();
  syncSearchControls();
  refreshStatus();
}

function attachJobStream(tab, attempt = 0) {
  const jobId = tab.jobId;
  if (!jobId) return;
  const ctrl = new AbortController();
  tab._ctrl = ctrl;
  let firstProgress = true;
  const stillSame = () => tab.jobId === jobId && tabs.includes(tab);

  (async () => {
    try {
      const finished = await readJobStream(jobId, ctrl.signal, (event, payload) => {
        if (!stillSame()) return;
        if (event === "open") {
          if (payload?.status) {
            tab.state = payload.status === "queued" ? "QUEUED" : "RUNNING";
            renderTabs();
            syncSearchControls();
          }
          return;
        }
        if (event === "progress") {
          const p = payload || {};
          const delta = Array.isArray(p.delta) ? p.delta : [];
          if (firstProgress) {
            firstProgress = false;
            tab.results = delta.slice();
            if (activeTabId === tab.id) {
              lastResults = tab.results;
              liveActive = delta.length > 0;
              if (delta.length > 0) {
                tbody.innerHTML = tab.results
                  .slice(0, LIVE_MAX_ROWS)
                  .map((r, i) => rowHtml(r, i, true))
                  .join("");
              }
            }
          } else if (delta.length > 0) {
            if (activeTabId === tab.id) {
              appendLiveRows(delta);
            } else {
              for (let i = 0; i < delta.length && tab.results.length < MAX_LIVE_RESULTS; i++) {
                tab.results.push(delta[i]);
              }
            }
          }
          tab.count = p.count ?? tab.results.length;
          tab.elapsed_ms = p.elapsed_ms ?? tab.elapsed_ms;
          tab.strategy = p.strategy || tab.strategy;
          tab.state = p.status === "queued" ? "QUEUED" : "RUNNING";
          tab.updatedAt = Date.now();
          if (activeTabId === tab.id) showLiveProgress({ ...p, count: tab.count });
          renderTabs();
          saveTabsSoon();
        } else if (event === "done") {
          applyJobDone(tab, payload);
        } else if (event === "error") {
          applyJobError(tab, payload);
        }
      });
      if (finished) return;
      if (!stillSame()) return;
      if (tab.stopRequested) {
        finalizeStoppedTab(tab);
        return;
      }
      if (attempt < 3) {
        setTimeout(() => {
          if (stillSame() && !tab.stopRequested) attachJobStream(tab, attempt + 1);
        }, 800);
        return;
      }
      // Stream closed without a terminal event: keep whatever arrived.
      tab.jobId = "";
      tab._ctrl = null;
      tab.state = "STOPPED";
      tab.count = tab.results.length;
      tab.updatedAt = Date.now();
      if (activeTabId === tab.id) {
        lastResults = tab.results;
        liveActive = false;
        if (tab.results.length > 0) {
          renderResults({ results: tab.results, state: "STOPPED", count: tab.results.length, elapsed_ms: tab.elapsed_ms });
        } else {
          hideToolbar();
          tbody.innerHTML = emptyState("已停止搜索", "连接中断，未找到结果。");
        }
      }
      renderTabs();
      saveTabsNow();
      syncSearchControls();
    } catch (err) {
      if (err?.name === "AbortError" || !stillSame()) return;
      if (err?.status === 404) {
        tab.jobId = "";
        tab._ctrl = null;
        tab.state = tab.stopRequested ? "STOPPED" : "ERROR";
        tab.error = tab.stopRequested ? "" : "搜索任务不存在或已过期。";
        tab.stopRequested = false;
        tab.updatedAt = Date.now();
        if (activeTabId === tab.id) {
          liveActive = false;
          if ((tab.results || []).length > 0) {
            renderResults({ results: tab.results, state: tab.state, count: tab.results.length, elapsed_ms: tab.elapsed_ms });
          } else {
            hideToolbar();
            renderTabEmpty(tab);
          }
        }
        renderTabs();
        saveTabsNow();
        syncSearchControls();
        return;
      }
      if (attempt < 3 && !tab.stopRequested) {
        setTimeout(() => {
          if (stillSame() && !tab.stopRequested) attachJobStream(tab, attempt + 1);
        }, 800);
        return;
      }
      applyJobError(tab, { error: err.message || String(err) });
    }
  })();
}

/* ---------- search execution ---------- */

function resumeActiveJobs() {
  for (const tab of tabs) {
    if (tab.jobId && tabIsBusy(tab) && !tab._ctrl) {
      attachJobStream(tab, 0);
    }
  }
  syncSearchControls();
}

function startSearch(query, mode) {
  query = String(query || "").trim();
  if (!query) return;

  // Abort any previous tab still waiting for its job id; tabs that already
  // have a job id are cancelled by the backend when the new web job is created
  // and receive a normal "canceled" done event with their partial results.
  for (const t of tabs) {
    if (tabIsBusy(t) && !t.jobId && t._ctrl) {
      try {
        t._ctrl.abort();
      } catch {
        /* ignore */
      }
      t._ctrl = null;
      t.state = "STOPPED";
      t.updatedAt = Date.now();
    }
  }

  const tab = {
    id: "t" + Date.now().toString(36) + Math.random().toString(36).slice(2, 6),
    query,
    mode: mode || "smart",
    results: [],
    state: "QUEUED",
    count: 0,
    elapsed_ms: 0,
    strategy: "",
    diagnostics: null,
    error: "",
    updatedAt: Date.now(),
    jobId: "",
  };
  tabs.push(tab);
  if (tabs.length > MAX_TABS) {
    const dropped = tabs.slice(0, tabs.length - MAX_TABS);
    dropped.forEach((t) => cancelTabJob(t));
    tabs = tabs.slice(tabs.length - MAX_TABS);
  }
  activeTabId = tab.id;
  lastResults = tab.results;
  currentPage = 1;
  liveActive = false;
  expandedClusters.clear();
  $("q").value = query;
  setSearchModeValue(tab.mode);
  pushHistory(query);
  renderTabs();
  saveTabsSoon();
  syncSearchControls();
  hideToolbar();
  tbody.innerHTML = skeletonRows(5);

  const wait = Math.min(searchDefaults.wait || 25, 30);
  const limit = searchDefaults.limit > 0 ? searchDefaults.limit : 0;
  const createCtrl = new AbortController();
  tab._ctrl = createCtrl;

  (async () => {
    try {
      const res = await fetch("/api/search/jobs", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ query, mode: tab.mode, wait_sec: wait, limit }),
        signal: createCtrl.signal,
      });
      let data = {};
      try {
        data = await res.json();
      } catch {
        /* ignore */
      }
      if (!res.ok) {
        applyJobError(tab, { status: res.status, error: data.error || res.statusText || "未知错误" });
        return;
      }
      const jobId = data.id || data.job_id || "";
      if (!jobId) {
        applyJobError(tab, { error: "服务端未返回任务 ID" });
        return;
      }
      if (!tabs.includes(tab)) {
        fetch(`/api/search/jobs/${encodeURIComponent(jobId)}/cancel`, { method: "POST" }).catch(() => {});
        return;
      }
      if (tab.stopRequested) {
        fetch(`/api/search/jobs/${encodeURIComponent(jobId)}/cancel`, { method: "POST" }).catch(() => {});
      }
      tab.jobId = jobId;
      tab.state = data.status === "running" ? "RUNNING" : "QUEUED";
      tab.updatedAt = Date.now();
      renderTabs();
      saveTabsSoon();
      syncSearchControls();
      attachJobStream(tab, 0);
    } catch (err) {
      if (err?.name === "AbortError" || !tabs.includes(tab)) {
        if (err?.name === "AbortError" && tabs.includes(tab) && tab.stopRequested) {
          finalizeStoppedTab(tab);
        }
        return;
      }
      applyJobError(tab, { error: err.message || String(err) });
    }
  })();
}

$("form").addEventListener("submit", (e) => {
  e.preventDefault();
  const q = $("q").value.trim();
  if (!q) return;
  startSearch(q, $("searchMode").value || "smart");
});

/* ---------- init ---------- */

function init() {
  loadHistory();
  loadTabs();
  restoreActiveTab();
  resumeActiveJobs();
  syncSearchControls();
  renderHistory();
  updateFilterBadge();
  loadDefaults().then(() => {
    const tab = activeTab();
    if (activeTabId && lastResults.length > 0) {
      renderPage();
    } else if (tab && tabIsBusy(tab)) {
      hideToolbar();
      tbody.innerHTML = skeletonRows(5);
    } else if (tab) {
      renderTabEmpty(tab);
    } else {
      renderInitialEmpty();
    }
  });
  refreshStatus();
  setInterval(refreshStatus, 5000);
}

init();
