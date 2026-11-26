const $ = (s) => document.querySelector(s);
const $$ = (s) => Array.from(document.querySelectorAll(s));
let STATE = null;
let LAST_NODES = [];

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
  const s = await api("/api/state");
  if (!s.ok) return;
  STATE = s;
  // 单个渲染块出错不应让整页空白（例如某个元素缺失）
  for (const fn of [renderEntry, renderOverview, renderNodes, renderChain, renderInbound]) {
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
  if (empty) return true;                       // 没节点，直接拉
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
    await refreshState();
    return true;
  }
  const detail = (r.details && r.details.length) ? "：" + r.details.join("；") : "";
  $("#clashMsg").textContent = (r.error || "拉取失败") + detail + (r.hint ? "。" + r.hint : "");
  return false;
}

let CLASH_INITED = false;
function initClash(state) {
  if (CLASH_INITED) return; // 只在页面加载后跑一次，避免每 15 秒轮询触发自动拉取
  CLASH_INITED = true;
  // 浏览器里存着就优先用；换浏览器时退回服务端保存的地址
  const local = lsGet(CLASH_LS.url, "");
  const url = local || (state && state.sub_url) || "";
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
  const pw = (withRealPass || SHOW_PASS) ? i.password : "••••••";
  return `http://${i.user}:${pw}@${entryHost()}:${port}`;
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
  } else if ((STATE.chain || {}).auto_entry) {
    bNode = `自动最快 ${b.entry_now || "…"} → ${(STATE.chain || {}).exit || ""}`;
  } else {
    bNode = b.now;
  }
  if (b.delay > 0) bNode += ` · ${b.delay}ms`;
  $("#entryANode").textContent = `当前：${aNode}`;
  $("#entryBNode").textContent = `当前：${bNode}`;
  $("#entryAAddr").textContent = entryURL(pa);
  $("#entryBAddr").textContent = entryURL(pb);
  $("#entryHint").textContent = `地址取自${(i.host || "").trim() ? "「对外地址」设置" : "当前浏览器地址"}，可在「代理入口」页改成域名`;
  renderExportLinks();
}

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
  const name = $("#exportName");
  if (name && document.activeElement !== name) name.value = STATE?.inbound?.export?.name || "";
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
  if (r.ok) { await refreshState(); toast("备注名已保存，已分发的链接仍然有效"); }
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

  // —— 当前出口：A/B 两个端口各一行，含各自延迟 ——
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
  const parts = [];
  parts.push(hA.checked_at ? (hA.ok ? `A 口 ${hA.delay}ms（${hA.target}）` : `A 口异常：${hA.error}`) : "A 口未检查");
  parts.push(hB.checked_at ? (hB.ok ? `B 口 ${hB.delay}ms（${hB.target}）` : `B 口异常：${hB.error}`) : "B 口未检查");
  const hl = $("#healthLine");
  if (hl) {
    hl.textContent = parts.join(" · ");
    hl.className = (hA.ok && hB.ok) ? "ok" : (hA.checked_at || hB.checked_at ? "bad" : "muted");
  }
  setVal("#panelEmail", (STATE.panel && STATE.panel.email) || "");
}

let SORT_DIR = 0; // 0=原始顺序，1=延迟升序，-1=延迟降序
function delayOf(name) {
  const d = (STATE.delays || {})[name];
  return (d === undefined || d <= 0) ? null : d;
}
function renderNodes() {
  const kw = ($("#nodeSearch").value || "").toLowerCase();
  const delays = STATE.delays || {};
  const sh = $("#speedHours");
  if (sh && STATE.speed_hours !== undefined && document.activeElement !== sh) sh.value = STATE.speed_hours;
  let rows = (STATE.nodes || []).filter((n) =>
    !kw || n.name.toLowerCase().includes(kw) || (n.server || "").toLowerCase().includes(kw));
  if (SORT_DIR !== 0) {
    rows = rows.slice().sort((x, y) => {
      const dx = delayOf(x.name), dy = delayOf(y.name);
      if (dx === null && dy === null) return x.name.localeCompare(y.name);
      if (dx === null) return 1;   // 未测/失败的永远排最后
      if (dy === null) return -1;
      return SORT_DIR === 1 ? dx - dy : dy - dx;
    });
  }
  const wrap = document.querySelector(".table-wrap");
  const top = wrap ? wrap.scrollTop : 0;
  $("#nodeTable tbody").innerHTML = rows.map((n) => {
    const d = delays[n.name];
    const dtxt = d === undefined ? "—" : (d > 0 ? d + " ms" : "失败");
    const dcls = d === undefined ? "" : (d > 0 ? (d < 500 ? " ok" : " warn") : " bad");
    const isA = (STATE.routes || {}).a && STATE.routes.a.now === n.name;
    const isB = (STATE.chain || {}).auto_entry && (STATE.routes || {}).b && STATE.routes.b.entry_now === n.name;
    const tag = isA ? ' <span class="tag">A口</span>' : (isB ? ' <span class="tag">B入口</span>' : "");
    return `
      <tr data-name="${escAttr(n.name)}">
        <td>${esc(n.name)}${tag}</td>
        <td><span class="tag">${esc(n.type)}</span></td>
        <td class="mono">${esc(n.server)}:${n.port}</td>
        <td class="delay${dcls}" data-delay="${escAttr(n.name)}">${dtxt}</td>
        <td>
          <button class="mini" data-act="exit">设为出口</button>
          <button class="mini" data-act="entry">加入入口</button>
          <button class="mini" data-act="test">测速</button>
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
  if (act === "exit") {
    $("#exitSelect").value = name;
    toast("已选择出口：" + name);
    return;
  }
  if (act === "entry") {
    const opt = Array.from($("#entrySelect").options).find((o) => o.value === name);
    if (opt) opt.selected = true;
    toast("已加入入口：" + name);
  }
});

async function testNode(name) {
  const cell = document.querySelector(`[data-delay="${CSS.escape(name)}"]`);
  if (cell) cell.textContent = "…";
  const r = await api("/api/node/delay", { body: { name } });
  if (cell) {
    if (r.ok) { cell.textContent = r.delay + " ms"; cell.className = "delay " + (r.delay < 500 ? "ok" : "warn"); }
    else { cell.textContent = "失败"; cell.className = "delay bad"; }
  }
}

$("#saveSpeed").addEventListener("click", async () => {
  const hours = Number($("#speedHours").value || 0);
  const r = await api("/api/speed/auto", { body: { hours } });
  $("#speedMsg").textContent = r.ok
    ? (hours > 0 ? `已设置每 ${hours} 小时自动测速` : "已关闭自动测速")
    : (r.error || "保存失败");
  if (r.ok) await refreshState();
});

$("#testAll").addEventListener("click", async () => {
  $("#nodeMsg").textContent = "测速中…（并发）";
  const r = await api("/api/nodes/speedtest", { body: {} });
  if (!r.ok) { $("#nodeMsg").textContent = r.error || "测速失败"; return; }
  const ok = (r.results || []).filter((x) => x.ok).length;
  $("#nodeMsg").textContent = `完成：${ok}/${(r.results || []).length} 可用` + (r.best ? `，最快 ${r.best}` : "");
  await refreshState();
  toast(r.best ? "最快节点：" + r.best : "无可测节点");
});
$("#nodeSearch").addEventListener("input", renderNodes);

function renderChain() {
  const names = (STATE.nodes || []).map((n) => n.name);
  const chain = STATE.chain || {};
  $("#entrySelect").innerHTML = names.map((n) =>
    `<option value="${escAttr(n)}" ${(chain.entry || []).includes(n) ? "selected" : ""}>${esc(n)}</option>`).join("");
  $("#exitSelect").innerHTML = names.map((n) =>
    `<option value="${escAttr(n)}" ${chain.exit === n ? "selected" : ""}>${esc(n)}</option>`).join("");
  const auto = !!chain.auto_entry;
  const cb = $("#autoEntry");
  if (cb) cb.checked = auto;
  const sel = $("#entrySelect");
  if (sel) { sel.disabled = auto; sel.style.opacity = auto ? "0.45" : "1"; }
  const hint = $("#autoEntryHint");
  if (hint) {
    const now = ((STATE.routes || {}).b || {}).entry_now;
    hint.textContent = auto
      ? `当前自动入口：${now || "测速中…"}；出口：${chain.exit || "—"}`
      : "勾选后第一跳由测速结果实时决定，出口仍是你选的节点";
  }
}

$("#autoEntry").addEventListener("change", renderChain);

$("#saveChain").addEventListener("click", async () => {
  const auto = $("#autoEntry").checked;
  const entries = auto ? [] : Array.from($("#entrySelect").selectedOptions).map((o) => o.value);
  const exit = $("#exitSelect").value;
  const r = await api("/api/chain", { body: { exit, entries, auto_entry: auto } });
  $("#chainMsg").textContent = r.ok ? r.message : (r.error || "保存失败");
  if (r.ok) { await refreshState(); toast(r.message); }
});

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
  $("#usageBox").textContent =
`# A 口 ${pa}：自动选择延迟最低的节点（内核 url-test 持续测速，自动切换）
curl -x http://${i.user}:${i.password}@${host}:${pa} https://ipinfo.io/json

# B 口 ${pb}：链式代理（入口 → 出口，在「链式代理」页自定义）
curl -x http://${i.user}:${i.password}@${host}:${pb} https://ipinfo.io/json

# 两个口都同时支持 HTTP 与 SOCKS5，账号密码相同
# 浏览器/系统代理：地址 ${host}，端口 ${pa}（最快）或 ${pb}（链式），协议 HTTP 或 SOCKS5
# 用户名: ${i.user}
# 密码: ${i.password}`;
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
  if (r.ok) { await refreshState(); toast(r.message); }
});

$("#savePw").addEventListener("click", async () => {
  const r = await api("/api/admin/password", { body: { old: $("#pwOld").value, new: $("#pwNew").value } });
  $("#pwMsg").textContent = r.ok ? "已修改" : (r.error || "失败");
});

$("#refreshSub").addEventListener("click", async () => {
  $("#refreshSub").disabled = true;
  const r = await api("/api/sub/refresh", { body: {} });
  $("#refreshSub").disabled = false;
  if (r.ok) { toast("订阅已刷新，节点 " + r.nodes + " 个" + (r.via === "via-node" ? "（经节点回环）" : "")); await refreshState(); }
  else toast(r.error || "刷新失败", true);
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
  btn.disabled = true;                       // 防止连点：每次点击都是 6 次面板请求
  setTimeout(() => { btn.disabled = false; }, 30000);
  $("#panelMsg").textContent = "登录中…（面板不可达时最长约 45 秒）";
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
    $("#panelMsg").textContent = "登录成功，订阅地址已获取";
    const rr = await api("/api/sub/refresh", { body: {} });
    if (rr.ok) toast("已拉取 " + rr.nodes + " 个节点");
    else toast(rr.error || "订阅拉取失败", true);
    await refreshState();
  } else {
    const detail = (r.errors && r.errors.length) ? "\n" + r.errors.join("\n") : "";
    $("#panelMsg").textContent = (r.error || "登录失败") + (r.hint ? "\n" + r.hint : "") + detail;
  }
});


$("#saveAuto").addEventListener("click", async () => {
  const hours = Number($("#subAuto").value || 0);
  const r = await api("/api/sub/auto", { body: { hours } });
  $("#autoMsg").textContent = r.ok ? (hours > 0 ? `已设置每 ${hours} 小时自动刷新` : "已关闭自动刷新") : (r.error || "保存失败");
});
$("#relogin").addEventListener("click", () => { $$("nav button")[0].click(); $("#panelPass").focus(); });

$("#manualImport").addEventListener("click", async () => {
  $("#manualMsg").textContent = "导入中…";
  const r = await api("/api/sub/manual", {
    body: { url: $("#manualUrl").value.trim(), text: $("#manualText").value },
  });
  $("#manualMsg").textContent = r.ok ? ("成功：" + (r.nodes || 0) + " 个节点") : (r.error || "失败");
  if (r.ok) await refreshState();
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
  // 正在编辑的输入框不覆盖，避免 15 秒轮询把用户输入冲掉
  if (el && document.activeElement !== el) el.value = v;
}

function esc(s) {
  return String(s == null ? "" : s).replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));
}
function escAttr(s) { return esc(s); }

(async function boot() {
  try {
    const r = await fetch("/api/state");
    if (r.status === 200) { showApp(); await refreshState(); }
    else showLogin();
  } catch (e) { showLogin(); }
  setInterval(async () => {
    if (!$("#app").classList.contains("hidden")) {
      try { const s = await api("/api/state"); if (s.ok) { STATE = s; try { renderEntry(); renderOverview(); } catch (e) {} } } catch (e) {}
    }
  }, 15000);
})();
