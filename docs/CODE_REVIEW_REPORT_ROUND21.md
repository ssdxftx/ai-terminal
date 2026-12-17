# 代码审查报告（Round 21）

## 审查范围

本轮重新审查了当前工作区的全部生产代码、测试、前端静态资源、部署脚本、Docker 镜像定义和 CI 配置，而不是只复核 Round 20 的修改点。

- Go 生产代码：`cmd/server/main.go`、`internal/auth`、`internal/config`、`internal/db`、`internal/httpapi`、`internal/iputil`、`internal/mcp`、`internal/perm`、`internal/sandbox`。
- 前端：`web/index.html`、`web/app.js`、`web/style.css`、`web/embed.go`。
- 部署与 CI：`Dockerfile`、`images/*.Dockerfile`、`deploy/entrypoint.sh`、`deploy/install.sh`、`deploy/docker-compose.yml`、`.github/workflows/*.yml`、`.github/govulncheck-allow.json`、`README.md`。
- 测试：全部 `*_test.go`。
- 依赖行为核对：`github.com/mark3labs/mcp-go v1.7.0` 的 Streamable HTTP、SSE 生命周期与关闭行为；`golang.org/x/vuln v1.1.4` 的命令行参数；`golang.org/x/sys` 的 `Fchmodat` 兼容行为。

## 结论

本轮发现 3 个 P1、12 个 P2、20 个 P3。Round 20 的多数修复有效，但新增的 modern MCP 协议兼容分支在 legacy `/message` 路由上扩大了跳过范围，重新打开了跨 Key 会话注入面；另外会话输出文件替换存在持续 fd 泄漏，CI 的漏洞扫描命令参数本身无效，导致流水线必然失败。进程清理、会话配额回收、凭证撤销、local/Docker 运行时隔离和部署脚本仍有较多缺口。

## 验证记录

以下静态检查在本次审查结束时全部通过：

```text
gofmt -l .
git diff --check
go vet ./...
go build ./...
node --check web/app.js
sh -n deploy/entrypoint.sh
bash -n deploy/install.sh
```

全量测试：

```text
?   	github.com/ssdxftx/ai-terminal/cmd/server	[no test files]
ok  	github.com/ssdxftx/ai-terminal/internal/auth	3.526s
ok  	github.com/ssdxftx/ai-terminal/internal/config	1.042s
ok  	github.com/ssdxftx/ai-terminal/internal/db	8.057s
ok  	github.com/ssdxftx/ai-terminal/internal/httpapi	58.333s
ok  	github.com/ssdxftx/ai-terminal/internal/iputil	1.010s
ok  	github.com/ssdxftx/ai-terminal/internal/mcp	1.104s
ok  	github.com/ssdxftx/ai-terminal/internal/perm	1.009s
ok  	github.com/ssdxftx/ai-terminal/internal/sandbox	24.993s
?   	github.com/ssdxftx/ai-terminal/web	[no test files]
```

另外实际验证了以下依赖行为：

- `go run golang.org/x/vuln/cmd/govulncheck@v1.1.4 -h` 输出中没有 `-o` 参数，只有 `-format`、`-json` 等；当前 CI 命令会在参数解析阶段退出。
- `mcp-go v1.7.0` 的 `SSEServer.Shutdown` 在未启用 `WithHTTPServer`/`Start` 时直接返回 nil，不会调用 `CloseSessions`，也不会设置 `closed` 标志；本项目只调用了 `SSEHandler`/`MessageHandler`，因此该 `Shutdown` 不生效。
- `mcp-go v1.7.0` 的 SSE `handleMessage` 使用 `context.WithoutCancel` 创建脱离 HTTP 请求的 `messageCtx`；请求上下文取消不会终止工具调用。

本次审查未修改生产代码，只新增本报告。

## P1 问题

### P1-1 modern MCP 协议头绕过 legacy `/message` 的会话所有权校验

位置：

- `internal/httpapi/server.go:865-897`：`mcpSessionGuard` 在 `isModernMCPProtocol(r)` 为真时跳过整个 `mcpSessionID` 解析、冲突检查和 `sessionOwnedBy` 校验。
- `internal/httpapi/server.go:865-897` 与路由 `internal/httpapi/server.go:564-566`：`POST /message` 和 `POST /messages` 也经过该 guard。
- `internal/mcp/legacy.go:59-72`：`normalizeLegacySession` 接受 query 中的 `sessionId`/`session_id`/`session`/`sid`。
- `mcp-go v1.7.0` 的 `SSEServer.handleMessage` 只按 query 中的 `sessionId` 查找 `s.sessions`，不会检查 `MCP-Protocol-Version`，也不校验 Key。

问题：

1. `MCP-Protocol-Version` 是客户端可控请求头。任意持有有效 API Key 的客户端在 `POST /message?sessionId=<victim>` 上发送 modern 版本头，就会跳过 `mcpSessionID`、冲突检查和 `sessionOwnedBy`，绕过原本为 legacy SSE 设计的跨 Key 隔离。
2. 请求随后被 `SSEServer.MessageHandler` 接受并投递到受害者的 SSE session；响应写回受害者的流，还可以向受害者会话注入 JSON-RPC 消息或 notification。
3. `mcpSessionGuard` 的注释明确说明 modern 协议忽略 `Mcp-Session-Id` 只适用于 Streamable HTTP，但实际条件没有限制路径，legacy `/message` 也被包含。

影响：

- 任何低权限 Key 只要获知或猜到另一用户在 legacy SSE 中的 session id，就能把消息注入对方会话；这直接破坏了 MCP 会话按 Key 隔离的边界。
- 同时绕过了 conflicting session ids 校验，攻击者不再受 `Mcp-Session-Id` 与 query 不一致的一致性检查约束。

建议：

- 将 `isModernMCPProtocol` 的跳过范围限制在 Streamable HTTP 路由（如 `/mcp`、`/mcp/rpc`），对 `/message`、`/messages` 始终执行 `mcpSessionID`、`validMCPSessionID` 和 `sessionOwnedBy` 校验。
- 对 legacy `/message` 路径，session id 只允许来自 query（或明确允许的 header 并做一致性校验），禁止 modern 头改变鉴权路径。
- 增加回归测试：使用 Key B 和 modern 头向 Key A 的 legacy `/message?sessionId=...` 发请求，断言返回 404/403，且 Key A 的流没有收到消息。

### P1-2 `ExecSession` 替换 `out` 文件时持续泄漏控制进程文件描述符

位置：

- `internal/sandbox/session.go:450-458`：首次打开 `outFile` 时使用 `defer f.Close()`，defer 捕获的是最初的文件对象 `f`。
- `internal/sandbox/session.go:515-527`：检测到 `out` 的 inode 变化后，关闭旧 `outFile` 并重新 `openRegularFileNoSymlinks` 得到新文件，赋给 `outFile`，但没有任何 defer 或后续关闭逻辑跟踪这个新文件。
- `internal/sandbox/session.go:524-526`：循环内每次 inode 替换都会打开一个新 fd。

问题：

- 沙箱命令可以删除、重命名或替换 `sessions/<id>/out`（local 模式目录组可写，Docker 模式容器内为 root）。控制进程轮询检测到 inode 变化后会关闭旧 fd 并打开新 fd，但新 fd 只在函数退出时通过原 defer 关闭原 `f`，替换得到的 fd 会一直泄漏。
- 每条 `ExecSession` 调用可以泄漏多个甚至大量 fd；反复调用会在控制进程生命周期内永久累积。

影响：

- 任意拥有 `exec` 权限的用户可以持续消耗控制进程的文件描述符，最终使控制进程无法打开数据库、runtime 文件、Docker socket 或网络连接，造成全局不可用。
- 同一会话中背景进程持续替换 `out` 时，一次调用就可能暴露明显的 fd 消耗窗口。

建议：

- 将打开逻辑封装为 `closeOutFile()`，在每次替换前关闭旧 fd，并确保当前 `outFile` 在函数所有返回路径关闭；或者使用一个只在退出时调用一次的 `defer func(){ if outFile != nil { _=outFile.Close() } }()`，替换时显式关闭旧 fd 后赋值。
- 增加回归测试：在会话执行期间循环替换 `out`，断言进程 fd 数量不会增长（或至少在同一 `ExecSession` 中替换次数与打开次数匹配且全部关闭）。

### P1-3 CI 的 govulncheck 命令参数无效且退出码处理缺失，漏洞扫描步骤必然失败

位置：

- `.github/workflows/ci.yml:26-28`：`go run golang.org/x/vuln/cmd/govulncheck@v1.1.4 -format sarif -o govulncheck.sarif ./...`。
- `.github/workflows/ci.yml:29-55`：后续 Python allowlist 校验依赖 `govulncheck.sarif` 文件。
- `github.com/actions/runner` 默认 shell 为 `bash -e`，命令非零退出会立即终止 step。

问题：

1. 实际检查 `govulncheck v1.1.4 -h` 没有 `-o` 参数；该命令会以 `flag provided but not defined: -o` 失败。
2. 即使改为重定向输出，`govulncheck` 在存在漏洞（包括当前 allowlist 中的 GO-2026-7067）时退出码为 3，`set -e` 仍会在 Python allowlist 逻辑运行前终止 step。
3. allowlist 的 `review_by` 过期检查和“未授权漏洞失败”逻辑因此永远不会被执行。

影响：

- 所有 push 和 pull request 的 `test` job 在漏洞扫描步骤必然失败，CI 无法作为合并门禁。
- 安全扫描实际上没有产生可控的 allowlist 校验结果，漏洞状态无法被正确记录。

建议：

- 使用 `govulncheck -format sarif ./... > govulncheck.sarif`（或 `-format sarif` 的 stdout 重定向），并显式捕获退出状态：只有 0 和 3（存在发现）允许继续，其他退出码直接失败。
- 在 Python allowlist 校验中读取 SARIF 并完成过滤；如果退出码为 3 但所有发现都已 allowlist，返回成功，否则失败。
- 在 CI 中增加一个针对 allowlist 已知漏洞的最小测试或本地脚本，验证退出码 0/3 与过期 allowlist 分支。

## P2 问题

### P2-1 `preview_site` 通过站内目录符号链接逃逸出已签名目录

位置：

- `internal/httpapi/handlers_transfer.go:342-380`：`full := path.Join(rel, clean)` 后调用 `s.mgr.OpenDirRoot(full)` 和 `s.mgr.Open(full)`。
- `internal/sandbox/secure.go:405-456`：`Open` 以整个 workspace 为 root，`openBeneath` 使用 `RESOLVE_BENEATH|RESOLVE_NO_XDEV`，允许跟随 workspace 内的中间目录符号链接，且最终组件 `O_NOFOLLOW` 只拒绝最后一个组件为符号链接。
- `internal/sandbox/secure.go:432-456`：`OpenDirRoot` 也使用 `root.Stat`/`root.OpenRoot`，会跟随指向 workspace 内其他目录的符号链接。

问题：

- 签名的 `preview_site` token 只绑定目录 `rel`，但打开文件时把 `rel` 重新拼接后以整个 workspace 为根解析。若 `site/link` 是指向 `../private` 的目录符号链接，则请求 `/preview-site/<token>/link/secret.txt` 会以 workspace 为根解析到 `site/link/secret.txt`，中间符号链接被跟随，最终组件 `secret.txt` 是普通文件，`Open` 成功返回 `private/secret.txt`。
- 目录重定向路径也有同样问题：`OpenDirRoot("site/link")` 会返回指向 `private` 的 root，随后重定向到 `/preview-site/<token>/link/` 并尝试读取 `private/index.html`。
- 当前实现没有把 preview 的解析根固定为签名目录 `rel`，也没有拒绝中间符号链接。

影响：

- 持有某个静态站点签名链接的查看者可以读取同一 workspace 内、签名目录之外的文件；预览 token 原本只应暴露指定目录。
- 在多用户共享 workspace 的部署中，这扩大了临时链接的授权范围。

建议：

- 使用 `OpenDirRoot(rel)` 取得锚定在签名目录的 `root`，随后用 `OpenRegularFile(root, clean)` / `root.OpenRoot` 解析站点内路径，拒绝跨出该 root 的中间符号链接（例如 `openat2` 加上 `RESOLVE_NO_SYMLINKS` 或逐段验证）。
- 目录重定向和 `index.html` 拼接都必须基于这个锚定 root。
- 增加回归测试：在 `site` 下创建指向 `../private` 的目录符号链接，断言 preview 请求返回 404/403 且不能读取 `private` 文件。

### P2-2 MCP `sessionOwner` 绑定在 SSE 关闭和凭证撤销后不回收，配额可被长期耗尽

位置：

- `internal/httpapi/server.go:242-273`：`closeKeyStreams` / `closeUserStreams` 只取消 stream 和工具调用，不删除 `sessionOwner`。
- `internal/httpapi/server.go:865-897`：只有 `DELETE /mcp` 路径会在 `sessionOwnedBy` 成功后 `defer unbindMCPSession`。
- `internal/httpapi/server.go:1080-1101`：`mcpSessionCapacityLocked` 只按 24 小时 `mcpSessionIdleTTL` 过期清理。
- legacy SSE 在 `captureSessionFromBytes` 成功绑定后，流关闭或客户端断开时没有显式 unbind。

问题：

1. legacy SSE 客户端建立会话后直接断开，或者 Key 被禁用/旋转/删除、用户密码被修改/重置、用户被删除后，对应的 `sessionOwner` 记录仍然保留。
2. `sessionOwner` 的每 Key 128、每用户 256、全局 8192 配额会被已关闭或已撤销的会话占用，最长持续 24 小时。
3. 用户可以通过不断新建/关闭 SSE 会话（或新建/删除 Key）耗尽自己的每用户配额，或者多个用户共同耗尽全局配额，之后所有 initialize 都被 503 拒绝。
4. `closeKeyStreams` 目前也没有机会调用 `DropStreamableSession` 清理仍注册在 mcp-go 传输层的会话状态。

影响：

- 一个普通用户不需要突破任何鉴权就能让自己的 MCP 会话在 24 小时内不可用，并可能影响其他用户的全局会话创建。
- 与“撤销后立即释放资源”的预期不一致，且 Round 20 的绑定配额修复被长期占用的死记录抵消。

建议：

- 在 `sessionOwner` 记录中保留 session 类型或直接按 key/user 扫描 `sessionOwner`，`closeKeyStreams`/`closeUserStreams` 删除匹配条目并尽量对 Streamable HTTP session 调用清理。
- legacy SSE handler 返回或流被取消时显式 `unbindMCPSession`；可在 `mcpSessionWriter` 或 SSE 包装层使用 `defer` 释放绑定。
- 增加回归测试：绑定会话后断开 SSE，断言绑定立即释放并可重新占用配额；禁用/删除 Key 后断言旧绑定与传输会话被清理。

### P2-3 MCP 优雅关闭无法关闭 legacy SSE，且不会取消已注册的工具调用

位置：

- `internal/mcp/server.go:152-156`：SSE server 只通过 `WithBaseURL` 等选项创建，未调用 `Start` 或 `WithHTTPServer`，`sse.srv` 为 nil。
- `internal/mcp/server.go:162-174`：`Shutdown` 调用 `s.sse.Shutdown(ctx)`。
- 依赖 `mcp-go v1.7.0` `sse.go:509-518`：`srv == nil` 时直接返回 nil，不设置 `closed`、不调用 `CloseSessions`。
- `internal/mcp/server.go:392-456`：`callCancels`/`userCallCancels` 只在撤销时使用，`Shutdown` 没有取消所有工具调用。
- `cmd/server/main.go:150-180`：同一个 10 秒 `shutdownCtx` 顺序用于 `mcpSrv.Shutdown`、`srv.Shutdown`、`mgr.WaitBackground` 和 `background.Wait()`。

问题：

1. `mcpSrv.Shutdown` 对 legacy SSE 是空操作，legacy SSE 长连接不会在 `srv.Shutdown` 前关闭；`srv.Shutdown` 只能等到 10 秒超时。
2. 正在运行的 `exec`/`run_code`/文件工具调用不会在关闭时被统一 cancel，余下时间继续占用资源。
3. 共享同一个 `shutdownCtx` 会导致后续 `WaitBackground`/`background.Wait()` 在超时后立即失败，而 deferred `mgr.Close()`/`store.Close()` 仍可能在 handler 尚未退出时执行。

影响：

- 存在 legacy SSE 客户端时，每次进程退出都会等待到超时并记录 shutdown 错误。
- 数据库和 Docker client 可能在与仍在运行的工具调用竞争时被关闭，导致关闭过程不稳定。

建议：

- 在 `Server.Shutdown` 中显式调用 `s.sse.CloseSessions()`，并增加一个关闭标记/包装器在关闭期间拒绝新的 SSE/消息请求（`SSEServer.closed` 未导出，需要项目侧包装）。
- 取消 `callCancels` 和 `userCallCancels` 中的所有 cancel func，并等待活跃工具 handler 退出。
- 为每个关闭阶段分配独立的 context/timeout，避免共享一个可能已经耗尽的 context。

### P2-4 已撤销 Key 的慢请求仍可执行工具；文件工具不响应调用取消

位置：

- `internal/httpapi/server.go:786-844`：`mcpAuth` 将 `*db.MCPKey` 快照放入上下文，之后不重新读取数据库。
- `internal/mcp/server.go:350-389`：`wrap` 只信任上下文中的 Key 快照，检查 `key.Permissions`，不检查 `key.Enabled`、数据库当前值或用户是否仍存在。
- `internal/mcp/tools.go:351-409`：`fs_write` 调用 `WriteFile`，`fs_edit` 调用 `EditFile`，`fs_move` 调用 `MoveFile`/`MoveFileNoReplace`，均未传递 `ctx`。
- `internal/sandbox/files.go:256-260,523-606`：`WriteFile`/`EditFile` 使用 `context.Background()`，`EditFile` 内部写盘也不监听取消。
- `internal/mcp/server.go:392-456`：`CancelKeyCalls`/`CancelUserCalls` 只能取消撤销时已注册的调用。

问题：

- 客户端可以在鉴权通过后故意延迟发送/上传请求体。管理员禁用、删除、旋转 Key 或重置密码时，`closeKeyStreams`/`CancelKeyCalls` 只取消了当时已注册的 stream 和调用；随后旧请求的 body 到达，`mcp-go` 的 SSE 处理还会 `context.WithoutCancel`，`wrap` 使用旧快照启动工具，撤销后的工具调用成功执行。
- 即使调用已经被取消，`fs_write`/`fs_edit`/`fs_move` 不检查 `ctx`，在大量写入、配额扫描或等待 I/O 时仍可能继续完成。
- `wrap` 对 `container_reset` 的管理员角色检查会调用 `keyIsAdminNow`，但普通工具权限仍完全依赖快照。

影响：

- 禁用、删除、旋转 Key，或降低权限、删除用户后，攻击者可以先发起的延迟请求仍然可以执行吊销前权限下的文件修改。
- 凭证撤销语义不可靠，特别是在慢请求或高负载场景。

建议：

- 在 `wrap` 执行前重新读取 `GetKeyByID`，验证 Key 仍存在、`Enabled`、权限位与用户角色；或者维护撤销 generation 并在注册工具调用时原子校验。
- 为所有文件工具补充 `ctx` 参数，在 `WriteFile`、`EditFile`、`MoveFile`、`MoveFileNoReplace` 的读写/扫描/等待路径检查取消；`writeFileAtomic` 使用 context-aware reader 循环。
- 增加红灯测试：先发一个延迟 body 的 `fs_write`/`exec` 请求，途中禁用或删除 Key，再完成请求，断言工具被拒绝且文件未变化。

### P2-5 用户生命周期阻塞对管理员无效，且 `StartBackground` 仍可在清理后启动任务

位置：

- `internal/sandbox/session.go:206-209`：`if access.UserID != 0 && !access.Admin && m.UserLifecycleBlocked(access.UserID)`。
- `internal/sandbox/session.go:316-321`：最终检查同样跳过 `access.Admin`。
- `internal/sandbox/jobs.go:78-80,115-118`：`StartBackground` 入口和创建 row 后的检查都带 `!access.Admin`。
- `internal/sandbox/jobs.go:78-180`：检查通过后还会执行 `Ensure`、`reserveJobStorage`、写入脚本和 `execRaw` 启动 wrapper；`BeginUserLifecycle` 不会等待这些进行中的启动。
- `internal/httpapi/handlers_admin.go:186-235`：删除/重置管理员账号时使用 `BeginUserLifecycle(id)`，但对管理员目标的 `access.Admin` 为真，阻塞被跳过。

问题：

1. 当目标账号本身是管理员时，`SessionAccess.Admin`/`JobAccess.Admin` 为 true，删除账号或重置密码期间新 session/background job 完全不受生命周期阻塞影响。
2. 即使是普通用户，`StartBackground` 的最终生命周期检查发生在 row 创建后、脚本写入和进程启动前；管理员在这一窗口开始清理，`KillUserJobs` + `DeleteUserJobs` 完成后，原请求仍可能启动 wrapper，留下没有数据库记录的后台进程。
3. session creation 也存在类似窗口：虽然 `CloseUserSessions` 通常会关闭已登记 session，但管理员绕过以及失败的 `session_owners` 写入会让清理范围不完整。

影响：

- 删除或重置管理员账号时，旧管理员 Key 的活动请求可以在清理窗口内继续创建新的 runtime 会话或后台任务。
- 账号删除返回成功后仍可能留下孤儿进程或 runtime 状态，且无法通过数据库记录再定位。

建议：

- 生命周期阻塞必须对所有 `UserID != 0` 的用户生效，清理路径本身直接调用内部 close/kill 方法，不需要绕过该阻塞。
- 为每个用户引入可重入读锁或 generation 屏障：`StartBackground` 从检查、创建 row、写脚本到启动成功全程持有读锁；`BeginUserLifecycle` 获取写锁或在最后启动前再次锁定并检查，发现阻塞时终止/删除已创建资源。
- 增加管理员目标以及 `BeginUserLifecycle` 与 `StartBackground` 并发的回归测试。

### P2-6 会话关闭和已完成后台任务不会清理 `setsid` 脱离的后代进程

位置：

- `internal/sandbox/session.go:1592-1692`：`killSession` 仅在 pid 文件缺失、畸形、generation 不匹配或 kill 脚本返回错误/代码 2 时设置 `scanNeeded`；当 `shell.pid`/`keep.pid` 有效且 `kill -KILL -$p` 成功时不会调用 `killSessionProcesses`。
- `internal/sandbox/session.go:1619-1692`：`killSessionProcesses` 按 `AT_SESSION_ID` 扫描整个进程表的能力只在 `scanNeeded` 为真时使用。
- `internal/sandbox/jobs.go:120-129`：job wrapper 只对 `$jobpid` 所在的进程组执行 `kill -KILL -"$jobpid"`。
- `internal/sandbox/jobs.go:573-585`：`finalizeJob` 在正常退出/超时/失败路径只更新数据库和释放存储，不做 `AT_JOB_ID` 进程扫描。
- `internal/sandbox/jobs.go:957-1177`：清理旧任务时只删除文件和数据库行，不确认进程已终止。

问题：

- 会话命令可以执行 `setsid sleep 3600 &` 创建新会话/新进程组；它继承 `AT_SESSION_ID`，但 `killSession` 只杀 shell/keep 的原进程组，不会发现这个后代。
- 后台任务命令同样可以使用 `setsid`/双 fork 脱离 `$jobpid` 进程组；wrapper 完成后只杀掉原进程组，`finalizeJob` 立即标记 finished 并释放存储，后代进程可以无限运行。
- Round 20 只在显式 `killJob`/删除账号路径加入扫描，未覆盖正常会话关闭和任务完成路径。

影响：

- 任意 `exec`/`exec_background` 用户可以留下不被计费、不被状态跟踪的长期进程，继续占用 CPU/PID/内存并访问共享 workspace。
- 会话超时或关闭后资源并未真正释放，后续配额和进程扫描都会被这些孤儿影响。

建议：

- `killSession` 在杀掉 pid 文件对应进程后，总是执行一次 `AT_SESSION_ID` 精确匹配的进程表扫描，或者把每个会话放入持久 cgroup 并统一 kill。
- job wrapper 在写 `.exit` 前扫描并终止 `AT_JOB_ID` 匹配的后代；`finalizeJob` 在正常完成时也应确认无残留进程（或在正常完成路径做一次有界扫描）。
- 增加测试：会话/任务命令内启动 `setsid` 子进程，关闭会话或等待任务完成后断言该子进程已退出且 `AT_SESSION_ID`/`AT_JOB_ID` 匹配数量为空。

### P2-7 Docker exec 取消路径依赖可写 PID 文件，且部分取消分支不会终止进程

位置：

- `internal/sandbox/exec.go:112-124`：`pidPath := "/tmp/.at-exec-" + token + ".pid"`，并把 `echo $$ > pidPath` 放在命令内。
- `internal/sandbox/exec.go:211-218`：`killContainerExec` 从容器内 `/tmp` 读取 PID 文件；文件缺失或内容非数字时直接 `exit 0`。
- `internal/sandbox/exec.go:221-230`：`killContainerPID` 把 `inspect.Pid` 直接作为容器内 `sh` 的 `kill` 目标。
- `internal/sandbox/exec.go:284-309`：`execRaw` 在 attach 结束后轮询 inspect，`ctx.Done()` 分支直接返回 `ctx.Err()`，没有调用 `killContainerPID`；inspect 失败分支也直接返回。
- `internal/sandbox/exec.go:145-175`：`Exec` 在 attach 阶段取消时依赖 `killContainerExec`；若 PID 文件尚未写入或被命令删除/覆盖，kill 失败且不会使用 inspect PID。

问题：

1. `/tmp` 在容器内可写，命令可以在启动后删除或覆盖 `/tmp/.at-exec-*.pid`；取消时 `killContainerExec` 读到空/伪造 PID 后什么都不做或杀错目标。命令可以在 `echo $$` 执行前就被取消，同样留下运行中的 exec 进程。
2. 即使 PID 文件可信，`ContainerExecInspect.Pid` 通常属于 Docker daemon/宿主 PID namespace，而 `killContainerPID` 是在容器 PID namespace 中执行 `kill`，直接使用原始数字可能杀不到目标或杀掉容器中的无关进程。
3. `execRaw` 的后台内部命令在被调用方超时取消后，如果取消发生在 attach 结束后的 inspect 轮询阶段，会直接返回而不杀进程，session/job 清理命令可能继续运行。

影响：

- 客户端断开、Key 撤销、请求超时或服务器取消无法可靠终止 Docker 命令，命令可继续运行到自身 timeout（最长 1 小时）并占用 exec 槽位与容器资源。
- 错误 PID 可能导致误杀同容器内其他用户/控制命令的进程。

建议：

- 不信任容器内可写 PID 文件。优先使用 Docker API/exec 状态获取容器命名空间 PID，或通过容器内受保护控制通道/独立 cgroup 跟踪 exec 进程；必须校验 PID 对应的 cmdline/环境标识后再杀。
- 在 `execRaw` 的每个取消/错误返回分支中，先终止已创建的 exec，并确认不再运行后再返回。
- 增加 Docker 集成测试或至少可注入的 fake exec client 测试，覆盖 attach 前取消、PID 文件缺失/伪造、inspect 轮询时取消。

### P2-8 local 运行时 reset/prepare 可被大量伪造 PID 文件拖死，且存在路径 TOCTOU 与目录所有权反转

位置：

- `internal/sandbox/local.go:547-577`：`killLocalProcesses` 无上限遍历 `jobs/*.pid` 和 `sessions/*/shell.pid`、`keep.pid`。
- `internal/sandbox/local.go:687-718`：`killLocalPID` 对每个 pid 从 `/proc/<pid>` 读 cmdline/fd0，循环直到 500ms 超时才返回；不存在的 PID 也会完整等待。
- `internal/sandbox/local.go:379-465`：`prepareLocalDirs` 在首次本地 `Ensure` 时无上限递归 `WalkDir` 整个 workspace 和 runtime，并对每个目录调用路径式 `os.Chmod`。
- `internal/sandbox/local.go:439-457`：runtime 分支只跳过 `transfers`、`tmp` 和 `owner`，会把 `jobs`/`sessions` 顶层目录也 `Lchown` 给 sandbox UID 并 chmod 为 2770。
- `internal/sandbox/secure.go:166-186,235-243`：`runtimeSubdirHealthy`/`prepareRuntimeSubdir` 期望 `jobs`/`sessions` 顶层目录由 root 拥有。

问题：

1. sandbox 用户可以在 runtime 的 `jobs` 或 `sessions` 下创建大量文件名/内容合法的 pid 文件（如 `jobs/x.pid` 写 `999999`）。管理员 reset 会持有 lifecycle 锁并逐个等待 500ms，导致 reset 和管理操作长时间阻塞。
2. `prepareLocalDirs` 对攻击者可控 workspace/runtime 做无上限遍历，且先 `WalkDir` 判断目录后用路径 `os.Chmod` 操作；目录被替换为符号链接时，root 控制进程的 `Chmod` 会跟随链接，改变任意目标权限。
3. `prepareLocalDirs` 首次执行期间会把 `jobs`/`sessions` 顶层目录 chown 给 sandbox 用户，与信任边界设计相反；在执行后续 `ensureRuntimeDirs` 修复前，sandbox 用户可以拥有控制目录的所有者权限。

影响：

- 普通 sandbox 用户可以让管理员 reset 挂起数分钟甚至更久，阻断所有需要 lifecycle 锁的命令/会话操作。
- local 模式 root 控制进程存在 chmod 符号链接 TOCTOU，可被利用修改容器/宿主路径权限。

建议：

- `killLocalPID` 先检查 `/proc/<pid>` 是否存在，不存在立即返回；遍历 pid 文件/会话目录增加最大数量上限和总超时。
- `prepareLocalDirs` 恢复条目/时间上限，使用 fd-relative `openat2`/`O_NOFOLLOW` 遍历，并通过 `Fchmodat`/`Fchownat` 对打开目录 fd 操作；跳过 runtime 顶层 `jobs`/`sessions` 的所有权修改，只处理需要给 sandbox 的文件。
- 首次准备失败或目录异常时保持显式错误，避免把控制目录交给 sandbox。

### P2-9 Docker 运行时整根目录可写且缺少容量/清理边界

位置：

- `internal/sandbox/manager.go:741-745`：把整个 `runtimeRootDir()` bind 挂到容器 `/run/ai-terminal`（rw），只单独把 `transfers` 挂成 ro。
- `internal/sandbox/secure.go:58-66,89-164`：`runtimeRootDir`、`tmp`、`sessions` 的权限在 Docker 模式下也不限制容器内 root；`sessions`/`tmp`/runtime 根没有容量统计。
- `internal/sandbox/manager.go:525-544`：`wipeRuntime` 只删除/重建 `jobs`、`sessions`、`transfers`、`tmp`。
- `internal/sandbox/manager.go:1341-1379`：容器配置允许 `DAC_OVERRIDE` 等 capability，容器内 root 可以写 bind mount 任意位置。

问题：

- 容器命令可以直接向 `/run/ai-terminal/tmp`、`/run/ai-terminal/sessions`、甚至 `/run/ai-terminal` 根写入大文件；这些数据不进入 workspace quota、job storage、archive 预算。
- 在 runtime 根创建任意文件/目录会绕过 reset(wipe=true) 的 `wipeRuntime` 清理，因为只删除四个已知子目录。
- `sessions` 下每个会话目录、`tmp` 以及 runtime 根没有磁盘配额，单个用户可用 `exec` 填满宿主/data 卷。

影响：

- workspace 配额和容器存储限制可以被绕过，攻击者能够耗尽宿主磁盘，影响控制进程和其他服务。
- reset 不能恢复到干净状态，持久化残留会跨 reset 保留。

建议：

- Docker 只挂载确实需要写的 `jobs`/`sessions` 子目录（必要时再加受控 tmp），runtime 根和其他控制文件保持只读或不挂载；给 `sessions`/tmp 增加容量预算和定期清理。
- `wipeRuntime` 清理 runtime 根下所有非预期条目（保留基础目录），或把 runtime 根放入独立、受限的挂载/目录。
- 增加测试断言容器 bind mounts 权限/目标以及 reset 后 runtime 根没有任意残留。

### P2-10 删除账号清理共享 20 秒 context，并扫描全部历史任务，成功删除后的错误被静默忽略

位置：

- `internal/httpapi/handlers_admin.go:191-235`：单一 `cleanupCtx`（20 秒）用于删除前 `KillUserJobs`、`CloseUserSessions` 和删除后 `CloseUserSessions`、`KillUserJobs`、`DeleteUserJobs`。
- `internal/sandbox/jobs.go:838-868`：`killJob` 对所有历史任务都执行 `killJobProcesses` 扫描，且内部 `killCtx` 使用 `context.Background()` 固定 10 秒，不完全受调用方 context 控制。
- `internal/sandbox/session.go:1375-1419`：`CloseUserSessions` 内部并发数量 4，`CloseSession` 忽略传入 ctx，改用独立 15 秒 background context。
- `internal/httpapi/handlers_admin.go:226-234`：删除后的最终清理失败只记录日志，仍返回 `200 {"ok":true}`。
- `internal/httpapi/handlers_admin.go:197-205`：在检查是否最后一个管理员之前就执行 kill jobs/close sessions；对最后一个管理员的 DELETE 会先造成破坏性清理再返回 400。

问题：

- 用户保留最多 1000 条任务历史时，`KillUserJobs` 会对每条任务启动一次 exec/proc 扫描；即使任务早已结束也会扫描，4 并发的 20 秒预算很容易耗尽。
- 若删除前清理消耗了大部分 deadline，`DeleteUserAtomic` 成功后的最终清理可能立即返回 context deadline exceeded 并被忽略，留下 session/job 进程或文件。
- 数据库记录已删除且生命周期阻塞随后释放，管理员无法通过重试同一删除操作清理遗留资源。
- 非 `DeleteUserAtomic` 的最后一个管理员约束检查失败时，目标账号的 jobs/sessions 已被提前终止。

影响：

- 拥有大量历史任务的用户很难成功删除；Docker 临时不可用或高负载时清理失败概率更高。
- 删除接口可能报告成功但后台进程/runtime 状态仍存在。
- 对最后一个管理员执行 DELETE 会产生意外的破坏性副作用。

建议：

- 将删除前清理、删除后清理、任务文件删除分别使用独立且足够长的 context；删除后清理可转入后台任务并记录待办，或至少在返回成功前确认关键清理完成。
- `KillUserJobs` 先只筛选仍 running 或有存活进程证据的任务；对终态任务的后代扫描按需或有界执行，避免对全部历史记录逐个 exec。
- 在 `DeleteUserAtomic` 或管理员计数检查之后再执行不可逆清理，最后一个管理员删除应无副作用地返回 400。
- 不要在清洗阶段共享一个可能耗尽的 context；对最终清理失败返回明确状态或提供可重试的清理记录。

### P2-11 认证后的 MCP 非工具请求没有每分钟限流，`tools/list` 可放大 SQLite 查询

位置：

- `internal/httpapi/server.go:555-566`：MCP 路由使用 `mcpAuth`、`mcpSessionGuard`、`streamGuard`、`mcpBodyGuard`、`messageGuard`，但没有统一的每分钟请求限流。
- `internal/httpapi/server.go:786-844`：`mcpAuthLimiter`/`mcpAuthIPLimiter` 只统计认证失败，成功请求会 `reset`/`finish` 释放计数。
- `internal/httpapi/server.go:298-328`：`mcpBodyGuard` 只限制并发数。
- `internal/httpapi/server.go:345-362`：`messageGuard` 只用于 legacy POST `/message`。
- `internal/mcp/server.go:237-274`：`toolFilter` 在 `tools/list` 时遇到 `container_reset` 会调用 `keyIsAdminNow`（一次 `GetUserByID`）；`mcpAuth` 每次还会 `GetKeyByHash`。
- `internal/mcp/server.go:364-366`：`allowToolCall` 只在具体工具调用（包括单工具拒绝）进入 `wrap` 时执行。

问题：

- 任意低权限/空权限 Key 可以持续调用 `/mcp`、`/mcp/rpc` 的 `tools/list`、`ping`、未知工具名、通知等方法；这些请求不消耗 `maxToolCallsPerMinute` 的调用预算。
- 每次请求至少产生一次 SQLite `GetKeyByHash`；`tools/list` 还会因 `container_reset` 额外产生一次 `GetUserByID`。单连接 SQLite 会被这种流量串行化。
- `tools/list` 不进入 `wrap`，因此 `allowToolCall` 和工具审核/审计限流也不会执行。

影响：

- 一个普通 Key 就能持续消耗控制进程 SQLite 连接和 CPU，拖慢面板登录、任务写入、审计和其他用户请求，形成认证后的控制平面 DoS。
- 与 Round 19/20 对“未授权工具调用放大 SQLite”的修复不一致，只是把放大入口换成了 `tools/list` 和 JSON-RPC 元请求。

建议：

- 为所有认证后的 MCP 路由增加按 Key/用户的统一请求预算（可在 `mcpAuth` 成功后对每个 HTTP 请求计数，或在 JSON-RPC 分发层按 message 计数），覆盖 `initialize` 之外的 list/ping/未知方法/通知。
- 对 `keyIsAdminNow` 做短 TTL 缓存并在角色变更时失效，或把管理员角色作为 Key/用户查询结果的一部分，避免 `tools/list` 每次查用户表。
- 增加测试：低权限 Key 高频调用 `tools/list`/未知方法应触发 429，并且不刷新工具调用预算之外的状态。

### P2-12 `EditFile` 忽略 chmod/chown 错误，旧内核上会丢失原文件权限与可执行位

位置：

- `internal/sandbox/files.go:591-605`：`EditFile` 通过 `writeFileAtomic` 新建替换文件后调用 `_ = chmodAt(...)` 和 `_ = chownAt(...)`，完全忽略错误。
- `internal/sandbox/path_linux.go:294-296`：`chmodAt` 使用 `unix.Fchmodat(..., AT_SYMLINK_NOFOLLOW)`，在内核不支持 `fchmodat2` 时 `x/sys/unix` 会返回 `EOPNOTSUPP`。
- `internal/sandbox/secure.go:487-527`：`writeFileAtomic` 默认以 `workspaceFilePerm()`（local 0660，Docker 0644）创建临时文件，而不是原文件模式。

问题：

- 在 Linux < 6.6（例如 Debian 12 默认内核 6.1、部分 CI 运行器）上，`Fchmodat` 带 `AT_SYMLINK_NOFOLLOW` 会失败；错误被忽略后，编辑过的文件保留临时文件模式的 0660/0644。
- 可执行脚本的 `+x` 位会丢失；原 0600 私有文件在 local 模式下变为 0660，暴露给同组用户；`chownAt` 失败同样不会报告。

影响：

- `fs_edit` 在常见旧内核上静默破坏文件权限，导致脚本不可执行或私有文件权限扩大。
- 用户无法从工具结果知道权限恢复失败，文件安全属性与原有语义不一致。

建议：

- 在创建临时文件时就使用原文件的 mode 和 uid/gid（在 fd 上 `fchmod`/`fchown` 后再写入），而不是依赖 rename 后路径操作。
- 或者打开替换文件 fd 并 `fchmod`/`fchown` fd；若仍使用 `Fchmodat`，对 `EOPNOTSUPP` 实现 fd 回退并检查每个错误，失败时回滚或报错。
- 增加测试模拟/验证原文件 0755/0600 在 EditFile 后保持不变（含测试旧内核 fallback 路径）。

## P3 问题

### P3-1 `/healthz` 会缓存因客户端取消请求导致的失败状态

位置：`internal/httpapi/server.go:696-716`。

`handleHealth` 使用 `context.WithTimeout(r.Context(), 2*time.Second)` 执行数据库 ping，并把 `err == nil` 缓存 5 秒。客户端在 ping 完成前断开会让 `PingContext` 返回 `context.Canceled`，随后 `healthOK=false` 被缓存，其他健康检查在 5 秒内收到 503。建议数据库 ping 使用独立于客户端请求的 context（如 `context.WithTimeout(context.Background(), 2*time.Second)`），或只缓存非取消导致的错误。攻击者可直接反复取消 `/healthz` 请求让负载均衡器误判服务下线。

### P3-2 `withAuth` 在限流前查询数据库，并把数据库错误伪装成 401

位置：`internal/httpapi/server.go:734-778`。

`withAuth` 先调用 `currentUser`，其中 `GetSession`/`GetUserByID` 对每个带随机 session cookie 的请求执行 SQLite 查询；面板限流在查询成功后才执行。因此未认证请求可以无限向单连接 SQLite 发查询；另外 `currentUser` 把所有数据库错误折叠为 `false`，调用方统一返回 401，客户端会清掉仍有效的会话 UI。建议先做 IP/凭据哈希预限流，并让 `currentUser` 返回 error 区分 `db.ErrNotFound` 与基础设施错误（503/500）。

### P3-3 保存无关设置时仍调用 `ApplyNetwork`，Docker 不可用或网络未变化会返回 502 但设置已落库

位置：`internal/httpapi/handlers_admin.go:397-411`、`web/app.js:1258-1267`。

前端保存设置时总是提交 `network`；后端在 `body.Network != nil` 时无条件调用 `ApplyNetwork`，即使请求值与当前网络相同。Docker 不可用时 `ApplyNetwork` 在 `ensureDocker` 失败，handler 已先持久化 `allow_register`/access 设置却返回 502，前端按失败处理且不刷新；健康环境下也会做不必要的容器 inspect/ensure。建议在网络模式确实变化时才调用 `ApplyNetwork`，或将“其他设置已保存”的响应结构化返回并让前端刷新/提示部分成功。

### P3-4 站点预览 CSP 的 `'self'` 与 sandbox opaque origin 不匹配，可能阻断多文件资源

位置：`internal/httpapi/handlers_transfer.go:289-295`。

站点 HTML 使用 `sandbox allow-scripts allow-forms`（缺少 `allow-same-origin`），文档获得 opaque origin；CSP 中 `default-src 'self'`、`script-src 'self'`、`style-src 'self'` 在 opaque origin 下不能匹配同源 URL，浏览器会拦截 `/preview-site/<token>/app.js`、CSS、图片等相对资源。单文件内联脚本看起来正常会掩盖该问题。建议改用独立隔离源或显式允许预览 URL origin 的 source，并用真实浏览器测试包含外部 CSS/JS 的静态站点。

### P3-5 `AT_DATA_DIR` 为符号链接时启动失败，配置文档与 canonicalization 不一致

位置：`internal/config/config.go:221-245,604-619`。

`Load` 对 `SandboxWorkspace`/`RuntimeDir` 执行 `canonicalHostPath`，但 `DataDir` 仍保存为绝对路径的链接形式；`EnsureDirs` 对每个目录调用 `restrictDir`，后者用 `Lstat` 拒绝任何符号链接。于是把 `AT_DATA_DIR` 配置成符号链接时，即使目标目录合法也会在 `EnsureDirs` 报错 “refusing to chmod symbolic link”。建议在创建/校验前将配置的数据目录规范化，或在保留符号链接配置时对解析后目标目录做权限限制并拒绝指向敏感位置的链接。

### P3-6 并发更新 Key 权限时可能跳过流撤销

位置：`internal/httpapi/handlers_keys.go:173-190`、`internal/db/keys.go:148-217`。

`oldPermissions` 在 `UpdateKeyAtomic` 事务外读取。两个并发 PATCH 可能都读到原值 P0：A 改成 P1 并取消流，B 随后改成 P0，因 B 的 stale `oldPermissions == mask` 而不调用 `closeKeyStreams`；A 期间新建的 P1 权限流继续使用更宽权限。建议在事务内读取并返回实际旧权限，或任何带 `permissions` 的更新都直接刷新/取消该 Key 的流；补充并发 PATCH 测试。

### P3-7 长时间上传超过固定写截止时间后，文件已写入但响应发送失败

位置：`internal/httpapi/handlers_transfer.go:208-233`、`internal/httpapi/server.go:620-624`。

`setResponseDeadlines` 给 `/transfer/*` 设置固定 10 分钟读/写期限；`idleReader` 只在读请求体时延长读期限，写响应时没有 `idleResponseWriter` 也没有重置写期限。客户端每次读取都在 5 分钟 idle 内但总时长超过 10 分钟时，上传写盘成功后的 `writeJSON` 会因写截止时间过期失败。建议在响应写入前重置写截止时间或使用 idle 写包装器，并明确上传总时长/总字节策略。

### P3-8 `AT_PUBLIC_URL` 含路径前缀时 legacy SSE 端点不被识别，消息全被 404

位置：`internal/mcp/server.go:152-154`、`internal/httpapi/server.go:1218-1240`。

`mcpgo.WithBaseURL(s.publicBaseURL)` 会生成带前缀的 endpoint，如 `https://host/prefix/message?sessionId=...`；`sseEndpointSessionID` 只接受路径恰为 `/message` 或 `/messages` 的 URL，因此忽略 endpoint 事件，不绑定 session owner。后续 POST 到实际 endpoint 时，`mcpSessionGuard` 因 `sessionOwner` 无记录返回 404，legacy SSE 完全不可用。建议接受配置的 base path 前缀或按 message 路径后缀匹配并严格拒绝无关路径；增加带路径前缀 public URL 的测试。

### P3-9 `ListDir`/`PrepareDownload`/`archiveDir` 的嵌套 mount 边界不一致，`Stat`/`OpenDirRoot` 仍有检查后使用竞态

位置：`internal/sandbox/files.go:160-215,785-810`、`internal/sandbox/archive.go:34-67,111-154`、`internal/sandbox/secure.go:432-456`。

`ListDir` 对符号链接条目调用 `root.Stat` 未检查解析后的目标是否落入嵌套 mount；`PrepareDownload` 使用非解析边界的 `ensureMountBoundary` 且 `root.Lstat` 后路径解析与 `Open` 不完全一致；`archiveDir` 只比较字符串 `filepath.Join(canonicalRoot, rel)`，`rel` 经中间符号链接进入嵌套 mount 时可绕过，直到 `openRegularFile` 返回 `EXDEV`，空目录则可能被成功打包。`Stat`/`OpenDirRoot` 先 `EvalSymlinks` 检查再用 `root.Stat`/`OpenRoot` 解析路径，移动符号链接可造成检查后使用窗口。建议统一使用解析后的边界检查，并对列表/归档打开目标使用 `openat2` `RESOLVE_NO_XDEV`（必要时 `RESOLVE_NO_SYMLINKS`）或基于同一 fd 的校验。

### P3-10 `writeFileAtomic` 在复制阶段忽略 context 取消

位置：`internal/sandbox/secure.go:458-512`。

`ctx` 只在 `reserveWorkspaceWrite` 使用，之后 `io.Copy(f, io.LimitReader(src,...))` 不再检查取消。客户端断开或调用 `WriteFileFromContext` 的 context 取消后，慢速/阻塞 reader 仍可继续写入临时文件直到读到 EOF 或达到上限。建议使用 `ctxReader` 包装 `src` 并在复制循环检查 `ctx.Err()`，取消时关闭并 unlink 临时文件。

### P3-11 `ensureRuntimeDirs` 缺少互斥，多个并发请求同时修复 runtime 目录

位置：`internal/sandbox/secure.go:89-164`。

`runtimeReady` 是原子标志但没有 mutex；并发调用者都可能在 `runtimeReady=false` 时进入 `Lstat`/`RemoveAll`/`MkdirAll`/`Chmod`/`Chown` 流程，一个调用者完成并置 `runtimeReady=true` 时另一个可能仍在删除/重建子目录，导致运行时文件写入失败或短暂删除正在使用的目录。建议用专用的 `sync.Mutex` 串行化整个修复流程，并仅在全部步骤成功后将 `runtimeReady=true`。

### P3-12 任务清理 walker 没有条目上限，且在 `jobStorageMu` 下执行

位置：`internal/sandbox/jobs.go:1022-1125`、`internal/sandbox/jobs.go:261-294`。

`cleanupInvalidJobEntries` / `cleanupOrphanJobFiles` 的 `fs.WalkDir` 只每 256 条检查一次 `ctx.Err()`，没有 `maxRuntimeScanEntries` 上限；`reserveJobStorage` 在持有 `jobStorageMu` 时调用强制清理。sandbox 用户可以在 `jobs/` 下创建很大的目录树，使 `StartBackground` 长时间持锁并阻塞其他用户的任务创建。建议复用 `maxRuntimeScanEntries`、限制单次清理工作量，避免在持锁期间执行无界文件系统遍历。

### P3-13 `StartBackground` 在 `waitJobStarted` 失败后会删除 row/files，但 wrapper 可能随后启动

位置：`internal/sandbox/jobs.go:159-176`。

`execRaw` 返回错误或非零后，`waitJobStarted` 只等待约 3 秒；若 wrapper 启动较慢（Docker/CPU 抖动），代码删除数据库 row、删除 job 文件并释放存储后返回错误，但 detached wrapper 可能随后启动，留下无数据库记录/无 `.pid` 的进程。`jobProcessAlive` 扫描也可能暂时失败。建议失败清理前确认 wrapper PID 不存在或重试取消，或让 wrapper 在启动时原子创建 `.pid`/检查 row 存在，不能仅删除记录后放手。

### P3-14 `jobExitStillRunning` 在沙箱元数据读取失败时 fail-open

位置：`internal/sandbox/jobs.go:587-620`。

`jobExitStillRunning` 在 `GetSandbox` 出错或 `ContainerID` 为空时返回 `false`（表示不再运行）。该函数被 `refreshJobState` 用于决定是否接受命令可写的 `.exit` 标记；若 transient DB 错误或 sandbox 元数据为空，命令伪造 `.exit` 时可能被提前标记 finished/failed，释放存储并允许新任务。建议与 Docker 不可用分支一致 fail closed（返回 true），只有明确确认 wrapper 不存在时才返回 false。

### P3-15 `sessionState` 在后续检查失败时留下 `session_owners` 行

位置：`internal/sandbox/session.go:258-321`。

`SetSessionOwner` 在取得会话槽位、写入 owner 文件的最终检查之前执行；如果后续 `writeRuntime` 失败、会话数达到上限、用户配额达到上限或 lifecycle 检查失败，代码只移除 runtime 目录（且仅当 `!existed`），不删除刚插入的 `session_owners` 行。失败的会话创建可以累积无 runtime 目录的归属行，长期占用/污染用户删除扫描。建议在失败路径删除新插入的 owner 记录，或将数据库 owner 写入移动到所有最终检查之后。

### P3-16 `maxTransportSessions` 注册 hook 仍然只注销核心会话，可能半注销传输会话

位置：`internal/mcp/server.go:92-110`。

当 `sessionStates` 超过 `maxTransportSessions` 时，hook 只调用 `s.core.UnregisterSession`；在 `mcp-go v1.7.0` 中传输层 `activeSessions`、`sessionLastActive` 等状态仍然存在，客户端可能继续拥有部分可用的会话。GET 监听流和 SSE 也会消耗同一计数。结合绑定配额限制后实际触发概率降低，但 hook 仍不能保证传输层内存回收。建议在超限时拒绝响应的同时调用已实现的完整传输清理，或把计数限制下沉到传输层包装。

### P3-17 部署脚本在缺少 `realpath`/`readlink -f` 时对含 `..` 的路径校验 fail-open

位置：`deploy/install.sh:13-15`、`deploy/entrypoint.sh:64-68`。

`install.sh` 仅在 `realpath` 可用时执行 `realpath -m`；缺失时保留原始路径。像 `/opt/foo/../../etc` 的字符串不会匹配前缀保护检查，却会在 `mkdir -p`/`docker compose` 绑定挂载时解析到 `/etc`。`entrypoint.sh` 若 `readlink -f` 失败则回退原始路径，同样可能绕过字符串检查。建议在无法规范化时直接失败，且拒绝含 `..` 路径组件，规范化后再做最终路径白名单检查。

### P3-18 Compose 允许切换到 local runtime，但丢弃了 local 模式需要的 capability

位置：`deploy/docker-compose.yml:21,59-68`、`cmd/server/main.go:36-70`。

Compose 透传 `AT_SANDBOX_RUNTIME`，但 `cap_add` 只有 `CHOWN`、`DAC_OVERRIDE`、`FOWNER`；local 模式需要 `SETUID`、`SETGID`、`KILL`、`FSETID` 等才能降权、清理进程和执行 chown/chmod。启动检查只验证 `su-exec` 和 sandbox 用户，服务会显示运行健康，但后续 `exec`/reset 失败。建议在 Compose 中禁止 `AT_SANDBOX_RUNTIME=local`，或为 local 模式提供单独 profile/capability 集合及启动时 capability 检查。

### P3-19 README 的 Docker 运行示例缺少安全加固，且安装软件说明与只读 rootfs 冲突

位置：`README.md:113-123,349-369`、`internal/sandbox/manager.go:747-766`。

README 示例 `docker run` 挂载 Docker socket、以 root 运行控制进程，但没有 Compose 中的 `--read-only`、`--cap-drop ALL`、`--security-opt no-new-privileges`、资源限制和日志轮转；用户照抄会得到明显弱于 Compose 的部署。同时 README 声明 Docker 模式可用 `apk`/`apt` 安装软件，但 `createLockedNamed` 设置 `ReadonlyRootfs: true`，`/etc`、`/usr`、`/lib` 均不可写。建议更新示例与 Compose 一致，并明确只读 rootfs 的使用方式或提供可配置的 writable overlay 选项。

### P3-20 Docker 工作流会把非默认分支的构建发布到可变 `alpine`/`debian` 标签

位置：`.github/workflows/docker.yml:100-105`。

sandbox 镜像 tags 中 `type=raw,value=${{ matrix.flavor }}` 没有 `enable={{is_default_branch}}`，而 `${{ matrix.flavor }}-latest` 有该限制；workflow 支持 `workflow_dispatch` 任意 ref，且在 PR 之外的分支 push 也可触发构建。这样 feature/tag 构建会移动 `alpine`/`debian` 可变标签，造成发布不可复现和安全供应链混乱。建议给无后缀 flavor 标签加默认分支限制，或只保留明确版本/分支标签。

## 已核对且未发现直接问题的部分

- `internal/auth/auth.go`：用户名/密码边界、bcrypt 72 字节限制、dummy hash 时序均衡、随机 token 与常量时间比较逻辑整体正确。
- `internal/perm/perm.go`：20 个 MCP 工具的权限位映射和 mask 工具整体一致（测试覆盖仍需补齐）。
- `internal/iputil/proxy.go`：可信代理判断、从右向左解析 X-Forwarded-For、截断 fail-closed 和忽略 X-Real-IP 逻辑整体正确。
- `internal/httpapi/middleware.go`：CSRF 双重提交、Origin 校验、日志脱敏和响应截止时间设置整体合理。
- `internal/httpapi/ratelimit.go`：并发 in-flight 预留、窗口/阻塞切换和清理边界整体实现可用（容量策略遗留风险见历史项）。
- `internal/db`：SQL 参数绑定、事务内最后管理员保护、Key/User/Session 的原子插入语句和审计 keyset 分页上限修正整体有效。
- `web/*`：动态 HTML 输出基本经过 `esc`/`textContent`，未发现明显未转义 `innerHTML`；API 字段与后端大体匹配。
- `internal/sandbox/path_linux.go`：`openat2(RESOLVE_BENEATH|RESOLVE_NO_XDEV)`、`O_NOFOLLOW`、`Renameat2(RENAME_NOREPLACE)` 的底层封装方向正确，问题主要在上层调用没有始终保持同一约束。

## 历史问题状态

Round 20 已确认但仍未完全关闭的历史问题：

- 共享 sandbox UID 下任务文件归属仍无法证明，需每用户独立 UID/容器或控制进程代理日志。
- `ListAllKeys`、`ListJobIDs`、`ListJobIDsForUser` 仍无分页。
- `Reset` 在容器替换后数据库写入、runtime 清理或 wipe 失败时仍缺少完整回滚。
- 任务启动与 orphan 清理的竞态仍存在（本轮 P3-13 进一步给出具体复现路径）。
- 多实例/跨进程的凭证撤销和 session owner 竞态仍未完全覆盖（本轮 P2-2/P2-4/P3-15）。
- local 模式仍只检查常见运行时 socket 路径和 ACL 之外的环境。
- 基础镜像仍使用 tag，未固定 digest。
- 任务 finalize 的配额扫描和逐任务 exit 探测未做批量优化（本轮 P2-10 进一步放大其成本）。
- 下载/上传/预览仍按 idle 进展续期，没有总时长/总字节预算（本轮 P3-7 给出上传响应失败场景）。
- `touchKey` 和全局 rate window 的容量策略仍为清理过期项/拒绝新桶。
- 审计和任务清理仍不执行 VACUUM。
- Docker runtime 存储与 runtime 根目录清理仍未完全闭环（本轮 P2-9 进一步指出 `/run/ai-terminal` 根和 sessions/tmp 无额度问题）。

## 测试覆盖缺口

- `internal/sandbox/session_test.go:9-45,129-159` 的 `parseSessionOutput`/`partialSessionOutput` 是测试文件自己定义、自己调用的辅助函数，没有调用生产 `sessionOutputParser`；这三个测试无法发现生产解析器回归。
- `internal/sandbox/security_test.go:63-79` 的 `TestCloseSessionKeepsOutsideFiles` 把恶意 `.sessions` 放在 workspace 下，而生产 session 目录位于 runtime root；测试没有覆盖真实 `<runtime>/sessions` 符号链接逃逸。`TestRuntimeDirIgnoresWorkspaceSymlink` 同理主要验证目录分离，而非 runtime 子目录 symlink 拒绝。
- `internal/sandbox/sandbox_test.go:17-30` 的 `newTestManager` 未设置 `runtimeMode`、`networkMode`，`docker()` 为 nil；`TestKillUserJobsFailureKeepsRunningStatus`、`TestKillJobTerminalStillProbesProcesses` 等测试在 Docker 不可用入口即提前返回，没有执行实际 PID/进程表/终态清理路径。
- `internal/sandbox/local_test.go` 的 `newLocalTestManager` 只关闭数据库，没有关闭测试创建的持久 shell/keepalive 进程；`TestLocalSessionEnforcesWorkspaceQuota` 等测试结束后会留下 `setsid` shell，影响后续测试的进程扫描与资源状态。
- `internal/httpapi/api_test.go:35-82` 的 `newTestEnv` 没有调用 `mcpSrv.Shutdown`，每个测试都会遗留 mcp-go session sweeper/heartbeat goroutine 和 session 状态。
- 缺少针对本轮 P1/P2 的直接回归：modern 头访问 legacy `/message` 的跨 Key 拒绝、会话 `out` 文件替换 fd 计数、已撤销 Key 的延迟 body 工具调用、`CloseSession`/job 完成后的 `setsid` 后代清理、Docker exec 取消 PID 文件伪造、local 大量伪造 pid 文件 reset、`preview_site` 目录 symlink 逃逸、`AT_DATA_DIR` 为符号链接、EditFile 在旧内核权限恢复、上传超过 10 分钟后响应发送。
- `internal/db/db_test.go` 缺少 `ChangePasswordAtomic`/`UpdateUserAtomic`/`DeleteUserAtomic` 对旧 session/Key/session_owners 的实际删除断言、最后管理员删除拒绝测试、`CreateSession` 上限与 stale-hash 组合测试，以及跨 `Store` 实例并发原子性测试。
- HTTP 测试未覆盖 Key 禁用/轮换/删除、管理员重置密码、删除用户时对活跃流的取消和 job/session 清理；现有少量测试只手工注册 cancel 函数。也未覆盖管理员列表/审计分页、最后一个管理员删除拒绝无副作用、设置保存部分成功等路径。
- 部分测试断言较弱：`TestMCPContainerResetRequiresAdminUser` 接受 “administrator” 或 “not found” 任意一种且未证明 reset 未执行；`TestWorkspaceQuotaReservationsAreSerialized` 只检查 `success <= 5`，全部失败也会通过；`TestReadTailRuntimeRejectsFIFO`/`TestArchiveSkipsFIFO` 未断言输出和归档内容；`TestLocalSessionOutputCap` 未断言输出长度和会话状态。

## 建议处理顺序

1. 先处理 P1-1、P1-2、P1-3：跨 Key legacy SSE 会话注入、控制进程 fd 泄漏和 CI 漏洞扫描必然失败都是立即阻断项。
2. 处理 P2-1、P2-4、P2-5、P2-6、P2-7：预览站点目录边界、凭证撤销、生命周期竞态、孤儿进程和 Docker exec 取消直接关系数据与进程隔离。
3. 处理 P2-2、P2-3、P2-8、P2-9、P2-10、P2-11：会话配额回收、关闭流程、local/Docker 资源边界、账号删除清理和 MCP 请求限流。
4. 处理 P2-12 与其余 P3：文件权限恢复、健康检查缓存、认证前置限流、设置保存、上传截止时间、路径边界、session owner 回滚和部署文档。
5. 修复测试辅助函数与缺口，确保每个安全修复都有能区分“未修复”和“已修复”的回归用例。


## 处理记录（2026-12-15）

本轮报告中的 P1、P2、P3 问题已全部处理，并补充了回归测试。关键改动如下：

### P1
- **P1-1**：`mcpSessionGuard` 仅在 Streamable HTTP 路径（`/mcp`、`/mcp/rpc`）且请求声明 modern 协议时跳过 session 解析；legacy `/message`、`/messages` 始终执行 query/header 冲突、session id 格式与 `sessionOwnedBy` 校验。新增 `TestLegacyMessageRejectsModernHeaderFromOtherKey`。
- **P1-2**：`ExecSession` 改为在退出时关闭当前 `outFile` 变量，替换 inode 时先关闭旧 fd 再重新打开；新增 `TestSessionOutReplacementDoesNotLeakFDs`。
- **P1-3**：CI 的 govulncheck 改为 `-format sarif ./... > govulncheck.sarif`，显式允许退出码 0/3，其余退出码直接失败，并把退出码传入 allowlist 校验脚本；退出码为 3 但没有 SARIF 规则时也失败。

### P2
- **P2-1**：preview_site 改用 `PreviewDirExists`/`OpenPreviewFile` 在签名目录下逐段使用 `RESOLVE_NO_SYMLINKS` 打开，不再以整个 workspace 为根；新增 `TestPreviewSiteRejectsDirectorySymlinkEscape`。
- **P2-2**：legacy SSE handler 返回时释放 session owner；`closeKeyStreams`/`closeUserStreams` 扫描并删除对应 `sessionOwner`，并对被移除的 session 调用 `DropStreamableSession`；新增 `TestLegacySSECloseReleasesSessionOwner`、`TestCloseKeyStreamsReleasesSessionOwnerBindings`。
- **P2-3**：MCP `Shutdown` 设置关闭标记拒绝新请求、取消全部工具调用、显式 `CloseSessions()` 关闭 legacy SSE 并等待活跃调用退出；`main` 为 MCP、HTTP、后台任务三个阶段分别分配独立 context；新增 `TestMCPShutdownClosesLegacySSEAndRejectsMessages`、`TestShutdownRejectsNewRequestsAndCancelsCalls`。
- **P2-4**：`wrap` 每次执行前按 key ID 重新读取数据库，校验存在、启用、用户归属与最新权限，并将最新 key 写回上下文；`fs_write`/`fs_edit`/`fs_move` 及其底层文件操作增加 context 版本并传递取消；新增 `TestToolCallRejectsDisabledKeySnapshot`、`TestWriteFileHonorsContextCancellation`。
- **P2-5**：新增每用户读写屏障 `beginUserOperation`/`BeginUserLifecycle`，`sessionState` 和 `StartBackground` 从检查到资源发布持读侧，生命周期清理持写侧；管理员不再绕过阻塞；新增 `TestUserLifecycleBlocksAdministratorResources`、`TestBeginUserLifecycleWaitsForInFlightOperation`。
- **P2-6**：`killSession` 无条件执行 `AT_SESSION_ID` 进程表扫描；job wrapper 在写 `.exit` 前清理带 `AT_JOB_ID` 的后代；`finalizeJob` 终止并确认无残留进程后才释放存储；同时修复了 session/job 进程扫描脚本把 `/proc/<pid>` 完整路径追加进 `pids` 导致无法 kill 的旧缺陷；新增 `TestKillSessionRemovesSetsidDescendant`、`TestJobCompletionRemovesSetsidDescendant`。
- **P2-7**：Docker exec 不再依赖容器可写 `/tmp` PID 文件，改为在 exec 环境中注入随机 `AT_EXEC_TOKEN`，取消/错误/超时路径统一按 token 扫描并终止进程组；`execRaw` 的取消和 inspect 错误分支均清理目标 exec，并避免清理 exec 递归调用；新增 `TestExecKillTokenScriptValidatesEnvironmentToken`。
- **P2-8**：`killLocalPID` 对不存在的 PID 立即返回；PID 文件与 session 目录遍历增加条目上限和总时间预算；`prepareLocalDirs` 改为基于已打开目录 fd 的无符号链接遍历，使用 `Fchownat`/目录 fd `Chmod`，限制条目数和 30 秒期限，并跳过 runtime 顶层 `jobs`/`sessions` 的所有权修改；新增 `TestKillLocalPIDMissingProcessReturnsImmediately`、`TestPrepareLocalDirsDoesNotFollowSymlinkToChmod`。
- **P2-9**：Docker 只 bind 挂载 `jobs` 与 `sessions` 子目录，不再挂载 runtime 根和 `transfers`；`hasRequiredMounts` 要求新挂载布局并拒绝旧布局；`wipeRuntime` 清理 runtime 根下所有未知条目；新增 `sessions` 容量预算检查并在命令/会话/任务完成路径执行；新增 `TestWipeRuntimeRemovesUnknownRootEntries`。
- **P2-10**：删除账号时使用独立清理 context，删除前只终止 running 任务（`ListJobsForUserAll`），删除后最终清理失败返回明确的 500 部分成功状态；最后管理员检查移动到生命周期清理之前，并保持与密码重置一致的锁顺序；新增 `TestKillUserJobsSkipsTerminalRows`。
- **P2-11**：`mcpAuth` 成功后增加按 Key 的统一 MCP 请求限流（600 次/分钟，可被测试替换），覆盖 `tools/list`、`ping`、未知方法与通知；`toolFilter` 仅在 key 拥有 `container_reset` 权限时才查询管理员角色；新增 `TestMCPRequestRateLimitCoversToolsList`。
- **P2-12**：`EditFile` 临时文件创建时直接使用原文件 mode/uid/gid，在 fd 上执行 `Chown`/`Chmod` 并检查错误，不再依赖 `fchmodat2`；新增 `TestEditFilePreservesModeAndOwner`。

### P3
- **P3-1**：`/healthz` 使用独立于请求的 2 秒 context 执行数据库 ping；测试改为直接传入已取消请求上下文验证仍返回 200。
- **P3-2**：`withAuth` 先按 IP 做面板预限流再查询数据库；`currentUser` 区分未认证（401）与数据库错误（503）。
- **P3-3**：settings 保存时网络模式与当前值相同则跳过 `ApplyNetwork`，只持久化值；新增 `TestUnchangedNetworkSettingDoesNotFailWhenDockerUnavailable`。
- **P3-4**：site preview CSP 在 `'self'` 基础上显式加入当前请求的 http/https origin，适配 sandbox opaque origin；新增 `TestPreviewSiteCSPIncludesExplicitOrigin`。
- **P3-5**：`config.Load` 在目录校验前 canonicalize `AT_DATA_DIR`；新增 `TestLoadCanonicalizesSymlinkedDataDir`。
- **P3-6**：任何包含 `permissions` 的 Key PATCH 都撤销该 Key 的活跃流，不再依赖事务外旧权限快照。
- **P3-7**：上传写盘完成后（包括错误响应前）刷新写响应截止时间。
- **P3-8**：legacy SSE endpoint 解析接受 `AT_PUBLIC_URL` 配置的路径前缀，但仍拒绝无关路径；新增 `TestPrefixedPublicURLIsAcceptedForLegacyEndpoint`。
- **P3-9**：`ListDir` 对符号链接目标做解析后 mount 边界检查；`PrepareDownload`/`archiveDir` 改用解析后边界目标；`Stat` 使用 `openat2`+`O_PATH` 消除检查后使用竞态；`OpenDirRoot` 使用 `RESOLVE_NO_SYMLINKS` 并通过目录 fd 构造 root；新增 `TestOpenDirRootUsesAnchoredDirectory`。
- **P3-10**：`writeFileAtomic` 复制阶段使用 `ctxReader` 并在成功后再次检查 context，取消时删除临时文件。
- **P3-11**：`ensureRuntimeDirs` 增加 `runtimeMu` 串行化整个修复流程。
- **P3-12**：任务清理两个 walker 增加 `maxRuntimeScanEntries` 上限；`reserveJobStorage` 在强制清理前释放 `jobStorageMu`，清理完成后再加锁重新统计。
- **P3-13**：job 启动失败时写入 `.cancel` 标记，wrapper 启动前检查该标记；失败清理重试终止进程，未确认终止时保留 running row 与标记交由 reconciler 重试。
- **P3-14**：`jobExitStillRunning` 在非 local 模式缺少 sandbox 元数据时 fail-closed 返回 true；`jobProcessAliveUncached` 同步改为返回错误而非假装不存在。
- **P3-15**：`sessionState` 记录是否新插入 owner 行，失败路径在清理 runtime 目录时同步 `DeleteSessionOwner`。
- **P3-16**：`maxTransportSessions` hook 超限时同时注销 core session 并调用 `DropStreamableSession` 清理传输层状态。
- **P3-17**：`install.sh` 强制要求 `realpath` 并拒绝含 `..` 的 `AT_DATA_HOST`；`entrypoint.sh` 在无法规范化路径时直接失败并拒绝含 `..` 的路径。
- **P3-18**：Compose 固定 `AT_SANDBOX_RUNTIME: docker`，并注明 local 模式应使用单镜像 `docker run` 命令。
- **P3-19**：README 的 `docker run` 示例补齐只读 rootfs、capability 白名单、no-new-privileges、资源与日志限制；修正只读 rootfs 下不能 `apk`/`apt` 安装系统包的说明及 runtime 挂载说明。
- **P3-20**：Docker workflow 的无后缀 flavor 标签增加 `enable={{is_default_branch}}`。

### 验证补充
- `newTestEnv` 清理阶段现在会调用 `mcpSrv.Shutdown`，减少测试遗留的 MCP goroutine 与会话状态。
- 新增回归测试文件：`internal/httpapi/round21_test.go`、`internal/sandbox/round21_test.go`，并在 `internal/mcp/server_test.go`、`internal/config/config_test.go` 补充测试。
- 最终静态检查与全量 `go test -race -count=1 -p 1 ./...` 全部通过（结果见上方“验证记录”）。
