# music-tui 实现阶段任务清单（Subagent-Driven Development）

## MPRIS 后台守护进程拆分（2027-01-01）

- [x] 设计文档：`docs/superpowers/specs/2027-01-01-mpris-daemon-design.md`
- [x] 抽取独立 engine 包（播放状态机 + 缓存兜底/重试/卡住/会话/历史/preload 测试）
- [x] proto Backend / service 聚合层 / IPC（Unix socket + NDJSON、多客户端、合并/背压）
- [x] Linux main：`--daemon`、锁/socket/owner 管道、TUI 连接/拉起/同步退出
- [x] MPRIS 装配：engine controller、曲目元数据、模式投影、标题覆盖、封面刷新
- [x] 启动默认暂停：mpv 初始暂停 + MPRIS 启动提前到会话恢复前 +
      PlaybackStatus 按活动曲目/真实暂停态投影（TrackStarted 不再强制 Playing）
- [x] 歌词获取（多源 + AI 增强/缓存/标题覆盖）迁入 daemon：TUI 经 Data.Lyrics
      消费，歌词操作改走 IPC；MPRIS 标题覆盖由歌词结果驱动
- [x] ui Linux 客户端模式：Backend 命令转发、快照应用、歌词/封面本地触发
- [x] 冒烟：pty + dbus-run-session 验证拉起/接管/MPRIS 注册/退出清理；
      IPC 队列/歌单/模式操作
- [ ] 后续：非 Linux 迁移到同一 Backend 架构；engine 与旧 ui 本地实现收口

- [x] Task 1: 项目初始化 ✅
- [x] Task 2: model 包 ✅
- [x] Task 3: lyrics 包 ✅（3 轮审查）
- [x] Task 4: history 包 ✅
- [x] Task 5: cover 包 ✅（并发修复）
- [x] Task 6: search 包 ✅（错误可诊断性 + thumbnails 兜底）
- [x] Task 7: player 包 ✅（真实 mpv 冒烟验证 + 3 轮修复）
- [x] Task 8: ui 包 ✅（7 项计划缺陷修复 + ended 状态机）
- [x] Task 9: main.go 入口 ✅（损坏历史降级）
- [x] Task 10: 手动验收清单 ✅（文档 + PTY 实测，3 项待真实终端确认）
- [x] 最终全量验证（build/vet/test/-race 全绿）+ 最终整体审查 ✅
- [x] 最终审查 3 个 🟡 健壮性修复 ✅（e6e970b）

---

## MPRIS 追加需求（用户已确认方案）

- [x] 方案确认（godbus/dbus v5 手写服务端，仅 Linux，主体完成后实现）
- [x] 设计文档追加第 13 章 MPRIS 设计（commit 8c360bf）
- [x] 创建 feature_lead 处理 MPRIS（session_81ff29e1-8c2，进行中）
- [x] MPRIS 实现完成（player 广播+音量 / mpris 包 / ui 回调 / main 集成）
- [x] 验收：playerctl 实测（dbus-run-session：发现播放器、status、volume 读写、无 D-Bus 降级）
- [x] 验收（加分项）：PTY 驱动真实搜索→播放后，playerctl status=Playing / metadata 有值 /
      position 递增 / play-pause 生效 / position 10 跳转（均通过，见下方实测记录）
- [x] 已知限制：MPRIS 的 Next/Previous/OpenUri 返回 NotSupported（队列在 ui 层，MPRIS 服务未接入，可作后续迭代）；
      无 Introspectable 接口；Raise/Quit no-op；DesktopEntry 为空

### MPRIS playerctl 实测记录（Task 11.3，dbus-run-session 临时总线）

空态：`playerctl -l` 列出 music-tui；status=Stopped；volume 0.3 写入后读回 0.300000；
play-pause 空态 no-op 不崩溃；日志无 panic。

播放态（加分项，PTY 输入驱动真实搜索播放）：status=Playing；xesam:title/artist 有值；
position 1.47s→3.50s 递增；play-pause Paused⇄Playing 生效；position 10 → 11.98（误差为轮询延迟）；
退出后无 mpv 残留进程、无 socket 残留。

实测发现并修复一个崩溃 bug：真实 YouTube ID 含 `-`（如 sF80I-TQiW0）时，MPRIS trackid
对象路径非法，godbus 封送直接 panic 带崩整个应用；已改为 hex 编码 ID 为合法对象路径
（mpris/trackIDPath + 回归测试）。

## 播放队列追加需求（用户已确认设计）

- [x] 设计确认：queue/ 纯逻辑包 + 第 4 个 Tab（队列页）+ Enter 替换语义 + a 追加 + 顺序/随机播放
- [x] 创建 feature_lead 实现播放队列（与 MPRIS 并行，注意 git 协作）✅（commit 5f560c5 + 16d1f06，已合并 master）
- [x] 验收：连播、随机、添加/删除/清空、首页位置显示 ✅（测试全绿含 -race；review 循环修复删除当前曲连播衔接缺陷 9bfec4e；真机听感验收待用户确认）

## 续播追加需求（用户已确认方案 B）

- [x] 设计确认：记住队列+进度，重启暂停恢复；退出保存 + 5s 节流自动保存
- [x] 实现：session/ 包 + queue Snapshot/Restore + player PlayPaused + ui 恢复/保存 ✅（commit 261bd92 + 4f4820f + 修复 7335251，已合并 master）
- [ ] 验收：真机验证（播放中退出→重启→空格继续；崩溃恢复）

## Bug 修复（bugfix_lead session_ba4ba596-692 处理中）

- [x] 创建 bugfix_lead：修复 "播放失败: mpv 未连接"（连接断开不重连）
- [x] 追加现象：用户另报 "⚠ mpv 播放出错（end-file reason=error）"——需排查与未连接是否同源（mpv 播放出错→退出→断连），以及 end-file error 的根因（yt-dlp 取流失败/视频不可用等）
- [x] 修复提交 + 验证 ✅（commit e54b5b5 + d04bbcb，已合并 master）
  - 根因：MpvPlayer 断开后无任何恢复机制——pump 只发一次 ErrorEvent，conn/cmd 残留死状态，
    所有命令永久报 "mpv 未连接" 直到重启应用
  - 方案：pump 断开→诊断日志（mpv 退出码，区分被杀/崩溃/socket 异常）+ 清理死状态 + 后台自动重连
    （最多 3 次 × 1s 间隔）；Play/Pause/Resume/Seek/SetVolume/Volume 惰性重连（单飞合并并发请求、
    失败 2s 冷却防风暴）；重连全失败发明确 ErrorEvent（不静默）；SetVolume/Volume 不再触发
    mpvipc IsClosed 数据竞争
  - 测试：helper 进程模式模拟真实 mpv 死亡/重启——自动重连、惰性重连、失败降级（启动次数≤3）、
    单飞（并发只启动一次）、crash-loop 双循环、重连中再断恢复；全量 -race + -count=3 全绿
  - 验证：断开后无需重启应用，按空格/回车自动恢复播放；重连失败时界面显示明确错误；
    下次断线时终端日志（mpv 进程已退出: signal: killed / exit status N）可定位断开原因
- [x] end-file reason=error 根因排查 + 修复 ✅（分支 fix/mpv-endfile-error，已实现待合并）
  - 根因（实证）：取流链路 ui → mpv loadfile → mpv 内置 ytdl_hook 调系统 yt-dlp 解析成功 →
    mpv/ffmpeg 打开 googlevideo 直链时**间歇性 HTTP 403 Forbidden**（YouTube 服务端风控/限流，
    本机 mpv v0.41 + yt-dlp 2026.07.04 复现，8 次试验失败 2 次）→ end-file reason=error，
    file_error="no audio or video data played"；失败后立即重试（重新解析拿新签名 URL）均成功——瞬态错误
  - 修复：
    1. pump 的 end-file error 透传 file_error 诊断文本（新类型 player.LoadFailedError，错误消息保留原前缀）
    2. mpv 启动参数 + --ytdl-format=bestaudio（纯音频播放器只需音频流，避免同时开视频+音频两个流，403 暴露面减半）
    3. UI 取流失败自动重试：每曲最多 2 次（延迟 2s，重新 loadfile=重新取流拿新 URL），
       代际计数器（playGen）保证用户换曲后过期重试丢弃；重试耗尽后队列有下一首则跳过继续连播
       （不再中断整个连播），单曲则停止并提示手动重试；file_error 映射为可操作中文提示
  - 测试：LoadFailedError 携带/缺失 file_error、--ytdl-format 启动参数、重试成功/耗尽跳过/耗尽停止/过期重试丢弃、
    hint 映射；全量 build/vet/test -race + player/ui -count=3 全绿

## 顶部 Tab 标签栏追加需求（用户已确认样式/图标细节）

- [x] 设计确认：四标题 + 当前页高亮（Bold+212 粉）+ 首页播放状态图标（⏵/⏸/⏹）+ 队列数量（仅 >0 时显示）+ Tab 栏占首行高度减 1
- [x] 实现：ui/tabs.go（tabBar 纯函数）+ root.go（View 拼 tabBar、WindowSizeMsg 四页 height-1）+ 补 queuePage.setSize 既有遗漏 ✅（commit 3bd374c + f2a7d12 + 7df653b，已合并 master）
- [x] 审查：reviewer 两轮批准（go mod tidy + 测试复用 tabStyle + 注释修正）✅

## Tab 栏鼠标交互追加需求（用户确认：点击切换 + hover 高亮）

- [x] 设计确认：点击标签切换页面（MouseMsg 0-based 首行 Y==0 + 标签列区间命中）+ 悬停下划线高亮（Underline，当前页高亮优先，移出清除）+ 启用 WithMouseAllMotion
- [x] 实现：main.go 加 WithMouseAllMotion；ui/tabs.go 重构 tabSegments/tabHitAt + tabHoverStyle；ui/root.go onMouse + hoverTab 字段 ✅（commit 22a1b4d + 4e69755，merge 7e87b3a 已合并 master）
- [x] 审查：reviewer 两轮批准（文档措辞如实修正：bubbles v1.0.0 列表无鼠标处理，仅歌词 viewport 滚轮；补幂等/hover 清除断言）✅
- [ ] 验收：全量 build/vet/test -race 全绿；真机确认——标签栏视觉（高亮样式/图标/队列数量）+ 鼠标点击切换 + 悬停效果

## 播放列表追加需求（用户已确认设计）

- [x] 设计确认：Tab 重排 5 页（首页/队列/播放列表/搜索/历史，数字键 1-5 直达、Tab/Ctrl+→ 正向循环、Shift+Tab/Ctrl+← 反向循环）+ 播放列表页两级视图（概览↔详情）+ 全局 p 键选择器（搜索/历史/播放列表详情页添加到列表）+ JSON 持久化（~/.config/music-tui/playlists.json，损坏 .corrupt-N 备份重建）
- [x] 实现：playlists 包（多列表 CRUD/原子持久化/损坏返回错误）+ queue.ReplaceAll 整列表替换（指针 clamp）+ ui/playlists.go 两级视图页与 plPicker 选择器 + root/main 集成（5 Tab 重排、全局 p、notice 绿色横幅）✅（commit dc2c152 + fb9bd57，已合并 master）
- [x] 测试：playlists 15 单测 + ui 19 集成测试 + queue ReplaceAll 3 测试，全量 build/vet/test -race 全绿 ✅（commit 58b428c）
- [ ] 验收：真机验收——创建/重命名/删除列表、搜索页 p 添加、播放列表加载播放连播/随机

---

## 审查修复批次（feat/home-layout-redesign 分支，c3cf828 之后）

- [x] Blocker 1：多曲全部取流失败 → 无限交替重播死循环（failedTracks 集合 + TestLoadFailAllTracksFailStopsLoop）
- [x] Major 2：首页 m 键三态切换模式（TestHomeModeKeyCycles，无曲目也可切）
- [x] Major 3：窄窗口布局崩坏（coverView 按行裁剪 + lyricH clamp + 标题 ansi.Truncate；TestHomeViewNarrowWindow）
- [x] Minor 4：续播恢复补 SetLoop（TestResumeSuccessSetsLoopPerMode）
- [x] Nit 5：进度条行宽差 1（barW = width-timeW-1 + 可见宽断言）
- [x] Nit 6：lineProgressBar 色阶预渲染（sync.Once 惰性，字节一致；TestProgressPreRenderedBytes）
- [x] Nit 8：queuePos 注释更正（0 渲染 "0/N · 模式" 非隐藏）
- [ ] 已知限制（reviewer 接受跳过）：按钮命中区假设图标单宽，双宽字体终端下模式按钮命中可能偏 1 格（N7 有意未修，可用 m/s 键兜底）

## YouTube Music 播放列表同步（追加需求，用户已确认方案）

- [x] 方案调研与设计（browseId 修正 FEmusic_liked_playlists 等实测结论）
- [x] 实现：ytm 包（cookie 导出解密/browse 客户端/同步编排）commit 5464c73
- [x] 实现：search.FetchPlaylist（-J flat + cookies 参数）commit 0539eb8
- [x] 实现：UI 集成（登录设置/同步全部/URL 导入/刷新）commit 77a1d27
- [x] 全量验证 build/vet/test -race 全绿
- [ ] 验收：用户实际登录（选浏览器或 cookies.txt）→ 同步全部歌单 → 播放歌单内歌曲 → 刷新去重 → 无 cookie 时 URL 导入公开歌单（需用户配合）

## Toast 通知追加需求（用户已确认方案 A：底部常驻状态栏 + 右下角浮层）

- [x] 方案确认（toast 通知式：临时浮现、定时自动消失、不参与布局；底部常驻状态栏；错误/警告 5s、成功/信息 3s；新 toast 覆盖旧 toast；全通道统一）
- [x] 设计文档 docs/superpowers/specs/2026-08-15-toast-notification-design.md（commit 582aea5）
- [x] 实现：ui/toast.go 状态机（单条覆盖 + id 匹配过期）+ root.go 52 处消息路由统一走 showToast + 底部常驻状态栏（模式/队列位置/标题）+ toast 浮层覆盖状态栏上方一行右端（行数不变零跳动）+ setSize Height-3 ✅（commit 939735b/3da1e66/fdd4811，已合并 master ca1ab24）
- [x] 测试：toast 状态机 4 单测 + 生命周期/定时器 cmd 集成 + 布局稳定回归（含/不含 toast 逐行对比）+ 超宽 toast 防折行 + 窄窗口状态栏截断，全量 build/vet/test -race 全绿 ✅
- [x] review 循环：2 轮（超宽 toast 折行修复 TruncateLeft 保句尾、ANSI reset、窄窗口 rightMax 动态截断、停止态 ⏹、极窄窗口 1-2 列截断、测试严格化 21 列触发回归）✅
- [ ] 验收：真实终端触发播放失败 → toast 右下浮现 3-5s 自动消失 → 排版零跳动 → 状态栏恒在（待用户确认）
- [x] 状态栏布局优化（用户反馈）：首页状态栏留空（信息与首页控制栏重复，行恒在布局稳定）；其他页左侧歌曲名 + 右侧播放顺序（⏵/⏸/⏹ 模式 · 位置/总数）✅（commit 0ec0c92/3e376cb，已合并 master 9235f19）
- [x] toast 位置优化（用户反馈）：报错只显示在最后一行（状态栏行）左对齐、超宽尾部省略号截断、报错期间临时覆盖状态栏内容、消失后恢复、行数恒不变 ✅（commit ca2604d/008b4dc，已合并 master e39cbe4）
- [x] 状态栏贴底修复（用户反馈）：body 填充页面高度（padBody + lipgloss.Place），内容不满屏页面（搜索空态等）状态栏恒贴屏幕底 ✅（commit c49632b，已合并 master）

## OpenAI 增强歌词匹配（用户已确认方案，feat/lyrics-ai 分支）

- [x] 方案确认：OpenAI 可配置（缺省禁用）+ AI 清洗→重查 lrclib + ≤3s 严格时长规则 + 双缓存 + UI「AI 匹配」标识；默认 model gpt-4o-mini
- [x] 设计文档追加第 19 章（配置/流程/时长规则/缓存/测试策略/已知限制）
- [x] 实现：lyrics/ai.go（REST 客户端 + prompt + 解析）、client.go（FetchForQuery + 3s 严格阈值）、aicache.go（JSONL 负缓存 + single-flight）、lrccache.go（LRC 文件缓存）、enhanced.go（混合流程编排）、config OpenAI 节（0600 权限）、ui Fetcher 接口 + 「AI 匹配」标识、main 接线 ✅（commit 287f514 + 12a3ddc + 23bf396）
- [x] 审查：reviewer 两轮批准（5 项 🟡 修复：视口高度预留/0600/超长行续扫/single-flight/重试分类 + 4 项加固）✅
- [x] 测试：新增 65 个（ai 19 + 严格阈值 6 + aicache 10 + lrccache 9 + enhanced 12 + config 7 + ui 2 + main 1，含 -count=5 -race 稳定性），全量 build/vet/test -race 全绿
- [ ] 真机验收（待用户）：配置 api_key 后播放噪声标题曲目 → 歌词经 AI 兜底命中且清洗标题生效（「AI 匹配」标识已于 8-15 按用户要求移除，不再显示）；二次播放零请求（缓存命中）；无配置行为不变

## 追加需求（用户 8-15 反馈）：sync-only 歌词 + AI 标题全局展示覆盖

- [x] 用户确认：1A 全局只接受 sync 歌词（纯文本一律无歌词）；2A AI 识别标题/歌手全局替换展示
- [x] 实现：songToLyrics 删纯文本兜底（确定性 + AI 路径统一）；Lyrics 删 Plain 字段、UI 删 lyricsPlain 态；lrccache 删 .txt 只存 .lrc
- [x] 实现：Fetcher.Fetch 返回 FetchResult{Lyrics, Title, Artist}；AI 路径（live/缓存命中）携带清洗后歌名/歌手 → 控制栏/状态栏/队列当前项展示覆盖 + MPRIS onTrack 同步 + 切歌清空
- [x] 测试：lyrics 4 个新测试（纯文本拒绝×2、FetchResult 形状、AI 标题携带×2）+ ui 4 个（控制栏/状态栏/队列当前项/MPRIS 回调），全量 build/vet/test -race 全绿
- [x] 真机验收前置条件就绪（测试全绿；真机确认待用户）；AI 命中后全界面显示清洗标题

## 追加需求（用户 8-15 第二轮）：支持三方 OpenAI 兼容 API

- [x] config 加 base_url（缺省空 = 官方；model 可填三方模型名）+ Load 回落 + roundtrip 测试
- [x] OpenAIClient 空 baseURL 回落官方默认（此前会拼出 "/chat/completions" 坏 URL，已修）
- [x] main 接线 NewOpenAIClientWithBaseURL；docs 19.2 更新

## 追加需求（用户 8-15 第三轮）：AI 判断改为主路径

- [x] 用户确认：所有歌词请求都走 AI 判断（确定性优先 → AI 兜底命中率差）
- [x] 实现：EnhancedClient.Fetch 改 AI 优先——识别成功（缓存/single-flight）→ 歌词缓存 → 严格重查（≤3s）→ 确定性兜底（30s）→ 服务端错误透传；AI 失败/非歌曲/空标题 → 纯确定性（负缓存生效）；兜底命中入歌词缓存（AI 键）下次秒回
- [x] 测试：enhanced 测试全量重写（AI 命中确定性不跑、严格未命中兜底、非歌曲/AI 失败兜底、错误透传、双缓存、负缓存、并发、标题携带、plain 拒绝），全量 build/vet/test -race 全绿

## 追加需求（用户 8-15 第四轮）：中文歌词源链（lrclib → 网易云 → QQ）

- [x] 调研：网易云/QQ 音乐歌词接口实测匿名可用（无登录纯 GET，标准 LRC）；Musixmatch/Genius 中文覆盖差、酷我/酷狗需逆向——不采用
- [x] 实现：lyrics/netease.go（网易云搜索/歌词，毫秒→秒；QQ 客户端同文件分段，需 Referer）+ fetchCN 链（时长 ≤3s 筛选、源错误继续、命中入 LRC 缓存）；EnhancedClient.EnableCNSources 显式启用（main 注入真源、测试注入 mock）
- [x] 测试：cnlyrics 10 个（两源解析/空/纯文本/错误/链集成/时长/缓存），全量 build/vet/test -race 全绿
- [ ] 真机验收（待用户）：lrclib 无数据的歌（如薛之谦《病态》）经网易云/QQ 命中出歌词

## 追加需求（用户 8-15 第五轮）：文件日志系统（tmp 目录 + 级别 + 轮转）

- [x] 用户确认：A 方案 /tmp/music-tui.log 单文件；5MB 轮转保留 .1 一份；config 加 log.level（默认 info）
- [x] 实现：logger 包（级别过滤/时间戳格式/0600 权限/全局 mutex 并发安全/Init 失败静默降级；ParseLevel 大小写不敏感）
- [x] 实现：5MB 大小轮转（超限 → .1，旧 .1 替换）；config log.level（缺失/空/非法回落 "info"）
- [x] 实现：main 最先 Init（默认 info）→ loadConfig 后 SetLevel；6 处 stderr 损坏警告保留 + logger.Warn；4 处 log.Printf → logger.Warn
- [x] 接入：播放（beginPlay 缓存命中/连播/重试/跳过/暂停恢复/seek）、player（Play/Pause/重连/看门狗/end-file）、缓存（下载开始/完成/命中/淘汰/校验失败，evictIfOverLimit 去重）、取流（yt-dlp 搜索/歌单/下载摘要，header 只打键名）、歌词（AI 识别/缓存命中/中文源/兜底）约 72 处日志点
- [x] 审查：reviewer 两轮（P0 重试日志 nil 安全修复 + ParseLevel 大小写宽容 + 测试清理）
- [x] 测试：logger 8 个（过滤/格式/轮转/并发/降级/大小写）+ config 2 个，全量 build/vet/test -race 全绿
- [x] 用法：tail -f /tmp/music-tui.log（排查问题临时把 config.json 的 log.level 改 "debug"）
- [x] 状态栏中间段显示当前歌词行（用户反馈）：三段式 左名称 + 中歌词行（居中，无歌词留空）+ 右播放顺序；首页留空 ✅（commit 64e183f/595338b，已合并 master 7660640）
- [x] 状态栏歌词行高亮与首页歌词区一致（用户反馈）：提取共享 lyricActiveStyle（加粗 + 粉色 212），rebuildLyrics 与状态栏中间段共用 ✅（commit 092cde9，已合并 master）

---

## CPU 占用优化（2026-08-16，bugfix 会话）

- [x] P0-1 ProgressEvent 200ms 合并节流（progressThrottle，20fps→5fps 渲染）
- [x] P0-2 spinner tick 按需续发（spinnerTickCmd 工厂修复一次性 timer 死锁 + tickLive 防双链 + loading 显式复位）
- [x] P1-1 鼠标事件降级 WithMouseCellMotion（点击/滚轮/跨格移动保留）
- [x] P1-2 评估后实施：实测发现渲染成本仍高（ansistringWidth 26%+GC），实现中间区渲染缓存（middleCache，5 个失效点+命中路径测试）；lineProgressBar 缓存跳过（~20µs/帧可忽略）
- [x] 实测追加热点：MPRIS refreshNav 每事件 2 次 EmitTrue 广播（~3% CPU），值守卫修复（mpris 包，测试观测 SetMust 次数）
- [x] 测试：节流窗口单测 6 项 + spinner 状态机 7 项 + 中间区缓存 6 项 + 既有套件全绿（ui 114s、-race 关键组通过）
- [x] CPU 实测（同曲同协议 pidstat）：优化前播放中 10.40% → 优化后 3.33%；暂停 0.90-1.10%
- [x] 待办：用户实测确认（歌词/进度同步、鼠标点击、悬停高亮取舍）

---

## 多源歌词并发（2026-12-12，用户需求：加入酷狗/咪咕/lyrics.ovh 并与 lrclib 并发）

- [x] 用户确认源：酷狗（匿名 LRC，实测 krcs 检索 + lyrics.kugou.com 下载）、咪咕（search_all → resourceinfo length/lrcUrl → LRC 直链）、lyrics.ovh（纯文本兜底）
- [x] 实现：lyrics/kugou.go（BOM 容错、id|accesskey 编码）、lyrics/migu.go（详情补查时长、lrcUrl 直链、非法 URL 拒绝）、lyrics/lyricsovh.go（纯文本行清洗）
- [x] 实现：lyrics/multi.go —— MultiClient 并发竞争（lrclib + 各同步源，首个命中即取消其余）+ 纯文本兜底；fetchRace/fetchSyncedFrom 保留「时长过滤 → 差距升序 → 依次取词」语义
- [x] 实现：EnhancedClient 改为 inner MultiClient：严格查询 → 确定性兜底 → 纯文本（AI 标题优先）；同步源与 lrclib 并发；时长阈值统一 ±3s（确定性路径原 30s 放开会误配）
- [x] 实现：main 无 key 路径也启用 MultiClient（此前只有 AI 路径才用中文源）；UI 新增 lyricsPlain 态（静态展示、无高亮/偏移、可滚轮）
- [x] 测试：酷狗/咪咕/lyrics.ovh 客户端 8 项 + MultiClient 并发/兜底/错误透传 6 项 + UI 纯文本态 1 项；lyrics 包 -race 全绿、go vet 通过
- [ ] 待真机验收：原本 lrclib 无歌词的曲目经酷狗/咪咕命中；纯文本兜底正常展示；无 key 时也能命中中文源

## 误配修复（2026-12-12 用户反馈：中文歌《对手》匹配到西语歌《Rival》）

- [x] 根因：咪咕 search_all 对「对手 OPPONENT / Anson Tan」返回完全不相关的 Romeo Santos《Rival》（257s，目标 253.2s），旧确定性路径 30s 阈值 + 只比时长的选优把它当最佳候选
- [x] 修复 1：fetchSyncedFrom 增加相关性过滤——候选歌名与查询歌名归一化后必须相等或互为子串（单字只接受相等）
- [x] 修复 2：时长阈值全链路统一 ±3s（maxDurationDelta），删除宽阈值；歌手不匹配不再放宽
- [x] 修复 3：时长未知候选（QQ 联想接口）仅歌名+歌手双匹配才接受；AI 兜底时开放源改用 AI 清洗后的歌名/歌手
- [x] 修复 4：QQ 旧搜索接口返回 500 / musicu 需登录，改用仍匿名可用的 smartbox 联想搜索（无时长）
- [x] 测试：相关性/时长/未知时长用例新增，增强链路用例适配 ±3s；lyrics 包 -race 全绿

## 首页歌词缓存操作快捷键（2026-12-26，用户需求）

- [x] `Ctrl+Shift+I`：重新获取歌词——清除 AI 结果缓存与 LRC 缓存，从 AI 重新分析 title 开始完整重走（无 AI 时退化为确定性重取）
- [x] `Ctrl+Shift+O`：弹窗输入歌手/歌名后获取歌词（跳过 AI）；命中后写入手动键 LRC 缓存与 AI 映射，下次同曲直接复用手动结果
- [x] `Ctrl+Shift+P`：删除当前歌曲歌词缓存（AI 映射 + LRC 文件）并清空歌词/AI 标题展示
- [x] 测试：lyrics 新增 Refresh/FetchManual/DeleteCache + 缓存 Set/Delete 单测；ui 新增三快捷键/弹窗校验/仅首页生效/过期代际丢弃测试
- [x] 调整：AI/手动识别出歌曲信息后同步更新 MPRIS Metadata（SetTrack 对已广播的同曲 Metadata 立即重发；TrackStarted 前不提前广播）
