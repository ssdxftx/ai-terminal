# AI Terminal 代码审查报告（第八轮）

- 审查日期：2026-12-10
- 审查对象：`github.com/ssdxftx/ai-terminal`
- 审查基线：`274fb33`（`feat: add single-image local runtime and harden sandbox`）
- 审查范围：`cmd/server`、`internal/auth`、`internal/config`、`internal/db`、`internal/httpapi`、`internal/iputil`、`internal/mcp`、`internal/perm`、`internal/sandbox`、`web`、`deploy`、`Dockerfile`、CI workflow、README
- 审查方式：逐文件阅读、路径与权限边界推演、并发与生命周期分析、资源预算核算、现有测试复核、手工 HTTP/MCP 复现
- 说明：本轮只做审查，未修改源码；报告外仅使用本地测试实例验证了部分运行时行为

## 1. 验证记录

- `gofmt -l .`：无输出
- `git diff --check`：无输出
- `go vet ./...`：通过
- `go test -race -count=1 -p 1 ./...`：全部通过
  - `internal/auth`：ok
  - `internal/config`：ok
  - `internal/db`：ok
  - `internal/httpapi`：ok，约 44.3 秒
  - `internal/iputil`：ok
  - `internal/mcp`：ok
  - `internal/perm`：ok
  - `internal/sandbox`：ok，约 6.5 秒
  - `cmd/server`、`web`：无测试文件
- `git status --short`：只有此前未跟踪的 `.monkeycode/`
- 工作区源码相对 `274fb33` 无改动
- 手工复现：
  - 向本地已部署实例发送不带 `Mcp-Session-Id` 的 `/mcp` 请求，body 为 100 KiB 的 `tools/call`
  - 返回 HTTP 413：`request body too large`
  - 带 session 的 Streamable 请求和 `/mcp/rpc` 不出现该问题

未把 `staticcheck`、`govulncheck` 作为本轮结论依据。CI 配置中已经包含 `govulncheck`。

## 2. 风险分级

| 等级 | 含义 |
| --- | --- |
| P0 | 可直接读取或改写宿主敏感文件、宿主提权、核心不可恢复损坏 |
| P1 | 数据丢失、跨用户拒绝服务、权限边界失效、管理员无法恢复 |
| P2 | 特定并发或生命周期条件下功能错误、资源越界、部分状态不一致 |
| P3 | 健壮性、可观测性、配置一致性、文档和纵深防御改进 |

本轮统计：P0 0 个，P1 3 个，P2 10 个，P3 18 个。

整体判断：本轮未发现可以直接从沙箱读取或改写宿主敏感文件的 P0 级逃逸。现有 `os.Root`、`O_NOFOLLOW`、HMAC 签名、CSRF、MCP 权限过滤和路径校验整体仍然有效。主要风险集中在破坏性重置顺序、跨用户资源耗尽、运行时控制文件完整性和旧版 MCP 兼容层。

## 3. P1 问题

### P1-1 重置在确认新容器可创建前就清空工作区和运行时

#### 位置

- `internal/sandbox/manager.go:741`：只预检镜像
- `internal/sandbox/manager.go:750-756`：删除旧容器和数据库元数据
- `internal/sandbox/manager.go:761-771`：清空工作区和运行时目录
- `internal/sandbox/manager.go:777`：最后才调用 `createLocked`
- `internal/sandbox/manager.go:583`：此时才解析 `AT_SANDBOX_MEMORY`
- `internal/sandbox/local.go:306-338`：local 分支先杀进程、清运行时和工作区，最后才写数据库元数据

#### 现象

Docker 模式下的执行顺序是：

1. `ensureImage` 只检查镜像是否存在。
2. 删除旧容器。
3. 删除数据库中的沙箱元数据。
4. 清理运行时会话和任务。
5. 如果 `wipe=true`，清空工作区和运行时目录。
6. 调用 `createLocked`，此时才解析内存配置、创建容器并启动。

`config.Load` 没有在启动阶段校验 `AT_SANDBOX_MEMORY`。如果该值非法，例如 `AT_SANDBOX_MEMORY=abc`，重置会先完成第 2 到第 5 步，然后在第 6 步失败。

#### 触发条件

- `AT_SANDBOX_MEMORY` 非法
- Docker daemon 在预检后不可用
- 镜像在预检后被删除
- 磁盘满
- 容器创建或启动失败
- 容器名被未受管容器占用，`removeByName` 返回错误
- `Reset(wipe=true)` 由 HTTP 或 MCP 管理员调用
- local 分支中数据库写入失败

#### 影响

- 工作区、任务日志、会话和归档在失败时已经不可恢复。
- `ApplyNetwork` 内部调用 `Reset(false)`，网络切换失败也会先删除旧容器，损失容器内软件和运行状态。
- 用户的错误信息只能说明“重置失败”，无法恢复旧状态。
- 现有测试没有覆盖“镜像存在但容器创建失败”的路径。

#### 建议

- 先用临时名称创建并启动新容器，确认成功后再删除旧容器、清空工作区并写入新元数据。
- 或者把工作区移动到可回滚的备份目录，创建成功后提交删除，失败时恢复。
- 在 `config.Load` 阶段校验 `AT_SANDBOX_MEMORY`、镜像名、网络模式和名称冲突。
- 增加测试：模拟容器创建失败，断言旧容器、数据库行和工作区文件仍然存在。

### P1-2 全局后台任务配额统计所有历史任务，单个用户可长期耗尽

#### 位置

- `internal/db/jobs.go:38-43`
- `internal/sandbox/jobs.go:231-247`
- `internal/sandbox/jobs.go:28-29`
- `internal/httpapi/handlers_dashboard.go:91-95`
- `internal/sandbox/jobs.go:604-608`

#### 现象

`CreateJobLimited` 使用两条计数条件：

```sql
(SELECT COUNT(*) FROM jobs WHERE status = 'running' AND user_id = ?) < ?
AND (SELECT COUNT(*) FROM jobs) < ?
```

第一个条件只统计运行中任务。第二个条件统计 `jobs` 表全部历史行。`checkJobQuota` 中的 `CountJobs` 同样是全表计数。

`CleanupJobs` 和 `/api/jobs/cleanup` 只删除 7 天前的任务，普通用户不能立即清理自己刚完成的任务。

#### 影响

- 普通用户可以先启动 100 个任务，等待它们完成或被 reconciliation 标记完成，释放运行时存储预留，再重复 10 轮，写入 1000 条完成记录。
- `maxJobsTotal=1000` 被耗尽后，所有用户，包括攻击者自己，都无法再启动后台任务。
- 完成任务的清理需要 7 天，形成跨用户长时间拒绝服务。
- `maxJobsPerUser` 只限制运行中任务，无法阻止历史行累积。
- 默认允许注册，普通用户自建带 `exec_background` 权限的密钥即可触发。

#### 建议

- 全局配额只统计 `status='running'`。
- 或者改成每用户总行数配额，并提供用户立即清理自己已完成任务的入口。
- 缩短普通用户可清理任务的保留期，或允许删除自己的任意非运行任务。
- 增加测试：完成 100 个任务后仍可继续启动；1000 条完成记录不应阻塞其他用户。

### P1-3 沙箱可直接写工作区和运行时目录，磁盘没有硬配额

#### 位置

- `internal/sandbox/manager.go:591-595`：工作区和运行时都以可写 bind mount 挂入沙箱
- `internal/sandbox/secure.go:40-47`：local 模式运行时目录为 `0770 + setgid`，sandbox 组可写
- `internal/sandbox/secure.go:281-347`：`AT_WORKSPACE_QUOTA` 只作用于 `writeFileAtomic`
- `internal/sandbox/exec.go:52-173`
- `internal/sandbox/local.go:107-171`
- `internal/sandbox/jobs.go:160-188`

#### 现象

工作区配额只覆盖 API 文件写入路径：

- `writeFileAtomic` 在写入前后调用 `UploadAllowance` 和 `adjustWorkspaceUsage`
- `exec` 直接执行任意命令，不经过工作区配额
- Docker 沙箱根文件系统默认可写
- local 模式的运行时目录由 sandbox 组可写
- 任务日志、归档和会话文件只做部分预算，没有文件系统硬配额

#### 影响

- 拥有 `exec` 权限的普通用户可以执行 `dd`、创建大文件、创建大量小文件，直接填满工作区或运行时所在磁盘。
- Docker 沙箱 rootfs 可写，独立沙箱容器也能填满宿主 Docker 存储。
- 运行时目录可写会破坏控制状态：用户可以改写 `jobs/*.exit`、`sessions/*/owner`、`transfers/*.tar.gz`，影响其他用户的任务状态、会话所有权和归档内容。
- `WorkspaceUsage` 超过 20 万条目会直接报错，沙箱可以先创建大量文件让后续 API 写入永久失败。
- 现有 `WorkspaceQuota` 无法阻止命令直接写盘，也不能阻止大量小文件消耗 inode。

#### 建议

- 给工作区、运行时和沙箱 rootfs 配置 OS 级磁盘配额，例如 XFS project quota、overlay2 `--storage-opt size` 或容量受限的卷。
- 把运行时目录拆分为“沙箱可写的会话/任务工作目录”和“控制进程只读/不可写的控制目录”。
- 任务和会话状态保存到数据库，运行时文件只作为缓存。
- 至少为 `exec` 写入的卷设置独立容量上限，不要只依赖 API 层 `WorkspaceQuota`。
- 增加磁盘满、文件数超限和运行时控制文件被篡改的测试。

## 4. P2 问题

### P2-1 `/mcp` 兼容层关闭请求体后继续读取，超过 64 KiB 的旧版请求返回 413

#### 位置

- `internal/mcp/legacy.go:29-47`
- 关键代码在 `legacy.go:35-36`

```go
_ = r.Body.Close()
r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(probe), limited))
```

`limited` 仍然包装已经关闭的原始 `r.Body`。当请求体超过 `legacyProbeBytes=64 KiB` 时，`statelessHandler` 读取完 probe 后继续读取 `limited`，得到读取错误，最终返回 413。

#### 复现

向本地测试实例发送：

```text
POST /mcp
Authorization: Bearer <valid-key>
Content-Type: application/json
Accept: application/json, text/event-stream
Mcp-Session-Id: 不设置
Body: 100 KiB tools/call
```

结果：

```text
HTTP/1.1 413 Request Entity Too Large
{"error":{"code":-32600,"message":"request body too large"},"id":null,"jsonrpc":"2.0"}
```

带 `Mcp-Session-Id` 的 Streamable 请求和 `/mcp/rpc` 不受影响。

#### 影响

- 旧版 SSE/无会话客户端无法通过 `/mcp` 发送较大的 `fs_write`、`fs_edit`、`exec_background` 等参数。
- 功能表现取决于客户端是否先建立 session，问题隐蔽。
- 现有 `TestMCPLongContentNotTruncatedByAudit` 只写入 300 字节，未覆盖 64 KiB 边界。

#### 建议

- 不在重新赋值前后关闭原始 body，让 `http.Server` 在 handler 返回后关闭。
- 或者使用只关闭原始 body 的 `ReadCloser` 包装 `MultiReader`。
- 增加超过 64 KiB 的旧版 `/mcp` 测试，覆盖 stateless 和 batch 请求。

### P2-2 会话 owner 文件内容非法或为 0 时，非管理员可以认领会话

#### 位置

- `internal/sandbox/session.go:221-244`

#### 现象

当前逻辑在 owner 文件存在且读取成功时，只有解析成功且值非 0 才执行所有权检查：

```go
ownerBytes, ownerErr := m.readRuntimeLimit("sessions/"+id+"/owner", 64)
if ownerErr == nil {
    if parsed, perr := strconv.ParseInt(...); perr == nil && parsed != 0 {
        if !access.Admin && parsed != access.UserID {
            return nil, ErrSessionForbidden
        }
        ownerID = parsed
    }
} else if m.sessionRuntimeExists(id) {
    if !access.Admin {
        return nil, ErrSessionForbidden
    }
}
```

如果 owner 文件存在但内容为 `0`、空字符串或非法数字，`ownerErr == nil`，但 `parsed == 0` 或解析失败，代码不会拒绝，随后用当前用户的 ID 覆盖 owner。

#### 触发条件

- 目标会话不在当前进程的 `m.sessions` 中，例如应用重启后、另一个实例创建的会话，或用户先占位后由另一个用户使用。
- 运行时目录可写：Docker 沙箱 root 可写 `/run/ai-terminal`；local 模式 sandbox 组对 `runtime/sessions` 有写权限。
- 攻击者知道会话 ID；运行时目录可以直接列出会话 ID。

#### 影响

- 非管理员可以认领并操作别人的持久会话，破坏会话所有权语义。
- 结合运行时目录可写，攻击者可以删除并重建 `owner` 文件后再调用同一 session id。
- 多实例部署下，内存会话表为空，owner 文件是唯一依据，风险更高。

#### 建议

- 对“owner 文件存在但无法解析为非零用户 ID”的情况，非管理员一律返回 `ErrSessionForbidden`，与 owner 缺失分支保持一致。
- 将 owner 保存到数据库，或使用数据库会话记录和不可伪造的 generation token。
- 运行时目录至少要让非控制用户无法改写 owner 文件；控制文件与命令可写目录分离。
- 增加测试：owner 内容为 `0`、空、非法字符串时，其他用户不能创建或认领会话。

### P2-3 运行时控制文件可写，任务和归档状态可被沙箱用户篡改

#### 位置

- `internal/sandbox/manager.go:591-595`
- `internal/sandbox/secure.go:40-47`
- `internal/sandbox/jobs.go:317-351`
- `internal/sandbox/session.go:997-1022`
- `internal/sandbox/archive.go:200-201`

#### 现象

以下控制文件被沙箱用户可写：

- `jobs/*.exit`：`refreshJobState` 直接信任其内容
- `jobs/*.pid`：任务终止和存活检查使用
- `sessions/*/owner`：会话所有权判断使用
- `sessions/*/shell.pid`：会话存活检查使用
- `transfers/*.tar.gz`：签名归档下载使用

Docker 沙箱以 root 运行，local 模式 sandbox 组可写运行时目录。

#### 影响

- 拥有 `exec` 权限的用户可以列出并改写其他用户的任务退出码，伪造任务完成或失败。
- 改写 `.exit` 可以让空闲回收认为任务已经结束，从而停止容器，杀死仍在运行的任务。
- 可以替换已签名下载 URL 指向的归档文件，造成归档内容完整性问题。
- 这些是单沙箱共享模型下的跨用户完整性问题，不是宿主逃逸。

#### 建议

- 任务和会话状态保存到数据库，运行时文件只作为缓存。
- 读取控制文件前用文件内容、PID、启动时间和随机令牌联合校验。
- 控制目录对沙箱只读，命令只获得专门的可写工作目录。
- 归档下载 URL 绑定归档内容哈希或使用不可预测的一次性文件名。
- 在文档中明确“运行时目录不是可信边界”，或为每个用户提供独立运行时目录。

### P2-4 工作区配额检查与写入不是原子操作

#### 位置

- `internal/sandbox/secure.go:286-299`
- `internal/sandbox/secure.go:344-345`
- `internal/sandbox/files.go:257-279`
- `internal/sandbox/files.go:210-247`

#### 现象

`writeFileAtomic` 先调用 `UploadAllowance` 计算剩余额度，写完临时文件并 rename 后才调用 `adjustWorkspaceUsage`。检查和写入之间没有预留或锁。

#### 影响

- 多个并发上传或 `fs_write` 可以同时看到相同剩余额度，最终总写入量超过 `WorkspaceQuota`。
- 4 个并发 200 MiB 上传最多可超出约 800 MiB。
- `workspaceUsageCacheTTL=5s` 期间由 `exec` 写入的数据不会反映到缓存，API 写入会基于过期值放行。
- `WorkspaceUsage` 超过 20 万条目会报错，沙箱可以通过大量文件让配额扫描失效。

#### 建议

- 在配额检查时预留字节数，写入成功或失败后释放或结算；预留和检查需要同一把锁或数据库事务。
- 对同一工作区的并发写入使用配额事务，或把配额统计放到独立数据库表。
- 在配额缓存过期后重新扫描，并在 `exec` 后至少按时间窗口失效缓存。
- 把文件数上限和字节上限分开处理。

### P2-5 注册成功不消耗注册限流额度，成功注册可以无限进行

#### 位置

- `internal/httpapi/handlers_auth.go:28-36`
- `internal/httpapi/handlers_auth.go:120`

#### 现象

`registerLimiter.fail` 只在 JSON 解析、用户名/密码校验、数据库错误等失败路径调用。成功注册后执行 `reset`，没有增加成功计数。

#### 影响

- 在默认 `AT_ALLOW_REGISTER=true` 下，攻击者可以持续成功注册新账号，每次成功都会清空限流状态。
- 每次注册都会执行 bcrypt 哈希和审计写入；`registerMu` 将注册串行化，吞吐下降，但可长期占用 CPU 和数据库。
- 用户表、会话表和审计表可被持续填充。

#### 建议

- 对成功注册也计数，使用独立的“成功注册速率限制”或每日上限。
- 不要因为成功注册立即清空限流窗口。
- 为实例设置用户数上限，或默认关闭公开注册并要求管理员创建用户。

### P2-6 `envBool` 对非法值静默回退默认值，安全开关可能失效

#### 位置

- `internal/config/config.go:61-70`
- `internal/config/config.go:224`

#### 现象

例如：

```bash
AT_ALLOW_REGISTER=off
```

`strconv.ParseBool("off")` 返回错误，`envBool` 直接返回默认值 `true`。

#### 影响

- `AT_ALLOW_REGISTER=off` 仍然允许注册。
- 其他布尔配置拼写错误不会阻止启动，也不会有告警。
- 安全敏感开关出现“配置看似关闭、实际开启”的行为。

#### 建议

- 对 `AT_ALLOW_REGISTER`、`AT_SECURE_COOKIES` 等安全敏感布尔值，解析失败应返回配置错误并拒绝启动。
- 在启动日志中输出最终生效值，避免配置拼写错误静默生效。
- 增加测试：`off`、`yes`、空字符串和非法值的行为。

### P2-7 归档创建锁提前释放，并发归档可绕过数量和瞬时空间预期

#### 位置

- `internal/sandbox/archive.go:186-201`
- `internal/sandbox/archive.go:150-171`
- `internal/sandbox/archive.go:304-359`
- `internal/mcp/server.go:255-260`
- `internal/mcp/tools.go:396-405`

#### 现象

`archiveMu` 只在 `cleanupArchives`、预算检查和预留期间持有，创建归档文件时已经释放。`cleanupArchives` 只统计磁盘上已存在的归档，无法统计正在创建中的归档。`download_url` 不在 `isFSBoundTool` 列表中，没有全局或每用户并发限制。

另外，`maxArchiveBytes` 只累计普通文件大小，目录头和空目录不计入总字节数。

#### 影响

- 多个并发的 `download_url` 可以同时创建超过 `maxArchiveCount=32` 的归档。
- 在清理逻辑运行前，瞬时归档数量和磁盘占用可以超过预期。
- 大量空目录归档可以消耗 CPU、磁盘 inode 和 tar 处理时间。
- 归档预算没有覆盖实际压缩输出大小和 tar 头开销。

#### 建议

- 在创建归档期间持有归档槽位或预留计数，创建完成后再释放。
- 为 `download_url` 增加全局和每用户并发限制，或把它纳入统一的 FS 并发预算。
- 统计 tar 头、目录项和实际输出文件大小，或对空目录数量单独设限。
- 增加并发归档测试，断言归档数量和临时空间不会超过上限。

### P2-8 本地模式的 `prepareLocalDirs` 和工作区清理会跨挂载点操作

#### 位置

- `internal/sandbox/local.go:253-283`
- `internal/sandbox/manager.go:933-965`
- `internal/sandbox/secure.go:396-435`

#### 现象

`prepareLocalDirs` 使用 `filepath.WalkDir` 遍历工作区和运行时目录，没有检查设备号；`wipeWorkspace` 和 `removeAllContext` 也会进入目录树中的挂载点。镜像入口脚本使用 `find -xdev`，应用内实现没有保持同样约束。

#### 影响

- 如果工作区中嵌套了 bind mount 或其他挂载，本地模式 root 控制进程会对挂载目标执行 `Lchown`、`chmod`、删除。
- 会造成工作区外文件权限变化或数据删除。
- 这不是沙箱用户可直接制造的挂载，但配置文件错误或平台预置挂载会触发。

#### 建议

- 使用 `unix.Statfs` 比较设备号，跳过不同设备或跨挂载点目录。
- 与入口脚本的 `find -xdev` 行为保持一致。
- 对工作区中的挂载点明确拒绝或记录告警。
- 增加测试：在工作区中模拟子挂载或不同设备目录，断言不会被 chown、chmod、删除。

### P2-9 多实例下首个管理员和最后一个管理员保护存在竞态

#### 位置

- `internal/httpapi/handlers_auth.go:59-105`
- `internal/httpapi/handlers_admin.go:71-72`
- `internal/db/users.go:120-161`

#### 现象

`registerMu` 和 `adminMu` 都是进程内互斥。`CountUsers` 与 `CreateUser` 之间没有数据库事务；多个应用实例共享同一 SQLite 数据库时，两个请求可以同时看到用户数为 0，然后分别用不同用户名创建两个管理员。

`UpdateUserAtomic` 里的最后管理员检查在一个事务里，但 `adminMu` 只串行化单进程；两个实例同时降级两个管理员时，仍可能都通过“当前管理员数大于 1”的检查。

#### 影响

- 初始化阶段可能出现多个首个管理员。
- 最后一个管理员保护可能被跨实例绕过，导致没有管理员。
- 多实例部署也是当前容器标签、实例 ID 设计所支持的场景，因此需要数据库级约束。

#### 建议

- 在数据库事务中使用 `BEGIN IMMEDIATE` 或单条 `INSERT ... SELECT ... WHERE NOT EXISTS` 完成首个管理员创建。
- 对最后一个管理员保护使用数据库级写事务或唯一约束。
- 如果产品只支持单实例，应在文档和启动检查中明确拒绝多实例共享数据库。

### P2-10 设置更新与网络切换不是整体原子操作

#### 位置

- `internal/httpapi/handlers_admin.go:203-240`

#### 现象

代码先把 `allow_register`、访问策略和网络设置一次性写入数据库，然后调用 `ApplyNetwork`。网络应用失败时只回滚网络设置和内存网络模式，访问策略和注册开关保持已提交状态。

#### 影响

- 客户端收到 400，但部分设置已经生效，界面状态与实际状态不一致。
- 如果网络切换失败在容器重建后发生，可能同时存在“设置已改、容器未重建”的中间状态。
- 审计日志只记录部分成功操作。

#### 建议

- 先应用网络，再提交数据库设置；或者把所有设置变更做成可回滚事务。
- 网络失败时回滚全部设置，或明确返回“部分成功”并列出已生效项。
- 把网络应用和设置写入拆成两个阶段，失败时以数据库快照恢复。

## 5. P3 问题与优化项

| 编号 | 位置 | 问题 | 建议 |
| --- | --- | --- | --- |
| P3-1 | `internal/db/db.go:24-54` | `-wal`/`-shm` 的符号链接检查在 `sql.Open`、`Ping`、`migrate` 之后；检查前 SQLite 可能已跟随链接。 | 在打开数据库前检查 sidecar；`Chmod` 失败不要静默忽略。 |
| P3-2 | `internal/sandbox/local.go:475-512` | `AT_LOCAL_ALLOW_HOST=1` 时 `localStats` 读取宿主 cgroup 和 `/proc/net/dev`，指标不是沙箱级。 | 标注为容器级指标，或只在容器内启用；主机模式拒绝 metrics 或明确说明。 |
| P3-3 | `internal/mcp/server.go:230-252` | 每次 MCP 调用都写审计，没有每 key 请求速率限制；`/mcp/rpc` 的 batch 也没有消息数量上限。 | 增加每 key 请求/审计速率和 batch 数量限制。 |
| P3-4 | `internal/httpapi/handlers_dashboard.go:85-95`、`internal/sandbox/jobs.go:604-608` | 普通用户清理自己的任务也会触发全局 `RefreshRunningJobs`，可被反复调用放大内部 exec。 | 按用户过滤 reconciliation，或限制清理频率。 |
| P3-5 | `internal/sandbox/jobs.go:160-188`、`internal/sandbox/archive.go:304-359` | `jobsStorageUsage` 和 `cleanupArchives` 遍历运行时目录没有条目上限/超时；沙箱可直接创建大量文件。 | 增加条目上限、上下文取消和目录深度限制。 |
| P3-6 | `internal/sandbox/exec.go:78-92` | Docker `timeout` 参数用 `int(timeout.Seconds())`，1.5s 会变成 1s。 | 使用更精确的超时参数，避免子秒截断；补充边界测试。 |
| P3-7 | `README.md:63-72`、`deploy/install.sh:45` | 单镜像运行示例缺少 `--cap-drop ALL`、`--cap-add` 最小集合和 `AT_BOOTSTRAP_TOKEN`；install 输出示例也不完整。 | 文档和安装输出统一使用最小权限、bootstrap token 和明确的安全说明。 |
| P3-8 | `deploy/install.sh:5-11` | `AT_DATA_HOST` 没有强制绝对路径，也没有与 `safe_path` 同等的规范化检查。 | 复用应用侧校验，拒绝相对路径、符号链接和危险目录。 |
| P3-9 | `internal/config/config.go:144-189`、`deploy/entrypoint.sh:66` | 应用配置没有拒绝“数据目录位于工作区内部”，入口脚本却拒绝，直接运行二进制时行为不一致。 | 在 `config.Load` 增加同样的关系检查。 |
| P3-10 | `internal/sandbox/files.go:38-53` | `Resolve` 只做词法拼接，不解析符号链接；当前只用于 `Stat`，但导出后容易被未来代码直接拿去 `os.Open`。 | 取消导出，或返回受限的 `os.Root`/文件句柄，避免误用。 |
| P3-11 | `web/app.js:33-39` | `decodeURIComponent` 遇到畸形 `at_csrf` cookie 会抛异常，导致所有写请求失败。 | `try/catch` 后回退为空值并重新获取 token。 |
| P3-12 | `internal/httpapi/server.go:298-305` | 未知 `.js`/`.css` 请求也会回退 `index.html`，返回 200 HTML，容易掩盖资源路径错误。 | 只对无扩展名的 SPA 路由回退。 |
| P3-13 | `internal/mcp/server.go:44-52`、`:197-210` | `adminCache` 和 `touched` map 没有容量上限；开放注册下用户/密钥数量增长会累积内存。 | 增加 TTL 清理和最大条目数。 |
| P3-14 | `internal/httpapi/server.go:84-93` | `streamGuard` 按 `key.UserID` 计数，注释写的是每 key；实际是每用户。 | 改成 `key.ID`，或修正注释和文档。 |
| P3-15 | `internal/httpapi/handlers_transfer.go:150-155` | 上传并发信号量是全局 4，没有每用户限制；慢上传可以阻塞其他用户。 | 增加每用户上传并发和速率限制。 |
| P3-16 | `internal/sandbox/archive.go:150-171` | `maxArchiveBytes` 不统计目录头、空目录和 tar 开销。 | 统计实际输出大小或对目录项数量单独限制。 |
| P3-17 | `cmd/server/main.go:71-75` | local 模式只检查 `/var/run/docker.sock` 和 `/run/docker.sock`，自定义路径的 Docker socket 不会被发现。 | 检查 `DOCKER_HOST` 和常见自定义路径，或在文档中要求不要挂载 socket。 |
| P3-18 | `internal/sandbox/local.go:253-283`、`deploy/entrypoint.sh:79-82` | 两者都会递归处理整个工作区，启动成本随文件数增长；入口脚本用 `find`，应用用 `WalkDir`，行为不完全一致。 | 限制启动扫描条目数，或把目录准备做成一次性标记和增量修复。 |

## 6. 已确认仍然有效的边界

以下防护仍然有效，本轮未发现可绕过的路径：

- `os.Root` 与 `O_NOFOLLOW` 组合覆盖了工作区、运行时控制文件的常规读写；绝对符号链接、越界相对链接和 `..` 会被拒绝。
- FIFO、设备文件和符号链接在 `fs_read`、`fs_search`、归档、任务日志读取等路径上被拒绝或跳过。
- MCP 权限过滤在 mcp-go v1.7 的调用期执行，隐藏工具不能通过直接构造 `tools/call` 调用。
- `container_reset` 有 tool filter 和 `keyIsAdminNow` 双重检查。
- 会话 token 和 API key 只保存哈希；密码使用 bcrypt；CSRF 使用双提交 cookie。
- 签名 URL 使用 HMAC，动作、路径和过期时间都参与签名；下载、归档、上传、预览、站点之间不能混用签名。
- 签名链接不信任请求 Host；未配置 `AT_PUBLIC_URL` 时返回相对路径，避免把签名链接指向攻击者域名。
- HTML 预览使用 sandbox CSP；SVG 强制下载并附加 CSP；静态站点限制在签名目录内。
- SQLite 查询使用参数绑定；动态 SQL 只用于固定的表名/列名迁移。
- 前端主要输出经过 `esc`，CSP 禁止内联脚本；HTML 预览运行在不透明源。
- 单进程内最后管理员保护正常，测试 `TestCannotDemoteLastAdmin` 通过。

## 7. 测试覆盖缺口

现有测试没有覆盖本轮最重要的几个场景：

- 重置过程中新容器创建失败时，旧工作区、旧容器和数据库元数据应当保留。
- 后台任务完成 1000 条后，全局配额是否阻塞所有用户。
- 沙箱命令直接写入工作区或运行时目录时，磁盘和文件数是否受到硬限制。
- 旧版 `/mcp` 无 session、请求体超过 64 KiB 的 stateless 和 batch 请求。
- 会话 owner 文件内容为 `0`、空、非法字符串时，非管理员不能认领。
- 并发上传或 `fs_write` 是否能让总用量超过 `WorkspaceQuota`。
- 多实例同时创建首个管理员、同时降级最后管理员。
- 本地模式工作区中存在嵌套挂载点时，`prepareLocalDirs` 和 `wipeWorkspace` 不越过挂载边界。
- 设置更新中网络应用失败时，数据库设置是否全部回滚。

## 8. 建议修复顺序

1. 修 P1-1：把重置改成“新容器创建并启动成功后再删除和清空”，避免管理员误操作造成不可恢复的数据丢失。
2. 修 P1-2：把全局后台任务配额改为只统计运行中任务，或提供用户可用的即时清理路径。
3. 修 P1-3：明确磁盘和运行时目录的硬边界；至少把控制文件和命令可写目录分离，并在部署层强制磁盘配额。
4. 修 P2-1 和 P2-2：恢复旧版 `/mcp` 大请求，并拒绝非法/零值 owner 文件。
5. 处理 P2-3 至 P2-10：运行时完整性、配额原子性、注册限流、配置解析、归档并发、多实例竞态和设置回滚。
6. 处理 P3：可观测性、资源预算、配置一致性和文档安全示例。

## 9. 审查结论

当前代码在路径隔离、认证、签名和权限过滤方面具备较好的纵深防御，现有测试也能覆盖大部分基础边界。剩余风险主要来自三个方向：

- 破坏性操作在确认新环境可用之前执行。
- 资源配额只覆盖部分入口，命令和运行时目录可以绕过 API 预算。
- 单沙箱共享模型下，运行时控制文件成为跨用户完整性边界。

建议在继续增加功能前，先完成 P1 的三项修复，并为 P2 中的资源、并发和兼容性场景补充回归测试。完成这些工作后，再考虑多实例部署或强多租户场景。
## 10. 本轮处理记录

处理日期：2026-12-10。本轮已按报告完成代码修改，未提交 Git。

### 10.1 处理结果

| 编号 | 状态 | 处理内容 |
| --- | --- | --- |
| P1-1 | 已修复 | Docker 重置改为先创建并启动临时容器，成功后再移走旧容器、改名并清理；`AT_SANDBOX_MEMORY` 和镜像在破坏性操作前校验。local 重置先写数据库元数据，再终止进程和清空。 |
| P1-2 | 已修复 | 全局任务配额只统计 `status='running'`；普通用户可通过 `/api/jobs/cleanup` 立即清理自己的已完成任务，用户清理不再触发全局 reconciliation。 |
| P1-3 | 部分修复 | `transfers` 归档目录改为控制进程私有，Docker 额外只读挂载；任务 `.exit` 在进程仍存活时不再被信任；工作区配额加入预留，命令执行后失效缓存。磁盘硬配额仍依赖部署层 cgroup/XFS/卷配额，应用层无法完全替代。 |
| P2-1 | 已修复 | 旧版 `/mcp` 探测后不再关闭原始请求体，使用可关闭的回放包装，超过 64 KiB 的 stateless 请求不再误报 413。 |
| P2-2 | 已修复 | owner 文件存在但为 0、空或非法值时，非管理员一律拒绝认领。 |
| P2-3 | 部分修复 | 归档目录对沙箱私有/只读；伪造 `.exit` 时检查 wrapper PID 是否仍存活；owner 非法值拒绝。运行时 jobs/sessions 仍对沙箱可写，彻底隔离需要数据库化控制状态或独立用户/容器。 |
| P2-4 | 已修复 | 工作区写入改为带预留的配额检查，扫描与预留串行化，并发上传不能同时读取同一剩余额度。 |
| P2-5 | 已修复 | 成功注册也消耗注册限流额度，不再通过成功注册重置窗口。 |
| P2-6 | 已修复 | `AT_ALLOW_REGISTER`、`AT_SECURE_COOKIES` 使用严格布尔解析，非法值启动失败；`AT_SANDBOX_MEMORY` 启动时解析校验。 |
| P2-7 | 已修复 | 归档创建使用临时文件和原子改名；加入进行中归档计数和并发槽位；`download_url` 纳入文件类工具并发；tar 头和目录项计入预算。 |
| P2-8 | 已修复 | 本地目录准备、工作区清理和递归删除比较设备号，跨挂载点跳过或拒绝；运行时 `transfers`/`tmp` 不再被 chown 给 sandbox。 |
| P2-9 | 已修复 | 首个管理员使用原子 `INSERT ... SELECT ... WHERE NOT EXISTS`；最后管理员降级改为单条条件 UPDATE，跨进程由 SQLite 写锁串行化。 |
| P2-10 | 已修复 | 设置更新先应用网络，再提交全部数据库设置；数据库失败时回滚网络。 |
| P3-1 | 已修复 | 数据库打开前检查 DB/WAL/SHM 符号链接；Chmod 失败不再静默忽略。 |
| P3-2 | 已修复 | local 指标增加 `scope`；直接宿主运行不再把宿主 cgroup/网络数据伪装成沙箱指标。 |
| P3-3 | 已修复 | MCP 工具调用增加每 key 每分钟上限；batch 消息数量限制为 100。 |
| P3-4 | 已修复 | 普通用户清理任务不再触发全局 running job reconciliation。 |
| P3-5 | 已修复 | 任务目录和归档目录扫描增加条目上限，超限失败关闭。 |
| P3-6 | 已修复 | Docker `timeout` 参数保留毫秒精度，不再把 1.5s 截断为 1s。 |
| P3-7 | 已修复 | README 和安装脚本示例加入 `--cap-drop ALL`、最小 capability、资源限制和 `AT_BOOTSTRAP_TOKEN`。 |
| P3-8 | 已修复 | `AT_DATA_HOST` 强制绝对路径并规范化。 |
| P3-9 | 已修复 | 配置加载拒绝数据目录位于工作区或运行时目录内部。 |
| P3-10 | 已修复 | `Resolve` 改为包内 `resolve`，避免未来调用方误用词法路径。 |
| P3-11 | 已修复 | 畸形 CSRF cookie 解码失败时回退为空值。 |
| P3-12 | 已修复 | 只有无扩展名路径回退 SPA；缺失 `.js`/`.css` 返回 404。 |
| P3-13 | 已修复 | `adminCache`、`touched` 和 MCP 限流窗口增加容量上限。 |
| P3-14 | 已修复 | MCP 流并发改为按 key ID 计数，与注释一致。 |
| P3-15 | 部分修复 | 上传增加每 IP 并发限制；签名 URL 本身不携带用户身份，因此当前实现按来源 IP 而不是用户 ID 限流。 |
| P3-16 | 已修复 | 归档预算计入 tar 头和目录项。 |
| P3-17 | 已修复 | local 模式检查 `DOCKER_HOST=unix://...` 指向的自定义 Docker socket。 |
| P3-18 | 部分修复 | 应用侧本地目录准备增加 20 万条目上限；入口脚本仍使用一次性 `find -xdev`，未增加条目计数。 |

### 10.2 新增回归测试

- 配置：非法布尔值、非法内存值、数据目录位于工作区内部。
- 数据库：全局任务配额排除已完成任务、首个管理员原子创建、最后管理员原子保护、WAL 符号链接预先拒绝。
- MCP：超过 64 KiB 的旧版 stateless 请求不被误判为 413。
- 会话：owner 文件为 0 时其他用户不能认领。
- 工作区：并发写入不能突破配额。
- 本地重置：非法内存配置在清空工作区前失败。

### 10.3 验证结果

- `gofmt -l .`：无输出
- `git diff --check`：无输出
- `go build ./...`：通过
- `go vet ./...`：通过
- `go test -count=1 -p 1 ./...`：全部通过
- `go test -race -count=1 -p 1 ./...`：全部通过
- `sh -n deploy/entrypoint.sh`、`bash -n deploy/install.sh`、`node --check web/app.js`：通过
- 手工验证 Docker 嵌套只读挂载：`/run/ai-terminal/transfers` 在沙箱内为只读文件系统

### 10.4 仍需部署层或后续架构处理

- 工作区、运行时和 Docker rootfs 的硬磁盘配额仍需 XFS project quota、overlay2 存储配额、独立受限卷或宿主 cgroup/文件系统策略；应用层只能限制 API 写入和归档生成。
- P2-3 的 jobs/sessions 控制文件仍与命令共享可写运行时目录。单沙箱模型下，拥有 `exec` 权限的用户仍可能影响同沙箱其他用户的任务显示或会话状态。强多租户需要每个用户独立实例，或把任务/会话控制状态迁移到数据库并移除可写控制文件。
- P3-15 的签名上传 URL 不含用户身份，当前只能按 IP 限制；如需按用户限流，需要扩展签名载荷和调用方。
