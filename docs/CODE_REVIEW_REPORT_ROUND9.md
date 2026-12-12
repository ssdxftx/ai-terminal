# CODE REVIEW REPORT ROUND 9

审查日期：2026-12-10

审查范围：当前工作区全部生产代码、测试、前端、Dockerfile、部署脚本、CI 工作流和主要文档。采用逐文件阅读加调用链核对；未修改业务源码。

## 1. 结论摘要

- P0：0 个。
- P1：3 个。1 个是 local 运行时功能回归，1 个是默认初始化安全风险，1 个是 MCP batch 资源放大。
- P2：21 个。集中在会话控制面、任务状态伪造、登录限流、MCP 权限撤销延迟、归档清理和资源边界。
- P3：30 个。主要是纵深防御、配置健壮性、部署供应链、前端错误处理和测试缺口。
- 当前 `go test -count=1 -p 1 ./...` 全部通过，但现有测试没有覆盖 root + su-exec 的真实 local 权限模型，也没有覆盖并发限流、会话控制文件伪造、归档临时文件、MCP batch 资源等关键场景。

本轮最值得先处理的是 `P1-1`、`P1-2`、`P1-3`。

## 2. P1 问题

### P1-1 默认 local 模式下 run_code 无法读取临时脚本

位置：
- `internal/sandbox/code.go:40-46`
- `internal/sandbox/local.go:254-317`
- `internal/sandbox/secure.go:49-58`

问题：`RunCode` 把脚本写入 `runtime/tmp/run-*`，随后通过 `su-exec sandbox` 执行解释器。`tmp` 子目录在 `ensureRuntimeDirs` 中固定为 `0750`，属主为控制进程的 root；`prepareLocalDirs` 又明确跳过 `tmp` 和 `transfers`，不会把 `tmp` 或脚本 chown 给 sandbox。

触发条件：单镜像默认 local 运行时，控制进程 root，`su-exec sandbox` 降权。

影响：sandbox 用户无法穿越 root:root 的 `tmp` 目录读取脚本，`run_code` 在 local 模式下失败。这不是重置后才出现的问题，而是首次使用就可能失败；现有测试以测试进程 UID 执行，未触发降权路径。

建议：把运行脚本放到 sandbox 可读的目录，例如 workspace 内的受控临时目录，或为 `tmp` 建立 sandbox 组可执行的权限模型；同时补充 root + su-exec 场景的集成测试。

### P1-2 默认空 bootstrap token 时第一个公网注册者直接成为管理员

位置：
- `internal/httpapi/handlers_auth.go:75-107`
- `internal/config/config.go:253`
- `internal/config/config.go:275`
- `deploy/docker-compose.yml:36`

问题：`AT_ALLOW_REGISTER` 默认 true，`AT_BOOTSTRAP_TOKEN` 默认空。用户表为空时，`handleRegister` 在 `allowRegister` 检查之前进入首管理员分支；当 `cfg.BootstrapToken == ""` 时跳过令牌校验，直接创建 admin 并签发会话。

触发条件：新实例启动后、运维完成首个管理员注册前，服务已暴露到不可信网络。

影响：任意访问者可抢先注册管理员，接管面板、MCP key、沙箱和所有数据。README 已提示公网必须设置 token，但代码和 compose 默认值仍是空，属于默认不安全。

建议：首管理员创建要求显式非空 `AT_BOOTSTRAP_TOKEN`；或 token 为空时只允许回环地址/本地 setup 完成初始化；至少让 `AT_ALLOW_REGISTER=false` 能阻止首管理员自动创建。


### P1-3 旧版/无会话 JSON-RPC batch 响应无总量预算

位置：
- `internal/mcp/legacy.go:120-151`
- `internal/mcp/server.go:63`
- `internal/sandbox/secure.go:14-20`

问题：batch 只限制 100 条消息，逐条执行 `HandleMessage` 并把每条响应完整 `json.Marshal` 后存入 `out`，最后统一写出。单条 `fs_read` 最多可读 8 MiB，100 条即可在控制进程内存中累积数百 MiB 到接近 1 GiB 的响应；batch 内顺序执行，也不会触发 FS 全局并发上限。

触发条件：持有 `fs_read` 权限的任意 key 向 `/mcp/rpc` 或旧版 `/mcp` 发送 100 条大文件读取。

影响：控制进程内存放大、GC 压力和潜在 OOM；多用户环境下可由低权限 key 触发。

建议：为 batch 总响应设置字节预算；超限返回错误或截断；设置 MCP tool result 大小上限；改为逐条写出并 flush；必要时降低 batch 条数。

## 3. P2 问题

### P2-1 local Reset 依赖 setgid 继承恢复 jobs/sessions 权限

位置：
- `internal/sandbox/manager.go:418-432`
- `internal/sandbox/manager.go:892-917`
- `internal/sandbox/local.go:254-317`

问题：`resetRuntimeState` 和 `wipeRuntime` 删除 `jobs`、`sessions` 后用 `root.MkdirAll(name, perm.Perm())` 重建，代码本身没有恢复 sandbox 属主，也没有显式设置 `2770`。在官方单镜像中，`runtime` 根目录由 entrypoint 设置为 `2770` 且组为 sandbox，新建子目录会继承 setgid 和组，所以默认路径可以工作；但该正确性依赖父目录的 setgid 位和进程 umask。如果 runtime 根目录被外部 chmod、使用自定义 `AT_RUNTIME_DIR`、跳过 entrypoint 或 `AT_LOCAL_PREPARED` 设置不当，重建的 `jobs`/`sessions` 会变成 root 私有，后台任务和持久会话随即失效。`prepareLocalDirs` 由 `sync.Once` 和 `AT_LOCAL_PREPARED=1` 控制，不会在重置后修复；`ensureRuntimeDirs` 在目录已存在时也不会修复权限。

触发条件：local 运行时 Reset 后，runtime 根目录的 setgid/组属性丢失，或非官方 entrypoint 启动。

影响：`exec_background` 无法写任务文件，`exec` 带 `session_id` 和 `session_close` 失败；错误可能表现为普通任务失败。

建议：重建 `jobs`、`sessions` 后显式恢复 sandbox 属主和 `2770` 权限，不依赖父目录继承；把 `prepareLocalDirs` 改成可重入或可失效；`ensureRuntimeDirs` 发现权限漂移时修复；补充 Reset 后任务和会话的集成测试。

### P2-2 登录限流检查与失败计数不是原子操作

位置：
- `internal/httpapi/ratelimit.go:47-82`
- `internal/httpapi/handlers_auth.go:167-190`

问题：`allow` 只检查是否已封锁，不占用一次尝试；`fail` 在 bcrypt 校验之后才记录。并发请求可以同时通过 `allow`，然后各自执行 bcrypt。

影响：并发登录可突破 `LoginMaxAttempts`，形成 bcrypt CPU 放大和更有效的密码喷洒。

建议：在锁内完成“检查并占用一次尝试”，失败后再调整计数；或对 IP 维度做独立的令牌桶/并发上限。

### P2-3 登录封禁路径每次请求都写审计

位置：`internal/httpapi/handlers_auth.go:167-173`

问题：IP 已封禁后，429 分支仍同步执行 `AddAudit`。该路径本身没有去重或限流。

影响：攻击者携带 CSRF cookie 高频请求可不断插入 `audit_logs`，SQLite 单连接写锁争用会拖慢全部数据库操作。

建议：封禁路径不落库，或按时间窗口采样/去重；对 429 响应设置每 IP 最小间隔。

### P2-4 修改密码接口没有失败限流

位置：`internal/httpapi/handlers_account.go:19`

问题：`/api/me/password` 校验当前密码，但没有失败计数、退避或封禁，错误与成功状态可区分。

影响：已窃取会话的攻击者可在会话有效期内无限猜测账户密码，成功后获得长期口令；同时消耗 bcrypt CPU。

建议：复用登录限流，按 userID 和 IP 维度记录失败；失败返回统一文案。

### P2-5 X-Real-IP 回退可被伪造

位置：`internal/iputil/proxy.go:92-109`

问题：当对端可信且 `X-Forwarded-For` 为空或整条链都是可信地址时，代码直接采用 `X-Real-IP`。如果可信代理没有覆盖该头、也没有追加 XFF，客户端可自带任意 `X-Real-IP`。

影响：注册、登录和审计使用的 `clientIP` 可被伪造，从而绕过每 IP 限流、污染审计。

建议：无 XFF 时优先使用 `RemoteAddr`；仅在明确配置“代理会覆盖 X-Real-IP”时启用该回退。

### P2-6 会话 shell.pid/keep.pid 被无条件信任，可误杀进程

位置：
- `internal/sandbox/session.go:1005-1029`
- `internal/sandbox/session.go:995`
- `internal/sandbox/session.go:703-728`

问题：`killSession` 读取可写的 `shell.pid`、`keep.pid`，解析后直接执行 `kill -KILL -pid`。`closeOrphanSession` 传入空 generation，完全跳过归属校验。控制文件和命令共享可写运行时目录。

影响：local 模式下命令可改写 pid 文件，让控制进程误杀同 UID 其他进程；极端情况下可杀死服务进程。pid 复用或目录被替换也会造成误杀。

建议：pid 文件和 generation 只放在命令不可写的位置；所有 kill 路径强制校验 generation；kill 前校验 `/proc/<pid>/cmdline` 或 cgroup 归属；禁止空 generation 放行。

### P2-7 持久会话的 dd 输出预算是“会话生命周期累计 8 MiB”

位置：
- `internal/sandbox/session.go:696-728`
- `internal/sandbox/session.go:828-845`

问题：`dd bs=4096 count=2048` 只在 shell 启动时执行一次。`truncateSessionOutput` 每次命令前把 `out` 截断为 0，但 `dd` 的 count 已经消耗，不会重置。

影响：同一 shell 累计输出达到 8 MiB 后，`dd` 退出，后面的命令输出被 `cat >/dev/null` 丢弃，结束标记不再落盘。表现为会话“突然只能超时”，随后被 kill 并重启。

建议：每条命令前重启输出管道，或让输出 cap 按单次命令而不是 shell 生命周期计算；同时统一使用 `cfg.MaxOutputBytes` 推导上限。

### P2-8 用户命令与控制标记共用 FIFO stdin

位置：
- `internal/sandbox/session.go:416`
- `internal/sandbox/session.go:727`

问题：`exec sh < "$dir/in" 2>&1 | ...` 让用户命令继承同一个 FIFO 作为 stdin。控制进程写入的 begin/end 标记和后续请求 payload 都可能被命令读取。

影响：`cat`、`read`、`python` 等命令可以吞掉结束标记，甚至读取下一条命令；可伪造退出码、让控制进程提前返回，导致跨请求 desync。

建议：执行用户命令时把 stdin 重定向到 `/dev/null` 或专用 fd；控制标记通过独立通道传递，不要依赖命令可读的 stdin。

### P2-9 Reset 与会话创建/执行存在竞态

位置：
- `internal/sandbox/manager.go:803-804`
- `internal/sandbox/manager.go:892-917`
- `internal/sandbox/session.go:340-427`

问题：Reset 持 `lifecycle` 写锁，但 `resetRuntimeState` 没有持 `sessInitMu`; `ExecSession` 在 `Ensure` 后释放 `lifecycle.RLock`，随后继续写 owner/start.sh 并启动 shell。

影响：Reset 可能删除目录时，ExecSession 又在同一路径创建目录或启动 shell，产生孤儿目录、旧会话残留，或在新容器上继续使用旧 `ContainerID`。

建议：`resetRuntimeState`、`sessionState`、`CleanupOrphanSessions` 使用同一初始化锁；或让 lifecycle RLock 覆盖整个会话建立与命令执行；Reset 先标记并等待所有会话结束。

### P2-10 空闲回收器忽略持久会话

位置：`internal/sandbox/manager.go:1109-1144`

问题：`reapIdle` 只检查 `active > 0` 和 `CountRunningJobs()`，没有检查 `m.sessions` 或 keep 进程。

影响：会话两次命令之间 `active==0` 时，容器可能被 stop，持久 shell 的 `cd`、环境变量和后台状态丢失；下次命令虽然会重启 shell，但“持久”语义被破坏。

建议：存在未关闭会话或 keep 进程时跳过停止，或将会话活跃度纳入 `lastUsed`。

### P2-11 任务 .exit/.pid 缺失或异常会被误判为任务结束

位置：
- `internal/sandbox/jobs.go:323-362`
- `internal/sandbox/jobs.go:465-488`

问题：`refreshJobState` 读到可解析 `.exit` 且 `jobExitStillRunning` 返回 false 时直接标记 finished；`.exit` 为特殊文件或超限时直接标记 failed，不检查 PID；`jobGone` 在 pid 文件缺失、pid 解析失败时直接返回 true。

影响：local 和 Docker 下命令都能写 jobs 目录，伪造或删除 `.exit`/`.pid` 可把运行中的任务标记 finished/failed，释放配额和存储额度，进程继续运行形成孤儿。

建议：控制状态移到命令不可写的位置；存活探测失败时保持 running；只有明确死亡证据才接受退出标记；对 `.exit` 增加属主、时间、文件类型校验。

### P2-12 归档临时文件不清理，删除失败也会被低估

位置：
- `internal/sandbox/archive.go:212-214`
- `internal/sandbox/archive.go:321-381`

问题：
- 归档先写 `.at-archive-*.tmp` 再 rename；进程崩溃、OOM 或 kill 会留下 tmp 文件，`cleanupArchives` 只识别 `.tar.gz`，不会清理 tmp。
- `cleanupArchives` 忽略 `root.Remove` 的错误，并把条目从 `keep` 移除，后续 total/count 不再包含实际仍存在的文件。

影响：tmp 可长期占用磁盘；失败删除会让归档数量和总量被低估，新归档可突破 `maxArchiveCount`、`maxArchiveTotalBytes`。

建议：启动时和定期清理 `.at-archive-*.tmp`；只有删除成功才从 keep 移除；删除失败的文件继续计入 total/count 并记录日志。

### P2-13 搜索扫描上限可被大文件绕过，长行会终止整个搜索

位置：
- `internal/sandbox/search.go:81-92`
- `internal/sandbox/search.go:149-153`

问题：`scannedFiles` 和 `scannedBytes` 只在文件是普通文件且小于 2 MiB 时累加；超过 2 MiB 的文件被跳过但不计入上限，`WalkDir` 仍会遍历和 stat 所有条目。`bufio.ErrTooLong` 被当成 `false, nil`，调用方把它解释为停止整个 walk。

影响：大量大文件可绕过文件数/字节上限，产生高目录遍历开销；单个超长行文件会让后续文件全部不被搜索。

建议：所有普通文件或目录项计入扫描预算；达到上限停止；ErrTooLong 只跳过当前文件并标记 truncated，继续搜索其他文件。

### P2-14 MCP 管理员缓存导致角色撤销延迟

位置：
- `internal/mcp/server.go:180-199`
- `internal/mcp/server.go:225-241`

问题：`keyIsAdmin` 按 UserID 缓存 30 秒；`jobAccess`、`sessionAccess` 和 `toolFilter` 都使用缓存结果。只有 `container_reset` 使用 `keyIsAdminNow`。

影响：管理员被降级后，key 在最多 30 秒内仍被视为管理员，可查看/终止其他用户任务、关闭其他用户会话、在 `container_status` 中看到管理员字段。

建议：跨用户读取、终止会话、终止任务和敏感状态展示使用 `keyIsAdminNow`；角色变更时主动清理缓存；或缩短 TTL。

### P2-15 MCP 工具错误原样回传内部信息

位置：`internal/mcp/tools.go:147`、`:164`、`:175`、`:209`、`:221`、`:242`、`:251`、`:278`、`:298`、`:323`、`:343`、`:358`、`:369`、`:381`、`:385`、`:403`、`:407`、`:414`、`:428`、`:447`、`:451`、`:476`、`:480`、`:514`、`:548`

问题：大量处理器使用 `mcp.NewToolResultErrorFromErr("...", err)` 直接返回底层错误文本。

影响：任意拥有对应工具权限的 key 可从失败信息中获得宿主绝对路径、运行时目录、Docker socket、容器 ID、权限错误等内部信息。

建议：对外返回固定错误码和通用文案，详细错误写服务端日志；仅管理员可见 Docker 错误和运行时配置；文件系统错误做路径脱敏。

### P2-16 upload 权限可覆盖任意工作区文件

位置：
- `internal/mcp/tools.go:374-394`
- `internal/sandbox/files.go:303-355`
- `internal/perm/perm.go:35`

问题：`upload_url` 只要求 `upload` 权限，签名后通过 `WriteFileFrom` 写入任意工作区路径；`writeFileAtomic` 使用 rename 覆盖已有文件，没有区分新建和覆盖。

影响：只有 `upload`、没有 `fs_write` 的 key 可以覆盖已有源码、配置或数据。若产品预期 `upload` 只允许新增，这是权限边界绕过。

建议：明确 upload 语义；限制到固定上传目录或只允许新建；覆盖已有文件要求 `fs_write`。

### P2-17 设置/网络/重置并发与回滚缺口

位置：
- `internal/httpapi/handlers_admin.go:174-240`
- `internal/httpapi/handlers_dashboard.go:52-83`

问题：`settingsMu` 覆盖最长约 9 分钟的 `ApplyNetwork`，其他管理员请求排队；DB 失败时网络回滚错误被忽略；`handleReset` 不持 `settingsMu`，可与网络切换并发交错。

影响：并发管理操作出现长时间阻塞、运行态与数据库不一致，或 Reset 和网络切换互相覆盖。

建议：缩短锁粒度或使用单飞队列；回滚失败记录告警；Reset 与网络切换统一串行化。

### P2-18 MCP batch 没有总执行时限

位置：
- `internal/mcp/legacy.go:131-139`
- `internal/mcp/tools.go:575-588`

问题：batch 内逐条执行，没有总 deadline；单条 `exec` 可到 1 小时，`container_reset` 可到 9 分钟。

影响：一个 batch 可占用连接和 goroutine 数小时到数十小时；HTTP 层 70 分钟写 deadline 只在最终写出时生效。

建议：为 batch 设置总时限和总工具调用预算；超时取消剩余消息；限制 batch 内长任务数量。

### P2-19 Docker exec 取消不会终止容器内进程

位置：`internal/sandbox/exec.go:117-143`

问题：`runCtx` 取消后，代码关闭 attach 流并返回错误，但没有终止容器内已启动的 exec 进程；只有 `timeout` 包装器自身到达超时才杀命令。

影响：客户端取消请求或父 context 提前结束时，命令仍可能运行到超时，占用 CPU、内存和 PID。

建议：取消时在容器内定位并终止该 exec 的进程组，或使用独立的短超时/进程组包装，确保取消传导到实际命令。

### P2-20 改密不撤销 MCP key

位置：
- `internal/db/sessions.go:61-80`
- `internal/db/users.go:182-190`

问题：用户改密或管理员重置密码只删除 `sessions`，不撤销 `mcp_keys`。

影响：凭据泄露后修改密码，已泄露的 MCP key 仍然有效，攻击者保留沙箱访问能力。是否可接受取决于产品对 API key 生命周期的定义。

建议：提供“改密时撤销所有 API key”的选项，或在安全文档中明确 key 独立于密码生命周期。

### P2-21 非管理员仍能看到 DockerError 等宿主信息

位置：
- `internal/httpapi/handlers_dashboard.go:16-20`
- `internal/mcp/tools.go:493-508`

问题：仪表盘只清空 `Workspace` 和 `ContainerID`，没有清空 `DockerError`；MCP `container_status` 也向非管理员输出 `docker_error`、`image`、`network`。

影响：错误信息可能包含 socket 路径、主机路径和部署细节。

建议：非管理员统一清空 Docker 错误和宿主侧字段。

## 4. P3 问题

### 配置与认证

- `internal/config/config.go:75-121`：`envInt`、`envInt64`、`envFloat`、`envDuration` 对非法值静默回退默认值。安全敏感值拼写错误不会阻止启动，实际值与配置意图不一致。建议对安全敏感数值/时长使用严格解析。
- `internal/config/config.go:287`：`AT_SANDBOX_IDLE` 接受负值，`StartIdleReaper` 在 `timeout <= 0` 时直接返回，负值会静默关闭空闲回收。建议拒绝负值或明确只允许 0 和正值。
- `internal/config/config.go:479-513`：`restrictDir` 对 data dir 内部直接设置精确 mode，可能把原本更严格的 `0700` 放宽为 `0711`/`0750`；`AT_DB_PATH` 位于 data dir 外时还会 chmod 外部目录。建议只收紧不移除已有权限，或要求 DB 目录位于 data dir 内。
- `internal/auth/auth.go:31-50`：用户名和密码最小长度按字节计算，但错误文案写“characters”。中文等宽字符可能用更少字符满足长度要求。建议按 rune 计长度，bcrypt 72 字节上限仍按字节。
- `internal/auth/auth.go:34-38`：用户名允许任意 Unicode 字母/数字，没有规范化或 confusable 防护，可创建视觉上接近管理员的用户名。建议限制 ASCII 或引入规范化。

### 数据库

- `internal/db/db.go:54-66`：sidecar 检查或 Chmod 失败时直接返回错误，没有关闭已打开的 `sqlDB`，启动失败路径泄漏连接和文件句柄。建议所有错误返回前先 `Close`。
- `internal/db/db.go:23-30`、`:58-67`：主库和 sidecar 的 `Lstat` 与 `sql.Open`/`Chmod` 之间存在 TOCTOU；只拒绝符号链接，不拒绝目录、FIFO、设备文件；未覆盖 `-journal`。建议使用目录 fd + `openat`/`O_NOFOLLOW`，或要求数据库目录不可被非特权用户写入。
- `internal/db/db.go:148-192`：迁移 DDL 不在事务中，`ensureColumn` 先 `PRAGMA table_info` 再 `ALTER TABLE`，多实例同时启动可能重复加列失败。建议使用 `BEGIN IMMEDIATE` 或 `PRAGMA user_version` 串行化。
- `internal/db/users.go:132-135`、`:199-201`：`UpdateUserRole` 和 `SetPassword` 是可导出的旁路方法，绕开最后管理员保护和会话撤销。建议取消导出或合并到带保护的方法。
- `internal/db/users.go:165-177`：条件 UPDATE 影响 0 行时统一返回 `false, nil`，无法区分“最后一个管理员”和“用户已被并发删除/角色已变化”。建议返回明确错误或结果枚举。
- `internal/db/jobs.go:59-63`：`SetJobFinished` 无条件更新，不限制当前状态为 running。并发 reconciler 或延迟 exit marker 可把已 killed/failed 的任务覆盖为 finished。建议加 `WHERE status='running'` 并检查影响行数。
- `internal/db/jobs.go:173-175`：`IsUniqueViolation` 依赖错误字符串包含 `unique constraint`，驱动格式变化或不同唯一约束都会误判。建议使用 SQLite 错误码。
- `internal/db/audit.go:17-20`：`AddAudit` 不限制 detail 长度和写入速率。建议在数据库层截断 detail，并考虑审计写入速率或表大小上限。
- `internal/db/sessions.go:18-23`：`CreateSession` 没有每用户会话数上限，也没有过期索引。建议限制每用户会话数并增加 `sessions(expires_at)` 索引。
- `internal/db/keys.go:138-141`：`UpdateKeySecret` 不检查 `RowsAffected`。key 被并发删除时轮换仍返回成功和新 secret，但数据库没有对应记录。建议 0 行返回 `ErrNotFound`。

### HTTP API 与代理

- `internal/httpapi/handlers_auth.go:59-73`、`:112`：注册流程在检查 `allowRegister` 之前执行 bcrypt，且 bcrypt 在全局 `registerMu` 内。注册关闭时仍可消耗 CPU，多 IP 并发会串行化。建议先检查开关，哈希移出全局锁。
- `internal/httpapi/handlers_auth.go:177-190`：`GetUserByUsername` 的非 `ErrNotFound` 数据库错误仍使用 dummy hash 并返回 401，掩盖数据库故障。建议区分 404 与 500。
- `internal/httpapi/handlers_auth.go:118-121`：注册接口对已存在用户名返回 409，可用于枚举有效用户名。建议统一结果或增加更严格的限流和审计。
- `internal/httpapi/middleware.go:28-58`：CSRF 令牌未绑定会话、未签名，也没有校验 Origin/Referer。当前 `SameSite=Lax` 加双提交未发现直接绕过，但纵深防御不足。建议绑定会话或 HMAC 签名，增加 Origin 校验，使用 `__Host-` 前缀。
- `internal/httpapi/ratelimit.go:84-110`：超过 10000 条时仅随机采样 64 条淘汰，极端 key 翻涌下可能淘汰仍处于封禁中的条目。建议按过期时间清理或使用分片 LRU。
- `internal/httpapi/server.go:330-332`：`/healthz` 未认证返回 available/docker/runtime；`/api/permissions` 公开。建议健康检查只返回 `ok`，详细信息改为认证或内部端口。
- `internal/httpapi/server.go:193-196`：`POST /mcp` 未纳入 `streamGuard`，工具调用型 POST 不受全局/每 key 流配额约束。建议为 POST 也加每 key 并发上限。
- `internal/httpapi/server.go:379-394`：`mcpAuth` 对非法 Bearer 每次执行 `GetKeyByHash`，没有失败限流。建议按 IP 做短窗口限流。
- `internal/httpapi/handlers_transfer.go:86`、`:116`、`:175`、`:261`：未认证签名端点在验签前访问数据库，且无速率限制。建议缓存签名密钥和访问策略，并对 transfer 端点加每 IP 轻量限流。
- `internal/httpapi/handlers_transfer.go:96`、`:126`、`:199`、`:271`：传输错误直接回显 `err.Error()`，可能泄露主机路径。建议对外返回固定文案。
- `internal/httpapi/handlers_dashboard.go:100`、`:112`：任务清理和列表错误直接回显内部错误。建议统一错误文案。
- `internal/httpapi/handlers_admin.go:53-73`：管理员修改自己的密码不要求当前密码，专用 `/api/me/password` 反而要求。窃取管理员会话的攻击者可改密持久化。建议自身改密要求当前密码或重新认证。

### MCP

- `internal/mcp/server.go:271-288`：限流窗口条目超过 4096 时整表重置，原 key 计数清零；限流只按 key ID，不按用户。建议只清理过期窗口，并增加每用户总配额。
- `internal/mcp/server.go:350-376`：审计摘要只对 `content`、`old_string`、`new_string` 截断；`command`、`code` 等先完整 marshal 再截到 500 字节。建议对敏感字段先脱敏/截断。
- `internal/mcp/tools.go:374-394`、`:440-460`：`upload_url`、`preview_url` 签名前没有路径规范化和长度限制；`preview_site` 才限制 2048 字节。建议统一规范化并限制长度。
- `internal/mcp/tools.go:71-75`、`internal/sandbox/secure.go:19-20`、`internal/mcp/legacy.go:13`：`fs_write` 允许 8 MiB，但 HTTP 请求体上限 4 MiB，4 到 8 MiB 内容会在传输层被 413 拒绝。建议统一限制。
- `internal/mcp/tools.go:66`、`:292-296`、`internal/sandbox/search.go:181-184`：`filepath.Match` 的错误被忽略，非法 glob 静默返回无匹配。建议在工具层校验并返回明确错误。
- `internal/mcp/legacy.go:136-138`：batch 中单条响应 `json.Marshal` 失败时被静默跳过，客户端收不到对应 id 的响应。建议生成 JSON-RPC 错误或整体 500。
- `internal/mcp/server.go:34-56`、`:94-118`：MCP Server 没有暴露 Shutdown/CloseSessions，进程关闭只调用 `http.Server.Shutdown`，长连接 SSE/Streamable 不主动关闭。建议暴露关闭方法。
- `internal/mcp/server.go:153-155`：SSE message 端点只校验“任意有效 key”，没有校验 key 与 sessionId 的归属。知道他人 sessionId 的客户端可向该会话注入消息。建议建立 SSE 会话时绑定 key ID。
- `internal/mcp/legacy.go:35-38`：探测阶段任何读取错误都返回 413，客户端中断或网络错误会被误报为“body too large”。建议区分 `http.MaxBytesError`。
- `internal/mcp/legacy.go:48-52`、`:198-240`：超过 64 KiB 时用字符串前缀启发式判断旧版请求，方法名或 protocolVersion 出现在用户内容中可能误判。建议流式 JSON 解析或更可靠的头部判断。
- `internal/mcp/tools.go:565-573`：`publicBaseURL` 为空时返回相对 URL，远程 MCP 客户端拿到的签名链接不可直接访问。建议启动时要求配置，或明确只支持同源。
- `internal/mcp/tools.go:25`、`internal/sandbox/code.go:40-46`：工具描述称代码写入 `/workspace/.tmp`，实际写入运行时目录 `tmp/run-*`。建议修正描述或调整实现。
- `internal/mcp/server.go:164-175`：未在 `perm` 映射中登记的新工具会被 `toolFilter` 静默过滤。建议注册工具时校验 `perm.BitForTool`，缺失直接启动失败或测试失败。

### 前端

- `web/app.js:357-361`：`modal()` 直接拼接 `bodyHTML`，是潜在 DOM XSS 汇聚点。当前调用方都对动态值用了 `esc()`，但后续新增调用容易误用。建议约定只接受受信 HTML，或在内部统一转义文本参数。
- `web/app.js:454`、`:419`、`:827`、`:954`、`:1054-1055`、`:605`：部分数值字段直接拼入 `innerHTML`，未套 `esc()`。当前均为服务端数值字段，属纵深防御缺口。建议统一转义所有插值。
- `web/app.js:117-122`：无全局 401 处理，会话过期后各请求只弹错误 toast，界面停留在半失效状态。建议统一跳回登录。
- `web/app.js:159-179` 与 `internal/httpapi/server.go:286-315`：服务端对无扩展名路径回退 SPA，但前端没有基于 `location.pathname` 的路由，深链刷新会回到总览。建议去掉 SPA 回退或实现路径路由。

### 部署与 CI

- `Dockerfile:1`、`:9`：基础镜像未按 digest 固定，供应链可复现性下降。建议固定 `@sha256:`。
- `Dockerfile:42-51`：镜像没有 `HEALTHCHECK`，单镜像 `docker run` 部署无法被编排系统感知健康状态。建议增加调用 `/healthz` 的 HEALTHCHECK。
- `Dockerfile:42-51`：镜像默认 root 运行（local 模式需要），与挂载 docker.sock 放大风险。建议提供 docker-only 非 root 变体，并强化文档。
- `images/alpine.Dockerfile:23`、`images/debian.Dockerfile:27`：`adduser ... || true` 掩盖用户创建失败。建议去掉 `|| true` 或检测用户存在。
- `deploy/docker-compose.yml:42`：以可写方式挂载 `/var/run/docker.sock`，等价于宿主 root 能力。建议生产使用 rootless Docker 或 socket-proxy，并明确信任边界。
- `deploy/docker-compose.yml:46-57`：docker 模式仍无条件授予 local 模式所需 capability。建议拆分 local/docker compose 或按环境变量条件化。
- `deploy/docker-compose.yml:1-64`：控制容器没有 `mem_limit`、`cpus`、`pids_limit`。建议为控制进程设置资源限制。
- `deploy/install.sh:5-18`：未拒绝含 `:` 或 `,` 的数据目录，compose 卷语法可能被解释为额外挂载选项。建议与后端校验保持一致。
- `deploy/entrypoint.sh:79-93`：每次启动对工作区和运行时目录递归 `find chown/chmod`，工作区大时启动明显变慢。建议只在首次初始化或权限检测失败时执行。
- `.dockerignore:1-9`：未排除 `.env`、`*.pem`、`*.key` 等敏感文件，`COPY . .` 会把本地未提交密钥打进构建上下文和缓存。建议与 `.gitignore` 对齐。
- `.github/workflows/ci.yml:8-10`：缺少 `permissions` 声明，GITHUB_TOKEN 沿用仓库默认权限。建议限制为 `contents: read`。
- `.github/workflows/docker.yml:21-23`、`:60`：PR 事件也授予 `packages: write`，虽然 `push: false`，但权限仍过宽。建议拆分 build 和 push job。
- `.github/workflows/ci.yml`、`.github/workflows/docker.yml`：Actions 使用浮动 major tag，未固定 commit SHA。建议固定 SHA 并用 Dependabot 维护。
- `.gitignore:166-179`：只忽略 `/data/`，未忽略 `*.db`、`*.db-wal`、`*.db-shm`，自定义 DB 路径时可能误提交数据库。建议补充规则。
- `README.md:292`：HTML 预览 CSP 描述为 `sandbox`，实际为 `sandbox allow-scripts allow-forms allow-modals allow-popups`。建议写完整指令并说明无 `allow-same-origin`。
- `README.md:173` 与 `Dockerfile:45`：README 配置表称 `AT_SANDBOX_NETWORK` 默认 `none`，单镜像固定为 `bridge`。建议补充说明。
- `README.md:353`：`AT_PUBLIC_URL=https://` 自动启用 Secure cookie 仅在未显式设置 `AT_SECURE_COOKIES` 时生效。建议改写成实际行为。

## 5. 各部分结论

### internal/auth

密码哈希、随机 token、SHA-256 存储、常量时间比较和 Bearer 解析整体正确。主要问题是用户名/密码长度按字节、Unicode 用户名没有规范化。

### internal/config

严格布尔解析和内存值校验已正确加入；数据目录、workspace、runtime 的边界检查较完整。剩余问题是普通数值/时长静默回退、负 idle 值、`restrictDir` 可能放宽权限和 chmod 外部目录。

### internal/db

SQL 全部参数绑定；首管理员、密钥限额、任务限额使用单语句原子操作；改密和设置使用事务。剩余问题集中在多实例迁移、sidecar TOCTOU、导出旁路方法、无条件任务状态更新和审计无上限。

### internal/httpapi

认证/授权主路径、最后管理员保护、密钥归属校验和签名传输 action 区分整体正确。主要问题是默认首管理员、登录限流竞态、封禁审计放大、改密无限流、设置/网络/重置并发和错误信息回显。

### internal/iputil

XFF 右到左链式处理正确，只有配置代理才信任转发头。`X-Real-IP` 回退是剩余伪造点。

### internal/perm

权限位、工具映射、未知工具 fail-closed 处理正确，未发现授权缺陷。`upload` 与 `fs_write` 语义需要明确。

### internal/mcp

工具权限过滤、FS/exec 并发限制、路径规范和参数校验主体正确。主要问题是 batch 资源放大、管理员缓存撤销延迟、工具错误泄露、batch 无总时限和 SSE 会话归属。

### internal/sandbox

Docker 容器安全选项、Reset 顺序、工作区路径规范和跨设备保护整体较好。主要问题是 local 模式 root + su-exec 的 tmp/jobs/sessions 权限，以及会话控制文件、任务状态伪造和归档临时文件。

### cmd/server 与部署

启动、信号处理、Docker socket 检测、local 降权检查和 nosuid 警告都较完整。监听失败退出码为 0、compose 资源限制和 cap_add、Docker socket 挂载、镜像固定和 CI 权限仍有改进空间。

### web

所有动态文本基本经 `esc()`，无 `eval`/内联脚本，CSP 主路径正确。`modal()` 原始 HTML 汇聚点、部分数值未转义、无全局 401 处理和 SPA 深链是纵深防御问题。

## 6. 测试与验证

- `go test -count=1 -p 1 ./...`：全部通过。
- 现有测试覆盖：认证、配置非法值、数据库配额和管理员保护、HTTP API、MCP 旧版请求、沙箱本地基础执行、会话基础路径、归档和搜索等。
- 未覆盖或覆盖不足：
  - root + su-exec 的真实 local 权限模型。
  - local Reset 后 jobs/sessions/tmp 的属主和权限恢复。
  - `run_code` 在 local 降权用户下的执行。
  - 并发登录能否突破限流。
  - 会话 FIFO stdin 注入、pid 文件篡改、Reset 竞态。
  - 伪造 `.exit`/`.pid` 对任务状态的影响。
  - 归档临时文件崩溃残留和删除失败。
  - 搜索大文件/超长行边界。
  - MCP batch 总响应大小和总执行时间。
  - 管理员降级后的跨用户访问延迟。
  - 非管理员是否能看到 DockerError。

## 7. 建议修复顺序

1. 修复 `P1-1`，恢复 local 模式 `run_code`。
2. 修复 `P1-2`，默认拒绝空 bootstrap token 的首管理员创建。
3. 修复 `P1-3`、`P2-18`，为 MCP batch 增加总字节预算和总时限。
4. 修复 `P2-2`、`P2-3`、`P2-4`，收敛登录/改密限流和封禁审计。
5. 修复 `P2-6` 至 `P2-11`，把会话/任务控制状态移出命令可写目录，并补竞态测试。
6. 修复归档、搜索和错误回显问题。
7. 最后处理配置、部署、CI 和前端纵深防御问题。

## 8. 本轮处理记录

本轮已按报告处理 P1 全部、P2 全部，以及可落地的 P3 项；未提交 git commit。

### P1

- `P1-1`：`RunCode` 改为把临时脚本写入工作区 `.tmp/run-*`，使用工作区已有的 sandbox 组权限，不再依赖控制进程私有的 `runtime/tmp`。已在真实单镜像容器中通过 MCP 调用 `run_code` 验证，返回 `exit_code: 0` 和 `local-run-code-ok`。
- `P1-2`：首管理员创建在空 bootstrap token 时只允许直接回环 peer 且解析后的客户端地址也是回环；公网或经代理转发的外部客户端必须提供 token。`AT_ALLOW_REGISTER=false` 时，没有配置 token 也不能创建首管理员。
- `P1-3` / `P2-18`：MCP batch 增加 16 MiB 总响应预算和 2 分钟总时限；响应超限返回 413，超时返回 504；单条 `json.Marshal` 失败会生成 JSON-RPC 错误响应。`maxRPCBody` 调整为 10 MiB，容纳 8 MiB `fs_write` 的 JSON 包装。

### P2

- `P2-1`：`ensureRuntimeDirs`、`resetRuntimeState`、`wipeRuntime` 统一调用 `prepareRuntimeSubdir`，显式恢复 local 模式 `jobs`/`sessions` 的 root:sandbox 属主和 `2770`，不再只依赖父目录 setgid 继承；`transfers`/`tmp` 保持控制进程私有。
- `P2-2`：登录限流改为 `begin`/`finish`：检查与占用在同一个锁内完成，并发请求不能同时通过限流后并行执行 bcrypt。
- `P2-3`：429 封禁路径不再写审计，避免攻击者高频请求放大 SQLite 写入。
- `P2-4`：`/api/me/password` 增加按 userID 和 IP 的失败限流。
- `P2-5`：移除未经验证的 `X-Real-IP` 回退；没有 XFF 时使用 `RemoteAddr`。
- `P2-6`：`killSession` 强制要求 generation，并在杀死进程前通过 `/proc/<pid>/cmdline` 校验目标属于对应 session；缺失 generation 时只删除文件，不发送 kill。
- `P2-7`：会话输出改为每条命令通过 `head -c` 限流，不再使用 shell 生命周期累计的 `dd count`；输出达到上限时标记 truncated。
- `P2-8`：用户命令组 stdin 重定向到 `/dev/null`，不能读取 FIFO 中的 begin/end 标记或下一条命令。
- `P2-9`：`ExecSession` 在会话目录写入和 FIFO 投递期间持有 lifecycle 读锁；`resetRuntimeState` 额外持 `sessInitMu`，避免 Reset 与会话创建交错。
- `P2-10`：空闲回收器发现仍有未关闭持久会话时跳过 stop。
- `P2-11`：`.exit`/`.pid` 缺失或异常时不再直接判定任务结束；缺少 pid 视为无法证明死亡，保持 running；`SetJobFinished` 只更新 running 行。
- `P2-12`：归档清理会删除 24 小时前的 `.at-archive-*.tmp`；只有删除成功的条目才从 keep 中移除，失败条目继续计入数量和总量。
- `P2-13`：所有普通文件均计入搜索文件和字节预算，大文件不再绕过上限；`bufio.ErrTooLong` 只跳过当前文件并继续搜索；非法 glob 直接报错。
- `P2-14`：`jobAccess`、`sessionAccess` 和 `container_status` 使用 `keyIsAdminNow`，管理员降级立即生效。
- `P2-15`：MCP 工具错误统一经过 `toolError` 脱敏，详细错误写服务端日志。
- `P2-16`：`upload_url` 对已存在文件要求 `fs_write`；不存在文件使用 create-only 签名和硬链接写入，上传阶段发现并发创建返回 409。
- `P2-17`：`handleReset` 与设置/网络切换统一使用 `settingsMu` 串行化；网络回滚失败写 error 日志。
- `P2-19`：Docker exec 使用 `setsid` 建立独立进程组并记录 PID；取消时杀死整个进程组，正常结束后清理 PID 文件。
- `P2-20`：用户改密和管理员重置密码会在同一事务中撤销该用户所有 MCP key。
- `P2-21`：非管理员仪表盘和 MCP `container_status` 不再返回 `DockerError`、镜像、网络、工作区、容器 ID 等宿主信息。

### P3 已处理

- 配置：数值/时长环境变量非法值直接拒绝；负 `AT_SANDBOX_IDLE` 拒绝；外部 0700 数据库目录不再被 chmod。
- 认证：用户名/密码最小长度按 rune，bcrypt 上限仍按字节；用户名限制 ASCII，降低 confusable 风险。
- 数据库：sidecar 必须是普通文件，chmod 失败关闭连接；迁移放入事务并串行化；审计字段截断；每用户会话数上限和过期索引；轮换 key 检查影响行数；移除无保护的 `UpdateUserRole`/`SetPassword`。
- HTTP：CSRF 增加 Origin 同源检查；`/healthz` 只返回 `ok`；`POST /mcp` 也纳入 streamGuard；非法 Bearer 增加每 IP 限流；`/api/permissions` 要求登录；传输和任务错误不再回显底层错误；管理员修改自己的密码要求当前密码；移除无路由的 SPA fallback。
- MCP：限流窗口只清理过期条目，不再整表重置；审计摘要截断 command/code；签名路径统一规范化和 4096 字节上限；legacy probe 区分 413 与读取错误。
- 前端：全局处理 401 并回到登录页；部分数值插值增加 `esc()`。
- 部署/CI：`.dockerignore` 排除 `.env` 和私钥；`.gitignore` 忽略 SQLite 文件；镜像增加 HEALTHCHECK；sandbox 镜像移除 `adduser ... || true`；compose 增加控制进程内存/CPU/PID 限制；install.sh 拒绝含 `:`/`,` 的数据目录；CI 增加 `permissions: contents: read`。

### 未处理项

- 基础镜像 digest、GitHub Actions commit SHA 固定、Docker socket 可写挂载、local/docker cap_add 条件化、entrypoint 每次启动递归 chown/chmod 的性能问题。
- CSRF token 未绑定会话/HMAC，SSE message endpoint 未绑定 key 与 sessionId，MCP Server 未暴露主动关闭长连接的方法。
- transfer 未认证端点在验签前访问数据库，尚未增加独立每 IP 限流。
- 前端 `modal()` 仍接受原始 HTML；当前调用方已使用 `esc()`，但后续新增调用需要约定。
- 单镜像默认 root + Docker socket 的信任边界仍需要部署层选择 rootless Docker、userns-remap 或 socket-proxy。

### 验证

- `gofmt -l .`：无输出。
- `git diff --check`：无输出。
- `go build ./...`：通过。
- `go vet ./...`：通过。
- `go test -race -count=1 -p 1 ./...`：全部通过。
- 新增回归测试：local `run_code`、会话不消费 FIFO stdin、create-only 写入、并发登录限流占用。
- 真实单镜像验证：构建 `ai-terminal:review9`，以 local 模式运行，注册管理员、创建 `exec` key，通过 `/mcp/rpc` 调用 `run_code`，结果为 `exit_code: 0`、`stdout: local-run-code-ok`。
