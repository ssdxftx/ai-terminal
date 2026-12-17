# AI Terminal 代码审查报告（Round 17）

- 审查日期：2026-12-13
- 审查基线：`a30254c` + 当前工作区未提交的 Round 15/16 变更
- 本轮是否修改代码：审查阶段未修改；后续已按本报告完成修复（见文末处理记录）
- 审查范围：`cmd/server`、`internal/auth`、`internal/config`、`internal/db`、`internal/iputil`、`internal/perm`、`internal/sandbox`、`internal/mcp`、`internal/httpapi`、`web`、`deploy`、镜像 Dockerfile、GitHub Actions、README 与全部测试文件。

## 验证结果

- `gofmt -l .`：无输出
- `git diff --check`：通过
- `go vet ./...`：通过
- `go build ./...`：通过
- `go test -race -count=1 -p 1 ./...`：通过
- `node --check web/app.js`、`sh -n deploy/entrypoint.sh`、`bash -n deploy/install.sh`：通过

## 结论

本轮未发现 P0/P1 级问题。认证、SQLite 事务、密码并发控制、CSRF、MCP 工具权限过滤、工作区 `openat2` 路径约束、Docker capability 白名单和预览附件策略的主干设计仍然成立。

本轮发现 8 个 P2 和 19 个 P3 问题。重点集中在：

- 共享 runtime 目录的进程归属标记仍可误杀同前缀会话，且 pid generation 不匹配时会跳过扫描。
- `closeOrphanSession` 仍可能在全局会话初始化锁内做递归删除。
- jobs 目录的非法/未归属文件可以永久阻塞所有后台任务。
- 预览 HTML 的 CSP 只设置了 `sandbox`，没有限制外联、表单和子资源。
- 账户删除/密码重置的 runtime 清理错误被忽略，可能留下运行中的任务和 shell。
- 前端视图切换、用户分页和后台轮询仍有竞态与截断问题。

## P2 问题

### P2-1 进程归属环境变量使用前缀匹配，关闭会话会误杀同前缀会话

位置：

- `internal/sandbox/session.go:994` `sessionProcessAlive` 的 `AT_SESSION_ID`
- `internal/sandbox/session.go:1045` `sessionProcessScan` 的 `AT_SESSION_ID`
- `internal/sandbox/session.go:1090` `killSessionProcesses` 的 `AT_SESSION_ID`
- `internal/sandbox/jobs.go:430` `jobPIDMatches` 的 `AT_JOB_ID`
- `internal/sandbox/jobs.go:604` `jobProcessAliveUncached` 的 `AT_JOB_ID`
- `internal/sandbox/jobs.go:874` `killJobProcesses` 的 `AT_JOB_ID`
- `internal/sandbox/local.go:664` `killLocalPID` 的 `strings.Contains` marker 匹配

这些脚本使用：

```sh
case "$envs" in
  *"AT_SESSION_ID=$sid"*) ...
esac
```

`case` 模式末尾没有分隔符。会话 ID 由用户选择，`a` 会匹配 `AT_SESSION_ID=ab`，`ab` 会匹配 `AT_SESSION_ID=abc`。`killSessionProcesses` 会遍历 `/proc` 并杀死所有匹配进程组。

影响：

- 关闭会话 `a` 时可能杀死同前缀会话 `ab` 的 shell/keep 进程。
- `sessionProcessAlive` 对 `a` 会因为 `ab` 存活而误判为存活，导致孤儿清理永远跳过 `a`。
- 不同用户的会话 ID 如果存在前缀关系，会破坏 API 层的会话所有权语义。
- job ID 是随机长十六进制，正常碰撞概率低，但同一模式仍可被手工设置环境变量的进程触发。

建议：

- 将 `/proc/<pid>/environ` 按 NUL 拆分后逐行精确比较，或使用 `grep -Fqx "AT_SESSION_ID=$sid"`。
- `killLocalPID` 的 cmdline marker 也应按路径边界匹配，避免 `sessions/a` 命中 `sessions/ab`。
- 增加 `a`/`ab` 两个会话的关闭、扫描和清理测试，以及 job ID 前缀测试。

### P2-2 会话 pid generation 不匹配或无法归属时会跳过进程扫描

位置：

- `internal/sandbox/session.go:1487` `killSession` 的 generation 不匹配分支
- `internal/sandbox/session.go:1558` `killSession` 对脚本返回码 2 的处理
- `internal/sandbox/session.go:980` `sessionProcessAlive` 的 generation 不匹配分支

`killSession` 在 pid 文件存在但 generation 与当前会话不同时直接 `continue`，不会设置 `scanNeeded`。随后删除会话目录，旧 generation 的 shell/keep 进程可能继续运行。

脚本返回码 2 表示 pid 已不再能通过 cmdline/fd0 归属到该会话；当前代码仍然删除 pid 文件并继续，没有回退到 `killSessionProcesses`。`sessionProcessAlive` 在所有 pid 文件 generation 都不匹配时返回 1（无进程），孤儿清理会删除目录。

影响：

- 控制进程重启后旧 generation 的 shell 可能被遗留。
- pid 被复用或 pid 文件被替换时，关闭会话可能只删除目录，不杀实际进程。
- 本地模式下没有容器重建兜底，泄漏会持续到 UID 清理或进程退出。

建议：

- generation 不匹配时设置 `scanNeeded = true`，继续走 `killSessionProcesses` 的 cmdline/fd0/环境校验。
- 脚本返回 2 时也设置扫描，不要直接删除 pid 文件。
- `sessionProcessAlive` 遇到 generation 不匹配时回退到进程表扫描，而不是直接返回 false。
- 增加“旧 generation pid 文件 + 存活 shell”和“pid 文件被替换为其他进程”的回归测试。

### P2-3 `closeOrphanSession` 在全局 `sessInitMu` 内执行 kill 和递归删除

位置：

- `internal/sandbox/session.go:1372` `closeOrphanSession`
- `internal/sandbox/session.go:1381` `m.sessInitMu.Lock()`
- `internal/sandbox/session.go:1420` `killSession`
- `internal/sandbox/session.go:1427` `removeRuntimeAll`

Round 16 已将 `CleanupOrphanSessions` 的探测和删除移出全局锁，但 `closeOrphanSession` 仍然在 `sessInitMu` 内执行：

- 读取 owner
- 创建 tombstone
- `killSession`
- `removeRuntimeAll` 递归删除

影响：

- 任意用户可以对一个不存在于内存中的会话 id 调用 `session_close`。
- 如果该 id 对应的 runtime 目录包含大量文件或深层目录，递归删除会在全局 init 锁内执行。
- 删除期间所有 `sessionState`/新会话创建都会被阻塞，形成用户可触发的管理面 DoS。

建议：

- 在 `sessMu` 下发布 closed tombstone 后释放 `sessInitMu`，再执行 kill 和删除。
- 使用 per-session 锁或 tombstone 状态阻止同一 id 重建，而不是持有全局锁。
- 对递归删除设置上下文、批次上限和单次探测上限。
- 增加“大孤儿目录关闭时新会话仍可创建”的测试。

### P2-4 jobs 目录中的非法/未归属文件可以永久阻塞所有后台任务

位置：

- `internal/sandbox/jobs.go:183` `jobsStorageUsage`
- `internal/sandbox/jobs.go:243` `reserveJobStorage`
- `internal/sandbox/jobs.go:996` `cleanupOrphanJobFiles`
- `internal/sandbox/jobs.go:1043` `cleanupJobs`

`jobsStorageUsage` 统计 `jobs/` 下所有文件，无法归属到数据库任务的文件计入 `unattributed`。`reserveJobStorage` 在 `unattributed+size > 64 MiB` 时拒绝新任务；扫描超过 `maxRuntimeScanEntries`（100000）时返回 `ErrUsageScanTruncated`，同样拒绝新任务。

`cleanupOrphanJobFiles` 只处理文件名符合 `jobIDPattern + .sh/.log/.exit/.pid` 的文件。非法文件名（例如 `x`、`.at-runtime-*`）会被跳过，不会自动删除。

影响：

- 拥有 `exec` 权限的用户可以在 `jobs/` 下创建 100000 个空文件，或写入超过 64 MiB 的非法文件。
- 此后所有用户的 `exec_background` 都会被拒绝，直到管理员 reset 或手工清理。
- `jobsStorageUsage` 没有 context，扫描期间也会阻塞任务启动。
- 这是共享 runtime 目录的资源型 DoS。

建议：

- 对非法条目做有界 quarantine/删除，或按用户拆分 jobs 目录并限制每用户条目数。
- 将未归属配额和条目数上限分开，并允许管理员清理未归属桶。
- 给扫描传入 context 和超时。
- 增加“100000 个非法文件后新任务仍可启动或可自动恢复”的测试。

### P2-5 预览 HTML 的 CSP 只设置 `sandbox`，未限制外联、表单和子资源

位置：

- `internal/httpapi/handlers_transfer.go:276` `setPreviewHeaders`
- `internal/httpapi/handlers_transfer.go:281` HTML CSP

当前 HTML 响应头是：

```text
Content-Security-Policy: sandbox allow-scripts allow-forms allow-modals allow-popups
```

它没有 `default-src`、`connect-src`、`form-action`、`frame-src` 等限制。虽然没有 `allow-same-origin`，面板 Cookie 和同源存储不会被访问，但预览页面仍然可以：

- 加载任意外部脚本、图片、样式。
- 通过 `fetch`/`XMLHttpRequest` 向外部域名发送请求。
- 通过表单向任意地址提交请求。
- 在受害者浏览器中探测 localhost 或内网服务，并产生副作用请求。

影响：

- 拥有上传/预览权限的用户可以制作恶意 HTML，并通过签名链接诱导管理员或其他用户打开。
- 虽然不能读取面板会话，但可以利用受害者浏览器发起网络请求、表单提交和内容外泄。
- `preview_site` 支持相对 CSS/JS，收紧 CSP 需要同时考虑静态站点资源加载。

建议：

- 对单文件 `preview_url` 使用更严格的 CSP，例如限制 `default-src 'none'`、`connect-src 'none'`、`form-action 'none'`、`frame-src 'none'`，只允许必要的内联样式/脚本或 data 图片。
- 对 `preview_site` 使用独立预览源或按站点生成严格策略，避免任意外联。
- 如果必须允许外部资源，至少在 README 中明确风险，并限制预览链接的受众和有效期。
- 增加测试：预览 HTML 对外部 URL 的 fetch/form 被 CSP 阻止。

### P2-6 `writeRuntime` 的父目录检查与打开之间存在符号链接竞态

位置：

- `internal/sandbox/secure.go:558` `writeRuntime`
- `internal/sandbox/secure.go:564` `mkdirAllSafe`
- `internal/sandbox/secure.go:572` `root.OpenFile(tmpName, ...)`
- `internal/sandbox/secure.go:584` `root.Rename(tmpName, name)`

`writeRuntime` 先用 `mkdirAllSafe` 检查父目录不是符号链接，然后使用 `os.Root.OpenFile` 打开临时文件。`sessions/` 和 `jobs/` 在 local/Docker 中都对 sandbox 用户可写，因此 sandbox 用户可以在检查与打开之间把 `sessions/<id>` 替换为指向另一个 runtime 子目录的符号链接。

影响：

- 控制进程以 root 身份把 `owner`、`start.sh` 或 job 脚本写入另一个会话目录。
- 可篡改其他用户的会话脚本，破坏 API 层的会话所有权。
- 也可把控制文件写入 `transfers` 等控制进程私有目录（如果符号链接目标在 runtime root 内）。
- 在 local 模式所有命令共享 sandbox UID，危害主要是跨会话完整性和控制流劫持；在 Docker 模式 sandbox 内为 root，影响更直接。

建议：

- 使用 `openat2` + `RESOLVE_BENEATH|RESOLVE_NO_SYMLINKS` 打开父目录，或逐级 `O_NOFOLLOW` 打开目录 fd，再通过 `openat`/`renameat` 操作。
- 为每个会话使用独立目录权限域，减少共享 `sessions/` 的可写范围。
- 增加“检查后替换父目录为符号链接”的竞态测试。

### P2-7 账户删除/密码重置的 runtime 清理失败被静默忽略

位置：

- `internal/httpapi/handlers_admin.go:179` 密码重置后的 `CloseUserSessions`
- `internal/httpapi/handlers_admin.go:223` 删除用户后的 `KillUserJobs`/`CloseUserSessions`
- `internal/sandbox/session.go:1324` `CloseUserSessions`
- `internal/sandbox/session.go:1350` `KillUserJobs`

两个管理接口都使用 `_ =` 忽略清理错误，并继续返回 200。

影响：

- 删除用户后，如果 job 终止失败，数据库中的 running job 行会保留。
- `CountRunningJobs` 大于 0 会阻止空闲回收器停止沙箱，也会占用全局 `maxJobsTotal`。
- 密码重置后，运行中的后台任务不会被终止；被删除用户的 shell 也可能残留。
- `CloseUserSessions` 在 `ListSessionOwnersForUser` 失败时直接返回，连内存中已找到的会话也不会关闭。

建议：

- 收集并记录清理错误，至少写审计日志；对失败项标记为待重试。
- 删除用户时将无法终止的 running job 标记为 failed，并释放存储预留。
- `CloseUserSessions` 先关闭内存中已找到的会话，再合并数据库 owner 查询错误。
- 增加“kill job 失败后账户删除仍能收敛”的测试。

### P2-8 `exec_background` 的 wrapper 退出后，后台子进程可以脱离任务管理

位置：

- `internal/sandbox/jobs.go:113` job 脚本
- `internal/sandbox/jobs.go:128` wrapper
- `internal/sandbox/jobs.go:515` `jobExitStillRunning`
- `internal/sandbox/jobs.go:679` `killJob`

job 脚本在子 shell 中执行用户命令，然后写 `.exit`。如果用户命令自行把子进程放到后台并重定向标准输出/错误，例如：

```sh
sleep 1000 >/dev/null 2>&1 &
```

wrapper 可能在 `.exit` 写入后很快退出。`job_status` 看到 `.exit` 且 wrapper pid 不再匹配，就会把任务标记为 finished 并释放存储预留。之后：

- `job_kill` 因为 `job.Status != "running"` 直接返回成功，不会杀后台子进程。
- 后台子进程继续运行，不再受 job 生命周期管理。
- 用户可以反复启动这类“立即完成但留下子进程”的任务，绕过 running job 配额并逐步耗尽 PID 上限。

建议：

- 为每个后台任务建立持久 cgroup，任务结束时使用 `cgroup.kill`，不要只依赖 wrapper pid。
- 或在 wrapper 退出前等待进程组内所有子进程退出；无法等待时将任务标记为“可能仍有子进程”，禁止释放配额。
- 增加 `sleep 1000 &` 后 wrapper 退出、`job_kill` 仍能清理子进程的测试。

## P3 问题

### P3-1 前端视图切换仍存在旧渲染覆盖新视图的竞态

位置：

- `web/app.js:259` `loadView`
- `web/app.js:412` `renderDashboard`
- `web/app.js:600` `renderKeys`
- `web/app.js:829` `renderJobs`
- `web/app.js:961` `renderUsers`
- `web/app.js:1066` `renderAudit`
- `web/app.js:1122` `renderSettings`
- `web/app.js:893` `renderJobs` 的 6 秒轮询

`loadView` 只在 Promise 完成后检查 `state.view`，但各个 `render*` 函数在 `await api(...)` 返回后立即写 `#content.innerHTML`。如果用户在请求返回前切换视图，旧视图的渲染仍会覆盖新视图；随后 `loadView` 的 `.then` 发现视图不匹配而直接返回，页面会停留在错误内容。

`renderJobs` 的 `setInterval` 还会在请求未完成时继续发起下一次渲染，慢网络下会叠加多个请求并互相覆盖。

建议：

- 在每次 `await` 之后、写 DOM 之前检查 `state.view === view`。
- 或将渲染函数改成接收 view token，由统一的 `commitView(view, html)` 决定是否写入。
- 任务轮询使用 single-flight 标志或 AbortController，避免重叠请求。

### P3-2 用户管理前端未使用后端分页，超过 1000 个用户会静默截断

位置：

- `internal/httpapi/handlers_admin.go:17` `handleListUsers`
- `internal/db/users.go:133` `ListUsersPage`
- `web/app.js:961` `renderUsers`

后端已支持 `limit`/`before_id`，单页最多 1000；但前端固定请求 `/api/users`，没有“加载更多”或游标。用户数超过 1000 时，管理员只能看到第一页，无法管理更早的账号。

建议：

- 后端返回 `has_more` 或 `next_before_id`。
- 前端增加“加载更多”，复用审计日志的分页模式。
- 增加 1001 个用户的接口/前端测试。

### P3-3 `ApplyNetwork` 在 Reset 部分失败后可能留下实际网络与内存/数据库不一致

位置：

- `internal/sandbox/manager.go:1067` `ApplyNetwork`
- `internal/sandbox/manager.go:1090` `m.Reset(ctx, false)`
- `internal/sandbox/manager.go:1094` 失败后恢复 `m.networkMode = previous`

`ApplyNetwork` 先设置新的 `m.networkMode`，再调用 `Reset`。`Reset` 可能已经创建并启动了新网络模式的容器，然后在后续步骤（`UpsertSandbox`、`resetRuntimeState`、`resetTransfers`、`wipeWorkspace`）失败。此时 `ApplyNetwork` 把内存恢复为 `previous`，但实际容器已经是新网络；数据库也可能仍是旧值。

影响：

- `Network()`/设置页显示与实际容器不一致。
- 后续 `Ensure` 只检查挂载和运行状态，不会自动修复网络。
- 管理员再次保存相同网络时才会通过 `networkMatches` 修复。

建议：

- 只有在确认新容器未替换旧容器时才恢复内存值。
- 或在失败路径调用 `networkMatches`/实际 Inspect，根据实际状态回滚或保留。
- 增加“Reset 后置步骤失败”的故障注入测试。

### P3-4 `.exit` 标记会让 job 状态查询每次执行一次 `exec`

位置：

- `internal/sandbox/jobs.go:515` `jobExitStillRunning`
- `internal/sandbox/jobs.go:418` `jobPIDMatches`
- `internal/sandbox/jobs.go:468` `refreshJobState`

用户命令可以在 runtime `jobs/` 下创建 `.exit` 文件（脚本本身也会写）。当 `.exit` 存在但 wrapper 仍存活时，`refreshJobState` 会调用 `jobExitStillRunning`；如果 `.pid` 存在，则每次调用 `jobPIDMatches`，后者通过 `execRaw` 启动一个 shell 检查 `/proc`。

影响：

- 用户可以用 `exec` 写入 `.exit`，然后反复调用 `job_status` 或面板任务列表触发 `exec`。
- 每个 key 240 次/分钟的工具限流仍可放大到大量 shell 进程。
- 后台 reconciler 每分钟也会对每个 running job 执行同样探测。

建议：

- 对 `jobPIDMatches` 增加短 TTL 缓存，和 `jobProcessAlive` 一样。
- 只有在 pid 文件缺失/不可解析时才做完整扫描；pid 存在时先检查 `/proc` 的轻量结果。
- 增加“伪造 `.exit` 后轮询不产生额外 exec”的测试。

### P3-5 崩溃遗留的 `.at-write-*` 和 `.at-runtime-*` 临时文件不会被清理

位置：

- `internal/sandbox/secure.go:459` `.at-write-*`
- `internal/sandbox/secure.go:572` `.at-runtime-*`
- `internal/sandbox/archive.go:338` 只清理 `.at-archive-*.tmp`

`writeFileAtomic` 和 `writeRuntime` 使用随机临时文件后 rename。进程崩溃、OOM 或 rename 失败时可能留下临时文件。`cleanupArchives` 只清理 transfers 下的 archive 临时文件；workspace 和 jobs/sessions 下的 `.at-write-*`/`.at-runtime-*` 没有清理路径。

影响：

- workspace 配额扫描会计入这些文件。
- jobs 未归属配额可能被这些文件占用，导致新后台任务被拒绝。
- 用户可以主动创建同名模式文件消耗配额。

建议：

- 在 `ensureRuntimeDirs`、`WorkspaceUsage` 或定期 cleaner 中清理超过一定时间的 `.at-write-*`/`.at-runtime-*`。
- 对用户可创建的同名文件使用更明确的隔离目录或随机前缀并记录。
- 增加崩溃遗留临时文件后的恢复测试。

### P3-6 `CloseUserSessions` 在数据库 owner 查询失败时提前返回

位置：

- `internal/sandbox/session.go:1335`

函数先从内存 `m.sessions` 收集用户会话，然后查询 `session_owners`；如果查询失败，直接 `return err`，没有关闭已经收集到的内存会话。

影响：

- 数据库暂时错误时，密码重置/删除用户不会关闭仍然注册在内存中的 shell。
- 调用方通常忽略错误，用户会认为清理已完成。

建议：

- 先关闭内存中找到的会话，再合并数据库查询错误。
- 对数据库 owner 查询失败记录日志并继续尽力清理。
- 增加“owner 查询失败但内存会话仍被关闭”的测试。

### P3-7 用户清理串行执行且忽略请求上下文，可能超过管理接口超时

位置：

- `internal/sandbox/session.go:1324` `CloseUserSessions`
- `internal/sandbox/session.go:1350` `KillUserJobs`
- `internal/httpapi/handlers_admin.go:181` 20 秒 cleanup context

`CloseUserSessions` 逐个调用 `CloseSession`，每个 close 内部使用独立的 15 秒后台 context；`KillUserJobs` 逐个调用 `killJob`，每个 kill 内部可能使用 10 秒后台 context。管理接口只等待 20 秒，但没有真正把 ctx 传入这些内部清理。

影响：

- 用户有多个会话/任务时，清理可能远超 20 秒。
- 调用方可能在清理未完成时返回 200，留下部分状态。
- 串行清理会阻塞其他管理操作。

建议：

- 将 ctx 传入 close/kill，并在每次操作前检查取消。
- 使用有界并发（例如 4 路）清理。
- 返回未完成项并记录审计/重试队列。

### P3-8 修改密码和“登出所有设备”不会关闭 runtime 会话/后台任务

位置：

- `internal/httpapi/handlers_account.go:14` `handleChangePassword`
- `internal/httpapi/handlers_account.go:95` `handleLogoutAll`
- `internal/db/sessions.go:115` `ChangePasswordAtomic`

密码修改会删除数据库 sessions 和 MCP keys，但不会调用 `CloseUserSessions`/`KillUserJobs`。`logout-all` 也只删除数据库 sessions。

影响：

- 凭据轮换后，旧的持久 shell 和后台任务继续运行。
- 用户可能认为“所有设备已下线”，但沙箱内仍有可交互 shell 或长任务。
- 与删除用户时的清理语义不一致。

建议：

- 在密码修改和 logout-all 中调用 `CloseUserSessions`（是否终止 jobs 由产品决定）。
- 如果保留 jobs，至少在 README 中说明。
- 增加密码修改后 runtime session 状态测试。

### P3-9 删除用户后保留 jobs 行和日志

位置：

- `internal/db/users.go:245` `DeleteUserAtomic`
- `internal/sandbox/session.go:1350` `KillUserJobs`

`DeleteUserAtomic` 删除 sessions、keys、session_owners 和 user，但不删除 `jobs`。`KillUserJobs` 只终止进程，不删除 job 行/文件。`jobs` 表也没有外键。

影响：

- 被删除用户的命令、输出和任务记录继续保留，管理员仍能看到。
- 如果 kill 失败，running job 行会永久占用全局运行配额。
- 数据保留策略与“删除用户”语义不一致。

建议：

- 删除用户时删除或匿名化该用户的 job 行和 runtime 文件。
- 如果保留审计需要，明确保留期限并在 UI 中标注已删除用户。
- 增加删除用户后 jobs 表/runtime 目录的测试。

### P3-10 `reserveJobStorage` 同时计算实际磁盘和预留，可能重复计费

位置：

- `internal/sandbox/jobs.go:239` `reserveJobStorage`
- `internal/sandbox/jobs.go:260` `usage + m.jobStorageReserved - old + size`

`usage` 来自 `jobsStorageUsage`，已经包含磁盘上已存在的任务文件；`m.jobStorageReserved` 又包含运行中任务的预留（按 `len(script)+8 MiB` 计算）。两者相加会重复计算同一批文件。

影响：

- 用户可能在远低于配置上限时被拒绝启动新任务。
- 预留与实际大小差异越大，误拒绝越明显。
- 全局 1 GiB 预算的有效可用量低于预期。

建议：

- 将“实际已占用”和“未落盘预留”分开维护，只对尚未落盘的部分加预留。
- 或者在预留时排除当前 id 的实际文件，再统一计算。
- 增加多任务启动/完成的配额回归测试。

### P3-11 MCP 密钥轮换/删除不会关闭已经建立的流

位置：

- `internal/httpapi/handlers_keys.go:181` `handleRotateKey`
- `internal/httpapi/handlers_keys.go:216` `handleDeleteKey`
- `internal/httpapi/server.go:760` `mcpSessionOwner`

轮换只替换 `key_hash`，删除只删除 key 行；`sessionOwner` 中没有按 key 关闭流的机制。已有的 SSE 流或正在执行的长时间工具调用会继续。

影响：

- 轮换/删除后，旧 SSE 连接仍然保持打开并接收事件。
- 已经开始的长时间工具调用不会中断。
- 新请求会因为旧 token 失效而被拒绝，但“立即断开”的预期没有完全实现。

建议：

- 记录每个 key 的活动流/工具调用，在轮换/删除时取消。
- 至少关闭对应 key 的 SSE 流并记录审计。
- 增加轮换后旧流被关闭的测试。

### P3-12 认证后的面板 API 没有通用限流/并发限制

位置：

- `internal/httpapi/server.go:389` 路由
- `internal/httpapi/handlers_dashboard.go:14` `handleDashboard`
- `internal/httpapi/handlers_admin.go:17` `handleListUsers`
- `internal/httpapi/handlers_admin.go:236` `handleAudit`

登录、传输、预览和 MCP 有限流，但认证后的 `/api/dashboard`、`/api/jobs`、`/api/users`、`/api/audit` 等没有通用速率限制。SQLite 只有单连接，Docker stats 也会产生 daemon 调用。

影响：

- 任意登录用户可以高频轮询 dashboard/jobs，放大数据库和 Docker 调用。
- 多个用户可共同拖慢管理接口。
- 现有 MCP 工具限流不覆盖面板 API。

建议：

- 增加按用户/IP 的面板 API 令牌桶或并发上限。
- 对 dashboard 的 Docker stats 调用做短缓存。
- 增加限流回归测试。

### P3-13 `previewPerIP` 在超过 10000 项时整体重置，丢失活跃计数

位置：

- `internal/httpapi/server.go:317` `acquirePreview`

当 `previewPerIP` 超过 10000 项时，代码直接 `make(map[string]int)` 重建映射，正在进行的预览请求计数会丢失。

影响：

- 大量不同 IP 的请求可以触发重置，使单个 IP 绕过 `maxPreviewPerIP` 并发限制。
- 全局 `previewSem` 仍限制 64，但 per-IP 语义被破坏。

建议：

- 只删除计数为 0 的条目，或使用带 TTL 的活跃计数。
- 在重置前保留活跃请求的计数。
- 增加高基数 IP 下的并发限制测试。

### P3-14 `mcpSessionWriter` 扫描整个响应体，而不只扫描首个 endpoint 事件

位置：

- `internal/httpapi/server.go:866` `mcpSessionWriter.Write`
- `internal/httpapi/server.go:893` `captureSessionFromBytes`
- `internal/httpapi/server.go:913` `sseEndpointSessionID`

当前 writer 会在 `bound == false` 时扫描所有写入的 SSE 行。正常 legacy SSE 首个事件是 endpoint，绑定后停止扫描；但该设计依赖传输顺序。如果未来某个传输在 endpoint 前写入工具输出，输出中形如 `data: /message?sessionId=...` 的行会被当作 endpoint 绑定。

影响：

- 可能提前绑定非服务端生成的 session id。
- 结合 `maxMCPBoundSessions` 可造成会话表填充。
- 当前主要传输下风险较低，但属于不必要的攻击面。

建议：

- 只解析第一个 SSE `endpoint` 事件，或只信任响应头 `Mcp-Session-Id`。
- 绑定成功后立即停止扫描；未绑定时限制可扫描行数。
- 增加“工具输出中的伪 endpoint 不绑定”的测试。

### P3-15 CI 的 govulncheck allowlist 没有检查 `review_by` 过期

位置：

- `.github/workflows/ci.yml:27`
- `.github/govulncheck-allow.json`

allowlist 包含 `review_by`，但 CI 只读取 `id` 并豁免，不会检查日期是否过期。

影响：

- 已过期的风险接受项会继续静默豁免。
- 维护者可能忘记复查。

建议：

- 在 CI Python 脚本中解析 `review_by`，过期则失败。
- 或在 allowlist 中增加 owner/issue 链接。
- 增加过期 allowlist 的测试。

### P3-16 `deploy/install.sh` 构建镜像时没有 `--pull`

位置：

- `deploy/install.sh:50` 两个 `docker build`

构建使用本地基础镜像缓存，不会主动拉取更新的 `alpine:3.20.3`/`debian:bookworm-slim`。

影响：

- 长期运行的部署可能使用过期基础镜像。
- 安全修复不会自动进入新构建。

建议：

- 增加 `--pull`，或在文档中说明需要手动 `docker pull`。
- 在 CI 中保留镜像扫描/SBOM。

### P3-17 `handleUpdateUser` 中自改密码分支是死代码

位置：

- `internal/httpapi/handlers_admin.go:66` 自改密码拒绝
- `internal/httpapi/handlers_admin.go:76` `if target.ID == actor.ID`
- `internal/httpapi/handlers_admin.go:118` `finishPassword`

自改密码在函数前部已经返回 400，后面的 `if target.ID == actor.ID` 分支永远不会执行。`finishPassword` 因此始终为 nil。

影响：

- 代码可读性差，容易让后续维护者误以为该路径仍支持自改密码。
- 额外的 bcrypt/限流逻辑无法被测试覆盖。

建议：

- 删除死分支和 `CurrentPassword` 字段（如果接口不再需要）。
- 或改为真正支持自改密码并轮换 cookie，二选一。

### P3-18 `config.validateHostDir` 允许 `/root/...`，但 local 模式的 sandbox 用户无法穿越 `/root`

位置：

- `internal/config/config.go:484` `validateHostDir`
- `internal/config/config_test.go:20` 测试允许 `/root/ai-terminal/data`
- `deploy/entrypoint.sh:104` local 模式 chown workspace

Docker 模式下 `/root/...` 可以作为宿主机 bind 源；local 模式下命令以 `sandbox` 用户运行，`/root` 通常是 `0700 root:root`，sandbox 用户无法通过绝对路径访问 `/root/.../workspace` 和 runtime 目录。

影响：

- 配置校验通过，但 local 模式首次执行可能失败。
- 错误信息可能表现为命令找不到工作区，而不是配置错误。

建议：

- 在 local 模式下拒绝 `/root` 及其子目录作为 workspace/runtime/data，或要求父目录可被 sandbox 组穿越。
- 增加 local 模式 `/root/...` 的配置测试。

### P3-19 归档预算按未压缩大小预留，校正后没有再次检查硬上限

位置：

- `internal/sandbox/archive.go:248` 预留未压缩 `total`
- `internal/sandbox/archive.go:338` 用实际压缩大小校正
- `internal/sandbox/archive.go:342` `m.archiveReserved += actual - reserved`

写入完成后用实际 `.tar.gz` 大小校正 `archiveReserved`，但没有再次检查 `disk + archiveReserved > maxArchiveTotalBytes`。

影响：

- 如果实际压缩文件大于未压缩估算（例如 tar 头/压缩开销），全局归档预算可能被突破。
- 校正后 `archiveReserved` 可能暂时超过上限，后续清理才收敛。

建议：

- 校正后再次检查全局上限；超限则删除新归档并返回错误。
- 或将 header 估算改为保守上限，确保 actual 不会超过预留。
- 增加不可压缩文件的归档预算测试。

## 已核对且未发现新问题的部分

以下路径本轮重点核对，未发现需要单列的新问题：

- 密码校验、bcrypt 并发信号量、登录/注册限流（Round 16 的 `finishCounted` 仍正确）
- SQLite 迁移、事务、唯一约束、last-admin 保护、密码/角色乐观并发
- CSRF 双重提交、Origin 校验、Cookie 属性、会话 token 哈希
- MCP Bearer 鉴权、mcp-go `passesToolFilters` 在 `tools/call` 时生效、能力位映射
- HMAC 签名、过期检查、临时访问开关、站点 token
- `openat2(RESOLVE_BENEATH|RESOLVE_NO_XDEV)` 路径约束、最终组件 `O_NOFOLLOW`、跨挂载拒绝
- 工作区读写配额预留、编辑放大预测、上传流式限制
- Docker capability 白名单、`no-new-privileges`、内存/CPU/PID/nofile 限制、runtime bind 挂载、`Init=true`
- 预览 HTML/SVG 的 `Content-Disposition`、SVG 强制附件、下载 `Content-Disposition`、签名 URL 不信任 Host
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
7. **后台任务 cgroup 缺失**：`exec_background` 和持久会话仍依赖进程组/环境标记，主动清空环境并脱离进程组的进程可能漏杀。

## 测试缺口

建议优先补充以下回归测试：

- 会话 `a`/`ab` 前缀环境标记不互相误杀。
- 旧 generation pid 文件关闭会话必须扫描并杀进程。
- `closeOrphanSession` 大目录清理时新会话仍可创建。
- jobs 目录 100000 个非法文件/未归属文件后的恢复行为。
- 预览 HTML 对外部 fetch/form 的 CSP 阻止。
- `writeRuntime` 父目录符号链接竞态。
- 账户删除/密码重置在 kill 失败、owner 查询失败时的收敛。
- `exec_background` 后台子进程在 wrapper 退出后的清理。
- 前端视图切换时旧请求不覆盖新页面。
- 1001 个用户时分页加载。
- `ApplyNetwork` 后置步骤失败时的网络状态一致性。
- 伪造 `.exit` 后 job 状态查询不产生额外 exec。
- 密钥轮换/删除后已有 MCP 流被关闭。

## 建议处理顺序

1. 修复 P2-1、P2-2、P2-3，处理会话误杀、旧 generation 泄漏和全局锁 DoS。
2. 修复 P2-4、P2-6、P2-7，处理 jobs 目录 DoS、runtime 符号链接竞态和账户清理失败。
3. 处理 P2-5、P2-8，收紧预览 CSP，并为后台任务建立可靠的生命周期回收。
4. 处理 P3-1 至 P3-8，修复前端竞态、分页、网络状态、job 探测放大和临时文件清理。
5. 处理 P3-9 至 P3-19，统一用户删除/密码轮换语义、密钥流关闭、API 限流和 CI/部署可维护性。


## Round 17 问题处理记录（2026-12-13）

### 验证结果

- `gofmt -l .`：无输出
- `git diff --check`：通过
- `go vet ./...`：通过
- `go build ./...`：通过
- `go test -race -count=1 -p 1 ./...`：通过
- `node --check web/app.js`、`sh -n deploy/entrypoint.sh`、`bash -n deploy/install.sh`：通过
- 新增回归测试：`TestSessionProcessScanUsesExactID`、`TestCleanupJobDirRemovesInvalidEntries`、`TestWriteRuntimeRejectsSymlinkedParent`、`TestLocalBackgroundJobCleansBackgroundChildren`、`TestPreviewCSPBlocksExternalRequests`、`TestLoadRejectsLocalRuntimeUnderRoot`。

### 处理状态

| 编号 | 状态 | 处理内容 |
| --- | --- | --- |
| P2-1 | 已修复 | 会话/任务环境标记改为 `grep -Fqx` 精确匹配；本地 cmdline 标记增加路径边界判断；新增前缀会话测试。 |
| P2-2 | 已修复 | pid generation 不匹配和 kill 脚本返回 2 时设置 `scanNeeded`，回退到进程表扫描；`sessionProcessAlive` 在 generation 不匹配时返回扫描信号。 |
| P2-3 | 已修复 | `closeOrphanSession` 仅在 `sessInitMu` 内完成 owner 检查和 tombstone 发布，kill 与递归删除移到锁外。 |
| P2-4 | 已修复 | `jobsStorageUsage` 支持 context；配额超限/扫描截断时强制清理非法条目并重试；非法文件和目录在宽限期后自动删除。 |
| P2-5 | 已修复 | 单文件预览使用 `default-src 'none'`、`connect-src 'none'`、`form-action 'none'`、`frame-src 'none'`；站点预览限制为 `'self'` 并禁止任意外联。 |
| P2-6 | 已修复 | `writeRuntime` 改用 `openat2` + `RESOLVE_NO_SYMLINKS` 逐级打开父目录，再通过 `openat`/`renameat` 写入，消除检查与打开之间的符号链接竞态。 |
| P2-7 | 已修复 | 管理接口记录清理错误；kill 失败的 running job 标记为 failed 并释放预留；删除用户时同时删除 job 行和 runtime 文件。 |
| P2-8 | 已修复 | 后台命令在独立 session 中运行，前台命令返回后按进程组清理残留子进程，再写 `.exit`；新增后台子进程清理测试。 |
| P3-1 | 已修复 | 前端引入 view token，所有渲染写 DOM 前校验；任务轮询增加 single-flight 防重叠。 |
| P3-2 | 已修复 | 后端返回 `has_more`/`next_before_id`；用户列表改为每页 100 并支持“加载更多”。 |
| P3-3 | 已修复 | `ApplyNetwork` 在 Reset 失败后检查实际网络状态，匹配新模式则保留，否则回滚内存值。 |
| P3-4 | 已修复 | `jobPIDMatches` 增加 2 秒 TTL 缓存，避免伪造 `.exit` 后轮询放大 `exec`。 |
| P3-5 | 已修复 | 定期清理 runtime 中超过 1 小时的 `.at-write-*`/`.at-runtime-*`；工作区配额扫描时清理旧 `.at-write-*`。 |
| P3-6 | 已修复 | `CloseUserSessions` 先关闭内存中已找到的会话，再合并数据库 owner 查询错误。 |
| P3-7 | 已修复 | 用户会话/任务清理改为 4 路并发并在每项前检查 ctx；内部 close/kill 仍保留各自超时。 |
| P3-8 | 已修复 | 修改密码和 logout-all 后调用 `CloseUserSessions`；后台任务是否终止保持现状并在 README 语义中保留。 |
| P3-9 | 已修复 | 新增 `DeleteUserJobs`，删除用户时清理 job 行、runtime 文件和存储预留。 |
| P3-10 | 已修复 | 配额计算改为“实际磁盘占用 + 尚未落盘预留”，避免对已有文件重复计费。 |
| P3-11 | 已修复 | 跟踪每个 key 的活动流；轮换、删除或禁用 key 时取消对应 MCP 流和工具调用。 |
| P3-12 | 已修复 | 认证后的面板 API 增加每用户 300 次/分钟限流。 |
| P3-13 | 已修复 | `previewPerIP` 达到上限时只清理零计数项，仍满则拒绝新 IP，不再整体重置。 |
| P3-14 | 已修复 | `mcpSessionWriter` 只解析首个 SSE data 事件，后续工具输出不再绑定 session。 |
| P3-15 | 已修复 | CI 解析 `review_by`，过期 allowlist 项直接失败。 |
| P3-16 | 已修复 | `deploy/install.sh` 的镜像构建增加 `--pull`。 |
| P3-17 | 已修复 | 删除 `handleUpdateUser` 中不可达的自改密码分支和 `current_password` 字段。 |
| P3-18 | 已修复 | local 模式拒绝 `/root` 及其子目录作为 data/workspace/runtime/database，并增加配置测试。 |
| P3-19 | 已修复 | 归档实际大小校正后重新检查全局硬上限；发布成功后释放预留，避免与磁盘统计重复。 |

### 仍保留的残余风险

- P2-8/P3-11 依赖进程组和请求上下文；主动 `setsid` 并清空环境、脱离进程组的子进程仍可能漏杀，长期方案仍是持久 cgroup。
- P3-7 的内部 `CloseSession`/`killJob` 仍使用各自的 15 秒/10 秒后台超时；外层已限制并发并检查 ctx，但单个慢操作仍可能接近管理接口总超时。
- P3-8 保留后台任务语义：修改密码和 logout-all 只关闭交互会话，不终止已启动的后台任务。
- P2-4 的即时恢复针对非法文件名和目录；合法命名但无法归属的文件仍由周期性 `cleanupOrphanJobFiles` 清理。
