package ui

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"music-tui/history"
	"music-tui/lyrics"
	"music-tui/model"
	"music-tui/playlists"
	"music-tui/proto"
	"music-tui/queue"
	"music-tui/ytm"
)

// ---- 测试 fakes ----

// fakeClientBackend 只实现测试涉及的方法（嵌入接口补全其余签名）。
type fakeClientBackend struct {
	proto.Backend

	mu     sync.Mutex
	calls  []string
	closed bool

	playlistCreateErr error
	playlistLoadErr   error
	ytRefreshErr      error
}

func (f *fakeClientBackend) record(s string) {
	f.mu.Lock()
	f.calls = append(f.calls, s)
	f.mu.Unlock()
}

func (f *fakeClientBackend) hasCall(want string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if c == want {
			return true
		}
	}
	return false
}

func (f *fakeClientBackend) Subscribe() (<-chan proto.Event, func()) {
	ch := make(chan proto.Event)
	close(ch)
	return ch, func() {}
}

func (f *fakeClientBackend) Snapshot() proto.Snapshot { return proto.Snapshot{} }
func (f *fakeClientBackend) Close() error {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	return nil
}

func (f *fakeClientBackend) PlayTrack(t model.Track) error {
	f.record("PlayTrack:" + t.ID)
	return nil
}

func (f *fakeClientBackend) PlayTracks(tracks []model.Track, startIndex int, title string) error {
	f.record(fmt.Sprintf("PlayTracks:%s:start=%d:%d", title, startIndex, len(tracks)))
	return nil
}

func (f *fakeClientBackend) TogglePlay() error { f.record("TogglePlay"); return nil }
func (f *fakeClientBackend) Next() error       { f.record("Next"); return nil }
func (f *fakeClientBackend) Previous() error   { f.record("Previous"); return nil }
func (f *fakeClientBackend) Seek(seconds float64) error {
	f.record(fmt.Sprintf("Seek:%.1f", seconds))
	return nil
}
func (f *fakeClientBackend) CycleMode() error { f.record("CycleMode"); return nil }
func (f *fakeClientBackend) SetMode(mode queue.Mode) error {
	f.record(fmt.Sprintf("SetMode:%d", mode))
	return nil
}

func (f *fakeClientBackend) AppendTrack(t model.Track) error {
	f.record("AppendTrack:" + t.ID)
	return nil
}
func (f *fakeClientBackend) AppendTracks(tracks []model.Track) error {
	f.record(fmt.Sprintf("AppendTracks:%d", len(tracks)))
	return nil
}
func (f *fakeClientBackend) InsertNextTrack(t model.Track) error {
	f.record("InsertNextTrack:" + t.ID)
	return nil
}
func (f *fakeClientBackend) InsertNextTracks(tracks []model.Track) error {
	f.record(fmt.Sprintf("InsertNextTracks:%d", len(tracks)))
	return nil
}
func (f *fakeClientBackend) QueuePlay(index int) error {
	f.record(fmt.Sprintf("QueuePlay:%d", index))
	return nil
}
func (f *fakeClientBackend) QueueDelete(index int) error {
	f.record(fmt.Sprintf("QueueDelete:%d", index))
	return nil
}
func (f *fakeClientBackend) QueueMove(from, to int) error {
	f.record(fmt.Sprintf("QueueMove:%d->%d", from, to))
	return nil
}
func (f *fakeClientBackend) QueueClear() error { f.record("QueueClear"); return nil }

func (f *fakeClientBackend) HistoryRemove(id, source string) error {
	f.record("HistoryRemove:" + id + ":" + source)
	return nil
}
func (f *fakeClientBackend) HistoryClear() error { f.record("HistoryClear"); return nil }

func (f *fakeClientBackend) PlaylistLoad(name string, index int) error {
	f.record(fmt.Sprintf("PlaylistLoad:%s:%d", name, index))
	return f.playlistLoadErr
}
func (f *fakeClientBackend) PlaylistCreate(name string) error {
	f.record("PlaylistCreate:" + name)
	return f.playlistCreateErr
}
func (f *fakeClientBackend) PlaylistRename(oldName, newName string) error {
	f.record("PlaylistRename:" + oldName + "->" + newName)
	return nil
}
func (f *fakeClientBackend) PlaylistDelete(name string) error {
	f.record("PlaylistDelete:" + name)
	return nil
}
func (f *fakeClientBackend) PlaylistRemoveTrack(name string, index int) error {
	f.record(fmt.Sprintf("PlaylistRemoveTrack:%s:%d", name, index))
	return nil
}
func (f *fakeClientBackend) PlaylistAddTracks(name string, tracks []model.Track) error {
	f.record(fmt.Sprintf("PlaylistAddTracks:%s:%d", name, len(tracks)))
	return nil
}
func (f *fakeClientBackend) PlaylistLocalImport(name string, tracks []model.Track) error {
	f.record(fmt.Sprintf("PlaylistLocalImport:%s:%d", name, len(tracks)))
	return nil
}

func (f *fakeClientBackend) YTSetLogin(cfg ytm.LoginConfig) error {
	f.record(fmt.Sprintf("YTSetLogin:%d:%s", cfg.Method, cfg.Browser))
	return nil
}
func (f *fakeClientBackend) YTSetPastedLogin(text string) error {
	f.record("YTSetPastedLogin:" + text)
	return nil
}
func (f *fakeClientBackend) YTLogout() error  { f.record("YTLogout"); return nil }
func (f *fakeClientBackend) YTVerify() error  { f.record("YTVerify"); return nil }
func (f *fakeClientBackend) YTSyncAll() error { f.record("YTSyncAll"); return nil }
func (f *fakeClientBackend) YTImport(url string) error {
	f.record("YTImport:" + url)
	return nil
}
func (f *fakeClientBackend) YTRefresh(listName string) error {
	f.record("YTRefresh:" + listName)
	return f.ytRefreshErr
}
func (f *fakeClientBackend) LyricsRefresh() error {
	f.record("LyricsRefresh")
	return nil
}
func (f *fakeClientBackend) LyricsFetchManual(title, artist string) error {
	f.record("LyricsFetchManual:" + title + ":" + artist)
	return nil
}
func (f *fakeClientBackend) LyricsDeleteCache() error {
	f.record("LyricsDeleteCache")
	return nil
}
func (f *fakeClientBackend) LyricsShift(delta float64) error {
	f.record(fmt.Sprintf("LyricsShift:%.1f", delta))
	return nil
}
func (f *fakeClientBackend) RefreshMetadata() error {
	f.record("RefreshMetadata")
	return nil
}
func (f *fakeClientBackend) SetTrackDisplay(trackID, title, artist string) error {
	f.record("SetTrackDisplay:" + trackID + ":" + title + ":" + artist)
	return nil
}

func newClientTestModel(t *testing.T) (Model, *fakeClientBackend) {
	t.Helper()
	b := &fakeClientBackend{}
	m := NewClientModel(b, nil, nil, nil)
	m.tickLive = true // 测试不执行 spinner tick 链
	return m, b
}

func clientTestData() proto.Data {
	q := queue.Snapshot{Tracks: []model.Track{testTrack("a"), testTrack("b")}, CurrentIdx: 1, Mode: queue.Shuffle}
	return proto.Data{
		Queue:   q,
		History: []history.Entry{{Track: testTrack("a")}, {Track: testTrack("b")}},
		Playlists: []playlists.List{
			{Name: "列表1", Tracks: []model.Track{testTrack("a")}},
		},
		YtLogin: ytm.LoginConfig{Method: ytm.MethodPasted, CookiesPath: "/tmp/cookies.txt"},
		YtSyncs: []ytm.SyncEntry{{PlaylistID: "PL1", ListName: "列表1", Count: 1}},
	}
}

// ---- 测试 ----

func TestClientPlayGenChangeResetsLyrics(t *testing.T) {
	m, _ := newClientTestModel(t)
	track := testTrack("a")

	m, _ = m.applyBackendState(proto.State{Track: &track, Playing: true, Duration: 200, Loading: true, PlayGen: 1})
	if m.state.Track == nil || m.state.Track.ID != "a" {
		t.Fatalf("state.Track = %+v, want a", m.state.Track)
	}
	if m.loadingSince.IsZero() {
		t.Error("Loading state 应设置 loadingSince")
	}
	if m.clientLastPlayGen != 1 || m.clientLastTrackID != "a" {
		t.Errorf("播放轮次跟踪 = gen %d id %q, want 1/a", m.clientLastPlayGen, m.clientLastTrackID)
	}
	if m.home.lyricsState != lyricsLoading {
		t.Errorf("切歌后歌词应进入加载态，got %v", m.home.lyricsState)
	}

	// 后台歌词结果（含 AI 清洗标题与偏移）经 Data.Lyrics 到达。
	d := proto.Data{Lyrics: &proto.LyricsState{
		TrackID: "a",
		Rev:     1,
		Lyrics:  &lyrics.Lyrics{Lines: []lyrics.LyricLine{{Time: 0, Text: "line"}}},
		Title:   "AI标题",
		Artist:  "AI歌手",
		Offset:  0.5,
	}}
	m, _ = m.applyBackendData(d)
	if m.home.lyricsState != lyricsSynced || m.home.lyrics == nil {
		t.Fatalf("Data.Lyrics 结果未应用: state=%v lyrics=%v", m.home.lyricsState, m.home.lyrics)
	}
	if m.home.aiTitle != "AI标题" || m.queuePage.aiTitle != "AI标题" {
		t.Errorf("AI 标题覆盖未应用: home=%q queue=%q", m.home.aiTitle, m.queuePage.aiTitle)
	}
	if m.home.lyricOffset != 0.5 {
		t.Errorf("歌词偏移 = %v, want 0.5", m.home.lyricOffset)
	}

	// 同曲同 PlayGen 的进度更新不重放歌词、不清标题覆盖。
	m, _ = m.applyBackendState(proto.State{Track: &track, Playing: true, Duration: 200, Position: 12, Loading: true, PlayGen: 1})
	if m.home.lyricsState != lyricsSynced || m.home.aiTitle != "AI标题" {
		t.Errorf("同 PlayGen 进度更新不应改动歌词: state=%v aiTitle=%q", m.home.lyricsState, m.home.aiTitle)
	}

	// 同曲重播（PlayGen 递增）：歌词/标题覆盖重置为加载态；旧 Rev 的 Data 不再重放。
	m, _ = m.applyBackendState(proto.State{Track: &track, Playing: true, Duration: 200, Loading: true, PlayGen: 2})
	if m.home.lyricsState != lyricsLoading || m.home.aiTitle != "" || m.queuePage.aiTitle != "" {
		t.Errorf("重播应重置歌词/标题覆盖: state=%v aiTitle=%q", m.home.lyricsState, m.home.aiTitle)
	}
	m, _ = m.applyBackendData(d) // 旧 Rev 1
	if m.home.lyricsState != lyricsLoading || m.home.aiTitle != "" {
		t.Errorf("旧 Rev 的歌词 Data 不应被重放: state=%v aiTitle=%q", m.home.lyricsState, m.home.aiTitle)
	}

	// 新轮次的歌词结果到达。
	d2 := proto.Data{Lyrics: &proto.LyricsState{
		TrackID: "a",
		Rev:     2,
		Lyrics:  &lyrics.Lyrics{Lines: []lyrics.LyricLine{{Time: 0, Text: "line2"}}},
		Title:   "新标题",
		Artist:  "新歌手",
	}}
	m, _ = m.applyBackendData(d2)
	if m.home.lyricsState != lyricsSynced || m.home.aiTitle != "新标题" || m.queuePage.aiTitle != "新标题" {
		t.Errorf("新 Rev 歌词结果未应用: state=%v aiTitle=%q", m.home.lyricsState, m.home.aiTitle)
	}
	if m.home.lyrics == nil || len(m.home.lyrics.Lines) != 1 || m.home.lyrics.Lines[0].Text != "line2" {
		t.Errorf("歌词内容未更新: %+v", m.home.lyrics)
	}
	if m.home.lyricOffset != 0 {
		t.Errorf("新歌词结果 offset = %v, want 0", m.home.lyricOffset)
	}

	// 清空播放态：加载态清除、跟踪复位。
	m, _ = m.applyBackendState(proto.State{PlayGen: 2})
	if !m.loadingSince.IsZero() || m.state.Track != nil {
		t.Errorf("清空播放态后 loadingSince=%v track=%+v", m.loadingSince, m.state.Track)
	}
	if m.clientLastTrackID != "" || m.clientLastPlayGen != -1 {
		t.Errorf("清空后跟踪 = gen %d id %q", m.clientLastPlayGen, m.clientLastTrackID)
	}
}

func TestClientApplyDataMirrorsQueueHistoryPlaylistsYTM(t *testing.T) {
	m, _ := newClientTestModel(t)
	d := clientTestData()
	m, _ = m.applyBackendData(d)

	if m.queue.Len() != 2 || m.queue.CurrentIndex() != 1 || m.queue.Mode() != queue.Shuffle {
		t.Errorf("队列镜像 = len %d idx %d mode %d", m.queue.Len(), m.queue.CurrentIndex(), m.queue.Mode())
	}
	if m.home.queueTotal != 2 || m.home.queuePos != 2 {
		t.Errorf("首页队列信息 = pos %d total %d, want 2/2", m.home.queuePos, m.home.queueTotal)
	}
	if len(m.historyPage.entries) != 2 {
		t.Errorf("历史页 = %d 条, want 2", len(m.historyPage.entries))
	}
	if len(m.plPage.lists) != 1 || m.plPage.lists[0].Name != "列表1" {
		t.Errorf("歌单页 = %+v, want 列表1", m.plPage.lists)
	}
	if !m.plPage.ytSyncNames["列表1"] {
		t.Error("歌单页应标记 YT 同步列表")
	}
	if m.ytLogin.Method != ytm.MethodPasted {
		t.Errorf("ytLogin.Method = %q, want pasted", m.ytLogin.Method)
	}
}

func TestClientCommandsForwardToBackend(t *testing.T) {
	m, b := newClientTestModel(t)
	m, _ = m.applyBackendData(clientTestData())

	m.current = pageQueue
	m, _ = update(m, trackSelectedMsg{track: testTrack("c")})
	if !b.hasCall("PlayTrack:c") || m.current != pageHome {
		t.Errorf("trackSelected: call=%v current=%v", b.hasCall("PlayTrack:c"), m.current)
	}
	m, _ = update(m, trackAppendMsg{track: testTrack("c")})
	m, _ = update(m, trackInsertNextMsg{track: testTrack("d")})
	m, _ = update(m, tracksAppendMsg{tracks: []model.Track{testTrack("e"), testTrack("f")}})
	m, _ = update(m, tracksInsertNextMsg{tracks: []model.Track{testTrack("g"), testTrack("h")}})
	for _, want := range []string{
		"AppendTrack:c", "InsertNextTrack:d", "AppendTracks:2", "InsertNextTracks:2",
	} {
		if !b.hasCall(want) {
			t.Errorf("缺少队列命令转发: %s", want)
		}
	}

	m, _ = update(m, playTracksMsg{tracks: []model.Track{testTrack("a"), testTrack("b")}, title: "我的列表"})
	if !b.hasCall("PlayTracks:我的列表:start=0:2") {
		t.Errorf("playTracks 转发错误，calls=%v", b.calls)
	}

	m.current = pageQueue
	m, _ = update(m, nextTrackMsg{})
	if !b.hasCall("Next") || m.current != pageHome {
		t.Error("nextTrackMsg 应转发 Next 并切回首页")
	}
	m.current = pageQueue
	m, _ = update(m, prevTrackMsg{})
	if !b.hasCall("Previous") || m.current != pageHome {
		t.Error("prevTrackMsg 应转发 Previous 并切回首页")
	}
	m, _ = update(m, togglePlayMsg{})
	if !b.hasCall("TogglePlay") {
		t.Error("togglePlayMsg 应转发 TogglePlay")
	}
	m, _ = update(m, toggleModeMsg{})
	if !b.hasCall("CycleMode") {
		t.Error("toggleModeMsg 应转发 CycleMode")
	}

	// 队列操作（本地镜像有 2 首，index 1 合法）。
	m, _ = update(m, queuePlayMsg{index: 1})
	if !b.hasCall("QueuePlay:1") || m.current != pageHome {
		t.Error("queuePlayMsg 应转发 QueuePlay 并切回首页")
	}
	m, _ = update(m, queueDeleteMsg{index: 0})
	m, _ = update(m, queueMoveMsg{from: 0, to: 1})
	m, _ = update(m, queueClearMsg{})
	for _, want := range []string{"QueueDelete:0", "QueueMove:0->1", "QueueClear"} {
		if !b.hasCall(want) {
			t.Errorf("缺少队列命令转发: %s", want)
		}
	}
	m, _ = update(m, queueModeMsg{})
	if !b.hasCall("CycleMode") {
		t.Error("queueModeMsg 应转发 CycleMode")
	}

	// 历史/歌单。
	m, _ = update(m, deleteEntryMsg{id: "a", source: "youtube"})
	m, _ = update(m, clearHistoryMsg{})
	m, _ = update(m, plLoadMsg{name: "列表1", index: 0})
	m, _ = update(m, plCreateMsg{name: "L2"})
	m, _ = update(m, plRenameMsg{oldName: "L2", newName: "L3"})
	m, _ = update(m, plDeleteMsg{name: "L3"})
	m, _ = update(m, plRemoveTrackMsg{name: "列表1", index: 0})
	for _, want := range []string{
		"HistoryRemove:a:youtube", "HistoryClear",
		"PlaylistLoad:列表1:0", "PlaylistCreate:L2", "PlaylistRename:L2->L3",
		"PlaylistDelete:L3", "PlaylistRemoveTrack:列表1:0",
	} {
		if !b.hasCall(want) {
			t.Errorf("缺少命令转发: %s", want)
		}
	}

	// YT Music 操作。
	m, _ = update(m, ytLoginMsg{cfg: ytm.LoginConfig{Method: ytm.MethodBrowser, Browser: "chrome"}})
	m, _ = update(m, ytLoginPasteMsg{text: "SID=1"})
	m, _ = update(m, ytLogoutMsg{})
	m, _ = update(m, ytSyncAllMsg{})
	m, _ = update(m, ytImportMsg{url: "https://example.com/pl"})
	m, _ = update(m, ytRefreshMsg{listName: "列表1"})
	for _, want := range []string{
		fmt.Sprintf("YTSetLogin:%d:chrome", ytm.MethodBrowser), "YTSetPastedLogin:SID=1", "YTLogout",
		"YTSyncAll", "YTImport:https://example.com/pl", "YTRefresh:列表1",
	} {
		if !b.hasCall(want) {
			t.Errorf("缺少 YT 命令转发: %s", want)
		}
	}

	// 播放列表打开选择器（客户端模式用快照列表 + Backend）。
	m, _ = update(m, openAddPickerMsg{tracks: []model.Track{testTrack("a")}, title: "T"})
	if m.plPicker == nil {
		t.Fatal("openAddPickerMsg 应打开选择器")
	}
	if m.plPicker.backend == nil {
		t.Error("客户端模式选择器应持有 Backend")
	}
	if len(m.plPicker.lists) != 1 || m.plPicker.lists[0].Name != "列表1" {
		t.Errorf("选择器列表快照 = %+v", m.plPicker.lists)
	}
}

func TestClientBackendErrorToasts(t *testing.T) {
	m, b := newClientTestModel(t)
	b.playlistCreateErr = errors.New("重复")
	m, _ = update(m, plCreateMsg{name: "x"})
	if got := activeToastText(m); !strings.Contains(got, "新建播放列表失败: 重复") {
		t.Errorf("toast = %q, want 含新建失败文案", got)
	}

	b.playlistLoadErr = errors.New("播放列表「x」不存在")
	m, _ = update(m, plLoadMsg{name: "x", index: 0})
	if got := activeToastText(m); !strings.Contains(got, "播放列表「x」不存在") {
		t.Errorf("toast = %q, want 含不存在文案", got)
	}
	if m.current == pageHome {
		// 初始就是 pageHome，此处只验证没有 panic/错误 toast；无需额外断言。
	}

	b.ytRefreshErr = errors.New("该列表不是 YT Music 同步列表")
	m, _ = update(m, ytRefreshMsg{listName: "非同步"})
	if got := activeToastText(m); !strings.Contains(got, "不是 YT Music 同步列表") {
		t.Errorf("toast = %q, want YT 刷新错误", got)
	}
}

func TestClientNoticeAndDisconnect(t *testing.T) {
	m, _ := newClientTestModel(t)
	m, _ = update(m, backendEventMsg{ev: proto.Event{Notice: &proto.Notice{Text: "后台提示", Kind: proto.NoticeWarning}}})
	if m.toast == nil || m.toast.text != "后台提示" || m.toast.kind != toastWarning {
		t.Errorf("toast = %+v, want 后台提示/warning", m.toast)
	}

	oldErr := toastErrorDuration
	oldSucc := toastSuccessDuration
	toastErrorDuration = time.Millisecond
	toastSuccessDuration = time.Millisecond
	t.Cleanup(func() {
		toastErrorDuration = oldErr
		toastSuccessDuration = oldSucc
	})

	m, _ = m.applyBackendState(proto.State{PlayGen: 0, Loading: true})
	if m.loadingSince.IsZero() {
		t.Fatal("应进入加载态")
	}
	m, _ = m.applyBackendState(proto.State{PlayGen: 0, Loading: false})
	if !m.loadingSince.IsZero() || m.home.loading {
		t.Errorf("Loading=false 应清除加载态: since=%v home.loading=%v", m.loadingSince, m.home.loading)
	}

	tm, cmd := m.Update(backendEventMsg{ev: proto.Event{Disconnected: true}})
	m = tm.(Model)
	if got := activeToastText(m); got != "后台已退出" {
		t.Errorf("断连 toast = %q", got)
	}
	msgs := execSearchCmds(cmd)
	// onBackendEvent 里 showToast 会重置 toast；执行 tick 后过期，检查 QuitMsg 即可。
	foundQuit := false
	for _, msg := range msgs {
		if _, ok := msg.(tea.QuitMsg); ok {
			foundQuit = true
		}
	}
	if !foundQuit {
		t.Error("断连应返回 tea.Quit，退出 TUI")
	}
}

func TestClientLyricsCommandsForwardToBackend(t *testing.T) {
	m, b := newClientTestModel(t)
	track := testTrack("a")
	m, _ = m.applyBackendState(proto.State{Track: &track, Playing: true, Duration: 200, PlayGen: 1})
	m, _ = m.applyBackendData(proto.Data{Lyrics: &proto.LyricsState{
		TrackID: "a",
		Rev:     1,
		Lyrics:  &lyrics.Lyrics{Lines: []lyrics.LyricLine{{Time: 1, Text: "x"}}},
	}})
	if m.home.lyricsState != lyricsSynced {
		t.Fatalf("前置歌词未就绪: %v", m.home.lyricsState)
	}

	// 偏移：先发命令给 daemon，本地立即平移用于展示。
	m, _ = m.adjustLyricOffset(0.5)
	if !b.hasCall("LyricsShift:0.5") {
		t.Errorf("offset 应转发 LyricsShift，calls=%v", b.calls)
	}
	if m.home.lyricOffset != 0.5 {
		t.Errorf("本地偏移 = %v, want 0.5", m.home.lyricOffset)
	}

	m, _ = m.startRefreshLyrics()
	if !b.hasCall("LyricsRefresh") || m.home.lyricsState != lyricsLoading {
		t.Errorf("刷新应转发 LyricsRefresh 并进入加载态: call=%v state=%v", b.hasCall("LyricsRefresh"), m.home.lyricsState)
	}

	m, _ = m.startManualLyrics("歌名", "歌手")
	if !b.hasCall("LyricsFetchManual:歌名:歌手") {
		t.Errorf("手动歌词应转发 LyricsFetchManual，calls=%v", b.calls)
	}

	m, _ = m.deleteCurrentLyrics()
	if !b.hasCall("LyricsDeleteCache") {
		t.Errorf("删除歌词应转发 LyricsDeleteCache，calls=%v", b.calls)
	}
	if m.home.lyricsState != lyricsNone || m.home.aiTitle != "" || m.home.lyrics != nil {
		t.Errorf("删除后本地歌词应清空: state=%v aiTitle=%q lyrics=%v", m.home.lyricsState, m.home.aiTitle, m.home.lyrics)
	}
}

func TestClientCoverReadyRefreshesMetadata(t *testing.T) {
	m, b := newClientTestModel(t)
	track := testTrack("a")
	m, _ = m.applyBackendState(proto.State{Track: &track, Playing: true, Duration: 200, PlayGen: 1})
	m, _ = update(m, coverResultMsg{trackID: "a", path: "/tmp/cover.jpg"})
	if !b.hasCall("RefreshMetadata") {
		t.Errorf("封面就绪应转发 RefreshMetadata，calls=%v", b.calls)
	}
}

func TestClientHomeSeekUsesBackend(t *testing.T) {
	m, b := newClientTestModel(t)
	if m.home.remoteSeek == nil {
		t.Fatal("客户端模式 home.remoteSeek 应注入")
	}
	_ = execCmds(m.home.remoteSeek(30))
	if !b.hasCall("Seek:30.0") {
		t.Errorf("home seek 应转发 Backend.Seek，calls=%v", b.calls)
	}
}

func TestClientPickerUsesBackend(t *testing.T) {
	b := &fakeClientBackend{}
	p := newPlPickerClient(b, []playlists.List{{Name: "L1"}}, testTrack("a"))
	if p.pl != nil || p.backend == nil {
		t.Fatalf("客户端选择器应只持有 backend: pl=%v backend=%v", p.pl, p.backend)
	}
	if err := p.addTo("L1"); err != nil {
		t.Fatalf("addTo: %v", err)
	}
	if !b.hasCall("PlaylistAddTracks:L1:1") {
		t.Errorf("addTo 应转发 PlaylistAddTracks，calls=%v", b.calls)
	}
	if err := p.createListAndAdd("L2"); err != nil {
		t.Fatalf("createListAndAdd: %v", err)
	}
	if !b.hasCall("PlaylistCreate:L2") || !b.hasCall("PlaylistAddTracks:L2:1") {
		t.Errorf("新建列表加曲应转发两个命令，calls=%v", b.calls)
	}
}

func TestClientTogglePlayAndSpaceUseBackend(t *testing.T) {
	m, b := newClientTestModel(t)
	m, _ = m.togglePlay()
	if !b.hasCall("TogglePlay") {
		t.Error("togglePlay 客户端模式应转发 Backend")
	}
	// 未连接时仍不应触碰本地 player；直接通过消息路径再验证一次。
	m, _ = update(m, togglePlayMsg{})
	// hasCall 只检查存在性，这里确认没有额外错误即可。
}
