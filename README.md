# AI Terminal

[![CI](https://github.com/ssdxftx/ai-terminal/actions/workflows/ci.yml/badge.svg)](https://github.com/ssdxftx/ai-terminal/actions/workflows/ci.yml)
[![Docker Images](https://github.com/ssdxftx/ai-terminal/actions/workflows/docker.yml/badge.svg)](https://github.com/ssdxftx/ai-terminal/actions/workflows/docker.yml)

面向 AI 的终端沙箱：通过 MCP（Model Context Protocol）向 AI 提供真实终端能力，所有命令、下载与文件操作都限制在受控环境内，不影响宿主机。附带响应式 Web 管理面板与 SQLite 存储。

- 单 Go 二进制，内嵌 Web 面板，无 Node 常驻进程
- 两种运行时：单镜像内置进程沙箱，或独立 Docker 沙箱容器
- 内存、CPU、PID、文件描述符限额，可选的命名空间与容器隔离
- 同一密钥支持 Streamable HTTP、旧版 HTTP+SSE 与无会话 JSON-RPC 三种 MCP 传输
- 每个密钥独立能力位：执行、后台任务、读写删文件、上传下载、查看与重置沙箱
- 持久会话 `exec`、后台长任务、目录打包下载、静态站点预览、运行代码与容器指标
- 首个注册管理员需要初始化令牌并成为管理员；SQLite 只保存密钥哈希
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
      └─ 沙箱运行时
             ├─ local：同容器内受限进程（默认，单镜像）
             └─ docker：独立沙箱容器（可选）
                    ├─ /workspace（bind mount，共享工作区）
                    └─ /run/ai-terminal（私有运行时目录）
```

`AT_SANDBOX_RUNTIME=local` 时不依赖 Docker socket，控制进程与命令在同一容器内，通过独立目录、进程组、资源限制和容器边界隔离；`AT_SANDBOX_RUNTIME=docker` 时控制进程通过 Docker socket 管理独立沙箱容器。AI 只能调用受控 MCP 工具。

## 镜像

GitHub Actions 会自动构建多架构镜像（`linux/amd64`、`linux/arm64`）并推送到 GitHub Container Registry：

| 镜像 | 标签 | 说明 |
| --- | --- | --- |
| `ghcr.io/ssdxftx/ai-terminal` | `latest`、`vX.Y.Z`、`X.Y`、`sha-<commit>` | 单镜像，含控制进程、Web 面板与 local 沙箱工具链 |
| `ghcr.io/ssdxftx/ai-terminal-sandbox` | `alpine`、`debian`、`alpine-latest`、`debian-latest`、`X.Y.Z-alpine` | 仅 Docker 运行时需要的独立沙箱镜像 |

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

## 单镜像部署（推荐托管平台）

单镜像默认使用 `local` 沙箱运行时，不需要 Docker socket，一个端口和一个持久化目录即可运行。

> 安全提示：发布镜像默认以 root 启动控制进程，local 模式依赖容器边界、`--read-only`、`--cap-drop`、`no-new-privileges` 和独立 `sandbox` 用户。省略下面的加固参数会显著削弱隔离；生产部署请直接复用该命令或 `deploy/docker-compose.yml` 的安全模板。

```bash
docker run -d --name ai-terminal \
  --restart unless-stopped \
  --log-opt max-size=10m --log-opt max-file=3 \
  --read-only --tmpfs /tmp:rw,nosuid,size=256m \
  --security-opt no-new-privileges \
  --cap-drop ALL \
  --cap-add CHOWN --cap-add DAC_OVERRIDE --cap-add FOWNER --cap-add FSETID \
  --cap-add KILL --cap-add SETUID --cap-add SETGID \
  --memory 2g --cpus 2 --pids-limit 512 \
  -p 8080:8080 \
  -v /opt/ai-terminal/data:/data \
  -e AT_PUBLIC_URL=https://mcp.example.com \
  -e AT_BOOTSTRAP_TOKEN='replace-with-a-long-random-token' \
  ghcr.io/ssdxftx/ai-terminal:latest
```

公网部署必须设置 `AT_BOOTSTRAP_TOKEN`。未设置时只有显式开启 `AT_ALLOW_INSECURE_BOOTSTRAP=true` 且请求直连回环、没有转发头时才允许创建首个管理员。

仅本地明文 HTTP 调试时需要额外设置 `-e AT_SECURE_COOKIES=false`；公网部署应使用 HTTPS 或反向代理。

镜像以 root 启动控制进程，local 命令通过 `su-exec` 降权为 `sandbox` 用户（uid 1000）；启动时如果找不到 `su-exec` 或独立 `sandbox` 用户会直接失败，避免命令回退为 root。控制进程保持 root，因此命令不能读取服务环境、`/proc/1/environ` 或 SQLite 数据库；数据库保持 root 所有、`0600`。平台只提供单个容器、单端口和持久卷时，这种模式可以直接部署。如果平台强制非 root 启动，命令会与控制进程共享 UID，应只用于可信用户，或改用 Docker 运行时。

限制：

- `local` 模式与命令共享同一个容器和网络。默认镜像中控制进程为 root，命令为 `sandbox` 用户；平台强制非 root 时命令与控制进程共享 UID。隔离来自容器边界、工作区/运行时目录分离、进程组/UID 清理和容器资源配额，适合单租户或可信用户。直接运行二进制时必须显式设置 `AT_LOCAL_ALLOW_HOST=1`，仅限隔离的单用户主机；共享宿主机应使用 Docker 模式或容器化部署。
- 无法把命令切换到独立网络命名空间；`AT_SANDBOX_NETWORK` 在 local 模式下固定为 `bridge`，网络隔离请使用 Docker 模式。
- 每条 local 命令会尝试创建临时 cgroup 以清理 `setsid`/双 fork 子进程；内存、CPU、PID 上限仍由托管平台的容器配额决定，`AT_SANDBOX_MEMORY`、`AT_SANDBOX_CPUS`、`AT_SANDBOX_PIDS` 在 local 模式下仅用于展示，空闲回收也不适用。
- 拥有 `exec` 权限的密钥可以读取工作区、运行时目录和同容器内 `sandbox` 用户可见的文件，也可以终止其他 `sandbox` 进程。默认镜像通过独立控制 UID 保护数据库和服务环境；平台强制非 root 时这层保护失效。只把服务暴露给可信用户。
- local 模式不应挂载 Docker socket。启动时会检查常见的 Docker、Podman、containerd、CRI-O socket 路径、`DOCKER_HOST`/`CONTAINER_HOST`、`XDG_RUNTIME_DIR` 以及控制进程和 sandbox 用户的 `/run/user/<uid>`；发现任一 socket 都会拒绝启动。控制进程本身不需要该 socket。
- 需要强多租户隔离或逐沙箱资源限制时使用 Docker 模式、rootless Docker 或每用户独立实例。

## 快速开始（Docker 沙箱模式）

前置条件：Docker。使用预构建镜像时不需要本地 Go 环境。

`deploy/docker-compose.yml` 默认只绑定 `127.0.0.1`，并透传注册、登录限流、会话 TTL、数据库路径和 `AT_ALLOW_TMP_DATA` 等变量。若在宿主机反向代理后使用 Compose，请把 `AT_TRUSTED_PROXIES` 设为代理实际所在网段（通常是 Docker 网关，例如 `172.17.0.1/32`），并确保该 CIDR 不覆盖客户端网段。

### 使用预构建镜像

```bash
# 准备数据目录（宿主机与容器使用相同绝对路径）
mkdir -p /opt/ai-terminal/data

# 启动控制进程
# 生成一次性初始化令牌并保存，注册首个管理员时使用
BOOTSTRAP_TOKEN="$(openssl rand -hex 32)"

docker run -d --name ai-terminal \
  --restart unless-stopped \
  -p 127.0.0.1:8080:8080 \
  -v /opt/ai-terminal/data:/opt/ai-terminal/data \
  -v /var/run/docker.sock:/var/run/docker.sock \
  --read-only --tmpfs /tmp:rw,nosuid,size=256m \
  --cap-drop ALL --cap-add CHOWN --cap-add DAC_OVERRIDE --cap-add FOWNER \
  --security-opt no-new-privileges \
  --memory 1g --cpus 1 --pids-limit 512 \
  --log-driver json-file --log-opt max-size=10m --log-opt max-file=3 \
  -e AT_DATA_DIR=/opt/ai-terminal/data \
  -e AT_SANDBOX_RUNTIME=docker \
  -e AT_SANDBOX_WORKSPACE=/opt/ai-terminal/data/workspace \
  -e AT_SANDBOX_IMAGE=ghcr.io/ssdxftx/ai-terminal-sandbox:alpine \
  -e AT_BOOTSTRAP_TOKEN="$BOOTSTRAP_TOKEN" \
  ghcr.io/ssdxftx/ai-terminal:latest
```

打开 `http://localhost:8080`，注册第一个账号时填写上面的 `BOOTSTRAP_TOKEN`，该账号即为管理员。首次管理员创建后可以删除该环境变量并重启。通过非 localhost 的明文 HTTP 访问时，需要额外加 `-e AT_SECURE_COOKIES=false`，仅限受信任的本地网络。

### 从源码构建

前置条件：Go 1.26.12+、Docker。

```bash
# 构建沙箱镜像
bash deploy/install.sh

# 设置初始化令牌并直接启动（数据默认写入 ./data；需要可用的 Docker）
export AT_BOOTSTRAP_TOKEN="$(openssl rand -hex 32)"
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

# 设置首个管理员初始化令牌并启动
export AT_BOOTSTRAP_TOKEN="$(openssl rand -hex 32)"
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
| `AT_ALLOW_REGISTER` | `false` | 是否允许注册（首个管理员需要初始化令牌；默认关闭） |
| `AT_BOOTSTRAP_TOKEN` | 空 | 首个管理员注册时需要的初始化令牌；生产环境必须设置 |
| `AT_ALLOW_INSECURE_BOOTSTRAP` | `false` | 仅本地调试：允许在直连回环且无转发头时无令牌创建首个管理员 |
| `AT_SANDBOX_RUNTIME` | `docker` | `docker` 使用独立沙箱容器；`local` 使用单镜像内置进程沙箱 |
| `AT_SANDBOX_IMAGE` | `ai-terminal-sandbox:alpine` | Docker 模式的沙箱镜像；local 模式忽略 |
| `AT_SANDBOX_NETWORK` | `none` | 初始网络模式，`none` 或 `bridge`；默认断网。local 模式无法切换网络命名空间，实际固定为 `bridge` |
| `AT_SANDBOX_MEMORY` | `512m` | 沙箱内存上限；无单位时按 MiB 解释 |
| `AT_SANDBOX_CPUS` | `1.0` | 沙箱 CPU 核数 |
| `AT_SANDBOX_PIDS` | `256` | 沙箱 PID 上限 |
| `AT_SANDBOX_IDLE` | `30m` | 空闲后自动停止沙箱 |
| `AT_SANDBOX_WORKSPACE` | `<data>/workspace` | 共享工作区，不能是 `/` 或系统目录 |
| `AT_RUNTIME_DIR` | `<data>/runtime` | 私有运行时目录，保存任务、会话、归档和临时文件 |
| `AT_ALLOW_TMP_DATA` | `false` | 允许数据目录位于 `/tmp` 或 `/var/tmp` 下；默认拒绝，仅用于测试 |
| `AT_EXEC_TIMEOUT` | `120s` | 单条命令默认超时 |
| `AT_OUTPUT_LIMIT` | `100000` | 返回给 AI 的输出字节上限 |
| `AT_MAX_OUTPUT_BYTES` | `4194304` | 单次执行收集的输出上限 |
| `AT_WORKSPACE_QUOTA` | `2147483648` | 工作区 API 写入配额；命令写入在结束后检查，强限制需文件系统/卷配额 |
| `AT_TRUSTED_PROXIES` | Docker 模式 `127.0.0.0/8,::1/128`；local 模式空 | 信任的反向代理地址或 CIDR，逗号分隔；仅这些代理的 `X-Forwarded-For` 生效。可信 CIDR 不应覆盖真实客户端网段，否则无法区分客户端与代理地址 |
| `AT_LOGIN_MAX_ATTEMPTS` | `5` | 登录失败次数上限 |
| `AT_LOGIN_WINDOW` | `15m` | 失败计数窗口 |
| `AT_LOGIN_BLOCK` | `15m` | 触发上限后的锁定时间 |
| `AT_PUBLIC_URL` | 空 | 外部访问地址，例如 `https://mcp.example.com`，用于生成绝对签名链接和旧版 SSE endpoint |
| `AT_PREPARE_TIMEOUT` | `300` | 启动时递归 chown/chmod 工作区与运行时目录的单次 `find` 超时秒数 |

放在反向代理后面时，建议透传：

- `X-Forwarded-Host`
- `X-Forwarded-Proto`
- `X-Forwarded-For`（仅在 `AT_TRUSTED_PROXIES` 信任该代理时生效）

服务不读取 `X-Real-IP`，来源 IP 由 `X-Forwarded-For` 或直连地址确定。

设置 `AT_PUBLIC_URL` 后，签名链接和 SSE endpoint 会使用外部域名与 HTTPS；未设置时 MCP 工具返回相对链接，避免伪造 Host 头把签名链接指向攻击者域名。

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
| `fs_write` / `fs_edit` | 写入文件 | 覆盖写入 / 精确替换 |
| `fs_delete` / `fs_move` | 删除与移动 | 删除文件或目录 / 移动或重命名 |
| `upload_url` | 上传文件 | 签名 URL，PUT 原始字节 |
| `download_url` | 下载文件 | 签名 URL；目录自动打包为 tar.gz |
| `preview_url` | 下载与预览 | 签名 inline URL，支持单文件 HTML、图片、PDF、文本；HTML 运行在不透明沙箱源 |
| `preview_site` | 下载与预览 | 把目录作为静态站点挂到 `/preview-site/<token>/`，支持相对路径的 CSS/JS/图片 |
| `container_status` | 查看沙箱 | 容器状态与配置 |
| `container_metrics` | 查看沙箱 | CPU、内存、网络、PID 实时用量 |
| `container_reset` | 重置沙箱 | 重建容器，可选清空工作区 |

后台任务命令会以明文保存在 SQLite 并返回给面板/MCP，便于审计和恢复；不要在命令中直接写入长期密钥、密码或私有 URL，改用运行时注入的短期凭据。

`tools/list` 只返回当前密钥已授权的能力，未授权工具在 `tools/call` 时也会被拒绝。

### 静态预览

`preview_url` 预览单个文件；`preview_site` 把目录作为静态站点挂在当前域名的 `/preview-site/<token>/` 下，自动补 `index.html`，支持相对路径的 CSS、JS、图片，适合 Vite、React、Vue 等静态构建产物。HTML 响应运行在不透明源，不会接触面板会话；其中没有 `allow-same-origin`。单文件预览使用 `default-src 'none'`、`connect-src 'none'`、`form-action 'none'` 禁止任意外联；站点预览限制为 `'self'` 并显式加入当前外部访问 origin（优先 `AT_PUBLIC_URL`，其次可信代理的 `X-Forwarded-Host`/`X-Forwarded-Proto`，最后回退请求 Host），同时允许 `data:`/`blob:` 图片与内联样式/脚本以支持静态构建产物。SVG 一律以附件下载，避免同源脚本执行。

本项目不做端口反向代理或动态服务穿透。需要动态 Web/API 预览时，请把服务放在本项目之外运行。

### 临时访问策略

管理员可在面板“设置 → 临时访问”中控制 AI 生成的临时链接：

- 开关：关闭后 `upload_url`、`download_url`、`preview_url`、`preview_site` 全部拒绝生成新链接，已签发的链接也会立即失效
- 最长时长：1 分钟到 24 小时；AI 请求的时长超过上限时自动收敛到上限，到期后链接自动失效
- 适用范围：静态文件、静态站点与目录归档；不包含动态端口代理

## 沙箱生命周期

`local` 模式下没有容器生命周期：首次调用时准备工作区和运行时目录，命令直接在本容器内执行。重置会终止已知进程；在官方镜像中（`AT_LOCAL_CONTAINER=1` 且 PID 1 为 tini）还会清理所有 `sandbox` UID 进程。直接宿主运行时 UID 清理会关闭，避免误杀同 UID 的宿主进程；平台以非 root 启动时无法枚举其他 UID 进程，重置只能清理已知 PID。local 运行时应始终放在容器边界内；直接宿主运行需要显式设置 `AT_LOCAL_ALLOW_HOST=1`。

`docker` 模式下：

1. 首次调用工具时创建并启动沙箱容器。
2. 每次调用更新最后使用时间。
3. 空闲超过 `AT_SANDBOX_IDLE` 自动停止，下次调用自动启动。
4. 面板“重置”或 `container_reset` 执行 `stop + remove + create + start`，可选清空工作区。
5. 命令在 `/workspace` 执行；任务脚本、日志、会话与归档保存在工作区之外的私有运行时目录；Docker 模式仅将 `jobs` 与 `sessions` 子目录以独立可写 bind mount 暴露为 `/run/ai-terminal/jobs` 与 `/run/ai-terminal/sessions`。

默认资源上限：512 MiB 内存、1 CPU、256 PIDs。参考占用（空闲、单实例）：

| 项目 | 占用 |
| --- | --- |
| 单镜像（local 工具链） | 约 206 MB |
| 应用控制进程常驻内存 | 约 6 MiB |
| Docker 沙箱镜像（Alpine） | 约 190 MB |
| Docker 沙箱常驻内存 | 约 1-2 MiB |

实际占用取决于工作区文件、运行中的命令和安装的软件。

## 安全模型

- Docker 模式下隔离边界是独立容器：`no-new-privileges`、capability 白名单（不授予 `SETFCAP`/`FSETID`）、内存/CPU/PID/nofile 限额、容器日志轮转、无宿主敏感目录挂载
- local 模式下隔离边界是应用容器本身：默认镜像的控制进程保持 root，命令以 `sandbox` 用户运行，数据库保持 root `0600`，工作区与运行时目录分离；平台强制非 root 时命令与控制进程共享 UID。隔离强度低于独立容器，适合单租户或可信用户
- 持久化区域是工作区与私有运行时目录；容器根文件系统随删除重建而还原
- Docker 模式下控制进程持有 Docker socket，AI 只能通过受控工具间接操作；local 模式不应挂载该 socket
- 控制进程使用 `os.Root` 约束所有工作区和运行时文件操作；绝对符号链接、越界相对链接和 `..` 逃逸都会被拒绝，运行时目录不位于工作区内
- 面板密码使用 bcrypt；会话与 MCP 密钥只存哈希；生产环境必须配置 `AT_BOOTSTRAP_TOKEN`，首个管理员注册必须携带该令牌；仅在显式开启 `AT_ALLOW_INSECURE_BOOTSTRAP=true` 且直连回环、无转发头时允许无令牌初始化
- 登录失败按 IP 与 IP + 用户名双重限流并临时锁定；注册接口也有限流；面板写操作使用 CSRF 双重提交校验
- Docker 模式默认只信任回环代理的 `X-Forwarded-For`；local 模式默认不信任转发头，因为沙箱命令与控制进程共享回环。服务不读取 `X-Real-IP`。通过反向代理部署时用 `AT_TRUSTED_PROXIES` 配置代理地址或 CIDR，不要信任整个私网
- 支持自助修改密码、管理员重置密码、登出所有设备；修改或重置密码会同时撤销该用户全部登录会话、MCP 密钥和 runtime shell 会话，登出所有设备也会关闭 runtime shell 会话，需要重新登录并重新创建密钥。已启动的后台任务不会因修改密码或登出而终止。删除用户会同时终止并删除其后台任务和 runtime 会话。已签发的 HMAC 临时链接无法按用户撤销，只会按过期时间或关闭全局临时访问失效
- 请求日志记录方法、路径、状态、耗时与来源 IP，不记录查询串；预览站点 token 在日志中脱敏
- 文件工具拒绝 `..` 与符号链接逃逸；单次读取和编辑默认上限 8 MiB，上传上限 200 MiB 且流式写盘
- 后台任务记录所属用户和密钥，普通用户只能查看、终止自己的任务；持久会话也按用户校验所有权
- 后台任务日志由输出管道限制为前 8 MiB，超出的输出继续被读取丢弃以避免 SIGPIPE；会话输出在读取窗口和下次执行时截断；归档限制单包 512 MiB、20000 个文件和保留总量；宿主机磁盘配额仍建议由运维层配置
- `container_reset` 仅管理员可调用；普通用户创建密钥时不能授予该权限；空权限表示无权限
- SVG 预览强制下载并附加 CSP；HTML 预览运行在 sandbox 不透明源
- 签名 URL 带过期时间与 HMAC 校验；优先使用 `AT_PUBLIC_URL` 生成外部链接
- 关键操作写入审计日志，审计记录保留 30 天

Docker 模式容器内默认以 root 运行，但根文件系统是只读的，`/tmp` 为受限 tmpfs，因此不能通过 `apk` / `apt` 安装系统包；请在 workspace 内使用项目自带的运行时或虚拟环境，Python 依赖建议使用 `python3 -m venv .venv`，`pip --user` 在 Alpine 上会被 PEP 668 拒绝，必要时使用 `--break-system-packages`。`npm` 可在工作区安装项目依赖。控制进程以 root 持有 Docker socket，务必只把服务暴露给可信用户，并优先通过 HTTPS 反向代理部署。local 模式的命令以非 root 的 `sandbox` 用户运行，同样不能安装系统包。

工作区和运行时目录是可写宿主 bind mount。沙箱已移除 `SETFCAP`，容器无法在宿主目录写入文件能力；但在 rootful Docker 下，容器 root 仍可在宿主目录创建 setuid root 文件并修改文件属主/权限。多用户宿主机必须使用 rootless Docker 或 Docker userns-remap，或把数据目录放在 `nosuid,nodev` 挂载点上。默认 rootful Docker + 可写 bind mount 仅适合单用户主机。local 模式的 sandbox 用户也能在宿主工作区创建文件；宿主不应直接执行工作区中的二进制。启动时如果检测到工作区或运行时目录所在文件系统未启用 `nosuid`，或 Docker 未启用 rootless/userns，进程会输出警告。

当前采用单沙箱共享模型：所有用户和密钥共享同一个 `/workspace`，彼此可以看到和修改工作区文件；任务所有权只限制任务列表、任务状态和终止操作。Docker 模式下只有 `jobs` 和 `sessions` 两个运行时子目录以可写 bind mount 暴露为 `/run/ai-terminal/jobs` 与 `/run/ai-terminal/sessions`，运行时根目录、`transfers` 与 `tmp` 不进入沙箱；local 模式使用 `AT_RUNTIME_DIR` 的宿主路径，且 `jobs`/`sessions` 顶层目录由控制进程持有。拥有 `exec` 权限的用户可以读取任务日志、会话输出和归档，也可以修改自己可见的会话控制文件。需要用户间强制隔离时，应为每个用户部署独立实例，或使用独立容器与运行时目录。

HTTPS 部署时设置 `AT_PUBLIC_URL=https://...`（会自动启用 Secure cookie），或显式设置 `AT_SECURE_COOKIES=true`。仅本地 HTTP 调试时才应保持 `false`。

单镜像 local 模式以 root 启动入口脚本，需要 `CAP_CHOWN`、`CAP_DAC_OVERRIDE`、`CAP_FOWNER`、`CAP_FSETID`、`CAP_KILL`、`CAP_SETUID`、`CAP_SETGID` 来授权数据卷、写入沙箱文件、清理沙箱进程并降权命令。`deploy/docker-compose.yml` 固定运行 Docker 沙箱，丢弃全部 capability 后仅保留宿主机数据卷写入所需的 `CAP_DAC_OVERRIDE` 与 `CAP_FOWNER`，不支持切换到 local 运行时；如需 local 模式，请使用单镜像 `docker run` 命令并显式保留上述 capability，或改用非 root 用户启动并确保数据卷可写。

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
# 单镜像（含 local 工具链）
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
internal/sandbox/   local/Docker 沙箱、会话、文件、任务、传输、指标
internal/mcp/       MCP 服务与工具注册
internal/httpapi/   面板 API、鉴权、限流、CSRF、传输
web/                内嵌 HTML/CSS/JS
images/             沙箱镜像 Dockerfile
deploy/             compose 与安装脚本
docs/               开发报告
```

## 常见问题

**Docker socket 权限**

Docker 模式下控制进程需要访问 `/var/run/docker.sock`；Compose 和示例命令已挂载。local 模式不需要且不应挂载该 socket。

**沙箱镜像不存在**

先执行 `bash deploy/install.sh`，或拉取 `ghcr.io/ssdxftx/ai-terminal-sandbox:alpine` 并设置 `AT_SANDBOX_IMAGE`。

**数据目录路径不一致**

沙箱 bind 挂载由宿主机 Docker 解析，`AT_DATA_DIR` 与宿主机目录必须使用相同的绝对路径。

**GHCR 拉取被拒绝**

包默认私有。把包设为 public，或先 `docker login ghcr.io`。

**旧版 SSE 在反向代理后地址不对**

设置 `AT_PUBLIC_URL`，并让代理透传 `X-Forwarded-Host` 与 `X-Forwarded-Proto`。

**镜像构建提示 Go 版本不匹配**

`go.mod` 声明 `go 1.26.0` 和 `toolchain go1.26.12`，Dockerfile 使用 `golang:1.26.12-alpine`。升级本地 Go 或使用容器构建。

## License

MIT
