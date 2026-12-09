# AI Terminal 代码审查报告（第五轮）

- 审查日期：2026-12-08
- 审查对象：`github.com/ssdxftx/ai-terminal`
- 审查基线：`3d0ee90`（`main`）+ 当前工作区未提交改动
- 审查范围：`internal/sandbox`、`internal/httpapi`、`internal/db`、`internal/config`、`internal/mcp`、`internal/auth`、`internal/iputil`、`cmd/server`、`deploy`、`web`。
- 审查方式：逐文件阅读、并发与生命周期推演、资源边界分析、现有测试复核。
- 说明：本轮只做审查，没有修改源码。第四轮修复后的代码已作为审查基线。

## 1. 验证记录

- `gofmt -l .`：无输出。
- `git diff --check`：无输出。
- `go vet ./...`：通过。
- `go test ./...`：全部通过。
- `go test -race -count=1 -p 1 ./...`：全部通过（`auth`、`config`、`db`、`httpapi`、`iputil`、`mcp`、`perm`、`sandbox`）。
- `go build ./...`：通过。
- `staticcheck` 未纳入本轮结论：当前安装的 staticcheck 基于 Go 1.25，无法分析要求 Go 1.26 的模块。
- 现有测试未覆盖本轮列出的并发、限流内存放大、取消后 exec 状态、任务配额和重复初始化问题。

## 2. 执行摘要

本轮未发现新的 P0 级宿主边界问题。第四轮移除 `SETFCAP`、增加 userns/`nosuid` 警告和文档约束的方向正确。

本轮发现 4 个 P1 级问题，集中在认证输入边界、持久会话输出解析、会话关闭并发和命令取消后的状态判断：

1. 登录用户名没有长度限制，限流表 key 可以被超大用户名放大，形成内存 DoS。
2. 会话输出解析在退出码尚未完整写入时提前返回，可能报告错误的退出码。
3. `CloseSession` 与 `ExecSession` 的启动阶段存在竞态，且 `clearCancel` 会覆盖排队请求的取消函数，可能留下孤儿 shell 或重新创建会话文件。
4. `Exec` 在上下文取消或超时后没有检查 `ContainerExecInspect.Running`，可能把仍在运行的命令报告为成功。

P2 级问题包括：`Ensure` 在运行中容器之前强制检查镜像、面板向普通用户暴露宿主路径和容器 ID、任务/密钥/上传/工作区缺少总量配额、CPU/PIDs 配置缺少 NaN/Inf/上限校验、`CleanupJobs` 在 runtime 不可用时留下孤儿文件、`killJob` 只发送 `TERM`、`sessionState` 在全局锁内做磁盘 I/O、`ApplyNetwork` 的同模式路径绕开生命周期锁，以及递归删除缺少取消。

P3 级问题主要是热路径重复初始化、会话轮询开销、归档双遍历、MCP 每次调用多次数据库写入、任务索引缺失、归档清理与目录遍历交错、兼容层整包缓冲和若干死代码。

## 3. 风险分级

| 等级 | 含义 |
| --- | --- |
| P0 | 可导致宿主提权、宿主数据被暴露或删除、核心功能不可用，需优先修复 |
| P1 | 可导致跨用户拒绝服务、任务/会话数据丢失、限流绕过、管理员无法恢复 |
| P2 | 可导致功能异常、资源耗尽、特定并发条件下的错误或部分更新 |
| P3 | 健壮性、兼容性、性能、文档和纵深防御改进 |

## 4. P1 问题

### P1-1 登录用户名未限长导致限流表内存放大

- 位置：
  - `internal/httpapi/handlers_auth.go:120-123`
  - `internal/httpapi/ratelimit.go:38`

#### 现象

`handleLogin` 读取用户名后只做 `TrimSpace`，随后直接拼进限流 key：

```go
userKey := ip + "|" + strings.ToLower(body.Username)
```

`decodeJSON` 允许约 1 MiB 的请求体，`loginLimiter.maxEntries` 为 10000。失败登录会把 `userKey` 写入 `entries`，key 的长度取决于用户名长度。

#### 影响

攻击者可以用接近 1 MiB 的用户名制造大量长 key。即使单个 IP 在 5 次失败后被 `ipKey` 阻断，使用多个 IP 或在可信代理配置错误时，仍可让限流表接近 10000 条长 key，最坏情况占用约 10 GB 内存。用户名还会被 `strings.ToLower` 复制一次，进一步增加 CPU 和内存开销。

#### 建议

- 在构造限流 key 前拒绝超过 `auth.MaxUsernameLen` 的用户名，或按 64/128 字节截断。
- 更稳妥的做法是对小写用户名做哈希后再拼 key，例如 `ip + "|" + auth.HashToken(lowerUsername)`。
- 增加测试：超长用户名登录失败后，限流表 key 长度保持有界。

### P1-2 会话输出解析在退出码未完整时提前结束

- 位置：`internal/sandbox/session.go:432-455`

#### 现象

`sessionOutputParser.feed` 找到结束标记后，直接读取标记后的剩余内容作为退出码：

```go
rest := data[idx+len(p.end):]
codeStr := rest
if i := bytes.IndexByte(rest, '\n'); i >= 0 {
    codeStr = rest[:i]
}
code, err := strconv.Atoi(strings.TrimSpace(string(codeStr)))
```

如果本次读取刚好停在结束标记之后、退出码写入之前，`rest` 为空，`Atoi` 失败，函数仍返回 `done=true` 和 `code=-1`。如果退出码被拆分，例如实际为 `127`，本次只读到 `1`，则会返回错误的退出码。

#### 影响

会话命令可能仍在运行，但 `ExecSession` 已经返回；退出码可能错误，后续输出被丢弃。该问题依赖读取窗口边界，现有测试没有覆盖。

#### 建议

- 结束标记后必须读到换行符才返回 `done`。
- 没有换行时，把结束标记和已读到的部分退出码保留在 `pending`，继续下一轮读取。
- 增加测试：分别把 `end + "\n" + "127\n"` 拆成多次 `feed`，断言只在退出码完整后返回。

### P1-3 `CloseSession` 与 `ExecSession` 启动阶段存在竞态，`clearCancel` 会覆盖取消函数

- 位置：
  - `internal/sandbox/session.go:80-93`
  - `internal/sandbox/session.go:226-227`
  - `internal/sandbox/session.go:256-270`
  - `internal/sandbox/session.go:681-700`

#### 现象

`ExecSession` 在获得会话信号量后，会依次写入 `owner`、`start.sh`、启动 shell，再进入读取循环。`CloseSession` 会先 `markClosed`，然后 `tryAcquire(5s)`；如果 5 秒内拿不到会话信号量，仍会继续 `killSession` 和 `removeRuntimeAll`。

同时，`shellSession.cancel` 只保存一个取消函数。两个并发的 `ExecSession` 调用中，后一个会覆盖前一个的取消函数；前一个结束时执行 `defer session.clearCancel()`，会把后一个的取消函数清空。这样 `markClosed` 可能无法取消正在运行的命令。

#### 影响

在关闭和启动交错时，`ExecSession` 可能在 `CloseSession` 删除目录之后重新写入 owner/start.sh，甚至启动新的 shell；随后它只检测到 `sessionClosed` 并返回，留下孤儿文件或孤儿 shell。该问题会造成资源泄漏和会话状态不一致。

#### 建议

- 为每次 `ExecSession` 分配取消令牌，`setCancel` 返回令牌，`clearCancel(token)` 只在令牌匹配时清空。
- 为每个会话增加 setup 互斥锁，覆盖“检查 current、写 owner/start.sh、启动 shell、写 FIFO”的完整阶段；`CloseSession` 删除前获取同一把锁。
- shell 启动完成后再次检查 `session.isClosed()` 和 `sessionCurrent`，如果已关闭则主动 kill 并删除会话目录。
- 增加测试：并发执行 `ExecSession` 与 `CloseSession`，断言不残留 `sessions/<id>` 目录和 shell 进程。

### P1-4 `Exec` 取消或超时后忽略 `ContainerExecInspect.Running`

- 位置：`internal/sandbox/exec.go:111-150`

#### 现象

`Exec` 在 `runCtx.Done()` 后关闭 attach 连接并等待 `stdcopy` 结束，然后调用 `ContainerExecInspect`，但只读取 `inspect.ExitCode`，没有检查 `inspect.Running`。

如果命令没有及时退出，Docker 可能返回 `Running=true` 和 `ExitCode=0`。当前代码会把该结果作为成功返回，且不会设置 `TimedOut` 或返回 `ctx.Err()`。

#### 影响

客户端断开或命令超时后，调用方可能收到“成功”结果，实际命令仍在容器内运行。对于 MCP 调用方，这会破坏超时语义，并可能让后续命令与残留进程竞争资源。

#### 建议

- 在 `inspect.Running` 为 true 时返回错误，或设置 `TimedOut` 并返回明确的取消/超时错误。
- 结合 `runCtx.Err()` 判断取消来源，区分客户端取消、服务端超时和命令自身退出。
- 增加测试：模拟 attach 结束但 exec 仍 running 的场景，断言不会返回 `ExitCode=0` 成功。

## 5. P2 问题

### P2-1 `Ensure` 在运行中容器之前强制检查镜像

- 位置：`internal/sandbox/manager.go:248-250`

#### 现象

`ensure` 在读取 `sandbox_meta` 和检查容器状态之前执行：

```go
if _, _, err := m.cli.ImageInspectWithRaw(ctx, m.cfg.SandboxImage); err != nil {
    return nil, fmt.Errorf("%w: %s", ErrImageMissing, m.cfg.SandboxImage)
}
```

#### 影响

镜像被 `docker image prune` 清理后，已经运行的容器仍然可用，但 `exec`、`ExecSession`、`StartBackground`、`Stats` 都会返回 `ErrImageMissing`，直到重新构建镜像。这会把镜像可用性和容器可用性错误地绑定在一起。

#### 建议

- 把镜像检查移到 `createLocked` 或只在确实需要创建容器时执行。
- 运行中容器路径直接返回 `markRunning`，不再依赖镜像存在。
- 如需在面板提示镜像缺失，保留独立的 `ImageExists` 查询。

### P2-2 面板向普通用户暴露宿主工作区路径和容器 ID

- 位置：
  - `internal/httpapi/handlers_dashboard.go:16-22`
  - `internal/sandbox/manager.go:42-52`
  - `internal/mcp/tools.go:493-509`

#### 现象

`Status` 包含 `Workspace` 和 `ContainerID`，`handleDashboard` 把整个 `Status` 返回给所有已登录用户。MCP 的 `container_status` 已经对非管理员隐藏这两个字段，面板接口没有做同样处理。

#### 影响

普通用户可以看到宿主绝对路径和容器 ID，为后续攻击提供环境信息。面板与 MCP 的权限策略不一致。

#### 建议

- 为普通用户构造裁剪后的 `Status` 视图，移除 `Workspace` 和 `ContainerID`。
- 管理员保留完整字段。
- 增加测试：普通用户调用 `/api/dashboard` 不包含 `workspace` 和 `container_id`。

### P2-3 任务、密钥、上传和工作区缺少总量配额

- 位置：
  - `internal/sandbox/jobs.go:61-122`
  - `internal/sandbox/jobs.go:24`
  - `internal/httpapi/handlers_keys.go:59-69`
  - `internal/httpapi/handlers_transfer.go:20`
  - `cmd/server/main.go:74`

#### 现象

- `StartBackground` 不限制每用户或全局任务数量。
- 每个任务日志上限 8 MiB，任务清理周期为 7 天。
- 创建 API key 没有数量上限。
- 单次上传限制 200 MiB，但工作区和 runtime 没有总容量限制。
- `CleanupJobs` 只按完成时间清理，无法阻止短时间大量创建任务。

#### 影响

拥有 `exec_background` 或上传权限的已认证用户可以快速创建大量任务、日志、密钥和上传文件，造成磁盘、数据库和内存压力。容器 pids 限制只能限制同时运行的进程，不能限制历史任务和日志总量。

#### 建议

- 增加每用户和全局的 running/finished 任务数上限。
- 增加每用户 API key 数量上限。
- 增加 runtime 目录总大小和工作区总大小预算，上传前检查剩余额度。
- 为任务日志和归档增加总大小统计，超过预算时拒绝创建或触发清理。

### P2-4 CPU/PIDs 配置缺少 NaN、Inf 和上限校验

- 位置：
  - `internal/config/config.go:206-207`
  - `internal/config/config.go:242-247`
  - `internal/sandbox/manager.go:371`

#### 现象

`envFloat` 会接受 `NaN` 和 `Inf`。`SandboxCPUs` 只检查 `<= 0`，NaN 和 Inf 都会通过；`NanoCPUs: int64(m.cfg.SandboxCPUs * 1e9)` 在转换时可能溢出。`SandboxPidsLimit` 只检查 `<= 0`，没有上限。

#### 影响

错误配置可能导致容器创建失败、资源限制异常，或在日志中产生难以理解的 Docker 错误。超大 PIDs 限制会削弱容器资源隔离。

#### 建议

- 使用 `math.IsNaN` 和 `math.IsInf` 拒绝非法 CPU 值。
- 为 CPU 设置合理上限，例如 64 核。
- 为 PIDs 设置合理上限，例如 65536，并保持默认 256。
- 在配置加载阶段返回明确错误，避免延迟到容器创建时才失败。

### P2-5 `CleanupJobs` 在 runtime 不可用时删除数据库记录，留下孤儿文件

- 位置：`internal/sandbox/jobs.go:394-423`

#### 现象

`CleanupJobs` 先尝试 `openRuntimeRoot`。如果失败，`rootErr != nil`，后续仍然删除数据库行，只跳过文件删除：

```go
root, rootErr := m.openRuntimeRoot()
...
if err := m.store.DeleteJob(j.ID); err != nil {
    continue
}
if rootErr == nil {
    for _, ext := range ... { _ = root.Remove(...) }
}
```

#### 影响

runtime 目录临时不可用或权限异常时，数据库记录被删除，任务文件失去索引，后续清理无法再找到它们，形成永久孤儿文件。文件删除失败时也存在同样问题。

#### 建议

- `rootErr != nil` 时直接返回错误或跳过整批清理。
- 先删除 runtime 文件，成功后再删除数据库记录。
- 记录文件删除失败的任务，留待下次重试。

### P2-6 `killJob` 只发送 `TERM` 并立即标记 killed

- 位置：`internal/sandbox/jobs.go:326-345`

#### 现象

```go
killCmd := fmt.Sprintf("kill -TERM -%d ...", pid)
_, _, _ = m.execRaw(ctx, meta.ContainerID, []string{"sh", "-c", killCmd})
...
_ = m.store.SetJobFinished(id, "killed", -1, now)
```

#### 影响

忽略 `SIGTERM` 的进程会继续运行，但数据库已经标记为 killed。用户看到任务已终止，实际进程仍占用 pids、CPU 和内存，直到容器重置。

#### 建议

- 发送 `TERM` 后等待短暂宽限期，再发送 `KILL`。
- 只有在确认进程组消失后，才把任务标记为 killed。
- 保留 pid 文件和状态，允许后续清理重试。

### P2-7 `sessionState` 在全局锁内执行磁盘 I/O

- 位置：`internal/sandbox/session.go:147-196`

#### 现象

`sessionState` 持有 `m.sessMu` 期间执行 `readRuntimeLimit`、`sessionRuntimeExists` 和 `writeRuntime`。这些操作会访问文件系统，可能因慢盘或大量会话而阻塞。

#### 影响

所有会话的创建、查询和关闭都要等待同一个全局锁。一个慢文件系统操作会阻塞其他用户的会话操作，降低并发能力。

#### 建议

- 先在锁外读取 owner 文件。
- 获取锁后复检 `m.sessions[id]`，再执行内存注册。
- owner 写入可以放到锁外，但需要重新检查会话是否已被关闭或替换。

### P2-8 `ApplyNetwork` 的同模式路径绕开生命周期锁

- 位置：
  - `internal/sandbox/manager.go:571-597`
  - `internal/sandbox/manager.go:741-744`

#### 现象

`reapIdle` 的注释说明它持有 `lifecycle` 写锁，因此不会与 `Ensure` 竞争。但 `ApplyNetwork` 在模式未变化时直接调用 `m.Ensure(ctx)`，没有获取 `lifecycle` 读锁。`Ensure` 本身也没有统一获取该锁。

#### 影响

网络设置与空闲回收可能交错：回收器停止容器时，`ApplyNetwork` 可能同时启动或检查容器，导致网络操作返回成功但容器随后被停止，或产生不必要的重建。

#### 建议

- 让 `ApplyNetwork` 的所有 `Ensure` 调用都通过统一的 `withLifecycle` 辅助函数获取读锁。
- 或把 `lifecycle` 锁的获取下沉到 `Ensure`，明确所有调用方都受保护。
- 更新 `reapIdle` 的注释，确保锁语义与实现一致。

### P2-9 `fs_delete` 和 Reset 的递归删除缺少上下文取消

- 位置：
  - `internal/sandbox/files.go:245-258`
  - `internal/sandbox/manager.go:498-507`
  - `internal/sandbox/manager.go:645-676`

#### 现象

`Delete` 直接调用 `root.RemoveAll(name)`，`wipeWorkspace` 和 `wipeRuntime` 也没有检查上下文。删除包含大量文件的目录时，操作会持续占用 goroutine。

#### 影响

客户端断开或操作超时后，删除仍会继续执行。多个大目录删除可以长期占用控制进程和磁盘 I/O。

#### 建议

- 为递归删除增加 `ctx` 参数，按批次检查取消。
- 限制单次删除的条目数，或在超时后返回并允许重试。
- 对 `fs_delete` 设置与 `fs_search` 类似的总预算。

## 6. P3 问题

### 6.1 `Ensure` 热路径重复执行镜像检查、目录初始化和全局锁

- 位置：`internal/sandbox/manager.go:231-290`

`Ensure` 被 `Exec`、`ExecSession`、`StartBackground`、`Stats` 频繁调用，每次都执行 `ImageInspect`、`ensureHostDir`、`ensureRuntimeDirs`，并在 Docker 调用期间持有 `m.mu`。建议缓存镜像存在状态，目录只初始化一次，缩小锁范围。

### 6.2 `openRuntimeRoot` 每次调用都重新初始化 runtime 目录

- 位置：
  - `internal/sandbox/secure.go:43-82`
  - `internal/sandbox/session.go:300-363`
  - `internal/sandbox/session.go:576-605`

`openRuntimeRoot` 每次都会执行 `MkdirAll`、`Lstat`、`OpenRoot`、`Chmod`。会话读取循环每 50 ms 调用一次，并重新打开 runtime root 和输出文件。建议启动时初始化一次，运行时直接打开 root；无输出时使用指数退避，使用可复用 ticker 替代 `time.After`。

### 6.3 会话轮询每次只读取 256 KiB 并固定休眠

- 位置：`internal/sandbox/session.go:300-363`

每次读取 256 KiB 后固定休眠 50 ms，高输出命令的读取速度上限约为 5 MiB/s。建议在有数据时连续读取直到没有新数据，再进入休眠；无数据时逐步增大休眠间隔。

### 6.4 `archiveDir` 对目录做两次完整遍历

- 位置：`internal/sandbox/archive.go:102-240`

第一次遍历统计文件数量和大小，第二次遍历写 tar。20k 文件场景下 stat/Info 开销翻倍。建议一次遍历收集有界元数据，再按元数据写 tar。

### 6.5 MCP 每次调用多次数据库写入和管理员查询

- 位置：
  - `internal/mcp/server.go:123-181`
  - `internal/db/db.go:30`

`wrap` 对每次工具调用执行 `TouchKeyUsed` 和 `AddAudit`；`keyIsAdmin` 在 tool filter、job/session access、container status 中重复查询用户表。SQLite 只允许一个连接。建议在认证时缓存管理员标记，节流 `TouchKeyUsed`，批量写审计。

### 6.6 Dashboard 和任务列表刷新成本偏高

- 位置：
  - `internal/httpapi/handlers_dashboard.go:16-24`
  - `internal/sandbox/jobs.go:373-382`

Dashboard 每次刷新执行 `Status`、`ImageExists`、`ListJobsFor`；任务列表最多刷新 50 个任务，每个任务都会读取日志，运行中的旧任务还可能执行 `kill -0`。建议只刷新 running 任务，缓存镜像状态，并给任务列表加分页。

### 6.7 任务查询缺少匹配索引

- 位置：
  - `internal/db/db.go:124-125`
  - `internal/db/jobs.go:144-161`

`ListRunningJobsAfter` 使用 `status + created_at + id` 排序，现有索引只有 `(status, finished_at)` 和 `(sandbox, status)`。`ListFinishedJobsBefore` 的 `status != 'running'` 也不利于索引。建议增加 `jobs(status, created_at, id)` 和针对终态任务的 partial index。

### 6.8 `cleanupArchives` 在 `ReadDir` 遍历过程中删除文件

- 位置：`internal/sandbox/archive.go:307-343`

在目录遍历中直接删除文件可能使 Linux 目录游标跳过条目，导致旧归档残留。建议按批次读取文件名，关闭目录后再删除。

### 6.9 `compatHandler` 对每个无 session 的 POST 完整缓冲 4 MiB

- 位置：`internal/mcp/legacy.go:18-38`

为了判断是否为 legacy JSON-RPC，代码把最多 4 MiB 的 body 完整读入内存再转交。建议只读取有限前缀判断，或优先依据协议版本头路由。

### 6.10 `reapIdle` 和 `Reset` 在长操作期间持有全局锁

- 位置：
  - `internal/sandbox/manager.go:741-771`
  - `internal/sandbox/manager.go:482-507`

`reapIdle` 持有 `lifecycle` 写锁执行最长 20 秒的 `ContainerStop`；`Reset` 持有 `m.mu` 执行整个 `wipeWorkspace`。建议锁只覆盖状态判断和状态标记，耗时 Docker/文件操作放到锁外。

### 6.11 `serveStatic` 每次请求重新计算 ETag

- 位置：`internal/httpapi/server.go:200-230`

嵌入资源总量约 84 KB，影响有限；可以在启动时预计算 ETag 和 Content-Type。304 分支还缺少 `Cache-Control`，建议在写 304 前设置。

### 6.12 死代码和低价值清理项

- `internal/mcp/tools.go:426-439`：第二个 `if archived` 分支不可达。
- `internal/sandbox/exec.go:26-30`：`limitedBuffer.total` 只写不读。
- `internal/db/keys.go:101-120`、`internal/db/jobs.go:137-139`：若干 helper 没有生产调用。
- `internal/sandbox/session.go:635-660`：`parseSessionOutput`、`partialSessionOutput` 只被测试使用。
- `internal/sandbox/secure.go:128`：`joinRel` 没有调用。
- `internal/sandbox/jobs.go:268-277`：`JobStatusFor` 先 `GetJob`，`jobStatus` 又 `GetJob` 一次。
- `internal/httpapi/ratelimit.go:96-122`：`evictOldestLocked` 在 10000 条上限下线性扫描。
- `internal/httpapi/handlers_keys.go:59-69`：key 名称没有长度上限。
- `deploy/docker-compose.yml:14-30`：没有透传 `AT_TRUSTED_PROXIES`，反向代理部署时所有请求会按代理 IP 限流和审计。

## 7. 建议修复顺序

1. P1-1、P1-2、P1-3、P1-4：认证输入边界、会话解析、关闭竞态和取消状态。
2. P2-1、P2-2、P2-3、P2-4：镜像检查顺序、面板信息裁剪、资源配额和配置校验。
3. P2-5、P2-6、P2-7、P2-8、P2-9：任务清理、任务终止、会话锁、生命周期锁和删除取消。
4. P3 性能项：优先 `Ensure` 热路径、`openRuntimeRoot` 重复初始化和会话轮询，再处理归档、MCP 数据库写入和任务索引。

## 8. 验证结论

现有 `go vet`、`go test`、`go test -race` 和 `go build` 全部通过，说明本轮问题集中在测试未覆盖的输入边界、并发交错和资源上限。建议在修复时同步补充以下测试：

- 超长用户名登录失败后限流 key 长度有界。
- 会话结束标记和退出码分片读取时只在退出码完整后返回。
- 并发 `ExecSession` 与 `CloseSession` 不留下孤儿目录或 shell。
- `Exec` 在 `inspect.Running` 为 true 时不返回成功。
- 镜像被删除但容器仍运行时，`exec` 和 `stats` 仍可工作。
- 普通用户 dashboard 响应不包含宿主路径和容器 ID。
- 任务、密钥、上传和工作区配额触发时返回明确错误。

## 9. 修复状态（2026-12-08）

本轮报告中的问题已按 P1 -> P2 -> P3 顺序处理，并补充了对应测试。

### 9.1 已修复

- P1-1：登录限流用户名 key 改为 `auth.HashToken(strings.ToLower(username))`，key 长度固定。
- P1-2：会话解析器在结束标记后必须读到换行符才返回，退出码可跨多次读取。
- P1-3：会话取消函数改为按 token 管理，`markClosed` 取消全部排队请求；新增 setup 互斥锁覆盖 owner/start.sh/shell/FIFO 阶段，`CloseSession` 删除前获取同一把锁。
- P1-4：`Exec` 在 attach 结束后轮询 `ContainerExecInspect`，仍在运行时返回明确错误。
- P2-1：镜像检查下沉到 `createLocked`，运行中容器不再依赖镜像存在。
- P2-2：普通用户 dashboard 裁剪 `workspace` 和 `container_id`，字段增加 `omitempty`。
- P2-3：增加每用户/全局任务配额、每用户 API key 配额、工作区总大小配额和上传前额度检查。
- P2-4：配置加载拒绝 NaN/Inf CPU、超过 64 核 CPU 和超过 65536 的 PIDs。
- P2-5：`CleanupJobs` 在 runtime 不可用时直接返回错误，先删除文件成功后再删除数据库行。
- P2-6：`killJob` 先 TERM，宽限期后 KILL，并确认进程组消失后才标记 killed。
- P2-7：`sessionState` 的 owner 读取、存在性检查和写入移出 `sessMu`，新增 `sessInitMu` 串行化创建与孤儿清理。
- P2-8：`ApplyNetwork` 的同模式检查通过 `networkMatches` 在 `lifecycle` 读锁内执行。
- P2-9：新增 `DeleteContext` 和 `removeAllContext`，`fs_delete`、Reset、wipeWorkspace/wipeRuntime 均支持上下文取消。
- P3：缓存 runtime 目录和镜像状态；会话读取循环改为连续排空加指数退避并复用 runtime root；归档改为一次遍历收集元数据；MCP 增加管理员缓存和 `TouchKeyUsed` 节流；增加任务查询索引；归档清理改为关闭目录后删除；兼容层只探测 64 KiB 前缀；静态资源预计算 ETag；移除不可达分支、`limitedBuffer.total`、`joinRel` 和测试专用生产函数；`JobStatusFor` 去掉重复查询；限流淘汰改为有界采样；key 名称增加长度上限；compose 透传新环境变量。

### 9.2 保留项

- P2-3 的 runtime 目录总大小未单独统计，目前通过任务日志上限、任务数量上限和归档总大小间接约束。
- P3 的 MCP 审计写入仍为每次调用一条，未做批量写入，以保留审计完整性。
- P3 的任务列表仍会为返回的每个任务读取日志；已通过 `LimitJobsFor` 的 50 条上限约束。
- P3 的 `reapIdle` 仍持有 `lifecycle` 写锁执行 `ContainerStop`，以保证与 `Ensure` 的互斥语义。
