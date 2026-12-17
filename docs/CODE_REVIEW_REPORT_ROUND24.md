# 代码审查报告（Round 24）

审查日期：2026-12-16

本轮为只读审查，未修改任何生产代码。范围覆盖 `cmd/`、`internal/` 全部非测试源码、`web/`、`deploy/`、Dockerfile、镜像定义、GitHub Workflows、`.dockerignore`、README 以及相关测试文件；同时复核了 Round 23 修复后的并发、清理和路由回归风险。

验证基线（当前工作区，生产代码未变更）：

```text
gofmt -l .                                      # 无输出
git diff --check                                # 通过
go vet ./...                                    # 通过
go build ./...                                  # 通过
node --check web/app.js                         # 通过
sh -n deploy/entrypoint.sh                      # 通过
bash -n deploy/install.sh                       # 通过
go test -race -count=1 -p 1 ./...               # 全部通过（auth 3.501s, config 1.054s,
                                                # db 7.309s, httpapi 82.558s, iputil 1.015s,
                                                # mcp 1.245s, perm 1.011s, sandbox 23.825s）
```

## 结论概览

- 发现 5 个 P1 问题：legacy MCP 子路径绕过 session 所有权校验、Docker Exec 取消时 subreaper 无信号处理导致进程树清理失效、Docker 任务/会话可杀死同 UID subreaper 后清除标记逃逸清理、沙箱可写 `jobs`/`sessions` 目录绕过运行时存储配额、`finalizeJob` 与 `killJob`/Reset 的锁顺序反转死锁。
- 发现 11 个 P2 问题：`CloseSession` 递归读锁/自锁死锁、会话非正常结束路径跳过配额失效与检查、`/sse/...` 子路径清理与容量记账绕过、legacy SSE 关闭与延迟工具注册的取消竞态、账号/管理清理 context 忽略 Shutdown、删除用户先撤销凭证后原子删除失败的不可恢复状态、无界 `os.Root.RemoveAll` 清理路径、`EditFile` 与符号链接别名的写锁缺失、`.dockerignore` 嵌套密钥泄漏、`install.sh` 首次启动/本地初始化令牌判断问题、部署脚本自定义镜像与数据库路径校验缺口。
- 发现 10 个 P3 问题：工作区/归档扫描遇到并发消失文件失败、配额缓存 renaming/commit 竞态、local `writeRuntime` 改写 `runtime/tmp` 权限、前端任务轮询快速切换视图后停止、CSRF 24 小时与 7 天会话不一致、`AT_PREPARE_TIMEOUT` 未透传 Compose、初始化说明矛盾、Docker Reset 忽略旧容器删除错误、公开 `OpenDirRoot` 辅助函数边界契约、CI 镜像扫描 tag 未固定。
- 现有 race 测试全部通过，但上述新发现中的锁死锁、MCP 子路径鉴权、Docker subreaper 逃逸、运行时存储配额绕过、SSE 子路径和竞态都没有回归测试覆盖。
- 已核查但未列为缺陷：README 明确说明“已启动的后台任务不会因修改密码或登出而终止”以及“共享工作区/运行时模型”，因此未把这两项已声明行为当作新的越权缺陷；基础镜像 digest 固定仍是 Round 23 已记录的未完成项。

---

## 一、缺陷清单

### P1

#### P1-1 `/message/`、`/messages/` 子路径绕过 MCP session 所有权校验

位置：

- `internal/httpapi/server.go:634-636`
- `internal/httpapi/server.go:1025-1048`
- `internal/httpapi/server.go:1223-1253`
- `internal/mcp/server.go:274-281`

问题：

路由用 Go `ServeMux` 注册了 `POST /message/` 与 `POST /messages/` 子树模式，因此 `POST /message/foo?sessionId=<id>`、`POST /messages/foo?sessionId=<id>` 也会进入 `s.mcp.MessageHandler()`。但 `isLegacyMessagePath()` 只接受去掉一个尾斜杠后的 `/message`、`/messages`；对 `/message/foo` 返回 false。`mcpSessionGuard` 此时走 `mcpSessionID()` 的非 legacy 分支，只读取 `Mcp-Session-Id` Header，完全忽略 query 中的 `sessionId`。攻击者不发送该 Header 时，`sessionID` 为空，`sessionOwnedBy` 校验被跳过，请求继续交给 mcp-go 的 `MessageHandler`，而 mcp-go 的 `handleMessage` 不检查请求路径，只读取 query `sessionId` 并派发到全局 SSE session。

触发场景：

1. 受害用户的 Key 打开 `GET /sse`，得到 session id `S`。
2. 任意其他有效 MCP Key 发送 `POST /message/foo?sessionId=S`，不携带 `Mcp-Session-Id` Header。
3. 请求通过鉴权和所有权检查，被注入到受害者的 SSE 会话，工具响应和事件会写入受害者的流。

影响：

跨 Key 的 MCP 传输会话隔离被绕过，可进行响应 ID 伪造、SSE 事件投毒、向受害者会话队列灌入事件；mcp-go 还允许携带 `sessionId` 的任意合法客户端触发该路径。session id 为随机值，但一旦从日志、代理或客户端泄漏即可利用。

建议：

- 拒绝 `/message`、`/messages` 之外的额外路径段（改为精确路由或显式检查路径），或者将所有匹配 legacy 子树的路径统一识别为 legacy message。
- 让 `mcpSessionID()` 与路由实际匹配规则一致；任何会交给 mcp-go legacy `handleMessage` 的请求，都必须提取 query/alias session id 并执行 `sessionOwnedBy` 校验。
- 增加 `/message/foo?sessionId=...`、`/messages/foo?...` 的跨 Key 回归测试。

#### P1-2 Docker Exec 取消/超时清理绕过 subreaper

位置：

- `internal/sandbox/exec.go:29-117`（`execSubreaperScript` 没有 SIGTERM/SIGINT/SIGHUP 处理）
- `internal/sandbox/exec.go:247-253`、`:269-282`、`:361-371`（超时/取消调用 `killContainerExecToken`）
- `internal/sandbox/supervisor.go:15-22`（只有 job/session 的 supervisor 处理了信号）

问题：

`execSubreaperScript` 只设置了 `prctl(36, 1)` 并在正常退出/超时分支执行 `kill_tree`，没有安装信号处理器。Docker `Exec` 在 `runCtx.Done()` 或 inspect 超时时调用 `killContainerExecToken()`，脚本扫描环境中带有 `AT_EXEC_TOKEN` 的进程并发送 `SIGTERM`。Python supervisor 收到 `SIGTERM` 后按默认行为立即终止，根本不会执行 `kill_tree()`。如果命令产生了 `env -i setsid` 之类的后代，它们没有 `AT_EXEC_TOKEN`，token 扫描也找不到，于是该后代在取消或超时后继续留在容器内运行。

触发场景：

```sh
env -i setsid sleep 3600 >/dev/null 2>&1 & sleep 3600
```

等待 `Exec` 超时或取消：token 清理杀死 supervisor，脱离环境标记的 `sleep 3600` 成为孤儿进程继续存活。

影响：

取消的 MCP/HTTP exec、凭据撤销或 Shutdown 无法真正终止命令树，持续消耗容器 CPU、内存和 PID；结合账号删除/Key 轮换可留下撤销后仍运行的进程。

建议：

- 在 `execSubreaperScript` 中安装 SIGTERM/SIGINT/SIGHUP 处理器，信号到来时调用 `kill_tree`、终止子进程组并退出；或者让 `killContainerExecToken` 先发送可被 supervisor 捕获的信号，等待清理后再 SIGKILL。
- 将 Docker Exec 也放入可追踪的进程组/每命令 cgroup，避免只依赖环境 token。
- 增加“取消后 `env -i setsid` 子进程必须消失”的回归测试。

#### P1-3 Docker 任务/会话可杀死同 UID subreaper 并清除标记逃逸清理

位置：

- `internal/sandbox/jobs.go:170-176`（job 使用 `supervisorLoopScript`）
- `internal/sandbox/session.go:885-895`（session 使用 `supervisorLoopScript`）
- `internal/sandbox/jobs.go:1018-1058`（Docker job 清理只扫描 cmdline/environ）
- `internal/sandbox/session.go:1154-1204`（Docker session 清理只扫描 cmdline/fd0/environ）
- `internal/sandbox/manager.go:859-872`（Docker 容器没有每 job/session cgroup，进程共享容器）

问题：

job/session 的 Python subreaper 在 Docker 沙箱内与命令一样以 root 运行。恶意命令可以在启动 `env -i setsid` 后代前先终止 supervisor（例如读取父进程链或 `/proc` 找到并 `kill -9` Python 进程），后代随后清除 `AT_JOB_ID`/`AT_SESSION_ID`、脱离原进程组。`killJobProcesses`/`killSessionProcesses` 在 Docker 模式下只能按 cmdline/path/fd0/environ 标记扫描，找不到隐藏后代；`finalizeJob` 还会因为 `.pid`/`.exit` 可被沙箱改写而提前把任务判为终态。`job_kill`、`session_close`、账号删除都依赖这些清理逻辑，因此隐藏进程可能在撤销/删除后继续存活直到容器重建。

影响：

账户删除、密码重置、Key 轮换后的 `KillUserJobs`/`CloseUserSessions` 无法保证清理；攻击者可在共享沙箱中持久占用资源、逃逸任务状态和配额统计。local 模式已有命名 cgroup 时可兜底，但 Docker 模式没有对应兜底；local 在 cgroup 创建失败的降级路径也会退回同样脆弱的方式。

建议：

- 在 Docker 模式为每个命令、job、session 建立独立 cgroup/命名空间或使用受保护的控制进程 UID，避免沙箱 root 能杀死 supervisor。
- 让 subreaper 在独立 UID/权限域运行，或至少使用不可伪造的内核机制而不是环境/cmdline 标记进行清理。
- 清理时同时结合容器内 cgroup/进程组和完整进程树，不依赖可被清空的 environ。
- 增加“命令杀死 supervisor 后后台进程仍需被 `job_kill`/`session_close`/账号删除清理”的测试。

#### P1-4 沙箱可写 `jobs`/`sessions` 挂载绕过运行时存储配额

位置：

- `internal/sandbox/manager.go:864-872`（Docker 将 `jobs`、`sessions` 以可写 bind mount 暴露给沙箱）
- `internal/sandbox/jobs.go:248-301`、`:303-401`（`jobsStorageUsage`/`reserveJobStorage` 只在启动新任务时检查）
- `internal/sandbox/jobs.go:621-666`（`finalizeJob` 只检查 workspace/session 配额，不检查 jobs 存储）
- `internal/sandbox/secure.go:795-849`（session 配额只在部分命令结束后检查）
- `internal/sandbox/secure.go:44-69`（local 模式 `jobs`/`sessions` 对 sandbox 组可写）

问题：

Docker 容器内命令以 root 运行，`/run/ai-terminal/jobs` 与 `/run/ai-terminal/sessions` 是宿主机目录的可写 bind mount。local 模式 `jobs`/`sessions` 也是 sandbox 组可写的 0770 目录。代码虽然在 `StartBackground` 时计算 `jobs` 目录的全局/每用户占用，但之后不会在命令结束、任务终结或周期清理中强制检查；沙箱命令可以直接写一个以已知 job id 命名的文件，例如：

```sh
dd if=/dev/zero of=/run/ai-terminal/jobs/<own-job-id>.log bs=1M count=4096
```

该文件会被 `jobsStorageUsage` 归因到合法的 job 行，所以不会进入 `maxJobsStorageUnattributed`，也不会被 `cleanupOrphanJobFiles` 删除；`finalizeJob` 不调用 jobs 存储配额检查，文件可保留到 7 天后历史清理。即使没有合法 job id，也可先写入最多 64 MiB 的未归因文件耗尽全局预算，或通过 `sessions/<id>/out` 在后台任务中持续增长，直到宿主磁盘耗尽。`enforceSessionStorageQuota` 只在部分命令正常结束路径执行，超时/取消/后台任务运行期间不会阻止增长。

影响：

任意有 `exec` 权限的密钥可以绕过应用配额耗尽宿主机磁盘，导致 SQLite、日志、其他用户工作区和整个服务不可用；`maxJobsStorageBytes`/`maxJobsStoragePerUser` 与 `maxSessionStorageBytes` 的安全边界失效。

建议：

- 对 `jobs`/`sessions` 使用真正的磁盘配额（独立卷/quota/loopback 文件系统或每用户挂载）或在运行期间强制限制可写大小；仅在启动任务时扫描无法阻止运行中写入。
- 至少在任务终结、会话命令超时/取消、后台任务运行期间周期性检查并拒绝/清理超配额文件；不要依赖仅由 mcp-go 包装器产生的日志上限。
- 将沙箱对 jobs/sessions 的写权限与可写控制文件分离，避免用户直接写 job 日志/会话输出。
- 增加“命令直接写 jobs 目录大文件后任务终结必须触发配额失败并清理”的测试。

#### P1-5 `finalizeJob` 与 `killJob`/Reset 锁顺序反转导致死锁

位置：

- `internal/sandbox/jobs.go:621-666`（`finalizeJob` 持有 `jobLock` 到 defer，提前释放 `lifecycle.RLock` 后在 `:660-663` 再调用配额检查）
- `internal/sandbox/files.go:544-550`、`internal/sandbox/secure.go:800-802`（配额检查重新获取 `lifecycle.RLock`）
- `internal/sandbox/jobs.go:960-965`（`killJob` 先持 `lifecycle.RLock` 再等 `jobLock`）
- `internal/sandbox/jobs.go:98-118`（`StartBackground` 同样先持 `lifecycle.RLock` 再拿 `jobLock`）
- `internal/sandbox/manager.go:1095`、`:1475`（Reset/reapIdle 等待 `lifecycle.Lock`）

问题：

`finalizeJob` 的锁顺序是：

1. 持有 `lifecycle.RLock` 和 `jobLock(job.ID)`；
2. 在 `:654` 释放 `lifecycle.RLock`，但 `jobLock` 仍在 defer 中持有；
3. 在 `:660` 调用 `enforceWorkspaceQuota()`，其内部重新获取 `lifecycle.RLock`。

同时 `killJob` 持有 `lifecycle.RLock` 后等待同一 `jobLock`；Reset 或 `reapIdle` 正在等待 `lifecycle.Lock`。Go 的 `sync.RWMutex` 在有写者等待时会阻塞新的读者，于是形成：

- `finalizeJob` 等 `lifecycle.RLock`（被等待中的 writer 阻塞）；
- writer 等 `killJob` 释放 `lifecycle.RLock`；
- `killJob` 等 `finalizeJob` 释放 `jobLock`。

所有相关操作永久挂起，直到进程重启。这是典型的锁顺序反转，且 `StartBackground` 也参与相同循环。

建议：

- 统一锁顺序为 `lifecycle -> jobLock`，并在调用任何会再次获取 `lifecycle` 的函数前释放 `jobLock`；即把配额检查移到 `jobLock` 释放之后，或先在持有 `lifecycle.RLock` 时完成配额检查再获取 `jobLock`。
- 为 `finalizeJob` 与 `killJob`/Reset 并发场景增加带超时的并发测试。

### P2

#### P2-1 `CloseSession`/`closeOrphanSession` 递归获取 `lifecycle.RLock` 可死锁

位置：

- `internal/sandbox/session.go:1377-1386`（`CloseSession` 持 `lifecycle.RLock` 后调用 `closeOrphanSession`）
- `internal/sandbox/session.go:1531-1557`（`closeOrphanSession` 在仍持有外层读锁时递归调用 `CloseSession`）
- `internal/sandbox/session.go:1591-1619`（持有 `lifecycle.RLock` 期间继续清理）

问题：

`CloseSession` 在 `:1381` 获取 `lifecycle.RLock`，如果 `m.getSession(id)` 恰好在 `sessionState` 插入前返回 nil，就调用 `closeOrphanSession`。`closeOrphanSession` 获取 `sessInitMu` 后再次检查 `m.sessions`；若并发 `sessionState` 已插入 session，它会在 `:1535` 或 `:1556` 递归调用 `CloseSession`，后者再次执行 `m.lifecycle.RLock()`。当 Reset 或 `reapIdle` 正等待 `lifecycle.Lock` 时，Go RWMutex 会阻止这个嵌套读锁，外层读锁又阻止 writer 完成，形成死锁。另外 `closeOrphanSession` 持有 `sessInitMu` 期间递归进入 `CloseSession`，若 session 在两次检查之间被其他路径移除，还会二次进入 `closeOrphanSession` 导致自锁。

建议：

- 不要在持有 `lifecycle.RLock` 时调用可能再次获取该锁的 `CloseSession`；拆分为不重新获取锁的 `closeSessionLocked`，在循环中重新检查 session 状态，或在外层先释放 `lifecycle.RLock` 再转交 orphan 清理。
- 为 `CloseSession`/`sessionState`/Reset 并发场景增加 race 测试。

#### P2-2 `ExecSession` 非正常结束路径跳过配额缓存失效与配额检查

位置：

- `internal/sandbox/session.go:495-499`（写 FIFO 失败）
- `internal/sandbox/session.go:509-515`（命令 ctx 取消）
- `internal/sandbox/session.go:576-598`（输出超限/溢出）
- `internal/sandbox/session.go:625-644`（shell 消失或超时）
- `internal/sandbox/session.go:603-614`（只有正常结束路径调用 `invalidateWorkspaceUsage`/`invalidateSessionQuota` 及两个 enforce）
- `internal/sandbox/exec.go:262-279`（Docker Exec 的 inspect 错误/仍运行返回也跳过配额检查）

问题：

`ExecSession` 在命令写入 FIFO 后，只有收到完整结束标记的 `done` 分支会失效 workspace/session 配额缓存并调用 `enforceWorkspaceQuota`、`enforceSessionStorageQuota`。命令超时、ctx 取消、输出超过 8 MiB 的 overflow、shell 消失、FIFO 写失败等分支都直接返回，既保留 5 秒内的陈旧低占用缓存，也不检查刚写入的文件是否超配额；被 kill 后的会话文件仍会留在磁盘上。Docker `Exec` 在 inspect 错误、取消但仍运行、attach 关闭但仍运行的早退分支同样没有调用配额失效/检查。

影响：

命令只需先让缓存保持较低占用，再写入超配额文件并以超时/取消/大输出结束，后续 API 写入和命令在缓存 TTL 内继续看到旧的可用额度；超配额文件不会被标记为失败或清理。这是对 Round 23 P2-1 修复的回归缺口。

建议：

- 将配额失效与检查提取为所有 post-start 返回路径共用的 defer/cleanup helper，并确保在释放 `lifecycle.RLock` 之后执行。
- 覆盖超时、ctx 取消、overflow、shell gone、FIFO 错误和 Docker 早退分支的回归测试。

#### P2-3 `/sse/...` 子树路径绕过 SSE 会话清理、容量限制与超时处理

位置：

- `internal/httpapi/server.go:632-633`（`GET /sse/` 是子树路由）
- `internal/httpapi/server.go:1049-1066`（清理与容量预检只对 `isLegacySSEPath` 执行）
- `internal/httpapi/server.go:1073-1076`（`isLegacySSEPath` 只接受 `/sse` 和一个尾斜杠）
- `internal/httpapi/server.go:668-675`（`/sse/foo` 落入默认 30s 读/60s 写超时）
- `internal/httpapi/server.go:1352-1444`（`mcpSessionWriter` 仍会绑定并拒绝会话）

问题：

`GET /sse/foo` 仍会被 Go 路由匹配到 `GET /sse/` 并交给 mcp-go 的 `SSEHandler`，但 `isLegacySSEPath("/sse/foo")` 为 false。因此：

- `mcpSessionGuard` 在 `:1049` 跳过容量预检；
- `bw.cancel` 在 `:1057-1059` 保持 nil；绑定失败时 `reject()` 无法取消请求；
- 请求返回时 `:1061-1065` 不调用 `CancelSessionCalls` 和 `unbindMCPSession`；
- session 仍会由 `mcpSessionWriter` 在输出 endpoint 事件时绑定到 `sessionOwner`，但永远不会被释放，直到 24 小时 idle TTL 扫除；
- `/sse/foo` 还落入默认 30s read/60s write deadline，流会被超时切断但清理仍未执行；
- mcp-go `handleSSE` 对 endpoint 写错误不终止主循环，拒绝后可能继续持有流/会话资源。

反复打开 `/sse/<任意后缀>` 可逐渐耗尽每 Key 128、每用户 256、全局 8192 的绑定容量，使正常 `/sse` 创建失败；关闭流也不会取消已派发的 legacy 工具调用。

建议：

- 将任何会路由到 legacy SSE handler 的 `/sse/...` 路径都按 legacy SSE 处理，或拒绝额外路径段。
- 保证 `bw.cancel` 在所有 legacy SSE 路径都设置，绑定失败后强制关闭请求；为 SSE 子树路径设置与 `/sse` 一致的超时规则。
- 增加 `/sse/foo` 正常关闭、绑定拒绝、容量恢复的测试。

#### P2-4 legacy SSE 关闭与延迟注册工具调用存在取消竞态

位置：

- `internal/httpapi/server.go:1061-1065`（SSE handler 返回后调用 `CancelSessionCalls` 并解绑）
- `internal/mcp/server.go:406-418`（工具调用在 `wrap` 中才注册 session cancel）
- `internal/mcp/server.go:476-485`（`beginToolCallSession` 注册取消）
- `internal/mcp/server.go:623-639`（`CancelSessionCalls` 只快照当前 map）

问题：

mcp-go 的 legacy `handleMessage` 在读取/解析 POST body 后才启动独立 goroutine，并把工具调用派发到 `context.WithoutCancel()` 派生上下文。若客户端先发送一个慢速/大请求体（或停留在 JSON 解析阶段），随后关闭 SSE 流，`mcpSessionGuard` 在 handler 返回时调用 `CancelSessionCalls(sessionID)`，此 session 的 `sessionCallCancels` 还是空的；随后 POST body 才解析完成，goroutine 执行 `wrap`，`beginToolCallSession` 注册取消并真正执行工具。此时 SSE 已关闭、session 已解绑，但工具调用不会收到取消，继续运行到自身 timeout。

影响：

关闭 legacy SSE 会话并不能可靠取消已接收但尚未进入 `wrap` 的工具调用；攻击者或客户端可让长命令在会话关闭后继续占用沙箱资源，配合 `/message` 请求体慢速发送扩大窗口。

建议：

- 为 legacy session 增加短生命周期关闭 tombstone/状态（或 session generation），让 `beginToolCallSession` 在注册时原子检查 session 是否已关闭，若已关闭直接拒绝/取消；不要只依赖调用时快照。
- 在 mcp-go 派发前或服务注入口绑定 session 完成状态，而不是只在工具 handler 进入时注册。
- 增加“慢请求体 + 快速断开 SSE 后长工具调用必须取消”的测试。

#### P2-5 账号与管理操作清理 context 忽略服务器 Shutdown

位置：

- `internal/httpapi/handlers_account.go:113-119`、`:146-152`（`context.WithoutCancel`）
- `internal/httpapi/handlers_admin.go:161-167`（管理员重置密码）
- `internal/httpapi/handlers_admin.go:248-261`（删除用户前置清理，两个 30 秒 `WithoutCancel`）
- `internal/httpapi/handlers_admin.go:285-303`（删除用户后置清理，三个 `context.Background()` 30/30/60 秒）
- `internal/httpapi/handlers_admin.go:504-508`（设置回滚 `context.Background()` 2 分钟）
- `internal/sandbox/manager.go:1357`（网络设置回滚被调用的背景 context）
- `cmd/server/main.go:155-184`（Shutdown 后 10 秒即继续关闭资源）

问题：

`api.Shutdown()` 只取消 `Server.opCtx`，但上述 handler 使用 `WithoutCancel(r.Context())` 或 `context.Background()`，不会观察 `api.Shutdown()`/主进程 SIGTERM。若在删除用户、重置密码、修改密码、登出所有设备或设置回滚的清理阶段发送 SIGTERM：

- `srv.Shutdown` 只等待 10 秒就返回；
- main 随后等待后台 goroutine 至多 20 秒，然后返回并执行 `defer mgr.Close()`/`defer store.Close()`；
- 仍在运行的 handler 还会调用 `CloseUserSessions`/`KillUserJobs`/`DeleteUserJobs`/`UpdateAudit` 等，访问已关闭的 SQLite 和 Docker 客户端。

影响：

Shutdown 与慢清理竞态，可能留下未删除的任务/进程/会话，产生数据库错误、关闭阶段 panic 或数据损坏风险；`handleUpdateSettings` 的网络回滚甚至可能在进程退出前继续重建容器。

建议：

- 所有清理/回滚 context 统一基于 `s.operationContext()` 加各阶段 timeout（或可取消的复合 context），在 Shutdown 时立即停止并让 handler 返回。
- main 在关闭 SQLite、Docker client 前显式等待 HTTP handler 全部结束（或强制关闭连接并等待），不要把 `srv.Shutdown` 超时当成 handler 已退出。
- 增加 Shutdown 中断慢清理的测试。

#### P2-6 删除用户先撤销凭证，原子删除失败后账号仍存在但已被永久登出/撤销，且删除后清理失败无法重试

位置：

- `internal/httpapi/handlers_admin.go:236-243`（`RevokeUserCredentials` 在慢清理和 `DeleteUserAtomic` 之前）
- `internal/httpapi/handlers_admin.go:264-277`（`DeleteUserAtomic` 失败返回 400/500，但未恢复凭证）
- `internal/httpapi/handlers_admin.go:281-310`（删除后清理失败只返回 `deleted:true` 500）
- `internal/db/users.go:262-274`、`:279-323`（撤销凭证与条件删除不在同一事务）

问题：

场景一：目标用户是管理员且存在另一个管理员，预检查通过后，另一个并发请求删除或降级了另一个管理员；随后 `DeleteUserAtomic` 的 conditional delete 返回 `ok=false`（或数据库错误），接口返回 400/500，但此前已经提交 `RevokeUserCredentials`，账号依然存在，所有面板会话和 MCP Key 已被撤销。

场景二：慢清理（Docker 不可用、kill timeout）失败后仍执行了 `DeleteUserAtomic`；之后后置清理再次失败时接口返回 500 `{deleted:true}`，但账号已不存在，管理员再次调用 `DELETE /api/users/{id}` 只会得到 404，无法通过同一删除路径重试清理残留的 jobs/sessions/进程。

影响：

- 合法的拒绝删除请求产生不可逆副作用，目标用户被强制登出且所有 API Key 失效。
- 删除成功但清理失败时留下无主任务/会话/进程且没有可重试入口，只能手工清理或在管理员任务列表中逐个处理。

建议：

- 将撤销凭证、最后管理员检查与删除用户放在同一事务中，或在确认可删除并成功提交删除后再撤销凭证；如果必须提前撤销，则在原子删除失败时明确补偿/恢复并返回可重试状态。
- 对已删除账号保留可重试的清理记录/后台重试任务（或允许按 user id 再次触发 `DeleteUserJobs`/`CloseUserSessions`），并在 UI/API 暴露清理状态。

#### P2-7 多个会话/任务清理路径仍使用无界 `os.Root.RemoveAll`，可阻塞 lifecycle 锁

位置：

- `internal/sandbox/session.go:1409`（`CloseSession` 调用 `removeRuntimeAll`）
- `internal/sandbox/session.go:1610`（`closeOrphanSession` 调用 `removeRuntimeAll`）
- `internal/sandbox/session.go:293`（`sessionState` 清理）
- `internal/sandbox/jobs.go:1210`、`:1246`、`:1277`、`:1404`（任务/孤儿清理中的 `root.RemoveAll`）
- `internal/sandbox/secure.go:970-977`（`removeRuntimeAll` 直接 `root.RemoveAll`）
- `internal/sandbox/files.go:819-875`（已有有界 `removeAllContextMountsCanonical` 未被这些路径使用）

问题：

`jobs`/`sessions` 及其子目录对沙箱可写，攻击者可以在自己的 session 目录或 jobs 目录中创建海量/深层文件。`CloseSession`、`closeOrphanSession`、`cleanupJobs`、`cleanupOrphanJobFiles`、`removeJobFilesRoot` 等路径直接调用 `os.Root.RemoveAll`，既不检查 ctx，也不使用分批遍历/条目上限。`CloseSession` 和 `cleanupJobs` 等还持有 `lifecycle.RLock`，递归删除大量文件会长时间占用内存并阻塞 Reset/reapIdle，甚至导致控制进程 OOM。

影响：

普通 exec 用户可让会话关闭、任务清理或账号删除卡死，阻塞 Reset 和所有需要 lifecycle 锁的操作；在低内存环境可造成控制进程被 OOM。

建议：

- 将所有对沙箱可控目录的删除统一改为 `removeAllContextMountsCanonical` 或类似的 ctx 感知、分批、有界实现；在 `jobs`/`sessions` 子树中拒绝或先隔离异常深/多目录。
- 为 `CloseSession`/任务清理增加大量文件或深度目录的回归测试，确保删除可取消且不会一次性分配全部目录项。

#### P2-8 `EditFile` 读改写不在路径写锁内，且路径锁按词法路径索引会被符号链接别名绕过

位置：

- `internal/sandbox/files.go:596-682`（`EditFileContext` 读取文件、计算替换、最后调用 `writeFileAtomicMeta`）
- `internal/sandbox/secure.go:652-661`（`writeFileAtomicMeta` 才获取 `writePathLocks`）
- `internal/sandbox/files.go:473-483`、`secure.go:754-758`（旧的 `oldSize` 读取和 rename）
- `internal/sandbox/files.go:504-523`（提交配额差值）
- `internal/sandbox/path_linux.go:72-74`（`openDirBeneath` 允许内部目录符号链接）

问题：

两个并发 `EditFile`（或 `EditFile` 与 `WriteFile`）都在路径锁外读取同一个旧文件内容；虽然最终原子 rename 被串行化，但第二个编辑会用旧内容覆盖第一个编辑的结果，造成丢更新。类似地，工作区允许内部目录符号链接（例如 `alias -> real`），对 `real/f` 与 `alias/f` 的写锁 hash 到不同锁，两个写入可并行读取相同 `oldSize`、各自提交 `n - oldSize`，导致文件覆盖顺序竞态和配额缓存漂移。`EditFile`、`MoveFile`、`Delete` 之间也没有统一路径锁事务。

建议：

- 在工作区写操作中使用基于实际父目录 inode/dev + 文件 basename 的 canonical 锁（或解析内部符号链接后的物理路径），并在整个 read-modify-write/rename 事务期间持锁。
- `EditFile` 需要在读取前获取同一路径锁，并把锁传递给内部写入 helper；`MoveFile`/`Delete` 与写入也应遵循一致锁序。
- 增加并发编辑、符号链接别名并发写入和配额一致性的回归测试。

#### P2-9 `.dockerignore` 中的密钥规则只匹配仓库根目录，嵌套密钥进入构建上下文

位置：

- `.dockerignore:11-22`
- `Dockerfile:6`（`COPY . .`）
- `.github/workflows/docker.yml:67-68`、`:122-123`（GHA build cache `mode=max`）

问题：

Docker `.dockerignore` 的无斜杠 pattern（`.env`、`.env.*`、`*.pem`、`*.key`、`*.crt` 等）只匹配构建上下文根目录，不匹配 `deploy/.env`、`images/server.key` 等嵌套路径。Dockerfile 使用 `COPY . .` 将所有未忽略文件送入 build stage，构建缓存还会导出到 GHA，敏感环境文件或私钥可能进入镜像层/远程缓存。

影响：

用户按 README 在 `deploy/` 放置 `.env` 或嵌套证书/私钥时，凭证可能被构建、缓存或后续镜像层保留；属于供应链/凭证泄漏风险。

建议：

- 使用递归 pattern：`**/.env`、`**/.env.*`、`**/*.pem`、`**/*.key`、`**/*.crt`、`**/*.p12`、`**/*.pfx`、`**/*.db`、`**/*.db-wal`、`**/*.db-shm`、`**/*.db-journal`，并把 `!**/.env.example` 放在最后。
- 增加构建上下文清单检查或在 CI 中扫描 `docker build --output` 产物。

#### P2-10 `install.sh up` 的首次令牌/数据库存在性检查会误判并拒绝合法的重启/本地初始化流程

位置：

- `deploy/install.sh:84-90`
- `internal/config/config.go:512-523`（Docker 模式 `dirMode` 返回 0750）
- `internal/config/config.go:616-658`（`restrictDir` 收紧 data 目录权限）
- `README.md:82`、`:185-187`、`:207`

问题：

1. `install.sh` 用宿主机侧的 `[ -f "${db_path}" ]` 判断数据库是否存在；首次启动后控制进程（Docker root）会把数据目录收紧为 `0750 root:root`，数据库为 `0600 root:root`。普通 Docker 组用户再次执行 `bash deploy/install.sh up` 时无法遍历该目录，`-f` 返回 false，脚本再次要求 `AT_BOOTSTRAP_TOKEN`，与 README“首个管理员创建后可删除令牌并重启”的流程矛盾。
2. 脚本无条件要求首次启动有令牌，忽略 README 和 `handlers_auth.go:108-116` 支持的 `AT_ALLOW_INSECURE_BOOTSTRAP=true` 直连回环初始化选项；本地操作者按文档使用该选项会被脚本直接拒绝。
3. 自定义 `AT_DB_PATH` 没有验证其位于 `AT_DATA_HOST` 挂载目录内；若指向挂载外路径，Compose 只挂载 `AT_DATA_HOST`，数据库可能写入容器临时层或启动失败。

建议：

- 通过 Docker 容器/控制进程内（使用相同镜像和挂载）检查数据库存在性，或使用 `docker compose exec`/应用启动日志判断，而不是宿主机侧 `test -f`。
- 检查 `AT_ALLOW_INSECURE_BOOTSTRAP` 的安全判定并与后端一致；首次启动无 token 仅在显式开启时放行。
- 对 `AT_DB_PATH` 使用 `config` 相同规则验证并确认位于 `AT_DATA_HOST` 下，或显式挂载其目录。

#### P2-11 `install.sh` 不拉取/校验自定义 `AT_SANDBOX_IMAGE`

位置：

- `deploy/install.sh:77-93`
- `deploy/docker-compose.yml:25`
- `README.md:165-171`

问题：

README 示例允许设置 `AT_SANDBOX_IMAGE=ghcr.io/ssdxftx/ai-terminal-sandbox:alpine` 后调用 `install.sh up`。脚本只构建本地 `ai-terminal-sandbox:alpine/debian` 标签，不会对用户指定的自定义镜像执行 `docker pull`、`docker image inspect` 或登录提示；Compose 会成功启动控制容器，但首次沙箱操作才会因 `ErrImageMissing` 失败。

建议：

- 解析 `AT_SANDBOX_IMAGE` 后执行 `docker image inspect`，不存在时尝试 `docker pull` 并给出 GHCR 登录指引；失败时在启动前退出。
- 对 Compose 环境做一次预检并输出明确错误，避免启动后才发现镜像缺失。

### P3

#### P3-1 工作区/归档扫描把并发消失的文件当作致命错误

位置：

- `internal/sandbox/files.go:375-378`（`workspaceUsage` 的 `d.Info()`）
- `internal/sandbox/archive.go:202-205`（归档 walk 的 `d.Info()`）
- `internal/sandbox/files.go:223-225`（`ListDirContext` 已忽略 `Info` 错误）

问题：

工作区是可写共享目录；扫描遍历 `ReadDir` 得到条目后，命令或另一个 API 删除该条目，`d.Info()` 返回 `ENOENT`。`workspaceUsage` 将错误直接返回，导致当前 API 上传/写入配额检查失败；`archiveDir` 同样导致下载请求失败。`walkRootDir` 对打开子目录的 `ENOENT` 已经跳过，但回调内 `Info` 没有处理。并发删除是正常操作，不应把瞬时错误暴露为服务错误。

建议：

- 在 `workspaceUsage`、`archiveDir` 的 `d.Info()` 错误处理中忽略 `os.IsNotExist(err)` 并跳过该条目；仅对非 ENOENT 错误返回。
- 增加“删除 entry 与 quota scan/archive 并发”测试。

#### P3-2 配额缓存增量提交与 rename 并发扫描可重复计数

位置：

- `internal/sandbox/files.go:427-444`（扫描后写入 `quotaUsage` 缓存）
- `internal/sandbox/secure.go:742-758`（rename 在 `quotaScanMu` 外执行）
- `internal/sandbox/files.go:504-523`（commit 在取得 `quotaScanMu` 后加 `n - oldSize`）

问题：

一个慢上传 A 在超过 5 秒缓存 TTL 后 begin rename 到最终路径；此时另一个写入 B 触发 `workspaceUsage`，扫描可能已经包含 A 重命名后的文件并缓存了含该文件大小的 usage。A 随后 `commit` 又把 `n - oldSize` 加入该缓存，造成缓存重复计数。后续写入可能被错误拒绝，直到缓存失效或扫描刷新。

建议：

- 将 rename/finalize 与 `reservation.commit` 放在同一个 `quotaScanMu` 临界区，或 commit 时只做 `quotaValid=false` 而不在可能已扫描的缓存上做增量调整（接受一次重扫）。
- 为慢速上传与并发写入扫描增加竞态测试。

#### P3-3 `writeRuntime` 在 local 模式把 `runtime/tmp` 改成 0770 setgid，触发每次写入后的健康修复

位置：

- `internal/sandbox/secure.go:46-69`（`runtimeDirPerm` 本地为 0770 setgid，`runtimeSubdirPerm("tmp")` 为 0750）
- `internal/sandbox/secure.go:920-929`（`writeRuntime` 用 `m.runtimeDirPerm()` 对父目录 `tmp` 调 `mkdirAllBeneathNoSymlinks`）
- `internal/sandbox/path_linux.go:96-129`（`mkdirAllBeneathNoSymlinks` 对已存在组件无条件 `Chmod(perm)`）
- `internal/sandbox/secure.go:693-696`（每次原子写入 manifest）

问题：

local 模式下每次 `writeFileAtomicMeta` 都会写 `tmp/.at-write-manifest-*`，`writeRuntime` 对父目录 `tmp` 传入 0770 setgid 并强制 chmod 已有的 `runtime/tmp`。随后 defer 的 `removeRuntime` 调用 `openRuntimeRoot -> ensureRuntimeDirs`，`runtimeSubdirHealthy` 发现 `tmp` 期望 0750 而实际为 0770 setgid，于是把整个 runtime 目录标记为不健康并重新执行 chown/chmod 全部子目录。结果是每次 API 写文件都触发模式错误和完整 repair；若进程在 repair 前崩溃，`runtime/tmp` 的私有权限边界也被破坏。

建议：

- `mkdirAllBeneathNoSymlinks` 只在创建新组件时设置权限，或按路径顶层组件选择 `runtimeSubdirPerm`（`tmp`/`transfers` 不能使用本地 0770 规则）。
- 为 local 模式原子写入前后断言 `runtime/tmp` 始终为 root:root 0750。

#### P3-4 前端任务视图快速切换后轮询定时器不会重新建立

位置：

- `web/app.js:248-258`（`switchView` 清除 `jobsTimer`）
- `web/app.js:865-888`（`renderJobs` 在签名相同且 `#jobs-body` 存在时提前 return）
- `web/app.js:967-976`（定时器只在重建 DOM 的末尾设置）

问题：

用户在任务页点击另一个视图（例如 Dashboard），旧的任务 DOM 尚未被新响应替换时立即切回任务页。`switchView` 已清除 `jobsTimer`，但 `renderJobs` 因为签名相同且旧 `#jobs-body` 仍存在而在 `:887` 提前返回，跳过了 `:967` 的 `setInterval`。之后 Dashboard 旧响应因 view token 不匹配被丢弃，任务页保持可见但不再每 6 秒刷新状态/输出。

建议：

- 在提前返回之前重新设置/维护轮询定时器，或将“清理旧定时器 + 建立新定时器”与 DOM 重建解耦；切换视图时清理旧内容或记录需要重新 arm 的状态。
- 增加快速切换视图的任务轮询测试（可用 fake timers）。

#### P3-5 CSRF cookie 有效期 24 小时与 7 天会话不一致，长时间空闲后的首个写请求必失败

位置：

- `internal/httpapi/middleware.go:35-49`（CSRF cookie `MaxAge: 24*60*60`）
- `web/app.js:104-110`（`api()` 只在读不到 cookie 时不发送 `X-CSRF-Token`）
- `internal/config/config.go:374`（默认会话 TTL 7 天）

问题：

浏览器会话 cookie 可保持 7 天，但 CSRF cookie 只有 24 小时；用户在 24 小时后打开页面或长时间只停留在一个页面时，第一次 POST/PATCH/DELETE 不会带 CSRF header，后端生成新 cookie 但立即返回 403；用户看到错误后重试才成功。属于可复现的交互功能缺陷。

建议：

- 让 CSRF cookie 生命周期与会话一致，或让前端在 `GET /api/csrf`/任意认证 GET 时刷新并保存 token；`api()` 在缺少 token 的写请求收到 403 后自动获取新 token 重试一次（注意避免无限重试）。
- 增加空闲过期后首个写请求的测试。

#### P3-6 Compose 未透传 `AT_PREPARE_TIMEOUT`

位置：

- `deploy/docker-compose.yml:16-52`
- `deploy/entrypoint.sh:36-40`
- `README.md:207`

问题：

README 将 `AT_PREPARE_TIMEOUT` 作为可配置启动准备超时，但 Compose 环境列表没有该变量，用户设置 `AT_PREPARE_TIMEOUT=600` 在主要 Compose 部署中无效，仍使用默认 300 秒；大工作区启动可能在 chown 超时后退出。

建议：

在 Compose `environment` 中增加 `AT_PREPARE_TIMEOUT: "${AT_PREPARE_TIMEOUT:-300}"`，并同步检查文档示例。

#### P3-7 初始化说明与后端 bootstrap 校验不一致

位置：

- `README.md:185`（“首个用户始终可注册”）
- `web/app.js:376`、`:1321`（UI 提示）
- `internal/httpapi/handlers_auth.go:97-116`（首个注册必须 bootstrap token 或显式不安全回环开关）

问题：

文档/UI 文案让操作者以为首个用户无需配置即可注册并自动成为管理员，但后端在未设置 `AT_BOOTSTRAP_TOKEN` 且未开启 `AT_ALLOW_INSECURE_BOOTSTRAP` 时会拒绝首个注册并返回 403。安装脚本 P2-10 的拒绝逻辑又进一步放大了困惑。

建议：

统一 README、面板文案和后端条件：明确“首个管理员需要初始化令牌；仅在显式本地回环调试开关下免令牌”。

#### P3-8 Docker Reset 忽略旧容器删除错误，可能保留正在写挂载的旧容器

位置：

- `internal/sandbox/manager.go:1013-1018`（`removeManagedExcept` 忽略 `ContainerRemove` 错误）
- `internal/sandbox/manager.go:1144-1150`（Reset 忽略旧容器删除错误）
- `internal/sandbox/manager.go:1152-1180`（随后更新元数据、清空运行时和工作区）

问题：

Reset 在创建并启动新容器后，对旧容器和旧元数据容器执行 `_ = ContainerRemove`，完全忽略错误。如果 Docker daemon 返回暂时性错误或容器仍处于停止/删除中，旧容器可能继续存在甚至运行共享的 `/workspace` 和 runtime bind mounts；而 Reset 继续执行 `resetRuntimeState`/`wipeWorkspace` 并返回成功。旧容器中的进程可能在清理期间或之后修改工作区、重建 jobs/sessions 文件，导致“重置成功”但状态不干净。

建议：

- 对旧容器删除错误记录并返回可重试错误，或在确认旧容器已消失前不要完成 Reset；必要时重试并检查 `ContainerInspect`。
- 在清空运行时/工作区前再次确认没有残留的 managed container 挂载同一数据目录。

#### P3-9 公开 `OpenDirRoot`/`OpenRegularFile` 辅助 API 仍允许内部符号链接跨嵌套 mount 边界

位置：

- `internal/sandbox/secure.go:334-377`（`OpenRegularFile` 对 `/proc/self/fd/...` root 使用 `root.OpenFile`，未做 mount 检查）
- `internal/sandbox/secure.go:619-638`（`OpenDirRoot` 返回的 `*os.Root` 只检查外层目录）
- 历史行为：`internal/sandbox/files.go:72-108` 的 `ensureMountBoundary` 逻辑未在这些导出辅助函数中使用

问题：

`OpenDirRoot(rel)` 使用 `openBeneathNoSymlinks` 打开目录后返回 `os.Root`；`OpenRegularFile(root, child)` 对 `/proc/self/fd` root 调用 `root.OpenFile`，Go `os.Root` 会跟随 root 内部符号链接，且没有 `RESOLVE_NO_XDEV`/嵌套 mount 校验。当前生产代码没有调用这两个公开辅助函数（主要由测试使用），但公开 API 的“不能离开目录/边界”契约不完整，未来调用方可能从站点目录通过内部符号链接读到 workspace 内另一个嵌套挂载点。

建议：

- 统一通过保持的目录 fd 使用 `openat2(RESOLVE_BENEATH|RESOLVE_NO_XDEV|RESOLVE_NO_SYMLINKS)` 打开子路径，或在辅助函数内显式执行 `ensureResolvedMountBoundary`/mount 表检查。
- 如无需公开，缩小导出面并补充访问内部符号链接指向嵌套挂载的测试。

#### P3-10 CI 镜像扫描容器使用可变 tag，供应链仍未完全固定

位置：

- `.github/workflows/docker.yml:147`、`:175`（`aquasec/trivy:0.58.1`）
- `.github/dependabot.yml`（无 `gomod` 条目）
- `.github/renovate.json`（仅覆盖 Dockerfile `pinDigests`，不会重写 workflow `docker run` 镜像引用）

问题：

Round 23 已添加 Renovate/Dependabot 但 PR 扫描步骤仍运行 `aquasec/trivy:0.58.1` tag，tag 可被上游重新指向；且 Dependabot 配置未包含 `gomod`，若只启用 Dependabot，Go 模块依赖不会自动更新。`docker run` 扫描镜像本身也未固定 digest。

建议：

- 将 `trivy` 镜像固定到 digest，并让 Renovate 管理 workflow 中的镜像 digest；为 Dependabot 增加 `gomod` ecosystem 或明确只依赖 Renovate。
- 在 CI 中增加 workflow 镜像 digest/allowlist 校验。

---

## 二、已核查范围与未发现问题

- `internal/auth/auth.go`：用户名/密码校验、bcrypt 72 字节边界、随机 token/API Key、constant-time 比较、Bearer 解析未发现新问题。
- `internal/perm/perm.go`：工具权限位映射与 `ContainerReset` 管理员限制覆盖完整，未发现新问题。
- `internal/db/*.go`：旧 schema 迁移顺序、会话上限、密码轮换事务、最后管理员保护、Key/用户删除、审计批量清理、SQLite sidecar 权限与符号链接防护除用户删除凭证/删除顺序外未发现新的 SQL 注入或数据竞争问题。
- `internal/iputil/proxy.go`：X-Forwarded-For 链解析、可信代理判断和尺寸上限未发现新的绕过。
- `internal/httpapi/middleware.go`、`ratelimit.go`：CSRF 双重提交、Origin 校验、登录限流预占/释放、过期清理未发现新的直接绕过（CSRF 生命周期问题见 P3-5）。
- `internal/httpapi/handlers_keys.go`、`handlers_transfer.go`、`handlers_dashboard.go`、`handlers_auth.go`：Key 生命周期、签名 URL 绑定、上传/下载并发限制、预览 CSP/路径校验、登录初始化逻辑除上述发现外未发现其他高置信度缺陷。
- `internal/mcp/server.go`、`tools.go`：Key hash 复核、Shutdown/取消注册、工具速率限制、审计脱敏、工具参数边界未发现其他新的高置信度缺陷。
- `web/index.html`、`web/style.css`、`web/app.js`：未发现可触发的 DOM XSS（动态值均经过 `esc()` 或 `textContent`，静态资源路径有保护）；发现的前端状态/文档问题见 P3-4、P3-5、P3-7。
- `deploy/entrypoint.sh`、Dockerfile、镜像定义：本地模式目录权限、嵌套 mount 检查、symlink 拒绝和 capability 拆分未发现新的确定性脚本错误；部署入口问题见 P2-10、P2-11、P3-6。
- Git workflows、Dependabot/Renovate 配置除供应商标记问题外未发现新的确定性执行失败。

## 三、测试缺口与修复优先级

1. 第一批：P1-1（MCP 子路径鉴权）、P1-2/P1-3（Docker 进程树清理逃逸）、P1-4（jobs/sessions 存储配额）、P1-5（finalizeJob 死锁）。其中 P1-1 可直接绕过跨 Key session 隔离，应优先修复。
2. 第二批：P2-1（CloseSession 死锁）、P2-2（异常路径配额）、P2-3/P2-4（SSE 子路径与取消竞态）、P2-5（Shutdown 清理 context）、P2-6（删除用户原子性）、P2-7（无界 RemoveAll）、P2-8（EditFile/路径别名锁）。
3. 第三批：P2-9/P2-10/P2-11（构建上下文与部署脚本）、P3 各项（扫描并发、缓存精度、本地权限、前端轮询/CSRF、文档和 CI）。
4. 缺少的测试至少包括：MCP `/message/foo`/`/sse/foo` 跨 Key 与泄漏测试、Docker 进程 supervisor 逃逸测试、finalizeJob/killJob/Reset 并发死锁测试、ExecSession 超时/取消配额测试、Shutdown 期间慢清理测试、删除用户原子失败测试、大目录/大量文件清理测试、SSE 慢请求体取消测试。

## 四、遗留说明

- 本轮未修改生产代码，也未提交任何变更。
- Round 23 已记录的基础镜像 digest 固定仍未在本轮完成；当前 Renovate 配置只能覆盖后续更新，不能证明当前镜像已固定到 digest。
- README 已明确声明共享工作区/运行时模型、拥有 `exec` 权限可读取运行时状态、已启动后台任务不会随密码修改/登出自动终止；这些是已声明设计取舍，本报告未将其重复列为越权问题，但 P1-4 的运行时存储配额绕过仍违反代码中明确设置的存储限制。

---

## 处理记录（2026-12-16）

本轮报告中的 5 个 P1、11 个 P2、10 个 P3 问题均已处理，并补充了回归测试。

### P1
- **P1-1**：`internal/httpapi/server.go` 的 `isLegacyMessagePath`/`isLegacySSEPath` 改为精确匹配，`mcpSessionGuard` 拒绝 `/message/...`、`/messages/...`、`/sse/...` 的额外路径段并返回 404，避免绕过 legacy session 所有权校验或落入未清理的 SSE 子树；新增 `TestLegacyMessageSubpathRejectsCrossKeyInjection`、`TestLegacySSESubpathIsRejected`。
- **P1-2**：`internal/sandbox/exec.go` 的 `execSubreaperScript` 安装 SIGTERM/SIGINT/SIGHUP 处理器，收到信号时执行 `kill_tree`、终止子进程并退出；`killContainerExecToken` 的 TERM 等待窗口扩大到 3 秒；新增 `TestExecSubreaperSignalKillsEscapedDescendant`。
- **P1-3**：`internal/sandbox/supervisor.go` 增加 Python supervisor 硬化：root 下 supervisor 降低到 UID 65534 并保留 `CAP_KILL`/`CAP_SETUID`，命令子进程恢复 root 后移除 `CAP_KILL`/`CAP_SETUID` 并设置 `no_new_privs`，子进程以新 session 启动，无法终止 supervisor 或通过父进程链逃逸；exec/job/session 三条路径复用同一硬化逻辑；同时修复已存在且为空的 stale local cgroup 被复用后杀死新成员的问题；新增 `TestExecSubreaperProtectsSupervisorFromCommandKill`。
- **P1-4**：`finalizeJob` 新增 jobs 运行时存储配额检查并移除超限任务的超大文件；`ExecSession` 运行期间每秒检查 session 存储配额并在超限时终止会话；`StartJobReconciler` 增加 10 秒周期的 `enforceRuntimeStorageQuota`，超限时清理已完成历史并终止持续超限的运行中任务/会话；新增 `TestLocalSessionPeriodicQuotaKillsOverLimitSession`、`TestFinalizeJobEnforcesJobsStorageQuota`。
- **P1-5**：重写 `finalizeJob` 锁顺序：先按 `lifecycle -> jobLock` 完成进程清理，随后释放 `lifecycle` 与 `jobLock` 再执行 workspace/session/jobs 配额检查，最后只持 `jobLock` 更新数据库状态并释放；`trimJobHistoryForUser` 改到锁外执行；新增 `TestFinalizeJobKillJobResetDoNotDeadlock`。

### P2
- **P2-1**：`CloseSession` 拆分为持锁的 `closeSessionLocked`，`closeOrphanSession` 改在获取 `lifecycle.RLock` 后复用 `closeSessionLocked`，消除递归获取读锁与 `sessInitMu` 自锁；新增 `TestCloseSessionConcurrentResetNoDeadlock`。
- **P2-2**：`ExecSession` 在所有 post-start 返回路径统一通过 defer 释放 lifecycle、失效缓存并执行 workspace/session 配额检查；`Exec` 同样通过 defer 覆盖 Docker Exec inspect/attach 早退、超时和取消路径；新增 `TestLocalSessionTimeoutEnforcesWorkspaceQuota`。
- **P2-3**：与 P1-1 统一使用精确 legacy SSE 路径，`/sse/foo` 直接返回 404，确保所有实际进入 legacy SSE handler 的请求都执行容量预检、取消注册、清理与统一超时规则。
- **P2-4**：`internal/mcp/server.go` 增加 `closedSessions` 关闭 tombstone；`CancelSessionCalls` 将 session 标记关闭并取消当前调用，`beginToolCallSessionState` 在注册新工具调用时原子拒绝已关闭 session 的延迟派发；新增 `TestCancelSessionCallsRejectsLateRegistration`、`TestCancelSessionCallsCancelsActiveRegistration`。
- **P2-5**：账号修改密码、登出所有设备、管理员重置密码、删除用户、设置回滚等清理 context 统一基于 `s.operationContext()`，Shutdown 时立即取消；`Manager.SetNetwork` 回滚改用调用方 ctx；新增 `TestShutdownCancelsAccountCleanupContext`。
- **P2-6**：删除用户改为在 `adminMu` 内先执行 `DeleteUserAtomic`（与 sessions/mcp_keys 级联删除同一事务），删除失败不再提前撤销凭证；`DeleteUserAtomic` 不再删除 `session_owners`，新增 `HasUserRuntimeResiduals`，账号已删除但存在 jobs/session_owners 残留时允许再次 `DELETE` 重试清理；新增 `TestDeleteUserCleanupCanBeRetriedAfterResidualFailure`、`TestDeleteUserAtomicLastAdminFailureKeepsCredentials`、`TestHasUserRuntimeResiduals`。
- **P2-7**：新增 `removeRuntimeAllContext`；`CloseSession`、`closeOrphanSession`、`sessionState` 清理、`cleanupInvalidJobEntries`、`cleanupOrphanJobFiles`、`removeJobFilesRoot`、`wipeRuntime` 全部改用支持 ctx、分批读取的 `removeAllContext` 路径。
- **P2-8**：工作区写锁改为基于 `canonicalMountPath` 的物理路径索引，符号链接别名映射到同一锁；`EditFileContext` 在整个读改写事务期间持锁并调用内部 `writeFileAtomicMetaLocked`；`MoveFile`/`Delete` 采用排序后的多路径锁；新增 `TestConcurrentEditFilePreservesBothEdits`、`TestWorkspacePathLocksCanonicalizeInternalSymlinks`。
- **P2-9**：`.dockerignore` 改为 `**/.env`、`**/.env.*`、`**/*.db*`、`**/*.pem`、`**/*.key`、`**/*.crt`、`**/*.p12`、`**/*.pfx` 递归规则，并保留 `!**/.env.example` 例外。
- **P2-10**：`deploy/install.sh` 校验 `AT_DB_PATH` 为绝对路径且位于 `AT_DATA_HOST` 内；通过 sandbox 镜像在只读挂载内检查数据库存在性，避免宿主机 0750 目录权限误判；与后端一致接受 `AT_ALLOW_INSECURE_BOOTSTRAP=true` 显式本地初始化开关。
- **P2-11**：`deploy/install.sh up` 对 `AT_SANDBOX_IMAGE` 执行 `docker image inspect`，缺失时自动 `docker pull`，失败时输出 GHCR 登录指引并退出。

### P3
- **P3-1**：`workspaceUsage` 与 `archiveDir` 遇到并发删除导致的 `os.IsNotExist` 时跳过该条目，不再令配额检查或归档失败。
- **P3-2**：`writeFileAtomicMetaLocked` 将 rename/link 与 `reservation.commitLocked` 放入同一个 `quotaScanMu` 临界区，避免并发扫描与增量提交重复计数。
- **P3-3**：`mkdirAllBeneathNoSymlinks` 只对新建组件执行 `Chmod`；`writeRuntime` 按顶层目录选择 `runtimeSubdirPerm`，local 模式不再把 `runtime/tmp` 改成 0770 setgid；新增 `TestLocalRuntimeTmpPermissionsStayPrivate`。
- **P3-4**：`web/app.js` 抽出 `armJobsTimer()`，`renderJobs` 提前返回时重新建立轮询定时器。
- **P3-5**：CSRF cookie 有效期改为跟随 `SessionTTL`（默认 7 天），middleware 与 `/api/csrf` 共用 `setCSRFCookie`；前端 `api()` 在写请求收到 403 时刷新 CSRF 并自动重试一次；新增 `TestCSRFCookieUsesSessionTTL`、`TestCSRFGenerationMiddlewareUsesSessionTTL`。
- **P3-6**：`deploy/docker-compose.yml` 增加 `AT_PREPARE_TIMEOUT: "${AT_PREPARE_TIMEOUT:-300}"` 透传。
- **P3-7**：统一 README 与 `web/app.js` 初始化文案，明确首个管理员需要初始化令牌，仅显式本地回环调试开关下可免令牌。
- **P3-8**：`Reset` 不再忽略旧容器删除错误：记录旧容器、旧元数据容器与 `removeManagedExcept` 的删除错误，失败时回滚新容器并尝试恢复旧容器名称，在清理运行时/工作区前返回错误。
- **P3-9**：`OpenDirRoot` 额外拒绝目标路径位于嵌套 mount 或目标子树内存在嵌套 mount（忽略 workspace 根自身挂载），避免经其返回的 root 内符号链接跨 mount 边界。
- **P3-10**：workflow 中 Trivy 固定到 `aquasec/trivy:0.58.1@sha256:ab70a02200597efa04748f210f793936eb647cbcdb0ea69cc30b226d6f5a22c7`；Dependabot 增加 `gomod` 条目；Renovate 增加 custom regex manager 维护 workflow 中的 Trivy digest。

### 新增测试
- `internal/httpapi/round24_test.go`
- `internal/mcp/round24_test.go`
- `internal/db/round24_test.go`
- `internal/sandbox/round24_test.go`

### 验证记录
- 静态检查：`gofmt -l .` 无输出；`git diff --check`、`node --check web/app.js`、`sh -n deploy/entrypoint.sh`、`bash -n deploy/install.sh`、`.github/renovate.json` JSON 解析、`go vet ./...`、`go build ./...` 全部通过。
- 全量 race 测试：`go test -race -count=1 -p 1 ./...` 全部通过（auth 3.504s、config 1.432s、db 8.129s、httpapi 86.477s、iputil 1.012s、mcp 1.345s、perm 1.012s、sandbox 41.753s）。
- 说明：当前环境无法进行 Docker 模式集成测试，P1-2/P1-3 通过本地执行 Python subreaper 脚本级回归测试验证；无 `python3` 的自定义沙箱镜像仍走兼容回退路径。P1-4 已补齐任务终结、会话运行期与后台周期检查，要获得运行中写入的硬上限仍需文件系统/卷级 quota。基础镜像 digest 固定仍是 Round 23 已记录的未完成项。
