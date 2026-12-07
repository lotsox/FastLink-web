const $ = (s) => document.querySelector(s);
const $$ = (s) => Array.from(document.querySelectorAll(s));
let STATE = null;
let LAST_NODES = [];
let STATE_SEQ = 0;
let LAST_APPLIED_SEQ = 0;
let POLL_IN_FLIGHT = false;
const CLIENT_DELAYS = {}; // { [name]: { delay: number, ts: number } }
const NODE_TEST_SEQ = {}; // { [name]: number }
let CHAIN_ENTRY_ORDER = [];

const DIRTY_SELECTORS = [
  "#panelBase", "#panelEmail", "#apiPrefix", "#fetchProxy",
  "#subAuto", "#exportName", "#speedHours",
  "#inListen", "#inHost", "#inPort", "#inPortB", "#inUser", "#inPass",
  "#autoEntry", "#entrySelect", "#exitSelect",
  "#switchASelect", "#switchBSelect",
];

function bindDirtyTracking() {
  DIRTY_SELECTORS.forEach((sel) => {
    const el = $(sel);
    if (!el) return;
    const mark = () => { el.dataset.dirty = "1"; };
    el.addEventListener("input", mark);
    el.addEventListener("change", mark);
  });
}

function isDirty(sel) {
  const el = typeof sel === "string" ? $(sel) : sel;
  return !!(el && el.dataset && el.dataset.dirty === "1");
}

function clearDirty(...sels) {
  sels.forEach((sel) => {
    const el = typeof sel === "string" ? $(sel) : sel;
    if (el && el.dataset) delete el.dataset.dirty;
  });
}

function mergeClientDelays(state) {
  if (!state) return;
  if (!state.delays) state.delays = {};
  const serverSpeedMs = state.speed_at ? Number(state.speed_at) * 1000 : 0;
  for (const [name, entry] of Object.entries(CLIENT_DELAYS)) {
    if (entry && entry.ts >= serverSpeedMs) {
      state.delays[name] = entry.delay;
    }
  }
}

function fmtBytes(n) {
  n = Number(n || 0);
  if (n <= 0) return "0 B";
  const u = ["B", "KB", "MB", "GB", "TB", "PB"];
  let i = 0;
  while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
  return n.toFixed(n < 10 ? 2 : 1) + " " + u[i];
}
function fmtDate(unix) {
  if (!unix) return "—";
  const d = new Date(unix * 1000);
  return d.toLocaleString("zh-CN", { hour12: false });
}
function toast(msg, isErr) {
  const t = $("#toast");
  t.textContent = msg;
  t.className = "toast" + (isErr ? " err" : "");
  clearTimeout(t._t);
  t._t = setTimeout(() => t.classList.add("hidden"), 3200);
}

async function api(path, opts = {}) {
  const res = await fetch(path, {
    method: opts.method || (opts.body ? "POST" : "GET"),
    headers: { "Content-Type": "application/json" },
    body: opts.body ? JSON.stringify(opts.body) : undefined,
  });
  let data = {};
  try { data = await res.json(); } catch (e) { data = { ok: false, error: "响应解析失败" }; }
  if (res.status === 401) { showLogin(); throw new Error("未登录"); }
  return data;
}

function showLogin() {
  $("#login").classList.remove("hidden");
  $("#app").classList.add("hidden");
  clearExportLink();
}
function showApp() {
  $("#login").classList.add("hidden");
  $("#app").classList.remove("hidden");
}

$("#loginForm").addEventListener("submit", async (e) => {
  e.preventDefault();
  $("#loginErr").textContent = "";
  try {
    const r = await api("/api/login", { body: { username: $("#loginUser").value, password: $("#loginPass").value } });
    if (r.ok) { showApp(); await refreshState(); }
    else $("#loginErr").textContent = r.error || "登录失败";
  } catch (err) { $("#loginErr").textContent = String(err.message || err); }
});

$("#logoutBtn").addEventListener("click", async () => { await api("/api/logout", { body: {} }); showLogin(); });

$$("nav button").forEach((b) => b.addEventListener("click", () => {
  $$("nav button").forEach((x) => x.classList.remove("active"));
  b.classList.add("active");
  $$(".tab").forEach((t) => t.classList.remove("active"));
  $("#tab-" + b.dataset.tab).classList.add("active");
  if (b.dataset.tab === "logs") loadLogs();
}));

async function refreshState() {
  const seq = ++STATE_SEQ;
  const s = await api("/api/state");
  if (!s.ok) return;
  if (seq < LAST_APPLIED_SEQ) return;
  LAST_APPLIED_SEQ = seq;
  mergeClientDelays(s);
  STATE = s;
  const chainDirty = isDirty("#autoEntry") || isDirty("#entrySelect") || isDirty("#exitSelect");
  const renderFns = [renderEntry, renderOverview, renderNodes, renderInbound];
  if (!chainDirty) renderFns.splice(3, 0, renderChain);
  for (const fn of renderFns) {
    try { fn(); } catch (e) { console.error("render failed:", e); }
  }
  if (typeof initClash === "function") {
    try { initClash(s); } catch (e) { console.error("clash init failed:", e); }
  }
}

// ---------- Clash 订阅（地址保存在本机浏览器） ----------
const CLASH_LS = { url: "flapp.clash.url", auto: "flapp.clash.auto", last: "flapp.clash.last", keep: "flapp.clash.keep" };
const CLASH_AUTO_HOURS = 6;

function lsGet(k, d) { try { const v = localStorage.getItem(k); return v === null ? d : v; } catch (e) { return d; } }
function lsSet(k, v) { try { localStorage.setItem(k, v); } catch (e) {} }
function lsDel(k) { try { localStorage.removeItem(k); } catch (e) {} }

function clashAutoWanted(state) {
  if (lsGet(CLASH_LS.auto, "0") !== "1") return false;
  const url = $("#clashUrl").value.trim();
  if (!url) return false;
  const last = Number(lsGet(CLASH_LS.last, "0") || 0);
  const empty = !state || !(state.nodes || []).length;
  if (empty) return true;
  return Date.now() - last > CLASH_AUTO_HOURS * 3600e3;
}

async function clashPull(silent) {
  const url = $("#clashUrl").value.trim();
  if (!url) { $("#clashMsg").textContent = "请先填写订阅地址"; return false; }
  $("#clashMsg").textContent = silent ? "自动拉取中…" : "拉取中…（最长约 2 分钟）";
  $("#clashPull").disabled = true;
  let r;
  try {
    r = await api("/api/sub/pull", { body: { url, keep_custom: $("#clashKeep").checked } });
  } finally {
    $("#clashPull").disabled = false;
  }
  if (r.ok) {
    lsSet(CLASH_LS.url, url);
    lsSet(CLASH_LS.last, String(Date.now()));
    if (r.sub_url) lsSet(CLASH_LS.url, r.sub_url);
    $("#clashMsg").textContent = `已拉取 ${r.nodes} 个节点（共 ${r.total}），${r.message || ""}`;
    if (r.applied === false) {
      toast(r.message || "订阅已保存，但内核重启失败，请检查内核状态", true);
    }
    await refreshState();
    return true;
  }
  const detail = (r.details && r.details.length) ? "：" + r.details.join("；") : "";
  $("#clashMsg").textContent = (r.error || "拉取失败") + detail + (r.hint ? "。" + r.hint : "");
  return false;
}

let CLASH_INITED = false;
function initClash(state) {
  if (CLASH_INITED) return;
  CLASH_INITED = true;
  const local = lsGet(CLASH_LS.url, "");
  const url = local || (state && state.sub_url) || (state && state.panel && state.panel.sub_url) || "";
  if (url && !$("#clashUrl").value) $("#clashUrl").value = url;
  $("#clashAuto").checked = lsGet(CLASH_LS.auto, "0") === "1";
  const keep = lsGet(CLASH_LS.keep, "1") === "1";
  $("#clashKeep").checked = keep;
  const last = Number(lsGet(CLASH_LS.last, "0") || 0);
  if (!$("#clashMsg").textContent) {
    $("#clashMsg").textContent = url
      ? (last ? "上次拉取：" + new Date(last).toLocaleString("zh-CN", { hour12: false }) : "地址已保存，未拉取过")
      : "填入订阅地址后点「拉取并应用」";
  }
  if (clashAutoWanted(state)) {
    clashPull(true).catch(() => {});
  }
}

$("#clashUrl").addEventListener("change", () => {
  lsSet(CLASH_LS.url, $("#clashUrl").value.trim());
});
$("#clashAuto").addEventListener("change", () => {
  lsSet(CLASH_LS.auto, $("#clashAuto").checked ? "1" : "0");
});
$("#clashKeep").addEventListener("change", () => {
  lsSet(CLASH_LS.keep, $("#clashKeep").checked ? "1" : "0");
});
$("#clashPeek").addEventListener("click", () => {
  const el = $("#clashUrl");
  const show = el.type === "password";
  el.type = show ? "text" : "password";
  $("#clashPeek").textContent = show ? "隐藏" : "显示";
});
$("#clashPull").addEventListener("click", () => { clashPull(false); });
$("#clashForget").addEventListener("click", () => {
  lsDel(CLASH_LS.url); lsDel(CLASH_LS.last);
  $("#clashUrl").value = "";
  $("#clashMsg").textContent = "已从本机浏览器移除（服务端订阅地址未改动）";
});

// ---------- 对外入口卡片 ----------
let SHOW_PASS = false;
function entryHost() {
  const i = STATE.inbound || {};
  return (i.host || "").trim() || location.hostname || "VPS_IP";
}
function entryURL(port, withRealPass) {
  const i = STATE.inbound || {};
  if (!i.user && !i.password) return `http://${entryHost()}:${port}`;
  const pw = (withRealPass || SHOW_PASS) ? i.password : "••••••";
  return `http://${i.user}:${pw}@${entryHost()}:${port}`;
}
function udpBadgeHtml(h) {
  const st = (h && h.udp_status) || "";
  const err = (h && h.udp_err) || "";
  const title = err ? ` title="${escAttr(err)}"` : "";
  if (st === "ok") return `<span class="tag ok"${title}>TCP+UDP</span>`;
  if (st === "tcp_only") return `<span class="tag warn"${title}>仅 TCP</span>`;
  return `<span class="tag muted"${title}>UDP 未验证</span>`;
}
function udpHealthText(h) {
  const st = (h && h.udp_status) || "";
  if (st === "ok") return "TCP+UDP";
  if (st === "tcp_only") return "仅 TCP";
  if (st === "timeout") return "UDP 超时";
  return "";
}
function populateSwitchSelect(sel, options, selectedVal, isA) {
  const el = $(sel);
  if (!el) return;
  const opts = Array.isArray(options) ? options : [];
  const prevVal = el.value;
  const dirty = isDirty(el);
  el.innerHTML = opts.map((opt) => {
    const label = isA && opt === "BEST" ? "自动最低延迟 (BEST)" : opt;
    return `<option value="${escAttr(opt)}">${esc(label)}</option>`;
  }).join("");
  if (dirty && opts.includes(prevVal)) {
    el.value = prevVal;
  } else if (selectedVal && opts.includes(selectedVal)) {
    el.value = selectedVal;
  }
  el.disabled = opts.length === 0;
}

function renderEntry() {
  const i = STATE.inbound || {};
  const r = STATE.routes || {};
  const a = r.a || {}, b = r.b || {};
  const pa = i.port || 7890;
  const pb = i.port_b || (pa + 1);
  const aNode = a.now ? `${a.now}${a.delay > 0 ? " · " + a.delay + "ms" : ""}` : "内核未运行 / 未选到节点";
  let bNode;
  if (!b.now) {
    bNode = "内核未运行 / 未选到链路";
  } else if (b.is_chain && (STATE.chain || {}).auto_entry) {
    bNode = `自动最快 ${b.entry_now || "…"} → ${(STATE.chain || {}).exit || ""}`;
  } else {
    bNode = b.now;
  }
  if (b.delay > 0) bNode += ` · ${b.delay}ms`;

  const aTitle = $("#entryATitle");
  if (aTitle) aTitle.textContent = a.mode === "manual" ? "手动固定" : "自动最低延迟";
  const aBadges = $("#entryABadges");
  if (aBadges) {
    const modeTag = a.mode === "manual"
      ? '<span class="tag warn">手动固定</span>'
      : '<span class="tag ok">自动最快</span>';
    const legacyTag = a.legacy_a ? '<span class="tag warn">旧内核需重启</span>' : "";
    aBadges.innerHTML = modeTag + legacyTag + udpBadgeHtml(STATE.health_a);
  }
  const aSelected = a.mode === "auto" ? "BEST" : (a.selected || a.now || "BEST");
  populateSwitchSelect("#switchASelect", a.options, aSelected, true);

  const bTitle = $("#entryBTitle");
  if (bTitle) bTitle.textContent = b.is_chain ? "链式代理" : (b.is_override ? "直连覆盖" : "直连代理");
  const bBadges = $("#entryBBadges");
  if (bBadges) {
    const modeTag = b.is_chain
      ? '<span class="tag route-b">链式</span>'
      : (b.is_override ? '<span class="tag warn">直连覆盖</span>' : '<span class="tag muted">直连</span>');
    bBadges.innerHTML = modeTag + udpBadgeHtml(STATE.health_b || STATE.health);
  }
  const bSelected = b.selected || b.now || "";
  populateSwitchSelect("#switchBSelect", b.options, bSelected, false);
  const resetB = $("#resetBBtn");
  const canResetB = !!(b.chain_name && b.is_override);
  if (resetB) {
    resetB.classList.toggle("hidden", !canResetB);
    resetB.disabled = !canResetB;
  }

  $("#entryANode").textContent = `当前：${aNode}`;
  $("#entryBNode").textContent = `当前：${bNode}`;
  $("#entryAAddr").textContent = entryURL(pa);
  $("#entryBAddr").textContent = entryURL(pb);
  $("#entryHint").textContent = `地址取自${(i.host || "").trim() ? "「对外地址」设置" : "当前浏览器地址"}，可在「代理入口」页改成域名`;
  renderExportLinks();
}

async function switchPort(port, name) {
  if (!name) { toast("请先选择节点", true); return; }
  const r = await api("/api/node/select", { body: { port, name } });
  if (!r.ok) {
    toast(r.error || "切换失败", true);
    return;
  }
  if (STATE) {
    if (r.routes) STATE.routes = r.routes;
    if (port === "a") STATE.health_a = null;
    else if (port === "b") { STATE.health_b = null; STATE.health = null; }
  }
  clearDirty(port === "a" ? "#switchASelect" : "#switchBSelect");
  renderEntry();
  renderOverview();
  renderNodes();
  toast(`已切换 ${port.toUpperCase()} 口：${name === "BEST" ? "自动最低延迟" : name}`);
  await refreshState();
}

$("#switchABtn")?.addEventListener("click", async () => {
  clearDirty("#switchASelect");
  await switchPort("a", $("#switchASelect")?.value);
});
$("#resetABtn")?.addEventListener("click", async () => {
  clearDirty("#switchASelect");
  await switchPort("a", "BEST");
});
$("#switchBBtn")?.addEventListener("click", async () => {
  clearDirty("#switchBSelect");
  await switchPort("b", $("#switchBSelect")?.value);
});
$("#resetBBtn")?.addEventListener("click", async () => {
  const chainName = STATE?.routes?.b?.chain_name;
  if (!chainName) return;
  clearDirty("#switchBSelect");
  await switchPort("b", chainName);
});

$("#togglePass").addEventListener("click", () => {
  SHOW_PASS = !SHOW_PASS;
  $("#togglePass").textContent = SHOW_PASS ? "隐藏密码" : "显示密码";
  renderEntry();
});

async function copyText(text) {
  try {
    await navigator.clipboard.writeText(text);
    return true;
  } catch {
    const focused = document.activeElement;
    const ta = document.createElement("textarea");
    ta.value = text;
    ta.style.position = "fixed";
    ta.style.opacity = "0";
    document.body.appendChild(ta);
    ta.select();
    try {
      return document.execCommand("copy");
    } catch {
      return false;
    } finally {
      ta.remove();
      focused?.focus();
    }
  }
}

document.addEventListener("click", async (e) => {
  const btn = e.target.closest("[data-copy]");
  if (!btn) return;
  const i = STATE.inbound || {};
  const isA = btn.dataset.copy === "a";
  const port = isA ? (i.port || 7890) : (i.port_b || (i.port || 7890) + 1);
  if (await copyText(entryURL(port, true))) toast(`已复制 ${isA ? "A" : "B"} 口地址`);
  else toast("复制失败，请手动选中", true);
});

let exportPending = false;
const exportEnabled = (port) => !!STATE?.inbound?.export?.[`enabled_${port}`];

function clearExportLink() {
  const link = $("#exportLink");
  if (!link) return;
  link.value = "";
  link.classList.add("hidden");
}

function renderExportLinks() {
  $$("[data-export]").forEach((b) => { b.disabled = exportPending; });
  $$("[data-revoke]").forEach((b) => { b.disabled = exportPending || !exportEnabled(b.dataset.revoke); });
  setVal("#exportName", STATE?.inbound?.export?.name || "");
  if (!exportEnabled("a") && !exportEnabled("b")) clearExportLink();
}

async function changeExport(port, enable) {
  exportPending = true;
  clearExportLink();
  renderExportLinks();
  try {
    const r = await api("/api/sub/export", {
      method: enable ? "POST" : "DELETE",
      body: { port, name: ($("#exportName")?.value || "").trim() },
    });
    if (!r.ok) { toast(r.error || "操作失败", true); return; }
    clearDirty("#exportName");
    await refreshState();
    if (!enable) { toast(`已撤销 ${port.toUpperCase()} 口链接`); return; }
    const url = new URL(r.path, location.origin).href;
    if (await copyText(url)) {
      toast(`已复制 ${port.toUpperCase()} 口 Clash 链接（${r.name || ""}）`);
    } else {
      const link = $("#exportLink");
      link.value = url;
      link.classList.remove("hidden");
      link.focus();
      link.select();
      toast("请手动复制已选中的链接");
    }
  } catch (err) {
    toast(err.message || "操作失败", true);
  } finally {
    exportPending = false;
    renderExportLinks();
  }
}

document.addEventListener("click", (e) => {
  const exp = e.target.closest("[data-export]");
  if (exp) { changeExport(exp.dataset.export, true); return; }
  const rev = e.target.closest("[data-revoke]");
  if (rev) changeExport(rev.dataset.revoke, false);
});

$("#saveExportName").addEventListener("click", async () => {
  const keep = exportEnabled("a") || exportEnabled("b");
  const r = await api("/api/sub/export", {
    method: keep ? "POST" : "DELETE",
    body: { port: keep ? (exportEnabled("a") ? "a" : "b") : "a", name: ($("#exportName").value || "").trim() },
  });
  $("#saveExportName").textContent = r.ok ? "已保存" : "失败";
  setTimeout(() => { $("#saveExportName").textContent = "保存"; }, 1500);
  if (r.ok) { clearDirty("#exportName"); await refreshState(); toast("备注名已保存，已分发的链接仍然有效"); }
});

function renderOverview() {
  const a = STATE.account || {};
  const used = (a.upload || 0) + (a.download || 0);
  const total = a.total || 0;
  const pct = total > 0 ? Math.min(100, (used / total) * 100) : 0;
  $("#accountBox").innerHTML = `
    <div><span>邮箱</span><b>${esc(a.email || STATE.panel.email || "—")}</b></div>
    <div><span>套餐</span><b>${esc(a.plan_name || "—")}</b></div>
    <div><span>已用 / 总量</span><b>${fmtBytes(used)} / ${total ? fmtBytes(total) : "不限"}</b></div>
    <div><span>上传 / 下载</span><b>${fmtBytes(a.upload)} / ${fmtBytes(a.download)}</b></div>
    <div><span>到期</span><b>${fmtDate(a.expire_unix)}</b></div>
    <div><span>最后刷新</span><b>${fmtDate(a.last_refresh)}</b></div>
    <div><span>节点数</span><b>${(STATE.nodes || []).length}</b></div>`;
  $("#trafficBar").style.width = pct.toFixed(1) + "%";

  const e = (STATE.engine && STATE.engine.status) || {};
  $("#engineBox").innerHTML = `
    <div><span>状态</span><b class="${e.running ? "ok" : "bad"}">${e.running ? "运行中" : "已停止"}</b></div>
    <div><span>PID</span><b>${e.pid || "—"}</b></div>
    <div><span>内核</span><b class="mono">${esc(e.core_path || "")}</b></div>
    <div><span>控制接口</span><b class="mono">${esc(STATE.engine.api || "")}</b></div>
    <div><span>错误</span><b>${esc(e.last_error || "—")}</b></div>`;
  $("#engineDot").className = "dot " + (e.running ? "on" : "off");
  const pill = $("#engineStatusPill");
  const stText = $("#engineStatusText");
  if (pill) pill.className = "status-pill " + (e.running ? "on" : "off");
  if (stText) stText.textContent = e.running ? "运行中" : "已停止";

  const chain = STATE.chain || {};
  const routes = STATE.routes || {};
  const ra = routes.a || {}, rb = routes.b || {};
  const hA = STATE.health_a || {}, hB = STATE.health_b || (STATE.health || {});
  const i = STATE.inbound || {};
  const epA = (i.host || location.hostname || "VPS_IP") + ":" + (i.port || 7890);
  const epB = (i.host || location.hostname || "VPS_IP") + ":" + (i.port_b || 7891);
  let pathB = "（未选择）";
  if (chain.exit) {
    pathB = chain.auto_entry
      ? `自动最快 ${rb.entry_now || "…"} → ${chain.exit}`
      : [...(chain.entry || []), chain.exit].join(" → ");
  }
  const delayText = (h, routeDelay, routeNow) => {
    if (h && h.checked_at && h.target === routeNow) return h.ok ? `${h.delay} ms` : `异常：${h.error || "未知"}`;
    if (routeDelay > 0) return `${routeDelay} ms（测速值）`;
    return "尚未检查";
  };
  $("#exitBox").innerHTML = `
    <div><span>A 口 · 最低延迟</span><b>${esc(ra.now || "—")}${ra.delay > 0 ? " · " + ra.delay + "ms" : ""}</b></div>
    <div><span>监听</span><b class="mono">${esc(epA)}</b></div>
    <div><span>延迟</span><b>${esc(delayText(hA, ra.delay, ra.now))}</b></div>
    <div><span>B 口 · 链式</span><b>${esc(pathB)}</b></div>
    <div><span>监听</span><b class="mono">${esc(epB)}</b></div>
    <div><span>延迟</span><b>${esc(delayText(hB, rb.delay, rb.now))}</b></div>
    <div><span>鉴权</span><b class="mono">${esc(i.user || "")}:***</b></div>`;
  const ar = STATE.auto_refresh || {};
  setVal("#subAuto", ar.hours || 0);
  $("#autoMsg").textContent = ar.message || "";
  setVal("#panelBase", (STATE.panel && STATE.panel.base) || "");
  setVal("#apiPrefix", STATE.api_prefix || "/api/v1");
  const fmtHealthPart = (label, h) => {
    if (!h || !h.checked_at) return `${label}未检查`;
    const udp = udpHealthText(h);
    const udpSuffix = udp ? ` · ${udp}` : "";
    return h.ok
      ? `${label} TCP ${h.delay}ms${udpSuffix}（${h.target}）`
      : `${label}异常：${h.error}${udpSuffix}`;
  };
  const parts = [fmtHealthPart("A 口", hA), fmtHealthPart("B 口", hB)];
  const hl = $("#healthLine");
  if (hl) {
    hl.textContent = parts.join(" · ");
    hl.className = (hA.ok && hB.ok) ? "ok" : (hA.checked_at || hB.checked_at ? "bad" : "muted");
  }
  setVal("#panelEmail", (STATE.panel && STATE.panel.email) || "");
}

// ---------- 节点列表与排序 ----------
let SORT_DIR = 0; // 0=原始顺序，1=延迟升序，-1=延迟降序
function delayOf(name) {
  const d = (STATE.delays || {})[name];
  return (d === undefined || d <= 0) ? null : d;
}
function getFilteredNodes() {
  const kw = ($("#nodeSearch").value || "").toLowerCase();
  let rows = (STATE.nodes || []).filter((n) =>
    !kw || n.name.toLowerCase().includes(kw) || (n.server || "").toLowerCase().includes(kw) || (n.type || "").toLowerCase().includes(kw));
  if (SORT_DIR !== 0) {
    rows = rows.slice().sort((x, y) => {
      const dx = delayOf(x.name), dy = delayOf(y.name);
      if (dx === null && dy === null) return x.name.localeCompare(y.name);
      if (dx === null) return 1;
      if (dy === null) return -1;
      return SORT_DIR === 1 ? dx - dy : dy - dx;
    });
  }
  return rows;
}
function renderNodes() {
  const delays = STATE.delays || {};
  if (STATE.speed_hours !== undefined) setVal("#speedHours", STATE.speed_hours);
  const rows = getFilteredNodes();
  LAST_NODES = rows;
  const countBadge = $("#nodeCountBadge");
  if (countBadge) {
    const total = (STATE.nodes || []).length;
    countBadge.textContent = rows.length === total ? `${total} 个节点` : `${rows.length} / ${total} 个节点`;
  }
  const wrap = document.querySelector(".table-wrap");
  const top = wrap ? wrap.scrollTop : 0;
  const ra = (STATE.routes || {}).a || {};
  const rb = (STATE.routes || {}).b || {};
  const aOpts = Array.isArray(ra.options) && ra.options.length > 0 ? ra.options : null;
  const bOpts = Array.isArray(rb.options) && rb.options.length > 0 ? rb.options : null;
  $("#nodeTable tbody").innerHTML = rows.map((n) => {
    const d = delays[n.name];
    const dtxt = d === undefined ? "—" : (d > 0 ? d + " ms" : "失败");
    const dcls = d === undefined ? "" : (d > 0 ? (d < 500 ? " ok" : " warn") : " bad");
    const routeTags = [];
    if (ra.now === n.name) routeTags.push('<span class="tag route-a">A口</span>');
    if (rb.is_override && rb.now === n.name) routeTags.push('<span class="tag route-b">B口覆盖</span>');
    else if (!rb.is_chain && rb.now === n.name) routeTags.push('<span class="tag route-b">B口</span>');
    if ((STATE.chain || {}).auto_entry && rb.entry_now === n.name) routeTags.push('<span class="tag route-b">B入口</span>');
    const routeTag = routeTags.join("");
    const customTag = n.custom ? '<span class="tag custom">自建</span>' : "";
    const proto = (n.type || "").toLowerCase();
    const canUseA = aOpts ? aOpts.includes(n.name) : !["http", "socks5"].includes(proto);
    const canUseB = bOpts ? bOpts.includes(n.name) : true;
    const customBtns = n.custom
      ? `<button class="mini" data-act="edit">编辑</button><button class="mini danger" data-act="delete">删除</button>`
      : "";
    return `
      <tr data-name="${escAttr(n.name)}">
        <td><span class="node-name-cell">${esc(n.name)}${customTag}${routeTag}</span></td>
        <td><span class="tag proto">${esc(n.type)}</span></td>
        <td class="mono">${esc(n.server)}:${n.port}</td>
        <td class="delay${dcls}" data-delay="${escAttr(n.name)}">${dtxt}</td>
        <td>
          <span class="act-cell">
            <button class="mini" data-act="use-a"${canUseA ? "" : ' disabled title="A 口不支持该协议节点"'}>切 A 口</button>
            <button class="mini" data-act="use-b"${canUseB ? "" : ' disabled title="B 口暂不可用"'}>切 B 口</button>
            <button class="mini" data-act="exit">设为出口</button>
            <button class="mini" data-act="entry">加入入口</button>
            <button class="mini" data-act="test">测速</button>
            <button class="mini" data-act="clash">Clash</button>
            ${customBtns}
          </span>
        </td>
      </tr>`;
  }).join("");
  if (wrap) wrap.scrollTop = top;
  const arrow = $("#delayArrow");
  if (arrow) arrow.textContent = SORT_DIR === 1 ? "↑" : (SORT_DIR === -1 ? "↓" : "");
}

$("#thDelay").addEventListener("click", () => {
  SORT_DIR = SORT_DIR === 1 ? -1 : (SORT_DIR === -1 ? 0 : 1);
  renderNodes();
});

$("#nodeTable").addEventListener("click", async (e) => {
  const btn = e.target.closest("button[data-act]");
  if (!btn) return;
  const name = btn.closest("tr").dataset.name;
  const act = btn.dataset.act;
  if (act === "test") { await testNode(name); return; }
  if (act === "use-a") { await switchPort("a", name); return; }
  if (act === "use-b") { await switchPort("b", name); return; }
  if (act === "exit") {
    const exitEl = $("#exitSelect");
    if (exitEl) { exitEl.value = name; exitEl.dataset.dirty = "1"; }
    toast("已选择出口：" + name);
    return;
  }
  if (act === "entry") {
    const entryEl = $("#entrySelect");
    const opt = entryEl && Array.from(entryEl.options).find((o) => o.value === name);
    if (opt) {
      opt.selected = true;
      entryEl.dataset.dirty = "1";
      if (!CHAIN_ENTRY_ORDER.includes(name)) CHAIN_ENTRY_ORDER.push(name);
      renderChainOrderHint();
    }
    toast("已加入入口：" + name);
    return;
  }
  if (act === "clash") {
    openClashExportModal("single", name);
    return;
  }
  if (act === "edit") {
    await openEditCustomNode(name);
    return;
  }
  if (act === "delete") {
    confirmAction(`确定要删除自建节点「${name}」吗？删除后将无法恢复。`, async () => {
      const r = await api("/api/nodes/custom", { method: "DELETE", body: { name } });
      if (r.ok) { toast("已删除节点：" + name); await refreshState(); }
      else toast(r.error || "删除失败", true);
    });
  }
});

async function testNode(name) {
  const seq = (NODE_TEST_SEQ[name] = (NODE_TEST_SEQ[name] || 0) + 1);
  const cell = document.querySelector(`[data-delay="${CSS.escape(name)}"]`);
  if (cell) cell.textContent = "…";
  const reqTs = Date.now();
  const r = await api("/api/node/delay", { body: { name } });
  if (NODE_TEST_SEQ[name] !== seq) return;
  const val = r.ok ? r.delay : -1;
  CLIENT_DELAYS[name] = { delay: val, ts: reqTs };
  if (STATE) {
    if (!STATE.delays) STATE.delays = {};
    STATE.delays[name] = val;
  }
  const latestCell = document.querySelector(`[data-delay="${CSS.escape(name)}"]`);
  if (latestCell) {
    if (r.ok) { latestCell.textContent = r.delay + " ms"; latestCell.className = "delay " + (r.delay < 500 ? "ok" : "warn"); }
    else { latestCell.textContent = "失败"; latestCell.className = "delay bad"; }
  }
}

$("#saveSpeed").addEventListener("click", async () => {
  const hours = Number($("#speedHours").value || 0);
  const r = await api("/api/speed/auto", { body: { hours } });
  $("#speedMsg").textContent = r.ok
    ? (hours > 0 ? `已设置每 ${hours} 小时自动测速` : "已关闭自动测速")
    : (r.error || "保存失败");
  if (r.ok) { clearDirty("#speedHours"); await refreshState(); }
});

$("#testAll").addEventListener("click", async () => {
  $("#nodeMsg").textContent = "测速中…（并发）";
  const r = await api("/api/nodes/speedtest", { body: {} });
  if (!r.ok) { $("#nodeMsg").textContent = r.error || "测速失败"; return; }
  Object.keys(CLIENT_DELAYS).forEach((k) => delete CLIENT_DELAYS[k]);
  const ok = (r.results || []).filter((x) => x.ok).length;
  $("#nodeMsg").textContent = `完成：${ok}/${(r.results || []).length} 可用` + (r.best ? `，最快 ${r.best}` : "");
  await refreshState();
  toast(r.best ? "最快节点：" + r.best : "无可测节点");
});
$("#nodeSearch").addEventListener("input", renderNodes);

// ---------- 自定义节点弹窗（/api/nodes/custom） ----------
let CUSTOM_MODE = "form";
let EDIT_ORIGINAL_NAME = null;
let EDIT_ORIGINAL_RAW = null;

const PROTO_FIELDS = {
  socks5: ["username", "password", "sni"],
  http: ["username", "password", "sni"],
  ss: ["cipher", "password"],
  vmess: ["uuid", "cipher", "alterId", "network", "sni", "fingerprint"],
  vless: ["uuid", "flow", "network", "sni", "fingerprint", "alpn", "reality_pk", "reality_sid"],
  trojan: ["password", "network", "sni", "fingerprint", "alpn", "reality_pk", "reality_sid"],
  hysteria2: ["password", "sni", "alpn", "fingerprint", "obfs", "obfs_password"],
  tuic: ["uuid", "password", "sni", "alpn", "congestion", "udp_relay"],
  anytls: ["password", "sni", "alpn", "fingerprint"],
};

const FIELD_DEFS = {
  username: { label: "用户名 (username)", placeholder: "可选" },
  password: { label: "密码 (password)", placeholder: "密码 / 密钥" },
  uuid: { label: "UUID", placeholder: "xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx" },
  cipher: { label: "加密方式 (cipher)", placeholder: "aes-256-gcm / auto" },
  alterId: { label: "AlterId", type: "number", placeholder: "0" },
  sni: { label: "SNI / Servername", placeholder: "example.com" },
  fingerprint: { label: "指纹 (client-fingerprint)", placeholder: "chrome / ios / randomized" },
  alpn: { label: "ALPN（逗号分隔）", placeholder: "h2,http/1.1" },
  flow: { label: "Flow", placeholder: "xtls-rprx-vision" },
  network: { label: "传输协议 (network)", type: "select", options: ["tcp", "ws", "grpc"] },
  ws_path: { label: "WebSocket Path", placeholder: "/ws" },
  ws_host: { label: "WebSocket Host", placeholder: "example.com" },
  grpc_service: { label: "gRPC Service Name", placeholder: "GunService" },
  reality_pk: { label: "Reality Public Key", placeholder: "public-key" },
  reality_sid: { label: "Reality Short ID", placeholder: "short-id" },
  obfs: { label: "混淆 (obfs)", type: "select", options: ["", "salamander"] },
  obfs_password: { label: "混淆密码 (obfs-password)", placeholder: "可选" },
  congestion: { label: "拥塞控制 (congestion-controller)", type: "select", options: ["cubic", "bbr", "new_reno"] },
  udp_relay: { label: "UDP 转发模式 (udp-relay-mode)", type: "select", options: ["native", "quic"] },
};

function renderDynamicFields(raw = {}) {
  const proto = $("#cnType").value;
  const baseKeys = (PROTO_FIELDS[proto] || []).slice();
  const net = raw.network || ($("#cnf_network")?.value) || "tcp";
  if (baseKeys.includes("network")) {
    if (net === "ws") baseKeys.push("ws_path", "ws_host");
    else if (net === "grpc") baseKeys.push("grpc_service");
  }

  const alwaysTls = proto === "hysteria2" || proto === "tuic";
  const noTls = proto === "ss";
  $("#cnTlsWrap").classList.toggle("hidden", noTls || alwaysTls);
  $("#cnSkipCertWrap").classList.toggle("hidden", noTls);

  const prevVals = {};
  $$("#cnDynamicFields [data-key]").forEach((el) => { prevVals[el.dataset.key] = el.value; });

  const valFor = (k) => {
    if (k in prevVals && Object.keys(raw).length === 0) return prevVals[k];
    if (k === "sni") return raw.sni ?? raw.servername ?? "";
    if (k === "fingerprint") return raw["client-fingerprint"] ?? "";
    if (k === "alpn") return Array.isArray(raw.alpn) ? raw.alpn.join(",") : (raw.alpn ?? "");
    if (k === "ws_path") return raw["ws-opts"]?.path ?? "";
    if (k === "ws_host") return raw["ws-opts"]?.headers?.Host ?? "";
    if (k === "grpc_service") return raw["grpc-opts"]?.["grpc-service-name"] ?? "";
    if (k === "reality_pk") return raw["reality-opts"]?.["public-key"] ?? "";
    if (k === "reality_sid") return raw["reality-opts"]?.["short-id"] ?? "";
    if (k === "obfs_password") return raw["obfs-password"] ?? "";
    if (k === "congestion") return raw["congestion-controller"] ?? "bbr";
    if (k === "udp_relay") return raw["udp-relay-mode"] ?? "native";
    if (k === "network") return raw.network ?? "tcp";
    if (k === "cipher") return raw.cipher ?? (proto === "vmess" ? "auto" : "aes-256-gcm");
    return raw[k] ?? "";
  };

  $("#cnDynamicFields").innerHTML = baseKeys.map((k) => {
    const def = FIELD_DEFS[k] || { label: k, placeholder: "" };
    const v = valFor(k);
    if (def.type === "select") {
      const options = (k === "network" && v && !def.options.includes(String(v)))
        ? [...def.options, String(v)]
        : def.options;
      const opts = options.map((o) =>
        `<option value="${escAttr(o)}" ${String(v) === o ? "selected" : ""}>${esc(o || "（无）")}</option>`
      ).join("");
      return `<label>${esc(def.label)}<select id="cnf_${k}" data-key="${k}">${opts}</select></label>`;
    }
    const type = def.type === "number" ? "number" : "text";
    return `<label>${esc(def.label)}<input id="cnf_${k}" data-key="${k}" type="${type}" value="${escAttr(v)}" placeholder="${escAttr(def.placeholder || "")}"></label>`;
  }).join("");

  const netEl = $("#cnf_network");
  if (netEl) {
    netEl.addEventListener("change", () => renderDynamicFields({}));
  }
}

$("#cnType").addEventListener("change", () => renderDynamicFields({}));

function setCustomMode(mode) {
  CUSTOM_MODE = mode;
  $$("#customModeTabs button").forEach((b) => b.classList.toggle("active", b.dataset.mode === mode));
  $$(".custom-pane").forEach((p) => p.classList.toggle("active", p.id === "customMode-" + mode));
  $("#customModalErr").textContent = "";
}

$$("#customModeTabs button").forEach((b) => {
  b.addEventListener("click", () => {
    if (EDIT_ORIGINAL_NAME && b.dataset.mode !== "form" && b.dataset.mode !== "edit-yaml") return;
    if (!EDIT_ORIGINAL_NAME && b.dataset.mode === "edit-yaml") return;
    setCustomMode(b.dataset.mode);
  });
});

function setCustomTabsForMode(isEdit) {
  $("#tabCustomForm").textContent = isEdit ? "表单编辑" : "表单添加";
  $("#tabCustomLinks").classList.toggle("hidden", isEdit);
  $("#tabCustomYaml").classList.toggle("hidden", isEdit);
  $("#tabEditYaml").classList.toggle("hidden", !isEdit);
  $("#customModeTabs").classList.remove("hidden");
}

function openAddCustomModal() {
  EDIT_ORIGINAL_NAME = null;
  EDIT_ORIGINAL_RAW = null;
  $("#customModalTitle").textContent = "添加自定义节点";
  setCustomTabsForMode(false);
  setCustomMode("form");
  $("#cnName").value = "";
  $("#cnType").value = "vless";
  $("#cnServer").value = "";
  $("#cnPort").value = "443";
  $("#cnTls").checked = true;
  $("#cnSkipCert").checked = false;
  $("#cnUdp").checked = true;
  $("#cnLinksText").value = "";
  $("#cnYamlText").value = "";
  $("#cnEditYamlText").value = "";
  $("#customModalErr").textContent = "";
  renderDynamicFields({});
  $("#customModal").classList.remove("hidden");
}

async function openEditCustomNode(name) {
  let node = (STATE.nodes || []).find((x) => x.name === name);
  try {
    const res = await api("/api/nodes");
    if (res.ok && Array.isArray(res.nodes)) {
      node = res.nodes.find((x) => x.name === name) || node;
    }
  } catch (e) {}
  const raw = (node && node.raw) ? JSON.parse(JSON.stringify(node.raw)) : (node ? JSON.parse(JSON.stringify(node)) : {});
  EDIT_ORIGINAL_NAME = name;
  EDIT_ORIGINAL_RAW = raw;
  $("#customModalTitle").textContent = `编辑自建节点：${name}`;
  setCustomTabsForMode(true);
  setCustomMode("form");
  $("#cnName").value = raw.name || node?.name || "";
  $("#cnType").value = raw.type || node?.type || "socks5";
  $("#cnServer").value = raw.server || node?.server || "";
  $("#cnPort").value = raw.port || node?.port || "";
  $("#cnTls").checked = !!raw.tls;
  $("#cnSkipCert").checked = !!raw["skip-cert-verify"];
  $("#cnUdp").checked = raw.udp !== false;
  $("#cnEditYamlText").value = JSON.stringify(raw, null, 2);
  $("#customModalErr").textContent = "";
  renderDynamicFields(raw);
  $("#customModal").classList.remove("hidden");
}

function closeCustomModal() {
  $("#customModal").classList.add("hidden");
}
$("#openCustomModal").addEventListener("click", openAddCustomModal);
$("#closeCustomModal").addEventListener("click", closeCustomModal);
$("#cancelCustomModal").addEventListener("click", closeCustomModal);

function buildCustomNodeFromForm(origRaw) {
  const name = $("#cnName").value.trim();
  const type = $("#cnType").value;
  const server = $("#cnServer").value.trim();
  const port = Number($("#cnPort").value);
  if (!name) throw new Error("请填写节点名称");
  if (!server) throw new Error("请填写服务器地址");
  if (!port || port < 1 || port > 65535) throw new Error("请填写有效的端口 (1-65535)");

  const raw = origRaw ? JSON.parse(JSON.stringify(origRaw)) : {};
  const managedKeys = new Set(["name", "type", "server", "port", "udp"]);
  raw.name = name;
  raw.type = type;
  raw.server = server;
  raw.port = port;
  raw.udp = $("#cnUdp").checked;

  if (type !== "ss") {
    managedKeys.add("skip-cert-verify");
    raw["skip-cert-verify"] = $("#cnSkipCert").checked;
    if (type !== "hysteria2" && type !== "tuic") {
      managedKeys.add("tls");
      raw.tls = $("#cnTls").checked;
    }
  }

  const getF = (k) => ($("#cnf_" + k)?.value ?? "").trim();
  const fields = PROTO_FIELDS[type] || [];

  if (fields.includes("username")) {
    managedKeys.add("username");
    raw.username = getF("username");
  }
  if (fields.includes("password")) {
    managedKeys.add("password");
    raw.password = getF("password");
  }
  if (fields.includes("uuid")) {
    managedKeys.add("uuid");
    raw.uuid = getF("uuid");
  }
  if (fields.includes("cipher")) {
    managedKeys.add("cipher");
    raw.cipher = getF("cipher");
  }
  if (fields.includes("alterId")) {
    managedKeys.add("alterId");
    const aid = getF("alterId");
    raw.alterId = aid === "" ? "" : Number(aid);
  }
  if (fields.includes("flow")) {
    managedKeys.add("flow");
    raw.flow = getF("flow");
  }
  if (fields.includes("fingerprint")) {
    managedKeys.add("client-fingerprint");
    raw["client-fingerprint"] = getF("fingerprint");
  }
  if (fields.includes("alpn")) {
    managedKeys.add("alpn");
    const alpnStr = getF("alpn");
    raw.alpn = alpnStr ? alpnStr.split(",").map((s) => s.trim()).filter(Boolean) : [];
  }
  if (fields.includes("sni")) {
    if (type === "vmess" || type === "vless") {
      managedKeys.add("servername");
      raw.servername = getF("sni");
    } else {
      managedKeys.add("sni");
      raw.sni = getF("sni");
    }
  }
  if (fields.includes("network")) {
    managedKeys.add("network");
    managedKeys.add("ws-opts");
    managedKeys.add("grpc-opts");
    const net = getF("network") || "tcp";
    raw.network = net;
    if (net === "ws") {
      const wsOpts = (raw["ws-opts"] && typeof raw["ws-opts"] === "object") ? { ...raw["ws-opts"] } : {};
      wsOpts.path = getF("ws_path");
      const headers = (wsOpts.headers && typeof wsOpts.headers === "object") ? { ...wsOpts.headers } : {};
      headers.Host = getF("ws_host");
      wsOpts.headers = headers;
      raw["ws-opts"] = wsOpts;
      delete raw["grpc-opts"];
    } else if (net === "grpc") {
      const grpcOpts = (raw["grpc-opts"] && typeof raw["grpc-opts"] === "object") ? { ...raw["grpc-opts"] } : {};
      grpcOpts["grpc-service-name"] = getF("grpc_service");
      raw["grpc-opts"] = grpcOpts;
      delete raw["ws-opts"];
    } else {
      delete raw["ws-opts"];
      delete raw["grpc-opts"];
    }
  }
  if (fields.includes("reality_pk")) {
    managedKeys.add("reality-opts");
    const pk = getF("reality_pk");
    const sid = getF("reality_sid");
    if (pk || sid) {
      const ro = (raw["reality-opts"] && typeof raw["reality-opts"] === "object") ? { ...raw["reality-opts"] } : {};
      ro["public-key"] = pk;
      ro["short-id"] = sid;
      raw["reality-opts"] = ro;
    } else {
      delete raw["reality-opts"];
    }
  }
  if (fields.includes("obfs")) {
    managedKeys.add("obfs");
    managedKeys.add("obfs-password");
    raw.obfs = getF("obfs");
    raw["obfs-password"] = getF("obfs_password");
  }
  if (fields.includes("congestion")) {
    managedKeys.add("congestion-controller");
    raw["congestion-controller"] = getF("congestion");
  }
  if (fields.includes("udp_relay")) {
    managedKeys.add("udp-relay-mode");
    raw["udp-relay-mode"] = getF("udp_relay");
  }

  return { node: { name, type, server, port, raw }, managedKeys: Array.from(managedKeys) };
}

async function submitCustomModal() {
  const errEl = $("#customModalErr");
  errEl.textContent = "";
  const btn = $("#submitCustomModal");
  btn.disabled = true;
  try {
    let r;
    if (EDIT_ORIGINAL_NAME) {
      if (CUSTOM_MODE === "edit-yaml") {
        const yaml = $("#cnEditYamlText").value.trim();
        if (!yaml) throw new Error("请填写节点 YAML 或 JSON 配置");
        r = await api("/api/nodes/custom", {
          method: "PUT",
          body: { orig_name: EDIT_ORIGINAL_NAME, mode: "yaml", yaml },
        });
      } else {
        const { node, managedKeys } = buildCustomNodeFromForm(EDIT_ORIGINAL_RAW);
        r = await api("/api/nodes/custom", {
          method: "PUT",
          body: { orig_name: EDIT_ORIGINAL_NAME, mode: "form", node, managed_keys: managedKeys },
        });
      }
    } else if (CUSTOM_MODE === "form") {
      const { node } = buildCustomNodeFromForm(null);
      r = await api("/api/nodes/custom", { method: "POST", body: { mode: "form", node } });
    } else if (CUSTOM_MODE === "links") {
      const links = $("#cnLinksText").value.trim();
      if (!links) throw new Error("请粘贴至少一条分享链接");
      r = await api("/api/nodes/custom", { method: "POST", body: { mode: "links", links } });
    } else {
      const yaml = $("#cnYamlText").value.trim();
      if (!yaml) throw new Error("请粘贴 Clash YAML 片段");
      r = await api("/api/nodes/custom", { method: "POST", body: { mode: "yaml", yaml } });
    }
    if (!r.ok) {
      errEl.textContent = r.error || "保存失败";
      return;
    }
    closeCustomModal();
    toast(EDIT_ORIGINAL_NAME ? "自建节点已更新" : `已添加自定义节点${r.added ? "（" + r.added + " 个）" : ""}`);
    await refreshState();
  } catch (err) {
    errEl.textContent = err.message || String(err);
  } finally {
    btn.disabled = false;
  }
}

$("#submitCustomModal").addEventListener("click", submitCustomModal);
$("#customMode-form").addEventListener("submit", (e) => {
  e.preventDefault();
  submitCustomModal();
});

// ---------- 导出 Clash YAML 弹窗（/api/nodes/clash） ----------
let CLASH_SINGLE_NAME = "";

function setSingleScopeOption(name) {
  const sel = $("#clashExportScope");
  let opt = sel.querySelector('option[value="single"]');
  if (name) {
    if (!opt) {
      opt = document.createElement("option");
      opt.value = "single";
      sel.appendChild(opt);
    }
    opt.textContent = `当前节点：${name}`;
    sel.value = "single";
  } else if (opt) {
    opt.remove();
  }
}

async function fetchClashExport() {
  const scope = $("#clashExportScope").value;
  const group = ($("#clashGroupName").value || "Flapp").trim() || "Flapp";
  const body = { scope, group };
  if (scope === "custom") {
    const customNodes = (STATE?.nodes || []).filter((n) => n.custom);
    if (customNodes.length === 0) {
      toast("当前筛选没有可导出的节点", true);
      $("#clashYamlPreview").textContent = "当前筛选没有可导出的节点";
      $("#clashExportMeta").textContent = "";
      return;
    }
    body.custom_only = true;
  }
  if (scope === "filtered") {
    const names = getFilteredNodes().map((n) => n.name);
    if (names.length === 0) {
      toast("当前筛选没有可导出的节点", true);
      $("#clashYamlPreview").textContent = "当前筛选没有可导出的节点";
      $("#clashExportMeta").textContent = "";
      return;
    }
    body.names = names;
  }
  if (scope === "all") {
    if ((STATE?.nodes || []).length === 0) {
      toast("当前筛选没有可导出的节点", true);
      $("#clashYamlPreview").textContent = "当前筛选没有可导出的节点";
      $("#clashExportMeta").textContent = "";
      return;
    }
  }
  if (scope === "single" && CLASH_SINGLE_NAME) body.names = [CLASH_SINGLE_NAME];

  $("#clashYamlPreview").textContent = "正在生成 Clash 配置…";
  $("#clashExportMeta").textContent = "";
  try {
    const res = await fetch("/api/nodes/clash", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body),
    });
    if (res.status === 401) { showLogin(); return; }
    const ct = res.headers.get("Content-Type") || "";
    if (ct.includes("application/json")) {
      const data = await res.json();
      if (!data.ok) {
        $("#clashYamlPreview").textContent = data.error || "生成失败";
        return;
      }
      $("#clashYamlPreview").textContent = data.yaml || "";
      $("#clashExportMeta").textContent = data.count !== undefined ? `共 ${data.count} 个节点` : "";
    } else {
      const txt = await res.text();
      if (!res.ok) { $("#clashYamlPreview").textContent = txt || "生成失败"; return; }
      $("#clashYamlPreview").textContent = txt;
    }
  } catch (err) {
    $("#clashYamlPreview").textContent = "请求失败：" + (err.message || err);
  }
}

function openClashExportModal(scope = "all", singleName = "") {
  CLASH_SINGLE_NAME = singleName || "";
  setSingleScopeOption(CLASH_SINGLE_NAME);
  if (!CLASH_SINGLE_NAME) $("#clashExportScope").value = scope;
  $("#clashExportModal").classList.remove("hidden");
  fetchClashExport();
}

function closeClashExportModal() {
  $("#clashExportModal").classList.add("hidden");
}
$("#openClashExportModal").addEventListener("click", () => openClashExportModal("all"));
$("#closeClashExportModal").addEventListener("click", closeClashExportModal);
$("#closeClashExportFoot").addEventListener("click", closeClashExportModal);
$("#clashExportScope").addEventListener("change", fetchClashExport);
$("#refreshClashExport").addEventListener("click", fetchClashExport);

$("#copyClashYaml").addEventListener("click", async () => {
  const txt = $("#clashYamlPreview").textContent;
  if (!txt || txt.startsWith("正在生成")) return;
  if (await copyText(txt)) toast("已复制 Clash YAML");
  else toast("复制失败，请手动选中复制", true);
});

$("#downloadClashYaml").addEventListener("click", () => {
  const txt = $("#clashYamlPreview").textContent;
  if (!txt || txt.startsWith("正在生成")) return;
  const blob = new Blob([txt], { type: "text/yaml;charset=utf-8" });
  const a = document.createElement("a");
  a.href = URL.createObjectURL(blob);
  const name = ($("#clashGroupName").value || "flapp").trim().replace(/[^\w\-.]+/g, "_") || "flapp";
  a.download = `${name}.yaml`;
  document.body.appendChild(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(a.href), 1000);
});

// ---------- 通用确认弹窗 ----------
let CONFIRM_CB = null;
function confirmAction(message, onOk) {
  CONFIRM_CB = onOk;
  $("#confirmMessage").textContent = message;
  $("#confirmModal").classList.remove("hidden");
}
function closeConfirmModal() {
  $("#confirmModal").classList.add("hidden");
  CONFIRM_CB = null;
}
$("#closeConfirmModal").addEventListener("click", closeConfirmModal);
$("#cancelConfirmModal").addEventListener("click", closeConfirmModal);
$("#okConfirmModal").addEventListener("click", async () => {
  const cb = CONFIRM_CB;
  closeConfirmModal();
  if (cb) await cb();
});

// 点击遮罩或 Esc 关闭弹窗
$("#customModal").addEventListener("click", (e) => {
  if (e.target === $("#customModal")) closeCustomModal();
});
$("#clashExportModal").addEventListener("click", (e) => {
  if (e.target === $("#clashExportModal")) closeClashExportModal();
});
$("#confirmModal").addEventListener("click", (e) => {
  if (e.target === $("#confirmModal")) closeConfirmModal();
});
document.addEventListener("keydown", (e) => {
  if (e.key === "Escape") {
    closeCustomModal();
    closeClashExportModal();
    closeConfirmModal();
  }
});

// ---------- 链式代理 ----------
function renderChainOrderHint() {
  const el = $("#chainOrderHint");
  if (!el) return;
  const auto = !!($("#autoEntry") && $("#autoEntry").checked);
  if (auto) {
    el.textContent = "已开启自动入口，保存时将清空手动入口列表";
  } else if (CHAIN_ENTRY_ORDER.length === 0) {
    el.textContent = "当前未选入口节点（将直连出口节点）";
  } else {
    el.textContent = "当前顺序：" + CHAIN_ENTRY_ORDER.join(" → ");
  }
}

function syncChainEntryOrderFromSelect() {
  const sel = $("#entrySelect");
  if (!sel) return;
  const selected = new Set(Array.from(sel.selectedOptions).map((o) => o.value));
  CHAIN_ENTRY_ORDER = CHAIN_ENTRY_ORDER.filter((n) => selected.has(n));
  for (const n of selected) {
    if (!CHAIN_ENTRY_ORDER.includes(n)) CHAIN_ENTRY_ORDER.push(n);
  }
  renderChainOrderHint();
}

function updateAutoEntryUI() {
  const cb = $("#autoEntry");
  const auto = !!(cb && cb.checked);
  const sel = $("#entrySelect");
  if (sel) { sel.disabled = auto; sel.style.opacity = auto ? "0.45" : "1"; }
  const hint = $("#autoEntryHint");
  if (hint) {
    const now = ((STATE?.routes || {}).b || {}).entry_now;
    const exit = ($("#exitSelect")?.value) || ((STATE?.chain || {}).exit) || "—";
    hint.textContent = auto
      ? `当前自动入口：${now || "测速中…"}；出口：${exit}`
      : "勾选后第一跳由测速结果实时决定，出口仍是你选的节点";
  }
  renderChainOrderHint();
}

function renderChain() {
  const names = (STATE.nodes || []).map((n) => n.name);
  const chain = STATE.chain || {};
  const rawEntries = Array.isArray(chain.entry)
    ? chain.entry
    : (Array.isArray(chain.entries) ? chain.entries : []);
  CHAIN_ENTRY_ORDER = rawEntries.filter((n) => names.includes(n));
  $("#entrySelect").innerHTML = names.map((n) =>
    `<option value="${escAttr(n)}" ${CHAIN_ENTRY_ORDER.includes(n) ? "selected" : ""}>${esc(n)}</option>`).join("");
  $("#exitSelect").innerHTML = names.map((n) =>
    `<option value="${escAttr(n)}" ${chain.exit === n ? "selected" : ""}>${esc(n)}</option>`).join("");
  const cb = $("#autoEntry");
  if (cb) cb.checked = !!chain.auto_entry;
  updateAutoEntryUI();
}

$("#autoEntry").addEventListener("change", updateAutoEntryUI);
$("#entrySelect").addEventListener("change", syncChainEntryOrderFromSelect);

$("#saveChain").addEventListener("click", async () => {
  const auto = $("#autoEntry").checked;
  const entries = auto ? [] : CHAIN_ENTRY_ORDER.slice();
  const exit = $("#exitSelect").value;
  const r = await api("/api/chain", { body: { exit, entries, auto_entry: auto } });
  $("#chainMsg").textContent = r.ok ? r.message : (r.error || "保存失败");
  if (r.ok) { clearDirty("#autoEntry", "#entrySelect", "#exitSelect"); await refreshState(); toast(r.message); }
});

// ---------- 代理入口与修改密码 ----------
function renderInbound() {
  const i = STATE.inbound || {};
  const host = entryHost();
  const pa = i.port || 7890;
  const pb = i.port_b || (pa + 1);
  setVal("#inListen", i.listen || "0.0.0.0");
  setVal("#inHost", (i.host || "").trim());
  setVal("#inPort", pa);
  setVal("#inPortB", pb);
  setVal("#inUser", i.user || "");
  setVal("#inPass", i.password || "");
  const authPrefix = (i.user || i.password) ? `${i.user}:${i.password}@` : "";
  $("#usageBox").textContent =
`# A 口 ${pa}：自动选择延迟最低的节点（内核 url-test 持续测速，自动切换）
curl -x http://${authPrefix}${host}:${pa} https://ipinfo.io/json

# B 口 ${pb}：链式代理（入口 → 出口，在「链式代理」页自定义）
curl -x http://${authPrefix}${host}:${pb} https://ipinfo.io/json

# 两个口都同时支持 HTTP 与 SOCKS5，账号密码相同（同时留空表示免鉴权）
# 浏览器/系统代理：地址 ${host}，端口 ${pa}（最快）或 ${pb}（链式），协议 HTTP 或 SOCKS5
# 用户名: ${i.user || "（免鉴权）"}
# 密码: ${i.password || "（免鉴权）"}`;
}

$("#saveInbound").addEventListener("click", async () => {
  const r = await api("/api/inbound", {
    body: {
      listen: $("#inListen").value,
      host: $("#inHost").value,
      port: Number($("#inPort").value),
      port_b: Number($("#inPortB").value),
      user: $("#inUser").value, password: $("#inPass").value,
    },
  });
  $("#inboundMsg").textContent = r.ok ? r.message : (r.error || "保存失败");
  if (r.ok) {
    clearDirty("#inListen", "#inHost", "#inPort", "#inPortB", "#inUser", "#inPass");
    await refreshState();
    toast(r.message);
  }
});

$("#savePw").addEventListener("click", async () => {
  const r = await api("/api/admin/password", { body: { old: $("#pwOld").value, new: $("#pwNew").value } });
  $("#pwMsg").textContent = r.ok ? "已修改" : (r.error || "失败");
});

// ---------- 概览动作 ----------
$("#refreshSub").addEventListener("click", async () => {
  const btn = $("#refreshSub");
  btn.disabled = true;
  try {
    const r = await api("/api/sub/refresh", { body: {} });
    if (r.ok) {
      if (r.applied === false) {
        toast(r.message || "订阅已保存，但内核重启失败，请检查内核状态", true);
      } else {
        toast("订阅已刷新，节点 " + r.nodes + " 个" + (r.via === "via-node" ? "（经节点回环）" : ""));
      }
      await refreshState();
    } else {
      toast(r.error || "刷新失败", true);
    }
  } finally {
    btn.disabled = false;
  }
});

$("#selfcheck").addEventListener("click", async () => {
  const box = $("#selfcheckBox");
  box.textContent = "检查中…";
  const r = await api("/api/selfcheck");
  if (!r.ok) { box.textContent = r.error || "自检失败"; return; }
  box.textContent = (r.items || []).map((i) =>
    (i.ok ? "✓ " : "✗ ") + i.name + "  —  " + i.detail).join("\n");
});

$("#recheck").addEventListener("click", async () => {
  $("#healthLine").textContent = "检查中…";
  const r = await api("/api/health", { body: {} });
  if (r.ok) toast("A/B 两口延迟已更新");
  await refreshState();
});

$("#panelDiscover").addEventListener("click", async () => {
  $("#panelMsg").textContent = "正在按客户端方式拉取远程配置（remote-config.json）…";
  const r = await api("/api/panel/discover");
  if (r.ok) {
    const d = r.domains || [];
    if (d.length) $("#panelBase").value = d[0].startsWith("http") ? d[0] : "https://" + d[0];
    $("#panelMsg").textContent = `发现 ${d.length} 个域名（${r.via}）：` + d.join("、") +
      (r.api_prefix ? `；API 前缀 ${r.api_prefix}` : "");
  } else {
    const lines = (r.errors || []).map((e) => `  ${e.via} ${e.source}: ${e.error}`);
    $("#panelMsg").textContent = (r.error || "发现失败") + (r.hint ? "\n" + r.hint : "") +
      (lines.length ? "\n" + lines.join("\n") : "");
  }
});

$("#panelLogin").addEventListener("click", async () => {
  const btn = $("#panelLogin");
  btn.disabled = true;
  $("#panelMsg").textContent = "登录中…（面板不可达时最长约 45 秒）";
  try {
    const r = await api("/api/panel/login", {
      body: {
        base: $("#panelBase").value.trim(),
        email: $("#panelEmail").value.trim(),
        password: $("#panelPass").value,
        fetch_proxy: $("#fetchProxy").value.trim(),
        api_prefix: $("#apiPrefix").value.trim(),
      },
    });
    if (r.ok) {
      clearDirty("#panelBase", "#panelEmail", "#apiPrefix", "#fetchProxy");
      $("#panelMsg").textContent = "登录成功，订阅地址已获取";
      const rr = await api("/api/sub/refresh", { body: {} });
      if (rr.ok) {
        if (rr.applied === false) {
          toast(rr.message || "已拉取节点，但内核重启失败，请检查内核状态", true);
        } else {
          toast("已拉取 " + rr.nodes + " 个节点");
        }
      } else {
        toast(rr.error || "订阅拉取失败", true);
      }
      await refreshState();
    } else {
      const detail = (r.errors && r.errors.length) ? "\n" + r.errors.join("\n") : "";
      $("#panelMsg").textContent = (r.error || "登录失败") + (r.hint ? "\n" + r.hint : "") + detail;
    }
  } catch (err) {
    $("#panelMsg").textContent = err.message || "登录请求失败";
  } finally {
    btn.disabled = false;
  }
});

$("#saveAuto").addEventListener("click", async () => {
  const hours = Number($("#subAuto").value || 0);
  const r = await api("/api/sub/auto", { body: { hours } });
  $("#autoMsg").textContent = r.ok ? (hours > 0 ? `已设置每 ${hours} 小时自动刷新` : "已关闭自动刷新") : (r.error || "保存失败");
  if (r.ok) clearDirty("#subAuto");
});
$("#relogin").addEventListener("click", () => { $$("nav button")[0].click(); $("#panelPass").focus(); });

$("#manualImport").addEventListener("click", async () => {
  $("#manualMsg").textContent = "导入中…";
  const r = await api("/api/sub/manual", {
    body: { url: $("#manualUrl").value.trim(), text: $("#manualText").value },
  });
  $("#manualMsg").textContent = r.ok ? ("成功：" + (r.nodes || 0) + " 个节点") : (r.error || "失败");
  if (r.ok) {
    if (r.applied === false) {
      toast(r.message || "订阅已保存，但内核重启失败，请检查内核状态", true);
    }
    await refreshState();
  }
});

$("#engineStart").addEventListener("click", () => engineAction("start"));
$("#engineStop").addEventListener("click", () => engineAction("stop"));
$("#engineRestart").addEventListener("click", () => engineAction("restart"));

async function engineAction(action) {
  const r = await api("/api/engine?action=" + action, { body: {} });
  if (r.ok) { toast("操作成功"); await refreshState(); }
  else toast(r.error || "操作失败", true);
}

$("#importClient").addEventListener("click", async () => {
  const box = $("#clientJson");
  let payload;
  try { payload = JSON.parse(box.value); } catch (e) { $("#clientMsg").textContent = "JSON 格式错误"; return; }
  $("#clientMsg").textContent = "导入中…";
  const r = await api("/api/import/client", { body: payload });
  if (!r.ok) { $("#clientMsg").textContent = r.error || "导入失败"; return; }
  $("#clientMsg").textContent = `新增 ${r.added} 个节点，跳过 ${r.skipped}` + (r.subscribe_set ? "，已设置订阅地址" : "");
  if (r.applied === false) {
    toast(r.message || "客户端配置已保存，但内核重启失败，请检查内核状态", true);
  }
  await refreshState();
  if (r.warnings && r.warnings.length) toast(r.warnings.join("；"), true);
});

async function loadLogs() {
  const r = await api("/api/logs?n=300");
  if (r.ok) {
    const box = $("#logBox");
    box.textContent = (r.lines || []).join("\n") || "（暂无日志）";
    box.scrollTop = box.scrollHeight;
  }
}
$("#reloadLogs").addEventListener("click", loadLogs);

function setVal(sel, v) {
  const el = document.querySelector(sel);
  if (!el) return;
  if (document.activeElement === el || el.dataset.dirty === "1") return;
  el.value = v;
}

function esc(s) {
  return String(s == null ? "" : s).replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));
}
function escAttr(s) { return esc(s); }

(async function boot() {
  bindDirtyTracking();
  try {
    const r = await fetch("/api/state");
    if (r.status === 200) { showApp(); await refreshState(); }
    else showLogin();
  } catch (e) { showLogin(); }
  setInterval(async () => {
    if (document.hidden || POLL_IN_FLIGHT || $("#app").classList.contains("hidden")) return;
    POLL_IN_FLIGHT = true;
    const seq = ++STATE_SEQ;
    try {
      const s = await api("/api/state");
      if (!s.ok || seq < LAST_APPLIED_SEQ) return;
      LAST_APPLIED_SEQ = seq;
      mergeClientDelays(s);
      STATE = s;
      try {
        renderEntry();
        renderOverview();
        if (!isDirty("#speedHours")) renderNodes();
        if (!isDirty("#autoEntry") && !isDirty("#entrySelect") && !isDirty("#exitSelect")) renderChain();
      } catch (e) {}
    } catch (e) {
    } finally {
      POLL_IN_FLIGHT = false;
    }
  }, 15000);
})();
