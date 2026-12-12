# 代码审查报告 Round 12

- 审查对象：`/workspace` 当前工作区（HEAD `274fb33`，包含 Round 11 未提交修复）
- 审查方式：静态代码审查 + 关键路径交叉验证 + 现有测试与构建核对 + local 容器/接口实测
- 审查范围：`internal/auth`、`internal/config`、`internal/db`、`internal/httpapi`、`internal/iputil`、`internal/mcp`、`internal/perm`、`internal/sandbox`、`web`、`cmd/server`、`deploy`、镜像与 CI
- 本轮输出：审查后已按报告修复，处理记录见文末

## 结论

未发现 P0 级问题。P1 共 1 项：Round 11 的 bind mount 边界修复只覆盖了“挂载点本身及以下”的递归操作，单路径读写、搜索和以挂载目录为根的归档仍会穿过同设备 bind mount，可能读写或删除宿主数据。P2 主要集中在 local 目录恢复、命令绕过磁盘配额、工作区目录扫描、任务清理、登录 bcrypt 并发和零权限密钥的前端兼容性。P3 主要是资源清理、会话表、下载缓存、文档和部署脚本一致性。

Round 11 的主要修复已确认存在：setgid 保留、MCP body/message/transfer 并发限制、session 绑定上限与 TTL、数据库 session owner、挂载路径规范化、任务 lifecycle 锁等。现有 `gofmt`、`git diff --check`、`go build`、`go vet`、`go test -race -count=1 -p 1 ./...` 均通过。

## P1

### P1-1 bind mount 边界只阻止“删除/归档挂载点本身”，单路径读写、搜索和以挂载目录为根的归档仍会穿透

**位置**

- `internal/sandbox/mounts.go:66-78`：`hasMountAtOrBelow` 只判断目标路径本身或其子路径是否是挂载点
- `internal/sandbox/files.go:510-516`：`removeAllContextMounts` 只用 `hasMountAtOrBelow` 做前置检查
- `internal/sandbox/files.go:301-319`：`Open` 直接打开工作区路径，没有挂载边界检查
- `internal/sandbox/files.go:94-147`、`internal/sandbox/files.go:150-182`：`ListDir`、`ReadFile` 可进入挂载目录
- `internal/sandbox/files.go:346-415`、`internal/sandbox/files.go:380-439`、`internal/sandbox/files.go:443-477`：`writeFileAtomic`、`EditFile`、`MoveFile` 没有挂载边界检查
- `internal/sandbox/search.go:178-213`：`fs_search` 的 `WalkDir` 没有挂载点判断
- `internal/sandbox/archive.go:33-64`、`internal/sandbox/archive.go:107-150`：`PrepareDownload`/`archiveDir` 只跳过子挂载点；当 `rel` 本身是挂载目录时仍会归档其内容
- `internal/sandbox/files.go:220-248`：`WorkspaceUsage` 只在遍历到挂载点时 `SkipDir`，单路径操作不经过这里
- `deploy/entrypoint.sh:97-114`：嵌套挂载检查只在 local entrypoint 启动时执行；Docker 模式没有同等检查

**触发条件**

1. Docker 或 local 的 workspace 内存在同设备 bind mount，例如宿主 `/srv/shared` bind 到 `/data/workspace/shared`。
2. bind mount 源和 workspace 在同一文件系统，`st_dev` 相同；`sameDevice` 无法区分。
3. 用户调用以下任一操作：
   - `fs_delete("shared/file")`
   - `fs_write("shared/file")` 或 `fs_edit("shared/file")`
   - `fs_move("shared/a", "shared/b")`
   - `fs_read("shared/secret")`、`fs_search`、`fs_list("shared")`
   - `download_url("shared")` 或 `preview_site("shared")`
4. 这些路径位于挂载点内部，`hasMountAtOrBelow` 返回 false；如果 bind mount 与 workspace 同设备，`sameDevice` 也返回 true，操作直接落到宿主源目录。

**影响**

- `fs_delete("shared/file")` 可以删除宿主 bind mount 源目录中的文件。
- `fs_write`/`fs_edit`/`upload_url` 可以改写宿主数据。
- `fs_read`/`fs_search`/`fs_list`/`download_url`/`preview_site` 可以读取或导出宿主数据。
- `archiveDir` 以挂载目录为 `rel` 时会归档宿主目录内容；Round 11 只保护了“挂载点以下的子挂载”，没有保护“以挂载点为根”的归档。
- Docker 模式的 workspace 由宿主 bind mount 提供，控制进程看不到所有嵌套挂载；仅依赖控制进程的 `/proc/self/mountinfo` 不足以保证边界。

**验证说明**

当前环境没有授予 `CAP_SYS_ADMIN`，未执行真实 `mount --bind` 实测；上述路径由代码控制流确定：`removeAllContextMounts` 的 `hasMountAtOrBelow` 不检查祖先挂载点，`Open`/`writeFileAtomic`/`Search`/`archiveDir` 也没有任何挂载检查。

**建议修复**

- 增加 `mountAncestor(mounts, absPath)` 或 `nearestMount` 判断：只要目标路径位于任意挂载点之下，就视为跨边界。
- `fs_delete`、`fs_write`、`fs_edit`、`fs_move`、`upload_url` 对挂载点内部路径返回 `ErrCrossDevice`，不要只检查目标本身。
- `fs_read`、`fs_list`、`fs_search`、`download_url`、`preview_site` 要么拒绝挂载目录，要么明确跳过，不能静默读取宿主数据。
- `archiveDir` 在 `rel` 本身是挂载点时直接拒绝；`Search`/`WorkspaceUsage` 使用统一的挂载遍历器。
- Docker 模式在 `Ensure`/`Reset` 时检查 workspace 下是否存在嵌套挂载；控制进程看不到的宿主挂载需要在部署层拒绝或在容器内检查。
- 增加测试：创建同设备 bind mount 后验证 `fs_delete`、`fs_write`、`fs_search`、`download_url` 均被拒绝；测试环境需要 mount 权限时用构建标签隔离。

## P2

### P2-1 local 工作区/运行时目录被删除后重建为 `0750 root:root`，sandbox 用户无法进入

**位置**

- `internal/sandbox/manager.go:428-443`：`ensureHostDir` 统一用 `0o750` 创建目录
- `internal/sandbox/manager.go:486-491`：`ensure` 用 `workspaceReady` 缓存，工作区删除后不会重新调用 `ensureHostDir`
- `internal/sandbox/secure.go:80-140`：`ensureRuntimeDirs` 用 `0o750` 创建 runtime 根目录
- `internal/sandbox/local.go:326-335`：`ensureLocal` 调用 `ensureHostDir` 和 `prepareLocalDirs`
- `internal/sandbox/local.go:368-371`：`AT_LOCAL_PREPARED=1` 时直接跳过 `prepareLocalDirs`
- `deploy/entrypoint.sh:133`：local entrypoint 设置 `AT_LOCAL_PREPARED=1`
- `deploy/entrypoint.sh:104-114`：entrypoint 只在启动时执行 chown/chmod

**触发条件**

1. local 容器启动后，workspace 或 runtime 根目录被删除、被外部工具重建，或挂载卷首次以错误模式出现。
2. `ensureHostDir`/`ensureRuntimeDirs` 重新创建目录，默认模式为 `0750 root:root`。
3. `AT_LOCAL_PREPARED=1` 使 `prepareLocalDirs` 跳过后续修复。
4. 即使子目录 `jobs`/`sessions` 被 `prepareRuntimeSubdir` 设置为 `2770 root:sandbox`，父目录 `0750 root:root` 也不允许 sandbox 组穿越。

**实测**

用 `setpriv` 模拟 sandbox UID 访问 `0750 root:root` 下的 `2770 root:<gid>` 子目录：

```text
touch: cannot touch '/tmp/opencode/runtime-probe/jobs/probe': Permission denied
```

这确认父目录权限错误时，子目录的 group 权限无法弥补。

**影响**

- local 模式下 `exec`、`run_code`、后台任务和持久会话可能全部失败。
- `Ensure` 只在 `workspaceReady` 为 false 时创建 workspace，目录被删除后不会自愈。
- entrypoint 只在启动时修复一次，运行期间丢失目录无法恢复。

**建议修复**

- local 模式的 `ensureHostDir`/`ensureRuntimeDirs` 使用 `workspaceDirPerm()`/`runtimeDirPerm()` 创建目录，并设置 `root:sandbox` 所有权。
- `ensureRuntimeDirs` 的快速路径同时校验 runtime 根目录的 mode/owner，不只校验子目录存在。
- `ensure` 不要只用 `workspaceReady` 缓存；至少每次 `Ensure` 重新 `Lstat` workspace。
- `prepareLocalDirs` 不要在 `AT_LOCAL_PREPARED=1` 时完全跳过，或在 `ensureHostDir` 中做等价的权限修复。
- 增加测试：删除 workspace/runtime 根目录后执行 local `Exec`，断言目录被重建为 `2770 sandbox:sandbox` 且命令成功。

### P2-2 local `Exec` 在启动命令前释放 lifecycle 读锁，Reset 可以在命令启动期间清空工作区

**位置**

- `internal/sandbox/exec.go:68-87`：`Exec` 只在 `Ensure` 周围持有 `lifecycle.RLock`，随后释放并调用 `execLocal`
- `internal/sandbox/local.go:217-284`：`execLocal` 启动命令
- `internal/sandbox/local.go:465-508`：`resetLocal` 获取 lifecycle 写锁后杀进程、清 runtime、清 workspace

**触发条件**

1. 一个 local `Exec` 已完成 `Ensure`，释放 lifecycle 读锁。
2. 管理员在命令真正 `cmd.Start()` 之前执行 Reset。
3. Reset 获取写锁，杀掉当前已跟踪进程并开始 `wipeWorkspace`。
4. `Exec` 随后启动命令，命令在 Reset 之后继续写入 workspace。

**影响**

- Reset 返回后 workspace 可能再次出现新文件，破坏“重置后干净状态”的保证。
- 命令可能在 `wipeWorkspace` 删除文件的同时写入，产生部分文件或错误。
- Docker 模式通常因旧容器被删除而失败，local 模式没有容器替换这层保护。

**建议修复**

- `Exec` 在 local 模式下持有 lifecycle 读锁直到 `cmd.Start()` 完成；或者引入 generation/epoch，在 Reset 后拒绝旧请求启动。
- `resetLocal` 在杀进程后等待所有已启动命令退出，再执行 wipe。
- 增加测试：并发 local `Exec` 与 Reset，断言 Reset 返回后没有旧命令继续写文件。

### P2-3 workspace/job/session 配额只覆盖 API 写入，exec/后台/会话命令可绕过并填满宿主磁盘

**位置**

- `internal/sandbox/files.go:293-300`：`reserveWorkspaceWrite` 只服务 API 写入
- `internal/sandbox/secure.go:354`：`writeFileAtomic` 通过 `context.Background` 做配额检查
- `internal/sandbox/exec.go:184`：命令结束后只 `invalidateWorkspaceUsage`，没有配额 enforcement
- `internal/sandbox/jobs.go:114-134`：任务只预留脚本和日志大小，命令可继续写任意文件
- `internal/sandbox/jobs.go:166-198`：jobs 目录只统计常规文件，且只在启动新任务时检查
- `internal/sandbox/session.go:730-788`：会话 shell 直接写 runtime，没有总量配额
- `internal/sandbox/secure.go:49-57`：runtime 的 `jobs`/`sessions` 对 sandbox 可写

**触发条件**

1. 任意拥有 `exec` 权限的密钥执行 `dd`、`yes > file`、`cp` 或写入 `/run/ai-terminal/sessions/...`。
2. `Exec`/`ExecSession`/`StartBackground` 不会在命令运行中检查 workspace 或 runtime 大小。
3. jobs 的 1 GiB/用户 256 MiB 限制只在启动时预留，不限制运行中的命令写入其他文件。
4. `sessions` 和 Docker 的 runtime `tmp` 没有大小配额。

**影响**

- 工作区 2 GiB、jobs 1 GiB、archive 2 GiB 的配置无法阻止命令写满宿主磁盘。
- 磁盘满后 SQLite WAL/数据库写入失败，面板登录、审计、任务状态全部受影响。
- 共享沙箱中任意一个 `exec` 用户都能影响所有用户。

**建议修复**

- 对 workspace/runtime 使用文件系统项目配额、独立卷配额或 tmpfs 大小限制，而不是只依赖应用层 API 配额。
- 在 `Exec`/`ExecSession`/后台任务开始前预留预算，并在运行中通过 cgroup/文件系统配额强制执行。
- `sessions` 和 Docker runtime `tmp` 增加大小/inode 配额。
- 至少在执行结束后做一次配额检查，超限时标记失败并清理临时文件。

### P2-4 `WorkspaceUsage` 只统计文件，不统计目录；大量空目录会让每次上传触发无界扫描

**位置**

- `internal/sandbox/files.go:220-248`：`entries++` 位于 `d.IsDir()` 和 symlink 检查之后
- `internal/sandbox/files.go:237-239`：只有非常规文件才计入 `maxWorkspaceScanEntries`
- `internal/sandbox/files.go:255-279`：`cachedWorkspaceUsage` 最多缓存 5 秒
- `internal/sandbox/files.go:293-300`：`reserveWorkspaceWrite` 在写前调用扫描

**触发条件**

1. 用户通过 `exec` 在 workspace 创建大量空目录（例如 100 万个）。
2. `WorkspaceUsage` 遍历所有目录，但 `entries` 不增加，`maxWorkspaceScanEntries` 永远不触发。
3. 5 秒缓存过期后，下一次 API 写入再次完整扫描。
4. `reserveWorkspaceWrite` 使用 `context.Background()`，客户端断开也不会取消扫描。

**影响**

- 上传、`fs_write`、`fs_edit` 等 API 写入被长时间阻塞。
- 目录 inode 可被耗尽，影响 workspace、runtime 和数据库所在文件系统。
- `maxWorkspaceScanEntries` 对“只有目录”的工作区无效，和注释的防护目标不一致。

**建议修复**

- 对所有目录项计数，或分别设置目录/文件/inode 上限。
- 使用 `context` 传递请求取消信号，避免客户端断开后继续扫描。
- 增加 inode 配额或在达到目录上限时返回明确错误。

### P2-5 jobs 目录可被写入任意目录，阻塞任务存储统计和清理

**位置**

- `internal/sandbox/jobs.go:166-198`：`jobsStorageUsage` 统计 jobs 下所有条目，超过 `maxRuntimeScanEntries` 直接报错
- `internal/sandbox/jobs.go:200-259`：`reserveJobStorage` 在新任务启动时调用该统计
- `internal/sandbox/jobs.go:824-865`：`cleanupJobs` 最多 100 批，单批失败后继续下一批，没有“无进展”退出
- `internal/sandbox/jobs.go:905-914`：`removeJobFilesRoot` 使用 `root.Remove`，非空目录会失败
- `internal/sandbox/secure.go:49-57`：local 的 jobs 目录为 sandbox 可写

**触发条件**

1. sandbox 用户在 `/run/ai-terminal/jobs` 或 local runtime 的 jobs 目录下创建大量目录。
2. `jobsStorageUsage` 条目数超过 100000 后返回错误，所有新后台任务失败。
3. 用户把某个已完成任务的 `<id>.log` 替换为非空目录，`removeJobFilesRoot` 删除失败。
4. `cleanupJobs` 每批都遇到同样的失败任务，`removed` 为 0，但仍循环 100 批。

**影响**

- 任意 `exec` 用户可以阻止所有用户启动后台任务。
- 已完成任务无法清理，数据库行和日志持续增长。
- 清理任务会反复扫描同一批记录，消耗 CPU 和 I/O。

**建议修复**

- jobs 目录只允许受控文件名；拒绝/清理非任务文件和非空目录。
- `removeJobFilesRoot` 使用受边界保护的 `RemoveAll`，或先删除目录内容。
- `cleanupJobs` 在 `removed == 0` 时退出，并记录失败任务；不要无限重试同一批。
- 对 jobs 目录增加 inode/大小配额，并清理孤儿目录。

### P2-6 登录 bcrypt 没有全局并发上限，分布式请求可耗尽 CPU

**位置**

- `internal/httpapi/handlers_auth.go:214-234`：每次登录都执行 `auth.CheckPassword`
- `internal/httpapi/handlers_auth.go:98-105`：只有注册使用 `registerSem` 限制 bcrypt
- `internal/httpapi/handlers_auth.go:182-212`：登录限流按 IP 和用户名，不限制全局 bcrypt 并发
- `internal/httpapi/handlers_account.go:42-59`、`internal/httpapi/handlers_admin.go:82-102`：修改密码同样执行 bcrypt

**触发条件**

1. 攻击者从大量 IP 或使用大量不同用户名发起登录。
2. 每个 IP/用户名在窗口内只触发 5 次，但全局可以同时有大量 bcrypt。
3. bcrypt cost 10 在 2 核控制容器上可迅速占满 CPU。

**影响**

- 登录、注册、密码修改和面板 API 延迟升高或超时。
- 控制容器 CPU 配额被耗尽，MCP 和后台任务受影响。
- 单个攻击者通过代理池即可触发。

**建议修复**

- 为登录、注册、密码修改共用一个全局 bcrypt 信号量（例如 4 个槽位）。
- 在获取信号量时使用请求 context，避免排队请求无限堆积。
- 增加全局登录请求速率限制或自适应限流。

### P2-7 `allowRegister` 在数据库错误时 fail-open

**位置**

- `internal/httpapi/server.go:890-896`：`GetSetting` 出错时直接返回 `s.cfg.AllowRegister`
- `internal/httpapi/handlers_auth.go:68-73`：注册策略检查
- `internal/httpapi/handlers_auth.go:143-147`：普通注册再次检查
- `internal/httpapi/handlers_admin.go:176-184`：设置页也使用该值

**触发条件**

1. 管理员已通过设置关闭注册。
2. SQLite 暂时返回错误（busy、I/O、锁竞争等），`GetSetting` 失败。
3. `allowRegister` 回退到配置默认值 `true`，注册继续被允许。

**影响**

- 关闭注册的安全策略在数据库故障时失效。
- 设置页也会显示错误的注册状态。

**建议修复**

- `allowRegister` 返回 `(bool, error)`；数据库错误时注册返回 500，不要回退到允许。
- 设置页读取失败时返回错误或明确显示不可用状态。

### P2-8 零权限密钥返回 `permission_keys: null`，前端密钥页会抛异常

**位置**

- `internal/perm/perm.go:63-70`：`KeysFromMask` 返回 nil slice
- `internal/httpapi/handlers_keys.go:30-35`：`toKeyView` 直接赋值
- `web/app.js:623-624`：`k.permission_keys.length` 和 `k.permission_keys.map`
- `web/app.js:639`：`permChecks(k.permission_keys)` 调用 `selected.includes`

**实测**

通过当前 local 容器创建 `permissions: []` 的密钥，`GET /api/keys` 返回：

```json
"permission_keys": null
```

前端对 `null` 调用 `.length`、`.map` 或 `.includes` 会抛 `TypeError`，导致密钥页无法渲染，连删除这个密钥都需要重新调用 API。

**影响**

- 管理员创建一个无权限密钥后，面板密钥页崩溃。
- 现有密钥列表包含任何零权限密钥时，页面持续不可用。

**建议修复**

- `KeysFromMask` 返回 `make([]string, 0)`，保证 JSON 是 `[]`。
- 前端使用 `(k.permission_keys || [])` 做兜底。
- 增加 API 测试断言零权限密钥的 `permission_keys` 是空数组。

### P2-9 签名下载/归档没有 `Cache-Control: no-store`

**位置**

- `internal/httpapi/handlers_transfer.go:78-106`：`handleTransferDownload` 设置内容头但没有缓存控制
- `internal/httpapi/handlers_transfer.go:108-136`：`handleTransferArchive` 同样
- `internal/httpapi/handlers_transfer.go:258-260`：`setPreviewHeaders` 为预览设置 `Cache-Control: no-store`，下载路径没有复用

**触发条件**

1. 用户通过 `download_url` 获得签名 URL。
2. 浏览器或反向代理缓存响应。
3. 签名过期后缓存仍可被读取，或共享代理把内容提供给其他用户。

**影响**

- 工作区文件可能超出签名 TTL 被缓存。
- 多用户共享代理时存在缓存串读风险。

**建议修复**

- 下载和归档响应设置 `Cache-Control: no-store, private`，并考虑 `Pragma: no-cache` 和 `Expires: 0`。
- 继续保留 `Content-Disposition: attachment` 和 `Content-Security-Policy: sandbox`。

## P3

### P3-1 `mcpSessionWriter` 在响应头绑定 session 后没有设置 `bound`

**位置**

- `internal/httpapi/server.go:696-713`：`Write` 只在 `!bound` 时扫描响应体
- `internal/httpapi/server.go:724-728`：`captureHeader` 绑定 session 但没有设置 `bound`
- `internal/httpapi/server.go:730-748`：`captureSessionFromBytes` 只在响应体中找 `sessionId=`

**触发条件**

1. Streamable HTTP 响应头已经包含 `Mcp-Session-Id`，`captureHeader` 已绑定。
2. 工具输出正文包含 `sessionId=<attacker-chosen>`。
3. `bound` 仍为 false，正文扫描会把该 ID 也绑定到当前 key。

**影响**

- 用户可通过工具输出消耗自己的 MCP session 绑定配额，甚至推动全局表接近上限。
- 虽不能覆盖其他 key 的 session，但会造成 session 表污染和后续 404。

**建议修复**

- `captureHeader` 成功绑定后设置 `w.bound = true`，正文扫描只用于没有响应头 session 的旧版 SSE endpoint 场景。

### P3-2 `mountPoints` 读取 mountinfo 失败时 fail-open

**位置**

- `internal/sandbox/mounts.go:14-18`：读取 `/proc/self/mountinfo` 失败返回 nil
- `internal/sandbox/files.go:510-516`：mounts 为空时只依赖 `sameDevice`
- `deploy/entrypoint.sh:18-25`：mountinfo 不可读时直接返回成功

**影响**

- 如果 `/proc` 被限制或 mountinfo 读取失败，同设备 bind mount 的递归保护退化为 `st_dev` 比较。
- 与 P1-1 叠加时，删除/归档可能进入挂载目录。

**建议修复**

- 对破坏性操作，mountinfo 不可读时返回错误而不是 fail-open。
- 在启动时检查 mountinfo 可读性并记录警告或拒绝启动。

### P3-3 `CleanupOrphanSessions` 没有条目上限，非法目录会拖慢清理

**位置**

- `internal/sandbox/session.go:946-1012`：`ReadDir(256)` 循环遍历 sessions 目录
- `internal/sandbox/session.go:977-985`：只处理符合 `sessionIDPattern` 的目录，非法目录直接跳过
- `internal/sandbox/secure.go:49-57`：local sessions 目录对 sandbox 可写

**影响**

- sandbox 用户可以在 sessions 下创建大量非法名称目录，清理任务每次遍历全部条目。
- 非法目录不会被删除，inode 持续增长。

**建议修复**

- 增加扫描条目上限和非法目录清理策略。
- 对 sessions 目录增加 inode/大小配额。

### P3-4 `statusWriter` 包装后丢失 `Flusher`，`transferGuard` 也没有 defer 释放限流槽

**位置**

- `internal/httpapi/server.go:788-807`：`statusWriter` 未实现 `Flush`/`Hijack`
- `internal/httpapi/handlers_transfer.go:31-43`：`idleResponseWriter.Flush` 只在底层实现 `http.Flusher` 时生效
- `internal/httpapi/server.go:809-824`：`transferGuard` 在 handler 返回后才 `finish`，没有 defer

**影响**

- 预览/下载路径的显式 Flush 可能变成 no-op。
- handler panic 时 limiter 的 inflight 不会释放，直到 cleanup 窗口。

**建议修复**

- `statusWriter` 实现 `Flush`、`Unwrap` 和必要的 `Hijack`。
- `transferGuard` 使用 defer 调用 `finish`，并根据 status 判断成功。

### P3-5 `handleJobsCleanup` 使用默认 60 秒响应 deadline，清理可能超时

**位置**

- `internal/httpapi/server.go:424-426`：普通 API 默认 60 秒写 deadline
- `internal/httpapi/handlers_dashboard.go:96-116`：清理任务可能处理 100 批、每批 500 条
- `internal/sandbox/jobs.go:838-865`：清理循环

**影响**

- 清理操作可能超过 60 秒，客户端收到超时，但后台仍在继续。
- 用户重试会叠加清理任务。

**建议修复**

- 为 `/api/jobs/cleanup` 设置更长的 deadline，或改为异步任务并返回任务 ID。

### P3-6 `handleUpdateKey` 空 body 返回 200

**位置**

- `internal/httpapi/handlers_keys.go:127-163`：`name`、`permissions`、`enabled` 全为 nil 时仍调用 `UpdateKeyAtomic`
- `internal/db/keys.go:182-217`：没有字段变化时只检查存在性并提交

**影响**

- API 客户端可能误以为更新成功。
- 与 `handleUpdateUser` 的 “nothing to update” 行为不一致。

**建议修复**

- 在 handler 中拒绝三个字段都为 nil 的请求，返回 400。

### P3-7 `handleNetwork` 对非法网络模式返回 502

**位置**

- `internal/httpapi/handlers_dashboard.go:72-94`：直接调用 `SetNetwork` 并把错误映射为 `BadGateway`
- `internal/sandbox/manager.go:1072-1078`：非法模式返回普通错误

**影响**

- 客户端输入错误被报告为上游网关错误，语义不准确。
- 监控会把客户端错误计入 5xx。

**建议修复**

- 在 handler 中先校验 `bridge`/`none`，返回 400；只有 Docker 操作失败才返回 502。

### P3-8 `/healthz` 不检查数据库

**位置**

- `internal/httpapi/server.go:493-495`：固定返回 `{"ok":true}`

**影响**

- 数据库不可用时健康检查仍然成功，容器编排不会重启或摘除实例。

**建议修复**

- 增加轻量 DB ping，或提供 `/readyz` 区分存活和就绪。

### P3-9 `localStatus` 总是报告 running

**位置**

- `internal/sandbox/local.go:445-463`：local 状态固定 `State=running`、`Running=true`

**影响**

- workspace/runtime 权限损坏、磁盘满或初始化失败时，面板仍显示沙箱运行中。

**建议修复**

- 检查 workspace/runtime 可访问性和磁盘状态，失败时返回明确状态。

### P3-10 `entrypoint` 的 `-maxdepth 64` 与 `AT_LOCAL_PREPARED` 跳过会留下深层 root 文件

**位置**

- `deploy/entrypoint.sh:104-114`：`find -maxdepth 64`
- `deploy/entrypoint.sh:133`：设置 `AT_LOCAL_PREPARED=1`
- `internal/sandbox/local.go:368-371`：后续不再执行 `prepareLocalDirs`

**影响**

- 超过 64 层的已有文件不会被 chown，sandbox 用户无法读写。
- 恢复目录时同样不会触发修复。

**建议修复**

- 不要依赖固定深度；使用受超时保护的完整遍历，或在 `ensureHostDir` 中做权限修复。
- 对 `AT_LOCAL_PREPARED` 增加版本/校验，而不是永久跳过。

### P3-11 `wipeWorkspace` 每个顶层条目都重新读取 mountinfo

**位置**

- `internal/sandbox/manager.go:1103-1136`：遍历顶层条目并调用 `removeAllContext`
- `internal/sandbox/files.go:506-508`：`removeAllContext` 每次调用 `mountPoints()`

**影响**

- 顶层条目很多时，wipe 会重复读取 `/proc/self/mountinfo`，增加 I/O 和 CPU。
- Reset 更容易触及 9 分钟超时。

**建议修复**

- 在 `wipeWorkspace` 开始时读取一次 mount 集合，之后调用 `removeAllContextMounts`。

### P3-12 文档与部署脚本存在不一致

**位置**

- `README.md:90`：仍写着 local “不创建独立 cgroup”，但 `internal/sandbox/local.go:53-125` 已实现 per-exec cgroup
- `README.md:196-200`、`README.md:344`：建议透传 `X-Real-IP`，但 `internal/iputil/proxy.go:106-109` 明确不使用 `X-Real-IP`
- `README.md:167-194`：配置表缺少 `AT_WORKSPACE_QUOTA`、`AT_TRUSTED_PROXIES`
- `deploy/install.sh:67-71`：local 示例没有 `--security-opt no-new-privileges`、`--memory`、`--cpus`、`--pids-limit`，与 `README.md:64-77` 不一致

**影响**

- 运维可能误以为 local 没有 cgroup 或 `X-Real-IP` 生效。
- 按 install.sh 示例部署时缺少资源限制和安全选项。

**建议修复**

- 同步 README 和 install.sh 的 local 示例。
- 明确 `X-Real-IP` 不被信任，或实现并测试该头。
- 在配置表补充 `AT_WORKSPACE_QUOTA` 和 `AT_TRUSTED_PROXIES`。

### P3-13 `canonicalMountPath` 的注释与实现不一致

**位置**

- `internal/sandbox/mounts.go:80-91`：注释称解析“最长存在前缀”，实际只在整条路径存在时 `EvalSymlinks`，失败则返回原绝对路径

**影响**

- 非存在路径或父目录为符号链接时，mount source 比较可能不一致。
- 目前调用方大多传入已存在路径，但未来扩展容易误用。

**建议修复**

- 按 `config.canonicalHostPath` 的方式实现最长存在前缀解析，或修改注释并限制调用条件。

### P3-14 `hasMountAtOrBelow` 对根路径 `/` 的 prefix 处理不完整

**位置**

- `internal/sandbox/mounts.go:66-78`：`filepath.Clean("/")` 后 `prefix` 为 `//`，不会匹配 `/data` 等子路径

**影响**

- 当前配置禁止 workspace 为 `/`，因此不是实际可达路径；但辅助函数语义不完整，后续复用可能出错。

**建议修复**

- 单独处理 `clean == string(filepath.Separator)`，使用 `clean` 作为前缀而不是 `clean + separator`。

## 已确认的 Round 11 修复

- setgid 保留：`internal/config/config.go:568` 使用 `mode.Perm() | (mode & os.ModeSetgid)`；local 容器实测 `/data/workspace`、`/data/runtime` 为 `2770 sandbox:sandbox`，root 创建的 `0660 root:sandbox` 文件可被 sandbox 读取。
- MCP body/message/transfer 限流：`mcpBodyGuard`、`messageGuard`、`downloadGuard`、`transferGuard` 均存在。
- MCP session 绑定：每 key/用户上限、24 小时空闲 TTL、DB session owner 均存在。
- 资源最小值：`ParseMemory` 拒绝四舍五入为 0，`Load` 要求至少 16 MiB，CPU 至少 0.01。
- 任务 lifecycle：`StartBackground` 在脚本写入和启动期间保持 lifecycle 读锁。
- 下载/上传/归档路径：签名和挂载检查已覆盖主要递归入口，但 P1-1 说明边界仍不完整。

## 验证记录

- `gofmt -l .`：无输出
- `git diff --check`：无输出
- `go build ./...`：通过
- `go vet ./...`：通过
- `go test -race -count=1 -p 1 ./...`：通过（auth/config/db/httpapi/iputil/mcp/perm/sandbox）
- 零权限密钥实测：`GET /api/keys` 返回 `"permission_keys": null`，确认 P2-8
- local 权限实测：`0750 root:root` 父目录下 `2770 root:<gid>` 子目录对非 root 用户不可写，确认 P2-1 的权限模型
- local 容器实测：`/data/workspace`、`/data/runtime` 为 `2770 sandbox:sandbox`，数据库/WAL/SHM 为 `0600 root:root`，确认 Round 11 setgid 修复有效
- 未执行真实 bind mount 实测：当前环境没有 `CAP_SYS_ADMIN`，P1-1 由代码路径和 `mountinfo` 语义确认

## 处理记录（2026-12-12）

本轮已按报告逐项修复，未改变单沙箱共享模型。

### P1

- P1-1：新增 `mountWithinWorkspace`/`mountWithinCanonical` 和 `mountPointsChecked`，统一判断目标是否位于 workspace 内嵌挂载点或其下。`fs_read`/`fs_list`/`fs_stat`/`fs_write`/`fs_edit`/`fs_move`/`fs_delete`/`fs_search`/`download_url`/`preview_url`/`preview_site` 均已覆盖；归档以挂载目录为根时直接拒绝，遍历时跳过子挂载。Docker 创建/重建容器后会在容器内读取 `/proc/self/mountinfo`，发现 `/workspace` 下嵌套挂载即拒绝并删除新容器。entrypoint 在 mountinfo 不可读时改为失败关闭。

### P2

- P2-1：新增 `ensureWorkspaceDir` 和 `prepareRuntimeBase`，每次 `Ensure` 都校验并修复 workspace/runtime 根目录权限与所有权；runtime 快速路径同时校验根目录 mode/owner；local 根目录被删除后可自愈。新增删除 workspace/runtime 后执行 local `Exec` 的回归测试。
- P2-2：local `Exec` 持有 lifecycle 读锁直到 `cmd.Start()` 完成且 PID 已登记，Reset 不会再与命令启动交错。
- P2-3：`Exec` 结束后执行一次 workspace 配额检查，超限返回错误。文件系统级配额仍依赖部署层卷/项目配额；后台任务和会话仍受各自单文件上限约束，应用层无法阻止运行中的 shell 写满磁盘，此边界保留。
- P2-4：`WorkspaceUsage` 对所有目录项计数，包含目录和符号链接，达到上限即拒绝继续扫描。
- P2-5：jobs 统计只接受 `<job-id>.sh/.log/.exit/.pid`，非法条目直接清理；删除任务文件改用 `RemoveAll`；清理批次无进展时立即退出。
- P2-6：登录、注册、修改密码和管理员改密共用一个 4 槽 bcrypt 信号量，并支持请求取消。
- P2-7：`allowRegister` 改为返回 `(bool, error)`；数据库错误时注册和设置读取返回 500，不再 fail-open。
- P2-8：`KeysFromMask(0)` 返回空切片，JSON 固定为 `[]`；前端对 `permission_keys` 增加空值兜底；新增 API 断言。
- P2-9：下载和归档响应增加 `Cache-Control: no-store, private`、`Pragma: no-cache`、`Expires: 0`，并新增下载头测试。

### P3

- P3-1：`captureHeader` 绑定 session 后设置 `bound` 并清空扫描缓冲。
- P3-2：破坏性操作和读取路径使用 `mountPointsChecked`，mountinfo 不可读时失败关闭；entrypoint 同样失败关闭。
- P3-3：`CleanupOrphanSessions` 增加扫描条目上限，并清理超过 TTL 的非法条目。
- P3-4：`statusWriter` 实现 `Flush`；`transferGuard` 使用 defer 释放限流槽，panic 时按失败计数。
- P3-5：`/api/jobs/cleanup` 写 deadline 延长到 10 分钟。
- P3-6：`PATCH /api/keys/{id}` 三个字段都为空时返回 400。
- P3-7：`handleNetwork` 先校验 `bridge`/`none`，非法值返回 400。
- P3-8：`/healthz` 增加 2 秒 DB ping，失败返回 503。
- P3-9：`localStatus` 检查 workspace/runtime/jobs/sessions/transfers/tmp，缺失或类型错误时返回 `degraded` 且 `running=false`。
- P3-10：entrypoint 去掉 `-maxdepth 64`，依赖受超时保护的完整 `find -xdev`。
- P3-11：`wipeWorkspace` 每次 wipe 只读取一次 mountinfo，并复用规范化的 workspace 根路径。
- P3-12：README 修正 local cgroup 描述、移除 `X-Real-IP` 信任说明、补充 `AT_WORKSPACE_QUOTA`/`AT_TRUSTED_PROXIES`；`install.sh` local 示例补齐安全选项和资源限制。
- P3-13：`canonicalMountPath` 改为解析最长存在前缀。
- P3-14：`hasMountAtOrBelow` 对根路径 `/` 使用单斜杠前缀。

### 新增测试

- `TestMountWithinWorkspace`、`TestHasMountAtOrBelowRoot`、`TestNestedMountTargets`、`TestCanonicalMountPathResolvesExistingPrefix`
- `TestLocalExecRecreatesDeletedDirs`
- `TestKeysFromZeroMaskIsEmptySlice`
- 零权限密钥 `permission_keys` JSON 为 `[]`、空 PATCH 返回 400、下载响应 `no-store`

### 本轮验证

- `gofmt -l .`：无输出
- `git diff --check`：无输出
- `go build ./...`：通过
- `go vet ./...`：通过
- `go test -race -count=1 -p 1 ./...`：通过（auth/config/db/httpapi/iputil/mcp/perm/sandbox）

## 已知边界

- 当前仍是单沙箱共享模型；跨用户读取工作区、任务日志和会话输出属于架构边界。
- Docker 模式下控制进程持有 Docker socket，rootful Docker + 可写 bind mount 的宿主逃逸风险依赖 rootless Docker、userns-remap 或 nosuid 挂载。
- local 模式依赖容器边界；直接宿主运行只适合隔离的单用户主机。
- 命令本身可以写入 workspace/runtime，应用层配额无法替代文件系统级配额；需要强隔离时应使用独立卷、项目配额或每用户独立实例。
