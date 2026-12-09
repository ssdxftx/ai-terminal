# 单镜像版本深度审查报告

审查对象：`AT_SANDBOX_RUNTIME=local` 单镜像实现，以及保留的 Docker 运行时分支。

审查方式：

- 代码逐行审查：`Dockerfile`、`deploy/entrypoint.sh`、`deploy/docker-compose.yml`、`internal/config`、`internal/sandbox`、`cmd/server`、HTTP/MCP 暴露面、README 和 Web 面板。
- 实机验证：使用已构建的 `ai-terminal:local-test` 镜像启动 local 模式，通过面板注册、创建密钥、MCP 调用和容器内命令复现关键行为。
- 回归检查：`gofmt -l .`、`git diff --check`、`go build ./...`、`go vet ./...`、`go test -race -count=1 -p 1 ./...` 全部通过。

本轮审查后已按发现修复代码和文档；原始问题描述保留在下方，修复状态见“修复记录”。

## 结论

单镜像 local 模式在功能上可以启动，MCP `exec`、后台任务、持久会话、文件操作和重置接口都能跑通。当前版本适合单租户、可信用户、由平台提供额外隔离和资源配额的环境。

当前版本不适合把不可信用户直接暴露给 local 运行时。local 模式与 Web 控制进程共享 UID、文件系统、网络和进程空间，任何拥有 `exec` 权限的密钥都能读取控制进程环境、读取或修改 SQLite 数据库、读取运行时控制文件并终止服务进程。local 重置也无法终止通过 `setsid`、双 fork 或后台子进程逃逸的命令。

## 修复记录

本轮已完成以下修复：

- C1：单镜像 local 模式改为 root 控制进程 + `sandbox` 命令用户。命令通过 `su-exec` 降权，环境改为白名单；数据库保持 root `0600`，数据目录 `0711`，命令不能读取 `/proc/1/environ`、数据库或服务环境。
- C2：local 重置在 root 控制进程下枚举并终止所有 `sandbox` UID 进程，覆盖 `setsid`、双 fork 和后台子进程；镜像加入 `tini` 作为 PID 1 回收孤儿僵尸进程。
- H1：local `exec` 复用 `AT_OUTPUT_LIMIT` 截断逻辑，并设置 `Truncated`。
- H2：入口脚本使用 `find -xdev` 递归、非跟随符号链接地授权工作区和运行时目录；数据库及 sidecar 保持 root `0600`。
- H3：Compose 为 local 模式增加 `CHOWN`、`FOWNER`、`SETUID`、`SETGID` capability；已验证 `--cap-drop ALL` 加这四个 capability 可以启动。丢弃全部 capability 时仍应使用非 root 启动或 Docker 运行时。
- H4：`CleanupOrphanSessions` 在删除会话目录前调用 `killSession` 终止 shell/keeper。
- M1：`ensureRuntimeDirs` 会校验运行时根目录和子目录，缺失时清除缓存并重建。
- M2：`execRawLocal` 使用独立的 stdout/stderr 缓冲区，消除并发写同一缓冲区。
- M3：local 指标增加 cgroup `usage_usec` 计算的 CPU 百分比和 `/proc/net/dev` 网络计数。
- M4：更新 README 和 Web 面板的 local 安全模型、重置行为、镜像大小、Python 安装方式和任务日志路径。
- L1：健康检查增加 `available` 字段；local 面板改用运行时/沙箱标签，并隐藏无效的离线网络切换。

仍然存在的限制：

- local 模式没有独立 cgroup 或 PID 命名空间，无法提供逐沙箱 CPU/内存/PID 强制限制；需要由平台容器配额兜底。
- 平台强制非 root 启动时，控制进程和命令共享 UID，C1/C2 的隔离与全 UID 清理不成立；这种部署只适合可信用户。
- Docker 模式继续使用独立容器隔离，不受 local 用户拆分影响。

## 关键发现

| 级别 | 编号 | 问题 | 影响 |
| --- | --- | --- | --- |
| Critical | C1 | local 命令继承控制进程完整环境，并且与控制进程同 UID | 密钥、平台凭据、数据库和会话控制面暴露 |
| Critical | C2 | local 重置无法终止逃逸进程 | 重置后进程仍存活，可继续消耗资源或破坏工作区 |
| High | H1 | local `exec` 未应用 `AT_OUTPUT_LIMIT` | 单次 MCP 响应可远大于配置上限，造成内存和传输压力 |
| High | H2 | 入口脚本只递归授权顶层目录，不处理已有子文件 | 升级或挂载已有数据卷时 sandbox 用户无法读写旧文件 |
| High | H3 | local 模式与 `--cap-drop ALL` 不兼容 | Compose 切到 local 或平台默认丢弃 capability 时容器启动失败 |
| High | H4 | 孤儿会话只删文件，不终止进程 | local 无空闲回收，遗留 shell/keeper 进程长期存活 |
| Medium | M1 | `runtimeReady` 缓存导致运行时目录被删除后无法自愈 | 命令或外部操作删除 `/data/runtime` 后，任务、会话、重置持续失败 |
| Medium | M2 | `execRawLocal` 让 stdout/stderr 并发写同一个 `limitedBuffer` | 内部命令同时输出两路时存在数据竞争和输出交错 |
| Medium | M3 | local 指标只返回内存和 PID，CPU/网络恒为 0 | `container_metrics` 的 CPU、网络数据不可用 |
| Medium | M4 | README、Web 面板和工具说明与 local 实际行为不一致 | 用户会误判重置效果、安装方式和资源占用 |
| Low | L1 | 健康检查、状态字段和镜像标签仍以 Docker/容器语义展示 local | 监控和面板语义不准确 |

## 详细分析

### C1. local 命令与控制进程共享 UID 和环境，控制面没有隔离

相关代码：

- `internal/sandbox/local.go:18-32`：`localEnv` 复制 `os.Environ()`，只移除 `HOME`、`PWD`、`OLDPWD`。
- `deploy/entrypoint.sh:8-15`：local 模式把整个服务进程降权为 `sandbox` 用户。
- `Dockerfile:41-46`：镜像默认 local，数据目录、运行时目录和数据库都在同一用户下。
- `internal/sandbox/local.go:35-47`：命令以同一 UID 启动，工作目录为工作区。

实机验证：

- 通过 MCP `exec` 执行 `env`，返回了 `CANARY_SECRET`、`AT_DATA_DIR`、`AT_RUNTIME_DIR`、`AT_SANDBOX_*` 等控制进程环境变量。
- 以 `sandbox` 用户读取 `/proc/1/environ`，仍能读到控制进程环境。即使把 `localEnv` 改成白名单，这条路径仍然存在。
- 以 `sandbox` 用户读取 `/data/ai-terminal.db` 成功，数据库文件所有者和权限为 `1000:1000 0600`。同一 UID 对数据库具备写权限，可以修改用户角色、会话、密钥记录或直接删除数据库。
- 运行时目录 `/data/runtime` 为 `1000:1000 0750`，命令可以修改任务、会话和归档控制文件。

影响：

- 任何拥有 `exec` 权限的密钥都可以读取服务进程环境中的平台密钥、代理配置和其他敏感变量。
- 可以读取并修改 SQLite 数据库，绕过面板权限模型。
- 可以修改运行时控制文件，干扰其他用户的任务和会话。
- 可以直接向控制进程发信号，终止 Web 服务。

这不是可以通过简单过滤环境变量解决的问题。只要命令和控制进程共享 UID，`/proc/<pid>/environ`、数据库文件和控制目录就仍然可访问。要把它变成安全边界，需要让控制进程和命令使用不同 UID，并让数据库、运行时控制文件只对控制进程 UID 可读写，同时给命令单独的工作区和运行时视图。若保持单 UID，则必须把 local 明确定位为“可信用户、非安全隔离”模式。

### C2. local 重置无法终止逃逸进程

相关代码：

- `internal/sandbox/local.go:35-47`：命令使用独立进程组，`cmd.Cancel` 只杀直接子进程的进程组。
- `internal/sandbox/local.go:249-316`：重置只杀 `localProcs` 中记录的 PID、任务 `.pid` 文件和会话 PID 文件。
- `internal/sandbox/local.go:216-247`：`resetLocal` 先杀已知进程，再清理运行时状态。

实机验证：

1. 通过 MCP `exec` 执行 `setsid sh -c 'sleep 60' >/dev/null 2>&1 & echo $!`。
2. 调用面板 `POST /api/sandbox/reset`。
3. 重置后再次执行 `kill -0 <pid>`，进程仍然存活。

同类逃逸方式：

- `sh -c 'sleep 60 &'`：直接子 shell 退出后，后台子进程仍在原进程组中，但重置时已不在 `localProcs` 中。
- `nohup`、双 fork、`setsid`、自行创建新进程组。
- 后台任务脚本内部再次 daemon 化。

影响：

- “重置沙箱”不能恢复干净进程状态。
- 逃逸进程可以继续占用 CPU、内存、网络，继续写工作区，甚至在重置清空工作区后重新写入文件。
- 与 H4 叠加时，local 模式没有空闲回收，逃逸进程可能长期存活。

Docker 模式通过删除容器解决这个问题；local 模式没有 PID 命名空间或独立 cgroup，无法用现有 PID 表覆盖所有逃逸路径。可选修复方向：

- 为 local 命令建立可写的 cgroup v2 子树，重置时写 `cgroup.kill`。
- 使用独立 PID 命名空间和 init 进程。
- 明确文档说明 local 重置只能清理已知进程，不能作为安全边界。

### H1. local `exec` 绕过 `AT_OUTPUT_LIMIT`

相关代码：

- `internal/sandbox/exec.go:148-160`：Docker 分支会把 stdout/stderr 截断到 `cfg.OutputLimit` 并设置 `Truncated`。
- `internal/sandbox/local.go:109-115`：local 分支直接返回 `stdout.String()` 和 `stderr.String()`，只受 `MaxOutputBytes` 限制，没有应用 `OutputLimit`。

实机验证：

- 默认 `AT_OUTPUT_LIMIT=100000`。
- 通过 MCP 执行产生 200000 字节输出的命令，返回文本长度为 200044，且没有 `truncated: true`。

影响：

- MCP 响应可以远大于配置的输出上限，默认情况下可达到 4 MiB 级别。
- 大输出会增加控制进程内存、HTTP 传输和客户端处理压力。
- `run_code` 复用 `Exec`，同样受影响。

建议在 `execLocal` 返回前复用 Docker 分支的截断逻辑，或在公共层统一截断。需要同时覆盖 `stdout`、`stderr` 和 `Truncated` 标记。

### H2. 入口脚本只 chown 顶层目录，不处理已有子文件

相关代码：

- `deploy/entrypoint.sh:8-15`：只对数据目录、工作区目录、运行时目录和数据库文件执行 `chown`，没有 `-R`。

实机验证：

- 在宿主数据卷中预置 root 所有的 `workspace/legacy.txt`（`0600`）。
- 启动镜像后，入口脚本只把 `workspace` 目录改为 sandbox 所有。
- 文件仍然是 `0:0 0600`，sandbox 用户读取时返回 `Permission denied`。

影响：

- 从旧版本升级、从 root 运行的旧数据卷迁移、平台预创建文件时，local 命令无法读写旧文件。
- 数据库文件本身被单独 chown，但数据库父目录、工作区子目录、运行时子目录中的旧文件没有处理。

建议：

- 在入口脚本中对数据目录执行受控的递归 chown，或至少对工作区、运行时和数据库父目录执行 `chown -R`。
- 如果担心大目录启动耗时，可以提供显式迁移开关，并在文档中说明。
- 需要在 `entrypoint.sh` 中处理 `AT_DB_PATH` 的父目录，而不只是数据库文件。

### H3. local 模式与 `cap_drop: ALL` 不兼容

相关代码：

- `deploy/docker-compose.yml:40-41`：Compose 丢弃所有 capability。
- `deploy/entrypoint.sh:11`：root 入口需要 `CAP_CHOWN`。
- `deploy/entrypoint.sh:15`：`su-exec` 需要 `CAP_SETUID`、`CAP_SETGID`。

实机验证：

- 使用 `docker run --cap-drop ALL ... ai-terminal:local-test` 启动，入口脚本输出：
  `chown: changing ownership of '/data': Operation not permitted`，容器退出。

影响：

- Compose 默认使用 docker 运行时，不受影响；但把 `AT_SANDBOX_RUNTIME` 改为 `local` 后会启动失败。
- 部分托管平台默认丢弃 capability，单镜像 local 模式会直接不可用。
- 如果平台以非 root 用户启动，入口脚本会跳过 chown 和 su-exec，此时需要数据卷已经可写；文档只提到 uid 1000，未覆盖任意非 root uid。

建议：

- 为 local 模式提供不依赖 chown/su-exec 的启动方式，例如平台以固定非 root 用户运行，或提供显式 `AT_SKIP_CHOWN=1`。
- 如果保留 root 入口，Compose local 模式需要增加 `CAP_CHOWN`、`CAP_SETUID`、`CAP_SETGID`，或使用单独的 local Compose 文件。
- 在 README 中明确 capability 要求。

### H4. 孤儿会话只删除文件，不终止进程

相关代码：

- `internal/sandbox/session.go:786-835`：`CleanupOrphanSessions` 只删除超过 24 小时的会话目录，不读取 `shell.pid`、`keep.pid` 并杀进程。
- `internal/sandbox/session.go:839-875`：正常关闭会话会调用 `killSession`，但清理路径没有。
- `internal/sandbox/manager.go` 的 idle reaper 对 local 直接返回。

影响：

- 服务重启后，旧会话的 `shell` 和 `keep` 进程仍在运行；如果用户不再恢复该会话，24 小时后目录被删除，但进程继续持有已删除的 FIFO/输出文件。
- local 没有空闲回收，这些进程会长期占用内存、PID 和文件描述符。
- 会话目录删除后，后续 `killSession` 无法再通过 PID 文件找到它们。

建议在删除会话目录前，读取 PID 文件并调用 local 的进程组终止逻辑；Docker 模式下也应确保容器生命周期能覆盖，或在清理前调用 `killSession`。

### M1. `runtimeReady` 缓存导致运行时目录被删除后无法自愈

相关代码：

- `internal/sandbox/secure.go:44-47`：`ensureRuntimeDirs` 只要 `runtimeReady` 为 true 就直接返回。
- `internal/sandbox/local.go:18-47`：local 命令与控制进程同 UID，可以删除 `/data/runtime`。

影响：

- 命令执行 `rm -rf /data/runtime` 后，`ensureRuntimeDirs` 不会重新创建。
- 后续 `openRuntimeRoot` 失败，任务、会话、归档、重置都会持续报错，直到进程重启。
- 同样的问题也存在于 Docker 模式，但 local 模式让命令更容易触达运行时目录。

建议：

- 每次打开运行时根目录前验证根目录和必要子目录存在，或移除永久缓存。
- 至少在 `openRuntimeRoot` 失败时清除 `runtimeReady` 并重试一次。

### M2. `execRawLocal` 并发写同一个缓冲区

相关代码：

- `internal/sandbox/local.go:132-135`：`cmd.Stdout = &buf` 和 `cmd.Stderr = &buf` 指向同一个 `limitedBuffer`。
- `internal/sandbox/exec.go` 的 Docker 分支使用单个 `stdcopy.StdCopy` 写同一个缓冲区，写入是串行的。

影响：

- `os/exec` 会为 stdout 和 stderr 启动独立的复制 goroutine，同时写同一个 `bytes.Buffer` 会触发数据竞争，也可能造成输出交错。
- 当前 `execRawLocal` 的调用者主要执行短内部脚本，触发概率低；但这是明确的并发安全问题。

建议使用两个缓冲区后合并，或给 `limitedBuffer` 增加互斥锁，或使用单 goroutine 管道读取。

### M3. local 指标不完整

相关代码：

- `internal/sandbox/local.go:318-340`：只读取 `memory.current`、`memory.max`、`pids.current`，没有 CPU 和网络。
- `internal/mcp/tools.go:511-523`：`container_metrics` 仍然输出 CPU、network_rx、network_tx。

影响：

- local 模式下 `cpu_percent`、`network_rx`、`network_tx` 恒为 0，用户会误以为沙箱没有 CPU 或网络活动。
- 如果 cgroup 文件不存在，`MemUsage` 可能为 0；`MemLimit` 会回退到 `AT_SANDBOX_MEMORY`，即使实际没有该限制。

建议读取 cgroup `cpu.stat` 计算 CPU 增量，读取 `/proc/net/dev` 或容器网络计数；如果无法提供，明确返回“不可用”而不是 0，并在 UI 和工具说明中标注 local 限制。

### M4. 文档和 UI 与 local 实际行为不一致

已确认的问题：

1. README `README.md:306` 写“应用镜像约 24 MB”，实际单镜像约 206 MB。`docker images` 显示 `ai-terminal:local-test` 为 206 MB。
2. README `README.md:333` 写 local 可以使用 `pip --user`。实机验证 Alpine 3.20 + Python 3.12 的 pip 返回 `externally-managed-environment`，`pip install --user six` 失败；`python3 -m venv` 或 `--break-system-packages` 才可用。
3. README `README.md:292` 写 local 重置会终止该实例启动的进程。实机验证 `setsid` 启动的进程在重置后仍然存活。
4. `web/app.js:422` 写“重置沙箱即可恢复初始状态”。local 重置不会删除已安装软件、不会恢复根文件系统，也不会清空工作区，除非勾选 wipe。
5. `web/app.js:520` 的重置确认文案写“删除并重建容器，容器内安装的软件会丢失”。local 模式没有容器重建，安装的软件也不会丢失。
6. `web/app.js:823` 写任务日志位于 `/run/ai-terminal/jobs`。local 模式实际路径是 `/data/runtime/jobs`。
7. `web/app.js:438-458` 仍以“镜像”“容器”展示 local 状态，容易让用户误以为存在独立容器。
8. local 面板仍提供“离线 none”网络选项，但 `SetNetwork("none")` 在 local 模式返回错误，用户点击后只会看到失败提示。

建议统一文案：

- 把 local 描述为“应用容器内共享进程沙箱”，明确它不提供独立容器边界。
- 重置说明改为“清理已知进程、任务、会话和运行时状态；不保证清理逃逸进程，不恢复根文件系统”。
- 安装说明改为 venv 或 `--break-system-packages`。
- 镜像大小按单镜像实际值更新。
- local 模式隐藏或禁用离线网络选项。

### L1. 低优先级问题

- `internal/httpapi/server.go:320` 的健康检查仍使用 `docker` 字段表示 `Available()`；local 模式返回 `docker:true`，字段语义不准确。建议增加 `available`，保留 `docker` 兼容。
- `internal/sandbox/local.go:196-213` 的 `localStatus` 无条件返回 `running`，即使数据库记录缺失或工作区不可写。
- `internal/sandbox/local.go:318-340` 的 `localStats` 忽略 `ctx`，并回退到配置内存值，可能展示不存在的限制。
- `cmd/server/main.go` 对 root 运行 local 只记录警告，不拒绝启动；直接运行二进制时命令会以 root 执行。
- `.dockerignore` 没有排除 `.monkeycode`，构建上下文会包含项目记忆和审查文档；最终镜像不受影响，但构建缓存和上下文会变大。
- `internal/config/config.go` 对 local 模式仍拒绝包含 `:` 或 `,` 的路径，虽然 local 不使用 Docker bind 语法。
- 单镜像 README 示例设置 `AT_PUBLIC_URL=https://...`，但没有说明如果实际通过明文 HTTP 访问，需要 `AT_SECURE_COOKIES=false`，否则面板登录可能失败。

## Docker 运行时回归检查

Docker 分支的主要分派点已检查：

- `internal/sandbox/manager.go`：`ensure`、`Status`、`Reset`、`ApplyNetwork`、`SetNetwork`、`reapIdle`、`ImageExists` 都有 local 分支，Docker 路径保持原逻辑。
- `internal/sandbox/exec.go`：Docker `Exec` 和 `execRaw` 路径未改变，local 分支独立。
- `internal/sandbox/jobs.go`、`session.go`、`code.go`：统一使用 `runtimeExecDir()`，Docker 仍映射 `/run/ai-terminal`。
- `deploy/docker-compose.yml` 显式设置 `AT_SANDBOX_RUNTIME=docker`，默认部署方式未改变。
- 单镜像 Docker 模式启动路径可用；本轮未重新跑完整 Docker MCP 冒烟，但编译、单元测试和既有 Docker 测试通过。

## 验证记录

已执行并通过：

```bash
gofmt -l .
git diff --check
go build ./...
go vet ./...
go test -race -count=1 -p 1 ./...
```

已实机验证：

- local 镜像 `/healthz` 正常。
- 注册、创建密钥、MCP `exec` 正常。
- local 后台任务 `exec_background` 和 `job_status` 正常。
- local 持久会话 `exec(session_id)` 和 `session_close` 正常。
- local 环境变量泄漏可复现。
- local `AT_OUTPUT_LIMIT` 绕过可复现。
- local `setsid` 进程在重置后存活可复现。
- `--cap-drop ALL` 启动失败可复现。
- 非递归 chown 导致旧文件不可读可复现。
- sandbox 用户读取 SQLite 数据库可复现。
- sandbox 用户读取 `/proc/1/environ` 可复现。
- `pip install --user` 被 PEP 668 拒绝，venv 和 `--break-system-packages` 可用。

## 建议修复顺序

1. 明确 local 安全定位：如果只面向可信用户，把 C1/C2 写进 README、面板和启动警告；如果要面向多用户，改用独立控制进程 UID 或 Docker 运行时。
2. 修复 H1 输出上限，这是低风险、可直接修复的功能缺陷。
3. 修复 H2 递归授权和 H3 capability 兼容，保证单镜像在真实数据卷和托管平台可启动。
4. 修复 C2/H4 的进程清理：优先使用 cgroup v2 或独立 PID 命名空间；否则明确重置不保证清理逃逸进程。
5. 修复 M1/M2，避免用户命令破坏控制面后无法恢复，并消除内部输出竞争。
6. 更新 M3/M4 的指标、文案和安装说明。
7. 增加集成测试：local 环境隔离、输出上限、重置逃逸进程、入口脚本 chown、cap-drop 启动、孤儿会话进程清理。

## 总体评价

单镜像 local 运行时的功能完成度较高，Docker 分支保持兼容，代码结构和测试基础良好。修复后默认镜像通过 root 控制进程保护数据库和环境，命令降权到 `sandbox`，重置可以清理全部 `sandbox` UID 进程，输出上限、入口授权、孤儿会话清理和指标也已补齐。平台强制非 root 启动时仍会退化为共享 UID，这种部署只能面向可信用户；多租户场景应继续使用 Docker 运行时或每用户独立实例。
