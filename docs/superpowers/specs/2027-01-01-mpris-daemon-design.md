# MPRIS 后台守护进程 + TUI 客户端拆分设计

日期：2027-01-01
状态：已实现（Linux daemon 拆分；非 Linux 保留现有进程内实现）
已确认：后台职责、IPC 形式、数据归属、平台范围、多客户端、启动入口、
实现路径（先抽独立 engine 包再拆）

## 1. 背景与目标

当前 MPRIS 服务端（`mpris.Server`）内嵌在 TUI 进程里，与 mpv、播放队列、
`ui.Model` 的播放编排同生共死：关掉 TUI，音乐和 MPRIS 一起消失。

目标（mpd/mpc 模型）：

- **后台 daemon**：持有 mpv、播放队列、播放状态、会话、历史、歌单、YTM
  同步，并暴露 MPRIS。可脱离终端独立常驻，`music-tui --daemon` 启动。
- **TUI 客户端**：启动时优先连接已存在的 daemon；连接失败则自动拉起 daemon
  并连接。TUI 退出时只结束**自己拉起**的 daemon；独立启动的 daemon 不受影响。
- 允许多个 TUI 客户端同时连接同一 daemon。
- 搜索、封面拉取、终端渲染等前端能力仍在 TUI 进程内。
- 歌词获取（多源确定性 + 可选 AI 增强识别）、歌词缓存、AI/手动标题覆盖
  归 daemon：多个 TUI 不重复调用 AI，TUI 不在时 MPRIS 标题也能更新。

非 Linux 平台不拆进程，保持进程内播放（MPRIS 本来就是 Linux-only）。

## 2. 已确认的设计决策

| 项 | 决策 |
|---|---|
| 后台职责 | 完整播放后端：mpv + 队列 + 播放状态 + MPRIS |
| 私有 IPC | 允许；本地 socket + JSON（本期只需 Unix socket） |
| 数据归属 | queue / session / history / playlists / YTM / 歌词（含 AI 与缓存）全部归后端，TUI 经 IPC 读写 |
| 平台 | 仅 Linux 拆 daemon；macOS/Windows 保留进程内运行 |
| 多客户端 | 允许多个 TUI 同时连接；Linux 下 TUI 不再持单实例锁 |
| 后台入口 | `music-tui --daemon`（同一二进制） |
| 生命周期 | TUI 拉起则随 TUI 退出；独立启动则常驻 |
| 实现路径 | 先把播放状态机抽成独立 engine 包，再拆 daemon |

## 3. 架构总览

```
Linux:
  music-tui (TUI client)  ── Unix socket / NDJSON ──  music-tui --daemon
  ├─ search (yt-dlp)                                  ├─ mpv
  ├─ 歌词 / 封面展示                                  ├─ service（Backend 实现）
  ├─ 页面/渲染                                        │   ├─ engine（播放状态机）
  └─ 输入                                            │   ├─ history / playlists store
                                                      │   ├─ ytm client
                                                      │   └─ lyrics fetcher（多源 + AI）
                                                      ├─ MPRIS D-Bus Server
                                                      └─ ipc.Server

非 Linux:
  music-tui 单进程：ui（现有本地模式，保留原播放实现）+ mpv
```

### 3.1 分层

| 包 | 职责 | 依赖 |
|---|---|---|
| `engine` | 播放状态机：mpv 事件、队列推进、取流失败重试、卡住重启、缓存兜底、preload、会话恢复/保存、历史写入。**不依赖 UI、bubbletea、mpris、store 读写命令** | player、queue、cache、preload、history、session、model |
| `service` | 聚合层：持有 engine + history/playlists store + ytm client + 歌词获取/缓存；组合完整状态/数据快照；处理历史/歌单/YTM/歌词命令；对外实现 Backend 接口 | engine、stores、ytm、lyrics |
| `proto` | 跨进程共享的 Backend 接口、快照/事件/命令/通知类型（leaf） | model、queue、history、playlists、ytm、lyrics 数据类型 |
| `ipc` | NDJSON 编解码、Unix socket 服务端与客户端；`ipc.Client` 实现 Backend；多客户端广播/合并/背压 | proto、service 的命令语义（只依赖接口） |
| `ui` | 前端：页面/渲染/输入、搜索、歌词/封面展示。Linux 客户端模式只通过 Backend 接口操作数据与播放（歌词含 AI 识别由 daemon 提供）；非 Linux 本地模式保留现有实现 | proto.Backend、search、lyrics、cover |
| `main` | 组装：Linux 分发 daemon/client；非 Linux 保持 runLocal（现状） | 全部 |

### 3.2 为什么先抽 engine

播放逻辑目前全部在 `ui.Model` 里，且与重试、缓存兜底、卡住重启、预加载、
MPRIS 回调等强耦合。直接拆进程会让 daemon 依赖整个 UI 包与 bubbletea，
并且客户端只能复用带分支的 `ui.Model`，边界模糊、回归面大。

因此先把播放状态机抽成不依赖 UI 的 `engine` 纯 Go 事件循环（不再用
bubbletea 消息/命令），用现有语义与测试迁移验证。Linux 的 daemon 使用
engine + service；TUI 客户端模式只经 Backend 收快照/发命令。非 Linux 按
平台决策保留现有 ui.Model 本地实现（不拆进程、不改为 Backend），后续如需
统一可再迁移。

### 3.3 engine 形态

- 单 goroutine 拥有全部播放状态；外部命令经 inbox channel 投递。
- 自有 goroutine：玩家事件泵（保留现有 200ms 进度节流语义）、重试/缓存
  兜底/卡住重启的定时或等待 goroutine（对应现 tea.Cmd，携带 playGen）。
- 对外提供：命令方法（PlayTrack/PlayTracks/Append/InsertNext/QueuePlay/
  QueueDelete/QueueMove/QueueClear/CycleMode/SetMode/Next/Prev/TogglePlay/
  Seek）、只读查询（State/QueueSnapshot/Mode/Len）、`Subscribe()` 状态快照、
  `SubscribeNotices()` 用户提示、`Start()`/`Stop()`。
- 快照含：当前曲、Playing、Position、Duration、Ended、Loading、Mode、
  QueueIndex、QueueLen、PlayGen 等；队列快照单独随状态事件更新。
- 原 `ui.showToast` 的播放相关内容改为 `Notice{Text, Kind}` 事件，由前端
  或 daemon 转成 toast；封面拉取属于前端，歌词获取/AI 识别/缓存/标题覆盖
  归 service（daemon），engine 不产生这两类命令。
- 会话恢复/保存、播放开始写历史（原 `addHistoryCmd`）归属 engine；
  历史删除/清空、歌单、YTM 操作归属 service。

## 4. 进程生命周期

### 4.1 路径与锁

- 运行目录：`${XDG_RUNTIME_DIR:-os.TempDir()}/music-tui/`（目录 0700；
  未设 XDG_RUNTIME_DIR 时路径带 uid，避免多用户冲突）。
- socket：`<运行目录>/daemon.sock`（Unix domain socket）。
- daemon 单实例锁：`<运行目录>/daemon.lock`（`singleinstance.Acquire`，
  flock）。daemon 启动先抢锁，抢不到则退出（说明已有 daemon）。
- 启动抢到锁后清理残留 socket 文件再监听。客户端连接失败 = daemon 不存在。

### 4.2 daemon 生命周期

- `music-tui --daemon [--owner-fd=N]`：
  - 抢锁 → 加载配置/依赖检测 → 启动 mpv → 建 stores/cache/ytm →
    建 engine/service → MPRIS Start → IPC 监听 → 等待退出。
  - 收到 SIGINT/SIGTERM：优雅退出（engine 保存会话、Close MPRIS、
    Close mpv、关监听与连接）。
  - **启动默认暂停**：mpv 启动后先置 pause=true；会话恢复仍走 PlayPaused。
    MPRIS 在 engine 开始恢复加载前启动（避免错过初始 StateEvent/TrackStarted），
    并把恢复后的当前曲目预置给 MPRIS。PlaybackStatus 按「无活动曲目 = Stopped；
    有活动曲目 = 真实播放态 Playing/Paused」投影，TrackStarted 不再无条件写
    Playing——恢复会话的暂停加载正确报告 Paused（无曲目空闲为 Stopped）。
  - 监听 **owner 管道**：TUI 拉起时通过 `cmd.ExtraFiles` 传入读端 fd；
    daemon 持续读该 fd，EOF（TUI 正常退出、崩溃或被 kill 都会关闭写端）
    = 立即走优雅退出。独立启动（无 `--owner-fd`）不监听 owner，常驻。
  - 已有 daemon 时再次 `--daemon`：报「已在运行」退出（非破坏性）。

### 4.3 TUI 客户端生命周期（Linux）

1. `--daemon` 分支优先处理；否则进入客户端模式。
2. 尝试连接 socket（带短超时）。成功 → 直接接管使用（不拥有 daemon）。
3. 失败 → `os.Executable()` 加 `--daemon --owner-fd=3` 拉起子进程：
   - 父进程创建 pipe，read 端经 `ExtraFiles` 给子进程，父进程保留 write 端。
   - 轮询连接 socket（带总超时）；子进程提前退出且仍连不上 → 报错退出。
   - 子进程 `Wait` 由后台 goroutine 回收。
4. TUI 正常退出：关闭 IPC 连接并关闭 owner 管道 write 端，只影响自己拉起的
   daemon（daemon 读到 EOF 后优雅退出）。接管已有 daemon 时没有 owner 管道，
   不结束后台。
5. 客户端写端在 TUI 生命周期内保持打开；保证 TUI 路径下 daemon 不会提前退出。

### 4.4 断连处理

- TUI 客户端读 goroutine 发现 socket EOF/错误：产生断连事件 → 显示 toast
  「后台已退出」并退出 TUI（不再自行起 mpv 兜底，避免两套播放状态）。
- TUI 拉起 daemon 失败（依赖缺失等）：daemon 的日志记录错误，TUI 显示
  启动失败并退出。

## 5. 私有 IPC 协议

### 5.1 传输与分帧

- Unix domain socket，**NDJSON**：一行一个 JSON 对象，UTF-8。
- 客户端 → 服务端：`hello`（握手）、`cmd`（命令）。停止 daemon 不经 IPC
  命令，而由 owner 管道 EOF / 进程信号触发（避免任意客户端关掉共享后台）。
- 服务端 → 客户端：`state`、`data`、`notice`、`reply`、`error`。
- 握手：客户端连上即发 `{"type":"hello","protocol":1}`；协议版本不匹配时
  服务端回 `error` 并断开。握手成功后服务端立即推送当前 `state` + `data`。
- 命令带 `id`；服务端回 `reply{id, ok, error}`。由 Backend 接口定义的命令
  直接对应同名的 Go 方法，本地与远程语义一致。

### 5.2 服务端 → 客户端消息

- `state`（小、高频）：当前曲目、Playing、Position、Duration、Ended、
  Loading、Mode、QueueIndex、QueueLen、PlayGen、YtSyncing/YtInvalid。
  进度变化最多 5Hz 合并推送；结构性变化（切歌/播放态/模式/队列指针/结束/
  加载/错误）立即推送。
- `data`（大、低频）：Queue 快照（曲目 + 当前索引 + 模式）、history entries、
  playlists（名称 + 曲目）、Yt 登录状态与同步映射、`lyrics`（TrackID/Rev/
  Loading/Lyrics/Title/Artist/Offset）。仅内容变化时推送。
- `notice`：用户可见提示（文本 + 级别 info/success/warning/error），广播给
  所有客户端。
- `reply`：命令应答。

### 5.3 命令面

覆盖现有 TUI 会产生副作用的动作（键位语义与本地模式一致），方法名即命令名：

| 类别 | 命令 |
|---|---|
| 播放 | `PlayTrack`、`PlayTracks{tracks,title}`、`TogglePlay`、`Next`、`Previous`、`Seek{pos}`、`SetMode{mode}`、`CycleMode` |
| 队列 | `AppendTrack`、`AppendTracks`、`InsertNextTrack`、`InsertNextTracks`、`QueuePlay{index}`、`QueueDelete{index}`、`QueueMove{from,to}`、`QueueClear` |
| 历史 | `HistoryRemove{id,source}`、`HistoryClear` |
| 歌单 | `PlaylistLoad{name,index}`、`PlaylistCreate{name}`、`PlaylistRename{oldName,newName}`、`PlaylistDelete{name}`、`PlaylistRemoveTrack{name,index}`、`PlaylistAddTracks{name,tracks}`、`PlaylistLocalImport{name,tracks}` |
| YTM | `YTSetLogin{cfg}`、`YTSetPastedLogin{text}`、`YTLogout`、`YTVerify`、`YTSyncAll`、`YTImport{url}`、`YTRefresh{listName}` |
| 歌词 | `LyricsRefresh`、`LyricsFetchManual{title,artist}`、`LyricsDeleteCache`、`LyricsShift{delta}` |
| MPRIS 补充 | `RefreshMetadata`（封面就绪）、`SetTrackDisplay{trackID,title,artist}`（歌词识别后的标题覆盖） |

- 播放/队列命令进入 engine；store 命令由 service 直接调用同一 store（线程
  安全），随后发布 `data`；YTM/歌词获取异步执行，进度/结果经 `state`/`notice`/
  `data` 体现，YTMVerify/Sync/Import/Refresh 与歌词命令立即返回。
- 歌词自动获取由 service 在曲目或 PlayGen 变化时触发；`Data.Lyrics.Rev` 单调
  递增，前端据此只应用变化的歌词状态。`Title/Artist` 是后台维护的当前展示
  覆盖，daemon 的 MPRIS 桥也用其更新 Metadata，因此 TUI 不再需要发送
  `SetTrackDisplay`（该命令仍保留兼容）。
- 客户端能用快照做的校验（歌单是否存在、队列索引）仍在本地做，避免明显
  无效的 IPC。

### 5.4 背压与多客户端

- 每连接独立写 goroutine + 发送队列；`state` 合并保留最新，`data` 覆盖合并，
  `notice` 有界丢弃并计数，不阻塞播放线程。
- 服务端广播当前快照给所有连接；任何客户端命令的结果对所有客户端生效。
- 连接读失败/写失败：移除该连接；不影响其他客户端与播放。

### 5.5 实现位置

- `proto/`：Backend 接口、Command/State/Data/Notice/Event 类型。
- `ipc/`：NDJSON 编解码、socket 服务端/客户端、多客户端推送与背压；
  `ipc.Client` 实现 Backend。
- `main_linux.go`（Linux 构建）：进程引导（daemon）、锁、owner 管道、
  MPRIS 装配、IPC 服务端、TUI 连接/拉起与客户端装配。非 Linux 不需要。
- `service/`：进程内 Backend 实现（Linux daemon 使用；非 Linux 本地模式
  暂未使用）。

## 6. Backend 接口与 UI 改造

- `proto.Backend`（UI 唯一依赖的数据/播放入口）：
  - 命令方法（上表，返回 error 或立即返回）；
  - `Subscribe() (<-chan Event, func())`：订阅 state/data/notice/断连事件，
    订阅建立时先推送当前 state+data；
  - `Close() error`。
  - Event 为可空字段联合：`State *State`、`Data *Data`、`Notice *Notice`、
    `Disconnected bool`。
- `service.Service` 实现 Backend：组合 engine 快照与 stores 数据；daemon
  直接把它交给 ipc.Server（经 MPRIS 装饰器），不经过 socket。
- `ipc.Client` 实现同一 Backend：握手后把 state/data/notice 转成 Event；
  cmd 方法经请求/应答。
- `ui.Model` 改造（仅 Linux 客户端模式；`backend == nil` 时保留现有本地实现）：
  - 新增 `NewClientModel(backend, search, cover, lyricFile)`：不持有
    mpv/队列/数据 store/mpris 桥；Init 只订阅 Backend 事件。
  - 播放/队列/历史/歌单/YTM 消息经 `handleClientMsg` 转发为 Backend 方法；
    本地模式走原有实现不变（非 Linux 保持现状）。
  - 客户端模式不执行内嵌播放状态机（player 事件处理、beginPlay/重试/
    缓存兜底/卡死重启/preload/会话保存/历史写入等）；这些由 engine 负责。
  - 快照应用：state → `m.state`/home/队列当前指示/ended/loading（loading
    进入时本地记 `loadingSince`）；data → 本地镜像队列 `Restore`、历史页、
    歌单页、YTM 展示状态、歌词展示（Data.Lyrics，Rev 去重）；复用现有
    `syncQueueViews` 等刷新函数。
  - 播放代际（PlayGen）变化时重置 home、触发封面拉取；歌词由 daemon 自动
    获取并经 Data.Lyrics 推送（前端不再本地拉取歌词/AI）。
  - 歌词刷新/手动指定/删除/偏移经 Backend 命令交给 daemon；封面下载成功后
    发 `RefreshMetadata`，维持 MPRIS artUrl 行为。
  - mpris 控制器桥、onTrack/onCoverReady 回调在客户端模式不使用。
- 非 Linux：保持 `runLocal`（单进程、现有 ui 本地模式），不拉起 daemon。
- 测试：现有 ui 本地测试保持不变；新增客户端模式测试（fake Backend）与
  engine/service/ipc 单测；实际生命周期用 pty + dbus-run-session 冒烟验证。

## 7. 各数据归属

| 数据 | 后端（engine/service） | TUI 客户端 |
|---|---|---|
| mpv / 播放事件 | 持有 | 无 |
| queue / 当前曲 / 模式 | 持有并持久化（会话） | 快照镜像 |
| session | 持有（恢复 + 定时保存 + 退出保存） | 无 |
| history | 持有（engine 播放时写入，service 删除/清空） | 快照显示 + 命令 |
| playlists | 持有 | 快照显示 + 命令 |
| YTM 登录/同步 | 持有 | 命令 + 展示状态 |
| cache / preload | 持有 | 无 |
| MPRIS | daemon 持有（Linux） | 无 |
| search / 本地目录扫描 | 无 | 持有 |
| 歌词获取（多源+AI）/缓存/标题覆盖 | 持有（service） | 无（仅展示 + 命令） |
| 歌词展示 / 滚动 / 偏移交互 | 无 | 持有 |
| cover 拉取与展示 | 无 | 持有 |
| 配置读取 | 需要（mpv/cache/ytdlp 等） | 需要（search/cover 等） |

## 8. 测试与验证策略

按仓库约定只跑有限范围单元测试，不跑全量基线。

- `engine`：玩家事件驱动状态机（TrackStarted/Ended/Error/Stalled/Progress）、
  取流失败重试与耗尽跳过、缓存兜底（立即命中/等待下载/超时/取消）、卡住
  重启、队列回绕/模式、会话恢复与保存、历史写入、preload 联动、通知。
  从现有 ui 的播放测试迁移语义。
- `service`：命令路由到 engine/stores、快照组合与变化发布、YTM 状态、
  历史/歌单命令错误；歌词自动获取（曲目/PlayGen 变化）、手动/刷新/删除/
  偏移、Rev 去重与过期请求丢弃。
- `proto`/`ipc`：NDJSON 编解码、握手/版本不匹配、命令应答、state/data/
  notice 推送、多连接广播、背压合并、断连清理。
- `ui`：fake Backend 下的命令转发、快照应用（state/data/notice/断连）、
  PlayGen 重置歌词状态、Data.Lyrics 应用与 Rev 去重、歌词命令转发、
  本地搜索/封面不回归。
- `daemon` 生命周期：用 `script` 分配 pty + `dbus-run-session` 做冒烟验证：
  TUI 拉起后退出时 daemon 同步退出并清理 socket；独立 daemon 可被 TUI
  接管且 TUI 退出后仍存活；MPRIS 服务名成功注册。`main_linux.go` 的进程
  引导目前无独立 fake-mpv 自动化测试，由该冒烟流程覆盖。
- 构建：Linux 单测 + `go build`；`GOOS=darwin/windows go build` 编译检查。
- 手动验证：`dbus-run-session` 下起 daemon、`dbus-send` 查 MPRIS 名称、
  pty 内起 TUI 验证拉起/接管与退出；多客户端与播放控制另有 IPC 用例覆盖。

## 9. 实施阶段

1. **engine 包**（已完成）：状态/命令/快照/通知；纯 Go 事件循环（玩家事件
   泵、重试/兜底/卡住重启定时、preload、会话恢复/保存、历史写入）；状态机
   测试 + 缓存兜底/失败/超时/暂停取消等专门用例。
2. **service + proto Backend**（已完成）：Backend 接口、进程内 service、
   历史/歌单/YTM 命令、快照组合与事件广播；随后补入歌词获取（多源+AI）/
   缓存/展示标题覆盖与歌词命令，并驱动 MPRIS 标题。
3. **ui 接入 Backend**（Linux 客户端模式已完成）：`NewClientModel`、命令
   转发、快照应用（含 Data.Lyrics）、封面触发、歌词命令转发；非 Linux 保留本地
   模式（原有测试保持不变）；新增客户端模式单测。
4. **IPC + daemon**（已完成）：NDJSON 编解码、Unix socket 服务端/客户端、
   `music-tui --daemon`、锁/socket/owner 管道、TUI 连接/拉起、多客户端、
   合并/背压、断连处理、Linux main 分发；pty 冒烟通过。
5. **MPRIS 装配与收尾**（已完成）：daemon 侧 MPRIS + engine controller +
   MPRIS 桥（曲目元数据、模式投影、标题覆盖、封面刷新、队列长度刷新）；
   文档更新；Linux 与 darwin 编译检查通过（Windows 交叉编译受本机模块缓存
   权限限制未跑通，需在有写权限环境复核）；README 使用说明已补。
