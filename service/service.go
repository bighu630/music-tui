// Package service 是进程内 Backend 实现：聚合 engine（播放状态机）与
// history/playlists 数据 store、ytm client，向 UI 或 IPC 服务端提供统一的
// 状态/数据快照、事件订阅与命令入口（实现 proto.Backend）。
package service

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"

	"music-tui/engine"
	"music-tui/history"
	"music-tui/lyrics"
	"music-tui/model"
	"music-tui/playlists"
	"music-tui/proto"
	"music-tui/queue"
	"music-tui/ytm"
)

// Deps 是 service 构造依赖；Engine 必填（由组装方用 mpv/缓存/会话构造）。
type Deps struct {
	Engine    *engine.Engine
	History   *history.Store
	Playlists *playlists.Store
	YTM       *ytm.Client
	Lyrics    lyrics.Fetcher
}

// sub 一个订阅者：事件通道 + 取消信号（关闭 done 解除可能的阻塞发送）。
type sub struct {
	ch   chan proto.Event
	done chan struct{}
}

// Service 进程内 Backend 实现。订阅/发布经 pubMu 串行化，保证事件顺序。
type Service struct {
	eng       *engine.Engine
	history   *history.Store
	playlists *playlists.Store
	ytm       *ytm.Client
	// lyricsClient 歌词获取服务（含可选 AI 增强/缓存）。nil = 不启用歌词。
	lyricsClient lyrics.Fetcher

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	engineCancel func()
	noticeCancel func()
	closeOnce    sync.Once

	pubMu sync.Mutex // 串行化状态/数据计算与事件广播（Subscribe 也参与）
	mu    sync.Mutex // 保护以下字段与订阅表

	subs    map[int]*sub
	nextSub int

	engState  engine.State
	queueSnap queue.Snapshot
	hasQueue  bool

	curState proto.State
	curData  proto.Data
	hasState bool
	hasData  bool

	ytSyncing bool
	ytInvalid bool

	// 歌词状态（mu 保护）：daemon 统一获取/缓存，前端经 Data.Lyrics 消费。
	lyricsSeq     int    // 请求代际：切歌/新请求/删除时递增，过期结果丢弃
	lyricsTrackID string // 当前歌词所属曲目（"" = 无歌词状态）
	lyricsPlayGen int    // 当前歌词对应的播放代际（同曲重播也重新获取）
	lyricsLoading bool
	lyricsData    *lyrics.Lyrics
	lyricsTitle   string // 展示标题覆盖（AI/手动；空 = 原始标题）
	lyricsArtist  string
	lyricsOffset  float64 // 当前曲目累计偏移（秒）
	lyricsRev     uint64  // 每次歌词状态变化递增（前端去重/判断是否重放）
}

// New 创建并启动服务：先订阅 engine，再启动 engine，随后启动事件转发 goroutine。
func New(d Deps) *Service {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		eng:          d.Engine,
		history:      d.History,
		playlists:    d.Playlists,
		ytm:          d.YTM,
		lyricsClient: d.Lyrics,
		ctx:          ctx,
		cancel:       cancel,
		subs:         map[int]*sub{},
	}
	// 必须在 engine.Start 之前订阅，确保恢复会话后的首个快照/提示不丢。
	snapCh, snapCancel := s.eng.Subscribe()
	noticeCh, noticeCancel := s.eng.SubscribeNotices()
	s.engineCancel = snapCancel
	s.noticeCancel = noticeCancel
	s.eng.Start()

	// 同步种子当前快照（订阅建立时会立即返回当前 state/data）。
	initial := s.eng.Snapshot()
	s.mu.Lock()
	s.engState = initial.State
	s.queueSnap = initial.Queue
	s.hasQueue = true
	s.updateStateLocked()
	s.updateDataLocked()
	s.mu.Unlock()

	s.wg.Add(2)
	go s.relaySnapshots(snapCh)
	go s.relayNotices(noticeCh)
	return s
}

// 编译期检查：service 实现 proto.Backend。
var _ proto.Backend = (*Service)(nil)

// ---- 事件转发 ----

func (s *Service) relaySnapshots(ch <-chan engine.Snapshot) {
	defer s.wg.Done()
	for {
		select {
		case <-s.ctx.Done():
			return
		case snap, ok := <-ch:
			if !ok {
				return
			}
			s.onEngineSnapshot(snap)
		}
	}
}

func (s *Service) relayNotices(ch <-chan engine.Notice) {
	defer s.wg.Done()
	for {
		select {
		case <-s.ctx.Done():
			return
		case n, ok := <-ch:
			if !ok {
				return
			}
			s.notify(n.Text, noticeKind(n.Kind))
		}
	}
}

func noticeKind(k engine.NoticeKind) proto.NoticeKind {
	switch k {
	case engine.NoticeSuccess:
		return proto.NoticeSuccess
	case engine.NoticeWarning:
		return proto.NoticeWarning
	case engine.NoticeError:
		return proto.NoticeError
	default:
		return proto.NoticeInfo
	}
}

// onEngineSnapshot 合并引擎快照到服务状态/数据并按需广播。
// 仅当 PlayGen 或队列变化时重建 data（history 由播放开始写入；避免进度
// 高频事件反复拷贝大队列/歌单）。
func (s *Service) onEngineSnapshot(snap engine.Snapshot) {
	s.pubMu.Lock()
	defer s.pubMu.Unlock()

	s.mu.Lock()
	dataDirty := !s.hasData ||
		snap.State.PlayGen != s.engState.PlayGen ||
		!s.hasQueue || !reflect.DeepEqual(s.queueSnap, snap.Queue)
	s.engState = snap.State
	s.queueSnap = snap.Queue
	s.hasQueue = true
	var lyricsFetch func()
	if lyrChanged, fetch := s.autoLyricsOnStateLocked(snap.State); lyrChanged {
		dataDirty = true
		lyricsFetch = fetch
	}
	var events []proto.Event
	if s.updateStateLocked() {
		st := s.curState
		events = append(events, proto.Event{State: &st})
	}
	if dataDirty && s.updateDataLocked() {
		d := s.curData
		events = append(events, proto.Event{Data: &d})
	}
	subs := s.copySubsLocked()
	s.mu.Unlock()
	s.sendEvents(subs, events)
	if lyricsFetch != nil {
		lyricsFetch()
	}
}

// publishStateData 重新计算指定快照并按需广播（调用方在 store 变更后调用）。
func (s *Service) publishStateData(checkState, checkData bool) {
	s.pubMu.Lock()
	defer s.pubMu.Unlock()

	s.mu.Lock()
	var events []proto.Event
	if checkState && s.updateStateLocked() {
		st := s.curState
		events = append(events, proto.Event{State: &st})
	}
	if checkData && s.updateDataLocked() {
		d := s.curData
		events = append(events, proto.Event{Data: &d})
	}
	subs := s.copySubsLocked()
	s.mu.Unlock()
	s.sendEvents(subs, events)
}

// updateStateLocked 从引擎状态 + YTM 标志构建 proto.State；有变化返回 true。
func (s *Service) updateStateLocked() bool {
	st := proto.State{
		Playing:    s.engState.Playing,
		Position:   s.engState.Position,
		Duration:   s.engState.Duration,
		Ended:      s.engState.Ended,
		Loading:    s.engState.Loading,
		Mode:       s.engState.Mode,
		QueueIndex: s.engState.QueueIndex,
		QueueLen:   s.engState.QueueLen,
		PlayGen:    s.engState.PlayGen,
		YtSyncing:  s.ytSyncing,
		YtInvalid:  s.ytInvalid,
	}
	if s.engState.Track != nil {
		cp := *s.engState.Track
		st.Track = &cp
	}
	if s.hasState && reflect.DeepEqual(s.curState, st) {
		return false
	}
	s.curState = st
	s.hasState = true
	return true
}

// updateDataLocked 从 queue/stores/YTM 构建 proto.Data；有变化返回 true。
func (s *Service) updateDataLocked() bool {
	d := proto.Data{Queue: s.queueSnap}
	if s.history != nil {
		d.History = s.history.Entries()
	}
	if s.playlists != nil {
		d.Playlists = s.playlists.Lists()
	}
	if s.ytm != nil {
		d.YtLogin = s.ytm.Login()
		d.YtSyncs = s.ytm.SyncEntries()
	}
	if s.lyricsTrackID != "" {
		d.Lyrics = &proto.LyricsState{
			TrackID: s.lyricsTrackID,
			Rev:     s.lyricsRev,
			Loading: s.lyricsLoading,
			Lyrics:  s.lyricsData,
			Title:   s.lyricsTitle,
			Artist:  s.lyricsArtist,
			Offset:  s.lyricsOffset,
		}
	}
	if s.hasData && reflect.DeepEqual(s.curData, d) {
		return false
	}
	s.curData = d
	s.hasData = true
	return true
}

func (s *Service) copySubsLocked() []*sub {
	subs := make([]*sub, 0, len(s.subs))
	for _, sb := range s.subs {
		subs = append(subs, sb)
	}
	return subs
}

// sendEvents 顺序广播事件；订阅者取消或服务关闭时放弃该订阅者。
func (s *Service) sendEvents(subs []*sub, events []proto.Event) {
	if len(events) == 0 {
		return
	}
	for _, sb := range subs {
		for _, ev := range events {
			select {
			case sb.ch <- ev:
			case <-sb.done:
				goto nextSub
			case <-s.ctx.Done():
				return
			}
		}
	nextSub:
	}
}

// notify 广播一条提示（不参与 pubMu：提示与状态无强顺序要求）。
func (s *Service) notify(text string, kind proto.NoticeKind) {
	n := proto.Notice{Text: text, Kind: kind}
	s.mu.Lock()
	subs := s.copySubsLocked()
	s.mu.Unlock()
	s.sendEvents(subs, []proto.Event{{Notice: &n}})
}

// ---- Backend 订阅/快照/关闭 ----

// Snapshot 返回当前完整快照。
func (s *Service) Snapshot() proto.Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.curState
	if state.Track != nil {
		cp := *state.Track
		state.Track = &cp
	}
	return proto.Snapshot{State: state, Data: s.curData}
}

// Subscribe 订阅事件：先收到当前 State 与 Data，再收增量。取消函数幂等。
func (s *Service) Subscribe() (<-chan proto.Event, func()) {
	ch := make(chan proto.Event, 64)
	sb := &sub{ch: ch, done: make(chan struct{})}
	s.pubMu.Lock()
	s.mu.Lock()
	if s.ctx.Err() != nil {
		s.mu.Unlock()
		s.pubMu.Unlock()
		close(ch)
		return ch, func() {}
	}
	id := s.nextSub
	s.nextSub++
	s.subs[id] = sb
	var events []proto.Event
	if s.hasState {
		st := s.curState
		events = append(events, proto.Event{State: &st})
	}
	if s.hasData {
		d := s.curData
		events = append(events, proto.Event{Data: &d})
	}
	// 初始事件在仍持有 mu 时写入（缓冲 64，最多 2 条必不阻塞），保证任何
	// 后续发布者（都需拿 mu 复制订阅表）不会把新事件插到初始快照之前。
	for _, ev := range events {
		ch <- ev
	}
	s.mu.Unlock()
	s.pubMu.Unlock()

	var once sync.Once
	cancel := func() {
		once.Do(func() {
			s.mu.Lock()
			delete(s.subs, id)
			s.mu.Unlock()
			close(sb.done)
		})
	}
	return ch, cancel
}

// Close 停止服务（幂等）：取消订阅、停止 engine（保存会话并等待其 goroutine）。
func (s *Service) Close() error {
	s.closeOnce.Do(func() {
		s.cancel()
		s.engineCancel()
		s.noticeCancel()
		s.eng.Stop()
		s.wg.Wait()
	})
	return nil
}

// ---- Backend：播放/队列命令（委托 engine） ----

// PlayTrack 播放单曲（替换队列语义）。
func (s *Service) PlayTrack(track model.Track) error {
	s.eng.PlayTrack(track)
	return nil
}

// PlayTracks 用列表替换队列并从 startIndex 开始播放。
func (s *Service) PlayTracks(tracks []model.Track, startIndex int, title string) error {
	s.eng.PlayTracksAt(tracks, startIndex, title)
	return nil
}

// TogglePlay 全局空格语义。
func (s *Service) TogglePlay() error {
	s.eng.TogglePlay()
	return nil
}

// Next 下一首。
func (s *Service) Next() error { return s.eng.Next() }

// Previous 上一首。
func (s *Service) Previous() error { return s.eng.Previous() }

// Seek 跳转到绝对位置（秒）。
func (s *Service) Seek(seconds float64) error {
	s.eng.Seek(seconds)
	return nil
}

// CycleMode 三态循环切换播放模式。
func (s *Service) CycleMode() error {
	s.eng.CycleMode()
	return nil
}

// SetMode 绝对模式切换。
func (s *Service) SetMode(mode queue.Mode) error {
	s.eng.SetMode(mode)
	return nil
}

// AppendTrack 追加到队尾。
func (s *Service) AppendTrack(track model.Track) error {
	s.eng.AppendTrack(track)
	return nil
}

// AppendTracks 批量追加到队尾。
func (s *Service) AppendTracks(tracks []model.Track) error {
	s.eng.AppendTracks(tracks)
	return nil
}

// InsertNextTrack 插入到当前曲之后。
func (s *Service) InsertNextTrack(track model.Track) error {
	s.eng.InsertNextTrack(track)
	return nil
}

// InsertNextTracks 批量插入到当前曲之后。
func (s *Service) InsertNextTracks(tracks []model.Track) error {
	s.eng.InsertNextTracks(tracks)
	return nil
}

// QueuePlay 跳转到队列下标并播放。
func (s *Service) QueuePlay(index int) error {
	s.eng.QueuePlay(index)
	return nil
}

// QueueDelete 删除队列下标曲目。
func (s *Service) QueueDelete(index int) error {
	s.eng.QueueDelete(index)
	return nil
}

// QueueMove 移动队列曲目。
func (s *Service) QueueMove(from, to int) error {
	s.eng.QueueMove(from, to)
	return nil
}

// QueueClear 清空队列。
func (s *Service) QueueClear() error {
	s.eng.QueueClear()
	return nil
}

// ---- Backend：历史 ----

// HistoryRemove 删除一条历史记录。
func (s *Service) HistoryRemove(id, source string) error {
	if s.history == nil {
		return nil
	}
	if err := s.history.Remove(id, source); err != nil {
		return err
	}
	s.publishStateData(false, true)
	return nil
}

// HistoryClear 清空历史。
func (s *Service) HistoryClear() error {
	if s.history == nil {
		return nil
	}
	if err := s.history.Clear(); err != nil {
		return err
	}
	s.publishStateData(false, true)
	return nil
}

// ---- Backend：播放列表 ----

// PlaylistLoad 用播放列表替换队列并从 index 开始播放。
func (s *Service) PlaylistLoad(name string, index int) error {
	if s.playlists == nil {
		return errors.New("播放列表不可用")
	}
	exists := false
	for _, l := range s.playlists.Lists() {
		if l.Name == name {
			exists = true
			break
		}
	}
	if !exists {
		return fmt.Errorf("播放列表「%s」不存在", name)
	}
	tracks := s.playlists.Tracks(name)
	s.eng.PlayTracksAt(tracks, index, "")
	return nil
}

// PlaylistCreate 新建播放列表。
func (s *Service) PlaylistCreate(name string) error {
	if s.playlists == nil {
		return errors.New("播放列表不可用")
	}
	if _, err := s.playlists.Create(name); err != nil {
		return err
	}
	s.publishStateData(false, true)
	return nil
}

// PlaylistRename 重命名播放列表。
func (s *Service) PlaylistRename(oldName, newName string) error {
	if s.playlists == nil {
		return errors.New("播放列表不可用")
	}
	if err := s.playlists.Rename(oldName, newName); err != nil {
		return err
	}
	s.publishStateData(false, true)
	return nil
}

// PlaylistDelete 删除播放列表。
func (s *Service) PlaylistDelete(name string) error {
	if s.playlists == nil {
		return errors.New("播放列表不可用")
	}
	if err := s.playlists.Delete(name); err != nil {
		return err
	}
	s.publishStateData(false, true)
	return nil
}

// PlaylistRemoveTrack 从播放列表移除指定下标曲目。
func (s *Service) PlaylistRemoveTrack(name string, index int) error {
	if s.playlists == nil {
		return errors.New("播放列表不可用")
	}
	if err := s.playlists.RemoveTrack(name, index); err != nil {
		return err
	}
	s.publishStateData(false, true)
	return nil
}

// PlaylistAddTracks 向已有播放列表追加曲目。
func (s *Service) PlaylistAddTracks(name string, tracks []model.Track) error {
	if s.playlists == nil {
		return errors.New("播放列表不可用")
	}
	if err := s.playlists.AddTracks(name, tracks); err != nil {
		return err
	}
	s.publishStateData(false, true)
	return nil
}

// PlaylistLocalImport 本地目录导入：新建列表并加入曲目，失败回滚空列表。
func (s *Service) PlaylistLocalImport(name string, tracks []model.Track) error {
	if s.playlists == nil {
		return errors.New("播放列表不可用")
	}
	if _, err := s.playlists.Create(name); err != nil {
		return err
	}
	if err := s.playlists.AddTracks(name, tracks); err != nil {
		// 回滚新建的空列表，避免残留空列表导致重试撞「已存在同名列表」。
		_ = s.playlists.Delete(name)
		return fmt.Errorf("添加失败: %w", err)
	}
	s.publishStateData(false, true)
	return nil
}

// ---- Backend：MPRIS 补充（无 MPRIS 的本地模式 no-op） ----

// RefreshMetadata 封面就绪后重发 Metadata（由 daemon 装饰实现）。
func (s *Service) RefreshMetadata() error { return nil }

// SetTrackDisplay 歌词识别后的标题覆盖（仅供 MPRIS，服务层不保存）。
func (s *Service) SetTrackDisplay(trackID, title, artist string) error { return nil }
