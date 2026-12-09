# AI Terminal 代码审查报告（第二轮）

- 审查日期：2026-12-07
- 审查对象：`github.com/ssdxftx/ai-terminal`
- 审查提交：`3d0ee90`（`main`）
- 上一轮报告基线：`docs/CODE_REVIEW_REPORT.md`（提交 `10c5465`）
- 审查范围：全部 Go 后端代码、MCP 传输与工具、Web 面板 JavaScript、Dockerfile、Compose、安装脚本、沙箱镜像定义、GitHub Actions。
- 验证命令：
  - `gofmt -l .`
  - `go vet ./...`
  - `go test -race -count=1 ./...`
  - `go build ./...`
- 验证结果：以上命令全部通过。本轮使用临时 overlay 测试验证了 FIFO 阻塞、Host 头注入、关闭访问策略后旧链接仍有效等行为；临时测试未写入仓库。
- 说明：本轮只做审查，没有修改源码。

## 1. 执行摘要

上一轮 C 级和 H 级问题基本修复完成。工作区与运行时文件操作已统一到 `os.Root`，宿主机符号链接逃逸回归测试通过；SVG 预览已强制下载并增加 CSP；空权限不再等同于全部权限；`container_reset` 已同时限制创建权限和调用用户角色；任务列表、任务状态和任务终止已按 owner 过滤；上传、读取、编辑和归档增加了单次上限；安全响应头、Secure cookie 默认值、日志脱敏、Docker capability 和资源限制等也已经落地。

本轮没有发现新的宿主机文件系统路径逃逸。剩余风险集中在以下几个方向：

1. 运行时目录仍然对沙箱可写，控制进程直接信任其中的脚本、FIFO、pid、exit 和日志文件。
2. 任务和会话的生命周期没有随容器 Reset 清理，后台任务状态依赖客户端轮询更新。
3. 会话没有 owner，任务运行时目录对沙箱内所有用户可见。
4. 磁盘配额、任务日志轮转、归档总量限制仍然缺失。
5. MCP 绝对链接直接使用请求 Host，存在签名链接域名劫持风险。
6. 登录限流可被成功登录重置，注册限流没有定期清理。
7. 关闭临时访问不会撤销已经签发的链接。

建议先修复 P0-1 和 P0-2，再处理 P1 级隔离、限流和 Host 头问题。

## 2. 风险分级

| 等级 | 含义 |
| --- | --- |
| P0 | 可导致服务不可用、控制进程阻塞/OOM、状态长期不一致，需优先修复 |
| P1 | 可导致跨用户数据泄露、任务/会话接管、链接劫持、磁盘耗尽或限流绕过 |
| P2 | 可导致功能异常、部分更新、配置不可用、特定条件下的资源放大 |
| P3 | 影响有限，属于健壮性、可维护性、文档或纵深防御改进 |

## 3. 上一轮修复验证

| 编号 | 状态 | 验证结论 |
| --- | --- | --- |
| C-01 宿主机文件系统越界 | 已修复 | 工作区与运行时文件操作已使用 `os.Root`；符号链接、悬空链接和 `..` 逃逸测试通过。 |
| C-02 SVG 同源 XSS | 已修复 | SVG 预览返回 `attachment`，并附加 CSP sandbox；站点预览同样生效。 |
| C-03 权限绕过 | 已修复 | 空权限不授予任何工具；`container_reset` 创建时限制普通用户，调用时再次校验管理员角色。 |
| C-04 任务所有权 | 部分修复 | 任务列表、状态和终止已按 owner 过滤；会话和运行时文件仍没有隔离。 |
| C-05 资源耗尽 | 部分修复 | 单次读取/编辑/写入/上传已有上限，上传已流式化；磁盘配额、任务日志轮转和运行时特殊文件仍未处理。 |
| H-01 空闲回收 | 部分修复 | 已检查 active 和 running 任务；陈旧 running 任务仍会让回收永久失效。 |
| H-02 注册/管理员竞态 | 已修复 | 单实例内注册与最后管理员操作已加锁并事务化；多实例部署仍存在跨进程竞态。 |
| H-03 安全响应头 | 已修复 | CSP、X-Frame-Options、nosniff、Referrer-Policy、HSTS 已添加。 |
| H-04 Token/转发头 | 部分修复 | 日志已脱敏，转发头只信任私网 peer；直接 Host 头仍可控制工具返回的绝对链接。 |
| H-05 HTTP/工具超时 | 部分修复 | HTTP ReadTimeout、工具超时上限、执行并发上限已添加；有限传输的写超时仍缺失。 |
| H-06 Docker 加固 | 部分修复 | capability、内存、swap、nofile、日志轮转已加固；控制进程仍以 root 持有 Docker socket。 |

## 4. P0 问题

### P0-1 运行时目录和特殊文件可让控制进程阻塞或耗尽内存

- 等级：P0
- 位置：
  - `internal/sandbox/secure.go:226-247`
  - `internal/sandbox/session.go:57-169`
  - `internal/sandbox/session.go:349`
  - `internal/sandbox/jobs.go:107`
  - `internal/sandbox/jobs.go:149`
  - `internal/sandbox/jobs.go:206`
  - `internal/sandbox/exec.go:153-172`
  - `internal/sandbox/secure.go:116-153`
  - `internal/sandbox/files.go:112-131`
  - `internal/sandbox/archive.go:210-219`
  - `internal/sandbox/search.go:64-68`

#### 问题

`writeRuntime` 使用 `root.WriteFile` 写入 `sessions/<id>/start.sh`。`session_id` 由客户端选择，沙箱可以在同一路径预先创建 FIFO。控制进程随后在 `open(O_WRONLY)` 处永久阻塞，`ExecSession` 尚未启动 shell 就已经挂死。

`readRuntime` 使用 `root.ReadFile` 读取 `.exit`、`.pid` 和会话 pid 文件，没有大小上限，也没有普通文件校验。沙箱把 `.exit` 替换成超大文件会直接消耗控制进程内存；替换成 FIFO 会阻塞 `job_status`、`job_kill` 和 `session_close`。

`readTailRuntime`、`readWindowRuntime`、`Open`、`OpenTransfer` 都没有拒绝 FIFO、socket 或 device 文件。工作区或运行时中的 FIFO 可以让 `fs_read`、`preview_url`、`download_url` 和 `job_status` 长期阻塞。

`archiveDir` 第二次遍历时直接 `wsRoot.Open(p)` 复制非目录文件。目录中放一个 FIFO 就能让目录归档永久阻塞。

`execRaw` 使用无上限 `bytes.Buffer`，且 `wg.Wait()` 不响应上下文取消。运行时中的 `start.sh` 在控制进程写入和容器执行之间被改成无限循环或 `cat /dev/zero` 时，`ensureSessionShell` 会无限挂起或耗尽内存。

#### 证据

临时测试确认了两条阻塞路径：

- 工作区 FIFO 会让 `ReadFile` 阻塞，直到出现 writer；
- 运行时 `sessions/<id>/start.sh` 为 FIFO 时，`writeRuntime` 会阻塞，直到出现 reader。生产路径中对应 `ExecSession` 在启动 shell 前调用 `writeRuntime`，因此该请求会永久占用一个执行槽。

#### 影响

任何拥有 `exec`、`exec_background` 或 `session_id` 使用权的密钥都能让控制进程阻塞。重复请求可占满 16 个并发执行槽，并让 active 计数长期不归零，导致空闲回收失效。超大运行时文件可以直接让控制进程 OOM。

#### 修复建议

- 所有运行时和工作区文件读取先执行 `Lstat`/`fstat`，只接受普通文件；FIFO、socket、device 直接拒绝。
- 读取使用 `O_NONBLOCK` 打开，并限制最大字节数；`.exit` 和 `.pid` 只允许很小的固定上限。
- `writeRuntime` 改为写临时普通文件后 `Rename`，拒绝已有 FIFO 或符号链接。
- `execRaw` 使用有上限的缓冲区，监听 `ctx.Done()`，取消时关闭 attach 连接。
- `archiveDir` 和 `Search` 只处理普通文件，跳过或拒绝 FIFO。
- 增加 FIFO、超大伪文件和无限输出脚本的回归测试。

### P0-2 Reset/网络切换后任务和会话状态没有清理，空闲回收会永久失效

- 等级：P0
- 位置：
  - `internal/sandbox/manager.go:382-417`
  - `internal/sandbox/manager.go:420-446`
  - `internal/sandbox/jobs.go:104-131`
  - `internal/sandbox/jobs.go:260-286`
  - `internal/sandbox/manager.go:515-547`

#### 问题

`Reset` 只删除容器和 `sandbox_meta`，没有把旧任务标记为失败或删除，也没有清理 `m.sessions`。`SetNetwork` 调用 `Reset`，同样会留下旧任务和旧会话。

后台任务只有客户端调用 `job_status` 或 `/api/jobs` 时，`refreshJob` 才会读取 `.exit` 并更新数据库。一个已经结束但无人轮询的任务会永远保持 `running`。

`CleanupJobs` 明确跳过 `running` 任务，因此无法清理上述陈旧记录。

`reapIdle` 发现 `CountRunningJobs() > 0` 就不停止容器。一个已经结束但未轮询的任务会让沙箱永远不休眠。

重置或网络切换时正在执行的 `Exec` 也可能拿到已经删除的容器 ID，产生间歇性失败。

#### 影响

任务状态与真实容器状态不一致。管理员重置或切换网络后，旧任务仍显示运行中，容器无法进入空闲回收，宿主资源无法释放。旧会话 map 和旧 pid 文件还可能影响新容器中的会话恢复。

#### 修复建议

- `Reset` 和 `SetNetwork` 前先标记或删除该沙箱下的所有 running 任务，并清空 session map、关闭旧 shell。
- 增加后台任务 reconciler，定期读取 `.exit`、检查进程存活，更新所有 running 任务，不再依赖客户端轮询。
- `CleanupJobs` 处理过期的 running 任务，并支持分批清理全部旧记录。
- 增加生命周期锁，Reset 前取消或等待 active exec，避免删除正在使用的容器。

## 5. P1 问题

### P1-1 会话没有 owner，跨用户可接管或关闭会话

- 等级：P1
- 位置：
  - `internal/sandbox/session.go:38-53`
  - `internal/sandbox/session.go:57-169`
  - `internal/sandbox/session.go:325-341`
  - `internal/mcp/tools.go:31-34`
  - `internal/mcp/tools.go:169-178`

`session_id` 是客户端自选字符串。`ExecSession` 和 `session_close` 只校验格式，不校验调用者是否创建了该会话。任意拥有 `exec` 权限的密钥都可以接入另一个用户的 shell 状态、向该会话 FIFO 写入命令，或关闭另一个用户的会话。

`maxSessions = 128` 是全局上限。一个用户可以占满所有会话槽，阻止其他用户创建会话。

#### 修复建议

- 会话记录增加 `user_id` 和 `key_id`，执行和关闭时校验 owner。
- 运行时路径按用户或 key 命名空间化。
- 增加每用户会话上限和空闲会话清理。

### P1-2 `/run/ai-terminal` 可写并共享，任务日志、会话输出和归档对其他用户可见

- 等级：P1
- 位置：
  - `internal/sandbox/manager.go:281-284`
  - `internal/sandbox/jobs.go:70-78`
  - `internal/sandbox/session.go:184-201`
  - `internal/sandbox/archive.go:161-162`
  - `internal/httpapi/handlers_transfer.go:213-231`

运行时目录被挂载到沙箱 `/run/ai-terminal`，容器内 root 可以读写。任何有 `exec` 权限的用户都能：

- 读取 `/run/ai-terminal/jobs/*.log` 中的其他用户任务输出；
- 读取 `sessions/*/out` 和 `transfers/*.tar.gz`；
- 向其他用户的 session FIFO 写入命令；
- 替换 `.exit`、`.pid`、`start.sh` 等控制文件。

这使 job owner 过滤只能保护 MCP 和面板接口，无法保护运行时文件本身。

`@transfers/` 前缀还存在命名空间混淆：工作区中名为 `@transfers/x` 的文件签名后，下载会尝试打开运行时归档 `x`。

#### 修复建议

- 不要把运行时目录整体可写挂载到共享沙箱。
- 至少按用户或 key 分目录，并限制控制文件的写入者。
- 如果产品坚持单沙箱共享模型，需要在 README 明确说明有 `exec` 权限即可读取所有运行时状态和归档。
- 为运行时下载使用独立 action 或显式前缀，避免与工作区路径混淆。

### P1-3 缺少磁盘配额，容器可无限生成任务日志、会话输出和归档

- 等级：P1
- 位置：
  - `internal/sandbox/session.go:22`
  - `internal/sandbox/jobs.go:77`
  - `internal/sandbox/archive.go:19-20`
  - `internal/sandbox/archive.go:161-162`
  - `internal/sandbox/manager.go:280-308`

任务日志和会话输出在单条命令执行期间可以无限增长。`maxSessionOutputBytes` 只在下次命令开始前截断，无法限制当前命令的输出。

每次目录下载都会生成新的 tar.gz，归档保留 24 小时且没有数量上限。

运行时目录和 `/workspace` 都直接使用宿主磁盘，容器内 `dd` 或大文件写入没有配额。

上传有 200 MiB 单次限制和 4 并发限制，但总磁盘占用没有上限。

#### 修复建议

- 为工作区和运行时增加磁盘配额或定期清理。
- 任务日志在写入过程中轮转或限制单文件大小。
- 限制归档数量和总大小。
- 使用有存储上限的容器存储驱动，或定期检查宿主剩余空间并拒绝新写入。

### P1-4 Host 头直接控制 MCP 返回的绝对链接

- 等级：P1
- 位置：
  - `internal/mcp/server.go:89-104`
  - `internal/mcp/tools.go:538-550`

`injectRequest` 无条件使用 `r.Host`。`absoluteURL` 在未配置 `AT_PUBLIC_URL` 时直接拼接 `scheme://host`。任意 MCP 客户端都可以设置 `Host: attacker.example`，让 `upload_url`、`download_url` 和 `preview_url` 返回攻击者域名的签名链接。

临时测试结果：

```text
absoluteURL = http://attacker.example/transfer/download?x=1
```

签名仍在真实服务器上有效。受害者打开攻击者域名后，攻击者可以代理或窃取带签名的 URL。

#### 修复建议

- 优先要求配置 `AT_PUBLIC_URL`。
- 未配置时返回相对路径，或对 Host 做严格 allowlist。
- 将 Host 与 `AT_LISTEN_ADDR`、`AT_PUBLIC_URL` 或显式配置的域名校验。
- 不要仅凭请求头生成外部链接。

### P1-5 登录限流可被成功登录重置，注册限流没有定期清理

- 等级：P1
- 位置：
  - `internal/httpapi/handlers_auth.go:100-139`
  - `internal/httpapi/server.go:66-80`
  - `internal/httpapi/ratelimit.go:85-98`

任意成功登录都会执行 `reset(userKey)` 和 `reset(ipKey)`。攻击者用自己的账号成功登录后，可以重置 IP 级失败计数，继续对大量用户名做密码尝试，绕过 IP 全局限制。

`registerLimiter` 使用了 `loginLimiter`，但 `RunMaintenance` 只清理 `loginLimiter`。注册限流的 map 会随不同 IP 永久增长。

两个 limiter 的 `fail` 都会为每个 key 创建记录，缺少条目上限。

#### 修复建议

- IP 级失败计数只在真正成功的目标账号登录时有限度重置。
- 使用独立滑动窗口或令牌桶处理 IP 级限制。
- 统一清理两个 limiter。
- 增加最大条目数和淘汰策略。

### P1-6 关闭临时访问不会撤销已经签发的链接

- 等级：P1
- 位置：
  - `internal/sandbox/transfer.go:86-120`
  - `internal/sandbox/access.go:71-86`
  - `internal/httpapi/handlers_transfer.go:26-71`
  - `internal/httpapi/handlers_transfer.go:135-146`

`AccessPolicy` 只在生成新链接时通过 `ClampAccessTTL` 检查。`VerifyTransfer` 和 `VerifySite` 只验证 HMAC 和过期时间。

管理员关闭临时访问后，已经发出的上传、下载、预览和站点链接仍可继续使用直到过期。临时测试确认：`SetAccessPolicy(false, 15m)` 后旧 preview 链接仍返回 200。

#### 修复建议

- 验证签名时同时检查当前 access policy。
- 或关闭/修改策略时轮换签名 secret，使所有旧链接立即失效。
- 增加策略关闭后旧链接被拒绝的回归测试。

## 6. P2 问题

### P2-1 `search` 结果可被单个长行放大到数百 MB

- 等级：P2
- 位置：`internal/sandbox/search.go:18-19`、`internal/sandbox/search.go:82-90`

`maxSearchFileBytes` 限制单文件 2 MiB，但 `maxSearchLineBytes` 允许单行 1 MiB，`max` 允许 500 条 hits。多个文件各命中一条 1 MiB 的长行，可产生约 500 MiB 的内存和 MCP 响应。

建议限制单条命中文本长度（例如 200-500 字节）和总输出字节数，并对搜索结果使用上下文取消。

### P2-2 目录归档的容量限制存在 TOCTOU

- 等级：P2
- 位置：`internal/sandbox/archive.go:141-155`、`internal/sandbox/archive.go:170-219`

第一次 `WalkDir` 统计 512 MiB 和 20000 文件后，第二次遍历不再检查总量。文件在两次遍历之间增长或新增会突破限制。

归档期间也没有对每个文件复制做大小上限。文件缩小或增大时还可能导致 tar 头大小与实际内容不一致。

建议第二次遍历按累计字节限制复制，并处理文件大小变化。

### P2-3 设置、密钥更新和密码修改不是原子操作

- 等级：P2
- 位置：
  - `internal/httpapi/handlers_admin.go:185-209`
  - `internal/httpapi/handlers_keys.go:120-143`
  - `internal/httpapi/handlers_account.go:31-43`
  - `web/app.js:1124-1129`

问题包括：

- 保存设置时先写 access 和 allow_register，再切换网络；网络切换失败时前面的设置已经生效。
- 面板保存设置总会发送 `network`，`SetNetwork` 即使模式未变也会重建容器，杀死正在运行的沙箱任务。
- `handleUpdateKey` 的名称、权限和启用状态分别写库，后续失败会留下部分更新。
- 修改密码先 `SetPassword`，再删除会话和重新签发会话；中间失败会导致密码已改但旧会话仍有效或当前设备下线。

建议先完成全部校验，再使用事务或显式回滚。`SetNetwork` 在模式未变化且容器健康时直接返回。密码修改封装为单个原子数据库操作。

### P2-4 配置校验拒绝普通 `/home`/`/root` 路径，且不解析符号链接

- 等级：P2
- 位置：`internal/config/config.go:150`、`internal/config/config.go:197-218`

`validateHostDir` 禁止任何位于 `/home`、`/root` 下的数据目录。实际验证：

```text
AT_DATA_DIR=/home/app/ai-terminal/data
error: sandbox workspace must not be inside /home
```

这会让常见开发或单机部署无法启动。

校验只做 lexical `filepath.Clean`，不调用 `EvalSymlinks`。通过符号链接可以把数据目录指向 `/etc` 等敏感位置。

`AT_DB_PATH` 没有被限制在工作区之外。显式配置到工作区内会让沙箱读取或修改含签名 secret 的数据库。

建议允许普通用户目录，或改为显式危险目录黑名单。校验前解析真实路径。拒绝数据库路径落在 workspace/runtime 内。对已有目录收紧权限。

### P2-5 网络默认 bridge，沙箱可直接访问内网和云元数据

- 等级：P2
- 位置：`internal/config/config.go:161`、`internal/sandbox/manager.go:285`

默认网络为 `bridge`。容器可以访问宿主可达的内网服务，包括云环境中的元数据端点。对于面向低权限用户的共享终端，这是横向移动和凭据泄露面。

建议默认 `none`，需要联网时由管理员显式开启，或对 bridge 网络增加 egress 限制。

### P2-6 transfers/preview/site 没有写超时，慢客户端可长期占用 goroutine

- 等级：P2
- 位置：`internal/httpapi/server.go:158-165`、`cmd/server/main.go:59-67`

`needsDeadline` 对 `/transfer/` 和 `/preview-site/` 返回 false，而全局 `WriteTimeout=0`。大文件下载和站点静态文件可以以极慢速度读取，长期占用连接和文件句柄。

建议为有限长度的 transfer/preview 设置写截止时间，只有 MCP 和 SSE 保持无写超时。或使用 `context` 控制复制循环。

### P2-7 生命周期竞态：Reset、空闲回收和执行槽等待没有协调

- 等级：P2
- 位置：`internal/sandbox/manager.go:515-544`、`internal/sandbox/exec.go:57-70`、`internal/sandbox/manager.go:132-145`

`Exec` 先 `Ensure` 拿到容器 ID，再等待 `execSlot`。等待期间空闲回收或 Reset 可能停止或删除容器，随后 Exec 使用旧 ID 失败。

`reapIdle` 在释放锁后做 `CountRunningJobs` 和 `ContainerStop`，与 `Ensure`/`Exec` 开始执行之间存在窗口。

建议增加生命周期锁或引用计数。停止容器前重新检查 `active` 和 `lastUsed`。执行槽等待期间也刷新使用时间。

### P2-8 `removeByName` 使用子串匹配，可能删除无关容器

- 等级：P2
- 位置：`internal/sandbox/manager.go:332-341`

`filters.Arg("name", containerName)` 按名称子串匹配。宿主机上名称包含 `ai-terminal-sandbox` 的其他容器也会被强制删除。

建议按精确名称或项目标签过滤，只删除自己创建的容器。

## 7. P3 问题与改进项

| 位置 | 问题 | 建议 |
| --- | --- | --- |
| `internal/sandbox/exec.go:116-119` | `ContainerExecInspect` 失败但 `copyErr == nil` 时会被当成退出码 0 | 区分 inspect 错误并返回失败 |
| `internal/sandbox/jobs.go:79-86` | 先启动后台进程，后写数据库；`CreateJob` 失败会产生孤儿任务 | 失败时终止进程或先创建记录 |
| `internal/sandbox/jobs.go:260-263` | `CleanupJobs` 只取最近 200 条 | 分批遍历或按时间删除 |
| `internal/sandbox/session.go:47-49` | 全局 128 会话上限可被单个用户占满 | 增加每用户上限和空闲清理 |
| `internal/sandbox/session.go:127` | 会话输出超过窗口时从尾部读取，可能丢失 begin marker | 从起始位置限制读取，避免最终超时杀会话 |
| `internal/sandbox/archive.go:244-263` | `cleanupArchives` 使用 `ReadDir(-1)` | 限制每次清理条目数 |
| `internal/sandbox/archive.go:55-87` | `OpenTransfer` 没有限制后缀，也允许运行时目录内符号链接目标 | 限制 `.tar.gz`，拒绝符号链接 |
| `internal/sandbox/secure.go:37-64` | 运行时子目录使用 `0777` | 使用最小必要权限 |
| `internal/sandbox/manager.go:157-171` | `ensureHostDir` 使用 `0777` | 与 `EnsureDirs` 保持一致，使用 0750 |
| `internal/config/config.go:195-206` | 已有目录不收紧权限；数据库文件可能为 `0644` | 启动时设置 `0700`/`0600` |
| `internal/sandbox/transfer.go:23-39` | `signingSecret` 首次生成存在并发覆盖窗口 | 使用互斥锁或数据库唯一写入 |
| `internal/httpapi/handlers_transfer.go:87-133` | 下载接口缺少统一 sandbox CSP 纵深防护 | 对附件内容附加 `CSP: sandbox` |
| `internal/httpapi/server.go:167-181` | `strings.Contains(path, "..")` 会误拒绝 `a..b.css` | 只拒绝路径段的 `..` |
| `internal/httpapi/server.go:307-315` | `decodeJSON` 使用 `LimitReader` | 改用 `MaxBytesReader` 并检测超限 |
| `internal/httpapi/handlers_auth.go:126` | 登录失败审计写入原始用户名，可接近请求体上限 | 限制审计字段长度 |
| `deploy/install.sh:30` | 提示打开明文 HTTP，但 `AT_SECURE_COOKIES` 默认 true | 安装脚本提示或自动设置 |
| `web/app.js:815-819` | 任务页面仍提示输出在 `.jobs` | 改为 `/run/ai-terminal/jobs` |
| `docs/DEVELOPMENT_REPORT.md:308-336` | 仍描述旧的 `.jobs`、`.sessions`、`.transfers` 路径 | 同步为运行时目录 |
| `Dockerfile:9-19`、`deploy/docker-compose.yml:32` | 控制进程以 root 挂载 Docker socket | 使用 Docker socket proxy 或 rootless 方案 |

## 8. 验证与复现实验

### 8.1 常规验证

```text
gofmt -l .
go vet ./...
go test -race -count=1 ./...
go build ./...
```

以上命令全部通过。主测试套件未覆盖本轮新增的 FIFO、Host 头、访问撤销和会话 owner 场景。

### 8.2 临时验证结果

使用 `go test -overlay` 执行了不写入仓库的临时测试：

| 场景 | 结果 |
| --- | --- |
| 工作区 FIFO 作为 `ReadFile` 目标 | `ReadFile` 阻塞，直到出现 writer |
| 运行时 `sessions/<id>/start.sh` 为 FIFO | `writeRuntime` 阻塞，`ExecSession` 在启动 shell 前挂起 |
| MCP 请求设置 `Host: attacker.example` | `absoluteURL` 返回 `http://attacker.example/...` |
| 关闭临时访问后请求旧 preview 链接 | 仍返回 200，旧链接未撤销 |
| 旧版 `jobs` 表升级到带 `user_id/key_id` 结构 | 迁移成功，可正常插入新任务 |

### 8.3 复现要点

1. FIFO 测试：在运行时 `sessions/<id>/start.sh` 创建 FIFO，然后调用带相同 `session_id` 的 `exec`。
2. Host 头测试：直接设置 HTTP 请求的 `Host` 头，调用 `upload_url` 或 `download_url`，观察返回链接的 origin。
3. 访问撤销测试：先生成 preview 链接，再调用 `SetAccessPolicy(false)`，请求旧链接。
4. 任务状态测试：启动一个后台任务，任务结束后不再轮询 `job_status`，观察数据库状态和空闲回收。

## 9. 建议修复顺序

1. 修复 P0-1：拒绝运行时/工作区特殊文件，限制运行时读取大小，改造 `execRaw` 和脚本写入。
2. 修复 P0-2：Reset/网络切换清理任务和会话，增加任务 reconciler，修复空闲回收。
3. 修复 P1-1 和 P1-2：会话 owner、运行时目录隔离或明确共享边界。
4. 修复 P1-3 和 P1-4：磁盘配额、Host 头校验。
5. 修复 P1-5 和 P1-6：登录限流和访问策略撤销。
6. 处理 P2：归档 TOCTOU、原子更新、配置校验、写超时、生命周期竞态。
7. 补充 P3 中的文档、权限和健壮性改进。

## 10. 建议新增的回归测试

- 工作区 FIFO、运行时 FIFO 和目标路径为 FIFO 的读取测试，确认请求在有限时间内返回错误。
- `sessions/<id>/start.sh` 为 FIFO 或超大文件时，`ExecSession` 在限定时间内失败。
- `.exit` 和 `.pid` 为超大文件时，`job_status` 和 `job_kill` 不产生大块内存分配。
- 目录归档中包含 FIFO、socket 或超大文件时，归档在限定时间内失败或被跳过。
- 关闭临时访问后，旧 upload/download/view/site 链接全部被拒绝。
- MCP 请求使用异常 Host 头时，返回链接使用配置的公共域名或相对路径。
- Reset 后 `jobs` 中没有 running 记录，`sessions` map 为空，空闲回收可以停止容器。
- 后台任务结束但不轮询时，reconciler 能将状态更新为 finished。
- 两个用户使用相同 `session_id` 时，会话按 owner 隔离或明确返回冲突。
- 保存设置时网络模式未变化，不应重建容器或杀死运行中的任务。
- 普通 `/home` 部署路径可以启动；符号链接指向敏感目录时启动被拒绝。
- 数据库路径位于工作区时启动被拒绝。

## 11. 保留的架构边界

以下问题属于当前架构的已知边界，本轮未发现可直接利用的宿主机路径逃逸：

- 所有用户共享同一个 `/workspace`，文件工具之间没有用户隔离。
- 控制进程以 root 运行并持有 Docker socket，控制进程被利用时等价于宿主 root。
- 沙箱容器内默认以 root 运行，便于安装软件；隔离依赖 Docker 边界。
- 默认网络为 bridge，容器可访问宿主可达网络。
- 运行时目录通过独立 bind mount 暴露给沙箱，任务、会话和归档对容器内用户可见。

这些边界应在 README 中持续明确，并优先通过 Docker socket proxy、网络 egress 限制、每用户独立实例或运行时目录隔离来降低风险。

## 12. 修复记录（2026-12-07）

本轮已按报告实施修复，源码与测试均已更新。修复状态如下：

| 编号 | 状态 | 说明 |
| --- | --- | --- |
| P0-1 | 已修复 | 运行时和工作区文件读写只接受普通文件；使用 `O_NONBLOCK`/`O_NOFOLLOW` 防止 FIFO 阻塞和符号链接；运行时写入改为临时文件加原子重命名；`execRaw` 使用有界缓冲并响应上下文取消；归档和搜索跳过特殊文件；增加 FIFO 和超限文件回归测试。 |
| P0-2 | 已修复 | Reset 和 SetNetwork 会失败所有 running 任务、清空会话 map、重建 sessions/jobs 运行时目录；新增后台任务 reconciler，定期把已结束但无人轮询的任务更新为终态；CleanupJobs 会处理陈旧的 running 记录。 |
| P1-1 | 已修复 | 会话记录包含用户和密钥信息；执行和关闭会话校验 owner；增加每用户会话上限；owner 文件支持进程重启后的基础校验。 |
| P1-2 | 部分修复 | 归档下载改用独立 `/transfer/archive` 端点和独立签名 action，消除 `@transfers/` 命名空间混淆；运行时目录权限收紧为 0750，并在 README 明确说明共享运行时边界。单容器共享模型下，拥有 `exec` 权限的用户仍可读取运行时文件，彻底隔离需要每用户独立实例。 |
| P1-3 | 部分修复 | 前台执行、后台任务和持久会话增加 `ulimit -f` 单文件限制；任务日志和会话输出受该限制约束；归档限制数量、单包大小和保留总量。工作区总磁盘配额仍依赖宿主存储配额或运维层限制。 |
| P1-4 | 已修复 | 未配置 `AT_PUBLIC_URL` 时返回相对链接，不再信任请求 Host；增加 Host 头回归测试。 |
| P1-5 | 已修复 | 成功登录不再重置 IP 级失败计数；注册限流纳入定期清理；限流表增加条目上限和优先淘汰未封锁条目的策略。 |
| P1-6 | 已修复 | `VerifyTransfer` 和 `VerifySite` 在验证时检查当前访问策略；关闭临时访问后旧链接立即返回 403；增加单元和 HTTP 回归测试。 |
| P2-1 | 已修复 | 搜索结果单行截断到 512 字节，并增加结果总字节上限。 |
| P2-2 | 已修复 | 归档第二次遍历重新检查文件数、累计字节和普通文件类型，按 tar 头大小复制，避免 TOCTOU 和 FIFO 阻塞。 |
| P2-3 | 已修复 | 设置更新失败时回滚访问策略和注册开关；网络模式未变化时不再重建容器；密钥更新改为单事务；密码修改与会话轮换改为单事务。 |
| P2-4 | 已修复 | 允许普通 `/home` 和 `/root` 数据目录；校验前解析符号链接；限制数据库路径落在工作区或运行时目录；收紧目录和数据库文件权限。 |
| P2-5 | 已修复 | 默认沙箱网络改为 `none`，Compose 同步调整，需要联网时由管理员显式切换。 |
| P2-6 | 已修复 | transfers 和 preview-site 增加 10 分钟读写截止时间，常规 API 保持 30 秒读、60 秒写，只有 SSE/MCP 保持长连接。 |
| P2-7 | 已修复 | 增加生命周期读写锁；Reset 等待执行完成；执行槽等待不再阻塞 Reset；空闲回收在锁内重新检查活跃状态和任务数。 |
| P2-8 | 已修复 | 容器增加管理标签，删除时按标签或精确名称匹配，不再使用 Docker 名称子串过滤。 |
| P3 | 已修复/已记录 | 修复 inspect 错误处理、后台任务孤儿记录、任务清理批次、会话窗口读取、归档清理条目、运行时权限、签名密钥竞态、下载 CSP、静态路径判断、请求体上限和审计字段长度；更新安装提示、Web 文案和开发文档。Docker socket 代理和宿主磁盘总配额仍属于部署层建议。 |
