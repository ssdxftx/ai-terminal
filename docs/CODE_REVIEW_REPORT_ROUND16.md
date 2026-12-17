# AI Terminal 代码审查报告（Round 16）

- 审查日期：2026-12-13
- 审查基线：`a30254c`
- 本轮是否修改代码：否（仅新增本报告）
- 审查范围：`cmd/server`、`internal/auth`、`internal/config`、`internal/db`、`internal/iputil`、`internal/perm`、`internal/sandbox`、`internal/mcp`、`internal/httpapi`、`web`、`deploy`、镜像 Dockerfile、GitHub Actions、README 与全部测试文件。

## 验证结果

- `go test -race -count=1 -p 1 ./...`：通过
- `go vet ./...`：通过
- `go build ./...`：通过
- `gofmt -l .`：无输出
- `git diff --check`：通过
- `node --check web/app.js`、`sh -n deploy/entrypoint.sh`、`bash -n deploy/install.sh`：通过

## 结论

本轮未发现 P0/P1 级问题。认证、SQLite 事务、密码并发控制、HMAC 签名、CSRF、MCP 工具权限过滤、工作区路径约束和预览 CSP 的主干设计仍然成立。

发现 8 个 P2 和 22 个 P3 问题，主要集中在：

- 成功请求没有计入传输/预览限流，导致名义限流只对错误请求生效
- Docker 沙箱缺少 init/reaper，存在僵尸进程耗尽 PID 上限的路径
- 旧格式会话 pid 文件与关闭失败路径会留下无法回收的会话
- 后台任务启动、存活探测和终止存在竞态与资源放大
- 共享 runtime 目录下的会话/任务文件仍可被其他 sandbox 用户篡改
- 部分管理接口和后台清理路径缺少分页、锁粒度或失败回收

## P2 问题

### P2-1 成功请求不计入传输和预览限流

位置：

- `internal/httpapi/server.go:285` `previewGuard`
- `internal/httpapi/server.go:306` `previewLimiter.finish(key, success)`
- `internal/httpapi/server.go:1025` `transferGuard`
- `internal/httpapi/server.go:1039` `transferLimiter.finish(key, success)`
- `internal/httpapi/ratelimit.go:101` `finish`
- `internal/httpapi/ratelimit.go:108` `finishCounted`

`loginLimiter.finish` 在 `success == true` 时只释放 `inflight`，不增加 `failures`。`previewGuard` 和 `transferGuard` 对正常完成的请求传入 `success=true`，因此成功请求永远不会消耗 `previewLimiter` 的 6000 次/分钟或 `transferLimiter` 的 600 次/分钟预算。

影响：

- 已签名的下载、归档、预览和静态站点请求可以被无限次成功访问，只受并发信号量约束。
- 攻击者可用有效签名链接持续消耗带宽、CPU、磁盘读和响应 goroutine。
- 限流配置与实际行为不一致，运维侧会误以为存在请求速率上限。

建议：

- 这两个 limiter 应使用 `finishCounted`，或新增明确的 `finishAll` 语义，让成功和失败请求都计数。
- 增加回归测试：连续执行 `begin/finish(true)` 超过阈值后必须返回 blocked。
- 登录/密码/注册 limiter 保持现有“成功不计数”语义，避免误改。

### P2-2 Docker 沙箱没有 init/reaper，僵尸进程可耗尽 PID 上限

位置：

- `internal/sandbox/manager.go:663` `HostConfig`
- `internal/sandbox/manager.go:700` `Cmd: []string{"sleep", "infinity"}`
- `images/alpine.Dockerfile:26` `CMD ["sleep", "infinity"]`
- `images/debian.Dockerfile:30` `CMD ["sleep", "infinity"]`

Docker 沙箱容器的 PID 1 是 `sleep infinity`，`HostConfig.Init` 未设置，镜像也没有 tini/dumb-init。容器内被 double-fork 或 `setsid` 后父进程退出的子进程会重新挂到 PID 1；`sleep` 不会 `wait` 回收它们，退出后会留下僵尸进程。

影响：

- 恶意或普通任务可以批量制造僵尸进程，逐步耗尽 `AT_SANDBOX_PIDS`（默认 256）。
- PID 上限耗尽后，沙箱内无法再创建进程，必须重置容器才能恢复。
- 该问题在 `exec`、后台任务和持久会话中都可能触发。

建议：

- 在 `container.HostConfig` 中设置 `Init: ptr(true)`，或给沙箱镜像增加 tini 并作为 ENTRYPOINT。
- 增加 Docker 集成测试：启动容器后制造多个 double-fork 子进程，确认 PID 1 能回收。

### P2-3 旧格式 pid 文件没有 generation 时，关闭会话会跳过杀进程

位置：

- `internal/sandbox/session.go:1232` `killSession`
- `internal/sandbox/session.go:1259` `if generation != "" && gen != generation`

`CloseSession` 使用当前 `session.generation` 调用 `killSession`。如果 `shell.pid` / `keep.pid` 是旧版本写入的“只有 pid、没有 generation”格式，`gen` 为空，条件成立后直接 `continue`，不会执行下面的 cmdline/fd0 校验和 kill，随后 `CloseSession` 仍会删除会话目录。

影响：

- 升级后关闭旧会话会留下 shell/keep 进程和已删除 FIFO 的读写者。
- 进程会继续占用 PID、内存和文件描述符，直到容器重置或 UID 级清理。
- 本地模式如果不在容器内，UID 级清理不会执行，泄漏更持久。

建议：

- 只有 `generation != "" && gen != "" && gen != generation` 时才跳过。
- `gen == ""` 时继续交给脚本做 cmdline/fd0 归属校验，脚本本身已经实现了该校验。
- 增加旧格式 pid 文件的关闭测试。

### P2-4 `StartBackground` 在 pid 文件尚未可见时可能删除已启动的任务

位置：

- `internal/sandbox/jobs.go:70` `StartBackground`
- `internal/sandbox/jobs.go:357` `jobStarted`

`execRaw` 启动 wrapper 后，如果返回错误或非零退出，代码立即调用 `jobStarted`。`jobStarted` 只检查 `.exit` 或 `.pid` 文件；wrapper 可能已经启动后台进程，但 pid 文件尚未落盘或尚未被控制进程看到。此时 `jobStarted` 返回 false，代码会删除数据库行并移除任务文件，但后台进程继续运行。

影响：

- 产生不在数据库中的孤儿任务，无法通过 `job_status`/`job_kill` 管理。
- 任务继续占用沙箱资源和 runtime 目录，直到容器重置。
- 与 `exec_background` 返回错误但实际已启动的竞态有关。

建议：

- 在删除任务前增加短暂重试：等待 `.pid` 出现或执行一次进程表扫描。
- 只有在确认没有 `.exit`、没有 `.pid` 匹配进程、且进程扫描也没有找到 wrapper 时才删除。
- 增加延迟写 pid 文件的故障注入测试。

### P2-5 jobs 存储按用户统计可被任意文件绕过

位置：

- `internal/sandbox/jobs.go:177` `jobsStorageUsage`
- `internal/sandbox/jobs.go:309` `jobsStorageUsageForUser`
- `internal/sandbox/jobs.go:29` `maxJobsStoragePerUser = 256 << 20`

`jobsStorageUsage` 统计 `jobs/` 下所有合法任务文件名，但 `jobsStorageUsageForUser` 只遍历数据库里属于该用户的 job id。用户通过 `exec` 在 `jobs/` 下创建任意合法文件名（例如 `aaaa.log`）时，这些文件会计入全局 1 GiB 预算，却不会计入该用户的 256 MiB 预算。

影响：

- 一个拥有 `exec` 权限的用户可以用不属于任何数据库任务的文件消耗全局 jobs 存储。
- 全局 1 GiB 用完后，所有用户的新后台任务都会被拒绝。
- 这与 workspace 共享配额不同，因为 jobs 目录在 local/Docker 中都可被 sandbox 用户写入。

建议：

- 明确 jobs 目录只能由控制进程写入，收紧目录权限并拒绝 sandbox 直接写入。
- 或者将无法归属到数据库任务的文件计入一个全局“未归属”桶，并限制其总量。
- 更彻底的做法是按用户拆分 jobs 目录，但会改变现有共享 runtime 模型。
- 增加“用户创建任意 jobs 文件”后的配额测试。

### P2-6 `CleanupOrphanSessions` 在持有全局 init 锁时递归删除

位置：

- `internal/sandbox/session.go:975` `CleanupOrphanSessions`
- `internal/sandbox/session.go:1082` `m.sessInitMu.Lock()`
- `internal/sandbox/session.go:1092` `m.killSession(...)`
- `internal/sandbox/session.go:1095` `removeAllContext(...)`

候选探测已经移到锁外，但真正执行 `killSession` 和递归 `removeAllContext` 时仍持有 `sessInitMu`。旧会话目录由 sandbox 用户可写，用户可创建包含大量文件的旧目录；清理时会在全局 init 锁内遍历和删除整棵树。

影响：

- 清理期间所有新会话创建被阻塞。
- 大量旧目录或大文件树可以造成长时间不可用。
- 这是一个由普通 sandbox 用户触发的管理面 DoS。

建议：

- 使用 per-session 锁或 tombstone 状态，避免在全局 init 锁内做递归删除。
- 删除前在锁内重新确认会话未被重建，然后释放锁执行删除，删除后再清理 tombstone。
- 增加“大量旧会话目录时新会话仍可创建”的测试。

### P2-7 任务存活探测可被用户触发大量 `/proc` 扫描

位置：

- `internal/sandbox/jobs.go:357` `jobStarted`
- `internal/sandbox/jobs.go:458` `jobExitStillRunning`
- `internal/sandbox/jobs.go:501` `jobProcessAlive`
- `internal/sandbox/jobs.go:679` `killJob`
- `internal/sandbox/jobs.go:520` `RefreshRunningJobs`

当 `.pid` 缺失或格式错误时，`jobExitStillRunning` / `jobGone` / `killJob` 会调用 `jobProcessAlive`，后者通过 `execRaw` 执行一个遍历 `/proc/[0-9]*` 的 shell 脚本。该路径不经过 `execSlot`，也不经过 `acquireUserExec`。

影响：

- 用户可以在自己的任务中删除或伪造 `.pid`，让每次 `job_status` 或后台 reconciler 触发完整 `/proc` 扫描。
- `job_status` 受 240 次/分钟的工具限流，但仍可造成大量进程创建和 `/proc` 读取。
- 多个用户/密钥可并行放大，挤占控制进程和沙箱 CPU。

建议：

- 优先信任控制进程维护的 pid 映射，减少 `/proc` 扫描。
- 对进程表扫描做全局并发限制和结果缓存，并复用 `execSlot` 或单独的扫描信号量。
- 对同一 job 的扫描设置最短间隔，避免每次轮询都扫描。
- 增加缺失 pid 文件时的限流/缓存测试。

### P2-8 `CloseSession` 失败后 closed 会话永久占位

位置：

- `internal/sandbox/session.go:1105` `CloseSession`
- `internal/sandbox/session.go:1131` `killSession` 失败直接 return
- `internal/sandbox/session.go:1135` `removeRuntimeAll` 失败直接 return
- `internal/sandbox/session.go:975` `CleanupOrphanSessions`
- `internal/sandbox/session.go:1002` 只检查 map 是否存在，不区分 closed

`CloseSession` 先 `markClosed`，如果 `killSession` 或 `removeRuntimeAll` 失败，会话仍留在 `m.sessions` 中且 `closed=true`。`sessionState` 对已关闭会话返回 `errSessionClosed`，而 `CleanupOrphanSessions` 看到 map 中存在该 id 就跳过。

影响：

- 暂时性 Docker/文件系统错误后，该 session id 无法重新创建。
- 用户只能反复重试 `CloseSession`；如果错误持续，会话永久占用内存和目录。
- 会话数量上限 `maxSessions` 也可能被 closed 条目占用。

建议：

- 在失败路径保留可重试状态，但让 `CleanupOrphanSessions` 能识别“已关闭且无存活进程”的条目并清理。
- 或者失败时将条目移入独立的 closed 清理队列，不占用活跃会话配额。
- 增加“kill 失败后会话可恢复”的测试。

## P3 问题

### P3-1 `killJob` 在 pid 文件存在但不再匹配时拒绝回退扫描

位置：`internal/sandbox/jobs.go:679`、`internal/sandbox/jobs.go:725`

`killJob` 有 pid 文件时先调用 `jobPIDMatches`；不匹配直接返回 `job pid no longer belongs to this job`，不会走无 pid 分支的 `killJobProcesses`。如果 pid 文件被写坏、PID 被复用或 wrapper 换了 pid，实际仍在运行的任务无法通过 `job_kill` 终止；reconciler 还可能把它标记为 failed。

建议：`jobPIDMatches` 返回 false 时继续调用 `killJobProcesses`，只有确认没有匹配进程后才报错或标记 killed。

### P3-2 后台任务/持久会话仍可通过 setsid/双 fork 逃逸进程组清理

位置：

- `internal/sandbox/jobs.go:758` `killJobProcesses`
- `internal/sandbox/local.go:169` `startLocalCommand`
- `internal/sandbox/local.go:274` `execRawLocal`
- `internal/sandbox/session.go:1105` `CloseSession`

同步 `exec` 在 local 模式下会尝试使用 cgroup，但 `StartBackground` 和会话 shell 通过 `execRaw` 启动，`execRawLocal` 明确使用 `withCgroup=false`。命令调用 `setsid` 或 double-fork 后可以脱离 wrapper 的进程组；`killJobProcesses` 只按 cmdline 中的 `jobs/<id>.sh` 找进程，找不到逃逸子进程时会误报已终止。

建议：为每个后台任务和会话 shell 建立独立 cgroup 并持久化 cgroup 路径，kill 时使用 `cgroup.kill`；无法建立 cgroup 时至少记录“可能未完全终止”，不要静默成功。

### P3-3 `removeAllContextMountsCanonical` 递归删除时可能跟随目录符号链接

位置：

- `internal/sandbox/files.go:653` `removeAllContextMountsCanonical`
- `internal/sandbox/files.go:684` `openDirFile(root, name)`
- `internal/sandbox/secure.go:228` `openDirFile`

该函数先用 `root.Lstat` 判断不是 symlink，再调用 `openDirFile`。`openDirFile` 的 openat2 标志没有 `O_NOFOLLOW`，会跟随 root 内的目录符号链接。竞态下，目录可以在 Lstat 后被替换为指向 root 内另一个目录的符号链接，递归删除会进入被指向的目录并删除其内容。

影响：不会逃出 workspace/runtime root，但可能删除 root 内非目标目录的数据；`wipeWorkspace` 和 reset 路径使用该函数。

建议：递归删除使用带 `O_NOFOLLOW` 的目录打开（类似 `removeAllAt`），或改用现有的 `removeAllAt` 实现；对目录 fd 使用 `openat2` + `RESOLVE_BENEATH|RESOLVE_NO_XDEV|O_NOFOLLOW`。

### P3-4 会话 shell 脚本会跟随 `in`/`out`/pid 文件符号链接

位置：

- `internal/sandbox/session.go:740` `sessionScript`
- `internal/sandbox/session.go:865` `readWindowRuntimeRoot`
- `internal/sandbox/session.go:922` `sessionProcessAlive`

`sessionScript` 中 `[ -p "$dir/in" ]`、`mkfifo "$dir/in"`、`: >> "$dir/out"`、`read p g < "$dir/shell.pid"` 等操作会跟随符号链接。`sessions/` 在 local/Docker 中可被 sandbox 用户写入，因此另一个拥有 exec 权限的用户可以篡改会话目录中的 `in`、`out`、`shell.pid`。

影响：会话输出被重定向、命令写入被劫持、会话被误判为存活/死亡；属于共享 runtime 目录的设计风险，但会破坏 API 层“会话属于某用户”的保证。

建议：在脚本中对 `in`/`out`/pid 文件使用 `[ -L ]` 拒绝符号链接；控制进程创建这些文件时使用 `O_NOFOLLOW`；或把每个会话目录放到独立用户命名空间/权限域中。

### P3-5 `readWindowRuntimeRoot` 在输出文件被截断后不会重置读取偏移

位置：`internal/sandbox/session.go:865`

如果 `out` 文件被 sandbox 用户截断到小于当前 `start`，函数直接返回空内容；后续新输出写入后，文件大小仍可能小于旧的 `start`，读取循环会一直等到超时。

建议：当 `st.Size() < start` 时将读取偏移重置为 0，或明确把该会话标记为损坏并重启 shell。

### P3-6 管理员通过用户接口重置自己的密码后没有刷新当前会话 cookie

位置：

- `internal/httpapi/handlers_admin.go:30` `handleUpdateUser`
- `internal/httpapi/handlers_admin.go:130` `UpdateUserAtomic(... clearSessions=true)`
- `internal/httpapi/handlers_account.go:77` 密码接口会 `setSessionCookie`

`PATCH /api/users/{id}` 在 `target.ID == actor.ID` 时也允许设置密码；`UpdateUserAtomic` 会删除该用户全部 sessions 和 keys，但 `handleUpdateUser` 不会像 `/api/me/password` 那样签发新 session cookie。接口返回 200，下一次请求即 401。

建议：当 actor 与 target 相同且修改密码时，拒绝该路径并提示使用 `/api/me/password`，或在该接口内生成新 session cookie。

### P3-7 删除用户/重置密码不会清理任务、runtime 会话和已签发链接

位置：

- `internal/db/users.go:216` `DeleteUserAtomic`
- `internal/db/sessions.go:125` `ChangePasswordAtomic`
- `internal/httpapi/handlers_admin.go:162` `handleDeleteUser`
- `internal/httpapi/handlers_account.go:77` `handleChangePassword`

删除用户或重置密码会删除 sessions、mcp_keys、session_owners，但不会：

- 终止该用户已启动的后台任务
- 关闭该用户的持久 shell 会话
- 失效该用户生成的签名链接

影响：被删除/重置的用户留下的任务和 shell 继续运行；已签发链接在过期前仍可访问共享工作区。

建议：删除用户时调用 manager 的 job/session 清理路径；密码重置时至少关闭该用户的 runtime 会话；签名链接无法按用户失效时，在文档中明确“重置密码不会撤销已签发链接”，或引入按用户签名作用域。

### P3-8 `handleFSMove` 的目标存在性检查是 TOCTOU

位置：`internal/mcp/tools.go:384`

`handleFSMove` 先用 `Stat(dst)` 判断目标是否存在，再调用 `MoveFile`。如果目标在两次调用之间被创建，没有 `fs_write` 权限的 `fs_delete` 用户可以覆盖它。

影响：在共享工作区中可能覆盖其他用户刚创建的文件；不过 `fs_delete` 本身允许删除目标，因此不是跨权限边界的严重提权，但仍是权限语义不一致。

建议：为 `MoveFile` 增加原子 `RENAME_NOREPLACE` 变体，在没有 `fs_write` 时使用；或者统一要求移动覆盖需要 `fs_write`。

### P3-9 `handleListUsers` 无分页

位置：`internal/httpapi/handlers_admin.go:17`

`ListUsers` 一次性返回所有用户。默认注册关闭，但允许注册或长期运行后用户数可能很大；管理员面板会一次加载全部用户。

建议：增加 limit/before_id 分页，或至少在服务端设置最大返回条数。

### P3-10 设置页提交相同网络模式时不会修复实际容器网络不一致

位置：`internal/httpapi/handlers_admin.go:264` `handleUpdateSettings`

`handleUpdateSettings` 只有 `previousNetwork != networkMode` 时才调用 `ApplyNetwork`。如果数据库/内存记录为 `bridge`，但容器实际是 `none`，管理员在设置页再次保存 `bridge` 不会触发修复；只有 `/api/sandbox/network` 会调用 `SetNetwork` 并检查实际状态。

建议：网络字段存在时，即使值相同也调用 `ApplyNetwork` 或先执行 `networkMatches`，不一致则重建。

### P3-11 local 模式只检查固定 Docker socket 路径，漏掉 rootless/自定义路径

位置：

- `cmd/server/main.go:190` `dockerSocketPaths`
- `cmd/server/main.go:220` `sandboxDockerSocketAccess`

`dockerSocketPaths` 包含常见系统路径和 `DOCKER_HOST`/`CONTAINER_HOST`，但没有自动加入 rootless Docker 常见的 `/run/user/<uid>/docker.sock`，也没有检查 `XDG_RUNTIME_DIR`。在非 root 启动且命令与控制进程共享 UID 的 local 模式下，可能漏掉可访问的 Docker socket。

建议：加入 `XDG_RUNTIME_DIR/docker.sock`、`/run/user/<uid>/docker.sock`、Podman 对应路径，并在启动时打印检测结果。

### P3-12 entrypoint 对 workspace 的 `find` 使用固定 60 秒超时

位置：

- `deploy/entrypoint.sh:31` `find_bounded`
- `deploy/entrypoint.sh:120` 对 workspace 执行递归 chown/chmod

大工作区在 60 秒内无法完成 chown/chmod 时，`timeout 60 find` 返回非零，`set -e` 让容器启动失败。对合法的大数据卷，这是启动可用性问题。

建议：将超时做成环境变量（例如 `AT_PREPARE_TIMEOUT`），默认更宽松；或在启动日志中说明如何跳过/预准备。

### P3-13 归档存储预算按未压缩大小计算

位置：

- `internal/sandbox/archive.go:198` `total += ... info.Size()`
- `internal/sandbox/archive.go:248` `disk+m.archiveReserved+total > maxArchiveTotalBytes`

`maxArchiveTotalBytes` 和 `archiveReserved` 使用的是文件未压缩大小加 header 估算，而不是最终 `.tar.gz` 的实际磁盘大小。压缩率低的文件可能让实际磁盘占用高于预算；压缩率高的文件则过度保守。

建议：在写入完成后用 `f.Stat()` 的实际大小校正预算，或同时维护未压缩和压缩两个上限。

### P3-14 `cleanupOrphanJobFiles` 删除孤儿文件时不释放存储预留

位置：

- `internal/sandbox/jobs.go:886` `cleanupOrphanJobFiles`
- `internal/sandbox/jobs.go:243` `releaseJobStorage`

如果数据库任务行已被外部删除，但 `jobStorage`/`jobStorageReserved` 仍保留该 id 的预留，`cleanupOrphanJobFiles` 只删除文件，不调用 `releaseJobStorage`。预留会一直占用全局 jobs 预算，直到进程重启或 reset。

建议：删除孤儿文件时同步 `releaseJobStorage(id)`，或在 cleanup 后重建预留表。

### P3-15 前端任务 ID 属性未转义，视图切换存在旧请求覆盖

位置：

- `web/app.js:834` `data-id="${j.id}"`
- `web/app.js:262` `loadView` 在 Promise 完成后直接写 `#content`

任务 ID 当前由服务端生成十六进制字符串，风险较低；但如果数据库被导入或旧数据包含特殊字符，`data-id` 可破坏属性。`loadView` 没有在 Promise 完成后检查 `state.view` 是否仍是发起时的视图，快速切换页面时旧请求可能覆盖新页面。

建议：对 `j.id` 使用 `esc`；在 `fn().then` 中比较捕获的 `view` 与当前 `state.view`，不一致时丢弃结果。

### P3-16 MCP 管理员缓存可能在角色变更后 30 秒内显示旧工具

位置：`internal/mcp/server.go:204` `keyIsAdmin`、`internal/mcp/server.go:247` `keyIsAdminNow`

`toolFilter` 使用 30 秒 `adminCache`。管理员被降级后，`tools/list` 可能仍显示 `container_reset`，但实际调用 `handleContainerReset` 会用 `keyIsAdminNow` 拒绝，因此不构成提权；只是 UI/工具列表短暂不一致。管理员被提升后也会短暂看不到工具。

建议：角色变更时主动失效缓存，或缩短缓存 TTL；对 `tools/list` 使用与破坏性操作相同的即时检查。

### P3-17 关闭数据库前没有等待后台 goroutine 退出

位置：

- `cmd/server/main.go:43` `defer store.Close()`
- `cmd/server/main.go:53` `defer mgr.Close()`
- `cmd/server/main.go:113` `go cleanupSessions(...)`
- `cmd/server/main.go:113` 之后启动的 reaper/reconciler/cleaner

`signal.NotifyContext` 会取消 ctx，但 `cleanupSessions`、idle reaper、job reconciler、job cleaner 没有 WaitGroup；main 返回时 `store.Close()` 可能早于这些 goroutine 的最后一次 DB 访问。

影响：关闭阶段可能出现 `sql: database is closed` 日志或未完成清理，不会造成数据损坏，但会产生噪声和不确定性。

建议：用 WaitGroup 等待后台 goroutine，或在 store 关闭前设置一个短的 drain 期限。

### P3-18 会话 pid 文件被替换为符号链接/超大文件时会跳过 kill

位置：

- `internal/sandbox/session.go:1232` `killSession`
- `internal/sandbox/session.go:1246` `readRuntime`
- `internal/sandbox/session.go:922` `sessionProcessAlive`
- `internal/sandbox/session.go:975` `CleanupOrphanSessions`

`killSession` 使用 `readRuntime`（1 MiB 上限）读取 pid 文件；如果文件被替换为符号链接、FIFO 或超过 1 MiB，读取失败后直接 `continue`，随后 `CloseSession` 删除目录但不杀 shell。`sessionProcessAlive` 对 malformed pid 文件返回错误，`CleanupOrphanSessions` 会跳过该候选，导致旧目录永久保留。

建议：对 pid 文件使用固定的 64 字节 `readRuntimeLimit`，对 symlink/FIFO/超大文件显式失败并让会话进入“不可确认”状态；清理路径应记录并重试，而不是永久跳过。

### P3-19 会话 pid 文件缺失时 `sessionProcessAlive` 直接判定无进程

位置：`internal/sandbox/session.go:922`、`internal/sandbox/session.go:1223` `sessionHasPIDFiles`

如果 sandbox 用户删除 `shell.pid` 和 `keep.pid`，但 shell/keep 仍在运行，`sessionProcessAlive` 在 `sessionHasPIDFiles` 返回 false 后直接返回 false。`CleanupOrphanSessions` 会在超过 `olderThan` 后删除该会话目录，留下孤儿 shell/keep。

影响：用户可主动制造孤儿进程；不会跨用户提权，但会泄漏资源和 FIFO 读写者。

建议：pid 文件缺失时回退到 cmdline/fd0 扫描，或在删除目录前确认没有匹配 `sessions/<id>` 的进程。

### P3-20 `jobsStorageUsage` 会直接删除 jobs 目录中的未知条目

位置：`internal/sandbox/jobs.go:177`

`jobsStorageUsage` 对非法文件名、目录和符号链接执行 `root.RemoveAll(p)`。虽然 jobs 目录是内部 runtime 目录，但 sandbox 用户可写；用户可能在 jobs 下放置诊断文件、临时文件或误命名文件，下一次任务启动时会被静默删除。

建议：对未知条目先记录日志并拒绝新任务，或移动到隔离的 quarantine 目录；至少在文档中说明 jobs 目录会被自动清理。

### P3-21 Dockerfile 未固定 apk/apt 包版本

位置：

- `Dockerfile:9` `apk add --no-cache ...`
- `images/alpine.Dockerfile:5`
- `images/debian.Dockerfile:5`

基础镜像标签固定，但包管理器安装的软件版本随仓库变化，构建不可完全复现；安全扫描结果也会随时间漂移。

建议：对生产镜像使用固定版本或构建时锁定仓库快照；至少在 CI 中保留 SBOM/漏洞扫描结果。

### P3-22 CI 只豁免单个已知漏洞 ID

位置：`.github/workflows/ci.yml:35`

`govulncheck` SARIF 过滤只允许 `GO-2026-7067`。如果同一依赖出现新的 no-fix advisory，CI 会失败，这是安全默认；但如果维护者决定接受多个已知 no-fix 项，需要手动维护列表。当前逻辑本身没有错误，属于运维可维护性观察。

建议：把允许列表放入单独配置文件并记录每个 advisory 的接受原因和复查日期。

## 已核对且未发现新问题的部分

以下路径本轮重点核对，未发现需要单列的问题：

- 密码校验、bcrypt 并发信号量、登录/注册限流（除 P2-1 的传输/预览 limiter）
- SQLite 迁移、事务、唯一约束、last-admin 保护、密码/角色乐观并发
- CSRF 双重提交、Origin 校验、Cookie 属性、会话 token 哈希
- MCP Bearer 鉴权、工具过滤器在 `tools/call` 时生效、能力位映射
- HMAC 签名、过期检查、临时访问开关、站点 token
- `openat2(RESOLVE_BENEATH|RESOLVE_NO_XDEV)` 路径约束、符号链接最终组件拒绝、跨挂载拒绝
- 工作区读写配额预留、编辑放大预测、上传流式限制
- Docker capability 白名单、`no-new-privileges`、内存/CPU/PID/nofile 限制、runtime bind 挂载
- 预览 HTML/SVG 的 CSP、下载 `Content-Disposition`、签名 URL 不信任 Host
- 前端主要 `innerHTML` 插值点的 `esc` 使用、无内联事件处理器
- entrypoint 的路径规范化、tmp 目录策略、嵌套挂载拒绝、数据库文件权限
- Compose 的只读根、tmpfs、cap_drop、Docker socket 挂载和 local/Docker 运行时区分

## 设计残余风险

这些不是单个函数的直接缺陷，但会影响安全边界，建议在文档或后续版本中明确：

1. **共享工作区**：所有用户/密钥共享 `/workspace`，拥有 `fs_read`/`download` 的用户可以读取其他用户文件。
2. **共享 runtime**：`jobs/`、`sessions/` 对 sandbox 用户可写；API 层的任务/会话所有权不能阻止文件系统层面的篡改。
3. **共享配额**：workspace 2 GiB、jobs 1 GiB、archive 2 GiB 都是全局预算，一个用户可能耗尽并影响其他用户。
4. **local 模式隔离弱于 Docker**：非 root 启动时命令与控制进程共享 UID；README 已说明。
5. **Docker rootful + 可写 bind mount**：容器 root 可在宿主工作区创建 setuid 文件；需要 rootless/userns-remap 或 nosuid。
6. **已签发链接无法按用户撤销**：删除用户或重置密码不会使已签发的 HMAC 链接失效，只能等过期或关闭全局临时访问。

## 测试缺口

建议优先补充以下回归测试：

- 成功请求连续触发 `previewGuard`/`transferGuard` 后必须限流
- 旧格式 pid 文件（无 generation）关闭会话必须杀进程
- `CloseSession` 在 kill/remove 失败后可恢复，不永久占用 session id
- `StartBackground` 延迟写 pid 文件时不产生孤儿任务
- jobs 目录中任意文件对 per-user/global 配额的影响
- `CleanupOrphanSessions` 大量旧目录时新会话仍可创建
- 缺失/伪造 pid 文件时任务探测的并发和频率限制
- Docker 沙箱 PID 1 回收 double-fork 子进程
- `removeAllContextMountsCanonical` 目录符号链接竞态
- 会话 `out` 被截断/替换为符号链接时的行为
- 管理员通过用户接口重置自己密码后的会话状态
- 删除用户/重置密码后任务、runtime 会话和签名链接的状态
- `handleFSMove` 目标并发创建的权限行为
- 前端任务 ID 特殊字符和视图切换竞态

## 建议处理顺序

1. 修复 P2-1（成功请求限流）和 P2-2（Docker init/reaper），这两个直接影响可用性和资源上限。
2. 修复 P2-3、P2-4、P2-8，处理会话/任务生命周期泄漏。
3. 修复 P2-5、P2-6、P2-7，处理共享 runtime 的资源放大和锁粒度。
4. 处理 P3-1、P3-2、P3-3、P3-4、P3-5，继续收紧任务/会话/删除路径。
5. 处理 P3-6 至 P3-14 的管理接口、路径和配额一致性问题。
6. 最后处理 P3-15 至 P3-22 的前端、缓存、关闭顺序和构建可维护性问题。

## 处理记录（2026-12-13）

本轮已按报告逐项处理，除 P3-21 外均落地代码或文档。工作区同时包含 Round 15 的未提交改动，本记录只描述本轮针对 Round 16 的变更。

### P2 处理结果

| 编号 | 状态 | 处理 |
| --- | --- | --- |
| P2-1 | 已修复 | `previewGuard`、`transferGuard` 改用 `finishCounted`，成功请求也消耗分钟预算。 |
| P2-2 | 已修复 | Docker `HostConfig.Init=true`，由 Docker init 回收 double-fork 僵尸进程。 |
| P2-3 | 已修复 | `killSession` 只在 `generation` 与文件内 generation 都非空且不一致时跳过，旧格式 pid 继续走 cmdline/fd0 校验。 |
| P2-4 | 已修复 | `StartBackground` 在启动失败路径调用 `waitJobStarted`，最多等待 3 秒并回退到进程表扫描，避免删除已启动任务。 |
| P2-5 | 已修复 | `jobsStorageUsage` 返回总用量和未归属用量；未归属文件超过 64 MiB 时拒绝新任务，阻止任意 jobs 文件耗尽全局 1 GiB。 |
| P2-6 | 已修复 | `CleanupOrphanSessions` 用 closed tombstone 防止重建，kill 和递归删除均在全局 init 锁外执行；junk 删除也移出锁。 |
| P2-7 | 已修复 | 新增 4 路 `/proc` 扫描信号量和 2 秒结果缓存，缺失/伪造 pid 时不再无限放大扫描。 |
| P2-8 | 已修复 | `CloseSession` 在 kill/remove 失败时移除当前会话条目，id 可重新创建，后续由 orphan 清理回收目录。 |

### P3 处理结果

| 编号 | 状态 | 处理 |
| --- | --- | --- |
| P3-1 | 已修复 | `killJob` 在 pid 不匹配时回退 `killJobProcesses`，确认无进程后标记 killed。 |
| P3-2 | 部分修复 | 后台任务和会话进程增加 `AT_JOB_ID`/`AT_SESSION_ID` 环境标记，kill/存活扫描同时检查 cmdline、fd0 和 environ；未引入持久 cgroup，主动清空环境并逃逸的进程仍可能漏杀。 |
| P3-3 | 已修复 | `openDirFile` 增加 `O_NOFOLLOW`，目录符号链接竞态不再跟随。 |
| P3-4 | 已修复 | `sessionScript` 拒绝 `in`/`out`/pid 文件符号链接，读取 pid 前检查 `-L`。 |
| P3-5 | 已修复 | `readWindowRuntimeRoot` 在输出文件小于当前偏移时重置到 0；常驻 outFile 路径也检测截断并 seek 回 0。 |
| P3-6 | 已修复 | `PATCH /api/users/{id}` 拒绝修改自己的密码，提示使用 `/api/me/password`；新增回归测试。 |
| P3-7 | 已修复 | 删除用户时终止其后台任务和 runtime 会话；重置密码时关闭该用户 runtime 会话；README 明确签名链接无法按用户撤销。 |
| P3-8 | 已修复 | 新增 `MoveFileNoReplace`（`RENAME_NOREPLACE`）；无 `fs_write` 时 MCP move 使用原子不覆盖语义。 |
| P3-9 | 已修复 | 新增 `ListUsersPage`，用户列表支持 `limit`/`before_id`，单页最多 1000。 |
| P3-10 | 已修复 | 设置页提交网络字段时始终调用 `ApplyNetwork`，由 `networkMatches` 修复实际容器不一致。 |
| P3-11 | 已修复 | Docker socket 探测加入 `XDG_RUNTIME_DIR`、`/run/user/<uid>` 的 Docker/Podman 路径。 |
| P3-12 | 已修复 | entrypoint 使用 `AT_PREPARE_TIMEOUT`（默认 300 秒），并校验为正整数。 |
| P3-13 | 已修复 | 归档写完后用实际压缩文件大小校正 `archiveReserved`。 |
| P3-14 | 已修复 | `cleanupOrphanJobFiles` 删除孤儿文件时调用 `releaseJobStorage`。 |
| P3-15 | 已修复 | 前端 `data-id` 使用 `esc`；`loadView` 在 Promise 完成后比较视图，旧请求不再覆盖新页面。 |
| P3-16 | 已修复 | MCP `tools/list` 改用 `keyIsAdminNow` 并移除 30 秒管理员缓存，角色变更即时生效。 |
| P3-17 | 已修复 | Manager 维护后台 WaitGroup；main 在关闭数据库前等待 reaper/reconciler/cleaner/cleanupSessions。 |
| P3-18 | 已修复 | 会话 pid 读取改为 64 字节限制；symlink/FIFO/超大/malformed pid 触发进程表扫描，不再永久跳过 kill。 |
| P3-19 | 已修复 | pid 文件缺失时 `sessionProcessAlive` 回退到 cmdline/fd0/环境标记扫描，避免删除仍存活的会话。 |
| P3-20 | 已修复 | `jobsStorageUsage` 不再静默删除未知条目，改为计入未归属配额并拒绝超额新任务。 |
| P3-21 | 未处理 | 固定 apk/apt 包版本会与安全更新和仓库保留策略冲突；当前保留固定基础镜像、CI 漏洞扫描，作为已接受风险。 |
| P3-22 | 已修复 | `govulncheck` 允许列表移到 `.github/govulncheck-allow.json`，包含原因和复查日期。 |

### 新增回归测试

- `TestCloseSessionKillsLegacyPIDFile`
- `TestCleanupOrphanSessionsScansAfterPIDFilesDeleted`
- `TestJobsStorageUsageReportsUnattributedFiles`
- `TestMoveFileNoReplaceKeepsExistingTarget`
- `TestAdminCannotResetOwnPasswordViaUsers`

### 验证

- `gofmt -l .`：无输出
- `git diff --check`：通过
- `go vet ./...`：通过
- `go build ./...`：通过
- `go test -count=1 -p 1 ./...`：通过
- `node --check web/app.js`、`sh -n deploy/entrypoint.sh`、`bash -n deploy/install.sh`：通过
- `go test -race -count=1 -p 1 ./...`：通过
