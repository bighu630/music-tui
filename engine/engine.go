// Package engine 实现 music-tui 的播放引擎：独立于 UI/bubbletea 的播放状态机。
//
// 职责边界：
//   - 拥有 mpv（player.Player）事件消费、播放队列推进、取流失败重试、卡住
//     重启、缓存兜底、preload 调度、会话恢复/保存、播放开始写历史。
//   - 不依赖 UI 页面、bubbletea、MPRIS、歌单 store；用户可见提示以 Notice
//     事件发出，由上层（service/daemon/前端）转成 toast 或广播。
//   - 歌词/封面拉取属于前端（engine 不感知）：前端通过 Snapshot 变化自行触发。
//
// 并发模型：全部播放状态由单个 loop goroutine 拥有（Start 前由 restoreSession
// 初始化）；外部只经 inbox 投递闭包命令，绝不直接读写状态。对外的只读查询
// （Snapshot/State/Mode/Len）经过锁或 queue 自身锁。状态变化后向订阅者发布
// 最新 Snapshot（缓冲 1，合并旧值）；Notice 独立有界通道广播。
package engine

import (
	"sync"
	"sync/atomic"
	"time"

	"music-tui/cache"
	"music-tui/history"
	"music-tui/logger"
	"music-tui/model"
	"music-tui/player"
	"music-tui/preload"
	"music-tui/queue"
	"music-tui/session"
)

// NoticeKind 用户提示级别（与 UI toast 的语义一一对应，由前端映射样式/时长）。
type NoticeKind int

const (
	NoticeInfo NoticeKind = iota
	NoticeSuccess
	NoticeWarning
	NoticeError
)

// Notice 一条用户可见提示（原 ui.showToast 的播放相关内容）。
type Notice struct {
	Text string
	Kind NoticeKind
}

// State 是播放状态的对外快照（小、高频变化）。
type State struct {
	Track      *model.Track // 当前曲目；nil = 未播放/已停止
	Playing    bool
	Position   float64
	Duration   float64
	Ended      bool
	Loading    bool // 是否有加载进行中（mpv 尚未开始播放）
	Mode       queue.Mode
	QueueIndex int // 当前曲目在队列中的下标；-1 = 无
	QueueLen   int
	PlayGen    int // 播放代际：每次 beginPlay 递增（前端据此触发歌词/封面）
}

// Snapshot 是引擎对外发布的完整状态快照（含队列副本）。
type Snapshot struct {
	State State
	Queue queue.Snapshot
}

// Deps 是引擎构造依赖（由进程组装方注入）。
type Deps struct {
	Player          player.Player
	Cache           *cache.Manager // nil 视为禁用缓存
	History         *history.Store // 可为 nil（不写历史）
	Session         *session.Store // 可为 nil（不恢复/保存会话）
	YtdlpConfigured bool           // 是否已配置 yt-dlp cookie/headers（失败提示引导）
}

const (
	// MaxPlayRetries 每首曲目取流失败自动重试次数上限（与旧 UI 行为一致）。
	MaxPlayRetries = 2
	// MaxStallRestarts 卡住自动重启次数上限：1 = 重启一次后复查。
	MaxStallRestarts = 1
	// stallFailHint 卡住重启耗尽后的失败链提示文案。
	stallFailHint = "播放无进展（mpv 未开始推进）"
	// saveInterval 会话自动保存节流间隔。
	saveInterval = 5 * time.Second
)

// 包级可调变量（测试可调短，语义同旧 ui/root.go 的包级变量）。
var (
	RetryBackoff        = 2 * time.Second  // 取流失败自动重试间隔
	FallbackWaitTimeout = 90 * time.Second // 缓存兜底等待下载完成的上限
	progressWindow      = 200 * time.Millisecond
)

// fallbackState 缓存兜底状态机（与旧 ui.fallbackState 语义一致）。
type fallbackState struct {
	active        bool
	trackID       string
	gen           int
	hint          string
	isLoadTimeout bool
	canceled      bool
}

// resumeInfo 待恢复的会话信息（restoreSession 填充，Start 启动恢复）。
type resumeInfo struct {
	track model.Track
	pos   float64
}

// Engine 播放引擎。New 之后必须 Start 才会处理事件；Stop 幂等。
type Engine struct {
	player          player.Player
	cache           *cache.Manager
	history         *history.Store
	session         *session.Store
	ytdlpConfigured bool
	queue           *queue.Queue
	preloader       *preload.Scheduler

	inbox   chan func()
	stop    chan struct{}
	done    chan struct{}
	started atomic.Bool
	stopMu  sync.Once
	wg      sync.WaitGroup

	// 订阅与对外快照（subMu 保护）。
	subMu     sync.Mutex
	latest    Snapshot
	hasLatest bool
	subs      map[int]chan Snapshot
	notices   map[int]chan Notice
	nextSub   int
	dropped   atomic.Int64 // 丢弃的 Notice 计数（发送队列满）

	// 以下状态仅由 loop goroutine 读写（Start 前的 restoreSession 除外）。
	state            model.PlaybackState
	ended            bool
	playStarted      bool
	resuming         bool
	loadingSince     time.Time
	retryCount       int
	playGen          int
	queueSkip        bool
	fallback         fallbackState
	stallRestarts    int
	stallHopeless    map[string]bool
	failedTracks     map[string]bool
	playingFromCache bool
	lastSave         time.Time
	resume           *resumeInfo
}

// New 创建引擎（尚未启动；Start 后开始消费 mpv 事件与命令）。
// cache 为 nil 时使用禁用态缓存；history/session 可为 nil（对应功能跳过）。
func New(d Deps) *Engine {
	if d.Cache == nil {
		d.Cache = cache.Disabled()
	}
	e := &Engine{
		player:          d.Player,
		cache:           d.Cache,
		history:         d.History,
		session:         d.Session,
		ytdlpConfigured: d.YtdlpConfigured,
		queue:           queue.New(),
		preloader:       preload.New(d.Cache),
		inbox:           make(chan func(), 64),
		stop:            make(chan struct{}),
		done:            make(chan struct{}),
		subs:            map[int]chan Snapshot{},
		notices:         map[int]chan Notice{},
		failedTracks:    map[string]bool{},
		stallHopeless:   map[string]bool{},
	}
	// 会话恢复在构造期完成（无并发、尚未启动 loop）：daemon 需要在启动 engine
	// 循环与 MPRIS 之前拿到恢复后的当前曲目（预置 MPRIS Metadata），并保证
	// 恢复只发生一次。PlayPaused 仍由 Start 触发（见下方 resume 处理）。
	e.restoreSession()
	e.publish()
	return e
}

// Start 启动事件循环与玩家事件泵（并触发会话恢复的 PlayPaused）。重复调用无副作用。
func (e *Engine) Start() {
	if !e.started.CompareAndSwap(false, true) {
		return
	}
	go e.loop()
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		e.pumpPlayer()
	}()
	if e.resume != nil {
		r := *e.resume
		e.resume = nil
		// 在 loop 内派生恢复 goroutine（保证与 Stop 的 wg 生命周期不竞态）。
		e.send(func() {
			e.goAsync(func() { e.runResume(r) })
		})
	}
}

// Stop 优雅停止：保存会话、停止 preload、等待事件泵/定时 goroutine 退出。
// 不关闭 player（生命周期归宿主）。幂等。
func (e *Engine) Stop() {
	e.stopMu.Do(func() {
		if !e.started.Load() {
			e.preloader.Stop()
			return
		}
		close(e.stop)
		<-e.done
		e.preloader.Stop()
		e.wg.Wait()
	})
}

// loop 是引擎主循环：串行处理 inbox 闭包；停止时保存会话后退出。
func (e *Engine) loop() {
	defer close(e.done)
	for {
		// 停止优先：连续事件流下也能及时退出。
		select {
		case <-e.stop:
			e.saveSession()
			e.publish()
			return
		default:
		}
		select {
		case fn := <-e.inbox:
			fn()
			e.publish()
		case <-e.stop:
			e.saveSession()
			e.publish()
			return
		}
	}
}

// send 向 loop 投递闭包；已停止时丢弃（绝不阻塞停止流程）。
func (e *Engine) send(fn func()) {
	select {
	case e.inbox <- fn:
	case <-e.stop:
	}
}

// goAsync 在 loop 内派生辅助 goroutine（计时/等待/玩家操作）。只在 loop 内调用，
// 保证 Stop 的 wg.Wait 不会与 Add 竞态。
func (e *Engine) goAsync(fn func()) {
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		fn()
	}()
}

// after 延迟 d 后在 loop 内执行 fn（Stop 时放弃）。
func (e *Engine) after(d time.Duration, fn func()) {
	e.goAsync(func() {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
			e.send(fn)
		case <-e.stop:
		}
	})
}

// waitDone 等待 done 关闭后在 loop 内执行 fn（Stop 时放弃）。
func (e *Engine) waitDone(done <-chan struct{}, fn func()) {
	e.goAsync(func() {
		select {
		case <-done:
			e.send(fn)
		case <-e.stop:
		}
	})
}

// pumpPlayer 消费播放器事件流（保留旧 UI 的 200ms 进度合并节流语义：
// 连续 ProgressEvent 合并为窗口内最新一条，其他事件立即放行）。
func (e *Engine) pumpPlayer() {
	th := newProgressThrottle(progressWindow)
	events := e.player.Events()
	for {
		// 优先消费到点的进度合并窗口（与旧 waitForPlayerEvents 两阶段优先一致）。
		select {
		case <-th.Fired():
			if pe, ok := th.Take(); ok {
				e.send(func() { e.onPlayerEvent(pe) })
			}
			continue
		default:
		}
		select {
		case <-e.stop:
			return
		case <-th.Fired():
			if pe, ok := th.Take(); ok {
				e.send(func() { e.onPlayerEvent(pe) })
			}
		case ev, ok := <-events:
			if !ok {
				return
			}
			if th.Push(ev) {
				e.send(func() { e.onPlayerEvent(ev) })
			}
		}
	}
}

// buildSnapshot 组装当前快照（拷贝 Track 与队列，避免订阅方与 loop 共享可变数据）。
func (e *Engine) buildSnapshot() Snapshot {
	st := State{
		Playing:    e.state.Playing,
		Position:   e.state.Position,
		Duration:   e.state.Duration,
		Ended:      e.ended,
		Loading:    !e.loadingSince.IsZero(),
		Mode:       e.queue.Mode(),
		QueueIndex: e.queue.CurrentIndex(),
		QueueLen:   e.queue.Len(),
		PlayGen:    e.playGen,
	}
	if e.state.Track != nil {
		cp := *e.state.Track
		st.Track = &cp
	}
	return Snapshot{State: st, Queue: e.queue.Snapshot()}
}

// publish 更新对外最新快照并通知所有订阅者（旧值被合并覆盖，慢消费者不阻塞）。
func (e *Engine) publish() {
	snap := e.buildSnapshot()
	e.subMu.Lock()
	e.latest = snap
	e.hasLatest = true
	for _, ch := range e.subs {
		select {
		case <-ch:
		default:
		}
		select {
		case ch <- snap:
		default:
		}
	}
	e.subMu.Unlock()
}

// Subscribe 订阅状态快照（缓冲 1，合并旧值）；取消函数幂等。
func (e *Engine) Subscribe() (<-chan Snapshot, func()) {
	ch := make(chan Snapshot, 1)
	e.subMu.Lock()
	id := e.nextSub
	e.nextSub++
	e.subs[id] = ch
	if e.hasLatest {
		select {
		case ch <- e.latest:
		default:
		}
	}
	e.subMu.Unlock()
	var once sync.Once
	cancel := func() {
		once.Do(func() {
			e.subMu.Lock()
			delete(e.subs, id)
			e.subMu.Unlock()
		})
	}
	return ch, cancel
}

// SubscribeNotices 订阅用户提示（有界缓冲；满时丢弃并计数，不阻塞播放线程）。
func (e *Engine) SubscribeNotices() (<-chan Notice, func()) {
	ch := make(chan Notice, 64)
	e.subMu.Lock()
	id := e.nextSub
	e.nextSub++
	e.notices[id] = ch
	e.subMu.Unlock()
	var once sync.Once
	cancel := func() {
		once.Do(func() {
			e.subMu.Lock()
			delete(e.notices, id)
			e.subMu.Unlock()
		})
	}
	return ch, cancel
}

// notify 广播一条用户提示。
func (e *Engine) notify(text string, kind NoticeKind) {
	n := Notice{Text: text, Kind: kind}
	e.subMu.Lock()
	for _, ch := range e.notices {
		select {
		case ch <- n:
		default:
			e.dropped.Add(1)
		}
	}
	e.subMu.Unlock()
}

// Snapshot 返回最新对外快照（Start 前为零值）。
func (e *Engine) Snapshot() Snapshot {
	e.subMu.Lock()
	defer e.subMu.Unlock()
	return e.latest
}

// Mode 返回当前播放模式；Len 返回队列长度（均并发安全，供 MPRIS 控制器读）。
func (e *Engine) Mode() queue.Mode { return e.queue.Mode() }

// Len 返回队列长度。
func (e *Engine) Len() int { return e.queue.Len() }

// ---- 外部命令（全部经 inbox 串行化；方法本身不触碰 loop 拥有的状态） ----

// PlayTrack 手动播放某曲（替换队列语义）。
func (e *Engine) PlayTrack(t model.Track) {
	e.send(func() { e.startPlay(t) })
}

// PlayTracks 用整个列表替换队列并从第一首播放。
func (e *Engine) PlayTracks(tracks []model.Track, title string) {
	cp := append([]model.Track(nil), tracks...)
	e.send(func() { e.startPlayList(cp, 0, title) })
}

// PlayTracksAt 用整个列表替换队列并从 startIdx 指定的曲目开始播放，
// title 非空时发出「已载入」提示（搜索列表 p 键 / 播放列表页 Enter）。
func (e *Engine) PlayTracksAt(tracks []model.Track, startIdx int, title string) {
	cp := append([]model.Track(nil), tracks...)
	e.send(func() { e.startPlayList(cp, startIdx, title) })
}

// AppendTrack 追加到队尾（不打断播放）。
func (e *Engine) AppendTrack(t model.Track) {
	e.send(func() {
		e.queue.Add(t)
		e.refreshPreload()
	})
}

// AppendTracks 批量追加到队尾。
func (e *Engine) AppendTracks(tracks []model.Track) {
	cp := append([]model.Track(nil), tracks...)
	e.send(func() {
		for _, tr := range cp {
			e.queue.Add(tr)
		}
		e.refreshPreload()
	})
}

// InsertNextTrack 插入到当前曲之后（下一首播放）。
func (e *Engine) InsertNextTrack(t model.Track) {
	e.send(func() {
		e.queue.InsertNext(t)
		e.refreshPreload()
	})
}

// InsertNextTracks 批量插入到当前曲之后（保持入参顺序）。
func (e *Engine) InsertNextTracks(tracks []model.Track) {
	cp := append([]model.Track(nil), tracks...)
	e.send(func() {
		for i := len(cp) - 1; i >= 0; i-- {
			e.queue.InsertNext(cp[i])
		}
		e.refreshPreload()
	})
}

// QueuePlay 跳转到队列指定下标并播放（保留队列其余曲目）。
func (e *Engine) QueuePlay(index int) {
	e.send(func() {
		if !e.queue.JumpTo(index) {
			return
		}
		e.retryCount = 0
		e.queueSkip = false
		e.playQueueTrack()
		e.refreshPreload()
	})
}

// QueueDelete 删除队列下标：删到当前曲时标记队列指针解耦（不打断正在播放）。
func (e *Engine) QueueDelete(index int) {
	e.send(func() {
		if idx := e.queue.CurrentIndex(); idx >= 0 && index == idx {
			e.queueSkip = true
		}
		e.queue.Remove(index)
		e.refreshPreload()
	})
}

// QueueMove 移动队列曲目；非法移动忽略。
func (e *Engine) QueueMove(from, to int) {
	e.send(func() {
		if !e.queue.Move(from, to) {
			return
		}
		e.refreshPreload()
	})
}

// QueueClear 清空队列（不打断当前播放；删当前曲场景由 queueSkip 语义处理）。
func (e *Engine) QueueClear() {
	e.send(func() {
		e.queue.Clear()
		e.queueSkip = false
		e.refreshPreload()
	})
}

// CycleMode 三态循环切换播放模式。
func (e *Engine) CycleMode() {
	e.send(func() { e.cycleMode() })
}

// SetMode 绝对模式切换（同模式 no-op）。
func (e *Engine) SetMode(mode queue.Mode) {
	e.send(func() { e.applyMode(mode) })
}

// Next 手动下一首；空队列返回 queue.ErrEmpty（供 MPRIS 映射 NotSupported）。
func (e *Engine) Next() error {
	if e.queue.Len() == 0 {
		return queue.ErrEmpty
	}
	e.send(func() { e.next() })
	return nil
}

// Previous 手动上一首；空队列返回 queue.ErrEmpty。
func (e *Engine) Previous() error {
	if e.queue.Len() == 0 {
		return queue.ErrEmpty
	}
	e.send(func() { e.previous() })
	return nil
}

// TogglePlay 全局空格语义：播放中暂停（兜底等待中=取消兜底）；结束/出错重播；
// 暂停继续；未播放忽略。
func (e *Engine) TogglePlay() {
	e.send(func() { e.togglePlay() })
}

// Seek 跳转到绝对位置（秒；调用方已 clamp）。
func (e *Engine) Seek(seconds float64) {
	e.send(func() {
		e.goAsync(func() {
			logger.Debug("seek 到 %.1fs", seconds)
			if err := e.player.Seek(seconds); err != nil {
				e.send(func() { e.notify(err.Error(), NoticeError) })
			}
		})
	})
}

// RestartTrack 重播当前曲（不动队列；ended/出错后空格语义）。
func (e *Engine) RestartTrack() {
	e.send(func() { e.restartSameTrack() })
}
