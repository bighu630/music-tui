// Package ui 实现 bubbletea 五页面（首页/队列/播放列表/搜索/历史）与全局事件路由。
package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"music-tui/cache"
	"music-tui/cover"
	"music-tui/history"
	"music-tui/local"
	"music-tui/logger"
	"music-tui/lyrics"
	"music-tui/lyricshm"
	"music-tui/model"
	"music-tui/player"
	"music-tui/playlists"
	"music-tui/preload"
	"music-tui/proto"
	"music-tui/queue"
	"music-tui/search"
	"music-tui/session"
	"music-tui/ytm"
)

// page 页面枚举（顺序即 Tab 栏从左到右的顺序）。
type page int

const (
	pageHome page = iota
	pageQueue
	pagePlaylists
	pageSearch
	pageHistory
)

// ---- 消息类型 ----

// spinnerTickCmd 创建一次全局 spinner 节拍命令（100ms，与 spinner.Dot 的
// 10FPS 对齐）。消息不带 ID/tag，两个页面（ID 路由会拒绝陌生 ID）都能消费。
//
// 注意：tea.Tick 的 timer 是一次性的，同一 cmd 实例第二次执行会永久阻塞
// （回归：曾用包级 var 缓存实例——首次执行消费 timer 后，后续续发全部死锁，
// spinner 冻结在首帧、加载中派生停止；bubbles v1.0.0 包级 spinner.Tick 则
// 无延时直接形成忙循环）。每次续发必须新建实例。
func spinnerTickCmd() tea.Cmd {
	return tea.Tick(100*time.Millisecond, func(time.Time) tea.Msg {
		return spinner.TickMsg{Time: time.Now()}
	})
}

// spinnerNeeded 是否存在活跃 spinner（首页歌词加载中 / 搜索 loading）。
// Track 为 nil 时不视为需要：播放失败后 lyricsState 可能残留 lyricsLoading，
// 但空态视图不渲染它（回归守卫，防 tick 空转）。
func (m Model) spinnerNeeded() bool {
	if m.searchPage.state == searchLoading {
		return true
	}
	return m.state.Track != nil && m.home.lyricsState == lyricsLoading
}

// armSpinnerTick 按需启动全局 spinner tick 链：链已存活（tickLive）时不重复
// 启动（100ms 窗口内多次加载起点会并发出多条链，渲染翻倍）；无活跃 spinner
// 且无加载进行中时不启动。返回更新后的模型与启动命令（无需启动时 nil）。
func (m Model) armSpinnerTick() (Model, tea.Cmd) {
	if m.tickLive || (!m.spinnerNeeded() && m.loadingSince.IsZero()) {
		return m, nil
	}
	m.tickLive = true
	return m, spinnerTickCmd()
}

// clearLoading 结束加载态：清空加载计时并复位首页"加载中…"提示。两字段必须
// 同步——tick 链停止后 loading 不再由 tick 派生，漏复位会永久显示加载中。
func (m Model) clearLoading() Model {
	m.loadingSince = time.Time{}
	m.home.loading = false
	return m
}

// playerEventMsg 由 waitForPlayerEvents cmd 从 Player 事件流注入。
type playerEventMsg struct {
	ev player.Event
}

// fallbackState 缓存兜底状态机。active：ErrorEvent 后等待下载完成（阻断 URL 重试，
// 避免与下载并发访问同一 URL 放大 403 风控——回归：连播未缓存下一首卡住）；
// beginPlay 注册的“仅监听”（WaitDone）不置 active。canceled：用户手动操作取消。
type fallbackState struct {
	active        bool
	trackID       string
	gen           int    // 发起时的播放代际（消息 gen 校验）
	hint          string // 原错误提示（放弃兜底时复用）
	isLoadTimeout bool   // 原错误类型（放弃兜底时复用）
	canceled      bool
}

// cacheFallbackDoneMsg 缓存下载完成（成功或失败都触发）；gen 不匹配/已取消则丢弃。
type cacheFallbackDoneMsg struct {
	trackID string
	gen     int
}

// cacheFallbackTimeoutMsg 兜底等待超时（fallbackWaitTimeout）：放弃等待，恢复现有重试链路。
type cacheFallbackTimeoutMsg struct {
	gen int
}

// stalledRestartDoneMsg 卡住自动重启结果：stalledRestartCmd 执行 player.Restart
// 后回投。gen=触发时的播放代际（用户换曲则视为过期丢弃）；err=重启失败原因；
// track=待重播曲目。重置计数等协调在 update 的 done 分支处理。
type stalledRestartDoneMsg struct {
	gen   int
	track model.Track
	err   error
}

// playResultMsg 播放结果（预留：异步播放改造时使用）。
// 注意：当前实现中 startPlay 同步调用 player.Play（见 startPlay 注释），
// 因此本消息当前无人生产；保留类型仅为兼容外部消息路由。
type playResultMsg struct {
	track model.Track
	err   error
}

// playerOpResultMsg 暂停/继续/seek 的结果。
type playerOpResultMsg struct {
	err error
}

// trackSelectedMsg 搜索页/历史页请求播放某首歌曲（替换语义）。
type trackSelectedMsg struct {
	track model.Track
}

// trackAppendMsg 搜索页/历史页请求把曲目追加到队尾（不打断当前播放）。
type trackAppendMsg struct {
	track model.Track
}

// trackInsertNextMsg 选择器请求把曲目插入到当前曲之后（下一首播放）。
type trackInsertNextMsg struct {
	track model.Track
}

// playTracksMsg 请求用整个列表替换队列并从第一首开始播放
// （搜索页播放列表/歌手分组的 p 键）。
type playTracksMsg struct {
	tracks []model.Track
	title  string
}

// tracksAppendMsg 批量追加到队尾（选择器批量加入队列）。
type tracksAppendMsg struct {
	tracks []model.Track
}

// tracksInsertNextMsg 批量插入到当前曲之后（保持原列表顺序）。
type tracksInsertNextMsg struct {
	tracks []model.Track
}

// openAddPickerMsg 用整批歌曲打开“添加到”选择器（播放列表/歌手分组的 a 键）。
type openAddPickerMsg struct {
	tracks []model.Track
	title  string
}

// lyricsResultMsg 歌词异步加载结果；title/artist 为 AI 识别出的清洗后
// 歌名/歌手（空 = 无 AI 信息，展示回落原始标题）。
type lyricsResultMsg struct {
	trackID string
	seq     int // 歌词请求代际（seq=0 兼容测试/旧消息；非 0 须等于当前代际）
	kind    lyricsRequestKind
	lyrics  *lyrics.Lyrics
	title   string
	artist  string
	err     error
}

// lyricsRequestKind 歌词请求来源：Auto = 切歌/恢复自动加载；Refresh =
// 首页 Ctrl+Shift+I（从 AI 重新分析 title）；Manual = 首页 Ctrl+Shift+O
// （手动输入歌名/歌手，不经 AI）。
type lyricsRequestKind int

const (
	lyricsRequestAuto lyricsRequestKind = iota
	lyricsRequestRefresh
	lyricsRequestManual
)

// coverResultMsg 封面异步下载结果。
type coverResultMsg struct {
	trackID string
	path    string
	err     error
}

// historyResultMsg 历史写入结果（add/remove/clear 共用）。
type historyResultMsg struct {
	err error
}

// resumeResultMsg 续播恢复结果（PlayPaused（含定位）成败）。
// fromCache 标记本次恢复是否命中本地缓存（命中 → 异步 LoadFailedError
// （onPlayerEvent）路径据此移除损坏缓存；IPC 层失败与文件无关，不删）。
type resumeResultMsg struct {
	err       error
	fromCache bool
}

// resumeInfo 待恢复的会话信息（NewModel 从 session 填充，Init 消费）。
type resumeInfo struct {
	track model.Track
	pos   float64
}

// ---- YT Music 异步结果消息（root 自身产出；页面消息见 playlists.go） ----

// ytVerifyDoneMsg VerifyLogin 异步结果。
type ytVerifyDoneMsg struct {
	err error
}

// ytSyncDoneMsg SyncAll 异步结果（部分失败时 results 含成功项）。
type ytSyncDoneMsg struct {
	results []ytm.SyncResult
	err     error
}

// ytImportDoneMsg ImportURL 异步结果。
type ytImportDoneMsg struct {
	res ytm.SyncResult
	err error
}

// ytRefreshDoneMsg SyncOne 异步结果。
type ytRefreshDoneMsg struct {
	res ytm.SyncResult
	err error
}

// ytVerifyCmd 异步校验登录（30s 超时）。
func ytVerifyCmd(c *ytm.Client) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return ytVerifyDoneMsg{err: c.VerifyLogin(ctx)}
	}
}

// ytSyncAllCmd 异步同步全部歌单。超时预算按歌单数动态分配：
// 先枚举歌单数 N（30s 超时），总预算 = 30s 枚举余量 + 30s×N 拉取，上限 10min
// （审查 m2：原固定 5min 在 >9 个歌单时可能误杀慢速网络下的合法同步）。
func ytSyncAllCmd(c *ytm.Client, pl *playlists.Store) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		remotes, err := c.ListPlaylists(ctx)
		cancel()
		if err != nil {
			return ytSyncDoneMsg{err: err}
		}
		budget := syncAllBudget(len(remotes))
		ctx, cancel = context.WithTimeout(context.Background(), budget)
		defer cancel()
		results, err := c.SyncAll(ctx, pl)
		return ytSyncDoneMsg{results: results, err: err}
	}
}

// syncAllBudget 按歌单数计算同步总预算：30s 枚举余量 + 每歌单 30s，上限 10min。
func syncAllBudget(n int) time.Duration {
	budget := 30*time.Second + 30*time.Second*time.Duration(n)
	if budget > 10*time.Minute {
		return 10 * time.Minute
	}
	return budget
}

// ytImportCmd 异步导入歌单 URL（2min 超时）。
func ytImportCmd(c *ytm.Client, pl *playlists.Store, url string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		res, err := c.ImportURL(ctx, pl, url)
		return ytImportDoneMsg{res: res, err: err}
	}
}

// ytRefreshCmd 异步刷新单个同步列表（2min 超时）。
func ytRefreshCmd(c *ytm.Client, pl *playlists.Store, playlistID string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		res, err := c.SyncOne(ctx, pl, playlistID)
		return ytRefreshDoneMsg{res: res, err: err}
	}
}

// ytVerifyErrorText 把登录验证错误映射为可操作的友好文案。
func ytVerifyErrorText(err error) string {
	switch {
	case errors.Is(err, ytm.ErrNotLoggedIn):
		return "登录无效，请重新导出 cookie"
	case errors.Is(err, ytm.ErrSessionInvalid):
		return "登录已失效，请重新导出 cookie"
	case errors.Is(err, ytm.ErrNoLogin):
		return "未配置登录"
	}
	return err.Error()
}

// ytInvalidAfterSync 按同步/导入/刷新结果更新验证失败标记：
// 成功 → 清除；ErrNotLoggedIn/ErrSessionInvalid → 置位；其他错误（网络等）→ 保持。
func ytInvalidAfterSync(prev bool, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ytm.ErrNotLoggedIn) || errors.Is(err, ytm.ErrSessionInvalid) {
		return true
	}
	return prev
}

// saveInterval 播放中自动保存会话的节流间隔。
const saveInterval = 5 * time.Second

// 播放失败自动重试：取流失败（如 YouTube 403 风控）多为瞬态错误，
// 重试 = 重新 loadfile = 重新取流拿新签名 URL，大概率恢复。
const maxPlayRetries = 2 // 每首曲目最多自动重试次数

// maxStallRestarts 卡住自动重启上限：file-loaded 后窗口内无推进（StalledEvent）
// 时重启 mpv 进程并重播，若仍卡住（第二次 StalledEvent）则放弃重启，走统一失败链
// （URL 重试 → 跳过/停止，toast 明确）——避免无限重启循环。值为“重启次数上限”，
// 1 = 重启一次后复查；仍卡住即交给失败链。
const maxStallRestarts = 1

// stallFailHint 卡住重启耗尽后的失败链提示文案。
const stallFailHint = "播放无进展（mpv 未开始推进）"

var retryBackoff = 2 * time.Second // 重试间隔（包级变量：测试可调小以缩短等待）

// fallbackWaitTimeout 缓存兜底等待下载完成的上限（包级变量：测试可调小）。
var fallbackWaitTimeout = 90 * time.Second

// Model 顶层模型：持有共享播放状态、播放队列与五个页面，负责全局按键、
// 页面切换、服务调用与结果路由。
type Model struct {
	player player.Player
	lyrics lyrics.Fetcher
	// lyricsSeq 歌词请求代际：每次发起歌词请求自增，结果消息携带发起时的
	// 代际；过期结果（手动/刷新/换曲后旧请求）丢弃，避免旧响应覆盖新结果。
	lyricsSeq int
	cover     *cover.Fetcher
	history   *history.Store
	queue     *queue.Queue
	session   *session.Store
	pl        *playlists.Store
	yt        *ytm.Client // YT Music 同步客户端；nil = 未集成（测试/降级）

	// ytdlpConfigured 是否已配置 yt-dlp cookie/headers（main 组装时注入）：
	// 未配置时取流风控类失败（YouTube 403/风控）的提示附加 YT Music 登录引导。
	ytdlpConfigured bool

	cache            *cache.Manager // 音频缓存（命中优先本地文件；未命中后台下载）
	playingFromCache bool           // 当前曲目是否播放自缓存文件（LoadFailed 时据此移除损坏条目）
	// backend 非 nil = 客户端模式（Linux 拆分后 TUI 只经 Backend 操作后台）。
	// nil = 本地模式（非 Linux 进程内现状，保留旧播放代码路径）。
	backend       proto.Backend
	backendEvents <-chan proto.Event
	// 客户端模式播放轮次跟踪：PlayGen 或曲目变化时重置首页并触发歌词/封面拉取
	// （对应本地模式 beginPlay 里的前端副作用）。
	clientLastPlayGen int
	clientLastTrackID string
	// 客户端模式歌词展示状态：歌词获取/AI 识别由 daemon 负责，经 Data.Lyrics
	// 推送；clientLyricsRev 记录已应用版本，避免无关 Data 变化时重放歌词。
	clientLyricsRev uint64
	lastLyrics      *proto.LyricsState
	// preloader 预加载调度器：队列播放时自动预下载"即将播放的下一首"到缓存
	//（TrackStarted 后触发，队列/模式/播放状态变更时联动重算；缓存未配置时 no-op）
	preloader *preload.Scheduler

	state    model.PlaybackState
	current  page
	width    int // 窗口宽度（分隔线按此宽度渲染，不写死）
	height   int // 页面 body 高度（WindowSizeMsg 时 = 窗口高度 - 4：顶部空行+Tab+分隔线 3 行 + 状态栏 1 行）
	hoverTab int // Tab 栏悬停标签下标（= page 枚举值）；-1 = 无悬停
	// toast 活跃 toast（单条覆盖；定时自动消失，不参与布局）。替代旧 lastError/notice 横幅。
	toast   *toast
	toastID uint64 // toast 自增 id：过期消息按 id 匹配，防误清被覆盖后的新 toast
	ended   bool   // 当前歌曲是否已播放结束/出错（空格语义：重播同曲而非 Resume）
	// loadingSince 当前曲目加载起始时刻（零值 = 非加载中）：beginPlay 设置，
	// TrackStarted/TrackEnded/Error 清除；spinner tick 据此派生首页"加载中…"
	// 提示（回归：连播未缓存下一首取流悬挂卡住时用户可感知）。
	loadingSince time.Time

	// tickLive 全局 spinner tick 链存活标记：tick 按需续发（无活跃 spinner/无
	// 加载进行中时停止 10fps 空转，CPU 热点 2）；armSpinnerTick 只在链死亡时
	// 重新启动，防止 100ms 窗口内多次加载起点（beginPlay 等）并发出多条 tick 链。
	tickLive bool

	// YT Music 同步状态（登录配置 + 同步中 + 验证失败标记；页面经 setYTSyncStatus 推入）
	ytLogin   ytm.LoginConfig
	ytSyncing bool
	// ytInvalid 最近一次 VerifyLogin 失败：状态区/设置页降级为「已登录（验证失败）」；
	// 初始启动未验证过为 false（配置存在即显示已登录，只有验证失败才降级）。
	ytInvalid bool
	// queueSkip 标记删除当前曲导致的指针解耦：mpv 仍播放被删曲目，
	// 但队列指针已顺延。下次 TrackEnded 应播放顺延曲目（不推进），
	// 避免跳过顺延曲目（回归：TestDeleteCurrentThenTrackEndedPlaysSlidTrack）。
	queueSkip bool

	// 播放失败自动重试状态
	retryCount int // 当前曲目已自动重试次数（新曲加载成功/结束/手动播放时重置）
	playGen    int // 播放代际计数器：每次 beginPlay 自增；过期重试消息（用户已换曲）丢弃
	// playStarted 当前曲目是否已开始播放（TrackStartedEvent 到达置 true；
	// beginPlay/恢复成功重置 false）——缓存兜底据此判断“mpv 未开始播放”时切本地。
	playStarted bool
	// fallback 缓存兜底状态：mpv URL 播放失败/未开始 + 缓存下载完成后改用本地文件播放。
	// 详见 fallbackState 注释。
	fallback fallbackState
	// stallRestarts 卡住自动重启已用次数：StalledEvent 递增；beginPlay/真正推进
	//（ProgressEvent>0）时清零（重启重播保留计数供上限判定，见 handleStall）。
	stallRestarts int
	// stallHopeless 卡住重启预算耗尽的曲目 ID 集合（跨播放轮持久）：这类曲目
	// “file-loaded 能到但永不推进”，对其反复重启纯属徒劳——后续每次遇到它不再重启，
	// 直接走统一失败链（retry×上限 → 跳过/停止）。清除：仅当该曲自己真正推进
	//（ProgressEvent>0）或用户手动重选（startPlay 清空）——健康的相邻曲目推进
	// 不解除（否则队列回绕时被健康曲洗掉标记 → 无限重启风暴，审查 P2）。
	stallHopeless map[string]bool
	// failedTracks 本轮取流失败（重试耗尽被跳过）的曲目 ID 集合：
	// 队列回绕时防止“失败→跳过→回绕→再失败”无限交替重播死循环
	// （回归：TestLoadFailAllTracksFailStopsLoop）。TrackStartedEvent 清空——
	// 任何曲目加载成功即视为新一轮，集合作废。
	failedTracks map[string]bool

	resume *resumeInfo // 续播恢复信息（NewModel 填充，Init 消费；nil = 无会话）
	// resuming 续播恢复进行中标记：恢复加载（PlayPaused 静默加载）撞取流失败时
	// 不自动重试（重试会走 beginPlay→Play()：发声、从 0:00、非暂停，静默丢弃
	// 恢复语义），保留“恢复播放失败”语义（回归：TestResumeLoadFailNoAutoRetry）。
	resuming bool
	lastSave time.Time // 最近一次自动保存会话的时刻（节流）

	home        homeModel
	searchPage  searchModel
	historyPage historyModel
	queuePage   queueModel
	plPage      playlistModel

	plPicker   *plPickerModel   // 全局 a 键“添加到”选择器；nil = 未打开
	lyricInput *lyricQueryModel // 首页 Ctrl+Shift+O 手动歌词输入框；nil = 未打开

	onTrack func(*model.Track) // 外部消费者（MPRIS）感知当前曲目；nil 安全

	// onCoverReady 封面异步下载完成回调（nil 安全）：曲目封面下载成功时触发，
	// 用于 MPRIS 重发带 file:// 缓存路径的 Metadata（首帧广播时缓存可能尚未
	// 就绪，见 mpris.Server.RefreshMetadata）。
	onCoverReady func()

	mprisCtrl *MprisController // MPRIS 控制器桥（NewModel 创建，main 注入 mpris 服务）
}

// NewModel 组装 UI。p/s 为接口（可注入 fake 测试），l/c/h/sess/pl/cm/yt 为具体服务，
// cm 为音频缓存管理器（nil = 未集成），yt 为 YT Music 同步客户端（nil = 未集成），
// onTrack 在播放状态变化时同步回调当前曲目（nil 表示无曲目；可为 nil）。
// onCoverReady 在封面异步下载完成后回调（nil 安全）：用于 MPRIS 重发带
// file:// 缓存路径的 Metadata（首帧广播时缓存可能尚未就绪）。
// ytdlpConfigured 表示已配置 yt-dlp cookie/headers（未配置且取流风控类失败时，
// 失败提示附加 YT Music 登录 cookie 配置引导）。
// 若 sess 存在已保存会话(队列 + 进度),同步恢复队列与播放状态(暂停态),
// mpv 的静默加载由 Init 返回的 resumeCmd 完成。
// lyricFile 为歌词行实时写入器(nil = 不启用,如测试环境)。
func NewModel(p player.Player, s search.SearchAdapter, l lyrics.Fetcher, c *cover.Fetcher, h *history.Store, sess *session.Store, pl *playlists.Store, cm *cache.Manager, yt *ytm.Client, onTrack func(*model.Track), onCoverReady func(), ytdlpConfigured bool, lyricFile *lyricshm.Writer) Model {

	m := Model{
		player:          p,
		lyrics:          l,
		cover:           c,
		history:         h,
		queue:           queue.New(),
		session:         sess,
		pl:              pl,
		cache:           cm,
		yt:              yt,
		onTrack:         onTrack,
		onCoverReady:    onCoverReady,
		ytdlpConfigured: ytdlpConfigured,
		current:         pageHome,
		hoverTab:        -1,
		failedTracks:    map[string]bool{},
		stallHopeless:   map[string]bool{},
		home:            newHomeModel(p),
		searchPage:      newSearchModel(s),
		historyPage:     newHistoryModel(),
		queuePage:       newQueueModel(),
		plPage:          newPlaylistModel(),
	}
	m.home.lyricFile = lyricFile
	// 预加载调度器随模型创建：cm 可为 nil（未配置缓存），Scheduler 内部已
	// 做 nil 安全 no-op（SetTarget 直接返回，worker 恒无目标）。
	m.preloader = preload.New(cm)
	// 续播恢复：会话存在且队列有当前曲目才恢复；否则丢弃会话从空态开始
	if st := sess.State(); st != nil {
		m.queue.Restore(st.Queue)
		if cur, ok := m.queue.Current(); ok {
			pos := st.Position
			if st.Ended {
				// 退出时已播完：有下一首则从下一首开头（暂停），否则当前曲从头
				if next, ok := m.queue.Next(); ok {
					cur = next
				}
				pos = 0
			}
			if pos < 0 {
				pos = 0
			}
			// 本地曲目元数据刷新：会话快照可能带陈旧 Duration=0（时长解析上线
			// 前扫描固化）。恢复走 PlayPaused 不经过 beginPlay，必须在此单独
			// 刷新——且必须放在 Ended 分支之后：Ended 且有下一首时 cur 被
			// queue.Next() 的陈旧快照覆盖（Next 返回队列内副本，Duration 仍为
			// 0），提前刷新会被丢弃，恢复的曲目仍 Duration=0——客户端守卫虽
			// 防住 lrclib /api/get 400，但 search 兜底按 30s 阈值过滤会把真实
			// 歌曲全部超限，静默无歌词。对最终 cur 统一刷新一次后，下方 pos
			// clamp 与恢复后的歌词请求均使用真实时长。失败沿用原值不阻断恢复。
			cur = refreshLocalMetadata(cur)
			// 上界 clamp：损坏但可解析的超大进度按曲目时长收口
			if cur.Duration > 0 && pos > cur.Duration {
				pos = cur.Duration
			}
			m.state = model.PlaybackState{Track: &cur, Position: pos, Duration: cur.Duration, Playing: false}
			m.home = m.home.resetForTrack(&cur)
			m.home = m.home.syncState(m.state)
			m.notifyTrack(&cur)
			m.resume = &resumeInfo{track: cur, pos: pos}
			// 续播恢复进行中。注：不能放在 Init——bubbletea 调用 Init 的是模型
			// 副本（值接收者修改不回流），标记须随恢复上下文在此一起设置。
			m.resuming = true
			// 预置节流基准：恢复后 loadfile 会触发 time-pos=0 的 ProgressEvent
			//（先于 Seek 定位到达），若 lastSave 为零值会立即触发保存，
			// 把磁盘上的恢复进度覆盖为 0（回归：TestResumeFirstProgressEventDoesNotOverwriteDisk）
			m.lastSave = time.Now()
		} else {
			// 队列无当前曲目（损坏/手改数据）：丢弃会话
			m.queue = queue.New()
		}
	}
	// MPRIS 控制器桥：必须在 queue 最终确定后创建（恢复失败分支会重建 queue）。
	// 方法签名与 mpris 包 controller 接口一致（隐式满足，编译期由 main 检查）。
	m.mprisCtrl = &MprisController{reqs: make(chan mprisReq, 16), q: m.queue}
	m = m.syncQueueViews()
	m.historyPage = m.historyPage.setEntries(h.Entries())
	m.plPage = m.plPage.setLists(pl.Lists())
	if yt != nil {
		// 初始 YT 状态：登录配置 + 既有同步映射（详情 r 刷新提示）
		m.ytLogin = yt.Login()
		m.plPage = m.plPage.setYTSyncStatus(m.ytLogin, false, false).setYTSyncs(yt.SyncEntries())
	}
	return m
}

// refreshPreload 重新计算并更新预加载目标：仅在"有当前曲目、未结束、非单曲循环"
// 时预载队列下一首（PeekNext）；其余情况（无当前/ended/RepeatOne/空队列）SetTarget(nil)。
//
// 额外门控——PeekNext 回绕返回当前曲自身（单曲队列）时不设目标：同 ID 曲目的
// 缓存已由当前曲 TrackStarted 的预热覆盖，预载纯属重复；且在 TrackStarted 之前
// （startPlay/切歌后立即刷新）预载当前曲会与 mpv 取流并发访问同一 URL，放大
// 403 风控（与"预热移后到 TrackStarted"同一回归动机）。
// 本地曲目（Source=local）不设目标：本地文件无需预下载，网络缓存对本地文件无意义。
//
// 调用点：TrackStartedEvent（预热当前曲之后）、全部队列形态变更（增/删/清/跳转/
// 替换）、模式切换（cycleMode）、播放停止（stopAfterEnd、ErrorEvent 置 ended 分支）、
// 失败跳过（skipFailedTrack 成功后立即）、重试期间队列被清空（retryPlayMsg 空队列
// 分支）——即所有"下一首候选"或"播放状态"可能变化之处。注意 Model 为值接收者：本方法只
// 更新 preloader（指针字段）的目标槽位，不依赖调用方副本的后续状态，
// 因此在"分支返回前"调用即可生效（scheduler 是共享指针）。
func (m Model) refreshPreload() {
	if m.ended || m.state.Track == nil || m.queue.Mode() == queue.RepeatOne {
		// 无当前曲/已结束/单曲循环：不预载（RepeatOne 下 mpv 无缝循环同曲，
		// queue 指针照常推进——预载"下一首"是浪费，当前曲 TrackStarted 已缓存）
		m.preloader.SetTarget(nil)
		return
	}
	if next, ok := m.queue.PeekNext(); ok && next.ID != m.state.Track.ID && next.Source != model.SourceLocal {
		m.preloader.SetTarget(&next)
		return
	}
	// 空队列、回绕到当前曲自身或下一首为本地曲目：无有效预载目标
	m.preloader.SetTarget(nil)
}

// Init 启动两个常驻 cmd：播放器事件监听 + spinner 全局 tick；
// 存在已保存会话时追加续播恢复 cmd（PlayPaused 静默加载并定位）。
// （不用包级 spinner.Tick：bubbles v1.0.0 的包级 Tick 无延时，会形成忙循环。）
func (m Model) Init() tea.Cmd {
	if m.backend != nil {
		// 客户端模式：不启动本地播放器/MPRIS 事件链，只订阅后台事件。
		return waitBackendEvent(m.backendEvents)
	}
	cmds := []tea.Cmd{waitForPlayerEvents(m.player), subscribeMprisReqs(m.mprisCtrl.reqs)}
	if m.resume != nil {
		cmds = append(cmds, resumeCmd(m))
	}
	// spinner 链不随 Init 启动：初始无 spinner/无加载，启动即空转浪费；
	// 加载起点（beginPlay/恢复成功/搜索 Enter）经 armSpinnerTick 按需启动。
	return tea.Batch(cmds...)
}

// Update 全局消息路由：先处理播放器事件/服务结果/全局按键，
// 其余消息委托给当前页面。
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	// 客户端模式：播放/队列/历史/歌单/YTM 等副作用消息统一转发给 Backend，
	// 本地模式（backend == nil）走下方原有实现（非 Linux 保持现状）。
	if m.backend != nil {
		if handled, m2, cmd := m.handleClientMsg(msg); handled {
			return m2, cmd
		}
	}
	switch msg := msg.(type) {
	case backendEventMsg:
		return m.onBackendEvent(msg.ev)

	case playerEventMsg:
		return m.onPlayerEvent(msg)

	case trackSelectedMsg:
		return m.startPlay(msg.track)

	case trackAppendMsg:
		// 追加到队尾：不打断当前播放，也不自动开播（队列为空时同样只入队）
		m.queue.Add(msg.track)
		// 队列形态变化：下一首候选已变，重新计算预加载目标
		m.refreshPreload()
		return m.syncQueueViews(), nil

	case trackInsertNextMsg:
		// 插入到当前曲之后（下一首播放）：不打断当前播放，也不自动开播
		m.queue.InsertNext(msg.track)
		// 队列形态变化：下一首候选已变，重新计算预加载目标
		m.refreshPreload()
		return m.syncQueueViews(), nil

	case tracksAppendMsg:
		for _, tr := range msg.tracks {
			m.queue.Add(tr)
		}
		m.refreshPreload()
		return m.syncQueueViews(), nil

	case tracksInsertNextMsg:
		// 逆序逐首插入到当前曲之后，保证最终顺序与列表顺序一致。
		for i := len(msg.tracks) - 1; i >= 0; i-- {
			m.queue.InsertNext(msg.tracks[i])
		}
		m.refreshPreload()
		return m.syncQueueViews(), nil

	case playTracksMsg:
		return m.startPlayList(msg.tracks, msg.title)

	case openAddPickerMsg:
		if len(msg.tracks) == 0 {
			m, cmd := m.showToast("该列表没有可添加的歌曲", toastError)
			return m, cmd
		}
		m.hoverTab = -1
		m.plPicker = newPlPickerTracks(m.pl, msg.tracks, msg.title)
		return m, nil

	case queuePlayMsg:
		// 队列页 Enter：跳转语义——保留队列其余曲目，仅把当前指针
		// 移到所选曲目并播放（与搜索/历史的替换语义区分）。
		if !m.queue.JumpTo(msg.index) {
			return m, nil
		}
		m.retryCount = 0    // 手动跳转播放：全新重试预算
		m.queueSkip = false // 跳转即重新对齐，解除删除解耦标记
		m.current = pageHome
		m2, cmd := m.playQueueTrack()
		// 跳转 = 当前曲变更：在返回的新副本上重算预加载目标
		//（scheduler 为指针，目标槽位更新对副本同样生效）
		m2.refreshPreload()
		return m2, cmd

	case prevTrackMsg:
		// 上一首（首页 , 键 / ⏮ 按钮）：手动操作重置重试预算并解除删除解耦标记
		if tr, ok := m.queue.Prev(); ok {
			m.retryCount = 0
			m.queueSkip = false
			m.current = pageHome
			m2, cmd := m.beginPlay(tr)
			m2.refreshPreload() // 切歌后重算预加载目标（返回副本上生效）
			return m2, cmd
		}
		return m, nil

	case nextTrackMsg:
		// 下一首（首页 . 键 / ⏭ 按钮）：同上
		if tr, ok := m.queue.Next(); ok {
			m.retryCount = 0
			m.queueSkip = false
			m.current = pageHome
			m2, cmd := m.beginPlay(tr)
			m2.refreshPreload() // 切歌后重算预加载目标（返回副本上生效）
			return m2, cmd
		}
		return m, nil

	case togglePlayMsg:
		return m.togglePlay()

	case toggleModeMsg:
		return m.cycleMode()

	case queueDeleteMsg:
		// 删除当前曲目时 mpv 仍播放被删曲目（不打断），队列指针已顺延：
		// 记录解耦标记，下次 TrackEnded 播放顺延曲目而非推进。
		if idx := m.queue.CurrentIndex(); idx >= 0 && msg.index == idx {
			m.queueSkip = true
		}
		m.queue.Remove(msg.index)
		m.refreshPreload() // 删除后下一首候选可能变化：重新计算预加载目标
		return m.syncQueueViews(), nil

	case queueClearMsg:
		m.queue.Clear()
		m.queueSkip = false
		m.refreshPreload() // 队列清空：无下一首可预载（当前曲若仍在播则清空目标）
		return m.syncQueueViews(), nil

	case queueModeMsg:
		// 队列页 s 键：与首页模式按钮共用三态循环
		return m.cycleMode()

	case mprisReqMsg:
		return m.handleMprisReq(msg.req)

	case queueMoveMsg:
		// 队列页移动模式：把 from 下标曲目移到最终下标 to（currentIdx 跟随
		// 同一首歌）。非法（越界/from==to）由 queue.Move 拒绝，忽略。
		if !m.queue.Move(msg.from, msg.to) {
			return m, nil
		}
		m.refreshPreload() // 移动跨越当前曲时"下一首"候选变化
		return m.syncQueueViews(), nil

	case plLoadMsg:
		// 播放列表详情 Enter：整列表替换进队列，从选中曲开始播放
		// （替换语义同 startPlay：清空队列 → 新队列 → 播放）。
		// 列表存在性须用 Lists() 遍历判断：Tracks 对“空列表”同样返回 nil，
		// 不能据此报“不存在”（空列表加载 = 清空队列，UI 不可达，防御即可）。
		exists := false
		for _, l := range m.pl.Lists() {
			if l.Name == msg.name {
				exists = true
				break
			}
		}
		if !exists {
			m, cmd := m.showToast("播放列表「"+msg.name+"」不存在", toastError)
			return m, cmd
		}
		m.queue.ReplaceAll(m.pl.Tracks(msg.name), msg.index)
		m.retryCount = 0    // 手动播放：全新重试预算
		m.queueSkip = false // 替换即重新对齐，解除删除解耦标记
		m.current = pageHome
		m = m.syncQueueViews()
		m2, cmd := m.playQueueTrack()
		m2.refreshPreload() // 整列表替换 = 队列形态变更：重新计算预加载目标
		return m2, cmd

	case plCreateMsg:
		if _, err := m.pl.Create(msg.name); err != nil {
			m, cmd := m.showToast("新建播放列表失败: "+err.Error(), toastError)
			m.plPage = m.plPage.setLists(m.pl.Lists())
			return m, cmd
		}
		m.plPage = m.plPage.exitNaming() // 成功退出命名输入；失败保留输入便于修改
		m.plPage = m.plPage.setLists(m.pl.Lists())
		return m, nil

	case plRenameMsg:
		if err := m.pl.Rename(msg.oldName, msg.newName); err != nil {
			m, cmd := m.showToast("重命名失败: "+err.Error(), toastError)
			m.plPage = m.plPage.setLists(m.pl.Lists())
			return m, cmd
		}
		m.plPage = m.plPage.exitNaming()
		m.plPage = m.plPage.setLists(m.pl.Lists())
		return m, nil

	case plDeleteMsg:
		if err := m.pl.Delete(msg.name); err != nil {
			m, cmd := m.showToast("删除播放列表失败: "+err.Error(), toastError)
			m.plPage = m.plPage.setLists(m.pl.Lists())
			return m, cmd
		}
		m.plPage = m.plPage.setLists(m.pl.Lists())
		return m, nil

	case plRemoveTrackMsg:
		if err := m.pl.RemoveTrack(msg.name, msg.index); err != nil {
			m, cmd := m.showToast("移除歌曲失败: "+err.Error(), toastError)
			m.plPage = m.plPage.setLists(m.pl.Lists())
			return m, cmd
		}
		m.plPage = m.plPage.setLists(m.pl.Lists())
		return m, nil

	case plLocalAddMsg:
		// 本地目录导入：输入目录路径 → 自动新建「本地-<目录名>」列表并导入
		// （不依赖概览选中列表）。同步执行（毫秒级，测试亦依赖同步语义）；
		// 大型目录/NFS 等慢挂载下可能短暂冻结 UI，属有意取舍。成功退出输入框
		// 并刷新列表页；失败（路径不存在/非目录/扫描失败/列表重名/AddTracks
		// 错误）仅 toastError——页面提交后留在输入模式，用户可直接改路径重试
		// （对比 u 导入：失败需重新按 u）。
		path := strings.TrimSpace(msg.path)
		if path == "" {
			return m, nil
		}
		info, err := os.Stat(path)
		if err != nil {
			if os.IsNotExist(err) {
				m, cmd := m.showToast(fmt.Sprintf("路径不存在: %s", path), toastError)
				return m, cmd
			}
			m, cmd := m.showToast(err.Error(), toastError)
			return m, cmd
		}
		if !info.IsDir() {
			m, cmd := m.showToast(fmt.Sprintf("仅支持目录路径: %s", path), toastError)
			return m, cmd
		}
		// Clean 先处理尾部斜杠（如 "/a/b/" → base="b"）；根/当前目录退化时
		// Base 为 "/"、"."、".."，无目录名可取 → 报错留在输入框，
		// 避免生成「本地-/」类怪名。防护先于 Scan：根路径退化（/、.、..）
		// 不应触发全盘递归扫描（输入 "/" 会遍历整个文件系统，同步冻结 UI），
		// 纯字符串操作零 I/O。
		base := filepath.Base(filepath.Clean(path))
		if base == "/" || base == "." || base == ".." {
			m, cmd := m.showToast(fmt.Sprintf("无法从该路径生成列表名: %s", path), toastError)
			return m, cmd
		}
		tracks, err := local.Scan(path)
		if err != nil {
			m, cmd := m.showToast(err.Error(), toastError)
			return m, cmd
		}
		listName := "本地-" + base
		if _, err := m.pl.Create(listName); err != nil {
			// 已存在同名列表：报错留在输入框，用户换路径/改名重试
			m, cmd := m.showToast(err.Error(), toastError)
			return m, cmd
		}
		if err := m.pl.AddTracks(listName, tracks); err != nil {
			// 回滚新建的空列表，避免残留空列表导致用户重输同一路径撞「已存在同名列表」死锁；
			// Delete 失败（写盘错误）忽略——尽力而为
			_ = m.pl.Delete(listName)
			m, cmd := m.showToast("添加失败: "+err.Error(), toastError)
			return m, cmd
		}
		m.plPage = m.plPage.exitLocalAdd()
		m.plPage = m.plPage.setLists(m.pl.Lists())
		m, cmd := m.showToast(fmt.Sprintf("已从 %s 添加 %d 首到「%s」", path, len(tracks), listName), toastSuccess)
		return m, cmd

	// ---- YT Music 同步编排 ----

	case ytLoginMsg:
		// 浏览器方式登录提交：保存配置 → 异步验证
		if m.yt == nil {
			return m, nil
		}
		if err := m.yt.SetLogin(msg.cfg); err != nil {
			m, cmd := m.showToast("保存登录配置失败: "+err.Error(), toastError)
			return m, cmd
		}
		m.ytLogin = m.yt.Login()
		m.ytInvalid = false // 新配置未验证
		m.plPage = m.plPage.setYTSyncStatus(m.ytLogin, m.ytSyncing, m.ytInvalid)
		m, cmd := m.showToast("已保存登录配置，验证中…", toastInfo)
		return m, tea.Batch(cmd, ytVerifyCmd(m.yt))

	case ytLoginFileMsg:
		// cookies.txt 方式：校验文件可读 → 保存配置 → 异步验证
		if m.yt == nil {
			return m, nil
		}
		path := strings.TrimSpace(msg.path)
		if path == "" {
			return m, nil
		}
		if _, err := os.Stat(path); err != nil {
			m, cmd := m.showToast("cookies.txt 不可读: "+err.Error(), toastError)
			return m, cmd
		}
		cfg := ytm.LoginConfig{Method: ytm.MethodCookiesFile, CookiesPath: path}
		if err := m.yt.SetLogin(cfg); err != nil {
			m, cmd := m.showToast("保存登录配置失败: "+err.Error(), toastError)
			return m, cmd
		}
		m.ytLogin = m.yt.Login()
		m.ytInvalid = false // 新配置未验证
		m.plPage = m.plPage.setYTSyncStatus(m.ytLogin, m.ytSyncing, m.ytInvalid)
		m, cmd := m.showToast("已保存登录配置，验证中…", toastInfo)
		return m, tea.Batch(cmd, ytVerifyCmd(m.yt))

	case ytLoginPasteMsg:
		// 粘贴 Cookie 方式：落盘 cookies 文件 + 保存配置 → 异步验证
		if m.yt == nil {
			return m, nil
		}
		text := strings.TrimSpace(msg.text)
		if text == "" {
			return m, nil
		}
		if _, err := m.yt.SetPastedLogin(text); err != nil {
			m, cmd := m.showToast("保存登录配置失败: "+err.Error(), toastError)
			return m, cmd
		}
		m.ytLogin = m.yt.Login()
		m.ytInvalid = false // 新配置未验证
		m.plPage = m.plPage.setYTSyncStatus(m.ytLogin, m.ytSyncing, m.ytInvalid)
		m, cmd := m.showToast("已保存登录配置，验证中…", toastInfo)
		return m, tea.Batch(cmd, ytVerifyCmd(m.yt))

	case ytLogoutMsg:
		// 退出登录：清除配置 + 页面状态复位
		if m.yt == nil {
			return m, nil
		}
		if err := m.yt.ClearLogin(); err != nil {
			m, cmd := m.showToast("退出登录失败: "+err.Error(), toastError)
			return m, cmd
		}
		m.ytLogin = ytm.LoginConfig{}
		m.ytInvalid = false
		m.plPage = m.plPage.setYTSyncStatus(m.ytLogin, m.ytSyncing, m.ytInvalid)
		m, cmd := m.showToast("已退出 YT Music 登录", toastSuccess)
		return m, cmd

	case ytVerifyDoneMsg:
		// 验证结果：无论成败刷新页面登录状态；失败时状态区/设置页降级展示
		if m.yt == nil {
			return m, nil // 防御：未集成 yt 时丢弃结果
		}
		m.ytInvalid = msg.err != nil
		var cmd tea.Cmd
		if msg.err != nil {
			m, cmd = m.showToast(ytVerifyErrorText(msg.err), toastError)
		} else {
			m, cmd = m.showToast("YT Music 登录有效", toastSuccess)
		}
		m.ytLogin = m.yt.Login()
		m.plPage = m.plPage.setYTSyncStatus(m.ytLogin, m.ytSyncing, m.ytInvalid)
		return m, cmd

	case ytSyncAllMsg:
		// 同步全部：同步中忽略重复触发
		if m.yt == nil || m.ytSyncing {
			return m, nil
		}
		m.ytSyncing = true
		m.plPage = m.plPage.setYTSyncStatus(m.ytLogin, true, m.ytInvalid)
		return m, ytSyncAllCmd(m.yt, m.pl)

	case ytSyncDoneMsg:
		if m.yt == nil {
			return m, nil // 防御：未集成 yt 时丢弃结果
		}
		m.ytSyncing = false
		m.ytInvalid = ytInvalidAfterSync(m.ytInvalid, msg.err)
		m.plPage = m.plPage.setYTSyncStatus(m.ytLogin, false, m.ytInvalid)
		if msg.err != nil {
			m, cmd := m.showToast("同步失败: "+msg.err.Error(), toastError)
			// 部分失败也刷新（成功项已入库）
			m.plPage = m.plPage.setLists(m.pl.Lists())
			m.plPage = m.plPage.setYTSyncs(m.yt.SyncEntries())
			return m, cmd
		}
		total := 0
		for _, r := range msg.results {
			total += r.TrackCount
		}
		m, cmd := m.showToast(fmt.Sprintf("已同步 %d 个歌单 · 共 %d 首", len(msg.results), total), toastSuccess)
		// 部分失败也刷新（成功项已入库）
		m.plPage = m.plPage.setLists(m.pl.Lists())
		m.plPage = m.plPage.setYTSyncs(m.yt.SyncEntries())
		return m, cmd

	case ytImportMsg:
		// URL 导入：同步/导入中忽略重复触发；空 URL 忽略
		if m.yt == nil || m.ytSyncing {
			return m, nil
		}
		url := strings.TrimSpace(msg.url)
		if url == "" {
			return m, nil
		}
		m.ytSyncing = true
		m.plPage = m.plPage.setYTSyncStatus(m.ytLogin, true, m.ytInvalid)
		return m, ytImportCmd(m.yt, m.pl, url)

	case ytImportDoneMsg:
		if m.yt == nil {
			return m, nil // 防御：未集成 yt 时丢弃结果
		}
		m.ytSyncing = false
		m.ytInvalid = ytInvalidAfterSync(m.ytInvalid, msg.err)
		m.plPage = m.plPage.setYTSyncStatus(m.ytLogin, false, m.ytInvalid)
		if msg.err != nil {
			m, cmd := m.showToast("导入失败: "+msg.err.Error(), toastError)
			return m, cmd
		}
		m, cmd := m.showToast(fmt.Sprintf("已导入「%s」%d 首", msg.res.Remote.Title, msg.res.TrackCount), toastSuccess)
		m.plPage = m.plPage.setLists(m.pl.Lists())
		m.plPage = m.plPage.setYTSyncs(m.yt.SyncEntries())
		return m, cmd

	case ytRefreshMsg:
		// 详情 r：仅 YT 同步列表可刷新；同步中忽略
		if m.yt == nil || m.ytSyncing {
			return m, nil
		}
		playlistID := ""
		found := false
		for _, e := range m.yt.SyncEntries() {
			if e.ListName == msg.listName {
				playlistID = e.PlaylistID
				found = true
				break
			}
		}
		if !found {
			m, cmd := m.showToast("该列表不是 YT Music 同步列表", toastError)
			return m, cmd
		}
		m.ytSyncing = true
		m.plPage = m.plPage.setYTSyncStatus(m.ytLogin, true, m.ytInvalid)
		return m, ytRefreshCmd(m.yt, m.pl, playlistID)

	case ytRefreshDoneMsg:
		if m.yt == nil {
			return m, nil // 防御：未集成 yt 时丢弃结果
		}
		m.ytSyncing = false
		m.ytInvalid = ytInvalidAfterSync(m.ytInvalid, msg.err)
		m.plPage = m.plPage.setYTSyncStatus(m.ytLogin, false, m.ytInvalid)
		if msg.err != nil {
			m, cmd := m.showToast("刷新失败: "+msg.err.Error(), toastError)
			return m, cmd
		}
		m, cmd := m.showToast(fmt.Sprintf("已刷新「%s」%d 首", msg.res.ListName, msg.res.TrackCount), toastSuccess)
		m.plPage = m.plPage.setLists(m.pl.Lists())
		m.plPage = m.plPage.setYTSyncs(m.yt.SyncEntries())
		return m, cmd

	case playResultMsg:
		// 预留分支：若未来把 player.Play 改回异步 cmd，此分支处理其失败结果。
		// 当前 startPlay 同步调用 Play，本分支不会触发。
		if msg.err != nil {
			m, cmd := m.showToast("播放失败: "+msg.err.Error(), toastError)
			m.state.Playing = false
			m.home = m.home.syncState(m.state)
			return m, cmd
		}
		return m, nil

	case playerOpResultMsg:
		if msg.err != nil {
			m, cmd := m.showToast(msg.err.Error(), toastError)
			return m, cmd
		}
		return m, nil

	case retryPlayMsg:
		// 取流失败自动重试（retryPlayCmd 延迟触发）：代际不匹配说明用户
		// 已手动换曲/重播，丢弃过期重试；匹配则重走播放流程（状态一致性）。
		if msg.gen != m.playGen {
			return m, waitForPlayerEvents(m.player)
		}
		// 重试与队列当前状态重新对齐：删除当前曲已使指针顺延，残留标记
		// 会让 TrackEnded 重复播放顺延曲目（回归：TestRetryPlayClearsQueueSkip）。
		m.queueSkip = false
		if _, ok := m.queue.Current(); !ok {
			// 重试等待期间队列被清空/删光：无曲可播，停止重试
			//（避免“正在自动重试”toast 悬挂）。
			m.ended = true
			m.refreshPreload() // ended 门控：清空预加载目标
			m, cmd := m.showToast("播放失败：队列已清空，已停止自动重试", toastError)
			m.state.Playing = false
			m.home = m.home.syncState(m.state)
			return m, tea.Batch(cmd, waitForPlayerEvents(m.player))
		}
		m2, cmd := m.playQueueTrack()
		return m2, tea.Batch(cmd, waitForPlayerEvents(m.player))

	case cacheFallbackDoneMsg:
		// 监听身份校验：代际不匹配（用户已切歌/重播）或已取消（用户暂停）→ 丢弃
		if msg.gen != m.playGen || m.fallback.canceled || m.fallback.trackID != msg.trackID {
			return m, waitForPlayerEvents(m.player)
		}
		if m.state.Track == nil || m.state.Track.ID != msg.trackID {
			return m, waitForPlayerEvents(m.player)
		}
		// 已开始播放/已播本地/已结束/当前曲已被删除（queueSkip）→ 无需兜底，丢弃
		if m.playStarted || m.playingFromCache || m.ended || m.queueSkip {
			return m, waitForPlayerEvents(m.player)
		}
		if path, ok := m.cache.Lookup(msg.trackID); ok {
			logger.Warn("缓存下载完成，改用本地文件: %s", path)
			m2, cmd := m.beginPlay(*m.state.Track)
			m2, tcmd := m2.showToast("已改用缓存文件播放", toastSuccess)
			return m2, tea.Batch(cmd, tcmd, waitForPlayerEvents(m.player))
		}
		// 下载失败（信号关闭但未命中）：若处于兜底等待 → 放弃，走现有重试链路（原错误提示）
		if m.fallback.active {
			m.fallback.active = false
			return m.retryOrSkipLoadFailure(m.fallback.hint, m.fallback.isLoadTimeout, []tea.Cmd{waitForPlayerEvents(m.player)})
		}
		return m, waitForPlayerEvents(m.player)

	case cacheFallbackTimeoutMsg:
		// 丢弃：代际不匹配/兜底未激活/已开始播放（悬挂恢复，P1 回归：
		// TestCacheFallbackTrackStartedResetsActive）/已结束
		if msg.gen != m.playGen || !m.fallback.active || m.playStarted || m.ended {
			return m, waitForPlayerEvents(m.player)
		}
		logger.Warn("缓存兜底等待超时(%s)，恢复自动重试", fallbackWaitTimeout)
		m.fallback.active = false
		return m.retryOrSkipLoadFailure(m.fallback.hint, m.fallback.isLoadTimeout, []tea.Cmd{waitForPlayerEvents(m.player)})

	case stalledRestartDoneMsg:
		// 代际不匹配：用户已换曲/重播（beginPlay 自增 playGen）→ 丢弃。
		// 用户的新 beginPlay 已重置 stallRestarts（新曲预算正常）；重启本身已由
		// Restart（若已执行）完成，不重播旧曲。
		if msg.gen != m.playGen {
			return m, waitForPlayerEvents(m.player)
		}
		if msg.err != nil {
			// 重启失败（mpv 起不来/重连失败）：按加载失败处理，走统一失败链。
			logger.Warn("播放器重启失败: %v", msg.err)
			m.stallRestarts = 0
			return m.retryOrSkipLoadFailure("播放器重启失败", false, []tea.Cmd{waitForPlayerEvents(m.player)})
		}
		// 重启成功 → 重播同曲：走 beginPlay 全链路（状态/SetLoop/notifyTrack/缓存监听
		// 一致）；beginPlay 会清零 stallRestarts，此处回填保留计数供上限判定
		//（否则重播后再卡永不触发上限，回归：TestStallRestartExhaustedFallsToRetryChain）。
		kept := m.stallRestarts
		track := msg.track
		logger.Info("播放器已重启，重播同曲: %s - %s (id=%s)", track.Title, track.Artist, track.ID)
		m2, cmd := m.beginPlay(track)
		if m2.state.Track == nil {
			// beginPlay 失败路径（Play 报错）：已复位为空态 + 错误 toast，无需回填。
			return m2, tea.Batch(cmd, waitForPlayerEvents(m.player))
		}
		m2.stallRestarts = kept
		return m2, tea.Batch(cmd, waitForPlayerEvents(m.player))

	case resumeResultMsg:
		// 命中/未命中标记回填（成功分支据此在异步 LoadFailed 时移除损坏缓存）。
		m.playingFromCache = msg.fromCache
		if msg.err != nil {
			// 恢复失败：状态重置（当前曲播放不了），但队列保留展示——用户仍
			// 可查看/跳转播放其他曲目；磁盘会话保留，下次启动重试（mpv 瞬时
			// 故障可恢复），用户播放新曲或退出时自然覆盖/清除。
			// 注意：不依据 fromCache 移除缓存条目——IPC 层错误（PlayPaused 命令
			// 失败）只代表命令未被 mpv 接受（连接/参数瞬态问题），与缓存文件损坏
			// 无关（坏文件 mpv 会接受 loadfile 后异步报 end-file error）；删除健康
			// 缓存有害，真实损坏由异步 LoadFailedError 路径处理。
			m.resuming = false   // 恢复上下文作废
			m = m.clearLoading() // 恢复失败：无加载中提示
			m, cmd := m.showToast("恢复播放失败: "+msg.err.Error(), toastError)
			m.state = model.PlaybackState{}
			m.home = m.home.syncState(m.state)
			m.queueSkip = false
			m.notifyTrack(nil)
			return m.syncQueueViews(), cmd
		}
		// 恢复成功：暂停态也加载歌词/封面展示。
		// 注意：不在成功分支清除 resuming——PlayPaused 的 IPC 成功只代表
		// 命令被接受，mpv 异步取流失败（end-file error → LoadFailedError）随后
		// 才到；resuming 须保持到 TrackStartedEvent（加载真成功）或
		// LoadFailedError（真失败）或 beginPlay（用户新意图）。
		if m.state.Track == nil {
			return m, nil
		}
		// 恢复加载进行中：取流可能悬挂（网络曲目加载窗口达数秒），首页显示
		// "⏳ 加载中…"（2s 未收到 TrackStarted 即提示）——恢复路径此前无加载
		// 提示（loadingSince 只在 beginPlay 设置，审查 P2-1）。TrackStartedEvent
		// 到达时统一清除（现有分支已清），失败分支已置零。
		m.loadingSince = time.Now()
		// 恢复加载进行中：mpv 未开始播放（TrackStartedEvent 到达统一置 true），
		// 缓存兜底监听（beginPlay 的 WaitDone）在恢复期间到达时据此判断。
		m.playStarted = false
		// 恢复成功：按当前模式补 SetLoop（beginPlay 有显式 SetLoop，恢复路径
		// 此前漏设——单曲循环模式下恢复会丢失 mpv loop-file 语义；回归：
		// TestResumeSuccessSetsLoopPerMode）。失败仅记 toast 不阻断恢复。
		var loopCmd tea.Cmd
		if err := m.player.SetLoop(m.queue.Mode() == queue.RepeatOne); err != nil {
			m, loopCmd = m.showToast("设置循环失败: "+err.Error(), toastError)
		}
		m.lyricsSeq++
		seq := m.lyricsSeq
		m, tcmd := m.armSpinnerTick() // 恢复加载进行中：启动 tick 链（加载中派生 + 歌词 spinner）
		return m, tea.Batch(
			loopCmd,
			fetchLyricsCmd(m.lyrics, *m.state.Track, seq, lyricsRequestAuto),
			fetchCoverCmd(m.cover, *m.state.Track),
			tcmd,
		)

	case searchResultsMsg:
		m.searchPage = m.searchPage.withResults(msg)
		return m, nil

	case playlistTracksMsg:
		m.searchPage = m.searchPage.withPlaylistTracks(msg)
		if msg.err != nil {
			if msg.play || msg.add {
				m, cmd := m.showToast("播放列表加载失败: "+msg.err.Error(), toastError)
				return m, cmd
			}
			return m, nil
		}
		if msg.play {
			if m.backend != nil {
				if err := m.backend.PlayTracks(msg.tracks, 0, msg.title); err == nil {
					m.current = pageHome
				}
				return m, nil
			}
			return m.startPlayList(msg.tracks, msg.title)
		}
		if msg.add {
			if m.backend != nil {
				m.plPicker = newPlPickerTracksClient(m.backend, m.plPage.lists, msg.tracks, msg.title)
				return m, nil
			}
			m.plPicker = newPlPickerTracks(m.pl, msg.tracks, msg.title)
		}
		return m, nil

	case artistTracksMsg:
		m.searchPage = m.searchPage.withArtistTracks(msg)
		if msg.err != nil {
			if msg.play || msg.add {
				m, cmd := m.showToast("歌手歌曲加载失败: "+msg.err.Error(), toastError)
				return m, cmd
			}
			return m, nil
		}
		if msg.play {
			if m.backend != nil {
				if err := m.backend.PlayTracks(msg.tracks, 0, msg.title); err == nil {
					m.current = pageHome
				}
				return m, nil
			}
			return m.startPlayList(msg.tracks, msg.title)
		}
		if msg.add {
			if m.backend != nil {
				m.plPicker = newPlPickerTracksClient(m.backend, m.plPage.lists, msg.tracks, msg.title)
				return m, nil
			}
			m.plPicker = newPlPickerTracks(m.pl, msg.tracks, msg.title)
		}
		return m, nil

	case lyricsResultMsg:
		// 过期结果（已切歌/歌词请求代际落后）丢弃：手动刷新或切歌后，
		// 旧请求的响应不得覆盖新结果。
		if m.state.Track != nil && msg.trackID == m.state.Track.ID &&
			(msg.seq == 0 || msg.seq == m.lyricsSeq) {
			// 非 NotFound 错误（lrclib 超时/服务端错误）打日志便于诊断：
			// AI 识别失败已在 lyrics 包打印，此处覆盖 lrclib 链。
			if msg.err != nil && !errors.Is(msg.err, lyrics.ErrNotFound) {
				logger.Warn("歌词拉取失败（多源歌词链）: %v", msg.err)
			}
			m.home = m.home.setLyrics(msg.err, msg.lyrics)
			// 用户主动刷新/手动指定：标题覆盖始终以最新结果为准（空 = 清除
			// 旧覆盖，避免刷新后残留旧 AI 标题）；自动加载维持原行为（有 AI
			// 清洗结果才覆盖）。
			if msg.kind != lyricsRequestAuto || (msg.err == nil && msg.title != "") {
				// AI/手动识别结果：全局展示覆盖（控制栏/状态栏/队列当前项）
				// + MPRIS 回调（onTrack 以清洗后曲目副本重发；mpris 服务端
				// 仅 TrackStartedEvent 发布元数据，实际保持原始标题，见 19.8）。
				m.home = m.home.setAITrack(msg.title, msg.artist)
				m.queuePage = m.queuePage.setAITrack(msg.title, msg.artist)
				m = m.syncQueueViews() // 队列页立即重建当前项展示（不依赖下次队列事件）
				if m.onTrack != nil && m.state.Track != nil {
					t := *m.state.Track
					if msg.title != "" {
						t.Title, t.Artist = msg.title, msg.artist
					}
					m.onTrack(&t)
				}
			}
		}
		return m, nil

	case coverResultMsg:
		if m.state.Track != nil && msg.trackID == m.state.Track.ID {
			m.home = m.home.setCover(msg.trackID, msg.path, msg.err)
			// 封面异步下载完成且成功：通知 MPRIS 重发 Metadata（首帧广播时
			// 缓存可能尚未就绪，此处补发带 file:// 缓存路径的 artUrl）。
			if msg.err == nil {
				if m.backend != nil {
					_ = m.backend.RefreshMetadata()
				} else if m.onCoverReady != nil {
					m.onCoverReady()
				}
			}
		}
		return m, nil

	case historyResultMsg:
		if msg.err != nil {
			logger.Warn("写入历史失败（不影响播放）: %v", msg.err)
		}
		return m, nil

	case deleteEntryMsg:
		if err := m.history.Remove(msg.id, msg.source); err != nil {
			m, cmd := m.showToast("删除历史失败: "+err.Error(), toastError)
			return m.refreshHistory(), cmd
		}
		return m.refreshHistory(), nil

	case clearHistoryMsg:
		if err := m.history.Clear(); err != nil {
			m, cmd := m.showToast("清空历史失败: "+err.Error(), toastError)
			return m.refreshHistory(), cmd
		}
		return m.refreshHistory(), nil

	case toastExpireMsg:
		m.toast = expireToast(m.toast, msg.id)
		return m, nil

	case tea.BatchMsg:
		// 同步执行 batch 子命令并回灌结果：仅供测试的 update/execCmds 驱动方式使用。
		// 真实 bubbletea 程序中 BatchMsg 由事件循环处理（execBatchMsg），不会到达 Update。
		// （计划缺陷：测试的 execCmds 对 batch cmd 只调用一次得到 BatchMsg，
		//   子命令不会自动执行，必须在 Update 里展开。）
		for _, c := range msg {
			if c == nil {
				continue
			}
			if r := c(); r != nil {
				tm, _ := m.Update(r)
				m = tm.(Model)
			}
		}
		return m, nil

	case spinner.TickMsg:
		// 全局唯一 tick 链：两个页面的 spinner 都推进。
		// 注意：bubbles v1.0.0 包级 spinner.Tick 无延时（立即返回 TickMsg），
		// 若直接返回它会形成忙循环，必须用 tea.Tick 定时节拍。
		m.home = m.home.tick(msg)
		m.searchPage = m.searchPage.tick(msg)
		// 加载中派生状态：切歌 2s 未收到 TrackStarted → 首页显示"加载中…"提示
		//（msg.Time 是 tick 发送时刻：测试可注入任意时间，无需真实等待 2s）。
		m.home.loading = !m.loadingSince.IsZero() && msg.Time.Sub(m.loadingSince) >= 2*time.Second
		// 按需续发：无活跃 spinner 且无加载进行中 → 停止 tick 链（播放中不再
		// 10fps 空转渲染）；否则继续保持（spinner 动画 + 加载中派生都需要 tick）。
		if !m.spinnerNeeded() && m.loadingSince.IsZero() {
			m.tickLive = false
			return m, nil
		}
		return m, spinnerTickCmd()

	case tea.WindowSizeMsg:
		// 顶部空行 + Tab 栏 + 分隔线占 3 行、底部状态栏占 1 行，页面高度相应减 4
		m.width = msg.Width
		m.height = msg.Height - 4
		// 整窗口高度先注入首页：封面隐藏判定按整个窗口尺寸（宽 < 2×封面宽 或
		// 高 < 28 即隐藏封面，见 home.coverHidden/coverHideMinH）
		m.home.windowHeight = msg.Height
		m.home = m.home.setSize(msg.Width, msg.Height-4)
		m.searchPage = m.searchPage.setSize(msg.Width, msg.Height-4)
		m.historyPage = m.historyPage.setSize(msg.Width, msg.Height-4)
		m.queuePage = m.queuePage.setSize(msg.Width, msg.Height-4)
		m.plPage = m.plPage.setSize(msg.Width, msg.Height-4)
		if m.plPicker != nil {
			picker := m.plPicker.setSize(msg.Width, msg.Height-4)
			m.plPicker = &picker
		}
		if m.lyricInput != nil {
			q := m.lyricInput.setSize(msg.Width, msg.Height-4)
			m.lyricInput = &q
		}
		return m, nil

	case tea.MouseMsg:
		return m.onMouse(msg)

	case tea.KeyPressMsg:
		// 手动歌词输入框打开时：所有按键交给输入框（Enter 提交后发起获取，
		// Esc 取消关闭）。
		if m.lyricInput != nil {
			q, cmd := m.lyricInput.Update(msg)
			if q.closed {
				m.lyricInput = nil
				if q.submitted {
					m2, fcmd := m.startManualLyrics(q.queryTitle, q.queryArtist)
					return m2, tea.Batch(cmd, fcmd)
				}
				return m, cmd
			}
			m.lyricInput = &q
			return m, cmd
		}
		// 选择器打开时：所有按键交给选择器（完成/取消时带回成功提示并刷新列表页）。
		if m.plPicker != nil {
			var cmd tea.Cmd
			var picker plPickerModel
			picker, cmd = m.plPicker.Update(msg)
			if picker.closed {
				if picker.notice != "" {
					m2, tcmd := m.showToast(picker.notice, toastSuccess)
					m = m2
					cmd = tea.Batch(cmd, tcmd) // Batch 跳过 nil
				}
				m.plPicker = nil
				if m.backend == nil {
					m.plPage = m.plPage.setLists(m.pl.Lists())
				}
				return m, cmd
			}
			m.plPicker = &picker
			return m, cmd
		}
		// 首页歌词快捷操作（Ctrl+I/O/P）：按物理键位匹配，兼容部分
		// 终端把字母以大写 Text 上报（msg.String() 会返回 "B" 而非组合键名）。
		if key := ctrlShiftLyricKey(msg); key != "" {
			if m.current != pageHome {
				return m.delegate(msg)
			}
			switch key {
			case "ctrl+shift+i":
				// 从 AI 分析 title 开始重新获取歌词
				return m.startRefreshLyrics()
			case "ctrl+shift+o":
				// 弹窗手动输入歌手/歌名后获取歌词（不经 AI）
				return m.openLyricsInput()
			case "ctrl+shift+p":
				// 删除当前歌曲歌词缓存并清空展示
				return m.deleteCurrentLyrics()
			}
		}
		switch msg.String() {
		case "tab":
			// 搜索页已出结果且输入框失焦：Tab 在结果分类（歌曲/播放列表/歌手）
			// 间切换；否则保持原有全局切页语义。
			if m.current == pageSearch && m.searchPage.canCycleCategory() {
				m.searchPage = m.searchPage.cycleCategory(1)
				return m, nil
			}
			return m.switchPage(msg.String()), nil
		case "shift+tab":
			if m.current == pageSearch && m.searchPage.canCycleCategory() {
				m.searchPage = m.searchPage.cycleCategory(-1)
				return m, nil
			}
			return m.switchPage(msg.String()), nil
		case "ctrl+right":
			// 全局下一首（原 Ctrl+→ 为切页；切页保留 Tab/Shift+Tab/数字 1-5，
			// 底部提示不新增键位，见 README）。root 在 delegate 前消费，
			// 任何页面（含搜索输入聚焦）都触发。
			return m, emitNextTrack()
		case "ctrl+left":
			// 全局上一首（原 Ctrl+← 为切页）；同上不检查输入框聚焦。
			return m, emitPrevTrack()
		case "1", "2", "3", "4", "5":
			// 数字键通常始终切页（TestTabSwitchesPages：搜索输入聚焦时也切页，
			// 故无全局例外）。唯一例外：播放列表页本地路径输入（plLocalAdd）——
			// 路径含数字极常见（如 "/Music/2024/03 - 歌曲.mp3"），数字须让位
			// 给输入框，否则输入中途被切页打断。
			if m.current == pagePlaylists && m.plPage.mode == plLocalAdd {
				return m.delegate(msg)
			}
			return m.switchPage(msg.String()), nil
		case "space":
			// 输入框聚焦（搜索关键词/播放列表命名）时空格是输入字符。
			// bubbletea 把空格解析为 KeySpace 类型（真实终端解析会带 Text，
			// 但测试构造的 KeySpace 无 Text）；textinput 按 msg.Text 插字符，
			// 统一转成 Code:' ' 保证插入。
			if m.typingText() {
				return m.delegate(tea.KeyPressMsg{Code: ' ', Text: " "})
			}
			return m.togglePlay()
		case "q", "ctrl+c":
			// 注意：输入框聚焦时 ctrl+c 会被 textinput 吞掉
			// （bubbles v1.0.0 textinput 无 ctrl+c 绑定，按键被消费且不转发），
			// 此时无法用 ctrl+c 退出，只能按 q。
			if m.typingText() {
				return m.delegate(msg)
			}
			m.saveSession() // 退出前持久化会话（队列 + 进度）
			return m, tea.Quit
		case "a":
			// 输入框聚焦时 a 是输入字符（同空格/q 模式）；否则弹出“添加到”选择器
			//（当前播放队列/各播放列表/新建列表）。p 已改为页面层播放键，全局不拦截。
			if m.typingText() {
				return m.delegate(msg)
			}
			// 搜索页播放列表/歌手分组：整列表添加到本地播放列表（必要时先加载）。
			if m.current == pageSearch {
				var cmd tea.Cmd
				var ok bool
				m.searchPage, cmd, ok = m.searchPage.addSelectedGroup()
				if ok {
					m.hoverTab = -1
					return m, cmd
				}
			}
			track, ok := m.selectedTrack()
			if !ok {
				m, cmd := m.showToast("当前没有可添加的歌曲（请先在搜索/历史/播放列表页选中歌曲）", toastError)
				return m, cmd
			}
			m.hoverTab = -1 // 打开选择器时清除悬停高亮（打开期间鼠标事件被忽略，防残留）
			if m.backend != nil {
				m.plPicker = newPlPickerClient(m.backend, m.plPage.lists, track)
				return m, nil
			}
			m.plPicker = newPlPicker(m.pl, track)
			return m, nil
		case "ctrl+shift+up":
			// 全局歌词时间 +0.5s（Ctrl+Shift+← 为 -0.5s）：任意页面生效，输入框聚焦不冲突
			//（textinput 不占用该键；此键必须在 delegate 前消费，勿移到 delegate 之后）；
			// 选择器打开时按键交选择器（与现有 ctrl+left/right 全局键行为一致）。
			// 注意：依赖终端发送修饰键 CSI 序列（\x1b[1;6C/D）——不支持时 Ctrl+Shift+→
			// 会降级为 Ctrl+→（触发全局下一首）或序列被丢弃，见 Update 的 ctrl+shift 诊断日志。
			return m.adjustLyricOffset(+0.5)
		case "ctrl+shift+down":
			return m.adjustLyricOffset(-0.5)
		}
		return m.delegate(msg)
	}

	return m.delegate(msg)
}

// View 渲染当前页面（选择器打开时全屏替换），底部附常驻状态栏；
// 顶部首行留空（布局整体下移一行：空行第 1 行、Tab 栏第 2 行、分隔线第 3 行、
// 页面自第 4 行起）；活跃 toast 左对齐覆盖在最后一行（状态栏行），报错期间
// 临时显示、消失后恢复（不参与布局，行数不变）。
func (m Model) View() tea.View {
	var body string
	if m.lyricInput != nil {
		body = m.lyricInput.view()
	} else if m.plPicker != nil {
		body = m.plPicker.view()
	} else {
		switch m.current {
		case pageHome:
			body = m.home.view()
		case pageQueue:
			body = m.queuePage.view()
		case pagePlaylists:
			body = m.plPage.view()
		case pageSearch:
			body = m.searchPage.view()
		case pageHistory:
			body = m.historyPage.view()
		}
	}
	body = m.padBody(body)
	out := "\n" + m.tabBar() + "\n" + body + "\n" + m.statusBarView()
	out = m.overlayToast(out)
	if m.lyricInput == nil && m.plPicker == nil && m.current == pageHome && m.home.state.Track != nil &&
		m.home.kittyPayload != "" && !m.home.coverFallback && !m.home.coverHidden() {
		// Ultraviolet consumes the leading graphics commands separately from the text grid.
		out = m.home.kittyPayload + out
	}
	v := tea.NewView(out)
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	return v
}

// padBody 把页面 body 垂直填充到页面高度（m.height），使底部状态栏恒在屏幕
// 最后一行：内容不满一屏的页面（搜索/队列/播放列表/历史空态、列表短、选择器
// 内容少）此前 body 行数不足，状态栏随内容上浮不贴底（回归：搜索页状态栏
// 不再最底部）。恰好撑满/超高的 body 原样返回（不截断）；未收到 WindowSizeMsg
// （width≤0）时原样返回。
func (m Model) padBody(body string) string {
	if m.width <= 0 || m.height <= 0 {
		return body
	}
	if strings.Count(body, "\n")+1 >= m.height {
		return body
	}
	return lipgloss.Place(m.width, m.height, lipgloss.Left, lipgloss.Top, body)
}

// statusBarView 底部常驻状态栏（恒 1 行，布局稳定）：首页自身已展示曲目
// 信息（控制栏：标题/播放状态/模式/队列位置），状态栏与之重复——首页时
// 状态栏行留空（行恒存在，布局稳定）；其余页面三段式布局：左 = 歌曲名
// （截断，AI 识别结果优先）、中 = 当前歌词行（居中，无歌词/无高亮时留空）、
// 右 = 播放状态 + 模式 + 队列位置。toast 活跃时本行被左对齐临时覆盖
// （报错期间显示报错消息），消失后恢复。
func (m Model) statusBarView() string {
	// 首页控制栏已展示曲目信息，状态栏留空（View 的 "\n" + "" 仍保持行数）
	if m.current == pageHome {
		return ""
	}
	left := "未在播放"
	lyric := ""
	if m.state.Track != nil {
		left = m.home.trackLabel() // AI 识别结果展示覆盖（见 19 章）
		// 中间段：当前歌词行（无歌词/无高亮时留空）
		lyric = m.home.currentLyricText()
	}
	right := ""
	if m.state.Track != nil {
		icon := "⏵"
		switch {
		case m.ended:
			icon = "⏹" // 播放结束/出错停止：重播同曲语义，与空格行为一致
		case !m.state.Playing:
			icon = "⏸"
		}
		pos := 0
		if m.queue.CurrentIndex() >= 0 {
			pos = m.queue.CurrentIndex() + 1
		}
		right = fmt.Sprintf("%s %s · %d/%d", icon, modeName(m.queue.Mode()), pos, m.queue.Len())
	}
	style := lipgloss.NewStyle().Faint(true)
	if m.width <= 0 {
		return style.Render(left)
	}
	// 三段布局：右顺序优先完整 → 左名称按剩余 40% 截断 → 中间歌词行在
	// left 与 right 之间居中（无歌词时留空）。
	rightRendered := style.Render(right)
	rightW := ansi.StringWidth(rightRendered)
	// 极端窄窗口（宽度小于右侧顺序文本）：右侧截断兜底，恒 1 行不折行
	// （与 overlayToast 的 width≤2 兜底同模式）。
	if rightW >= m.width {
		right = ansi.Truncate(right, m.width, "…")
		rightRendered = style.Render(right)
		rightW = ansi.StringWidth(rightRendered)
	}
	leftMax := (m.width - rightW - 2) * 2 / 5 // 名称最多占剩余 40%
	if leftMax < 0 {
		leftMax = 0
	}
	left = ansi.Truncate(left, leftMax, "…")
	leftRendered := style.Render(left)
	leftW := ansi.StringWidth(leftRendered)
	// 中间区域 = 总宽 - 左 - 右 - 2 格间距；歌词行在其中居中截断
	midW := m.width - leftW - rightW - 2
	if midW < 0 {
		midW = 0
	}
	midRendered := ""
	if midW > 0 && lyric != "" {
		lyric = ansi.Truncate(lyric, midW, "…")
		// 高亮与首页歌词区一致：加粗 + 粉色 212（共享 lyricActiveStyle；
		// 无 Faint，转义序列零宽度，宽度计算不受影响）。
		midRendered = lyricActiveStyle.Render(lyric)
		midPad := (midW - ansi.StringWidth(midRendered)) / 2
		if midPad > 0 {
			midRendered = strings.Repeat(" ", midPad) + midRendered
		}
	}
	// 组装：left + 1 空格 + mid（居中）+ 1 空格 + right。
	// 一侧无内容时该侧间距归零（总宽 = m.width 或 m.width-1，恒不超宽不折行）。
	midRendered += strings.Repeat(" ", midW-ansi.StringWidth(midRendered))
	padL := 1
	if leftW == 0 || midW == 0 {
		padL = 0
	}
	padR := 1
	if rightW == 0 || midW == 0 {
		padR = 0
	}
	return leftRendered + strings.Repeat(" ", padL) + midRendered + strings.Repeat(" ", padR) + rightRendered
}

// toastText 按类型渲染 toast 文案（图标 + 颜色，与 lipgloss 主题一致）。
func (m Model) toastText(t toast) string {
	switch t.kind {
	case toastError:
		return lipgloss.NewStyle().Foreground(lipgloss.Color("9")).Render("⚠ " + t.text)
	case toastWarning:
		return lipgloss.NewStyle().Foreground(lipgloss.Color("11")).Render("⚠ " + t.text)
	case toastSuccess:
		return lipgloss.NewStyle().Foreground(lipgloss.Color("10")).Render("✔ " + t.text)
	default:
		return lipgloss.NewStyle().Faint(true).Render("ℹ " + t.text)
	}
}

// overlayToast 把活跃 toast 渲染到最后一行（状态栏行）左对齐：报错期间该行
// 显示报错消息（状态栏内容临时被覆盖），自动消失后状态栏内容恢复——行数
// 恒不变、其余行逐字不变，报错出现/消失排版零跳动（toast 不参与布局）。
// 超宽按窗口宽度截断（保头部，尾部省略号）；窗口尺寸未初始化时按原文渲染。
// 极端窄窗口（m.width=1）下截断结果仅为 "…"（1 格）不折行——真实终端不可达。
func (m Model) overlayToast(out string) string {
	if m.toast == nil || out == "" {
		return out
	}
	lines := strings.Split(out, "\n")
	idx := len(lines) - 1 // 最后一行 = 状态栏行
	text := m.toastText(*m.toast)
	if m.width > 0 {
		// 左对齐 + 尾部省略号：保头部（错误类型/消息开头），超宽截断。
		// 整行替换无样式渗透风险（不截断原行内容）。ansi.Truncate 对
		// lipgloss 样式安全：截断点后的样式转义（含尾部 \x1b[0m）原样保留，
		// 样式行内自闭合，尾部省略号正常显示；tail 宽度计入 length，
		// 结果恒 ≤ m.width 不折行。
		text = ansi.Truncate(text, m.width, "…")
	}
	lines[idx] = text
	return strings.Join(lines, "\n")
}

// onPlayerEvent 更新共享播放状态并同步首页。
func (m Model) onPlayerEvent(msg playerEventMsg) (tea.Model, tea.Cmd) {
	cmds := []tea.Cmd{waitForPlayerEvents(m.player)}
	switch ev := msg.ev.(type) {
	case player.ProgressEvent:
		if ev.Position > 0 {
			// 真正推进 = mpv 已开始播放：卡住重启计数清零（重启重播后推进的会话
			// 恢复健康；未推进时计数保留供上限判定）；同时解除本曲“重启无效”标记
			//（它自己终于推进了 = 可重新信任，下次再卡允许再重启）。
			m.stallRestarts = 0
			if m.state.Track != nil {
				delete(m.stallHopeless, m.state.Track.ID)
			}
		}
		m.state.Position = ev.Position
		m.state.Duration = ev.Duration
		m.home = m.home.syncState(m.state)
		// 自动保存（节流）：播放中定期持久化会话，崩溃/断电也能恢复
		if time.Since(m.lastSave) >= saveInterval {
			m.lastSave = time.Now()
			m.saveSession()
		}
	case player.StateEvent:
		m.state.Playing = ev.Playing
		m.home = m.home.syncState(m.state)
	case player.TrackStartedEvent:
		m.retryCount = 0                   // 新曲加载成功，重试预算重置
		m.failedTracks = map[string]bool{} // 任何曲目加载成功 = 新一轮：本轮失败集合作废
		m.resuming = false                 // 恢复加载成功：进入正常播放态，恢复上下文作废
		m.playStarted = true               // mpv 已开始播放（缓存兜底据此不再切本地）
		m.ended = false
		m = m.clearLoading() // 加载成功：加载中提示结束
		// mpv 已开始播放：缓存兜底状态作废（active 复位——否则悬挂恢复后 90s 超时
		// 消息会对正在播放的曲目伪重试，回归：TestCacheFallbackTrackStartedResetsActive）；
		// canceled/hint 一并清空，与 beginPlay 对称（Track 非 nil 才重置：兜底激活
		// 本身要求 Track 非 nil，此处与分支内其余 Track 访问同一守卫）。
		if m.state.Track != nil {
			m.fallback = fallbackState{trackID: m.state.Track.ID, gen: m.playGen}
		}
		// 事件链存活标记：TrackStarted 到达 = UI 事件消费链健康（连播后首个
		// 关键事件；若日志缺失说明事件链断裂，进度/歌词将冻结，见 TrackEnded 分支注释）
		if m.state.Track != nil {
			logger.Info("新曲就绪: %s - %s (id=%s)", m.state.Track.Title, m.state.Track.Artist, m.state.Track.ID)
		}
		// 缓存预热：mpv 取流成功后才启动后台下载——避免与 mpv 内置 yt-dlp
		// 并发访问同一 URL 放大 403 风控（回归：连播未缓存下一首卡住）。
		// CacheAsync 对 Disabled/已存在/在途条目均为 no-op，playingFromCache 时安全。
		// 本地曲目不参与缓存（本地文件无需下载，缓存无意义）：CacheAsync 层另有
		// Source=local no-op 防御，此处显式跳过避免无效调用。
		if m.cache != nil && m.state.Track != nil && m.state.Track.Source != model.SourceLocal {
			m.cache.CacheAsync(*m.state.Track)
		}
		// 预加载：当前曲确认开始后预下载队列下一首（门控见 refreshPreload；
		// 回绕同 ID 时 refreshPreload 不设目标：同曲缓存已由上方预热覆盖，预载
		// 纯属重复；且此时预载会与 mpv 取流并发访问同一 URL，放大 403 风控）。
		m.refreshPreload()
		// 仅在拿到真实时长时覆盖：Duration=0 表示 observe 与 Get 兜底
		// 均失败（直播/特殊流），此时保留搜索元数据提供的时长，避免被抹零。
		if ev.Duration > 0 {
			m.state.Duration = ev.Duration
		}
		m.home = m.home.syncState(m.state)
	case player.TrackEndedEvent:
		m.retryCount = 0 // 下一首开始，重试预算重置
		// 本曲加载/播放已有结论：加载中提示结束（连播下一首时由 beginPlay 重新设置）
		m = m.clearLoading()
		// 自动连播。解耦标记（删除当前曲）存在时：播放顺延曲目（当前位），
		// 无当前位则从头，队列为空则停止；否则正常推进到下一首。
		// 两种情况均不切换当前页面。
		// 注意：所有分支都必须重新发出 waitForPlayerEvents（cmds）——本分支
		// 提前 return，若丢弃链则连播后无人再读 p.Events()，缓冲满后事件被
		// emit 丢弃：UI 进度冻结 0.00/歌词不动，而 MPRIS 独立订阅通道仍正常
		// （回归：TestTrackEndedAutoAdvanceKeepsEventChainAlive/Stop）。
		if m.queueSkip {
			m.queueSkip = false
			if tr, ok := m.queue.Current(); ok {
				logger.Info("曲目结束(删除解耦): 连播顺延曲目 %s - %s", tr.Title, tr.Artist)
				m2, cmd := m.beginPlay(tr)
				return m2, tea.Batch(append([]tea.Cmd{cmd}, cmds...)...)
			}
			if tr, ok := m.queue.Next(); ok {
				logger.Info("曲目结束(删除解耦): 连播下一首 %s - %s", tr.Title, tr.Artist)
				m2, cmd := m.beginPlay(tr)
				return m2, tea.Batch(append([]tea.Cmd{cmd}, cmds...)...)
			}
			logger.Info("曲目结束: 队列为空，停止播放")
			m2, cmd := m.stopAfterEnd()
			return m2, tea.Batch(append([]tea.Cmd{cmd}, cmds...)...)
		}
		if tr, ok := m.queue.Next(); ok {
			logger.Info("曲目结束: 连播下一首 %s - %s", tr.Title, tr.Artist)
			m2, cmd := m.beginPlay(tr)
			return m2, tea.Batch(append([]tea.Cmd{cmd}, cmds...)...)
		}
		logger.Info("曲目结束: 无下一首，停止播放")
		m2, cmd := m.stopAfterEnd()
		return m2, tea.Batch(append([]tea.Cmd{cmd}, cmds...)...)
	case player.ErrorEvent:
		// 加载/播放有结论（失败、断开、超时）：加载中提示结束。重试/跳过路径
		// 会经 beginPlay 重新设置（下一轮加载重新计时）。
		m = m.clearLoading()
		// 取流失败（LoadFailedError）与加载超时（LoadTimeoutError，看门狗
		// 主动报错，取流悬挂）多为瞬态错误（如 YouTube 403 风控）：
		// 预算内自动重试；耗尽后队列有下一首则跳过继续连播，否则停止。
		// 其他错误（连接断开/重连失败）保持原有行为，不自动重试。
		var le *player.LoadFailedError
		var lte *player.LoadTimeoutError
		isLoadTimeout := errors.As(ev.Err, &lte)
		if errors.As(ev.Err, &le) || isLoadTimeout {
			// 播放自缓存文件时取流失败 → 缓存条目损坏（下载不完整/已过期）：
			// 移除条目 + 复位标记，后续重试/跳过自然回退网络 URL 重新取流。
			// fromCache 须在移除动作之前捕获（移除后 playingFromCache 已复位）。
			// 加载超时（LoadTimeoutError）不触发移除：超时可能发生在本地文件
			//（mpv 卡死/负载高），删健康缓存有害（回归：误删健康缓存）。
			fromCache := m.playingFromCache && m.state.Track != nil && !isLoadTimeout
			if fromCache {
				m.cache.Remove(m.state.Track.ID)
				m.playingFromCache = false
			}
			// 提示区分三类失败：缓存损坏（从缓存播放失败，已删条目下次重下）、
			// 网络取流失败（file_error 诊断映射）、加载超时（看门狗主动报错，
			// 取流悬挂）。恢复中/重试中/耗尽跳过共用。
			var hint string
			switch {
			case isLoadTimeout:
				hint = "取流超时（网络卡顿/风控/取流悬挂）"
			case fromCache:
				hint = "缓存文件损坏，已移除（下次播放将重新下载）"
			default:
				hint = m.failureHint(le)
			}
			logger.Warn("播放失败(%s): %v", hint, ev.Err)
			// 续播恢复（PlayPaused 静默加载）期间撞取流失败：不自动重试——
			// 恢复上下文已作废（重试会走 beginPlay→Play()：发声、从 0:00、
			// 非暂停，静默丢弃恢复语义），保留“恢复播放失败”语义：状态重置 + 横幅
			// 带 hint 诊断，队列保留展示（可查看/跳转其他曲目）；磁盘会话保留，
			// 下次启动重试。
			if m.resuming {
				m.resuming = false
				m, cmd := m.showToast("恢复播放失败: "+hint, toastError)
				m.state = model.PlaybackState{}
				m.home = m.home.syncState(m.state)
				m.queueSkip = false
				m.notifyTrack(nil)
				return m.syncQueueViews(), tea.Batch(append([]tea.Cmd{cmd}, cmds...)...)
			}
			// 缓存兜底：URL 取流失败/超时且未播本地文件 → 缓存已命中立即切本地；
			// 未命中则启动/接入下载并等待完成（限时 fallbackWaitTimeout），完成后若仍未
			// 开始播放自动切本地；下载不可用（禁用/无 yt-dlp）或等待放弃 → 走下方
			// retryOrSkipLoadFailure 现有链路（原错误提示保留）。fromCache 失败（缓存
			// 文件损坏，条目已移除）不兜底——重下同一 URL 大概率再失败，且与 mpv 并发
			// 访问同一 URL 放大 403 风控（回归：TestCacheFallbackOnlyOnce）。
			// 本地曲目（Source=local）同样不兜底：本地文件失败 = 文件损坏/被删，
			// 无下载可兜（cache 层 CacheAsync 对 local 也是 no-op，此处显式跳过
			// 与 beginPlay/resumeCmd 的口径保持一致）。
			if !fromCache && !m.playingFromCache && m.state.Track != nil && !m.fallback.active && m.state.Track.Source != model.SourceLocal {
				tr := m.state.Track
				if path, ok := m.cache.Lookup(tr.ID); ok {
					logger.Warn("播放失败，改用缓存文件: %s - %s (id=%s) 文件=%s", tr.Title, tr.Artist, tr.ID, path)
					m2, cmd := m.beginPlay(*tr) // beginPlay 内部重新 Lookup 自动命中缓存
					// toast 提示（在 beginPlay 之后调用 showToast，注意 beginPlay 清 toast）
					m2, tcmd := m2.showToast("播放失败，已改用缓存文件播放", toastSuccess)
					return m2, tea.Batch(append([]tea.Cmd{cmd, tcmd}, cmds...)...)
				}
				done := m.cache.CacheAsync(*tr)
				// LoadTimeout 时 mpv 仍在取流（看门狗只报错不杀加载）：兜底下载与
				// mpv 内置 yt-dlp 并发访问同一 URL 可能放大 403 风控——功能固有取舍
				//（不下载则无法兜底），接受该风险；LoadFailed 场景 mpv 已终结无此问题。
				if done == nil {
					done = m.cache.WaitDone(tr.ID) // 已在途：接既有信号
				}
				if done != nil {
					m.fallback = fallbackState{active: true, trackID: tr.ID, gen: m.playGen, hint: hint, isLoadTimeout: isLoadTimeout}
					m, cmd := m.showToast("缓存下载中，完成后将自动播放…", toastWarning)
					return m, tea.Batch(cmd, waitCacheDone(m.cache, m.fallback.trackID, m.fallback.gen, done), fallbackTimeoutCmd(m.fallback.gen), waitForPlayerEvents(m.player))
				}
				// done == nil：缓存禁用/无 yt-dlp/既不在途 → 兜底不可用，走现有链路
			} else if m.fallback.active && m.state.Track != nil && m.fallback.trackID == m.state.Track.ID {
				// 兜底等待中再次收到播放失败：忽略（不重复启动下载/不消耗重试预算），
				// 等待状态保持，下载完成/超时统一收口（回归：TestCacheFallbackActiveIgnoresSecondError）。
				logger.Debug("缓存兜底等待中再次收到播放失败，忽略: %v", ev.Err)
				return m, tea.Batch(waitForPlayerEvents(m.player))
			}
			return m.retryOrSkipLoadFailure(hint, isLoadTimeout, cmds)
		}
		m.retryCount = 0
		logger.Warn("播放器错误: %v", ev.Err)
		m.ended = true
		m.refreshPreload() // ended 门控：清空预加载目标
		m, cmd := m.showToast(ev.Err.Error(), toastError)
		m.state.Playing = false
		m.home = m.home.syncState(m.state)
		return m, tea.Batch(append([]tea.Cmd{cmd}, cmds...)...)
	case player.StalledEvent:
		// 卡住：file-loaded 已到但窗口内无推进 → 重启 mpv 重播同曲（上限 + 协调）。
		// 与其它落地机制错峰，详见 handleStall 注释。
		return m.handleStall(cmds)
	}
	return m, tea.Batch(cmds...)
}

// handleStall 处理卡住（StalledEvent）→ 重启 mpv 并重播同曲，带重试上限与协调。
//
// 协调策略（与现有触发机制错峰，避免互相拉扯）：
//   - 缓存兜底等待中（fallback.active）：下载完成会自动切本地文件，重启会同 mpv
//     并发访问同一 URL 放大 403 风控（6440188 教训），跳过重启；
//   - 恢复（PlayPaused 静默加载，resuming）：重启发声破坏恢复语义，跳过；
//   - 加载看门狗（30s 一直无 file-loaded）：互补，本机制只管“已加载未推进”，不重叠；
//   - 自动重连（进程死亡）：player.Restart 复用单飞 reconnect，无双双重启。
//
// 上限：stallRestarts 达 maxStallRestarts 后放弃重启，走统一失败链
// retryOrSkipLoadFailure（URL 重试 → 跳过/停止 + 明确 toast）。
// 计数在 beginPlay（新播放意图）/真正推进（ProgressEvent>0）时清零；重启重播
// 经 done 分支保留计数供上限判定。
func (m Model) handleStall(cmds []tea.Cmd) (tea.Model, tea.Cmd) {
	// 防御：无当前曲 / TrackStarted 未到（playStarted=false）/ 已结束 → 忽略。
	// StalledEvent 只应在 TrackStarted 后由播放器发出；此处兜底防陈旧/伪造事件。
	if m.state.Track == nil || !m.playStarted || m.ended {
		return m, tea.Batch(cmds...)
	}
	// 协调：缓存兜底等待中 / 恢复进行中 → 不动（各自机制会处理）。
	if m.fallback.active || m.resuming {
		logger.Info("播放无进展但缓存兜底/恢复进行中，跳过重启: %s", m.state.Track.Title)
		return m, tea.Batch(cmds...)
	}
	// The network stream can stall after file-loaded while the background download succeeds.
	// Try the completed local file before spending restart budget or declaring the track hopeless.
	if !m.playingFromCache && m.state.Track.Source != model.SourceLocal {
		if path, ok := m.cache.Lookup(m.state.Track.ID); ok {
			track := *m.state.Track
			logger.Warn("播放无进展，改用缓存文件: %s - %s (id=%s) 文件=%s", track.Title, track.Artist, track.ID, path)
			delete(m.stallHopeless, track.ID)
			m2, cmd := m.beginPlay(track)
			m2, toastCmd := m2.showToast("播放无进展，已改用缓存文件播放", toastSuccess)
			return m2, tea.Batch(append(cmds, cmd, toastCmd)...)
		}
	}
	// 本曲已被判过“重启无效”（预算耗尽）且未再真实推进：不再重启（徒劳），直接
	// 跳过/停止（放弃对该曲的一切重试）——否则队列回绕/RepeatAll 时每轮对同一首
	// 永远卡住的曲重启一次（健康曲的 TrackStarted 会重置 stallRestarts 计数，令
	// 上限失效），形成重启风暴；且 retry 子路径对 stall 型失败永不收敛（retryCount
	// 被每次 TrackStarted 归零，涨不到上限）→ 必须走 exhaustedOrSkip 终止路径
	//（回归：TestStallRestartHopelessTrackNoRestartOnWrap/ConvergesToStop）。
	if m.stallHopeless[m.state.Track.ID] {
		logger.Warn("播放无进展但该曲已判定重启无效，直接跳过/停止: %s", m.state.Track.Title)
		return m.exhaustedOrSkip(stallFailHint, cmds)
	}
	if m.stallRestarts >= maxStallRestarts {
		// 重启预算耗尽：标记“重启无效”（本会话内不再对这首重启），并直接跳过/停止
		//（不复用 retry 子路径——见上方 hopeless 注释的收敛论证）——避免无限循环。
		logger.Warn("播放无进展，已重启 %d 次仍卡住，标记重启无效并跳过/停止", maxStallRestarts)
		m.stallRestarts = 0
		m.stallHopeless[m.state.Track.ID] = true
		return m.exhaustedOrSkip(stallFailHint, cmds)
	}
	// 重启预算内：计数 +1、toast 反馈、发起重启 cmd（Restart 在 cmd 内异步执行，
	// 成功后再经 done 分支重播同曲，不阻塞事件循环）。
	m.stallRestarts++
	track := *m.state.Track
	gen := m.playGen
	m, cmd := m.showToast("播放无进展，正在重启播放器…", toastWarning)
	return m, tea.Batch(cmd, stalledRestartCmd(m.player, track, gen), waitForPlayerEvents(m.player))
}

// retryOrSkipLoadFailure 播放失败（LoadFailed/LoadTimeout）后的重试/跳过/停止链路：
// 预算内自动重试（URL），耗尽后跳过失败曲目继续连播或停止。hint 为失败提示。
// 供 ErrorEvent 与缓存兜底放弃（下载失败/超时）共用。
func (m Model) retryOrSkipLoadFailure(hint string, isLoadTimeout bool, cmds []tea.Cmd) (tea.Model, tea.Cmd) {
	if m.retryCount < maxPlayRetries {
		m.retryCount++
		if t := m.state.Track; t != nil {
			logger.Warn("播放失败，自动重试 %d/%d: %s - %s (id=%s)", m.retryCount, maxPlayRetries, t.Title, t.Artist, t.ID)
		} else {
			logger.Warn("播放失败，自动重试 %d/%d", m.retryCount, maxPlayRetries)
		}
		m, cmd := m.showToast(fmt.Sprintf("播放失败：%s，正在自动重试（%d/%d）…", hint, m.retryCount, maxPlayRetries), toastWarning)
		m.state.Playing = false
		m.home = m.home.syncState(m.state)
		return m, tea.Batch(cmd, waitForPlayerEvents(m.player), retryPlayCmd(m.playGen))
	}
	return m.exhaustedOrSkip(hint, cmds)
}

// exhaustedOrSkip 失败重试预算耗尽（或不再重试）后的跳过/停止链路：队列有可跳
// 候选（与失败曲不同 ID 且不在本轮失败集合）则跳过继续连播，否则停止等待用户
// 操作（ended=true）。为极致兜底语义（唯一求必然终止的路径）——供 retryOrSkipLoadFailure
// 耗尽分支与卡住重启 hopless/上限分支共用。
func (m Model) exhaustedOrSkip(hint string, cmds []tea.Cmd) (tea.Model, tea.Cmd) {
	// 重试耗尽：跳过失败曲目继续连播。注意 Next 现为回绕语义——单曲队列/
	// 重复 ID 会把失败曲目自身送回，继续播放会陷入“失败→重试→耗尽→
	// 重播失败曲”死循环，故候选与失败曲目同 ID 时视为无曲可跳，保留
	// “停止 + 等待用户操作”语义（ended=true）。
	var skip *model.Track
	if m.queueSkip {
		// 重试耗尽且存在删除解耦标记：镜像 TrackEnded 的兜底逻辑——
		// 指针已顺延，播放顺延曲目（当前位）而非 Next()，避免跳过头
		// （回归：TestLoadFailExhaustedSkipRespectsQueueSkip）。
		m.queueSkip = false
		if tr, ok := m.queue.Current(); ok {
			skip = &tr
		} else if tr, ok := m.queue.Next(); ok {
			skip = &tr
		}
	} else if tr, ok := m.queue.Next(); ok {
		skip = &tr
	}
	if skip != nil && (m.state.Track == nil || skip.ID != m.state.Track.ID) && !m.failedTracks[skip.ID] && !m.stallHopeless[skip.ID] {
		// 跳过失败曲目继续连播（toast 告知用户哪首失败）。
		// 目标曲目已在本轮失败集合中（队列回绕撞回已失败曲目）或已被判为卡住
		// 重启无效（stallHopeless：能加载但永不推进）时不跳——走下方停止路径，
		// 避免无限交替重播/无限跳过循环（回归：TestLoadFailAllTracksFailStopsLoop
		// 与 TestStallRestartTwoHopelessWrapsStop——后者若不含 stallHopeless 守卫，
		// 两首永久卡住曲会在回绕队列里无限互相跳过，永不收敛，审查 P2-2）。
		if failed := m.state.Track; failed != nil {
			logger.Warn("重试耗尽，跳过失败曲目: %s - %s (id=%s)，继续播放: %s - %s (id=%s)",
				failed.Title, failed.Artist, failed.ID, skip.Title, skip.Artist, skip.ID)
		}
		m2, cmd := m.skipFailedTrack(*skip, hint)
		// 跳过 = 播放状态变更（新当前曲）：立即重算预加载目标，不必等下次
		// TrackStarted——否则目标仍指向刚跳到的当前曲，预载会与 mpv 取流并发
		// 访问同一 URL 放大 403 风控。回绕后目标可能撞回刚失败曲目
		//（failedTracks 成员）：对其发起有界预载重试（MaxDownloadAttempts 次 ×
		// DownloadRetryBackoff 退避 ≈ 数秒）是设计内接受的浪费——失败静默、
		// 不与 mpv 并发同 URL（失败曲目已停止取流），与“失败静默”策略一致。
		m2.refreshPreload()
		return m2, tea.Batch(cmd, waitForPlayerEvents(m.player))
	}
	// 单曲重试耗尽：停止播放，等待用户操作（空格重播同曲）
	logger.Error("播放失败，重试 %d 次耗尽，停止播放: %v", maxPlayRetries, hint)
	m.ended = true
	m.refreshPreload() // ended 门控：清空预加载目标
	m, cmd := m.showToast(fmt.Sprintf("播放失败：%s，已重试 %d 次。请稍后重试或更换歌曲", hint, maxPlayRetries), toastError)
	m.state.Playing = false
	m.home = m.home.syncState(m.state)
	return m, tea.Batch(append([]tea.Cmd{cmd}, cmds...)...)
}

// progressWindow 是 ProgressEvent 渲染节流窗口：mpv 播放中 ~20fps 推送
// time-pos，每帧触发全量 View 渲染（组装 3-4 个全屏字符串，CPU 热点 1）。
// 窗口内连续进度事件合并，只放行窗口内最新的一个（渲染 20fps → 5fps）。
const progressWindow = 200 * time.Millisecond

// waitForPlayerEvents 阻塞监听播放器事件流；通道关闭时返回 nil（循环终止）。
// ProgressEvent 经 progressThrottle 200ms 合并窗口：窗口内只放行最后一个，
// 其余丢弃（进度展示最多滞后 200ms，进度条/歌词可接受；歌词行切换由窗口内
// 最后一次事件驱动，不会漏行）；StateEvent/TrackStarted/TrackEnded/Error
// 等其他事件类型不经窗口，立即放行不被吞。
func waitForPlayerEvents(p player.Player) tea.Cmd {
	return func() tea.Msg {
		th := newProgressThrottle(progressWindow)
		for {
			// 优先处理 Fired：当 Events 与 Fired 同时就绪时，Go select 随机选分支会导致
			// 同一抖动序列间歇性回跳（诊断根因B）。此处两阶段优先保证 Fired 先被消费，
			// 消除随机性，保持原有 Push 对非 ProgressEvent 清 pending 立即返回的语义。
			select {
			case <-th.Fired():
				pe, _ := th.Take()
				return playerEventMsg{ev: pe}
			default:
			}
			select {
			case ev, ok := <-p.Events():
				if !ok {
					return nil
				}
				if th.Push(ev) {
					return playerEventMsg{ev: ev}
				}
			case <-th.Fired():
				pe, _ := th.Take()
				return playerEventMsg{ev: pe}
			}
		}
	}
}

// retryPlayMsg 触发一次自动重试（经 update 重新走 playQueueTrack，保证状态一致性）。
type retryPlayMsg struct{ gen int }

// retryPlayCmd 延迟 retryBackoff 后发送重试消息；期间用户换了歌（gen 不匹配）则丢弃。
func retryPlayCmd(gen int) tea.Cmd {
	return func() tea.Msg {
		time.Sleep(retryBackoff)
		return retryPlayMsg{gen: gen}
	}
}

// stalledRestartCmd 卡住自动重启 cmd：异步执行 player.Restart（kill+重启+重连，
// 最坏约 5s）后回投 stalledRestartDoneMsg。gen/track 为触发时快照——消息在 update
// 侧校验 gen，用户期间换曲则丢弃（不重播旧曲）。
func stalledRestartCmd(p player.Player, track model.Track, gen int) tea.Cmd {
	return func() tea.Msg {
		err := p.Restart()
		return stalledRestartDoneMsg{gen: gen, track: track, err: err}
	}
}

// waitCacheDone 监听缓存下载完成信号：done 关闭 → 发 cacheFallbackDoneMsg（捕获 gen）。
func waitCacheDone(cm *cache.Manager, trackID string, gen int, done <-chan struct{}) tea.Cmd {
	return func() tea.Msg {
		<-done
		return cacheFallbackDoneMsg{trackID: trackID, gen: gen}
	}
}

// fallbackTimeoutCmd 兜底等待限时：fallbackWaitTimeout 后发 cacheFallbackTimeoutMsg。
func fallbackTimeoutCmd(gen int) tea.Cmd {
	return func() tea.Msg {
		time.Sleep(fallbackWaitTimeout)
		return cacheFallbackTimeoutMsg{gen: gen}
	}
}

// loadFailureHint 把 mpv 的 file_error 诊断文本映射为可操作的中文提示。
func loadFailureHint(fileErr string) string {
	switch {
	case strings.Contains(fileErr, "no audio or video data played"):
		return "YouTube 未返回可播放音轨（可能被风控、视频不可用或地区限制）"
	case strings.Contains(fileErr, "403"):
		return "YouTube 拒绝访问（风控/限流），可稍后重试"
	case strings.Contains(fileErr, "Couldn't resolve") || strings.Contains(fileErr, "resolve"):
		return "网络解析失败，请检查网络连接"
	case strings.Contains(fileErr, "unavailable"):
		return "视频不可用"
	case fileErr == "":
		return "mpv 无法播放该地址"
	default:
		return "播放出错：" + fileErr
	}
}

// failureHint 取流失败（LoadFailedError）提示：在 loadFailureHint 诊断基础上，
// 未配置 yt-dlp cookie/headers 且失败与风控相关（提示含“风控/拒绝访问”或
// file_error 含 403）时，附加 YT Music 登录（cookie）配置引导，给用户可操作方向。
// 已配置或非风控失败不加引导（避免噪音）。
func (m Model) failureHint(le *player.LoadFailedError) string {
	h := loadFailureHint(le.FileError)
	if !m.ytdlpConfigured &&
		(strings.Contains(h, "风控") || strings.Contains(h, "拒绝访问") || strings.Contains(le.FileError, "403")) {
		h += "；可在设置中配置 YT Music 登录（cookie）降低风控失败，重启生效"
	}
	return h
}

// skipFailedTrack 重试耗尽后跳过失败曲目：播放 tr 并设置跳过横幅。
// 失败曲目标题须在 beginPlay 前捕获（beginPlay 会替换 state.Track）。
func (m Model) skipFailedTrack(tr model.Track, hint string) (Model, tea.Cmd) {
	failed := m.state.Track
	m.retryCount = 0
	// 本轮已证明取流失败的曲目记入失败集合：队列回绕再次撞上它时停止而非重播
	//（集合在 TrackStartedEvent 清空：后续某曲成功加载即新一轮）。
	if failed != nil {
		m.failedTracks[failed.ID] = true
	}
	m2, cmd := m.beginPlay(tr)
	failedTitle := "当前歌曲"
	if failed != nil {
		failedTitle = failed.Title
	}
	m2, tcmd := m2.showToast(fmt.Sprintf("「%s」播放失败：%s，已重试 %d 次，跳过继续播放", failedTitle, hint, maxPlayRetries), toastWarning)
	return m2, tea.Batch(cmd, tcmd)
}

// stopAfterEnd 播放结束且无下一首：停在当前位置等待用户操作（空格重播同曲）。
func (m Model) stopAfterEnd() (Model, tea.Cmd) {
	m.ended = true
	m.refreshPreload()   // 播放停止：清空预加载目标（ended 下无下一首可预载）
	m = m.clearLoading() // 已停止：无加载中提示
	m.state.Playing = false
	m.home = m.home.syncState(m.state)
	return m.syncQueueViews(), nil
}

// startPlay 手动播放某曲目（替换语义）：清空队列 → 该曲入队为当前 → 播放。
// 成功时并行触发 歌词 / 封面 / 历史 三个异步 cmd（核心链路 1）；
// Play 失败时跳过全部异步 cmd（失败播放不进历史、不请求歌词/封面），
// 状态重置为空回到"未在播放"空态 + 错误 toast。
func (m Model) startPlay(track model.Track) (Model, tea.Cmd) {
	m.queue.Replace(track)
	m.retryCount = 0                    // 手动播放：全新重试预算
	m.queueSkip = false                 // 替换即重新对齐，解除删除解耦标记
	m.stallHopeless = map[string]bool{} // 手动重选 = 用户新意图：解除历史“重启无效”标记，给一首全新预算
	m.current = pageHome
	m2, cmd := m.playQueueTrack()
	m2.refreshPreload() // 替换语义 = 队列形态变更：重新计算预加载目标
	return m2, cmd
}

// startPlayList 用整个列表替换队列并从第一首开始播放（搜索页列表 p 键）。
func (m Model) startPlayList(tracks []model.Track, title string) (Model, tea.Cmd) {
	if len(tracks) == 0 {
		return m, nil
	}
	m.queue.ReplaceAll(tracks, 0)
	m.retryCount = 0
	m.queueSkip = false
	m.stallHopeless = map[string]bool{}
	m.current = pageHome
	m2, cmd := m.playQueueTrack()
	m2.refreshPreload()
	if title != "" {
		m2, tcmd := m2.showToast(fmt.Sprintf("已载入「%s」（%d 首）", title, len(tracks)), toastInfo)
		return m2, tea.Batch(cmd, tcmd)
	}
	return m2, cmd
}

// playQueueTrack 播放队列当前曲目（不修改队列结构）。
func (m Model) playQueueTrack() (Model, tea.Cmd) {
	tr, ok := m.queue.Current()
	if !ok {
		return m, nil
	}
	return m.beginPlay(tr)
}

// refreshLocalMetadata 对本地曲目重新读取标签元数据（Duration/Title/Artist
// 全量刷新，标签优先语义与 local.FromPath 一致）：播放列表/会话 JSON 快照
// 可能携带时长解析功能上线前扫描固化的陈旧 Duration=0——播放/恢复前刷新，
// 歌词请求（fetchLyricsCmd 的 /api/get）才携带真实时长，防 lrclib 因
// duration<1 拒绝请求（400）导致精确匹配链路中断。
// 刷新失败（文件被删等）沿用原 track 并记 Debug 日志，不阻断播放。
//
// 门控：仅 Duration<1（陈旧时长签名，即 400 问题的实际触发条件）时执行
// FromPath 同步文件 I/O；时长正确的曲目零开销跳过——本地每次切歌/恢复都
// 刷新会阻塞 UI 消息循环（最坏 VBR MP3 无 Xing 头逐帧扫描 100-300ms+）。
// 陈旧 Title/Artist 一并跳过：两者不参与歌词链破坏（lrclib 400 根因是
// duration<1，标题/歌手陈旧仅影响匹配精度，不中断请求）。
func refreshLocalMetadata(track model.Track) model.Track {
	if track.Source != model.SourceLocal || track.Duration >= 1 {
		return track
	}
	fresh, err := local.FromPath(track.URL)
	if err != nil {
		logger.Debug("本地曲目元数据刷新失败，沿用快照值: %s: %v", track.URL, err)
		return track
	}
	return fresh
}

// beginPlay 核心播放流程：置播放状态、同步调用 player.Play（
// root_test 的 TestPlayFlow 在 update 返回后立即断言 playCount，故必须同步）、
// 刷新队列展示；成功时并行触发 歌词/封面/历史 三个异步 cmd，
// Play 失败时跳过全部异步 cmd，状态重置为空回到"未在播放"空态 + 错误 toast。
// 音频缓存：命中 → 播本地文件（playingFromCache 置位，后续 LoadFailed 时
// 据此移除损坏条目）；未命中 → 播网络 URL（缓存预热统一在 TrackStarted
// 触发：mpv 取流成功后才启动后台下载，避免与 mpv 内置 yt-dlp 并发访问
// 同一 URL 放大 403 风控——回归：连播未缓存下一首卡住）。
// 注意：不重置 retryCount——自动重试也走本路径，重置会让重试预算
// 永不耗尽（回归：TestLoadFailRetriesExhaustedSkipsInQueue/StopsSingle）；
// 预算在 TrackStarted/TrackEnded/手动播放入口重置。
func (m Model) beginPlay(track model.Track) (Model, tea.Cmd) {
	// 新播放意图（用户/连播/重试/重播）：卡住重启计数清零（重播经 beginPlay 保留计数
	// 的逻辑不在本方法内——done 分支先 beginPlay 再回填 stallRestarts，见 update）。
	m.stallRestarts = 0
	// 本地曲目元数据刷新：持久化快照可能带陈旧 Duration=0（时长解析上线前
	// 扫描），刷新后后续 fetchLyricsCmd 携带真实时长，防 lrclib /api/get 400。
	// 失败沿用原 track 不阻断播放。
	track = refreshLocalMetadata(track)
	m.resuming = false // 任何 beginPlay = 用户新意图或重试：恢复上下文作废
	// （重试路径不会在 resuming=true 时发生——恢复中取流失败走恢复失败分支，不调度重试）
	m.playGen++ // 播放代际递增：使在途重试消息过期（用户换曲后不再重试旧曲）
	// 新加载开始：mpv 尚未开始播放（TrackStartedEvent 到达统一置 true）。
	// 放在此处（而非 URL 分支）保证 Play 成功/失败两个路径都重置。
	m.playStarted = false
	// fallback 重置：新播放代际（切本地/切歌/重播）下旧兜底状态（active/canceled）
	// 作废；在途兜底消息由 gen 校验丢弃（cacheFallbackDoneMsg 分支）。
	m.fallback = fallbackState{trackID: track.ID, gen: m.playGen}
	m.ended = false
	m.state = model.PlaybackState{Track: &track, Playing: true, Duration: track.Duration}
	m.toast = nil // 新曲目开始 = 新状态：清除活跃 toast
	m.home = m.home.resetForTrack(&track)
	m.queuePage = m.queuePage.setAITrack("", "") // 切歌：AI 展示覆盖作废
	target := track.URL
	// 本地曲目不参与网络缓存：mpv 直接 loadfile 本地路径即可（缓存对本地文件
	// 无意义），跳过 Lookup（不查询/刷新缓存索引）与 WaitDone 兜底监听（本地
	// 文件不存在“下载完成切本地”的兜底场景）。网络曲目：命中 → 播缓存文件
	//（playingFromCache 置位，后续 LoadFailed 时据此移除损坏条目）；未命中 →
	// 播网络 URL（缓存预热统一在 TrackStarted 触发）。
	var cacheDoneCmd tea.Cmd
	if track.Source == model.SourceLocal {
		m.playingFromCache = false
		logger.Info("播放(本地文件): %s - %s path=%s", track.Title, track.Artist, track.URL)
	} else {
		if path, ok := m.cache.Lookup(track.ID); ok {
			target = path
			m.playingFromCache = true
			logger.Info("播放(缓存命中): %s - %s (id=%s) 文件=%s", track.Title, track.Artist, track.ID, path)
		} else {
			m.playingFromCache = false
			logger.Info("播放: %s - %s (id=%s) url=%s", track.Title, track.Artist, track.ID, track.URL)
			// 缓存预热不在 beginPlay 触发（见上方注释）：TrackStarted 统一启动
		}
		// 缓存兜底监听（仅 URL 路径）：本曲已有在途下载（preload 预载/预热）时注册监听——
		// 下载完成若 mpv 仍未开始播放（TrackStarted 未到），自动改用本地缓存文件（用户需求：
		// “下载完成后如果 mpv 还是没有播放就改用下载的文件播放”）。只监听不启动：
		// 启动下载会与 mpv 内置 yt-dlp 并发访问同一 URL 放大 403 风控（6440188 教训），
		// 下载启动统一由 TrackStarted 预热/兜底分支负责。
		if done := m.cache.WaitDone(track.ID); done != nil {
			cacheDoneCmd = waitCacheDone(m.cache, track.ID, m.playGen, done)
		}
	}
	if err := m.player.Play(target); err != nil {
		logger.Error("播放命令失败: %s - %s (id=%s): %v", track.Title, track.Artist, track.ID, err)
		m = m.clearLoading() // 加载未开始即失败：无加载中提示
		m, cmd := m.showToast("播放失败: "+err.Error(), toastError)
		m.state = model.PlaybackState{}
		m.home = m.home.syncState(m.state)
		m.queuePage = m.queuePage.sync(m.queue)
		m.notifyTrack(nil)
		return m, cmd
	}
	m.loadingSince = time.Now() // 加载起始：TrackStarted/TrackEnded/Error 清除
	m.notifyTrack(&track)
	// 按模式设置单曲循环（mpv loop-file 是 per-file 属性，新 loadfile 自动重置，
	// 但 UI 显式设置保证切歌/切模式后循环状态与模式始终同步）。SetLoop 是
	// 同步调用，失败仅记 toast 不阻断播放；返回 cmd 结构与原来一致
	// （与歌词/封面/历史 fetch cmds 的 tea.Batch 合并）。
	var loopCmd tea.Cmd
	if err := m.player.SetLoop(m.queue.Mode() == queue.RepeatOne); err != nil {
		m, loopCmd = m.showToast("设置循环失败: "+err.Error(), toastError)
	}
	m, tcmd := m.armSpinnerTick() // 加载开始（loadingSince + 歌词加载中）：启动 tick 链
	m.lyricsSeq++
	seq := m.lyricsSeq
	return m.syncQueueViews(), tea.Batch(
		loopCmd,
		cacheDoneCmd,
		fetchLyricsCmd(m.lyrics, track, seq, lyricsRequestAuto),
		fetchCoverCmd(m.cover, track),
		addHistoryCmd(m.history, track),
		tcmd,
	)
}

// showToast 显示一条 toast（覆盖语义）：替换旧 toast 并重置消失定时器。
// 返回的 cmd 产生 toastExpireMsg（时长见 toastDuration）。
func (m Model) showToast(text string, kind toastKind) (Model, tea.Cmd) {
	m.toastID++
	id := m.toastID
	m.toast = &toast{text: text, kind: kind, id: id}
	return m, tea.Tick(toastDuration(kind), func(time.Time) tea.Msg {
		return toastExpireMsg{id: id}
	})
}

// notifyTrack 把当前曲目同步给外部消费者（如 MPRIS 服务）。回调在 tea
// update 循环内同步执行，外部实现需自行保证并发安全；onTrack 为 nil 时
// 直接跳过。
func (m Model) notifyTrack(t *model.Track) {
	if m.onTrack != nil {
		m.onTrack(t)
	}
}

// saveSession 把当前播放会话写入磁盘（尽力而为，失败仅记日志）。
// 无播放中曲目时删除会话文件（会话自然结束，避免恢复陈旧状态）。
func (m Model) saveSession() {
	if m.backend != nil {
		// 会话由后台持有并保存；客户端不写本地会话文件。
		return
	}
	if m.state.Track == nil {
		if err := m.session.Clear(); err != nil {
			logger.Warn("清除会话失败: %v", err)
		}
		return
	}
	st := session.State{
		Queue:    m.queue.Snapshot(),
		Position: m.state.Position,
		Ended:    m.ended,
	}
	if err := m.session.Save(st); err != nil {
		logger.Warn("保存会话失败: %v", err)
	}
}

// resumeCmd 续播恢复：PlayPaused 静默加载当前曲目并定位（不发声；定位随
// loadfile 的 start= 选项原子完成，避免加载窗口内 seek 被 mpv 拒绝的竞态，
// 见 mpv.go PlayPaused）。命中缓存 → 播本地文件（fromCache 标记回填至
// playingFromCache，异步 LoadFailedError 时据此移除损坏条目）；未命中 →
// 播网络 URL（缓存预热在 TrackStartedEvent 后触发，见下）。
// 本地曲目（Source=local）跳过 Lookup：缓存对本地文件无意义，fromCache 恒
// false，直接 PlayPaused 本地路径。
// IPC 层失败（PlayPaused 命令被拒）与缓存文件无关，不删条目。
// 缓存预热统一在 TrackStartedEvent 后触发（与 beginPlay 一致）：PlayPaused
// 的 IPC 成功只代表命令被接受，mpv 取流成功（file-loaded）后才启动后台
// 下载——避免与 mpv 内置 yt-dlp 并发访问同一 URL 放大 403 风控。
func resumeCmd(m Model) tea.Cmd {
	track := m.resume.track
	pos := m.resume.pos
	return func() tea.Msg {
		target := track.URL
		fromCache := false
		// 本地曲目不参与网络缓存：mpv 直接播放本地路径（缓存对本地文件无意义），
		// 跳过 Lookup（不查询/刷新缓存索引，fromCache 恒 false）。
		if track.Source != model.SourceLocal {
			if path, ok := m.cache.Lookup(track.ID); ok {
				target = path
				fromCache = true
			}
		}
		logger.Info("续播恢复: %s - %s (id=%s) pos=%.1f fromCache=%v", track.Title, track.Artist, track.ID, pos, fromCache)
		if err := m.player.PlayPaused(target, pos); err != nil {
			logger.Error("续播恢复失败: %v", err)
			return resumeResultMsg{err: err, fromCache: fromCache}
		}
		return resumeResultMsg{fromCache: fromCache}
	}
}

// lyricsBudget 单次歌词请求总预算（AI 识别 + 严格重查 + 兜底 + 纯文本）。
const lyricsBudget = 40 * time.Second

func fetchLyricsCmd(c lyrics.Fetcher, track model.Track, seq int, kind lyricsRequestKind) tea.Cmd {
	return func() tea.Msg {
		// 40s 总预算：AI 识别（子预算 25s，大模型首 token 慢——实测
		// qwen3.7-plus 11.4s，高峰期 20s+）+ 严格重查 + 确定性兜底。
		// 曾用 10s：AI 请求在等待期被掐断，识别永不成功（回归：
		// ai.jsonl 无记录）。
		ctx, cancel := context.WithTimeout(context.Background(), lyricsBudget)
		defer cancel()
		var res lyrics.FetchResult
		var err error
		switch kind {
		case lyricsRequestRefresh:
			// 强制刷新：优先调用 Refresher（EnhancedClient 清除 AI/LRC 缓存后
			// 从 AI 分析 title 开始）；未实现时退化为普通重新获取。
			if r, ok := c.(lyrics.Refresher); ok {
				res, err = r.Refresh(ctx, track)
			} else {
				res, err = c.Fetch(ctx, track)
			}
		default:
			res, err = c.Fetch(ctx, track)
		}
		return lyricsResultMsg{trackID: track.ID, seq: seq, kind: kind, lyrics: res.Lyrics, title: res.Title, artist: res.Artist, err: err}
	}
}

// fetchLyricsManualCmd 按手动输入的歌名/歌手获取歌词（不经 AI）。
// 结果始终携带手动输入值作为展示标题/歌手（即使未找到歌词/请求失败），
// 让用户输入的正确信息立即体现在界面。
func fetchLyricsManualCmd(c lyrics.Fetcher, track model.Track, title, artist string, seq int) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), lyricsBudget)
		defer cancel()
		var res lyrics.FetchResult
		var err error
		if mf, ok := c.(lyrics.ManualFetcher); ok {
			res, err = mf.FetchManual(ctx, track, title, artist)
		} else {
			q := track
			q.Title, q.Artist = title, artist
			res, err = c.Fetch(ctx, q)
		}
		return lyricsResultMsg{
			trackID: track.ID,
			seq:     seq,
			kind:    lyricsRequestManual,
			lyrics:  res.Lyrics,
			title:   title,
			artist:  artist,
			err:     err,
		}
	}
}

func fetchCoverCmd(f *cover.Fetcher, track model.Track) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		path, err := f.Fetch(ctx, track)
		return coverResultMsg{trackID: track.ID, path: path, err: err}
	}
}

func addHistoryCmd(h *history.Store, track model.Track) tea.Cmd {
	return func() tea.Msg {
		return historyResultMsg{err: h.Add(track)}
	}
}

// handleMprisReq 消费一条 MPRIS 控制器请求：与对应 UI 键位同一编排路径。
// 所有分支都必须回写 reply（D-Bus goroutine 同步等待）并重新订阅请求流
// （cmd 链不丢，同 TrackEnded 分支约束）。
func (m Model) handleMprisReq(req mprisReq) (Model, tea.Cmd) {
	// 防御：无控制器桥（测试手搭 Model 未走 NewModel）时回包并忽略请求
	if m.mprisCtrl == nil {
		req.reply <- nil
		return m, nil
	}
	switch req.kind {
	case reqNext:
		if tr, ok := m.queue.Next(); ok {
			m.retryCount = 0
			m.queueSkip = false
			m.current = pageHome
			m2, cmd := m.beginPlay(tr)
			m2.refreshPreload() // 切歌后重算预加载目标（preloader 为指针，副本共享）
			req.reply <- nil
			return m2, tea.Batch(cmd, subscribeMprisReqs(m.mprisCtrl.reqs))
		}
		req.reply <- queue.ErrEmpty
		return m, subscribeMprisReqs(m.mprisCtrl.reqs)
	case reqPrev:
		if tr, ok := m.queue.Prev(); ok {
			m.retryCount = 0
			m.queueSkip = false
			m.current = pageHome
			m2, cmd := m.beginPlay(tr)
			m2.refreshPreload()
			req.reply <- nil
			return m2, tea.Batch(cmd, subscribeMprisReqs(m.mprisCtrl.reqs))
		}
		req.reply <- queue.ErrEmpty
		return m, subscribeMprisReqs(m.mprisCtrl.reqs)
	case reqSetMode:
		// 必须先回包再切模式：D-Bus 侧 prop.Set 持锁等待 reply，applyMode 内的
		// notifyModeChanged→SyncMode 要抢同一把 prop 锁——先回包让 Set 返回
		// 释放锁，避免循环等待死锁（reviewer 实证复现，回归测试见 mpris 包）。
		req.reply <- nil
		m2, cmd := m.applyMode(req.mode)
		return m2, tea.Batch(cmd, subscribeMprisReqs(m.mprisCtrl.reqs))
	}
	req.reply <- nil
	return m, subscribeMprisReqs(m.mprisCtrl.reqs)
}

// applyMode 绝对模式切换（MPRIS 写 LoopStatus/Shuffle 与 UI 三态循环共用）：
// SetMode + 同步 mpv 单曲循环 + 重算预加载 + 重建队列视图 + 通知 MPRIS 同步。
// 同模式切换为 no-op：不通知（避免 MPRIS 无谓 PropertiesChanged，与
// notifyModeChanged 注释约定一致）；SetLoop 失败仅 toast 不阻断（模式已切换，
// 与 s 键原行为一致）。
func (m Model) applyMode(mode queue.Mode) (Model, tea.Cmd) {
	// 同模式 no-op：不 SetLoop、不通知（与 queue.SetMode 同模式返回一致）
	if m.queue.Mode() == mode {
		return m, nil
	}
	prev := m.queue.Mode()
	m.queue.SetMode(mode)
	// 模式影响预加载门控（RepeatOne 跳过预载）：切换后立即重算目标
	m.refreshPreload()
	if m.queue.Mode() != prev {
		m.notifyModeChanged()
	}
	if err := m.player.SetLoop(mode == queue.RepeatOne); err != nil {
		m, cmd := m.showToast("设置循环失败: "+err.Error(), toastError)
		return m.syncQueueViews(), cmd
	}
	return m.syncQueueViews(), nil
}

// cycleMode 三态循环切换播放模式：Sequential→Shuffle→RepeatOne→Sequential。
// 首页模式按钮（toggleModeMsg）与队列页 s 键（queueModeMsg）共用。
func (m Model) cycleMode() (Model, tea.Cmd) {
	if m.backend != nil {
		_ = m.backend.CycleMode()
		return m, nil
	}
	var next queue.Mode
	switch m.queue.Mode() {
	case queue.Sequential:
		next = queue.Shuffle
	case queue.Shuffle:
		next = queue.RepeatOne
	default:
		next = queue.Sequential
	}
	return m.applyMode(next)
}

// notifyModeChanged 通知外部消费者（MPRIS）播放模式已变更；nil 安全。
// 调用方保证仅在模式实际变化后调用（applyMode 同模式切换不通知）。
func (m Model) notifyModeChanged() {
	if m.mprisCtrl != nil && m.mprisCtrl.onModeChanged != nil {
		m.mprisCtrl.onModeChanged(m.queue.Mode())
	}
}

// togglePlay 全局空格：播放中→暂停；已结束/出错→重播同曲（ended）；
// 暂停→继续；未播放时忽略。
func (m Model) togglePlay() (Model, tea.Cmd) {
	if m.backend != nil {
		_ = m.backend.TogglePlay()
		return m, nil
	}
	if m.ended {
		return m.restartSameTrack()
	}
	if m.state.Track == nil {
		return m, nil
	}
	if m.state.Playing {
		// 缓存兜底等待期间用户暂停 = 取消兜底（下载完成不再切本地，避免打扰用户）：
		// 转停止态（ended），保留原错误提示，空格可重播（restartSameTrack）。
		if m.fallback.active {
			logger.Warn("用户暂停，取消缓存兜底等待")
			m.fallback.active = false
			m.fallback.canceled = true
			m.ended = true
			m.refreshPreload()   // ended 门控：清空预加载目标（与其他停止路径一致，审查 P2）
			m = m.clearLoading() // 用户暂停取消兜底：无加载中提示
			m.state.Playing = false
			m.home = m.home.syncState(m.state)
			m, cmd := m.showToast("已取消缓存兜底："+m.fallback.hint, toastError)
			return m, tea.Batch(cmd)
		}
		return m, func() tea.Msg {
			return playerOpResultMsg{err: m.player.Pause()}
		}
	}
	logger.Debug("用户继续播放")
	return m, func() tea.Msg {
		return playerOpResultMsg{err: m.player.Resume()}
	}
}

// restartSameTrack 播放结束/出错后空格 → 重播当前歌曲（不动队列）。
// 注意：不得复用 startPlay——它是替换语义（清空队列 + 单曲入队），网络失败
// 停止后重播会把整个队列误抹成只剩当前曲（回归：TestRestartAfterLoadFail
// ExhaustedKeepsQueue / TestRestartAfterFallbackCancelKeepsQueue）。
// 重播只重载当前曲：队列结构与指针原样保留，后续连播照常从原位置推进。
// mpv 存活时正常重载；mpv 已死时 Play 失败会走 beginPlay 失败路径
// （重置状态并报错），行为自洽。Track 为 nil（如播放失败已重置）时忽略。
func (m Model) restartSameTrack() (Model, tea.Cmd) {
	if m.state.Track == nil {
		return m, nil
	}
	// 手动重播 = 用户新意图：全新重试预算 + 解除删除解耦标记（与 startPlay
	// 的预算语义一致；queueSkip 残留会让 TrackEnded 重复播放顺延曲目）。
	m.retryCount = 0
	m.queueSkip = false
	m.stallHopeless = map[string]bool{}
	m2, cmd := m.beginPlay(*m.state.Track)
	m2.refreshPreload() // 重播同曲：next 候选未变，预载目标槽位按新播放轮重建
	return m2, cmd
}

// seekCmd 首页 ←/→ 触发的 seek（绝对位置，UI 侧已 clamp）。
func seekCmd(p player.Player, target float64) tea.Cmd {
	logger.Debug("seek 到 %.1fs", target)
	return func() tea.Msg {
		return playerOpResultMsg{err: p.Seek(target)}
	}
}

func emitTrackSelected(track model.Track) tea.Cmd {
	return func() tea.Msg { return trackSelectedMsg{track: track} }
}

func emitTrackAppend(track model.Track) tea.Cmd {
	return func() tea.Msg { return trackAppendMsg{track: track} }
}

func emitTrackInsertNext(track model.Track) tea.Cmd {
	return func() tea.Msg { return trackInsertNextMsg{track: track} }
}

func emitPlayTracks(tracks []model.Track, title string) tea.Cmd {
	return func() tea.Msg { return playTracksMsg{tracks: tracks, title: title} }
}

func emitOpenAddPicker(tracks []model.Track, title string) tea.Cmd {
	return func() tea.Msg { return openAddPickerMsg{tracks: tracks, title: title} }
}

func emitQueuePlay(index int) tea.Cmd {
	return func() tea.Msg { return queuePlayMsg{index: index} }
}

func emitQueueDelete(index int) tea.Cmd {
	return func() tea.Msg { return queueDeleteMsg{index: index} }
}

func emitQueueMove(from, to int) tea.Cmd {
	return func() tea.Msg { return queueMoveMsg{from: from, to: to} }
}

func emitQueueClear() tea.Cmd {
	return func() tea.Msg { return queueClearMsg{} }
}

func emitQueueMode() tea.Cmd {
	return func() tea.Msg { return queueModeMsg{} }
}

func emitDeleteEntry(id, source string) tea.Cmd {
	return func() tea.Msg { return deleteEntryMsg{id: id, source: source} }
}

func emitClearHistory() tea.Cmd {
	return func() tea.Msg { return clearHistoryMsg{} }
}

// onMouse 处理鼠标事件：Tab 栏（屏幕第 2 行 Y==1，bubbletea X/Y 为 0-based）——
// 点击标签（左键按下）切换页面；Y==0 为顶部空行、Y==2 为分隔线行（点击/移动
// 与页面区行为一致：清除悬停并委托页面，无特殊处理）；页面区（Y>=3）事件不
// 拦截，交给当前页面（歌词区 viewport 原生支持滚轮；bubbles v1.0.0 的列表/
// 输入框暂无鼠标处理）。
// 悬停高亮（hoverTab）：CellMotion 下无按键移动不上报任何事件，悬停高亮仅在
// 拖拽（按下移动）时短暂出现；拖拽结束（释放）必须清除，否则残留高亮。
func (m Model) onMouse(msg tea.MouseMsg) (Model, tea.Cmd) {
	// 选择器打开时忽略一切鼠标事件（与“选择器打开时所有输入交给选择器”的语义一致）：
	// 点击 Tab 栏/页面区域不得穿透改 m.current 或落到页面。
	if m.plPicker != nil || m.lyricInput != nil {
		return m, nil
	}
	mPos := msg.Mouse()
	if mPos.Y != 1 {
		// 鼠标不在 Tab 栏（空行/分隔线/页面区）：清除悬停高亮，事件交给页面
		if m.hoverTab >= 0 {
			m.hoverTab = -1
		}
		return m.delegate(msg)
	}
	p, ok := m.tabHitAt(mPos.X)
	switch msg.(type) {
	case tea.MouseMotionMsg:
		if ok {
			m.hoverTab = int(p)
		} else {
			m.hoverTab = -1
		}
		return m, nil // 悬停事件不落到页面
	case tea.MouseClickMsg:
		m.hoverTab = -1 // 点击后清除悬停
		if mPos.Button == tea.MouseLeft && ok {
			m.current = p
		}
		return m, nil
	case tea.MouseReleaseMsg:
		m.hoverTab = -1 // 拖拽结束清除残留高亮（CellMotion 下无按键移动不上报）
		return m, nil
	}
	return m, nil // 其余（滚轮等）在 Tab 栏上不处理
}

// switchPage 处理切页按键：Tab 正向循环
// （首页→队列→播放列表→搜索→历史→首页）、Shift+Tab 反向循环、1/2/3/4/5 直达。
// （Ctrl+←/→ 已不再切页——改为全局上一首/下一首，见 Update 全局按键分支。）
func (m Model) switchPage(key string) Model {
	switch key {
	case "1":
		m.current = pageHome
	case "2":
		m.current = pageQueue
	case "3":
		m.current = pagePlaylists
	case "4":
		m.current = pageSearch
	case "5":
		m.current = pageHistory
	case "shift+tab":
		m.current = page((int(m.current) + 4) % 5)
	default: // tab
		m.current = page((int(m.current) + 1) % 5)
	}
	return m
}

// delegate 把消息交给当前页面处理。
func (m Model) delegate(msg tea.Msg) (Model, tea.Cmd) {
	switch m.current {
	case pageHome:
		var cmd tea.Cmd
		m.home, cmd = m.home.Update(msg)
		return m, cmd
	case pageQueue:
		var cmd tea.Cmd
		m.queuePage, cmd = m.queuePage.Update(msg)
		return m, cmd
	case pagePlaylists:
		var cmd tea.Cmd
		m.plPage, cmd = m.plPage.Update(msg)
		return m, cmd
	case pageSearch:
		var cmd tea.Cmd
		m.searchPage, cmd = m.searchPage.Update(msg)
		if cmd == nil {
			return m, nil
		}
		// 搜索 Enter 等可能置 searchLoading：按需启动 tick 链（搜索 spinner 动画）。
		// 无需启动时保持单 cmd 形态（测试 execCmds 直接取结果）。
		m, tcmd := m.armSpinnerTick()
		if tcmd == nil {
			return m, cmd
		}
		return m, tea.Batch(cmd, tcmd)
	case pageHistory:
		var cmd tea.Cmd
		m.historyPage, cmd = m.historyPage.Update(msg)
		return m, cmd
	}
	return m, nil
}

// typingText 返回是否有输入框处于聚焦（搜索关键词/播放列表命名/队列历史
// 页 / 过滤）：聚焦时字符类全局键（空格/a/q）让位给输入框。
func (m Model) typingText() bool {
	switch m.current {
	case pageSearch:
		return m.searchPage.typing()
	case pagePlaylists:
		return m.plPage.typing()
	case pageQueue:
		return m.queuePage.typing()
	case pageHistory:
		return m.historyPage.typing()
	}
	return false
}

// adjustLyricOffset 全局歌词时间偏移：同步歌词存在时平移内存行时间戳并
// 重算当前行，同时写回本地 LRC 缓存文件（无缓存文件不创建）；无歌词
// 静默忽略（无 toast）；toast 展示累计偏移。
func (m Model) adjustLyricOffset(delta float64) (Model, tea.Cmd) {
	if m.home.lyricsState != lyricsSynced || m.home.lyrics == nil {
		logger.Info("歌词偏移: 忽略——无同步歌词（state=%d）", m.home.lyricsState)
		return m, nil // 静默忽略
	}
	if m.backend != nil {
		// 歌词缓存写回由 daemon 执行；本地先平移用于即时展示，daemon 随后的
		// Data.Lyrics 快照会带上累计 offset 与平移后的行（按 Rev 应用）。
		if err := m.backend.LyricsShift(delta); err != nil {
			logger.Warn("歌词偏移失败: %v", err)
			return m, nil
		}
		m.home = m.home.shiftLyrics(delta)
		return m.showToast(fmt.Sprintf("歌词偏移 %+.1fs", m.home.lyricOffset), toastInfo)
	}
	m.home = m.home.shiftLyrics(delta)
	if rw, ok := m.lyrics.(lyrics.CacheRewriter); ok {
		title, artist := m.home.cacheKey()
		logger.Info("歌词偏移: delta=%+.1fs 累计=%+.1fs 行数=%d 写回 LRC 缓存 %q/%q",
			delta, m.home.lyricOffset, len(m.home.lyrics.Lines), title, artist)
		rw.RewriteCache(title, artist, m.home.lyrics)
	} else {
		logger.Info("歌词偏移: delta=%+.1fs 累计=%+.1fs 行数=%d（歌词服务无 LRC 缓存，仅内存偏移）",
			delta, m.home.lyricOffset, len(m.home.lyrics.Lines))
	}
	return m.showToast(fmt.Sprintf("歌词偏移 %+.1fs", m.home.lyricOffset), toastInfo)
}

// ctrlShiftLyricKey 识别 Ctrl+Shift+I/O/P 三个首页歌词快捷键，返回统一小写
// 按键名；非目标键返回空串。部分终端会把字母以大写 Text 上报（msg.String()
// 会返回 "B"），故按 Keystroke() 物理键位判断并转小写匹配。
func ctrlShiftLyricKey(msg tea.KeyPressMsg) string {
	k := strings.ToLower(msg.Keystroke())
	switch k {
	case "ctrl+shift+i", "ctrl+shift+o", "ctrl+shift+p":
		return k
	}
	return ""
}

// startRefreshLyrics 首页 Ctrl+Shift+I：从 AI 重新分析 title 获取歌词。
// 清除旧歌词展示进入加载态并作废在途歌词请求（seq 自增），由 Refresher
// 清缓存后重新识别；无 AI 配置时退化为确定性重新获取。
func (m Model) startRefreshLyrics() (Model, tea.Cmd) {
	if m.state.Track == nil {
		return m.showToast("当前没有播放的歌曲", toastError)
	}
	if m.backend != nil {
		// 歌词获取（含 AI 重新识别）由 daemon 执行。
		if err := m.backend.LyricsRefresh(); err != nil {
			m, cmd := m.showToast("歌词刷新失败: "+err.Error(), toastError)
			return m, cmd
		}
		m.home = m.home.setLyricsLoading()
		m, tcmd := m.armSpinnerTick()
		return m, tcmd
	}
	if m.lyrics == nil {
		return m.showToast("歌词服务不可用", toastError)
	}
	m.lyricsSeq++
	seq := m.lyricsSeq
	track := *m.state.Track
	m.home = m.home.setLyricsLoading()
	m, tcmd := m.armSpinnerTick()
	return m, tea.Batch(tcmd, fetchLyricsCmd(m.lyrics, track, seq, lyricsRequestRefresh))
}

// startManualLyrics 首页 Ctrl+Shift+O 提交后：按手动输入的歌名/歌手获取
// 歌词（跳过 AI）。同刷新路径一样进入加载态并作废在途请求。
func (m Model) startManualLyrics(title, artist string) (Model, tea.Cmd) {
	if m.state.Track == nil {
		return m.showToast("当前没有播放的歌曲", toastError)
	}
	if m.backend != nil {
		// 手动歌名/歌手获取（跳过 AI）由 daemon 执行。
		if err := m.backend.LyricsFetchManual(title, artist); err != nil {
			m, cmd := m.showToast("歌词获取失败: "+err.Error(), toastError)
			return m, cmd
		}
		m.home = m.home.setLyricsLoading()
		m, tcmd := m.armSpinnerTick()
		return m, tcmd
	}
	if m.lyrics == nil {
		return m.showToast("歌词服务不可用", toastError)
	}
	m.lyricsSeq++
	seq := m.lyricsSeq
	track := *m.state.Track
	m.home = m.home.setLyricsLoading()
	m, tcmd := m.armSpinnerTick()
	return m, tea.Batch(tcmd, fetchLyricsManualCmd(m.lyrics, track, title, artist, seq))
}

// openLyricsInput 首页 Ctrl+Shift+O：弹出歌手/歌名输入框，预填当前展示的
// 歌名/歌手（AI 清洗结果优先，回落原始标题），便于直接修改。
func (m Model) openLyricsInput() (Model, tea.Cmd) {
	if m.state.Track == nil {
		return m.showToast("当前没有播放的歌曲", toastError)
	}
	title, artist := m.home.cacheKey()
	q, cmd := newLyricQueryModel(title, artist)
	q = q.setSize(m.width, m.height)
	m.lyricInput = &q
	return m, cmd
}

// deleteCurrentLyrics 首页 Ctrl+Shift+P：删除当前歌曲的歌词缓存（AI 结果
// 与 LRC 文件）并清空展示；同时作废在途歌词请求，避免旧结果把歌词填回来。
func (m Model) deleteCurrentLyrics() (Model, tea.Cmd) {
	if m.state.Track == nil {
		return m.showToast("当前没有播放的歌曲", toastError)
	}
	if m.backend != nil {
		// 缓存删除与 MPRIS 标题恢复由 daemon 执行（Data 推送会带回清空后的状态）。
		err := m.backend.LyricsDeleteCache()
		m.home = m.home.clearLyrics()
		m.home = m.home.setAITrack("", "")
		m.queuePage = m.queuePage.setAITrack("", "")
		m = m.syncQueueViews()
		if err != nil {
			logger.Warn("删除歌词缓存失败: %v", err)
			m, cmd := m.showToast("删除歌词缓存失败: "+err.Error(), toastError)
			return m, cmd
		}
		return m.showToast("已删除歌词缓存", toastSuccess)
	}
	track := *m.state.Track
	title, artist := m.home.cacheKey()
	var err error
	if d, ok := m.lyrics.(lyrics.CacheDeleter); ok {
		err = d.DeleteCache(track, title, artist)
	}
	m.lyricsSeq++
	m.home = m.home.clearLyrics()
	m.home = m.home.setAITrack("", "")
	m.queuePage = m.queuePage.setAITrack("", "")
	m = m.syncQueueViews()
	if m.onTrack != nil {
		m.onTrack(&track)
	}
	if err != nil {
		logger.Warn("删除歌词缓存失败: %v", err)
		return m.showToast("删除歌词缓存失败: "+err.Error(), toastError)
	}
	return m.showToast("已删除歌词缓存", toastSuccess)
}

// selectedTrack 返回当前页面选中的歌曲（供全局 a 键添加到播放列表）；
// 首页/队列页无选中歌曲语义，返回 false。
func (m Model) selectedTrack() (model.Track, bool) {
	switch m.current {
	case pageSearch:
		return m.searchPage.selectedTrack()
	case pageHistory:
		return m.historyPage.selectedTrack()
	case pagePlaylists:
		return m.plPage.selectedTrack()
	}
	return model.Track{}, false
}

// syncQueueViews 队列变化后同步队列页与首页的队列信息展示。
// 首页展示 1 基位置：currentIdx=-1（无当前曲目）时显示 0。
func (m Model) syncQueueViews() Model {
	m.home = m.home.setQueueInfo(m.queue.CurrentIndex()+1, m.queue.Len(), m.queue.Mode())
	m.queuePage = m.queuePage.sync(m.queue)
	return m
}

// refreshHistory 从 store 重新加载历史并刷新页面。
func (m Model) refreshHistory() Model {
	m.historyPage = m.historyPage.setEntries(m.history.Entries())
	return m
}
