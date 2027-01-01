package service

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"music-tui/cache"
	"music-tui/engine"
	"music-tui/history"
	"music-tui/lyrics"
	"music-tui/model"
	"music-tui/player"
	"music-tui/playlists"
	"music-tui/proto"
	"music-tui/session"
)

// ---- 歌词 fakes ----

type fakeLyricsFetcher struct {
	mu sync.Mutex

	fetchCalls   int
	refreshCalls int
	manualCalls  int
	deleteCalls  int
	rewriteCalls int

	fetchResult   lyrics.FetchResult
	refreshResult lyrics.FetchResult
	manualResult  lyrics.FetchResult

	manualTitle, manualArtist   string
	deleteTitle, deleteArtist   string
	deleteTrackID               string
	rewriteTitle, rewriteArtist string
	rewriteLyrics               *lyrics.Lyrics
}

func (f *fakeLyricsFetcher) Fetch(ctx context.Context, track model.Track) (lyrics.FetchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetchCalls++
	return f.fetchResult, nil
}

func (f *fakeLyricsFetcher) Refresh(ctx context.Context, track model.Track) (lyrics.FetchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refreshCalls++
	return f.refreshResult, nil
}

func (f *fakeLyricsFetcher) FetchManual(ctx context.Context, track model.Track, title, artist string) (lyrics.FetchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.manualCalls++
	f.manualTitle, f.manualArtist = title, artist
	return f.manualResult, nil
}

func (f *fakeLyricsFetcher) DeleteCache(track model.Track, title, artist string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteCalls++
	f.deleteTrackID = track.ID
	f.deleteTitle, f.deleteArtist = title, artist
	return nil
}

func (f *fakeLyricsFetcher) RewriteCache(title, artist string, ly *lyrics.Lyrics) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rewriteCalls++
	f.rewriteTitle, f.rewriteArtist = title, artist
	f.rewriteLyrics = ly
}

func (f *fakeLyricsFetcher) counts() (fetch, refresh, manual, del, rewrite int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fetchCalls, f.refreshCalls, f.manualCalls, f.deleteCalls, f.rewriteCalls
}

// gatedLyricsFetcher 在 Fetch 时阻塞，用于验证过期结果（删除/新请求后）会被丢弃。
type gatedLyricsFetcher struct {
	*fakeLyricsFetcher
	started   chan struct{}
	release   chan struct{}
	startOnce sync.Once
	endOnce   sync.Once
}

func newGatedLyricsFetcher(base *fakeLyricsFetcher) *gatedLyricsFetcher {
	return &gatedLyricsFetcher{
		fakeLyricsFetcher: base,
		started:           make(chan struct{}),
		release:           make(chan struct{}),
	}
}

func (f *gatedLyricsFetcher) Fetch(ctx context.Context, track model.Track) (lyrics.FetchResult, error) {
	f.startOnce.Do(func() { close(f.started) })
	<-f.release
	return f.fakeLyricsFetcher.Fetch(ctx, track)
}

func (f *gatedLyricsFetcher) unblock() { f.endOnce.Do(func() { close(f.release) }) }

func newLyricsTestEnv(t *testing.T, lf lyrics.Fetcher) *testEnv {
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
	s := New(Deps{Engine: eng, History: hist, Playlists: pls, Lyrics: lf})
	t.Cleanup(func() { _ = s.Close() })
	return &testEnv{s: s, fp: fp, hist: hist, pl: pls}
}

func waitLyricsState(t *testing.T, ch <-chan proto.Event, pred func(proto.LyricsState) bool, msg string) proto.LyricsState {
	t.Helper()
	ev := waitEvent(t, ch, func(ev proto.Event) bool {
		return ev.Data != nil && ev.Data.Lyrics != nil && pred(*ev.Data.Lyrics)
	}, msg)
	return *ev.Data.Lyrics
}

func linesText(l *lyrics.Lyrics) []string {
	if l == nil {
		return nil
	}
	out := make([]string, len(l.Lines))
	for i, ln := range l.Lines {
		out[i] = ln.Text
	}
	return out
}

func testLyricsResult(title, artist string, times ...float64) lyrics.FetchResult {
	l := &lyrics.Lyrics{}
	for i, tm := range times {
		l.Lines = append(l.Lines, lyrics.LyricLine{Time: tm, Text: title + string(rune('a'+i))})
	}
	return lyrics.FetchResult{Lyrics: l, Title: title, Artist: artist}
}

// ---- 测试 ----

func TestLyricsAutoFetchOnTrackAndReplay(t *testing.T) {
	lf := &fakeLyricsFetcher{fetchResult: testLyricsResult("AI标题", "AI歌手", 1, 2)}
	env := newLyricsTestEnv(t, lf)
	ch, cancel := env.s.Subscribe()
	defer cancel()
	drainInitial(t, ch)

	env.s.PlayTrack(testTrack("a"))
	loading := waitLyricsState(t, ch, func(ls proto.LyricsState) bool {
		return ls.TrackID == "a" && ls.Loading
	}, "切歌后应推送歌词加载态")
	res := waitLyricsState(t, ch, func(ls proto.LyricsState) bool {
		return ls.TrackID == "a" && !ls.Loading && ls.Lyrics != nil
	}, "应推送歌词获取结果")
	if res.Rev <= loading.Rev {
		t.Errorf("结果 Rev=%d 应大于加载态 Rev=%d", res.Rev, loading.Rev)
	}
	if res.Title != "AI标题" || res.Artist != "AI歌手" {
		t.Errorf("AI 标题覆盖 = %q/%q, want AI标题/AI歌手", res.Title, res.Artist)
	}
	if got := linesText(res.Lyrics); len(got) != 2 || got[0] != "AI标题a" {
		t.Errorf("歌词内容 = %v", got)
	}
	if fetch, _, _, _, _ := lf.counts(); fetch != 1 {
		t.Fatalf("自动获取次数 = %d, want 1", fetch)
	}

	// 非切歌状态事件不重复触发歌词获取。
	env.fp.events <- player.StateEvent{Playing: false}
	waitFor(t, func() bool { return !env.s.Snapshot().State.Playing }, "状态事件应生效")
	time.Sleep(30 * time.Millisecond)
	if fetch, _, _, _, _ := lf.counts(); fetch != 1 {
		t.Errorf("同曲同 PlayGen 不应重复获取，fetch=%d", fetch)
	}

	// 同曲重播（PlayGen 递增）重新获取，产生新 Rev 的加载态与结果。
	env.s.PlayTrack(testTrack("a"))
	loading2 := waitLyricsState(t, ch, func(ls proto.LyricsState) bool {
		return ls.TrackID == "a" && ls.Loading && ls.Rev > res.Rev
	}, "重播应推送新的歌词加载态")
	_ = waitLyricsState(t, ch, func(ls proto.LyricsState) bool {
		return ls.TrackID == "a" && !ls.Loading && ls.Rev > loading2.Rev && ls.Lyrics != nil
	}, "重播应重新获取歌词")
	if fetch, _, _, _, _ := lf.counts(); fetch != 2 {
		t.Errorf("重播后自动获取次数 = %d, want 2", fetch)
	}
}

func TestLyricsManualRefreshShiftDelete(t *testing.T) {
	lf := &fakeLyricsFetcher{
		fetchResult:   testLyricsResult("AI标题", "AI歌手", 1),
		refreshResult: testLyricsResult("刷新标题", "刷新歌手", 3, 4),
		manualResult:  testLyricsResult("忽略标题", "忽略歌手", 5, 6),
	}
	env := newLyricsTestEnv(t, lf)
	ch, cancel := env.s.Subscribe()
	defer cancel()
	drainInitial(t, ch)

	env.s.PlayTrack(testTrack("a"))
	waitLyricsState(t, ch, func(ls proto.LyricsState) bool {
		return ls.TrackID == "a" && !ls.Loading && ls.Lyrics != nil
	}, "自动获取应完成")

	// 手动指定：始终以输入标题/歌手覆盖展示。
	if err := env.s.LyricsFetchManual("手动歌名", "手动歌手"); err != nil {
		t.Fatalf("LyricsFetchManual: %v", err)
	}
	manual := waitLyricsState(t, ch, func(ls proto.LyricsState) bool {
		return !ls.Loading && ls.Lyrics != nil && ls.Title == "手动歌名"
	}, "手动歌词结果应到达并覆盖标题")
	if manual.Artist != "手动歌手" || linesText(manual.Lyrics)[0] != "忽略标题a" {
		t.Errorf("手动结果标题/内容异常: %+v", manual)
	}
	if _, _, mc, _, _ := lf.counts(); mc != 1 {
		t.Errorf("手动获取次数 = %d, want 1", mc)
	}

	// 强制刷新：Refresher 路径，标题取刷新结果。
	if err := env.s.LyricsRefresh(); err != nil {
		t.Fatalf("LyricsRefresh: %v", err)
	}
	refreshed := waitLyricsState(t, ch, func(ls proto.LyricsState) bool {
		return !ls.Loading && ls.Lyrics != nil && ls.Title == "刷新标题"
	}, "刷新结果应到达")
	if refreshed.Artist != "刷新歌手" {
		t.Errorf("刷新 Artist = %q", refreshed.Artist)
	}
	if _, rc, _, _, _ := lf.counts(); rc != 1 {
		t.Errorf("刷新次数 = %d, want 1", rc)
	}

	// 偏移：克隆平移 + 累计 offset + 写回 LRC 缓存。
	if err := env.s.LyricsShift(0.5); err != nil {
		t.Fatalf("LyricsShift: %v", err)
	}
	shifted := waitLyricsState(t, ch, func(ls proto.LyricsState) bool {
		return ls.Rev > refreshed.Rev && ls.Offset == 0.5
	}, "偏移后的歌词快照应到达")
	if got := shifted.Lyrics.Lines[0].Time; got != 3.5 {
		t.Errorf("偏移后首行时间 = %v, want 3.5", got)
	}
	if got := shifted.Lyrics.Lines[1].Time; got != 4.5 {
		t.Errorf("偏移后次行时间 = %v, want 4.5", got)
	}
	if shifted.Title != "刷新标题" {
		t.Errorf("偏移不应改变标题覆盖: %q", shifted.Title)
	}
	_, _, _, _, rwc := lf.counts()
	if rwc != 1 {
		t.Errorf("缓存写回次数 = %d, want 1", rwc)
	}
	lf.mu.Lock()
	rwTitle, rwArtist, rwLy := lf.rewriteTitle, lf.rewriteArtist, lf.rewriteLyrics
	lf.mu.Unlock()
	if rwTitle != "刷新标题" || rwArtist != "刷新歌手" {
		t.Errorf("缓存写回键 = %q/%q, want 刷新标题/刷新歌手", rwTitle, rwArtist)
	}
	if rwLy == nil || rwLy.Lines[0].Time != 3.5 {
		t.Errorf("缓存写回歌词异常: %+v", rwLy)
	}

	// 删除：清空歌词与标题覆盖，缓存删除使用当前展示标题作为键。
	if err := env.s.LyricsDeleteCache(); err != nil {
		t.Fatalf("LyricsDeleteCache: %v", err)
	}
	cleared := waitLyricsState(t, ch, func(ls proto.LyricsState) bool {
		return !ls.Loading && ls.Lyrics == nil && ls.Title == ""
	}, "删除后应推送清空状态")
	if cleared.Artist != "" || cleared.Offset != 0 {
		t.Errorf("删除后 artist/offset = %q/%v, want 空/0", cleared.Artist, cleared.Offset)
	}
	_, _, _, dc, _ := lf.counts()
	if dc != 1 {
		t.Errorf("缓存删除次数 = %d, want 1", dc)
	}
	lf.mu.Lock()
	dt, da, dtid := lf.deleteTitle, lf.deleteArtist, lf.deleteTrackID
	lf.mu.Unlock()
	if dt != "刷新标题" || da != "刷新歌手" || dtid != "a" {
		t.Errorf("缓存删除参数 = %q/%q/%q, want 刷新标题/刷新歌手/a", dt, da, dtid)
	}
}

func TestLyricsStaleResultIgnoredAfterDelete(t *testing.T) {
	base := &fakeLyricsFetcher{fetchResult: testLyricsResult("AI标题", "AI歌手", 1)}
	gated := newGatedLyricsFetcher(base)
	env := newLyricsTestEnv(t, gated)
	ch, cancel := env.s.Subscribe()
	defer cancel()
	drainInitial(t, ch)
	t.Cleanup(gated.unblock)

	env.s.PlayTrack(testTrack("a"))
	select {
	case <-gated.started:
	case <-time.After(3 * time.Second):
		t.Fatal("自动获取未启动")
	}
	waitLyricsState(t, ch, func(ls proto.LyricsState) bool {
		return ls.TrackID == "a" && ls.Loading
	}, "应处于歌词加载态")

	// 删除清空并作废在途请求。
	if err := env.s.LyricsDeleteCache(); err != nil {
		t.Fatalf("LyricsDeleteCache: %v", err)
	}
	waitLyricsState(t, ch, func(ls proto.LyricsState) bool {
		return !ls.Loading && ls.Lyrics == nil && ls.Title == ""
	}, "删除后应清空")

	// 放行被作废的自动获取：旧结果不得重新填入歌词/标题。
	gated.unblock()
	waitFor(t, func() bool {
		f, _, _, _, _ := base.counts()
		return f == 1
	}, "被作废的 Fetch 应已返回")
	time.Sleep(80 * time.Millisecond)
	snap := env.s.Snapshot()
	ls := snap.Data.Lyrics
	if ls == nil || ls.Loading || ls.Lyrics != nil || ls.Title != "" {
		t.Errorf("过期结果不应覆盖已清空的歌词状态: %+v", ls)
	}
}
