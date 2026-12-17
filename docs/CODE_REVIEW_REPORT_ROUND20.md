# 代码审查报告（Round 20）

## 审查范围

本轮重新审查了全部生产代码、测试、前端静态资源、部署脚本和 CI 配置，而不是只复核 Round 19 的修改点。

- Go 生产代码：`cmd/server/main.go`、`internal/auth`、`internal/config`、`internal/db`、`internal/httpapi`、`internal/iputil`、`internal/mcp`、`internal/perm`、`internal/sandbox`。
- 前端：`web/index.html`、`web/app.js`、`web/style.css`、`web/embed.go`。
- 部署与 CI：`Dockerfile`、`images/*.Dockerfile`、`deploy/entrypoint.sh`、`deploy/install.sh`、`deploy/docker-compose.yml`、`.github/workflows/*.yml`、`.github/govulncheck-allow.json`。
- 测试：全部 `*_test.go`，以及 Round 19 修改对应的回归测试。
- 依赖行为核对：`github.com/mark3labs/mcp-go v1.7.0` 的 Streamable HTTP 与 SSE 会话生命周期。

## 结论

本轮发现 1 个 P1、3 个 P2、9 个 P3。Round 19 的修复大多有效，但 P2-1 的 MCP 会话上限只限制了 `MCPServer.sessions`，没有覆盖 mcp-go 传输层自身的会话表，导致认证用户仍可制造无界会话状态；另外任务删除重试、Docker exec 环境和 local 数据库 sidecar 权限仍有明显缺口。

## 验证记录

以下检查在本次审查结束时全部通过：

```text
gofmt -l .
git diff --check
go vet ./...
go build ./...
node --check web/app.js
sh -n deploy/entrypoint.sh
bash -n deploy/install.sh
go test -race -count=1 -p 1 ./...
```

另外实际验证了两点：

```text
docker run --rm --entrypoint sh ai-terminal-sandbox:alpine -c 'command -v setsid; command -v timeout; id'
/usr/bin/setsid
/usr/bin/timeout
uid=0(root) gid=0(root) groups=0(root),1(bin),2(daemon),3(sys),4(adm),6(disk),10(wheel),11(floppy),20(dialout),26(tape),27(video)
```

以及 Docker exec 环境合并行为：

```text
容器创建时: -e HOME=/tmp -e TMPDIR=/tmp --read-only --tmpfs /tmp
docker exec 时: -e HOME=/root -e TERM=xterm-256color
结果: HOME=/root TMPDIR=/tmp
```

本次审查未修改生产代码，只新增本报告。

## P1 问题

### P1-1 MCP 传输会话上限可被绕过，mcp-go 的 activeSessions 可无界增长

位置：

- `internal/mcp/server.go:76-77,93-105`：`maxTransportSessions=8192`，注册 hook 在 `sessionStates` 超过上限时调用 `s.core.UnregisterSession`，注销 hook 将计数减回。
- `internal/httpapi/server.go:911-953`：`bindMCPSession` 限制的是 `sessionOwner` 表（全局 8192、每 Key 128、每用户 256）。
- `internal/httpapi/server.go:968-1027`：`mcpSessionWriter` 在绑定失败时只把 HTTP 响应改成 503。
- `internal/httpapi/server.go:1029-1054`：legacy SSE 端点绑定失败时静默忽略，既不关闭流，也不注销 mcp-go 会话。
- 依赖 `mcp-go v1.7.0`：`StreamableHTTPServer.handlePost` 在 initialize 时先 `activeSessions.Store`、`touchSession`，再调用 `RegisterSession`；hook 调用 `UnregisterSession` 只删除 `MCPServer.sessions`，不会删除 `StreamableHTTPServer.activeSessions`、`sessionLastActive` 等传输层状态。`SSEServer` 也先保存 `sessions`，再调用 `RegisterSession`。

问题：

1. 任意持有有效 API Key 的用户可以先建立 256 个被 `sessionOwner` 记录的 Streamable HTTP 会话，之后继续发送 `initialize`。此时 `bindMCPSession` 因每用户上限失败，`mcpSessionWriter` 返回 503，但 mcp-go 已经创建并保存了该会话；这些会话不在 `sessionOwner` 里，却占用 `activeSessions` 和 `sessionLastActive`，直到 24 小时空闲 TTL 才被 sweeper 清理。
2. 当 `sessionStates` 达到 8192 时，注册 hook 会立即注销 `MCPServer.sessions`，计数减回 8192，于是上限可以被反复绕过；`activeSessions` 仍然持续增长。每个会话包含多个带缓冲 channel，长时间洪水可耗尽控制进程内存，并让 MCP 客户端持续收到会话注册失败。
3. legacy SSE 的绑定失败路径同样只留下未绑定的 mcp-go 会话；虽然同时只能有 64 条活跃流，但断线重连会不断产生新的 mcp-go 会话状态。
4. 当前 HTTP 层只限制并发流和并发请求体，没有限制 initialize 的创建速率或创建次数。

影响：

- 任意普通用户可用一个低权限 Key 对控制进程制造内存压力，并让全局 MCP 会话池不可用，影响其他用户。
- Round 19 的 P2-1 修复只覆盖了内存中的 `sessionOwner` 和 `MCPServer.sessions`，没有真正关闭传输层会话状态的增长面。

建议：

- 在调用 mcp-go 传输层之前识别 `initialize` 请求并执行创建限流/配额，或在自定义包装层中记录并拒绝超限 initialize，确保拒绝发生在 transport 创建会话之前。
- 对任何绑定失败的会话执行完整清理：Streamable HTTP 需要确保 mcp-go 的 `activeSessions` 被清理（必要时使用受控的 DELETE/内部清理或替换传输层实现）；legacy SSE 绑定失败应直接关闭流并注销会话，而不是继续发送 endpoint。
- 增加回归测试：单用户连续 initialize 超过每用户上限、连续创建超过全局上限、legacy SSE 绑定失败，验证 mcp-go 会话表和内存状态不会持续增长。
- 评估将 `WithSessionIdleTTL` 与 initialize 速率限制结合，避免 24 小时窗口内的资源耗尽。

## P2 问题

### P2-1 KillUserJobs 失败后把任务标记为 failed，重试删除账号会跳过进程清理；已完成任务的脱离子进程也不会被清理

位置：

- `internal/sandbox/session.go:1394-1440`：`KillUserJobs` 在 `killJob` 失败时执行 `SetJobFinished(id, "failed", ...)` 并释放存储，然后返回错误。
- `internal/sandbox/jobs.go:831-835`：`killJob` 对 `job.Status != "running"` 直接 `releaseJobStorage` 后返回 nil。
- `internal/sandbox/jobs.go:113-122`：后台脚本只对 `jobpid` 所在进程组执行 `kill -KILL -"$jobpid"`。
- `internal/httpapi/handlers_admin.go:198-202`：`KillUserJobs` 失败时返回 503，账号不删除；管理员重试时再次进入 `KillUserJobs`。

问题：

1. 第一次删除账号时若 `killJob` 失败（例如 Docker 临时不可用、kill 脚本失败、任务仍存活），`KillUserJobs` 会把任务状态改成 `failed`。`handleDeleteUser` 返回 503，账号保留。
2. 管理员重试时，`KillUserJobs` 读到状态为 `failed`，`killJob` 因 `job.Status != "running"` 直接返回 nil，不再尝试终止进程。随后 `CloseUserSessions`、`DeleteUserAtomic` 成功，账号被删除，但原进程可能仍在共享沙箱中运行。
3. 对于已经正常结束的任务，`killJob` 同样不会执行；如果命令用 `setsid`/双 fork 创建了脱离 `jobpid` 进程组的子进程，该子进程继承 `AT_JOB_ID`，但 wrapper 只杀 `-$jobpid`，账号删除时不会扫描并清理它。
4. `DeleteUserJobs` 只删除任务文件和数据库行，没有再次确认进程已终止。

影响：

- 删除用户或终止任务后仍可能遗留后台进程，继续占用容器资源、访问工作区或持有环境变量中的任务标识。
- 与“删除用户前先终止进程”的安全目标不一致，且失败重试路径会把临时失败变成永久跳过。

建议：

- 不要在终止成功前把任务标记为 `failed`；可使用 `kill_pending` 之类的中间状态，或保留 `running` 状态并在重试时继续尝试终止。
- `KillUserJobs` 对所有该用户的任务都执行进程扫描/终止，包括终态任务，以清理 `setsid` 脱离的后代；或在任务完成/杀进程时使用 cgroup/session 统一回收。
- 仅在确认进程不存在后再写终态和删除数据库行；补充“kill 失败后重试删除账号”和“终态任务仍有 setsid 子进程”的回归测试。

### P2-2 Docker exec 强制设置 HOME=/root，与只读 rootfs 和容器 HOME=/tmp 冲突

位置：

- `internal/sandbox/exec.go:108-117`：`ExecOptions.Env` 为 `HOME=/root`, `TERM=xterm-256color`。
- `internal/sandbox/manager.go:705-712,741-746`：容器创建时 `ReadonlyRootfs: true`、`Tmpfs{"/tmp": ...}`、`Env: []string{"HOME=/tmp", "TMPDIR=/tmp", ...}`。

问题：

- 实际验证 Docker 会合并容器环境与 exec 环境：最终 `HOME=/root`、`TMPDIR=/tmp`。
- 容器 rootfs 是只读的，`/root` 不可写；命令使用 `$HOME` 写入配置、缓存或临时文件时会失败。例如 `git` 配置、`npm`/`pip` 用户缓存、`go` 缓存以及依赖 `~` 的脚本。
- 这是 Round 19 P2-3 引入 `ReadonlyRootfs` 和容器 `HOME=/tmp` 后遗漏的 exec 路径，导致 Docker 沙箱与 local 模式行为不一致。

影响：

- Docker 运行时常见开发命令出现只读文件系统错误；用户无法在 `$HOME` 下创建文件，且 `cd ~` 进入只读的 `/root`。
- 现有测试没有覆盖 Docker exec 的实际环境，因此没有发现该回归。

建议：

- 将 `execCfg.Env` 改为 `HOME=/tmp`, `TMPDIR=/tmp`, `TERM=xterm-256color`（或明确继承容器环境且不覆盖 HOME）。
- 增加 Docker 集成测试或在 `execRaw`/Exec 参数构造处做单元测试，断言 `HOME` 与只读 rootfs 的 tmpfs 一致。

### P2-3 local 模式 DB WAL/SHM 仍可能在每小时修复前以组可读写权限存在

位置：

- `cmd/server/main.go:36-40`：local 模式将进程 umask 设为 `007`。
- `internal/db/db.go:49-76`：仅在 `Open` 时对 DB/WAL/SHM 执行 0600 chmod。
- `internal/db/db.go:86-108`：`RestrictFiles` 可重新收紧权限，但 `cmd/server/main.go:270-287` 只在每小时清理协程中调用。
- `deploy/entrypoint.sh:151-160`：只在启动时处理 sidecar 权限。

问题：

- local 模式为了工作区组访问保留 group 位，SQLite 若在运行期间因连接重建、checkpoint 或其他原因重新创建 `-wal`/`-shm`，新文件会按 umask 007 创建为 `0660`，属组为 `sandbox`。
- 数据目录为 `root:sandbox 0710`，sandbox 用户可穿越；组可读的 WAL/SHM 可能暴露设置表（包含签名密钥）、会话/密钥哈希、密码哈希等 SQLite 页面内容，组可写还会带来数据库完整性风险。
- 当前依赖每小时 `RestrictFiles` 修复，存在最长约一小时的暴露窗口。

影响：

- local 模式下命令用户可能读取或篡改 SQLite WAL/SHM，削弱控制进程与 sandbox 用户之间的隔离。
- 这是 Round 19 P3-12 的残余风险；仅靠定时 chmod 无法消除新文件创建窗口。

建议：

- 为 SQLite 连接使用独立的 umask（例如独立进程/包装层），或在每次连接重建/checkpoint 后立即重新收紧 sidecar。
- 至少在工作区文件创建路径显式处理组权限，而不是让整个控制进程使用 `007` umask。
- 考虑将数据库放在独立目录并设置 `0700`，同时确保 sidecar 由不可被 sandbox 写入的进程创建。

## P3 问题

### P3-1 审计 keyset 分页在 limit=500 时静默退化为 100 条

位置：

- `internal/httpapi/handlers_admin.go:262-275`：先规范化 `limit<=500`，然后 `fetchLimit := limit + 1`，传入 `ListAuditBefore(before, fetchLimit)`。
- `internal/db/audit.go:53-55`：`ListAuditBefore` 对 `limit > 500` 直接回退为 100。

问题：

- 当调用方请求 `limit=500&before_id=...` 时，handler 传入 501，`ListAuditBefore` 判定 `501 > 500` 并改为 100。
- `has_more` 仍然可能为 true，但本页只返回 100 条；`limit=500` 的游标分页无法按请求返回完整页。
- UI 默认 `limit=100`，因此常规界面不受影响，但公开 API 行为不一致。

建议：

- 将 `ListAuditBefore` 的上限与 `ListAudit` 对齐到 1001，或显式支持 `limit+1` 探测。
- 补充 `limit=500&before_id` 的分页测试，断言返回 500 条且 `has_more` 正确。

### P3-2 密码修改、管理员重置和删除用户时忽略 Key 列表错误，且并发新建的 Key/流可能逃逸撤销

位置：

- `internal/httpapi/handlers_account.go:87-105`：`keyIDs, _ := ListKeysByUser`，忽略错误；在 `ChangePasswordAtomic` 之前读取，之后只取消快照中的 Key 流。
- `internal/httpapi/handlers_admin.go:117-125,145-164`：重置密码前读取 `keyIDs`，事务后重新读取，但 `ListKeysByUser` 错误仍被忽略；`runtimeSessions` 读取错误也被忽略。
- `internal/httpapi/handlers_admin.go:190-191,231-233`：删除用户前读取 `keyIDs`，忽略错误。
- `internal/httpapi/handlers_keys.go:172-183`：权限变更只在禁用时取消流，权限缩减不取消正在运行的流。

问题：

- 若 `ListKeysByUser` 临时失败，数据库事务仍可能成功删除 Key，但活跃 MCP 流不会被 `closeKeyStreams` 取消，流上的工具调用可继续运行直到超时。
- 在快照和 `ChangePasswordAtomic`/`UpdateUserAtomic`/`DeleteUserAtomic` 之间并发创建的 Key，会被数据库事务删除，但其 Key ID 不在快照中，对应的活跃流不会被取消。
- 权限缩减后，已运行的长时间工具调用不会中断；后续请求会重新读取 Key 权限，但当前调用继续使用旧权限。

建议：

- 在事务内或提交后按 `user_id` 重新查询受影响 Key，并对所有 Key 调用取消；处理查询错误时返回失败或重试，不要静默忽略。
- 增加用户级流注册表或按用户取消接口，覆盖并发创建和删除。
- 权限缩减时也应取消对应 Key 的活跃流，或至少记录取消原因并设置较短的工具超时。

### P3-3 session 存活探测与 orphan 清理对 PID 文件缺失/复用处理不完整

位置：

- `internal/sandbox/session.go:655-670`：`sessionShellAlive` 只检查 `shell.pid` 中的 generation 和 `kill -0`，没有像 `sessionProcessScan` 那样验证进程 cmdline/fd0/环境标识。
- `internal/sandbox/session.go:973-1029`：`sessionProcessAlive` 在 pid 文件存在时执行脚本；脚本对单个 pid 文件缺失直接 `continue`，另一个 pid 文件死亡时返回 exit 1，不会回退到 `sessionProcessScan`。

问题：

1. PID 被容器/宿主复用时，`sessionShellAlive` 的 `kill -0` 可能返回成功，导致控制进程误认为旧 shell 仍存活，命令等待到超时或 orphan 清理延迟。
2. 当 `shell.pid` 缺失但 `keep.pid` 存在且已死亡时，`sessionProcessAlive` 返回“已死亡”，不回退到按会话 ID 扫描；如果 shell 进程仍存活，`CleanupOrphanSessions` 可能删除其目录并触发 kill 流程。
3. `sessionProcessAlive` 只对完全没有任何 pid 文件的情况调用 `sessionProcessScan`，部分缺失或 malformed 的情况覆盖不足。

建议：

- 统一使用带 cmdline/fd0/环境变量验证的进程探测逻辑；在 `sessionShellAlive` 中也校验进程归属。
- 任一 pid 文件缺失、不可读或解析失败时，回退到进程表扫描，而不是只依赖另一个 pid 文件。
- 增加 PID 复用、部分 pid 文件删除和 malformed pid 文件的测试。

### P3-4 删除账号/重置密码与正在创建 runtime session 的请求存在竞态

位置：

- `internal/httpapi/handlers_admin.go:190-218`：先 `ListSessionOwnersForUser`、`CloseUserSessions`，最后 `DeleteUserAtomic`。
- `internal/httpapi/handlers_account.go:103-110`：密码修改后关闭 Key 流和 runtime sessions。
- `internal/sandbox/session.go:206-316`：`sessionState` 在检查 owner/配额后创建 runtime 目录和 session owner。

问题：

- 一个在删除/重置之前通过认证的请求，可能在 `CloseUserSessions` 枚举完会话之后才创建新的 runtime shell。
- `DeleteUserAtomic` 会删除数据库用户、session 和 Key，但不会再次通知 sandbox 终止刚创建的 shell；`session_owners` 甚至可能在删除后由 `SetSessionOwner` 重新插入（该表没有用户外键）。
- 密码修改后新建的 Key 也存在类似窗口：事务删除 Key，但活跃流不在快照中。

建议：

- 为每个用户建立生命周期锁/状态（删除中、密码轮换中），在 `sessionState`/Key 创建/工具调用入口检查状态。
- 在数据库事务提交后再执行一次用户级 session/Key 流清理，或使用数据库事务内的删除结果驱动清理。
- 增加并发删除账号与 `ExecSession`/`CreateKey` 的竞态测试。

### P3-5 OpenDirRoot/Stat 对最终 symlink 的嵌套 mount 边界检查不完整

位置：

- `internal/sandbox/secure.go:432-456`：`OpenDirRoot` 使用 `root.Stat` 和 `root.OpenRoot`（Go `os.Root` 不设置 `RESOLVE_NO_XDEV`）。
- `internal/sandbox/files.go:761-786`：`Stat` 使用 `root.Stat` 跟随最终 symlink。
- `internal/sandbox/mounts.go:137-153`：`mountWithinCanonical` 只对传入的 canonical 路径做前缀判断；`canonicalEntryPath` 只解析父目录，不解析最终组件 symlink。

问题：

- 工作区中如果存在指向嵌套 mount 目录的 symlink，`ensureMountBoundary` 的 canonical parent 检查可能看不到最终 symlink 指向的 mount；`os.Root.Stat`/`os.Root.OpenRoot` 会跟随该 symlink，返回嵌套 mount 目录的元数据或打开其 root。
- `handlePreviewSite` 后续 `Open` 文件时通常会因 `NO_XDEV` 被拒绝，但导出的 `OpenDirRoot`/`Stat` 接口本身以及未来调用方可能绕过 mount 边界。

建议：

- 对最终路径执行 `canonicalMountPath`/`EvalSymlinks` 后的 mount 检查，或在 `OpenDirRoot`/`Stat` 中使用 `openat2(RESOLVE_BENEATH|RESOLVE_NO_XDEV)` 并拒绝 symlink 最终组件。
- 增加 symlink 指向嵌套 mount 目录的测试。

### P3-6 Search 对单文件目标忽略 glob 过滤

位置：

- `internal/sandbox/search.go:192-198`：当目标不是目录时直接 `searchFile(name)`，没有检查 `glob`。
- `internal/sandbox/search.go:227-230`：目录遍历分支才应用 `filepath.Match(glob, d.Name())`。

问题：

- `fs_search` 指定一个文件路径和 `glob=*.go` 时，即使文件名不匹配 glob，仍会搜索该文件并返回命中结果。
- 与目录搜索语义不一致，属于功能缺陷。

建议：

- 非目录目标也应用 glob 匹配；补充单文件 + 不匹配 glob 的测试。

### P3-7 container_reset 处理器缺少 Key 权限位二次校验

位置：

- `internal/mcp/tools.go:627-630`：`handleContainerReset` 只检查 `keyIsAdminNow`，没有检查 `perm.Has(key.Permissions, perm.ContainerReset)`。
- `internal/mcp/server.go:207-244`：目前依赖 `WithToolFilter` 在调用前执行权限位检查。

问题：

- 当前 mcp-go v1.7.0 确实会在 `tools/call` 时以单工具列表调用 filter，因此现有路径有效。
- 但 `wrap` 和其他工具处理器没有统一权限位二次校验；一旦过滤器行为变更、被绕过或新增调用路径，管理员名下的缺少 `container_reset` 权限位的 Key 仍可触发全局重置。

建议：

- 在 `handleContainerReset` 和 `wrap` 中按 `perm.BitForTool(name)` 做 defense-in-depth 校验；补充直接调用处理器/过滤器被禁用的测试。

### P3-8 mcpSessionGuard 将 modern 协议的 session header 当作有状态会话处理

位置：

- `internal/httpapi/server.go:823-852`：所有非 legacy 路径都会读取 `Mcp-Session-Id` 并做 owner 校验。
- `internal/httpapi/server.go:860-885`：`mcpSessionID` 对非 legacy 路径直接返回 header。
- `internal/mcp/legacy.go:79-82` 与 mcp-go 的 modern 协议实现：modern 请求使用 ephemeral session，协议层忽略 `Mcp-Session-Id`。

问题：

- 使用 2025+ modern 协议且携带历史/无效 `Mcp-Session-Id` 的客户端，会被本项目的 guard 返回 404，而 mcp-go 本身会忽略该 header 并正常处理。
- 与 README 声称的“modern 协议无会话”语义不一致，可能导致兼容性问题。

建议：

- 根据 `MCP-Protocol-Version` 判断 modern 协议时忽略或清理 `Mcp-Session-Id`，只对 legacy/stateful 协议执行 owner 校验。
- 补充 modern 协议携带旧 session header 的兼容测试。

### P3-9 cleanupArchives 读取目录错误时按部分结果计算归档预算

位置：

- `internal/sandbox/archive.go:405-453`：`cleanupArchives` 在 `ReadDir` 返回非 EOF 错误时直接 `break`，继续返回已扫描的部分 `total`/`count`。
- `internal/sandbox/archive.go:482-501`：预算判断使用部分结果。

问题：

- 目录读取中途失败时，归档数量和磁盘占用会被低估，可能允许创建超过 `maxArchiveCount`/`maxArchiveTotalBytes` 的归档。
- 失败路径没有向上返回错误，`archiveDir` 会继续执行。

建议：

- 目录读取错误应返回错误并让归档创建失败（fail closed）；或在无法完整统计时拒绝新归档。

## 已核对且未发现直接问题的部分

- 认证与密码：bcrypt 哈希、会话/API Key 只保存 SHA-256 哈希、常量时间比较、登录失败与注册限流、CSRF 双提交 cookie 与 Origin 校验逻辑整体完整。
- 数据库事务：最后管理员保护、`UpdateUserAtomic`/`DeleteUserAtomic`/`ChangePasswordAtomic` 的事务方向、SQL 参数绑定和 `_txlock=immediate` 设置未发现直接问题。
- 路径与文件：`openat2(RESOLVE_BENEATH|RESOLVE_NO_XDEV)`、`os.Root`、`O_NOFOLLOW`、`O_NONBLOCK`、嵌套 mount 检查、归档/上传临时文件 rename/link、workspace quota 预留逻辑整体较完整。
- MCP 工具权限过滤、审计脱敏、速率限制、流并发限制、请求体限制、legacy SSE 认证和签名 URL HMAC/过期校验未发现直接绕过。
- 前端动态数据基本都经过 `esc`/`textContent`，未发现明显未转义 `innerHTML`；预览站点 token 日志脱敏；静态资源缓存策略已改为 private。
- 部署脚本的路径白名单、符号链接检查、local 模式 `/root` 拒绝、Compose 只读 rootfs/tmpfs/capability 限制整体与设计一致。

## 历史问题状态

Round 19 中仍未完全关闭或保留的问题：

- P2-3：容器 rootfs 只读与 `/tmp` tmpfs 已生效，但 Docker exec `HOME=/root` 造成回归（见本轮 P2-2）；工作区命令执行期间的宿主磁盘写入仍需文件系统/卷配额。
- P2-6：共享 sandbox UID 下任务文件归属仍无法证明，需每用户独立 UID/容器或控制进程代理日志。
- P3-4：`ListAllKeys`、`ListJobIDs`、`ListJobIDsForUser` 仍无分页。
- P3-5：Reset 容器已替换后若数据库写入、runtime 清理或 wipe 失败仍缺少完整回滚。
- P3-6：任务启动与 orphan 清理的竞态仍存在；session 清理已改为分批但有界。
- P3-9：权限降低、并发新建 Key/流、多实例撤销仍存在窗口（见本轮 P3-2）。
- P3-11：local 模式仍只检查常见运行时 socket 路径和 ACL 之外的环境。
- P3-14：基础镜像仍使用 tag，未固定 digest。
- P3-18：任务 finalize 的配额扫描和逐任务 exit 探测未做批量优化。
- P3-20：下载/上传/预览仍按 idle 进展续期，没有总时长/总字节预算。
- P3-21：`touchKey` 和全局 rate window 的容量策略仍为清理过期项/拒绝新桶。
- P3-23：审计和任务清理仍不执行 VACUUM。

## 测试覆盖缺口

- 没有 Docker 运行时集成测试；Docker exec 环境（本轮 P2-2）、容器只读 rootfs、嵌套 mount 和 transfer RO mount 仅靠代码/人工验证。
- 没有 MCP initialize 会话上限/绑定失败测试；本轮 P1-1 可通过自动化测试稳定复现。
- local 测试中的 `Manager` 是手工构造的，`localUID/localGID` 为 0，没有覆盖真实 root + `su-exec sandbox` 降权路径。
- 没有 `KillUserJobs` 失败后重试、终态任务残留 setsid 子进程的测试。
- 没有审计 `limit=500&before_id` 的分页测试。
- 没有 modern MCP 协议携带 session header 的兼容测试。

## 建议处理顺序

1. 先处理 P1-1：这是认证用户可触发的全局 MCP 可用性/内存问题。
2. 处理 P2-1 和 P2-2：删除账号后进程清理与 Docker 命令环境都是高影响行为。
3. 处理 P2-3：收紧 local 模式数据库 sidecar 权限，避免签名密钥/哈希暴露。
4. 处理 P3-1、P3-2、P3-3：分页、撤销竞态和 session 清理属于容易触发或影响安全操作完整性的缺陷。
5. 其余 P3 按兼容性和防御性加固处理。

---

## 处理记录（2026-12-15）

本轮已按报告顺序处理全部 13 个问题。修改后的验证结果：`gofmt -l .`、`git diff --check`、`go vet ./...`、`go build ./...`、`node --check web/app.js`、`sh -n deploy/entrypoint.sh`、`bash -n deploy/install.sh`、`go test -race -count=1 -p 1 ./...` 全部通过。

### 已修复

- P1-1：
  - `internal/httpapi/server.go` 增加 `mcpInitializeGuard`，在调用 mcp-go 传输层前解析小型 initialize 请求并检查会话绑定配额，配额满时直接返回 503。
  - 对绑定失败的 Streamable HTTP 响应记录会话 ID，在 mcp-go 完成注册后调用新增的 `mcp.Server.DropStreamableSession` 执行完整的 DELETE 清理，删除 `activeSessions`、`sessionLastActive`、per-session tools/resources 和核心会话。
  - legacy SSE 绑定失败时不再继续发送 endpoint，而是立即写回 503 并取消请求上下文，触发 mcp-go 的 defer 注销和流清理；SSE 建立前也会预检查绑定容量。
- P2-1：`internal/sandbox/jobs.go` 的 `killJob` 改为对所有状态的任务都执行进程表扫描和终止，覆盖 `setsid` 脱离进程组的后代；`KillUserJobs` 失败时不再把任务改成 `failed`，重试删除账号仍会重新尝试终止。
- P2-2：`internal/sandbox/exec.go` 的 Docker exec 环境改为 `HOME=/tmp`、`TMPDIR=/tmp`，与只读 rootfs 和 `/tmp` tmpfs 一致。
- P2-3：`internal/db/db.go` 在 SQLite 打开前预创建并收紧 DB/WAL/SHM 为 0600，使用 `O_NOFOLLOW` 拒绝符号链接竞态，SQLite 直接复用已存在的私有 sidecar；单连接长驻期间不再由 SQLite 按 `umask 007` 创建组可读文件。
- P3-1：`internal/db/audit.go` 的 `ListAuditBefore` 上限调整为 1001，支持 handler 的 `limit=500` 时使用 `limit+1` 探测 `has_more`。
- P3-2：
  - `internal/httpapi/server.go` 增加按用户登记的流取消表，`closeUserStreams` 不依赖 Key 快照即可取消该用户全部活跃流。
  - `internal/mcp/server.go` 在工具调用入口登记可取消的调用上下文，`CancelKeyCalls`/`CancelUserCalls` 可终止包括 legacy SSE 脱离请求上下文在内的运行中工具调用。
  - 密码修改、管理员重置密码、删除用户改为先按用户取消流并记录 Key 列表错误；Key 权限变更时取消该 Key 的活跃流。
- P3-3：`internal/sandbox/session.go` 的 `sessionShellAlive` 通过 cmdline、fd0 和环境变量验证 PID 归属，拒绝复用的 PID；`sessionProcessAlive` 在任一 pid 文件缺失、损坏、符号链接或 generation 不匹配时回退到进程表扫描。
- P3-4：`internal/sandbox/manager.go` 增加用户生命周期阻塞（`BeginUserLifecycle`/`UserLifecycleBlocked`）；session 创建和后台任务启动在入口及最终提交前检查该状态。HTTP 删除用户、重置密码、修改密码期间持有阻塞，并在数据库事务后执行最终会话/任务清理；创建 Key 在创建前后检查并回滚并发创建。
- P3-5：`internal/sandbox/files.go` 增加解析最终符号链接的 `ensureResolvedMountBoundary`，`OpenDirRoot` 和 `Stat` 改用该检查，能识别指向嵌套 mount 的最终符号链接。
- P3-6：`internal/sandbox/search.go` 对单文件目标同样应用 `glob` 过滤。
- P3-7：`internal/mcp/tools.go` 的 `handleContainerReset` 增加 `container_reset` 权限位校验；`internal/mcp/server.go` 的 `wrap` 增加所有工具的权限位和管理员角色二次校验。
- P3-8：`internal/httpapi/server.go` 对 `MCP-Protocol-Version` 为 modern（>=2026-07-28）的请求忽略 `Mcp-Session-Id`，避免 guard 在传输层忽略该头之前返回 404。
- P3-9：`internal/sandbox/archive.go` 的 `cleanupArchives` 返回错误；`transfers` 读取失败、目录读取错误或扫描超过上限时归档创建失败，不再使用部分统计结果继续。

### 新增或更新的测试

- `internal/httpapi/round20_test.go`：initialize 配额预检查、modern 协议忽略旧 session header、SSE 绑定失败取消流、按用户取消流、生命周期期间拒绝创建 Key、权限缩减取消流、密码修改取消用户流。
- `internal/sandbox/sandbox_test.go`：exec 环境 HOME/TMPDIR、KillUserJobs 失败保留 running、终态任务仍探测进程、单文件 glob、归档扫描错误。
- `internal/sandbox/mounts_test.go`：最终符号链接指向嵌套 mount 的检测。
- `internal/sandbox/hardening_test.go`：PID 复用检测、pid 文件缺失回退扫描、用户生命周期阻塞 session/job。
- `internal/db/db_test.go`：umask 007 下 DB/WAL/SHM 仍为 0600、审计大 limit 探测。
- `internal/mcp/server_test.go`：container_reset 缺少权限位被拒绝、按用户/Key 取消工具调用。
- `internal/mcp/legacy_test.go`：`DropStreamableSession` 注销核心会话状态。
