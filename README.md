# AI Terminal

面向 AI 的终端沙箱：通过 MCP（Model Context Protocol）向 AI 提供真实终端能力，所有命令、下载与文件操作都限制在 Docker 容器内，不影响宿主机。附带响应式 Web 管理面板与 SQLite 存储。

## 特性

- 单 Go 二进制，内嵌 Web 面板，无 Node 常驻进程
- Docker 沙箱隔离：内存 / CPU / PID 限额、`no-new-privileges`、无宿主敏感挂载
- MCP Streamable HTTP `POST /mcp`、旧版 HTTP+SSE `/sse`、无会话 JSON-RPC `/mcp/rpc`，统一 Bearer 密钥鉴权
- 每个密钥独立的能力位：执行、后台任务、读写删文件、上传下载、查看/重置沙箱
- 首个注册用户自动成为管理员；SQLite 只保存密钥哈希
- 签名 URL 传输大文件，避免塞进 MCP 上下文
- 后台长任务、日志尾查看与终止
- 响应式面板，适配手机与桌面，深色/浅色主题
- 登录限流、CSRF 防护、账号密码管理与审计

## 快速开始（本机直接运行）

前置条件：Go 1.25+、Docker。

```bash
# 构建沙箱镜像
bash deploy/install.sh

# 启动服务（数据默认写入 ./data）
go run ./cmd/server
```

打开 `http://localhost:8080`，注册的第一个账号即为管理员。

## 使用 Docker Compose 部署

注意：控制进程需要访问 Docker，并且沙箱的 bind 挂载由宿主机 Docker 解析，因此数据目录必须使用**宿主机与容器相同的绝对路径**（默认 `/opt/ai-terminal/data`）。

```bash
sudo mkdir -p /opt/ai-terminal/data
bash deploy/install.sh up
```

如需修改数据目录或端口：

```bash
AT_DATA_HOST=/srv/ai-terminal/data AT_PORT=9090 bash deploy/install.sh up
```

## 配置

所有配置通过环境变量提供：

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `AT_LISTEN_ADDR` | `:8080` | HTTP 监听地址 |
| `AT_DATA_DIR` | `./data` | 数据目录 |
| `AT_DB_PATH` | `<data>/ai-terminal.db` | SQLite 路径 |
| `AT_SECURE_COOKIES` | `false` | HTTPS 下设为 `true` |
| `AT_SESSION_TTL` | `168h` | 面板会话有效期 |
| `AT_ALLOW_REGISTER` | `true` | 是否允许注册（首个用户始终可注册） |
| `AT_SANDBOX_IMAGE` | `ai-terminal-sandbox:alpine` | 沙箱镜像 |
| `AT_SANDBOX_NETWORK` | `bridge` | 初始网络模式，可 `bridge` / `none` |
| `AT_SANDBOX_MEMORY` | `512m` | 内存上限 |
| `AT_SANDBOX_CPUS` | `1.0` | CPU 核数 |
| `AT_SANDBOX_PIDS` | `256` | PID 上限 |
| `AT_SANDBOX_IDLE` | `30m` | 空闲后自动停止容器 |
| `AT_SANDBOX_WORKSPACE` | `<data>/workspace` | 工作区（唯一持久化目录） |
| `AT_EXEC_TIMEOUT` | `120s` | 单条命令默认超时 |
| `AT_OUTPUT_LIMIT` | `100000` | 返回给 AI 的输出字节上限 |
| `AT_LOGIN_MAX_ATTEMPTS` | `5` | 登录失败次数上限 |
| `AT_LOGIN_WINDOW` | `15m` | 失败计数窗口 |
| `AT_LOGIN_BLOCK` | `15m` | 触发上限后的锁定时间 |
| `AT_PUBLIC_URL` | 空 | 外部访问地址（如 `https://mcp.example.com`），设置后旧版 SSE 返回绝对 endpoint |

## 连接 MCP 客户端

在面板中创建 MCP 密钥，选择允许的能力，然后把密钥填入 MCP 客户端。明文仅在创建或重新生成时显示一次；旧密钥遗忘时可在面板点击“重新生成”，旧密钥会立即失效。

三种接入方式共用同一个密钥：

| 方式 | 端点 | 适用客户端 |
| --- | --- | --- |
| Streamable HTTP | `POST /mcp` | 2025-03-26 及之后的新客户端 |
| 旧版 HTTP+SSE | `GET /sse` + `POST /message` | 2024-11-05 客户端、只支持 SSE 的旧工具 |
| 无会话 JSON-RPC | `POST /mcp/rpc` | 直接 POST JSON-RPC、不做 initialize/session 的脚本或网关 |

所有请求都使用：

```
Authorization: Bearer atm_xxxxxxxx
```

新客户端示例：

```json
{
  "mcpServers": {
    "ai-terminal": {
      "type": "streamable-http",
      "url": "http://localhost:8080/mcp",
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
      "url": "http://localhost:8080/sse",
      "headers": {
        "Authorization": "Bearer atm_xxxxxxxx"
      }
    }
  }
}
```

旧版客户端先连接 `/sse`，服务端返回 `endpoint` 事件，再把 JSON-RPC 消息 POST 到该地址。消息端点同时接受 `sessionId`、`session_id`、`session`、`sid` 四种参数名，并兼容 `/message`、`/messages` 及带尾斜杠的路径。反向代理部署时设置 `AT_PUBLIC_URL`，SSE 会返回绝对地址。

无会话脚本示例：

```bash
curl -s http://localhost:8080/mcp/rpc \
  -H "Authorization: Bearer atm_xxxxxxxx" \
  -H "Content-Type: application/json" \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}'
```

`POST /mcp` 也内置兼容回退：请求不带 `Mcp-Session-Id` 且不是 `initialize` 时，会按无会话 JSON-RPC 处理。JSON-RPC 批量数组同样支持。协议版本由底层 SDK 协商，覆盖 2024-11-05 到最新版本。

### 工具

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
| `preview_url` | 下载与预览 | 签名 inline URL，支持单文件 HTML/图片/PDF/文本；HTML 运行在不透明沙箱源 |
| `preview_site` | 下载与预览 | 把目录作为静态站点挂到 `/preview-site/<token>/`，支持相对路径的 CSS/JS/图片 |
| `container_status` | 查看沙箱 | 容器状态与配置 |
| `container_metrics` | 查看沙箱 | CPU / 内存 / 网络 / PID 实时用量 |
| `container_reset` | 重置沙箱 | 重建容器，可选清空工作区 |

`tools/list` 只返回当前密钥已授权的能力，未授权工具在 `tools/call` 时也会被拒绝。

> 预览说明：`preview_url` 预览单文件，`preview_site` 把目录作为静态站点挂在当前域名的 `/preview-site/<token>/` 下，支持 `index.html` 与相对路径资源，适合 Vite/React/Vue 等静态构建产物。沙箱内动态 Web/API 服务不通过本项目做端口反向代理或端口转发；需要公开动态预览时，请使用平台内置预览能力或 `deploy-website` 技能。

### 临时访问策略

管理员可在面板“设置 → 临时访问”中控制 AI 生成的临时链接：

- 开关：关闭后 `upload_url`、`download_url`、`preview_url`、`preview_site` 全部拒绝生成链接
- 最长时长：1 分钟到 24 小时；AI 请求的时长超过上限时自动收敛到上限，到期后链接自动失效
- 适用范围：静态文件、静态站点与目录归档；不包含动态端口代理

## 安全模型

- 隔离边界是 Docker 容器：无特权、`no-new-privileges`、资源限额、无宿主敏感目录挂载
- 唯一持久化区域是工作区目录，容器根文件系统随删除重建而还原
- 控制进程持有 Docker socket，AI 只能通过受控工具间接操作
- 面板密码使用 bcrypt；会话与 MCP 密钥只存哈希
- 登录失败按 IP + 用户名限流并临时锁定；面板写操作使用 CSRF 双重提交校验
- 支持自助修改密码、管理员重置密码、登出所有设备
- 请求日志记录方法、路径、状态、耗时与来源 IP（不记录查询串）
- 文件工具拒绝 `..` 与符号链接逃逸
- 签名 URL 带过期时间与 HMAC 校验
- 关键操作写入审计日志

容器内默认以 root 运行，以便 AI 执行 `apk`/`apt` 安装软件；隔离依赖容器边界而非容器内用户。

## 开发

```bash
go build ./...
go vet ./...
go test ./...
gofmt -l .
```

目录结构见 `docs/DEVELOPMENT_REPORT.md`。
