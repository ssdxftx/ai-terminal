# AI Terminal 代码审查报告（第七轮）

- 审查日期：2026-12-09
- 审查对象：`github.com/ssdxftx/ai-terminal`
- 审查基线：`3d0ee90`（`main`）+ 当前工作区未提交改动
- 审查范围：`internal/sandbox`、`internal/httpapi`、`internal/db`、`internal/config`、`internal/mcp`、`internal/auth`、`internal/iputil`、`cmd/server`、`deploy`、`web`。
- 审查方式：逐文件阅读、并发与生命周期推演、资源预算核算、路径与权限边界检查、现有测试复核，并用临时 overlay 测试复现两个资源问题。
- 说明：本轮审查后已处理报告中的问题，修复状态见第 10 节。

## 1. 验证记录

- `gofmt -l .`：无输出。
- `git diff --check`：无输出。
- `go vet ./...`：通过。
- `go test -race -count=1 -p 1 ./...`：全部通过（`auth`、`config`、`db`、`httpapi`、`iputil`、`mcp`、`perm`、`sandbox`）。
- `go build ./...`：通过。
- 临时 overlay 复现结果：
  - 连续创建 40 个会话后，注册会话数为 32，磁盘会话目录数为 40，确认配额拒绝路径会遗留孤儿目录。
  - 240 字符目录名下载归档返回 `file name too long`，确认归档文件名没有长度约束。
- `staticcheck` 未纳入本轮结论：当前环境中的 staticcheck 无法分析 Go 1.26 模块。

## 2. 执行摘要

本轮没有发现新的宿主逃逸问题。`os.Root`、`O_NOFOLLOW`、HMAC 签名、会话所有权和归档预算仍保持有效。主要风险从“路径绕过”转向“资源预算不完整”和“生命周期状态不一致”：

1. 会话创建在用户配额检查之前落盘，配额拒绝后遗留无主目录，可无限增长。
2. 后台任务的命令、脚本和日志没有运行时字节配额，数据库也会保存完整命令。
3. 旧版 SSE 连接没有数量上限，且 `/sse` 使用无限写超时，慢客户端可以永久占用 goroutine。
4. `fs_read`、`fs_search` 等非 exec 工具没有统一的并发和内存预算，可并发耗尽控制进程内存或磁盘 IO。
5. 沙箱重置在确认镜像存在之前就删除容器和（可选）清空工作区，镜像缺失时会造成数据丢失。
6. 进程重启后复用旧会话时，generation 校验会让关闭和超时无法杀死旧 shell。
7. 会话 generation、任务 PID、全局 exec 槽位、容器标签和归档文件名还存在若干边界问题。

统计：4 个 P1、8 个 P2、10 个 P3。按当前“开放注册 + 单沙箱共享”的默认部署方式，P1 中的资源问题都可被普通注册用户触发。

## 3. 风险分级

| 等级 | 含义 |
| --- | --- |
| P0 | 可导致宿主提权、宿主数据被暴露或删除、核心功能不可用 |
| P1 | 可导致跨用户拒绝服务、任务/会话数据丢失、权限绕过、管理员无法恢复 |
| P2 | 可导致功能异常、资源耗尽、特定并发条件下的错误或部分更新 |
| P3 | 健壮性、兼容性、性能、文档和纵深防御改进 |

## 4. P1 问题

### P1-1 会话配额检查在落盘之后，配额拒绝会遗留无限孤儿目录

- 位置：
  - `internal/sandbox/session.go:173`
  - `internal/sandbox/session.go:214`
  - `internal/sandbox/session.go:249-259`

#### 现象

`sessionState` 在确认当前用户会话数之前，先读取 owner 并调用 `writeRuntime`：

```go
ownerBytes, ownerErr := m.readRuntimeLimit("sessions/"+id+"/owner", 64)
...
if err := m.writeRuntime("sessions/"+id+"/owner", ..., 0o600); err != nil {
    return nil, fmt.Errorf("write session owner: %w", err)
}
...
if !access.Admin && owned >= maxSessionsPerUser {
    return nil, fmt.Errorf("too many sessions for this user ...")
}
```

`writeRuntime` 会执行 `mkdirAllSafe` 并创建 `sessions/<id>/owner`。当用户已经达到 `maxSessionsPerUser=32` 时，后续每个新 `session_id` 都会先创建一个目录和一个 owner 文件，然后才返回“too many sessions”。这些目录不会进入 `m.sessions`，也不会被 `CloseSession` 看到。

临时 overlay 测试已复现：

```text
registered sessions=32 on-disk session dirs=40
```

#### 影响

- 普通用户可以携带 `exec` 权限反复调用 `exec`，使用不同的 `session_id`，无限创建 `runtime/sessions/<id>/owner`。
- 每个目录至少占用若干 inode 和 4 KiB 左右磁盘块；长期或并发请求可耗尽宿主 inode/磁盘，影响数据库、工作区和所有用户。
- `maxSessions=128` 只限制内存中的会话，不限制磁盘上的孤儿目录。
- 沙箱离线时也会发生，因为 `sessionState` 在 `Ensure` 之前执行。

#### 建议

- 在 `writeRuntime(owner)` 之前完成用户配额判断，或先在 `sessMu` 下预留一个会话槽位，再落盘。
- 落盘失败或配额拒绝时，删除刚刚创建的 `sessions/<id>` 目录；只清理本次新建的目录，避免误删并发会话。
- 增加定期孤儿会话清理：对没有对应 `m.sessions` 入口、owner 过期或 shell 已死的目录做有界清理。
- 增加回归测试：达到 `maxSessionsPerUser` 后连续创建新 id，断言磁盘目录数不增长。

### P1-2 后台任务命令、脚本和日志没有运行时字节预算

- 位置：
  - `internal/sandbox/jobs.go:24-26`
  - `internal/sandbox/jobs.go:63`
  - `internal/sandbox/jobs.go:92-107`
  - `internal/db/jobs.go:29`
  - `internal/httpapi/server.go:106`

#### 现象

`exec_background` 的命令来自 MCP 请求体，最长接近 4 MiB。代码把完整命令写入三处：

```go
err = m.store.CreateJob(id, DefaultID, command, time.Now().Unix(), access.owner())
...
script := "#!/bin/sh\n(\n" + command + "\n)\nprintf '%s' \"$?\" > ..."
if err := m.writeRuntime("jobs/"+id+".sh", []byte(script), 0o755); err != nil { ... }
```

日志按任务最多保留 8 MiB：

```go
maxJobLogBytes = 8 << 20
maxJobsPerUser = 100
maxJobsTotal   = 1000
```

`jobs` 目录、`.sh` 文件、`.log` 文件和 `jobs.command` 数据库列都没有总字节配额。任务记录和日志在 7 天后才由管理员或定时清理删除。

#### 影响

- 单个用户可创建 100 个任务，每个保存最多 4 MiB 命令和 8 MiB 日志，约 1.2 GiB。
- 全局上限 1000 个任务时，理论写入量约 12 GiB；默认部署的数据目录通常远小于这个值。
- 命令完整写入 SQLite，删除任务行后数据库文件不会自动缩小，磁盘高水位会保留。
- `/api/dashboard` 和 `/api/jobs` 会读取并序列化完整命令，超大命令还会放大响应内存。
- 注册默认开放，普通注册用户即可自建带 `exec_background` 的密钥，因此该问题可近似匿名触发。

#### 建议

- 为 `exec_background` 命令设置独立上限，例如 64 KiB，与持久会话命令上限对齐。
- 增加运行时目录全局字节预算，覆盖 `jobs`、`sessions` 和 `tmp`，不只覆盖 `transfers`。
- 在写入 `.sh` 和数据库之前检查预算，超限时拒绝任务；日志写入也计入同一预算。
- 任务清理后考虑 `PRAGMA incremental_vacuum` 或独立数据库文件，避免命令高水位长期占用磁盘。
- 增加测试：超过命令上限、超过运行时预算时应拒绝，且不留下数据库行或脚本。

### P1-3 SSE 连接没有数量上限，且 `/sse` 使用无限写超时

- 位置：
  - `internal/httpapi/server.go:159-163`
  - `cmd/server/main.go:80-86`
  - 依赖实现：`mcp-go` `sse.go` 的 `handleSSE`

#### 现象

`setResponseDeadlines` 对 `/sse` 直接返回：

```go
case strings.HasPrefix(path, "/sse"):
    // SSE is a long-lived stream and keeps its unbounded write deadline.
    return
```

`http.Server.WriteTimeout` 又是 0。`mcp-go` 的 SSE 处理器每条连接创建 3 个 goroutine（主写循环、keepalive、通知转发），并执行阻塞的 `fmt.Fprint` + `Flush`。连接关闭前没有会话数量上限，也没有单次写超时。

#### 影响

- 任意有效 API key 都可以并发打开大量 `/sse` 连接；默认注册开放时，普通用户即可获得 key。
- 客户端不读取响应时，keepalive 写入会阻塞在 TCP 发送缓冲区，主 goroutine 永久挂起；每条连接还会保留事件队列和会话对象。
- 连接数增长会耗尽宿主文件描述符、goroutine 和内存，进而影响面板、API 和其他用户的 MCP 请求。
- `/mcp` GET 流有 70 分钟写超时，但仍没有每 key 连接上限。

#### 建议

- 为 `/sse` 和 `/mcp` 增加按 key/IP 的连接数上限，超限返回 429。
- 为 SSE 每次写入设置有限超时（例如 30 秒），使用 `http.NewResponseController(w).SetWriteDeadline`，超时就关闭该连接。
- 增加服务端空闲超时和总连接数上限；必要时只允许管理员启用旧版 SSE。
- 增加测试：慢读客户端在写超时后被断开，连接计数能正确回收。

### P1-4 非 exec 工具缺少并发和内存预算，`fs_read`/`fs_search` 可耗尽控制进程资源

- 位置：
  - `internal/sandbox/files.go:127-141`
  - `internal/sandbox/search.go:34-130`
  - `internal/sandbox/files.go:166-240`
  - `internal/mcp/tools.go:270-340`（`fs_read`/`fs_search`/`fs_write`/`fs_edit` 入口）

#### 现象

`ReadFile` 按请求上限一次性分配缓冲区：

```go
if maxBytes > maxReadBytes {
    maxBytes = maxReadBytes
}
...
buf := make([]byte, maxBytes)
```

`maxReadBytes` 为 8 MiB，`fs_read` 的 `max_bytes` 由客户端指定。返回时还会把字节切片转换为字符串，单个请求峰值约 16 MiB。

`fs_search` 每次请求可扫描最多 20,000 个文件、256 MiB 数据，`WorkspaceUsage` 每次写入还要遍历最多 200,000 个条目。这些路径都没有使用 `execSlots`，也没有按 key 的并发限制。

#### 影响

- 单个有效 key 可以并发发送大量 `fs_read(max_bytes=8MiB)`，在响应写回之前每个请求已经分配约 8 MiB 缓冲区；数百个并发请求即可耗尽宿主内存。
- `fs_search` 和 `fs_write`/`fs_edit` 的配额扫描可被并发放大，造成控制进程 CPU、磁盘 IO 和内存压力。
- 这些操作不进入容器，不受沙箱内存、CPU 和 PID 限额保护；限制只存在于控制进程内部，而控制进程当前没有统一预算。
- 普通注册用户自建密钥即可触发，跨用户拒绝服务成立。

#### 建议

- 为 MCP 工具调用增加统一的服务端并发信号量，或至少为 `fs_read`、`fs_search`、`fs_write`、`fs_edit` 增加按 key 的并发上限。
- `ReadFile` 先 `f.Stat()`，按 `min(maxBytes, info.Size())` 分配，避免小文件也分配 8 MiB。
- `WorkspaceUsage` 和配额扫描改为增量缓存或后台维护，避免每次写入都全量遍历。
- 为 `fs_search` 增加全局并发限制和实际读取字节上限。

## 5. P2 问题

### P2-1 重置在确认镜像存在之前删除容器和清空工作区

- 位置：
  - `internal/sandbox/manager.go:555-604`
  - `internal/sandbox/manager.go:414-417`

#### 现象

`Reset` 的执行顺序是：

1. `ContainerRemove` 删除旧容器；
2. 删除数据库元数据；
3. `resetRuntimeState` 清理会话和任务；
4. 如果 `wipe`，`wipeWorkspace` 删除工作区；
5. 最后调用 `createLocked`，而 `createLocked` 才检查镜像是否存在：

```go
if _, _, err := m.docker().ImageInspectWithRaw(ctx, m.cfg.SandboxImage); err != nil {
    return "", fmt.Errorf("%w: %s", ErrImageMissing, m.cfg.SandboxImage)
}
```

#### 影响

- 镜像缺失、名称写错或镜像被删除时，`handleReset(wipe=true)` 会先清空工作区，再返回 502；用户数据和旧容器都无法恢复。
- `ApplyNetwork` 内部调用 `Reset`，同样可能在镜像缺失时先移除旧容器，导致网络切换失败且沙箱消失。
- 只有在旧容器被删除后错误才出现，错误信息无法提示“操作尚未开始”。

#### 建议

- 在 `Reset` 最开始检查镜像和 Docker 可用性，确认能创建新容器后再执行删除和清空。
- 对 `wipe` 操作增加保护：只有新容器创建成功后才提交工作区删除，或先移动到可恢复的临时目录，失败时回滚。
- 增加测试：镜像缺失时 `Reset` 不应删除容器、数据库元数据或工作区文件。

### P2-2 进程重启后复用旧会话，generation 不匹配导致无法关闭旧 shell

- 位置：
  - `internal/sandbox/session.go:607-630`
  - `internal/sandbox/session.go:840-865`

#### 现象

每个新 `shellSession` 生成新的 generation，但 `start.sh` 的 `pid_alive` 只检查 PID 是否存活，不比较 generation：

```sh
pid_alive() {
  [ -f "$1" ] || return 1
  read p _gen < "$1" || return 1
  kill -0 "$p" 2>/dev/null
}
```

进程重启后，`m.sessions` 为空，但运行时目录、`shell.pid` 和存活 shell 仍在。新请求复用同一 `session_id` 时会创建 generation G2；`start.sh` 看到旧 shell.pid 存活就直接复用，不会写入 G2。之后 `CloseSession` 调用 `killSession(sessionID, G2)`：

```go
if generation != "" && gen != generation {
    continue
}
```

旧 pid 文件里仍是 G1，于是关闭和超时都会跳过这个 shell。`removeRuntimeAll` 删除目录后，旧 shell/keep 进程继续留在容器内。

#### 影响

- 进程重启后，关闭会话不能释放 shell 和 keep 进程，造成 PID 泄漏。
- 超时路径同样无法终止旧命令，用户可能持续占用容器资源。
- 如果反复重启和复用，泄漏会累积，最终触发容器 PID 上限。

#### 建议

- `pid_alive` 同时校验 generation，或复用旧 shell 后立即把 pid 文件重写为当前 generation。
- `sessionShellAlive` 也校验 generation，避免把旧 shell 当成当前会话。
- 增加测试：写入旧 generation 的 pid 文件后创建新会话，关闭新会话时断言旧进程被终止或 pid 文件被正确更新。

### P2-3 全局 exec 槽位可被单个用户长期占满

- 位置：
  - `internal/sandbox/manager.go:88-90`
  - `internal/sandbox/manager.go:236-250`
  - `internal/sandbox/exec.go:58`
  - `internal/sandbox/session.go:303`

#### 现象

所有 `exec`、`run_code` 和持久会话命令共享同一个 16 槽信号量：

```go
maxConcurrentExec = 16
```

没有按用户或按 key 的限制。单个用户可以同时发起 16 个 `exec`，每个命令都可运行到 `maxExecTimeout`（1 小时）。

#### 影响

- 一个用户占用全部 16 个槽位后，其他用户的 `exec`、`run_code` 和会话命令会一直排队到超时。
- 这是低成本跨用户拒绝服务，不需要管理员权限。
- 持久会话的排队请求也会被同一用户的长命令阻塞。

#### 建议

- 增加每用户或每 key 的并发 exec 上限，例如每用户最多 4 个，或使用公平队列。
- 为排队等待设置更短的默认超时，并在响应中明确“服务器繁忙”。
- 增加测试：单用户占满自己的配额后，其他用户仍能获得执行槽位。

### P2-4 `removeByName` 会删除所有带通用标签的受管容器

- 位置：
  - `internal/sandbox/manager.go:30`
  - `internal/sandbox/manager.go:487-510`

#### 现象

`removeByName` 按通用标签过滤并删除容器：

```go
Filters: filters.NewArgs(filters.Arg("label", managedLabel+"=true"))
...
_ = m.docker().ContainerRemove(ctx, c.ID, container.RemoveOptions{Force: true})
```

`managedLabel` 固定为 `ai-terminal.managed`，不包含实例 ID；容器名也固定为 `ai-terminal-sandbox`。

#### 影响

- 多个实例共享同一 Docker daemon 时，一个实例重置或遇到名称冲突，会删除另一个实例的沙箱容器。
- 被删除的容器内安装的软件、运行中的进程和未持久化状态全部丢失。
- 之后检查未受管同名容器时已经删除了受管容器，错误处理发生在破坏之后。

#### 建议

- 标签加入实例 ID 或数据目录哈希，例如 `ai-terminal.managed=<instance-id>`。
- 容器名也加入实例 ID，避免多实例冲突。
- 只删除与当前实例元数据匹配的容器；不要按通用标签批量删除。
- 增加测试：模拟两个实例的容器列表，重置一个实例时另一个容器不受影响。

### P2-5 后台任务配额没有用户可用的清理路径

- 位置：
  - `internal/sandbox/jobs.go:138-153`
  - `internal/sandbox/jobs.go:461-490`
  - `internal/httpapi/server.go:106`
  - `internal/httpapi/handlers_dashboard.go:85`

#### 现象

`checkJobQuota` 统计用户的所有任务行，包括已完成和已终止任务。清理入口只有管理员：

```go
s.mux.HandleFunc("POST /api/jobs/cleanup", s.withAdmin(s.handleJobsCleanup))
```

定时清理只删除 7 天前的任务；普通用户没有删除自己已完成任务的 API 或 MCP 工具。

#### 影响

- 用户完成 100 个后台任务后，在 7 天窗口内无法再启动任何后台任务。
- 错误信息提示“clean up old jobs first”，但普通用户没有清理权限，形成功能死锁。
- 对高频使用 AI 终端的用户，100 个任务可能在很短时间内达到。

#### 建议

- 配额只统计 `status='running'` 的任务，或为用户提供清理自己已完成任务的接口。
- 增加按用户删除任务/日志的工具，并限制只能删除自己的非运行任务。
- 清理成功后释放运行时文件和数据库行。

### P2-6 `fs_search` 在 stat 之后无界读取增长中的文件

- 位置：
  - `internal/sandbox/search.go:74-110`

#### 现象

`searchFile` 先检查文件大小：

```go
st, err := root.Lstat(...)
if err != nil || !st.Mode().IsRegular() || st.Size() > maxSearchFileBytes {
    return true, nil
}
...
scanner := bufio.NewScanner(f)
```

随后直接用 `bufio.Scanner` 读取整个文件，没有把读取量限制为 `maxSearchFileBytes`。文件在 `Lstat` 之后可以被容器内进程持续追加。

#### 影响

- 一个用户可以在另一个用户执行搜索时把文件从 1 MiB 增长到数十 GiB，搜索进程会持续读取，绕过 `maxSearchFileBytes` 和 `maxSearchTotalBytes`。
- 控制进程 CPU、磁盘 IO 和搜索时长被放大，形成跨用户拒绝服务。
- `scannedBytes` 只使用旧 stat 值，预算统计也不准确。

#### 建议

- 用 `io.LimitReader(f, maxSearchFileBytes)` 包装文件，并统计实际读取字节。
- 在扫描过程中定期检查实际读取量，超过预算立即截断。
- 对 `maxSearchLineBytes` 和总读取字节分别计数，不要只依赖初始 stat。

### P2-7 `fs_move` 归入写权限，绕过删除权限的语义

- 位置：
  - `internal/perm/perm.go:33-34`
  - `internal/mcp/tools.go:85-89`
  - `internal/sandbox/files.go:280-303`

#### 现象

权限定义把 `fs_move` 放在 `fs_write` 下：

```go
{Key: "fs_write", ..., Tools: []string{"fs_write", "fs_edit", "fs_move"}},
{Key: "fs_delete", ..., Tools: []string{"fs_delete"}},
```

`MoveFile` 直接执行 `root.Rename(srcName, dstName)`，可以覆盖目标文件，也可以把源文件移走使其从原路径消失。

#### 影响

- 只被授予“写文件”权限的密钥可以移动或覆盖任意工作区文件，实际达到删除和重命名的效果。
- `fs_delete` 不再构成独立的删除边界；管理员按最小权限发放“只写不删”密钥时会产生错误预期。
- 对共享工作区，误操作或恶意操作可能破坏其他用户的数据布局。

#### 建议

- 将 `fs_move` 从 `fs_write` 移到需要 `fs_delete` 的权限组，或要求同时具备 `fs_write` 和 `fs_delete`。
- 对覆盖已有目标文件的移动增加显式确认或拒绝。
- 更新权限文档，明确写权限是否包含重命名和覆盖。

### P2-8 `container_reset` 使用可取消的请求上下文执行破坏性操作

- 位置：
  - `internal/mcp/tools.go:534-548`
  - 对比：`internal/httpapi/handlers_dashboard.go:42-64`

#### 现象

HTTP 的重置路径使用 `context.WithoutCancel` 并设置 9 分钟超时：

```go
opCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 9*time.Minute)
```

MCP 路径直接传入请求上下文：

```go
if err := s.mgr.Reset(ctx, wipe); err != nil {
```

如果 MCP 客户端在重置过程中断开，`ctx` 被取消，`Reset` 可能停在删除旧容器、清理运行时之后、创建新容器之前。

#### 影响

- 重置操作可能只完成一半，留下没有沙箱的状态。
- 如果 `wipe_workspace=true`，工作区可能已被删除但新容器没有创建。
- 客户端看到连接中断，无法得知实际执行到哪一步。

#### 建议

- MCP 重置和网络切换也使用 `context.WithoutCancel` 加独立超时，与 HTTP 路径保持一致。
- 在删除任何资源之前确认新容器可以创建（见 P2-1）。
- 增加测试：取消请求上下文后，重置仍应完成或完整回滚。

## 6. P3 问题与优化项

### P3-1 长目录名导致归档文件名超过 NAME_MAX

- 位置：`internal/sandbox/archive.go:85-118`

`archiveDir` 使用 `base + "-" + UnixNano + "-" + suffix + ".tar.gz"`。`safeBaseName` 只替换特殊字符，没有截断。目录名接近 255 字节时，生成的文件名超过 255 字节，`OpenFile` 返回 `file name too long`。临时测试已复现。建议按 `NAME_MAX` 截断 base，并保留足够空间给时间戳和后缀。

### P3-2 任务 PID 复用可能终止无关进程组

- 位置：`internal/sandbox/jobs.go:314-430`

`jobGone` 和 `killJob` 只读取存储的 PID，并用 `kill -0`/`kill -TERM -pid` 判断和终止进程组。任务异常退出且没有写 `.exit` 时，容器内 PID 可能在检查前被复用；后续终止操作会作用到无关进程组。建议同时记录进程启动时间或使用容器内唯一令牌校验，避免仅凭 PID 操作。

### P3-3 `hasRuntimeMount` 只校验运行时挂载，且使用精确字符串比较

- 位置：`internal/sandbox/manager.go:393-403`

`hasRuntimeMount` 只检查 runtime 挂载，不检查 workspace 挂载；并且 `mount.Source == m.runtimeRootDir()` 依赖 Docker 返回的路径与配置字符串完全一致。配置路径包含符号链接、Docker 规范化路径或多实例路径时，可能误判为旧容器并强制重建，丢失容器内状态。建议同时校验两个挂载，并对路径做规范化比较。

### P3-4 失败任务在面板中显示为“已完成”

- 位置：`web/app.js:547-550`

```js
if (status === "killed") return '<span class="pill bad">已终止</span>';
return '<span class="pill ok">已完成</span>';
```

`status === "failed"` 会落入默认分支，显示绿色“已完成”。建议为 `failed` 增加独立错误样式和文案。

### P3-5 审计分页在 offset 上限后重复加载最后一页

- 位置：`internal/httpapi/handlers_admin.go:96-115`
- 位置：`web/app.js:1014-1045`

服务端把 `offset` 截断到 100000。前端用 `state.auditLogs.length` 作为下一次 offset；超过 100000 后服务端会重复返回最后一页，前端继续拼接，形成重复数据。建议改为基于 `id` 的 keyset 分页，或返回明确的“已到上限”状态。

### P3-6 启动失败路径复用已取消的 launch context

- 位置：`internal/sandbox/jobs.go:110-135`

`StartBackground` 使用 `launchCtx` 启动 wrapper。如果 `execRaw` 返回错误且 `launchCtx` 已超时，`jobStarted(launchCtx, ...)` 内部的 `kill -0` 检查会立即因取消而失败，即使 `.pid` 已写入且任务实际已启动，代码仍会删除数据库行和运行时文件。建议 `jobStarted` 使用独立的短超时上下文，不继承已取消的 launch 上下文。

### P3-7 超时和长度换算存在边界问题

- 位置：
  - `internal/mcp/tools.go:567-580`
  - `internal/mcp/tools.go:190-205`
  - `internal/sandbox/exec.go:50-55`

`toolTimeout` 把 float 秒直接转换为 `time.Duration`，极大值会溢出为负数，随后被当作默认超时而不是上限。`exec` 命令没有类似持久会话的 60 KiB 上限，4 MiB 命令会进入 Docker exec 参数。`preview_site` 的路径长度也没有上限，签名 token 可能远超常见 URL 长度。建议在浮点阶段先做范围裁剪，并给同步命令和站点路径增加上限。

### P3-8 设置接口的写超时短于最坏执行时间

- 位置：`internal/httpapi/server.go:172-176`
- 位置：`internal/httpapi/handlers_admin.go:147-230`

`/api/settings` 的写超时为 10 分钟，但网络应用使用 9 分钟，失败回滚还会再执行最多 2 分钟。最坏情况下回滚尚未结束，HTTP 写超时已经到达。建议把写超时提高到覆盖 9+2 分钟，或把回滚改为后台任务并尽快响应。

### P3-9 多进程部署下配额和签名密钥仍有竞态

- 位置：
  - `internal/sandbox/jobs.go:83-94`
  - `internal/httpapi/handlers_keys.go:77-84`
  - `internal/sandbox/transfer.go:24-43`

任务和密钥配额使用进程内互斥，`signingSecret` 也是先查再写。两个实例共享同一 SQLite 数据库时，仍可能同时通过配额检查，或生成不同签名密钥并互相覆盖。建议使用 `BEGIN IMMEDIATE` 事务、数据库唯一约束或显式的实例协调。

### P3-10 启动时没有清理遗留会话和任务状态

- 位置：`cmd/server/main.go:70-83`
- 位置：`internal/sandbox/session.go:173`

进程重启后 `m.sessions` 为空，但 `runtime/sessions` 下的 owner、pid 和 out 文件仍然存在；旧 shell 也可能仍在容器内运行。当前只有 `CloseSession` 被调用时才处理孤儿会话，后台任务依赖每分钟 reconciliation。建议启动时扫描一次会话目录，按 owner 和 PID 状态做有界清理或标记，并限制需要恢复的会话数量。

## 7. 上轮保留项复核

- 工作区配额仍是每次写入全量扫描，且 `writeFileAtomic` 使用 `context.Background()`；本轮未作为新问题重复计数，但 P1-4 说明它会和其他无界操作叠加。
- 会话和任务存活检查仍按 5 秒/每分钟节奏执行内部 exec；任务数量增大时会放大控制进程负载。
- `jobsDir`、`jobStatus` 和部分数据库 helper 仍只被测试使用，未影响本轮结论。

## 8. 建议修复顺序

1. P1-1：会话配额前移，落盘失败回滚，并增加孤儿目录清理。
2. P1-2：限制后台命令长度，增加运行时总字节预算。
3. P1-3、P1-4：为 MCP/SSE 增加统一连接和并发预算，修复 SSE 写超时。
4. P2-1：重置前检查镜像，避免先删除后失败。
5. P2-2、P2-3、P2-4：修复 generation、exec 公平性和容器标签作用域。
6. P2-5、P2-6、P2-7、P2-8：补用户清理路径、搜索读取上限、移动权限和 MCP 重置上下文。
7. P3：处理长归档名、任务 PID 复用、UI 状态和分页边界，再考虑多进程协调与启动清理。

## 9. 结论

第六轮的修复方向正确，路径边界和写路径配额已经明显收紧。本轮剩下的核心问题是“资源预算只覆盖了部分入口”：工作区有配额，归档有预算，但会话目录、后台任务日志/命令、SSE 连接和非 exec MCP 工具没有统一预算。在开放注册的默认配置下，这些缺口都可被普通用户放大为跨用户拒绝服务。

建议在继续增加功能前先建立统一的运行时资源预算和 MCP 并发控制，并修复重置操作的“先删除后验证”顺序。以上问题修复后，再处理 generation 复用、任务 PID 和分页等生命周期边界。
## 10. 问题修复状态

本轮审查后已按报告完成修复，源码已更新。

### 10.1 P1 修复

- P1-1：`sessionState` 在写入 owner 文件之前完成用户会话配额检查；写入或最终注册失败时移除本次新建的目录。新增 `CleanupOrphanSessions`，按 24 小时保留期清理没有内存会话入口的目录。新增 `TestSessionQuotaLeavesNoOrphanDirs` 和 `TestCleanupOrphanSessions`。
- P1-2：`exec_background` 命令上限改为 64 KiB；新增 `maxJobsStorageBytes=1 GiB`，启动任务时按脚本和日志上限预留运行时字节预算，任务结束、终止、清理或重置时释放。任务配额改为只统计运行中任务，并允许普通用户清理自己 7 天前的已完成任务。新增 `TestStartBackgroundRejectsLargeCommand`。
- P1-3：`/sse` 和 `/mcp` GET 流增加全局 64 连接、每用户 8 连接上限；超限返回 429。SSE 响应包装为 90 秒空闲写超时，每次写入自动续期，并实现 `Flush` 以兼容 SSE 刷新。新增 `TestMCPStreamLimits`。
- P1-4：MCP 文件工具增加全局 8、每用户 4 的并发上限；`exec` 和 `run_code` 增加每用户 4 的并发上限。`fs_read` 按实际文件大小分配缓冲区；`fs_search` 使用 `io.LimitReader` 和实际读取字节预算，防止文件在 stat 之后增长绕过限制。新增 `TestFSAndExecLimits`。

### 10.2 P2 修复

- P2-1：`Reset` 在删除容器、清理运行时或清空工作区之前先执行镜像预检；`createLocked` 仍保留二次检查。
- P2-2：`start.sh` 的 `pid_alive` 校验 generation，发现旧 generation 的存活进程时先终止再启动新 shell；`sessionShellAlive` 也校验 generation。
- P2-3：已通过 MCP 层每用户 exec 槽位限制控制单用户占满全局 16 槽的问题。
- P2-4：沙箱增加 `ai-terminal.instance` 标签和带实例后缀的容器名；`removeByName` 只删除当前实例的受管容器，遇到其他实例同名容器返回错误。
- P2-5：任务配额只统计运行中任务；`POST /api/jobs/cleanup` 改为登录用户可用，普通用户只清理自己的任务，管理员仍可清理全部；前端对所有用户显示清理按钮。
- P2-6：搜索读取改为有界 `LimitReader`，按实际读取字节计入总预算，超过单文件或总预算时标记 truncated 并停止。
- P2-7：`fs_move` 从 `fs_write` 权限移到 `fs_delete`，权限定义、测试和文档已同步。
- P2-8：MCP `container_reset` 使用 `context.WithoutCancel` 加 9 分钟超时，客户端断开不会再让重置停在中间状态。

### 10.3 P3 修复

- P3-1：归档基础名截断到 160 字节，避免时间戳和后缀导致文件名超过 NAME_MAX；新增长目录名归档测试。
- P3-2：`jobGone`、`jobStarted` 和 `killJob` 增加 `/proc/<pid>/cmdline` 校验，确认 PID 仍属于当前任务的包装脚本，降低 PID 复用误杀风险。
- P3-3：容器复用检查改为同时校验 `/workspace` 和运行时挂载，并对路径执行 `filepath.Clean`。
- P3-4：前端 `jobPill` 为 `failed` 增加“失败”错误样式。
- P3-5：审计分页新增 `before_id` keyset 分页，前端改用最后一条日志 ID 加载下一页；原 offset 接口保留兼容。
- P3-6：启动任务失败后的 `jobStarted` 检查使用移除取消信号的上下文，避免启动超时后误删已运行任务。
- P3-7：`toolTimeout` 在浮点阶段裁剪到 1 小时，避免转换溢出；同步 `exec` 命令限制为 64 KiB；`preview_site` 路径限制为 2048 字节。
- P3-8：`/api/settings` 写超时提高到 12 分钟，覆盖 9 分钟应用和 2 分钟回滚。
- P3-9：签名密钥改用 `GetOrCreateSetting` 的 `ON CONFLICT DO NOTHING` 原子创建；任务和密钥配额增加 SQL 内联计数插入，跨进程并发也不会越界。
- P3-10：新增 `CleanupOrphanSessions`，任务清理器启动后和每 6 小时执行一次，删除超过 24 小时且不在内存会话表中的会话目录。

### 10.4 保留项

- 工作区配额仍是 O(n) 全量扫描，`writeFileAtomic` 仍使用 `context.Background()`；P1-4 的并发限制降低了放大风险，但硬资源上限仍建议后续使用增量缓存或容器磁盘配额。
- 会话和任务存活检查仍按 5 秒/每分钟节奏执行内部 exec；在大量会话或任务下仍有优化空间。

### 10.5 验证

- `gofmt -l .`：无输出。
- `git diff --check`：无输出。
- `go build ./...`：通过。
- `go vet ./...`：通过。
- `go test -race -count=1 -p 1 ./...`：全部通过（`auth`、`config`、`db`、`httpapi`、`iputil`、`mcp`、`perm`、`sandbox`）。
- 新增测试覆盖：会话配额孤儿目录、孤儿会话清理、长目录名归档、超大后台命令、SSE 流上限、MCP 文件/执行并发上限、运行中任务计数、原子任务/密钥配额、审计 keyset 分页。
