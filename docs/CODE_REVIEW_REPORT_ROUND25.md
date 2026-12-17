# 代码审查报告（Round 25）

审查日期：2026-12-17

本轮为只读审查，仅新增本报告，未修改生产代码。审查范围覆盖 `cmd/`、`internal/` 全部非测试源码、`web/`、`deploy/`、Dockerfile、镜像定义、GitHub Workflows、`.dockerignore`、`.github/` 配置、`README.md` 以及所有测试文件；重点复核了 Round 24 修复后的 Docker 进程清理、运行时配额、会话/任务生命周期、锁定顺序、容器挂载、路径权限和部署脚本。

验证基线（当前工作区）：

```text
gofmt -l .                                      # 无输出
git diff --check                                # 通过
node --check web/app.js                         # 通过
sh -n deploy/entrypoint.sh                      # 通过
bash -n deploy/install.sh                       # 通过
python3 -m json.tool .github/renovate.json      # 通过
python3 -m json.tool .github/govulncheck-allow.json  # 通过
go vet ./...                                    # 通过
go build ./...                                  # 通过
go test -race -count=1 -p 1 ./...               # 全部通过
                                                # auth 3.524s, config 1.055s,
                                                # db 6.842s, httpapi 90.975s,
                                                # iputil 1.013s, mcp 1.237s,
                                                # perm 1.011s, sandbox 30.002s
```

## 结论概览

- 发现 3 个高优先级问题：
  1. Docker `Exec` 取消清理依赖 `/proc/<pid>/environ` 中的 `AT_EXEC_TOKEN`，无法读取 hardened supervisor 或 non-dumpable 进程的 environ；命令使用 `exec env -i setsid ...` 或 `PR_SET_DUMPABLE=0` 可让取消后的进程一直运行到自身 timeout。
  2. 前台 `Exec`、`ExecSession` 可直接向可写 `jobs`/`sessions` 挂载写文件并绕过运行时存储配额；周期 reconciler 仅在存在 running job 时检查 jobs，且超限后的会话/任务文件没有从磁盘清理，仍可耗尽宿主机磁盘。
  3. `sessions/<id>/start.sh` 位于沙箱可写挂载中，Docker 模式下由控制进程通过普通 `execRaw` 以容器 root 完整 capability（包含 `CAP_KILL`、`CAP_SETUID`）执行；沙箱进程可在写脚本与执行脚本之间竞态替换该文件，绕过 supervisor hardening 获得比普通命令更强的 capability。
- 发现 7 个中优先级问题：运行时配额按 job ID 归属并可被其他用户伪造文件名污染，导致跨用户任务/会话被终止；自定义沙箱镜像的额外 VOLUME/挂载不进入校验，绕过配额与 reset；自定义镜像缺少 `python3` 或 hardening 失败时静默降级到无保护路径；Reset/Network 的 `lifecycle.Lock()` 无法被 context 取消，长命令或慢上传会长时间阻塞管理员操作；工作区 `mkdirAllBeneath` 会把已有目录强制 chmod 成控制进程的默认模式；`DeleteUserJobs` 忽略删除文件错误且缺少 lifecycle 保护，删除用户可能报告成功但留下运行时文件；关闭临时访问后重新开启会恢复此前未过期的签名链接。
- 发现若干低优先级问题：`EditFile` 丢失 setuid/setgid/sticky 位；`UpsertSandbox` 不更新 `created_at`；Reset 回滚忽略错误可能导致 canonical 容器缺失或数据库指针陈旧；`AT_DB_PATH` 未 canonicalize，符号链接中间路径可能通过校验；运行时目录消失后 `session_owners` 行缺少周期回收；本地模式在 cgroup 降级路径下依赖 root 读取 `/proc` 的 sandbox UID environ/fd，但没有 `CAP_SYS_PTRACE`。
- 现有全量 race 测试全部通过，但上述问题没有对应回归测试；特别是 Docker capability 受限环境下的执行清理、前台配额、`start.sh` 替换、跨用户配额污染和长任务 Reset 场景均未覆盖。

---

## 一、缺陷清单

### P1

#### P1-1 Docker Exec 取消清理无法定位 hardened supervisor 或 non-dumpable 命令

位置：

- `internal/sandbox/exec.go:30-106`（`execSubreaperScript` 保留 `AT_EXEC_TOKEN` 来构造子进程环境，并执行 `_hardening_prepare()`）
- `internal/sandbox/exec.go:153-156`（`execSubreaperWrapper`）
- `internal/sandbox/exec.go:354-383`（`execKillTokenScript` 只扫描 `/proc/[0-9]*/environ`）
- `internal/sandbox/exec.go:388-398`（`killContainerExecToken` 忽略清理命令返回值）
- `internal/sandbox/supervisor.go:27-43`（supervisor 使用 `setuid(65534)`）
- `internal/sandbox/manager.go:890-893`（Docker `CapAdd` 不包含 `CAP_SYS_PTRACE`）

问题：

Round 24 为了解决 P1-3，把 supervisor 从 root 降为 UID 65534，并保留 `CAP_KILL`/`CAP_SETUID`；命令侧保持 root，但移除这两个 capability。与此同时，Docker Exec 取消/超时清理仍依赖：

1. `execKillTokenScript` 在容器内扫描 `/proc/<pid>/environ`，查找 `AT_EXEC_TOKEN=<旧 token>`；
2. 只通过环境变量识别需要终止的进程；
3. `killContainerExecToken` 不检查清理脚本是否成功，也不使用 `ContainerExecInspect` 返回的 PID 或进程树。

这会产生两层失效：

- 在标准 sandbox 容器配置中，`CapAdd` 不包含 `CAP_SYS_PTRACE`。root 读取另一个 UID 或 non-dumpable 进程的 `/proc/<pid>/environ` 时会被 ptrace 访问检查拒绝。hardened Python supervisor 执行 `setuid(65534)` 后处于 UID 65534 且通常为非 dumpable 状态，因此清理脚本无法读取它的 environ，也就无法向它发送 `SIGTERM`。
- 普通命令进程也可以避免被匹配：命令可以执行 `exec env -i setsid sleep 3600`，让直接子进程在 exec 后清空环境；或者执行 `prctl(PR_SET_DUMPABLE, 0)` 后继续运行。此时既没有可读的 token environ，也没有由 supervisor 收到的终止信号。

触发场景：

```sh
# 取消或撤销该 exec 调用
exec env -i setsid sleep 3600
```

或：

```sh
python3 -c 'import ctypes; ctypes.CDLL(None).prctl(4,0,0,0,0); import time; time.sleep(3600)'
```

调用取消（客户端断开、Key 轮换/禁用、用户删除、Shutdown）时，`Exec` 的 `runCtx.Done()` 分支调用 `killContainerExecToken`。清理脚本读不到 supervisor 的 environ，命令直接子进程也没有可匹配的环境 token；清理脚本以 0 个 PID 正常退出。Python supervisor 仍在等待其子进程，只有在自身 timeout（最长可达 1 小时）到期后才会执行 `p.kill()` 和 `kill_tree()`。因此撤销后的命令会在容器内继续运行到 timeout，持续占用 CPU、内存、PID 和磁盘，并破坏 Key 轮换、删除用户和 Shutdown 的清理保证。

影响：

- 被取消的 MCP/HTTP exec、凭据撤销和 Shutdown 无法保证终止命令树。
- 与 P1-3 的 supervisor UID 隔离叠加后，原本为防止命令杀 supervisor 的保护反而让基于 environ 的清理路径失效。
- 无 `CAP_SYS_PTRACE` 是 `createLockedNamed` 的默认配置；本地按容器 capability 集合复现了 `/proc/<pid>/environ` 对 UID 65534 及同 UID non-dumpable 进程返回 `Permission denied`。

建议：

- 不通过 `/proc/<pid>/environ` 寻找 supervisor。可从 `ContainerExecInspect` 获取该次 exec 的 PID，或让 supervisor 把自身 PID/一次性 token 写入控制进程可读的私有位置；清理时直接向 supervisor 发送信号，或者由 supervisor 依据私有状态完成整棵进程树的清理。
- 为每次 exec 提供不可被命令清除的进程标识，例如唯一的 cgroup、受控 PID 文件，或把一次性 token 放入 supervisor argv 并在清理脚本中同时扫描 cmdline 与进程树。
- `killContainerExecToken` 应检查 cleanup exec 的退出码和实际存活状态，记录错误并重试或向上报告；不要把清理失败静默丢弃。
- 增加在真实 capability 集合下运行的回归测试：取消包含 `exec env -i setsid sleep` 和 `prctl(PR_SET_DUMPABLE,0)` 的 exec，确认 supervisor 和后代都在取消后数秒内消失。

#### P1-2 前台 `Exec`/`ExecSession` 可绕过运行时存储配额，且超限文件不会回收

位置：

- `internal/sandbox/manager.go:864-871`（Docker 将 `jobs`、`sessions` 作为可写 bind mount 暴露）
- `internal/sandbox/secure.go:47-54`（local `runtimeDirPerm` 为 2770）
- `internal/sandbox/exec.go:220-230`（`Exec` 退出后只调用 workspace/session 配额检查，不检查 jobs）
- `internal/sandbox/session.go:497-513`（`ExecSession` 退出后只调用 workspace/session 配额检查）
- `internal/sandbox/session.go:530-536`（运行中周期检查只检查 session 配额）
- `internal/sandbox/jobs.go:990-1022`（周期 reconciler 只在 `len(running) > 0` 时检查 jobs；session 超限时关闭所有 live session）
- `internal/sandbox/secure.go:878-925`（session 配额只测量并返回错误，不删除超限文件）
- `internal/sandbox/jobs.go:254-300`、`:428-451`（jobs 文件按文件名归属到已知 job ID）
- `internal/sandbox/jobs.go:896-922`、`:1429-1492`（定期清理间隔 6 小时；只清理过期/孤立文件）

问题：

Round 24 增加了 `finalizeJob` 和周期 reconciler 的 jobs/session 配额检查，但前台命令路径仍然漏掉 jobs 目录：

- `Exec` 成功后只执行 `enforceWorkspaceQuota` 与 `enforceSessionStorageQuota`。命令执行：

```sh
dd if=/dev/zero of=/run/ai-terminal/jobs/<已知job-id>.log bs=1M count=4096
```

不会触发任何 jobs 配额检查，`Exec` 可以直接返回成功。即使使用不存在的 job ID 或任意非法文件名，`Exec` 也不会检查；只有在后续创建新的后台任务时，`reserveJobStorage` 才可能清理或拒绝。
- `ExecSession` 运行中只周期检查 session 配额；命令在持久会话里向 `/run/ai-terminal/jobs/...` 写入大文件时，没有 job 配额检查。会话超限检查本身也只看 `sessions` 子树。
- 周期 `enforceRuntimeStorageQuota` 的 jobs 检查完全包在 `if len(running) > 0` 内。只要当前没有 running job（前台 `exec`、`run_code`、持久会话命令或无后台任务时段），reconciler 会直接跳过 jobs 配额检查，即使 `/run/ai-terminal/jobs` 已被写入数 GB。
- session 超限时 `enforceSessionStorageQuotaLocked` 只返回 `ErrQuotaExceeded`。`Exec` 收到该错误后不会删除刚写入的超限 `sessions/...` 文件。若当时没有 live session，周期 reconciler 的 session 分支也不会运行。下一次 `Exec` 会因为同一个超限文件再次失败，宿主机磁盘仍被占用。
- `StartJobCleaner` 的全局清理每 6 小时运行一次。使用已知 job ID 命名的超大 `.log` 会被 `jobsStorageUsage` 归因到数据库中的 job，`cleanupOrphanJobFiles` 不会把它视为孤立文件；该文件可保留到任务历史满 7 天或手动清理，且 `cleanupJobs` 只在时间阈值达到时才处理。使用合法 job ID 的文件同样因为 6 小时延迟而被长期保留。
- `finalizeJob` 的 jobs 超限清理也有盲点：`ErrUsageScanTruncated` 时 `actual` 为 nil，`jobsOver` 为 true 但不会删除任何文件；`actual[job.ID]` 阈值也会跳过其他 over-quota 文件。

影响：

任何拥有 `exec` 或持久会话能力的 Key 都可以通过前台命令直接写满 `jobs`/`sessions` 可写挂载，绕过 `maxJobsStorageBytes`、`maxJobsStoragePerUser` 和 `maxSessionStorageBytes`，导致宿主机磁盘、SQLite 写入和其他用户工作区不可用。session 超限还会让后续 `Exec`/`ExecSession` 持续失败，只有管理员手动清理或 reset 才能恢复。

建议：

- 在 `Exec`、`ExecSession` 的所有退出路径同时检查 workspace、session 和 jobs 配额；失败时返回明确错误，并对本次命令可归属的超限文件执行删除或隔离。
- 周期 reconciler 无条件运行 jobs 配额检查，不能以存在 running job 为前提；session 配额检查也不能以存在 live session 为前提。
- 在 `Exec`/`ExecSession` 成功写入后主动扫描并回收超限文件；保留文件不应在 quota 判断中依赖缓存或“下一次启动任务”。
- 更彻底的做法是将 `jobs`/`sessions` 改为每用户/每任务挂载、不可由沙箱自由命名的目录，或者使用独立卷/文件系统 quota 限制命令写入。
- 增加回归测试：无 running job 时通过 `Exec` 向 `jobs` 写入超限文件，断言命令失败且文件被清理；通过持久会话向 `jobs` 写入超限文件，断言周期或结束检查会回收；超限 session 文件在 `Exec` 返回错误后被移除。

#### P1-3 `sessions/<id>/start.sh` 在沙箱可写目录中被控制进程以完整 Docker capability 执行

位置：

- `internal/sandbox/session.go:431-438`（每次 `ExecSession` 写入 `owner` 和 `start.sh` 后调用 `ensureSessionShell`）
- `internal/sandbox/session.go:828-831`（`ensureSessionShell` 通过 `execRawWithCgroup` 执行 `sh .../sessions/<id>/start.sh`）
- `internal/sandbox/exec.go:403-408`、`:424-427`（Docker 模式直接走 `execRaw`，没有经过 supervisor hardening）
- `internal/sandbox/manager.go:864-871`（`sessions` 目录作为可写 bind mount 挂载）
- `internal/sandbox/manager.go:890-893`（容器完整 `CapAdd` 包含 `KILL`、`SETUID`、`CHOWN`、`DAC_OVERRIDE` 等）
- `internal/sandbox/secure.go:1011-1039`（`writeRuntime` 使用可被沙箱替换的目标路径）

问题：

`ExecSession` 每次执行都会调用 `writeRuntime` 将 `start.sh` 写入宿主机运行时目录的 `sessions/<id>/start.sh`，紧接着调用 `ensureSessionShell` 执行该脚本。Docker 模式下：

- `sessions` 以可写 bind mount 挂载到沙箱 `/run/ai-terminal/sessions`。
- 默认 rootful Docker 的沙箱命令以 root 运行，容器 root 对宿主 bind mount 中的 root 文件拥有 `DAC_OVERRIDE`/`FOWNER` 等权限，能够创建、替换、删除该目录中的 `start.sh`。目录权限 0750 不能阻止容器 root。
- `ensureSessionShell` 使用 `execRawWithCgroup`，在 Docker 分支直接调用 `execRaw`，以普通 `docker exec` 执行 `sh start.sh`。这条路径没有 `execSubreaperScript` 的 `_hardening_prepare()` / `_make_preexec()`，因此 `start.sh` 进程获得容器 `CapAdd` 的完整 capability，包括普通命令已经被移除的 `CAP_KILL` 和 `CAP_SETUID`。

沙箱内正在运行的普通命令可以在 `start.sh` 原子 rename 完成后、`sh` 打开并执行该路径前持续轮询并替换该文件。由于 `writeRuntime` 与 `ensureSessionShell` 之间包含文件系统操作、Docker Exec create/attach 等多步调用，攻击者可用后台循环稳定命中该窗口。脚本被执行后，即使短暂存在，也已经以完整容器 capability 运行，可以：

- 向 UID 65534 的 hardened supervisor（如其他 exec/job/session 的 supervisor）发送信号，绕过 P1-3 的 UID/capability 隔离；
- 在容器内恢复 `CAP_KILL`/`CAP_SETUID` 等已从普通命令移除的 capability；
- 留下使用完整 capability 的持久进程，突破后续命令清理和配额隔离。

在 local 模式下该脚本经 `su-exec sandbox` 以 sandbox 用户执行，提权影响较低；但同目录可被 sandbox 组替换，仍可改变会话启动脚本行为。

影响：

Docker 默认 rootful 配置下，任何已获得 `exec` 能力的用户都可以通过替换 `sessions/<id>/start.sh` 竞态获得完整容器 capability，破坏 Round 24 的 supervisor 隔离和后续清理边界，并可进一步导致其他任务/会话清理失效。

建议：

- 不在沙箱可写挂载中执行控制脚本。将 `start.sh` 内容通过 Docker Exec 的 `Cmd`/stdin 传入，或使用控制进程私有且不暴露给沙箱的目录；如果必须使用文件，需要对控制进程执行路径本身做不可替换保证。
- `ensureSessionShell` 也必须经过与 `Exec` 相同的 supervisor hardening 路径，不能直接以容器 root 完整 capability 执行 `sh start.sh`；至少保证执行脚本的进程没有 `CAP_KILL`/`CAP_SETUID`。
- 脚本内容由控制进程生成并直接作为参数传递，避免沙箱可修改的中间文件。
- 增加竞态测试：在 `ExecSession` 写脚本与执行之间反复替换 `start.sh`，验证不会执行非控制内容，且执行脚本的进程 capability 集合与受控命令一致。

### P2

#### P2-1 运行时配额按共享文件名归属，可跨用户污染配额并终止其他用户的作业/会话

位置：

- `internal/sandbox/jobs.go:254-300`（`jobsStorageUsage` 只要文件名是合法 job ID 且 ID 在数据库存在，就归因到该 job，不校验文件属主或来源）
- `internal/sandbox/jobs.go:428-451`（`jobsStorageUsageForUser` 按 DB 中的 job ID 统计磁盘文件）
- `internal/sandbox/jobs.go:621-710`（`finalizeJob` 因 jobs 超限把任务标记为 failed，并可能删除文件）
- `internal/sandbox/jobs.go:722-743`（`jobsStorageExceeded` 的全局 over 会对任何用户返回 true）
- `internal/sandbox/jobs.go:1024-1035`（`isJobStorageOverQuota` 对任何 running job 都检查全局 over）
- `internal/sandbox/jobs.go:990-1022`（全局 jobs 超限时 Finalize 所有 running job；session 超限时关闭所有 live session）
- `internal/sandbox/secure.go:878-925`（session 存储只有全局总配额）
- `internal/sandbox/session.go:530-535`（`ExecSession` 周期检查是全局 session 配额）

问题：

README 已明确共享运行时模型，但配额归属/终止逻辑把“共享目录中的文件名”直接当作可信归属，导致一个用户能影响其他用户的任务状态：

- 任意拥有 `exec` 的用户可以在 `/run/ai-terminal/jobs` 中写入名为 `<其他用户 job id>.log` 的大文件。若该文件存在且 job 行仍在数据库中，`jobsStorageUsageForUser(victimUserID)` 会把它算到受害用户头上。受害任务完成时 `finalizeJob` 会因 per-user 超限将正常任务标成 `failed` 并删除其文件；周期 reconciler 也会对受害 running job 执行 `finalizeJob`。
- 全局超过 `maxJobsStorageBytes` 时，`isJobStorageOverQuota` 对任意用户的 running job 都返回 true，reconciler 会 Finalize 全站的 running jobs，即使其他用户自己的用量完全正常。若攻击者保持恶意文件不让清理，循环会在超限期间持续终止其他用户任务。
- session 配额只有全局 `maxSessionStorageBytes`。任意命令写入其他会话目录或共享 `sessions` 下大文件导致全局超限时，`ExecSession` 的周期检查会让当前会话返回 `ErrQuotaExceeded` 并 killSession；周期 reconciler 会调用 `CloseSession` 关闭所有 live session。

影响：

一个普通用户可以通过共享 jobs/sessions 写入让其他用户的正常后台任务失败、被终止或会话关闭，形成跨用户可用性攻击，并破坏任务状态和配额归属的可信度。

建议：

- 不要仅按文件名把共享目录文件归属到用户。可把任务日志/会话目录改为每用户每 job 的独立挂载或不可伪造目录；或者记录文件 inode/所有者并结合创建时签名校验，发现非控制进程创建或替换的文件时归入 unattributed/拒绝，不将影响转嫁给其他用户。
- per-user 配额只对用户自己的 job/session 生效；全局超限清理时应先处理违规用户/违规文件，避免对无辜 running jobs/sessions 做全局终止。
- 增加跨用户测试：用户 A 写入用户 B 的已知 job ID 文件，断言 B 的任务不被错误失败；全局超限时断言仅违规用户或超限文件被处理。

#### P2-2 自定义沙箱镜像的额外 VOLUME/嵌套挂载绕过运行时配额与 reset 清理

位置：

- `internal/sandbox/manager.go:800-825`（`hasRequiredMounts` 只检查 `/workspace`、`jobs`、`sessions` 三个 destination，忽略任何额外 mount）
- `internal/sandbox/manager.go:781-797`（`checkContainerWorkspaceMounts` 只检查 `/workspace` 的 nested mount）
- `internal/sandbox/manager.go:839-940`（`createLockedNamed` 使用任意 `AT_SANDBOX_IMAGE`，启动后只调用 workspace mount 检查）
- `internal/sandbox/manager.go:910-915`（Container Config 未清空/过滤镜像声明的 Volumes）
- `internal/sandbox/manager.go:1168`、`:1177`、`:935-942`（ContainerRemove 未设置 `RemoveVolumes`）

问题：

`AT_SANDBOX_IMAGE` 支持自定义镜像，但容器创建和运行时校验只覆盖预期的三个 bind mount：

- Docker 会继承镜像声明的 `VOLUME` 并创建匿名卷；`ReadonlyRootfs: true` 只限制 rootfs，不阻止匿名卷以可写挂载出现。镜像可在 `/var/tmp`、`/run/ai-terminal/jobs/nested`、`/run/ai-terminal/sessions/x` 或任意其他路径声明 VOLUME。`hasRequiredMounts` 不拒绝额外 Mounts；`checkContainerWorkspaceMounts` 也只检查 `/workspace` 下的 nested mount，因此命令可以在配额和 reset 不知道的挂载点持续写盘。
- 镜像若在 `/run/ai-terminal/jobs` 或 `/run/ai-terminal/sessions` 子树下声明卷，`hasRequiredMounts` 对目标 destination 匹配成功后会忽略子树额外挂载；命令可以把文件写到未被宿主 `jobsStorageUsage`/`enforceSessionStorageQuota` 统计的位置。
- `createLockedNamed` 创建后没有立即检查 insp.Mounts 是否恰好是预期集合；`Ensure` 下一次运行时才调用 `hasRequiredMounts`，且该函数仍忽略额外挂载。
- `ContainerRemove` 默认不删除匿名卷，Reset/删除容器后额外卷可能残留在 Docker 数据目录，消耗宿主机磁盘。

影响：

使用带 `VOLUME` 或额外挂载定义的自定义沙箱镜像时，沙箱进程可把数据写入未受 workspace/jobs/sessions 配额、reset 清理和工作区归档覆盖的持久/匿名卷，造成宿主机磁盘耗尽和状态残留。该问题对官方两个镜像无直接影响，但对文档支持的 `AT_SANDBOX_IMAGE` 自定义镜像成立。

建议：

- 创建容器后立刻 Inspect，校验 `Mounts` 的 destination/source/type/RW 恰好等于预期集合，拒绝任何额外挂载或非 bind 类型；或在 ContainerCreate 时显式清除镜像 Volumes 并要求使用受控挂载。
- `checkContainerWorkspaceMounts` 扩展检查容器内 `/run/ai-terminal/jobs`、`/run/ai-terminal/sessions` 及根文件系统可写挂载点，发现额外挂载即删除容器并失败。
- 删除自建容器时使用 `RemoveVolumes: true`，并清理镜像声明产生的匿名卷；在 README 明确自定义镜像必须无额外 VOLUME/嵌套挂载。
- 增加自定义测试镜像（声明 `VOLUME /tmp/extra` 或嵌套路径）验证创建失败或额外挂载被拒绝。

#### P2-3 自定义镜像无 `python3` 或 hardening 失败时静默降级

位置：

- `internal/sandbox/exec.go:153-156`（无 `python3` 时回退到 `timeout -s KILL sh -lc "$AT_EXEC_COMMAND"`）
- `internal/sandbox/jobs.go:173-176`（后台任务无 `python3` 时回退到 `setsid sh -c inner`）
- `internal/sandbox/session.go:907-911`（会话无 `python3` 时回退到 `setsid sh -c pipeline`）
- `internal/sandbox/supervisor.go:27-43`（`_hardening_prepare` 在 capget/capset/setuid 失败时返回 False）
- `internal/sandbox/supervisor.go:44-50`（子进程恢复 root 失败时直接 `return`，保留原 capability）

问题：

两个内置沙箱镜像（alpine/debian）都装了 Python 3，但 Config 和 README 允许通过 `AT_SANDBOX_IMAGE` 使用自定义镜像：

- 无 `python3` 时，`Exec` 使用 `timeout` 包装，`StartBackground`/会话使用普通 `setsid sh`。这些路径没有 child subreaper，也没有 supervisor 信号处理；`env -i setsid` 后代在取消、超时、任务结束后不会被完整清理，`execSubreaperWrapper` 的 token 清理同样只依赖环境变量。
- 即使有 `python3`，`_hardening_prepare()` 在 `os.geteuid() != 0`、capget 失败、缺少 `CAP_KILL`/`CAP_SETUID`、`prctl(PR_SET_KEEPCAPS)` 失败或 `setuid(65534)` 失败时只返回 False，上层继续启动 supervisor；此时 supervisor 和命令仍处于同一 UID。普通命令即使 capability 被清除，同 UID 仍可发送信号，UID 隔离失效。
- `_make_preexec()` 在 `os.setuid(0)` 失败时直接返回，子进程保留原来的 UID 和继承的 `CAP_KILL`/`CAP_SETUID`，既没有降权到 root，也没有清理 capability，命令可继续向 supervisor 发信号。
- 本地非 root/无 cgroup 的降级路径依赖 Go 控制进程读取 `/proc/<sandbox-pid>/environ` 或 fd0，但默认单镜像的 root 控制进程没有 `CAP_SYS_PTRACE`；在 cgroup 不可用的主机上，读取其他 UID 的 environ/fd 会被拒绝，隐藏后代可能漏清理。README 已声明 local 模式适合单租户，但该具体降级行为未在代码中 fail closed。

影响：

使用自定义沙箱镜像或在 capability/userns 异常环境部署时，Round 24 的进程树清理和 supervisor 隔离会被无声削弱；无 `python3` 时 `env -i setsid` 后代可在任务/会话结束后继续运行，hardening 失败时命令可杀掉 supervisor。

建议：

- 在创建沙箱容器前检查镜像是否提供 `python3`（或在容器启动初始化阶段检查），缺失时拒绝启动或明确要求使用自带 supervisor 的镜像；不要静默回退到无 subreaper 的 wrapper。
- `_hardening_prepare` 失败时应 fail closed：supervisor 直接退出并返回非零状态，让控制进程报告错误；`_make_preexec` 的 `setuid(0)` 失败应直接退出子进程，不继续执行命令。
- local 模式在 cgroup 创建失败时至少记录警告并在清理中使用不依赖 `/proc/environ` 的标记（例如持久 pid 文件和进程祖先树、受控进程组）；如无法保证清理应拒绝执行高危任务或文档明确限制。
- 增加测试镜像/脚本覆盖无 `python3`、缺少 capability、`setuid` 失败场景，验证控制进程失败关闭而非降级成功。

#### P2-4 Reset/Network 获取 `lifecycle.Lock` 无法被 context 取消，长命令或慢上传会阻塞管理员操作

位置：

- `internal/sandbox/manager.go:1102-1103`（`Reset` 直接调用 `m.lifecycle.Lock()`）
- `internal/sandbox/exec.go:209`（`Exec` 在整个命令期间持有 `lifecycle.RLock`）
- `internal/sandbox/session.go:395`（`ExecSession` 在 setup、FIFO 写入、输出轮询和命令整个生命周期持有 `lifecycle.RLock`）
- `internal/sandbox/manager.go:1508`（idle reaper 同样无 context 地等待 `lifecycle.Lock`）
- `internal/httpapi/handlers_dashboard.go:65-71`、`:98-104`（Reset/Network 先持 `settingsMu`、`LockAdminOps`，再用 9 分钟 `opCtx` 调用）
- `internal/httpapi/handlers_transfer.go`/`internal/sandbox/secure.go:673-676`（上传在 `writeFileAtomic` 期间持有 `lifecycle.RLock`，慢读可延长）

问题：

`Reset`、`ApplyNetwork`、idle reaper 使用 `sync.RWMutex.Lock`，没有 context 或超时；`Exec` 和 `ExecSession` 持有读锁贯穿整个命令执行（命令 timeout 上限为 1 小时，MCP `timeout_seconds` 可请求到 1 小时），上传在流式写盘期间也持有读锁。

- 一个普通用户发起长 `exec`/持久会话命令后，管理员调用 `/api/sandbox/reset` 或 `/api/sandbox/network` 会在 `m.lifecycle.Lock()` 上等待命令自然结束。`handleReset` 已经取了 `settingsMu` 和 `LockAdminOps`，并创建了 9 分钟超时的 `opCtx`，但取消 context 无法唤醒 mutex 等待；请求写超时 10 分钟也会先到，之后处理函数仍被锁住并占着 settings/admin 锁。
- 长连接慢上传可通过 `handleTransferUpload` 的流式 body 保持 `lifecycle.RLock`；`idleReadSeeker` 只限制空闲时间，客户端按周期发送少量字节可长期持有读锁。
- 管理员无法通过 Reset 终止失控命令或清理状态；其他设置/网络/Reset 请求也会被 `settingsMu`/`adminMu` 串行阻塞。Shutdown 期间 HTTP drain 也可能因 handler 卡在锁上超过 10 秒。

影响：

任何拥有 `exec` 权限的用户（或持有有效上传签名链接的客户端）可以通过长命令/慢上传阻塞管理员 Reset、Network 和其他管理员操作，造成运维面不可用；9 分钟超时和 Shutdown 期限对 wait 本身不起作用。

建议：

- 为 lifecycle 锁等待增加 context 支持（例如用 channel 实现带 ctx 的读写锁，或在 Reset 写锁前通过 manager 取消/终止活跃 Exec/ExecSession/上传，并等待其退出）。
- 将长命令对 workspace 的生命周期保护改为 generation/epoch 校验或资源句柄持有，不需要在整个命令期间占用全局写锁排斥 Reset；至少 Reset 在等待前不要持有 `settingsMu` 和 admin 锁以外的不可释放资源。
- 对上传/下载等流式操作设置总时长上限或单独的取消令牌，Reset 时取消活跃流。
- 增加测试：启动 timeout 为小时的 Exec/ExecSession，调用带 1 秒超时的 Reset/Network，断言能及时取消并返回；慢上传期间 Reset 不无限等待。

#### P2-5 `mkdirAllBeneath` 每次写入/移动都会重写已有工作区目录权限

位置：

- `internal/sandbox/path_linux.go:145-178`（遍历每个路径组件，对已存在的 child 也调用 `child.Chmod(perm)`）
- `internal/sandbox/secure.go:737-741`（`fs_write`/上传写父目录时调用 `mkdirAllBeneath`，perm 为 `workspaceDirPerm`）
- `internal/sandbox/files.go:767-770`（`fs_move` 创建目标父目录时调用）
- `internal/sandbox/secure.go:74-85`（Docker `workspaceDirPerm` 为 0755，local 为 2770）
- `internal/sandbox/path_linux.go:102-142`（对比 `mkdirAllBeneathNoSymlinks` 已只在 created 时 chmod）

问题：

`mkdirAllBeneathNoSymlinks` 在 Round 24 已修正为只对新创建的目录 chmod，但工作区写路径使用的 `mkdirAllBeneath` 仍然对路径上每个组件无条件执行 `child.Chmod(perm)`：

- 用户已创建的 0700、0555、1777、0700 setgid 目录在写入其子路径后会被强制改成控制进程默认值：Docker 下 0755，local 下 2770。
- 这会移除原有 sticky/setgid/私有权限，扩大或修改目录权限；例如 0700 私有目录被改成 0755 后可被同容器/同宿主上的其他用户读取和遍历；1777 目录的 sticky 位会丢失。
- 路径组件若是指向工作区内其他目录的符号链接，`child` 实际打开的是目标目录，`Chmod` 会修改目标目录权限；`openDirBeneath` 允许内部符号链接，用户写入别名路径就会改变别名目标模式。
- `fs_move` 对已有目标父目录也执行同样 chmod，即使仅移动文件。

影响：

普通 `fs_write`/上传/`fs_move` 操作会悄悄破坏用户设置的目录权限与特殊位，把私有目录放宽，违反最小权限和用户预期；在多用户共享宿主/工作区的部署中具有权限安全影响。

建议：

- 让 `mkdirAllBeneath` 与 `mkdirAllBeneathNoSymlinks` 一样只在本次 `Mkdirat` 创建成功时 chmod 新目录，保留已有目录模式和特殊位。
- 如需规范新建目录模式，使用 `openat2` 加 `O_NOFOLLOW`/`RESOLVE_NO_SYMLINKS` 并根据 created 标志判断；不要通过路径再次 chmod 已存在目录。
- 增加权限保持测试：创建 0700、0555、1777 目录后在子路径写文件/移动文件，断言目录 mode 与特殊位不变；对内部符号链接别名同样断言目标模式不变。

#### P2-6 `DeleteUserJobs` 忽略文件删除错误且缺少 lifecycle 保护

位置：

- `internal/sandbox/session.go:1533-1552`（`DeleteUserJobs` 先调用 `m.removeJobFiles(id)` 忽略其错误，随后删除 DB job 行）
- `internal/sandbox/jobs.go:1532-1536`（`removeJobFiles` 对每个扩展名都忽略 `removeRuntime` 错误）
- `internal/httpapi/handlers_admin.go:242-261`（`handleDeleteUser` 只收集各 manager 方法返回错误，空错误即报告成功）
- `internal/sandbox/session.go:1284-1318`（其他 job 清理路径通过 `removeJobFilesRoot` 检查错误并保留数据库行）

问题：

`DeleteUserJobs` 的语义是删除用户所有任务记录和运行时文件，但实现中：

- `removeJobFiles` 使用 `removeRuntime`（`openRuntimeRoot` + `root.Remove`）逐个删除 `.sh/.log/.exit/.pid/.cancel`，任何删除错误都被 `_ =` 丢弃；随后 `store.DeleteJob(id)` 删除数据库行并返回 nil（除非 DB 错误）。
- `handleDeleteUser` 清理阶段只有 `DeleteUserJobs` 返回错误才报告 500。文件删除失败时接口仍返回 200/what deleted=true；残留文件因 DB 行已删除而变成 unattributed/orphan，只能等 6 小时周期任务清理（且如果文件被判为已知 job 时在删除前已归属，删除后变为 unknown，仍要等下一次 `CleanupJobs`）。
- `DeleteUserJobs` 没有持有 `lifecycle.RLock`；与 Reset/wipeRuntime 并发时，`removeRuntime`→`openRuntimeRoot` 可能重新创建/修复正在被 Reset/wipe 处理的运行时目录，导致清理竞态或残留。
- `DeleteUserJobs` 也没有验证删除后 `HasUserRuntimeResiduals` 是否真正为 false；只依赖部分忽略错误的结果。

影响：

管理员删除用户后可能得到成功响应，但该用户的任务脚本、日志和控制文件仍在宿主机运行时目录中，继续占用磁盘并可能在后续同一 job ID/清理过程中造成状态不一致；与 Reset 并发时行为不确定。

建议：

- 使用类似 `removeJobFilesRoot` 的错误收集方式；文件删除失败时保留 DB 行或将残余状态返回给上层，使 `handleDeleteUser` 报告部分失败并允许重试。
- 在 `DeleteUserJobs` 全程获取 `lifecycle.RLock`，或在删除前与 Reset 协调，避免 `openRuntimeRoot` 在 Reset 删除目录期间重建目录。
- 删除完成后验证 `HasUserRuntimeResiduals`（或检查目录），确认残留清除再返回成功。
- 增加故障注入测试：使某个 job 文件不可删除/目录异常，断言删除用户返回部分失败且任务行保留用于重试；并发 Reset 测试无目录重建或残留。

#### P2-7 关闭后重新开启临时访问会恢复此前未过期的签名链接

位置：

- `internal/sandbox/transfer.go:49-59`（`InvalidateAccessCache` 只清除缓存标记，不轮换 `signingSecret`）
- `internal/sandbox/transfer.go:139-158`（`VerifyTransfer` 只检查 `AccessPolicy.enabled` 和 HMAC，不区分访问策略代数）
- `internal/sandbox/transfer.go:106-135`（`VerifySite` 同样只检查 enabled 和 HMAC）
- `internal/httpapi/handlers_admin.go:360-470`（更新 `access_enabled`/`access_max_ttl` 时调用 `InvalidateAccessCache`）

问题：

管理员关闭临时访问（`access_enabled=false`）后，`VerifyTransfer`/`VerifySite` 会拒绝旧链接；但 `InvalidateAccessCache` 只把 `accessValid=false`、`secretValid=false`，下次读取仍从数据库取出同一个 `signing.secret`。当管理员重新开启临时访问后，之前泄露但尚未过期的签名 URL 会再次通过校验。

这个行为与“管理员关闭临时访问可撤销已签发链接”的安全预期不一致：安全事件处理通常先关闭访问，确认后再开启；旧链接在 max TTL（最长 24 小时）内会被恢复有效。

影响：

泄露的预览/下载/上传/站点链接在关闭再开启后重新生效，可能继续读取、覆盖或暴露工作区内容；在签名链接已发给外部或日志的情况下形成撤销缺口。

建议：

- 管理员修改访问策略（尤其从 disabled→enabled 或显式关闭）时轮换 `signing.secret`（例如删除 settings 行后重新生成），使旧链接永久失效；或将策略 generation/生效时间纳入 HMAC payload。
- 若产品希望保留已有链接，应明确文档并区分“暂停”和“撤销”；当前实现没有文档说明重新开启会恢复旧链接。
- 增加测试：签发链接→关闭访问→重新开启，断言旧链接仍返回 403/ErrSignatureInvalid。

### P3

#### P3-1 `EditFile` 丢失文件特殊权限位

位置：

- `internal/sandbox/files.go:606-696`（`meta.mode: info.Mode().Perm()`，只保留普通权限位）
- `internal/sandbox/secure.go:760-791`（临时文件只设置 `Perm` 并 `Chmod(meta.mode.Perm())`）

问题：

`EditFileContext` 读取原文件 `FileInfo` 后只保存 `info.Mode().Perm()`，丢失 setuid、setgid、sticky 位；替换后文件特殊位全部清除。对于设置了 setgid 的项目目录内文件或带特殊位的脚本会产生功能/权限差异。虽然清除 setuid 有安全保守意义，但当前行为没有文档也不区分源文件是否有意设置。

建议：明确安全策略（文档说明编辑会剥离特殊位，或使用 `unixFileMode` 保留安全位），并增加权限保持/剥离测试。

#### P3-2 `UpsertSandbox` 不更新 `created_at`

位置：

- `internal/db/sandbox.go:35-40`（`ON CONFLICT` 更新 image/network/container/status/last_used_at，未更新 `created_at`）
- `internal/sandbox/manager.go:1189-1194`（Reset 创建的新 `SandboxMeta` 带新 `CreatedAt`）
- `internal/sandbox/local.go:633-639`（local Reset 同样创建新时间）

问题：Docker/local Reset 重建容器后数据库保留旧的 `created_at`，状态面板和审计时间显示旧容器创建时间，与实际新容器不一致。

建议：`UpsertSandbox` 按调用场景更新或提供显式 `UpdateSandboxCreatedAt`；Reset 后更新创建时间，并增加测试验证重置后 `CreatedAt` 刷新。

#### P3-3 Reset 回滚忽略错误且元数据转换存在部分失败窗口

位置：

- `internal/sandbox/manager.go:1151-1183`（删除旧容器失败时 rollback Remove/Rename 错误均忽略）
- `internal/sandbox/manager.go:1189-1210`（旧容器删除成功后，DB Upsert / resetRuntimeState(wipe) 失败会返回错误，留下新容器与旧元数据/部分清理状态）

问题：

- 删除旧容器/重命名失败时，rollback 的 `ContainerRemove(newID)` 和 `ContainerRename(oldCanonical.ID, canonical)` 都忽略错误；若旧容器已被移除但后续删除另一个 managed 容器失败，rollback 仍尝试重命名不存在的容器，最终可能没有任何容器占用 canonical 名称，而 DB 可能仍指向已删除的旧 ID。
- 新容器替换成功、旧容器删除成功但在 `UpsertSandbox` 或 `resetRuntimeState`/`wipeWorkspace` 失败时，接口返回 502，但容器已经切换、DB 元数据/运行时状态可能不一致；下次 Ensure 可能再次重建并丢失工作区外的状态。
- 代码没有在 rollback 失败时记录日志或返回组合错误，测试只覆盖成功路径。

建议：收集并记录 rollback 错误；rollback 成功前不要声称状态一致；在删除旧容器前完成可验证的元数据准备；增加 Docker 失败注入测试（删除旧容器失败、rename 失败、DB 写入失败），验证 canonical 名称和 DB `ContainerID` 始终指向同一存活容器。

#### P3-4 `AT_DB_PATH` 未 canonicalize，符号链接中间路径可能通过校验并操作目标目录

位置：

- `internal/config/config.go:276-283`（`dbPath` 经 `validateHostDir` 后只把 `canonicalHostPath(dbPath)` 保存到 `realDB`，最终 `cfg.DBPath` 仍使用原始 `dbPath`）
- `internal/config/config.go:371`（`DBPath: dbPath`）
- `internal/config/config.go:475-508`（`EnsureDirs` 对 `filepath.Dir(c.DBPath)` 调用 `validateHostDir`/`restrictDir`）
- `internal/db/db.go:44-95`（`prepareDatabaseFiles` 按传入路径 `Lstat`/`open`）

问题：`AT_DB_PATH` 的最终父目录若是包含符号链接的路径，`validateHostDir` 解析的是目标路径，实际 `filepath.Dir(c.DBPath)` 仍带符号链接；`restrictDir` 的 `Lstat` 只检查最后一段，`os.Chmod(clean, mode)` 可跟随中间符号链接修改数据目录之外的目标目录权限；`prepareDatabaseFiles` 也通过该路径操作文件。配置校验允许位于数据目录外的专用子目录，因此该操作会触及外部目录。

建议：像 workspace/runtime 一样把 `dbPath` 规范化为 `realDB`（并在创建前重新校验所有组件无 symlink），或在 `EnsureDirs`/`db.Open` 拒绝任何中间符号链接组件；增加 symlink 中间路径测试。

#### P3-5 `session_owners` 行在运行时目录消失后缺少周期回收

位置：

- `internal/sandbox/session.go:1228-1391`（`CleanupOrphanSessions` 只扫描现存 `sessions` 目录条目）
- `internal/sandbox/session.go:1444-1490`（`CloseUserSessions` 依赖 DB owner 列表关闭并删除 owner 行）
- `internal/db/sessions.go:214-252`（owner 表无外键/年龄清理）

问题：如果会话目录在进程崩溃、sandbox 命令删除或故障后消失，而 DB `session_owners` 行仍在（例如 `CloseSession` 未成功执行），`CleanupOrphanSessions` 只会遍历现存目录，不会发现无目录的 owner 行。该行会长期残留，导致 `SessionOwner` 计数/用户删除重试状态不必要地保留，直到用户删除或手动关闭该 ID；大量残留会膨胀数据库并影响 `HasUserRuntimeResiduals`。

建议：在周期清理中按 `updated_at` 扫描无对应运行时目录的 owner 行（可分批），或为 owner 表增加与 sessions 的清理策略/索引；为 `session_owners` 记录更新时间和清理测试。

#### P3-6 本地模式无 cgroup 降级时，Go 进程扫描依赖 root 读取其他 UID 的 `/proc/<pid>/environ`/fd0

位置：

- `internal/sandbox/local.go:1043-1103`（`localPIDMatchesSession`/`localPIDMatchesJob`）
- `internal/sandbox/session.go:1043-1150`、`1151-1227`（`sessionProcessAlive`/`killSessionProcesses` local scan）
- `internal/sandbox/jobs.go:829-871`（`jobProcessAliveUncached` Docker；local 分支调用 `scanLocalProcesses`）
- `internal/sandbox/manager.go:890-893`（Docker capability；本地单镜像文档中的 root 容器也未包含 SYS_PTRACE）

问题：单镜像 local 运行的控制进程为 root，命令为 `sandbox` UID 1000；控制进程的 capability 列表不包含 `CAP_SYS_PTRACE`。当 local cgroup 创建失败（容器 cgroupfs 只读、旧内核/权限限制或直接 host 运行）时，清理依赖 Go 控制进程扫描 `/proc`：

- 读取另一个 UID 的 `/proc/<pid>/environ` 和 `/proc/<pid>/fd/0` 在无 `CAP_SYS_PTRACE` 时会返回 `Permission denied`；`cmdline` 仍可读。
- 会话 shell 进程使用 `sh` 且 stdin 为 FIFO，若 cmdline 不含 session 路径且 environ/fd0 不可读，`localPIDMatchesSession` 可能漏掉它；`env -i setsid` 隐藏后代若 cmdline 被改写/无路径也可能漏掉。`sessionProcessAlive` 可能把仍存活会话误判为死亡，`killSessionProcesses`/`CleanupOrphanSessions` 可能提前移除会话目录或返回清理成功。

README 已说明 local 模式依赖 cgroup 尽力而为且适合可信用户，但该具体 fail-open/误判场景未在清理逻辑中处理。

建议：local 模式在 cgroup 不可用时应通过进程组、父子进程树和/或 sandbox UID 级别清理（受控容器内）兜底，避免依赖无法读取的 environ/fd；若无法可靠验证进程，应返回错误并保留会话/任务状态，不要删除目录或声明清理成功。补充无 SYS_PTRACE、无 cgroup 环境的回归测试。

---

## 二、已核查但未发现新问题的部分

- `internal/auth`：用户名/密码校验、bcrypt 哈希、随机 token、Bearer 解析、常量时间比较逻辑未发现新问题。
- `internal/perm`：权限位定义、工具权限映射、未授予权限默认拒绝逻辑完整。
- `internal/iputil`：可信代理 CIDR 解析、`X-Forwarded-For` 从右向左提取、超长/非法链 fail-closed 逻辑合理。
- `internal/httpapi/middleware.go`：CSRF 双提交、Origin 校验、响应期限、日志路径脱敏逻辑未发现新的确定性绕过。
- `internal/httpapi/handlers_auth.go`、`handlers_account.go`、`handlers_keys.go`：首个管理员初始化 token/回环限制、注册/登录限流、密码变更撤销会话/Key、Key 权限管理员限制、Key 旋转/禁用/删除的流取消逻辑未发现新的高置信度缺陷。
- `internal/httpapi/handlers_admin.go`：`withAdmin`、最后管理员保护、用户密码重置/删除清理（除 P2-6 外）、设置与网络切换回滚基本逻辑、审计分页未发现新的权限绕过。
- `internal/mcp/server.go`、`legacy.go`、`tools.go`：Key hash 重读、Shutdown 取消、legacy session 所有权绑定、子路径拒绝、工具审计脱敏、文件/执行并发限制、资源重置管理员限制主体成立；未发现除上述 P1-3/P2-1 之外的新高置信度缺陷。
- `internal/sandbox/secure.go`、`files.go`、`archive.go`、`search.go`、`mounts.go`、`path_linux.go` 的主路径：`os.Root`/`openat2` 越界与嵌套挂载检查、符号链接拒绝、归档/搜索/读取上限、目标文件特殊文件拒绝逻辑较完整，除 P1-2/P1-3/P2-5 等已列问题外未发现确定性路径逃逸。
- `internal/sandbox/manager.go` 的 Docker 容器绑定、Reset 正常路径、镜像检查、network 切换等主体逻辑成立；`local.go` 的 UID 降权、目录准备、cgroup 清理主体逻辑成立，除已列问题外未发现新的确定性越权。
- `web/app.js`、`web/index.html`：输出转义、CSRF 重试、任务轮询重新布防、权限过滤渲染、密钥明文一次性展示、登录/注册文案未见新的高风险问题。
- `deploy/entrypoint.sh`、`deploy/install.sh`、`deploy/docker-compose.yml`、Dockerfile、镜像 Dockerfile、CI workflow、Renovate/Dependabot 配置：未发现新的可直接导致默认部署失败的问题；基础镜像 digest 固定仍是 Round 23/24 已记录的未完成项，自定义镜像的挂载/依赖问题见 P2-2/P2-3。

## 三、测试缺口与修复优先级

1. 第一批：P1-1（Docker Exec 取消清理失效）、P1-2（前台运行时存储配额绕过）、P1-3（`start.sh` 可写执行/完整 capability）。这三个问题分别影响凭据撤销/Shutdown、宿主机磁盘边界和 Docker capability 隔离。
2. 第二批：P2-1（跨用户配额污染）、P2-2（自定义镜像额外挂载）、P2-3（无 python3/hardening 降级）、P2-4（长命令阻塞 Reset/Network）、P2-5（工作区目录权限被改写）。
3. 第三批：P2-6/P2-7（删除用户残留、重新开启访问恢复旧链接）以及 P3 各项。
4. 建议新增的测试：
   - 在只授予默认容器 capability（无 `CAP_SYS_PTRACE`）的环境下，取消包含 `exec env -i setsid sleep`、`prctl(PR_SET_DUMPABLE,0)` 的 Docker Exec，断言 supervisor 及后代全部消失；
   - 无 running job 时通过 `Exec`/`ExecSession` 写 `jobs`/`sessions` 超限文件，断言配额检查、失败状态和磁盘文件回收；
   - 在 `ExecSession` 写 `start.sh` 与 `ensureSessionShell` 之间竞态替换脚本，断言不执行非控制内容且执行进程无额外 capability；
   - 用户 A 写用户 B 已知 job ID 文件、全局超限时对 B 任务/会话的隔离性测试；
   - 自定义镜像声明额外 `VOLUME`/嵌套挂载时创建失败或挂载被拒绝；
   - 无 `python3`、缺少 `CAP_KILL`/`CAP_SETUID`、`setuid` 失败场景的 fail-closed 测试；
   - 长时间 `Exec`/`ExecSession`/慢上传期间调用带短超时 Reset/Network，断言及时取消/返回且不持锁阻塞；
   - `mkdirAllBeneath` 对 0700/0555/1777 目录和内部符号链接模式保持测试；
   - `DeleteUserJobs` 文件删除失败注入、并发 Reset 残留测试；
   - 临时访问关闭后重新开启对旧签名链接的撤销测试；
   - `EditFile` 特殊权限位、`Reset` rollback 失败、`AT_DB_PATH` 中间符号链接、`session_owners` 孤立行清理测试。

## 四、遗留说明

- 本轮仅新增本报告，生产代码与测试文件未修改。
- README 已明确声明共享工作区/运行时模型、拥有 `exec` 权限可读取运行时状态、已启动后台任务不随改密/登出终止；本报告未重复把这些已声明设计取舍列为越权缺陷。上述 P1-2/P2-1 涉及代码中明确设置的存储配额与按用户任务/会话所有权被绕过或跨用户污染，属于实现缺陷。
- 基础镜像 digest 固定仍是 Round 23/24 已记录但未完成的事项；本轮验证只证明当前工作区测试与构建通过，不包含 Docker daemon 集成测试和真实浏览器测试。

---

## 处理记录（2026-12-17）

本轮报告中的 3 个 P1、7 个 P2、6 个 P3 问题均已处理，并补充了回归测试和可选的 Docker 集成测试。

### P1
- **P1-1**：`execSubreaperScript` 将一次性 exec token 放入 supervisor argv，命令环境清理逻辑不再依赖环境变量才能定位 supervisor；`execKillTokenScript` 同时扫描 `/proc/<pid>/cmdline` 和 environ，按 PPID 构造完整后代树后发送 TERM/KILL 并验证退出；`killContainerExec` 使用 `ContainerExecInspect` 获取 PID 提示，最多重试 3 次，检查退出码/输出并向上返回或记录清理失败；`Exec`/`execRaw` 的 attach、取消、inspect 和超时早退路径统一处理清理错误。Docker 集成测试覆盖 `env -i setsid` 逃逸后代在取消后消失。
- **P1-2**：`Exec`、`ExecSession` 退出路径统一执行 workspace、session 和 jobs 配额检查；`enforceJobsStorageQuota` 会清理伪名/不匹配 inode 文件、回收超限任务文件并在发现超限时返回 `ErrQuotaExceeded`；周期性 `enforceRuntimeStorageQuota` 无条件检查 jobs，session 超限先回收无效文件和截断 session 输出，再按需关闭最大的 live session；`ExecSession` 超限后会移除旧 session 目录，下一次调用可重新创建 shell。
- **P1-3**：`ExecSession` 不再把控制脚本写入沙箱可写的 `sessions/<id>/start.sh`；`sessionScript` 直接作为 `execRawWithCgroup` 的 argv 传入，沙箱无法替换执行内容；会话 shell supervisor 强制启用 hardening，镜像缺少 `python3` 或 hardening 失败时 fail-closed。新增本地与 Docker 回归测试验证预置恶意 `start.sh` 不会执行。

### P2
- **P2-1**：新增 `job_runtime_files` 表记录每个 job 控制文件的 dev/ino；`jobsStorageUsage` 仅在同名文件 inode 与记录匹配时归因到 job，伪造文件名/替换文件计入 unattributed；`finalizeJob` 只按该 job 自身超限文件失败，不再因全局超限终止无辜任务；周期性任务清理不再以 running job 存在为前提；session 超限按 session 目录统计并先回收文件，只对自身超限或仍无法满足预算的会话做定向处理。新增伪造 inode、伪造受害任务文件、跨用户 session 隔离测试。
- **P2-2**：`containerMountsError` 精确校验容器 Mounts 必须为预期的三个 RW bind mount（可选 `/tmp` tmpfs），拒绝额外挂载、嵌套挂载、非 bind 和只读挂载；创建容器时清空镜像继承的 `Volumes`，启动后立即 Inspect 校验，并在所有 managed container 删除路径设置 `RemoveVolumes: true`；`checkContainerWorkspaceMounts` 同时检查 workspace、jobs、sessions 的嵌套挂载。新增挂载校验单元测试，Docker 创建路径通过集成测试验证。
- **P2-3**：exec/job/session 三条 Docker 路径移除无 `python3` 的普通 wrapper 回退，统一通过 `AT_SUPERVISOR_REQUIRE_HARDENING=1` 要求 hardening；`_hardening_prepare`、`setuid(0)` 或 capability 调整失败时 supervisor 以 111 退出，`_make_preexec` 失败时 `os._exit(111)` 不执行命令；容器创建阶段执行 `python3` 与 hardening 预检，缺失时拒绝创建容器。新增 fail-closed 和无 python wrapper 测试。
- **P2-4**：`lifecycle` 改为支持 context 的读写锁（`RLockContext`/`LockContext`，写者优先且可被 ctx 取消）；Reset、local Reset、idle reaper 使用可取消等待；`operationContext` 跟踪长 Exec/ExecSession/上传写入，带 deadline 的 Reset/Network 会先取消活跃操作。新增长命令 Reset 超时取消测试，并保留原有“后台写入完成后 Reset 再继续”的语义。
- **P2-5**：`mkdirAllBeneath` 仅在本次 `Mkdirat` 成功创建新目录时执行 `Chmod`，已有目录（含 0700/0555/sticky/setgid）和内部符号链接目标权限不再被重写；新增目录权限保持测试。
- **P2-6**：`DeleteUserJobs` 全程持 `lifecycle.RLock`，复用 `removeJobFilesRoot` 并检查每个文件删除错误；删除失败时保留 DB 任务行和 inode 记录以便重试，完成后验证该用户无剩余 job 行；`handleDeleteUser` 在清理方法无错误时再次检查 `HasUserRuntimeResiduals`，有残留则返回部分失败。新增正常清理测试。
- **P2-7**：新增 `RotateSigningSecret`，`SetAccessPolicy` 与 `/api/settings` 更新访问策略时生成新的 `signing.secret` 并同步刷新内存缓存，旧链接在关闭并重新启用访问后仍因 HMAC 不匹配失效。新增 sandbox 与 HTTP 回归测试。

### P3
- **P3-1**：`EditFile` 读取原文件时保留 `ModeSetuid`/`ModeSetgid`/`ModeSticky`，`writeFileAtomicMeta` 在内容写入后再次恢复完整 `FileMode`，避免写入过程清除特殊位；新增权限保持测试。
- **P3-2**：`db.UpsertSandbox` 的 `ON CONFLICT` 更新 `created_at`，Reset/重建后面板时间刷新；新增 DB 测试。
- **P3-3**：`Reset` 先在旧容器仍存活时提交新 `SandboxMeta`，DB 写入失败时删除新容器并恢复旧容器名称；旧容器删除/`removeManagedExcept` 错误会收集并记录，不再在旧容器已被删除后执行无效回滚，返回组合错误同时保证 canonical 容器与 DB `ContainerID` 一致。
- **P3-4**：`Config.Load` 将 `AT_DB_PATH` 规范化为 canonical 路径后再写入 `cfg.DBPath`，`EnsureDirs` 和数据库打开不再经过符号链接中间组件；新增配置测试。
- **P3-5**：新增 `ListSessionOwnersBefore` 与 `idx_session_owners_updated` 索引，`CleanupOrphanSessions` 会回收更新时间早于阈值且运行时目录已消失、且不在内存 session 表中的 owner 行；新增清理测试。
- **P3-6**：本地进程扫描通过 `/proc/<pid>/stat` 的 PPID 构造匹配进程及其全部后代，不再依赖 root 读取其他 UID 的 environ/fd0 才能清理 `setsid`/清空环境的后代；新增后代树测试。

### 新增测试
- `internal/sandbox/round25_test.go`
- `internal/sandbox/round25_docker_test.go`（默认跳过，设置 `AT_RUN_DOCKER_TESTS=1` 时运行）
- `internal/db/round25_test.go`
- `internal/config/round25_test.go`
- `internal/httpapi/round25_test.go`

### 验证记录
- 静态检查：`gofmt -l .` 无输出；`git diff --check`、`node --check web/app.js`、`sh -n deploy/entrypoint.sh`、`bash -n deploy/install.sh`、`.github/renovate.json`/`.github/govulncheck-allow.json` JSON 解析、`go vet ./...`、`go build ./...` 全部通过。
- 全量 race 测试：`go test -race -count=1 -p 1 ./...` 全部通过（auth 3.716s、config 1.062s、db 8.477s、httpapi 87.921s、iputil 1.014s、mcp 2.679s、perm 1.010s、sandbox 32.438s）。
- Docker 集成测试：`AT_RUN_DOCKER_TESTS=1 go test -count=1 -v -run 'TestDockerExecCancelKillsEscapedDescendant|TestDockerSessionIgnoresWritableStartScript' ./internal/sandbox` 通过（两个测试分别 19.10s、1.18s），验证了容器挂载精确校验、创建阶段 Python/hardening 预检、取消后逃逸后代清理以及恶意 `start.sh` 不执行。
- 本轮未修改基础镜像 digest 固定事项；共享工作区/运行时模型与 local 单租户说明仍与 README 一致。
