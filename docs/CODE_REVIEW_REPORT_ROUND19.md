# 代码审查报告（Round 19）

- 审查日期：2026-12-15
- 审查对象：当前工作区（HEAD `a30254c` + Round 13-18 未提交修改）
- 审查范围：全部 Go 源码与测试、Web 前端、SQLite 迁移、MCP 传输、Docker/Compose、安装脚本、CI、README
- 审查方式：逐文件阅读、跨包调用链核对、对照 Round 18 修复记录、核对 mcp-go v1.7.0 实际行为、运行完整 race 测试、用临时 overlay 测试验证疑似问题
- 本轮是否修改代码：否

## 结论

- 发现 1 个 P1、6 个 P2、24 个 P3。
- Round 18 的 P2-6 XFF 修复存在截断绕过：链达到 64 条或 8192 字节后从左向右截断，可能丢掉代理追加的真实地址，保留攻击者伪造的地址。
- Round 18 的 P3-14 `.at-write-*` 临时文件处理只解决了重复计费，当前实现会跳过并删除所有该前缀的文件，造成配额绕过和用户文件丢失。
- 新增的 MCP 会话绑定表只限制绑定数量，没有清理已关闭会话；mcp-go 的按会话状态也没有启用空闲清理，存在认证用户触发的内存增长。
- 其余集中在运行期存储上限、删除用户后的进程残留、共享运行时资源归属、分页边界、清理竞态和部署一致性。

## 验证记录

- `go test -race -count=1 -p 1 ./...`：通过。
- `go vet ./...`、`go build ./...`、`gofmt -l .`、`git diff --check`：通过。
- `node --check web/app.js`、`sh -n deploy/entrypoint.sh`、`bash -n deploy/install.sh`：通过。
- 临时 overlay 测试验证：
  - 可信代理直接地址 `10.1.2.3`，`X-Forwarded-For` 发送 65 个 `203.0.113.9` 后再追加真实地址 `198.51.100.7`，`ClientIP` 返回 `203.0.113.9`。
  - 工作区配额 100 字节时，连续写入两个 90 字节的 `.at-write-*` 文件（中间等待缓存过期）均成功，`WorkspaceUsage` 返回 0。
  - 新建 local 模式的 data 目录权限为 `0710 root:root`。
- 未执行真实 Docker 构建、容器存储驱动测试和在线依赖漏洞查询。

---

## P1 问题

### P1-1 X-Forwarded-For 截断导致来源 IP 可伪造，限流和审计可绕过

位置：

- `internal/iputil/proxy.go:96-131`：从左到右合并 `X-Forwarded-For`，达到 `maxForwardedEntries=64` 或 `maxForwardedBytes=8192` 后停止。
- `internal/iputil/proxy.go:115-130`：使用链的最右元素作为客户端地址。
- `internal/httpapi/server.go:755-775`、`internal/httpapi/handlers_auth.go:221-238`、`internal/httpapi/server.go:1147-1152`：登录、MCP 认证、签名传输和预览的限流都使用 `clientIP`。

问题：

解析上限在链的左侧生效。标准反向代理（例如 nginx 的 `proxy_add_x_forwarded_for`）会把真实客户端追加到客户端提供的 `X-Forwarded-For` 末尾。客户端发送 64 条以上伪造条目或超过 8192 字节时，服务端在读到真实地址之前截断，链的最右元素变成攻击者可控值。

临时测试结果：

```text
RemoteAddr: 10.1.2.3:1234（可信代理）
X-Forwarded-For: 203.0.113.9,203.0.113.9,...,198.51.100.7（65 条后追加真实地址）
ClientIP 返回: 203.0.113.9
```

触发条件：

- 服务部署在 `AT_TRUSTED_PROXIES` 覆盖的反向代理之后。
- 代理保留客户端传入的 `X-Forwarded-For` 并追加真实地址。
- 攻击者发送超过 64 条或超过 8192 字节的 `X-Forwarded-For`。

影响：

- 登录限流按 IP 和 IP+用户名计数，均可通过轮换伪造地址绕过，降低暴力破解和撞库成本。
- MCP Bearer 认证失败限流、预览限流、签名传输限流同样可绕过。
- 审计日志、请求日志和失败登录记录写入伪造 IP，影响溯源。
- 这是 Round 18 P2-6 修复的回归。

建议：

- 从右向左解析，最多保留需要的右侧条目；一旦发现条目数或字节数超限，直接返回直接 peer 地址，不要使用被截断的链。
- 或者先确认最右侧地址是代理追加的真实地址，再向左解析；任何截断都 fail closed。
- 增加“64 条以上伪造 + 真实地址在末尾”和“单头超过 8192 字节”的回归测试。

---

## P2 问题

### P2-1 MCP 会话状态没有空闲清理，绑定表也不移除已关闭会话

位置：

- `internal/mcp/server.go:97-108`：创建 Streamable HTTP server 时没有设置 `WithSessionIdleTTL`。
- mcp-go v1.7.0 `server/streamable_http.go:264-274`：`WithSessionIdleTTL` 默认关闭，零值禁用 sweeper。
- mcp-go v1.7.0 `server/streamable_http.go:1232-1245`：每次 `initialize` 成功后调用 `RegisterSession`，把会话加入服务端会话表。
- `internal/httpapi/server.go:890-932`：绑定表只检查 `maxMCPBoundSessions`，没有在 DELETE、流关闭或绑定失败时移除记录。
- `internal/httpapi/server.go:818-836`、`935-1006`：会话所有权检查和响应绑定路径。

问题：

- mcp-go 的 Streamable HTTP 会话状态默认没有空闲回收。客户端不发送 DELETE 就断开时，`sessions`、按会话工具/资源/日志状态和 `activeSessions` 会保留到进程退出。
- 项目自己的 `sessionOwner` 表同样只按 24 小时 TTL 在下次绑定时清理，DELETE 和流结束不会解绑。
- 单个有效 Key 可以反复 `initialize`，不发送 DELETE；达到每 Key 128、每用户 256 后，绑定表拒绝新绑定，但 mcp-go 的 `RegisterSession` 仍可能在响应写入失败后继续执行。
- 全局绑定上限 8192，但 mcp-go 的会话表没有对应上限。

触发条件：

- 拥有任意有效 MCP Key 的认证用户反复发送 `initialize`，不发送 DELETE。
- 或建立大量短连接后直接断开。

影响：

- 控制进程内存随会话数增长，最终可能 OOM。
- 绑定表满后所有用户的新 MCP 会话返回 503，MCP 功能整体不可用。
- 绑定表满后仍可能继续向 mcp-go 会话表注册，形成绕过上限的内存增长。

建议：

- 为 Streamable HTTP 配置 `WithSessionIdleTTL`，并让 guard 的 TTL 小于或等于该值。
- 在 `DELETE /mcp` 成功、流关闭、绑定被拒绝时调用 `unbindMCPSession`。
- 绑定失败时尽快终止或阻止 mcp-go 会话注册，避免响应失败后继续保留服务端状态。
- 增加大量 initialize/断连后绑定表和 mcp-go 会话表不再增长的测试。

### P2-2 `.at-write-*` 文件名被当作临时文件跳过并删除，造成配额绕过和用户文件丢失

位置：

- `internal/sandbox/files.go:307-316`：`WorkspaceUsage` 跳过所有以 `.at-write-` 开头的普通文件；超过 1 小时的还会直接 `root.Remove(p)`。
- `internal/sandbox/secure.go:491-492`：原子写入使用 `.at-write-<random>` 作为临时文件名。
- `internal/sandbox/secure.go:458-528`：写入完成后才 rename 到目标。
- `internal/sandbox/files.go:446-467`：命令结束后用同一扫描检查配额。

问题：

`.at-write-*` 是内部临时文件前缀，但 `fs_write`、上传和命令都可以创建同名用户文件。当前实现把所有该前缀的普通文件都视为“在途临时文件”：

- 不计入工作区配额。
- 扫描时直接删除超过 1 小时的同名文件。

临时测试：

```text
WorkspaceQuota=100
写入 .at-write-evil1（90 字节）成功
等待 5 秒缓存过期
写入 .at-write-evil2（90 字节）成功
WorkspaceUsage() = 0
```

触发条件：

- 拥有 `fs_write` 或 `upload` 权限的 Key，把目标路径设为 `.at-write-<任意名称>`。
- 或拥有 `exec` 的命令在 `/workspace` 创建该前缀的大文件。

影响：

- 配额检查和预留看不到这些文件，API 用户无需 `exec` 即可持续写入并耗尽宿主磁盘。
- 用户正常的 `.at-write-*` 文件会在下一次扫描时被静默删除，造成数据丢失。
- 超出 200000 条目时还会让所有后续配额写入失败，形成拒绝服务。

建议：

- 把原子写临时文件放到工作区之外的私有临时目录，或由 Manager 维护当前活动临时文件集合，只跳过集合内的文件。
- 不要按文件名前缀删除用户文件；清理只能针对可证明属于本进程的临时文件。
- 增加 `.at-write-*` 用户文件的配额计数、保留和删除行为测试。

### P2-3 Docker 沙箱没有容器存储上限，命令可直接耗尽宿主 Docker 存储

位置：

- `internal/sandbox/manager.go:692-730`：`HostConfig` 设置了内存、CPU、PID、nofile 和日志轮转，但没有 `ReadonlyRootfs`、`Tmpfs`、`StorageOpt` 或块设备配额。
- `internal/sandbox/exec.go:53-202`：命令在容器内执行，工作目录为 `/workspace`，但容器根文件系统和 `/tmp` 仍可写。
- `internal/sandbox/files.go:446-467`：`AT_WORKSPACE_QUOTA` 只在命令结束后检查，命令执行期间不阻止写入。

问题：

- Docker 模式下沙箱容器以可写 rootfs 运行，AI 可以写 `/root`、`/tmp` 或容器内其他目录，不受 `AT_WORKSPACE_QUOTA` 约束。
- `/tmp` 也没有大小受限的 tmpfs，默认写入 Docker overlay 存储。
- 工作区本身是宿主 bind mount，命令可以先写入远超配额的数据，结束后才收到 `ErrQuotaExceeded`。

触发条件：

- 任意拥有 `exec` 权限的 Key 执行大量写入，例如循环写 `/tmp` 或工作区。
- Docker 模式默认 rootful 且宿主未给 Docker 数据目录设置项目配额。

影响：

- 宿主 Docker 存储或根文件系统被填满，控制进程、数据库和其他容器可能一起失败。
- `.at-write-*` 绕过进一步降低 API 用户的写入门槛。

建议：

- 为沙箱容器设置存储驱动项目配额或专用卷配额。
- 将 rootfs 设为只读，提供有限大小的 `/tmp` tmpfs；需要安装软件时使用可控的持久层。
- 对工作区使用文件系统/卷配额，而不是仅在命令结束后扫描。
- 至少在文档中把该限制从“建议”提升为生产部署的强制项。

### P2-4 删除用户时清理失败仍删除任务记录和文件，后台进程可能继续运行

位置：

- `internal/httpapi/handlers_admin.go:197-212`：`KillUserJobs`、`DeleteUserJobs`、`CloseUserSessions` 的错误只记录日志，随后继续执行。
- `internal/sandbox/session.go:1387-1457`：`KillUserJobs` 中 `killJob` 失败时把任务标记为 failed 并释放存储，但不保证进程已经退出。
- `internal/sandbox/session.go:1438-1457`：`DeleteUserJobs` 直接删除任务文件和数据库行。
- `internal/httpapi/handlers_admin.go:145-154`：密码重置同样在关闭 runtime shell 失败后继续返回成功。

问题：

删除或重置用户时，代码把“终止失败”当作可忽略错误：

- `KillUserJobs` 返回错误后，`DeleteUserJobs` 仍删除日志和行，失去后续重试所需的记录。
- runtime shell 关闭失败时，数据库会话和 Key 已撤销，但 shell 进程仍可能存活。
- 用户被删除后，其在共享沙箱中的进程没有所有者记录，后续只能依赖 UID 清理或管理员重置。

触发条件：

- 用户有大量后台任务、长时间运行的命令或拒绝退出的子进程。
- 清理超过 20 秒上下文，或 Docker/本地进程检查失败。

影响：

- 已删除账号的进程继续消耗 CPU、内存、PID 和磁盘。
- 运维失去任务记录和日志，难以定位和清理。
- 与 README 中“删除用户会同时终止并删除其后台任务和 runtime 会话”的承诺不一致。

建议：

- 删除记录前确认进程已终止；失败时保留任务行和日志，返回明确错误或进入可重试的隔离状态。
- 对 `CloseUserSessions` 失败保留会话所有者记录，后台重试。
- 增加 Docker 不可用、进程拒绝退出和上下文超时场景的测试。

### P2-5 local 模式直接以 root 运行二进制时 data 目录不可穿越，会话和 run_code 失效

位置：

- `internal/config/config.go:488-499`：local 模式的 data/database 目录权限为 `0710`，但 `EnsureDirs` 不修改属主。
- `internal/sandbox/local.go:377-450`：`prepareLocalDirs` 只递归处理 workspace 和 runtime，不处理 data 目录本身。
- `internal/sandbox/manager.go:454-478`：`ensureWorkspaceDir` 只 chown workspace。
- `deploy/entrypoint.sh:125-126`：镜像入口脚本会执行 `chown root:sandbox "$data"`，掩盖了直接运行二进制的缺陷。

问题：

直接以 root 启动 local 运行时（文档允许显式设置 `AT_LOCAL_ALLOW_HOST=1`）时：

- `config.EnsureDirs` 创建 data 目录为 `0710 root:root`。
- `prepareLocalDirs` 只把 workspace/runtime 下的内容 chown 给 sandbox 用户。
- sandbox 用户无法穿越 data 目录，`RunCode` 使用的绝对路径 `/data/workspace/...`、session start 脚本里的 `/data/runtime/...` 都会失败。

临时测试确认新建 local data 目录为：

```text
-rwx--x--- root:root
```

触发条件：

- 不使用镜像 entrypoint，直接运行二进制。
- `AT_SANDBOX_RUNTIME=local`、`AT_LOCAL_ALLOW_HOST=1`，使用默认或新建 data 目录。

影响：

- 简单 `exec` 可能因为 cwd 已由 root 设置而部分工作。
- 持久会话、`run_code`、需要绝对路径的脚本失败。
- 文档声称支持直接宿主运行，但实际目录权限未完整设置。

建议：

- local root 模式下在 `EnsureDirs` 或 `prepareLocalDirs` 中把 data 目录设为 `root:<sandbox-gid>`、`0710`，数据库目录保持 `0700`。
- 增加直接 root + 独立 sandbox 用户的集成测试，覆盖 `exec`、`exec(session_id)`、`run_code` 和 `session_close`。

### P2-6 运行时任务存储按文件名归属，可被共享沙箱用户跨用户占用全局配额

位置：

- `internal/sandbox/jobs.go:191-251`：`jobsStorageUsage` 按文件名中的 job id 归属文件；只要 id 在数据库中存在，就计入该 id，不校验文件属主或当前进程。
- `internal/sandbox/jobs.go:254-357`：全局和每用户配额基于上述统计。
- `internal/sandbox/jobs.go:386-410`：每用户统计只遍历该用户自己的 job id。
- `internal/sandbox/secure.go:58-66`：local 的 jobs/sessions 目录对 sandbox 组可写；Docker 沙箱 root 也可写 `/run/ai-terminal/jobs`。

问题：

共享沙箱中的任意 `exec` 用户都可以在 `jobs/` 写入 `<已知 job id>.log`。统计逻辑会把文件计入该 job 的全局使用量，但不会计入攻击者的每用户用量：

- 攻击者用自己的一个 job id 可以消耗自己的 256 MiB 上限。
- 使用多个注册账号可把全局 1 GiB 任务存储预算填满，使所有用户的新后台任务失败。
- 如果知道其他用户或管理员的 job id，可直接把文件归到对方 job 上，不计入自己的配额。

触发条件：

- 存在多个可注册用户，或攻击者拥有多个 Key/账号。
- 任意拥有 `exec` 权限的 Key 写入 `jobs` 目录。
- 任务历史清理尚未删除对应 job 行。

影响：

- 全局 `maxJobsStorageBytes` 被耗尽后，后台任务 API 对所有用户返回存储上限错误。
- 清理逻辑不会删除已知 job id 的文件，占用可以持续到 job 历史过期。
- 反映共享沙箱下资源归属仍依赖可写的文件名，而不是受保护的元数据。

建议：

- 统计时校验文件是否属于该 job 的运行时控制范围，或使用不可伪造的内部文件命名/目录。
- 将 jobs 目录改为仅控制进程可写，命令只写独立用户目录。
- 为每用户和全局统计增加文件属主或数据库 owner 校验。
- 对 `sessions/` 的同类目录洪泛增加 inode/条目配额。

---

## P3 问题

| 编号 | 位置 | 问题 | 触发与影响 | 建议 |
| --- | --- | --- | --- | --- |
| P3-1 | `internal/httpapi/server.go:95-96,272-284` | MCP 请求体全局最多 16 个、每 Key 4 个，单个 32 MiB。 | 一个用户用多个 Key 可同时占用约 512 MiB 请求体，控制容器默认 1 GiB，叠加解码和工具结果可能 OOM。 | 降低总并发/单请求上限，增加每用户预算；对大请求使用流式或临时文件。 |
| P3-2 | `internal/httpapi/handlers_keys.go:118-122,191-195`；`handlers_admin.go:75-78,172-175` | `GetKeyByID`/`GetUserByID` 的任意数据库错误被映射为 404。 | 数据库短暂不可用时管理员看到“不存在”，误判并可能重复操作；真实错误被隐藏。 | 区分 `db.ErrNotFound` 与数据库错误，后者返回 503/500。 |
| P3-3 | `internal/httpapi/handlers_admin.go:36-44,238-257` | 用户/审计分页先请求 `limit+1`，随后把 `fetchLimit` 封顶 500/1000。 | 调用方请求最大页时，`has_more` 可能永远为 false，精确边界后的记录不可达。 | 先规范化 `limit`，再取 `limit+1`；或用游标和明确的 `has_more` 计算。 |
| P3-4 | `internal/db/keys.go:100-107`；`internal/db/jobs.go:280-295`；`internal/sandbox/jobs.go:191-251` | `ListAllKeys`、`ListJobIDs`、`ListJobIDsForUser` 无分页；每次启动后台任务都加载全部 job id。 | 用户和任务历史增长后，管理员列表和任务启动出现无界内存、SQLite 和大目录扫描。 | 分页/游标加载；任务存储统计使用增量或持久计数。 |
| P3-5 | `internal/sandbox/manager.go:894-1003,1008-1046,1050-1063` | `Reset` 先创建新容器，再写数据库、清 runtime、清 transfers、清 workspace；任一步失败只返回错误，缺少回滚。 | 数据库写入失败、wipe 失败或 archive 计数未重置时，容器已替换但元数据/runtime/归档处于混合状态。 | 把可回滚步骤放入事务顺序；失败时保留旧元数据或标记 degraded；重置 archive 计数。 |
| P3-6 | `internal/sandbox/jobs.go:148-170,1083-1203`；`internal/sandbox/session.go:1140-1295` | 后台任务启动只等待约 1 秒发布 pid；周期 orphan 清理与新建任务存在“先读 id 列表、后写文件”窗口；session 清理超过 100000 条目直接失败。 | 启动慢时删除刚创建的 job 行/文件，留下孤儿进程；攻击者可用合法/非法目录洪泛使清理停止。 | 启动与清理共享锁或按数据库行二次确认；清理分批继续；限制 runtime 条目和 inode。 |
| P3-7 | `internal/sandbox/archive.go:147-209` | 归档目录时跳过根目录自身，只有子条目。 | 下载完全空的目录得到空 tar，不包含空目录本身；只含特殊文件的目录同样为空。 | 为根目录写入 `base/` 目录头；增加空目录/空子目录测试。 |
| P3-8 | `internal/httpapi/handlers_transfer.go:272-297` | 单文件 HTML 预览 CSP 允许 `allow-popups`、`allow-modals` 和内联脚本；站点预览允许表单、弹出窗和内联脚本。 | README 声称“禁止任意外联”，但 HTML 可通过 `window.open` 导航到外部地址并携带内容；可被恶意工作区 HTML 用于有限外联。 | 移除不必要的 `allow-popups`/`allow-modals`/表单能力，或明确记录该风险；补浏览器安全测试。 |
| P3-9 | `internal/httpapi/handlers_account.go:87-105`；`handlers_admin.go:113-155`；`handlers_keys.go:174-179`；`server.go:219-231` | Key/会话列表在事务前读取；权限降低不取消流；legacy `/message` 没有 `streamGuard`；多实例只取消当前进程内的流。 | 并发创建的新 Key、重置密码后新建的 Key、权限降低的 Key 或另一实例上的流可能继续运行到工具超时。 | 在事务内返回受影响 Key，或按用户/Key 重新查询后取消；legacy 消息增加取消登记；跨实例使用撤销表或短 TTL。 |
| P3-10 | `internal/httpapi/handlers_auth.go:216-220` | 用户名超过 32 字节时在限流 `begin` 之前直接返回 401。 | 攻击者可用超长用户名低成本洪泛登录端点，不消耗登录限流预算，也不写失败审计。 | 在 `begin` 之后再检查长度，或对超长输入也计数并审计。 |
| P3-11 | `cmd/server/main.go:199-267` | local 模式只检查常见 Docker/Podman/containerd socket 路径和少量环境变量。 | 自定义路径的 socket、ACL 授权或未列入的运行时 socket 不会被发现；sandbox 用户仍可能获得容器控制能力。 | 与运行时 socket 探测共享配置；检查 ACL；或在 local 模式禁止任何 unix socket 直通。 |
| P3-12 | `cmd/server/main.go:36-40`；`internal/db/db.go:48-75` | local 模式使用 `umask 007`；`db.Open` 只在启动时 chmod DB/WAL/SHM。 | 如果 SQLite 在运行中重建 WAL/SHM，新文件可能按 `0660` 创建，sandbox 组可读数据库页缓存。 | 通过 SQLite VFS/连接钩子或定期检查保持 sidecar 0600；或对 DB 使用独立 umask/目录。 |
| P3-13 | `deploy/install.sh:16-29`；`deploy/entrypoint.sh:74-78` | install 只拒绝 `/root` 精确路径，entrypoint 拒绝 `/root/*`；两处规则不对称。 | `AT_DATA_HOST=/root/foo` 时安装脚本可以通过检查，容器启动后在 entrypoint 失败，留下半配置数据。 | 统一路径规则，并在 install 阶段执行与 entrypoint 相同的校验。 |
| P3-14 | `Dockerfile:1,9`；`images/alpine.Dockerfile:1`；`images/debian.Dockerfile:1` | 基础镜像只用 tag（`golang:1.26.12-alpine`、`alpine:3.23`、`debian:bookworm-slim`），没有 digest。 | 上游 tag 被重推或供应链被入侵时，构建结果不可复现。 | 固定 digest，并在依赖升级时显式更新。 |
| P3-15 | `web/app.js:1054-1064` | 管理员修改自己的角色后设置 `state.view="dashboard"` 并调用 `loadView()`，但未更新 `#page-title`。 | 页面内容切到总览，标题仍显示“用户管理”。 | 调用 `switchView("dashboard")` 或同步设置标题。 |
| P3-16 | `cmd/server/main.go:165-177` | 关闭时只等待 `background`（会话清理），`RunMaintenance` 未纳入；HTTP handler 的超时关闭后仍可能使用 store。 | 关闭期限到达后 `store.Close` 可能与清理 goroutine 或长 handler 竞争，产生数据库错误和丢失审计。 | 为所有后台 goroutine 建立 WaitGroup；关闭顺序改为停止接收、等待 handler、关闭 store。 |
| P3-17 | `internal/httpapi/server.go:839-864,935-1006` | 非 legacy 路径的会话 ID 在查表和写响应前没有长度/字符集限制；只在绑定响应时验证。 | 超大 header/query 会进入 map 查找和日志路径；现代协议下 header 与 mcp-go 语义不一致。 | 入口统一限制 128 字节并校验字符集；modern 请求忽略/清理 session header。 |
| P3-18 | `internal/sandbox/jobs.go:1020-1038`；`internal/sandbox/jobs.go:566-578` | 面板/任务列表对每个 running job 读取 exit 状态，finalize 时执行完整 workspace 配额扫描。 | 大量任务同时结束或反复轮询时出现串行目录扫描和 SQLite 写入。 | finalize 去抖/批量；仅在配额状态失效时扫描；限制每个请求的 stat 次数。 |
| P3-19 | `internal/mcp/tools.go:592-605` | `container_metrics` 只要求 `container_status` 权限；local 模式返回 host scope 和宿主网络/PID 统计。 | 非管理员 Key 可观察宿主机/容器整体资源，超出“沙箱指标”预期。 | 非管理员只返回沙箱容器范围或脱敏后的数据；local host scope 要求管理员。 |
| P3-20 | `internal/httpapi/handlers_transfer.go:23-68`；`internal/httpapi/server.go:575-583` | 下载/上传/预览的 idle writer 每次进展都重置截止时间，慢但持续的客户端可长期占用连接。 | 每 IP 8 个下载、24 个全局、4 个上传、64 个预览槽被慢速客户端占满，正常用户被拒绝。 | 增加总时长/总字节预算，或对每 IP 设置更长窗口的速率/连接配额。 |
| P3-21 | `internal/mcp/server.go:251-264,338-354` | `touchKey` 在 10000 条时整体重置；全局 rate window 在 4096 个活跃桶时拒绝新桶。 | 活跃 Key 多时新 Key/新用户被拒绝；touch 重置导致短时间重复 DB 写入。 | 使用 LRU/分片清理，保留每用户活跃桶；touch 使用持久节流计数。 |
| P3-22 | `internal/config/config.go:367-383,436-447` | `LoginMaxAttempts`、`LoginWindow`、`LoginBlock`、`SandboxIdleTimeout` 只有下限/零值检查，没有合理上限。 | 误配置超大窗口或空闲时间会导致长期锁定或永不回收，配置错误难以及时发现。 | 增加上限和启动期校验；对危险值输出警告。 |
| P3-23 | `cmd/server/main.go:270-284`；`internal/db/audit.go:43-49`；`internal/db/jobs.go:104-110` | 只删除旧行，不执行 VACUUM/auto_vacuum，SQLite 文件不会随审计/任务清理收缩。 | 长期运行后数据库文件持续占用磁盘，备份和迁移变慢。 | 使用 `auto_vacuum` 或低频 `VACUUM`/增量 vacuum，并监控文件大小。 |
| P3-24 | `internal/httpapi/middleware.go:35-49`；`internal/httpapi/server.go:637-640` | 静态 JS/CSS 响应为 `Cache-Control: public`，但 CSRF 中间件可能同时下发 `Set-Cookie`。 | 共享缓存/CDN 行为不一致时可能缓存 Set-Cookie；虽然单独 CSRF token 不足以伪造请求，但会扩大泄漏面。 | 静态资源只在已存在 cookie 时设置；或静态响应使用 private/no-store 并单独下发 token。 |

---

## 已核对且未发现直接问题的部分

- 密码使用 bcrypt；会话和 API Key 只保存 SHA-256 哈希；CSRF 使用双提交 cookie，写操作校验 Origin。
- SQL 语句使用参数绑定；用户、Key、任务的所有权检查覆盖了主要 HTTP/MCP 路径。
- 工作区路径使用 `openat2(RESOLVE_BENEATH|RESOLVE_NO_XDEV)`、`os.Root` 和最终组件 `O_NOFOLLOW`；符号链接、`..`、嵌套 mount 的删除/移动路径基本完整。
- 归档、上传、临时写入使用临时文件加 rename/link；归档大小、文件数、总预算有上限。
- 最后管理员保护和用户/密码更新的 SQLite 事务方向正确，`_txlock=immediate` 避免了并发写窗口。
- 签名 URL 使用 HMAC、常量时间比较和过期检查；`AT_PUBLIC_URL` 未设置时返回相对链接，避免 Host 头注入。
- 前端动态数据基本都经过 `esc`，未发现明显的未转义 `innerHTML`；预览站点 token 在请求日志中脱敏。
- Docker 沙箱没有挂载 Docker socket；local 模式启动时检查常见 socket 路径；容器默认 `no-new-privileges` 和 capability 白名单。

## 建议处理顺序

1. 先修 P1-1：XFF 截断会直接影响认证限流和审计，是唯一 P1。
2. 修 P2-1 和 P2-2：MCP 会话内存增长和 `.at-write-*` 配额/数据丢失都是可远程触发的可用性问题。
3. 修 P2-3/P2-4：为容器/工作区存储建立真实上限，并保证删除用户时进程先终止再删除记录。
4. 修 P2-5/P2-6：完善 local 直接运行目录权限，收紧共享 runtime 的文件归属。
5. 处理 P3 中的清理竞态、分页边界、数据库错误映射和部署一致性。

---

## 处理记录（2026-12-15）

本轮已按报告顺序处理，代码修改完成后的验证结果：`gofmt -l .`、`git diff --check`、`go vet ./...`、`go build ./...`、`node --check web/app.js`、`sh -n deploy/entrypoint.sh`、`bash -n deploy/install.sh`、`go test -race -count=1 -p 1 ./...` 全部通过。

### 已修复

- P1-1：`internal/iputil/proxy.go` 在转发链超过 64 条或 8192 字节时改为直接使用直接 peer 地址，不再使用被截断的链。新增超长链、64 条后追加真实地址、超长单头三类回归测试。
- P2-1：`internal/mcp/server.go` 启用 `WithSessionIdleTTL(24h)`；通过注册/注销 hook 将 mcp-go 的 per-session 状态硬限制在 8192 个，超过后立即注销；`internal/httpapi/server.go` 在 DELETE 成功后解绑会话，并在查表前校验会话 ID 格式。
- P2-2：`internal/sandbox/files.go`、`secure.go` 改为只跳过本进程正在写入的临时文件，不再按 `.at-write-*` 前缀跳过和删除用户文件。新增配额统计回归测试，确认用户同名文件会计入配额且不会被删除。
- P2-3：Docker 沙箱改为 `ReadonlyRootfs: true`，并为 `/tmp` 提供 256 MiB 内存 tmpfs，`HOME`/`TMPDIR` 指向 `/tmp`。命令不能再通过容器 rootfs 填满 Docker 数据目录；工作区命令执行期间的宿主磁盘写入仍需文件系统/卷配额配合，见“部分处理”。
- P2-4：`internal/httpapi/handlers_admin.go` 改为先终止任务和 runtime 会话，全部成功后才删除用户数据库记录；清理失败返回 503 并保留账号，避免失去重试依据。
- P2-5：`internal/sandbox/local.go` 在 direct root local 模式下把 data 目录设为 `root:<sandbox-gid>`、`0710`，与镜像 entrypoint 一致，恢复 sandbox 用户对 `<data>/workspace` 和 `<data>/runtime` 的穿越能力。
- P3-1：MCP 请求体全局并发从 16 降到 8，每 Key 从 4 降到 2，最坏内存占用从约 512 MiB 降到约 256 MiB。
- P3-2：`GetKeyByID`/`GetUserByID` 的数据库错误不再统一映射为 404，非 `ErrNotFound` 返回 500。
- P3-3：审计分页先限制 `limit` 再取 `limit+1`，`ListAudit` 允许 501 条探测查询；用户分页保持先限制后探测。
- P3-7：归档包含被选目录本身，空目录不再生成空归档；新增空目录归档测试。
- P3-8：单文件预览移除 `allow-popups`/`allow-modals`，站点预览移除 `allow-popups`/`allow-modals`，保留脚本、相对资源和同源表单。
- P3-10：登录超长用户名检查移到 IP 和用户限流之后，并计为失败、写失败审计，不能再免费洪泛登录端点。
- P3-12：新增 `Store.RestrictFiles` 并在每小时维护中重新对 DB/WAL/SHM 执行 0600，缩短 SQLite 运行期重建 sidecar 的权限窗口。
- P3-13：`deploy/install.sh` 增加 `/root/*` 拒绝规则，与 entrypoint 的 `/root` 及子路径规则对齐。
- P3-15：前端管理员修改自己角色后改用 `switchView("dashboard")`，同步更新标题和导航。
- P3-16：`RunMaintenance` 纳入主进程 `WaitGroup`，关闭时等待维护 goroutine 退出后再关闭数据库。
- P3-17：`mcpSessionGuard` 在查表前执行会话 ID 长度和字符集校验。
- P3-19：local 模式 `scope=host` 的指标仅管理员可读，非管理员返回明确错误。
- P3-22：登录次数、登录窗口、封禁时长和沙箱空闲时间增加上限钳制，避免误配置造成长期锁定或永不回收。
- P3-24：静态 JS/CSS 改为 `private, max-age=300`，其他静态文件改为 `private, no-cache`，避免共享缓存保存 `Set-Cookie`。

### 部分处理

- P2-3：容器 rootfs 和 `/tmp` 已受限；工作区 bind mount 在命令执行期间仍可超过 `AT_WORKSPACE_QUOTA`，只能在命令结束后拒绝成功结果。生产环境仍应在工作区所在文件系统或卷上配置真实配额。
- P2-6：共享 sandbox UID 下，任务日志文件由同一 UID 写入，无法从文件本身证明所属用户。当前只能按 job ID 归属并限制每用户和全局总量；彻底修复需要每用户独立 UID/容器或由控制进程代理日志写入，本轮未做该架构调整。
- P3-5：Reset 现在会把 archive 计数与清空后的 transfers 目录对齐；容器已替换后若数据库写入或 wipe 失败，仍缺少完整回滚。
- P3-6：会话清理超过 100000 条目时改为处理当前批次而不是直接失败，避免清理被永久阻断；任务启动与 orphan 清理之间的竞态仍未完全消除。
- P3-9：legacy `/message` 已接入 stream guard，密码重置后会重新查询 Key 列表；权限降低和多实例撤销仍依赖短事务和数据库即时检查，没有跨实例撤销总线。
- P3-21：`touchKey` 在达到 10000 条时先删除过期条目，不再直接整表重置；全局 rate window 满时拒绝新桶的行为保持不变。

### 保留

- P3-4：`ListAllKeys`、`ListJobIDs`、`ListJobIDsForUser` 仍无分页；任务存储统计需要全量 ID，分页需要先重构统计接口。
- P3-11：local 模式仍只探测常见运行时 socket 路径和环境变量，自定义 socket/ACL 场景需要部署侧约束。
- P3-14：镜像仍使用 tag，未固定 digest；当前环境无法在线取得可信 digest。
- P3-18：任务 finalize 的配额扫描和逐任务 exit 探测未做去抖或批量优化。
- P3-20：下载/上传/预览仍按 idle 进展续期，没有总时长或总字节预算。
- P3-23：审计和任务清理仍不执行 VACUUM，SQLite 文件不会自动收缩。

### 新增或更新的测试

- `internal/iputil/proxy_test.go`：超长转发链、截断链后追加真实客户端、超长单头。
- `internal/sandbox/sandbox_test.go`：`.at-write-*` 用户文件计入配额且不被删除。
- `internal/sandbox/hardening_test.go`：空目录归档包含根目录条目。
- `internal/httpapi/security_helpers_test.go`：DELETE 解绑会话、预览 CSP 禁止弹窗和模态框。
