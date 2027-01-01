package engine

import (
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"music-tui/cache"
	"music-tui/history"
	"music-tui/model"
	"music-tui/player"
	"music-tui/queue"
	"music-tui/session"
)

// ---- fakes ----

type fakePlayer struct {
	mu           sync.Mutex
	plays        []string
	paused       []string
	pausedStarts []float64
	pauses       int
	resumes      int
	seeks        []float64
	loops        []bool
	restarts     int
	playErr      error
	pauseErr     error
	resumeErr    error
	loopErr      error
	restartErr   error
	events       chan player.Event
}

func newFakePlayer() *fakePlayer {
	return &fakePlayer{events: make(chan player.Event, 64)}
}

func (f *fakePlayer) Play(url string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.playErr != nil {
		return f.playErr
	}
	f.plays = append(f.plays, url)
	return nil
}

func (f *fakePlayer) PlayPaused(url string, start float64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.playErr != nil {
		return f.playErr
	}
	f.paused = append(f.paused, url)
	f.pausedStarts = append(f.pausedStarts, start)
	return nil
}

func (f *fakePlayer) Pause() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pauses++
	return f.pauseErr
}

func (f *fakePlayer) Resume() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resumes++
	return f.resumeErr
}

func (f *fakePlayer) Seek(seconds float64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seeks = append(f.seeks, seconds)
	return nil
}

func (f *fakePlayer) Restart() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.restarts++
	return f.restartErr
}

func (f *fakePlayer) SetLoop(loop bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.loopErr != nil {
		return f.loopErr
	}
	f.loops = append(f.loops, loop)
	return nil
}

func (f *fakePlayer) Events() <-chan player.Event { return f.events }

func (f *fakePlayer) playCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.plays)
}

func (f *fakePlayer) lastPlayed() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.plays) == 0 {
		return ""
	}
	return f.plays[len(f.plays)-1]
}

func (f *fakePlayer) pausedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.paused)
}

func (f *fakePlayer) lastPaused() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.paused) == 0 {
		return ""
	}
	return f.paused[len(f.paused)-1]
}

func (f *fakePlayer) pausedStart() float64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.pausedStarts) == 0 {
		return 0
	}
	return f.pausedStarts[len(f.pausedStarts)-1]
}

func (f *fakePlayer) pauseCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pauses
}

func (f *fakePlayer) resumeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.resumes
}

func (f *fakePlayer) restartCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.restarts
}

func (f *fakePlayer) lastLoop() (bool, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.loops) == 0 {
		return false, false
	}
	return f.loops[len(f.loops)-1], true
}

// ---- 测试夹具 ----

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

func testTrackList(ids ...string) []model.Track {
	out := make([]model.Track, len(ids))
	for i, id := range ids {
		out[i] = testTrack(id)
	}
	return out
}

type testEnv struct {
	e    *Engine
	fp   *fakePlayer
	hist *history.Store
	sess *session.Store
	dir  string
}

// newTestEnv 创建临时历史/会话 store 与引擎并 Start；Cleanup 负责 Stop。
func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	return newTestEnvWithSession(t, nil)
}

// newTestEnvWithSession 允许预置会话文件（seed 在引擎 New 前写入）。
func newTestEnvWithSession(t *testing.T, seed *session.State) *testEnv {
	t.Helper()
	dir := t.TempDir()
	hist, err := history.NewStore(filepath.Join(dir, "history.json"))
	if err != nil {
		t.Fatalf("history store: %v", err)
	}
	sess, err := session.NewStore(filepath.Join(dir, "session.json"))
	if err != nil {
		t.Fatalf("session store: %v", err)
	}
	if seed != nil {
		if err := sess.Save(*seed); err != nil {
			t.Fatalf("seed session: %v", err)
		}
	}
	fp := newFakePlayer()
	e := New(Deps{Player: fp, Cache: cache.Disabled(), History: hist, Session: sess})
	e.Start()
	t.Cleanup(e.Stop)
	return &testEnv{e: e, fp: fp, hist: hist, sess: sess, dir: dir}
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

func waitPlayCount(t *testing.T, fp *fakePlayer, n int, msg string) {
	t.Helper()
	waitFor(t, func() bool { return fp.playCount() >= n }, msg)
}

func waitNotice(t *testing.T, ch <-chan Notice, substr string) Notice {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case n := <-ch:
			if strings.Contains(n.Text, substr) {
				return n
			}
		case <-deadline:
			t.Fatalf("等待提示超时（含 %q）", substr)
		}
	}
}

// ---- 测试 ----

func TestPlayTrackStartsPlaybackAndRecordsHistory(t *testing.T) {
	env := newTestEnv(t)
	env.e.PlayTrack(testTrack("a"))

	waitFor(t, func() bool {
		s := env.e.Snapshot()
		return s.State.Track != nil && s.State.Track.ID == "a" && s.State.Playing && s.State.Loading
	}, "播放状态应建立")
	if got := env.fp.lastPlayed(); got != testTrack("a").URL {
		t.Errorf("Play URL = %q, want %q", got, testTrack("a").URL)
	}
	if got, ok := env.fp.lastLoop(); !ok || got != false {
		t.Errorf("SetLoop = %v (called=%v), want false", got, ok)
	}
	snap := env.e.Snapshot()
	if snap.Queue.CurrentIdx != 0 || len(snap.Queue.Tracks) != 1 {
		t.Errorf("队列 = idx %d len %d, want 0/1", snap.Queue.CurrentIdx, len(snap.Queue.Tracks))
	}
	entries := env.hist.Entries()
	if len(entries) != 1 || entries[0].Track.ID != "a" {
		t.Errorf("历史 = %+v, want 仅 a", entries)
	}
}

func TestPlayFailureResetsStateWithoutHistory(t *testing.T) {
	env := newTestEnv(t)
	env.fp.playErr = errors.New("boom")
	notices, cancel := env.e.SubscribeNotices()
	defer cancel()

	env.e.PlayTrack(testTrack("a"))
	n := waitNotice(t, notices, "播放失败: boom")
	if n.Kind != NoticeError {
		t.Errorf("提示级别 = %v, want NoticeError", n.Kind)
	}
	waitFor(t, func() bool {
		s := env.e.Snapshot()
		return s.State.Track == nil && !s.State.Loading && s.Queue.CurrentIdx == 0
	}, "Play 失败应清空播放态但保留队列当前位")
	if got := len(env.hist.Entries()); got != 0 {
		t.Errorf("失败播放不应写历史，got %d", got)
	}
}

func TestTrackStartedClearsLoadingAndSetsDuration(t *testing.T) {
	env := newTestEnv(t)
	env.e.PlayTrack(testTrack("a"))
	waitFor(t, func() bool { return env.e.Snapshot().State.Loading }, "进入加载态")
	env.fp.events <- player.TrackStartedEvent{Duration: 123}
	waitFor(t, func() bool {
		s := env.e.Snapshot().State
		return !s.Loading && s.Duration == 123
	}, "TrackStarted 应结束加载并覆盖时长")
}

func TestTrackEndedAutoAdvancesToNext(t *testing.T) {
	env := newTestEnv(t)
	env.e.PlayTracks(testTrackList("a", "b"), "列表")
	waitPlayCount(t, env.fp, 1, "首曲应开始播放")

	env.fp.events <- player.TrackStartedEvent{Duration: 200}
	env.fp.events <- player.TrackEndedEvent{}
	waitFor(t, func() bool {
		s := env.e.Snapshot()
		return s.State.Track != nil && s.State.Track.ID == "b" && s.Queue.CurrentIdx == 1
	}, "TrackEnded 应连播下一首")
	if got := env.fp.lastPlayed(); got != testTrack("b").URL {
		t.Errorf("连播 URL = %q, want b", got)
	}
}

func TestLoadFailureRetriesThenSkipsToNext(t *testing.T) {
	old := RetryBackoff
	RetryBackoff = 5 * time.Millisecond
	t.Cleanup(func() { RetryBackoff = old })

	env := newTestEnv(t)
	notices, cancel := env.e.SubscribeNotices()
	defer cancel()
	env.e.PlayTracks(testTrackList("a", "b"), "")
	waitPlayCount(t, env.fp, 1, "首曲应开始播放")

	// 第 1 次失败 → 重试（第 2 次 Play）
	env.fp.events <- player.ErrorEvent{Err: &player.LoadFailedError{FileError: "403"}}
	waitPlayCount(t, env.fp, 2, "首次失败应自动重试")
	// 第 2 次失败 → 重试（预算 2 次，第 3 次 Play）
	env.fp.events <- player.ErrorEvent{Err: &player.LoadFailedError{FileError: "403"}}
	waitPlayCount(t, env.fp, 3, "第二次失败应再次重试")
	// 第 3 次失败 → 预算耗尽 → 跳过 a 播 b
	env.fp.events <- player.ErrorEvent{Err: &player.LoadFailedError{FileError: "403"}}
	waitFor(t, func() bool {
		s := env.e.Snapshot()
		return s.State.Track != nil && s.State.Track.ID == "b" && s.Queue.CurrentIdx == 1
	}, "预算耗尽应跳过失败曲目")
	if got := env.fp.playCount(); got != 4 {
		t.Errorf("play 次数 = %d, want 4（a×3 + b×1）", got)
	}
	waitNotice(t, notices, "跳过继续播放")
}

func TestRetryExhaustedSingleTrackStopsAndToggleRestarts(t *testing.T) {
	old := RetryBackoff
	RetryBackoff = 5 * time.Millisecond
	t.Cleanup(func() { RetryBackoff = old })

	env := newTestEnv(t)
	notices, cancel := env.e.SubscribeNotices()
	defer cancel()
	env.e.PlayTrack(testTrack("a"))
	waitPlayCount(t, env.fp, 1, "首曲应开始播放")

	for i := 0; i < 3; i++ {
		env.fp.events <- player.ErrorEvent{Err: &player.LoadFailedError{FileError: "403"}}
	}
	waitFor(t, func() bool { return env.e.Snapshot().State.Ended }, "单曲重试耗尽应停止")
	waitNotice(t, notices, "已重试 2 次")
	if s := env.e.Snapshot(); s.State.Playing || len(s.Queue.Tracks) != 1 {
		t.Errorf("停止态 = %+v, want Playing=false 且队列保留", s.State)
	}
	playsBefore := env.fp.playCount()
	env.e.TogglePlay()
	waitPlayCount(t, env.fp, playsBefore+1, "停止态空格应重播同曲")
	if got := env.e.Snapshot().Queue.CurrentIdx; got != 0 {
		t.Errorf("重播不应改变队列指针: %d", got)
	}
}

func TestTogglePlayPauseResume(t *testing.T) {
	env := newTestEnv(t)
	env.e.PlayTrack(testTrack("a"))
	waitPlayCount(t, env.fp, 1, "首曲应开始播放")
	env.fp.events <- player.StateEvent{Playing: true}
	waitFor(t, func() bool { return env.e.Snapshot().State.Playing }, "应进入播放态")

	env.e.TogglePlay()
	waitFor(t, func() bool { return env.fp.pauseCount() == 1 }, "播放中空格应 Pause")
	env.fp.events <- player.StateEvent{Playing: false}
	waitFor(t, func() bool { return !env.e.Snapshot().State.Playing }, "暂停态应生效")
	env.e.TogglePlay()
	waitFor(t, func() bool { return env.fp.resumeCount() == 1 }, "暂停态空格应 Resume")
}

func TestColdStartRestoresSessionPausedThenTrackStartedClearsResume(t *testing.T) {
	seed := session.State{
		Queue:    queue.Snapshot{Tracks: testTrackList("a"), CurrentIdx: 0, Mode: queue.Sequential},
		Position: 42,
	}
	env := newTestEnvWithSession(t, &seed)
	waitFor(t, func() bool { return env.fp.pausedCount() == 1 }, "冷启动应 PlayPaused")
	if got := env.fp.lastPaused(); got != testTrack("a").URL {
		t.Errorf("PlayPaused URL = %q, want a", got)
	}
	if got := env.fp.pausedStart(); got != 42 {
		t.Errorf("恢复起点 = %v, want 42", got)
	}
	waitFor(t, func() bool {
		s := env.e.Snapshot().State
		return s.Track != nil && s.Track.ID == "a" && s.Position == 42 && !s.Playing
	}, "恢复后应显示暂停态")
	env.fp.events <- player.TrackStartedEvent{Duration: 200}
	waitFor(t, func() bool { return !env.e.Snapshot().State.Loading }, "恢复加载成功应结束加载态")

	env.e.Stop()
	st := env.sess.State()
	if st == nil || st.Position != 42 || len(st.Queue.Tracks) != 1 {
		t.Errorf("退出保存会话 = %+v, want Position=42 且队列保留", st)
	}
}

func TestStopSavesSessionProgress(t *testing.T) {
	env := newTestEnv(t)
	env.e.PlayTrack(testTrack("a"))
	waitPlayCount(t, env.fp, 1, "首曲应开始播放")
	env.fp.events <- player.ProgressEvent{Position: 10, Duration: 200}
	waitFor(t, func() bool { return env.e.Snapshot().State.Position == 10 }, "进度应更新")
	env.e.Stop()
	st := env.sess.State()
	if st == nil {
		t.Fatal("Stop 应保存会话")
	}
	if st.Position != 10 || len(st.Queue.Tracks) != 1 || st.Queue.Tracks[0].ID != "a" {
		t.Errorf("会话 = %+v, want Position=10 且 a", st)
	}
}

func TestStallRestartsWithBudget(t *testing.T) {
	env := newTestEnv(t)
	notices, cancel := env.e.SubscribeNotices()
	defer cancel()
	env.e.PlayTrack(testTrack("a"))
	waitPlayCount(t, env.fp, 1, "首曲应开始播放")
	env.fp.events <- player.TrackStartedEvent{Duration: 200}
	waitFor(t, func() bool { return !env.e.Snapshot().State.Loading }, "TrackStarted 生效")

	env.fp.events <- player.StalledEvent{}
	waitFor(t, func() bool { return env.fp.restartCount() == 1 }, "首次卡住应重启 player")
	waitFor(t, func() bool { return env.fp.playCount() == 2 }, "重启后应重播同曲")
	waitNotice(t, notices, "正在重启播放器")

	// 第二次卡住：预算耗尽 → 标记重启无效并走失败链（单曲停止）。
	env.fp.events <- player.TrackStartedEvent{Duration: 200}
	waitFor(t, func() bool { return !env.e.Snapshot().State.Loading }, "重播后再次 TrackStarted")
	env.fp.events <- player.StalledEvent{}
	waitFor(t, func() bool { return env.e.Snapshot().State.Ended }, "第二次卡住应停止")
}

func TestQueueAndModeDrivePreloadTarget(t *testing.T) {
	env := newTestEnv(t)
	env.e.PlayTracks(testTrackList("a", "b", "c"), "")
	waitFor(t, func() bool {
		tgt := env.e.preloader.Target()
		return tgt != nil && tgt.ID == "b"
	}, "播放 a 时应预载下一首 b")

	env.e.CycleMode() // Sequential → Shuffle
	waitFor(t, func() bool { return env.e.Mode() == queue.Shuffle }, "模式应切到 Shuffle")
	env.e.CycleMode() // Shuffle → RepeatOne
	waitFor(t, func() bool { return env.e.Mode() == queue.RepeatOne }, "模式应切到 RepeatOne")
	waitFor(t, func() bool { return env.e.preloader.Target() == nil }, "RepeatOne 不应预载下一首")

	env.e.QueueClear()
	waitFor(t, func() bool { return env.e.Len() == 0 }, "队列应清空")
}

func TestQueuePlayAndDeleteSemantics(t *testing.T) {
	env := newTestEnv(t)
	env.e.PlayTracks(testTrackList("a", "b"), "")
	waitPlayCount(t, env.fp, 1, "首曲应开始播放")
	env.e.QueuePlay(1)
	waitFor(t, func() bool {
		s := env.e.Snapshot()
		return s.State.Track != nil && s.State.Track.ID == "b" && s.Queue.CurrentIdx == 1
	}, "QueuePlay 应跳转播放 b")

	// 删除当前曲：播放不中断，但 TrackEnded 应播放顺延曲目（a 是唯一剩余曲）。
	env.e.QueueDelete(1)
	waitFor(t, func() bool { return env.e.Len() == 1 }, "删除后队列应剩 1 首")
	env.fp.events <- player.TrackStartedEvent{Duration: 200}
	env.fp.events <- player.TrackEndedEvent{}
	waitFor(t, func() bool {
		s := env.e.Snapshot()
		return s.State.Track != nil && s.State.Track.ID == "a"
	}, "删除当前曲后 TrackEnded 应播放顺延曲目")
}

func TestNoticeSinkReceivesPlaybackNotices(t *testing.T) {
	env := newTestEnv(t)
	notices, cancel := env.e.SubscribeNotices()
	defer cancel()
	env.e.PlayTracks(testTrackList("a"), "我的列表")
	n := waitNotice(t, notices, "已载入「我的列表」（1 首）")
	if n.Kind != NoticeInfo {
		t.Errorf("kind = %v, want NoticeInfo", n.Kind)
	}
}

func TestSetModeSameModeIsNoop(t *testing.T) {
	env := newTestEnv(t)
	env.e.PlayTrack(testTrack("a"))
	waitPlayCount(t, env.fp, 1, "首曲应开始播放")
	before, _ := env.fp.lastLoop()
	env.e.SetMode(queue.Sequential) // 当前就是 Sequential
	time.Sleep(20 * time.Millisecond)
	if got, _ := env.fp.lastLoop(); got != before {
		t.Errorf("同模式切换不应再次 SetLoop: %v → %v", before, got)
	}
}
