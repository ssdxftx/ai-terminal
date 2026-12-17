# 代码审查报告 Round 13

- 审查日期：2026-12-12
- 审查对象：`/workspace`，HEAD `a30254c`
- 审查范围：全部 Go 源码、测试、Web 面板、部署脚本、Dockerfile、Compose、CI、README
- 审查方式：逐文件阅读、静态检查、race 测试、漏洞扫描
- 本轮是否修改代码：否

## 结论

本轮发现 1 个 P0、1 个 P1、5 个 P2、21 个 P3。

P0 是构建工具链问题。当前 Go 1.26.0 标准库包含多个 `os.Root` 逃逸漏洞，而本项目的工作区隔离完全依赖 `os.Root`。P1 是 `preview_site` 子路径绕过挂载边界。P2 集中在运行时目录自愈、local 目录 chown、孤儿会话清理、归档遍历和 entrypoint 挂载检测。P3 主要是资源上限、会话绑定、任务存储、文档和依赖维护。

## P0

### P0-1 Go 1.26.0 工具链含 `os.Root` 逃逸漏洞，沙箱边界不可信

位置：

- `go.mod:3`：`go 1.26.0`
- `Dockerfile:1`：`FROM golang:1.26-alpine`
- `.github/workflows/ci.yml:17`：`go-version-file: go.mod`
- 受影响代码：
  - `internal/sandbox/secure.go:287`
  - `internal/sandbox/secure.go:385`
  - `internal/sandbox/secure.go:446`
  - `internal/sandbox/secure.go:485`
  - `internal/sandbox/files.go:241`
  - `internal/sandbox/files.go:482-484`
  - `internal/sandbox/session.go:801`
  - `internal/sandbox/session.go:962`

`govulncheck` 实测结果：当前代码受 37 个漏洞影响，命令退出码 3。关键漏洞包括：

- `GO-2026-4970`：`os.Root` 通过符号链接加尾斜杠逃逸，修复于 Go 1.26.5。
- `GO-2026-4602`：`FileInfo` 可以逃逸 `os.Root`，修复于 Go 1.26.1。
- `GO-2026-4864`：Linux 下 `Root.Chmod` 存在 TOCTOU 根目录逃逸，修复于 Go 1.26.2。
- `GO-2026-6604`：Windows 下 `Root.Mkdir(All)` 可跟随 junction 逃逸，修复于 Go 1.26.9。
- 另有 `net/http`、`crypto/tls`、`crypto/x509`、`net/url`、`net/textproto` 等标准库漏洞，最高需要 Go 1.26.12。

影响：

工作区路径解析、文件读写、删除、归档、会话文件和运行时目录都依赖 `os.Root`。使用 Go 1.26.0 构建时，攻击者可以利用符号链接、尾斜杠或 chmod 竞态绕过工作区根目录，读取或修改宿主文件。这个问题的优先级高于普通业务漏洞。

修复建议：

1. 将构建工具链升级到 Go 1.26.12 或更新补丁版本。
2. 在 `go.mod` 增加 `toolchain go1.26.12`，避免 CI 按 `go 1.26.0` 安装旧工具链。
3. CI 显式使用 `go-version: '1.26.12'`，并保留 `govulncheck` 门禁。
4. Dockerfile 使用固定补丁版本，例如 `golang:1.26.12-alpine`，不要依赖浮动的 `1.26-alpine`。
5. 升级后重新运行 `govulncheck`，确认标准库漏洞清零。

补充：

`github.com/docker/docker@v28.5.2+incompatible` 存在 `GO-2026-7067`，当前无修复版本。该漏洞涉及 Swarm overlay 加密网络，项目未使用 Swarm，但需要持续跟踪 Docker 模块更新。

## P1

### P1-1 `preview_site` 只检查站点根目录，子路径仍可穿透嵌套挂载

位置：

- `internal/httpapi/handlers_transfer.go:328`：`OpenDirRoot(rel)` 只检查站点根目录。
- `internal/httpapi/handlers_transfer.go:340`：`root.Lstat(clean)` 直接检查子路径。
- `internal/httpapi/handlers_transfer.go:344`：`sandbox.OpenRegularFile(root, clean)` 直接打开子路径。
- `internal/sandbox/secure.go:305-307`：`OpenRegularFile` 只做 `Lstat` 和 `O_NOFOLLOW`，不读取 mountinfo。
- `internal/sandbox/secure.go:362-386`：`OpenDirRoot` 只对传入的 `rel` 调用 `ensureMountBoundary`。
- `internal/sandbox/files.go:71-81`：`ensureMountBoundary` 只检查目标路径本身。

触发条件：

站点根目录是普通目录，目录内部存在嵌套 bind mount，或存在指向该 mount 的中间符号链接。攻击者请求：

```text
/preview-site/<token>/<mount>/<file>
```

`clean` 路径会直接通过 `os.Root` 打开，没有挂载边界检查。

影响：

`preview_site` 可以读取嵌套挂载中的宿主文件。若 `preview_site` 的路径为 `.`，整个工作区根目录作为站点根，任何子挂载都可被读取。这与 Round 12 P1-1 属于同一类边界问题。`fs_read`、`download_url`、`preview_url` 等入口已有检查，`preview_site` 子路径遗漏。

修复建议：

1. 在打开 `clean` 前，对工作区相对路径 `path.Join(rel, clean)` 执行挂载边界检查。
2. 更简单的做法是改用 `mgr.Open(path.Join(rel, clean))`，复用 `normalizeRel`、`ensureMountBoundary` 和 `openRegularFile` 的完整检查。
3. 对目录补 `index.html` 的分支也要执行同一检查。
4. 增加回归测试：站点目录内包含嵌套挂载时，根路径和子路径都必须拒绝；测试需要挂载能力或可注入的 mount 集合。

## P2

### P2-1 运行时子目录被替换为符号链接或文件后，`Ensure` 和 `Reset` 都无法自愈

位置：

- `internal/sandbox/secure.go:80-139`：`ensureRuntimeDirs` 的快速路径和完整路径。
- `internal/sandbox/secure.go:124`：`root.MkdirAll(item.name, ...)`。
- `internal/sandbox/secure.go:127-133`：发现子目录是符号链接时直接返回错误。
- `internal/sandbox/manager.go:496-502`：`Ensure` 在创建容器前调用 `ensureRuntimeDirs`。
- `internal/sandbox/manager.go:871-875`：`Reset` 在销毁旧容器前调用 `ensureRuntimeDirs`。
- `internal/sandbox/manager.go:213-218`：`openRuntimeRoot` 也依赖 `ensureRuntimeDirs`。

触发条件：

local 模式下 `runtime` 根目录为 `root:sandbox 0770`，`jobs`、`sessions`、`transfers`、`tmp` 为组可写。拥有 exec 权限的 sandbox 用户可以把 `jobs` 重命名为其他名字，再创建 `jobs -> /workspace` 符号链接，或把 `jobs` 替换为普通文件。

影响：

`ensureRuntimeDirs` 会返回错误；`Ensure`、`Reset`、`openRuntimeRoot` 全部失败。`Reset` 在 `resetRuntimeState` 之前就调用 `ensureRuntimeDirs`，因此无法通过重置修复。服务面板仍可访问，但所有任务、会话、归档和命令操作失败，形成持久 DoS。

修复建议：

1. 在 `ensureRuntimeDirs` 的完整路径中，对类型错误的子目录执行受 `os.Root` 保护的 `RemoveAll`，然后重新创建。
2. `Reset` 在 `ensureRuntimeDirs` 失败时，允许先清理 `jobs`、`sessions`、`transfers`、`tmp` 的非法类型，再重试。
3. 快速路径同时校验子目录类型、权限和属主。
4. 增加回归测试：将 `jobs`、`sessions` 分别替换为符号链接和普通文件，`Ensure` 与 `Reset` 都应恢复。

### P2-2 `prepareLocalDirs` 在 mountinfo 不可读时 fail-open，可能递归 chown 嵌套挂载

位置：

- `internal/sandbox/local.go:371-446`：`prepareLocalDirs`。
- `internal/sandbox/local.go:389`：`mounts := mountPoints()`。
- `internal/sandbox/local.go:395`：只对精确挂载点执行跳过。
- `internal/sandbox/local.go:431-436`：`os.Lchown` 和 `os.Chmod`。
- `internal/sandbox/mounts.go:16-19`：`mountPoints` 忽略 `mountPointsChecked` 的错误，返回空 map。

触发条件：

local 模式以 root 启动，未设置 `AT_LOCAL_PREPARED=1`，工作区或运行时目录内存在同设备 bind mount，同时 `/proc/self/mountinfo` 不可读。

影响：

`sameDevice` 对同设备 bind mount 返回 true，`isMountPoint` 因 mount 集合为空返回 false，随后对嵌套挂载内的宿主文件执行递归 `Lchown` 和目录 `Chmod`。这是破坏性操作，且与 Round 12 P3-2 的 fail-closed 原则冲突。

修复建议：

1. `prepareLocalDirs` 改用 `mountPointsChecked`，读取失败直接返回错误。
2. 或读取失败时跳过整个准备工作，由 entrypoint 完成权限准备。
3. 增加可注入的 mount 读取接口，测试 mountinfo 不可读时不会执行 chown。

### P2-3 `CleanupOrphanSessions` 可被大量伪造会话目录放大为长时间 `sessInitMu` 阻塞

位置：

- `internal/sandbox/session.go:946-1023`：`CleanupOrphanSessions`。
- `internal/sandbox/session.go:955-956`：持有 `sessInitMu`。
- `internal/sandbox/session.go:1001-1010`：读取 generation，调用 `sessionProcessAlive` 和 `killSession`。
- `internal/sandbox/session.go:906-940`：`sessionProcessAlive` 每次执行一个容器内 shell。
- `internal/sandbox/session.go:1135-1175`：`killSession` 每个 pid 文件再执行一个容器内 shell。

触发条件：

sandbox 用户直接在 `runtime/sessions` 下创建大量合法命名目录，写入带非空 generation 的 `shell.pid`，并把目录 mtime 设为超过 24 小时。`CleanupOrphanSessions` 扫描上限是 100000，每个目录最多触发两次容器 exec。

影响：

清理过程持有 `sessInitMu`，`sessionState` 创建新会话会被阻塞。攻击者可以用 10 万个目录把一次清理拖到几分钟甚至更久，期间所有新会话不可用。

修复建议：

1. 单次清理批量读取 `/proc` 或一次性执行脚本，避免每个目录一次 exec。
2. 对 `sessionProcessAlive` 的探测次数设置独立上限。
3. 每处理一批目录释放一次 `sessInitMu`，或把进程探测移出锁。
4. 对伪造 generation 的目录增加更严格的校验，例如只接受最近创建的 `shell.pid`。

### P2-4 目录归档对符号链接和特殊文件没有条目上限，可被海量符号链接拖死

位置：

- `internal/sandbox/archive.go:145-199`：`archiveDir` 的 `fs.WalkDir`。
- `internal/sandbox/archive.go:161-166`：符号链接和非普通文件直接 `return nil`。
- `internal/sandbox/archive.go:167`：`maxArchiveFiles` 只统计被纳入归档的条目。
- `internal/sandbox/archive.go:191`：`maxArchiveBytes` 也只统计被纳入的条目。

触发条件：

拥有 fs_write 或 exec 权限的用户在目录中创建大量符号链接、FIFO 或其他特殊文件，然后调用 `download_url` 对该目录打包。

影响：

`fs.WalkDir` 会遍历全部条目，但 `entries` 计数不增加，`maxArchiveFiles` 和 `maxArchiveBytes` 都无法阻止遍历。控制进程会消耗大量 CPU 和 I/O，形成 DoS。

修复建议：

1. 在判断文件类型前先增加总条目计数，并设置 `maxArchiveEntries`。
2. 对目录遍历增加上下文取消检查和总时间上限。
3. 符号链接和特殊文件也计入条目预算。
4. 增加海量符号链接目录的回归测试。

### P2-5 entrypoint 的嵌套挂载检测无法处理 mountinfo 转义路径

位置：

- `deploy/entrypoint.sh:18-25`：`check_nested_mounts`。
- `deploy/entrypoint.sh:22`：`awk` 直接比较 mountinfo 第 5 列。
- `deploy/entrypoint.sh:38-76`：`safe_path` 允许路径包含空格、制表符等字符。
- `deploy/entrypoint.sh:100-101`：local 模式调用 `check_nested_mounts`。

触发条件：

`AT_SANDBOX_WORKSPACE` 或 `AT_RUNTIME_DIR` 包含空格、制表符或反斜杠，并且目录内存在嵌套 bind mount。

影响：

mountinfo 会把空格转义为 `\040`，把制表符转义为 `\011`，把反斜杠转义为 `\134`。`awk` 用未转义的路径比较，匹配失败，随后 `find -xdev` 会进入同设备嵌套挂载并执行 `chown`、`chmod`，修改宿主数据。

修复建议：

1. 在 `awk` 中先对 `$5` 做 `\040`、`\011`、`\012`、`\134` 反转义。
2. 或直接拒绝包含空白字符、反斜杠的 `AT_DATA_DIR`、`AT_SANDBOX_WORKSPACE`、`AT_RUNTIME_DIR`。
3. 使用 `findmnt -R -n -o TARGET` 等方式读取已解析的挂载目标。
4. 增加路径含空格的 entrypoint 测试。

## P3

### P3-1 `mcpAuthLimiter` 按 token 分桶，单个 IP 可以无限轮换无效 token

位置：

- `internal/httpapi/server.go:568-580`
- `internal/httpapi/ratelimit.go:65-97`

限流键包含 `clientIP` 和 token hash 前 16 位。攻击者从同一 IP 发送大量不同 token，每个 token 获得独立 30 次/分钟配额，数据库查询和 map 条目可持续增长。建议增加按 IP 的独立桶，或同时限制 IP 总失败次数。

### P3-2 `bindMCPSession` 失败时 writer 仍标记为已绑定

位置：

- `internal/httpapi/server.go:654-696`
- `internal/httpapi/server.go:735-740`
- `internal/httpapi/server.go:754-756`

当全局、每 key 或每 user 的绑定表满时，`bindMCPSession` 直接返回，没有返回失败；`mcpSessionWriter` 仍然设置 `bound=true`。客户端拿到的 session id 没有被登记，下一次请求会得到 404。建议让 `bindMCPSession` 返回 bool，失败时返回 429/503 或拒绝该流。

### P3-3 `sessionScript` 的 `kill_stale` 不校验进程身份

位置：

- `internal/sandbox/session.go:765-772`

`pid_alive` 会检查 generation、cmdline 和 fd0，但 `kill_stale` 只读取 pid 后直接 `kill -KILL -$p`。sandbox 用户可写 `shell.pid` 和 `keep.pid`，如果写入其他进程 pid 并带上可读的 generation，下一次启动会误杀同 UID 进程；Docker 模式下命令为 root，影响范围更大。建议复用 `killSession` 的 cmdline/fd0 校验。

### P3-4 任务存储统计和清理存在多个缺口

位置：

- `internal/sandbox/jobs.go:176-215`：非法条目在 `entries++` 之前被删除，不占用 `maxRuntimeScanEntries`。
- `internal/sandbox/jobs.go:305-329`：`jobsStorageUsageForUser` 遍历用户全部历史 job。
- `internal/db/jobs.go:261-276`：`ListJobIDsForUser` 没有上限。
- `internal/sandbox/jobs.go:855-888`：清理只遍历数据库中的 job 行。
- `internal/sandbox/jobs.go:927-931`：失败路径的 `removeJobFiles` 只是 best-effort。

影响：

1. 攻击者可以创建大量非法目录，绕过扫描条目上限。
2. 已完成任务历史在 7 天清理窗口内无上限，新任务启动会做 O(history) 的文件 stat。
3. 删除数据库行后遗留的合法文件名文件没有数据库行可清理，持续占用存储配额。

建议：

1. 统计所有条目，不只统计合法文件。
2. 限制每个用户的历史任务数量。
3. 清理无数据库行的孤儿 job 文件。
4. 失败路径改为可重试的删除。

### P3-5 `ensureRuntimeDirs` 快速路径不修复子目录权限和属主

位置：

- `internal/sandbox/secure.go:82-95`

快速路径只检查子目录存在、是目录且不是符号链接，随后直接返回。`prepareRuntimeSubdir` 的 chown/chmod 只会在完整路径执行。运行时目录权限被外部修改后，命令可能无法写 jobs/sessions，直到 `runtimeReady` 被重置。建议快速路径同时校验 mode、setgid 和 local 模式下的属主。

### P3-6 `ensureLocal` 不修正从 Docker 模式遗留的 container_id

位置：

- `internal/sandbox/local.go:339-349`

`ensureLocal` 只检查 `meta.ContainerID` 非空，然后 `markRunning`。从 Docker 模式切换到 local 模式且未重置时，数据库里仍是 Docker container ID，面板会显示错误容器 ID。建议 local 模式把 `ContainerID` 规范化为 `localID`。

### P3-7 `Status` 把所有 Docker inspect 错误都报告为 absent

位置：

- `internal/sandbox/manager.go:842-846`

`ContainerInspect` 的权限错误、连接错误、临时错误都会让状态变成 `absent`，并且不设置 `DockerError`。建议区分 `errdefs.IsNotFound` 和其他错误，后者返回 degraded/error 状态。

### P3-8 `preview_site` 子目录没有尾斜杠重定向，相对资源路径会错位

位置：

- `internal/httpapi/handlers_transfer.go:335-343`

请求 `/preview-site/<token>/subdir` 时，如果 `subdir` 是目录，代码直接补 `index.html` 返回，但浏览器地址仍是没有尾斜杠的 `/subdir`。HTML 中的相对 CSS/JS 会解析到上一级路径。建议在 `info.IsDir()` 且 `rest` 不以 `/` 结尾时 302 到 `/subdir/`。

### P3-9 非管理员界面仍显示 `container_reset` 权限和 local 网络切换

位置：

- `internal/httpapi/handlers_auth.go:299-301`：返回全部权限定义。
- `internal/perm/perm.go:29-39`：包含 `container_reset`。
- `web/app.js:601-609`：非管理员也渲染全部权限复选框。
- `web/app.js:1125-1128`：local 模式设置页仍显示 bridge/none 网络选择。

影响：

非管理员勾选 `container_reset` 创建密钥会得到 403；local 模式选择 none 会得到 502。建议后端按角色过滤权限定义，前端在 local 模式隐藏网络切换。

### P3-10 登录和注册首次 POST 需要先获取 CSRF cookie

位置：

- `internal/httpapi/middleware.go:51-55`
- `web/app.js:181-190`

`csrf` 对所有 `/api/` 的 POST 校验 `X-CSRF-Token`。首次直接 POST `/api/login` 或 `/api/register` 时没有 cookie，也没有 header，会返回 403。浏览器启动时先 GET `/api/me` 才会拿到 cookie。建议给登录/注册增加明确的 token 获取流程，或对这两个端点使用 Origin 校验替代双提交 cookie。

### P3-11 `decodeJSON` 不拒绝尾随 JSON

位置：

- `internal/httpapi/server.go:776-789`

`dec.Decode(v)` 只解析第一个 JSON 值，后面的内容被忽略。建议再调用一次 Decode 并要求 `io.EOF`，拒绝 `{"a":1}{"b":2}` 这类请求。

### P3-12 Docker `execRaw` 在 context 超时后不终止容器内进程

位置：

- `internal/sandbox/exec.go:249-255`

`ctx.Done()` 分支只关闭 attach 流并等待 stdcopy，不杀容器内进程。`jobProcessAlive`、`killJobProcesses`、`sessionProcessAlive` 等 housekeeping 脚本超时后可能继续在容器内运行，重复调用会累积。建议记录 exec pid 或使用容器内 cgroup/进程组终止。

### P3-13 `StartJobReconciler` 的 recover 在循环外，单次 panic 会永久停止 reconciler

位置：

- `internal/sandbox/jobs.go:580-601`

`defer recover` 位于 goroutine 顶层，`RefreshRunningJobs` 内发生 panic 时 goroutine 退出，后续不再 reconcile。建议在每次循环迭代内部 recover，或重启循环。

### P3-14 `killContainerExec` 只校验 pid 是数字，未排除 PID 1

位置：

- `internal/sandbox/exec.go:203-209`

`echo $$ > /tmp/.at-exec-<token>.pid` 的路径在容器内可写，sandbox 进程可以监控并替换内容。若 pid 被改成 1，`kill -KILL -"$p"` 会向进程组 1 发信号。Docker 模式下命令本身已是 root，但这是额外的防御缺口。建议要求 `p > 1`，并校验进程 cmdline。

### P3-15 容器 mountinfo 读取有输出上限，截断时不会失败关闭

位置：

- `internal/sandbox/manager.go:591-605`：`checkContainerWorkspaceMounts`。
- `internal/sandbox/exec.go:238-243`：`execRaw` 使用 `MaxOutputBytes` 限制输出。
- `internal/sandbox/mounts.go:25-45`：`mountPointsChecked` 无大小上限。

影响：

容器内 mountinfo 超过 `MaxOutputBytes` 时，`nestedMountTargets` 只看到截断内容，可能漏掉嵌套挂载。宿主 mountinfo 过大时，控制进程会一次性读入全部内容。建议对 mountinfo 单独设置更高上限，并在截断时返回错误；宿主侧也限制读取大小。

### P3-16 死代码和重复工具函数

位置：

- `internal/sandbox/manager.go:118-129`：`workspaceReady` 字段。
- `internal/sandbox/manager.go:499`：只写不读。
- `internal/sandbox/local.go:380-385`、`internal/sandbox/local.go:440`：`localDirsErr` 只写不读。
- `internal/httpapi/handlers_auth.go:335-344`、`internal/mcp/server.go:426-435`、`internal/sandbox/text.go:6-15`：三份 `truncateUTF8`。

建议删除无用状态，统一 UTF-8 截断实现。

### P3-17 `.gitignore` 的密钥文件模式不完整

位置：

- `.gitignore:107-112`

当前忽略 `**/.env`、`**/.env.local`、`**/.env.*.local`、`*.pem`、`*.key`，没有覆盖 `.env.production`、`.env.staging`、`*.crt`、`*.p12`、`*.pfx`。`.dockerignore:11-18` 已经覆盖这些模式。建议同步到 `.gitignore`，降低误提交密钥的风险。

### P3-18 local 模式只检测 Docker socket，未检测 Podman/containerd/CRI 套接字

位置：

- `cmd/server/main.go:166-204`

`dockerSocketPaths` 只包含 `/var/run/docker.sock`、`/run/docker.sock` 和 `DOCKER_HOST`。如果宿主挂载了 `/run/podman/podman.sock`、`/run/containerd/containerd.sock`、`/var/run/crio/crio.sock`，local 命令仍可能通过它们控制宿主容器。建议扩展检测列表，或提供配置项。

### P3-19 文档与实现不一致

位置：

- `README.md:192` 写 `AT_TRUSTED_PROXIES` 默认“空”，`internal/config/config.go:324` 默认 `127.0.0.0/8,::1/128`；`README.md:348` 又写默认信任回环代理。
- `README.md:361` 写检测“数据目录所在文件系统”的 nosuid，`cmd/server/main.go:103-107` 实际检查 workspace 和 runtime。
- `README.md:439` 写 Go 1.26，建议改为 Go 1.26.12+。

建议统一文档和代码默认值，避免运维误判代理信任和文件系统保护范围。

### P3-20 基础镜像使用浮动 tag，Alpine 3.20 需要确认生命周期

位置：

- `Dockerfile:1`：`golang:1.26-alpine`
- `Dockerfile:9`：`alpine:3.20`
- `images/alpine.Dockerfile:1`：`alpine:3.20`
- `go.mod:6`：`github.com/docker/docker v28.5.2+incompatible`

浮动 tag 无法保证每次构建使用相同的安全补丁；Alpine 3.20 在当前日期需要确认是否仍在支持期。建议固定到具体补丁版本或 digest，并定期重建。

### P3-21 `/healthz` 无认证且每次执行数据库 ping，可被用于数据库 DoS

位置：

- `internal/httpapi/server.go:327`
- `internal/httpapi/server.go:498-505`

`/healthz` 公开访问，每次请求执行 `PingContext`，数据库连接池只有 1 个连接。大量并发健康检查会占用数据库连接并拖慢 API。建议增加简单的内存健康状态、限制并发，或让健康检查使用更轻量的探针。

## 已验证的既有修复

以下 Round 12 修复在代码中仍然有效：

- `fs_read`、`fs_list`、`fs_stat`、`fs_write`、`fs_edit`、`fs_move`、`fs_delete`、`fs_search`、`download_url`、`preview_url` 的挂载边界检查存在。
- 归档遍历会跳过挂载点和符号链接。
- Docker 创建容器后会检查容器内 `/workspace` 嵌套挂载。
- local 工作区和运行时根目录具备删除后自愈。
- local `Exec` 持有 lifecycle 读锁直到 `cmd.Start()` 和 PID 登记完成。
- 登录、注册、修改密码、管理员改密共用 4 槽 bcrypt 信号量。
- `allowRegister` 数据库错误时返回 500。
- 零权限密钥返回 `permission_keys: []`。
- 下载和归档响应设置 `no-store`。
- `mcpSessionWriter` 绑定 session 后设置 `bound`。
- `CleanupOrphanSessions` 有扫描条目上限。
- `statusWriter` 实现 `Flush`，`transferGuard` 使用 defer 释放限流槽。
- `/api/jobs/cleanup`、`/api/settings`、`/api/sandbox/reset` 等端点有延长写 deadline。
- `PATCH /api/keys/{id}` 空 body 返回 400。
- `/api/sandbox/network` 非法模式返回 400。
- `/healthz` 数据库不可用时返回 503。
- local 状态会检查 workspace/runtime/jobs/sessions/transfers/tmp。
- entrypoint 已去掉 `-maxdepth 64`。
- `wipeWorkspace` 每次 wipe 只读取一次 mountinfo。
- `canonicalMountPath` 解析最长存在前缀。
- `hasMountAtOrBelow` 对根路径 `/` 使用单斜杠前缀。

## 验证记录

```text
gofmt -l .
git diff --check
go build ./...
go vet ./...
go test -race -count=1 -p 1 ./...
govulncheck ./...
staticcheck ./...
```

结果：

- `gofmt -l .`：无输出。
- `git diff --check`：通过。
- `go build ./...`：通过。
- `go vet ./...`：通过。
- `go test -race -count=1 -p 1 ./...`：`auth`、`config`、`db`、`httpapi`、`iputil`、`mcp`、`perm`、`sandbox` 全部 `ok`。
- `govulncheck`：退出码 3，报告 37 个漏洞，详见 P0-1。
- `staticcheck ./...`：当前 `staticcheck` 由 Go 1.25 构建，无法分析要求 Go 1.26 的模块，未产生有效结果。
- 工作区状态：仅 `.monkeycode/` 未跟踪，无代码改动。

本轮没有执行真实 `mount`/`umount` 操作。挂载边界相关结论来自代码路径、`os.Root` 语义和 mountinfo 解析逻辑。

## 测试缺口

建议补充以下回归测试：

1. `preview_site` 站点根目录下嵌套挂载的子路径拒绝。
2. `ensureRuntimeDirs` 遇到 `jobs`/`sessions` 符号链接和普通文件时自动修复。
3. `prepareLocalDirs` 在 mountinfo 不可读时失败关闭。
4. `CleanupOrphanSessions` 大量伪造会话目录时不会长期占用 `sessInitMu`。
5. 归档目录含大量符号链接和 FIFO 时触发条目上限。
6. entrypoint 路径包含空格时的嵌套挂载检测。
7. `mcpAuthLimiter` 同一 IP 轮换不同无效 token 的限流。
8. MCP session 绑定表满时的错误返回。
9. `sessionScript` 的 `kill_stale` 进程身份校验。
10. job 历史增长、非法目录和孤儿文件的存储统计。
11. `ensureRuntimeDirs` 快速路径的权限/属主修复。
12. local 模式从 Docker meta 切换后的 container_id 规范化。
13. `Status` 在 Docker inspect 非 NotFound 错误时的 degraded 状态。
14. `preview_site` 子目录尾斜杠重定向。
15. 首次直接 POST 登录/注册的 CSRF 流程。
16. `decodeJSON` 尾随 JSON 拒绝。
17. `execRaw` context 超时后的容器进程终止。
18. `StartJobReconciler` 单次 panic 后继续运行。
19. `killContainerExec` 收到 pid 1 时拒绝。
20. 容器 mountinfo 截断时失败关闭。

## 建议处理顺序

1. 立即升级 Go 工具链到 1.26.12 或更新版本，修复 P0-1，并让 CI 的 `govulncheck` 恢复通过。
2. 修复 P1-1，把 `preview_site` 子路径接入 `ensureMountBoundary`。
3. 处理 P2-1 到 P2-5，优先解决运行时目录 wedge、local chown fail-open、孤儿会话清理阻塞和归档遍历 DoS。
4. 处理 P3 中的资源上限、会话绑定、任务存储和文档一致性问题。
5. 重新运行完整测试、race 测试、govulncheck 和真实挂载环境下的边界测试。

## 处理记录（2026-12-12）

本轮已按上述清单修改代码，并补充回归测试。除特别说明外，以下问题均已处理。

### P0

- **P0-1 已修复**：`go.mod` 增加 `toolchain go1.26.12`；`Dockerfile` 使用 `golang:1.26.12-alpine`；CI 固定 `go-version: '1.26.12'`；README 更新为 Go 1.26.12。
- `govulncheck` 复扫后，标准库漏洞已清零。仅剩 `GO-2026-7067`（Docker Swarm overlay 加密网络，项目未使用 Swarm，且上游无修复版本）。

### P1

- **P1-1 已修复**：`preview_site` 不再直接对子路径调用 `OpenRegularFile`，改为对 `path.Join(rel, clean)` 调用 `Manager.Open` 和 `Manager.OpenDirRoot`，复用完整挂载边界检查。
- 同时补上目录缺少尾斜杠时的 302 重定向。

### P2

- **P2-1 已修复**：`ensureRuntimeDirs` 会删除被替换为符号链接或普通文件的 `jobs`、`sessions`、`transfers`、`tmp` 并重新创建；快速路径同时校验目录类型、权限、setgid 和 local 属主。
- **P2-2 已修复**：`prepareLocalDirs` 改用 `mountPointsChecked`，mountinfo 不可读时直接失败关闭，不再继续递归 chown。
- **P2-3 已修复**：`CleanupOrphanSessions` 增加单次清理进程探测预算 `maxSessionCleanupProbes`，避免大量伪造目录长期占用 `sessInitMu`。
- **P2-4 已修复**：目录归档增加 `maxArchiveEntries`，符号链接和特殊文件也计入遍历预算。
- **P2-5 已修复**：entrypoint 的 `check_nested_mounts` 增加 mountinfo 八进制转义解析，支持空格、制表符、换行和反斜杠路径。

### P3

- **P3-1 已修复**：MCP 认证增加按 IP 的独立限流桶，同一 IP 轮换不同 token 也会被限制。
- **P3-2 已修复**：`bindMCPSession` 返回是否绑定成功；只有成功时 writer 才标记 `bound`。
- **P3-3 已修复**：`sessionScript` 的 `kill_stale` 现在校验 generation、PID 大于 1，并复用 `pid_alive` 的 cmdline/fd0 身份检查。
- **P3-4 已修复**：非法 job 条目也计入扫描预算；新增无数据库行 job 文件清理；新增每用户历史任务上限 `maxJobHistoryPerUser`，任务结束时裁剪旧历史并释放文件与存储配额。
- **P3-5 已修复**：运行时目录快速路径会修复权限和属主。
- **P3-6 已修复**：local 模式会把遗留的 Docker `container_id` 和镜像名规范化为 local。
- **P3-7 已修复**：Docker inspect 非 NotFound 错误现在返回 `degraded` 并写入 `DockerError`，不再误报 `absent`。
- **P3-8 已修复**：预览目录请求缺少尾斜杠时返回 302。
- **P3-9 已修复**：非管理员权限列表过滤 `container_reset`；local 模式设置页隐藏网络切换。
- **P3-10 已修复**：新增 `GET /api/csrf`，明确发放可用的 CSRF token 和 cookie。
- **P3-11 已修复**：`decodeJSON` 第二次 Decode 并要求 `io.EOF`，拒绝尾随 JSON。
- **P3-12 已修复**：Docker `execRaw` 在 context 取消时通过 `ContainerExecInspect` 获取 PID 并终止容器内进程。
- **P3-13 已修复**：job reconciler 在每次 tick 内部 recover，单次 panic 不再永久停止循环。
- **P3-14 已修复**：`killContainerExec` 和 `killContainerPID` 都拒绝 PID 1。
- **P3-15 已修复**：宿主 mountinfo 增加 64 MiB 读取上限；容器 mountinfo 输出达到上限时失败关闭。
- **P3-16 部分修复**：删除未使用的 `workspaceReady` 和 `localDirsErr` 状态。三个包中的 `truncateUTF8` 实现仍保留，因跨包抽取会引入新的公共包，风险低，暂未合并。
- **P3-17 已修复**：`.gitignore` 增加 `.env.*`、`*.crt`、`*.p12`、`*.pfx`。
- **P3-18 已修复**：local 模式额外检测 Podman、containerd、CRI-O socket 和 `CONTAINER_HOST`。
- **P3-19 已修复**：README 的 `AT_TRUSTED_PROXIES` 默认值、nosuid 检查范围和 Go 版本已与代码一致。
- **P3-20 已修复**：运行时 Alpine 镜像固定为 `3.20.3`。
- **P3-21 已修复**：`/healthz` 增加 5 秒结果缓存并在缓存刷新时串行执行数据库 ping。

### 新增回归测试

- `TestEnsureRuntimeDirsRepairsInvalidSubdirs`
- `TestLocalEnsureNormalizesDockerMetadata`
- `TestCSRFEndpointIssuesUsableToken`
- `TestPermissionsHideContainerResetForNonAdmin`
- `TestDecodeJSONRejectsTrailingValue`
- `TestPreviewSiteDirectoryRedirect`
- `TestListExcessFinishedJobsForUser`

### 验证结果

```text
gofmt -l .
git diff --check
go build ./...
go vet ./...
go test -race -count=1 -p 1 ./...
go run golang.org/x/vuln/cmd/govulncheck@v1.1.4 ./...
```

- `gofmt -l .`：无输出。
- `git diff --check`：通过。
- `go build ./...`：通过。
- `go vet ./...`：通过。
- `go test -race -count=1 -p 1 ./...`：全部包 `ok`。
- `govulncheck`：退出码 3，仅剩 `GO-2026-7067`，无修复版本；标准库漏洞已清除。

未执行真实 Docker 镜像构建。`golang:1.26.12-alpine` 和 `alpine:3.20.3` 标签需要在 CI 或发布环境中实际拉取验证。
