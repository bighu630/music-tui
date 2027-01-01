package ui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"music-tui/cover"
	"music-tui/local"
	"music-tui/logger"
	"music-tui/lyricshm"
	"music-tui/model"
	"music-tui/proto"
	"music-tui/queue"
	"music-tui/search"
	"music-tui/ytm"
)

// backendEventMsg 把 Backend 推送事件注入 bubbletea（客户端模式）。
type backendEventMsg struct{ ev proto.Event }

// waitBackendEvent 阻塞等待下一条 Backend 事件；通道关闭视为断连。
func waitBackendEvent(ch <-chan proto.Event) tea.Cmd {
	return func() tea.Msg {
		ev, ok := <-ch
		if !ok {
			return backendEventMsg{ev: proto.Event{Disconnected: true}}
		}
		return backendEventMsg{ev: ev}
	}
}

// NewClientModel 客户端模式（Linux 拆分后）：不持有 mpv/队列/数据 store，
// 只保留前端本地依赖（搜索、封面、歌词行写入器）；播放/队列/历史/歌单/YTM/
// 歌词获取（含 AI）全部经 Backend。
func NewClientModel(b proto.Backend, s search.SearchAdapter, c *cover.Fetcher, lyricFile *lyricshm.Writer) Model {
	events, _ := b.Subscribe()
	m := Model{
		backend:           b,
		backendEvents:     events,
		cover:             c,
		queue:             queue.New(),
		current:           pageHome,
		hoverTab:          -1,
		failedTracks:      map[string]bool{},
		stallHopeless:     map[string]bool{},
		home:              newHomeModel(nil),
		searchPage:        newSearchModel(s),
		historyPage:       newHistoryModel(),
		queuePage:         newQueueModel(),
		plPage:            newPlaylistModel(),
		plPicker:          nil,
		clientLastPlayGen: -1,
	}
	m.home.lyricFile = lyricFile
	m.home.remoteSeek = func(pos float64) tea.Cmd {
		return func() tea.Msg {
			_ = b.Seek(pos)
			return nil
		}
	}
	return m
}

// toastKindFromProto 把后端提示级别映射到前端 toast 样式/时长。
func toastKindFromProto(k proto.NoticeKind) toastKind {
	switch k {
	case proto.NoticeError:
		return toastError
	case proto.NoticeWarning:
		return toastWarning
	case proto.NoticeSuccess:
		return toastSuccess
	default:
		return toastInfo
	}
}

// onBackendEvent 处理一条 Backend 事件并续订下一条。
func (m Model) onBackendEvent(ev proto.Event) (Model, tea.Cmd) {
	switch {
	case ev.Disconnected:
		logger.Warn("后台连接已断开，退出 TUI")
		m, cmd := m.showToast("后台已退出", toastError)
		return m, tea.Batch(cmd, tea.Quit)
	case ev.State != nil:
		m2, cmd := m.applyBackendState(*ev.State)
		return m2, tea.Batch(cmd, waitBackendEvent(m2.backendEvents))
	case ev.Data != nil:
		m2, cmd := m.applyBackendData(*ev.Data)
		return m2, tea.Batch(cmd, waitBackendEvent(m2.backendEvents))
	case ev.Notice != nil:
		m2, cmd := m.showToast(ev.Notice.Text, toastKindFromProto(ev.Notice.Kind))
		return m2, tea.Batch(cmd, waitBackendEvent(m2.backendEvents))
	default:
		return m, waitBackendEvent(m.backendEvents)
	}
}

// applyBackendState 把后端播放状态应用到前端。PlayGen/曲目变化时重置首页并
// 触发歌词/封面拉取（本地模式这些副作用在 beginPlay 中完成）。
func (m Model) applyBackendState(st proto.State) (Model, tea.Cmd) {
	trackChanged := st.Track != nil &&
		(m.clientLastPlayGen != st.PlayGen || m.clientLastTrackID != st.Track.ID)

	m.state = model.PlaybackState{
		Track:    st.Track,
		Playing:  st.Playing,
		Position: st.Position,
		Duration: st.Duration,
	}
	m.ended = st.Ended

	ytChanged := false
	if m.ytSyncing != st.YtSyncing {
		m.ytSyncing = st.YtSyncing
		ytChanged = true
	}
	if m.ytInvalid != st.YtInvalid {
		m.ytInvalid = st.YtInvalid
		ytChanged = true
	}
	if ytChanged {
		m.plPage = m.plPage.setYTSyncStatus(m.ytLogin, m.ytSyncing, m.ytInvalid)
	}

	var cmds []tea.Cmd
	if trackChanged {
		m.clientLastPlayGen = st.PlayGen
		m.clientLastTrackID = st.Track.ID
		// 对应本地模式 beginPlay 的前端副作用：切歌重置首页/歌词展示/队列 AI 覆盖。
		m.home = m.home.resetForTrack(st.Track)
		m.queuePage = m.queuePage.setAITrack("", "")
		if m.cover != nil {
			cmds = append(cmds, fetchCoverCmd(m.cover, *st.Track))
		}
	} else if st.Track == nil {
		m.clientLastTrackID = ""
		m.clientLastPlayGen = -1
		m.lastLyrics = nil
	}

	if st.Loading {
		if m.loadingSince.IsZero() {
			m.loadingSince = time.Now()
		}
	} else if !m.loadingSince.IsZero() {
		m = m.clearLoading()
	}

	// 歌词由 daemon 获取；若对应新曲的歌词状态已先到，先应用再同步当前行。
	if trackChanged && m.lastLyrics != nil && m.lastLyrics.TrackID == st.Track.ID {
		m2, lcmd := m.applyBackendLyrics(*m.lastLyrics)
		m = m2
		if lcmd != nil {
			cmds = append(cmds, lcmd)
		}
	}
	m.home = m.home.syncState(m.state)
	m, tcmd := m.armSpinnerTick()
	if tcmd != nil {
		cmds = append(cmds, tcmd)
	}
	return m, tea.Batch(cmds...)
}

// applyBackendData 把队列/历史/歌单/YTM 数据快照应用到前端页面镜像。
func (m Model) applyBackendData(d proto.Data) (Model, tea.Cmd) {
	m.queue.Restore(d.Queue)
	m = m.syncQueueViews()
	m.historyPage = m.historyPage.setEntries(d.History)
	m.plPage = m.plPage.setLists(d.Playlists)
	m.ytLogin = d.YtLogin
	m.plPage = m.plPage.setYTSyncs(d.YtSyncs)
	m.plPage = m.plPage.setYTSyncStatus(m.ytLogin, m.ytSyncing, m.ytInvalid)
	var cmds []tea.Cmd
	if d.Lyrics != nil {
		cp := *d.Lyrics
		m.lastLyrics = &cp
		m2, lcmd := m.applyBackendLyrics(cp)
		m = m2
		if lcmd != nil {
			cmds = append(cmds, lcmd)
		}
	} else {
		m.lastLyrics = nil
	}
	return m, tea.Batch(cmds...)
}

// applyBackendLyrics 应用后台歌词状态（Data.Lyrics；daemon 负责获取/AI 识别/
// 缓存/展示标题覆盖）。Rev 去重，避免队列/历史等无关 Data 事件重放歌词。
func (m Model) applyBackendLyrics(ls proto.LyricsState) (Model, tea.Cmd) {
	if m.state.Track == nil || ls.TrackID != m.state.Track.ID || ls.Rev <= m.clientLyricsRev {
		return m, nil
	}
	m.clientLyricsRev = ls.Rev
	if ls.Loading {
		m.home = m.home.setLyricsLoading()
	} else {
		m.home = m.home.setLyrics(nil, ls.Lyrics)
	}
	m.home.lyricOffset = ls.Offset
	m.home = m.home.setAITrack(ls.Title, ls.Artist)
	m.queuePage = m.queuePage.setAITrack(ls.Title, ls.Artist)
	m = m.syncQueueViews()
	m.home = m.home.syncState(m.state)
	m, tcmd := m.armSpinnerTick()
	return m, tcmd
}

// handleClientMsg 客户端模式下把副作用消息转发给 Backend（返回 handled=true）。
// 不涉及的本地消息（搜索/歌词/封面/页面/按键等）返回 false 走原有 Update 分支。
func (m Model) handleClientMsg(msg tea.Msg) (bool, Model, tea.Cmd) {
	switch msg := msg.(type) {
	case trackSelectedMsg:
		if err := m.backend.PlayTrack(msg.track); err != nil {
			return true, m, nil
		}
		m.current = pageHome
		return true, m, nil

	case trackAppendMsg:
		_ = m.backend.AppendTrack(msg.track)
		return true, m, nil

	case trackInsertNextMsg:
		_ = m.backend.InsertNextTrack(msg.track)
		return true, m, nil

	case tracksAppendMsg:
		_ = m.backend.AppendTracks(msg.tracks)
		return true, m, nil

	case tracksInsertNextMsg:
		_ = m.backend.InsertNextTracks(msg.tracks)
		return true, m, nil

	case playTracksMsg:
		if err := m.backend.PlayTracks(msg.tracks, 0, msg.title); err != nil {
			return true, m, nil
		}
		m.current = pageHome
		return true, m, nil

	case openAddPickerMsg:
		if len(msg.tracks) == 0 {
			m2, cmd := m.showToast("该列表没有可添加的歌曲", toastError)
			return true, m2, cmd
		}
		m.hoverTab = -1
		m.plPicker = newPlPickerTracksClient(m.backend, m.plPage.lists, msg.tracks, msg.title)
		return true, m, nil

	case queuePlayMsg:
		if msg.index < 0 || msg.index >= m.queue.Len() {
			return true, m, nil
		}
		if err := m.backend.QueuePlay(msg.index); err != nil {
			return true, m, nil
		}
		m.current = pageHome
		return true, m, nil

	case prevTrackMsg:
		if err := m.backend.Previous(); err != nil {
			return true, m, nil
		}
		m.current = pageHome
		return true, m, nil

	case nextTrackMsg:
		if err := m.backend.Next(); err != nil {
			return true, m, nil
		}
		m.current = pageHome
		return true, m, nil

	case togglePlayMsg:
		_ = m.backend.TogglePlay()
		return true, m, nil

	case toggleModeMsg:
		_ = m.backend.CycleMode()
		return true, m, nil

	case queueDeleteMsg:
		_ = m.backend.QueueDelete(msg.index)
		return true, m, nil

	case queueClearMsg:
		_ = m.backend.QueueClear()
		return true, m, nil

	case queueModeMsg:
		_ = m.backend.CycleMode()
		return true, m, nil

	case queueMoveMsg:
		_ = m.backend.QueueMove(msg.from, msg.to)
		return true, m, nil

	case plLoadMsg:
		if err := m.backend.PlaylistLoad(msg.name, msg.index); err != nil {
			m2, cmd := m.showToast(err.Error(), toastError)
			return true, m2, cmd
		}
		m.current = pageHome
		return true, m, nil

	case plCreateMsg:
		if err := m.backend.PlaylistCreate(msg.name); err != nil {
			m2, cmd := m.showToast("新建播放列表失败: "+err.Error(), toastError)
			return true, m2, cmd
		}
		m.plPage = m.plPage.exitNaming()
		return true, m, nil

	case plRenameMsg:
		if err := m.backend.PlaylistRename(msg.oldName, msg.newName); err != nil {
			m2, cmd := m.showToast("重命名失败: "+err.Error(), toastError)
			return true, m2, cmd
		}
		m.plPage = m.plPage.exitNaming()
		return true, m, nil

	case plDeleteMsg:
		if err := m.backend.PlaylistDelete(msg.name); err != nil {
			m2, cmd := m.showToast("删除播放列表失败: "+err.Error(), toastError)
			return true, m2, cmd
		}
		return true, m, nil

	case plRemoveTrackMsg:
		if err := m.backend.PlaylistRemoveTrack(msg.name, msg.index); err != nil {
			m2, cmd := m.showToast("移除歌曲失败: "+err.Error(), toastError)
			return true, m2, cmd
		}
		return true, m, nil

	case plLocalAddMsg:
		m2, cmd := m.handleClientLocalAdd(msg.path)
		return true, m2, cmd

	case ytLoginMsg:
		if err := m.backend.YTSetLogin(msg.cfg); err != nil {
			m2, cmd := m.showToast("保存登录配置失败: "+err.Error(), toastError)
			return true, m2, cmd
		}
		return true, m, nil

	case ytLoginFileMsg:
		path := strings.TrimSpace(msg.path)
		if path == "" {
			return true, m, nil
		}
		if _, err := os.Stat(path); err != nil {
			m2, cmd := m.showToast("cookies.txt 不可读: "+err.Error(), toastError)
			return true, m2, cmd
		}
		cfg := ytm.LoginConfig{Method: ytm.MethodCookiesFile, CookiesPath: path}
		if err := m.backend.YTSetLogin(cfg); err != nil {
			m2, cmd := m.showToast("保存登录配置失败: "+err.Error(), toastError)
			return true, m2, cmd
		}
		return true, m, nil

	case ytLoginPasteMsg:
		text := strings.TrimSpace(msg.text)
		if text == "" {
			return true, m, nil
		}
		if err := m.backend.YTSetPastedLogin(text); err != nil {
			m2, cmd := m.showToast("保存登录配置失败: "+err.Error(), toastError)
			return true, m2, cmd
		}
		return true, m, nil

	case ytLogoutMsg:
		if err := m.backend.YTLogout(); err != nil {
			m2, cmd := m.showToast("退出登录失败: "+err.Error(), toastError)
			return true, m2, cmd
		}
		return true, m, nil

	case ytSyncAllMsg:
		_ = m.backend.YTSyncAll()
		return true, m, nil

	case ytImportMsg:
		_ = m.backend.YTImport(msg.url)
		return true, m, nil

	case ytRefreshMsg:
		if err := m.backend.YTRefresh(msg.listName); err != nil {
			m2, cmd := m.showToast(err.Error(), toastError)
			return true, m2, cmd
		}
		return true, m, nil

	case deleteEntryMsg:
		if err := m.backend.HistoryRemove(msg.id, msg.source); err != nil {
			m2, cmd := m.showToast("删除历史失败: "+err.Error(), toastError)
			return true, m2, cmd
		}
		return true, m, nil

	case clearHistoryMsg:
		if err := m.backend.HistoryClear(); err != nil {
			m2, cmd := m.showToast("清空历史失败: "+err.Error(), toastError)
			return true, m2, cmd
		}
		return true, m, nil
	}
	return false, m, nil
}

// handleClientLocalAdd 客户端模式本地目录导入：扫描在本地完成，写列表经 Backend。
func (m Model) handleClientLocalAdd(rawPath string) (Model, tea.Cmd) {
	path := strings.TrimSpace(rawPath)
	if path == "" {
		return m, nil
	}
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			m2, cmd := m.showToast(fmt.Sprintf("路径不存在: %s", path), toastError)
			return m2, cmd
		}
		m2, cmd := m.showToast(err.Error(), toastError)
		return m2, cmd
	}
	if !info.IsDir() {
		m2, cmd := m.showToast(fmt.Sprintf("仅支持目录路径: %s", path), toastError)
		return m2, cmd
	}
	base := filepath.Base(filepath.Clean(path))
	if base == "/" || base == "." || base == ".." {
		m2, cmd := m.showToast(fmt.Sprintf("无法从该路径生成列表名: %s", path), toastError)
		return m2, cmd
	}
	tracks, err := local.Scan(path)
	if err != nil {
		m2, cmd := m.showToast(err.Error(), toastError)
		return m2, cmd
	}
	listName := "本地-" + base
	if err := m.backend.PlaylistLocalImport(listName, tracks); err != nil {
		m2, cmd := m.showToast(err.Error(), toastError)
		return m2, cmd
	}
	m.plPage = m.plPage.exitLocalAdd()
	m2, cmd := m.showToast(fmt.Sprintf("已从 %s 添加 %d 首到「%s」", path, len(tracks), listName), toastSuccess)
	return m2, cmd
}
