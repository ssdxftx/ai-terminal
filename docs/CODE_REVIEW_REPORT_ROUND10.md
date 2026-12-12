# 代码审查报告 Round 10

- 审查对象：`/workspace` 当前工作区（HEAD `274fb33`，包含 Round 9 未提交修复）
- 审查方式：静态代码审查 + 关键路径交叉验证 + 现有测试与构建结果核对
- 审查范围：`internal/auth`、`internal/config`、`internal/db`、`internal/httpapi`、`internal/iputil`、`internal/mcp`、`internal/perm`、`internal/sandbox`、`web`、`cmd/server`、`deploy`、镜像与 CI
- 本轮输出：原始审查报告；后续修复记录见文末“处理记录（2026-12-11）”

## 结论

未发现 P0 级问题。P1 共 3 项，集中在首管理员初始化、Docker 不可用时的空指针崩溃、以及 workspace wipe 的跨文件系统死循环。P2 主要是多用户/资源配额边界、限流器状态机、MCP 传输限制和配置/部署一致性问题。

Round 9 的主要修复已确认存在，包括 `run_code` 写入工作区 `.tmp`、MCP batch 预算、local 运行时目录权限、会话 generation 校验、登录限流原子占用、上传 create-only、任务终态只从 running 更新等。现有 `go test -race -count=1 -p 1 ./...` 结果通过。

## P1

### P1-1 首管理员初始化仍可被本机反向代理绕过，且常见 Docker 部署无法完成初始化

**位置**

- `internal/httpapi/handlers_auth.go:60-99`
- `internal/httpapi/handlers_auth.go:266-281`
- `internal/iputil/proxy.go:82-109`
- `README.md:95-117`
- `Dockerfile:42-48`

**触发条件**

1. 新数据库，`AT_BOOTSTRAP_TOKEN` 为空。
2. 服务位于 `127.0.0.1` 的本机反向代理之后，代理没有设置 `X-Forwarded-For`（nginx 默认不会自动添加）。
3. `RemoteAddr` 是回环地址，`ClientIP` 回退到回环地址，`loopbackSetupAllowed` 返回 true。
4. 任意外部访问者直接调用 `POST /api/register`，即可成为首个管理员。

反向场景是 Docker 端口发布：容器内看到的 `RemoteAddr` 通常是 `172.17.0.1` 等网关地址，没有 token 时 `loopbackSetupAllowed` 为 false，按 README 直接启动的新实例无法创建首个管理员。

**影响**

- 在本机反向代理部署下存在首管理员接管风险。
- 在 Docker 发布端口或类似网关场景下，初始化流程不可用，文档与实际行为不一致。

**建议修复**

- 首次管理员创建必须使用显式非空 `AT_BOOTSTRAP_TOKEN`；空 token 仅作为显式的“仅本机无代理”调试模式，并要求同时满足：直接 peer 为回环、没有 `Forwarded`/`X-Forwarded-*` 头、且显式开启不安全初始化开关。
- 不要只凭 `ClientIP` 判断本机；反向代理地址和请求头必须一起判断。
- 更新 README 和部署模板，明确 Docker 发布端口必须设置 token，或在容器初始化命令中生成一次性 token。

### P1-2 Docker 不可用时，任务对账/终止路径可能空指针崩溃

**位置**

- `internal/sandbox/jobs.go:370-389`
- `internal/sandbox/jobs.go:541-543`
- `internal/sandbox/exec.go:206-210`
- `internal/sandbox/manager.go:163-175`
- `cmd/server/main.go:109-111`

**触发条件**

- 启动时 Docker/Ping 失败，`New` 返回的 Manager 中 `cli` 为 nil。
- 数据库中仍存在 `status='running'` 的任务，且 runtime 中存在 `.pid` 和 `.exit` 文件。
- `StartJobReconciler`、`StartJobCleaner` 或 MCP `job_status`/`job_kill` 进入 `jobExitStillRunning`/`killJob`。
- `jobPIDMatches` 调用 `execRaw`，`execRaw` 直接调用 `m.docker().ContainerExecCreate`。

**影响**

- 后台 reconciler goroutine 没有 recover，空指针会直接导致进程退出；重启后仍会重复触发。
- MCP 路径由 mcp-go 的 recovery 兜底，但请求失败，无法恢复任务状态。

**建议修复**

- 在 `execRaw` 入口统一检查 `m.docker()==nil` 并返回 `ErrDockerUnavailable`，local 分支保持原样。
- `jobExitStillRunning`、`jobGone`、`killJob` 在 Docker 不可用时返回“未知/无法确认”，不要继续调用 Docker。
- `main` 仅在 Docker 可用时启动 Docker 任务 reconciler，或让 reconciler 在每轮开始检查 `Available()`。

### P1-3 `wipeWorkspace` 遇到跨文件系统条目会死循环并长期持锁

**位置**

- `internal/sandbox/manager.go:1045-1093`
- `internal/sandbox/files.go:480-525`

**触发条件**

- workspace 中存在嵌套挂载点、或跨文件系统的顶层条目。
- 管理员执行 wipe reset，或任何调用 `wipeWorkspace` 的路径。
- 顶层条目 `sameDevice` 为 false 时直接 `continue`；`removeAllContext` 返回 `ErrCrossDevice` 时也 `continue`。
- 外层 `for` 只有在目录为空时才返回，因此条目不会被删除，循环永不结束。

**影响**

- Reset 持续占用 CPU，并持有 `lifecycle.Lock`；所有 Exec/Ensure/会话操作被阻塞。
- 进程可能无法通过正常 API 恢复，只能重启。

**建议修复**

- 每轮记录成功删除数量；如果一轮没有删除任何条目，返回成功或返回明确的“存在挂载点，已跳过”错误，绝不继续自旋。
- 使用 `/proc/self/mountinfo` 或 `openat2(RESOLVE_NO_XDEV)` 识别挂载点；`st_dev` 无法识别同文件系统的 bind mount。
- 为 wipe 增加单元测试：跨设备目录、嵌套挂载、空目录、普通目录混合场景。

## P2

### P2-1 会话和任务的“所有权”控制文件位于沙箱可写目录

**位置**

- `internal/sandbox/secure.go:142-175`
- `internal/sandbox/session.go:218-252`
- `internal/sandbox/session.go:380-386`
- `deploy/entrypoint.sh:79-89`
- `internal/sandbox/manager.go:607-612`

**触发条件**

- local 模式：`sessions`/`jobs` 目录是 root:sandbox 2770，sandbox 组可删除/替换其中的 `owner`、`.pid`、`.exit`、`.log`。
- Docker 模式：runtime 根以读写 bind mount 暴露为 `/run/ai-terminal`，容器内 root 可直接修改这些文件。
- 攻击者创建与目标 session ID 相同的目录，或替换 owner 为自身 UID，随后 `sessionState` 按 owner 放行；任务控制文件也可被伪造。

**影响**

- 会话所有权校验无法抵抗拥有 exec 权限的用户，存在跨用户会话接管、任务状态伪造和任务日志篡改。
- 在 README 已声明的“所有用户共享沙箱”模型下，这不会额外扩大命令执行权限，但与“持久会话按用户校验所有权”的承诺不一致。

**建议修复**

- 将 owner、generation、任务状态等控制元数据放入只有控制进程可写的 root-only 目录，或存入数据库。
- 如果必须让 sandbox 读写，使用每用户独立 ID 命名空间，并在控制进程中保存不可伪造的映射。
- 对控制文件使用 `O_NOFOLLOW`、inode/owner 校验和一次性 generation，且不要把可写 `.exit/.pid/.log` 作为唯一事实来源。

### P2-2 任务删除 `.pid` 后会永久保持 running

**位置**

- `internal/sandbox/jobs.go:370-389`
- `internal/sandbox/jobs.go:472-495`
- `internal/sandbox/jobs.go:520-536`
- `internal/sandbox/jobs.go:615-675`

**触发条件**

- 任务命令删除或替换 `/run/ai-terminal/jobs/<id>.pid`（local 和 Docker 运行时该目录都可写）。
- 之后 `.exit` 已写入，但 `jobExitStillRunning` 在读取 pid 失败时直接返回 true。
- `jobGone` 在 pid 缺失时返回 false；`killJob` 在 pid 不可用时拒绝终止。

**影响**

- 任务永远保持 running，占用每用户/全局 running 配额。
- `CountRunningJobs()>0` 会让空闲回收器永久跳过 stop。
- 普通用户无法清理，只有管理员 reset 才能恢复。

**建议修复**

- 以控制进程可验证的方式判断存活：扫描 `/proc` 中 cmdline 包含 `jobs/<id>.sh` 的进程，或增加控制进程持有的 generation/token。
- 如果 `.exit` 存在且无法找到对应进程，应经过短暂宽限期后允许结束任务。
- 允许 `killJob` 在 pid 缺失但任务已无对应进程时清理记录。

### P2-3 后台任务存储只有全局上限，没有每用户份额

**位置**

- `internal/sandbox/jobs.go:25-29`
- `internal/sandbox/jobs.go:197-218`
- `internal/sandbox/jobs.go:237-255`

**触发条件**

- 一个用户创建 100 个 running 任务（每用户上限），每个任务预留 8 MiB 日志，约占 800 MiB。
- 其他用户再创建约 25 个任务即可填满 1 GiB 全局预算。
- `reserveJobStorage` 只检查 `usage + reserved + size`，没有按用户记账。

**影响**

- 单个用户可以让所有其他用户的后台任务在 7 天清理前持续失败。
- 全局存储预算成为跨用户 DoS 入口。

**建议修复**

- 增加每用户存储计数和配额，例如每用户最多 256 MiB。
- 全局预算紧张时自动淘汰最旧的已完成任务文件，而不是只返回错误。
- 把预留和任务创建放在同一个可回滚流程中，失败时清理记录。

### P2-4 MCP 流并发限制按 key 而不是按用户

**位置**

- `internal/httpapi/server.go:57-58`
- `internal/httpapi/server.go:114-126`
- `internal/httpapi/handlers_keys.go:14`

**触发条件**

- 普通用户最多创建 20 个 key，每个 key 可打开 8 个 `/mcp`/`/sse` 流。
- 8 个 key 即可占满全局 64 个流。
- `acquireStream` 只统计 `key.ID` 和全局总数，没有 `key.UserID`。

**影响**

- 单个用户可以耗尽全局 MCP 流，导致其他用户和管理员无法建立新 MCP 连接。
- 属于跨用户可用性拒绝服务。

**建议修复**

- 同时按 `UserID` 统计，例如每用户 8 个、每 key 4 个，并保持全局上限。
- 在 `streamPerKey` 之外增加 `streamPerUser`。
- 对空闲流设置更短的心跳/超时并定期回收。

### P2-5 Streamable HTTP 和 SSE 默认 4 MiB 限制拒绝合法 8 MiB 写入

**位置**

- `internal/mcp/server.go:94-118`
- `internal/mcp/legacy.go:15-18`
- `internal/sandbox/secure.go:20`

**触发条件**

- 使用 `Mcp-Session-Id` 的 Streamable HTTP 客户端调用 `fs_write`，内容 4-8 MiB。
- 或旧版 SSE 客户端向 `/message` POST 4-8 MiB 的 JSON-RPC。
- `NewStreamableHTTPServer` 和 `NewSSEServer` 没有设置 `WithMaxRequestBodyBytes`/`WithSSEMaxRequestBodyBytes`，使用 mcp-go 的 `DefaultMaxRequestBodyBytes = 4 << 20`。
- 只有 stateless `/mcp/rpc` 使用 `maxRPCBody=10 MiB`。

**影响**

- 同一工具在不同传输下行为不一致；合法写入被 413 拒绝。
- 10 MiB 对大量 JSON 转义后的 8 MiB 字符串也可能偏紧。

**建议修复**

- 给两种传输都设置明确上限，例如 16 MiB，并保留 8 MiB 内容上限。
- 在工具层继续使用 `maxWriteBytes` 限制实际内容，避免传输层成为唯一约束。

### P2-6 注册限流不是并发安全的，bcrypt 在占用配额前执行

**位置**

- `internal/httpapi/handlers_auth.go:30-37`
- `internal/httpapi/handlers_auth.go:100-108`
- `internal/httpapi/handlers_auth.go:130-172`
- `internal/httpapi/ratelimit.go:48-60`

**触发条件**

- 开放注册时，并发发送大量合法格式、唯一用户名的 `POST /api/register`。
- `allow` 只检查 `blockedUntil`，不占用 in-flight 名额。
- `HashPassword` 在 `registerMu.Lock()` 之前执行，`fail` 在 bcrypt 和数据库操作之后才记录。

**影响**

- 并发 bcrypt 可造成 CPU 耗尽；30 次/窗口的注册上限被绕过。
- 可批量创建账号并放大 SQLite 写入。

**建议修复**

- 复用 `loginLimiter.begin/finish`，在 bcrypt 前占用名额，成功和失败都计入窗口。
- 为注册增加小型全局 bcrypt 并发信号量。
- 将用户名存在性检查、配额占用和哈希流程尽量前移，避免在昂贵操作后才发现超限。

### P2-7 `loginLimiter.begin` 在封禁到期后仍可能持续拒绝

**位置**

- `internal/httpapi/ratelimit.go:65-85`
- `internal/httpapi/ratelimit.go:87-109`
- `internal/httpapi/ratelimit.go:169-181`
- `internal/httpapi/server.go:143-155`

**触发条件**

- 失败次数达到 `max` 后 `blockedUntil` 被设置。
- 等 `blockedUntil` 过期，但 `firstFailure` 仍在 `window` 内，或维护 ticker 尚未运行。
- `begin` 只检查 `blockedUntil`，不重置过期窗口，随后 `failures+inflight >= max` 返回 false，并再次给出完整 `block`。
- 维护清理每 10 分钟才执行一次。

**影响**

- 用户实际封禁时间可能明显超过配置的 `AT_LOGIN_BLOCK`。
- 当 `AT_LOGIN_BLOCK < AT_LOGIN_WINDOW` 时尤其明显；影响登录和改密限流。

**建议修复**

- 在 `begin` 中当 `blockedUntil` 已过期且 `now-firstFailure > window` 时清零 failures/firstFailure/blockedUntil。
- 设置 block 时同步刷新窗口起点，或使用独立的 block 到期时间判断。
- 为 block 过期后立即可重试增加单元测试。

### P2-8 会话上限统计过期会话，登录可能返回 500

**位置**

- `internal/db/sessions.go:19-35`
- `internal/db/sessions.go:68-72`
- `cmd/server/main.go:191-200`
- `internal/httpapi/server.go:482-491`

**触发条件**

- 用户在 TTL 内创建了 64 个 session，或数据库中有大量过期 session 尚未被每小时清理。
- `CreateSession` 的 `COUNT(*) FROM sessions WHERE user_id=?` 不排除 `expires_at <= now`，插入返回 0。
- `issueSession` 将错误直接映射为 500 "session failed"。

**影响**

- 用户在新设备上无法登录，最长持续到 session TTL。
- 属可复现的账号锁定/重复登录 DoS。

**建议修复**

- 插入前删除该用户过期 session，或子查询只统计 `expires_at > now`。
- 满额时淘汰最旧 session 或返回 429，并给用户明确提示。
- 对 `CreateSession` 的满额错误使用专门错误类型，映射为 429 而不是 500。

### P2-9 CSRF Origin 校验只比较 `r.Host`

**位置**

- `internal/httpapi/middleware.go:60-66`
- `internal/config/config.go:45-48`
- `internal/config/config.go:291`

**触发条件**

- 浏览器发送 `Origin: https://panel.example.com`。
- 反向代理按默认配置转发 `Host: 127.0.0.1:8080`（nginx 常见 `proxy_set_header Host $proxy_host`）。
- `u.Host` 与 `r.Host` 不相等，所有 `/api/*` POST/PATCH/DELETE 被 403 拒绝。

**影响**

- 面板在 Host 重写代理后不可用，登录、注册、设置、密钥操作全部失败。
- 运维可能误以为是 CSRF token 问题。

**建议修复**

- 在可信代理前提下接受 `AT_PUBLIC_URL` 的 host 或 `X-Forwarded-Host`。
- 同时比较 scheme，避免 HTTP/HTTPS 混淆。
- 为代理解析增加单元测试。

### P2-10 保存任意设置都会触发网络应用，可能重建容器或无法保存

**位置**

- `web/app.js:1157-1163`
- `internal/httpapi/handlers_admin.go:225-255`

**触发条件**

- 设置页面总是提交 `network` 字段。
- `handleUpdateSettings` 在持久化任何设置前调用 `ApplyNetwork`。
- Docker 不可用、网络应用失败、或容器网络与目标不一致时，整个请求返回 400；非网络设置也不会保存。
- 网络不一致时即使只修改注册开关，也会重建容器并终止运行中的任务。

**影响**

- 管理员无法在沙箱异常时关闭注册或调整访问策略。
- 保存普通设置可能意外中断运行中的命令和会话。

**建议修复**

- 将网络设置和普通设置拆成独立 API/操作。
- 仅在请求的目标网络与当前实际网络不同时执行 ApplyNetwork。
- 普通设置先独立持久化；网络失败不应回滚无关设置。

### P2-11 未认证 transfer 端点在验签前执行多次数据库读取

**位置**

- `internal/httpapi/handlers_transfer.go:86`
- `internal/httpapi/handlers_transfer.go:116`
- `internal/httpapi/handlers_transfer.go:179`
- `internal/httpapi/handlers_transfer.go:274`
- `internal/httpapi/handlers_transfer.go:305`
- `internal/sandbox/transfer.go:113-130`
- `internal/sandbox/access.go:23-45`
- `internal/db/db.go:43`

**触发条件**

- 任意未认证请求访问 `/transfer/download`、`/transfer/archive`、`/transfer/upload`、`/transfer/preview` 或 `/preview-site/...`。
- `VerifyTransfer`/`VerifySite` 先调用 `AccessPolicy`（两次 `GetSetting`），再调用 `signingSecret`（一次 `GetSetting`），最后才比较 HMAC。
- `db.SetMaxOpenConns(1)`，所有查询串行。
- 这些端点没有独立限流。

**影响**

- 攻击者可用无效签名请求持续占用唯一 SQLite 连接，阻塞面板和 MCP 的数据库操作。
- 属于低成本跨功能 DoS。

**建议修复**

- 缓存 signing secret 和 access policy，设置变更时失效。
- 先解析 `exp`，过期请求直接拒绝；签名验证只读取内存缓存。
- 给这些端点增加每 IP 速率限制和并发上限。

### P2-12 MCP 认证限流会误伤同 IP 的合法 key

**位置**

- `internal/httpapi/server.go:380-398`
- `internal/httpapi/ratelimit.go:46-60`

**触发条件**

- 同一 IP 在 1 分钟内出现 30 个无效 Bearer token。
- `mcpAuthLimiter.fail` 设置该 IP 的 block；之后 `allow` 在验证 token 前直接拒绝。
- 成功认证不会清零该 IP 的失败计数。

**影响**

- 攻击者可以让 NAT、反向代理或共享出口后的所有 MCP 用户被锁定 5 分钟。
- 合法 key 也无法恢复，直到 block 过期。

**建议修复**

- 按 token hash 或 IP+token 前缀计数，而不是只按 IP。
- 先验证已知有效 key，或对成功认证调用 reset。
- 对共享代理场景使用 `AT_TRUSTED_PROXIES` 获取真实客户端地址。

### P2-13 MCP SSE/Streamable session 没有绑定创建它的 key

**位置**

- `internal/httpapi/server.go:199-210`
- `internal/mcp/server.go:153-155`

**触发条件**

- key B 获知 key A 的 `sessionId`（代理日志、浏览器历史、共享链接或泄漏的响应头）。
- key B 使用自己的 Bearer token 调用 `/message?sessionId=...`，或对 `/mcp` 发送 A 的 `Mcp-Session-Id`。
- mcp-go 按 session ID 查找会话，当前代码没有 `sessionId -> keyID` 绑定。
- `DELETE /mcp` 也没有 streamGuard 或所有权校验。

**影响**

- B 可向 A 的流注入 JSON-RPC 请求、干扰结果或终止 A 的会话。
- 工具执行使用当前请求的 key 权限，造成跨用户语义混淆。

**建议修复**

- 维护受保护的 `sessionID -> key.ID`/`user.ID` 映射。
- 在 SSE message、Streamable POST/GET/DELETE 入口校验绑定关系。
- 会话不存在或所有者不匹配时返回 404，不要泄漏存在性。

### P2-14 `fs_move` 覆盖已有文件只要求 `fs_delete`

**位置**

- `internal/perm/perm.go:34`
- `internal/sandbox/files.go:421-451`
- `internal/mcp/tools.go:381-393`

**触发条件**

- key 只有 `fs_delete`，调用 `fs_move`，目标路径已存在。
- `MoveFile` 直接 `root.Rename`，没有检查 `FSWrite`，也没有使用 `RENAME_NOREPLACE`。

**影响**

- 可以覆盖工作区中任意已有文件，包括脚本、配置或密钥材料，绕过 `fs_write` 权限边界。
- 后续由拥有 exec 的用户执行被替换脚本时可造成内容注入。

**建议修复**

- 目标已存在时要求 `FSWrite`，或统一使用 `RENAME_NOREPLACE` 并将覆盖拆成显式写操作。
- 在 `MoveFile` 中增加 `mode` 参数或在 MCP handler 做权限判断。
- 为 `fs_move` 覆盖场景增加权限测试。

### P2-15 `hasRequiredMounts` 没有校验 transfers 只读挂载

**位置**

- `internal/sandbox/manager.go:564-582`
- `internal/sandbox/manager.go:607-612`

**触发条件**

- 从旧版本升级，容器已存在但缺少 `runtime/transfers:/run/ai-terminal/transfers:ro` 子挂载。
- `hasRequiredMounts` 只检查 `/workspace` 和 runtime 根，认为旧容器可复用。

**影响**

- 旧容器中的 `transfers` 仍随 runtime 根可写，绕过归档目录只读加固。
- sandbox 可篡改归档文件、消耗归档配额或隐藏证据。

**建议修复**

- 在 `hasRequiredMounts` 中同时要求 destination 为 `runtimeContainerDir+"/transfers"`、source 匹配且 `mount.RW == false`。
- 不满足时重建容器。

### P2-16 归档数量达到 32 后形成 24 小时硬性拒绝

**位置**

- `internal/sandbox/archive.go:187-199`
- `internal/sandbox/archive.go:321-414`

**触发条件**

- 拥有下载权限的 key 在 24 小时内对任意目录调用 32 次 `download_url`。
- 每次都会创建新归档；没有复用、删除 API，`cleanupArchives` 只删除超过 24 小时的归档。
- `count+archiveActive >= maxArchiveCount` 直接返回错误。

**影响**

- 所有用户后续目录下载失败，直到最旧归档过期。
- 攻击者可低成本占满全局归档名额。

**建议修复**

- 满额时同步淘汰最旧归档，而不是直接拒绝。
- 按目录内容哈希复用未过期归档。
- 提供管理员/用户归档删除接口，或把归档配额按用户分配。

### P2-17 持久会话没有空闲 TTL，且重启后孤儿清理可能误杀活跃会话

**位置**

- `internal/sandbox/manager.go:1155-1157`
- `internal/sandbox/session.go:873-930`

**触发条件**

- 用户创建一个 session 后长期不关闭；`hasLiveSessions` 让 idle reaper 永久跳过 stop。
- 或者进程重启后 session 只在磁盘上存在，24 小时无目录写入后被 `CleanupOrphanSessions` 视为孤儿。
- `shell.pid` 可能仍指向活跃 shell。

**影响**

- 一个 session 可让容器永不回收，成本/资源限制失效。
- 重启后的长生命周期会话可能在仍被使用时被删除。

**建议修复**

- 为每个 session 记录 `lastUsedAt`，设置空闲 TTL，并让 reaper 忽略过期会话。
- 启动时扫描并恢复仍存活的 session，或至少校验 `shell.pid` 的 cmdline 后再清理。
- 将“所有者文件更新时间”与“真正活跃时间”分开。

### P2-18 README 的 Docker 快速开始缺少 `AT_SANDBOX_RUNTIME=docker`

**位置**

- `README.md:95-117`
- `Dockerfile:42-48`

**触发条件**

- 按 README 直接运行 `ghcr.io/ssdxftx/ai-terminal:latest` 并挂载 Docker socket。
- 镜像内置 `AT_SANDBOX_RUNTIME=local`；local 模式检测到 Docker socket 后主动退出。
- 命令也没有设置 bootstrap token，发布端口场景无法创建首管理员。

**影响**

- 文档中的主要 Docker 模式启动命令无法工作。
- 新用户容易误判为镜像损坏或 Docker socket 问题。

**建议修复**

- 在 README 命令中增加 `-e AT_SANDBOX_RUNTIME=docker` 和 `AT_BOOTSTRAP_TOKEN`。
- 或从共享镜像移除硬编码 local，改为由入口脚本/部署模板显式选择。
- 在文档中区分“单镜像 local 模式”和“Docker 沙箱模式”的完整命令。

## P3

### P3-1 entrypoint 的 root `chmod` 会跟随 sandbox 创建的符号链接

**位置**：`deploy/entrypoint.sh:79-93`

`runtime_dir` 被 chown 给 sandbox；sandbox 可将 `runtime_dir/transfers` 替换为符号链接。下次启动时 root 执行 `chmod 0700 "$runtime_dir/transfers"`，`chmod` 会跟随符号链接，可能修改任意容器路径或 bind-mount 目标权限。建议在 `mkdir/chown/chmod` 前用 `-L` 拒绝符号链接，并使用 `find -P ... -maxdepth 0 -type d -exec chmod`。

### P3-2 审计截断可能切断 UTF-8 或过度丢弃内容

**位置**：`internal/db/audit.go:29-37`

`truncateBytes` 直接按字节切片，可能产生非法 UTF-8；遇到前 4096 字节内的换行会截到换行处，可能丢弃大部分内容。建议复用 `truncateUTF8` 的 rune 边界逻辑，并移除换行截断或只在末尾保留摘要。

### P3-3 `fs_edit` 覆盖文件时丢失原文件权限

**位置**：`internal/sandbox/files.go:367-417`、`internal/sandbox/secure.go:375`

`EditFile` 通过 `writeFileAtomic` 创建 0660/0644 新文件，原脚本的可执行位或 0600 私密权限被重置。建议在写入前 `fstat` 原文件，把权限（必要时属主）应用到临时文件后再 rename。

### P3-4 `fs_read` 的 truncated 标记在并发增长/缩小时不准确

**位置**：`internal/sandbox/files.go:149-175`

`readSize` 和 `truncated` 基于读取前的 `Stat`。文件在 stat 后增长时可能不返回新内容且标记 false；缩小时可能误报 truncated。建议读取后重新 stat 或按实际读取长度与最终大小计算。

### P3-5 `fs_search` 预算双计当前文件，且不限制目录/符号链接数量

**位置**：`internal/sandbox/search.go:86-126`、`internal/sandbox/search.go:176-206`

先 `scannedBytes += fi.Size()`，再用剩余预算限制同一文件读取，接近总预算时会少读并提前截断。WalkDir 只对普通文件计数，目录和符号链接不占用预算，极端空目录树可让控制进程消耗大量 CPU/IO。建议按预记账前的总量计算剩余，并增加 `maxSearchEntries` 限制所有遍历条目。

### P3-6 会话脚本的 `pid_alive` 只校验 PID 和 generation

**位置**：`internal/sandbox/session.go:725-730`、`internal/sandbox/session.go:1033-1067`

`pid_alive` 使用 `kill -0`，不验证 `/proc/<pid>/cmdline`；Go 侧 `killSession` 已做 cmdline 校验。容器重启后 PID 复用且旧 `.pid` 文件仍在时，脚本可能误判会话存活，导致新命令写入无人读取的 FIFO。建议在 shell 侧也校验 cmdline 包含 `sessions/<id>/`。

### P3-7 `toolError` 把所有 `job_status` 错误都映射成“not found”且跳过日志

**位置**：`internal/mcp/tools.go:141-164`、`internal/mcp/tools.go:247-255`

`strings.Contains(strings.ToLower(action), "not found")` 对 `action="job not found"` 恒为真，数据库或沙箱错误不会进入类型映射，也不会 `slog.Warn`。建议只对 `db.ErrNotFound`/`sandbox.ErrNotExist` 返回 not found，其他错误记录详情并返回通用工具错误。

### P3-8 MCP `container_reset` 绕过 HTTP reset/network 的 `settingsMu`

**位置**：`internal/mcp/tools.go:608-618`、`internal/httpapi/handlers_dashboard.go:54-56`、`internal/httpapi/handlers_admin.go:182-183`

HTTP 路径用 `settingsMu` 串行化 Reset/网络切换；MCP `container_reset` 直接调用 `mgr.Reset`。并发时容器状态、内存网络模式和持久化设置可能不一致。建议把串行化下沉到 `sandbox.Manager`，或提供共享锁。

### P3-9 `settingsMu` 手动解锁，panic 会永久锁死

**位置**：`internal/httpapi/handlers_dashboard.go:54-56`、`internal/httpapi/handlers_dashboard.go:80-82`

`Lock` 后直接执行 `mgr.Reset`/`SetNetwork`，没有 `defer Unlock`。一旦 panic 被 net/http 恢复，锁永不释放。建议立即 `defer s.settingsMu.Unlock()`。

### P3-10 网络操作错误原样返回客户端

**位置**：`internal/httpapi/handlers_admin.go:238`、`internal/httpapi/handlers_dashboard.go:84`

`ApplyNetwork`/`SetNetwork` 的底层 Docker/路径错误直接写入 JSON，管理员可见宿主路径和容器细节。建议记录 `slog` 详情，对外返回通用错误，与 `handleReset` 一致。

### P3-11 legacy MCP 路由使用子串扫描

**位置**：`internal/mcp/legacy.go:240-282`

`legacyStatelessPrefix` 在 64 KiB 前缀中搜索 `"method"` 和协议版本字符串，可能命中参数值或字符串内容，导致大请求被路由到错误的传输。建议使用有界 `json.Decoder` token 扫描，或提高/明确探测边界。

### P3-12 上传每 IP 计数表被整体重置

**位置**：`internal/httpapi/handlers_transfer.go:138-153`

当 map 超过 10000 项时直接 `make` 新 map，正在上传的计数丢失，可能超过每 IP 2 个的上限，`releaseUpload` 还会错误扣减。建议只淘汰计数为 0 的条目或使用 LRU。

### P3-13 监听失败时进程以 0 退出

**位置**：`cmd/server/main.go:126-140`

`ListenAndServe` 失败后 goroutine 只记录日志并 `stop()`，`main` 正常返回 0。supervisor 的 `on-failure` 不会重启。建议通过错误 channel 传播到 main，或直接 `os.Exit(1)`，只把 `http.ErrServerClosed` 视为正常。

### P3-14 关闭流程未等待后台 goroutine / MCP 流

**位置**：`cmd/server/main.go:134-140`

`Shutdown` 有 10 秒超时；SSE/MCP 流和后台任务可能仍在使用 `store`、`mgr`。defer 的 `store.Close()`/`mgr.Close()` 可能在 goroutine 运行期间执行。建议暴露 MCP/SSE 关闭和根 context，先取消、等待，再关闭资源。

### P3-15 `install.sh` 的敏感目录校验只匹配精确路径

**位置**：`deploy/install.sh:13-21`、`deploy/install.sh:36`

`AT_DATA_HOST=/etc/foo` 或 `/home/x/../etc/foo` 经 realpath 后不在精确拒绝列表内，`mkdir -p` 会创建目录；容器启动时 entrypoint 的更严格校验才失败，留下半初始化状态。建议复用 entrypoint 的“禁止位于敏感根目录内”循环，在 mkdir 前检查。

### P3-16 `restrictDir` 会把已有目录权限放宽到精确模式

**位置**：`internal/config/config.go:430-439`、`internal/config/config.go:528-563`

local 模式数据目录使用 0711；如果运维预先创建 0700 数据目录，`EnsureDirs` 会 chmod 到 0711，增加 world-execute。建议只添加必要的组执行位，不扩大到超出最小权限的模式。

### P3-17 CI 的 Docker workflow 在 PR 上仍授予 packages: write 且 action 未固定

**位置**：`.github/workflows/docker.yml:21-23`、`.github/workflows/docker.yml:69-71`

同仓库 PR 可使用 `packages: write`，且 `actions/checkout` 等使用可变 tag。建议拆分仅构建的 PR job，仅 push 时授予 packages 写权限，并把 action 固定到 commit SHA。

### P3-18 Compose 在 Docker 模式仍授予 local 模式能力和可写 Docker socket

**位置**：`deploy/docker-compose.yml:40-60`

默认 `AT_SANDBOX_RUNTIME=docker` 时，`CHOWN/DAC_OVERRIDE/FOWNER/FSETID/KILL/SETUID/SETGID` 不是必需；可写 `/var/run/docker.sock` 本身已接近宿主 root。建议拆分 local/docker compose，或按 runtime 条件化 cap_add，优先 rootless Docker/socket-proxy。

### P3-19 key rotate 在并发删除时返回 500

**位置**：`internal/httpapi/handlers_keys.go:198-201`、`internal/db/keys.go:137-151`

`UpdateKeySecret` 在 key 被并发删除时返回 `db.ErrNotFound`，handler 统一写 500。建议 `errors.Is(err, db.ErrNotFound)` 返回 404。

### P3-20 管理员在用户页重置自己的密码会失败

**位置**：`internal/httpapi/handlers_admin.go:56-62`、`web/app.js:1007-1023`

用户页的重置弹窗只发送 `{password}`；当目标是当前管理员自己时，handler 要求 `current_password`，因此总是返回“当前密码错误”。建议隐藏自己的重置按钮，或在弹窗中加入当前密码并引导使用 `/api/me/password`。

### P3-21 非管理员“清理 7 天前任务”实际删除全部已完成任务

**位置**：`internal/httpapi/handlers_dashboard.go:97-103`、`web/app.js:854`、`web/app.js:866`

非管理员路径调用 `CleanupJobsForUser(user.ID, 0)`，删除所有已完成任务及日志；按钮文案和确认框写的是 7 天前。建议统一使用 7 天 cutoff，或按角色显示不同文案。

### P3-22 关闭注册且无 token 时无法创建首个管理员

**位置**：`internal/httpapi/handlers_auth.go:75-79`

`AT_ALLOW_REGISTER=false` 且 `AT_BOOTSTRAP_TOKEN` 为空时，空用户表也会在 loopback/token 分支之前被拒绝。建议对 `count==0` 始终允许 token/loopback 初始化，只有后续注册才应用关闭策略。

### P3-23 改密撤销 MCP key 未在文档中说明

**位置**：`internal/db/sessions.go:88-91`、`internal/db/users.go:180-186`

密码修改和管理员重置都会删除该用户所有 MCP key，这是安全行为，但现有 README 只说明“会话失效”。建议在 README/账号页明确提示“改密会同时撤销所有 MCP 密钥”。

### P3-24 旧密码登录与改密存在竞态窗口

**位置**：`internal/httpapi/handlers_auth.go:209-239`、`internal/db/sessions.go:76-98`

登录请求先读取旧 hash 并校验，改密事务随后删除所有 session，登录请求再执行 `issueSession` 插入新 session。旧密码可能在轮换后仍然获得有效 session。建议增加 `password_changed_at`/credential version，登录插入时对比版本，或把密码校验和 session 插入放进受锁事务。

## 回归与验证

- `gofmt -l .`：无输出
- `git diff --check`：无输出
- `go build ./...`：通过
- `go vet ./...`：通过
- `go test -race -count=1 -p 1 ./...`：全部通过（auth/config/db/httpapi/iputil/mcp/perm/sandbox）
- 上轮实际容器验证：构建 `ai-terminal:review9`，local 模式通过 MCP 调用 `run_code` 返回 `exit_code: 0` 和 `local-run-code-ok`
- 本轮未修改代码；上述测试结果对应当前工作区状态

## 建议修复顺序

1. P1-1 首管理员初始化：统一要求 token，或把本地初始化改成显式开关，并修正 README/Docker 命令。
2. P1-2 nil Docker：在 `execRaw` 和任务对账入口统一兜底，避免进程崩溃。
3. P1-3 wipe 死循环：先修复循环终止条件，再处理同文件系统 bind mount。
4. P2-2/P2-3 任务配额与 pid：避免单个用户永久占满任务和存储预算。
5. P2-4/P2-12/P2-13 MCP 资源与 session 归属：按用户限流、绑定 session 到 key。
6. P2-9/P2-10 部署与设置：修复代理 Host 和网络设置耦合，避免面板不可用。
7. P2-6/P2-7/P2-8 限流和 session 上限：修正状态机与 429/清理逻辑。
8. 其余 P2/P3：按“可远程触发优先、管理员操作其次、文档/CI 最后”的顺序处理。

## 说明

本项目当前明确采用单沙箱共享模型（README 已说明所有用户共享 `/workspace` 和运行时），因此部分“跨用户读取/修改工作区”的问题属于已知架构边界，本报告不把它们重复列为独立漏洞。P2-1 关注的是会话/任务所有权检查在这套模型下无法提供承诺的隔离，而不是把共享工作区本身当作新问题。

## 处理记录（2026-12-11）

本轮已按报告修复代码，尚未提交 `git commit`。

### P1

- P1-1 已修复：新增 `AT_ALLOW_INSECURE_BOOTSTRAP`（默认 `false`）。空令牌初始化必须显式开启该开关、直连 peer 与客户端地址均为回环，并且不存在 `Forwarded`/`X-Forwarded-*`/`X-Real-IP` 头。README、Compose 和安装脚本改为要求 `AT_BOOTSTRAP_TOKEN`，Docker 快速开始补充 `AT_SANDBOX_RUNTIME=docker`。
- P1-2 已修复：`execRaw` 在 Docker 不可用时返回 `ErrDockerUnavailable`；任务对账、任务存活检查和终止路径增加 Docker 可用性判断与 panic recover；reconciler 持续运行并在每轮重新检查 Docker。
- P1-3 已修复：wipe 每轮统计实际删除数，零进度时返回 `ErrCrossDevice`，不再自旋持锁；跨文件系统条目仍保持跳过语义。现有符号链接 wipe 测试通过。

### P2

- P2-1 部分修复：会话 owner 改为数据库持久化，运行时 `owner` 文件只用于旧数据迁移，沙箱改写该文件不再能接管会话；任务 owner 本来就存储在数据库。`.pid`/`.exit`/`.log` 仍位于共享运行时目录，Docker 内 root 仍可修改，属于共享沙箱的已知边界。
- P2-2 已修复：`.pid` 缺失或损坏时扫描 `/proc` 中引用 `jobs/<id>.sh` 的进程；存在活进程时保持 running，确认无进程后允许完成或终止，`killJob` 支持扫描并终止匹配进程。
- P2-3 已修复：增加每用户 256 MiB 任务存储预算，结合在磁盘上按用户统计实际文件大小和内存预留，避免重启后配额失效。
- P2-4 已修复：MCP 流同时限制全局 64、每 key 8、每用户 8。
- P2-5 已修复：Streamable HTTP 与 SSE 传输上限统一为 16 MiB，工具层继续限制 8 MiB 内容。
- P2-6 已修复：注册改用 `begin/finishCounted` 在 bcrypt 前占用配额，成功注册也消耗窗口预算；增加全局 bcrypt 并发信号量。
- P2-7 已修复：封禁到期时重置失败计数和窗口起点，避免 block 过期后继续拒绝。
- P2-8 已修复：创建会话前删除过期会话，只统计未过期会话；满额返回 `ErrSessionLimit` 并映射为 429。
- P2-9 已修复：CSRF Origin 接受 `r.Host`、`AT_PUBLIC_URL` host 和可信代理的 `X-Forwarded-Host`，并校验 scheme。
- P2-10 已修复：普通设置先独立保存；只有目标网络与当前网络不同才调用 `ApplyNetwork`，网络失败不会回滚无关设置。
- P2-11 已修复：签名 secret 和访问策略增加短时缓存，先检查过期再读取策略；transfer/preview 端点增加每 IP 请求限流。
- P2-12 已修复：MCP 认证失败按 IP + token 前缀计数，成功认证清理该条目，避免 NAT 用户被单个坏 token 锁死。
- P2-13 已修复：维护 `sessionId -> keyID` 绑定，Streamable HTTP 从响应头、SSE 从 endpoint 事件捕获 session；后续 POST/GET/DELETE/message 校验 key，未知或他人 session 返回 404。
- P2-14 已修复：`fs_move` 目标已存在时要求 `fs_write`，避免仅凭 `fs_delete` 覆盖文件。底层 rename 的原子 no-replace 仍受 `os.Root` 能力限制，但权限边界已收紧。
- P2-15 已修复：容器复用检查要求 `runtime/transfers` 子挂载存在、source 匹配且为只读，旧容器会重建。
- P2-16 已修复：归档满额时先淘汰最旧归档，再判断是否仍无法创建；删除失败时保留条目并计入配额。
- P2-17 已修复：会话记录 `lastUsed`，空闲超过 sandbox idle 窗口后允许回收容器；孤儿清理前通过 pid、generation、cmdline 和 FIFO fd 校验 shell 是否仍存活，无法确认时跳过。
- P2-18 已修复：README Docker 快速开始、源码启动、Compose 和 install 脚本均要求初始化令牌并区分 Docker/local 运行时。

### P3

- P3-1 已修复：entrypoint 在 root chmod/chown 前拒绝 `transfers`、`tmp`、`dbdir` 符号链接。
- P3-2 已修复：审计截断按 UTF-8 rune 边界，不再按换行截断内容。
- P3-3 已修复：`fs_edit` 写回后恢复原文件权限和属主。
- P3-4 已修复：`fs_read` 读完重新 stat，按最终大小计算 `truncated`。
- P3-5 已修复：搜索只按实际读取字节计费，增加所有遍历条目上限，避免当前文件双计。
- P3-6 已修复：会话脚本的 `pid_alive` 校验 cmdline 或 FIFO fd，防止 PID 复用误判。
- P3-7 已修复：`toolError` 不再用 action 子串判断 not found，仅按错误类型映射；job_status 保留“job not found”提示并记录真实错误。
- P3-8 已修复：Reset/网络变更下沉到 `Manager.LockAdminOps`，HTTP 与 MCP 共用同一串行化锁。
- P3-9 已修复：HTTP reset/network 的 `settingsMu` 改为 `defer Unlock`。
- P3-10 已修复：网络操作错误只记录 `slog`，对外返回通用错误。
- P3-11 已修复：legacy 探测改为有界 JSON token 扫描，不再在请求体中搜索子串。
- P3-12 已修复：上传 IP 计数只清理零值条目，不再整体重置计数表。
- P3-13 已修复：监听失败通过 channel 传回 main 并以非零状态退出；`ErrServerClosed` 仍视为正常。
- P3-14 已修复：关闭时先调用 MCP Shutdown 关闭 SSE/Streamable session，再执行 HTTP Shutdown。
- P3-15 已修复：`install.sh` 在 mkdir 前拒绝位于敏感根目录内的数据路径。
- P3-16 已修复：不为已有目录添加 world 权限；local 数据目录默认改为 0710，entrypoint 同步调整。
- P3-17 已修复：PR 使用只读构建 job，push job 才授予 `packages: write`；Docker 与 CI workflow 的 action 固定到 commit SHA。
- P3-18 部分修复：Compose 移除 Docker 模式不需要的 cap_add；可写 Docker socket 仍是控制进程的既有信任边界，彻底收敛需要 rootless Docker 或 socket-proxy。
- P3-19 已修复：key rotate 遇到并发删除返回 404。
- P3-20 已修复：用户页不再显示自己的重置密码按钮，并提示到账号页修改。
- P3-21 已修复：非管理员清理也使用 7 天 cutoff，与按钮文案一致。
- P3-22 已修复：首个管理员不再因关闭注册被提前拒绝，仍按 token/显式回环初始化规则处理。
- P3-23 已修复：README 明确改密会撤销全部登录会话和 MCP 密钥。
- P3-24 已修复：登录插入会话时校验密码哈希，密码在 bcrypt 后被并发修改则拒绝旧密码登录；新增 `ErrCredentialChanged` 和数据库测试。

### 回归验证

- `gofmt -l .`：无输出
- `git diff --check`：无输出
- `go build ./...`：通过
- `go vet ./...`：通过
- `go test -race -count=1 -p 1 ./...`：全部通过（auth/config/db/httpapi/iputil/mcp/perm/sandbox）
- 新增回归测试：首管理员安全开关、登录封禁到期、注册成功消耗配额、并发 MCP 流配额、DB session owner 覆盖可写 owner 文件、过期密码哈希拒绝登录、代理 Origin 接受配置域名。
- `docker build -t ai-terminal:review10 .`：通过
- 容器冒烟验证（local 镜像，端口 18082）：无令牌注册返回 403 `bootstrap token required`；携带正确令牌注册返回 201，首个用户角色为 `admin`
