package service

import (
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"music-tui/cache"
	"music-tui/engine"
	"music-tui/history"
	"music-tui/model"
	"music-tui/player"
	"music-tui/playlists"
	"music-tui/proto"
	"music-tui/queue"
	"music-tui/session"
	"music-tui/ytm"
)

// ---- fakes ----

type fakePlayer struct {
	mu     sync.Mutex
	plays  []string
	paused []string
	events chan player.Event
}

func newFakePlayer() *fakePlayer {
	return &fakePlayer{events: make(chan player.Event, 64)}
}

func (f *fakePlayer) Play(url string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.plays = append(f.plays, url)
	return nil
}

func (f *fakePlayer) PlayPaused(url string, start float64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paused = append(f.paused, url)
	return nil
}

func (f *fakePlayer) Pause() error  { return nil }
func (f *fakePlayer) Resume() error { return nil }
func (f *fakePlayer) Seek(float64) error {
	return nil
}
func (f *fakePlayer) Restart() error              { return nil }
func (f *fakePlayer) SetLoop(bool) error          { return nil }
func (f *fakePlayer) Events() <-chan player.Event { return f.events }

func (f *fakePlayer) lastPlayed() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.plays) == 0 {
		return ""
	}
	return f.plays[len(f.plays)-1]
}

func (f *fakePlayer) playCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.plays)
}

func testTrack(id string) model.Track {
	return model.Track{
		ID:       id,
		Title:    "测试歌曲 " + id,
		Artist:   "测试歌手",
		Duration: 200,
		URL:      "https://www.youtube.com/watch?v=" + id,
		Source:   "youtube",
	}
}

type testEnv struct {
	s    *Service
	fp   *fakePlayer
	hist *history.Store
	pl   *playlists.Store
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	dir := t.TempDir()
	hist, err := history.NewStore(filepath.Join(dir, "history.json"))
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	pls, err := playlists.NewStore(filepath.Join(dir, "playlists.json"))
	if err != nil {
		t.Fatalf("playlists: %v", err)
	}
	sess, err := session.NewStore(filepath.Join(dir, "session.json"))
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	fp := newFakePlayer()
	eng := engine.New(engine.Deps{Player: fp, Cache: cache.Disabled(), History: hist, Session: sess})
	s := New(Deps{Engine: eng, History: hist, Playlists: pls})
	t.Cleanup(func() { _ = s.Close() })
	return &testEnv{s: s, fp: fp, hist: hist, pl: pls}
}

func nextEvent(t *testing.T, ch <-chan proto.Event) proto.Event {
	t.Helper()
	select {
	case ev := <-ch:
		return ev
	case <-time.After(3 * time.Second):
		t.Fatal("等待事件超时")
		return proto.Event{}
	}
}

func waitEvent(t *testing.T, ch <-chan proto.Event, pred func(proto.Event) bool, msg string) proto.Event {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev := <-ch:
			if pred(ev) {
				return ev
			}
		case <-deadline:
			t.Fatalf("等待事件超时: %s", msg)
			return proto.Event{}
		}
	}
}

func drainInitial(t *testing.T, ch <-chan proto.Event) (proto.State, proto.Data) {
	t.Helper()
	var st proto.State
	var data proto.Data
	seenState, seenData := false, false
	for !(seenState && seenData) {
		ev := nextEvent(t, ch)
		if ev.State != nil {
			st = *ev.State
			seenState = true
		}
		if ev.Data != nil {
			data = *ev.Data
			seenData = true
		}
	}
	return st, data
}

func waitFor(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("等待超时: %s", msg)
}

// ---- 测试 ----

func TestSubscribeDeliversInitialStateAndData(t *testing.T) {
	env := newTestEnv(t)
	ch, cancel := env.s.Subscribe()
	defer cancel()
	st, data := drainInitial(t, ch)
	if st.Playing || st.Track != nil {
		t.Errorf("初始播放态 = %+v, want 空", st)
	}
	if data.Queue.CurrentIdx != -1 || len(data.Playlists) != 0 || len(data.History) != 0 {
		t.Errorf("初始 data = %+v, want 空队列/空历史/空歌单", data)
	}
}

func TestPlayTrackPublishesStateAndHistoryData(t *testing.T) {
	env := newTestEnv(t)
	ch, cancel := env.s.Subscribe()
	defer cancel()
	drainInitial(t, ch)

	if err := env.s.PlayTrack(testTrack("a")); err != nil {
		t.Fatalf("PlayTrack: %v", err)
	}
	waitFor(t, func() bool { return env.fp.lastPlayed() == testTrack("a").URL }, "fake player 应收到 Play")

	stEv := waitEvent(t, ch, func(ev proto.Event) bool {
		return ev.State != nil && ev.State.Track != nil && ev.State.Track.ID == "a" && ev.State.Playing
	}, "应推送当前曲 a 的 state")
	if stEv.State == nil {
		t.Fatal("state 事件为空")
	}
	dataEv := waitEvent(t, ch, func(ev proto.Event) bool {
		return ev.Data != nil && len(ev.Data.History) == 1 && ev.Data.History[0].Track.ID == "a"
	}, "应推送含历史 a 的 data")
	if len(dataEv.Data.Queue.Tracks) != 1 || dataEv.Data.Queue.CurrentIdx != 0 {
		t.Errorf("data.Queue = %+v, want 仅 a 且当前 0", dataEv.Data.Queue)
	}
}

func TestNoticeRelay(t *testing.T) {
	env := newTestEnv(t)
	ch, cancel := env.s.Subscribe()
	defer cancel()
	drainInitial(t, ch)

	if err := env.s.PlayTracks([]model.Track{testTrack("a")}, 0, "我的列表"); err != nil {
		t.Fatalf("PlayTracks: %v", err)
	}
	ev := waitEvent(t, ch, func(ev proto.Event) bool {
		return ev.Notice != nil && strings.Contains(ev.Notice.Text, "已载入「我的列表」（1 首）")
	}, "应转发 engine 提示")
	if ev.Notice.Kind != proto.NoticeInfo {
		t.Errorf("notice kind = %q, want info", ev.Notice.Kind)
	}
}

func TestPlaylistCRUDAndLoadStartsSelectedTrack(t *testing.T) {
	env := newTestEnv(t)
	ch, cancel := env.s.Subscribe()
	defer cancel()
	drainInitial(t, ch)

	if err := env.s.PlaylistCreate("列表A"); err != nil {
		t.Fatalf("Create: %v", err)
	}
	waitEvent(t, ch, func(ev proto.Event) bool {
		return ev.Data != nil && len(ev.Data.Playlists) == 1 && ev.Data.Playlists[0].Name == "列表A"
	}, "应推送新建歌单")
	if err := env.s.PlaylistCreate("列表A"); err == nil {
		t.Fatal("重名创建应报错")
	}
	if err := env.s.PlaylistAddTracks("列表A", []model.Track{testTrack("a"), testTrack("b")}); err != nil {
		t.Fatalf("AddTracks: %v", err)
	}
	waitEvent(t, ch, func(ev proto.Event) bool {
		return ev.Data != nil && len(ev.Data.Playlists) == 1 && len(ev.Data.Playlists[0].Tracks) == 2
	}, "应推送加曲后的歌单")

	if err := env.s.PlaylistLoad("列表A", 1); err != nil {
		t.Fatalf("PlaylistLoad: %v", err)
	}
	waitFor(t, func() bool { return env.fp.lastPlayed() == testTrack("b").URL }, "应从选中曲 b 开始播放")
	waitEvent(t, ch, func(ev proto.Event) bool {
		return ev.State != nil && ev.State.Track != nil && ev.State.Track.ID == "b"
	}, "state 应为 b")

	if err := env.s.PlaylistLoad("不存在", 0); err == nil || !strings.Contains(err.Error(), "不存在") {
		t.Errorf("加载不存在歌单 error = %v, want 含「不存在」", err)
	}
	if err := env.s.PlaylistRemoveTrack("列表A", 0); err != nil {
		t.Fatalf("RemoveTrack: %v", err)
	}
	waitEvent(t, ch, func(ev proto.Event) bool {
		return ev.Data != nil && len(ev.Data.Playlists) == 1 && len(ev.Data.Playlists[0].Tracks) == 1
	}, "应推送删曲后的歌单")
	if err := env.s.PlaylistRename("列表A", "列表B"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	waitEvent(t, ch, func(ev proto.Event) bool {
		return ev.Data != nil && len(ev.Data.Playlists) == 1 && ev.Data.Playlists[0].Name == "列表B"
	}, "应推送改名后的歌单")
	if err := env.s.PlaylistDelete("列表B"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	waitEvent(t, ch, func(ev proto.Event) bool {
		return ev.Data != nil && len(ev.Data.Playlists) == 0
	}, "应推送删除后的歌单")
}

func TestPlaylistLocalImportRollbackOnAddFailure(t *testing.T) {
	env := newTestEnv(t)
	// 先创建同名列表制造 Create 失败 → 返回错误且不破坏原列表。
	if err := env.s.PlaylistCreate("本地-x"); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := env.s.PlaylistLocalImport("本地-x", []model.Track{testTrack("a")}); err == nil {
		t.Fatal("同名导入应报错")
	}
	snap := env.s.Snapshot()
	if len(snap.Data.Playlists) != 1 || snap.Data.Playlists[0].Name != "本地-x" {
		t.Errorf("回滚/失败后歌单 = %+v, want 仅原有同名列表", snap.Data.Playlists)
	}
	if err := env.s.PlaylistLocalImport("本地-y", []model.Track{testTrack("a"), testTrack("b")}); err != nil {
		t.Fatalf("导入: %v", err)
	}
	waitFor(t, func() bool {
		for _, l := range env.s.Snapshot().Data.Playlists {
			if l.Name == "本地-y" && len(l.Tracks) == 2 {
				return true
			}
		}
		return false
	}, "导入成功应出现在 data")
}

func TestHistoryRemoveAndClear(t *testing.T) {
	env := newTestEnv(t)
	ch, cancel := env.s.Subscribe()
	defer cancel()
	drainInitial(t, ch)

	if err := env.s.PlayTrack(testTrack("a")); err != nil {
		t.Fatalf("PlayTrack: %v", err)
	}
	waitEvent(t, ch, func(ev proto.Event) bool {
		return ev.Data != nil && len(ev.Data.History) == 1
	}, "播放后应有历史")
	if err := env.s.HistoryRemove("a", "youtube"); err != nil {
		t.Fatalf("HistoryRemove: %v", err)
	}
	waitEvent(t, ch, func(ev proto.Event) bool {
		return ev.Data != nil && len(ev.Data.History) == 0
	}, "删除后历史应为空")
	if err := env.s.HistoryRemove("missing", "youtube"); err != nil {
		t.Errorf("删除不存在历史应返回 nil: %v", err)
	}
	// 再播放一次然后清空。
	if err := env.s.PlayTrack(testTrack("b")); err != nil {
		t.Fatalf("PlayTrack b: %v", err)
	}
	waitEvent(t, ch, func(ev proto.Event) bool {
		return ev.Data != nil && len(ev.Data.History) == 1
	}, "播放 b 后应有历史")
	if err := env.s.HistoryClear(); err != nil {
		t.Fatalf("HistoryClear: %v", err)
	}
	waitEvent(t, ch, func(ev proto.Event) bool {
		return ev.Data != nil && len(ev.Data.History) == 0
	}, "清空后历史应为空")
}

func TestQueueCommandsGoThroughEngine(t *testing.T) {
	env := newTestEnv(t)
	ch, cancel := env.s.Subscribe()
	defer cancel()
	drainInitial(t, ch)

	if err := env.s.AppendTracks([]model.Track{testTrack("a"), testTrack("b")}); err != nil {
		t.Fatalf("AppendTracks: %v", err)
	}
	waitEvent(t, ch, func(ev proto.Event) bool {
		return ev.Data != nil && len(ev.Data.Queue.Tracks) == 2
	}, "追加后 data.Queue 应为 2 首")
	if err := env.s.Next(); err != nil {
		t.Fatalf("Next: %v", err)
	}
	waitFor(t, func() bool { return env.s.Snapshot().State.Track != nil }, "Next 应开始播放")
	_ = env.s.QueueMove(0, 1)
	_ = env.s.QueueClear()
	waitFor(t, func() bool { return env.s.Snapshot().Data.Queue.CurrentIdx == -1 }, "清空后无当前曲")
}

func TestNextEmptyReturnsQueueErrEmpty(t *testing.T) {
	env := newTestEnv(t)
	if err := env.s.Next(); !errors.Is(err, queue.ErrEmpty) {
		t.Errorf("空队列 Next error = %v, want queue.ErrEmpty", err)
	}
	if err := env.s.Previous(); !errors.Is(err, queue.ErrEmpty) {
		t.Errorf("空队列 Previous error = %v, want queue.ErrEmpty", err)
	}
}

func TestYTMethodsAreNoopWithoutClient(t *testing.T) {
	env := newTestEnv(t)
	if err := env.s.YTSetLogin(ytm.LoginConfig{}); err != nil {
		t.Errorf("YTSetLogin: %v", err)
	}
	if err := env.s.YTSetPastedLogin("cookies"); err != nil {
		t.Errorf("YTSetPastedLogin: %v", err)
	}
	if err := env.s.YTLogout(); err != nil {
		t.Errorf("YTLogout: %v", err)
	}
	if err := env.s.YTVerify(); err != nil {
		t.Errorf("YTVerify: %v", err)
	}
	if err := env.s.YTSyncAll(); err != nil {
		t.Errorf("YTSyncAll: %v", err)
	}
	if err := env.s.YTImport("https://example.com/playlist"); err != nil {
		t.Errorf("YTImport: %v", err)
	}
	if err := env.s.YTRefresh("列表"); err != nil {
		t.Errorf("YTRefresh: %v", err)
	}
}

func TestYTVerifyErrorTextAndInvalidAfterSync(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{ytm.ErrNotLoggedIn, "登录无效，请重新导出 cookie"},
		{ytm.ErrSessionInvalid, "登录已失效，请重新导出 cookie"},
		{ytm.ErrNoLogin, "未配置登录"},
		{errors.New("boom"), "boom"},
	}
	for _, c := range cases {
		if got := ytVerifyErrorText(c.err); got != c.want {
			t.Errorf("ytVerifyErrorText(%v) = %q, want %q", c.err, got, c.want)
		}
	}
	if !ytInvalidAfterSync(false, ytm.ErrNotLoggedIn) || !ytInvalidAfterSync(false, ytm.ErrSessionInvalid) {
		t.Error("登录失效类错误应置 ytInvalid")
	}
	if ytInvalidAfterSync(true, errors.New("网络错误")) != true {
		t.Error("其他错误应保持原 ytInvalid")
	}
	if ytInvalidAfterSync(true, nil) != false {
		t.Error("成功应清除 ytInvalid")
	}
}

func TestSnapshotReflectsInitialState(t *testing.T) {
	env := newTestEnv(t)
	snap := env.s.Snapshot()
	if snap.State.Track != nil || snap.State.Mode != queue.Sequential {
		t.Errorf("Snapshot state = %+v, want 空/Sequential", snap.State)
	}
}
