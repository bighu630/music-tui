package lyrics

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"music-tui/model"
)

// Fetcher 接口编译期断言：多源客户端可作默认歌词来源。
var _ Fetcher = (*MultiClient)(nil)

// newMultiTestEnv 组装带单台 lrclib mock 的多源客户端（测试用）。
func newMultiTestEnv(t *testing.T, lrclibHandler func(http.ResponseWriter, *http.Request)) *MultiClient {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(lrclibHandler))
	t.Cleanup(server.Close)
	return NewMultiClient(NewClientWithBaseURL(server.URL, testUA))
}

// TestMultiClientConcurrentSourceHit 开放源与 lrclib 并发：lrclib 请求被
// 挂起时，网易云命中应直接返回（顺序实现会阻塞到 lrclib 结束）。
func TestMultiClientConcurrentSourceHit(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()

	m := newMultiTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		<-release // lrclib 挂起，模拟慢请求
		w.WriteHeader(http.StatusNotFound)
	})
	netease := httptest.NewServer(http.HandlerFunc(neteaseHit))
	t.Cleanup(netease.Close)
	m.EnableCNSources(NewNeteaseClientWithBaseURL(netease.URL))

	type outcome struct {
		res FetchResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := m.Fetch(context.Background(), model.Track{Title: "病态", Artist: "薛之谦", Duration: 280.0})
		done <- outcome{res, err}
	}()

	select {
	case out := <-done:
		if out.err != nil {
			t.Fatalf("Fetch: %v", out.err)
		}
		if len(out.res.Lyrics.Lines) != 1 || out.res.Lyrics.Lines[0].Text != "这星球像一颗胚胎" {
			t.Errorf("应返回网易云歌词, got %+v", out.res.Lyrics.Lines)
		}
	case <-time.After(2 * time.Second):
		unblock()
		t.Fatal("Fetch 未与源代码并发：lrclib 挂起时被阻塞")
	}
}

// TestMultiClientPlainFallback 同步源全未命中 → 纯文本源兜底（Plain=true）。
func TestMultiClientPlainFallback(t *testing.T) {
	m := newMultiTestEnv(t, lrclibNotFound)
	neteaseEmpty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":200,"result":{"songs":[]}}`))
	}))
	t.Cleanup(neteaseEmpty.Close)
	m.EnableCNSources(NewNeteaseClientWithBaseURL(neteaseEmpty.URL))
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"lyrics":"第一行\n第二行\n"}`))
	}))
	t.Cleanup(plain.Close)
	m.EnablePlainSources(NewLyricsOvhClientWithBaseURL(plain.URL))

	res, err := m.Fetch(context.Background(), model.Track{Title: "病态", Artist: "薛之谦", Duration: 280.0})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if !res.Lyrics.Plain {
		t.Fatal("应为纯文本歌词（Plain=true）")
	}
	if len(res.Lyrics.Lines) != 2 || res.Lyrics.Lines[1].Text != "第二行" {
		t.Errorf("Lines = %+v", res.Lyrics.Lines)
	}
}

// TestMultiClientAllMiss 所有源未命中 → ErrNotFound。
func TestMultiClientAllMiss(t *testing.T) {
	m := newMultiTestEnv(t, lrclibNotFound)
	if _, err := m.Fetch(context.Background(), model.Track{Title: "x", Artist: "y", Duration: 100}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

// TestMultiClientLrclibErrorPassthrough lrclib 非 NotFound 错误且无源命中
// → 原样透传（诊断价值）。
func TestMultiClientLrclibErrorPassthrough(t *testing.T) {
	m := newMultiTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	})
	_, err := m.Fetch(context.Background(), model.Track{Title: "x", Artist: "y", Duration: 100})
	if err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want 非 NotFound 错误", err)
	}
}

// TestMultiClientSourceErrorContinues 单个源故障不影响其他源。
func TestMultiClientSourceErrorContinues(t *testing.T) {
	m := newMultiTestEnv(t, lrclibNotFound)
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(broken.Close)
	qq := httptest.NewServer(http.HandlerFunc(qqHit))
	t.Cleanup(qq.Close)
	m.EnableCNSources(NewNeteaseClientWithBaseURL(broken.URL), NewQQMusicClientWithBaseURL(qq.URL))

	res, err := m.Fetch(context.Background(), model.Track{Title: "病态", Artist: "薛之谦", Duration: 280.0})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(res.Lyrics.Lines) != 2 {
		t.Errorf("网易云故障后应命中 QQ: got %+v", res.Lyrics.Lines)
	}
}

// TestSourceQuery 开放源搜索词：剥离 YouTube 噪声后缀/括号内容。
func TestSourceQuery(t *testing.T) {
	cases := map[string]string{
		"周杰伦 - 晴天 (Official Music Video)": "周杰伦 - 晴天",
		"晴天 - Official MV":                "晴天",
		"晴天":                              "晴天",
		"":                                "",
	}
	for in, want := range cases {
		if got := sourceQuery(in); got != want {
			t.Errorf("sourceQuery(%q) = %q, want %q", in, got, want)
		}
	}
}

// fakeSyncedSource 是可控同步源（相关性/时长过滤单测用）。
type fakeSyncedSource struct {
	songs  []cnSong
	lyrics map[string]string
	calls  []string
}

func (f *fakeSyncedSource) Name() string { return "fake" }

func (f *fakeSyncedSource) Search(context.Context, string, string) ([]cnSong, error) {
	return f.songs, nil
}

func (f *fakeSyncedSource) Lyric(_ context.Context, id string) (*Lyrics, error) {
	f.calls = append(f.calls, id)
	text, ok := f.lyrics[id]
	if !ok {
		return nil, errors.New("no lyric")
	}
	return lrcFromText(text), nil
}

// TestFetchSyncedFromRejectsIrrelevantTitle 歌名不相关的候选必须丢弃：
// 实测 253s 中文歌《对手》在咪咕被搜成 257s 西语歌《Rival》，仅靠时长
// 过滤（±3s）会误配。
func TestFetchSyncedFromRejectsIrrelevantTitle(t *testing.T) {
	src := &fakeSyncedSource{
		songs: []cnSong{
			{ID: "rival", Title: "Rival", Artist: "Romeo Santos", Duration: 257},
			{ID: "duiyue", Title: "对月", Artist: "胡彦斌", Duration: 258.362},
		},
		lyrics: map[string]string{"rival": "[00:01.00]Rival", "duiyue": "[00:01.00]对月"},
	}
	ly := fetchSyncedFrom(context.Background(), src, "对手", "Anson Tan", 253.2, maxDurationDelta)
	if ly != nil {
		t.Fatalf("不相关候选不应命中: %+v", ly.Lines)
	}
	if len(src.calls) != 0 {
		t.Errorf("不相关候选不应请求歌词: %v", src.calls)
	}
}

// TestFetchSyncedFromArtistMismatchNeedsCloseDuration 歌名相同但歌手不符：
// 只有时长差 ≤3s 才接受（同名曲目/翻唱靠时长巧合误配的风险最高）。
func TestFetchSyncedFromArtistMismatchNeedsCloseDuration(t *testing.T) {
	far := &fakeSyncedSource{
		songs:  []cnSong{{ID: "far", Title: "对手", Artist: "强辩乐团", Duration: 260}},
		lyrics: map[string]string{"far": "[00:01.00]另一个对手"},
	}
	if ly := fetchSyncedFrom(context.Background(), far, "对手", "Anson Tan", 253.2, maxDurationDelta); ly != nil {
		t.Fatalf("歌手不符且时长差 >3s 不应命中: %+v", ly.Lines)
	}
	if len(far.calls) != 0 {
		t.Errorf("应跳过该候选，实际请求: %v", far.calls)
	}

	near := &fakeSyncedSource{
		songs:  []cnSong{{ID: "near", Title: "对手", Artist: "强辩乐团", Duration: 254}},
		lyrics: map[string]string{"near": "[00:01.00]时长接近"},
	}
	ly := fetchSyncedFrom(context.Background(), near, "对手", "Anson Tan", 253.2, maxDurationDelta)
	if ly == nil || len(ly.Lines) != 1 || ly.Lines[0].Text != "时长接近" {
		t.Fatalf("歌手不符但时长差 ≤3s 应接受: %+v", ly)
	}
}

// TestFetchSyncedFromUnknownDurationNeedsMatch 时长未知的候选（QQ 联想
// 接口形态）：歌名+歌手双匹配才接受，歌手不符丢弃。
func TestFetchSyncedFromUnknownDurationNeedsMatch(t *testing.T) {
	src := &fakeSyncedSource{
		songs: []cnSong{
			{ID: "other", Title: "对手", Artist: "别人", Duration: 0},
			{ID: "exact", Title: "对手 OPPONENT", Artist: "Anson Tan", Duration: 0},
		},
		lyrics: map[string]string{
			"other": "[00:01.00]别的歌手",
			"exact": "[00:01.00]双匹配命中",
		},
	}
	ly := fetchSyncedFrom(context.Background(), src, "对手", "Anson Tan", 253.2, maxDurationDelta)
	if ly == nil || ly.Lines[0].Text != "双匹配命中" {
		t.Fatalf("歌名+歌手双匹配的未知时长候选应接受: %+v", ly)
	}
	if len(src.calls) != 1 || src.calls[0] != "exact" {
		t.Errorf("应只请求双匹配候选, got %v", src.calls)
	}
}

// TestTitleArtistMatches 归一化相关性判定。
func TestTitleArtistMatches(t *testing.T) {
	if !titleMatches("对手 OPPONENT", "对手") {
		t.Error("候选歌名为查询子串应匹配")
	}
	if titleMatches("对手", "Rival") {
		t.Error("完全不同歌名不应匹配")
	}
	if titleMatches("爱", "爱情买卖") {
		t.Error("单字歌名不应被长歌名包含匹配")
	}
	if !artistMatches("Anson Tan - Balaena Quant (量化交易)", "Anson Tan") {
		t.Error("频道名包含歌手名应匹配")
	}
	if artistMatches("薛之謙", "薛之谦") {
		t.Error("繁简不同视为不匹配（需靠时长兜底）")
	}
}
