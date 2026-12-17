"use strict";

const state = {
  user: null,
  isAdmin: false,
  permissions: [],
  view: "dashboard",
  viewToken: {},
  expandedJobs: new Set(),
  jobOutputs: {},
  jobOutputStatus: {},
  jobsSignature: "",
  jobsTimer: null,
  jobsLoading: false,
  auditLogs: [],
  auditLoading: false,
  users: [],
  usersMore: false,
  usersLoading: false,
  usersNextBefore: 0,
};

const $ = (sel) => document.querySelector(sel);

let pendingRequests = 0;
function progressStart() {
  pendingRequests++;
  const el = $("#progress");
  if (el) el.classList.add("active");
}
function progressEnd() {
  pendingRequests = Math.max(0, pendingRequests - 1);
  if (pendingRequests === 0) {
    const el = $("#progress");
    if (el) {
      setTimeout(() => {
        if (pendingRequests === 0) el.classList.remove("active");
      }, 220);
    }
  }
}

function getCookie(name) {
  const prefix = name + "=";
  for (const part of document.cookie.split(";")) {
    const v = part.trim();
    if (v.startsWith(prefix)) {
      try {
        return decodeURIComponent(v.slice(prefix.length));
      } catch {
        return "";
      }
    }
  }
  return "";
}

function esc(value) {
  return String(value == null ? "" : value)
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;")
    .replace(/'/g, "&#39;");
}

function fmtTime(unix) {
  if (!unix) return "-";
  const d = new Date(unix * 1000);
  if (Number.isNaN(d.getTime())) return "-";
  return d.toLocaleString();
}

function fmtBytes(n) {
  if (!n && n !== 0) return "-";
  const units = ["B", "KB", "MB", "GB"];
  let v = Number(n);
  let i = 0;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  return `${v.toFixed(v >= 10 || i === 0 ? 0 : 1)} ${units[i]}`;
}

function toast(msg, type) {
  const el = $("#toast");
  if (!el) return;
  el.textContent = msg;
  el.className = "toast " + (type || "");
  el.classList.remove("hidden");
  void el.offsetWidth;
  requestAnimationFrame(() => el.classList.add("show"));
  clearTimeout(toast._t);
  clearTimeout(toast._h);
  toast._t = setTimeout(() => {
    el.classList.remove("show");
    toast._h = setTimeout(() => {
      if (!el.classList.contains("show")) el.classList.add("hidden");
    }, 280);
  }, 3200);
}

async function api(path, opts, csrfRetry = false) {
  const options = Object.assign({ credentials: "same-origin", headers: {} }, opts || {});
  const method = (options.method || "GET").toUpperCase();
  const mutating = ["POST", "PUT", "PATCH", "DELETE"].includes(method);
  if (mutating) {
    const token = getCookie("at_csrf");
    if (token) options.headers["X-CSRF-Token"] = token;
  }
  if (options.body && typeof options.body !== "string") {
    options.headers["Content-Type"] = "application/json";
    options.body = JSON.stringify(options.body);
  }
  progressStart();
  try {
    const res = await fetch(path, options);
    const text = await res.text();
    let data = null;
    if (text) {
      try {
        data = JSON.parse(text);
      } catch (_) {
        data = { raw: text };
      }
    }
    if (!res.ok) {
      if (res.status === 403 && mutating && !csrfRetry && path !== "/api/csrf") {
        try {
          const refreshed = await fetch("/api/csrf", { credentials: "same-origin" });
          if (refreshed.ok) {
            const info = await refreshed.json().catch(() => null);
            const token = getCookie("at_csrf") || (info && info.csrf_token) || "";
            if (token) {
              options.headers = Object.assign({}, options.headers, { "X-CSRF-Token": token });
              return api(path, options, true);
            }
          }
        } catch (_) {}
      }
      if (res.status === 401 && path !== "/api/login" && path !== "/api/register") {
        state.user = null;
        state.isAdmin = false;
        state.permissions = [];
        state.expandedJobs = new Set();
        state.jobOutputs = {};
        state.jobOutputStatus = {};
        state.jobsSignature = "";
        state.auditLogs = [];
        state.auditLoading = false;
        state.users = [];
        state.usersMore = false;
        state.usersLoading = false;
        state.usersNextBefore = 0;
        state.viewToken = {};
        if (state.jobsTimer) {
          clearInterval(state.jobsTimer);
          state.jobsTimer = null;
        }
        showAuth();
      }
      const msg = (data && (data.error || data.message)) || `请求失败 (${res.status})`;
      const err = new Error(msg);
      err.status = res.status;
      err.data = data;
      throw err;
    }
    return data;
  } finally {
    progressEnd();
  }
}

/* ---------------- icons ---------------- */
function icon(name) {
  const paths = {
    dashboard: '<rect x="3" y="3" width="7" height="7" rx="1.5"/><rect x="14" y="3" width="7" height="7" rx="1.5"/><rect x="3" y="14" width="7" height="7" rx="1.5"/><rect x="14" y="14" width="7" height="7" rx="1.5"/>',
    key: '<circle cx="8" cy="15" r="4"/><path d="M10.8 12.2 20 3m-3 0h3v3"/>',
    jobs: '<circle cx="12" cy="12" r="9"/><path d="M12 7v5l3 2"/>',
    users: '<circle cx="9" cy="8" r="3.2"/><path d="M3 20c0-3.3 2.7-5.5 6-5.5s6 2.2 6 5.5"/><path d="M16 5.5a3 3 0 0 1 0 5.8M18 20c0-2.6-.8-4.4-2-5.3"/>',
    audit: '<path d="M5 3h11l3 3v15H5z"/><path d="M8 9h8M8 13h8M8 17h5"/>',
    settings: '<circle cx="12" cy="12" r="3"/><path d="M12 2v3M12 19v3M2 12h3M19 12h3M4.9 4.9l2.1 2.1M17 17l2.1 2.1M19.1 4.9 17 7M7 17l-2.1 2.1"/>',
    cpu: '<rect x="6" y="6" width="12" height="12" rx="2"/><path d="M9 2v3M15 2v3M9 19v3M15 19v3M2 9h3M2 15h3M19 9h3M19 15h3"/>',
    box: '<path d="m12 3 8 4.5v9L12 21l-8-4.5v-9z"/><path d="m4 7.5 8 4.5 8-4.5M12 12v9"/>',
    bolt: '<path d="M13 2 4 14h6l-1 8 9-12h-6z"/>',
    shield: '<path d="M12 3 5 6v5c0 4.4 3 8 7 10 4-2 7-5.6 7-10V6z"/><path d="m9 12 2 2 4-4"/>',
    network: '<circle cx="12" cy="5" r="2.4"/><circle cx="5" cy="19" r="2.4"/><circle cx="19" cy="19" r="2.4"/><path d="M12 7.4v3.6M12 11 6 17M12 11l6 6"/>',
    terminal: '<rect x="3" y="4" width="18" height="16" rx="2"/><path d="m7 10 3 2-3 2M12.5 15H17"/>',
    clock: '<circle cx="12" cy="12" r="9"/><path d="M12 7v5l3 2"/>',
  };
  return `<svg class="ico" width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round">${paths[name] || ""}</svg>`;
}

const NAV = [
  { key: "dashboard", label: "总览", icon: "dashboard" },
  { key: "keys", label: "MCP 密钥", icon: "key" },
  { key: "jobs", label: "任务", icon: "jobs" },
  { key: "account", label: "账号", icon: "users" },
  { key: "users", label: "用户", icon: "users", admin: true },
  { key: "audit", label: "审计", icon: "audit", admin: true },
  { key: "settings", label: "设置", icon: "settings", admin: true },
];

/* ---------------- boot ---------------- */
function applyTheme(theme) {
  document.documentElement.setAttribute("data-theme", theme);
  localStorage.setItem("at-theme", theme);
  const meta = document.getElementById("theme-color");
  if (meta) meta.setAttribute("content", theme === "light" ? "#eef2f9" : "#070b12");
}

function initTheme() {
  const saved = localStorage.getItem("at-theme");
  applyTheme(saved === "light" ? "light" : "dark");
}

async function boot() {
  initTheme();
  try {
    const me = await api("/api/me");
    state.user = me.user;
    state.isAdmin = me.is_admin;
    showApp();
  } catch (_) {
    showAuth();
  }
  bindGlobal();
}

function showAuth() {
  $("#auth-view").classList.remove("hidden");
  $("#app-view").classList.add("hidden");
}

function showApp() {
  $("#auth-view").classList.add("hidden");
  $("#app-view").classList.remove("hidden");
  $("#user-name").textContent = state.user.username;
  $("#user-role").textContent = state.user.role === "admin" ? "管理员" : "普通用户";
  $("#avatar").textContent = state.user.username.slice(0, 1);
  renderNav();
  switchView("dashboard");
}

function renderNav() {
  const nav = $("#nav");
  nav.innerHTML = NAV.filter((n) => !n.admin || state.isAdmin)
    .map(
      (n) =>
        `<button class="nav-item ${state.view === n.key ? "active" : ""}" data-view="${n.key}">${icon(n.icon)}<span>${n.label}</span></button>`
    )
    .join("");
  nav.querySelectorAll(".nav-item").forEach((b) => {
    b.addEventListener("click", () => {
      switchView(b.dataset.view);
      closeSidebar();
    });
  });
}

function switchView(view) {
  state.view = view;
  if (state.jobsTimer) {
    clearInterval(state.jobsTimer);
    state.jobsTimer = null;
  }
  const meta = NAV.find((n) => n.key === view);
  $("#page-title").textContent = meta ? meta.label : "总览";
  renderNav();
  loadView();
}

function showSkeleton() {
  $("#content").innerHTML = `
    <div class="skeleton-head skeleton-block"></div>
    <div class="skeleton-grid">
      <div class="skeleton-block"></div>
      <div class="skeleton-block"></div>
      <div class="skeleton-block"></div>
    </div>
    <div class="skeleton-row skeleton-block" style="margin-top:16px"></div>
    <div class="skeleton-row skeleton-block"></div>
  `;
}

function animateIn() {
  const c = $("#content");
  c.classList.remove("view-enter");
  void c.offsetWidth;
  c.classList.add("view-enter");
  clearTimeout(animateIn._t);
  animateIn._t = setTimeout(() => c.classList.remove("view-enter"), 900);
}

function viewActive(token) {
  return token === state.viewToken;
}

function loadView() {
  const fn = {
    dashboard: renderDashboard,
    keys: renderKeys,
    jobs: renderJobs,
    account: renderAccount,
    users: renderUsers,
    audit: renderAudit,
    settings: renderSettings,
  }[state.view];
  if (!fn) return;
  const token = {};
  state.viewToken = token;
  const timer = setTimeout(() => {
    if (viewActive(token)) showSkeleton();
  }, 120);
  fn()
    .then(() => {
      clearTimeout(timer);
      if (!viewActive(token)) return;
      animateIn();
    })
    .catch((e) => {
      clearTimeout(timer);
      if (!viewActive(token)) return;
      toast(e.message, "err");
      $("#content").innerHTML = `<div class="card empty">${esc(e.message)}</div>`;
    });
}

/* ---------------- global events ---------------- */
function bindGlobal() {
  $("#menu-btn").addEventListener("click", () => {
    $("#sidebar").classList.add("open");
    $("#overlay").classList.add("show");
  });
  $("#overlay").addEventListener("click", closeSidebar);
  $("#refresh-btn").addEventListener("click", () => loadView());
  $("#theme-btn").addEventListener("click", () => {
    const cur = document.documentElement.getAttribute("data-theme");
    applyTheme(cur === "light" ? "dark" : "light");
  });
  $("#logout-btn").addEventListener("click", async () => {
    try {
      await api("/api/logout", { method: "POST" });
    } catch (_) {}
    location.reload();
  });

  // auth forms
  $("#login-form").addEventListener("submit", async (e) => {
    e.preventDefault();
    try {
      await api("/api/login", {
        method: "POST",
        body: { username: $("#login-username").value.trim(), password: $("#login-password").value },
      });
      location.reload();
    } catch (err) {
      toast(err.message, "err");
    }
  });
  $("#register-form").addEventListener("submit", async (e) => {
    e.preventDefault();
    try {
      await api("/api/register", {
        method: "POST",
        body: {
          username: $("#reg-username").value.trim(),
          password: $("#reg-password").value,
          bootstrap_token: $("#reg-bootstrap") ? $("#reg-bootstrap").value.trim() : "",
        },
      });
      location.reload();
    } catch (err) {
      toast(err.message, "err");
    }
  });
  $("#auth-switch-btn").addEventListener("click", () => {
    const login = $("#login-form");
    const reg = $("#register-form");
    const toReg = login.classList.contains("hidden");
    login.classList.toggle("hidden", !toReg);
    reg.classList.toggle("hidden", toReg);
    $("#auth-switch-text").textContent = toReg ? "还没有账号？" : "已有账号？";
    $("#auth-switch-btn").textContent = toReg ? "立即注册" : "去登录";
    const showingRegister = !toReg;
    const title = $("#auth-title");
    const sub = $("#auth-sub");
    if (title) title.textContent = showingRegister ? "创建账号" : "登录";
    if (sub) sub.textContent = showingRegister ? "首个注册用户需要初始化令牌并成为管理员；仅显式开启本地回环调试时可免令牌。" : "使用账号密码进入控制台。";
  });
}

function closeSidebar() {
  $("#sidebar").classList.remove("open");
  $("#overlay").classList.remove("show");
}

function closeModal(back) {
  if (!back || back.dataset.closing) return;
  back.dataset.closing = "1";
  back.classList.remove("show");
  if (back._onKey) document.removeEventListener("keydown", back._onKey);
  const onClose = back._onClose;
  back._onClose = null;
  setTimeout(() => back.remove(), 220);
  if (typeof onClose === "function") onClose();
}

function modal(title, bodyHTML, actions) {
  const root = $("#modal-root");
  const back = document.createElement("div");
  back.className = "modal-back";
  back.innerHTML = `<div class="modal"><h3>${esc(title)}</h3><div class="modal-body">${bodyHTML}</div><div class="row end" style="margin-top:18px"></div></div>`;
  const actionsRow = back.querySelector(".row");
  (actions || []).forEach((a) => {
    const btn = document.createElement("button");
    btn.className = "btn " + (a.className || "");
    btn.textContent = a.label;
    btn.addEventListener("click", () => {
      const keep = a.onClick ? a.onClick(back) : false;
      if (!keep) closeModal(back);
    });
    actionsRow.appendChild(btn);
  });
  root.appendChild(back);
  requestAnimationFrame(() => back.classList.add("show"));
  back.addEventListener("click", (e) => {
    if (e.target === back) closeModal(back);
  });
  const onKey = (e) => {
    if (e.key === "Escape") closeModal(back);
  };
  back._onKey = onKey;
  document.addEventListener("keydown", onKey);
  return back;
}

function confirmDialog(title, text, danger) {
  return new Promise((resolve) => {
    const back = modal(title, `<p>${esc(text)}</p>`, [
      { label: "取消", onClick: () => resolve(false) },
      {
        label: "确认",
        className: danger ? "btn-danger" : "btn-primary",
        onClick: () => resolve(true),
      },
    ]);
    back._onClose = () => resolve(false);
  });
}

/* ---------------- dashboard ---------------- */
async function renderDashboard() {
  const token = state.viewToken;
  const d = await api("/api/dashboard");
  const sb = d.sandbox;
  const running = sb.running;
  const statePill = sb.available
    ? running
      ? '<span class="pill ok"><span class="dot-live"></span>运行中</span>'
      : `<span class="pill warn">${esc(sb.state || "已停止")}</span>`
    : '<span class="pill bad">Docker 不可用</span>';

  const jobs = d.jobs || [];
  const jobsRows = jobs.length
    ? jobs
        .map(
          (j) => `<tr>
            <td class="mono">${esc(j.id.slice(0, 10))}</td>
            <td class="mono">${esc(truncate(j.command, 48))}</td>
            <td>${jobPill(j.status)}</td>
            <td>${j.exit_code == null ? "-" : esc(j.exit_code)}</td>
            <td>${fmtTime(j.created_at)}</td>
          </tr>`
        )
        .join("")
    : '<tr><td colspan="5" class="empty">暂无后台任务</td></tr>';

  if (!viewActive(token)) return;
  $("#content").innerHTML = `
    <div class="page-head">
      <div>
        <h2>沙箱总览</h2>
        <p>${
      sb.runtime === "local"
        ? "命令在当前应用容器内以 sandbox 用户运行；重置会清理沙箱进程、任务、会话和运行时状态，不恢复根文件系统。"
        : "所有命令与文件操作都发生在隔离容器内；重建容器会还原容器内软件，工作区按需清空。"
    }</p>
      </div>
      <div class="head-actions">${statePill}</div>
    </div>

    <section class="hero">
      <div class="hero-glow"></div>
      <div class="hero-body">
        <div class="status-orb ${running ? "on" : ""}"><span></span></div>
        <div class="hero-copy">
          <div class="eyebrow">SANDBOX</div>
          <h2 class="hero-title">${
            sb.available ? (running ? "沙箱运行中" : esc(sb.state || "沙箱已停止")) : "Docker 不可用"
          }</h2>
          <p class="hero-sub">运行时 <code>${esc(sb.runtime || "docker")}</code> · 镜像 <code>${esc(sb.image)}</code> · ${sb.network === "none" ? "离线" : "联网"} · 最近使用 ${fmtTime(
    sb.last_used_at
  )}</p>
        </div>
      </div>
      <div class="hero-stats">
        <div class="hero-stat"><span>MCP 密钥</span><strong>${esc(d.key_count)}</strong></div>
        <div class="hero-stat"><span>${sb.runtime === "local" ? "运行时" : "镜像"}</span><strong class="${d.image_exists ? "ok-text" : "bad-text"}">${
    sb.runtime === "local" ? "local" : d.image_exists ? "已就绪" : "缺失"
  }</strong></div>
        <div class="hero-stat"><span>${sb.runtime === "local" ? "沙箱" : "容器"}</span><strong class="mono">${esc((sb.container_id || "-").slice(0, 12))}</strong></div>
      </div>
    </section>

    <div class="grid cols-3">
      <div class="card">
        <h3>${icon("box")} 运行信息</h3>
        <div class="kv">
          <div class="k">${sb.runtime === "local" ? "运行时" : "镜像"}</div><div class="v">${esc(sb.runtime === "local" ? "local" : sb.image)}</div>
          <div class="k">网络</div><div class="v">${esc(sb.network)}</div>
          <div class="k">${sb.runtime === "local" ? "沙箱" : "容器"}</div><div class="v">${esc((sb.container_id || "-").slice(0, 16))}</div>
          <div class="k">最近使用</div><div class="v">${fmtTime(sb.last_used_at)}</div>
        </div>
        ${sb.docker_error ? `<p style="color:var(--danger);font-size:12px;margin:12px 0 0">${esc(sb.docker_error)}</p>` : ""}
      </div>

      <div class="card">
        <h3>${icon("cpu")} 资源限额</h3>
        <div class="kv">
          <div class="k">内存</div><div class="v">${esc(d.limits.memory)}</div>
          <div class="k">CPU</div><div class="v">${esc(d.limits.cpus)} 核</div>
          <div class="k">进程上限</div><div class="v">${esc(d.limits.pids)}</div>
          <div class="k">命令超时</div><div class="v">${esc(d.limits.exec_timeout)}</div>
          <div class="k">输出上限</div><div class="v">${fmtBytes(d.limits.output_limit)}</div>
          <div class="k">空闲回收</div><div class="v">${esc(d.limits.idle_timeout)}</div>
        </div>
      </div>

      <div class="card">
        <h3>${icon("bolt")} 快捷操作</h3>
        <div class="row" style="margin-bottom:12px">
          <span class="pill ${d.image_exists ? "ok" : "bad"}">镜像${d.image_exists ? "已就绪" : "缺失"}</span>
          <span class="pill dim">${d.key_count} 个密钥</span>
        </div>
        ${
          state.isAdmin
            ? `<label class="check" style="margin-bottom:10px">
                 <input id="wipe-check" type="checkbox" />
                 <span><span class="t">重置时清空工作区</span></span>
               </label>
               <div class="row">
                 <button id="reset-btn" class="btn btn-danger">重置沙箱</button>
                 <button id="refresh-dash" class="btn">刷新</button>
               </div>
               ${
                 sb.runtime === "local"
                   ? `<p style="color:var(--text-dim);font-size:12px;margin:12px 0 0">local 模式网络固定为 bridge；需要网络隔离时请使用 Docker 运行时。</p>`
                   : `<div class="row" style="margin-top:12px">
                 <select id="net-select" class="input" style="max-width:140px">
                   <option value="bridge" ${sb.network === "bridge" ? "selected" : ""}>联网 bridge</option>
                   <option value="none" ${sb.network === "none" ? "selected" : ""}>离线 none</option>
                 </select>
                 <button id="net-btn" class="btn btn-sm">切换网络</button>
               </div>`
               }`
            : `<p style="color:var(--text-dim);font-size:12px;margin:0 0 10px">沙箱为共享实例，仅管理员可重置或切换网络。</p>
               <div class="row"><button id="refresh-dash" class="btn">刷新</button></div>`
        }
      </div>
    </div>

    <div class="section-title"><h3>最近任务</h3></div>
    <div class="table-wrap">
      <table>
        <thead><tr><th>ID</th><th>命令</th><th>状态</th><th>退出码</th><th>创建时间</th></tr></thead>
        <tbody>${jobsRows}</tbody>
      </table>
    </div>
  `;

  $("#refresh-dash").addEventListener("click", () => loadView());
  if (!state.isAdmin) return;
  $("#reset-btn").addEventListener("click", async () => {
    const wipe = $("#wipe-check").checked;
    const ok = await confirmDialog(
      "重置沙箱",
      sb.runtime === "local"
        ? wipe
          ? "将清空工作区并清理沙箱进程、任务、会话和运行时状态，确定继续？"
          : "将清理沙箱进程、任务、会话和运行时状态，工作区保留。确定继续？"
        : wipe
          ? "将删除容器并清空工作区，确定继续？"
          : "将删除并重建容器，容器内安装的软件会丢失，工作区保留。确定继续？",
      true
    );
    if (!ok) return;
    try {
      await api("/api/sandbox/reset", { method: "POST", body: { wipe } });
      toast("沙箱已重置", "ok");
      loadView();
    } catch (e) {
      toast(e.message, "err");
    }
  });
  const netBtn = $("#net-btn");
  if (!netBtn) return;
  netBtn.addEventListener("click", async () => {
    const mode = $("#net-select").value;
    const ok = await confirmDialog("切换网络", `将按 ${mode} 模式重建容器，确定继续？`, false);
    if (!ok) return;
    try {
      await api("/api/sandbox/network", { method: "POST", body: { mode } });
      toast("网络已切换", "ok");
      loadView();
    } catch (e) {
      toast(e.message, "err");
    }
  });
}

function truncate(s, n) {
  s = String(s || "");
  return s.length > n ? s.slice(0, n) + "…" : s;
}

function jobPill(status) {
  if (status === "running") return '<span class="pill warn"><span class="dot-live"></span>运行中</span>';
  if (status === "killed") return '<span class="pill bad">已终止</span>';
  if (status === "failed") return '<span class="pill bad">失败</span>';
  return '<span class="pill ok">已完成</span>';
}

/* ---------------- permissions cache ---------------- */
async function loadPermissions() {
  if (state.permissions.length) return state.permissions;
  const d = await api("/api/permissions");
  state.permissions = d.permissions || [];
  return state.permissions;
}

/* ---------------- keys ---------------- */
async function renderKeys() {
  const token = state.viewToken;
  const [permList, data] = await Promise.all([loadPermissions(), api("/api/keys")]);
  const keys = data.keys || [];
  const origin = location.origin;

  const permChecks = (selected) =>
    permList
      .map(
        (p) => `<label class="check">
          <input type="checkbox" value="${esc(p.key)}" ${selected.includes(p.key) ? "checked" : ""} />
          <span><span class="t">${esc(p.label)}</span><div class="d">${esc(p.tools.join(", "))}</div></span>
        </label>`
      )
      .join("");

  const keyCards = keys.length
    ? keys
        .map(
          (k) => `<div class="card key-card" data-key="${k.id}">
            <div class="key-head">
              <span class="name">${esc(k.name)}</span>
              <span class="pill ${k.enabled ? "ok" : "bad"}">${k.enabled ? "启用" : "停用"}</span>
              <span class="spacer" style="flex:1"></span>
              <span class="key-prefix">${esc(k.key_prefix)}…</span>
            </div>
            <div class="chips">
              ${
                (k.permission_keys || []).length
                  ? (k.permission_keys || []).map((x) => `<span class="chip">${esc(permLabel(x))}</span>`).join("")
                  : '<span class="chip">无权限</span>'
              }
            </div>
            <div class="row" style="justify-content:space-between">
              <span style="color:var(--text-faint);font-size:12px">最近使用：${fmtTime(k.last_used_at)}</span>
              <div class="row">
                <button class="btn btn-sm" data-action="toggle" data-id="${k.id}" data-enabled="${k.enabled ? 1 : 0}">${k.enabled ? "停用" : "启用"}</button>
                <button class="btn btn-sm" data-action="edit" data-id="${k.id}">编辑权限</button>
                <button class="btn btn-sm" data-action="rename" data-id="${k.id}">改名</button>
                <button class="btn btn-sm" data-action="rotate" data-id="${k.id}">重新生成</button>
                <button class="btn btn-sm btn-danger" data-action="delete" data-id="${k.id}">删除</button>
              </div>
            </div>
            <div class="edit-slot hidden" data-slot="${k.id}">
              <div class="check-grid">${permChecks(k.permission_keys || [])}</div>
              <div class="row end" style="margin-top:10px">
                <button class="btn btn-sm" data-action="cancel" data-id="${k.id}">取消</button>
                <button class="btn btn-sm btn-primary" data-action="save" data-id="${k.id}">保存</button>
              </div>
            </div>
          </div>`
        )
        .join("")
    : '<div class="card empty">还没有 MCP 密钥，创建一个开始使用。</div>';

  if (!viewActive(token)) return;
  $("#content").innerHTML = `
    <div class="page-head">
      <h2>MCP 密钥</h2>
      <p>密钥用于 AI 连接终端。数据库只保存哈希，明文仅在创建或重新生成时展示一次。</p>
    </div>

    <div class="card" style="margin-bottom:18px">
      <h3>${icon("terminal")} 接入方式</h3>
      <div class="conn-grid">
        <div class="conn-item"><span>Streamable HTTP</span><code>${esc(origin)}/mcp</code></div>
        <div class="conn-item"><span>旧版 SSE</span><code>${esc(origin)}/sse</code></div>
        <div class="conn-item"><span>无会话 JSON-RPC</span><code>${esc(origin)}/mcp/rpc</code></div>
      </div>
      <p class="muted">统一使用请求头 <code>Authorization: Bearer &lt;密钥&gt;</code>。旧版客户端先连接 SSE，再把消息 POST 到返回的 endpoint。</p>
    </div>

    <div class="card composer" style="margin-bottom:18px">
      <h3>${icon("key")} 创建密钥</h3>
      <div class="row" style="margin-bottom:12px">
        <input id="key-name" class="input" placeholder="密钥名称，例如 claude" style="max-width:260px" />
        <button id="create-key-btn" class="btn btn-primary">创建</button>
      </div>
      <div id="perm-picker" class="check-grid">${permChecks([])}</div>
    </div>

    <div class="grid cols-2" id="key-list">${keyCards}</div>
  `;

  $("#create-key-btn").addEventListener("click", async () => {
    const name = $("#key-name").value.trim() || "default";
    const permissions = Array.from($("#perm-picker").querySelectorAll("input:checked")).map((i) => i.value);
    try {
      const res = await api("/api/keys", { method: "POST", body: { name, permissions } });
      toast("密钥已创建", "ok");
      refreshKeysIfActive();
      showSecretModal(res.secret, `新建密钥「${name}」`);
    } catch (e) {
      toast(e.message, "err");
    }
  });

  $("#key-list").addEventListener("click", async (e) => {
    const btn = e.target.closest("button[data-action]");
    if (!btn) return;
    const id = btn.dataset.id;
    const action = btn.dataset.action;
    try {
      if (action === "toggle") {
        const enabled = btn.dataset.enabled === "1";
        await api(`/api/keys/${id}`, { method: "PATCH", body: { enabled: !enabled } });
        refreshKeysIfActive();
      } else if (action === "rename") {
        const card = btn.closest(".key-card");
        const current = card.querySelector(".name").textContent;
        modal(
          "重命名密钥",
          `<input id="rename-input" class="input" value="${esc(current)}" />`,
          [
            { label: "取消", onClick: () => {} },
            {
              label: "保存",
              className: "btn-primary",
              onClick: async (b) => {
                const value = b.querySelector("#rename-input").value.trim();
                if (!value) {
                  toast("名称不能为空", "err");
                  return true;
                }
                try {
                  await api(`/api/keys/${id}`, { method: "PATCH", body: { name: value } });
                  toast("已重命名", "ok");
                  closeModal(b);
                  refreshKeysIfActive();
                } catch (err) {
                  toast(err.message, "err");
                }
                return true;
              },
            },
          ]
        );
      } else if (action === "rotate") {
        const ok = await confirmDialog("重新生成密钥", "旧密钥将立即失效，正在使用旧密钥的 AI 会断开连接。确定继续？", true);
        if (!ok) return;
        const res = await api(`/api/keys/${id}/rotate`, { method: "POST" });
        toast("密钥已重新生成", "ok");
        refreshKeysIfActive();
        showSecretModal(res.secret, "重新生成的密钥");
      } else if (action === "delete") {
        const ok = await confirmDialog("删除密钥", "删除后使用该密钥的 AI 将立即失去访问权限。", true);
        if (!ok) return;
        await api(`/api/keys/${id}`, { method: "DELETE" });
        toast("已删除", "ok");
        refreshKeysIfActive();
      } else if (action === "edit") {
        const card = btn.closest(".key-card");
        card.querySelector(".edit-slot").classList.toggle("hidden");
      } else if (action === "cancel") {
        btn.closest(".key-card").querySelector(".edit-slot").classList.add("hidden");
      } else if (action === "save") {
        const card = btn.closest(".key-card");
        const permissions = Array.from(card.querySelectorAll(".edit-slot input:checked")).map((i) => i.value);
        await api(`/api/keys/${id}`, { method: "PATCH", body: { permissions } });
        toast("权限已更新", "ok");
        refreshKeysIfActive();
      }
    } catch (err) {
      toast(err.message, "err");
    }
  });
}

function refreshKeysIfActive() {
  if (state.view === "keys") renderKeys().catch((e) => toast(e.message, "err"));
}

function permLabel(key) {
  const p = state.permissions.find((x) => x.key === key);
  return p ? p.label : key;
}

function showSecretModal(secret, label) {
  const back = modal(
    "密钥明文",
    `<p>${esc(label)}：明文只显示这一次，请立即复制保存。关闭后如需再次获取，只能重新生成新密钥。</p>
     <input id="secret-input" class="input mono" readonly value="${esc(secret)}" style="margin-top:6px" />
     <p style="color:var(--warn);font-size:12px;margin-top:8px">请勿通过聊天等不安全渠道分享此密钥。</p>`,
    [
      {
        label: "复制密钥",
        className: "btn-primary",
        onClick: () => {
          copyText(secret);
          return true;
        },
      },
      { label: "我已保存", onClick: () => {} },
    ]
  );
  const input = back.querySelector("#secret-input");
  if (input) {
    input.focus();
    input.select();
    input.addEventListener("click", () => input.select());
  }
}

async function copyText(text) {
  let ok = false;
  try {
    if (navigator.clipboard && window.isSecureContext) {
      await navigator.clipboard.writeText(text);
      ok = true;
    }
  } catch (_) {
    ok = false;
  }
  if (!ok) {
    try {
      const ta = document.createElement("textarea");
      ta.value = text;
      ta.setAttribute("readonly", "");
      ta.style.position = "fixed";
      ta.style.top = "-1000px";
      ta.style.opacity = "0";
      document.body.appendChild(ta);
      ta.select();
      ta.setSelectionRange(0, text.length);
      ok = document.execCommand("copy");
      document.body.removeChild(ta);
    } catch (_) {
      ok = false;
    }
  }
  if (ok) toast("已复制", "ok");
  else toast("自动复制失败，请手动选中密钥文本复制", "err");
}

/* ---------------- jobs ---------------- */
async function renderJobs() {
  const token = state.viewToken;
  const d = await api("/api/jobs?include_output=0");
  const jobs = d.jobs || [];
  for (const j of jobs) {
    if (!state.expandedJobs.has(j.id)) continue;
    const cached = Object.prototype.hasOwnProperty.call(state.jobOutputs, j.id);
    if (cached && state.jobOutputStatus[j.id] === j.status && j.status !== "running") continue;
    try {
      const detail = await api(`/api/jobs/${encodeURIComponent(j.id)}`);
      state.jobOutputs[j.id] = (detail.job && detail.job.output) || "";
      state.jobOutputStatus[j.id] = (detail.job && detail.job.status) || j.status;
    } catch (_) {}
  }
  const sig =
    JSON.stringify(jobs.map((j) => [j.id, j.command, j.status, j.exit_code, j.created_at, j.finished_at])) +
    "|" +
    Array.from(state.expandedJobs)
      .sort()
      .map((id) => id + ":" + (state.jobOutputs[id] || ""))
      .join(",");
  if (!viewActive(token)) return;
  if (state.jobsSignature === sig && $("#jobs-body")) {
    armJobsTimer();
    return;
  }
  state.jobsSignature = sig;
  const rows = jobs.length
    ? jobs
        .map((j) => {
          const open = state.expandedJobs.has(j.id);
          const output = Object.prototype.hasOwnProperty.call(state.jobOutputs, j.id)
            ? state.jobOutputs[j.id] || "(无输出)"
            : "点击加载输出";
          return `<tr class="job-row" data-id="${esc(j.id)}">
              <td class="mono">${esc(j.id)}</td>
              <td class="mono">${esc(truncate(j.command, 60))}</td>
              <td>${jobPill(j.status)}</td>
              <td>${j.exit_code == null ? "-" : esc(j.exit_code)}</td>
              <td>${fmtTime(j.created_at)}</td>
              <td>${open ? "收起" : "输出"}</td>
            </tr>
            ${
              open
                ? `<tr><td colspan="6"><pre class="code">${esc(output)}</pre></td></tr>`
                : ""
            }`;
        })
        .join("")
    : '<tr><td colspan="6" class="empty">暂无任务</td></tr>';

  $("#content").innerHTML = `
    <div class="page-head">
      <h2>后台任务</h2>
      <p>由 exec_background 启动的长时间命令，输出保存在私有运行时目录的 jobs 子目录。</p>
    </div>
    <div class="row end" style="margin-bottom:12px"><button id="jobs-cleanup" class="btn btn-sm">清理 7 天前已完成任务</button></div>
    <div class="table-wrap">
      <table>
        <thead><tr><th>ID</th><th>命令</th><th>状态</th><th>退出码</th><th>创建时间</th><th></th></tr></thead>
        <tbody id="jobs-body">${rows}</tbody>
      </table>
    </div>
  `;

  const cleanupBtn = $("#jobs-cleanup");
  if (cleanupBtn) {
    cleanupBtn.addEventListener("click", async () => {
      const ok = await confirmDialog("清理任务", "删除 7 天前已完成或已终止的任务记录与日志文件。", false);
      if (!ok) return;
      try {
        const res = await api("/api/jobs/cleanup", { method: "POST" });
        toast(`已清理 ${res.removed} 条任务`, "ok");
        state.jobsSignature = "";
        if (state.view === "jobs") renderJobs().catch((e) => toast(e.message, "err"));
      } catch (e) {
        toast(e.message, "err");
      }
    });
  }

  $("#content").querySelectorAll(".job-row").forEach((row) => {
    row.style.cursor = "pointer";
    row.addEventListener("click", async () => {
      const id = row.dataset.id;
      if (state.expandedJobs.has(id)) {
        state.expandedJobs.delete(id);
      } else {
        state.expandedJobs.add(id);
        if (!Object.prototype.hasOwnProperty.call(state.jobOutputs, id) || state.jobOutputStatus[id] === "running") {
          try {
            const detail = await api(`/api/jobs/${encodeURIComponent(id)}`);
            state.jobOutputs[id] = (detail.job && detail.job.output) || "";
            state.jobOutputStatus[id] = (detail.job && detail.job.status) || "";
          } catch (e) {
            state.expandedJobs.delete(id);
            toast(e.message, "err");
          }
        }
      }
      state.jobsSignature = "";
      if (state.view === "jobs") renderJobs().catch((e) => toast(e.message, "err"));
    });
  });

  armJobsTimer();
}

function armJobsTimer() {
  if (state.jobsTimer) clearInterval(state.jobsTimer);
  state.jobsTimer = setInterval(() => {
    if (state.view !== "jobs" || state.jobsLoading || document.hidden || !$("#jobs-body")) return;
    state.jobsLoading = true;
    renderJobs()
      .catch(() => {})
      .finally(() => {
        state.jobsLoading = false;
      });
  }, 6000);
}

/* ---------------- users ---------------- */
async function renderAccount() {
  const token = state.viewToken;
  const u = state.user;
  if (!viewActive(token)) return;
  $("#content").innerHTML = `
    <div class="page-head">
      <h2>账号</h2>
      <p>管理密码与登录状态。修改密码会让其他设备下线。</p>
    </div>
    <div class="grid cols-2">
      <div class="card">
        <h3>修改密码</h3>
        <div class="field"><label>当前密码</label><input id="pw-current" class="input" type="password" autocomplete="current-password" /></div>
        <div class="field"><label>新密码（至少 8 位）</label><input id="pw-new" class="input" type="password" autocomplete="new-password" /></div>
        <div class="field"><label>确认新密码</label><input id="pw-confirm" class="input" type="password" autocomplete="new-password" /></div>
        <button id="pw-save" class="btn btn-primary">更新密码</button>
      </div>
      <div class="card">
        <h3>账号信息</h3>
        <div class="kv">
          <div class="k">用户名</div><div class="v">${esc(u.username)}</div>
          <div class="k">角色</div><div class="v">${u.role === "admin" ? "管理员" : "普通用户"}</div>
          <div class="k">注册时间</div><div class="v">${fmtTime(u.created_at)}</div>
          <div class="k">最近登录</div><div class="v">${fmtTime(u.last_login_at)}</div>
        </div>
        <button id="logout-all" class="btn btn-danger" style="margin-top:16px">登出所有设备</button>
      </div>
    </div>
  `;
  $("#pw-save").addEventListener("click", async () => {
    const current = $("#pw-current").value;
    const next = $("#pw-new").value;
    const confirmValue = $("#pw-confirm").value;
    if (next.length < 8) {
      toast("新密码至少 8 位", "err");
      return;
    }
    if (next !== confirmValue) {
      toast("两次输入的新密码不一致", "err");
      return;
    }
    try {
      await api("/api/me/password", { method: "POST", body: { current_password: current, new_password: next } });
      toast("密码已更新，其他设备已下线", "ok");
      $("#pw-current").value = "";
      $("#pw-new").value = "";
      $("#pw-confirm").value = "";
    } catch (e) {
      if (e.data && e.data.changed) {
        $("#pw-current").value = "";
        $("#pw-new").value = "";
        $("#pw-confirm").value = "";
      }
      toast(e.message, "err");
    }
  });
  $("#logout-all").addEventListener("click", async () => {
    const ok = await confirmDialog("登出所有设备", "所有已登录的浏览器都会退出，包括当前设备。", true);
    if (!ok) return;
    try {
      await api("/api/logout-all", { method: "POST" });
      location.reload();
    } catch (e) {
      if (e.data && e.data.logged_out) {
        location.reload();
        return;
      }
      toast(e.message, "err");
    }
  });
}

async function renderUsers() {
  state.users = [];
  await loadUsersPage(true);
}

async function loadUsersPage(reset) {
  if (state.usersLoading && !reset) return;
  state.usersLoading = true;
  try {
    const token = state.viewToken;
    let url = "/api/users?limit=100";
    if (!reset) {
      const before = state.usersNextBefore || (state.users.length ? state.users[0].id : 0);
      if (before) url += `&before_id=${encodeURIComponent(before)}`;
    }
    const d = await api(url);
    if (!viewActive(token)) return;
    const page = d.users || [];
    if (reset) {
      state.users = page;
    } else {
      const seen = new Set(state.users.map((u) => u.id));
      state.users = page.concat(state.users.filter((u) => !seen.has(u.id)));
    }
    state.usersMore = !!d.has_more;
    state.usersNextBefore = d.next_before_id || (page.length ? page[0].id : 0);
    drawUsers(token);
  } finally {
    state.usersLoading = false;
  }
}

function drawUsers(token) {
  const users = state.users;
  const rows = users.length
    ? users
        .map((u) => {
          const self = state.user && u.id === state.user.id;
          const reset = self
            ? '<span class="muted">请在账号页修改</span>'
            : `<button class="btn btn-sm" data-reset="${u.id}" data-name="${esc(u.username)}">重置密码</button>`;
          const remove = self
            ? ""
            : `<button class="btn btn-sm btn-danger" data-del="${u.id}" data-name="${esc(u.username)}">删除</button>`;
          return `<tr>
        <td>${esc(u.id)}</td>
        <td>${esc(u.username)}</td>
        <td>
          <select class="input role-select" data-id="${u.id}" style="max-width:130px">
            <option value="user" ${u.role === "user" ? "selected" : ""}>普通用户</option>
            <option value="admin" ${u.role === "admin" ? "selected" : ""}>管理员</option>
          </select>
        </td>
        <td>${fmtTime(u.created_at)}</td>
        <td>${fmtTime(u.last_login_at)}</td>
        <td><div class="row">${reset}${remove}</div></td>
      </tr>`;
        })
        .join("")
    : '<tr><td colspan="6" class="empty">暂无用户</td></tr>';

  if (!viewActive(token)) return;
  $("#content").innerHTML = `
    <div class="page-head">
      <h2>用户管理</h2>
      <p>首个注册管理员需要初始化令牌。管理员可调整角色或重置密码。</p>
    </div>
    <div class="table-wrap">
      <table>
        <thead><tr><th>ID</th><th>用户名</th><th>角色</th><th>注册时间</th><th>最近登录</th><th>操作</th></tr></thead>
        <tbody>${rows}</tbody>
      </table>
    </div>
    ${state.usersMore ? '<div class="row end" style="margin-top:12px"><button id="users-more" class="btn">加载更多</button></div>' : ""}
  `;

  const moreBtn = $("#users-more");
  if (moreBtn) {
    moreBtn.addEventListener("click", () => {
      if (state.usersLoading) return;
      loadUsersPage(false).catch((e) => toast(e.message, "err"));
    });
  }

  $("#content").querySelectorAll(".role-select").forEach((sel) => {
    sel.addEventListener("change", async () => {
      try {
        await api(`/api/users/${sel.dataset.id}`, { method: "PATCH", body: { role: sel.value } });
        if (state.user && String(state.user.id) === String(sel.dataset.id)) {
          state.user.role = sel.value;
          state.isAdmin = sel.value === "admin";
          state.permissions = [];
          if (!state.isAdmin && state.view === "users") {
            switchView("dashboard");
          } else {
            renderNav();
            loadView();
          }
        }
        toast("角色已更新", "ok");
      } catch (e) {
        toast(e.message, "err");
        loadView();
      }
    });
  });

  $("#content").querySelectorAll("button[data-del]").forEach((btn) => {
    btn.addEventListener("click", async () => {
      const id = btn.dataset.del;
      const name = btn.dataset.name;
      const ok = await confirmDialog("删除用户", `将删除用户「${name}」及其会话和密钥，确定继续？`, true);
      if (!ok) return;
      try {
        await api(`/api/users/${id}`, { method: "DELETE" });
        toast("用户已删除", "ok");
        loadView();
      } catch (e) {
        if (e.data && e.data.deleted) {
          toast("用户已删除，但运行时清理未完成", "err");
          loadView();
          return;
        }
        toast(e.message, "err");
      }
    });
  });

  $("#content").querySelectorAll("button[data-reset]").forEach((btn) => {
    btn.addEventListener("click", () => {
      const id = btn.dataset.reset;
      const name = btn.dataset.name;
      modal(
        "重置密码",
        `<p>为用户「${esc(name)}」设置新密码，其所有登录会话会立即失效。</p>
         <input id="reset-pw" class="input" type="password" autocomplete="new-password" placeholder="至少 8 位" />`,
        [
          { label: "取消", onClick: () => {} },
          {
            label: "确定",
            className: "btn-primary",
            onClick: async (b) => {
              const value = b.querySelector("#reset-pw").value;
              if (value.length < 8) {
                toast("密码至少 8 位", "err");
                return true;
              }
              try {
                await api(`/api/users/${id}`, { method: "PATCH", body: { password: value } });
                toast("密码已重置", "ok");
                closeModal(b);
              } catch (e) {
                if (e.data && e.data.updated) {
                  closeModal(b);
                  toast("密码已重置，但运行时清理未完成", "err");
                  loadView();
                  return true;
                }
                toast(e.message, "err");
              }
              return true;
            },
          },
        ]
      );
    });
  });
}

/* ---------------- audit ---------------- */
async function renderAudit() {
  state.auditLogs = [];
  await loadAuditPage(true, state.viewToken);
}

async function loadAuditPage(reset, token) {
  if (state.auditLoading && !reset) return;
  state.auditLoading = true;
  try {
    let url = "/api/audit?limit=100";
    if (!reset && state.auditLogs.length) {
      const before = state.auditLogs[state.auditLogs.length - 1].id;
      url += `&before_id=${encodeURIComponent(before)}`;
    }
    const d = await api(url);
    if (!viewActive(token)) return;
    const page = d.logs || [];
    if (reset) {
      state.auditLogs = page;
    } else {
      const seen = new Set(state.auditLogs.map((l) => l.id));
      state.auditLogs = state.auditLogs.concat(page.filter((l) => !seen.has(l.id)));
    }
    drawAudit(!!d.has_more, token);
  } finally {
    state.auditLoading = false;
  }
}

function drawAudit(hasMore, token) {
  const logs = state.auditLogs;
  const rows = logs.length
    ? logs
        .map(
          (l) => `<tr>
            <td class="mono">${fmtTime(l.created_at)}</td>
            <td>${l.user_id == null ? "-" : esc(l.user_id)}</td>
            <td>${l.key_id == null ? "-" : esc(l.key_id)}</td>
            <td class="mono">${esc(l.action)}</td>
            <td class="mono">${esc(truncate(l.detail, 80))}</td>
            <td class="mono">${esc(l.ip || "-")}</td>
          </tr>`
        )
        .join("")
    : '<tr><td colspan="6" class="empty">暂无审计记录</td></tr>';

  const more = hasMore;
  if (!viewActive(token)) return;
  $("#content").innerHTML = `
    <div class="page-head">
      <h2>审计日志</h2>
      <p>记录登录、密钥操作、沙箱重置与 MCP 调用等事件。</p>
    </div>
    <div class="table-wrap">
      <table>
        <thead><tr><th>时间</th><th>用户</th><th>密钥</th><th>动作</th><th>详情</th><th>IP</th></tr></thead>
        <tbody>${rows}</tbody>
      </table>
    </div>
    ${more ? '<div class="row end" style="margin-top:12px"><button id="audit-more" class="btn">加载更多</button></div>' : ""}
  `;
  if (more) {
    $("#audit-more").addEventListener("click", () => {
      if (state.auditLoading) return;
      loadAuditPage(false, state.viewToken).catch((e) => toast(e.message, "err"));
    });
  }
}

/* ---------------- settings ---------------- */
async function renderSettings() {
  const token = state.viewToken;
  const d = await api("/api/settings");
  const ttlPresets = [
    ["1m0s", "1 分钟"],
    ["5m0s", "5 分钟"],
    ["15m0s", "15 分钟"],
    ["1h0m0s", "1 小时"],
    ["6h0m0s", "6 小时"],
    ["24h0m0s", "24 小时"],
  ];
  if (d.access.max_ttl && !ttlPresets.some(([v]) => v === d.access.max_ttl)) {
    ttlPresets.unshift([d.access.max_ttl, `${d.access.max_ttl}（当前）`]);
  }
  const ttlOptions = ttlPresets
    .map(([v, l]) => `<option value="${esc(v)}" ${d.access.max_ttl === v ? "selected" : ""}>${esc(l)}</option>`)
    .join("");
  if (!viewActive(token)) return;
  $("#content").innerHTML = `
    <div class="page-head">
      <h2>设置</h2>
      <p>面板内可调整注册开关、沙箱网络与临时访问时长。</p>
    </div>

    <div class="grid cols-2">
      <div class="card">
        <h3>访问控制</h3>
        <label class="check" style="margin-bottom:14px">
          <input id="allow-register" type="checkbox" ${d.allow_register ? "checked" : ""} />
          <span><span class="t">允许新用户注册</span><div class="d">首个管理员需要初始化令牌；仅显式开启本地回环调试时可免令牌</div></span>
        </label>
        <div class="row">
          ${
            d.runtime === "local"
              ? '<span class="d">local 模式固定使用宿主网络，无法切换网络命名空间。</span>'
              : `<select id="settings-network" class="input" style="max-width:160px">
            <option value="bridge" ${d.network === "bridge" ? "selected" : ""}>联网 bridge</option>
            <option value="none" ${d.network === "none" ? "selected" : ""}>离线 none</option>
          </select>`
          }
          <button id="save-settings" class="btn btn-primary">保存</button>
        </div>
      </div>

      <div class="card">
        <h3>临时访问</h3>
        <label class="check" style="margin-bottom:14px">
          <input id="access-enabled" type="checkbox" ${d.access.enabled ? "checked" : ""} />
          <span><span class="t">允许生成临时上传、预览与下载链接</span><div class="d">仅静态文件与静态站点，链接到期自动失效</div></span>
        </label>
        <div class="row">
          <select id="access-max-ttl" class="input" style="max-width:160px">${ttlOptions}</select>
          <span class="muted">链接最长有效时长</span>
        </div>
      </div>

      <div class="card">
        <h3>沙箱参数（只读）</h3>
        <div class="kv">
          <div class="k">镜像</div><div class="v">${esc(d.limits.image)}</div>
          <div class="k">内存</div><div class="v">${esc(d.limits.memory)}</div>
          <div class="k">CPU</div><div class="v">${esc(d.limits.cpus)} 核</div>
          <div class="k">进程上限</div><div class="v">${esc(d.limits.pids)}</div>
          <div class="k">命令超时</div><div class="v">${esc(d.limits.exec_timeout)}</div>
          <div class="k">输出上限</div><div class="v">${fmtBytes(d.limits.output_limit)}</div>
          <div class="k">空闲回收</div><div class="v">${esc(d.limits.idle_timeout)}</div>
          <div class="k">工作区</div><div class="v">${esc(d.limits.workspace)}</div>
        </div>
      </div>
    </div>
  `;

  $("#save-settings").addEventListener("click", async () => {
    const body = {
      allow_register: $("#allow-register").checked,
      network: $("#settings-network") ? $("#settings-network").value : undefined,
      access_enabled: $("#access-enabled").checked,
      access_max_ttl: $("#access-max-ttl").value,
    };
    try {
      await api("/api/settings", { method: "PATCH", body });
      toast("设置已保存", "ok");
      loadView();
    } catch (e) {
      if (e.data && e.data.saved) {
        toast("其他设置已保存，但网络切换失败", "err");
        loadView();
        return;
      }
      toast(e.message, "err");
    }
  });
}

boot();
