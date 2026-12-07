# AI Terminal

[![CI](https://github.com/ssdxftx/ai-terminal/actions/workflows/ci.yml/badge.svg)](https://github.com/ssdxftx/ai-terminal/actions/workflows/ci.yml)
[![Docker Images](https://github.com/ssdxftx/ai-terminal/actions/workflows/docker.yml/badge.svg)](https://github.com/ssdxftx/ai-terminal/actions/workflows/docker.yml)

面向 AI 的终端沙箱：通过 MCP（Model Context Protocol）向 AI 提供真实终端能力，所有命令、下载与文件操作都限制在 Docker 容器内，不影响宿主机。附带响应式 Web 管理面板与 SQLite 存储。

- 单 Go 二进制，内嵌 Web 面板，无 Node 常驻进程
- Docker 沙箱隔离：内存、CPU、PID 限额，`no-new-privileges`，无宿主敏感挂载
- 同一密钥支持 Streamable HTTP、旧版 HTTP+SSE 与无会话 JSON-RPC 三种 MCP 传输
- 每个密钥独立能力位：执行、后台任务、读写删文件、上传下载、查看与重置沙箱
- 持久会话 `exec`、后台长任务、目录打包下载、静态站点预览、运行代码与容器指标
- 首个注册用户自动成为管理员；SQLite 只保存密钥哈希
- 登录限流、CSRF 防护、密码管理、审计日志与临时访问策略
- 响应式面板，适配手机与桌面，深色与浅色主题

## 架构

```text
AI 客户端 / 脚本
      │  MCP：Streamable HTTP / SSE / JSON-RPC
      ▼
ai-terminal（Go 单二进制）
      ├─ Web 面板 + REST API（SQLite）
      ├─ MCP 服务（Bearer 密钥、能力位、审计）
      └─ Docker 沙箱管理器
             │  docker exec / 文件 / 后台任务 / 指标
             ▼
     ai-terminal-sandbox 容器
             ├─ /workspace（bind mount，共享工作区）
             └─ /run/ai-terminal（私有运行时目录：任务、会话、归档、临时文件）
```

控制进程通过 Docker socket 管理沙箱；AI 只能调用受控 MCP 工具，不会直接接触 Docker API。

## 镜像

GitHub Actions 会自动构建多架构镜像（`linux/amd64`、`linux/arm64`）并推送到 GitHub Container Registry：

| 镜像 | 标签 | 说明 |
| --- | --- | --- |
| `ghcr.io/ssdxftx/ai-terminal` | `latest`、`vX.Y.Z`、`X.Y`、`sha-<commit>` | 控制进程与 Web 面板 |
| `ghcr.io/ssdxftx/ai-terminal-sandbox` | `alpine`、`debian`、`alpine-latest`、`debian-latest`、`X.Y.Z-alpine` | 沙箱运行时 |

触发规则：

- 推送到 `main`：生成 `latest`、`main`、`sha-*` 标签
- 推送 `v*` 标签：生成语义化版本标签，例如 `v1.2.3`、`1.2.3`、`1.2`
- Pull Request：只构建 `linux/amd64`，不推送
- 手动运行：Actions 页面选择 `Docker Images` → `Run workflow`

GHCR 包默认是私有的。要么在 GitHub 包设置里把包改为 public，要么先登录：

```bash
# 使用 GitHub PAT（需要 read:packages）
echo "$GH_TOKEN" | docker login ghcr.io -u <github-user> --password-stdin
```

## 快速开始

前置条件：Docker。使用预构建镜像时不需要本地 Go 环境。

### 使用预构建镜像

```bash
# 准备数据目录（宿主机与容器使用相同绝对路径）
mkdir -p /opt/ai-terminal/data

# 启动控制进程
docker run -d --name ai-terminal \
  --restart unless-stopped \
  -p 8080:8080 \
  -v /opt/ai-terminal/data:/opt/ai-terminal/data \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -e AT_DATA_DIR=/opt/ai-terminal/data \
  -e AT_SANDBOX_WORKSPACE=/opt/ai-terminal/data/workspace \
  -e AT_SANDBOX_IMAGE=ghcr.io/ssdxftx/ai-terminal-sandbox:alpine \
  ghcr.io/ssdxftx/ai-terminal:latest
```

打开 `http://localhost:8080`，注册的第一个账号即为管理员。通过非 localhost 的明文 HTTP 访问时，需要额外加 `-e AT_SECURE_COOKIES=false`，仅限受信任的本地网络。

### 从源码构建

前置条件：Go 1.26+、Docker。

```bash
# 构建沙箱镜像
bash deploy/install.sh

# 直接启动（数据默认写入 ./data）
go run ./cmd/server
```

也可以构建控制进程镜像：

```bash
docker build -t ai-terminal:latest .
```

## Docker Compose 部署

控制进程需要访问 Docker socket。沙箱的 bind 挂载由宿主机 Docker 解析，因此数据目录必须使用**宿主机与容器相同的绝对路径**（默认 `/opt/ai-terminal/data`）。

```bash
# 创建数据目录
sudo mkdir -p /opt/ai-terminal/data

# 构建沙箱镜像并启动
bash deploy/install.sh up
```

修改数据目录、端口或沙箱镜像：

```bash
AT_DATA_HOST=/srv/ai-terminal/data \
AT_PORT=9090 \
AT_SANDBOX_IMAGE=ghcr.io/ssdxftx/ai-terminal-sandbox:alpine \
bash deploy/install.sh up
```

## 配置

所有配置通过环境变量提供：

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `AT_LISTEN_ADDR` | `:8080` | HTTP 监听地址 |
| `AT_DATA_DIR` | `./data` | 数据目录 |
| `AT_DB_PATH` | `<data>/ai-terminal.db` | SQLite 路径 |
| `AT_SECURE_COOKIES` | `true` | 生产默认开启；仅在本地 HTTP 调试时显式设为 `false` |
| `AT_SESSION_TTL` | `168h` | 面板会话有效期 |
| `AT_ALLOW_REGISTER` | `true` | 是否允许注册（首个用户始终可注册） |
| `AT_SANDBOX_IMAGE` | `ai-terminal-sandbox:alpine` | 沙箱镜像；使用 GHCR 时改为预构建镜像 |
| `AT_SANDBOX_NETWORK` | `bridge` | 初始网络模式，`bridge` 或 `none` |
| `AT_SANDBOX_MEMORY` | `512m` | 沙箱内存上限；无单位时按 MiB 解释 |
| `AT_SANDBOX_CPUS` | `1.0` | 沙箱 CPU 核数 |
| `AT_SANDBOX_PIDS` | `256` | 沙箱 PID 上限 |
| `AT_SANDBOX_IDLE` | `30m` | 空闲后自动停止沙箱 |
| `AT_SANDBOX_WORKSPACE` | `<data>/workspace` | 共享工作区，不能是 `/` 或系统目录 |
| `AT_RUNTIME_DIR` | `<data>/runtime` | 私有运行时目录，保存任务、会话、归档和临时文件 |
| `AT_EXEC_TIMEOUT` | `120s` | 单条命令默认超时 |
| `AT_OUTPUT_LIMIT` | `100000` | 返回给 AI 的输出字节上限 |
| `AT_MAX_OUTPUT_BYTES` | `4194304` | 单次执行收集的输出上限 |
| `AT_LOGIN_MAX_ATTEMPTS` | `5` | 登录失败次数上限 |
| `AT_LOGIN_WINDOW` | `15m` | 失败计数窗口 |
| `AT_LOGIN_BLOCK` | `15m` | 触发上限后的锁定时间 |
| `AT_PUBLIC_URL` | 空 | 外部访问地址，例如 `https://mcp.example.com`，用于旧版 SSE 绝对 endpoint |

放在反向代理后面时，建议透传：

- `X-Forwarded-Host`
- `X-Forwarded-Proto`
- `X-Real-IP`

这样签名链接和 SSE endpoint 会使用外部域名与 HTTPS。

## 连接 MCP 客户端

在面板中创建 MCP 密钥，选择允许的能力，然后把密钥填入 MCP 客户端。明文仅在创建或重新生成时显示一次；旧密钥遗忘时可在面板点击“重新生成”，旧密钥会立即失效。

三种接入方式共用同一个密钥：

| 方式 | 端点 | 适用客户端 |
| --- | --- | --- |
| Streamable HTTP | `POST /mcp` | 2025-03-26 及之后的新客户端 |
| 旧版 HTTP+SSE | `GET /sse` + `POST /message` | 2024-11-05 客户端、只支持 SSE 的旧工具 |
| 无会话 JSON-RPC | `POST /mcp/rpc` | 直接 POST JSON-RPC、不做 initialize/session 的脚本或网关 |

所有请求都带：

```text
Authorization: Bearer atm_xxxxxxxx
```

新客户端示例：

```json
{
  "mcpServers": {
    "ai-terminal": {
      "type": "streamable-http",
      "url": "https://mcp.example.com/mcp",
      "headers": {
        "Authorization": "Bearer atm_xxxxxxxx"
      }
    }
  }
}
```

旧版 SSE 客户端示例：

```json
{
  "mcpServers": {
    "ai-terminal": {
      "type": "sse",
      "url": "https://mcp.example.com/sse",
      "headers": {
        "Authorization": "Bearer atm_xxxxxxxx"
      }
    }
  }
}
```

旧版客户端先连接 `/sse`，服务端返回 `endpoint` 事件，再把 JSON-RPC 消息 POST 到该地址。消息端点接受 `sessionId`、`session_id`、`session`、`sid` 四种参数名，并兼容 `/message`、`/messages` 及带尾斜杠的路径。

无会话脚本示例：

```bash
curl -s https://mcp.example.com/mcp/rpc \
  -H "Authorization: Bearer atm_xxxxxxxx" \
  -H "Content-Type: application/json" \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}'
```

`POST /mcp` 内置兼容回退：请求不带 `Mcp-Session-Id` 且不是 `initialize` 时，按无会话 JSON-RPC 处理。JSON-RPC 批量数组同样支持。协议版本由底层 SDK 协商，覆盖 2024-11-05 到最新版本。

持久会话示例：

```json
{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"exec","arguments":{"session_id":"work","command":"cd /tmp && export FOO=bar"}}}
```

后续调用使用相同 `session_id` 时，`pwd` 和 `FOO` 会保留；结束时调用 `session_close`。

## 工具

| 工具 | 能力 | 说明 |
| --- | --- | --- |
| `exec` | 执行命令 | 同步执行；传 `session_id` 可保持 `cd` / `export` / 变量 |
| `session_close` | 执行命令 | 关闭持久 shell 会话 |
| `run_code` | 执行命令 | 直接运行 Python / Node.js / shell 代码字符串 |
| `exec_background` | 后台任务 | 返回 job_id |
| `job_status` / `job_kill` | 后台任务 | 查看日志尾部 / 终止 |
| `fs_list` / `fs_read` | 读取文件 | 工作区目录与文本读取 |
| `fs_search` | 读取文件 | 按正则搜索工作区，支持 glob 与大小写开关 |
| `fs_write` / `fs_edit` / `fs_move` | 写入文件 | 覆盖写入 / 精确替换 / 移动 |
| `fs_delete` | 删除文件 | 删除文件或目录 |
| `upload_url` | 上传文件 | 签名 URL，PUT 原始字节 |
| `download_url` | 下载文件 | 签名 URL；目录自动打包为 tar.gz |
| `preview_url` | 下载与预览 | 签名 inline URL，支持单文件 HTML、图片、PDF、文本；HTML 运行在不透明沙箱源 |
| `preview_site` | 下载与预览 | 把目录作为静态站点挂到 `/preview-site/<token>/`，支持相对路径的 CSS/JS/图片 |
| `container_status` | 查看沙箱 | 容器状态与配置 |
| `container_metrics` | 查看沙箱 | CPU、内存、网络、PID 实时用量 |
| `container_reset` | 重置沙箱 | 重建容器，可选清空工作区 |

`tools/list` 只返回当前密钥已授权的能力，未授权工具在 `tools/call` 时也会被拒绝。

### 静态预览

`preview_url` 预览单个文件；`preview_site` 把目录作为静态站点挂在当前域名的 `/preview-site/<token>/` 下，自动补 `index.html`，支持相对路径的 CSS、JS、图片，适合 Vite、React、Vue 等静态构建产物。HTML 响应带 `Content-Security-Policy: sandbox`，运行在不透明源，不会接触面板会话。SVG 一律以附件下载，避免同源脚本执行。

本项目不做端口反向代理或动态服务穿透。需要动态 Web/API 预览时，请把服务放在本项目之外运行。

### 临时访问策略

管理员可在面板“设置 → 临时访问”中控制 AI 生成的临时链接：

- 开关：关闭后 `upload_url`、`download_url`、`preview_url`、`preview_site` 全部拒绝生成链接
- 最长时长：1 分钟到 24 小时；AI 请求的时长超过上限时自动收敛到上限，到期后链接自动失效
- 适用范围：静态文件、静态站点与目录归档；不包含动态端口代理

## 沙箱生命周期

1. 首次调用工具时创建并启动沙箱容器。
2. 每次调用更新最后使用时间。
3. 空闲超过 `AT_SANDBOX_IDLE` 自动停止，下次调用自动启动。
4. 面板“重置”或 `container_reset` 执行 `stop + remove + create + start`，可选清空工作区。
5. 命令在 `/workspace` 执行；任务脚本、日志、会话与归档保存在工作区之外的私有运行时目录，并通过独立 bind mount 暴露为 `/run/ai-terminal`。

默认资源上限：512 MiB 内存、1 CPU、256 PIDs。参考占用（空闲、单实例）：

| 项目 | 占用 |
| --- | --- |
| 应用镜像 | 约 24 MB |
| 沙箱镜像（Alpine） | 约 190 MB |
| 应用常驻内存 | 约 6 MiB |
| 沙箱常驻内存 | 约 1-2 MiB |

实际占用取决于工作区文件、运行中的命令和安装的软件。

## 安全模型

- 隔离边界是 Docker 容器：`no-new-privileges`、capability 白名单、内存/CPU/PID/nofile 限额、容器日志轮转、无宿主敏感目录挂载
- 持久化区域是工作区与私有运行时目录；容器根文件系统随删除重建而还原
- 控制进程持有 Docker socket，AI 只能通过受控工具间接操作
- 控制进程使用 `os.Root` 约束所有工作区和运行时文件操作；绝对符号链接、越界相对链接和 `..` 逃逸都会被拒绝，运行时目录不位于工作区内
- 面板密码使用 bcrypt；会话与 MCP 密钥只存哈希
- 登录失败按 IP 与 IP + 用户名双重限流并临时锁定；注册接口也有限流；面板写操作使用 CSRF 双重提交校验
- 支持自助修改密码、管理员重置密码、登出所有设备
- 请求日志记录方法、路径、状态、耗时与来源 IP，不记录查询串；预览站点 token 在日志中脱敏
- 文件工具拒绝 `..` 与符号链接逃逸；单次读取和编辑默认上限 8 MiB，上传上限 200 MiB 且流式写盘
- 后台任务记录所属用户和密钥，普通用户只能查看、终止自己的任务
- `container_reset` 仅管理员可调用；普通用户创建密钥时不能授予该权限；空权限表示无权限
- SVG 预览强制下载并附加 CSP；HTML 预览运行在 sandbox 不透明源
- 签名 URL 带过期时间与 HMAC 校验；优先使用 `AT_PUBLIC_URL` 生成外部链接
- 关键操作写入审计日志，审计记录保留 30 天

容器内默认以 root 运行，以便 AI 执行 `apk` / `apt` 安装软件；隔离依赖容器边界。控制进程仍以 root 持有 Docker socket，务必只把服务暴露给可信用户，并优先通过 HTTPS 反向代理部署；生产环境建议在 Docker socket 前增加只开放必要 API 的代理。

当前采用单沙箱共享模型：所有用户和密钥共享同一个 `/workspace`，彼此可以看到和修改工作区文件；任务所有权只限制任务列表、任务状态和终止操作。需要用户间强制文件隔离时，应为每个用户部署独立实例。

HTTPS 部署时设置 `AT_PUBLIC_URL=https://...`（会自动启用 Secure cookie），或显式设置 `AT_SECURE_COOKIES=true`。仅本地 HTTP 调试时才应保持 `false`。

## 开发

```bash
# 格式化检查
gofmt -l .

# 静态检查
go vet ./...

# 单元测试
go test ./...

# 构建
go build ./...
```

本地构建镜像：

```bash
# 控制进程
docker build -t ai-terminal:latest .

# Alpine 沙箱
docker build -f images/alpine.Dockerfile -t ai-terminal-sandbox:alpine .

# Debian 沙箱
docker build -f images/debian.Dockerfile -t ai-terminal-sandbox:debian .
```

项目结构：

```text
cmd/server/         入口
internal/config/    环境变量与默认值
internal/db/        SQLite 迁移与访问层
internal/auth/      密码、会话、密钥
internal/perm/      能力位与工具映射
internal/sandbox/   Docker 沙箱、会话、文件、任务、传输、指标
internal/mcp/       MCP 服务与工具注册
internal/httpapi/   面板 API、鉴权、限流、CSRF、传输
web/                内嵌 HTML/CSS/JS
images/             沙箱镜像 Dockerfile
deploy/             compose 与安装脚本
docs/               开发报告
```

## 常见问题

**Docker socket 权限**

控制进程需要访问 `/var/run/docker.sock`。Compose 和示例命令已挂载；直接运行二进制时确认当前用户有权限。

**沙箱镜像不存在**

先执行 `bash deploy/install.sh`，或拉取 `ghcr.io/ssdxftx/ai-terminal-sandbox:alpine` 并设置 `AT_SANDBOX_IMAGE`。

**数据目录路径不一致**

沙箱 bind 挂载由宿主机 Docker 解析，`AT_DATA_DIR` 与宿主机目录必须使用相同的绝对路径。

**GHCR 拉取被拒绝**

包默认私有。把包设为 public，或先 `docker login ghcr.io`。

**旧版 SSE 在反向代理后地址不对**

设置 `AT_PUBLIC_URL`，并让代理透传 `X-Forwarded-Host` 与 `X-Forwarded-Proto`。

**镜像构建提示 Go 版本不匹配**

`go.mod` 要求 Go 1.26，Dockerfile 使用 `golang:1.26-alpine`。升级本地 Go 或使用容器构建。

## License

MIT
