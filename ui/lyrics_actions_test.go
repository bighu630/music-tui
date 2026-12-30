package ui

import (
	"context"
	"strings"
	"sync"
	"testing"

	tea "charm.land/bubbletea/v2"

	"music-tui/lyrics"
	"music-tui/model"
)

// lyricsActionFetcher 记录首页歌词操作（刷新/手动/删除）的调用并返回预置结果。
type lyricsActionFetcher struct {
	mu sync.Mutex

	fetchCalls   int
	refreshCalls int
	manualCalls  int
	deleteCalls  int

	manualTitle, manualArtist   string
	deletedTitle, deletedArtist string

	result lyrics.FetchResult
	err    error
}

func (f *lyricsActionFetcher) Fetch(ctx context.Context, track model.Track) (lyrics.FetchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetchCalls++
	return f.result, f.err
}

func (f *lyricsActionFetcher) Refresh(ctx context.Context, track model.Track) (lyrics.FetchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refreshCalls++
	return f.result, f.err
}

func (f *lyricsActionFetcher) FetchManual(ctx context.Context, track model.Track, title, artist string) (lyrics.FetchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.manualCalls++
	f.manualTitle, f.manualArtist = title, artist
	return f.result, f.err
}

func (f *lyricsActionFetcher) DeleteCache(track model.Track, title, artist string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteCalls++
	f.deletedTitle, f.deletedArtist = title, artist
	return f.err
}

func (f *lyricsActionFetcher) counts() (fetch, refresh, manual, del int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fetchCalls, f.refreshCalls, f.manualCalls, f.deleteCalls
}

func (f *lyricsActionFetcher) manualArgs() (string, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.manualTitle, f.manualArtist
}

func (f *lyricsActionFetcher) deleteArgs() (string, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.deletedTitle, f.deletedArtist
}

func testHomeLyrics(t *testing.T) *lyrics.Lyrics {
	t.Helper()
	ly, err := lyrics.ParseLRC([]byte("[00:01.00]第一行\n[00:02.00]第二行\n"))
	if err != nil {
		t.Fatal(err)
	}
	return ly
}

func ctrlShiftI() tea.KeyPressMsg {
	return tea.KeyPressMsg{Code: 'i', Mod: tea.ModCtrl | tea.ModShift}
}

func ctrlShiftO() tea.KeyPressMsg {
	return tea.KeyPressMsg{Code: 'o', Mod: tea.ModCtrl | tea.ModShift}
}

func ctrlShiftP() tea.KeyPressMsg {
	return tea.KeyPressMsg{Code: 'p', Mod: tea.ModCtrl | tea.ModShift}
}

// TestCtrlShiftLyricKeyParsesUppercaseText 部分终端以大写 Text/Code 上报
// Ctrl+Shift+字母：按物理键位（Keystroke）识别，仍能匹配三个快捷键。
func TestCtrlShiftLyricKeyParsesUppercaseText(t *testing.T) {
	for _, key := range []tea.KeyPressMsg{
		{Code: 'i', Text: "I", Mod: tea.ModCtrl | tea.ModShift},
		{Code: 'I', Mod: tea.ModCtrl | tea.ModShift},
		{Code: 'i', BaseCode: 'i', Text: "I", Mod: tea.ModCtrl | tea.ModShift},
	} {
		if got := ctrlShiftLyricKey(key); got != "ctrl+shift+i" {
			t.Errorf("ctrlShiftLyricKey(%+v) = %q, want ctrl+shift+i", key, got)
		}
	}
}

func newLyricsActionModel(t *testing.T, f *lyricsActionFetcher) Model {
	t.Helper()
	m := newTestModel(t, newFakePlayer(), &fakeSearchAdapter{}, nil)
	m, _ = m.startPlay(testTrack("t1"))
	m.lyrics = f
	return m
}

// TestHomeCtrlShiftIRefreshesLyrics Ctrl+Shift+I：首页清除旧展示进入加载态，
// 调用 Refresher.Refresh；结果到达后应用歌词与新的 AI 标题。
func TestHomeCtrlShiftIRefreshesLyrics(t *testing.T) {
	f := &lyricsActionFetcher{result: lyrics.FetchResult{
		Lyrics: testHomeLyrics(t), Title: "新歌名", Artist: "新歌手",
	}}
	m := newLyricsActionModel(t, f)
	key := ctrlShiftI()
	if got := key.String(); got != "ctrl+shift+i" {
		t.Fatalf("key.String() = %q, want ctrl+shift+i", got)
	}
	m, cmd := update(m, key)
	if m.home.lyricsState != lyricsLoading {
		t.Fatalf("刷新发起后 state = %v, want lyricsLoading", m.home.lyricsState)
	}
	if _, refresh, _, _ := f.counts(); refresh != 0 {
		t.Fatalf("命令执行前 refresh 调用 = %d, want 0", refresh)
	}
	var res *lyricsResultMsg
	for _, msg := range execCmds(cmd) {
		if r, ok := msg.(lyricsResultMsg); ok {
			res = &r
		}
	}
	if res == nil {
		t.Fatal("Ctrl+Shift+I 未产生 lyricsResultMsg")
	}
	if _, refresh, _, _ := f.counts(); refresh != 1 {
		t.Errorf("refresh 调用 = %d, want 1", refresh)
	}
	if res.kind != lyricsRequestRefresh || res.seq == 0 {
		t.Errorf("结果消息 kind/seq = %v/%d, want Refresh/非零", res.kind, res.seq)
	}
	m, _ = update(m, *res)
	if m.home.lyricsState != lyricsSynced {
		t.Errorf("结果后 state = %v, want lyricsSynced", m.home.lyricsState)
	}
	if m.home.aiTitle != "新歌名" || m.home.aiArtist != "新歌手" {
		t.Errorf("AI 标题覆盖 = %q/%q, want 新歌名/新歌手", m.home.aiTitle, m.home.aiArtist)
	}
}

// TestHomeCtrlShiftOOpensModalAndFetchesManual Ctrl+Shift+O：弹窗预填当前
// 歌名/歌手，可编辑；Enter 后调用 ManualFetcher（不走 AI）并应用结果。
func TestHomeCtrlShiftOOpensModalAndFetchesManual(t *testing.T) {
	f := &lyricsActionFetcher{result: lyrics.FetchResult{Lyrics: testHomeLyrics(t)}}
	m := newLyricsActionModel(t, f)
	m, _ = update(m, ctrlShiftO())
	if m.lyricInput == nil {
		t.Fatal("Ctrl+Shift+O 未打开手动输入框")
	}
	view := m.View().Content
	if !strings.Contains(view, "手动获取歌词") || !strings.Contains(view, "歌手") || !strings.Contains(view, "歌名") {
		t.Errorf("弹窗视图缺少标题/输入栏:\n%s", view)
	}
	if got := m.lyricInput.artist.Value(); got != "测试歌手" {
		t.Errorf("预填歌手 = %q, want 测试歌手", got)
	}
	if got := m.lyricInput.title.Value(); got != "测试歌曲 t1" {
		t.Errorf("预填歌名 = %q, want 测试歌曲 t1", got)
	}
	// 初始焦点在歌手栏：追加文字；Tab 切到歌名栏继续编辑。
	m, _ = update(m, tea.KeyPressMsg{Text: "改"})
	if got := m.lyricInput.artist.Value(); got != "测试歌手改" {
		t.Fatalf("编辑歌手后 = %q, want 测试歌手改", got)
	}
	m, _ = update(m, tea.KeyPressMsg{Code: tea.KeyTab})
	m, _ = update(m, tea.KeyPressMsg{Text: "新"})
	if got := m.lyricInput.title.Value(); got != "测试歌曲 t1新" {
		t.Fatalf("编辑歌名后 = %q, want 测试歌曲 t1新", got)
	}
	m, cmd := update(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.lyricInput != nil {
		t.Fatal("Enter 提交后弹窗应关闭")
	}
	var res *lyricsResultMsg
	for _, msg := range execCmds(cmd) {
		if r, ok := msg.(lyricsResultMsg); ok {
			res = &r
		}
	}
	if res == nil {
		t.Fatal("手动提交未产生 lyricsResultMsg")
	}
	if _, _, manual, _ := f.counts(); manual != 1 {
		t.Errorf("manual 调用 = %d, want 1", manual)
	}
	if title, artist := f.manualArgs(); title != "测试歌曲 t1新" || artist != "测试歌手改" {
		t.Errorf("手动参数 = %q/%q, want 测试歌曲 t1新/测试歌手改", title, artist)
	}
	if res.kind != lyricsRequestManual || res.title != "测试歌曲 t1新" || res.artist != "测试歌手改" {
		t.Errorf("手动结果消息 = kind:%v title:%q artist:%q", res.kind, res.title, res.artist)
	}
	m, _ = update(m, *res)
	if m.home.lyricsState != lyricsSynced {
		t.Errorf("结果后 state = %v, want lyricsSynced", m.home.lyricsState)
	}
	if m.home.aiTitle != "测试歌曲 t1新" || m.home.aiArtist != "测试歌手改" {
		t.Errorf("手动标题覆盖 = %q/%q", m.home.aiTitle, m.home.aiArtist)
	}
}

// TestLyricQueryModalValidation Esc 取消不触发获取；空歌名 Enter 留在弹窗报错。
func TestLyricQueryModalValidation(t *testing.T) {
	f := &lyricsActionFetcher{}
	m := newLyricsActionModel(t, f)
	m, _ = update(m, ctrlShiftO())
	m, _ = update(m, tea.KeyPressMsg{Code: tea.KeyTab})
	// 清空歌名：逐字符退格。
	for len([]rune(m.lyricInput.title.Value())) > 0 {
		m, _ = update(m, tea.KeyPressMsg{Code: tea.KeyBackspace})
	}
	m, _ = update(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.lyricInput == nil || m.lyricInput.err == "" {
		t.Fatal("空歌名 Enter 应留在弹窗并显示错误")
	}
	m, _ = update(m, tea.KeyPressMsg{Code: tea.KeyEscape})
	if m.lyricInput != nil {
		t.Fatal("Esc 后弹窗应关闭")
	}
	if _, _, manual, _ := f.counts(); manual != 0 {
		t.Errorf("取消不应触发手动获取，manual = %d", manual)
	}
}

// TestHomeCtrlShiftPDeletesLyrics Ctrl+Shift+P：按当前展示键删除缓存、清空
// 歌词与 AI 标题覆盖，并提示成功。
func TestHomeCtrlShiftPDeletesLyrics(t *testing.T) {
	f := &lyricsActionFetcher{}
	m := newLyricsActionModel(t, f)
	m, _ = update(m, lyricsResultMsg{trackID: "t1", lyrics: testHomeLyrics(t), title: "AI歌名", artist: "AI歌手"})
	if m.home.aiTitle != "AI歌名" {
		t.Fatal("前置: 应已有 AI 标题覆盖")
	}
	m, _ = update(m, ctrlShiftP())
	if _, _, _, del := f.counts(); del != 1 {
		t.Errorf("DeleteCache 调用 = %d, want 1", del)
	}
	if title, artist := f.deleteArgs(); title != "AI歌名" || artist != "AI歌手" {
		t.Errorf("DeleteCache 参数 = %q/%q, want AI歌名/AI歌手", title, artist)
	}
	if m.home.lyricsState != lyricsNone || m.home.lyrics != nil {
		t.Errorf("删除后歌词状态 = %v/%v, want None/nil", m.home.lyricsState, m.home.lyrics)
	}
	if m.home.aiTitle != "" || m.home.aiArtist != "" {
		t.Errorf("删除后 AI 标题覆盖未清空: %q/%q", m.home.aiTitle, m.home.aiArtist)
	}
	if !strings.Contains(activeToastText(m), "已删除歌词缓存") {
		t.Errorf("删除后 toast = %q", activeToastText(m))
	}
}

// TestLyricActionKeysHomeOnly 三个快捷键仅在首页生效：队列页按下不触发操作。
func TestLyricActionKeysHomeOnly(t *testing.T) {
	f := &lyricsActionFetcher{}
	m := newLyricsActionModel(t, f)
	m = m.switchPage("2")
	for _, key := range []tea.KeyPressMsg{ctrlShiftI(), ctrlShiftO(), ctrlShiftP()} {
		m, _ = update(m, key)
	}
	if m.lyricInput != nil {
		t.Error("非首页不应打开手动输入框")
	}
	if _, refresh, manual, del := f.counts(); refresh != 0 || manual != 0 || del != 0 {
		t.Errorf("非首页不应触发操作: refresh=%d manual=%d delete=%d", refresh, manual, del)
	}
}

// TestLyricsStaleSeqDropped 过期代际的歌词结果丢弃，不覆盖正在加载的新请求。
func TestLyricsStaleSeqDropped(t *testing.T) {
	f := &lyricsActionFetcher{result: lyrics.FetchResult{Lyrics: testHomeLyrics(t), Title: "新歌名", Artist: "新歌手"}}
	m := newLyricsActionModel(t, f)
	m, _ = update(m, ctrlShiftI())
	stale := m.lyricsSeq - 1
	m, _ = update(m, lyricsResultMsg{trackID: "t1", seq: stale, kind: lyricsRequestRefresh, lyrics: testHomeLyrics(t), title: "旧歌名", artist: "旧歌手"})
	if m.home.lyricsState != lyricsLoading {
		t.Errorf("过期结果不应结束加载态: state = %v", m.home.lyricsState)
	}
	if m.home.aiTitle == "旧歌名" {
		t.Error("过期结果不应覆盖标题")
	}
	m, _ = update(m, lyricsResultMsg{trackID: "t1", seq: m.lyricsSeq, kind: lyricsRequestRefresh, lyrics: testHomeLyrics(t), title: "新歌名", artist: "新歌手"})
	if m.home.lyricsState != lyricsSynced || m.home.aiTitle != "新歌名" {
		t.Errorf("当前代际结果应生效: state=%v title=%q", m.home.lyricsState, m.home.aiTitle)
	}
}
