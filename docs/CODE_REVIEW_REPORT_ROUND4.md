# AI Terminal 代码审查报告（第四轮）

- 审查日期：2026-12-08
- 审查对象：`github.com/ssdxftx/ai-terminal`
- 审查基线：`3d0ee90`（`main`）
- 审查范围：当前工作区未提交改动（38 个文件，`+1593/-346`），覆盖 `internal/sandbox`、`internal/httpapi`、`internal/db`、`internal/config`、`internal/mcp`、`internal/auth`、`internal/perm`、`cmd/server`、Docker/Compose、Web 面板与文档。
- 审查方式：逐文件阅读当前代码、核对第三轮修复、并发与生命周期推演、宿主/容器边界推演、针对性动态验证。
- 说明：本轮只做审查，没有修改源码。第三轮修复记录中的项目已逐项复核。

## 1. 验证记录

- `gofmt -l .`：无输出。
- `git diff --check`：无输出。
- `go vet ./...`：通过（复用 14:34 的完整验证结果，审查期间源码未改动）。
- `go test -race -count=1 ./...`：全部包通过（`auth`、`config`、`db`、`httpapi`、`mcp`、`perm`、`sandbox`）。
- `go build ./...`：通过。
- 动态验证：使用与 `createLocked` 相同的 capability 集合和 `no-new-privileges` 启动 `ai-terminal-sandbox:alpine`，将宿主目录 bind mount 到 `/workspace`。容器内执行 `chmod 0777 /workspace`、复制 busybox、`chown 0:0`、`chmod 4755` 后，宿主侧文件为 `-rwsr-xr-x 1 0 0`；宿主根文件系统为 `ext4 (rw,relatime)`，未启用 `nosuid`。该验证只检查文件模式，没有执行 setuid 文件。

## 2. 执行摘要

第三轮列出的 P0/P1/P2/P3 修复大部分已经落地，`go test -race` 全部通过。路径校验、任务清理、空闲回收、设置事务、传输 deadline 和归档清理等修复方向正确。

本轮发现 1 个新的 P0 级宿主边界问题：沙箱容器保留 `CAP_CHOWN`、`CAP_FOWNER`、`CAP_FSETID`、`CAP_SETFCAP`，同时工作区和运行时目录以可写 bind mount 暴露，容器内 root 可以在宿主目录创建 setuid 或带 file capabilities 的文件，并修改宿主目录权限。宿主文件系统未启用 `nosuid` 时，多用户宿主机存在从沙箱用户到宿主 root 的提权路径。

P1 级问题集中在持久会话：全局执行槽与会话锁的获取顺序允许单个会话耗尽所有执行槽；会话命令结束后或 Reset 后，`ExecSession` 缺少存活检测，会一直轮询到超时；单条会话命令输出没有执行期上限，读取窗口还会反复读取同一段 8 MiB；`Ensure` 对任意 `ContainerInspect` 错误都会走重建路径；宿主路径校验仍允许 `/var/lib` 等共享系统子目录；登录/注册限流信任任意私网 peer 的转发头。

P2 级问题包括 `CloseSession` 延迟关闭误删同 id 新会话、FIFO 短写、归档/Reset 一次性读取海量目录项、后台任务缺少自动清理、长操作缺少总预算、`Stats` 刷新空闲时间、`/mcp` 无写超时以及管理员容器操作同步执行。

## 3. 风险分级

| 等级 | 含义 |
| --- | --- |
| P0 | 可导致宿主提权、宿主数据被暴露或删除、核心功能不可用，需优先修复 |
| P1 | 可导致跨用户拒绝服务、任务/会话数据丢失、限流绕过、管理员无法恢复 |
| P2 | 可导致功能异常、资源耗尽、特定并发条件下的错误或部分更新 |
| P3 | 健壮性、兼容性、性能、文档和纵深防御改进 |

## 4. P0 问题

### P0-1 可写 bind mount 与容器 capability 允许在宿主机落盘 setuid/文件能力文件

- 位置：
  - `internal/sandbox/manager.go:295-307`：工作区和运行时目录以可写 bind mount 挂载；`CapAdd` 包含 `CHOWN`、`DAC_OVERRIDE`、`FOWNER`、`FSETID`、`SETFCAP` 等。
  - `internal/sandbox/manager.go:324-330`：容器未设置 `User`，默认以 root 运行。
  - `internal/config/config.go:218-247`：`EnsureDirs` 只在启动时把目录 chmod 为 `0750`，容器之后可以再次修改。
  - `internal/sandbox/manager.go:297-299`：bind mount 没有 `nosuid`/`nodev` 语义，宿主挂载选项决定是否生效。

#### 现象

沙箱容器以 root 运行，并保留 `CAP_CHOWN`、`CAP_FOWNER`、`CAP_DAC_OVERRIDE`、`CAP_FSETID`、`CAP_SETFCAP`。工作区 `/workspace` 和运行时 `/run/ai-terminal` 都是宿主目录的可写 bind mount。容器内 root 可以：

1. 对 bind mount 根目录执行 `chmod 0777`，让宿主非 root 用户也能遍历和执行。
2. 在宿主目录创建文件，`chown 0:0` 后设置 setuid 位，或通过 `CAP_SETFCAP` 设置 file capabilities。
3. 修改宿主目录内文件的属主和权限。

`no-new-privileges` 只约束容器内进程通过 setuid/file capabilities 提权，不阻止容器把 setuid 位写到宿主 inode 上，也不影响宿主进程执行该文件时的内核判断。

#### 动态验证

使用与 `createLocked` 相同的 capability 集合和 `--security-opt no-new-privileges` 启动 `ai-terminal-sandbox:alpine`，把宿主临时目录挂到 `/workspace`：

```sh
chmod 0777 /workspace
cp /bin/busybox /workspace/x
chown 0:0 /workspace/x
chmod 4755 /workspace/x
```

容器内看到 `-rwsr-xr-x 1 0 0 /workspace/x`，宿主侧同样是 `-rwsr-xr-x 1 0 0`。宿主根文件系统为 `ext4 (rw,relatime)`，没有 `nosuid`。

#### 影响

在多用户宿主机上，任何能遍历并执行该目录的宿主用户或低权限服务，执行容器写入的 setuid root 文件后即获得宿主 root。即使不执行，容器也可以修改宿主工作区/运行时目录的属主和权限，破坏宿主文件。该问题不依赖符号链接逃逸，属于 bind mount 与 capability 组合产生的边界问题。

默认 Compose 布局下，`EnsureDirs` 会把 `AT_DATA_DIR`、workspace 和 runtime chmod 为 `0750`，且父目录 `data` 本身不挂载到沙箱，宿主非 root 用户默认无法遍历，这提供了一层缓解。但以下受支持的配置会移除这层缓解：

- 将 `AT_SANDBOX_WORKSPACE` 配置到 `data` 之外，且其父目录可被宿主用户遍历（例如 `/home/app/ai-terminal/workspace`）。容器可以把 workspace 根 chmod 为 `0777`，宿主用户即可进入并执行。
- 控制进程以非 root 用户运行，而 Docker 仍是 rootful；宿主用户与该用户同组时可以遍历数据目录，容器创建的 setuid 文件属主是宿主 root。
- 宿主管理员或其他服务主动执行数据目录中的文件。

因此该问题按 P0 处理，至少在文档和部署层强制 userns-remap 或 `nosuid`。

#### 建议

- 生产环境使用 rootless Docker 或 Docker userns-remap，使容器 root 映射到非 root 宿主 UID。
- 将工作区和运行时目录放在宿主 `nosuid,nodev` 的挂载点上；如果无法在 Docker bind mount 层直接设置，就在宿主机挂载层设置。
- 重新评估 `CapAdd`：尽量移除 `SETFCAP`、`CHOWN`、`FOWNER`、`FSETID`；如果包管理器需要，至少不要与可写宿主 bind mount 同时保留。
- 在 README 的安全模型中明确：rootful Docker + 可写宿主 bind mount + 多用户宿主机的组合不安全，必须配合 userns 或 `nosuid`。
- 增加集成测试：在沙箱内尝试创建 setuid 文件，断言宿主侧 setuid 位不生效或挂载点带 `nosuid`。

## 5. P1 问题

### P1-1 `ExecSession` 先占全局执行槽再等待会话锁，单个会话可耗尽所有执行槽

- 位置：
  - `internal/sandbox/session.go:122-146`
  - `internal/sandbox/manager.go:143-156`

#### 现象

`ExecSession` 先调用 `m.execSlot(ctx)` 获取全局执行槽，然后才调用 `sessionState` 并获取 `session.mu`。同一会话的后续命令会在 `session.mu` 上等待，但等待期间仍然持有执行槽。

全局执行槽只有 16 个。一个用户对同一个会话并发发起 16 个长命令时，第 1 个命令执行，另外 15 个持有执行槽等待 `session.mu`。其他用户的 `Exec`、`ExecSession`、`StartBackground` 都会因为拿不到执行槽而阻塞，直到第一个命令结束或超时（最长 1 小时）。

`CloseSession` 同样需要 `session.mu`，因此也无法在命令执行期间关闭会话。

#### 影响

单个已认证用户可以用一个会话和 16 个请求阻塞整个沙箱的执行入口。管理员执行 Reset 可以删除容器，但等待中的 15 个请求仍然持有执行槽，直到 `ExecSession` 超时，期间其他执行继续被阻塞。

#### 建议

- 先获取会话锁/会话状态，再获取全局执行槽；等待执行槽时不要持有全局槽。
- 或为每个会话使用独立队列/信号量，限制同一会话的并发等待者。
- `execSlot` 的等待应响应请求取消，并在等待会话锁时也检查 `ctx.Done()`。
- 增加测试：一个会话占用命令时，其他用户的 `Exec` 仍能获得执行槽。

### P1-2 `ExecSession` 缺少 shell/Reset 存活检测，命令结束或 Reset 后仍轮询到超时

- 位置：
  - `internal/sandbox/session.go:190-233`
  - `internal/sandbox/session.go:423-443`
  - `internal/sandbox/manager.go:432-445`

#### 现象

`ExecSession` 写入命令后，只轮询 `sessions/<id>/out` 并检查 deadline。它不检查 shell 进程是否仍然存活，也不检查会话是否已经被 `Reset` 清除。

以下场景都会让循环一直跑到超时：

1. 命令本身让 shell 退出，例如 `exit`、`exec`、`kill $$`，或命令导致 shell 崩溃；end marker 永远不会写入。
2. `Reset`/`SetNetwork` 调用 `resetRuntimeState` 清空 `m.sessions` 并删除 `sessions` 目录，但已持有 `session.mu` 的 `ExecSession` 不会重新检查 `sessionCurrent`。
3. 容器被外部停止或删除，shell 进程消失，`out` 文件不再增长。

默认超时 120 秒，最大 1 小时。在此期间，该调用持有 `session.mu` 和一个执行槽，`CloseSession` 也会被 `session.mu` 阻塞。

#### 影响

会话命令异常结束或管理员 Reset 后，请求会挂起到超时；结合 P1-1，执行槽会被长期占用。管理员无法通过 `CloseSession` 中断，只能等待超时或重启进程。

#### 建议

- 每轮轮询检查 `sessionCurrent` 和 `shell.pid`/`keep.pid` 是否存活；shell 死亡时提前返回明确错误。
- 为每个会话维护一个可取消的执行上下文；`CloseSession` 和 `Reset` 可以取消正在执行的命令，而不必等待 `session.mu`。
- 将“会话状态锁”和“命令执行锁”拆开，或使用带 `closed` 标志的会话对象。
- 增加测试：命令执行 `exit` 后，下一次调用能快速返回；Reset 进行中，`ExecSession` 能在短时间内退出。

### P1-3 单条会话命令输出没有执行期上限，读取窗口反复读取同一段 8 MiB

- 位置：
  - `internal/sandbox/session.go:190-233`
  - `internal/sandbox/session.go:332-349`
  - `internal/sandbox/session.go:23`（`maxSessionOutputBytes`）

#### 现象

`truncateSessionOutput` 只在每条命令开始前把超过 8 MiB 的 `out` 截断为 0。命令执行期间，shell 通过 `>> "$dir/out"` 持续追加，`out` 可以无限增长。

同时，读取循环每 50 ms 调用一次：

```go
m.readWindowRuntime(outName, startSize, int64(m.cfg.MaxOutputBytes)*2)
```

`startSize` 是命令开始前的大小，循环不会推进读取偏移。如果命令输出超过 8 MiB（默认 `MaxOutputBytes` 4 MiB），end marker 落在读取窗口之外，循环每次都读取从 `startSize` 开始的前 8 MiB，永远找不到 end marker，直到超时。

#### 影响

- 单条 `yes`、日志刷屏或大文件输出即可让控制进程持续分配 8 MiB 缓冲、扫描字符串，CPU 和 GC 压力显著。
- `out` 文件持续增长，运行时目录位于宿主磁盘，可能耗尽宿主空间。README 已说明磁盘配额需要运维层配置，但代码层仍缺少单命令上限。
- 命令最终被判定超时，输出被截断，用户体验和资源使用都受影响。

#### 建议

- 将 shell 输出改为控制进程消费的 FIFO/管道：控制进程只保留前 N 字节并继续排空，避免 `out` 无限增长；在达到上限时返回截断结果或终止命令。
- 或至少维护一个“已扫描偏移”，每轮只读取新增数据；end marker 超过上限时立即返回截断结果，不要反复读取同一段。
- 为单条会话命令设置输出字节上限，并在超限时写入明确的截断标记。
- 增加测试：命令输出 16 MiB 时，`ExecSession` 在合理时间内返回，`out` 不超过上限，控制进程内存不随输出线性增长。

### P1-4 `Ensure` 对 `ContainerInspect` 的任意错误都走重建，瞬时 Docker 错误会强制删除运行中容器

- 位置：
  - `internal/sandbox/manager.go:229-252`
  - `internal/sandbox/manager.go:331-341`

#### 现象

`Ensure` 在 `meta.ContainerID` 存在时调用 `ContainerInspect`。只要 `err != nil`，代码就落到 `createLocked`。`createLocked` 使用固定容器名 `ai-terminal-sandbox`；如果原容器仍然存在，`ContainerCreate` 返回名称冲突，随后 `removeByName` 会强制删除原容器并重新创建。

`ContainerInspect` 的错误可能是瞬时 Docker 守护进程错误、连接超时、API 版本协商问题等，并不表示容器不存在。代码没有区分错误类型，直接把这种情况当成“容器引用失效”。

#### 影响

瞬时错误会触发重建路径；如果随后的 `ContainerCreate` 成功或返回名称冲突，原容器会被强制删除，其中的进程和后台任务被杀死，容器内未持久化的状态丢失。该行为发生在普通 `exec`、会话、后台任务和 metrics 调用路径上。若重建也失败，则原容器仍在但本次调用返回错误；若重建成功，则发生上述数据丢失。

#### 建议

- 使用 Docker 的 `errdefs.IsNotFound` 区分“容器不存在”和“其他错误”；只有确认不存在时才重建。
- 对其他错误返回原错误，或进行有限次重试。
- 名称冲突处理只删除带管理标签的容器；对未标记的同名容器返回明确错误，避免误删。
- 增加测试：模拟 `ContainerInspect` 返回临时错误，断言不会调用 `ContainerRemove`/`ContainerCreate`。

### P1-5 宿主路径校验仍允许 `/var/lib` 等共享系统子目录，`restrictDir` 会 chmod 系统目录

- 位置：
  - `internal/config/config.go:250-268`
  - `internal/config/config.go:304-324`
  - `internal/config/config.go:218-247`

#### 现象

`validateHostDir` 只拒绝精确的 `/root`、`/home`、`/tmp`、`/var`、`/opt`、`/srv` 等根路径，并拒绝 `/etc`、`/proc`、`/sys`、`/run`、`/usr` 等目录树。`/var/lib`、`/var/log`、`/var/cache`、`/var/spool`、`/var/mail`、`/var/lib/docker` 等共享子目录可以通过校验。

`EnsureDirs` 随后对这些路径执行 `os.MkdirAll` 和 `restrictDir`。`restrictDir` 的跳过列表只包含精确的 `/tmp`、`/var/tmp`、`/home`、`/root`、`/opt`、`/var`，因此 `/var/lib` 会被 `os.Chmod(..., 0o750)`。

#### 影响

管理员误把 `AT_DATA_DIR`、`AT_DB_PATH` 或 `AT_SANDBOX_WORKSPACE` 设为 `/var/lib`、`/var/log` 等共享目录时，启动过程会修改宿主系统目录权限，可能破坏其他服务。`/home/alice` 这类用户家目录也会被接受，`Reset(wipe=true)` 会删除其中的内容。

#### 建议

- 拒绝精确的共享系统子目录：`/var/lib`、`/var/log`、`/var/cache`、`/var/spool`、`/var/mail`、`/var/backups`、`/var/lib/docker` 等。
- 要求数据目录必须是应用专用子目录，例如名称包含 `ai-terminal`，或通过显式 allowlist 配置。
- `restrictDir` 只对应用创建/拥有的目录执行 chmod；不要修改已存在且不属于应用的共享目录。
- 增加测试覆盖 `/var/lib`、`/var/log`、`/home/alice` 等路径。

### P1-6 登录/注册限流信任任意私网 peer 的转发头，可被伪造 IP 绕过

- 位置：
  - `internal/httpapi/server.go:337-357`
  - `internal/mcp/server.go:109-135`

#### 现象

`clientIP` 在 `RemoteAddr` 是回环或私网地址时，直接采用 `X-Forwarded-For`/`X-Real-IP`。任何与服务器同处一个私网（10/8、172.16/12、192.168/16）的客户端都可以自行设置这些头。

`handleLogin` 和 `handleRegister` 使用 `clientIP` 作为限流 key，`AddAudit` 也使用它。攻击者可以为每次请求伪造不同的 `X-Forwarded-For`，绕过登录/注册限流，并把审计 IP 指向任意地址。MCP 的 `requestIP` 也有同样问题。

#### 影响

- 登录暴力破解和批量注册的 IP 限流可以被绕过。
- 审计日志中的来源 IP 不可信，影响追踪。
- 在共享 NAT 或内网环境中，攻击者还可以伪造他人的 IP 进行栽赃。

#### 建议

- 默认只信任回环 peer；增加 `AT_TRUSTED_PROXIES`（CIDR 列表）配置，只有配置的代理地址才解析转发头。
- 或者在反向代理层剥离客户端传入的 `X-Forwarded-For`/`X-Real-IP`，并让应用只监听回环。
- 限流优先使用 `RemoteAddr`，转发头只用于审计且标注来源。

## 6. P2 问题

### P2-1 `CloseSession` 非 nil 分支缺少 `sessionCurrent` 复检，延迟关闭会删除同 id 新会话文件

- 位置：
  - `internal/sandbox/session.go:403-420`

#### 现象

`CloseSession` 拿到 `session` 指针、检查 owner 后，在获取 `session.mu` 前存在窗口。两个 `CloseSession` 并发关闭同一 id 时：

1. A 拿到旧 session S，检查 owner 后阻塞在 `S.mu`。
2. B 先关闭 S，删除 map 中的 S 和 `sessions/<id>` 文件。
3. 另一个用户创建同 id 的新 session S2，写入 owner/start 文件并加入 map。
4. A 继续执行 `killSession` 和 `removeRuntimeAll("sessions/<id>")`，删除的是 S2 的文件，最后发现 `m.sessions[id] != S`，不从 map 删除 S2。

结果是 S2 仍在 map 中，但文件已被删除，shell 也可能被 A 杀死。

#### 影响

跨用户会话拒绝服务或文件删除；新会话处于不一致状态，后续 `ExecSession` 可能超时或重新创建 shell。该问题与第三轮 P2-1 修复的 `ExecSession` 竞态不同，属于 `CloseSession` 自身缺少复检。

#### 建议

- 在获取 `session.mu` 后立即检查 `m.sessionCurrent(sessionID, session)`；不再是最新会话时直接返回，不要触碰文件。
- 或者把“关闭”状态放入 session 对象，在 map 中标记 closed，再删除文件。
- 增加并发测试：延迟的 CloseSession 不得删除新会话的 owner/out 文件。

### P2-2 `writeFIFO` 忽略短写，非阻塞 FIFO 可能截断会话命令

- 位置：
  - `internal/sandbox/session.go:269-289`

#### 现象

`writeFIFO` 以 `O_WRONLY|O_NONBLOCK` 打开 FIFO，然后执行一次 `f.Write(data)`，只检查 error，不检查返回的字节数。

非阻塞管道在缓冲区空间不足时会返回短写（`n < len(data)` 且 `err == nil`）。会话命令 payload 最大 60 KiB，默认管道容量 64 KiB，通常可以一次写完；如果管道容量被调小、已有残留数据或 reader 消费较慢，就可能发生短写。

短写后，shell 只收到部分命令，end marker 可能缺失，`ExecSession` 会一直轮询到超时。

#### 影响

会话命令被静默截断，可能执行不完整的命令；随后请求挂起到超时。属于边缘条件，但会导致错误行为和资源占用。

#### 建议

- 循环写入直到 `n == len(data)`，每次检查 deadline，并处理 `EAGAIN`/`EWOULDBLOCK`。
- 或使用阻塞写入配合 `SetWriteDeadline`，在超时后返回明确错误。
- 增加测试：缩小管道容量或使用慢 reader，验证命令完整送达。

### P2-3 `cleanupArchives` 和 `wipeWorkspace` 一次性读取全部目录项，海量文件可导致控制进程 OOM

- 位置：
  - `internal/sandbox/archive.go:271-321`
  - `internal/sandbox/manager.go:562-586`

#### 现象

`cleanupArchives` 分批 `ReadDir(256)` 扫描，但把所有未过期的 `.tar.gz` 条目追加到 `archives` 切片，最后排序并计算总量。`wipeWorkspace` 直接调用 `d.ReadDir(-1)`，一次性读取工作区全部目录项。

工作区和运行时目录对沙箱用户可写。用户可以在 `transfers` 或工作区创建数百万个文件，触发 `download_url`（归档前清理）或管理员 `Reset(wipe=true)` 时，控制进程需要为所有目录项分配内存。

#### 影响

控制进程 OOM，归档下载或管理员 Reset 失败；严重时影响整个服务。

#### 建议

- `wipeWorkspace` 分批读取并删除，每批删除后重新读取，避免一次性加载全部条目。
- `cleanupArchives` 使用有界堆或分批删除策略；限制单次扫描条目数，并设置 transfers 目录最大条目数。
- 对工作区和运行时目录设置条目/字节配额，或依赖宿主磁盘配额并在达到上限时拒绝新文件。

### P2-4 后台任务没有自动清理，任务日志和数据库行可以无限增长

- 位置：
  - `internal/sandbox/jobs.go:365-404`
  - `cmd/server/main.go:55-58`
  - `internal/httpapi/handlers_dashboard.go:74-83`

#### 现象

`CleanupJobs` 只由管理员通过 `/api/jobs/cleanup` 手动触发，服务启动时只启动空闲回收和任务对账，没有定期清理。

每个后台任务会创建数据库行以及 `.sh`、`.log`、`.exit`、`.pid` 文件，日志上限 8 MiB。用户可以不限次数地启动短任务，完成任务不会被自动删除。数据库中的 `jobs` 行也会持续增长。

#### 影响

长期运行后，运行时目录和数据库持续增长，可能耗尽宿主磁盘；`ListJobs`/`CountRunningJobs` 等查询随数据量变慢。README 已把磁盘配额列为运维责任，但应用层仍缺少自动保留策略。

#### 建议

- 在 `main` 中启动定期 `CleanupJobs`（例如每天清理 7 天前终态任务），或提供可配置的保留策略。
- 增加每用户任务数量/总日志字节上限，超限时拒绝新任务。
- 增加任务表索引和自动清理的回归测试。

### P2-5 长操作缺少总预算：`Search` 可扫描整个工作区，归档复制不响应取消

- 位置：
  - `internal/sandbox/search.go:69-145`
  - `internal/sandbox/archive.go:232`

#### 现象

`Search` 只限制单文件 2 MiB 和命中结果大小，没有限制总扫描文件数/总读取字节数。工作区可以包含大量大文件，`fs_search` 会持续读取直到请求取消；`/mcp` 没有写超时，客户端可以长期占用一个请求。

`archiveDir` 使用 `io.CopyN(tw, f, hdr.Size)` 复制文件，复制过程不检查 `ctx`。客户端断开或请求取消后，512 MiB 的归档仍会继续复制到结束。

#### 影响

CPU/IO 拒绝服务、长请求占用 goroutine 和文件描述符；取消操作不能及时释放资源。

#### 建议

- 为搜索增加总文件数、总字节数和总行数上限，并在每行/每文件检查 `ctx`。
- 使用 context-aware reader 包装归档复制，在每个 chunk 检查取消。
- 为 `/mcp` 设置合理的写超时，或为长工具调用设置服务端 deadline。

### P2-6 `Stats`/`container_metrics` 通过 `Ensure` 刷新 `lastUsed`，监控轮询会阻止空闲回收

- 位置：
  - `internal/sandbox/stats.go:22-25`
  - `internal/sandbox/manager.go:229-239`

#### 现象

`Stats` 调用 `m.Ensure(ctx)` 获取容器 ID。`Ensure` 在容器已运行时会把 `meta.LastUsedAt` 和 `m.lastUsed` 更新为当前时间。

任何持有 `container_status` 权限的 MCP 客户端只要定期调用 `container_metrics`，就能让空闲回收永远看不到空闲状态。`Stats` 是只读监控操作，不应等同于用户执行命令。

#### 影响

沙箱长期保持运行，违背空闲回收设计，增加宿主资源占用。

#### 建议

- 将 `Ensure` 拆成“确保存在”和“记录使用”两个语义；`Stats` 使用不更新 `lastUsed` 的版本。
- 只有 `Exec`、`ExecSession`、`StartBackground` 和文件写操作更新空闲时间。
- 增加测试：连续调用 `Stats` 不改变 `lastUsed`。

### P2-7 `/mcp` 没有写超时，慢客户端可长期占用 goroutine

- 位置：
  - `internal/httpapi/server.go:156-169`
  - `cmd/server/main.go:60-68`

#### 现象

`setResponseDeadlines` 对 `/sse` 和 `/mcp` 直接返回，不设置读写 deadline；`http.Server.WriteTimeout` 为 0。SSE 需要长连接，但 `/mcp` 的普通请求/响应不应无限期等待客户端读取。

已认证客户端可以发起一个返回较大结果的 MCP 请求，然后不读取响应，服务端 goroutine 会阻塞在写操作上。多个这样的连接可以耗尽 goroutine 和内存。

#### 影响

资源耗尽型拒绝服务；与 P2-5 的长工具调用叠加时更明显。

#### 建议

- 对 `/mcp` 设置较宽松但有限的写 deadline（例如 10 分钟），对 `/sse` 保留长连接。
- 限制单 key 的并发 MCP 请求数，或在写入阻塞时取消请求。

### P2-8 管理员 Reset/网络切换同步执行，可能超过 HTTP 写超时并留下部分状态

- 位置：
  - `internal/httpapi/handlers_dashboard.go:43-45`
  - `internal/httpapi/handlers_admin.go:214-223`
  - `internal/sandbox/manager.go:495-533`

#### 现象

`handleReset` 直接同步调用 `mgr.Reset(r.Context())`；`handleUpdateSettings` 在数据库事务提交后同步调用 `ApplyNetwork`，后者可能执行完整的容器删除/重建。普通 API 的写 deadline 是 60 秒。

容器删除/创建、工作区清理或网络重建超过 60 秒时，客户端先收到超时，操作仍在后台继续。`ApplyNetwork` 失败时只回滚网络设置，其他设置已提交；如果容器在失败过程中被删除，`ApplyNetwork` 在“模式相同但容器缺失”时会直接返回 nil，调用方无法区分“已应用”和“容器不存在”。

#### 影响

管理员看到超时后重试，可能再次触发 Reset/重建；网络设置与其他设置可能部分生效；容器可能暂时缺失。

#### 建议

- 将 Reset/网络切换改为异步操作：立即返回 202 和操作 ID，客户端轮询状态。
- 使用独立的后台 context 执行容器操作，避免请求取消导致半完成状态。
- `ApplyNetwork` 在模式相同但容器缺失时应明确返回“需要重建”或执行 Ensure，而不是静默成功。

## 7. P3 问题

| 编号 | 位置 | 问题 | 建议 |
| --- | --- | --- | --- |
| P3-1 | `internal/sandbox/exec.go:130-139`、`internal/sandbox/session.go:198-200`、`internal/sandbox/search.go:94-96` | 输出/命中文本按字节截断，可能切断 UTF-8 多字节字符 | 复用 `truncateUTF8`，按 rune 边界截断 |
| P3-2 | `internal/sandbox/files.go:104`、`internal/sandbox/secure.go:171-195` | `ListDir` 把符号链接目录显示为非目录，但 `openDirFile` 允许进入该目录，UI 行为不一致 | 统一使用 `Stat` 判断目录，或文档化该限制 |
| P3-3 | `internal/db/db.go:23` | SQLite DSN 直接拼接路径，路径包含 `?`/`#` 时可能破坏 DSN 或注入 pragma | 对路径做 URL 转义或使用 `sqlite` 的连接参数 API |
| P3-4 | `internal/db/db.go:119-121` | `jobs` 表缺少 `status`、`finished_at`、`user_id`、`sandbox` 索引，任务多时清理/计数/列表变慢 | 增加 `jobs(status, finished_at)`、`jobs(user_id, created_at)` 等索引 |
| P3-5 | `internal/sandbox/manager.go:511-517` | `ApplyNetwork` 在模式相同且容器缺失时返回 nil，调用方无法判断是否真正生效 | 返回明确状态或执行 Ensure |
| P3-6 | `internal/httpapi/server.go:199-206` | 静态文件只对 `.js/.css/.html` 设置 Content-Type，未来加入图片/字体时会被 `nosniff` 阻止 | 使用 `mime.TypeByExtension` 或 `http.ServeContent` |
| P3-7 | `internal/mcp/server.go:90-105` | `hostCtxKey`/`schemeCtxKey` 在 `absoluteURL` 改为相对链接后不再使用 | 删除死代码，减少误导 |
| P3-8 | `internal/httpapi/handlers_auth.go:123-130` | 用户不存在时跳过 bcrypt，登录耗时可区分用户是否存在 | 对不存在的用户执行一次固定 bcrypt 比较，或统一延迟 |
| P3-9 | `internal/httpapi/handlers_auth.go:46-53` | 注册限流在参数校验和“注册关闭”判断前调用 `fail`，成功注册也计入失败计数 | 只对实际失败的注册计数，或明确这是请求限流 |
| P3-10 | `internal/sandbox/session.go:80-88` | 进程重启后若 owner 文件缺失，任何用户都可以用同 id 接管旧会话 | 将 owner 写入更可靠的存储，或在 owner 缺失时拒绝复用 |
| P3-11 | `internal/sandbox/session.go:392-401` | `CloseSession` 的 nil 分支在持有 `sessMu` 时执行 `killSession`（最多两次 5 秒 exec） | 释放 `sessMu` 后再杀进程，或使用短超时 |
| P3-12 | `internal/sandbox/jobs.go:145-154`、`internal/sandbox/jobs.go:277-286` | 导出的 `JobStatus`/`JobKill` 不做 owner 校验，当前仅内部使用 | 改为非导出，或强制调用方传入 `JobAccess` |
| P3-13 | `internal/sandbox/jobs.go:205-213`、`internal/db/jobs.go:137-142` | `RefreshRunningJobs` 只处理 500 条 running 记录，超过后部分陈旧任务永远不会被标记失败，`CountRunningJobs` 仍阻止回收 | 分批处理全部 running 任务，或让 `CountRunningJobs` 只统计已对账任务 |
| P3-14 | `internal/sandbox/manager.go:348-375` | `removeByName` 在无管理标签时按精确名称删除，可能误删同名的非本应用容器 | 只删除带管理标签的容器；同名未标记容器返回错误并提示人工处理 |
| P3-15 | `.github/workflows/ci.yml` | `go run golang.org/x/vuln/cmd/govulncheck@latest` 未固定版本，CI 结果不可复现且可能被上游破坏 | 固定 govulncheck 版本或使用官方 action |
| P3-16 | `internal/mcp/tools.go:497-500` | `container_status` 向任何拥有该权限的 key 暴露宿主工作区路径和容器 ID | 对普通用户隐藏宿主路径，或要求管理员权限 |
| P3-17 | `internal/sandbox/files.go:83-89` | `ListDir` 超过 2048 项时静默截断，没有返回“已截断”标志 | 返回 truncated 标志或分页 |
| P3-18 | `internal/config/config.go:190-193` | `AT_MAX_OUTPUT_BYTES`、`AT_EXEC_TIMEOUT`、`AT_SESSION_TTL` 没有下限/上限校验，0 或负值会产生意外行为 | 为这些配置增加合理范围校验 |
| P3-19 | `internal/db/db.go:41-47` | 只在启动时 chmod WAL/SHM，SQLite 之后重建 WAL 时可能使用进程 umask | 设置安全 umask，或在每次打开/写入后重新收紧权限 |
| P3-20 | `internal/sandbox/manager.go:588-609` | `parseMemory` 没有上限，超大值直接传给 Docker；浮点转 int64 溢出未处理 | 设置最大内存上限并检查转换结果 |

## 8. 第三轮修复复核

| 编号 | 状态 | 复核结论 |
| --- | --- | --- |
| P0-1 全局 `ulimit -f` | 已修复 | `exec.go`/`session.go`/`jobs.go` 不再设置文件大小限制；后台日志在输出管道限流。 |
| P0-2 宿主路径/符号链接 | 部分修复 | 精确共享根、符号链接根、`Reset` wipe 已处理；本轮 P1-5 发现 `/var/lib` 等共享子目录仍可被 chmod。 |
| P1-1 `CleanupJobs` | 已修复 | 只删除 `finished_at` 过期的终态任务，运行中任务先对账。 |
| P1-2 `reapIdle` | 已修复 | 使用 `lifecycle.Lock`，重读 meta 并保留 `LastUsedAt` 回退。 |
| P1-3 生命周期读锁 | 部分修复 | 命令执行期间释放读锁；本轮 P1-1/P1-2 发现会话仍会长期占用执行槽和会话锁。 |
| P1-4 共享运行时模型 | 已记录 | README 明确单容器共享模型和残余风险。 |
| P2-1 `CloseSession`/`ExecSession` 竞态 | 部分修复 | `ExecSession` 有 `sessionCurrent` 复检；本轮 P2-1 发现 `CloseSession` 自身仍缺少复检。 |
| P2-2 `cleanupArchives` | 已修复 | 分批扫描并过滤非普通文件；本轮 P2-3 发现仍会把全部归档条目装入内存。 |
| P2-3 设置事务 | 已修复 | `settingsMu` + `SetSettings` 事务；网络失败只回滚网络。 |
| P2-4 `restrictDir` 符号链接 | 已修复 | 使用 `Lstat` 拒绝符号链接；共享子目录问题见 P1-5。 |
| P2-5 网络模式校验 | 已修复 | `Load`、`New`、`createLocked` 统一只接受 `none`/`bridge`。 |
| P2-6 传输 deadline | 已修复 | 下载/上传/预览使用按进度续期的 idle deadline。 |
| P3 系列 | 大部分修复 | UTF-8、预览 404、归档 close、`UpdateKeyAtomic`、`refreshJob`、文档等已处理；剩余项见第 7 节。 |

## 9. 建议修复顺序

1. 先处理 P0-1：为多用户宿主提供 rootless/userns 或 `nosuid` 部署方式，并重新评估沙箱 capability。
2. 修复 P1-1/P1-2：调整执行槽与会话锁顺序，增加 shell/Reset 存活检测和可取消执行。
3. 修复 P1-3：为单条会话命令增加输出上限和增量读取，避免磁盘和 CPU 放大。
4. 修复 P1-4：`Ensure` 只在容器确实不存在时重建。
5. 修复 P1-5/P1-6：收紧共享系统子目录和转发头信任。
6. 处理 P2：`CloseSession` 复检、FIFO 短写、目录扫描内存、任务自动清理、长操作预算、`Stats` 不 touch、`/mcp` 写超时、异步 Reset。
7. 最后处理 P3 性能、兼容性、文档和纵深防御项。

## 10. 验证结论

本轮没有修改源码。第三轮修复后的 `gofmt`、`git diff --check`、`go vet`、`go test -race -count=1 ./...`、`go build ./...` 均通过；新增的 P0-1 通过本地容器 bind mount 实验确认。建议先处理 P0-1，再处理会话生命周期和路径/限流相关的 P1。

## 11. 修复状态（2026-12-08）

本轮已按报告开始修复。除特别说明外，下列项目均已落地并通过 `gofmt -l .`、`git diff --check`、`go vet ./...`、`go test ./...`、`go test -race -count=1 -p 1 ./...`、`go build ./...`。

| 编号 | 状态 | 说明 |
| --- | --- | --- |
| P0-1 | 部分修复 | 已移除 `SETFCAP`；新增启动时 rootful Docker / `nosuid` 警告和 README 部署约束。重新动态验证发现：仅移除 `FSETID` 仍可在 rootful Docker 下创建宿主 setuid root 文件，因此该问题最终依赖 rootless Docker、userns-remap 或 `nosuid` 挂载。 |
| P1-1 | 已修复 | 会话命令先获取每会话执行信号量，再获取全局执行槽；单会话无法耗尽全部执行槽。 |
| P1-2 | 已修复 | 增加 shell 存活检测、Reset 时取消旧会话、轮询中复检 `sessionCurrent`。 |
| P1-3 | 已修复 | 会话输出改为增量读取，单命令输出上限 8 MiB，超限终止并返回截断标记。 |
| P1-4 | 已修复 | 仅对 `errdefs.IsNotFound` 重建；其他 Docker 错误直接返回。 |
| P1-5 | 已修复 | 拒绝 `/var/lib` 等共享子目录和一级 `/home/<user>`；`restrictDir` 不再 chmod 数据目录之外的既有目录。 |
| P1-6 | 已修复 | 新增 `AT_TRUSTED_PROXIES`，默认只信任回环代理；HTTP 与 MCP 共用同一套解析。 |
| P2-1 | 已修复 | `CloseSession` 获取执行信号量后复检 `sessionCurrent`；孤儿会话使用关闭墓碑避免误删新会话。 |
| P2-2 | 已修复 | `writeFIFO` 循环处理短写与 `EAGAIN`。 |
| P2-3 | 已修复 | `wipeWorkspace` 分批删除；`cleanupArchives` 只保留最新 32 条，边扫描边删除。 |
| P2-4 | 已修复 | 新增后台任务定期清理；补充 jobs 索引。 |
| P2-5 | 已修复 | 搜索增加文件数/总字节预算和取消检查；归档复制使用 context-aware reader。 |
| P2-6 | 已修复 | `Stats` 使用不更新 `lastUsed` 的只读 `ensure`；沙箱未运行时返回明确错误。 |
| P2-7 | 已修复 | `/mcp` 设置有限写 deadline，`/sse` 保持长连接。 |
| P2-8 | 部分修复 | Reset/网络切换使用后台 context 并延长写 deadline；完整的 202 + 操作轮询接口未实现。 |
| P3-1~P3-20 | 已修复 | 包括 UTF-8 截断、符号链接目录展示、SQLite DSN 转义、jobs 索引、`ApplyNetwork` 缺失容器处理、静态 MIME、死代码、登录时序、注册限流、会话 owner 缺失、`CloseSession` 锁范围、任务分页、容器名冲突、CI 版本固定、`container_status` 隐藏宿主路径、`ListDir` 截断标志、配置范围、umask、`parseMemory` 上限。 |

### P0-1 复测说明

使用与 `createLocked` 相同的 capability 集合（已移除 `SETFCAP` 和 `FSETID`）启动沙箱并 bind mount 宿主目录，容器内 `chown 0:0` 后 `chmod 4755`，宿主侧仍得到 `-rwsr-xr-x root root`。结论：capability 调整不能替代 userns/rootless 或 `nosuid`；README 和启动警告已按此结论更新。
