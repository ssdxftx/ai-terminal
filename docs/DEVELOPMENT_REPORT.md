# AI 终端沙箱（ai-terminal）开发报告

- 项目代号：`ai-terminal`
- 文档版本：v1.7
- 编写日期：2026-12-07
- 当前阶段：Phase 0-11 代码完成；已补旧版 MCP 兼容、持久会话 exec、目录打包下载、静态预览、run_code、fs_search 与容器指标；Docker 核心沙箱已验收
- Go 模块路径（拟定）：`github.com/ssdxftx/ai-terminal`

> 状态标记约定：本报告所有任务使用 `[已完成]`、`[进行中]`、`[待开始]` 三种状态。每完成一个任务，必须同步把该任务标记为 `[已完成]` 并更新日期；未实际验证通过的任务不得标记为已完成。

---

## 1. 项目概述

### 1.1 目标

构建一套面向 AI 的简易终端系统，通过 MCP（Model Context Protocol）向 AI 提供真实终端能力，全部命令执行、文件操作、程序运行与下载都发生在 Docker 沙箱容器内部，不影响宿主机。无论 AI 在容器内破坏了什么，删除并重建容器即可恢复到初始状态。

系统同时提供一个 Web 管理面板，用于：

- 设置 MCP 访问密钥
- 控制每个密钥可以使用的 MCP 能力
- 管理用户、审计日志与沙箱状态
- 一键重置沙箱

### 1.2 核心约束

| 约束 | 说明 |
| --- | --- |
| 隔离 | 所有执行、下载、安装、文件写入都限制在容器内或容器工作区，宿主机只运行控制进程 |
| 可恢复 | 容器损坏后删除重建即可恢复；持久化仅限显式工作区 |
| 轻量 | 无 MCP 调用时内存占用极低；单二进制、无 Node 常驻、无外部中间件 |
| 安全 | MCP 密钥鉴权、能力级授权、审计、密钥哈希存储 |
| 易用 | 响应式 Web 面板，适配手机与桌面；首个注册用户为管理员 |

---

## 2. 已确认的关键决策

| 编号 | 决策 | 结论 | 状态 |
| --- | --- | --- | --- |
| D1 | 沙箱基础镜像 | 默认提供 Alpine 轻量镜像，另提供 Debian slim 兼容镜像；AI 的下载/安装/执行全部在容器内完成 | [已完成] |
| D2 | 沙箱网络 | 默认断网；面板可切换为 `bridge` 联网（容器以对应网络模式重建） | [已完成] |
| D3 | MCP 传输 | 以 Streamable HTTP（`/mcp`）为主，同时兼容旧版 HTTP+SSE（`/sse` + `/message`）与无会话 JSON-RPC（`/mcp/rpc`） | [已完成] |
| D4 | 语言与形态 | Go 单体二进制，内嵌 Web 面板静态资源 | [已完成] |
| D5 | 数据库 | SQLite（纯 Go 驱动 `modernc.org/sqlite`，免 CGO） | [已完成] |
| D6 | 隔离边界 | AI 只能通过 MCP 工具操作，不暴露宿主 Docker socket 给 AI | [已完成] |
| D7 | 容器内用户 | 容器内默认以 root 运行以支持 `apk`/`apt` 安装，隔离依赖容器边界（无特权、no-new-privileges、资源限额、无宿主敏感挂载） | [已完成] |

### 2.1 镜像选型说明

- `alpine` 档（默认）：体积最小，包含 bash、coreutils、curl、wget、git、jq、python3、pip、vim-tiny、unzip、tar、procps、ca-certificates、openssh-client。适合绝大多数终端任务。
- `debian-slim` 档（可选）：glibc 兼容性更好，适合需要预编译二进制、apt 生态的场景。
- 两档镜像均预置 `sleep infinity` 作为常驻入口，命令通过 `docker exec` 注入。

---

## 3. 调研结论（Phase 0）

### 3.1 调研结论

当前开源生态中不存在与本项目完全对应的实现。已有项目分别覆盖了部分能力，可借鉴其成熟做法，但“Go 单体 + Docker 沙箱 + MCP + Web 管理面板 + 首个注册用户即管理员 + SQLite 存密钥与权限”的组合需要自行实现。

### 3.2 参考项目

| 项目 | 语言 | 借鉴内容 | 许可证 |
| --- | --- | --- | --- |
| `open-webui/open-terminal` | Python | 面向 AI 的终端能力清单、镜像分档、API Key 鉴权 | MIT |
| `greenteodoro839/sandbox-mcp` | Python | Docker 沙箱生命周期、后台任务、SQLite 状态、签名 URL 大文件通道、空闲回收 | 见仓库 |
| `Automata-Labs-team/code-sandbox-mcp` | Go | `mark3labs/mcp-go` + Docker SDK 的 Go 落地写法、`stdcopy` 读取输出 | MIT |
| `L337-org/docker-mcp` / MCP Dockerized Server | Python/TS | SQLite 存 API Key、只读与破坏性工具分级、输出截断 | 见仓库 |

### 3.3 可复用的设计经验

1. 长驻沙箱采用“容器 `sleep infinity` + 每次 `docker exec`”，状态可保留且启动开销低。
2. 大文件走签名 URL 或宿主工作区旁路，避免把二进制内容塞进 MCP 上下文。
3. 后台长命令在容器内用 `setsid` 启动，日志与退出码写入工作区文件，宿主读取，服务重启后任务状态仍可查询。
4. MCP 工具错误信息设计为“可修正提示”，降低 AI 因一次报错放弃任务的概率。
5. 工具按只读、写、破坏性分级，并在服务端统一截断输出、限制超时。

状态：`[已完成]`

---

## 4. 总体架构

```mermaid
graph TD
    AI["AI 客户端 (MCP Client)"] -->|"POST /mcp (Bearer Key)"| CTRL["Go 控制进程 (单二进制)"]
    BROWSER["浏览器 (手机/电脑)"] -->|"HTTPS Cookie 会话"| CTRL
    CTRL -->|"Docker SDK"| SBX["沙箱容器 (exec / 文件 / 下载)"]
    CTRL --> DB["SQLite (用户/密钥/权限/审计/任务)"]
    CTRL --> WEB["内嵌 Web 面板静态资源"]
    SBX --> WS["工作区 Volume (持久)"]
```

### 4.1 组件职责

| 组件 | 职责 |
| --- | --- |
| Web 面板 | 登录注册、密钥与权限管理、沙箱状态与重置、用户管理、审计、设置 |
| MCP 服务 | Streamable HTTP `/mcp`、旧版 SSE `/sse`、无会话 JSON-RPC `/mcp/rpc`，统一按密钥鉴权与能力过滤 |
| 沙箱管理器 | 创建/启动/停止/删除容器，执行命令，管理后台任务 |
| 文件通道 | 工作区文件读写、签名 URL 上传下载 |
| SQLite | 所有持久化元数据 |
| 审计 | 记录登录、密钥操作、MCP 调用、沙箱重置等事件 |

### 4.2 进程与资源

- 常驻进程：仅 Go 控制进程。
- 沙箱容器：按需启动，空闲自动停止，不再调用时不占运行内存。
- 无 Redis、无外部数据库、无 Node 运行时。

---

## 5. 技术选型

| 领域 | 选型 | 理由 |
| --- | --- | --- |
| 语言 | Go 1.25 | 单二进制、低内存、强并发 |
| HTTP 路由 | 标准库 `net/http`（Go 1.22+ 方法路由） | 零额外依赖，够用 |
| MCP | `github.com/mark3labs/mcp-go` | 支持 Streamable HTTP，已在参考项目中验证 |
| Docker | `github.com/docker/docker/client` | 官方 SDK，容器全生命周期管理 |
| SQLite | `modernc.org/sqlite` | 纯 Go，免 CGO，便于交叉编译 |
| 密码哈希 | `golang.org/x/crypto/bcrypt` | 成熟稳定 |
| 会话 | 随机 32 字节 Token，存哈希到 SQLite | 简单可靠，便于吊销 |
| 前端 | 原生 HTML/CSS/JS，`embed` 内嵌 | 无构建步骤、体积小、易维护 |
| 日志 | 标准库 `log/slog` | 结构化、轻量 |

---

## 6. 目录结构（拟定）

```text
ai-terminal/
├── cmd/
│   └── server/
│       └── main.go              # 入口：加载配置、初始化 DB、启动 HTTP
├── internal/
│   ├── config/                  # 配置读取与环境变量
│   ├── db/                      # SQLite 连接、迁移、模型
│   ├── auth/                    # 密码、会话、MCP 密钥
│   ├── perm/                    # 能力位与工具映射
│   ├── sandbox/                 # Docker 客户端、生命周期、执行、任务
│   ├── mcp/                     # MCP 服务与工具注册
│   ├── httpapi/                 # 面板 API 与中间件
│   └── audit/                   # 审计写入
├── web/                         # 内嵌前端资源
│   ├── index.html
│   ├── app.js
│   └── style.css
├── images/
│   ├── alpine.Dockerfile
│   └── debian.Dockerfile
├── deploy/
│   ├── docker-compose.yml
│   └── install.sh
├── docs/
│   └── DEVELOPMENT_REPORT.md
├── go.mod
└── README.md
```

---

## 7. 数据库设计

### 7.1 表结构

```sql
CREATE TABLE users (
  id            INTEGER PRIMARY KEY AUTOINCREMENT,
  username      TEXT NOT NULL UNIQUE,
  password_hash TEXT NOT NULL,
  role          TEXT NOT NULL DEFAULT 'user',   -- admin | user
  created_at    INTEGER NOT NULL,
  last_login_at INTEGER
);

CREATE TABLE sessions (
  token_hash TEXT PRIMARY KEY,
  user_id    INTEGER NOT NULL,
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE TABLE mcp_keys (
  id           INTEGER PRIMARY KEY AUTOINCREMENT,
  user_id      INTEGER NOT NULL,
  name         TEXT NOT NULL,
  key_prefix   TEXT NOT NULL,
  key_hash     TEXT NOT NULL UNIQUE,
  permissions  INTEGER NOT NULL DEFAULT 0,      -- 能力位掩码
  enabled      INTEGER NOT NULL DEFAULT 1,
  last_used_at INTEGER,
  created_at   INTEGER NOT NULL,
  FOREIGN KEY(user_id) REFERENCES users(id) ON DELETE CASCADE
);

CREATE TABLE settings (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);

CREATE TABLE sandbox_meta (
  id           TEXT PRIMARY KEY,
  image        TEXT,
  network_mode TEXT,
  container_id TEXT,
  status       TEXT,
  created_at   INTEGER,
  last_used_at INTEGER
);

CREATE TABLE jobs (
  id          TEXT PRIMARY KEY,
  sandbox     TEXT,
  command     TEXT,
  status      TEXT,
  exit_code   INTEGER,
  created_at  INTEGER,
  finished_at INTEGER
);

CREATE TABLE audit_logs (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  user_id    INTEGER,
  key_id     INTEGER,
  action     TEXT NOT NULL,
  detail     TEXT,
  ip         TEXT,
  created_at INTEGER NOT NULL
);
```

### 7.2 能力位

| 能力 | 位值 | 对应工具 |
| --- | --- | --- |
| `exec` | 1<<0 | `exec` |
| `exec_background` | 1<<1 | `exec_background`、`job_status`、`job_kill` |
| `fs_read` | 1<<2 | `fs_list`、`fs_read` |
| `fs_write` | 1<<3 | `fs_write`、`fs_edit` |
| `fs_delete` | 1<<4 | `fs_delete`、`fs_move` |
| `upload` | 1<<5 | `upload_url` |
| `download` | 1<<6 | `download_url` |
| `container_status` | 1<<7 | `container_status` |
| `container_reset` | 1<<8 | `container_reset` |

---

## 8. 认证与权限模型

### 8.1 用户与首个管理员

- 注册接口在写入时判断 `users` 表是否为空：为空则新用户 `role=admin`，否则 `role=user`。
- 管理员可开关“允许注册”；默认允许。
- 密码使用 bcrypt，登录成功后创建会话 Token，写入 `sessions` 的哈希，Cookie 设置 `HttpOnly`、`SameSite=Lax`，HTTPS 下附加 `Secure`。

### 8.2 MCP 密钥

- 密钥格式：`atm_` + 32 字节随机数的十六进制或 base64url。
- 数据库只存 SHA-256 哈希与前缀，明文仅在创建时展示一次。
- 每个密钥归属一个用户，独立的能力位掩码与启用状态。
- 请求 `/mcp`、`/mcp/rpc`、`/sse`、`/message` 必须带 `Authorization: Bearer <key>`；服务端哈希后查库并校验启用状态。

### 8.3 能力过滤

- `tools/list`：只返回当前密钥能力位允许的工具。
- `tools/call`：二次校验，未授权直接返回结构化拒绝信息。
- 面板与 MCP 的所有敏感操作写入审计日志。

---

## 9. Docker 沙箱设计

### 9.1 隔离与资源限制

容器创建参数（默认值可在面板设置中调整）：

| 参数 | 默认 | 说明 |
| --- | --- | --- |
| `network_mode` | `none` | 面板可切换为 `bridge` |
| `memory` | `512m` | 内存上限 |
| `nano_cpus` | `1.0` CPU | CPU 上限 |
| `pids_limit` | `256` | 进程数上限 |
| `cap_drop` | 不额外丢弃 | 保留 Docker 默认能力集，以便 `apk`/`apt` 安装软件 |
| `security_opt` | `no-new-privileges` | 禁止提权 |
| `user` | root（容器内） | 支持包安装；隔离依赖容器边界 |
| 工作区 | `data/sandboxes/<id>/workspace` 绑定到 `/workspace` | 唯一持久化区域 |
| 根文件系统 | 可写但随容器销毁 | 允许安装软件，重置即还原 |

说明：容器根文件系统保持可写，以便 AI 执行 `apt`/`pip` 安装；其写入层随容器删除而完全丢弃，宿主机文件不受影响。需要更严格模式时，可在设置中开启只读根文件系统（此时禁用包安装）。

### 9.2 生命周期

1. 首次调用时创建容器并启动。
2. 每次调用更新 `last_used_at`。
3. 空闲超过阈值自动 `stop`，下次调用自动 `start`。
4. 面板“重置”执行 `stop + remove + create + start`，可选清空工作区。
5. 超过最大存活期或数量上限时回收。

### 9.3 命令执行

- 同步 `exec`：`ContainerExecCreate` + `ContainerExecAttach` + `stdcopy` 分离 stdout/stderr，读取退出码，外层用 `timeout` 限制时长。
- 输出超过阈值截断并附提示，避免撑爆上下文。
- 后台任务：容器内 `setsid` 启动，stdout/stderr 写入 `/run/ai-terminal/jobs/<id>.log`，退出码写入 `<id>.exit`，任务元数据写入 SQLite；宿主读取日志实现 `job_status`，`job_kill` 终止进程组。后台 reconciler 会定期把已结束但无人轮询的任务更新为终态。

### 9.4 文件与传输

- 小文件：`fs_read`/`fs_write` 通过工作区宿主目录直接读写，路径严格限制在 `/workspace` 内并拒绝 `..`。
- 大文件：`upload_url`/`download_url` 生成 HMAC 签名、带过期时间的 URL，字节通过普通 HTTP 传输，不进入 MCP 上下文。
- 所有下载可选择由容器内 `curl` 执行，确保网络流量与落盘都在容器侧完成。

---

## 10. MCP 工具清单与传输兼容

端点：

| 传输 | 路径 | 协议版本 | 说明 |
| --- | --- | --- | --- |
| Streamable HTTP | `POST/GET/DELETE /mcp` | 2025-03-26 起 | 新客户端主入口，带 `Mcp-Session-Id` |
| 兼容回退 | `POST /mcp`（无 session） | 旧版 | 非 `initialize` 请求自动按无会话 JSON-RPC 处理 |
| 旧版 HTTP+SSE | `GET /sse` + `POST /message` | 2024-11-05 | 首事件返回 `endpoint`，兼容 `/messages` 与 `session_id` 等别名 |
| 无会话 JSON-RPC | `POST /mcp/rpc` | 旧版 | 直接处理 JSON-RPC 与批量数组，不做 initialize/session |

- 旧版 SSE 的 `endpoint` 默认返回相对路径；设置 `AT_PUBLIC_URL` 后返回绝对地址，适配反向代理。
- 所有传输共用同一密钥、能力过滤、审计与使用时间更新逻辑。
- 协议版本由 `mcp-go` 协商，覆盖 2024-11-05 到最新版本。

### 10.1 持久会话与静态预览

- 持久会话：`exec` 传 `session_id` 时，在 `/run/ai-terminal/sessions/<id>` 下创建 FIFO 与常驻 shell，命令通过 FIFO 写入，输出写入 `out` 文件并用随机标记分隔；`cd`、`export` 与变量跨调用保留。会话按用户校验所有权，超时会终止该会话 shell，`session_close` 主动释放。
- 目录下载：`download_url` 检测到目录时，在宿主运行时目录 `transfers/` 生成 tar.gz（512 MiB / 20000 文件上限），通过独立的 `/transfer/archive` 端点返回签名下载 URL；归档限制保留数量和总量，超过 24 小时的归档在下次生成时清理。
- 静态预览：`preview_url` 生成签名 inline URL，按扩展名设置 Content-Type；HTML 响应带 `Content-Security-Policy: sandbox ...`，运行在不透明源，避免接触面板会话。
- 静态站点：`preview_site` 对目录签名并返回 `/preview-site/<token>/`，按相对路径提供 HTML/CSS/JS/图片，自动补 `index.html`；这是静态文件服务，不做端口反向代理。
- 临时访问策略：管理员在设置页控制 `access.enabled` 与 `access.max_ttl`（1 分钟到 24 小时）。`upload_url`、`download_url`、`preview_url`、`preview_site` 统一走 `ClampAccessTTL`，关闭时拒绝生成，超过上限时自动收敛。
- 端口预览：沙箱内动态 Web 服务不做公网反向代理或端口转发；Web 预览使用平台内置预览能力或 `deploy-website` 技能。

| 工具 | 能力位 | 说明 |
| --- | --- | --- |
| `exec` | `exec` | 在容器内执行命令并等待结果；传 `session_id` 复用持久 shell |
| `session_close` | `exec` | 关闭持久 shell 会话 |
| `run_code` | `exec` | 直接运行 Python / Node.js / shell 代码字符串 |
| `exec_background` | `exec_background` | 启动后台命令，返回 `job_id` |
| `job_status` | `exec_background` | 查询任务状态与日志尾部 |
| `job_kill` | `exec_background` | 终止后台任务 |
| `fs_list` | `fs_read` | 列出工作区目录 |
| `fs_read` | `fs_read` | 读取小文本文件 |
| `fs_search` | `fs_read` | 正则搜索工作区，支持 glob 与大小写开关 |
| `fs_write` | `fs_write` | 写入或覆盖文本文件 |
| `fs_edit` | `fs_write` | 精确文本替换 |
| `fs_move` | `fs_delete` | 移动或重命名 |
| `fs_delete` | `fs_delete` | 删除文件或目录 |
| `upload_url` | `upload` | 生成上传签名 URL |
| `download_url` | `download` | 生成下载签名 URL |
| `container_status` | `container_status` | 查看容器状态与资源使用 |
| `container_reset` | `container_reset` | 重建容器，可选清空工作区 |

---

## 11. Web 面板设计

### 11.1 页面

| 页面 | 功能 |
| --- | --- |
| 登录 / 注册 | 账号密码；首个注册用户自动成为管理员 |
| 总览 | 容器状态、内存占用、运行时长、重置按钮、网络开关 |
| MCP 密钥 | 创建/删除密钥、复制明文、逐项能力开关、启用停用 |
| 用户 | 管理员查看用户列表、修改角色、启用注册开关 |
| 审计 | 按时间查看登录、密钥、MCP 调用、重置事件 |
| 设置 | 镜像档位、资源限额、超时、输出上限、空闲回收、网络 |

### 11.2 交互与适配

- 原生 HTML/CSS/JS，`embed` 进二进制，无构建步骤。
- 视觉：极光渐变 + 玻璃拟态，总览页使用状态 Hero 卡与动态状态光环。
- 响应式布局：桌面固定侧边栏，手机抽屉导航；断点 960px / 768px。
- 深色主题为默认，支持浅色切换，并同步浏览器 `theme-color`。
- 动效：页面切换逐项上浮、骨架屏、顶部加载条、Toast 滑入、Modal 缩放；尊重 `prefers-reduced-motion`。
- 性能：静态资源内嵌并带 `ETag`，命中返回 304；CSS 仅用 transform/opacity 动画。
- 所有写操作显示结果提示，密钥明文仅展示一次。

### 11.3 面板 API

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| POST | `/api/register` | 注册 |
| POST | `/api/login` | 登录 |
| POST | `/api/logout` | 退出 |
| GET | `/api/me` | 当前用户 |
| GET/POST | `/api/keys` | 列出/创建 MCP 密钥 |
| PATCH/DELETE | `/api/keys/{id}` | 修改能力/删除 |
| GET | `/api/dashboard` | 沙箱与资源状态 |
| POST | `/api/sandbox/reset` | 重置沙箱 |
| POST | `/api/sandbox/network` | 切换网络 |
| GET/PATCH | `/api/settings` | 读取/更新设置 |
| GET | `/api/users` | 用户列表（管理员） |
| PATCH | `/api/users/{id}` | 修改角色/状态（管理员） |
| GET | `/api/audit` | 审计日志 |

---

## 12. 安全设计

| 风险 | 缓解措施 |
| --- | --- |
| 容器逃逸 | 无特权、`no-new-privileges`、资源限制、Docker 默认能力集；不挂载宿主敏感目录 |
| 宿主机被修改 | 仅绑定专用工作区目录；容器根文件系统随销毁丢弃 |
| 未授权访问 | MCP 密钥鉴权、面板会话鉴权、能力位校验 |
| 暴力破解 | 登录失败按 IP + 用户名限流并临时锁定 |
| CSRF | 双重提交 Cookie + `X-CSRF-Token` 校验面板写操作 |
| 密钥泄露 | 数据库存哈希、日志脱敏、明文仅展示一次 |
| 路径穿越 | 文件工具将路径解析到工作区根内，拒绝 `..` 与符号链接逃逸 |
| 资源耗尽 | 内存/CPU/PID 限额、命令超时、输出截断、最大沙箱数 |
| SSRF | 签名 URL 限定工作区路径与有效期；下载由容器发起 |
| 审计缺失 | 关键操作全部落库 |

说明：控制进程需要访问 Docker，运行账号应仅具备所需最小权限；Docker socket 只提供给控制进程，AI 无法直接调用 Docker。

---

## 13. 轻量与性能目标

| 指标 | 目标 |
| --- | --- |
| 控制进程空闲 RSS | ≤ 30 MB |
| 空闲时沙箱容器 | 自动停止，不占运行内存 |
| 基础数据库体积 | < 1 MB |
| 二进制约 | < 35 MB |
| 冷启动到可服务 | < 2 秒 |
| MCP 单次 exec 额外开销 | 主要是容器内命令本身耗时 |

实现手段：Go 单二进制、标准库路由、内嵌静态资源、纯 Go SQLite、按需容器、空闲回收。

---

## 14. 开发里程碑与任务清单

> 说明：测试环境已安装 Docker 20.10.24（overlay2 + cgroup v2），核心沙箱集成测试已实测通过。网络开关、工作区清空与面板目视回归仍标记为 `[进行中]`。

### Phase 0：调研与设计

- [已完成] 检索同类项目并对比
- [已完成] 拉取并阅读 `open-terminal`、`sandbox-mcp`、`code-sandbox-mcp`
- [已完成] 确认镜像、网络、传输三项决策
- [已完成] 完成架构、数据库、权限、沙箱、面板设计

### Phase 1：工程脚手架

- [已完成] 初始化 `go.mod` 与目录结构
- [已完成] 配置加载（环境变量 + 默认值）
- [已完成] 结构化日志
- [已完成] 标准库路由与健康检查 `/healthz`
- [已完成] `embed` 前端资源

### Phase 2：数据层

- [已完成] SQLite 连接与 PRAGMA（WAL、外键）
- [已完成] 建表迁移
- [已完成] users/sessions/mcp_keys/settings/sandbox_meta/jobs/audit 的访问层
- [已完成] 单元测试

### Phase 3：认证

- [已完成] 注册，首个用户为管理员
- [已完成] bcrypt 密码哈希
- [已完成] 登录/登出与会话 Cookie
- [已完成] 鉴权中间件与角色校验
- [已完成] 测试：首个管理员、错误密码
- [已完成] 登录失败限流与临时锁定
- [已完成] CSRF 双重提交校验
- [已完成] 修改密码 / 管理员重置密码 / 登出全部设备

### Phase 4：MCP 密钥与权限

- [已完成] 密钥生成、哈希存储、前缀展示
- [已完成] 能力位定义与工具映射
- [已完成] 密钥创建/删除/启用/改权限 API
- [已完成] 测试：无权限工具不可见、不可调用

### Phase 5：Docker 沙箱管理器

- [已完成] Alpine 和 Debian slim 镜像 Dockerfile
- [已完成] Docker 客户端初始化与连通性检查
- [已完成] 创建/启动/停止/删除/重置
- [已完成] 网络模式切换
- [已完成] 资源限制参数
- [已完成] 空闲回收
- [已完成] 集成测试：镜像构建、容器创建/复用、exec、网络连通、容器重置（Docker 20.10.24 实测）

### Phase 6：MCP 服务

- [已完成] Streamable HTTP 单端点 `/mcp`
- [已完成] 旧版 HTTP+SSE `/sse` + `/message`（含 `/messages`、`session_id` 别名）
- [已完成] 持久会话 exec 与 `session_close`
- [已完成] 目录 tar.gz 打包下载、`preview_url` 单文件预览与 `preview_site` 静态站点预览
- [已完成] `run_code`、`fs_search`、`container_metrics`
- [已完成] 面板“临时访问”开关与最长时长策略
- [已完成] 无会话 JSON-RPC `/mcp/rpc` 与 `/mcp` 无 session 回退
- [已完成] JSON-RPC 批量请求与 `AT_PUBLIC_URL` 绝对 endpoint
- [已完成] Bearer 鉴权接入
- [已完成] 工具注册与 `tools/list` 能力过滤
- [已完成] `tools/call` 能力校验
- [已完成] 输出截断与可修正错误
- [已完成] 测试：越权拒绝、正常调用

### Phase 7：命令执行与后台任务

- [已完成] 同步 `exec`（stdout/stderr/退出码/超时）
- [已完成] `exec_background` 与日志文件
- [已完成] `job_status` / `job_kill`
- [已完成] 测试：后台任务启动/查询/终止、同步 exec 超时（Docker 实测）

### Phase 8：文件与传输

- [已完成] `fs_list` / `fs_read` / `fs_write` / `fs_edit` / `fs_move` / `fs_delete`
- [已完成] 路径限制与符号链接检查
- [已完成] `upload_url` / `download_url` 签名与过期
- [已完成] 测试：路径穿越拒绝、签名过期拒绝

### Phase 9：Web 面板

- [已完成] 登录/注册页面
- [已完成] 总览与沙箱控制
- [已完成] 密钥与能力开关
- [已完成] 用户管理（管理员）
- [已完成] 审计与设置
- [已完成] 响应式适配与主题
- [已完成] 账号页（修改密码、登出所有设备）
- [已完成] 密钥改名
- [已完成] 审计日志分页
- [已完成] 已完成任务清理入口
- [已完成] 视觉重构：极光玻璃主题、状态 Hero、骨架屏与页面过渡
- [已完成] 静态资源 ETag 缓存（命中返回 304）

### Phase 10：审计与设置

- [已完成] 审计事件写入与查询
- [已完成] 设置持久化与生效
- [已完成] 密钥使用时间更新
- [已完成] 请求日志（方法/路径/状态/耗时/IP，不记录查询串）

### Phase 11：打包与部署

- [已完成] 多阶段构建 Dockerfile
- [已完成] `docker-compose.yml`（含 Docker socket 与数据卷）
- [已完成] 安装脚本与首次启动说明
- [已完成] README 与使用文档

### Phase 12：测试与验收

- [已完成] 单元测试（auth/perm/db/sandbox/httpapi）
- [已完成] 集成测试（Docker 沙箱核心路径，已实测）
- [已完成] `gofmt`、`go vet`、`go test ./...` 全部通过
- [已完成] 内存与冷启动实测（二进制 21MB，空闲 RSS 约 1.7MB）
- [进行中] 手机与桌面面板回归（需人工目视检查）
- [进行中] 验收清单逐项确认

---

## 15. 验收标准

- [已完成] 首个访问并注册的用户角色为管理员，后续注册为普通用户
- [已完成] 面板可创建 MCP 密钥，并逐项开关能力
- [已完成] 仅授权 `fs_read` 的密钥无法调用 `exec`
- [已完成] 旧版 HTTP+SSE 与无会话 JSON-RPC 可用（curl 实测 2024-11-05 initialize、tools/list、批量与 `/mcp` 回退）
- [已完成] 持久会话 exec 保留 `cd` / 环境变量（Docker 实测）
- [已完成] 目录打包下载、静态 HTML 预览、`/preview-site/<token>/` 静态站点、`run_code`、`fs_search`、`container_metrics`（实测）
- [已完成] 沙箱内动态端口不通过本项目反向代理（符合平台规则）
- [已完成] 管理员可设置临时访问开关与最长时长，链接到期失效（单元测试）
- [已完成] AI 可通过 `/mcp` 执行命令、读写文件、上传下载（exec、fs、传输均已实测）
- [已完成] 命令中的下载与安装发生在沙箱容器内（实测容器内 `apk add`、`curl` 联网）
- [进行中] 面板可关闭网络，关闭后容器无法联网
- [已完成] 一键重置后容器恢复初始状态，容器内改动丢失（实测重建并保留工作区）
- [进行中] 工作区可选择保留或清空（保留已验证，清空待实测）
- [进行中] 面板在 375px 手机宽度与桌面宽度均正常使用
- [已完成] 空闲时控制进程 RSS 不超过 30MB（实测约 1.7MB）
- [已完成] 审计日志记录登录、密钥、MCP 调用、重置
- [已完成] `go test ./...`、`go vet`、`gofmt` 全部通过

---

## 16. 风险与缓解

| 风险 | 影响 | 缓解 |
| --- | --- | --- |
| Docker 权限过大 | 高 | 控制进程最小权限运行；不向 AI 暴露 socket；专用网络与工作区 |
| 环境无 Docker | 中 | 启动时检测并给出明确错误；面板显示不可用状态 |
| Alpine 兼容性 | 中 | 提供 Debian slim 档切换 |
| 大输出撑爆上下文 | 中 | 统一截断与分页提示 |
| 后台任务失控 | 中 | 超时、进程组终止、任务上限 |
| 面板明文密钥泄露 | 中 | 仅展示一次、哈希存储、审计 |
| SQLite 并发 | 低 | WAL 模式、短事务、必要时串行化写 |
| 容器化部署路径 | 中 | 数据目录要求宿主机与容器使用相同绝对路径，已在 compose 与 README 说明 |

---

## 17. 报告维护约定

1. 每完成一个任务，将该任务状态从 `[待开始]` 改为 `[进行中]`，验证通过后改为 `[已完成]`。
2. 每次状态变更同步更新顶部“当前阶段”和“文档版本”。
3. 验收标准必须在实测通过后才可标记完成。
4. 发现设计变更时，先在“已确认的关键决策”中新增条目并标注日期。

---

## 18. 当前状态汇总

| 阶段 | 状态 |
| --- | --- |
| Phase 0 调研与设计 | [已完成] |
| Phase 1 工程脚手架 | [已完成] |
| Phase 2 数据层 | [已完成] |
| Phase 3 认证 | [已完成] |
| Phase 4 密钥与权限 | [已完成] |
| Phase 5 Docker 沙箱 | [已完成] |
| Phase 6 MCP 服务 | [已完成] |
| Phase 7 执行与任务 | [已完成] |
| Phase 8 文件与传输 | [已完成] |
| Phase 9 Web 面板 | [已完成] |
| Phase 10 审计与设置 | [已完成] |
| Phase 11 打包与部署 | [已完成] |
| Phase 12 测试与验收 | [进行中]（核心集成通过，网络开关与目视回归待补） |
