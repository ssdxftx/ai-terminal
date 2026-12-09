# AI Terminal 代码审查报告（第三轮）

- 审查日期：2026-12-08
- 审查对象：`github.com/ssdxftx/ai-terminal`
- 审查基线：`3d0ee90`（`main`）
- 审查范围：当前工作区未提交改动（35 个文件，`+1067/-291`），重点覆盖 `internal/sandbox`、`internal/httpapi`、`internal/db`、`internal/config`、`internal/mcp`、`cmd/server`、部署文件与文档。
- 审查方式：逐文件 diff 阅读、关键调用链核对、并发/生命周期推演、现有测试与追加动态验证。
- 验证命令：
  - `gofmt -l .`
  - `git diff --check`
  - `go vet ./...`
  - `go test -race -count=1 ./...`
  - `go build ./...`
- 验证结果：以上命令全部通过。`staticcheck` 因本机二进制基于 Go 1.25、项目使用 Go 1.26 而无法运行。
- 动态验证：在本地 `ai-terminal-sandbox:alpine` 容器内执行 `ulimit -f 65536` 后写入 80 MiB 文件，实际在 33554432 字节处触发 `File size limit exceeded`，确认本轮常量对应 32 MiB 文件上限。
- 说明：审查阶段没有修改源码；随后根据本报告完成了修复，修复记录见第 8 节。

## 1. 执行摘要

上一轮列出的 FIFO/特殊文件、Reset 清理、会话所有权、Host 头、访问撤销、限流内存上限、原子更新、归档限制、生命周期锁和容器精确删除等修复大部分已经落地，`go test -race` 全通过。

本轮仍发现 2 个 P0 级问题，集中在全局文件大小限制和宿主路径边界；另有 4 个 P1 级问题，主要集中在后台任务清理、空闲回收和生命周期锁。它们中的多数是修复过程中引入的新行为，现有测试没有覆盖。

风险分级沿用上一轮：

| 等级 | 含义 |
| --- | --- |
| P0 | 可导致核心功能不可用、宿主数据被暴露或删除，需优先修复 |
| P1 | 可导致任务数据丢失、错误终止容器、管理员无法恢复、跨用户状态泄露 |
| P2 | 可导致功能异常、部分更新、资源上限被绕过、特定条件下的竞态 |
| P3 | 健壮性、兼容性、文档和纵深防御改进 |

## 2. P0 问题

### P0-1 全局 `ulimit -f 65536` 把用户写入限制到 32 MiB

- 位置：
  - `internal/sandbox/exec.go:83`
  - `internal/sandbox/jobs.go:75`
  - `internal/sandbox/session.go:232`
- 现象：

  `Exec`、持久会话和后台任务都在用户命令前执行 `ulimit -f 65536`。`RLIMIT_FSIZE` 会被所有子进程继承，因此所有普通文件写入都受 32 MiB 限制，日志、构建产物、下载、模型文件和依赖安装都受影响。该限制来自 shell 的 512 字节块单位，动态验证结果与代码常量一致。

  `README.md:297` 只说明它用于“后台任务日志和会话输出”，实际作用域远大于文档描述。归档上限是 512 MiB、上传上限是 200 MiB，与 32 MiB 的写入限制互相矛盾。

- 影响：

  `apk add`、`npm install`、`pip install`、编译、下载数据集等日常操作会在 32 MiB 处失败，用户命令收到 `SIGXFSZ` 或 `EFBIG`。这是一个默认配置下的核心功能回归。

- 建议：

  移除用户命令上的全局 `ulimit -f`。把输出限制放到消费端：对 `Exec` 使用有界缓冲，对后台日志使用大小上限和截断/轮转，对会话输出使用已有的窗口读取与截断。需要限制磁盘占用时，使用容器或宿主磁盘配额，并把限制值与上传、归档上限保持一致。

- 验证建议：

  增加一个不需要 Docker 的单元测试覆盖输出消费端；增加一个容器内写入大于 64 MiB 文件的集成测试，确认正常写入不再被截断。

### P0-2 工作区/运行时路径仍允许敏感目录，`Reset` 可清理符号链接目标

- 位置：
  - `internal/config/config.go:225-235`：`/root`、`/home` 已从禁止列表移除，精确路径 `/root`、`/home`、`/tmp`、`/var`、`/opt` 均允许。
  - `internal/config/config.go:210-221`：`EnsureDirs` 使用原始路径，未对 `DataDir` 做宿主路径校验。
  - `internal/config/config.go:272-279`：`restrictDir` 使用 `os.Chmod`，会跟随符号链接；只跳过精确的 `/root`、`/home` 等共享目录。
  - `internal/sandbox/manager.go:285-286`：工作区与运行时目录直接作为 bind mount source。
  - `internal/sandbox/manager.go:406-430`、`internal/sandbox/manager.go:510-523`：`Reset` 和 `wipeDir` 未调用 `ensureHostDir`，也没有拒绝工作区符号链接。
  - `internal/sandbox/secure.go:84-94`：`openWorkspaceRoot` 直接对配置路径调用 `os.OpenRoot`，会跟随工作区符号链接。

- 现象：

  1. 设置 `AT_SANDBOX_WORKSPACE=/home` 或 `/root` 可以通过 `validateHostDir`。`Ensure` 的 `ensureHostDir` 只检查它是目录，随后把整个 `/home` 或 `/root` 绑定到容器 `/workspace`，拥有 `exec` 权限的用户可以读写宿主家目录。
  2. 设置 `AT_RUNTIME_DIR=/home` 或 `/root` 同样能把宿主家目录绑定到 `/run/ai-terminal`。
  3. 工作区路径可以是符号链接，例如 `/opt/ws -> /home/alice`。`canonicalHostPath` 把目标解析为 `/home/alice` 并通过校验；文件工具通过 `openWorkspaceRoot` 直接操作目标；`Reset(ctx, true)` 的 `wipeDir` 会遍历并删除 `/home/alice` 的内容。
  4. `DataDir` 没有被 `validateHostDir` 校验；`restrictDir` 对符号链接执行 `os.Chmod` 会修改目标目录权限。

- 影响：

  这是一条配置错误即可触发的宿主数据泄露和破坏路径。管理员本意是使用专用工作区，实际却可能把宿主家目录暴露给容器，或在 Reset 时删除宿主机文件。

- 建议：

  - 对工作区、运行时目录和 `DataDir` 统一使用 `canonicalHostPath` 校验，并拒绝精确的 `/`、`/root`、`/home`、`/tmp`、`/var`、`/opt`、`/srv` 等共享根目录，同时保留其专用子目录。
  - 在 `Load`、`EnsureDirs`、`openWorkspaceRoot` 和 `Reset` 中拒绝工作区/运行时根路径本身是符号链接；`restrictDir` 先 `Lstat`，拒绝或跳过符号链接，再对规范化后的真实路径 chmod。
  - `Reset` 进入删除流程前重新执行 `ensureHostDir(m.cfg.SandboxWorkspace, "workspace")`，并用 `openWorkspaceRoot` + 受限删除替代直接 `wipeDir`。
  - 增加测试覆盖精确 `/root`、`/home`、`/tmp`，以及“工作区符号链接 + Reset(wipe=true)”场景。

## 3. P1 问题

### P1-1 `CleanupJobs` 会删除仍在运行的长任务，并把状态改为 failed

- 位置：
  - `internal/sandbox/jobs.go:314-347`
  - `internal/db/jobs.go:144-150`
- 现象：

  `CleanupJobs` 现在按 `created_at < cutoff` 取记录，遇到 `running` 直接 `SetJobFinished(..., "failed")` 并删除数据库行和 `.sh/.log/.exit/.pid` 文件。旧实现按 `finished_at` 判断并跳过 `running`。

  一个启动超过 7 天的服务、训练任务或长轮询进程，执行一次管理员清理后会被标记为失败，pid 文件和日志被删除，进程仍在容器内运行。随后 `CountRunningJobs` 归零，空闲回收可能停止容器并杀死该进程。一个很久以前创建但最近才完成的任务，也会因为 `created_at` 过期而被删除。

- 建议：

  清理前先对候选 running 任务执行 `RefreshRunningJobs`/`jobGone`，仍然存活的任务跳过；只删除终态任务，并用 `finished_at < cutoff` 作为保留依据。新增“创建很早但刚刚完成”和“创建很早但仍在运行”的回归测试。

### P1-2 `reapIdle` 重启后不回收，且共享 RLock 会与 `Ensure` 竞争

- 位置：
  - `internal/sandbox/manager.go:577-621`
  - 关键行：`manager.go:589-591`、`manager.go:604-620`
- 现象：

  1. 进程重启后 `m.lastUsed` 为零，代码先从 `sandbox_meta.LastUsedAt` 取到旧时间；随后在 `lifecycle.RLock` 内再次执行 `last = m.lastUsed`，又把零值覆盖回来并直接返回。若重启后没有发生一次 `Ensure`，已有的空闲容器永远不会被回收。
  2. `reapIdle` 使用 `RLock`，与 `Exec`、`ExecSession`、`StartBackground`、`Stats` 共享读锁。回收器可以在读取旧 `meta` 后，与一个正在重建容器的 `Ensure` 并发执行；随后用旧 `ContainerID` 和 `Status=stopped` 覆盖 `sandbox_meta`，并可能停止刚创建的新容器。
- 建议：

  回收决策和停止操作使用 `lifecycle.Lock` 独占；拿到写锁后重新读取 `sandbox_meta`；保留 `LastUsedAt` 回退，或在 `New` 初始化 `lastUsed`。把 `CountRunningJobs`/`active` 的最终检查放在同一把写锁内。

### P1-3 生命周期读锁覆盖整个命令，`Reset`/网络切换无法中断挂起命令

- 位置：
  - `internal/sandbox/exec.go:65-66`
  - `internal/sandbox/session.go:120-121`
  - `internal/sandbox/jobs.go:59-60`
  - `internal/sandbox/stats.go:23`
  - `internal/sandbox/manager.go:410-411`
- 现象：

  `Exec`、`ExecSession`、`StartBackground` 和 `Stats` 在整段命令执行期间持有 `lifecycle.RLock`，最长可达 `maxExecTimeout = 1h`。`Reset`/`SetNetwork` 需要 `lifecycle.Lock`，会被挂起命令阻塞；Go 的 `RWMutex` 在写者等待后还会阻塞新的读者，导致其他执行、状态查询和后台任务一起排队。HTTP 层对 `/api/sandbox/reset` 和 `/api/settings` 只有 60 秒写超时，管理员会先看到超时，操作随后才完成，重试可能再次触发 Reset。

- 建议：

  只在 `Ensure` 和获取 `ContainerID` 期间持有读锁，命令执行阶段释放；Reset 使用独立的取消机制或容器代际号，强制删除容器并让在途 exec 正常失败。若暂时不重构，至少限制 `maxExecTimeout`，并为 Reset 提供异步 202 响应和操作状态。

### P1-4 运行时目录共享使任务/会话所有权只停留在 API 层

- 位置：
  - `README.md:304`（已说明）
  - `internal/sandbox/jobs.go:72-93`
  - `internal/sandbox/session.go:139-169`
  - `internal/sandbox/manager.go:285-286`
- 现象：

  运行时目录以可写方式挂载到 `/run/ai-terminal`，所有拥有 `exec` 权限的用户都在同一个容器内。任意用户可以读取其他用户的 `jobs/*.log`、`sessions/*/out`、会话 pid 和归档文件，也可以修改 `.exit`、`.pid`、`start.sh` 和 FIFO，从而影响其他用户的任务状态、终止其进程或接管会话。任务/会话 owner 校验只能约束 MCP/HTTP API，不能约束容器内的用户。

  这不是本轮新增的代码缺陷，README 已经把它记录为单容器共享模型的残余风险，但它使 P1 级所有权修复的实际隔离效果有限。

- 建议：

  需要真正的多用户隔离时，为每个用户使用独立容器和独立运行时目录；至少将运行时目录改为每个用户独立挂载，并禁止容器内跨用户访问。若产品定位是单用户/完全可信用户，应在 README 和 UI 中明确声明。

## 4. P2 问题

### P2-1 `CloseSession` 与 `ExecSession` 竞态可产生没有 owner 的会话

- 位置：
  - `internal/sandbox/session.go:132-137`
  - `internal/sandbox/session.go:366-391`
- 现象：

  `ExecSession` 从 `sessionState` 拿到 `*shellSession` 后，在获取 `session.mu` 前存在窗口。`CloseSession` 只需要 `lifecycle.RLock`，可以在此期间锁定同一个 session、删除 map、删除 `sessions/<id>`（含 owner 文件）。之后 `ExecSession` 继续获取 `session.mu`，写回 `start.sh` 并启动 shell，但不会再写 owner。另一个用户后续访问同一 id 时看不到 owner，会以自己身份“接管”这个已经带有前一个用户环境变量的会话。

- 建议：

  在 `session.mu` 内重新从 map 取 session 并校验它仍是当前对象；关闭时先在 map 中标记 closed，再删除文件；启动 shell 前重新写入或校验 owner。

### P2-2 `cleanupArchives` 只看目录前 192 个条目

- 位置：
  - `internal/sandbox/archive.go:259-301`
  - 关键行：`archive.go:264`
- 现象：

  `ReadDir(maxArchiveCount*4 + 64)` 只读取 192 个目录项。容器内的用户可以创建大量填充文件或归档，使真正的归档落在窗口之外；这些归档不会按 24 小时、32 个或 2 GiB 规则清理，目录可以持续增长。目录中名为 `*.tar.gz` 的非普通文件也会进入大小统计。

- 建议：

  分批读取直到 EOF，并先按 `IsRegular` 过滤；对总量统计使用全部归档，不要依赖固定窗口。若需要控制单次清理成本，可以限制“单次删除数量”，但仍要扫描并统计全部条目。

### P2-3 管理员设置更新不是原子操作，也没串行化

- 位置：
  - `internal/httpapi/handlers_admin.go:137-228`
  - 关键行：`handlers_admin.go:185-208`、`handlers_admin.go:222-228`
- 现象：

  `SetAccessPolicy`、`SetSetting("allow_register")`、`SetNetwork` 分三步提交；任一步失败时 `rollbackSettings` 用请求开始时读取的旧值做补偿。两个管理员并发修改设置时，后一个请求的补偿可能覆盖前一个请求已经生效的值；进程在两步之间退出会留下部分状态。`rollbackSettings` 自身失败也被忽略。

- 建议：

  把所有数据库设置写入放进一个 `SetSettings` 事务；网络切换作为独立的容器操作，在事务成功后再执行，失败时只补偿网络。增加 `settingsMu` 串行化整个设置更新。对网络切换失败返回明确的“设置已保存但网络切换失败”状态，并使用异步操作避免 HTTP 超时。

### P2-4 `restrictDir` 跟随符号链接修改目标目录权限

- 位置：
  - `internal/config/config.go:210-221`
  - `internal/config/config.go:272-279`
- 现象：

  `restrictDir` 对 `DataDir`、数据库父目录、工作区和运行时目录执行 `os.Chmod`，会跟随符号链接。若配置路径是指向 `/home/alice` 或 `/etc` 的链接，启动过程会把目标目录改成 `0750`，影响宿主其他服务。`DataDir` 本身也没有经过 `validateHostDir`。

- 建议：

  在 `Load` 中校验 `DataDir`；`restrictDir` 使用 `Lstat` 拒绝符号链接，或对 `canonicalHostPath` 结果执行 chmod；更严格的做法是只允许专用目录，不允许其根路径是符号链接。

### P2-5 网络模式没有统一校验，环境变量或数据库可写入 `host`

- 位置：
  - `internal/config/config.go:175`
  - `internal/sandbox/manager.go:75-78`
  - `internal/sandbox/manager.go:288`
- 现象：

  `AT_SANDBOX_NETWORK` 和数据库中的 `sandbox.network` 被直接赋给 `m.networkMode`，`createLocked` 直接使用 `container.NetworkMode(m.networkMode)`。`SetNetwork` 只接受 `bridge`/`none`，但启动路径没有同样的限制。配置成 `host` 会启用宿主网络，绕过容器网络隔离。

- 建议：

  在 `Load`、`New` 和 `Ensure` 中统一校验，仅允许 `none` 与 `bridge`；数据库中的非法值回退到安全默认 `none` 并记录告警。

### P2-6 传输接口使用固定 10 分钟绝对 deadline

- 位置：
  - `internal/httpapi/server.go:155-168`
- 现象：

  `/transfer/*` 和 `/preview-site/*` 的读写 deadline 从请求开始固定为 10 分钟。512 MiB 归档需要至少约 0.85 MiB/s，200 MiB 上传需要至少约 333 KiB/s 才能在期限内完成。慢速但合法的客户端会被中途截断，大文件场景下错误表现为连接中断而不是明确超时。

- 建议：

  使用按进度续期的 idle deadline，或在知道 `Content-Length` 时按最小吞吐量计算期限；对上传和下载分别设置合理的最大值，并在响应中返回可诊断的超时错误。

## 5. P3 问题

| 编号 | 位置 | 问题 | 建议 |
| --- | --- | --- | --- |
| P3-1 | `internal/sandbox/archive.go:41-53` | `PrepareDownload` 只拒绝目录和符号链接，FIFO/socket/设备文件会返回 `archived=false` 的签名路径，后续下载才返回 400 | 要求 `info.Mode().IsRegular()`，否则直接返回 `ErrNotRegular` |
| P3-2 | `internal/sandbox/secure.go:160-185`、`internal/sandbox/files.go:75` | `openDirFile` 的 `O_NOFOLLOW` 使工作区内符号链接目录无法 `ListDir` 或做静态站点预览，而 `Stat` 仍会跟随，行为不一致 | 允许被 `os.Root` 限制在工作区内的符号链接目录，或明确文档化该限制并统一 `Stat` 行为 |
| P3-3 | `internal/httpapi/handlers_transfer.go:233-241` | 移除了 `@transfers/` 兼容分支，旧版本签发、尚未过期的目录下载链接升级后返回 404 | 保留一个过渡期兼容分支，仍然走 HMAC 校验和普通文件校验 |
| P3-4 | `internal/db/db.go:23-35` | 只对主 SQLite 文件 chmod `0600`，WAL/SHM 文件由 umask 创建，可能为 `0644`，其中可能包含会话哈希和签名密钥 | 在迁移后收紧 `-wal`/`-shm` 权限，或在启动时设置合适的 umask 并保证数据目录不可被其他用户遍历 |
| P3-5 | `internal/httpapi/handlers_transfer.go:177-180` | 预览接口用 `errors.Is(err, errNotFound)` 判断，但 `mgr.Open` 返回的是 `sandbox.ErrNotExist`，不存在文件会被映射为 400 而非 404 | 复用 `openDownload` 的错误映射，或同时匹配 `sandbox.ErrNotExist` |
| P3-6 | `internal/httpapi/handlers_auth.go:164-168`、`internal/mcp/server.go:226-230` | 审计值按字节截断，可能切断 UTF-8 多字节字符，JSON 编码后变成替换字符 | 按 rune 边界截断，并限制总字节数 |
| P3-7 | `internal/sandbox/jobs.go:72-93`、`internal/sandbox/exec.go:178-183` | `StartBackground` 先建数据库行再启动；请求上下文在 wrapper 启动后被取消时，会删除行和文件，但后台进程可能已经启动并继续运行 | 增加 `starting` 状态，确认 pid 存在后再转为 running；失败清理前检查 pid/exit |
| P3-8 | `internal/sandbox/archive.go:242-247` | `tar.Writer.Close`/`gzip.Writer.Close` 失败时没有删除已生成的部分归档 | 在所有 close 错误路径删除 `outName`，并关闭底层文件 |
| P3-9 | `internal/sandbox/manager.go:488-490` | `SetNetwork` 在内存模式与请求模式相同时直接返回，不检查数据库设置和实际容器网络是否一致 | 仅在数据库设置和容器网络都确认一致时提前返回 |
| P3-10 | `internal/db/keys.go:142-167` | `UpdateKeyAtomic` 没有检查 RowsAffected；密钥在读取后被并发删除时仍返回成功 | 检查影响行数并返回 `ErrNotFound` |
| P3-11 | `internal/sandbox/jobs.go:110-117` | `refreshJob` 对已结束任务也调用 `m.touch()`；面板轮询任务列表会不断刷新空闲时间，阻止空闲回收 | 只对运行中任务刷新 lastUsed，或让 `ListJobsFor` 使用不 touch 的只读视图 |
| P3-12 | `docs/DEVELOPMENT_REPORT.md:43`、`README.md:148`、`README.md:297` | D2 仍写“默认联网”，`AT_PUBLIC_URL` 仍只描述为 SSE endpoint，`ulimit` 被描述成只限制日志/会话输出 | 同步为默认 `none`、说明签名链接来源，并修正 `ulimit` 描述或改回真正的日志级限制 |

## 6. 建议修复顺序

1. 移除或重做全局 `ulimit -f`，先恢复大文件写入能力。
2. 收紧工作区、运行时和 `DataDir` 的宿主路径校验，拒绝敏感根目录和符号链接，修复 `Reset` 的 wipe 路径。
3. 修复 `CleanupJobs`，只清理终态任务并按 `finished_at` 保留。
4. 修复 `reapIdle` 的写锁、meta 重读和 `lastUsed` 回退。
5. 缩小生命周期读锁范围，或为 Reset 增加取消/异步机制。
6. 处理设置事务、会话关闭竞态、归档清理窗口和传输 deadline。
7. 最后处理 P3 兼容性、文档和权限细节。

## 7. 验证记录

- `gofmt -l .`：无输出。
- `git diff --check`：无输出。
- `go vet ./...`：通过。
- `go test -race -count=1 ./...`：全部包通过（`auth`、`config`、`db`、`httpapi`、`mcp`、`perm`、`sandbox`）。
- `go build ./...`：通过。
- `staticcheck ./...`：不可用，`staticcheck` 二进制基于 Go 1.25，依赖包要求 Go 1.26。
- 容器内 `ulimit` 验证：`ulimit -f 65536` 后 80 MiB 写入在 33554432 字节处失败。

## 8. 本轮修复记录

| 编号 | 状态 | 修复内容 |
| --- | --- | --- |
| P0-1 | 已修复 | 移除 `Exec`、持久会话和后台任务上的全局 `ulimit -f`；后台任务日志改为输出管道限流，保留前 8 MiB 并继续排空剩余输出，避免 SIGPIPE。 |
| P0-2 | 已修复 | 校验 `DataDir`；拒绝精确的 `/root`、`/home`、`/tmp`、`/var`、`/opt`、`/srv` 等共享根目录；`restrictDir` 拒绝符号链接；`openWorkspaceRoot` 拒绝符号链接工作区；`Reset` 使用 `os.Root` 安全清理工作区。 |
| P1-1 | 已修复 | `CleanupJobs` 先对账运行中任务，只删除 `finished_at` 过期的终态任务；新增 `ListFinishedJobsBefore`。 |
| P1-2 | 已修复 | `reapIdle` 使用 `lifecycle.Lock` 独占，重读 `sandbox_meta` 并保留 `LastUsedAt` 回退，避免与 `Ensure` 竞争。 |
| P1-3 | 已修复 | `Exec`、`ExecSession`、`StartBackground`、`Stats` 仅在 `Ensure` 期间持有读锁；命令执行期间释放，Reset 可以中断在途命令。 |
| P1-4 | 已记录 | 单容器共享 `/workspace` 与 `/run/ai-terminal` 的模型保留；README 已明确要求只向可信用户开放。 |
| P2-1 | 已修复 | `ExecSession` 在 `session.mu` 内重新校验会话仍属于 map，并在启动 shell 前重写 owner；`CloseSession` 先移除 map 再删除文件。 |
| P2-2 | 已修复 | `cleanupArchives` 分批扫描全部目录项，只统计普通文件。 |
| P2-3 | 已修复 | 设置更新使用 `settingsMu` 串行化，数据库设置通过一次 `SetSettings` 事务提交；网络切换失败时只回滚网络。 |
| P2-4 | 已修复 | `restrictDir` 使用 `Lstat` 拒绝符号链接；`DataDir` 纳入宿主路径校验。 |
| P2-5 | 已修复 | 环境变量、数据库设置和容器创建路径统一只接受 `none` 与 `bridge`，非法值回退 `none`。 |
| P2-6 | 已修复 | 传输接口改为按读写进度续期 deadline，慢速但持续的客户端不再被固定 10 分钟绝对期限截断。 |
| P3-1 | 已修复 | `PrepareDownload` 只接受普通文件，FIFO/socket/设备文件返回 `ErrNotRegular`。 |
| P3-2 | 已修复 | `ListDir` 和站点预览允许 `os.Root` 范围内的符号链接目录。 |
| P3-3 | 已修复 | `openDownload` 恢复 `@transfers/` 兼容分支。 |
| P3-4 | 已修复 | 数据库迁移后收紧主库、`-wal`、`-shm` 文件权限为 `0600`。 |
| P3-5 | 已修复 | 预览接口同时匹配 `sandbox.ErrNotExist`，不存在文件返回 404。 |
| P3-6 | 已修复 | HTTP 审计和 MCP 审计摘要按 UTF-8 rune 边界截断。 |
| P3-7 | 已修复 | 后台任务启动使用独立上下文，并在清理前通过 `.exit`/`.pid` 判断任务是否已经启动。 |
| P3-8 | 已修复 | 归档 `tar`/`gzip`/文件关闭失败时删除部分归档。 |
| P3-9 | 已修复 | `ApplyNetwork` 在模式相同时检查实际容器网络，不一致时重建。 |
| P3-10 | 已修复 | `UpdateKeyAtomic` 在事务内校验密钥仍存在，缺失时返回 `ErrNotFound`。 |
| P3-11 | 已修复 | `refreshJob` 只对运行中任务刷新空闲时间。 |
| P3-12 | 已修复 | 同步 `README.md` 和 `docs/DEVELOPMENT_REPORT.md` 的网络默认值、`AT_PUBLIC_URL` 和日志限制说明。 |

修复后验证：`gofmt -l .` 无输出，`go vet ./...`、`go test -race -count=1 ./...`、`go build ./...` 全部通过。