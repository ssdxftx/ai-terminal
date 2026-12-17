# 代码审查报告 Round 15

- 审查日期：2026-12-13
- 审查对象：`/workspace`，HEAD `a30254c` + 未提交的 Round 13/14 修复工作区
- 审查范围：全部 Go 源码、测试、Web 面板、部署脚本、Dockerfile、Compose、CI、README
- 审查方式：逐文件阅读、调用链核对、静态检查、定向复核、race 测试、临时 overlay 复现
- 本轮是否修改代码：是（Round 15 修复见文末处理记录）

## 结论

本轮发现 1 个 P1、7 个 P2、11 个 P3。未发现新的 P0。

P1 是 `fs_edit` 对 `old_string` / `new_string` 没有长度和放大预算，8 MiB 文件配合接近 16 MiB 的替换串可以在最终大小校验前触发 TB 级内存分配，导致控制进程直接 OOM。

P2 集中在控制进程重启后的持久 shell 代际失配、密码修改与管理员重置的竞态、工作区用量扫描截断导致配额失效、嵌套挂载的符号链接 TOCTOU、local 模式管理员首页前端异常、local 模式面板 API 暴露与默认开放注册的持久化风险，以及 CI 中 `govulncheck` 门禁必然失败。

Round 14 的修复仍然有效：`gofmt`、`go vet`、`go build`、完整 `go test -race -count=1 -p 1 ./...` 均通过。`govulncheck` 本轮因模块代理返回 `EOF` 无法重新下载，未能复扫；Round 13 记录显示其退出码为 3，仅剩 `GO-2026-7067`，没有修复版本。

## P1

### P1-1 `fs_edit` 未限制替换串长度和放大倍数，认证密钥可 OOM 控制进程

位置：

- `internal/mcp/tools.go:364-377`：`handleFSEdit` 直接接收 `old_string`、`new_string`，没有长度上限。
- `internal/sandbox/files.go:488-503`：先执行 `strings.Count` / `strings.ReplaceAll`，之后才检查 `len(text) > maxEditBytes`。
- `internal/mcp/server.go:46`：MCP 请求体上限为 16 MiB。
- `internal/sandbox/secure.go:16-20`：文件读取、编辑、写入上限均为 8 MiB。

触发条件：

拥有 `fs_write` 权限的密钥准备一个不超过 8 MiB 的工作区文件，例如由空格组成；调用：

```json
{
  "name": "fs_edit",
  "arguments": {
    "path": "big.txt",
    "old_string": " ",
    "new_string": "<约 15 MiB 的字符串>",
    "replace_all": true
  }
}
```

`strings.Count` 得到约 800 万次匹配，`strings.ReplaceAll` 需要构造约 `8e6 * 15e6` 字节的新字符串，也就是 TB 级分配；此时第 502 行的 `len(text) > maxEditBytes` 还没有执行。Go 运行时在分配失败时会直接输出 `fatal error: out of memory` 并退出进程，无法被恢复。

影响：

- 整个控制进程退出，所有用户的面板、MCP 流、后台任务和传输连接一起中断。
- 只需要一个具备 `fs_write` 的密钥，不需要管理员权限。
- 如果 AI 客户端把用户输入直接拼进 `new_string`，也可以通过提示注入触发。
- 这是本轮唯一确认的 P1。

修复建议：

1. 在 `handleFSEdit` 或 `EditFile` 入口限制 `len(old)+len(new)`，例如复用 `maxEditBytes`。
2. 在调用 `strings.ReplaceAll` 前计算预测输出长度：`len(text) + count*(len(new)-len(old))`，使用溢出安全的加法/乘法，并和 `maxEditBytes` 比较；超过直接拒绝。
3. 对 `replace_all=true` 且 `len(new) > len(old)` 的情况，避免先构造完整字符串；可以先判断预测大小，或使用有上限的构建器逐段写入临时文件。
4. 增加回归测试：8 MiB 文件、单字符 old、超大 new、`replace_all=true` 必须返回明确错误，不能进入大分配。

## P2

### P2-1 控制进程重启后旧持久 shell 不会被替换，两个 shell 同时读取同一 FIFO

位置：

- `internal/sandbox/session.go:63-80`：每个进程启动新的 `shellSession` 都会生成新的随机 generation。
- `internal/sandbox/session.go:748-796`：`start.sh` 中的 `pid_alive` 要求 pid 文件 generation 与当前 generation 相同；`kill_stale` 在 generation 不同时直接 `return 0`。
- `internal/sandbox/session.go:735-746`：`ensureSessionShell` 直接执行新的 `start.sh`。
- `internal/sandbox/session.go:301`：重启后首次 `sessionState` 创建新的 `shellSession`，generation 与磁盘上的旧 pid 文件不同。

触发条件：

1. 控制进程运行，用户创建持久会话并执行过命令。
2. 控制进程重启（升级、崩溃恢复、容器内进程重启），但 local 容器或 Docker 沙箱容器仍然存在。
3. 用户再次使用同一个 `session_id`。

新的 `start.sh` 看到旧 `shell.pid` 的 generation 不匹配，`pid_alive` 返回 false；`kill_stale` 又因为 generation 不匹配直接返回，所以旧 shell 不会被杀死。随后脚本启动第二个 shell 并覆盖 `shell.pid`。两个 shell 都持有同一个 `sessions/<id>/in` FIFO 的读端，后续命令可能被任意一个读取，甚至被两个进程分段读取。

本轮用临时 overlay 测试复现了该问题（测试文件只在 `/tmp`，未写入仓库）：第一个 Manager 启动 shell `pid=2316`，第二个 Manager 使用同一 runtime 目录再次执行同一 session 后，`kill -0 2316` 仍然成功。

影响：

- 持久会话的 `cd`、export、cwd 和环境可能在旧 shell 中执行，和用户刚执行的命令不一致。
- 一条命令可能被两个 shell 拆分读取，导致部分执行、语法错误或重复执行。
- `session_close` 和 local reset 只读取当前 `shell.pid`，旧 shell 可能继续存活，成为不可见的孤儿进程。
- Docker 模式重启控制进程不会重建沙箱容器，因此同样受影响；local host 模式没有 UID 清理时更明显。

修复建议：

1. 在 `start.sh` 中不要只按 generation 判断旧 pid。先校验 `/proc/<pid>/cmdline` 或 `/proc/<pid>/fd/0` 是否指向当前 `sessions/<id>`，如果匹配就杀掉旧进程，再启动新 shell。
2. 或者在控制进程启动时把所有持久会话标记为失效，删除旧 FIFO/pid 文件并清理旧 shell。
3. 为两个 Manager 实例共享同一 runtime 目录的重启场景补测试，验证旧 PID 在第二次使用前已经消失，且 FIFO 只有一个读端。

### P2-2 密码修改与管理员重置存在竞态，旧会话可以覆盖管理员刚设置的新密码

位置：

- `internal/httpapi/handlers_account.go:48-75`：`withAuth` 先取出旧 `user.PasswordHash`，校验旧密码后调用 `ChangePasswordAtomic`。
- `internal/db/sessions.go:113-135`：`ChangePasswordAtomic` 直接执行 `UPDATE users SET password_hash = ? WHERE id = ?`，不校验当前 hash。
- `internal/httpapi/handlers_admin.go:88-112`：管理员重置密码同样在旧目标快照上操作。
- `internal/db/users.go:176-179`：`UpdateUserAtomic` 的密码更新同样是无条件 UPDATE。

触发条件：

1. 用户 A 的旧会话正在请求 `/api/me/password`，已经通过 `withAuth` 和 `CheckPassword`。
2. 管理员同时重置用户 A 的密码，`UpdateUserAtomic` 清空旧会话和密钥并写入新 hash。
3. 用户 A 的请求继续执行 `ChangePasswordAtomic`，无条件把密码改成自己选择的新值，并插入自己的新 session。

最终结果是管理员的重置被旧会话覆盖，旧凭据持有人重新获得有效密码和会话。管理员重置其他用户密码的场景同样存在。

影响：

- 管理员应急重置密码不能可靠撤销被入侵的旧会话。
- 旧 session 在管理员操作之后仍能重新建立有效登录。
- 这是认证状态机的竞态，不是简单的 UI 问题。

修复建议：

1. 给 `ChangePasswordAtomic` 和 `UpdateUserAtomic` 增加 `expectedHash` 参数，更新语句改为 `UPDATE users SET password_hash=? WHERE id=? AND password_hash=?`。
2. 当受影响行数为 0 时返回 `ErrCredentialChanged`，由 handler 返回 401；新 session 的 INSERT 必须和密码 UPDATE 在同一事务中，且只在更新成功后执行。
3. 增加并发测试：一个 goroutine 重置密码，另一个使用旧 hash 调用修改密码，最终只能有一个成功。

### P2-3 `WorkspaceUsage` 扫描超过 20 万条目后静默截断，工作区配额可被绕过

位置：

- `internal/sandbox/files.go:20-21`：`maxWorkspaceScanEntries = 200000`。
- `internal/sandbox/files.go:270-301`：遍历条目数超过上限时返回 `fs.SkipAll`，函数只返回部分 `total` 和 `nil`。
- `internal/sandbox/files.go:345-384`：`reserveWorkspaceWrite` 把该部分总量当作完整用量。
- `internal/sandbox/files.go:427-441`：`enforceWorkspaceQuota` 同样使用部分总量。

触发条件：

拥有 `exec` 或 `fs_write` 的密钥先在工作区创建超过 20 万个文件（例如大量空文件），然后继续通过 `fs_write` 或上传写入大文件。`WorkspaceUsage` 到 20 万条时停止，返回的 used 只是前 20 万条的大小，剩余文件不计入配额。

影响：

- `AT_WORKSPACE_QUOTA` 不再代表实际工作区大小。
- 攻击者可以先用大量小文件把扫描截断，再写入大文件，耗尽工作区所在磁盘。
- `enforceWorkspaceQuota` 也会因为截断而报告“未超限”。

修复建议：

1. 让 `WorkspaceUsage` 返回 `(used, truncated, err)`，或者在截断时返回明确的 `ErrUsageScanTruncated`。
2. 在 `reserveWorkspaceWrite` 和 `enforceWorkspaceQuota` 中把截断视为失败关闭，直接拒绝写入或返回配额错误。
3. 如果必须保留大目录可用性，改为分页/增量统计，或使用文件系统配额；不能把部分统计当成完整结果返回 nil。
4. 增加 200001 个空文件后写入大文件的回归测试。

### P2-4 嵌套挂载边界检查仍是路径检查，存在符号链接 TOCTOU

位置：

- `internal/sandbox/files.go:84-108`：`canonicalEntryPath` 只解析父目录，`mountBoundaryTarget` 基于路径字符串检查。
- `internal/sandbox/files.go:420-480`：`writeFileAtomic` 在边界检查后通过 `os.Root` 打开临时文件并重命名。
- `internal/sandbox/files.go:520-570`：`MoveFile` 同样在边界检查后执行 `root.Rename`。
- `internal/sandbox/files.go:590-665`：`DeleteContext` 在初始检查后递归调用 `openDirFile` / `root.Lstat`。
- `internal/sandbox/archive.go:137-200`：归档遍历和后续 `openRegularFile` 也是路径检查。
- `internal/sandbox/search.go:64-145`：搜索在开始时读取挂载表，之后逐文件打开。

`os.Root` 允许在根目录内跟随符号链接；挂载边界检查是独立于文件描述符的路径检查。攻击者拥有工作区写权限和 `exec`，可以在检查完成后、实际 open/rename/remove 之前，把目录替换成指向嵌套挂载的符号链接。

影响：

- 与 Round 14 P1-1 相同，可能读写、移动或删除嵌套挂载中的文件。
- 这是竞态窗口，不是稳定复现的普通路径逃逸，因此定为 P2；但安全承诺仍是“工作区不能跨嵌套挂载”，当前实现没有原子保证。
- 归档和搜索还可能通过竞态读取嵌套挂载内容。

修复建议：

1. 对破坏性操作使用 `openat2` 的 `RESOLVE_BENEATH` + `RESOLVE_NO_XDEV`，或先打开目标文件描述符，再通过 `/proc/self/fd` / `fstat` 校验设备和挂载边界。
2. 对递归删除/归档，在每次打开目录后校验目录 fd 的设备与挂载归属，而不是只校验字符串路径。
3. 对写入路径，打开父目录 fd 后在 fd 上执行 `openat`/`renameat`，避免父目录被替换。
4. 增加并发符号链接切换压力测试，验证 `fs_delete`、`fs_write`、`fs_move`、`download_url` 不会进入嵌套挂载。

### P2-5 local 模式管理员首页缺少 `#net-btn`，默认部署打开总览即报错

位置：

- `web/app.js:511-520`：`sb.runtime === "local"` 时只渲染说明文字，不渲染 `#net-select` 和 `#net-btn`。
- `web/app.js:561-572`：管理员分支无条件执行 `$("#net-btn").addEventListener(...)`。

触发条件：

使用单镜像默认的 `AT_SANDBOX_RUNTIME=local`，首个用户是管理员，打开面板“总览”页。

`renderDashboard` 先给 `#reset-btn` 绑定事件，然后执行 `$("#net-btn").addEventListener`。`#net-btn` 为 null，抛出 `TypeError`。`loadView` 的 `.catch` 捕获后会把 `#content` 替换成错误卡片，所以管理员看到的是错误提示，而不是总览。

影响：

- 默认推荐部署下管理员首页不可用。
- 报错发生在同步渲染末尾，重置按钮虽然已经绑定，但随后的错误卡片会覆盖整个 dashboard。
- 普通用户因为 `if (!state.isAdmin) return` 不受影响。

修复建议：

1. 绑定前检查 `const netBtn = $("#net-btn"); if (netBtn) { ... }`。
2. 或者 local 模式也渲染一个禁用的网络控件，保持 DOM 结构一致。
3. 增加前端 smoke test：local 管理员渲染 dashboard 不抛异常。

### P2-6 local 模式控制面板可通过回环访问，默认开放注册可让沙箱命令持久化账号

位置：

- `internal/config/config.go:309`：`AT_ALLOW_REGISTER` 默认 true。
- `internal/config/config.go:324`：`AT_TRUSTED_PROXIES` 默认包含回环。
- `internal/httpapi/server.go:1045-1052`：`ClientIP` 信任回环代理的 `X-Forwarded-For`。
- `internal/httpapi/handlers_auth.go:46-100`：开放注册，注册成功即发放 session。
- `internal/httpapi/handlers_keys.go:62-100`：普通用户可以创建任意非 `container_reset` 权限的密钥，包括 `exec`、`fs_write`、`fs_delete`。
- `cmd/server/main.go`：local 模式命令与控制进程共享容器网络命名空间，控制进程监听 `:8080`。

触发条件：

local 模式下拥有 `exec` 的沙箱命令执行：

```text
curl -s http://127.0.0.1:8080/api/csrf
curl -s -X POST http://127.0.0.1:8080/api/register \
  -H 'Content-Type: application/json' \
  -H 'X-CSRF-Token: <token>' \
  -d '{"username":"persist-x","password":"..."}'
```

注册响应会带上新的 session cookie；随后该命令可以调用 `/api/keys` 创建带 `exec`、`fs_write` 等权限的密钥。默认 `AT_ALLOW_REGISTER=true` 时，这个过程不依赖原密钥。命令还可以轮换 `X-Forwarded-For`，绕过按 IP 的登录/注册/MCP 认证限流。

影响：

- 原 MCP 密钥被撤销后，沙箱命令仍可通过新账号和新密钥继续访问；管理员没有删除用户接口，只能重置密码/角色，账号仍可能存在。
- 外部访问者只要注册开放，也可以自建带执行权限的密钥，直接进入共享工作区。
- 回环信任让 local 沙箱命令可以伪造审计 IP 并绕过认证失败限流。
- README 明确说 local 适合单租户/可信用户，但默认配置叠加开放注册后并不是安全的公网默认值。

修复建议：

1. 首次管理员创建后默认关闭注册；注册改成管理员审批或受邀请制。
2. 增加管理员删除用户/撤销账号的接口。
3. local 模式不要信任回环来源的 `X-Forwarded-For`，或要求代理提供独立共享密钥；面板 API 可考虑只监听 Unix socket/独立回环端口。
4. 文档明确：公网暴露且开放注册时，任何注册用户都能获得沙箱执行权限，这是共享模型的一部分。

### P2-7 CI 的 `govulncheck` 门禁按当前依赖必然返回非零

位置：

- `.github/workflows/ci.yml:25-26`：直接运行 `go run golang.org/x/vuln/cmd/govulncheck@v1.1.4 ./...`。
- `go.mod`：`github.com/docker/docker v28.5.2+incompatible`。
- Round 13 记录：`govulncheck` 退出码 3，只剩 `GO-2026-7067`，没有修复版本。

`govulncheck` 文档规定发现漏洞时退出非零，只有 `-json` / `-format sarif` / `-format openvex` 才总是成功。CI 没有使用这些格式，也没有任何豁免逻辑，所以已知的 Docker Swarm overlay 漏洞会让 CI 永远红。

影响：

- 主分支 CI 不能作为“可合并/可发布”的可信信号。
- 后续真实漏洞会被已知噪声掩盖。
- 发布流程可能被迫忽略 CI，降低门禁价值。

修复建议：

1. 使用 `-format json` 输出并通过脚本显式过滤 `GO-2026-7067`，其余漏洞仍失败。
2. 或升级到包含修复的 Docker 模块；如果上游仍无修复，明确记录风险接受和到期时间。
3. 增加 CI 自检：如果 `govulncheck` 输出包含未豁免的 ID，步骤失败。

## P3

| 编号 | 位置 | 问题 | 影响 | 建议 |
| --- | --- | --- | --- | --- |
| P3-1 | `internal/sandbox/secure.go:42-47`、`internal/sandbox/secure.go:49-57` | local 模式 runtime 根目录是 `0770 root:sandbox`，`transfers`/`tmp` 虽然是 0700/0750，但 sandbox 对父目录有写权限，可以重命名或替换这些私有子目录 | 归档、下载、tmp 路径可被重定向或删除；`ensureRuntimeDirs` 只能事后修复，存在竞态 | runtime 根目录改为 `0750 root:sandbox`，只让 `jobs`/`sessions` 保持 2770；entrypoint 同步调整，单独 bind 挂载私有目录 |
| P3-2 | `internal/sandbox/session.go:914-916`、`internal/sandbox/session.go:1023-1047`、`internal/sandbox/session.go:1206-1215` | shell.pid 缺失或只有旧版单字段时 generation 为空，`sessionProcessAlive` 返回 false，`killSession` 跳过所有 pid，清理随后删除目录和 owner | 进程仍存活但 session 元数据被删除；keep-only 或旧格式会话会泄漏 | generation 为空时按 marker/fd0 探测，无法确认则不要删除；或从 shell.pid/keep.pid 任一处获取 generation |
| P3-3 | `internal/sandbox/jobs.go:185-198` | jobs 目录超过 10 万条目时 `fs.SkipAll`，返回部分 total 和 nil | 沙箱可在 jobs 目录创建大量文件，使任务存储配额失效 | 返回截断标记并按超限处理，或改为增量统计；jobs 目录只允许受控文件 |
| P3-4 | `internal/sandbox/exec.go:160-164`、`internal/sandbox/exec.go:288-292` | Docker attach 提前关闭但 exec 仍在运行时直接返回错误，没有 kill 进程 | 命令继续占用 CPU/内存直到内部 timeout；可能泄漏长时间进程 | 在返回错误前调用 `killContainerExec` 或按 `inspect.Pid` kill 进程组 |
| P3-5 | `internal/sandbox/jobs.go:726-750`、`internal/sandbox/jobs.go:755-792` | `job_kill` 只按 PGID/PID 或 cmdline `jobs/<id>.sh` 清理；命令 `setsid`/双 fork 后子进程可脱离 | 任务被标记 killed，但子进程继续运行 | 用每条命令独立 cgroup 或 UID/PID 树清理；至少记录并报告未能终止的进程 |
| P3-6 | `deploy/docker-compose.yml:37`、`deploy/install.sh up` | Compose 用 `${AT_BOOTSTRAP_TOKEN:?...}` 强制要求 token；README 说首个管理员创建后可以删除该变量 | 删除 token 后 `docker compose up` 直接失败，与文档不一致 | 改为 `:-` 可选，或提供单独初始化流程；在文档中明确 Compose 模式必须保留 |
| P3-7 | `internal/config/config.go:480-507`、`deploy/entrypoint.sh:63-83` | config 允许 `/tmp/foo`、`/var/tmp/foo`、`/root/foo`；entrypoint 拒绝 `/root/*`，但两者对 `tmp` 子目录都只拒绝精确根 | 世界可写父目录中的 data dir 可被本机用户预创建/删除，造成 TOCTOU 或数据丢失；二进制直跑和容器启动行为不一致 | 拒绝 `/tmp`、`/var/tmp` 的子目录，或要求显式 `AT_ALLOW_TMP_DATA=1`；统一 config 与 entrypoint 的 `/root` 规则 |
| P3-8 | `internal/mcp/server.go:404-418` | `auditSummary` 只对顶层字符串做截断/脱敏，嵌套对象和数组原样复制后 `json.Marshal` | 额外嵌套参数可达 16 MiB，单次调用产生额外大分配，且嵌套内容可能进入前 500 字节审计 | 递归限制深度和总字节数；对敏感 key 递归脱敏；先截断再 marshal |
| P3-9 | `internal/sandbox/session.go:976-1047` | `CleanupOrphanSessions` 持有 `sessInitMu`，每次最多 512 次 `execRaw` 探测，每次 5 秒 | 恶意创建大量旧 session 目录可让 session 创建阻塞数分钟 | 探测放到锁外，或先收集候选再短锁处理；按实际耗时而不是探测次数预算 |
| P3-10 | `internal/sandbox/manager.go:678-681` | Docker 沙箱额外授予 `SETPCAP`、`SYS_CHROOT`、`NET_BIND_SERVICE`，但安装软件通常只需要 CHOWN/DAC_OVERRIDE/FOWNER/SETGID/SETUID | 扩大容器 root 的能力面，和 README 的最小能力描述不完全一致 | 逐个验证后移除不必要能力，至少移除 `SETPCAP`；在镜像测试中验证 apk/apt |
| P3-11 | `internal/sandbox/local.go:388-412` | `prepareLocalDirs` 超过 20 万条目时 `fs.SkipAll`，剩余文件不再 chown/chmod | local 模式下旧文件可能仍归 root，sandbox 用户无法写入；大工作区行为不一致 | 截断时继续分批处理或返回明确失败；记录未处理条目数 |

## 已确认仍然有效的 Round 14 修复

- 嵌套挂载的静态中间符号链接检查：`DeleteContext`、`MoveFile`、`Search` 已使用 `canonicalEntryPath` / `mountBoundaryTarget`。
- legacy MCP session 来源和 header/query 冲突检查仍存在。
- local shell 的 `/proc/<pid>/fd/0` 匹配仍存在。
- 会话和后台任务完成时的 workspace quota 检查仍存在。
- `fs_search` pattern/glob 上限仍存在。
- 孤儿会话探测错误时保留目录、`killSession` 返回错误仍存在。
- 预览站点使用独立 preview guard，上传错误码和审计脱敏仍存在。

## 验证

- `gofmt -l .`：无输出。
- `git diff --check`：通过。
- `go vet ./...`：通过。
- `go build ./...`：通过。
- `go test -race -count=1 -p 1 ./...`：全部包 `ok`。
- 临时 overlay 测试 `TestReviewSessionRestartKeepsOldShell`：第二个 Manager 使用同一 runtime 目录后，旧 shell PID 仍然存活，确认 P2-1。该测试只存在于 `/tmp/opencode`，未写入仓库。
- `govulncheck`：本轮执行因 `proxy.golang.org` 返回 `EOF` 未能下载工具；Round 13 记录为退出码 3，仅剩 `GO-2026-7067`。
- `staticcheck`：环境中的二进制使用 Go 1.25 构建，无法分析要求 Go 1.26 的模块；未能作为本轮结果使用。

## 建议处理顺序

1. 先修 P1-1，把 `fs_edit` 的长度/预测大小校验前移，并补 OOM 回归测试。
2. 修 P2-1、P2-2，分别处理会话代际和密码重置竞态；这两个问题会破坏持久状态和认证撤销。
3. 修 P2-3、P2-4，恢复配额和挂载边界的失败关闭语义。
4. 修 P2-5，恢复默认 local 管理员首页。
5. 评估 P2-6，至少把开放注册和回环 XFF 信任改成显式安全默认。
6. 修 P3-1/P3-2/P3-4/P3-5，收敛 local 私有目录、孤儿会话和进程终止语义。
7. 最后处理 CI/Compose/配置一致性及 P3 文档项。

## 处理记录（2026-12-13）

- P1-1 已修复：`EditFile` 在进入替换前校验 `old`/`replacement` 长度，并预测 `replace_all` 的输出大小；新增 8 MiB 放大回归测试。
- P2-1 已修复：`start.sh` 不再只按 generation 判断旧进程，改为通过 `/proc/<pid>/cmdline` 和 `fd/0` 识别同一 session 的旧 shell/keep 进程并清理；新增双 Manager 重启测试。
- P2-2 已修复：`ChangePasswordAtomic` 和管理员密码重置增加 `expectedHash` 条件更新，过期凭据返回 `ErrCredentialChanged`；密码、会话和密钥更新仍在同一事务内。
- P2-3 已修复：工作区扫描超过 20 万条返回 `ErrUsageScanTruncated`，配额写入和命令完成检查将其转换为 `ErrQuotaExceeded`，不再把部分统计当成完整用量。
- P2-4 已修复：新增 Linux `openat2(RESOLVE_BENEATH|RESOLVE_NO_XDEV)` 路径层；文件打开、原子写入、移动、递归删除、编辑后的 chmod/chown 都改为目录 fd 相对操作，缩小符号链接替换竞态。
- P2-5 已修复：`web/app.js` 绑定 `#net-btn` 前检查元素，local 管理员总览不再抛 `TypeError`。
- P2-6 已部分修复：`AT_ALLOW_REGISTER` 默认改为 false；local 模式默认不信任回环 `X-Forwarded-For`；新增 `DELETE /api/users/{id}`、原子用户删除和用户管理页删除按钮。面板仍监听回环端口，这是 local 共享模型的一部分，部署说明已更新。
- P2-7 已修复：CI 使用 SARIF 输出并只豁免无修复版本的 `GO-2026-7067`，其他漏洞仍使任务失败。
- P3-1 已修复：runtime 根目录改为 `0750 root:sandbox`，jobs/sessions 保持 `2770`；entrypoint、config 和 local 目录准备同步。
- P3-2 已修复：generation 为空时仍通过 cmdline/fd0 判断 PID 归属；没有 pid 文件的会话直接视为无进程，避免清理误删或误留。
- P3-3 已修复：jobs 存储扫描超过上限返回截断错误，任务存储配额失败关闭。
- P3-4 已修复：Docker attach 提前关闭但 exec 仍运行时，先 kill exec 进程再返回错误。
- P3-6 已修复：Compose 的 `AT_BOOTSTRAP_TOKEN` 改为可选；`install.sh up` 未设置时只警告，首次管理员仍需配置 token。
- P3-7 已修复：`/tmp`、`/var/tmp` 子目录默认拒绝，需显式 `AT_ALLOW_TMP_DATA=1`；config、entrypoint、install.sh 与 `/root` 规则保持一致。
- P3-8 已修复：审计摘要递归限制深度/节点数/字符串长度，并递归脱敏敏感键；新增嵌套参数测试。
- P3-9 已修复：孤儿会话先收集候选，释放 `sessInitMu` 后执行探针；删除前重新检查内存会话，避免长时间持锁。
- P3-10 已修复：Docker 沙箱 capability 移除 `SETPCAP`。
- P3-11 已修复：`prepareLocalDirs` 不再在 20 万条截断，改为完整遍历；runtime 根目录本身不再被改成 sandbox 所有。
- P3-5 未处理：后台任务通过 `setsid`/双 fork 脱离进程组后仍可能逃逸 `killJob` 的 PGID/PID 清理。完整修复需要为每个任务建立独立 cgroup 并持久化其路径，属于运行时资源模型改造；本轮未引入该改动。

验证：

- `gofmt -l .`：无输出。
- `git diff --check`：通过。
- `go vet ./...`：通过。
- `go build ./...`：通过。
- `go test ./... -count=1`：通过。
- `go test -race -count=1 -p 1 ./...`：通过。
- `node --check web/app.js`：通过。
- `sh -n deploy/entrypoint.sh`、`bash -n deploy/install.sh`：通过。
- `govulncheck`：本轮环境仍无法访问模块代理，未重新执行；CI 过滤逻辑已按 Round 13 的 `GO-2026-7067` 结果调整。
