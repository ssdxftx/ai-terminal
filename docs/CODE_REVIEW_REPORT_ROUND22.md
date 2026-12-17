# 代码审查报告（Round 22）

审查日期：2026-12-16

本轮为只读审查，未修改任何生产代码。范围覆盖 `cmd/`、`internal/`、`web/`、`deploy/`、Dockerfile、GitHub Workflows、README 以及全部测试文件；重点同时检查功能缺陷、安全边界、并发竞态、资源上限和性能/资源占用优化机会。

验证基线（当前工作区）：

```text
gofmt -l .                                      # 无输出
git diff --check                                # 通过
go vet ./...                                    # 通过
go build ./...                                  # 通过
node --check web/app.js                         # 通过
sh -n deploy/entrypoint.sh                      # 通过
bash -n deploy/install.sh                       # 通过
go test -race -count=1 -p 1 ./...               # 全部通过（auth 3.502s, config 1.043s,
                                                # db 8.056s, httpapi 57.476s, iputil 1.012s,
                                                # mcp 1.357s, perm 1.018s, sandbox 26.086s）
```

## 结论概览

- 发现 1 个高优先级并发/安全缺陷（工具调用撤销与关闭竞态）。
- 发现 7 个 P2 缺陷（重置并发、搜索资源上限绕过、凭证轮换清理结果被忽略、清理任务脱离 shutdown context、Docker 探测缓存被取消请求污染、反向代理下预览站点 CSP 错误、任务终结状态更新失败被忽略）。
- 发现 10 个 P3 缺陷/一致性问题（内存增长、进程清理延迟、临时文件残留、安装脚本校验顺序、文档与实现不一致、配置 URL 未校验等）。
- 发现 12 组较明显的性能/资源优化机会，其中“每次命令全量扫描工作区/会话目录”和“每次文件操作读取 mountinfo / 重新打开根目录”最值得优先处理。
- 现有 race 测试全部通过，但 Docker 模式、真实反向代理、极端目录规模、context 取消后的资源释放等路径仍缺少集成或压力覆盖。

---

## 一、缺陷清单

### P1

#### P1-1 MCP 工具调用的撤销/关闭取消存在竞态窗口

位置：

- `internal/mcp/server.go:391-450`（`wrap`）
- `internal/mcp/server.go:497-545`（`CancelAllCalls` / `CancelKeyCalls` / `CancelUserCalls`）
- `internal/mcp/server.go:171-201`（`Shutdown`）
- `internal/httpapi/server.go:248-281`（`closeKeyStreams` / `closeUserStreams`）

问题：

`wrap` 的执行顺序是：重新读取数据库中的 Key（`GetKeyByID`）→ 校验权限/管理员/速率 → 将 `activeCalls++` → 写审计 → 创建 `callCtx` 并调用 `registerToolCancel`。在“重新校验通过”与“注册取消函数”之间存在窗口。

- 如果管理员在这段时间内禁用、轮换、删除 Key，或修改权限，`closeKeyStreams` 调用 `CancelKeyCalls` 时快照中还没有这个调用；随后该调用会注册取消函数并带着旧权限继续执行 `fn`。
- `Shutdown` 同样先调用 `CancelAllCalls`，再等待 `activeCalls` 归零；如果调用在 `CancelAllCalls` 快照之后才注册取消函数，就无法被取消。工具最长可运行 `ExecTimeout`（默认 120 秒，最大 1 小时），而 `Shutdown` 只等 10 秒，之后 `main` 会继续关闭 HTTP、等待后台任务并关闭数据库/Docker 客户端，可能出现资源已关闭但工具仍在执行的情况。
- `closeUserStreams` 同理，账号删除/密码轮换与旧工具调用之间存在取消遗漏。

影响：

高安全影响。撤销 Key、降权、删除账号或进程关闭期间，旧请求仍可能执行命令、写文件或访问沙箱。属于“凭证撤销竞态”。

建议：

1. 将取消注册前置到权限校验之前，或在注册之后再次校验 Key/角色/权限；若发现状态已变化，立即取消并返回错误。
2. 用同一个锁保护 `shuttingDown`、`activeCalls++` 和取消函数注册；`Shutdown` 设置关闭标记并持有该锁完成快照，避免新调用漏网。
3. 对 Key/User 增加递增的 generation/epoch，`wrap` 在真正执行前校验 epoch，`CancelKeyCalls` 与该 epoch 绑定。
4. 为上述竞态补并发测试（先阻塞 `GetKeyByID`/审计，再禁用 Key 或调用 Shutdown）。

### P2

#### P2-1 Reset/wipe 与文件写入、上传、归档操作没有共用生命周期锁

位置：

- `internal/sandbox/manager.go:1015-1124`（`Reset` 持 `m.lifecycle.Lock`）
- `internal/sandbox/local.go:559-603`（`resetLocal` 持同一把锁）
- `internal/sandbox/files.go:266-299, 538-745`（`WriteFile*`、`EditFile`、`MoveFile`、`Delete` 不持锁）
- `internal/sandbox/secure.go:530-627`（原子写入）
- `internal/sandbox/archive.go:34-68, 111-395`（归档与下载准备）
- `internal/httpapi/handlers_transfer.go:185-235`（上传）
- `internal/sandbox/manager.go:1169-1194`（`resetTransfers`）

问题：

`m.lifecycle` 只被 `Exec`、`ExecSession`、`StartBackground`、`Ensure`、`Reset` 等路径使用；所有文件 API（`fs_write`/`fs_edit`/`fs_move`/`fs_delete`）、上传、归档创建、文件预览都不获取读锁。

- `Reset` 在写锁下执行 `wipeWorkspace`、`resetRuntimeState`、`resetTransfers` 时，并发的 `fs_write`/上传仍可以写工作区或读取工作区。
- `wipeWorkspace` 在最后一次发现目录为空后返回；并发的原子写入可能在此之后完成 rename，导致“清空工作区”后仍留下文件。
- `resetTransfers` 删除 `runtime/transfers` 时，`archiveDir` 可能仍在写 `.at-archive-*.tmp` 或执行 `cleanupArchives`；`archiveMu` 只保护内存计数，不保护目录删除本身。
- Docker 模式 `Exec` 在创建 exec 前就释放了 `lifecycle` 读锁（`internal/sandbox/exec.go:109`），重置可以在命令仍在运行时替换容器/清空工作区。

影响：

数据一致性及重置语义被破坏：用户看到“wipe 完成”，工作区仍可能有并发写入的文件；归档/下载可能随机失败；运行中的命令与控制进程清理交错。

建议：

- 为工作区写入、上传、归档、删除、移动、预览等操作统一获取 `m.lifecycle.RLock`（或拆分为 workspace RW 锁 + runtime RW 锁），`Reset`/`resetLocal` 获取写锁。
- `resetTransfers` 与 `archiveDir`/`cleanupArchives` 统一使用 `archiveMu` 或独立的 transfers 锁，并在删除目录前取消正在进行的归档。
- 评估 Docker exec 是否需要在整个执行期间持有生命周期读锁，或引入 generation 并在 Reset 时取消执行。

#### P2-2 `fs_search` 的总读取字节预算可被超长行文件绕过

位置：

- `internal/sandbox/search.go:139-189`

问题：

`searchFile` 在扫描完成后才执行 `scannedBytes += cr.n`（176 行）。但在以下分支会提前返回，其中 `bufio.ErrTooLong` 分支返回 `true` 继续扫描下一个文件：

```go
if err := scanner.Err(); err != nil {
    if errors.Is(err, bufio.ErrTooLong) {
        truncated = true
        return true, nil   // 未增加 scannedBytes
    }
    return false, err
}
```

只要文件包含超过 `maxSearchLineBytes`（1 MiB）的单行，本文件读取的约 1-2 MiB 字节不会计入 `maxSearchTotalBytes`（256 MiB）。攻击者可以放置大量包含超长行的文件（最多 `maxSearchFiles = 20000` 个，每个最大 2 MiB），实际读取量可远超 256 MiB 预算，造成磁盘/CPU 资源放大。

另外，`scannedFiles` 已经递增但提前返回的其他路径（例如结果数达到 `max`）虽然会整体终止搜索，但当前文件已读取的字节未计入；更重要的是 ErrTooLong 是继续路径。

影响：

资源限制失效，可能造成高磁盘 I/O 和 CPU 占用；也削弱了搜索配额的可预测性。

建议：

- 在创建 `cr` 后立即用 `defer func() { scannedBytes += cr.n }()`，或在每个返回分支前统一结算 `cr.n`。
- 对超长行文件同样计入文件数/字节预算，并补充“多个 1 MiB 以上行文件”的回归测试。
- 可考虑对超长行直接限制读取长度或按字节上限截断，而非读到 1 MiB 才报 `ErrTooLong`。

#### P2-3 密码修改/重置/登出所有设备时，runtime shell 清理失败仍返回成功

位置：

- `internal/httpapi/handlers_account.go:109-115`（修改密码）
- `internal/httpapi/handlers_account.go:125-130`（登出所有设备）
- `internal/httpapi/handlers_admin.go:144-161`（管理员重置密码）

问题：

三处路径都调用 `s.mgr.CloseUserSessions(...)`，失败时只 `slog.Warn` 并继续返回 200 OK。README 明确声明修改/重置密码会撤销 runtime shell 会话，登出所有设备也会关闭 runtime shell。若 Docker 不可用、kill 脚本失败或 context 超时，旧 shell 进程仍存活，但接口告诉调用方清理已完成。

相比之下 Round 21 已把删除用户的后置清理失败改成明确的 500 + `deleted: true`，这三条路径仍不一致。

影响：

安全清理语义不可靠；管理员在应急重置密码后可能误以为所有旧 shell 已终止，实际后台进程仍持有工作区/网络访问能力。

建议：

- 失败时返回明确错误（例如 503/500 + `sessions_closed: false` 或 partial success 结构），或至少把清理放入可重试的后台任务并记录用户 ID。
- 与删除用户的处理保持一致：凭证已变更但清理未完成时，响应必须显式告知部分成功。
- 注意 `s.mgr` 为空时的健壮性（当前多处直接解引用）。

#### P2-4 任务清理不接收 context，可能阻塞关闭并导致数据库在后台 goroutine 仍运行时关闭

位置：

- `internal/sandbox/jobs.go:1024-1036`（`CleanupJobs` / `CleanupJobsForUser` 无 ctx 参数）
- `internal/sandbox/jobs.go:1200-1250`（`cleanupJobs` 内部循环、`cleanupOrphanJobFiles(context.Background(), ...)`）
- `internal/sandbox/jobs.go:779-804`（`StartJobCleaner` 调用忽略 ctx）
- `internal/httpapi/handlers_dashboard.go:112-132`（`handleJobsCleanup` 不传请求 ctx）
- `cmd/server/main.go:165-183`（关闭时等待后台任务 10 秒后继续关闭）

问题：

- `cleanupJobs` 最多循环 100 批 × 500 条任务，且 `cleanupOrphanJobFiles` 使用 `context.Background()`，内部对每 256 个条目才检查 ctx，但 Background ctx 永远不会取消。
- HTTP `/api/jobs/cleanup` 使用请求处理函数，但请求 context 未传入；客户端断开后清理仍可长时间占用 SQLite 单连接和文件系统。
- `StartJobCleaner` 的后台 goroutine 在关闭时可能正在执行清理；`WaitBackground` 超时 10 秒后 `main` 继续返回并执行 `defer store.Close()`/`mgr.Close()`，清理 goroutine 可能继续访问已关闭的数据库或删除目录，产生错误或竞态。

影响：

关闭不可控、数据库关闭竞态、请求取消不生效，慢磁盘或大量任务时可能使服务关闭延迟甚至留下不一致状态。

建议：

- 为 `CleanupJobs`/`CleanupJobsForUser`/`cleanupJobs`/`cleanupOrphanJobFiles` 全链路增加 `context.Context`。
- HTTP handler 传入 `r.Context()` 并加合理超时；后台 cleaner 传入主 `ctx`。
- 在批次循环、目录 walk 和文件删除前检查 ctx；不要在内部重新用 `context.Background()` 覆盖调用方取消。

#### P2-5 Docker 重连与镜像存在性缓存会被已取消请求的 context 污染

位置：

- `internal/sandbox/manager.go:398-434`（`ensureDocker`）
- `internal/sandbox/manager.go:1472-1492`（`ImageExists`）
- `internal/httpapi/handlers_dashboard.go:18-41`（`Status`/`ImageExists` 传请求 ctx）

问题：

`ensureDocker` 在首次启动探测失败后，用请求的 `ctx` 创建 5 秒 ping context。如果客户端在请求过程中断开，`ctx` 被取消，`Ping` 返回 `context.Canceled`，随后该错误被写入 `m.dErr` 并设置 5 秒的 `dockerRetryAt`；之后其他正常请求在这 5 秒内都会看到 `Docker unavailable`。

`ImageExists` 同样用请求 ctx 调用 `ImageInspectWithRaw`；如果 ctx 取消导致 inspect 返回错误，会把 `imageOK=false` 缓存 30 秒，面板可能错误显示“镜像缺失”。

影响：

恢复慢、误报 Docker/镜像不可用；在高并发或用户频繁刷新取消请求时容易出现。

建议：

- `ensureDocker` 的重连探测使用与单个请求解耦的后台超时 context（例如 `context.WithTimeout(context.Background(), 5*time.Second)`），或者对 `ctx.Err()!=nil` 不缓存失败结果。
- `ImageExists` 只在 `err == nil` 或明确的镜像不存在错误时缓存；对 `context.Canceled`/`DeadlineExceeded` 直接返回且不更新缓存。
- `Status` 中的 `ContainerInspect` 若因请求取消失败，也不应污染持久状态（当前不缓存此结果，问题主要在重连/镜像缓存）。

#### P2-6 预览站点 CSP 使用请求 `Host`，反向代理改写 Host 时页面资源会被拦截

位置：

- `internal/httpapi/handlers_transfer.go:277-283`（`previewRequestOrigins`）
- `internal/httpapi/handlers_transfer.go:367-403`（`handlePreviewSite` 使用该函数）
- `internal/httpapi/middleware.go:137-167`（`originAllowed` 对 Host/PublicBaseURL/X-Forwarded-Host 有更完整逻辑）

问题：

`previewRequestOrigins(r)` 直接使用 `r.Host` 生成 `http://<Host> https://<Host>` 并拼入 CSP。项目已经在 `originAllowed`/`AT_PUBLIC_URL` 中支持反向代理改写 Host 的场景，但预览站点 CSP 没有复用该逻辑：

- 反向代理把 Host 改成上游地址、同时通过 `X-Forwarded-Host` 或 `AT_PUBLIC_URL` 暴露公网域名时，浏览器实际 origin 是公网域名，CSP 只允许内部 Host。
- 由于站点预览文档运行在 sandbox opaque origin，`'self'` 无法匹配，显式 source 又是错误 Host，导致 CSS/JS/图片被 CSP 拦截，预览页面白屏或样式丢失。
- `r.Host` 也可能与 `AT_PUBLIC_URL` 不一致，导致行为依赖于代理配置细节。

影响：

反向代理部署下的静态站点预览功能不可用；属于配置兼容性/功能缺陷。

建议：

- 复用统一的 public origin 解析函数：优先 `AT_PUBLIC_URL`，否则在可信代理时考虑 `X-Forwarded-Host` + `X-Forwarded-Proto`，最后回退到 `r.Host`。
- 对 origin 做严格校验（scheme、host、无 userinfo/query/fragment），避免拼入 CSP 时注入非法字符。
- 增加测试覆盖：配置 `AT_PUBLIC_URL` 且 `r.Host` 为内部地址时，CSP 应包含公网 origin。

#### P2-7 `finalizeJob` 忽略数据库状态更新失败与受影响行数，状态和存储计数可能错乱

位置：

- `internal/sandbox/jobs.go:603-641`

问题：

`finalizeJob` 在执行进程清理和配额检查后调用：

```go
_ = m.store.SetJobFinished(job.ID, status, code, now)
m.releaseJobStorage(job.ID)
...
job.Status = status
job.ExitCode = &code
job.FinishedAt = &now
return true
```

`SetJobFinished` 内部是 `UPDATE jobs SET ... WHERE id=? AND status='running'`，没有把错误或 `RowsAffected` 返回出来。

- 数据库繁忙/关闭时更新失败：DB 行仍是 `running`，但内存存储预留已释放、返回 true，调用方认为已终结。
- 并发 `job_kill` 已将状态改为 `killed` 时更新影响 0 行：`finalizeJob` 仍会覆盖 `job` 指针状态为 `finished` 并向当前请求返回 finished，和数据库不一致。
- 后续 `trimJobHistoryForUser` 可能在状态未持久化的情况下继续删除历史行。

影响：

任务状态不可信、面板显示与实际数据库不一致、存储配额统计短暂或持续失真。

建议：

- 让 `SetJobFinished` 返回 `(rowsAffected int64, err error)` 或 `bool`，仅在 `err == nil && affected == 1` 时执行内存状态更新、存储释放和返回 true。
- 失败时保留 running 状态和存储预留，让 reconciler 下次重试。
- 给 `finalizeJob` 增加并发状态冲突测试（完成 vs kill）。

### P3

#### P3-1 `userLifecycle` gate map 永不删除条目

位置：`internal/sandbox/manager.go:125-126, 265-305, 329-337`

`userGateLocked` 会为每个出现过密码修改/账号删除/生命周期操作的 `userID` 创建 `userLifecycleGate`，释放后只把 `count` 置 0，`m.userLifecycle[userID]` 一直保留。长期运行、大量注册/删除账号（或测试环境）会缓慢增长内存并保留互斥量对象。

建议：在 `count` 归零且没有等待者时删除 map 条目（释放时若 `g.count==1` 可先标记移除，或用引用计数/延迟删除），同时注意 `beginUserOperation` 拿锁顺序避免与新 gate 创建竞态。

#### P3-2 `killLocalPIDUntil` 对已消失进程仍等待约 500ms

位置：`internal/sandbox/local.go:765-803`

函数开头检查 `/proc/<pid>` 存在后，循环中 `ReadFile(cmdline)` 失败（常见于进程在检查后立即退出）时仍会一直 sleep 到 `probeDeadline`（最多 500ms）。在批量清理会话/任务 PID 时可能累计明显延迟。

建议：在循环内对 `os.ReadFile`/`os.Readlink` 返回 `ENOENT` 或 `/proc/<pid>` 不存在时立即返回；仅对“进程仍存在但尚未完成 exec/重定向”的情况继续等待。

#### P3-3 工作区原子写入临时文件崩溃后不会自动清理

位置：

- `internal/sandbox/secure.go:559-574`（创建 `.at-write-*` 并标记内存集合）
- `internal/sandbox/secure.go:708-744`（仅清理 `runtime/jobs`、`runtime/sessions`）
- `internal/sandbox/files.go:341-348`（仅跳过当前进程内存集合中的临时文件）

进程崩溃/断电后，工作区中的 `.at-write-*` 文件会永久保留并计入 `WorkspaceQuota`，目前只有手动删除或 wipe 才能清理。不能简单按前缀删除，因为用户可能合法创建同名文件（现有测试也明确覆盖了这一点）。

建议：为控制进程临时文件使用可区分命名（例如包含进程启动随机标识并记录到私有 runtime manifest），或投递到独立受管临时目录/使用文件扩展属性标记，维护启动时安全清理逻辑；至少在配额扫描错误信息/审计中暴露异常残留。

#### P3-4 `deploy/install.sh` 校验顺序过晚，失败前已有副作用

位置：`deploy/install.sh:60-74`

脚本先构建两个沙箱镜像并 `mkdir -p "${DATA_HOST}"`，之后才检查 `AT_DATA_HOST` 是否位于 `/tmp`/`/var/tmp` 且未设置 `AT_ALLOW_TMP_DATA`。配置错误时会先花费构建时间并在 `/tmp` 下创建目录，然后才退出。

建议：把全部路径/选项校验（包括 `AT_ALLOW_TMP_DATA` 检查、docker/compose 可用性）放到任何 `docker build`/`mkdir` 之前；失败时不产生文件系统副作用。

#### P3-5 `AT_PUBLIC_URL` 未校验格式

位置：`internal/config/config.go:319, 384`；使用点 `internal/mcp/tools.go:660-668`、`internal/mcp/server.go:161-163`、`internal/httpapi/server.go:1304-1311`

当前仅做 `TrimRight(..., "/")`。非法值（缺少 scheme/host、含 userinfo/query/fragment、包含空白或控制字符）会被接受并拼入 MCP 工具返回链接、SSE endpoint 和 Origin 检查解析中，造成链接错误或行为不一致。

建议：加载配置时用 `net/url.Parse` 校验 `scheme` 仅允许 `http`/`https`、`Host` 非空、无 `User`/`RawQuery`/`Fragment`，并在启动时报错。

#### P3-6 `closeOrphanSession` 使用 `context.Background()` 覆盖调用方取消

位置：`internal/sandbox/session.go:1562`

`cleanupCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)` 完全忽略传入的 `ctx`。调用方（例如账号删除或请求超时）取消后，孤儿会话清理仍可最多运行 15 秒；与 `CloseSession` 使用调用方 ctx + 15s 超时的行为不一致。

建议：基于传入 `ctx` 创建超时（`context.WithTimeout(ctx, 15*time.Second)`），或在调用方明确要求“后台完成”时显式使用独立 context。

#### P3-7 `handleJobsCleanup` 忽略请求 context（与 P2-4 关联）

位置：`internal/httpapi/handlers_dashboard.go:112-132`

除 P2-4 的底层函数问题外，handler 也没有把 `r.Context()` 传入清理调用；客户端断开后仍会继续执行完整清理。建议与 P2-4 一并修复。

#### P3-8 README 与代码注释中的 Docker runtime 挂载描述过期

位置：

- `README.md:366`（“Docker additionally mounts transfers read-only”）
- `internal/sandbox/secure.go:99-102`（注释同样声称 Docker 挂载 transfers）
- `internal/sandbox/manager.go:806-814`（实际仅 bind 挂载 `runtime/jobs` 与 `runtime/sessions`；`transfers`/`tmp` 不在沙箱中）
- `README.md:339` 也有“任务/归档保存在 runtime 并通过独立 bind mount 暴露”的概括性描述，与 376 行的准确说明并列，容易误解

建议：统一文档和注释：Docker 模式只把 `runtime/jobs` 和 `runtime/sessions` 挂载到 `/run/ai-terminal/jobs` 与 `/run/ai-terminal/sessions`；`transfers`/`tmp` 完全不进入沙箱。同步更新 `README.md:317` 的站点预览 CSP 描述，补充显式请求 origin 的说明。

#### P3-9 `handlePreviewSite` 每次请求都进行两次目录解析，且错误响应与预览头处理可进一步统一

位置：`internal/httpapi/handlers_transfer.go:367-403`

- `PreviewDirExists` 先 openat2 检查目录，再 `OpenPreviewFile` 再 openat2 打开文件；对目录根/静态资源 URL 会产生两次额外的路径解析和 open/close。
- `PreviewDirExists` 返回 `false` 时无法区分“不是目录”和“路径越界/权限错误”，最终统一 404，调试和审计上不够清晰。
- 属于性能/错误语义优化点，不是安全漏洞。

建议：提供单次打开接口返回文件/目录信息；目录请求直接走内部重定向逻辑；区分 `ErrPathEscape`/`ErrCrossDevice`/不存在。

#### P3-10 `internal/sandbox/jobs.go` 中部分存储配额字段为只写/冗余状态

位置：`internal/sandbox/jobs.go:77-81, 294-421`

`jobStorageReserved` 被持续加减/重置，但配额判断实际通过遍历 `m.jobStorage` 重新计算 pending；该字段不参与限制逻辑，容易在并发修改后与 map 状态不一致且增加维护成本。`checkJobQuota` 在 `StartBackground` 中也以相同条件调用了两次（83 行与 105 行），其中第二次在 `jobQuotaMu` 下与 `CreateJobLimited` 的 SQL 原子检查重复。

建议：删除未使用的累计字段或真正用它做 O(1) 判断；去掉重复的 quota 预检，保留 `CreateJobLimited` 的原子校验和一次容器创建前的快速失败即可。

---

## 二、性能与资源占用优化建议

### O1（最高优先）避免每条命令都全量扫描工作区和会话目录

位置：

- `internal/sandbox/files.go:504-522`（`enforceWorkspaceQuota` → `WorkspaceUsage` 全树 WalkDir，最多 200000 条目，15 秒超时）
- `internal/sandbox/secure.go:667-705`（`enforceSessionStorageQuota` 全量 WalkDir `runtime/sessions`，最多 100000 条目）
- 调用点：
  - `internal/sandbox/exec.go:101-106, 211-216`
  - `internal/sandbox/session.go:604-609`
  - `internal/sandbox/jobs.go:626-633`

问题：

每次 local/Docker `Exec`、每次 `ExecSession` 命令完成、每个后台任务 finalize 都会执行两次完整磁盘树扫描。工作区文件数多（例如 node_modules / 大量构建产物）时，单条命令的延迟可能被扫描主导；`enforceSessionStorageQuota` 还会在每次会话命令完成时遍历其他会话的所有输出文件。两者叠加会显著放大 CPU、I/O 和锁竞争（`quotaScanMu` 全局串行化工作区扫描）。

建议：

1. `enforceWorkspaceQuota` 增加节流（例如 5-30 秒 TTL 或仅在缓存接近阈值/目录变化时重扫），API 写入继续使用已有 reservation，不把全量扫描放在每条命令的热路径上。
2. 对 `runtime/sessions` 维护每个会话目录的已用字节缓存/增量计数（`ExecSession` 本身知道每次输出大小），`enforceSessionStorageQuota` 仅周期性校验或仅在单会话接近上限时扫描该会话目录。
3. 对超大工作区考虑 XFS project quota / 独立卷配额，应用层扫描仅作为兜底告警。
4. 至少在扫描前后记录耗时指标，便于确认是否有必要改为增量方案。

### O2 缓存 mountinfo，避免每次文件操作和每个符号链接都重新读取 `/proc/self/mountinfo`

位置：

- `internal/sandbox/files.go:75-101`（`ensureMountBoundary` / `ensureResolvedMountBoundary` 每次调用 `mountPointsChecked`）
- `internal/sandbox/files.go:164-223`（`ListDir` 对每个 symlink 条目再次调用 `ensureResolvedMountBoundary`）
- `internal/sandbox/files.go:658-675`（`moveFile`）
- `internal/sandbox/files.go:722-745`（`DeleteContext`）
- `internal/sandbox/archive.go:137-147, 192`
- `internal/sandbox/search.go:64`
- `internal/sandbox/mounts.go:29-58`（每次读取并解析整个 mountinfo，允许到 64 MiB）

问题：

`mountPointsChecked` 每次都打开、读取、split、解析 `/proc/self/mountinfo`。`ListDir` 若目录里有 2048 个 symlink，就会读取解析 mountinfo 2048 次；`fs_search` 虽然每次搜索只读一次，但每个文件/目录路径操作仍会重复。mount 表通常很少变化，当前开销完全不必要。

另外，内核 openat2 已经使用 `RESOLVE_NO_XDEV`（`internal/sandbox/path_linux.go:16`），很多读/写/打开操作已经由内核拒绝跨挂载点；mountinfo 检查可用于删除/清空前的快速判定，但不必对每个普通读路径执行。

建议：

- 用带短 TTL（如 1-2 秒）的缓存保存解析后的 mount point map，或监听 mount 变化；需要强一致的破坏性操作（delete/wipe/archive）在使用前强制刷新一次。
- `ListDir` 抽取一次 mount map，整个目录循环复用；`ensureResolvedMountBoundary` 支持传入已读取的 mounts。
- 避免在 `ensureMountBoundary` 失败时重复解析；返回 typed error。

### O3 减少 `ensureRuntimeDirs`、根目录打开和 `os.Root` 重复创建

位置：

- `internal/sandbox/secure.go:89-166`（快路径仍执行 Lstat + OpenRoot + 4 次 Lstat/健康检查）
- `internal/sandbox/secure.go:262-267`（`openRuntimeRoot` 每次调用 ensureRuntimeDirs 后重新 OpenRoot）
- `internal/sandbox/session.go:520-541, 975-982`（`ExecSession` 轮询每 10-250ms 调用 `statRuntime` → `openRuntimeRoot` → `ensureRuntimeDirs`）
- `internal/sandbox/secure.go:530-558`（`writeFileAtomicMeta` 多次打开 workspace root / 目录）
- `internal/sandbox/path_linux.go:36-52`（`openBeneath` 每次根据 rootPath 重新 `unix.Open` 根目录；`search.go:113` 与 `archive.go:302` 对每个文件调用 `openRegularFile` 都会重复打开根路径）
- `internal/sandbox/session.go:428-440, 984-1001`（每条持久会话命令重复写 owner/start.sh、truncate 输出文件）

问题：

- `ExecSession` 等待命令输出期间会高频轮询 `statRuntime`，每次都可能触发 runtime 目录健康检查（含多次 Lstat/OpenRoot）。
- `fs_search` 扫描 20000 个文件、归档 20000 个文件时，每个文件都会重新 `openBeneath` 根目录，额外的 open/close 数以万计。
- 每次持久会话命令都重写不变的控制文件，并多次重新打开 runtime root，延迟明显高于必要值。

建议：

- 为 `Manager` 缓存已打开的 runtime/workspace root fd（或在一次操作内持有 root fd），openat2 直接相对该 fd 操作；目录被删除/重置时失效缓存。
- `ensureRuntimeDirs` 在 `runtimeReady` 为 true 后只在定期检查、重置、错误恢复时做健康检查；普通读写路径直接使用缓存 root。
- `ExecSession` 使用 `inotify` 或降低 stat 频率（先读取已打开 fd 的数据判断 EOF，减少额外路径解析），仅在检测到异常/增长停滞时检查 inode 替换；避免每 10ms 做 runtime 健康检查。
- `writeRuntime` 可在会话创建/generation 变化时写 owner/start.sh，后续命令复用；`truncateSessionOutput` 可只在文件非空时执行或合并到轮询逻辑。

### O4 后台任务存储统计与配额计算过于昂贵

位置：

- `internal/sandbox/jobs.go:231-291`（`jobsStorageUsage` → `store.ListJobIDs()` + 全量 WalkDir）
- `internal/sandbox/jobs.go:294-395`（`reserveJobStorage` 内调用 `jobsStorageUsage` 和 `jobsStorageUsageForUser`，每个用户进行 `ListJobIDsForUser` + 5 次 Lstat/历史任务）
- `internal/sandbox/jobs.go:423-447`
- `internal/sandbox/jobs.go:139`（每个任务固定预留 `len(script)+maxJobLogBytes≈8 MiB`，即使用户实际输出很小）
- `internal/sandbox/jobs.go:1038-1060`（每次任务完成 `trimJobHistoryForUser` 执行 OFFSET 1000 查询）
- `internal/sandbox/session.go:1430-1447`（`KillUserJobs` 使用 `ListJobsForUserAll` 拉取所有历史任务再过滤 running；注释与实现不符）

问题：

每启动一个后台任务，就可能触发全量 jobs 目录遍历、全量 job ID 查询、对该用户所有历史任务逐文件 Lstat。用户任务历史接近 1000 条时，单次 `exec_background` 的 DB/文件系统开销很大。启动任务固定预留 8 MiB 还会造成 per-user 256 MiB 配额实际只能同时保留约 32 个 running 任务，即使日志为空。

建议：

- 维护增量统计：任务开始/结束/日志写入时更新 per-user 与全局占用（可结合定期对账，而非每次启动全量扫描）。
- 增加 `ListRunningJobsForUser` SQL 查询和索引，`KillUserJobs` 只查 running 行，避免拉取全部历史。
- 任务日志预留按实际预期或可增长的分块预留（如先预留 64 KiB，写入时按块扩展），或调整默认预留与限制说明。
- `trimJobHistoryForUser` 改为先 COUNT 或维护历史计数，避免每次完成都 OFFSET 1000。
- 给 `db.ListJobIDs`/`ListJobIDsForUser` 增加分页/流式读取，避免一次构造完整大切片。

### O5 减少 `/proc` 扫描和 shell 子进程风暴

位置：

- `internal/sandbox/session.go:1082-1098`（`sessionProcessScan`）
- `internal/sandbox/session.go:1120-1163`（`killSessionProcesses`）
- `internal/sandbox/jobs.go:733-744`（`jobProcessAliveUncached`）
- `internal/sandbox/jobs.go:939-951`（`killJobProcesses`）
- `internal/sandbox/exec.go:220-249`（`execKillTokenScript`）
- `internal/sandbox/jobs.go:755-775`（reconciler 每分钟对每个 running job 做 execRaw/扫描）

问题：

这些脚本对 `/proc/[0-9]*` 的每个 PID 启动 `tr`、`readlink`、`grep` 等外部进程，PID 上限 256 时单次清理可能 fork 数百上千个进程；本地模式下这些命令还通过 `su-exec` 启动。`RefreshRunningJobs` 每分钟对每个 running job 进行进程匹配 execRaw，任务多时开销明显。

建议：

- local 模式直接在 Go 中读取 `/proc/<pid>/cmdline`、`/proc/<pid>/environ`、`/proc/<pid>/fd/0` 并与目标 marker 比较，避免 fork shell/tr/grep；这也能复用缓存和并发限制。
- 容器模式可把扫描实现交给一个固定的小脚本/辅助二进制，或一次扫描收集所有任务/会话 marker，再在 Go 侧匹配；避免每个 job/session 分别全量扫描。
- `RefreshRunningJobs` 将多个 running job 的探测批量化（一次 exec 返回所有匹配 PID 的状态），或对本地模式直接用 Go 扫描。
- 对 `killJobProcesses`/`killSessionProcesses` 的等待循环可先 `kill -0` 批量判断，减少 sleep 次数。

### O6 SQLite 访问层与高频审计/更新时间写入

位置：

- `internal/db/db.go:36`（`SetMaxOpenConns(1)`）
- `internal/db/audit.go:20-26`（每次同步 INSERT）
- `internal/mcp/server.go:344-370`（`TouchKeyUsed` 每分钟最多一次但仍同步写）
- `internal/mcp/server.go:391-449`（每次工具调用至少一次 `GetKeyByID` + audit INSERT + 可能 `GetUserByID`）
- `internal/httpapi/server.go:809-829`（每个面板请求 `GetSession` + `GetUserByID` 两次查询）
- `internal/db/users.go:104-108`、`internal/db/keys.go:127-129`（读取完整行，包括 password_hash/key_hash）
- `internal/db/jobs.go:211-228`（按用户清理 finished 查询缺少 `(user_id, finished_at)` 局部索引）
- `internal/db/jobs.go:303-325`（OFFSET keep 查询）
- `internal/db/audit.go:44-49` 与 `cmd/server/main.go:276-294`（每小时一次性删除 30 天前全部审计）

问题：单连接使所有 DB 读写在全局串行化；MCP 热路径和面板鉴权频繁写入/多查询；同步审计会增加每个工具调用延迟；一次删除大量 audit 行可能长时间占用写锁和 WAL。

建议：

- 审计写入改为有界队列批处理（保留重要事件同步选项、队列满时记录指标/丢弃策略需明确设计），并批量删除过期审计（按主键分批 LIMIT）。
- 将 `GetSession` + `GetUserByID` 合并为单条 JOIN（并返回不含 password_hash 的轻量视图）；`GetKeyByID` 热路径只选必要列，`keyIsAdminNow` 可按 user ID 加短 TTL 缓存并在角色变更/用户删除时失效。
- 考虑 SQLite 读写分离连接池（WAL 下多个读连接 + 单写连接），或至少设置 `SetMaxIdleConns`/预编译语句，降低单连接锁竞争。
- 增加索引：`CREATE INDEX ... ON jobs(user_id, finished_at) WHERE status != 'running'`；按用户清理查询使用该索引。
- `jobStorageReserved` 等只写状态统一整理；MCP `wrap` 的 `GetKeyByID`/`audit`/`registerToolCancel` 顺序按 P1-1 调整。

### O7 HTTP API 与面板热路径缓存/裁剪

位置：

- `internal/httpapi/handlers_dashboard.go:14-50`（每次 dashboard: `Status` 做 Docker Inspect、`ListKeysByUser` 仅为 `key_count`、`ImageExists`）
- `internal/httpapi/handlers_dashboard.go:134-144` + `internal/sandbox/jobs.go:1009-1018`（每次 `/api/jobs` 刷新 50 个任务并读取每个任务 8 KiB 日志尾部）
- `internal/httpapi/server.go:1433-1439` / `internal/httpapi/middleware.go:117-135`（`clientIP` 每个请求多次解析，日志再算一次）
- `internal/httpapi/middleware.go:140-167`（每次 CSRf 变更请求都 `url.Parse(s.cfg.PublicBaseURL)`）
- `internal/httpapi/server.go:723-746`（health 持锁执行 DB ping）
- `internal/httpapi/server.go:42-60`（多个 `loginLimiter` map，10 分钟全量 cleanup）
- `web/app.js:842-918`（每 6 秒调用 `/api/jobs` 重绘整个表格、携带全部输出）
- `web/app.js:928-935`（`renderJobs` 全量重建 DOM）

建议：

- `handleDashboard` 使用 `store.CountKeysByUser`（已有方法）替代 `ListKeysByUser`；缓存 `Status`/`ImageExists` 的短时间结果（例如 1-2 秒）或合并成一次 Docker Inspect；限制 dashboard 查询的字段。
- `/api/jobs` 默认不返回 8 KiB 输出，或增加 `include_output=0` / 详情接口；前端展开单行时按 job_id 拉取输出；轮询只更新变化行/隐藏页面暂停（`visibilitychange`），避免每 6 秒重建 50 行 DOM。
- `clientIP` 在请求入口计算一次并写入 context，供 auth/日志/限流复用；`PublicBaseURL` 在 `New` 中解析并缓存。
- health 查询移出全局 `healthMu` 或使用 singleflight，避免一个慢 ping 阻塞所有探针。
- 限流器可改成带过期堆的桶，避免全表 map 扫描；当前规模可接受，但属于可优化点。

### O8 MCP 会话/流表 O(n) 操作

位置：

- `internal/httpapi/server.go:1149-1172`（`mcpSessionCapacityLocked` 每次 bind/canBind 遍历整个 `sessionOwner` 并清理过期）
- `internal/httpapi/server.go:1096-1113`（每次 session 请求写锁更新 `owner.at`）
- `internal/httpapi/server.go:283-298`（`unbindSessions` 遍历全表）
- `internal/httpapi/server.go:1208-1247`（streamable 响应每次 Write 都会再次 `captureHeader` → `bindMCPSession`）
- `internal/mcp/server.go:187-200`（Shutdown 轮询 10ms）
- `internal/mcp/server.go:497-514`（`CancelAllCalls` 同时遍历 `callCancels` 与 `userCallCancels`，同一 cancel 被调用两次）

建议：

- 维护全局/按 Key/按 User 的绑定计数和 per-key 索引，定期清理过期条目；避免每次 bind 全表扫描。
- `sessionOwnedBy` 用原子时间戳或定期 TTL 清理，减少每个请求的写锁。
- `mcpSessionWriter` 增加 `if w.bound { return true }` 快速路径，避免重复加锁 bind。
- `Shutdown` 用 `sync.WaitGroup`/条件变量替代 10ms 轮询；`CancelAllCalls` 只遍历 `callCancels`（user map 是子集）或去重。

### O9 缩小全局锁持有范围（管理操作与重置）

位置：

- `internal/httpapi/handlers_admin.go:195-253`（`adminMu` 覆盖 60 秒级 KillUserJobs + CloseUserSessions）
- `internal/sandbox/manager.go:1037-1124` / `internal/sandbox/local.go:569-603`（`lifecycle.Lock` 覆盖完整容器重建和 wipe）
- `internal/httpapi/handlers_dashboard.go:65-68, 98-101`（`settingsMu` + `LockAdminOps`）

建议：

- 删除用户时把 `adminMu` 收窄到最后的 admin 检查 + `DeleteUserAtomic` 调用；运行清理放在锁外（DB 的 conditional DELETE 已保证最后管理员约束）。同时保持与密码重置一致的锁顺序。
- Reset 的容器创建可考虑与旧容器保留/切换阶段拆分，尽量缩短对普通命令的阻塞；wipe 需要独占工作区时使用独立的 workspace RW 锁（与 P2-1 一起设计）。
- 记录锁等待/持有时长指标，避免慢 Docker/文件系统操作导致全局管理接口长时间不可用。

### O10 减少内存分配与无谓拷贝

位置：

- `internal/sandbox/session.go:720-776`（`sessionOutputParser.feed` 每次读到数据都 `make` 新 `data`、拷贝 pending+chunk；`outputString` 再复制整个输出）
- `internal/sandbox/files.go:245-257`（ReadFile 分配 `make([]byte, readSize)` 后转 string，重复持有）
- `internal/sandbox/files.go:193-221`（ListDir 每个条目可能触发 mountinfo 读取/EvalSymlinks）
- `internal/httpapi/handlers_transfer.go:31-53`（每 32 KiB 写入/读取都 `SetWriteDeadline`/`SetReadDeadline` 系统调用）
- `internal/sandbox/search.go:104-150`（64 KiB scanner buffer 复用已优化，但超长行会重新分配）
- `internal/mcp/server.go:659-750`（每次工具调用都构造 sanitized map/数组再 JSON Marshal，可流式构造审计摘要）

建议：

- 会话输出 parser 使用可复用缓冲/环形队列；最终输出只复制一次并按 `OutputLimit` 截断。
- 传输读到/写入的 deadline 刷新改为按时间或较大的块间隔更新（例如至少 1 秒一次），减少小块系统调用。
- 审计摘要直接写入固定大小 `bytes.Buffer`，先检查字段名是否敏感再复制，避免深拷贝整棵参数树。

### O11 进程/目录清理的前端与部署优化

位置：

- `internal/sandbox/local.go:115-129`（cgroup 删除失败每 25ms 等待，最多 500ms；每条命令同步 `defer cg.cleanup()`）
- `internal/sandbox/session.go:1242-1288`（孤儿清理逐条目 mountinfo 检查/删除）
- `internal/sandbox/archive.go:417-518`（每次归档前后全量扫描 transfers 目录两次）
- `deploy/entrypoint.sh:137-151`（对 workspace/runtime 多次 `find` 递归 chown/chmod；大目录启动慢）
- `Dockerfile:11-33` / `images/alpine.Dockerfile`（应用镜像安装 bash/coreutils/curl/git/jq/python3/nodejs/npm/vim/...，本地工具链镜像 ~200MB）
- `.github/workflows/ci.yml`（每次运行 `go run govulncheck@v1.1.4`，依赖网络下载/编译）
- `deploy/install.sh`（见 P3-4；可提前检查 compose/docker 与路径）

建议：

- 本地 cgroup 清理可异步重试（不阻塞命令返回）或缩短重试；若 cgroup 已空直接删除。
- 归档目录维护文件名列表/计数缓存，避免每次双扫；归档名已含时间戳，按时间顺序维护和淘汰。
- entrypoint 将 chown/chmod 合并为更少的遍历（例如单次 find 设置 owner+mode），或使用 Go 启动准备逻辑统一处理。
- 评估为控制进程镜像提供不含本地工具链的 Docker runtime 专用 target，减小攻击面和拉取体积；至少固定基础镜像 digest 提高可复现性。
- CI 缓存 govulncheck 二进制/tool 模块，减少每次 CI 的网络与编译耗时。

### O12 前端状态与渲染优化

位置：`web/app.js:98-140, 229-296, 603-778, 842-918, 1003-1125, 1128-1183, 1258-1272`

建议：

- `renderJobs` 轮询时不要重建全部行；只更新状态/输出变化行，并在 `document.hidden` 时暂停；展开任务再按需请求输出，减少服务端 50×8 KiB 日志读取与 DOM 重排。
- 多个写操作成功后直接调用 `renderKeys()`/`renderJobs()`/`loadView()`，没有检查当前 `state.view`/`viewToken`，切换页面后旧请求返回可能覆盖新页面；应统一走带 token 校验的刷新函数。
- 401 后 `showAuth()` 未清理 `state.permissions`、`state.expandedJobs`、`state.auditLogs` 等缓存；同一标签页切换账号会复用旧权限定义，建议登出/401 时重置全部会话态。
- `loadAuditPage`/`loadUsersPage` 一直 append 到数组，长时间滚动会不断增长 DOM/内存；可限制页面保留数量或虚拟滚动。
- `renderDashboard` 每次刷新都重新请求并渲染全部内容；可复用卡片结构、局部更新。

---

## 三、测试与验证缺口

现有测试覆盖面较广，且 `go test -race` 通过；以下缺口建议补充：

1. **Docker 模式无集成测试**：`execRaw`/`Exec` 的 token 清理、容器 inspect、mount 校验、重置替换容器、归档/会话在 Docker 下的权限和进程扫描路径主要靠代码审查，缺少基于真实/模拟 Docker daemon 的测试。
2. **撤销竞态**：没有测试“工具调用已通过 `GetKeyByID` 但尚未注册 cancel 时禁用 Key/删除账号/Shutdown”的竞态（对应 P1-1）；可通过 hook/阻塞点测试。
3. **重置并发**：没有测试 Reset/wipe 与 `fs_write`、上传、归档并发时的行为（P2-1）。
4. **资源上限**：没有测试 `fs_search` 超长行文件是否会突破 `maxSearchTotalBytes`（P2-2）；没有大规模目录/任务数的基准或压力测试。
5. **取消语义**：缺少 `handleChangePassword`/`handleLogoutAll`/`handleUpdateUser` 在 `CloseUserSessions` 失败时响应状态的测试；缺少 context 取消后 Docker 探测/镜像缓存不被污染的测试。
6. **反向代理 CSP**：缺少 `AT_PUBLIC_URL`/`X-Forwarded-Host` 改写 Host 场景下站点预览 CSP 的端到端测试。
7. **任务终结并发**：缺少 `finalizeJob` 与 `job_kill` 并发、DB 更新失败的测试（P2-7）。
8. **模糊测试**：`normalizeRel`、`validMCPSessionID`、`legacyStatelessPrefix`、`decodeJSON`、`truncateUTF8`、mountinfo 解析可加入 Go fuzz。
9. **测试稳定性**：部分测试依赖 `time.Sleep(20ms)` 轮询和真实 `/proc`，在负载高时可能抖动；建议使用带最终超时的轮询辅助函数，并标记慢测试。
10. **缺少基准测试**：建议为 `jobsStorageUsage`、`WorkspaceUsage`、`Search`、`sessionOutputParser`、`ListDir` 添加 benchmark，量化 O1/O2/O3 优化收益。

---

## 四、建议处理顺序

1. **立即修复**：P1-1（工具调用撤销/关闭竞态）、P2-2（搜索字节上限绕过）、P2-1（Reset/wipe 并发）、P2-4（清理任务 context）。
2. **紧接着修复**：P2-3（凭证清理失败返回成功）、P2-5（Docker 缓存污染）、P2-6（预览 CSP origin）、P2-7（finalizeJob 状态更新失败）。
3. **性能优化第一批**：O1（全量配额扫描）、O2（mountinfo 缓存）、O3（runtime root/session 轮询）、O4（任务存储统计）。
4. **后续优化**：O5-O12、P3 列表、补 Docker/并发/代理集成测试及基准测试。


## 处理记录（2026-12-16）

本轮报告中的 P1、P2、P3 问题已全部处理，并补充了回归测试；性能优化 O1-O12 中可在当前架构内安全落地的部分也已实现。

### P1
- **P1-1**：`wrap` 改为先用 `callMu` 原子检查 `shuttingDown`、增加 `activeCalls` 并注册取消函数，再做数据库校验与权限检查；校验后再次检查 `callCtx.Err()`，`Shutdown` 在同一把锁下设置关闭标记并收集全部取消函数；`CancelAllCalls` 只遍历 key map 避免重复取消；角色变更也会调用 `closeUserStreams`。新增 `TestRevocationAfterKeyReadCancelsCallBeforeHandler`、`TestShutdownAfterKeyReadCancelsCallBeforeHandler`、`TestBeginToolCallRejectsAfterShutdown`。

### P2
- **P2-1**：为 `ListDir`/`ReadFile`/`Open`/`Stat`/`OpenDirRoot`/`Preview*`/`Search`/`PrepareDownload`/`OpenTransfer`/`WriteFile*`/`EditFile`/`MoveFile`/`Delete` 及归档、配额扫描统一增加 `lifecycle.RLock`；`Reset` 保持写锁；Docker `Exec` 持读锁到命令结束再释放；新增 `TestResetWaitsForInFlightWorkspaceWrite`。
- **P2-2**：`searchFile` 用 defer 在每次返回前结算 `countingReader.n`，`ErrTooLong` 与提前终止路径同样计入总字节预算；抽取 `searchLimits` 便于测试；新增 `TestSearchLongLinesConsumeByteBudget`。
- **P2-3**：密码修改、登出所有设备、管理员重置密码在 `CloseUserSessions` 失败时返回 500 与 `sessions_closed:false` 的部分成功结构；补充 `s.mgr == nil` 保护；`killSession` 的沙箱元数据缺失不再伪装为 `db.ErrNotFound` 被忽略；新增三个 HTTP 回归测试。
- **P2-4**：`CleanupJobs`/`CleanupJobsForUser`/`cleanupJobs`/`cleanupOrphanJobFiles` 全链路接收并传递 `context.Context`；HTTP handler 传入带 60 秒超时的请求 context，后台 cleaner 使用主 ctx；批次循环与文件删除前检查取消；同步修复 P3-7。
- **P2-5**：`ensureDocker` 重连探测改用独立 5 秒后台 context；`ImageExists` 对请求取消/超时或非 NotFound 错误不写缓存；新增 `TestImageExistsCanceledContextDoesNotCache`。
- **P2-6**：新增 `previewRequestOriginsForRequest`，按 `AT_PUBLIC_URL`、可信代理 `X-Forwarded-Host`/`X-Forwarded-Proto`、请求 Host 的优先级解析并校验 origin；新增 `TestPreviewSiteCSPUsesConfiguredPublicOrigin`、`TestPreviewSiteCSPUsesTrustedForwardedOrigin`。
- **P2-7**：`SetJobFinished` 返回 `(bool, error)`；`finalizeJob` 仅在更新成功且影响行数为 1 时释放存储并更新内存状态；`killJob` 同样检查更新结果；新增 `TestFinalizeJobDoesNotOverwriteKilledStatus`、`TestFinalizeJobKeepsRunningWhenDBUpdateFails`。

### P3
- **P3-1**：`userLifecycleGate` 增加 readers 计数，操作和生命周期释放归零后从 map 删除 gate；新增 `TestUserLifecycleGateMapReleased`。
- **P3-2**：`killLocalPIDUntil` 在 `/proc/<pid>/cmdline` 返回 ENOENT 时立即返回。
- **P3-3**：原子写入在工作区临时文件同生命周期内向私有 runtime 写入 manifest，启动清理按 manifest 删除崩溃残留，保留无 manifest 的用户同名文件；新增 `TestWorkspaceWriteTempManifestCleanup`。
- **P3-4**：`install.sh` 将 `/tmp` 数据目录校验与 `docker compose` 可用性校验移到镜像构建和目录创建之前。
- **P3-5**：`config.Load` 使用 `net/url` 校验 `AT_PUBLIC_URL` 仅允许 http/https、必须有 host、禁止 userinfo/query/fragment 与空白控制字符；新增 `TestLoadValidatesPublicURL`。
- **P3-6**：`closeOrphanSession` 清理超时基于调用方 ctx 创建。
- **P3-7**：随 P2-4 一并修复。
- **P3-8**：更新 README 与 `secure.go` 注释，明确 Docker 仅挂载 `jobs`/`sessions`，并更新站点预览 CSP 描述。
- **P3-9**：新增 `OpenPreviewPath` 单次查找并返回目录标记，预览处理器不再先调用 `PreviewDirExists`；区分 `ErrNotExist`/`ErrNotRegular` 与其他路径错误响应。
- **P3-10**：删除只写字段 `jobStorageReserved` 与重复的 `jobQuotaMu`/`checkJobQuota` 预检，保留启动前快速失败与 `CreateJobLimited` 原子校验。

### 性能优化落地情况
- **O1**：`enforceWorkspaceQuota` 与 `enforceSessionStorageQuota` 使用短 TTL 缓存，接近阈值时强制重扫；移除命令/会话/任务完成路径上的无效缓存失效。
- **O2**：mountinfo 增加 2 秒缓存，删除/移动/归档/清理等破坏性操作强制刷新；`ListDir` 整次目录循环复用同一 mount 表。
- **O3**：`statRuntime` 轮询直接打开 runtime root，避免每 10ms 做完整 runtime 健康检查；`openRuntimeRoot` 打开失败时失效并修复一次。
- **O4**：新增 `ListRunningJobsForUser` 供 `KillUserJobs` 使用；新增 `CountFinishedJobsForUser` 避免每次终结都执行 OFFSET 查询；新增 `jobs(user_id, finished_at)` 部分索引。
- **O5**：local 模式的会话/任务进程探测、终止与 PID 匹配改为 Go 直接读取 `/proc`，不再为每个 PID fork shell/tr/grep。
- **O6**：面板鉴权合并为 `GetSessionUser` 单次 JOIN；MCP 热路径改用不取 hash 的 `GetKeyForCall` 与 `GetUserRoleByID`；审计过期清理改为每批 1000 条循环删除。
- **O7**：dashboard 使用 `CountKeysByUser`；`/api/jobs?include_output=0` 返回摘要并新增 `GET /api/jobs/{id}` 按需取输出；`clientIP` 请求入口计算一次写入 context；`PublicBaseURL` 在 `New` 中预解析；`/healthz` 使用 singleflight 式合并等待。
- **O8**：MCP session owner 维护按 key/user 计数与周期过期清理，容量判断不再全表遍历；`mcpSessionWriter` 已绑定后快速返回；`CancelAllCalls` 去重。
- **O9**：删除用户时 `adminMu` 仅覆盖最后管理员预检与 `DeleteUserAtomic`，慢速进程/会话清理移到锁外。
- **O10**：`sessionOutputParser` 复用 scratch 缓冲；传输读写 deadline 刷新节流为每秒最多一次。
- **O11**：local cgroup 清理在命令路径短暂重试后异步完成有界重试；安装脚本校验顺序已修复。
- **O12**：前端任务轮询使用摘要接口、仅对展开任务按需拉取输出、结果未变化时不重建 DOM、页面隐藏时暂停；401 时清理权限/任务展开/输出/审计/用户缓存；密钥操作仅在当前视图为 keys 时刷新。

未在本轮落地的可选建议：SQLite 多读连接池/异步审计队列、`/api/jobs` 详情行级增量 DOM 更新、前端列表虚拟滚动、entrypoint 单次遍历 chown/chmod、govulncheck CI 缓存、Docker 模式集成测试与基准测试。

### 验证记录
- 静态检查：`gofmt -l .` 无输出；`git diff --check`、`go vet ./...`、`go build ./...`、`node --check web/app.js`、`sh -n deploy/entrypoint.sh`、`bash -n deploy/install.sh` 全部通过。
- 全量 race 测试：`go test -race -count=1 -p 1 ./...` 全部通过（auth 3.506s、config 1.051s、db 8.096s、httpapi 65.501s、iputil 1.011s、mcp 1.179s、perm 1.012s、sandbox 12.505s）。
- 新增测试文件：`internal/sandbox/round22_test.go`、`internal/httpapi/round22_test.go`，并在 `internal/mcp/server_test.go`、`internal/config/config_test.go` 补充用例。
