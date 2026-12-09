# AI Terminal 代码审查报告（第六轮）

- 审查日期：2026-12-08
- 审查对象：`github.com/ssdxftx/ai-terminal`
- 审查基线：`3d0ee90`（`main`）+ 当前工作区未提交改动
- 审查范围：`internal/sandbox`、`internal/httpapi`、`internal/db`、`internal/config`、`internal/mcp`、`internal/auth`、`internal/iputil`、`cmd/server`、`deploy`、`web`。
- 审查方式：逐文件阅读、并发与生命周期推演、资源边界分析、现有测试复核。
- 说明：本轮审查以第五轮修复后的代码作为基线；审查后已按报告处理问题，修复状态见第 9 节。

## 1. 验证记录

- `gofmt -l .`：无输出。
- `git diff --check`：无输出。
- `go vet ./...`：通过。
- `go test -race -count=1 -p 1 ./...`：全部通过（`auth`、`config`、`db`、`httpapi`、`iputil`、`mcp`、`perm`、`sandbox`）。
- `go build ./...`：通过。
- `staticcheck` 未纳入本轮结论：当前安装的 staticcheck 基于 Go 1.25，无法分析要求 Go 1.26 的模块。

现有测试覆盖了上一轮的会话解析、取消令牌、配置边界、工作区配额、删除取消和面板字段裁剪，但未覆盖本轮列出的会话重开竞态、任务终止确认、编辑配额、归档 TOCTOU、内部 exec 完成判断和启动时 Docker 不可恢复等问题。

## 2. 执行摘要

本轮未发现新的 P0 级宿主边界问题。第五轮修复方向正确，`os.Root`、HMAC 签名、配额和会话取消机制都保留了下来。

本轮发现 1 个 P1 级问题、6 个 P2 级问题和若干 P3 级优化项：

1. `@transfers/` 兼容下载分支使用 `"down"` 签名动作打开运行时归档，动作语义与资源类型不一致。
2. 会话关闭后，旧命令仍可能按 session id 调用 `killSession`，误杀同 id 的新会话。
3. `killJob` 在 pid 文件缺失或不可读时仍会把任务标记为 killed。
4. `fs_edit` 绕过工作区配额，重复编辑可以突破 `AT_WORKSPACE_QUOTA`。
5. 归档遍历后文件被替换为非普通文件时，tar 头已写入但数据被跳过，生成损坏归档。
6. `execRaw` 只 inspect 一次，attach 提前结束时可能把仍在运行的内部命令当成已完成。
7. Docker 只在启动时探测一次，启动时不可用会导致进程内永久不可恢复。
8. 任务、密钥配额检查和创建工作区配额扫描存在 TOCTOU 或 O(n) 热路径。
9. 任务清理、归档并发、搜索错误处理、MCP 管理员缓存和会话/任务存活检查仍有优化空间。

## 3. 风险分级

| 等级 | 含义 |
| --- | --- |
| P0 | 可导致宿主提权、宿主数据被暴露或删除、核心功能不可用，需优先修复 |
| P1 | 可导致跨用户拒绝服务、任务/会话数据丢失、权限绕过、管理员无法恢复 |
| P2 | 可导致功能异常、资源耗尽、特定并发条件下的错误或部分更新 |
| P3 | 健壮性、兼容性、性能、文档和纵深防御改进 |

## 4. P1 问题

### P1-1 `@transfers/` 兼容下载使用错误的签名动作

- 位置：
  - `internal/httpapi/handlers_transfer.go:71-99`
  - `internal/httpapi/handlers_transfer.go:296-308`
  - `internal/mcp/tools.go:396-438`

#### 现象

`download_url` 对普通文件使用 `"down"` 动作签名，对目录使用 `"archive"` 动作签名。但下载端点的 `openDownload` 仍保留了旧版 `@transfers/` 兼容分支：

```go
if name := strings.TrimPrefix(rel, "@transfers/"); name != rel {
    f, info, err := s.mgr.OpenTransfer(name)
    ...
}
```

`handleTransferDownload` 在校验时使用的是 `"down"`：

```go
if err := s.mgr.VerifyTransfer("down", rel, exp, q.Get("sig")); err != nil {
```

因此一个针对工作区文件 `@transfers/<name>` 签发的 `"down"` 链接，会在下载时被解释为运行时归档 `<name>`。签名动作与最终资源类型不一致。

#### 影响

- 归档下载不再严格依赖 `"archive"` 动作，兼容分支成为第二套归档入口。
- 如果攻击者能创建或控制工作区中的 `@transfers/<name>` 文件，并知道某个归档文件名，就可以用自己签发的 `"down"` 链接读取该归档，绕过 `"archive"` 动作的语义约束。
- 归档名虽然包含随机后缀，但运行时可被同容器内的 `exec` 读取；多用户共享容器时该边界不应再依赖文件名不可猜测。

#### 建议

- 删除 `@transfers/` 兼容分支，或在该分支内重新校验 `VerifyTransfer("archive", name, exp, sig)`。
- 更清晰的做法是让 `openDownload` 只处理普通工作区路径，归档统一走 `/transfer/archive`。
- 增加回归测试：`"down"` 签名不能读取 `transfers/*.tar.gz`，`"archive"` 签名可以读取。

## 5. P2 问题

### P2-1 旧会话命令可能误杀同 id 的新会话

- 位置：
  - `internal/sandbox/session.go:376-442`
  - `internal/sandbox/session.go:833-853`

#### 现象

`ExecSession` 在输出溢出、存活检查失败和超时分支会调用：

```go
m.killSession(context.Background(), sessionID)
```

`killSession` 只按 `sessionID` 查找 `sessions/<id>/shell.pid` 和 `keep.pid`，不校验这些 pid 是否属于当前 `shellSession` 实例。

`CloseSession` 会先 `markClosed`，如果 5 秒内拿不到 `execSem`，仍会继续删除运行时目录并从 `m.sessions` 删除该 id。之后另一个请求可以立即用同一个 id 创建新会话。旧命令如果正好在这之后进入上述分支，就会按 id 杀掉新会话的 shell 和 keep 进程。

#### 影响

- 同一用户重开同名会话时，旧命令可能终止新命令。
- 多用户场景下，如果 id 被其他用户复用，可能造成跨用户拒绝服务。
- 旧命令还可能删除新会话的 `shell.pid`/`keep.pid`，使存活检查误判。

#### 建议

- 为每个 `shellSession` 增加随机 generation，并让 pid 文件或运行时子目录带上 generation；`killSession` 只终止 generation 匹配的进程。
- 或在 `CloseSession` 删除 map 前保留 closed tombstone，并给 `shellSession` 增加活动执行计数；计数归零后才允许同 id 重建。
- 在任何 `killSession` 调用前增加 `sessionCurrent` 校验只能缩小窗口，不能彻底消除竞态。
- 增加测试：关闭正在运行的会话后立即用同 id 新建会话，断言新 shell 仍存活。

### P2-2 `killJob` 在 pid 不可用时仍标记 killed

- 位置：`internal/sandbox/jobs.go:354-394`

#### 现象

`killJob` 只有成功读到并解析 pid 时才发送信号。如果 `.pid` 文件缺失、不是普通文件或内容非法，代码会直接跳过 kill 分支，继续执行：

```go
now := time.Now().Unix()
_ = m.store.SetJobFinished(id, "killed", -1, now)
m.touch()
return nil
```

#### 影响

- 任务可能仍在运行，但数据库已标记 killed。
- 空闲回收器只检查 `CountRunningJobs`，可能因此停止容器，终止仍在运行的任务。
- 用户会看到“已终止”的成功结果，实际进程仍存活。

#### 建议

- pid 不可用时先检查 `.exit` 文件；有退出码则按实际结果结束，没有退出码则返回明确错误，保持 running 状态等待重试。
- 只有在确认进程组消失或退出标记存在后才写入 killed。
- 增加测试：删除 pid 文件后调用 `JobKillFor`，断言返回错误且状态仍为 running。

### P2-3 `fs_edit` 绕过工作区配额

- 位置：
  - `internal/sandbox/files.go:149-184`
  - `internal/sandbox/files.go:247-297`

#### 现象

`WriteFile` 和 `WriteFileFrom` 在写入前调用 `UploadAllowance`，但 `EditFile` 直接读取、替换并调用 `writeFileAtomic`，没有检查 `m.cfg.WorkspaceQuota`。

#### 影响

- 用户可以对同一个文件反复执行 `fs_edit`，每次把内容扩大最多 8 MiB，最终突破工作区配额。
- 与 `fs_write`/上传相比，配额策略不一致。

#### 建议

- 在 `EditFile` 中按 `len(newText)-len(oldText)` 计算增量并检查 `UploadAllowance`，替换后再次校验总大小。
- 更稳妥的做法是把配额检查下沉到 `writeFileAtomic`，让所有写路径统一执行。
- 增加测试：工作区接近配额时，`EditFile` 扩大内容应返回配额错误。

### P2-4 归档文件被替换时生成损坏 tar

- 位置：`internal/sandbox/archive.go:190-233`

#### 现象

`archiveDir` 先遍历收集文件元数据，随后逐个写 tar：

```go
if werr := tw.WriteHeader(hdr); werr != nil { ... }
if e.isDir {
    continue
}
f, _, openErr := openRegularFile(wsRoot, filepath.FromSlash(e.path), os.O_RDONLY)
if openErr != nil {
    if errors.Is(openErr, ErrNotRegular) {
        continue
    }
    ...
}
```

如果遍历后文件被替换成 FIFO、设备或符号链接，`openRegularFile` 返回 `ErrNotRegular`，但 tar 头已经写入，代码直接 `continue`，没有写入 `hdr.Size` 字节数据。后续条目的数据会错位，生成的 tar.gz 损坏。

#### 影响

- 下载归档可能成功返回，但解压失败或内容错乱。
- 在多用户或并发写入工作区时更容易触发。

#### 建议

- 先打开并校验文件，再写 tar 头；或者在 `ErrNotRegular` 时中止整个归档并删除临时文件。
- 对 `CopyN` 的短读也返回错误，不要留下半写 tar。
- 增加测试：归档过程中把目标文件替换成 FIFO，断言返回错误且不留下归档文件。

### P2-5 `execRaw` 只 inspect 一次，可能提前报告完成

- 位置：`internal/sandbox/exec.go:168-206`

#### 现象

`execRaw` 在 attach 的 `stdcopy` 返回后只调用一次 `ContainerExecInspect`：

```go
inspect, err := m.cli.ContainerExecInspect(inspectCtx, created.ID)
if err != nil {
    return buf.String(), -1, err
}
return buf.String(), inspect.ExitCode, nil
```

如果 attach 流提前关闭而进程仍在运行，`inspect.Running` 为 true，`ExitCode` 可能是默认值 0。`execRaw` 会返回成功。

#### 影响

- `ensureSessionShell` 可能认为 start.sh 已完成，实际 shell 尚未启动。
- `sessionShellAlive`、`jobGone` 和 `killJob` 的判定可能不准确。
- 内部命令的退出码不可靠。

#### 建议

- 复用 `Exec` 的 inspect 循环：在有限期限内轮询直到 `!inspect.Running`。
- 超时或上下文取消时返回明确错误，不要返回默认退出码。
- 增加测试：模拟 attach 提前关闭，断言 `execRaw` 不会把 running 状态报告为成功。

### P2-6 Docker 启动时不可用会导致进程内永久不可恢复

- 位置：`internal/sandbox/manager.go:100-113`

#### 现象

`New` 只在启动时 Ping 一次 Docker。失败时保存 `dErr`、关闭 client，之后 `m.cli` 永远为 nil：

```go
if _, err := cli.Ping(ctx); err != nil {
    m.dErr = err
    _ = cli.Close()
    return m
}
```

#### 影响

- 如果应用先于 dockerd 启动，或 Docker 在启动阶段短暂不可用，所有沙箱工具会一直失败，直到重启应用。
- 容器编排中常见“应用先起、Docker 后起”或 Docker 重启场景。

#### 建议

- 在 `ensure` 或 `Available` 中加入惰性重连，使用短超时和退避，成功后替换 `m.cli`。
- 重连需要与 `Close` 和并发 `Ensure` 串行化，避免关闭正在使用的 client。
- 增加测试：模拟首次 Ping 失败、后续成功，断言无需重启即可恢复。

## 6. P3 问题与优化项

### P3-1 任务和密钥配额检查存在 TOCTOU

- 位置：
  - `internal/sandbox/jobs.go:62-127`
  - `internal/sandbox/jobs.go:129-147`
  - `internal/httpapi/handlers_keys.go:76-100`

`checkJobQuota` 和 `CountKeysByUser` 都是先计数再插入，两个并发请求可以同时通过检查并超过上限。建议把计数和插入放进同一个 `BEGIN IMMEDIATE` 事务，或使用进程内信号量/预留计数。配额是资源保护，不应只依赖最终一致性。

### P3-2 工作区配额扫描是 O(n) 且不可取消

- 位置：`internal/sandbox/files.go:186-244`

`UploadAllowance` 每次写入或上传都会完整遍历工作区，最多 200000 个条目；`WriteFile`/`WriteFileFrom` 使用 `context.Background()`，客户端断开后扫描仍继续。建议维护增量使用量缓存，或在启动/定期任务中计算并在写入时只做增量更新；同时把请求上下文传入扫描。

另外，工作区配额只约束 API 写入。拥有 `exec` 权限的用户可以直接在容器内写 `/workspace`，不受该配额限制。若目标是硬资源上限，需要配合容器磁盘配额或定期巡检。

### P3-3 并发归档没有全局磁盘预算

- 位置：
  - `internal/sandbox/archive.go:117`
  - `internal/sandbox/archive.go:181-182`

`cleanupArchives` 在创建新归档前执行，但多个并发 `archiveDir` 可以同时通过清理并各自写出最多 512 MiB 的归档；`maxArchiveTotalBytes` 只在后续清理时生效。建议增加归档信号量和原子总字节预留，或在创建前按当前总量拒绝超限请求。

### P3-4 任务清理存在 N+1 查询

- 位置：`internal/sandbox/jobs.go:450-474`

`CleanupJobs` 对每个候选任务再次 `GetJob`，一批 500 条会产生 501 次查询。建议让 `ListFinishedJobsBefore` 返回足够字段，或在 SQL 中直接删除满足条件的行并返回删除结果。

### P3-5 搜索忽略 Scanner 错误

- 位置：`internal/sandbox/search.go:100-128`

`bufio.Scanner` 读取超过 `maxSearchLineBytes` 或发生 I/O 错误时，循环直接结束，`scanner.Err()` 没有检查，结果既没有错误也没有 `truncated` 标记。建议循环后检查 `scanner.Err()`，必要时设置 `truncated` 或返回错误。

### P3-6 会话和任务存活检查会产生大量内部 exec

- 位置：
  - `internal/sandbox/session.go:470-483`
  - `internal/sandbox/jobs.go:307-329`

每个空闲会话每 5 秒执行一次 `kill -0`，每个运行中的任务在轮询和每分钟 reconciliation 时也可能执行一次。128 个会话会达到约 25 次 exec/秒，任务轮询会额外放大。建议缓存最近的存活结果、降低检查频率，或通过一次 `docker top`/`ps` 批量检查多个 pid。

### P3-7 MCP 管理员缓存会延迟权限撤销

- 位置：`internal/mcp/server.go:156-175`

`keyIsAdmin` 缓存 30 秒。管理员被降级后，其现有 API key 在缓存过期前仍可通过 `handleContainerReset` 的管理员检查。建议在用户角色变更时主动失效缓存，或对 `container_reset` 等破坏性操作绕过缓存直接查库。

### P3-8 审计分页 offset 没有上限

- 位置：
  - `internal/httpapi/handlers_admin.go:96-115`
  - `internal/db/audit.go:37`

管理员可以传入极大的 `offset`，SQLite 需要扫描大量行。建议限制 `offset` 上限，或改为基于 `id` 的 keyset 分页。

### P3-9 登录路径缺少用户名长度早退

- 位置：`internal/httpapi/handlers_auth.go:112-134`

登录只做 `TrimSpace`，没有在查询数据库前拒绝超过 `auth.MaxUsernameLen` 的用户名。虽然限流 key 已哈希，超长用户名仍会进入数据库查询和 bcrypt 路径。建议在构造限流 key 前直接拒绝非法长度，与注册路径保持一致。

### P3-10 内部死代码和仅测试使用代码

- `internal/sandbox/session.go:675`：`readWindowRuntime` 已无生产调用。
- `internal/sandbox/secure.go:39`：`jobsDir` 只被测试使用。
- `internal/sandbox/jobs.go:169`：`jobStatus` 只被测试使用。
- `internal/db/jobs.go:151`、`internal/db/keys.go:108-134`、`internal/db/users.go:105-168`：若干 helper 只在测试中使用。

建议删除或移到 `_test.go`，避免生产二进制包含不可达路径，也减少后续维护误判。

### P3-11 配置未拒绝 bind 挂载分隔符

- 位置：
  - `internal/config/config.go:142-157`
  - `internal/sandbox/manager.go:366-370`

`Binds` 使用 `host:container` 字符串拼接。工作区或运行时路径如果包含 `:` 或 `,`，Docker 会按分隔符解析，可能挂载错误路径。建议在配置加载时拒绝包含 `:`、`,` 的路径，或改用 Docker 的 `Mounts` 结构。

## 7. 建议修复顺序

1. P1-1：收紧 `@transfers/` 兼容分支，确保归档只能由 `"archive"` 动作访问。
2. P2-1、P2-2、P2-5：修复会话误杀、任务终止确认和内部 exec 完成判断。
3. P2-3、P2-4：统一写路径配额，修复归档 TOCTOU。
4. P2-6：增加 Docker 惰性重连，避免启动顺序导致永久不可用。
5. P3：先处理配额 TOCTOU、归档全局预算和存活检查频率，再清理死代码和分页/搜索边界。

## 8. 结论

第五轮修复显著改善了会话取消、配额和资源边界。本轮的主要风险集中在“同一 id 的旧操作仍按 id 影响新资源”和“兼容入口与签名动作不一致”两类模式，以及写路径没有统一执行配额。建议在继续增加功能前先收紧这两个不变量，并补充对应的并发和 TOCTOU 回归测试。

## 9. 问题修复状态

本轮报告中的问题已在审查后处理，修复内容如下。

### 9.1 已修复

- P1-1：删除 `openDownload` 的 `@transfers/` 兼容分支，下载端点只接受普通工作区路径，归档统一走 `"archive"` 签名和 `/transfer/archive`。新增回归测试 `TestDownloadSignatureCannotOpenArchive`。
- P2-1：为每个 `shellSession` 增加随机 generation，`shell.pid`/`keep.pid` 记录 `pid generation`，`killSession` 只终止 generation 匹配的进程，旧命令无法误杀同 id 的新会话。新增 `TestParsePIDGeneration`。
- P2-2：`killJob` 在 pid 缺失或不可解析时先检查 `.exit`；有退出码则按实际结果结束，没有退出码则返回错误并保持 running。新增 `TestKillJobWithoutPIDKeepsRunning`。
- P2-3：工作区配额检查下沉到 `writeFileAtomic`，`WriteFile`、`WriteFileFrom` 和 `EditFile` 统一执行配额；编辑被拒绝时原文件保持不变。扩展 `TestWorkspaceQuotaRejectsOversizedWrite`。
- P2-4：归档在写 tar 头之前打开并校验文件；文件被替换为非普通文件时中止归档并删除临时文件，避免留下头已写、数据缺失的损坏 tar。
- P2-5：`execRaw` 在 attach 结束后轮询 `ContainerExecInspect` 直到 `Running=false`；仍在运行或上下文取消时返回明确错误，不再返回默认退出码。
- P2-6：Docker client 改为原子指针，`ensureDocker` 支持带 5 秒退避的惰性重连；`Ensure`、`Reset` 和 `ApplyNetwork` 都能在启动时 Docker 不可用后恢复，无需重启进程。
- P3-1：任务创建和密钥创建增加进程内配额互斥，缩小并发请求同时通过配额检查的窗口。跨进程部署仍需数据库事务或外部协调。
- P3-3：归档增加全局字节预留，`cleanupArchives` 返回磁盘占用，`archiveReserved` 计入并发中的归档，超过 `maxArchiveTotalBytes` 时拒绝新归档。
- P3-4：`CleanupJobs` 直接使用 `ListFinishedJobsBefore` 返回的完整行，移除了逐条 `GetJob` 的 N+1 查询。
- P3-5：搜索循环结束后检查 `scanner.Err()`；超长行标记为截断，其他读取错误向上返回。
- P3-7：`container_reset` 使用 `keyIsAdminNow` 绕过 30 秒管理员缓存，权限撤销立即生效。
- P3-8：审计分页 `offset` 在 HTTP 层和数据库层都限制为 100000。
- P3-9：登录在构造限流 key 和查询数据库前拒绝超过 `auth.MaxUsernameLen` 的用户名。
- P3-10：删除无生产调用的 `readWindowRuntime`。
- P3-11：配置加载时拒绝包含 `:` 或 `,` 的工作区和运行时路径，避免 Docker bind 分隔符解析错误。

### 9.2 保留项

- P3-2：`UploadAllowance` 仍是 O(n) 全量扫描，`WriteFile`/`WriteFileFrom` 也还没有请求上下文。硬资源上限仍需要容器磁盘配额或定期巡检。
- P3-6：会话和任务存活检查仍按现有频率执行内部 exec，尚未加入批量检查或结果缓存。
- P3-10：`jobsDir`、`jobStatus` 和部分数据库 helper 仍只被测试使用，保留以减少测试改动。

### 9.3 验证

- `gofmt -l .`：无输出。
- `git diff --check`：无输出。
- `go build ./...`：通过。
- `go vet ./...`：通过。
- `go test -race -count=1 -p 1 ./...`：全部通过（`auth`、`config`、`db`、`httpapi`、`iputil`、`mcp`、`perm`、`sandbox`）。
