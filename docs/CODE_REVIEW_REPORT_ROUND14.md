# 代码审查报告 Round 14

- 审查日期：2026-12-13
- 审查对象：`/workspace`，HEAD `a30254c` + 未提交的 Round 13 修复工作区
- 审查范围：全部 Go 源码、测试、Web 面板、部署脚本、Dockerfile、Compose、CI、README
- 审查方式：逐文件阅读、静态检查、定向测试、完整 race 测试
- 本轮是否修改代码：是（处理记录见文末）

## 结论

本轮发现 1 个 P1、5 个 P2、10 个 P3。未发现新的 P0。

P1 是工作区嵌套挂载边界在 `fs_delete`、`fs_move`、`fs_search` 的中间符号链接场景下仍可被绕过。P2 集中在 legacy MCP 会话校验与实际传输读取的 session 来源不一致、local 重置未杀死持久 shell、会话/后台任务不执行工作区配额检查、`fs_search` 正则长度无上限、孤儿会话清理在探测失败时 fail-open。P3 主要是任务日志尾部 NUL 填充、数据库句柄泄漏、审计记录敏感命令、上传错误码、会话绑定来源过宽、部署脚本路径校验不一致、Web 自定义 TTL 回退、条目数上限可被用来 wedge 子系统和 `killSession` 删除 pid 文件过早。

Round 13 的 P0/P1/P2 修复仍通过本轮 race 测试。`govulncheck` 本轮未重复运行（环境可用内存不足，且本轮未改依赖）；Round 13 复扫结果仅剩 `GO-2026-7067`，无修复版本。

## P1

### P1-1 `fs_delete` / `fs_move` / `fs_search` 可通过中间符号链接绕过嵌套挂载边界

位置：

- `internal/sandbox/files.go:490-513`：`MoveFile` 对 `srcName`、`dstName` 做挂载检查。
- `internal/sandbox/files.go:548-589`：`DeleteContext` 直接进入 `removeAllContext`，未调用 `ensureMountBoundary`。
- `internal/sandbox/search.go:56-64`：`Search` 手工调用 `mountWithinCanonical`。
- `internal/sandbox/mounts.go:130-153`：`mountWithinCanonical` 只做 `filepath.Clean`，要求调用方传入已经解析过符号链接的 target。
- `internal/sandbox/files.go:71-81`：`ensureMountBoundary` 才是会通过 `canonicalMountPath` 解析符号链接的版本。
- `internal/sandbox/files.go:580-605`：递归删除使用未解析的 `filepath.Join(canonicalRoot, name)` 做边界检查。

触发条件：

工作区内存在嵌套 bind mount，例如 `/data/workspace/secret`。拥有 `exec` 或文件权限的用户在工作区创建相对符号链接：

```text
link -> secret
```

然后调用：

```text
fs_delete  path=link/file
fs_move    source=link/file destination=out
fs_search  path=link/sub pattern=...
```

`normalizeRel` 只做词法清理，允许中间符号链接。`root.Lstat("link/file")` 会跟随中间的 `link`，实际访问 `/data/workspace/secret/file`；但挂载检查使用 `/data/workspace/link/file`，与 mountinfo 中的 `/data/workspace/secret` 不匹配。`mountWithinCanonical` 不会解析符号链接，`sameDevice` 对同文件系统的 bind mount 也无法识别。

影响：

- `fs_delete` 可以递归删除嵌套挂载中的文件。
- `fs_move` 可以把嵌套挂载中的文件移出，或把文件移入嵌套挂载。
- `fs_search` 可以读取嵌套挂载中的内容。
- 这会破坏“工作区不能跨越嵌套挂载”的边界，可能导致宿主敏感目录被读取、移动或删除。

修复建议：

1. 在 `DeleteContext`、`MoveFile` 的 `srcName`/`dstName`、`Search` 的 `name` 入口统一调用 `ensureMountBoundary`，或在边界检查前调用 `canonicalMountPath(filepath.Join(canonicalRoot, name))`。
2. `removeAllContextMountsCanonical` 对初始 `name` 也使用解析后的 target；递归子项没有中间符号链接时可以继续使用快速路径。
3. 增加回归测试：工作区中创建嵌套 bind mount，再创建指向它的相对符号链接，验证 `Delete`、`MoveFile`、`Search` 都返回 `ErrCrossDevice`。
4. 保留现有 `ensureMountBoundary` 对“目标位于挂载内”和“目标内部包含挂载”两类情况的检查。

## P2

### P2-1 legacy MCP `/message` 的会话校验来源与实际消息处理来源不一致

位置：

- `internal/httpapi/server.go:669-680`：`mcpSessionID` 优先读取 `Mcp-Session-Id` 请求头，其次读取 query。
- `internal/httpapi/server.go:652-666`：`mcpSessionGuard` 使用上述结果校验 key 所有权。
- `internal/httpapi/server.go:382-384`：`/message`、`/messages` 路由挂载 `mcpSessionGuard`。
- mcp-go v1.7.0 `server/sse.go:717`：legacy `MessageHandler` 只读取 query `sessionId`。

触发条件：

攻击者拥有任意有效 MCP key，并知道另一个用户/密钥的 legacy SSE session ID。向 `/message?sessionId=<victim>` 发送 POST，同时附带：

```text
Mcp-Session-Id: <attacker session>
```

`mcpSessionGuard` 校验攻击者自己的 session 通过；`mcp.MessageHandler` 忽略该头，按 query 把消息投递到 victim 的 SSE session。

影响：

消息会在 victim 的 SSE session 上下文中处理，使用 victim key 的权限和工具集。session ID 是 UUIDv4，猜测难度高，但它可能通过客户端日志、代理访问日志或调试信息泄漏；一旦泄漏，就形成跨 key 的权限提升。这是 key 隔离边界的破坏。

修复建议：

1. 对 `/message`、`/messages` 路径优先使用 query `sessionId` 校验；如果请求头和 query 同时存在且不一致，直接拒绝。
2. 在进入 `mcpSessionGuard` 前先执行 `normalizeLegacySession`，确保 guard 和 mcp-go 读取同一个字段。
3. 增加测试：两个 key 各自建立 SSE session，用 header 指向 A、query 指向 B，请求必须被拒绝。

### P2-2 local 重置不会杀死持久 shell，host 模式下会留下孤儿进程

位置：

- `internal/sandbox/local.go:535-565`：`killLocalProcesses` 遍历 `sessions/*/shell.pid` 和 `keep.pid`。
- `internal/sandbox/local.go:655-667`：`killLocalPID` 只检查 `/proc/<pid>/cmdline` 是否包含 marker。
- `internal/sandbox/session.go:783-788`：持久 shell 通过 `setsid sh -c 'exec sh < "$0/in" ...'` 启动，`exec` 后 cmdline 只有 `sh`。
- `internal/sandbox/local.go:572-582`：`killLocalUserProcesses` 仅在 `AT_LOCAL_CONTAINER=1` 且 PID 1 为 tini 时执行。

触发条件：

local 模式直接运行在隔离主机上（`AT_LOCAL_ALLOW_HOST=1`，没有容器 UID 清理），创建持久会话后执行重置或清空工作区。`keep.pid` 进程的 cmdline 含 `sessions/<id>`，会被杀死；`shell.pid` 对应的 shell 在 `exec sh` 后 cmdline 不含 marker，`killLocalPID` 直接返回。

影响：

- 重置不会终止持久 shell 及其子进程。
- 带 `wipe=true` 的重置可能在清理后仍被旧进程继续写入工作区。
- 进程、PID 和 FIFO 文件句柄泄漏，重置语义与 README 描述不一致。
- 官方容器镜像中 `killLocalUserProcesses` 会按 sandbox UID 清理，问题主要影响 host 模式和 UID 清理不可用场景。

修复建议：

1. 复用 `session.killSession` 的身份校验逻辑，检查 `/proc/<pid>/fd/0` 是否指向 `sessions/<id>/in`，而不只检查 cmdline。
2. 或让 `killLocalProcesses` 对 session 调用 `killSession`，由后者处理 shell/keep 两种进程。
3. 增加测试：启动 local 持久 shell，执行 `Reset`，验证 shell 和后台子进程都不再存活。

### P2-3 持久会话和后台任务不执行工作区配额检查

位置：

- `internal/sandbox/exec.go:94`、`internal/sandbox/exec.go:197`：只有 `Exec` 在命令结束后调用 `enforceWorkspaceQuota`。
- `internal/sandbox/session.go:525-558`：会话命令完成、超限或超时后直接返回，没有 `invalidateWorkspaceUsage` 或 `enforceWorkspaceQuota`。
- `internal/sandbox/session.go:570-580`：会话超时路径同样不检查配额。
- `internal/sandbox/jobs.go:418-465`：后台任务被标记为 finished/failed 时只释放存储配额，不检查工作区配额。

触发条件：

使用 `exec` 工具并传入 `session_id`，或使用 `exec_background`，在命令中写入大量文件，使工作区超过 `AT_WORKSPACE_QUOTA`。这些路径不会触发 `Exec` 的结束检查。

影响：

- 工作区可以超过配置配额而不返回错误。
- 持久会话可以持续写入，直到容器或宿主磁盘耗尽。
- 配额缓存不会失效，后续 API 写入可能基于过期用量继续放行。
- README 中“命令写入在结束后检查”的承诺只对非会话 `exec` 成立。

修复建议：

1. 会话命令完成、超限、超时和错误返回前，调用 `m.invalidateWorkspaceUsage()`；在正常完成路径调用 `m.enforceWorkspaceQuota()`。
2. 后台任务进入 terminal 状态时执行一次工作区配额检查；超限可将任务标记为 failed 或在 `JobView` 中报告配额错误。
3. 增加测试：在 session 和 background job 中写入超过配额的文件，验证返回配额错误并刷新缓存。

### P2-4 `fs_search` 正则长度无上限，可造成控制进程内存/CPU 耗尽

位置：

- `internal/mcp/tools.go:323-332`：`pattern` 直接来自 MCP 参数，没有长度限制。
- `internal/sandbox/search.go:36-46`：直接对用户 pattern 执行 `regexp.Compile`。
- `internal/mcp/server.go:60-66`：MCP 请求体上限为 16 MiB。
- `internal/mcp/server.go:63-65`：文件工具并发上限为全局 8、每用户 4。

触发条件：

拥有 `fs_read` 权限的密钥发送一个接近 16 MiB 的正则表达式，或多个并发请求。`regexp.Compile` 需要解析并构建语法树，超大 pattern 会分配大量内存并消耗 CPU。

影响：

- 控制进程可能 OOM 或被长时间占用。
- 并发 4 到 8 个请求可以放大影响。
- 即使正则匹配本身是线性的，编译阶段仍然没有上限。

修复建议：

1. 在 `handleFSSearch` 或 `Search` 中限制 `pattern` 长度，例如 4 KiB；`glob` 限制 1 KiB。
2. 对超过限制的请求返回明确的工具错误，不进入 `regexp.Compile`。
3. 增加测试：超长 pattern 被拒绝，正常 pattern 仍可搜索。
4. `fs_edit` 的 `old_string`/`new_string` 也建议设置合理长度上限，避免超大字符串在 `strings.Count`/`ReplaceAll` 中消耗 CPU。

### P2-5 孤儿会话清理在探测失败时 fail-open，可能删除仍然存活的会话

位置：

- `internal/sandbox/session.go:910-943`：`sessionProcessAlive` 在 `GetSandbox` 失败、`execRaw` 失败或退出码非 0 时直接返回 `false`。
- `internal/sandbox/session.go:1016-1025`：`CleanupOrphanSessions` 收到 `false` 后调用 `killSession` 并删除会话目录和 owner。
- `internal/sandbox/session.go:1148-1186`：`killSession` 在 `execRaw` 出错时也继续删除 pid 文件。

触发条件：

控制进程重启后，内存中没有会话记录；会话目录修改时间超过 24 小时；此时 Docker/容器执行出现瞬时错误（例如 Docker 暂时不可用、exec 创建失败、容器 inspect 失败）。`sessionProcessAlive` 把“无法确认”当成“已经死亡”。

影响：

- 仍然存活的 shell 的控制文件会被删除，shell 变成孤儿。
- 会话 owner 被删除，用户无法再访问该会话。
- 与代码其他位置“无法确认时 fail-closed”的策略不一致。

修复建议：

1. 将 `sessionProcessAlive` 改为返回 `(alive bool, err error)`；任何探测错误都跳过删除，保留到下一轮。
2. `killSession` 返回错误；只有 kill 成功或明确进程不存在时才删除 pid 文件和目录。
3. 增加测试：注入 `execRaw` 错误，验证清理不会删除会话目录。

## P3

### P3-1 `readTailFile` 在文件缩短时返回带 NUL 填充的输出

位置：`internal/sandbox/jobs.go:994-1013`。

`buf := make([]byte, size-offset)` 后使用 `io.ReadFull`；如果读取期间文件被截断，`ReadFull` 返回 `ErrUnexpectedEOF`，但函数仍返回完整的 `buf`，后半部分是零字节。任务输出可能包含 NUL，前端显示异常。

修复：保存 `ReadFull` 的 `n`，返回 `string(buf[:n])`；文件增长时仍只返回快照大小。

### P3-2 数据库打开后检测到 sidecar 符号链接时未关闭 `sql.DB`

位置：`internal/db/db.go:63-67`。

预检查之后、`sql.Open`/`Ping` 之后再次发现 `path-wal` 或 `path-shm` 是符号链接时，直接 `return nil, err`，没有调用 `sqlDB.Close()`。攻击者需要在数据库目录写入符号链接；该目录通常不可写，但这是一次文件描述符泄漏。

修复：返回前关闭 `sqlDB`。

### P3-3 审计日志记录命令、代码和文件内容的前 120 字节

位置：`internal/mcp/server.go:397-423`。

`auditSummary` 对 `command`、`code`、`content`、`old_string`、`new_string` 保留前 120 字节。命令中可能包含 token、密码、私有 URL；审计日志保留 30 天并可由管理员查看。

修复：对敏感字段只记录长度、哈希或固定占位符；至少对 `command`/`code` 做脱敏，不要记录原始前缀。

### P3-4 上传配额错误被映射为 400 而不是 413

位置：`internal/httpapi/handlers_transfer.go:214-224`。

代码用 `strings.Contains(err.Error(), "exceeds")` 判断大小错误；工作区配额错误文本是 `workspace quota exceeded`，不包含 `exceeds`，因此返回 400 `upload failed`，而不是 413。

修复：在 sandbox 包定义 `ErrQuotaExceeded` 等 sentinel，用 `errors.Is` 判断；不要依赖错误字符串。

### P3-5 `mcpSessionWriter` 从任意响应字节中提取 session ID

位置：`internal/httpapi/server.go:792-808`。

`captureSessionFromBytes` 在响应体的任意位置查找 `sessionId=`/`session_id=`。工具输出、错误消息或用户文件内容都可能包含该字符串，导致把伪造的 session ID 绑定到当前 key，占用 `maxMCPBoundSessions`/per-key 配额。

修复：只解析 SSE endpoint 事件或响应头；对提取的 ID 增加格式和长度校验；不要扫描普通工具输出。

### P3-6 `deploy/install.sh` 与 entrypoint 的用户主目录校验不一致

位置：

- `deploy/install.sh:16-29`：只拒绝 `/home` 本身，不拒绝 `/home/alice`。
- `deploy/entrypoint.sh:75-82`：拒绝 `/home/<user>` 一级目录。

触发条件：设置 `AT_DATA_HOST=/home/alice`。install.sh 通过，容器启动时 entrypoint 失败，部署中断。

修复：install.sh 增加与 entrypoint 相同的 `/home/*` 一级目录检查；或把路径校验抽成共享脚本。

### P3-7 Web 设置页无法表示自定义 `access_max_ttl`，保存时会重置为 1 分钟

位置：

- `web/app.js:1101-1109`：TTL 下拉框只包含 1m、5m、15m、1h、6h、24h。
- `web/app.js:1144`：直接渲染这些选项。
- `web/app.js:1165-1171`：保存时提交下拉框当前值。

如果管理员通过 API 设置 `access_max_ttl=2h` 或其他合法自定义值，页面加载时没有匹配选项，浏览器默认选中第一个 `1m0s`；之后保存任意设置会把 TTL 改成 1 分钟。

修复：当 `d.access.max_ttl` 不在预设列表中时，动态添加一个“当前值”选项并选中；或在保存时保留未修改的原始值。

### P3-8 条目数上限可被用来 wedge 任务、工作区配额和 local 启动

位置：

- `internal/sandbox/jobs.go:196-198`：`jobsStorageUsage` 超过 `maxRuntimeScanEntries` 直接返回错误。
- `internal/sandbox/jobs.go:906-909`：`cleanupOrphanJobFiles` 同样在超限时返回错误，导致清理无法继续。
- `internal/sandbox/files.go:250-252`：`WorkspaceUsage` 超过 200000 条目返回错误。
- `internal/sandbox/local.go:410-412`：`prepareLocalDirs` 超过 200000 条目返回错误。

触发条件：

拥有 `exec` 的用户在 runtime `jobs` 目录创建大量“看起来合法”的 job 文件（合法 ID + `.sh/.log/.exit/.pid`），或在工作区创建超过 200000 个空文件。`jobsStorageUsage` 不会删除合法文件名，`cleanupOrphanJobFiles` 在达到扫描上限前就返回，导致后台任务持续失败。工作区超过 200000 条目后，`Exec` 的结束配额检查会报错，API 写入也会失败；local 重启时 `prepareLocalDirs` 直接失败。

修复：

1. 将扫描上限视为“截断”而不是硬错误，继续执行清理/配额检查。
2. 增加按用户/全局的文件数量配额，或在超限时优先删除无数据库行的文件。
3. `prepareLocalDirs` 超限时至少完成已扫描部分的 chown，或记录警告后继续启动。

### P3-9 `killSession` 在 kill 失败时仍删除 pid 文件

位置：`internal/sandbox/session.go:1168-1186`。

`execRaw` 的错误被忽略，随后无条件 `removeRuntime` 删除 `shell.pid`/`keep.pid`。如果 Docker 瞬时失败，进程仍然存活，但 pid 文件消失，后续无法通过 pid 再定位和终止。

修复：检查 `execRaw` 错误；只有 kill 成功或明确进程不存在时才删除 pid 文件；失败时保留文件供重试。

### P3-10 `preview_site` 的每个静态资源都占用传输限流和并发槽

位置：

- `internal/httpapi/server.go:363-368`：`preview-site` 路由经过 `downloadGuard` 和 `transferGuard`。
- `internal/httpapi/server.go:89`：全局传输流上限 24。
- `internal/httpapi/server.go:107`：传输限流 600 次/分钟/IP。

静态站点通常一次加载多个 CSS/JS/图片；多标签页或刷新可能超过 600 次/分钟，导致 429。`downloadGuard` 还会把每个资源计入并发下载槽。

修复：为 `preview-site` 静态资源使用独立的、更高的限流桶，或只对目录归档/大文件下载使用传输限流；静态资源可增加缓存头。

## 验证结果

本轮执行：

```text
gofmt -l .
git diff --check
go vet ./...
go test -count=1 ./internal/sandbox ./internal/httpapi ./internal/db ./internal/mcp ./internal/config ./internal/auth ./internal/iputil ./internal/perm
go test -race -count=1 -p 1 ./...
```

结果：

- `gofmt -l .`：无输出。
- `git diff --check`：通过。
- `go vet ./...`：通过。
- 定向测试：全部 `ok`。
- `go test -race -count=1 -p 1 ./...`：全部包 `ok`。
- `govulncheck`：本轮未重复运行；Round 13 复扫仅剩 `GO-2026-7067`，无修复版本。

## 建议处理顺序

1. 先修复 P1-1，把 `DeleteContext`、`MoveFile`、`Search` 接入 `ensureMountBoundary`，并补嵌套挂载 + 中间符号链接回归测试。
2. 修复 P2-1，统一 legacy `/message` 的 session ID 来源，避免 header/query 交叉。
3. 修复 P2-2、P2-3、P2-5，分别处理 local 重置残留、会话/后台配额和清理 fail-open。
4. 修复 P2-4，限制 `fs_search` pattern/glob 长度。
5. 按 P3 顺序处理日志、数据库句柄、审计脱敏、错误码、session 绑定、部署/前端一致性和条目数上限。

## 处理记录（2026-12-13）

本轮已按 P1 → P2 → P3 顺序处理全部问题，未改变单沙箱共享模型。

- P1-1：新增 `canonicalEntryPath` / `mountBoundaryTarget`，先解析中间符号链接再检查嵌套挂载；`DeleteContext`、`MoveFile`、`Search` 统一使用解析后的目标路径。新增 `TestMountBoundaryTargetResolvesIntermediateSymlink`。
- P2-1：`mcpSessionID` 对 legacy `/message`、`/messages` 先归一化 query，并在 header 与 query 不一致时返回 400；新增 `TestLegacyMessageRejectsConflictingSessionIDs`。
- P2-2：`killLocalPID` 在 cmdline 不匹配时检查 `/proc/<pid>/fd/0` 是否指向会话 `in`，local 重置可以终止 `exec sh` 后的持久 shell；新增 `TestKillLocalPIDMatchesSessionStdin`。
- P2-3：`ExecSession` 在返回前失效工作区用量缓存，正常完成时执行配额检查；后台任务进入 terminal 状态时通过 `finalizeJob` 检查配额并可将超限任务标记为 failed。新增会话和后台任务配额测试。
- P2-4：`Search` 限制 pattern 为 4 KiB、glob 为 1 KiB；新增 `TestSearchRejectsOversizedPattern`。
- P2-5：`sessionProcessAlive` 改为返回 `(bool, error)`，探测错误时跳过删除；`killSession` 返回错误，清理和关闭路径只在 kill 成功时删除 pid 文件/目录。新增 `TestCleanupOrphanSessionsSkipsProbeErrors`。
- P3-1：`readTailFile` 使用 `io.ReadFull` 实际读取长度，文件缩短时不再返回 NUL 填充。
- P3-2：数据库 sidecar 符号链接检测失败时关闭 `sql.DB`。
- P3-3：审计摘要对 `command`、`code`、`content`、`old_string`、`new_string` 统一记录 `<redacted>`，不再保留原始前缀；新增 `TestAuditSummaryRedactsSensitiveFields`。
- P3-4：新增 `ErrQuotaExceeded`，上传路径用 `errors.Is` 识别配额和文件大小错误并返回 413。
- P3-5：`mcpSessionWriter` 只解析 SSE endpoint 的 `data:` 行，并校验 session ID 格式；新增 `TestMCPSessionWriterIgnoresToolOutput`。
- P3-6：`deploy/install.sh` 增加 `/home/<user>` 一级目录拒绝逻辑，与 entrypoint 保持一致。
- P3-7：设置页在自定义 `access_max_ttl` 不在预设列表时动态添加“当前”选项。
- P3-8：`jobsStorageUsage`、`cleanupOrphanJobFiles`、`WorkspaceUsage`、`prepareLocalDirs` 达到扫描上限时截断扫描并继续，不再返回硬错误。
- P3-9：`killSession` 检查 `execRaw` 错误和探测退出码；无法确认进程时保留 pid 文件供重试。
- P3-10：`preview-site` 改用独立的 `previewGuard`，提供 6000 次/分钟限流、64 个全局并发槽和每 IP 16 个并发槽，不再占用下载限流和 24 个传输槽。

验证：

- `gofmt -l .`：无输出。
- `git diff --check`：通过。
- `go vet ./...`：通过。
- `go test -count=1 ./internal/sandbox ./internal/httpapi ./internal/mcp ./internal/db`：全部 `ok`。
- `go test -race -count=1 -p 1 ./...`：全部包 `ok`。
- `govulncheck` 本轮仍未重跑，依赖未变化；Round 13 复扫仅剩 `GO-2026-7067`。
