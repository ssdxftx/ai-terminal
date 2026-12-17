# 代码审查报告（Round 18）

- 审查日期：2026-12-13
- 审查对象：当前工作区（HEAD `a30254c` + Round 13-17 未提交修复）
- 审查范围：全部 Go 源码、测试、Web 前端、Docker/Compose、安装脚本、CI、README
- 审查方式：逐文件阅读、跨包调用链核对、对照 Round 13-17 已修复项、核对 mcp-go v1.7.0 实际行为、运行完整 race 测试
- 本轮是否修改代码：否

## 结论

- 未发现 P0/P1。
- 发现 7 个 P2、59 个 P3。
- Round 13-17 的主干修复仍然有效，未发现直接回退；但以下修复不完整或出现回归：
  - entrypoint 对 local 模式 `/root/*` 的拒绝出现回归。
  - MCP 工具过滤在权限拒绝路径上绕过了限流和审计。
  - jobs 配额恢复只清理非法文件名，合法命名的孤儿文件仍可短期阻断全部后台任务。
  - 密码修改、管理员重置和删除用户仍未取消该用户的 MCP 流。

## 验证记录

- `go test -race -count=1 -p 1 ./...`：通过。
- `go test -race -count=50 -run 'TestLocalBackgroundJob$|TestLocalBackgroundJobCleansBackgroundChildren$' ./internal/sandbox`：通过。
- `go vet ./...`、`gofmt -l .`、`git diff --check`：通过。
- `node --check web/app.js`、`sh -n deploy/entrypoint.sh`、`bash -n deploy/install.sh`：通过。
- 未执行真实 Docker 构建、Alpine 镜像扫描和外部网络查询；镜像生命周期结论按当前日期和固定版本判断。

---

## P2 问题

### P2-1 GET /mcp 监听流会在约 30 秒后被读截止时间终止

位置：

- `internal/httpapi/server.go:511`：`GET /mcp` 使用 `streamGuard(..., sseWriteIdleTimeout)`。
- `internal/httpapi/server.go:551-556`：`setResponseDeadlines` 对 `/mcp` 前缀设置 30 秒读截止时间和 70 分钟写截止时间。
- `internal/httpapi/server.go:160-168`：`streamGuard` 对 GET /mcp 再设置 90 秒空闲写截止时间。
- `internal/mcp/server.go:90-96`：Streamable HTTP server 未配置心跳；只有 legacy SSE 配置了 25 秒 keepalive。
- mcp-go v1.7.0 `server/streamable_http.go:1246-1455`：`handleGet` 在 `ctx.Done()` 时退出。

问题：

`GET /mcp` 是 Streamable HTTP 的服务端到客户端监听流。Go HTTP 服务对无 body 请求会启动后台读；`setResponseDeadlines` 把底层连接读截止时间设为 30 秒后，后台读超时会取消请求 context，mcp-go 的 `handleGet` 随即退出。即使修掉读截止时间，90 秒空闲写截止时间仍会在下一次写服务端消息时失败，因为 Streamable HTTP 没有心跳。

触发条件：

- 客户端打开 `GET /mcp` 并保持空闲超过 30 秒。
- 客户端空闲超过 90 秒后，服务端尝试发送通知、sampling 或 elicitation 消息。

影响：

- Streamable HTTP 监听流周期性断开，断流期间的服务端消息丢失。
- 依赖该传输的客户端会反复重连，表现为协议兼容性和可用性缺陷。

建议：

- 对 `GET /mcp` 不设置读截止时间，或认证后清除读截止时间；只对 POST/DELETE 保留请求读截止时间。
- 为 Streamable HTTP 配置心跳，或对 GET /mcp 不应用 90 秒空闲写截止时间。
- 增加空闲超过 30 秒和 90 秒仍能收到后续通知的回归测试。

### P2-2 无权限 MCP 工具调用绕过限流和审计，并可放大 SQLite 查询

位置：

- `internal/mcp/server.go:174-196`：`toolFilter` 在检查权限位前无条件调用 `keyIsAdminNow`。
- `internal/mcp/server.go:200-206`：`keyIsAdminNow` 每次都执行 `GetUserByID`。
- `internal/mcp/server.go:242-267`：`allowToolCall` 和 `AddAudit` 只在 `wrap` 内执行。
- `internal/mcp/server.go:270-309`：工具调用限流只覆盖进入 `wrap` 的调用。
- mcp-go v1.7.0 `server/server.go:2311-2317`：`tools/call` 在 `passesToolFilters` 拒绝后直接返回 `tool not found`，不会进入 handler。

问题：

`toolFilter` 对每个 `tools/list` 和 `tools/call` 都先查一次用户角色，然后才判断权限位。无权限工具调用会被过滤器拒绝，不进入 `wrap`，因此：

- 不消耗每 Key 240 次/分钟的 `maxToolCallsPerMinute`。
- 不写 `mcp.<tool>` 审计日志。
- 仍然触发 `mcpAuth` 的 Key 查询和 `keyIsAdminNow` 的用户查询。

触发条件：

- 任意已登录用户创建一个零权限 Key，或只包含无关权限的 Key。
- 高频发送 `tools/list`，或对无权限工具发送 `tools/call`。
- `mcpBodyGuard` 只限制并发，不限制每分钟请求数。

影响：

- SQLite 单连接被持续查询，拖慢面板、登录和其他 MCP 用户。
- 权限拒绝尝试没有审计，安全监控出现盲区。
- 攻击者不需要任何实际工具权限即可放大控制面负载。

建议：

- 先计算工具权限位，只有 `container_reset` 需要管理员判断时才查询角色。
- 在 MCP 传输层增加覆盖 `tools/list`、被拒绝的 `tools/call` 和所有 MCP 请求的按用户/Key 限流。
- 对过滤器拒绝的工具调用写审计日志。
- 如需实时角色，使用短 TTL 缓存并在角色变更时失效，避免每次请求查询数据库。

### P2-3 MCP 审计 map 预分配容量不受预算限制，可被大参数集合放大内存

位置：

- `internal/mcp/server.go:371-389`：`auditSummary` 设置 `budget := 64`。
- `internal/mcp/server.go:391-399`：`sanitizeAuditMap` 执行 `make(map[string]any, len(args))`。
- `internal/mcp/server.go:420-421`：嵌套 map 同样进入 `sanitizeAuditMap`。
- `internal/mcp/server.go:57-60`：MCP body 上限为 16 MiB。

问题：

`budget` 只限制写入 sanitized map 的条目数，但 `make(map[string]any, len(args))` 会按攻击者提供的 Key 数量立即分配哈希桶。一个 16 MiB 的 `arguments` 对象可以包含上百万个短 Key；循环在 64 个值后 `break`，但预分配已经完成。嵌套 map 会重复触发同样分配。

触发条件：

- 使用任意具备一个工具权限的 Key，例如 `container_status`。
- 在 `arguments` 中放入大量唯一 Key，或把大对象放在嵌套字段中。
- 同一 Key 可并发 4 个请求，全局可并发 16 个。

影响：

- 控制进程内存快速上涨，低内存部署下少量请求即可 OOM。
- OOM 会中断面板、MCP 流和后台任务。

建议：

- 将 map 初始容量限制为 `min(len(args), budget)` 或固定小值。
- 在分配前限制参数 Key 数量，超限只记录固定占位符。
- 对嵌套 map 同样限制容量和深度。
- 增加“十万级 Key 参数不得产生同阶额外分配”的回归测试。

### P2-4 entrypoint 对 local 模式 `/root/*` 的拒绝出现回归

位置：

- `deploy/entrypoint.sh:69-73`：精确路径列表仍包含 `/root`。
- `deploy/entrypoint.sh:74-78`：内部路径列表不包含 `/root`。
- `deploy/entrypoint.sh:100-104`：`safe_path` 对数据、工作区、运行时和数据库路径求值。
- `deploy/entrypoint.sh:119-161`：local 模式在启动 Go 进程前执行 `chown`/`chmod` 和递归 `find`。
- `internal/config/config.go:290-307`：local 模式拒绝 `/root` 及其子目录。

问题：

`entrypoint.sh` 现在只拒绝 `/root` 本身，`/root/<any>` 会通过 `safe_path`。在 `AT_SANDBOX_RUNTIME=local` 时，脚本会先对 `$data`、`$workspace`、`$runtime_dir` 执行 `chown root:sandbox`、`chmod` 和递归 `chown`，然后才启动 Go 进程。Go 的 `/root` 拒绝发生在之后，此时宿主 bind mount 上的属主和权限已经被修改且不可回滚。

触发条件：

- local 模式把 `AT_DATA_DIR`、`AT_SANDBOX_WORKSPACE`、`AT_RUNTIME_DIR` 或 `AT_DB_PATH` 设为 `/root/...`。
- 例如误配为 `/root/.ssh`、`/root/.config` 或 `/root/data`。

影响：

- 宿主 root 家目录下的文件可能被改为 `sandbox` 属主或放开组权限。
- 这是对既有防御的明确回归，属于持久性破坏和潜在信息暴露。

建议：

- 恢复 `/root` 的内部路径拒绝；如需 Docker 模式使用 `/root/*`，按 `runtime` 变量区分。
- 或在任何 `chown`/`chmod` 前完成与 `config.Load` 等价的路径校验。
- 增加 shell 回归用例：local 模式下 `AT_DATA_DIR=/root/.ssh` 必须在 chown 前失败。

### P2-5 Alpine 3.20 已 EOL，且固定在不含后续安全补丁的 3.20.3

位置：

- `Dockerfile:9`：`FROM alpine:3.20.3`。
- `images/alpine.Dockerfile:1`：`FROM alpine:3.20.3`。
- `Dockerfile:11-33`、`images/alpine.Dockerfile:3-21`：`apk add` 未固定版本。

问题：

Alpine 3.20 分支发布于 2024-05-22，官方支持到 2026-04-01；当前日期为 2026-12，分支已 EOL。项目固定在 3.20.3，缺少 3.20.4 之后的累积安全修复。控制进程镜像和 Docker 沙箱镜像都受影响，沙箱内包含 `git`、`nodejs`、`python3`、`openssl` 等软件，AI 会在其中执行任意命令。

触发条件：

- 任意一次 `docker build` 都会拉取 3.20.3 的冻结层。
- 使用 `ai-terminal-sandbox:alpine` 时，沙箱系统工具停留在 2024 年版本。

影响：

- EOL 分支不再常规接收修复，已知漏洞无法通过重建获得补丁。
- CI 的 govulncheck 只覆盖 Go 依赖，不覆盖镜像内 apk 包。

建议：

- 迁移到仍受支持的 Alpine 分支，并固定到该分支最新补丁或 digest。
- 在 CI 中加入镜像漏洞扫描或 SBOM。
- 保留 `deploy/install.sh` 的 `--pull`，并让 CI 构建也显式拉取基础镜像。

### P2-6 `iputil.ClientIP` 在多值 X-Forwarded-For 或可信网段覆盖客户端时返回伪造地址

位置：

- `internal/iputil/proxy.go:92`：只读取 `Header.Get("X-Forwarded-For")` 的第一个值。
- `internal/iputil/proxy.go:93-98`：无上限地拆分并解析全部条目。
- `internal/iputil/proxy.go:99-104`：从右向左跳过所有可信地址，返回第一个不可信地址。

问题：

算法假设“最右侧追加的地址一定是真实客户端，并且真实客户端不在可信代理网段内”。以下情况不成立：

1. 可信网段与客户端网段重叠。例如 `AT_TRUSTED_PROXIES=10.0.0.0/8`，真实客户端是 `10.5.0.9`，代理是 `10.1.2.3`。客户端发送 `X-Forwarded-For: 1.2.3.4`，代理追加真实地址后形成 `1.2.3.4, 10.5.0.9`；右向左扫描把 `10.5.0.9` 当作另一个可信代理跳过，最终返回攻击者预置的 `1.2.3.4`。
2. 代理使用 `Header.Add` 追加而不是逗号拼接。`Header.Get` 只返回第一个 XFF 值，代理追加的真实地址被忽略，攻击者第一个值直接生效。
3. 超长 XFF 头被完整拆分和解析，增加每请求 CPU 和内存消耗。

触发条件：

- 可信代理 CIDR 覆盖真实客户端网段。
- 或反向代理以多个 `X-Forwarded-For` 头追加真实地址。
- 攻击者每次伪造不同 XFF。

影响：

- 绕过按 IP 的登录、注册和 MCP 认证失败限流。
- 污染审计日志中的来源 IP。
- 不直接绕过密码或 Key 校验，但显著削弱暴力破解防护和审计可信度。

建议：

- 使用 `Header.Values` 合并全部 XFF 值，或要求代理覆盖为单值头。
- 从右向左解析，遇到第一个不可信地址立即返回，不要先构建完整 chain。
- 限制 XFF 条目数和总长度。
- 文档明确可信代理 CIDR 不得覆盖真实客户端网段。
- 增加“可信网段包含客户端”和“多值 XFF”回归测试。

### P2-7 合法命名的孤儿 job 文件仍可在清理周期前阻断全部后台任务

位置：

- `internal/sandbox/jobs.go:219-220`：`jobsStorageUsage` 超过 `maxRuntimeScanEntries` 返回 `ErrUsageScanTruncated`。
- `internal/sandbox/jobs.go:262-276`：`reserveJobStorage` 截断时调用 `cleanupJobDir(ctx, true)` 后重试。
- `internal/sandbox/jobs.go:1096-1098`：`cleanupInvalidJobEntries` 对 `validJobFileName` 的条目直接跳过。
- `internal/sandbox/jobs.go:1107-1171`：真正删除“合法命名但无 DB 行”的 `cleanupOrphanJobFiles` 只在 `cleanupJobs` 末尾调用。
- `internal/sandbox/jobs.go:717`：周期清理为 6 小时。

问题：

Round 17 P2-4 的即时强制清理只处理非法文件名和目录。攻击者可以在 `jobs/` 下创建约 10 万个合法命名（`^[A-Za-z0-9_-]{1,64}\.(sh|log|exit|pid)$`）但不属于任何 DB 任务的空文件。`jobsStorageUsage` 仍会截断，`cleanupJobDir(force)` 不会删除这些文件，重试后仍截断，于是所有用户的 `exec_background` 被拒绝，直到 6 小时周期清理。

触发条件：

- 拥有 `exec` 权限的用户在 `jobs/` 创建至少 `maxRuntimeScanEntries` 个合法命名文件。
- Docker 内 `/run/ai-terminal/jobs` 可写；local 模式该目录对 sandbox 组可写。

影响：

- 共享 runtime 的任务启动 DoS，窗口可达数小时。
- 攻击者可反复补充文件维持拒绝状态。

建议：

- 在 `reserveJobStorage` 的截断恢复路径中，先 `ListJobIDs` 收集已知 id，再删除“合法命名但不在已知集合”的文件。
- 注意不能在持有 `jobStorageMu` 时调用 `releaseJobStorage`，可先收集 id 再在锁外释放。
- 或对 `jobs/` 增加全局条目数配额，并区分 per-user 桶。
- 扫描时对合法孤儿条目也计数并触发清理。

---

## P3 问题

### sandbox

| 编号 | 位置 | 问题 | 建议 |
| --- | --- | --- | --- |
| P3-1 | `internal/sandbox/session.go:1439-1523`、`1562-1633` | 任意 `exec` 用户对不存在的 `session_id` 调用 `session_close`，会在无 owner、无 runtime 目录时继续 `killSession`，因 pid 文件缺失触发完整 `/proc` 扫描。`job_status` 中反复改写 `.pid` 可绕过 `jobPIDMatches` 的 2 秒缓存。 | 无 owner 且 runtime 目录不存在时直接返回成功；为 housekeeping `execRaw` 增加独立信号量；`jobPIDMatches` 缓存键改为仅 `id` 或限制同一 id 的扫描频率。 |
| P3-2 | `internal/sandbox/session.go:1450-1465` | `closeOrphanSession` 在持有 `sessInitMu` 时调用 `CloseSession`；`CloseSession` 可能执行多次 5 秒 exec 和 10 秒扫描，最长约 15 秒，阻塞所有会话创建。 | 在该分支释放 `sessInitMu` 后再调用 `CloseSession`。 |
| P3-3 | `internal/sandbox/session.go:1178-1229`、`internal/sandbox/files.go:659-665` | `CleanupOrphanSessions` 对每个 junk 条目调用 `removeAllContext`，每次重新读取 `/proc/self/mountinfo`；大量旧非法条目会形成 O(n) 次 mountinfo 读取。 | 一次性读取 mounts 并传入删除函数，或对 junk 删除做批量/限速。 |
| P3-4 | `internal/sandbox/jobs.go:1018-1022`、`1173-1221` | 普通用户调用 `CleanupJobsForUser` 时，`cleanupJobs` 末尾仍执行全局 `cleanupOrphanJobFiles`，与“只清理自己的任务”语义不符，也可被反复触发全局扫描。 | `userID != 0` 时跳过全局孤儿清理，或仅在管理员/后台周期任务执行。 |
| P3-5 | `internal/sandbox/secure.go:439` | `writeFileAtomic` 使用 `context.Background()` 调用 `reserveWorkspaceWrite`；上传请求取消后配额扫描仍无法取消，`WorkspaceUsage` 的 ctx 检查不会触发。 | 把调用方 ctx 传入 `writeFileAtomic`/`reserveWorkspaceWrite`，或至少使用短超时 context。 |
| P3-6 | `internal/sandbox/session.go:463-484`、`548-607` | 命令超时、输出溢出或 FIFO 写失败时，`.status-<token>` 临时文件不会执行 payload 末尾的 `rm -f`；`cleanupStaleRuntimeTemps` 只清理 `.at-write-*`/`.at-runtime-*`。 | 把 `.status-*` 纳入清理前缀，或在提前返回路径主动删除。 |
| P3-7 | `internal/sandbox/session.go:837-893`、`481-484` | `writeFIFO` 部分写入后杀会话，FIFO 中残留字节可能被下一次 shell 当作命令执行。 | 写失败并杀会话后重建 FIFO，或新 shell 启动前清空 FIFO。 |
| P3-8 | `internal/sandbox/session.go:506-530` | `ExecSession` 用预打开 fd 读取 `out`；若 `out` 被 rename 替换而非 truncate，旧 fd 仍指向旧 inode，控制进程读不到新输出，直到命令超时。 | 周期性比较 inode 并重新打开，或把 `out` 放到不可被 sandbox 替换的私有目录。 |
| P3-9 | `internal/sandbox/jobs.go:895-916` | `killJob` 命中 pid 后直接按 pid/进程组杀，杀脚本不再校验 cmdline/env；校验与 kill 之间存在 TOCTOU，pid 复用可能误杀无关进程组。 | 在杀脚本中复用 `jobPIDMatches` 的 cmdline/env 校验后再发信号。 |
| P3-10 | `internal/sandbox/session.go:500,553,563,591,598` | 超时/溢出路径同步调用 `killSession(context.Background())`，内部可能执行 5 秒 exec 和 10 秒扫描，请求 goroutine 最长额外阻塞约 15 秒。 | 先返回结果，把 kill 放到受控并发的后台 goroutine，或使用更短超时。 |
| P3-11 | `internal/sandbox/jobs.go:81-91,148-152` | `StartBackground` 在持有 `lifecycle.RLock` 时执行最长 30 秒的 `execRaw` 启动；Docker 慢或卡住时，Reset/网络切换会被阻塞。 | 缩小临界区，或对 launch 使用更短超时。 |
| P3-12 | `internal/sandbox/jobs.go:566-572`、`internal/sandbox/files.go:435-453` | `finalizeJob` 在请求路径中执行 `enforceWorkspaceQuota`，可能遍历大工作区最长 15 秒，阻塞 `job_status`/任务列表。 | 把配额检查放到后台，或使用缓存用量和短超时。 |
| P3-13 | `internal/sandbox/manager.go:1008-1045` | `resetRuntimeState` 在持有 `sessInitMu` 时递归删除 `sessions/`、`jobs/`；攻击者塞入大量文件后，重置期间新会话创建被阻塞。 | 把递归删除移出 `sessInitMu`，或使用 per-dir 锁/批量删除。 |
| P3-14 | `internal/sandbox/files.go:290-303,350-393` | `WorkspaceUsage` 会把并发写入中的 `.at-write-*` 临时文件计入用量，而预留仍在 `quotaReserved`，同一份数据可能被计两次。 | 扫描时忽略所有 `.at-write-*`，或在预留计算中排除在途临时文件。 |
| P3-15 | `internal/sandbox/archive.go:191-199` | 归档头大小估算为“名称长度 + 160 字节”，对超长路径和 PAX 扩展头偏小；未压缩上限可能被略微突破。 | 对超过 100/255 字节的名称使用更保守的头估算，或在写完后按未压缩字节重新校验。 |
| P3-16 | `internal/sandbox/path_linux.go:16`、`internal/sandbox/secure.go:323-348`、`internal/sandbox/session.go:847` | `writeRuntime` 已拒绝符号链接父目录，但 `readRuntimeLimit`、`openRegularFile`、`writeFIFO` 仍会跟随 `sessions/<id>` 中间目录的符号链接；共享 runtime 中可重定向控制文件。 | 对 runtime 内所有控制文件读写统一使用 `RESOLVE_NO_SYMLINKS`，或逐级 `O_NOFOLLOW` 打开父目录。 |

### httpapi 与 Web

| 编号 | 位置 | 问题 | 建议 |
| --- | --- | --- | --- |
| P3-17 | `internal/httpapi/server.go:958-965` | `bindMCPSession` 返回 false 时 writer 只是不设置 `bound`，响应头或 SSE endpoint 已经把 session id 发给客户端；客户端下一次请求会得到 404。 | 写响应头前判断绑定结果，失败时返回 503/429 或拒绝该流，至少记录审计。 |
| P3-18 | `internal/httpapi/handlers_account.go:79-97`、`handlers_admin.go:139-150,172-203`、`server.go:219-231` | 密码修改、管理员重置密码和删除用户会删除 `mcp_keys`，但没有调用 `closeKeyStreams`；已有 `/sse` 流和在途工具调用不会取消。 | 删除/重置前取出该用户的 key id 列表并逐个取消流，或在 manager 层提供按用户取消入口。 |
| P3-19 | `internal/httpapi/handlers_account.go:46-51,93-97` | 改密流程在哈希完成后仍持有全局 bcrypt 槽，直到 `CloseUserSessions` 结束，最长 10 秒；4 个并发改密可阻塞登录/注册。 | 在 `HashPassword` 后立即 `releaseBcrypt()`，再执行数据库和清理逻辑。 |
| P3-20 | `internal/httpapi/server.go:766-772` | `mcpAuth` 把 `GetKeyByHash` 的任意错误都当作无效 Key，返回 401 并计入失败限流；数据库瞬时错误会误封合法 IP。 | 区分 `db.ErrNotFound` 与其他错误；前者 401 并计数，后者 503 且不计数。 |
| P3-21 | `internal/httpapi/handlers_dashboard.go:24-25,127-131` | `handleDashboard` 静默忽略任务和密钥查询错误；`handleJobs` 查询失败时日志和响应都写 “cleanup failed”。 | 显式处理错误并修正文案。 |
| P3-22 | `internal/httpapi/handlers_transfer.go:106,137` | Go 的 `GET` 路由同时匹配 `HEAD`；`io.Copy` 对 HEAD 仍会从磁盘读取整个文件，写入被 `net/http` 丢弃。 | HEAD 请求设置头后直接返回，跳过 `io.Copy`。 |
| P3-23 | `internal/httpapi/handlers_transfer.go:325-328` | `handlePreviewSiteRedirect` 不校验 token 就 302，任意垃圾 token 先得到重定向，再在第二跳得到 403，并消耗预览限流预算。 | 重定向前先 `VerifySite`，无效直接 403。 |
| P3-24 | `internal/httpapi/server.go:819-849` | `mcpSessionID` 对非 legacy 路径也接受 query session id，但 mcp-go Streamable HTTP 只读 `Mcp-Session-Id` 头；guard 与传输层读取来源不一致。 | 非 legacy 路径只接受 header，或进入 mcp-go 前把 query 归一化写入请求头。 |
| P3-25 | `web/app.js:1123-1171` | 审计日志“加载更多”用 `lastPageCount >= 100` 推断，恰好 100 条且无更多时会显示空页按钮。 | `/api/audit` 返回 `has_more`/`next_before_id`，前端复用用户分页模式。 |
| P3-26 | `web/app.js:1054-1063` | 管理员修改自己的角色后，前端不更新 `state.isAdmin`，侧边栏继续显示管理员导航，点击后得到 403。 | 若修改的是当前用户，成功后更新 `state.user.role`/`state.isAdmin` 或刷新页面。 |

### MCP、认证与数据库

| 编号 | 位置 | 问题 | 建议 |
| --- | --- | --- | --- |
| P3-27 | `internal/mcp/server.go:412-421` | 审计脱敏只匹配 `content`、`old_string`、`new_string`、`command`、`code`、`password`、`token`、`secret`；`env`、`headers`、`api_key`、`cookie`、`authorization` 等嵌套敏感字段会原样写入审计。 | 改为按工具白名单只审计允许的参数 Key，或使用大小写不敏感的敏感词匹配并递归脱敏。 |
| P3-28 | `internal/mcp/server.go:265` | `AddAudit(nil, &key.ID, ...)` 只记录 Key ID，不记录 `key.UserID`；Key 删除或轮换后审计无法归因到账号。 | 同时记录 `user_id`，并保存 Key 名称或前缀快照。 |
| P3-29 | `internal/mcp/server.go:265`、`internal/db/audit.go:20-26` | 审计写入错误被 `_ =` 静默忽略；数据库锁、磁盘满或关闭时安全事件丢失。 | 至少记录日志和指标；安全关键事件增加有限重试或本地缓冲。 |
| P3-30 | `internal/mcp/server.go:57-60`、`internal/mcp/tools.go:349-377` | MCP body 上限 16 MiB，sandbox 允许 8 MiB 写入；8 MiB 内容若由大量引号、反斜杠或控制字符组成，JSON 转义后可能超过 16 MiB，合法写入在 MCP 层被 413 拒绝。 | 提高 body 上限并保留余量，或降低单字段上限；对高转义内容考虑 base64。 |
| P3-31 | `internal/mcp/legacy.go:145-184` | 无会话批处理按顺序执行；达到 2 分钟总超时或 16 MiB 响应上限时返回 504/413，但之前的写入/删除/命令已经执行，客户端重试可能重复副作用。 | 返回逐条结果和部分成功标记，或限制批处理为只读工具，文档明确不可盲目重试。 |
| P3-32 | `internal/mcp/server.go:270-309` | 工具限流按 Key 分桶；单用户最多 20 个 Key，轮换或多 Key 可放大配额；`maxRateWindows` 满时会淘汰最旧窗口，可能重置活跃计数。 | 增加按 `user_id` 的独立桶，使用 TTL 清理过期窗口，避免淘汰活跃窗口。 |
| P3-33 | `internal/mcp/server.go:76-79,146-151` | `mcp.New` 和 `clientIP` 在 nil 可信代理时默认信任回环；nil 的语义应表示“不信任任何代理”。当前入口传入配置对象，默认部署不触发，但测试或未来重构可能误用。 | nil 时使用空信任集合，需要回环信任时由调用方显式传入。 |
| P3-34 | `internal/mcp/legacy.go:44-67,240-296` | Legacy 兼容探测只读取 64 KiB；超大请求的 `method` 位于探测范围之后时，可能被错误路由到 Streamable HTTP。 | 使用流式 JSON 解析查找顶层 `method`，或依据协议版本和 Content-Type 做更确定的传输选择。 |
| P3-35 | `internal/db/db.go:18-75` | 数据库打开前 `Lstat` 检查，随后 `sql.Open`、`Ping` 和 `os.Chmod(path)`；检查与打开/chmod 之间没有持有目录 fd，目录可写时存在符号链接 TOCTOU。 | 使用 `openat2` + `O_NOFOLLOW` 打开数据库目录和文件，对已打开 fd 执行 `fstat` 和 `fchmod`。 |
| P3-36 | `internal/db/users.go:190-211` | `UpdateUserAtomic` 不校验 role 只能是 `admin`/`user`；其他 role 字符串走无条件 UPDATE，数据库层无法防止误传无效角色。 | 在数据库层校验 role 枚举。 |
| P3-37 | `internal/db/users.go:245-281` | `DeleteUserAtomic` 的最后管理员判断是独立 SELECT，DELETE 本身没有条件保护；单进程由 `adminMu` 串行化，多进程并发时保护语义不完整。 | 将最后管理员条件合并进 DELETE 并检查 `RowsAffected`，增加并发测试。 |
| P3-38 | `internal/db/db.go:38`、`sessions.go:39,116`、`users.go:177,246`、`jobs.go:226` | 读后写事务使用 deferred `BEGIN`；WAL 下多进程并发写可能返回 `SQLITE_BUSY_SNAPSHOT`，`busy_timeout` 不能解决快照过期。 | 对写事务使用 `BEGIN IMMEDIATE`（如 `_txlock=immediate`）或显式重试。 |
| P3-39 | `internal/db/*.go` | 数据库层普遍不接受 context，请求取消后仍会等待锁或 `busy_timeout`；SQLite 单连接下慢查询会阻塞后续请求。 | 提供 `...Context` 版本，使用 `ExecContext`/`QueryContext`/`BeginTx`。 |
| P3-40 | `internal/db/db.go:157-164`、`users.go:30-33`、`sessions.go:170-184`、`jobs.go:169-173` | 关键查询缺少索引：`users(role)`、`session_owners(user_id)`、`jobs(user_id, status)`；用户或会话增长后会全表扫描。 | 增加索引并用 `EXPLAIN QUERY PLAN` 验证。 |
| P3-41 | `internal/db/jobs.go:30-33` | 后台任务命令明文保存，并返回给面板/MCP；命令中包含 token、密码或私有 URL 时会长期保留在数据库和备份中。 | 对命令脱敏或只保存摘要，至少提供保留期限和文档说明。 |
| P3-42 | `internal/db/sessions.go:62-70` | `CreateSessionForPassword` 在用户已删除时查询 `password_hash` 得到 `sql.ErrNoRows`，未区分，直接返回 `ErrSessionLimit`；登录可能显示“会话过多”。 | 将 `sql.ErrNoRows` 映射为 `ErrCredentialChanged` 或 `ErrNotFound`。 |
| P3-43 | `internal/auth/auth.go:78-84,134-139` | `randomBytes(n)` 直接 `make([]byte, n)`；导出函数 `RandomID` 传入负数会 panic。 | 校验 `n >= 0`，非法时返回错误，并增加边界测试。 |
| P3-44 | `internal/db/db.go:85-183` | 迁移没有 `user_version` 或迁移版本表；`users.role`、`jobs.status`、`mcp_keys.permissions` 没有 CHECK 约束，`jobs`/`session_owners` 没有外键。 | 引入版本化迁移；在兼容前提下增加 CHECK 约束，评估外键或定期清理。 |
| P3-45 | `internal/db/jobs.go:261-295` | `ListJobIDs`/`ListJobIDsForUser` 一次返回全部任务 ID；每次任务存储统计和清理都会加载完整列表，规模增长后内存和扫描成本线性上升。 | 使用 SQL 聚合或迭代器，或按 `created_at` 分页。 |

### 配置、部署与 CI

| 编号 | 位置 | 问题 | 建议 |
| --- | --- | --- | --- |
| P3-46 | `cmd/server/main.go:188-245` | local 模式 Docker/Podman socket 探测使用控制进程 UID 构造 `/run/user/<uid>`；`sandboxDockerSocketAccess` 接收 sandbox UID，却调用无参 `dockerSocketPaths()`，漏掉 sandbox 用户的 rootless socket。 | 将 `dockerSocketPaths` 参数化，或在 `sandboxDockerSocketAccess` 内追加 `/run/user/<sandboxUid>/...`。 |
| P3-47 | `internal/config/config.go:551-558`、`deploy/entrypoint.sh:81-85`、`deploy/install.sh:55-62` | `AT_ALLOW_TMP_DATA` 在 config 中接受 `1`、`true`、`yes`，entrypoint 和 install 只接受 `1`；README 用布尔描述。 | 统一解析逻辑，或统一只接受 `1` 并更新 README。 |
| P3-48 | `deploy/docker-compose.yml:16-41` | Compose 未透传 `AT_ALLOW_REGISTER`、`AT_LOGIN_*`、`AT_SESSION_TTL`、`AT_ALLOW_INSECURE_BOOTSTRAP`、`AT_DB_PATH` 等变量；README 的配置表在 Compose 路径下不成立。 | 在 `environment` 中补充这些变量，或在 README 明确 Compose 模式需改 compose 文件。 |
| P3-49 | `deploy/docker-compose.yml:14-15,34` | Compose 默认只信任回环代理，但端口发布后容器看到的来源是 Docker 网关；宿主机反向代理部署时所有客户端共享一个限流/审计 IP。 | 在默认值或 README 中给出代理网段示例，或让代理容器同网络并配置对应 CIDR。 |
| P3-50 | `.github/workflows/ci.yml:23-24` | CI 使用 `go test -race ./...`，缺少 `-count=1`、`-p 1` 和 `timeout-minutes`；本地基线使用 `-p 1`，CI 可能争用共享资源或挂起。 | 改为 `go test -race -count=1 -p 1 ./...`，并为 job 设置超时。 |
| P3-51 | `Dockerfile:1,9`、`images/*.Dockerfile`、`.github/workflows/docker.yml:55-65,107-117`、`deploy/install.sh:74` | 基础镜像按 tag 而非 digest；apk/apt 未固定版本；CI 构建未设置 `pull: true`、provenance/SBOM；compose 构建未 `--pull`。 | 固定 digest；CI 增加 `pull`、provenance/SBOM；文档记录包版本策略。 |
| P3-52 | `Dockerfile:51-52`、`deploy/docker-compose.yml:58-62` | 健康检查硬编码 `127.0.0.1:8080`；通过 `AT_LISTEN_ADDR` 改端口或监听地址后容器会被标记 unhealthy。 | 健康检查读取 `AT_LISTEN_ADDR`，或文档禁止修改端口。 |
| P3-53 | `deploy/docker-compose.yml:14-15` | 默认端口绑定 `0.0.0.0`，高权限面板直接暴露到所有网卡；README 虽建议反向代理，但默认值未偏向安全。 | 默认改为 `127.0.0.1:${AT_PORT:-8080}:8080`，或提供 `AT_BIND_ADDR`。 |
| P3-54 | `cmd/server/main.go:51-54,175-177` | fatal serve error 时 `os.Exit(1)` 跳过 `defer store.Close()`/`defer mgr.Close()`，SQLite WAL 不做 checkpoint。 | 先显式关闭再退出，或返回错误由上层统一退出。 |
| P3-55 | `cmd/server/main.go:36-40` | local 模式 `umask 007` 使控制进程创建的文件组可写；job/session 控制文件位于 sandbox 可写目录，扩大跨用户完整性风险。 | 对必须只读的控制文件使用 `0640`，仅对必须组写的文件使用 `0660`。 |
| P3-56 | `.gitignore:110`、`.dockerignore:13,1-18` | `.env.*` 会忽略 `.env.example`；`.dockerignore` 未覆盖 `*.db-wal`、`*.db-shm`、`*.db-journal`。 | 增加 `!**/.env.example`，并补充 SQLite sidecar 忽略规则。 |
| P3-57 | `README.md:92,306,441` | README 与实现不一致：socket 检测实际覆盖 Podman/containerd/CRI-O/XDG；站点预览 CSP 还允许 `data:`/`blob:`/`unsafe-inline`；`go.mod` 是 `go 1.26.0` + `toolchain go1.26.12`，不是“要求 Go 1.26.12”。 | 按实现更新 README，或在代码侧收敛到文档描述。 |
| P3-58 | `deploy/docker-compose.yml:45-57`、`deploy/install.sh:53` | Compose `cap_drop: ALL` 且无 `cap_add`，`install.sh` 以调用者身份 `mkdir -p`；若 `AT_DATA_HOST` 由非 root 创建，容器内 root 无 `CAP_CHOWN`/`CAP_FOWNER`/`CAP_DAC_OVERRIDE`，`EnsureDirs` 会失败。 | 在 `up` 前校验/提示数据目录需 root 所有，或增加最小 `cap_add`。 |
| P3-59 | `Dockerfile:42-48`、`README.md:64-78` | 发布镜像默认以 root 运行 local 模式，且不自带加固参数；用户省略 README 中的长 flag 列表时容器边界显著弱化。 | 在 README 顶部强调必须使用加固命令，提供 Compose 安全模板，或启动自检缺少 `no-new-privileges`/cap 时告警。 |

---

## 修复不完整与回归专项

| 项 | 状态 | 说明 |
| --- | --- | --- |
| entrypoint `/root` 防护 | 回归 | 提交版曾把 `/root` 列入内部路径拒绝，当前只拒绝 `/root` 精确路径；local 模式会在 config 拒绝前 chown 宿主 `/root/*`。 |
| jobs 配额恢复 | 不完整 | Round 17 P2-4 只即时清理非法文件名；合法命名孤儿文件仍可阻断任务，见 P2-7。 |
| MCP 工具过滤 | 不完整 | 过滤器拒绝路径不进入 `wrap`，绕过限流和审计，见 P2-2。 |
| MCP 审计内存 | 不完整 | 预算控制复制条目数，未控制 map 预分配容量，见 P2-3。 |
| MCP 凭据撤销 | 不完整 | Key 管理接口会取消流，但密码修改、管理员重置和删除用户未取消，见 P3-18。 |
| Docker socket 探测 | 不完整 | Round 16 增加了 `/run/user/<uid>`，但使用控制进程 UID，未覆盖 sandbox UID，见 P3-46。 |
| `AT_ALLOW_TMP_DATA` | 不一致 | config 接受 true/yes，entrypoint/install 只接受 1，见 P3-47。 |
| Alpine 固定 | 部分 | Round 13 固定到 3.20.3，但分支已 EOL 且落后 3.20.10，见 P2-5。 |

## 已核对不成立或无需修改的点

- `handleRegister` 在 `registerMu` 内会再次读取 `allowRegister`，非首用户注册没有初次检查与 `CreateUser` 之间的 TOCTOU。
- `previewPerIP` 的 10000 项清理分支实际不可达，因为 `previewSem` 只有 64 个槽；这是死代码，不构成新漏洞。若未来调大信号量需重新审视。
- `bindMCPSession` 的绑定表满不会驱逐活跃 session，避免随机 404，方向正确；问题只在于失败时没有拒绝响应。
- `writeRuntime` 的 `RESOLVE_NO_SYMLINKS` 写入路径、工作区 `openat2(RESOLVE_BENEATH|RESOLVE_NO_XDEV)`、归档实际大小二次校验、会话输出随机标记、HMAC 常量时间比较、会话所有权数据库权威等设计仍然成立。
- `handlePreviewSite` 的路径清洗和 `mgr.Open` 边界检查未发现直接穿越。
- 前端 `esc` 覆盖动态插值，未发现未转义 `innerHTML`；视图 token 和任务轮询 single-flight 有效。
- `mcp-go` 的 `tools/call` 过滤器行为已核对 v1.7.0 源码，P2-2 的拒绝路径确实不会进入 handler。

## 观察项与测试盲区

- 后台任务脚本先写 `.exit`，wrapper 在管道结束后退出；理论上 wrapper 存活期间不会提前 finalize。`TestLocalBackgroundJob` 连续 50 次 race 运行未复现输出为空，暂不作为确认缺陷，但建议补一个“命令快速结束、立即轮询必须拿到完整输出”的稳定回归测试。
- 缺少 GET /mcp 空闲超过 30 秒、90 秒的测试。
- 缺少无权限 Key 调用 `tools/call` 的限流和审计断言。
- 缺少大参数 map 的内存上限测试。
- 缺少 entrypoint 在 local 模式下 `AT_DATA_DIR=/root/.ssh` 的 shell 回归测试。
- 缺少多值 XFF、可信网段覆盖客户端的测试。
- 缺少 10 万合法命名孤儿 job 文件后 `exec_background` 可恢复的测试。
- 缺少密码修改/管理员重置/删除用户后既有 MCP 流和在途工具调用被取消的测试。
- 缺少 HEAD `/transfer/download`、`/transfer/archive` 不读取文件体的测试。
- 缺少 DB 符号链接 TOCTOU、最后管理员多进程并发、`BEGIN IMMEDIATE` 并发写测试。
- Docker 模式分支和真实 mount/umount 路径的集成测试覆盖不足。

## 建议处理顺序

1. 先修 P2-4（entrypoint `/root` 回归），这是唯一明确的行为回归，可能造成宿主持久性权限变更。
2. 修 P2-1（GET /mcp 流截止时间）和 P2-2（MCP 拒绝路径限流/审计），这是最直接的可用性和控制面 DoS 问题。
3. 修 P2-3（审计 map 预分配）和 P2-7（合法孤儿 job 文件阻断）。
4. 修 P2-5（Alpine EOL）和 P2-6（XFF 解析）。
5. 处理 P3-17/P3-18/P3-19/P3-20（MCP 流生命周期、bcrypt 槽、认证 DB 错误），再处理 sandbox 锁粒度、临时文件、FIFO/读路径和部署加固项。

---

## 处理记录（2026-12-13）

本轮已按审查结论修改代码。P0/P1 仍为零；7 个 P2 全部处理；P3 按风险分批处理，未完成项在下方单独列出。

### P2 处理结果

| 编号 | 状态 | 处理内容 |
| --- | --- | --- |
| P2-1 | 已修复 | `internal/httpapi/server.go` 对 `GET /mcp` 跳过读截止时间；`cmd/server/main.go` 移除服务级 `ReadTimeout`，改由每个响应的读截止覆盖请求体；`internal/mcp/server.go` 为 Streamable HTTP 配置 25 秒心跳，空闲监听流不再被 30 秒读截止、5 分钟服务读超时或 90 秒写截止误杀。 |
| P2-2 | 已修复 | `toolFilter` 只在 `container_reset` 时查询角色；被过滤器拒绝的单工具调用会进入 Key/User 限流并写 `mcp.denied.<tool>` 审计。 |
| P2-3 | 已修复 | `sanitizeAuditMap` 的 map 预分配容量限制为 `min(len(args), budget)`；嵌套 map 同样受限。 |
| P2-4 | 已修复 | `deploy/entrypoint.sh` 把 `/root` 加入内部路径拒绝列表，local 模式在 `chown`/`chmod` 前拒绝 `/root/*`。 |
| P2-5 | 已修复 | `Dockerfile` 和 `images/alpine.Dockerfile` 从 EOL 的 `alpine:3.20.3` 迁移到 `alpine:3.23`。 |
| P2-6 | 已修复 | `iputil.ClientIP` 合并全部 `X-Forwarded-For` 头，限制条目数和总长度；可信 CIDR 覆盖客户端时返回代理追加的最右地址，并新增多值与重叠网段测试。 |
| P2-7 | 已修复 | 强制 `cleanupJobDir` 走孤儿清理，删除合法命名但无 DB 行的 job 文件；该路径不调用 `releaseJobStorage`，避免持有 `jobStorageMu` 时重入。 |

### P3 处理结果

| 范围 | 已修复 | 部分修复或未修改 |
| --- | --- | --- |
| sandbox | P3-2（确认已在释放 `sessInitMu` 后清理）、P3-3（批量读取 mountinfo）、P3-4（普通用户跳过全局孤儿清理）、P3-5（上传 ctx 传入配额扫描）、P3-6（清理 `.status-*`）、P3-8（inode 变化时重开输出）、P3-9（杀进程前复核 cmdline/env）、P3-14（忽略在途 `.at-write-*`）、P3-15（长路径 PAX 头预留）、P3-16（runtime 控制文件统一拒绝符号链接父目录） | P3-1：无 owner 且无 runtime 目录时直接返回，`/proc` 扫描限速仍未实现；P3-11：启动超时从 30 秒降到 10 秒，临界区仍未缩小；P3-7、P3-10、P3-12、P3-13 保持原状，需更大结构调整。 |
| httpapi/Web | P3-17（绑定失败返回 503）、P3-18（改密/重置/删除用户取消该用户 Key 流）、P3-19（哈希后立即释放 bcrypt 槽）、P3-20（区分 DB 错误与无效 Key）、P3-21（dashboard/jobs 错误处理与文案）、P3-22（HEAD 不读文件体）、P3-23（重定向前校验 preview token）、P3-24（非 legacy 路径只接受 header）、P3-25（审计接口返回 `has_more`）、P3-26（修改自己角色后刷新前端状态） | 无 |
| MCP/认证/DB | P3-27（大小写不敏感敏感词递归脱敏）、P3-28（审计记录 user_id）、P3-29（审计写入失败记录日志）、P3-30（MCP body 上限提高到 32 MiB）、P3-32（增加 per-user 桶，窗口满时不再驱逐活跃计数）、P3-33（nil 代理列表表示不信任）、P3-34（已有流式前缀解析，确认可用）、P3-36（DB 层校验 role）、P3-37（最后管理员条件合并进 DELETE）、P3-38（`_txlock=immediate`）、P3-40（补充 users/session_owners/jobs 索引）、P3-42（用户不存在映射为凭证变更）、P3-43（负数随机长度返回错误） | P3-31：批处理部分成功语义未改，继续在文档中提示不可盲目重试；P3-35：DB 路径符号链接 TOCTOU 需要 openat2 打开目录 fd，尚未改；P3-39：数据库层仍未全面 context 化；P3-41：命令明文保存已补文档说明；P3-44：版本化迁移和 CHECK 约束未引入；P3-45：`ListJobIDs` 全量加载未改。 |
| 配置/部署/CI | P3-46（socket 探测覆盖 sandbox UID）、P3-47（shell 接受 1/true/yes）、P3-48（Compose 透传注册、登录、会话、DB、tmp 变量）、P3-49（README 说明代理网段）、P3-50（CI 使用 `-count=1 -p 1` 和超时）、P3-52（健康检查读取 `AT_LISTEN_ADDR`）、P3-53（Compose 默认绑定 127.0.0.1）、P3-54（fatal serve error 前显式关闭 SQLite/Manager）、P3-56（`.env.example` 与 SQLite sidecar 忽略）、P3-57（README 对齐 socket/CSP/Go 版本）、P3-58（Compose 增加最小 CHOWN/DAC_OVERRIDE/FOWNER）、P3-59（README 顶部加固警告） | P3-51：CI 已增加 `pull`、provenance、SBOM，基础镜像 digest 仍因离线环境无法确认；P3-55：local 模式 umask 仍为 `007`，需要逐类文件权限收敛后再调整。 |

### 新增回归测试

- `internal/iputil/proxy_test.go`：多值 XFF、可信网段覆盖客户端、超长链。
- `internal/mcp/server_test.go`：嵌套 `env`/`headers` 脱敏、同用户多 Key 共享限流。
- `internal/sandbox/hardening_test.go`：强制清理合法命名孤儿 job 文件。
- `internal/auth/auth_test.go`：负数随机长度返回错误。

### 复验

- `go test -race -count=1 -p 1 ./...`：通过。
- `go vet ./...`、`go build ./...`、`gofmt -l .`、`git diff --check`：通过。
- `node --check web/app.js`、`sh -n deploy/entrypoint.sh`、`bash -n deploy/install.sh`：通过。
