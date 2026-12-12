# 代码审查报告 Round 11

- 审查对象：`/workspace` 当前工作区（HEAD `274fb33`，包含 Round 9/Round 10 未提交修复）
- 审查方式：静态代码审查 + 关键路径交叉验证 + 现有测试与构建核对 + local 容器权限实测
- 审查范围：`internal/auth`、`internal/config`、`internal/db`、`internal/httpapi`、`internal/iputil`、`internal/mcp`、`internal/perm`、`internal/sandbox`、`web`、`cmd/server`、`deploy`、镜像与 CI
- 本轮输出：只读审查；业务代码未修改

## 结论

未发现 P0 级问题。P1 共 3 项：local 模式工作区 setgid 被配置初始化清除、同设备 bind mount 会被递归删除/改写、`/message` 旧版 MCP 端点缺少请求并发与内存上限。P2 主要集中在 MCP 会话绑定、资源配额、传输并发和配置边界；P3 主要是可观测性、持久化和部署细节。

Round 10 的主要修复已确认存在：首管理员令牌、Docker 不可用保护、跨设备 wipe 终止、数据库 session owner、任务 `.pid` 扫描、每用户任务存储、MCP session 绑定、CSRF Origin、网络设置解耦等。现有 `go test -race -count=1 -p 1 ./...` 通过。

## P1

### P1-1 local 模式的工作区 setgid 被启动初始化清除，控制进程创建的文件无法被 sandbox 用户读取

**位置**

- `internal/config/config.go:436-445`：`EnsureDirs` 对每个目录执行 `restrictDir`
- `internal/config/config.go:450-460`：local 的 workspace/runtime 目录模式为 `0o770|os.ModeSetgid`
- `internal/config/config.go:557-563`：`desired := mode.Perm()` 后 `os.Chmod`
- `internal/sandbox/secure.go:62-67`、`internal/sandbox/secure.go:366`
- `internal/sandbox/files.go:457`
- `internal/sandbox/local.go:252-317`
- `cmd/server/main.go:39`、`deploy/entrypoint.sh:88-92`、`deploy/entrypoint.sh:111`

**触发条件**

1. 使用默认 local 镜像启动，entrypoint 先把 `/data/workspace`、`/data/runtime` 设置为 `2770`。
2. 应用启动时执行 `cfg.EnsureDirs()`。
3. `restrictDir` 使用 `mode.Perm()`，把 `2770` 变成 `0770`，setgid 位被清除。
4. entrypoint 已设置 `AT_LOCAL_PREPARED=1`，`prepareLocalDirs` 直接跳过，不再恢复工作区的 `2770`。
5. 控制进程以 root 在 workspace 中创建文件，父目录失去 setgid 后新文件属组变成 root，文件模式为 `0660`。

**影响**

- local 模式下 sandbox 用户无法读取或修改控制进程创建的文件，`run_code` 生成的脚本尤其明显：脚本以 root:root `0660` 写入后，`su-exec sandbox sh` 无法读取，Round 9 P1-1 的修复在默认 local 镜像中失效。
- 通过 `fs_write`、上传、预览等接口创建的文件也可能对 sandbox 命令不可读，导致工作区行为不一致。
- runtime 下的 `jobs`/`sessions` 目录会被 `prepareRuntimeSubdir` 重新恢复 setgid，workspace 没有同等恢复路径。

**实测证据**

用当前工作区构建的 local 镜像启动后：

```text
710 drwx--x--- root:sandbox /data
770 drwxrwx--- sandbox:sandbox /data/workspace
770 drwxrwx--- sandbox:sandbox /data/runtime
```

root 创建的 `0660` 文件为 `root:root`，`su-exec sandbox cat` 返回 `Permission denied`。这确认 setgid 已丢失，且文件属组没有继承 sandbox 组。

**建议修复**

- `restrictDir` 保留 `os.ModeSetgid`，例如 `desired := mode.Perm() | (mode & os.ModeSetgid)`，不要无条件使用 `mode.Perm()`。
- `writeFileAtomic`、`EditFile` 创建子目录时使用完整模式，至少保留 setgid 位。
- 在 `EnsureDirs` 之后对 local workspace 再执行一次 `prepareLocalDirs` 风格的权限修复，或取消 entrypoint 的 `AT_LOCAL_PREPARED=1` 对 workspace 的跳过。
- 增加 root + `su-exec` 集成测试：创建 `0660` 文件后确认 sandbox 用户可以读取；执行 `run_code` 并断言输出成功。

### P1-2 同设备 bind mount 会被 `fs_delete`、wipe、entrypoint chown、归档和配额扫描递归穿透

**位置**

- `internal/sandbox/files.go:77-81`：`sameDevice` 只比较 `st_dev`
- `internal/sandbox/files.go:495-540`：`removeAllContext` 递归删除
- `internal/sandbox/files.go:210-243`：`WorkspaceUsage` 递归统计
- `internal/sandbox/manager.go:1072-1136`：`wipeWorkspace`
- `internal/sandbox/local.go:283-288`：`prepareLocalDirs`
- `internal/sandbox/archive.go:134-182`：归档遍历
- `deploy/entrypoint.sh:82-92`：`find ... -xdev`

**触发条件**

1. workspace 内存在一个嵌套 bind mount，例如把宿主 `/srv/shared` bind 到 `/data/workspace/shared`。
2. bind mount 的源和 workspace 位于同一文件系统，`st_dev` 相同；`sameDevice` 会返回 true。
3. 用户调用 `fs_delete` 删除该目录，管理员执行 `container_reset(wipe_workspace=true)`，或 local entrypoint 启动执行 `find`，或 `download_url`/配额扫描遍历该目录。
4. 递归操作进入 bind mount，删除或改写的是宿主源目录中的文件。

`os.Root` 约束的是路径不能逃逸 root，bind mount 仍位于 root 路径内，因此不会被 `os.Root` 拦截。

**影响**

- `fs_delete` 可以删除宿主 bind mount 源目录中的文件，普通用户即可触发的数据破坏。
- `wipe_workspace` 可能清空宿主数据，而不是只清理 workspace 自身。
- local entrypoint 的 `find -xdev` 不会识别同设备 bind mount，可能把宿主文件 chown 给 sandbox 用户。
- 归档和配额扫描会读取宿主数据，可能造成数据泄露或配额误计。

**建议修复**

- 增加 mount point 判断，不要只比较 `st_dev`。可解析 `/proc/self/mountinfo`（或 `unix.Statx` 的 mount ID）并在递归前跳过挂载点。
- `removeAllContext`、`wipeWorkspace`、`prepareLocalDirs`、`WorkspaceUsage`、`archiveDir` 共用同一套 mount 边界判断。
- entrypoint 不能依赖 `find -xdev` 识别 bind mount；启动时检测 workspace/runtime 下的 mount 并拒绝或跳过。
- 增加测试：在临时目录内创建同设备 bind mount，验证删除和 wipe 不会进入挂载点。测试环境需要具备 mount 权限时用构建标签隔离。

### P1-3 `/message` 旧版 MCP 端点没有请求并发和内存上限

**位置**

- `internal/httpapi/server.go:223-234`：`/mcp`、`/sse` 使用 `streamGuard`，`/message` 只使用 `mcpAuth` 和 `mcpSessionGuard`
- `internal/mcp/server.go:177-179`：`MessageHandler` 暴露旧版 SSE 消息端点
- `internal/mcp/server.go:62`：`maxMCPBodyBytes = 16 << 20`
- `internal/mcp/server.go:110`：`WithSSEMaxRequestBodyBytes(maxMCPBodyBytes)`
- `internal/httpapi/server.go:100-123`：`streamGuard` 的全局/每 key/每用户并发限制

**触发条件**

1. 攻击者拥有任意一个有效 MCP key。
2. 先通过 `GET /sse` 建立一个会话，获得 `sessionId`。
3. 并发向 `POST /message?sessionId=...` 发送大量请求，每个请求体最大 16 MiB。
4. `/message` 没有 `streamGuard`，成功认证也不会被 `mcpAuthLimiter` 计数；`wrap` 的工具调用限流只在进入工具处理后才生效，通知、批处理和非工具消息不受 240 次/分钟约束。

mcp-go 的 SSE `handleMessage` 会同步读取完整请求体，再返回 `202 Accepted`，随后在独立 goroutine 中处理工具调用。只在路由上补 `streamGuard` 也会在 `202` 返回后释放，无法约束后续 goroutine。

**影响**

- 一个有效 key 可以制造大量 16 MiB 请求，控制进程内存、文件描述符和 goroutine 数量无全局上限。
- 控制容器默认 `mem_limit` 为 1 GiB，数十个并发请求即可触发 OOM，影响所有用户和面板。
- 该路径绕过了 Round 10 为 `/mcp`、`/mcp/rpc` 和 `/sse` 增加的流配额。

**建议修复**

- 为 `/message` 增加专门的 MCP 请求信号量，信号量需要覆盖消息处理 goroutine 的完整生命周期，不能只覆盖 HTTP 响应。
- 为 `/message` 设置更小的请求体上限，或按 JSON-RPC 方法区分上限。
- 在 `mcpAuth` 成功路径也加入每用户/全局并发预算，覆盖所有 MCP 传输。
- 增加压力测试：并发发送大批量 `/message`，确认内存和 goroutine 数量有上限。

## P2

### P2-1 16 MiB 请求体与 64 个全局 MCP 流的组合放大控制进程内存

**位置**

- `internal/httpapi/server.go:63-68`
- `internal/mcp/server.go:60-62`、`internal/mcp/server.go:100`、`internal/mcp/server.go:110`
- `deploy/docker-compose.yml:45`

**问题**

`maxMCPBodyBytes` 为 16 MiB，`maxMCPStreams` 为 64，`maxMCPStreamsPerUser` 为 8。理论上限为 64 × 16 MiB = 1 GiB，与 Compose 控制容器 `mem_limit: 1g` 相同；实际还有 JSON、响应缓冲和工具处理开销。

**影响**

多用户同时上传合法大小请求体时可以触发控制进程 OOM。单个用户受 8 个流限制，仍可占 128 MiB；多个用户或账号即可接近上限。

**建议**

- 给 MCP 请求体建立全局加权预算，例如按当前已读字节计数，而不是只限制流数量。
- 将 `/message`、批处理和工具响应纳入同一预算。
- 将 `maxMCPStreams` 或 `maxMCPBodyBytes` 按控制容器内存调低，并把控制容器内存纳入启动校验。

### P2-2 MCP session 绑定表满时会淘汰仍在使用的 session，导致合法客户端随机 404

**位置**

- `internal/httpapi/server.go:67`
- `internal/httpapi/server.go:483-495`
- `internal/httpapi/server.go:497-528`

**问题**

`sessionOwner` 全局最多 8192 条，达到上限后删除 `at` 最早的条目。一个有效 key 可以串行建立大量 MCP session，把表填满并淘汰其他用户的活跃绑定；被淘汰的 session 下一次携带 `Mcp-Session-Id` 请求时会被 `sessionOwnedBy` 判为未知并返回 404。

**影响**

低权限用户可以持续制造他人 MCP 会话失效，形成跨用户可用性攻击。8192 条记录本身还会占用持续内存。

**建议**

- 增加每 key、每用户的 session 绑定配额。
- 使用活跃状态和 TTL 清理，只淘汰已关闭或已过期的条目。
- 表满时拒绝新绑定并返回明确错误，避免静默淘汰活跃会话。

### P2-3 运行时会话目录被删除后，数据库中的 session owner 会被清除并允许其他用户重新绑定

**位置**

- `internal/sandbox/session.go:240-276`

**问题**

`sessionState` 发现数据库中存在 owner，但 `sessions/<id>` 目录不存在时，会删除数据库 owner，然后按当前请求用户重新设置 owner。共享沙箱中的任意用户都可以通过 `exec` 删除 `sessions/<id>` 目录（local 下 `sessions` 对 sandbox 组可写，Docker 下容器 root 可写），随后另一个用户用同一 id 请求，即可把该 session id 的所有权重置为自己的用户。

**影响**

- 会话所有权检查可被绕过，至少造成跨用户 session 拒绝服务。
- 在旧 shell 进程仍存活但目录被删除的情况下，后续请求会启动新的 shell，状态和进程归属变得不可预测。
- 该问题削弱 Round 10 P2-1 “数据库 owner 为权威来源”的承诺。

**建议**

- 数据库 owner 存在时，即使运行时目录缺失也应保持 owner 不变；将缺失目录视为已关闭或需要原 owner 重建。
- 只有 reset、管理员显式清理或确认过期的 session 才能删除 owner 记录。
- 给 session 目录增加不可由沙箱用户删除的父级保护，或在控制进程内维护不可伪造的 generation/tombstone。

### P2-4 每用户任务存储统计只取最近 1000 个 job id，超过 1000 个历史任务后配额可被低估

**位置**

- `internal/db/jobs.go:259-263`
- `internal/sandbox/jobs.go:287-310`
- `internal/sandbox/jobs.go:28-29`

**问题**

`ListJobIDsForUser` 固定 `LIMIT 1000`，`jobsStorageUsageForUser` 只统计这批 id 的文件。用户可以保留超过 1000 个已完成任务，早期日志文件不再计入每用户 256 MiB 预算；每用户创建新任务时只看到最近 1000 个文件的实际大小。

**影响**

单用户可绕过 `maxJobsStoragePerUser`，持续占用接近全局 1 GiB 的任务存储预算，挤压其他用户并增加磁盘压力。

**建议**

- 去掉任意 `LIMIT 1000`，使用分页遍历全部 job id 统计。
- 或在数据库中维护每用户存储聚合值，并在任务结束/清理时原子更新。
- 增加“创建 1001 个以上历史任务”的回归测试。

### P2-5 签名下载/预览没有并发上限，只有每分钟请求数限流

**位置**

- `internal/httpapi/server.go:626-639`
- `internal/httpapi/handlers_transfer.go:78-136`
- `internal/httpapi/handlers_transfer.go:276-350`

**问题**

`transferGuard` 只限制每分钟 600 次请求，不限制同时进行的下载、归档读取和预览。一个有效签名 URL 即可被并发打开大量连接，每个连接持有文件描述符、goroutine 和 10 分钟读写窗口。上传有 `uploadSem`，下载和预览没有对应信号量。

**影响**

持有 download 权限或泄露签名链接的用户可以耗尽控制进程文件描述符、带宽和内存，影响面板与 MCP 请求。

**建议**

- 增加全局和每 IP 的下载/预览并发信号量，和上传共享同一传输预算。
- 限制单个归档/预览的最大并发读取数。
- 对大文件下载增加带宽/字节预算，避免单个用户长期占用连接。

### P2-6 内存和 CPU 配置值可以被四舍五入为 0，Docker 侧变成无限制

**位置**

- `internal/config/config.go:138-167`：`ParseMemory`
- `internal/config/config.go:374-381`：CPU 校验
- `internal/sandbox/manager.go:651-655`：Docker `Memory`、`MemorySwap`、`NanoCPUs`

**问题**

`ParseMemory` 只拒绝 `n <= 0`，没有拒绝 `bytes` 四舍五入到 0 的值。例如 `AT_SANDBOX_MEMORY=0.0000001g` 会得到 `int64(0)`，`createLocked` 把 `Memory: 0` 传给 Docker，Docker 将其解释为不限制内存。`SandboxCPUs` 极小值也会让 `int64(cpus*1e9)` 变成 0，Docker `NanoCPUs=0` 表示不限制 CPU。

**影响**

运维误配置或恶意环境变量可以静默关闭沙箱内存/CPU 限额，突破资源隔离，导致宿主或控制进程资源耗尽。

**建议**

- 对内存设置最小值，例如至少 16 MiB；对 CPU 至少保证 `NanoCPUs > 0`，否则返回配置错误。
- 在 `config.Load` 阶段拒绝而不是延后到 `createLocked`。
- 增加极小值和小数边界测试。

### P2-7 `hasRequiredMounts` 使用未规范化的 host path 比较，符号链接路径会导致容器反复重建

**位置**

- `internal/sandbox/manager.go:582-605`
- `internal/config/config.go:227-262`
- `internal/config/config.go:500-524`

**问题**

配置校验使用 `canonicalHostPath` 检查边界，但 `Config.SandboxWorkspace`/`RuntimeDir` 仍保留原始绝对路径。Docker Inspect 返回的 `Mount.Source` 可能已经解析符号链接；`hasRequiredMounts` 直接比较 `filepath.Clean` 后的字符串。两者不一致时，每次 `Ensure` 都认为挂载缺失，强制删除并重建容器，杀掉正在运行的任务和会话。

**影响**

使用符号链接数据目录（例如 `/data -> /mnt/volume/data`）的部署会出现容器反复重建、任务中断和 Docker 资源抖动。

**建议**

- 在配置加载时把 workspace/runtime 规范化为 `EvalSymlinks` 后的真实路径，并用于配置、Docker bind 和比较。
- `hasRequiredMounts` 比较前对 source 和目标都做 canonical 化。
- 增加符号链接路径的容器复用测试。

### P2-8 `exec`/session 超时无法终止主动 `setsid` 的子进程

**位置**

- `internal/sandbox/exec.go:95-101`
- `internal/sandbox/exec.go:189-202`
- `internal/sandbox/local.go:76-83`
- `internal/sandbox/session.go:462-474`、`internal/sandbox/session.go:1131-1170`

**问题**

Docker `exec` 使用 `setsid` 建立进程组，取消时按该组杀进程；local 使用 `Setpgid` 并在取消时 `kill(-pid)`。用户命令可以再次 `setsid` 或双重 fork，脱离该进程组。命令主进程结束后，脱离的子进程继续运行，绕过 `exec` 超时和 session 关闭清理。

**影响**

用户可以长期占用 CPU、内存和 PID，且 `exec` 超时不再可靠；local 模式只能等 reset 或 UID 清理才能回收。

**建议**

- 为每次 `exec` 使用独立 cgroup 或 PID namespace，取消时清理整个 cgroup。
- 或在容器内跟踪父子进程树并递归终止，至少覆盖 `setsid` 后的子进程。
- 在文档中明确 `exec` 是“命令主进程超时”，并推荐 `exec_background` 管理长期任务；安全目标仍应实现强制回收。

## P3

### P3-1 管理员通过用户接口修改自己的密码时没有失败限流

**位置**

- `internal/httpapi/handlers_admin.go:56-73`
- `internal/httpapi/handlers_account.go:21-41`

**问题**

`/api/me/password` 使用 `passwordLimiter` 限制当前密码猜测，但管理员通过 `PATCH /api/users/{id}` 修改自己的密码时只校验 `CurrentPassword`，没有进入限流状态机。拥有管理员会话的攻击者可以高速猜测当前密码。

**建议**

复用 `passwordLimiter`，或在管理员自改密路径要求重新认证并记录失败次数。

### P3-2 设置接口在 network 未变化时不写入数据库

**位置**

- `internal/httpapi/handlers_admin.go:241-265`

**问题**

`PATCH /api/settings` 只有在 `s.mgr.Network() != networkMode` 时才进入 `ApplyNetwork` 和 `SetSetting(sandbox.network)`。如果数据库中的 network 设置缺失或与内存值不一致，管理员保存相同网络模式不会修复持久化状态，重启后可能回到旧值。

**建议**

在 network 字段非空时始终确认并写入设置；仅在网络实际变化时重建容器。

### P3-3 `handleGetSettings` 忽略 `AccessPolicy` 错误

**位置**

- `internal/httpapi/handlers_admin.go:139-143`

**问题**

数据库读取失败时，`AccessPolicy` 返回 `false`/`0` 和错误，handler 忽略错误并返回 200，管理员会看到临时访问被关闭且最大时长为 0 的假状态。

**建议**

检查错误并返回 500，避免把数据库故障伪装成配置状态。

### P3-4 MCP session 绑定的 24 小时硬编码过期会中断长期 SSE 会话

**位置**

- `internal/httpapi/server.go:490-492`

**问题**

`sessionOwnedBy` 在 `time.Since(owner.at) > 24*time.Hour` 时删除绑定。活跃超过 24 小时的 SSE 客户端下一次 POST 会收到 404，即使底层 mcp-go session 仍然存在。

**建议**

由 session 关闭事件或显式 TTL 清理，避免仅按最后一次绑定时间判断；或在过期前通过请求刷新时间。

### P3-5 SSE session 捕获只扫描前 8192 字节

**位置**

- `internal/httpapi/server.go:543-552`
- `internal/httpapi/server.go:570-586`

**问题**

`captureSessionFromBytes` 只检查前 8192 字节。如果服务器在 endpoint 事件前发送了较多注释、保活或用户内容，session ID 不会被绑定，后续 `/message` 请求会被 404 拒绝。

**建议**

流式解析 endpoint 事件，或在超过扫描窗口后继续有限扫描；同时避免把用户工具输出纳入 session ID 解析。

### P3-6 传输限流把成功请求也计为失败，并覆盖所有预览静态资源

**位置**

- `internal/httpapi/server.go:626-639`

**问题**

`transferGuard` 使用 `finishCounted(key, true)`，每个成功请求都会累加失败计数，600 次后封禁 1 分钟。预览站点加载较多 CSS/JS/图片时容易误伤合法用户。

**建议**

区分成功与失败计数，或对 `preview-site` 静态资源使用独立预算；保留异常签名失败的高成本限流。

### P3-7 `StartBackground` 在释放 lifecycle 读锁后才写脚本和启动任务，可能与 Reset 交叉

**位置**

- `internal/sandbox/jobs.go:79-160`
- `internal/sandbox/manager.go:838-921`

**问题**

`StartBackground` 只在 `Ensure` 周围持有 `lifecycle.RLock`，随后释放锁，再写 runtime 脚本并启动 job。Reset 可以在这段时间获取写锁，删除 runtime 目录或重建容器；后台任务可能写入旧路径、在旧容器启动，或留下没有对应容器的孤儿文件。

**建议**

将脚本写入和启动阶段纳入 lifecycle 读锁，或在 Reset 时等待并取消正在创建的任务；启动失败时清理 runtime 和数据库行。

### P3-8 `Status` 不调用 `ensureDocker`，Docker 恢复后面板仍显示不可用

**位置**

- `internal/sandbox/manager.go:774-813`

**问题**

启动时 Docker Ping 失败后 `cli` 为 nil；`Status` 直接读取 `m.docker()`，不触发 `ensureDocker` 的重连。Docker 恢复后，面板仍显示 `available=false`，直到某个 `Ensure`/工具调用触发重连。

**建议**

在 `Status` 中调用带短超时的 `ensureDocker`，或在后台定期刷新连接状态。

### P3-9 搜索/配额扫描条目上限会把合法的超大有状态工作区变成永久不可写

**位置**

- `internal/sandbox/files.go:210-243`：`WorkspaceUsage` 最多 200000 条目
- `internal/sandbox/files.go:286-326`：每次写入预留前扫描
- `internal/sandbox/local.go:259-276`：`prepareLocalDirs` 最多 200000 条目

**问题**

拥有 `exec` 权限的用户可以在 workspace 中创建超过 200000 个文件。之后 `WorkspaceUsage` 返回错误，所有上传/写入配额检查失败；local 非 entrypoint 场景下 `prepareLocalDirs` 还会把错误缓存到 `localDirsOnce`，导致 local 运行时持续不可用。

**建议**

用增量配额或数据库/文件系统配额替代全量扫描；扫描错误时区分“暂时无法统计”和“超过配额”，避免永久失败。为 local 初始化错误提供重试或恢复路径。

### P3-10 `hasRequiredMounts` 没有校验 workspace/runtime 的读写属性

**位置**

- `internal/sandbox/manager.go:592-605`

**问题**

workspace 和 runtime 只比较 `mount.Source`，没有检查 `Mount.RW`。如果旧容器把 workspace 或 runtime 挂成只读，代码会认为挂载有效并复用容器，后续命令、任务或会话写入失败。

**建议**

对 workspace、runtime 要求 `RW=true`，对 transfers 保持 `RW=false`；不满足时重建容器。

### P3-11 Reset 不清空 transfers 归档，旧签名链接仍可下载重置前数据

**位置**

- `internal/sandbox/manager.go:927-965`
- `internal/sandbox/manager.go:906-920`

**问题**

`resetRuntimeState` 只清理 sessions/jobs；只有 `wipe=true` 才调用 `wipeRuntime` 清理 transfers。`Reset(false)` 后旧归档文件和已签发下载 URL 仍然有效，用户可以下载重置前的工作区快照。

**建议**

明确产品语义：重置时默认清理归档，或在归档元数据中绑定 sandbox generation，重置后使旧签名失效。

### P3-12 local entrypoint 的递归 find 没有规模上限

**位置**

- `deploy/entrypoint.sh:82-92`

**问题**

local 启动时对 workspace/runtime 执行递归 `find`，条目数量没有上限。拥有 `exec` 权限的用户可以制造大量文件或深目录，使容器重启进入长时间 chown/chmod；find 还可能跨越同设备 bind mount（见 P1-2）。

**建议**

启动前限制扫描条目/深度，或在应用内增量修复权限；检测到异常规模时拒绝启动并记录明确日志，而不是无限等待。

### P3-13 部署文档与 Compose 的 local capability 说明不一致

**位置**

- `README.md:363`
- `deploy/docker-compose.yml:50-56`

**问题**

README 说明 Compose 为 local 模式保留 `CAP_CHOWN`、`CAP_DAC_OVERRIDE` 等能力，但 Compose 实际使用 Docker 运行时并 `cap_drop: ALL`，且没有为 local 模式保留这些 capability。按文档切换到 local 时可能启动失败。

**建议**

把 Compose 的说明限定为 Docker runtime，并在单独的 local Compose 示例中保留所需 capability，或在 README 明确 local 只能使用单镜像 `docker run` 命令。

## 验证记录

审查阶段未修改业务代码；处理记录见文末。当前工作区验证结果：

- `gofmt -l .`：无输出
- `git diff --check`：无输出
- `go build ./...`：通过
- `go vet ./...`：通过
- `go test -race -count=1 -p 1 ./...`：通过（auth/config/db/httpapi/iputil/mcp/perm/sandbox）
- local 容器权限实测：workspace/runtime 为 `0770`，未保留 `2770`；root 创建的 `0660` 文件对 `sandbox` 用户不可读

## 已知边界

- 当前仍为单沙箱共享模型，所有用户共享 workspace 和 runtime；跨用户读取工作区、任务日志、会话输出属于架构边界，本报告不重复列为独立漏洞。
- Docker 模式下控制进程持有 Docker socket，rootful Docker + 可写 bind mount 的宿主逃逸风险依赖 rootless Docker、userns-remap 或 nosuid 挂载。
- local 模式依赖容器边界；直接宿主运行只适合隔离的单用户主机。

## 处理记录（2026-12-11）

### P1

- **P1-1 已修复**：`restrictDir` 在收紧权限时保留 `os.ModeSetgid`；`workspaceDirPerm` 创建父目录时使用完整模式并在 `MkdirAll` 后 `Chmod`，避免新子目录丢失 setgid。新增 `TestRestrictDirPreservesSetgid`。
- **P1-2 已修复**：新增 `/proc/self/mountinfo` 解析，`fs_delete`、`wipeWorkspace`、`WorkspaceUsage`、归档和 local 目录准备会识别同设备 bind mount；递归删除在进入子树前拒绝整个挂载子树。local entrypoint 检测 workspace/runtime 下的嵌套挂载并拒绝启动。
- **P1-3 已修复**：`/message` 增加 `mcpBodyGuard` 请求体并发限制和 `messageGuard` 每 key 消息速率限制；`/mcp`、`/mcp/rpc` 也统一经过请求体并发保护，限制 16 MiB 请求体同时驻留的数量。

### P2

- **P2-1 已修复**：请求体并发上限为全局 16、每 key 4，限制 16 MiB 请求体的聚合内存。
- **P2-2 已修复**：MCP session 绑定增加每 key 128、每用户 256 的上限；表满时先清理超过 24 小时未访问的条目，再拒绝新绑定，不再淘汰活跃会话。
- **P2-3 已修复**：运行时目录缺失时不再删除数据库 owner；其他用户仍被拒绝，原 owner 可以重建目录。新增 `TestSessionOwnerSurvivesMissingRuntimeDir`。
- **P2-4 已修复**：`ListJobIDsForUser` 去掉 `LIMIT 1000`，每用户存储统计覆盖全部历史任务。新增 `TestListJobIDsForUserHasNoHiddenPageLimit`。
- **P2-5 已修复**：下载、归档和预览增加全局 24、每 IP 8 的并发限制，与上传限流分开。
- **P2-6 已修复**：`ParseMemory` 拒绝四舍五入为 0 的值；`ParseMemory` 调用方要求至少 16 MiB；CPU 至少 0.01，`createLocked` 再次校验，避免 Docker 解释为无限制。
- **P2-7 已修复**：配置加载时将 workspace/runtime 规范化为真实路径；`hasRequiredMounts` 对配置路径和 Inspect mount source 都做 canonical 比较。
- **P2-8 部分修复**：local 命令在支持时通过 `CLONE_INTO_CGROUP` 放入独立 cgroup，超时或结束会清理 `setsid`/双 fork 子进程；不支持 cgroup 时回退进程组。Docker 内主动 `setsid` 的子进程仍受容器 `pids_limit`/`mem_limit` 约束，彻底按 exec 回收需要容器侧 cgroup/namespace 支持，保留为部署边界。

### P3

- **P3-1 已修复**：管理员通过 `PATCH /api/users/{id}` 修改自己的密码时复用 `passwordLimiter`。
- **P3-2 已修复**：`PATCH /api/settings` 在 network 字段存在时始终持久化，内存值相同但数据库缺失也会被修复。
- **P3-3 已修复**：`GET /api/settings` 检查 `AccessPolicy` 错误并返回 500。
- **P3-4 已修复**：MCP session 绑定在每次有效请求时刷新时间，超过 24 小时未访问才清理，活跃长连接不会因固定 24 小时中断。
- **P3-5 已修复**：session 捕获改为跨写入保留 4 KiB 尾缓冲，session id 跨 chunk 也能识别，扫描内存有固定上限。
- **P3-6 已修复**：`transferGuard` 根据响应状态计数，成功请求不再累加失败计数；预览页面不再因静态资源加载被误封。
- **P3-7 已修复**：`StartBackground` 在脚本写入和启动期间保持 lifecycle 读锁，Reset 不会在中间删除 runtime 或替换容器。
- **P3-8 已修复**：`Status` 调用带超时的 `ensureDocker`，Docker 恢复后面板自动刷新。
- **P3-9 部分修复**：`prepareLocalDirs` 不再用 `sync.Once` 永久缓存错误，后续 `Ensure` 会重试。配额扫描的 200000 条目硬上限保留，作为防止全盘扫描 DoS 的显式边界；超过时返回可诊断错误。
- **P3-10 已修复**：`hasRequiredMounts` 要求 workspace/runtime 挂载为读写，transfers 保持只读。
- **P3-11 已修复**：Reset 和 local Reset 都会清空 transfers 归档，旧签名下载链接不能继续读取重置前快照。
- **P3-12 已修复**：local entrypoint 递归 find 增加 60 秒超时和 64 层深度限制，并在执行前拒绝嵌套挂载。
- **P3-13 已修复**：README 明确 Compose 运行 Docker runtime 且丢弃全部 capability；local 模式需使用单镜像命令并保留所需 capability。

### 处理后的验证

- `gofmt -l .`：无输出
- `git diff --check`：无输出
- `go build ./...`：通过
- `go vet ./...`：通过
- `go test -race -count=1 -p 1 ./...`：通过
- 新增回归测试：setgid 保留、极小资源值拒绝、session owner 在目录缺失后保持、MCP mount 转义、每用户任务 id 无分页上限
- `docker build -t ai-terminal:review11 .`：成功（`f3976b10012f`）
- local 容器复测：`/data/workspace`、`/data/runtime` 均为 `2770 sandbox:sandbox`；root 创建的 `0660 root:sandbox` 文件可由 `su-exec sandbox cat` 读取，确认 P1-1 的 setgid 继承恢复
