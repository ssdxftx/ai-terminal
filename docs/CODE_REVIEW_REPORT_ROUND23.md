# 代码审查报告（Round 23）

审查日期：2026-12-16

本轮为只读审查，未修改任何生产代码。范围覆盖 `cmd/`、`internal/`、`web/`、`deploy/`、Dockerfile、镜像定义、GitHub Workflows、README 以及全部测试文件；同时逐项复核了 Round 22 修复后的回归风险。

验证基线（当前工作区，无代码变更）：

```text
gofmt -l .                                      # 无输出
git diff --check                                # 通过
go vet ./...                                    # 通过
go build ./...                                  # 通过
node --check web/app.js                         # 通过
sh -n deploy/entrypoint.sh                      # 通过
bash -n deploy/install.sh                       # 通过
go test -race -count=1 -p 1 ./...               # 全部通过（auth 3.506s, config 1.051s,
                                                # db 8.096s, httpapi 65.501s, iputil 1.011s,
                                                # mcp 1.179s, perm 1.012s, sandbox 12.505s）
```

## 结论概览

- 发现 4 个 P1 缺陷：旧数据库升级迁移失败、Key 轮换后旧凭据仍可执行工具、删除用户慢清理前凭据仍有效、`container_reset` 脱离取消与关闭生命周期。
- 发现 16 个 P2 缺陷：配额缓存回归、后台任务启动/终止竞态、进程清理标记绕过、local Exec 生命周期锁提前释放、用户生命周期屏障并发缺陷、logout-all 生命周期缺口、Key 创建 TOCTOU、WalkDir 单目录内存放大、访问策略缓存竞态、流式请求体读超时、关闭竞态、legacy SSE 取消缺口、Docker Exec 超时逃逸、会话清理与 Reset 竞态、MCP 流取消注册窗口、登录限流顺序。
- 发现 24 个 P3 缺陷/一致性问题：覆盖路径辅助函数、搜索预算与根目录跳过、配额并发记账、辅助操作生命周期锁、MCP 取消/可观测性、bcrypt 槽失败空响应、Origin/CSP 细节、清理超时与状态映射、前端状态竞态、安装脚本与 Compose 配置、镜像供应链。
- 未发现可直接利用的前端 XSS；动态 HTML 基本都经过 `esc()` 或 `textContent`，静态资源路径也做了 `..` 与保留前缀拦截。
- 现有 race 测试全部通过，但旧库迁移、慢请求体、真实反向代理、Docker 模式集成、`env -i setsid` 逃逸、部分成功 500 响应、前端快速切换视图等路径缺少测试覆盖。

---

## 一、缺陷清单

### P1

#### P1-1 旧数据库升级时迁移在建列前创建 `user_id` 索引，服务无法启动

位置：

- `internal/db/db.go:221-222`
- `internal/db/db.go:229-239`
- 历史 schema：`df45247:internal/db/db.go` 的 `jobs` 表没有 `user_id`/`key_id`

问题：

`migrate()` 先执行 `CREATE INDEX IF NOT EXISTS idx_jobs_user_status ON jobs(user_id, status)` 与 `idx_jobs_user_finished ON jobs(user_id, finished_at)`，之后才通过 `ensureColumn` 给旧 `jobs` 表补 `user_id`/`key_id`。SQLite 创建索引时会立即校验列是否存在，旧数据库升级到本版本会在 `db.Open` 阶段返回 `no such column: user_id`，进程直接退出。

影响：

已有部署无法完成升级启动。现有迁移测试只覆盖新库，未覆盖旧 schema 升级路径。

建议：

把这两条索引移动到 `ensureColumn` 循环之后，与 `idx_jobs_user_created` 一起创建；增加“旧 `jobs` 表无 `user_id`/`key_id` 时升级成功”的迁移测试。

#### P1-2 API Key 轮换后旧 Key 的慢请求仍可执行工具

位置：

- `internal/mcp/server.go:415-420`（`wrap` 只重新读取 Key 并按 ID/Enabled/UserID 校验）
- `internal/db/keys.go:133-151`（`GetKeyForCall` 返回 `key_prefix` 但不读取 `key_hash`）
- `internal/db/keys.go:160-175`（`UpdateKeySecret` 只替换 `key_prefix/key_hash`）
- `internal/httpapi/server.go:869-937`（`mcpAuth` 在读取请求体前完成鉴权并写入旧 Key 快照）
- `internal/httpapi/handlers_keys.go:201-238`（`handleRotateKey` 更新后调用 `closeKeyStreams`）

问题：

`mcpAuth` 用旧 Bearer Token 查询到 Key 并写入请求上下文；客户端随后慢速上传请求体，或请求停留在中间件调度间隙时，管理员执行 rotate。`UpdateKeySecret` 保留 Key ID、启用状态、权限和用户不变，只改变前缀与哈希。慢请求随后进入 `wrap`，`GetKeyForCall` 返回的仍是同一 Key ID 且 `Enabled=true`、用户一致，`wrap` 不比较 `KeyPrefix` 或完整 `KeyHash`，因此旧 Token 的请求继续执行工具。

影响：

已轮换失效的旧 API Key 仍能以原有权限执行命令、读写文件、创建后台任务等操作，属于凭证撤销绕过；与 Round 22 P1-1 的取消注册修复形成残留窗口。

建议：

在 `mcpAuth` 上下文保留完整 `KeyHash` 或 Key generation/version；`wrap` 在 `GetKeyForCall` 后比较 `KeyHash`（或 generation）与认证快照，不一致立即拒绝。也可以在 `mcp_keys` 增加每次 rotate/update/disable 递增的 `key_version`，所有授权路径绑定该版本。增加“旧 Key 慢请求 → rotate → body 到达”的 `/mcp`、`/mcp/rpc`、legacy `/message` 回归测试。

#### P1-3 删除用户时，慢清理完成前目标账号的凭证与活跃流仍有效

位置：

- `internal/httpapi/handlers_admin.go:205-270`
- `internal/httpapi/handlers_admin.go:236-253`（先执行最长 30s+30s 的 KillUserJobs/CloseUserSessions）
- `internal/httpapi/handlers_admin.go:255-270`（之后才 `DeleteUserAtomic` 和 `closeUserStreams`）

问题：

删除用户流程在 `BeginUserLifecycle` 之后先执行后台任务终止和 runtime shell 清理，直到慢清理成功后才执行 `DeleteUserAtomic` 删除面板会话和 MCP Key，之后才调用 `closeUserStreams`。`BeginUserLifecycle` 只阻止新的 session/job 创建，不阻止面板会话继续调用 API，也不阻止已有 MCP Key 调用 `wrap` 执行工具。

影响：

在清理窗口内，被删除账号（包括管理员账号）仍可用旧面板会话访问管理员接口，仍可用旧 MCP Key 执行命令、写文件或发起新工具调用；如果清理耗时或失败，撤销窗口进一步扩大。删除账号的应急撤销语义被破坏。

建议：

在进入慢清理前先撤销凭证并让旧请求失效：例如先删除 sessions/mcp_keys 或标记用户 `deleting` 并在 `withAuth`/`mcpAuth`/`wrap` 中拒绝；同时调用 `closeUserStreams` 取消活跃调用。慢清理失败时返回部分成功状态并保留可重试清理路径。

#### P1-4 `container_reset` 使用 `WithoutCancel`，撤销、降权和 Shutdown 无法终止重置

位置：

- `internal/mcp/tools.go:629-650`（第 638 行 `context.WithTimeout(context.WithoutCancel(ctx), 9*time.Minute)`）
- `internal/mcp/server.go:173-206`（Shutdown 取消并等待 activeCalls）
- `internal/mcp/server.go:405-456`（wrap 依赖 callCtx 取消撤销）
- `internal/httpapi/handlers_dashboard.go:63-71`、`:98-104`（HTTP 管理操作同样使用 `WithoutCancel`）

问题：

`handleContainerReset` 丢弃了 MCP 调用 ctx 的取消信号，并在取得 `LockAdminOps` 后没有再次检查 `ctx.Err()` 或重新校验 Key/角色。管理员 Key 在重置执行期间被禁用、删除、轮换，用户被降权，或服务进入 Shutdown 时，取消函数无法终止 `Reset`，最多可持续 9 分钟。HTTP 的 reset/network 路径也存在类似脱离请求取消的行为。

影响：

被撤销的管理员凭证仍可完成重置或清空工作区；服务 Shutdown 只等待 10 秒，之后 `main` 会继续关闭数据库、Docker 客户端和 sandbox，重置协程仍可能访问已关闭资源。

建议：

MCP 工具不要使用 `context.WithoutCancel(ctx)`，应基于 `ctx` 派生带 9 分钟上限的操作 context，并在取得管理操作锁后、执行 `Reset`/wipe 前检查取消与 Key/角色 generation。HTTP 管理操作如需在客户端断开后继续，应绑定到独立的服务器生命周期 context，并在 Shutdown 前取消或等待其完成。

### P2

#### P2-1 命令/会话/任务完成后不再失效配额缓存，5 秒内可绕过配额

位置：

- `internal/sandbox/files.go:527-562`（`enforceWorkspaceQuota` 复用有效缓存，仅超过 90% 才重扫）
- `internal/sandbox/secure.go:774-786`（`enforceSessionStorageQuota` 同样复用缓存）
- `internal/sandbox/exec.go:207-217`
- `internal/sandbox/local.go:295-299`
- `internal/sandbox/session.go:599-608`
- `internal/sandbox/jobs.go:630-636`

问题：

Round 22 为提高性能移除了命令、会话和任务完成路径上的 `invalidateWorkspaceUsage` / `invalidateSessionQuota`。但配额检查仍复用 5 秒 TTL 的缓存，并且只在缓存值超过 90% 或过期时才重扫。先建立低使用量缓存，再在 5 秒内执行一条写入大量数据的命令，命令完成后的配额检查会直接复用旧低值并返回成功，留下超配额文件；会话存储配额存在同样窗口。

影响：

Workspace 配额和 runtime/sessions 配额在缓存窗口内失效，单条命令即可突破限制并占用磁盘；已有测试只覆盖空缓存首次检查。

建议：

在 `Exec`、local exec、`ExecSession` 和后台任务终结后显式失效配额缓存，或让命令完成后的配额检查强制全量扫描并更新缓存；缓存只用于 API 预留路径。补充“已有低值缓存 → 命令写入超配额 → 必须返回 ErrQuotaExceeded”的回归测试。

#### P2-2 `StartBackground` 与 `JobKill` 启动/终止竞态，killed 任务仍可能启动并脱离跟踪

位置：

- `internal/sandbox/jobs.go:105-183`（先插入 DB 行，再写脚本并启动 wrapper）
- `internal/sandbox/jobs.go:117`（wrapper 仅检查 `.cancel` 文件）
- `internal/sandbox/jobs.go:923-957`（`killJob` 不写 `.cancel`）
- `internal/sandbox/jobs.go:185-209`（`abortBackgroundStart` 确认无进程后删除 `.cancel`）
- `internal/sandbox/jobs.go:157-163`（启动使用 detached `launchCtx`）

问题：

1. `StartBackground` 在 `CreateJobLimited` 插入 running 行后、wrapper 实际启动前，`killJob` 可能扫描不到进程，直接将任务标记为 killed 并释放存储；`killJob` 不写 `.cancel`，随后 wrapper 启动时看不到取消标记，命令继续运行。
2. `abortBackgroundStart` 写入 `.cancel` 后，如果在扫描阶段确认没有进程，会调用 `removeJobFiles` 删除包括 `.cancel` 在内的文件；迟到的 wrapper 仍可能启动并绕过取消标记。
3. `StartBackground` 启动阶段使用脱离调用 ctx 的 `launchCtx`，在 Key/用户撤销或 Shutdown 时仍可能继续创建任务行和启动 wrapper。

影响：

任务状态显示为 killed、存储已释放，但后台进程仍在运行，且不再受状态/配额/清理跟踪；撤销后的调用仍能启动后台命令。

建议：

`killJob` 在扫描进程前先原子写入 `.cancel` 并保留到确认 wrapper 退出；`StartBackground` 在创建任务、写脚本和启动前检查调用 ctx 与 Key/用户 generation；用 per-job 启动状态机或锁串行化 Start/Kill，并避免在确认 wrapper 已终止前删除 `.cancel`。补充 Start 与 Kill 并发测试。

#### P2-3 会话/任务进程清理依赖可修改的 env/cmdline/fd，`env -i setsid` 可逃逸

位置：

- `internal/sandbox/local.go:949-990`（`localPIDMatchesSession` / `localPIDMatchesJob`）
- `internal/sandbox/session.go:1117-1187`、`:1609-1708`（扫描与 kill 脚本）
- `internal/sandbox/jobs.go:970-1011`（job 扫描与 kill 脚本）
- `internal/sandbox/local.go:302-323`（`execRawLocal` 启动 session/job wrapper 时未使用 cgroup）

问题：

会话和后台任务的进程发现依赖命令行包含 `sessions/<id>` / `jobs/<id>.sh`、环境变量 `AT_SESSION_ID` / `AT_JOB_ID`、或 stdin 指向 FIFO。沙箱命令可以执行 `env -i setsid sh -c 'sleep 3600' >/dev/null 2>&1 &`，使子进程同时丢失这些标记并脱离进程组；local 模式下 session/job 的 `execRawLocal` 也没有使用 cgroup，因此 `CloseSession`/`killJob` 会报告成功但子进程仍存活。Docker 模式同样可被 `env -i` 绕过标记匹配。

影响：

用户可在会话/任务终止后继续保留后台进程，占用 CPU、内存和 PIDs；在 local 非容器或非 root 场景下直到 Reset 都可能无法清理。

建议：

为每个 foreground exec、session shell 和 background job 分配独立 cgroup（Docker 模式可使用容器内独立 cgroup 或可靠 PID namespace 层级），终止时直接 `cgroup.kill`；环境变量和命令行标记只作为辅助。local 的 session/job wrapper 启动也应进入受管理 cgroup。补充 `env -i setsid` 逃逸测试。

#### P2-4 local Exec/ExecSession 提前释放 lifecycle 读锁，Reset/wipe 与运行中命令并发

位置：

- `internal/sandbox/local.go:242-255`（`onStarted()` 在 `cmd.Start()` 后立即释放读锁）
- `internal/sandbox/exec.go:96-97`（`execLocal` 传入 `releaseLifecycle`）
- `internal/sandbox/session.go:492-501`（`ExecSession` 写完 FIFO 后释放 lifecycle 读锁）
- `internal/sandbox/local.go:594-653`（`resetLocal` 持写锁后杀进程并 wipe）

问题：

Docker 模式 `Exec` 会持有 lifecycle 读锁直到容器 exec 结束；local 模式在命令启动后立刻调用 `onStarted` 释放读锁。Reset 取得写锁后只向 `localProcs` 和 PID 文件发送 SIGKILL，不等待所有后代退出，也不直接杀死 exec 的 cgroup，然后执行 `wipeWorkspace`。运行中的命令或其脱离进程组/`setsid` 后代仍可在 wipe 期间或之后写工作区。`ExecSession` 也在命令实际执行前释放了 lifecycle 读锁。

影响：

Reset 返回成功后工作区仍可能出现并发写入文件；local 与 Docker 的 Reset 语义不一致。

建议：

local 模式在命令结束前保持 lifecycle 读锁，或在 Reset 中先取消并强制杀灭所有相关 cgroup/进程并等待退出，再执行 wipe；`ExecSession` 需要明确其命令期间与 Reset 的同步策略，至少保证 Reset 不会在会话命令仍可写工作区时执行 wipe。

#### P2-5 并发调用 `BeginUserLifecycle` 时后续调用者不等待排空屏障

位置：

- `internal/sandbox/manager.go:281-313`
- `internal/sandbox/manager.go:319-346`（`beginUserOperation`）

问题：

第一个 `BeginUserLifecycle` 设置 `count=1` 并阻塞等待 `g.rw.Lock()` 排空已有 readers；第二个并发调用看到 `count != 0`，只将 `count` 增加到 2、`first=false`，立即返回，不等待 `g.rw` 写锁。第二个调用者因此可以在旧 session 创建/后台任务启动仍持有读侧时执行清理，破坏凭证轮换或删除账号的串行化语义。

影响：

并发修改密码、删除账号或管理员清理同一用户时，后续清理可能在旧操作发布资源之前完成，留下撤销后的 runtime shell 或后台任务。

建议：

用每用户互斥量串行化整个生命周期窗口，或让所有 `BeginUserLifecycle` 调用者在返回前等待同一个排空屏障（例如共享一次 writer 获取完成信号）。补充并发两个 `BeginUserLifecycle` 的回归测试。

#### P2-6 `logout-all` 未使用用户生命周期门禁，清理期间新建的 runtime shell 可能残留

位置：

- `internal/httpapi/handlers_account.go:130-145`
- `internal/sandbox/session.go:1399-1443`（`CloseUserSessions` 先取快照再关闭）
- `internal/sandbox/session.go:200-230`（sessionState 的 `beginUserOperation`）

问题：

`logout-all` 直接删除面板会话并调用 `CloseUserSessions`，没有像修改密码/删除用户那样持有 `BeginUserLifecycle`。用户仍有效的 MCP Key 可并发调用 `session_create`/`exec_session`，在 `CloseUserSessions` 取得快照之后创建新会话；接口返回 `sessions_closed: true`，但新 shell 仍存活。

影响：

“登出所有设备”后的 runtime shell 清理不完整，留下可继续执行的持久会话。

建议：

在 `CloseUserSessions` 外层持有 `s.mgr.BeginUserLifecycle(user.ID)`，并在清理前取快照；如果产品要求同时撤销 MCP 访问，再调用 `closeUserStreams` 并撤销密钥。补充 logout-all 与 session 创建并发测试。

#### P2-7 创建 API Key 的用户生命周期检查存在 TOCTOU，轮换后仍可能生成新密钥

位置：

- `internal/httpapi/handlers_keys.go:79-115`
- `internal/httpapi/handlers_account.go:88-94`（修改密码持有 `BeginUserLifecycle`）
- `internal/httpapi/handlers_admin.go:116-123`（管理员重置密码持有 `BeginUserLifecycle`）

问题：

`handleCreateKey` 在 `keyMu` 前检查一次 `UserLifecycleBlocked`，插入 Key 后再检查一次，但没有在检查+插入全程持有用户生命周期读侧。若密码轮换在第一次检查后开始并在 `CreateKeyLimited` 之前/期间完成，旧会话的创建密钥请求可能在轮换事务之后插入新 Key；第二次检查若轮换已经结束，`UserLifecycleBlocked` 返回 false，新 Key 保留。

影响：

密码轮换/重置后旧会话仍可签发新的有效 MCP Key，凭证撤销不完整。

建议：

为 Key 创建增加用户生命周期读侧操作（检查+插入期间持有，阻止 `BeginUserLifecycle` 写侧并发），或在插入事务中校验用户凭证 generation/epoch。补充“旧会话创建 Key 与修改密码并发”的测试。

#### P2-8 `fs.WalkDir` 在单目录内一次性读取全部条目，绕过条目上限并可能耗尽内存

位置：

- `internal/sandbox/files.go:336`（workspace usage 扫描）
- `internal/sandbox/secure.go:795`（session 配额扫描）
- `internal/sandbox/secure.go:854`（runtime 临时文件清理）
- `internal/sandbox/search.go:226`（搜索）
- `internal/sandbox/archive.go:182`（归档遍历）
- `internal/sandbox/jobs.go:243`、`:1152`、`:1199`（jobs 存储/清理）
- `internal/sandbox/manager.go:616`（`wipeRuntime` 使用 `ReadDir(-1)`）

问题：

`os.Root.FS()` 的 `ReadDir` 会读取整个目录条目；`fs.WalkDir` 在进入回调前一次性取得当前目录的全部 `DirEntry`。`maxWorkspaceScanEntries`、`maxSearchEntries`、`maxArchiveEntries`、`maxRuntimeScanEntries` 都在回调中计数，无法阻止单个目录内海量条目（例如零字节文件不触发字节配额）造成控制进程内存放大。`wipeRuntime` 的 `ReadDir(-1)` 同样无上限。

影响：

沙箱用户可在 workspace、jobs 或 sessions 下创建大量条目，触发控制进程 OOM；条目上限在内存分配之后才生效。

建议：

使用按批 `ReadDir(256/512)` 的自定义遍历器替代 `fs.WalkDir(root.FS(), ...)`，在读取下一批前完成条目计数、取消检查和挂载边界判断；`wipeRuntime` 改为分批读取并在每批删除后继续。补充“单目录大量条目”的资源上限测试。

#### P2-9 访问策略缓存存在加载覆盖竞态，禁用临时访问后仍可能继续签发链接

位置：

- `internal/sandbox/access.go:23-57`（缓存未命中时释放 `accessMu` 读取数据库，随后重新加锁写回）
- `internal/sandbox/transfer.go:49-58`（`InvalidateAccessCache` 只清标记）
- `internal/httpapi/handlers_admin.go:450-460`（保存设置后调用 `InvalidateAccessCache`）

问题：

`AccessPolicy` 在缓存未命中时先释放 `accessMu` 读取 settings，再在锁内写入缓存。若管理员并发执行 `SetAccessPolicy(false, ...)` 并调用 `InvalidateAccessCache`，旧加载可能在其后写回 `accessValid=true` 和旧的 enabled/maxTTL。`InvalidateAccessCache` 也没有版本号，无法阻止旧加载覆盖新结果。

影响：

管理员禁用临时上传/预览/下载链接后，最多 5 秒内仍可能按旧策略签发或验证签名链接；并发的设置刷新也可能互相覆盖。

建议：

引入递增 generation/版本号并在加载前后校验，或持有 `accessMu` 完成加载与写回（若避免锁内 I/O，则使用双检版本）；`InvalidateAccessCache` 递增版本。补充“并发禁用与缓存加载”的测试。

#### P2-10 `ReadTimeout=0` 下流式路径缺少请求体读超时，慢请求体可长期占用连接

位置：

- `cmd/server/main.go:122-134`（服务级 `ReadTimeout: 0`）
- `internal/httpapi/server.go:639-677`（`setResponseDeadlines`）
- `internal/httpapi/server.go:643-645`（任何 `/sse` 前缀直接返回）
- `internal/httpapi/server.go:646-654`（GET `/mcp` 不设置读 deadline）

问题：

服务级 `ReadTimeout` 改为 0 以支持长连接流式响应，但 `setResponseDeadlines` 对任何以 `/sse` 开头的路径直接返回，不设置读写 deadline；`GET /mcp` 也跳过读 deadline。客户端可访问 `/sseXYZ` 等未匹配路由或带请求体的 `GET /sse`/`GET /mcp`，只发送请求头并声明较大 `Content-Length`，在 handler 返回/401 后由 net/http 为复用连接排空请求体；此时没有读超时，可长期占用 goroutine 和文件描述符。

影响：

未认证或已认证客户端可制造慢请求体资源耗尽，尤其 `/sse` 前缀还会绕过默认 30 秒读超时。

建议：

只对明确的 `GET /sse`/`GET /sse/` 长流路径放宽写 deadline，不把整个 `/sse` 前缀直接返回；对长流路径明确拒绝带请求体的 GET（`ContentLength > 0` 或 Transfer-Encoding chunked），或为请求体读取设置有限 deadline；`GET /mcp` 同样拒绝或限制请求体。补充慢请求体测试。

#### P2-11 Shutdown 等待超时被忽略，后台清理可能继续访问已关闭资源

位置：

- `cmd/server/main.go:155-183`（`WaitBackground` 的 `DeadlineExceeded` 被条件过滤）
- `cmd/server/main.go:276-293`（`cleanupSessions` 不接收 per-operation context）
- `internal/db/audit.go:46-63`（`DeleteAuditBefore` 最多 1000 批，无 context 参数）

问题：

`mgr.WaitBackground` 超时返回 `context.DeadlineExceeded`，但 `main` 用 `err != nil && !errors.Is(err, context.DeadlineExceeded)` 过滤掉该错误，不打印告警；随后继续等待 `background` 最多 10 秒并关闭数据库/Docker 客户端。`cleanupSessions` 在 ticker 触发后执行 `CleanupExpiredSessions`、`RestrictFiles`、`DeleteAuditBefore` 期间不检查取消，`DeleteAuditBefore` 也没有 ctx 参数，可能在大批量审计清理时超过关闭等待窗口。

影响：

关闭阶段后台 goroutine 仍可能访问已关闭的 SQLite 或 Docker 资源，产生错误或延长退出；运维日志也无法看到超时原因。

建议：

`WaitBackground` 超时至少记录告警，仅忽略 `context.Canceled`；给 `DeleteAuditBefore` 和 `cleanupSessions` 增加 context，每批删除前检查取消；关闭流程应等待后台 goroutine 真正退出后再关闭 store，或在强制关闭时记录并避免并发 SQL。

#### P2-12 legacy SSE 会话断开后，已派发的工具调用不会被取消

位置：

- `internal/httpapi/server.go:998-1007`（legacy SSE 流退出只取消请求 ctx 并解绑 session）
- `internal/mcp/server.go:555-557`（注释确认 mcp-go legacy SSE 使用 detached context）
- `mcp-go v1.7.0 server/sse.go:767-804`（`handleMessage` 使用 `context.WithoutCancel` 派生 `messageCtx`，不绑定 `session.done`）

问题：

mcp-go 的 legacy SSE `handleMessage` 在 POST `/message` 返回 202 后，用脱离 HTTP 请求取消的 context 在 goroutine 中执行工具；`streamGuard`/`mcpSessionGuard` 的取消只作用于 HTTP 请求 context，无法传递到 `messageCtx`。客户端关闭 `/sse` 或丢弃 POST 请求后，正在执行的 `exec`/`run_code` 仍运行到工具超时（最长 1 小时），继续占用 exec 槽位、沙箱进程和工作区。

影响：

客户端断开不能释放命令资源，可被用于资源耗尽；与流式取消语义不一致。

建议：

为 legacy SSE 建立 `sessionID -> 活跃 call cancel` 关联，在 SSE 连接退出或会话关闭时取消该会话所有活动调用；或让 `/message` 的调用绑定到 session done 信号。保留 Key 撤销/Shutdown 取消路径。增加“关闭 legacy SSE 后运行中 exec 被终止”的测试。

#### P2-13 Docker Exec 超时不触发进程清理，token 标记也可被命令剥离

位置：

- `internal/sandbox/exec.go:113-123`（通过环境变量 `AT_EXEC_TOKEN` 标记进程）
- `internal/sandbox/exec.go:144-179`（只在 `runCtx.Done()`/attach 错误/inspect 错误时调用 `killContainerExecToken`）
- `internal/sandbox/exec.go:204-217`（exit 124/137 只标记 `TimedOut`）
- `internal/sandbox/exec.go:221-265`（清理脚本仅按环境变量匹配）

问题：

命令在内部 `timeout -s KILL` 到期前启动 `setsid` 分离进程并重定向输出，内部 timeout 返回 124 后，`Exec` 看到 attach 完成且 exec 不再运行，不会调用 `killContainerExecToken`；分离进程继续存活。清理脚本依赖 `/proc/<pid>/environ` 中的 `AT_EXEC_TOKEN=...`，命令可通过 `env -i setsid ...` 清除该变量，使取消路径也无法发现后代。

影响：

Docker 模式存在超时逃逸，重复调用可耗尽容器 PID/内存/工作区资源；local 模式在 `cmd.Wait()` 后通过 cgroup cleanup 杀死后代，Docker/local 行为不一致。

建议：

无论 exit 124/137、正常退出还是取消，只要检测到超时或可能残留后代就执行基于容器内 PID namespace/cgroup 的整树清理；不要仅依赖进程可修改的环境变量；优先为每次 exec 使用独立 cgroup 或不可篡改的进程树/会话记录。

#### P2-14 会话清理与 Reset/session ID 复用存在竞态

位置：

- `internal/sandbox/session.go:1193-1353`（`CleanupOrphanSessions` 收集候选后释放 `sessInitMu`，再发布 tombstone/杀进程）
- `internal/sandbox/session.go:1357-1394`（`CloseSession` 仅在删除前检查一次 `sessionCurrent`，无 lifecycle 读锁）
- `internal/sandbox/session.go:1509-1598`（`closeOrphanSession` 类似）
- `internal/sandbox/manager.go:1153-1192`（`resetRuntimeState` 清空 sessions map 并重建 runtime 目录）

问题：

`CleanupOrphanSessions` 在释放 `sessInitMu` 后才执行 `killSession`/删除目录；`CloseSession` 在检查 `sessionCurrent` 后没有持有 lifecycle 读锁。并发 `Reset` 可以清空 `m.sessions` 并重建 runtime 目录，用户随后创建同名 session（session_id 可由用户指定）。旧清理操作继续按 sessionID 执行，可能杀死新会话进程或删除新会话目录；tombstone 在 Reset 替换 map 后也失去保护作用。

影响：

Reset 后新建会话可能被旧清理误杀，造成数据丢失或会话异常。

建议：

`CleanupOrphanSessions`、`CloseSession`、`closeOrphanSession` 全程持有 `lifecycle.RLock`，或在删除/杀进程前重新校验 runtime generation、当前 session 指针及 map 归属；`killSessionProcesses` 增加 generation 校验。补充 Reset 与旧会话清理并发测试。

#### P2-15 `mcpAuth` 与流取消注册之间存在窗口，撤销可能遗漏已有流

位置：

- `internal/httpapi/server.go:869-937`（`mcpAuth` 完成数据库鉴权后才进入后续中间件）
- `internal/httpapi/server.go:173-200`（`streamGuard` 才注册 stream cancel）
- `internal/httpapi/server.go:268-300`（`closeKeyStreams`/`closeUserStreams` 按当前 map 快照取消）
- `internal/httpapi/server.go:958-1007`（`mcpSessionGuard` 与 session 绑定）

问题：

请求通过 `mcpAuth` 后、尚未执行到 `streamGuard` 的 `registerStreamCancel` 前，管理员禁用/删除/轮换 Key 或修改密码。`closeKeyStreams`/`closeUserStreams` 的取消快照中没有该请求；长连接 `GET /mcp`、`GET /sse` 或后续 session 绑定可能继续存活，占用流/session 配额。与 P1-2 的 Key 轮换组合时，旧 Key 还可能在流上继续触发工具调用。

影响：

撤销后的流/session 资源残留，配额不能及时释放；特定时序下旧凭证继续执行。

建议：

将流取消注册提前到与 `mcpAuth` 校验同一临界区，或用 Key/User generation 与流注册原子绑定；`streamGuard`/`mcpSessionGuard` 进入时再次检查当前 Key/用户 generation。补充“鉴权后阻塞在中间件期间撤销 Key”的并发测试。

#### P2-16 登录/修改密码限流在 JSON 解析和用户名哈希之后才生效

位置：

- `internal/httpapi/handlers_auth.go:208-234`（先 `decodeJSON`、`TrimSpace`、`ToLower`、`HashToken`，再 `loginLimiter.begin`）
- `internal/httpapi/handlers_account.go:16-50`（修改密码同样先 `decodeJSON`）
- `internal/httpapi/server.go:1450-1470`（`decodeJSON` 使用 1 MiB 上限）

问题：

已封锁 IP 或恶意客户端仍可先发送最多 1 MiB 的 JSON 请求体，触发 JSON 解析、字符串小写化和 SHA-256 哈希，然后才进入限流器；畸形 JSON 直接返回 400 且不消耗失败预算。修改密码端点也在解析后才检查密码限流器。

影响：

限流器无法在解析前拒绝已封锁来源，可造成控制进程 CPU/内存放大，且已封锁 IP 得到 400 而非 429。

建议：

在 `decodeJSON` 前按 IP 做登录/密码修改限流预检查，并确保所有提前返回路径正确 `finish`；限制用户名长度检查先于 `ToLower`/哈希；解码失败也计入失败预算；登录请求体可使用更小上限。

### P3

#### P3-1 `OpenDirRoot` 返回的 `*os.Root` 名称为已关闭 fd 的 `/proc/self/fd/<N>`

位置：

- `internal/sandbox/secure.go:598-617`
- `internal/sandbox/secure.go:336-361`、`:521-545`、`:548-564`

问题：

`OpenDirRoot` 用 `openBeneathNoSymlinks` 打开目录后立即关闭原 fd，再返回 `os.OpenRoot("/proc/self/fd/<N>")`。`root.Name()` 固定为该 magic symlink 路径，而 `openRegularFile`/`openRegularFileNoSymlinks`/`openDirFile` 会重新用 `root.Name()` 做 `openat2`，此时原 fd 已关闭或可能被复用，相关辅助函数会稳定失败，也失去 `*os.Root` 的 fd 锚定语义。当前仓库生产代码暂无调用方（测试仅验证打开/拒绝路径），但公开 API 契约已破坏。

建议：

辅助函数直接基于 `*os.Root` 自身 fd 解析（`root.OpenFile`/`root.Lstat` 或 fd-based `openat2`），不要重新打开 `root.Name()`；或让 `OpenDirRoot` 保留明确的生命周期与真实路径。

#### P3-2 `openDirFile` 的 `O_NOFOLLOW` 拒绝站内目录符号链接，与 `ListDir` 行为不一致

位置：

- `internal/sandbox/files.go:187-195`、`:212-220`
- `internal/sandbox/secure.go:548-565`

问题：

`ListDir` 对符号链接条目使用 `root.Stat(entryRel)`，会把指向站内目录的符号链接展示为 `IsDir=true` 并显示目标信息；但 `openDirFile` 带 `O_NOFOLLOW` 会拒绝该最终符号链接（`ELOOP`），导致列表显示为目录却无法 `ListDir("link")`。这是 Round 22 调整后的行为不一致。

建议：

统一策略：若允许站内目录符号链接，使用 `openat2` 的 `RESOLVE_BENEATH|RESOLVE_NO_XDEV` 但不加 `O_NOFOLLOW`，由内核原子解析防越界和跨挂载；若拒绝符号链接目录，则 `ListDir` 不应跟随符号链接并更新注释。

#### P3-3 搜索二进制探测的 8 KiB 未计入字节预算，显式搜索 `.git`/`node_modules` 返回空

位置：

- `internal/sandbox/search.go:153-170`
- `internal/sandbox/search.go:226-250`

问题：

1. 每个文件先读取 8 KiB 头部判断二进制，再 `Seek(0)` 并用 `countingReader` 计费；这 8 KiB 未计入 `scannedBytes`，最多 20000 个文件可额外产生约 160 MiB 未计预算的 I/O，且文本文件前 8 KiB 被读取两次。
2. 遍历回调在根条目 `p == name` 时也执行 `.git`/`node_modules` 的 `fs.SkipDir`，显式搜索 `.git` 或 `node_modules` 会静默返回空结果。

建议：

用同一个 `countingReader` 覆盖首次探测读取并计费，或复用头部缓冲扫描；仅在 `p != name` 的递归子项跳过 `.git`/`node_modules`，显式根目录应允许遍历。

#### P3-4 同一路径并发原子写入时 `oldSize` 重复计算，配额缓存可失真

位置：

- `internal/sandbox/files.go:442-506`

问题：

`reserveWorkspaceWrite` 在预留时读取目标文件旧大小，`commit` 按 `n - oldSize` 调整缓存。两个并发写同一路径的预留都可能在任一方 rename 前读取同一个 `oldSize`，最终真实占用与缓存计算不一致：覆盖清空场景可能低估配额，覆盖缩小场景可能高估并错误拒绝写入，直到缓存过期重扫。

建议：

按目标路径串行化原子写入，或在 rename 后重新读取实际旧大小/失效配额缓存，至少不要共享同一份旧大小快照。

#### P3-5 多个辅助路径未持 lifecycle 锁或使用缓存挂载表

位置：

- `internal/sandbox/secure.go:843-880`（`cleanupStaleRuntimeTemps` 未持 lifecycle 读锁）
- `internal/sandbox/code.go:37-53`（`RunCode` 的 ensure/write/Exec/Delete 分阶段执行）
- `internal/sandbox/stats.go:27-41`（`Stats` 在 Docker 统计请求前释放 lifecycle 读锁）
- `internal/sandbox/archive.go:182-244` 与 `:300-343`（遍历后按路径重新打开，存在中间目录符号链接 TOCTOU）
- `internal/sandbox/manager.go:1331-1345`（`wipeWorkspace` 使用 `mountPointsChecked()` 而非 fresh）
- `internal/sandbox/jobs.go:1094-1130`、`:1260-1340`（trim/cleanup 路径未统一持锁）

问题：

这些路径与 Reset/wipe 或并发修改交错时可能遍历/删除正在重建的 runtime 目录、统计旧容器、归档读取遍历后被替换的站内目录，或在 2 秒挂载缓存窗口内漏判新挂载点。当前多数影响有限，但与“破坏性操作使用 fresh 挂载表、Reset 与其他操作共享 lifecycle 锁”的设计不一致。

建议：

统一在 runtime/workspace 访问入口持 lifecycle 读锁；`wipeWorkspace`、归档/删除前检查使用 `mountPointsFresh`；归档以所选根目录创建独立 `os.Root`/`openat2` 锚点并拒绝中间符号链接；`Stats` 在统计响应解析期间持锁或对容器失效重试一次。

#### P3-6 MCP 文件读取/列表/Stat 不响应取消，超小正 timeout 被提升为 1 小时

位置：

- `internal/mcp/tools.go:285-323`、`:543-573`
- `internal/sandbox/files.go:170`、`:239`、`:861`
- `internal/mcp/tools.go:670-684`

问题：

`fs_list`/`fs_read`/`preview_site` 的 handler 未把 ctx 传给 `ListDir`/`ReadFile`/`Stat`，这些方法只有 lifecycle 锁，没有取消检查；Key 撤销、Shutdown 或请求取消时仍可完成较大读取/枚举。`toolTimeout` 对正但小于 1 纳秒的 `timeout_seconds` 计算 `time.Duration(0)`，随后 `d <= 0` 返回 1 小时，参数语义反转。

建议：

为文件方法提供 Context 版本并在循环/I/O 前后检查 `ctx.Err()`；对 `secs > 0` 保证最小正值或按默认超时处理，避免舍入为 0 后提升到最大时长。

#### P3-7 MCP 数据库错误折叠为“无效 Key”，审计写入失败被静默忽略

位置：

- `internal/mcp/server.go:415-418`
- `internal/mcp/server.go:333-336`
- `internal/httpapi/handlers_keys.go:116`、`:197`、`:237`、`:266`
- `internal/httpapi/handlers_admin.go:145`、`:167`、`:296`

问题：

`wrap` 将 `GetKeyForCall` 的任意错误（包括 SQLite busy/关闭/I/O 错误）都返回 `missing or invalid API key`，与 `mcpAuth` 区分 NotFound 和数据库故障的做法不一致，且无服务端错误日志。多处关键操作（Key 创建/更新/轮换/删除、角色/密码重置/删除用户）忽略 `AddAudit` 错误，审计缺失时接口仍返回成功。

建议：

仅对 `db.ErrNotFound` 返回无效 Key，其他错误记录日志并返回临时不可用类错误；审计写入失败按操作安全等级告警或返回部分失败，或使用有界异步审计队列并计数丢弃。

#### P3-8 `acquireBcrypt` 失败时多个 handler 返回隐式 200 空响应

位置：

- `internal/httpapi/handlers_auth.go:120-123`、`:259-263`
- `internal/httpapi/handlers_account.go:46-50`
- `internal/httpapi/handlers_admin.go:97-99`

问题：

等待 bcrypt 槽期间请求 context 被取消或超时时，`acquireBcrypt` 返回 false，分支直接 return，未调用 `writeErr`。响应状态默认为 200 且无 JSON body，客户端/代理会把取消或容量不足当作成功空响应，且掩盖限流/关闭状态。

建议：

明确返回 503/408/429 JSON 错误（必要时使用不随请求取消的短写错误路径），并确保已占用的限流 inflight 槽正确释放。

#### P3-9 Origin 校验未固定直接 TLS 的 scheme，也未拒绝带 path/query/fragment 的 Origin

位置：

- `internal/httpapi/middleware.go:151-177`

问题：

`r.TLS != nil` 且 `Origin` Host 等于 `r.Host` 时，`originAllowed` 接受任意 `http`/`https` scheme；例如直接 TLS 部署下 `Origin: http://same-host` 也通过。校验只比较 Host，不要求 `u.Path`、`u.RawQuery`、`u.Fragment` 为空。当前还有 CSRF 双提交保护，但 Origin 纵深防御被削弱。

建议：

直接 TLS 请求要求 `u.Scheme == "https"`（或与 PublicBaseURL/代理协议一致）；拒绝带非空 Path/Query/Fragment 的 Origin。

#### P3-10 `validOriginHost` 接受 `*`，预览 CSP 可生成 `https://*` 通配源

位置：

- `internal/httpapi/handlers_transfer.go:304-334`
- `internal/config/config.go:320-330`

问题：

`url.Parse("http://*")` 的 Host 为 `*`，`validOriginHost` 返回 true；可信代理转发 `X-Forwarded-Host: *` 或配置 `AT_PUBLIC_URL=http://*` 时，`previewRequestOriginsForRequest` 会返回 `http://*`/`https://*`，导致静态站点预览 CSP 的 `default-src`/`script-src`/`connect-src` 包含任意 HTTPS 源通配符。配置校验也没有拒绝 `*` 主机。

建议：

显式拒绝 `*` 及非法主机字符，使用 `net.SplitHostPort`/`net.ParseIP` 或严格 hostname 校验，只接受具体主机名、IPv4 或 `[IPv6]`（含可选端口）；配置的 `PublicBaseURL` 同样校验。

#### P3-11 预览目录重定向使用已解码的 `r.URL.Path`，特殊字符目录重定向错误

位置：

- `internal/httpapi/handlers_transfer.go:425-438`

问题：

`r.URL.Path` 已解码，目录名含 `?`、`#`、`%` 时，拼接 `"/"` 直接作为 `Location`，浏览器会把 `?` 后内容解析为查询、`#` 后解析为片段，导致目录无法访问或循环重定向。

建议：

使用 `url.URL{Path: r.URL.Path + "/", RawQuery: r.URL.RawQuery}.RequestURI()` 或基于 `r.URL.EscapedPath()` 构造重定向地址。

#### P3-12 作业清理 handler 的 60 秒上下文与 10 分钟写超时不一致

位置：

- `internal/httpapi/handlers_dashboard.go:114-136`
- `internal/httpapi/server.go:664-668`

问题：

`handleJobsCleanup` 使用 60 秒 `context.WithTimeout`，但 `setResponseDeadlines` 为该路径预留 10 分钟写超时。历史 finished 作业较多时清理可能在 60 秒被取消并返回 500，已删除数量被丢弃且不写审计，客户端误以为清理未发生。

建议：

统一超时预算（例如 handler 使用与响应写超时一致的 9 分钟），或在超时/取消时返回部分清理结果 `removed` 与中断标记。

#### P3-13 删除用户的慢清理总预算超过默认 60 秒响应写超时

位置：

- `internal/httpapi/handlers_admin.go:236-295`
- `internal/httpapi/server.go:674-676`

问题：

删除用户预清理最长 30s+30s，后置清理最长 30s+30s+60s，总预算可达 180 秒；该路由未扩展写超时，使用默认 60 秒。数据库可能已删除账号或已完成部分清理，但响应写入超时，客户端重试时通常得到 404，形成状态不一致。

建议：

为 `DELETE /api/users/{id}` 设置与操作预算匹配的写超时，或压缩各阶段超时并保证总预算小于响应超时。

#### P3-14 作业详情接口把数据库错误映射为 400

位置：

- `internal/httpapi/handlers_dashboard.go:159-172`

问题：

`JobStatusFor` 返回非 `db.ErrNotFound` 错误（如 SQLite busy/关闭）时，handler 返回 `400 job is unavailable`。服务端故障被误报为客户端错误，监控与重试策略会误判。

建议：

仅将 `db.ErrNotFound`/非法作业 ID 映射为 404，其余错误记录日志并返回 500。

#### P3-15 管理操作锁范围过大，排队请求的操作 context 可能提前过期

位置：

- `internal/httpapi/handlers_dashboard.go:65-70`、`:98-103`
- `internal/httpapi/handlers_admin.go:406-407`、`:477-481`
- `internal/httpapi/server.go:656-663`

问题：

`handleUpdateSettings` 持有 `settingsMu` 期间执行最长 9 分钟的 `ApplyNetwork`，阻塞无关设置更新；并发的 reset/network 请求在等待 `settingsMu` 前就创建 9 分钟 `opCtx`，排队耗尽自身预算；设置请求等待 `settingsMu` 时也可能耗尽 12 分钟写超时。

建议：

把操作 context 创建移到取得锁之后，或区分排队预算与执行预算；缩小 `settingsMu` 持锁范围，仅保护设置读写，长容器操作由 `LockAdminOps` 串行化。

#### P3-16 `finalizeJob` 返回 false 时 `refreshJob` 仍返回陈旧 running 状态

位置：

- `internal/sandbox/jobs.go:558-605`
- `internal/sandbox/jobs.go:607-651`

问题：

`JobKillFor` 已将任务置为 killed 时，`JobStatusFor`/`RefreshRunningJobs` 可能持有旧的 `job.Status == "running"` 对象调用 `finalizeJob`；`SetJobFinished` 返回 `updated=false` 时 `finalizeJob` 直接返回 false，不更新传入的 `job`。`refreshJobState` 忽略返回值，`refreshJob` 仍以 running 返回给调用方，直到下一次轮询/清理才显示终态。

建议：

`finalizeJob` 返回 false 时从 store 重新读取任务，或让 `refreshJobState` 在未更新后刷新 `job` 字段，统一由数据库终态回填 `JobView`。

#### P3-17 前端 `loadView` 使用字符串比较而非 view token，旧请求可覆盖当前页面

位置：

- `web/app.js:277-306`

问题：

`loadView` 的骨架屏定时器、`.then()`、`.catch()` 使用 `state.view === view` 字符串比较，没有使用已经创建的 `viewActive(token)`。快速切换 A→B→A，且第一次 A 请求较慢、第二次 A 请求很快时，旧 A 的骨架屏定时器可在新内容渲染后再次 `showSkeleton()`；旧 A 请求失败时旧 `.catch()` 也会覆盖当前页面为错误卡片。

影响：

页面可能停留在骨架屏或被旧错误覆盖，直到手动刷新或再次切换视图。

建议：

三处判断统一改为 `viewActive(token)`；`.then`/`.catch` 在 token 失效时直接返回。

#### P3-18 后台任务完成后前端日志停留在运行中阶段缓存

位置：

- `web/app.js:857-875`
- `web/app.js:933-949`

问题：

展开一个 running 任务后等待其结束，轮询循环在任务已结束时执行 `if (hasOwn(jobOutputs, id) && j.status !== "running") continue;`，不会拉取最终输出；再次收起/展开时点击处理也只检查 `hasOwn(jobOutputs, id)`，继续复用运行中阶段缓存的旧日志。

建议：

记录缓存输出对应的任务状态；当状态从 running 转为终态时强制再拉取一次最终输出；展开时若缓存是在 running 状态抓取的，也应重新请求。

#### P3-19 后端部分成功返回 500 时，前端按纯失败处理导致 UI 与实际状态不一致

位置：

- `web/app.js:123-145`
- 调用方：`web/app.js:1010-1028`、`:1130-1136`、`:1159-1166`、`:1306-1319`

问题：

密码修改、管理员重置密码、删除用户、登出所有设备或网络切换在清理/回滚阶段失败时，后端返回 500 并附带 `changed: true`、`updated: true`、`deleted: true`、`logged_out: true` 或“其他设置已保存”的部分成功标识；但 `api()` 丢弃响应体只抛出错误。用户可能看到“失败”后重试，而密码已修改、用户已删除或设置已保存。

建议：

在 `api()` 抛出的 `Error` 上挂载解析后的响应数据（如 `err.data`），调用方识别部分成功标志并刷新列表、关闭弹窗或跳转登录页。

#### P3-20 用户/审计“加载更多”无并发保护，连续点击会插入重复数据

位置：

- `web/app.js:1037-1049`
- `web/app.js:1095-1099`
- `web/app.js:1181-1191`
- `web/app.js:1226-1229`

问题：

“加载更多”按钮在请求期间仍可点击；第二次点击时数组尚未变化，会基于同一个游标发出相同请求，两个响应都会执行 `page.concat(...)` 或 append，导致用户列表/审计日志出现重复行，并可能污染后续分页游标。

建议：

增加加载中标志或禁用按钮；合并结果时按 `id` 去重；用户分页可直接使用后端已返回的 `next_before_id`。

#### P3-21 前端自身角色变更时未清理权限定义缓存

位置：

- `web/app.js:613-619`
- `web/app.js:1102-1115`

问题：

管理员在用户管理页将自己降级为普通用户时，代码更新了 `state.user.role` 和 `state.isAdmin`，但没有清空 `state.permissions`。后续进入密钥页仍显示包含 `container_reset` 的旧权限选项，提交时被服务端以 403 拒绝，页面 UI 与当前角色不一致。

建议：

自身角色变更时清空 `state.permissions` 并重新加载 `/api/permissions`，或为权限定义缓存增加角色版本。

#### P3-22 `install.sh` 缺少初始化令牌仍继续启动，访问地址与回环端口绑定不一致

位置：

- `deploy/install.sh:84-93`
- `deploy/docker-compose.yml:15`（绑定 `127.0.0.1:${AT_PORT:-8080}:8080`）

问题：

1. 首次部署未设置 `AT_BOOTSTRAP_TOKEN` 时脚本只打印警告后继续 `docker compose up -d --build`；默认 `AT_ALLOW_REGISTER=false`、`AT_ALLOW_INSECURE_BOOTSTRAP=false`，首个管理员注册会返回 403，部署显示成功但实例不可用，且提示语要求“启动前”导出变量，实际已在启动后。
2. 脚本提示打开 `http://<host>:8080`，但 Compose 只监听宿主机回环地址；远程用户无法访问，并可能误改端口绑定或关闭安全 cookie。

建议：

启动前检测数据目录是否尚未初始化（如不存在数据库/用户）且令牌为空时直接失败；已初始化实例允许空令牌重启。提示改为 `http://127.0.0.1:8080` 并说明通过 SSH 隧道或反向代理访问。

#### P3-23 Compose 授予 Docker 模式不需要的 capability，与注释和 README 矛盾

位置：

- `deploy/docker-compose.yml:62-70`
- `README.md:380`

问题：

Compose 先 `cap_drop: ALL`，随后添加 `CHOWN`、`DAC_OVERRIDE`、`FOWNER`；注释说明 Docker 模式只需要 Docker socket、不需要本地模式 chown/setuid capability，README 也声称 Compose 丢弃全部 capability。实际配置与文档不符，并扩大控制进程被攻破后的权限面。

建议：

确认 Docker 模式是否依赖这些 capability；若不依赖则删除 `cap_add`，若宿主机目录属主处理确实需要则只保留最小集合，并同步更新 Compose 注释与 README。

#### P3-24 镜像供应链与 CI 扫描覆盖不完整

位置：

- `Dockerfile:1-33`
- `images/alpine.Dockerfile`、`images/debian.Dockerfile`
- `.github/workflows/ci.yml:26-66`
- `.github/workflows/docker.yml:55-68`、`:110-123`

问题：

基础镜像使用可变标签 `golang:1.26.12-alpine`、`alpine:3.23`、`debian:bookworm-slim`，`apk`/`apt` 包版本未固定，上游标签变动会导致构建内容漂移；CI 只对 Go 源码运行 `govulncheck`，未对产物镜像做漏洞/配置扫描。虽然已启用 provenance/SBOM 和 Actions SHA 固定，但覆盖仍不完整。

建议：

基础镜像固定到 digest（由 Renovate/Dependabot 更新），评估固定系统包版本或镜像构建锁；在 PR/发布流程增加镜像漏洞扫描（如 Trivy/Grype）并设置失败阈值。

---

## 二、已核查范围与未发现问题

- `internal/auth`：用户名/密码校验、UTF-8 长度、bcrypt 72 字节限制、随机 token/API Key、SHA-256 存储、Bearer 解析、恒定时间比较；未发现凭证截断或越权问题。
- `internal/config`：严格布尔/数字解析、路径 canonicalization、禁止目录、`/root`/`/tmp` 规则、`AT_PUBLIC_URL` 校验、可信代理默认策略、目录权限；除 `PublicBaseURL` 可接受 `*` 主机外未发现新绕过。
- `internal/db`：除 P1-1 迁移顺序外，会话上限、密码轮换原子性、最后管理员保护、Key/用户删除策略、任务终态转换、审计批量清理、SQLite 文件/边车权限与符号链接防护均未发现其他高置信度缺陷。
- `internal/iputil`：`X-Forwarded-For` 多值/链解析、可信代理 CIDR、头大小/条目上限、不可信 peer 忽略转发头；未发现限流 IP 伪造绕过。
- `internal/perm`：权限位定义、工具映射、`Has`/`MaskFromKeys` 行为正确；`fs_move` 需要 `fs_delete` 且覆盖目标额外要求 `fs_write` 的逻辑一致。
- `internal/httpapi`：面板路由鉴权、CSRF 双提交、cookie 属性、安全响应头、静态资源路径拦截、传输/预览 HMAC 与并发限制、下载/上传路径、MCP session 归属与绑定配额；除本报告列出的问题外未发现直接越权或可利用 XSS。
- `internal/mcp`：工具注册/权限过滤、参数校验、速率限制、并发 FS/exec 限制、审计摘要脱敏、legacy stateless JSON-RPC 批处理、session 归属校验；除本报告列出的问题外未发现新越权路径。
- `internal/sandbox`：`path_linux.go` 的 `openat2` `RESOLVE_BENEATH|RESOLVE_NO_XDEV`、`O_NOFOLLOW`、`removeAllAt`、`mkdirAllBeneath*`、`renameBeneath*` 未发现高置信度越界；`mounts.go` mountinfo 解析/转义/前缀边界、`transfer.go` HMAC 载荷与过期判断、`text.go` UTF-8 截断未发现当前可利用缺陷。
- `web/app.js`：动态 HTML 基本都经过 `esc()` 或 `textContent`，未发现当前可利用 XSS/DOM 注入；`web/embed.go` 与静态资源服务路径正常。
- `deploy/entrypoint.sh`：路径与符号链接校验、嵌套挂载检测、`AT_PREPARE_TIMEOUT` 校验、`transfers`/`tmp` 与 `jobs`/`sessions` 权限分离；未发现本轮新确定性脚本错误。
- `.github/workflows`：Action 固定 SHA、权限最小化、PR 构建与主分支发布隔离、govulncheck exit code 3 与 SARIF `ruleId` allowlist 逻辑；除镜像扫描覆盖建议外未发现配置错误。

## 三、测试缺口与修复优先级

1. 第一批修复：P1-1（迁移顺序）、P1-2（Key 轮换版本校验）、P1-3（删除用户先撤销凭证）、P1-4（`container_reset` 取消/关闭生命周期）。
2. 第二批修复：P2-1 配额缓存回归、P2-2 后台任务启动/终止竞态、P2-3 进程清理逃逸、P2-4 local Exec/Reset 锁、P2-5 用户生命周期并发、P2-6 logout-all 门禁、P2-7 Key 创建 TOCTOU、P2-8 WalkDir 内存、P2-10 慢请求体、P2-11 关闭等待、P2-12 legacy SSE 取消、P2-13 Docker Exec 超时、P2-14 会话清理与 Reset 竞态、P2-15 流取消注册窗口。
3. 第三批修复：P3 中的前端状态竞态、部分成功响应处理、部署脚本与 Compose 文档一致性，以及辅助路径 lifecycle 锁/取消细节。
4. 需要新增的测试重点：旧 schema 迁移、Key 轮换慢请求、删除用户并发使用旧凭据、`container_reset` 撤销/Shutdown、配额缓存命中后命令超限、Start/Kill 并发、`env -i setsid` 逃逸、Reset 与 session/exec 并发、慢请求体、legacy SSE 断开、Docker exec 超时、访问策略缓存并发、前端快速切换视图与部分成功 500 响应。

---

## 处理记录（2026-12-16）

本轮报告中的 4 个 P1、16 个 P2、24 个 P3 问题均已处理，并补充了回归测试。P3-24 的基础镜像 digest 固定受当前环境无法访问镜像仓库限制，已通过 Renovate `pinDigests`、Dependabot 和 PR 镜像扫描配置覆盖后续流程。

### P1
- **P1-1**：`internal/db/db.go` 将 `idx_jobs_user_status`/`idx_jobs_user_finished` 移动到 `ensureColumn` 之后创建；新增 `TestMigrateOldJobsSchemaBeforeUserIndexes`。
- **P1-2**：`GetKeyForCall` 返回 `key_hash`；`mcp.wrap` 比较认证快照与当前 hash，`mcpAuth` 在注册取消后再次读取 Key 校验 hash；新增 `TestWrapRejectsRotatedKeySnapshot`。
- **P1-3**：新增 `RevokeUserCredentials`；删除用户先撤销 sessions/mcp_keys 并取消活跃流，再执行慢清理与账号删除，清理失败返回 `deleted:true` 部分成功；新增 `TestDeleteUserRevokesCredentialsBeforeCleanupCompletes`。
- **P1-4**：`container_reset` 改为基于调用 ctx 派生 9 分钟超时，取得管理锁后重新校验 ctx、Key hash、权限与管理员角色；HTTP reset/network/settings 绑定到服务器生命周期 context，Shutdown 时取消；新增 `api.Shutdown()` 并在 main 关闭流程调用。

### P2
- **P2-1**：在 `Exec`（Docker/local）、`ExecSession`、`finalizeJob`、`killJob` 完成后显式失效 workspace/session 配额缓存再检查；新增 `TestExecInvalidatesWorkspaceQuotaCache`。
- **P2-2**：`StartBackground`/`killJob`/`finalizeJob` 使用按 job ID 分片的互斥锁；`killJob` 先写 `.cancel` 再扫描进程；`abortBackgroundStart` 保留 `.cancel` 并增加孤儿清理 2 分钟宽限；启动绑定调用 ctx 并在创建/启动前检查取消；修复锁顺序避免 lifecycle/job 锁反转。
- **P2-3**：local session/job 使用持久命名 cgroup，新增 `killLocalCgroup`/`killAllLocalCgroups`；session/job/ Docker exec 使用 Python child-subreaper 监督进程树，捕获并清理 `env -i setsid` 后代；kill 流程改为 TERM 等待后 KILL；新增本地 job/session 逃逸回归测试。
- **P2-4**：local `Exec` 在命令结束前保持 lifecycle 读锁，`ExecSession` 保持到命令完成后再释放并执行配额检查。
- **P2-5**：`userLifecycleGate` 增加共享 drain barrier，所有并发 `BeginUserLifecycle` 调用者都等待同一屏障；新增 `TestConcurrentBeginUserLifecycleWaitsForBarrier`。
- **P2-6**：`logout-all` 外层持有 `BeginUserLifecycle`，清理期间阻止新 session/job。
- **P2-7**：Key 创建使用 `BeginUserOperation` 持有用户生命周期读侧覆盖检查与插入；移除旧的前后检查。
- **P2-8**：新增 `walkRoot` 分批目录遍历器，替换 workspace/session/jobs/archive/search/runtime temp 的 `fs.WalkDir`；`wipeRuntime` 改为分批 `ReadDir(256)` 删除。
- **P2-9**：访问策略缓存增加 generation，加载后校验版本，`InvalidateAccessCache` 递增版本，避免旧加载覆盖禁用结果。
- **P2-10**：`setResponseDeadlines` 仅对精确 `GET /sse`、`/sse/` 长流放宽写超时，对带请求体的 GET 设置读超时；`/mcp` 精确匹配并限制带 body 的 GET。
- **P2-11**：`WaitBackground` 超时改为告警（仅忽略 `Canceled`）；`cleanupSessions` 与 `DeleteAuditBeforeContext` 支持 ctx 并在批次间检查取消。
- **P2-12**：MCP 工具调用按 transport session 注册取消函数；legacy SSE 流退出时调用 `CancelSessionCalls` 取消已派发工具。
- **P2-13**：Docker Exec 使用 Python subreaper 监督命令树，超时/退出时清理完整后代；超时路径额外执行 token 清理。
- **P2-14**：`sessionState`、`CleanupOrphanSessions`、`CloseSession` 持有 lifecycle 读锁，避免与 Reset 清理/ID 复用竞态。
- **P2-15**：`mcpAuth` 在校验后立即注册请求取消并复读 Key hash，消除到 `streamGuard` 之间的撤销窗口。
- **P2-16**：登录在解析 JSON 前执行 IP 限流，畸形请求计入失败预算，用户名长度检查先于小写/哈希；修改密码在解析前执行用户/IP 限流；新增三个限流顺序回归测试。

### P3
- **P3-1**：`openRegularFile`/`openRegularFileNoSymlinks`/`openDirFile` 对 `/proc/self/fd/*` root 改用 `os.Root` 自身方法；新增 `TestOpenDirRootHelpersUseAnchoredRoot`。
- **P3-2**：`openDirFile` 允许 root 内符号链接目录并使用 `RESOLVE_BENEATH|NO_XDEV` 限制边界，与 `ListDir` 一致；新增对应测试。
- **P3-3**：搜索 8 KiB 探测与正文扫描共用 `countingReader` 计费；显式 `.git`/`node_modules` 根目录可遍历；新增 `TestSearchExplicitGitRootIsNotSkipped`。
- **P3-4**：原子写入按目标路径分片加锁，串行化同一路径的预留/rename/缓存调整。
- **P3-5**：`cleanupStaleRuntimeTemps`、`Stats`、`trimJobHistoryForUser`、`cleanupJobs` 补齐 lifecycle 读锁；`wipeWorkspace` 使用 fresh 挂载表；归档打开使用 `openRegularFileNoSymlinks`。
- **P3-6**：新增 `ListDirContext`/`ReadFileContext`/`StatContext`，MCP 文件工具与预览工具传入 ctx；`toolTimeout` 对极小正数返回毫秒级正值；新增 `TestToolTimeoutTinyPositiveIsNotHour`。
- **P3-7**：`mcp.wrap` 区分 `db.ErrNotFound` 与数据库故障并记录日志；HTTP 审计写入统一经 `addAudit` 记录失败告警。
- **P3-8**：注册、登录、修改密码、管理员重置密码在 bcrypt 槽获取失败时返回 503 JSON，并正确释放限流 inflight。
- **P3-9**：`originAllowed` 要求 scheme 为 http/https、拒绝带 path/query/fragment/userinfo 的 Origin，直接 TLS 要求 https；新增测试。
- **P3-10**：`validOriginHost` 与配置 `AT_PUBLIC_URL` 拒绝 `*`、非法字符、非法端口，支持严格 hostname/IPv4/IPv6；新增测试与配置用例。
- **P3-11**：预览目录重定向使用 `url.URL{Path:..., RawQuery:...}.RequestURI()` 正确转义特殊字符；新增测试。
- **P3-12**：`handleJobsCleanup` 超时改为 9 分钟并返回部分 `removed` 结果。
- **P3-13**：`DELETE /api/users/{id}` 写超时扩展到 4 分钟以匹配清理预算。
- **P3-14**：作业详情仅将 `db.ErrNotFound` 映射为 404，其他数据库错误记录日志并返回 500。
- **P3-15**：`handleUpdateSettings` 缩小 `settingsMu` 范围；reset/network/network-settings 均在取得管理锁后创建操作 ctx；新增 `saved:true` 部分成功响应。
- **P3-16**：`finalizeJob` 更新失败时回读数据库任务状态，避免返回陈旧 running。
- **P3-17**：`loadView` 三处判断统一使用 `viewActive(token)`。
- **P3-18**：前端记录任务输出对应的任务状态，任务进入终态后强制刷新最终输出。
- **P3-19**：`api()` 在错误对象上附加解析后的 `data`；密码修改、登出所有设备、删除用户、重置密码、设置保存识别部分成功标志。
- **P3-20**：用户/审计“加载更多”增加加载中标志与按 ID 去重，用户分页使用 `next_before_id`。
- **P3-21**：自身角色变更时清空权限定义缓存并重新加载。
- **P3-22**：`install.sh` 首次启动缺少 `AT_BOOTSTRAP_TOKEN` 时直接失败，提示回环地址并说明 SSH 隧道/反向代理访问。
- **P3-23**：Compose 移除未使用的 `CHOWN`，仅保留数据卷写入所需的 `DAC_OVERRIDE`/`FOWNER`，同步更新注释与 README。
- **P3-24**：Docker PR 构建启用 `load:true` 并运行 Trivy 高/严重漏洞扫描；新增 `.github/dependabot.yml` 与 `.github/renovate.json`（`pinDigests:true`）。

### 新增测试
- `internal/db/round23_test.go`
- `internal/mcp/round23_test.go`
- `internal/sandbox/round23_test.go`
- `internal/httpapi/round23_test.go`
- `internal/config/config_test.go` 增加 `AT_PUBLIC_URL` 通配符/非法端口用例。

### 验证记录
- 静态检查：`gofmt -l .` 无输出；`git diff --check`、`node --check web/app.js`、`sh -n deploy/entrypoint.sh`、`bash -n deploy/install.sh`、`go vet ./...`、`go build ./...` 全部通过。
- 全量 race 测试：`go test -race -count=1 -p 1 ./...` 全部通过（auth 3.553s、config 1.054s、db 7.930s、httpapi 82.038s、iputil 1.011s、mcp 1.218s、perm 1.010s、sandbox 24.953s）。
- 说明：当前测试环境 `/sys/fs/cgroup` 只读且无 `su-exec`/sandbox 用户，本地逃逸测试通过 Python subreaper 路径验证；Docker 模式集成测试与基础镜像 digest 实际固定仍需在可访问镜像仓库和 Docker 的环境补充验证。
