# AI Terminal 代码审查报告

- 审查日期：2026-12-07
- 审查对象：`github.com/ssdxftx/ai-terminal`
- 审查提交：`10c5465`（`main`）
- 审查范围：全部 Go 后端代码、Web 面板 JavaScript、Dockerfile、Compose、安装脚本、沙箱镜像定义、GitHub Actions。
- 代码规模：Go 约 7000 行，前端约 2400 行。
- 验证命令：
  - `go test -race -count=1 ./...`
  - `go vet ./...`
  - `go build ./...`
- 验证结果：三条命令全部通过。现有测试未覆盖本报告中的宿主机逃逸、SVG 同源脚本、权限绕过、超大输入和符号链接场景。

## 1. 执行摘要

项目功能完整，构建和现有测试稳定，面板前端对动态文本基本都做了 HTML 转义，MCP 工具权限在 `tools/list` 和 `tools/call` 两个阶段都有过滤。

当前最需要处理的是控制进程与沙箱共享工作区带来的宿主机文件系统越界问题。沙箱内可以创建符号链接，而控制进程在宿主机上直接使用 `MkdirAll`、`WriteFile`、`Open`、`Chmod`、`RemoveAll` 操作固定运行时目录。攻击者可以把 `.jobs`、`.sessions`、`.transfers`、`.tmp` 指向宿主机目录，或在目录内放置符号链接，从而在宿主机创建、覆盖、删除文件，修改目录权限，读取 `/etc/shadow`，并通过 `/etc/profile.d` 获得宿主机代码执行。

第二类是预览能力的安全边界问题：SVG 被以内联方式返回且没有 CSP，预览页面与面板同源，SVG 内脚本可以读取 `at_csrf` cookie 并调用面板 API，造成管理员会话接管。

第三类是权限模型问题：普通用户创建密钥时，空权限数组会被解释为全部权限；普通用户因此可以调用 `container_reset` 清空共享工作区，绕过面板上的管理员限制。

建议在对外暴露服务前优先修复 C-01 至 C-05，再处理高优先级问题。

## 2. 风险分级

| 等级 | 含义 |
| --- | --- |
| 严重 | 可导致宿主机文件系统越界、代码执行、会话接管或共享数据被清空 |
| 高 | 可导致跨用户数据泄露、任务被误杀、资源耗尽或安全边界明显弱化 |
| 中 | 可导致功能异常、部分状态不一致、日志泄露或特定条件下的安全问题 |
| 低 | 影响有限，属于健壮性、可维护性或纵深防御改进 |

## 3. 严重问题

### C-01 宿主机文件系统越界读写、删除与权限修改

- 等级：严重
- 位置：
  - `internal/sandbox/manager.go:124-128`
  - `internal/sandbox/jobs.go:46-52`
  - `internal/sandbox/jobs.go:90`
  - `internal/sandbox/archive.go:51-55`
  - `internal/sandbox/archive.go:102`
  - `internal/sandbox/archive.go:174-189`
  - `internal/sandbox/session.go:71-74`
  - `internal/sandbox/session.go:153`
  - `internal/sandbox/session.go:271-286`
  - `internal/sandbox/code.go:39-47`
  - `internal/sandbox/files.go:49-57`
  - `internal/sandbox/files.go:144-153`

#### 问题

工作区通过 Docker bind mount 与宿主机共享。沙箱内可以创建任意符号链接，链接目标字符串在宿主机上会按宿主机根目录解析。控制进程处理 `.jobs`、`.sessions`、`.transfers`、`.tmp` 时，直接使用宿主机路径，没有执行 `Lstat`、`O_NOFOLLOW` 或 `openat2` 校验。

`Manager.Ensure` 每次都会执行：

```go
jobsDir := filepath.Join(m.cfg.SandboxWorkspace, ".jobs")
os.MkdirAll(jobsDir, 0o777)
os.Chmod(jobsDir, 0o777)
```

如果沙箱内执行 `ln -s /etc /workspace/.jobs`，`os.MkdirAll` 会认为 `/etc` 已存在且是目录，随后 `os.Chmod` 会跟随符号链接，把宿主机 `/etc` 改成 `0777`。

`StartBackground` 会在宿主机写入任务脚本：

```go
script := "#!/bin/sh\n" + command + "\nprintf '%s' \"$?\" > /workspace/.jobs/" + id + ".exit\n"
os.WriteFile(filepath.Join(dir, id+".sh"), []byte(script), 0o777)
```

如果 `.jobs` 指向宿主机 `/etc/profile.d`，控制进程会在宿主机写入 `<id>.sh`，内容就是用户提供的命令，权限为 `0777`。常见 Linux 发行版的登录 shell 会执行 `/etc/profile.d/*.sh`，从而在宿主机执行任意命令。

`readTail` 直接打开 `.jobs/<id>.log`。如果用户把该文件替换成指向 `/etc/shadow` 的符号链接，`job_status` 会把宿主机 `/etc/shadow` 的内容作为任务输出返回。

`ExecSession` 和 `ensureSessionShell` 会在 `.sessions/<id>/` 下写入 `start.sh`。如果用户把 `start.sh` 做成指向宿主机 `/etc/passwd` 的符号链接，控制进程会直接覆盖宿主机 `/etc/passwd`。

`CloseSession` 执行：

```go
os.RemoveAll(m.sessionDir(sessionID))
```

`session_id` 只限制为 `[A-Za-z0-9_-]{1,64}`，`passwd`、`shadow`、`hosts`、`sudoers`、`crontab` 都合法。如果 `.sessions` 指向宿主机 `/etc`，调用 `session_close("passwd")` 会删除宿主机 `/etc/passwd`。

`archiveDir` 使用 `.transfers` 作为宿主机归档目录，`cleanupArchives` 会删除该目录中 24 小时前的 `*.tar.gz`。`.transfers` 指向宿主机目录时，归档写入和清理都会作用在宿主机。

`RunCode` 使用 `.tmp` 作为宿主机目录写入 `run-*.py`。`.tmp` 被替换为符号链接时，文件会写到宿主机。

`Resolve` 对最终路径为悬空符号链接的情况处理不完整：

```go
if resolved, err := filepath.EvalSymlinks(abs); err == nil {
    if !within(root, resolved) {
        return "", ErrPathEscape
    }
} else if resolvedParent, perr := filepath.EvalSymlinks(filepath.Dir(abs)); perr == nil {
    if !within(root, resolvedParent) {
        return "", ErrPathEscape
    }
}
return abs, nil
```

当 `abs` 是指向宿主机不存在文件的悬空符号链接，且父目录在工作区内时，两个 `EvalSymlinks` 都可能失败或父目录校验通过，函数直接返回该路径。`WriteFile` 随后用 `os.WriteFile` 跟随悬空链接，在宿主机创建任意新文件。

`ReadFile`、`EditFile`、`Search`、`preview_url`、`preview_site` 还存在检查后替换链接的 TOCTOU 窗口。

#### 影响

低权限 MCP key 或 AI 可以在宿主机创建、覆盖、删除文件，修改目录权限，读取宿主机敏感文件，并通过 `/etc/profile.d` 获得宿主机代码执行。问题不在 Docker 本身，而在控制进程信任了工作区中的符号链接。

#### 修复建议

- 将 `.jobs`、`.sessions`、`.transfers`、`.tmp` 移出工作区 bind mount，放到宿主机专用运行时目录。
- 所有宿主机文件操作使用 `openat2` 的 `RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS`，或使用 `securejoin` 配合 `O_NOFOLLOW`。
- 对运行时目录和文件先执行 `Lstat`，遇到符号链接直接拒绝。
- 不要对用户可控路径执行 `RemoveAll`。
- 归档改为流式输出到宿主机临时目录并立即删除，归档时排除 `.transfers` 自身。
- 增加恶意符号链接回归测试，覆盖 `.jobs`、`.sessions`、`.transfers`、`.tmp` 和悬空最终链接。

### C-02 预览 SVG 造成同源存储型 XSS

- 等级：严重
- 位置：
  - `internal/httpapi/handlers_transfer.go:73-101`
  - `internal/httpapi/handlers_transfer.go:141-143`
  - `internal/httpapi/handlers_transfer.go:220-222`

#### 问题

`previewContentType` 把 `.svg` 识别为 `image/svg+xml`，预览接口对 SVG 返回 `Content-Disposition: inline`。CSP 只对 `text/html` 设置：

```go
if ctype == "text/html; charset=utf-8" {
    w.Header().Set("Content-Security-Policy", "sandbox allow-scripts allow-forms allow-modals allow-popups")
}
```

SVG 没有 CSP，浏览器会把它当作同源文档渲染，其中的 `<script>` 会执行。

#### 攻击路径

1. 攻击者写入一个带脚本的 SVG，调用 `preview_url` 获得签名链接。
2. 管理员打开该链接，SVG 在面板同源下执行。
3. 脚本读取非 HttpOnly 的 `at_csrf` cookie，并使用浏览器自动携带的会话 cookie 调用 `/api/*`。
4. 管理员权限下可以创建管理员、重置密码、删除密钥等。

`preview_site` 也受影响，因为同一套内容类型和 CSP 逻辑在 `handlers_transfer.go:210-222`。

#### 修复建议

- 对 `image/svg+xml` 强制 `Content-Disposition: attachment`。
- 或对所有 active content 增加 `Content-Security-Policy: sandbox; default-src 'none'`。
- 长期方案是把预览内容放在独立域名，避免与面板共享源。
- 补充 SVG 的 CSP/Content-Disposition 测试。

### C-03 普通用户可创建全权限密钥并绕过管理员沙箱重置限制

- 等级：严重
- 位置：
  - `internal/httpapi/handlers_keys.go:70-73`
  - `web/app.js:557-565`
  - `web/app.js:628`
  - `internal/perm/perm.go:15-17`
  - `internal/perm/perm.go:38`
  - `internal/mcp/tools.go:527-536`
  - `internal/httpapi/handlers_dashboard.go:31-49`

#### 问题

`handleCreateKey` 在权限数组为空时授予全部权限：

```go
mask := perm.MaskFromKeys(body.Permissions)
if len(body.Permissions) == 0 {
    mask = perm.All
}
```

`perm.All` 包含 `ContainerReset`。面板创建密钥界面使用 `permChecks([])` 初始化，默认一个权限都不勾选，用户直接点击创建就会得到全部权限。

面板的沙箱重置接口是管理员限定：

```go
s.mux.HandleFunc("POST /api/sandbox/reset", s.withAdmin(s.handleReset))
```

但 MCP 的 `container_reset` 只检查 key 权限位，没有检查 key 所属用户是否为管理员。普通注册用户创建一个全权限 key 后，可以调用：

```json
{"name":"container_reset","arguments":{"wipe_workspace":true}}
```

清空共享工作区。即使不调用 `container_reset`，`exec` 也可以执行 `rm -rf /workspace/*`。

#### 修复建议

- `container_reset` 仅允许管理员。
- 非管理员创建密钥时限制可授予的权限集合。
- 空权限数组表示“无权限”；界面默认勾选安全集合，或显式提供“全部权限”选项。
- 重新评估共享沙箱下的权限模型，明确普通用户与管理员的能力边界。

### C-04 任务与工作区没有所有权，存在跨用户泄露和干扰

- 等级：高
- 位置：
  - `internal/db/jobs.go:8-17`
  - `internal/httpapi/handlers_dashboard.go:78-85`
  - `internal/sandbox/jobs.go:72-95`
  - `internal/sandbox/jobs.go:98-119`
  - `internal/perm/perm.go:31`

#### 问题

`jobs` 表只有 `id`、`sandbox`、`command`、`status`、`exit_code`、`created_at`、`finished_at`，没有 `user_id` 或 `key_id`。

`/api/jobs` 对任意登录用户返回全部任务：

```go
func (s *Server) handleJobs(w http.ResponseWriter, r *http.Request) {
    jobs, err := s.mgr.ListJobs(r.Context(), 50)
    ...
}
```

MCP 的 `job_status`、`job_kill` 只按 job id 查找，不检查 key 所属用户。任何拥有 `exec_background` 权限的 key 都可以读取或终止任意任务。

工作区本身也是共享的，`fs_read`、`fs_write`、`fs_delete` 没有用户隔离。

#### 影响

任意用户可读取他人的命令、输出和日志中可能出现的令牌、密钥等敏感信息；可终止他人任务；工作区内容完全共享。

#### 修复建议

- `jobs` 表增加 `user_id` 和 `key_id`。
- `/api/jobs`、`job_status`、`job_kill` 按 key 所属用户过滤，管理员可查看全部。
- 明确产品是单租户共享还是多租户；多租户需要每用户独立沙箱和工作区。

### C-05 内存与磁盘资源耗尽

- 等级：高
- 位置：
  - `internal/httpapi/handlers_transfer.go:12`
  - `internal/httpapi/handlers_transfer.go:60-66`
  - `internal/sandbox/files.go:111-140`
  - `internal/sandbox/files.go:156-186`
  - `internal/mcp/tools.go:280`
  - `internal/sandbox/archive.go:72-97`
  - `internal/sandbox/archive.go:51-55`
  - `internal/sandbox/archive.go:111`
  - `internal/sandbox/session.go:206-236`
  - `internal/sandbox/jobs.go:161-186`

#### 问题

上传接口最多读取 200 MiB 到内存，再转换成 `string`：

```go
const maxUploadBytes = 200 << 20
r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)
data, err := io.ReadAll(r.Body)
...
if err := s.mgr.WriteFile(path, string(data)); err != nil {
```

单次请求可能占用约 400 MiB；并发上传会直接耗尽内存。

`ReadFile` 按调用方传入的 `max_bytes` 分配缓冲区，没有上限。MCP 工具直接把请求参数传进去：

```go
maxBytes := int64(req.GetFloat("max_bytes", 256*1024))
content, truncated, size, err := s.mgr.ReadFile(path, maxBytes)
```

传入超大值会触发大块分配并可能导致 OOM。

`EditFile` 使用 `os.ReadFile` 读取整个文件，工作区内有超大文件时会 OOM。

`archiveDir` 最多处理 512 MiB 和 20000 个文件，但同步执行且没有上下文取消，会长时间占用请求 goroutine。

下载工作区根目录时，`.transfers` 位于被归档目录内部。`archiveDir` 先创建归档文件，再第二次 `WalkDir`，会把正在写入的归档文件自身也打包进去，导致归档失败或异常膨胀。

会话输出文件、后台任务日志和审计表都没有容量或保留上限。

#### 修复建议

- 上传改为流式写入临时文件，限制并发上传数。
- `ReadFile` 和 `EditFile` 增加硬上限，例如 8 MiB。
- 归档排除 `.transfers`，使用上下文并流式输出。
- 会话输出和任务日志轮转，审计表设置保留期限。
- 为工作区增加容量配额。

## 4. 高优先级问题

### H-01 空闲回收会杀掉长时间运行的后台任务

- 等级：高
- 位置：
  - `internal/sandbox/manager.go:391-414`
  - `internal/sandbox/jobs.go:72-95`

`reapIdle` 只根据 `lastUsed` 判断是否停止容器：

```go
if last.IsZero() || time.Since(last) < timeout {
    return
}
_ = m.cli.ContainerStop(stopCtx, meta.ContainerID, container.StopOptions{})
```

`JobStatus` 不会更新 `lastUsed`，回收逻辑也不检查 `jobs` 表中是否还有 `running` 任务。一个后台任务运行超过 `AT_SANDBOX_IDLE` 后，即使客户端还在轮询 `job_status`，容器也会被停止。

`reapIdle` 与 `Exec` 之间也没有活动计数或同一把锁协调，可能在 `Exec` 刚开始时停止容器，造成间歇性失败。

修复建议：

- 回收前查询 `jobs` 表中是否有 `running` 任务。
- 维护 active exec 计数，执行期间不回收。
- `job_status`、`job_kill` 等容器相关调用刷新使用时间。

### H-02 注册与最后管理员存在竞态

- 等级：高
- 位置：
  - `internal/httpapi/handlers_auth.go:44-55`
  - `internal/httpapi/handlers_admin.go:54-64`
  - `internal/auth/auth.go:43-56`

首用户注册流程：

```go
count, err := s.store.CountUsers()
...
if count == 0 {
    role = "admin"
}
...
user, err := s.store.CreateUser(body.Username, hash, role)
```

`CountUsers` 与 `CreateUser` 不是原子操作。两个并发首注册都可能看到 `count == 0`，最终产生两个管理员。

管理员降级流程：

```go
admins, err := s.store.CountAdmins()
...
if admins <= 1 {
    writeErr(w, http.StatusBadRequest, "cannot demote the last administrator")
    return
}
if err := s.store.UpdateUserRole(id, *body.Role); err != nil {
```

两个管理员可以同时通过检查，然后互相降级，最终没有管理员。

注册接口没有速率限制，可批量创建账号并消耗 bcrypt CPU。

`handleRegister` 在验证时对用户名做了 `TrimSpace`，但 `CreateUser` 存原始字符串，`GetUserByUsername` 也不 trim，可能注册出带前后空格的用户名。

`ValidatePassword` 只检查最小长度；bcrypt 对超过 72 字节的密码返回错误，注册会变成 500。

修复建议：

- 使用事务或互斥锁保证首管理员和最后管理员操作原子性。
- 注册接口增加速率限制。
- 统一在验证、存储、登录时 trim 用户名。
- 密码增加 72 字节上限。

### H-03 面板缺少安全响应头，会话 cookie 默认不安全

- 等级：高
- 位置：
  - `internal/httpapi/server.go:306-324`
  - `internal/httpapi/server.go:130-179`
  - `web/index.html`
  - `internal/config/config.go:125`

`SecureCookies` 默认 false：

```go
SecureCookies: envBool("AT_SECURE_COOKIES", false),
```

HTTPS 部署时如果忘记设置 `AT_SECURE_COOKIES=true`，会话 cookie 可以走明文。

面板和 API 没有 `Content-Security-Policy`、`X-Frame-Options`、`Referrer-Policy`、`X-Content-Type-Options` 等响应头。缺少 CSP 会放大任何遗漏的 XSS（例如 C-02）。

修复建议：

- 生产默认 `AT_SECURE_COOKIES=true`，本地 HTTP 再显式关闭。
- 为面板增加 CSP：`default-src 'self'`、`script-src 'self'`、`style-src 'self' 'unsafe-inline'`、`img-src 'self' data:`、`connect-src 'self'`、`frame-ancestors 'none'`、`base-uri 'none'`、`form-action 'self'`。
- 增加 `X-Frame-Options: DENY`、`X-Content-Type-Options: nosniff`、`Referrer-Policy: no-referrer`。
- HTTPS 部署增加 HSTS。

### H-04 签名 token 和转发头处理存在泄露风险

- 等级：高
- 位置：
  - `internal/httpapi/middleware.go:103-110`
  - `internal/mcp/server.go:84-99`
  - `internal/mcp/tools.go:547-559`
  - `internal/config/config.go:143`

请求日志记录 `r.URL.Path`，而 `preview_site` 的签名 token 在路径中：

```go
slog.Info("http request",
    "method", r.Method,
    "path", r.URL.Path,
    ...
)
```

`/preview-site/<token>/...` 会把 token 写入服务端日志。拥有日志访问权限的人可以在有效期内使用该链接。

`injectRequest` 无条件信任转发头：

```go
host := r.Host
if xf := r.Header.Get("X-Forwarded-Host"); xf != "" {
    host = xf
}
...
if xp := r.Header.Get("X-Forwarded-Proto"); xp != "" {
    scheme = xp
}
```

任意 MCP 客户端都可以把 `X-Forwarded-Host` 设置为攻击者域名，使工具返回的签名 URL 指向该域名。`absoluteURL` 也没有使用已配置的 `AT_PUBLIC_URL`。

修复建议：

- 日志中对 `/preview-site/` 的 token 做脱敏。
- 生成链接时优先使用 `AT_PUBLIC_URL`；转发头仅信任来自反向代理的连接。
- 对 `X-Forwarded-Host` 做白名单校验。

### H-05 HTTP 与工具超时没有上限

- 等级：高
- 位置：
  - `cmd/server/main.go:59-66`
  - `internal/mcp/tools.go:136-175`
  - `internal/sandbox/session.go:63`

HTTP 服务只设置了 `ReadHeaderTimeout`，`ReadTimeout` 和 `WriteTimeout` 都是 0：

```go
ReadHeaderTimeout: 10 * time.Second,
ReadTimeout:       0,
WriteTimeout:      0,
```

除头部外没有超时，慢请求可以长期占用 goroutine。

MCP 的 `timeout_seconds` 直接转换为 duration，没有最大值：

```go
if secs := req.GetFloat("timeout_seconds", 0); secs > 0 {
    timeout = time.Duration(secs * float64(time.Second))
}
```

命令或会话可以运行任意长时间。

修复建议：

- 为普通 API 设置合理的读写超时，SSE 连接单独处理。
- 工具超时限制在合理上限，例如 1 小时或配置值的若干倍。
- 对并发执行数设置上限。

### H-06 Docker 运行时加固不足

- 等级：高
- 位置：
  - `Dockerfile:9-17`
  - `deploy/docker-compose.yml:29-31`
  - `internal/sandbox/manager.go:187-203`

控制进程以 root 运行，Compose 挂载 `/var/run/docker.sock`。控制进程一旦被利用，等同于宿主机 root。

沙箱容器以 root 运行并保留 Docker 默认 capabilities，只增加了 `no-new-privileges`：

```go
SecurityOpt: []string{"no-new-privileges"},
```

修复建议：

- 控制进程使用 Docker socket proxy，只开放必要的容器 API。
- 沙箱按需 drop capabilities。
- 设置 `MemorySwap=Memory`，限制 `nofile`，限制容器日志大小。
- 不要将 `AT_SANDBOX_WORKSPACE` 指向 `/` 等敏感路径。
- 评估是否可以使用非 root 用户或只读根文件系统。

## 5. 中优先级问题

### M-01 部分更新不是原子操作

- 位置：
  - `internal/httpapi/handlers_admin.go:49-91`
  - `internal/httpapi/handlers_admin.go:139-193`
  - `internal/sandbox/manager.go:307-322`

`handleUpdateUser` 分别更新角色和密码。角色更新成功后，密码校验失败会返回 400，但角色已经变更。

`handleUpdateSettings` 先调用 `SetNetwork` 重建容器，再校验 `access` 配置。`access` 解析失败时返回 400，但网络已经切换。

`SetNetwork` 先修改内存和数据库，再调用 `Reset`；`Reset` 失败时状态与实际容器不一致。

建议：先完成所有校验，再在一个事务或统一操作中应用变更；失败时回滚。

### M-02 `Resolve` 的 `/workspace` 前缀裁剪有别名问题

- 位置：`internal/sandbox/files.go:35`

```go
rel = strings.TrimPrefix(rel, "/workspace")
```

`/workspacefoo` 会被裁剪成 `foo`，与用户预期不一致。应只在路径等于 `/workspace` 或以 `/workspace/` 开头时裁剪。

### M-03 `Content-Disposition` 文件名未标准转义

- 位置：
  - `internal/httpapi/handlers_transfer.go:43`
  - `internal/httpapi/handlers_transfer.go:140`
  - `internal/httpapi/handlers_transfer.go:219`

文件名直接拼接进 `Content-Disposition`。Go 会处理换行，但引号和非 ASCII 字符可能影响文件名。建议使用 `mime.FormatMediaType` 或 RFC 5987 编码。

### M-04 任务状态可能永久停在 running

- 位置：`internal/sandbox/jobs.go:77-89`

任务结束状态依赖 `.exit` 文件。如果进程异常退出、脚本提前 `exit`、或文件写入失败，任务会永久显示 `running`，只能手动终止。

建议增加启动时或定期对进程存活状态的核对。

### M-05 `confirmDialog` 点击遮罩时 Promise 不结束

- 位置：`web/app.js:367-377`

`confirmDialog` 的 Promise 只在两个按钮点击时 resolve。点击遮罩关闭弹窗时 Promise 保持 pending，调用方会一直挂起。

建议在遮罩关闭时 resolve(false)。

### M-06 大目录一次性加载

- 位置：`internal/sandbox/files.go:79-108`

`ListDir` 使用 `os.ReadDir` 一次性读取全部条目。超大目录可能占用大量内存。建议分页或限制条目数。

### M-07 会话 map 与审计表没有上限

- 位置：
  - `internal/sandbox/session.go:29-41`
  - `internal/db/audit.go:16-21`

`sessions` map 会随着不同 `session_id` 持续增长，直到显式关闭。审计表没有保留策略，会无限增长。

建议增加过期清理和保留期限。

### M-08 `parseMemory` 无单位输入按字节处理

- 位置：`internal/sandbox/manager.go:340-362`
- 测试：`internal/sandbox/sandbox_test.go:27-46`

`parseMemory("1024")` 返回 1024 字节。用户如果写 `AT_SANDBOX_MEMORY=1024`，通常预期是 1024 MiB，实际会得到 1 KiB。建议要求显式单位或在文档中明确说明。

### M-09 归档名称冲突与 tar 头文件名未清洗

- 位置：
  - `internal/sandbox/archive.go:57-68`
  - `internal/sandbox/archive.go:109`
  - `internal/sandbox/archive.go:129`

归档文件名只精确到秒，同目录同秒并发下载会因 `O_EXCL` 失败。

tar 头中的 `baseName` 使用原始目录名，没有像归档文件名那样清洗特殊字符。

### M-10 MCP 审计 IP 可伪造

- 位置：`internal/mcp/server.go:147`

```go
_ = s.store.AddAudit(nil, &key.ID, "mcp."+name, auditSummary(req), req.Header.Get("X-Forwarded-For"))
```

审计直接使用请求头中的 `X-Forwarded-For`，客户端可以伪造。建议复用 `clientIP` 的信任逻辑。

### M-11 登录限流按 IP + 用户名，缺少按 IP 的全局限制

- 位置：`internal/httpapi/handlers_auth.go:91`

```go
limiterKey := clientIP(r) + "|" + strings.ToLower(strings.TrimSpace(body.Username))
```

攻击者可以对大量不同用户名各尝试一次，绕过针对单一用户名的锁定。建议增加按 IP 的全局令牌桶或滑动窗口。

### M-12 安全模型文档与实现不一致

- 位置：
  - `README.md:292`
  - `README.md:296`

README 声称“文件工具拒绝符号链接逃逸”，但固定运行时目录和悬空最终链接都存在越界路径。README 的 root 运行说明也需要与宿主机逃逸风险一起更新。

## 6. 低优先级与健壮性建议

- `internal/auth/auth.go:101-103`：`ConstantTimeEqual` 在长度不同时会提前返回，长度信息会泄露。当前用于 CSRF 和 HMAC，影响有限。
- `internal/httpapi/middleware.go:35`：`MustRandomID` 在 `crypto/rand` 失败时会 panic。建议改为返回错误并响应 500。
- `internal/httpapi/handlers_auth.go:70-74`：`CreateUser` 的任何错误都映射为 409，数据库错误会被误报为用户名冲突。
- `internal/db/users.go:79-80`：`ListUsers` 查询了 `password_hash`，但接口不需要。建议不查询该字段，减少敏感数据在内存中的暴露。
- `internal/httpapi/server.go:139-144`：精确路径 `/api` 不会命中 `/api/` 前缀判断，可能返回 SPA 页面。建议补齐精确路径。
- `internal/httpapi/server.go:259-263`：JSON API 没有设置 `Cache-Control: no-store`，认证接口响应可能被浏览器或代理缓存。
- `internal/sandbox/files.go:144-153`：`WriteFile` 直接覆盖写入，非原子操作。建议写临时文件后 rename。
- `internal/sandbox/jobs.go:50`：脚本没有处理命令中的 `exit`，进程提前退出时不会写 `.exit`。
- `internal/sandbox/jobs.go:111-112`：`pid` 从文件读取后直接拼接进 `sh -c`，应校验为正整数。
- `internal/sandbox/session.go:304-305`：同样的问题，`pid` 应校验为正整数。
- `internal/sandbox/session.go:91-94`：命令中包含 `exit` 会结束会话 shell，后续调用需要重建。
- `internal/sandbox/session.go:105-123`：会话输出文件没有轮转，长时间运行会持续增长。
- `internal/sandbox/search.go:99-126`：`WalkDir` 跳过符号链接，但仍存在检查后替换的 TOCTOU 窗口。
- `internal/httpapi/handlers_transfer.go:155-158`：`preview_site` 目录重定向使用 301，浏览器会缓存永久重定向。
- `web/app.js:42-49`：`esc` 转义完整，当前未发现面板直接 DOM XSS；主要风险来自预览 SVG 的同源执行。
- `web/app.js:367-377`：`confirmDialog` 缺少 Escape 键处理。
- `internal/db/jobs.go:68-96`：`ListJobs` 与 `JobStatus` 存在 N+1 查询，任务多时面板轮询成本较高。
- `deploy/install.sh:7-14`：脚本依赖 Docker 和 Compose，但没有检查 Compose 插件版本。
- `.github/workflows/ci.yml:20-22`：CI 未运行 `-race`，建议增加。
- CI 未运行依赖漏洞扫描，建议增加 `govulncheck`。

## 7. 已确认没有发现问题的部分

以下部分在本次审查中没有发现直接问题：

- 面板前端对用户名、密钥名、任务命令、任务输出、审计详情等动态内容使用了 `esc`，未发现直接的 DOM XSS。
- MCP 工具权限在 `tools/list` 和 `tools/call` 两个阶段都有过滤。`mcp-go` 的 `passesToolFilters` 会在调用时再次检查。
- SQL 查询全部使用参数绑定，未发现 SQL 注入。
- 密码使用 bcrypt，会话 token 和 API key 只存 SHA-256 哈希。
- 面板 CSRF 使用双提交 cookie，写请求校验 `X-CSRF-Token`。
- 签名 URL 使用 HMAC，绑定 action、路径和过期时间。
- 现有 `go test -race`、`go vet`、`go build` 全部通过。

## 8. 建议修复顺序

1. 修复 C-01：运行时目录移出工作区，所有宿主机文件操作使用 `O_NOFOLLOW` / `openat2`，补恶意符号链接测试。
2. 修复 C-02 和 C-03：SVG 强制下载或加 CSP；`container_reset` 仅管理员；空权限语义改为无权限。
3. 修复 C-04 和 C-05：任务增加所有权；上传流式化；文件读写加硬上限；归档排除 `.transfers`。
4. 修复 H-01 至 H-06：空闲回收、注册/管理员竞态、安全响应头、转发头信任、超时、Docker 加固。
5. 处理中低优先级问题，并更新 README 安全模型。
6. CI 增加 `go test -race`、`govulncheck` 和针对上述路径的回归测试。

## 9. 建议新增的回归测试

- 在工作区创建指向临时目录的 `.jobs`、`.sessions`、`.transfers`、`.tmp` 符号链接，确认控制进程拒绝写入或删除。
- 创建最终路径为悬空符号链接的文件，确认 `fs_write` 不会写到工作区外。
- 将 `.jobs/<id>.log` 换成指向工作区外文件的符号链接，确认 `job_status` 拒绝读取。
- 调用 `session_close` 使用 `passwd` 等名称，确认不会删除工作区外文件。
- 请求 `preview_url` 和 `preview_site` 的 SVG，确认返回 `attachment` 或带 CSP sandbox。
- 普通用户创建空权限密钥，确认得到无权限而不是全部权限。
- 普通用户调用 `container_reset`，确认被拒绝。
- `fs_read` 传入超大 `max_bytes`，确认被限制。
- 下载工作区根目录，确认归档中不包含 `.transfers`。
- 后台任务运行超过空闲时间且持续轮询 `job_status`，确认容器不会被回收。
