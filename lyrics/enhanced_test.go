package lyrics

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"music-tui/model"
)

// Fetcher 接口编译期断言：确定性客户端与增强客户端都可用作歌词来源。
var (
	_ Fetcher = (*Client)(nil)
	_ Fetcher = (*EnhancedClient)(nil)
)

// aiArtist 是本测试约定的 AI 清洗结果歌手（简化字）——mock 用它区分
// 「AI 严格重查」（artist=aiArtist）与「确定性兜底」（频道名/繁体）。
const aiArtist = "周杰伦"

// aiHitSong 是 AI 严格重查命中返回的歌词。
var aiHitSong = lrclibSong{
	TrackName: "晴天", ArtistName: aiArtist, Duration: 269.0,
	SyncedLyrics: "[00:01.00]故事的小黄花",
}

// newEnhancedTestEnv 组装 lrclib + OpenAI 双 mock 与增强客户端。
// lrclib 行为由 lrclibHandler 决定；aiHandler 为 nil 时不调用 AI。
func newEnhancedTestEnv(t *testing.T, lrclibHandler func(http.ResponseWriter, *http.Request), aiHandler func(http.ResponseWriter, *http.Request)) (*EnhancedClient, *int32, *int32) {
	t.Helper()
	var aiCalls, lrclibCalls int32
	lrclib := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&lrclibCalls, 1)
		if lrclibHandler != nil {
			lrclibHandler(w, r)
		}
	}))
	t.Cleanup(lrclib.Close)

	var ai *OpenAIClient
	if aiHandler != nil {
		aiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&aiCalls, 1)
			aiHandler(w, r)
		}))
		t.Cleanup(aiServer.Close)
		ai = NewOpenAIClientWithBaseURL("sk-test", "gpt-4o-mini", aiServer.URL)
	}

	c, err := NewEnhancedClient(NewClientWithBaseURL(lrclib.URL, testUA), ai, t.TempDir())
	if err != nil {
		t.Fatalf("NewEnhancedClient: %v", err)
	}
	return c, &aiCalls, &lrclibCalls
}

// lrclibNotFound 标准"无歌词" mock：get 404、search 空数组。
func lrclibNotFound(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/get" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	_ = json.NewEncoder(w).Encode([]lrclibSong{})
}

// isAIQuery 判断请求是否为 AI 严格重查（artist_name=aiArtist）。
func isAIQuery(r *http.Request) bool {
	return r.URL.Query().Get("artist_name") == aiArtist
}

// isDetQuery 判断请求是否为确定性兜底查询（非 AI 重查）。
func isDetQuery(r *http.Request) bool {
	return r.URL.Query().Get("artist_name") != aiArtist
}

// lrclibAIMatch 查询感知 mock：/api/get 仅对 AI 严格重查
// （artist_name=aiArtist）返回歌词并计数（aiGetCount 可为 nil），
// 其余 get 404、search 空——确定性兜底恒未命中，AI 重查按需命中。
func lrclibAIMatch(aiGetCount *int32) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/get" {
			if isAIQuery(r) {
				if aiGetCount != nil {
					atomic.AddInt32(aiGetCount, 1)
				}
				_ = json.NewEncoder(w).Encode(aiHitSong)
				return
			}
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode([]lrclibSong{})
	}
}

// aiRespond 输出固定识别结果的 AI mock（正确转义 JSON）。
func aiRespond(w http.ResponseWriter, r *http.Request, content string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"choices": []map[string]interface{}{
			{"message": map[string]string{"content": content}},
		},
	})
}

// aiOK 返回识别「晴天/周杰伦」的 AI mock。
func aiOK(w http.ResponseWriter, r *http.Request) {
	aiRespond(w, r, `{"is_song": true, "title": "晴天", "artist": "`+aiArtist+`"}`)
}

// cnAIArtist 中文源测试的 AI 清洗结果歌手（与 neteaseHit/qqHit mock 一致）。
const cnAIArtist = "薛之谦"

// cnAI 返回识别「病态/薛之谦」的 AI mock：中文源测试要求查询歌名/歌手与
// 源 mock 一致（fetchSyncedFrom 的相关性过滤会丢弃不相关候选）。
func cnAI(w http.ResponseWriter, r *http.Request) {
	aiRespond(w, r, `{"is_song": true, "title": "病态", "artist": "`+cnAIArtist+`"}`)
}

// ── AI 优先流程 ──────────────────────────────────────────────────

// TestEnhancedAIHitsWithoutDeterministic AI 识别成功 + 严格重查命中：
// 确定性路径完全不跑（lrclib 只收到 1 次 AI 重查请求）。
func TestEnhancedAIHitsWithoutDeterministic(t *testing.T) {
	c, aiCalls, lrclibCalls := newEnhancedTestEnv(t, lrclibAIMatch(nil), aiOK)
	res, err := c.Fetch(context.Background(), model.Track{Title: "【周杰倫】晴天 MV", Artist: "周杰倫官方頻道", Duration: 269.0})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if res.Lyrics == nil || len(res.Lyrics.Lines) != 1 || res.Lyrics.Lines[0].Text != "故事的小黄花" {
		t.Errorf("Lyrics = %+v", res.Lyrics)
	}
	if res.Lyrics.Source != LyricsSourceAI {
		t.Errorf("Source = %q, want %q", res.Lyrics.Source, LyricsSourceAI)
	}
	if res.Title != "晴天" || res.Artist != aiArtist {
		t.Errorf("Title/Artist = %q/%q", res.Title, res.Artist)
	}
	if *aiCalls != 1 {
		t.Errorf("AI 调用 %d 次, want 1", *aiCalls)
	}
	if *lrclibCalls != 1 {
		t.Errorf("lrclib 请求 %d 次, want 1（AI 优先：确定性路径不跑）", *lrclibCalls)
	}
}

// TestEnhancedNoAIStillDegrades AI 未配置（nil）：行为与纯确定性客户端
// 一致——未命中返回 ErrNotFound。
func TestEnhancedNoAIStillDegrades(t *testing.T) {
	c, aiCalls, _ := newEnhancedTestEnv(t, lrclibNotFound, nil)
	_, err := c.Fetch(context.Background(), model.Track{Title: "晴天", Artist: "周杰倫", Duration: 269.0})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	if *aiCalls != 0 {
		t.Errorf("AI 调用 %d 次, want 0", *aiCalls)
	}
}

// TestEnhancedStrictMissFallsBackToDeterministic AI 严格重查未命中
// （>3s 候选）→ 确定性兜底（多候选，同样 ±3s）命中：返回兜底歌词，
// 展示信息仍用 AI 清洗标题。
func TestEnhancedStrictMissFallsBackToDeterministic(t *testing.T) {
	var aiGets, detGets int32
	c, _, _ := newEnhancedTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/get" {
			if isAIQuery(r) {
				atomic.AddInt32(&aiGets, 1)
				w.WriteHeader(http.StatusNotFound) // AI 严格重查 get 未命中
				return
			}
			atomic.AddInt32(&detGets, 1)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if isAIQuery(r) {
			// AI 严格重查 search：全部差距 >3s → 未命中
			_ = json.NewEncoder(w).Encode([]lrclibSong{
				{TrackName: "晴天", ArtistName: aiArtist, Duration: 275.0, SyncedLyrics: "[00:01.00]现场版"},
			})
			return
		}
		// 确定性兜底 search：差距 1s ≤3s → 命中
		_ = json.NewEncoder(w).Encode([]lrclibSong{
			{TrackName: "晴天", ArtistName: "周杰倫", Duration: 270.0, SyncedLyrics: "[00:01.00]确定性兜底"},
		})
	}, aiOK)

	res, err := c.Fetch(context.Background(), model.Track{Title: "晴天", Artist: "周杰倫", Duration: 269.0})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(res.Lyrics.Lines) != 1 || res.Lyrics.Lines[0].Text != "确定性兜底" {
		t.Errorf("应返回确定性兜底歌词, got %+v", res.Lyrics.Lines)
	}
	if res.Title != "晴天" || res.Artist != aiArtist {
		t.Errorf("兜底路径也应携带 AI 展示信息: %q/%q", res.Title, res.Artist)
	}
	if res.Lyrics.Source != LyricsSourceAI {
		t.Errorf("兜底结果 Source = %q, want ai（AI 参与识别）", res.Lyrics.Source)
	}
	if aiGets != 1 || detGets != 1 {
		t.Errorf("aiGets=%d detGets=%d, want 各 1（先严格后兜底）", aiGets, detGets)
	}
}

// TestEnhancedStrictAndDetBothMiss 严格重查与确定性兜底都未命中 →
// ErrNotFound（不返回差距大的歌词）。
func TestEnhancedStrictAndDetBothMiss(t *testing.T) {
	c, _, _ := newEnhancedTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/get" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode([]lrclibSong{})
	}, aiOK)
	_, err := c.Fetch(context.Background(), model.Track{Title: "晴天", Artist: "周杰倫", Duration: 269.0})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

// TestEnhancedNotSongFallsBackToDeterministic AI 判定非歌曲 → 确定性
// 兜底；负缓存生效（不重复调 AI）。
func TestEnhancedNotSongFallsBackToDeterministic(t *testing.T) {
	var detHit atomic.Bool
	c, aiCalls, _ := newEnhancedTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/get" {
			if isDetQuery(r) {
				detHit.Store(true)
				_ = json.NewEncoder(w).Encode(lrclibSong{
					TrackName: "城市漫步", ArtistName: "C", Duration: 600.0,
					SyncedLyrics: "[00:01.00]Vlog 配乐",
				})
				return
			}
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode([]lrclibSong{})
	}, func(w http.ResponseWriter, r *http.Request) {
		aiRespond(w, r, `{"is_song": false}`)
	})
	track := model.Track{Title: "城市漫步 Vlog", Artist: "C", Duration: 600.0}
	res, err := c.Fetch(context.Background(), track)
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if !detHit.Load() {
		t.Error("非歌曲应走确定性兜底")
	}
	if len(res.Lyrics.Lines) != 1 {
		t.Errorf("兜底歌词 = %+v", res.Lyrics.Lines)
	}
	if res.Title != "" || res.Lyrics.Source != "" {
		t.Errorf("纯确定性兜底不应携带 AI 信息: %q/%q", res.Title, res.Lyrics.Source)
	}
	// 负缓存：二次播放不调 AI
	if _, err := c.Fetch(context.Background(), track); err != nil {
		t.Fatalf("二次 Fetch: %v", err)
	}
	if *aiCalls != 1 {
		t.Errorf("AI 调用 %d 次, want 1（负缓存应生效）", *aiCalls)
	}
}

// TestEnhancedAIFailureFallsBackToDeterministic AI 调用失败（降级）→
// 确定性兜底；失败不缓存（下次仍尝试 AI）。
func TestEnhancedAIFailureFallsBackToDeterministic(t *testing.T) {
	fail := &atomic.Bool{}
	fail.Store(true)
	var aiCalls *int32
	var c *EnhancedClient
	c, aiCalls, _ = newEnhancedTestEnv(t, lrclibAIMatch(nil), func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		aiOK(w, r)
	})
	track := model.Track{Title: "晴天", Artist: "周杰倫", Duration: 269.0}
	if _, err := c.Fetch(context.Background(), track); !errors.Is(err, ErrNotFound) {
		t.Fatalf("AI 失败 + 确定性未命中: err = %v, want ErrNotFound", err)
	}
	if *aiCalls != 2 {
		t.Errorf("AI 调用 %d 次, want 2（瞬时错误重试一次）", *aiCalls)
	}
	fail.Store(false)
	if _, err := c.Fetch(context.Background(), track); err != nil {
		t.Fatalf("AI 恢复后 Fetch: %v", err)
	}
	if *aiCalls != 3 {
		t.Errorf("失败被错误缓存：AI 调用 %d 次, want 3", *aiCalls)
	}
}

// TestEnhancedStrictErrorPassthrough AI 严格重查遇到服务端错误：5xx
// 仅同 URL 退避重试一次后原样透传（不兜底其他源——服务端故障兜底只会
// 再撞一次）。
func TestEnhancedStrictErrorPassthrough(t *testing.T) {
	c, aiCalls, lrclibCalls := newEnhancedTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "0") // 免缺省 1s 退避，加速测试
		w.WriteHeader(http.StatusInternalServerError)
	}, aiOK)
	_, err := c.Fetch(context.Background(), model.Track{Title: "晴天", Artist: "周杰倫", Duration: 269.0})
	if err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want 非 NotFound 原样透传", err)
	}
	if *aiCalls != 1 {
		t.Errorf("AI 调用 %d 次, want 1", *aiCalls)
	}
	if *lrclibCalls != 2 {
		t.Errorf("lrclib 请求 %d 次, want 2（500 仅同 URL 退避重试一次；严格查询错误不兜底）", *lrclibCalls)
	}
}

// TestEnhancedAICachesAvoidRepeatRequests 第二次播放（同标题不同 track
// ID）：AI 结果缓存 + 歌词缓存命中，既不调用 AI 也不请求 lrclib。
func TestEnhancedAICachesAvoidRepeatRequests(t *testing.T) {
	var aiGetCount int32
	c, aiCalls, _ := newEnhancedTestEnv(t, lrclibAIMatch(&aiGetCount), aiOK)
	track1 := model.Track{Title: "【周杰倫】晴天 MV", Artist: "周杰倫官方頻道", Duration: 269.0, ID: "aaa"}
	track2 := model.Track{Title: "【周杰倫】晴天 MV", Artist: "周杰倫官方頻道", Duration: 269.0, ID: "bbb"}

	if _, err := c.Fetch(context.Background(), track1); err != nil {
		t.Fatalf("首次 Fetch: %v", err)
	}
	if _, err := c.Fetch(context.Background(), track2); err != nil {
		t.Fatalf("二次 Fetch: %v", err)
	}
	if *aiCalls != 1 {
		t.Errorf("AI 调用 %d 次, want 1（AI 结果缓存应命中）", *aiCalls)
	}
	if aiGetCount != 1 {
		t.Errorf("AI 重查 %d 次, want 1（歌词缓存应命中，不再请求）", aiGetCount)
	}
}

// TestEnhancedAICacheHitStillQueriesLrclib AI 结果缓存命中（无歌词
// 缓存）：跳过 AI，但严格重查 + 确定性兜底仍发生。
func TestEnhancedAICacheHitStillQueriesLrclib(t *testing.T) {
	aiSearches := int32(0)
	c, aiCalls, _ := newEnhancedTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/get" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if isAIQuery(r) {
			atomic.AddInt32(&aiSearches, 1)
		}
		_ = json.NewEncoder(w).Encode([]lrclibSong{})
	}, aiOK)
	track := model.Track{Title: "晴天", Artist: "周杰倫", Duration: 269.0}
	for i := 0; i < 2; i++ {
		if _, err := c.Fetch(context.Background(), track); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Fetch %d: %v, want ErrNotFound", i, err)
		}
	}
	if *aiCalls != 1 {
		t.Errorf("AI 调用 %d 次, want 1（AI 结果缓存命中，不再调 AI）", *aiCalls)
	}
	if aiSearches != 2 {
		t.Errorf("AI 严格重查 search %d 次, want 2（无歌词缓存时每次仍重查）", aiSearches)
	}
}

// TestEnhancedNullTitleFallsBackToDeterministic AI 识别成功但空标题：
// 不拿空标题查询，走确定性兜底（结果被负缓存，不重复调 AI）。
func TestEnhancedNullTitleFallsBackToDeterministic(t *testing.T) {
	c, aiCalls, _ := newEnhancedTestEnv(t, lrclibNotFound, func(w http.ResponseWriter, r *http.Request) {
		aiRespond(w, r, `{"is_song": true, "title": ""}`)
	})
	track := model.Track{Title: "???", Artist: "?", Duration: 100.0}
	if _, err := c.Fetch(context.Background(), track); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	if _, err := c.Fetch(context.Background(), track); !errors.Is(err, ErrNotFound) {
		t.Fatalf("二次 err = %v, want ErrNotFound", err)
	}
	if *aiCalls != 1 {
		t.Errorf("AI 调用 %d 次, want 1（空标题结果负缓存，不再调 AI）", *aiCalls)
	}
}

// TestEnhancedLRCCachePersistsAcrossRestart 歌词缓存落盘：重建客户端后
// （模拟重启）AI 结果与歌词都从磁盘命中，不再调用 AI、不再请求 lrclib。
func TestEnhancedLRCCachePersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	var aiGetCount int32
	lrclib := httptest.NewServer(http.HandlerFunc(lrclibAIMatch(&aiGetCount)))
	defer lrclib.Close()
	aiCalls := int32(0)
	aiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		aiCalls++
		if aiCalls > 1 {
			t.Error("重启后不应再调用 AI")
		}
		aiOK(w, r)
	}))
	defer aiServer.Close()

	track := model.Track{Title: "【周杰倫】晴天 MV", Artist: "周杰倫官方頻道", Duration: 269.0}
	c1, err := NewEnhancedClient(
		NewClientWithBaseURL(lrclib.URL, testUA),
		NewOpenAIClientWithBaseURL("sk-test", "", aiServer.URL),
		dir,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c1.Fetch(context.Background(), track); err != nil {
		t.Fatalf("首次 Fetch: %v", err)
	}

	c2, err := NewEnhancedClient(
		NewClientWithBaseURL(lrclib.URL, testUA),
		NewOpenAIClientWithBaseURL("sk-test", "", aiServer.URL),
		dir,
	)
	if err != nil {
		t.Fatal(err)
	}
	res, err := c2.Fetch(context.Background(), track)
	if err != nil {
		t.Fatalf("重启后 Fetch: %v", err)
	}
	if len(res.Lyrics.Lines) != 1 || res.Lyrics.Lines[0].Text != "故事的小黄花" {
		t.Errorf("重启后歌词 = %+v", res.Lyrics.Lines)
	}
	if aiGetCount != 1 {
		t.Errorf("AI 重查 %d 次, want 1（重启后歌词缓存命中，不再请求）", aiGetCount)
	}
}

// TestEnhancedConcurrentSameTrackSingleFlight 并发播放同一标题：AI 只
// 调用一次（single-flight），等待者复用执行者结果。
func TestEnhancedConcurrentSameTrackSingleFlight(t *testing.T) {
	var aiCalls int32
	aiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&aiCalls, 1)
		time.Sleep(200 * time.Millisecond) // 拉长识别窗口，让并发请求重叠
		aiOK(w, r)
	}))
	defer aiServer.Close()
	lrclib := httptest.NewServer(http.HandlerFunc(lrclibAIMatch(nil)))
	defer lrclib.Close()

	c, err := NewEnhancedClient(
		NewClientWithBaseURL(lrclib.URL, testUA),
		NewOpenAIClientWithBaseURL("sk-test", "", aiServer.URL),
		t.TempDir(),
	)
	if err != nil {
		t.Fatal(err)
	}
	track := model.Track{Title: "【周杰倫】晴天 MV", Artist: "周杰倫官方頻道", Duration: 269.0}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	const n = 4
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = c.Fetch(ctx, track)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("并发 Fetch %d: %v", i, err)
		}
	}
	if aiCalls != 1 {
		t.Errorf("AI 调用 %d 次, want 1（single-flight 应合并并发识别）", aiCalls)
	}
}

// TestEnhancedAIResultCarriesCleanTitle AI 命中：FetchResult 携带清洗后
// 歌名/歌手（live 路径），展示层可覆盖原始 YouTube 标题。
func TestEnhancedAIResultCarriesCleanTitle(t *testing.T) {
	c, _, _ := newEnhancedTestEnv(t, lrclibAIMatch(nil), aiOK)
	res, err := c.Fetch(context.Background(), model.Track{Title: "【周杰倫】晴天 MV", Artist: "周杰倫官方頻道", Duration: 269.0})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if res.Title != "晴天" || res.Artist != aiArtist {
		t.Errorf("Title/Artist = %q/%q, want 晴天/%s", res.Title, res.Artist, aiArtist)
	}
	if res.Lyrics == nil || len(res.Lyrics.Lines) != 1 {
		t.Errorf("Lyrics = %+v", res.Lyrics)
	}
}

// TestEnhancedAIResultCarriesCleanTitleFromCache 双缓存命中路径同样
// 携带 AI 标题。
func TestEnhancedAIResultCarriesCleanTitleFromCache(t *testing.T) {
	c, _, _ := newEnhancedTestEnv(t, lrclibAIMatch(nil), aiOK)
	track := model.Track{Title: "【周杰倫】晴天 MV", Artist: "周杰倫官方頻道", Duration: 269.0}
	first, err := c.Fetch(context.Background(), track)
	if err != nil {
		t.Fatalf("首次 Fetch: %v", err)
	}
	second, err := c.Fetch(context.Background(), track)
	if err != nil {
		t.Fatalf("二次 Fetch: %v", err)
	}
	for i, res := range []FetchResult{first, second} {
		if res.Title != "晴天" || res.Artist != aiArtist {
			t.Errorf("第 %d 次 Title/Artist = %q/%q, want 晴天/%s", i+1, res.Title, res.Artist, aiArtist)
		}
	}
}

// TestEnhancedPlainOnlyRejected 纯文本（无时间轴）歌词：严格重查与
// 确定性兜底都拒绝（sync-only 规则约束全链路）。
func TestEnhancedPlainOnlyRejected(t *testing.T) {
	c, _, _ := newEnhancedTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/get" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode([]lrclibSong{
			{TrackName: "晴天", ArtistName: "周杰伦", Duration: 269.0,
				PlainLyrics: "故事的小黄花"},
		})
	}, aiOK)
	_, err := c.Fetch(context.Background(), model.Track{Title: "晴天", Artist: "周杰倫", Duration: 269.0})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound（纯文本歌词必须拒绝）", err)
	}
}

// TestEnhancedFailurePathsCarryNoTitle AI 失败/非歌曲路径的兜底结果
// 不携带 AI 标题（契约：只有 AI 识别成功才填充）。
func TestEnhancedFailurePathsCarryNoTitle(t *testing.T) {
	c, _, _ := newEnhancedTestEnv(t, lrclibNotFound, func(w http.ResponseWriter, r *http.Request) {
		aiRespond(w, r, `{"is_song": false}`)
	})
	res, err := c.Fetch(context.Background(), model.Track{Title: "城市漫步 Vlog", Artist: "C", Duration: 600})
	if !errors.Is(err, ErrNotFound) || res.Title != "" || res.Artist != "" {
		t.Errorf("非歌曲路径 = %+v, %v, want ErrNotFound 且 Title/Artist 空", res, err)
	}

	c2, _, _ := newEnhancedTestEnv(t, lrclibNotFound, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	res, err = c2.Fetch(context.Background(), model.Track{Title: "晴天", Artist: "A", Duration: 269})
	if !errors.Is(err, ErrNotFound) || res.Title != "" {
		t.Errorf("AI 失败路径 = %+v, %v, want ErrNotFound 且 Title 空", res, err)
	}
}

// TestEnhancedAIBudgetLeavesRoomForFallback AI 识别有独立子预算：
// AI 超时后确定性兜底仍有剩余预算可跑（不被总预算饿死）。
func TestEnhancedAIBudgetLeavesRoomForFallback(t *testing.T) {
	old := aiIdentifyBudget
	aiIdentifyBudget = 200 * time.Millisecond
	defer func() { aiIdentifyBudget = old }()

	detHit := make(chan struct{}, 1)
	c, _, _ := newEnhancedTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/get" && isDetQuery(r) {
			detHit <- struct{}{}
			_ = json.NewEncoder(w).Encode(lrclibSong{
				TrackName: "晴天", ArtistName: "周杰倫", Duration: 269.0,
				SyncedLyrics: "[00:01.00]确定性兜底",
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(500 * time.Millisecond) // 超过 AI 子预算：识别被掐断
		aiOK(w, r)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := c.Fetch(ctx, model.Track{Title: "晴天", Artist: "周杰倫", Duration: 269.0})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	select {
	case <-detHit:
		// AI 超时后确定性兜底确实执行了
	default:
		t.Error("AI 子预算超时后确定性兜底未执行（预算被 AI 吃光？）")
	}
	if len(res.Lyrics.Lines) != 1 || res.Lyrics.Lines[0].Text != "确定性兜底" {
		t.Errorf("Lyrics = %+v, want 确定性兜底结果", res.Lyrics.Lines)
	}
}

// TestEnhancedDetFallbackCachedForNextPlay 确定性兜底命中后以 AI 键写入
// 歌词缓存：二次播放（AI 缓存命中）零网络请求。
func TestEnhancedDetFallbackCachedForNextPlay(t *testing.T) {
	var lrclibCalls *int32
	var aiCalls *int32
	var c *EnhancedClient
	c, aiCalls, lrclibCalls = newEnhancedTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/get" {
			if isAIQuery(r) {
				w.WriteHeader(http.StatusNotFound) // 严格重查 get 未命中
				return
			}
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if isAIQuery(r) {
			// 严格 search：>3s 候选 → 未命中
			_ = json.NewEncoder(w).Encode([]lrclibSong{
				{TrackName: "晴天", ArtistName: aiArtist, Duration: 275.0, SyncedLyrics: "[00:01.00]现场版"},
			})
			return
		}
		// 确定性兜底 search：命中
		_ = json.NewEncoder(w).Encode([]lrclibSong{
			{TrackName: "晴天", ArtistName: "周杰倫", Duration: 270.0, SyncedLyrics: "[00:01.00]兜底"},
		})
	}, aiOK)
	track := model.Track{Title: "晴天", Artist: "周杰倫", Duration: 269.0}
	if _, err := c.Fetch(context.Background(), track); err != nil {
		t.Fatalf("首次 Fetch: %v", err)
	}
	first := *lrclibCalls
	if _, err := c.Fetch(context.Background(), track); err != nil {
		t.Fatalf("二次 Fetch: %v", err)
	}
	if *aiCalls != 1 {
		t.Errorf("AI 调用 %d 次, want 1", *aiCalls)
	}
	if *lrclibCalls != first {
		t.Errorf("lrclib 请求 %d → %d, want 不变（兜底结果已以 AI 键缓存）", first, *lrclibCalls)
	}
}

// TestEnhancedErrorPassthroughState AI 严格重查 500 透传后：AI 结果已
// 缓存，二次播放不重调 AI（只重试 lrclib）。
func TestEnhancedErrorPassthroughState(t *testing.T) {
	c, aiCalls, _ := newEnhancedTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}, aiOK)
	track := model.Track{Title: "晴天", Artist: "周杰倫", Duration: 269.0}
	for i := 0; i < 2; i++ {
		if _, err := c.Fetch(context.Background(), track); err == nil || errors.Is(err, ErrNotFound) {
			t.Fatalf("Fetch %d: err = %v, want 非 NotFound 透传", i, err)
		}
	}
	if *aiCalls != 1 {
		t.Errorf("AI 调用 %d 次, want 1（识别成功后不重复调用）", *aiCalls)
	}
}

// TestEnhancedNoAIPassesThroughNonNotFound 无 AI 配置：lrclib 服务端
// 错误原样透传（与纯确定性客户端逐字节一致，零回归保证）。
func TestEnhancedNoAIPassesThroughNonNotFound(t *testing.T) {
	c, _, _ := newEnhancedTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}, nil)
	_, err := c.Fetch(context.Background(), model.Track{Title: "晴天", Artist: "周杰倫", Duration: 269.0})
	if err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want 非 NotFound 原样透传", err)
	}
}

// ── 中文歌词源链（网易云 → QQ → lrclib 严格 → 确定性兜底）─────────

// newCNEnv 组装含网易云/QQ mock 的增强客户端；netease/qq 为 nil 时不启用
// 对应源；返回 lrclib 请求计数（供顺序断言）。
func newCNEnv(t *testing.T, neteaseHandler, qqHandler func(http.ResponseWriter, *http.Request)) (*EnhancedClient, *int32) {
	t.Helper()
	var neteaseURL, qqURL string
	if neteaseHandler != nil {
		s := httptest.NewServer(http.HandlerFunc(neteaseHandler))
		t.Cleanup(s.Close)
		neteaseURL = s.URL
	}
	if qqHandler != nil {
		s := httptest.NewServer(http.HandlerFunc(qqHandler))
		t.Cleanup(s.Close)
		qqURL = s.URL
	}
	c, _, lrclibCalls := newEnhancedTestEnv(t, lrclibNotFound, cnAI)
	if neteaseURL != "" {
		c.EnableCNSources(NewNeteaseClientWithBaseURL(neteaseURL))
	}
	if qqURL != "" {
		c.EnableCNSources(NewQQMusicClientWithBaseURL(qqURL))
	}
	return c, lrclibCalls
}

// neteaseHit 返回网易云命中 mock（search 返回 280s 病态 + lyric 返回 LRC）。
func neteaseHit(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/api/search/get":
		_, _ = w.Write([]byte(`{"code":200,"result":{"songs":[
			{"id":1374056687,"name":"病态","artists":[{"name":"薛之谦"}],"duration":280000}]}}`))
	case "/api/song/lyric":
		_, _ = w.Write([]byte(`{"code":200,"lrc":{"lyric":"[00:31.032]这星球像一颗胚胎\n"}}`))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// qqHit 返回 QQ 音乐命中 mock（联想接口无时长 → Duration=0，靠歌名+歌手
// 双匹配被接受）。
func qqHit(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/splcloud/fcgi-bin/smartbox_new.fcg":
		_, _ = w.Write([]byte(`{"code":0,"data":{"song":{"itemlist":[
			{"mid":"001HKVU52wokMA","name":"病态","singer":"薛之谦"}]}}}`))
	case "/lyric/fcgi-bin/fcg_query_lyric_new.fcg":
		_, _ = w.Write([]byte(`{"code":0,"lyric":"[00:00.00]病态 - 薛之谦\n[00:33.99]这星球像一颗胚胎\n"}`))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// TestEnhancedCNSourceHit 开放同步源与 lrclib 严格重查并发竞争：网易云
// 命中即返回网易云歌词（QQ 未启用）。lrclib 同时被请求（并发语义，
// 不再要求零请求）。
func TestEnhancedCNSourceHit(t *testing.T) {
	c, _ := newCNEnv(t, neteaseHit, nil)
	res, err := c.Fetch(context.Background(), model.Track{Title: "病态", Artist: "薛之謙 JokerXue", Duration: 280.0})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(res.Lyrics.Lines) != 1 || res.Lyrics.Lines[0].Text != "这星球像一颗胚胎" {
		t.Errorf("应返回网易云歌词, got %+v", res.Lyrics.Lines)
	}
	if res.Lyrics.Source != LyricsSourceAI || res.Title != "病态" {
		t.Errorf("Source/Title = %q/%q, want ai/病态（AI mock 固定值）", res.Lyrics.Source, res.Title)
	}
}

// TestEnhancedCNFallsToQQ 网易云未命中（空结果）→ QQ 命中（并发竞争，
// lrclib 同时被请求）。
func TestEnhancedCNFallsToQQ(t *testing.T) {
	neteaseEmpty := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/search/get" {
			_, _ = w.Write([]byte(`{"code":200,"result":{"songs":[]}}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}
	c, _ := newCNEnv(t, neteaseEmpty, qqHit)
	res, err := c.Fetch(context.Background(), model.Track{Title: "病态", Artist: "薛之謙 JokerXue", Duration: 280.0})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(res.Lyrics.Lines) != 2 || res.Lyrics.Lines[1].Text != "这星球像一颗胚胎" {
		t.Errorf("应返回 QQ 歌词, got %+v", res.Lyrics.Lines)
	}
}

// TestEnhancedCNTimeRule 网易云候选全部时长差 >3s → 跳过 → QQ 命中
// （时长规则同样约束中文源，宁缺毋滥）。
func TestEnhancedCNTimeRule(t *testing.T) {
	neteaseWrongDur := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/search/get" {
			_, _ = w.Write([]byte(`{"code":200,"result":{"songs":[
				{"id":999,"name":"病态","artists":[{"name":"薛之谦"}],"duration":300000},
				{"id":998,"name":"病态","artists":[{"name":"薛之谦"}],"duration":284000}]}}`)) // Δ=20s/4s
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}
	c, _ := newCNEnv(t, neteaseWrongDur, qqHit)
	res, err := c.Fetch(context.Background(), model.Track{Title: "病态", Artist: "薛之謙 JokerXue", Duration: 280.0})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(res.Lyrics.Lines) != 2 {
		t.Errorf("时长差 20s 的网易云候选应被跳过，走 QQ: got %+v", res.Lyrics.Lines)
	}
}

// TestEnhancedCNErrorContinues 网易云服务端错误 → 继续 QQ。
func TestEnhancedCNErrorContinues(t *testing.T) {
	neteaseErr := func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}
	c, _ := newCNEnv(t, neteaseErr, qqHit)
	res, err := c.Fetch(context.Background(), model.Track{Title: "病态", Artist: "薛之謙 JokerXue", Duration: 280.0})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(res.Lyrics.Lines) != 2 {
		t.Errorf("网易云错误应继续走 QQ: got %+v", res.Lyrics.Lines)
	}
}

// TestEnhancedCNAllMissFallsBackToDeterministic 两个中文源都未命中 →
// lrclib 严格重查 + 确定性兜底（lrclib 原始标题，统一 ±3s）。
func TestEnhancedCNAllMissFallsBackToDeterministic(t *testing.T) {
	empty := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":200,"result":{"songs":[]}}`))
	}
	var lrclibCalls, strictCalls int32
	detHit := false
	c, _ := newCNEnv(t, empty, empty)
	// 确定性兜底：换 lrclib mock 让确定性命中。lrclibCalls 计全部 lrclib
	// 请求（严格重查 + 确定性兜底），strictCalls 单独计 AI 严格重查请求。
	detServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&lrclibCalls, 1)
		if r.URL.Query().Get("artist_name") == cnAIArtist {
			atomic.AddInt32(&strictCalls, 1)
		}
		if r.URL.Path == "/api/get" {
			if isDetQuery(r) {
				detHit = true
				_ = json.NewEncoder(w).Encode(lrclibSong{TrackName: "病态", ArtistName: "薛之謙", Duration: 279.0, SyncedLyrics: "[00:01.00]确定性兜底"})
				return
			}
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode([]lrclibSong{})
	}))
	defer detServer.Close()
	c.inner.lrclib = NewClientWithBaseURL(detServer.URL, testUA)
	res, err := c.Fetch(context.Background(), model.Track{Title: "病态", Artist: "薛之謙 JokerXue", Duration: 280.0})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if strictCalls == 0 {
		t.Error("中文源全未命中后 lrclib 严格重查应发生")
	}
	if !detHit {
		t.Error("中文源全未命中应走确定性兜底")
	}
	if len(res.Lyrics.Lines) != 1 || res.Lyrics.Lines[0].Text != "确定性兜底" {
		t.Errorf("got %+v", res.Lyrics.Lines)
	}
}

// TestEnhancedCNCached 网易云命中入 LRC 缓存：二次播放零网络。
func TestEnhancedCNCached(t *testing.T) {
	neteaseCalls := 0
	netease := func(w http.ResponseWriter, r *http.Request) {
		neteaseCalls++
		neteaseHit(w, r)
	}
	c, _ := newCNEnv(t, netease, nil)
	track := model.Track{Title: "病态", Artist: "薛之謙 JokerXue", Duration: 280.0}
	if _, err := c.Fetch(context.Background(), track); err != nil {
		t.Fatalf("首次 Fetch: %v", err)
	}
	first := neteaseCalls
	if _, err := c.Fetch(context.Background(), track); err != nil {
		t.Fatalf("二次 Fetch: %v", err)
	}
	if neteaseCalls != first {
		t.Errorf("网易云请求 %d → %d, want 不变（歌词缓存命中）", first, neteaseCalls)
	}
}

// TestEnhancedCNPlainRejected 中文源返回纯文本歌词 → 视为未命中
// （sync-only 规则约束所有源）。
func TestEnhancedCNPlainRejected(t *testing.T) {
	neteasePlain := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/search/get":
			_, _ = w.Write([]byte(`{"code":200,"result":{"songs":[
				{"id":1,"name":"病态","artists":[{"name":"薛之谦"}],"duration":280000}]}}`))
		case "/api/song/lyric":
			_, _ = w.Write([]byte(`{"code":200,"lrc":{"lyric":"这星球像一颗胚胎\n没有时间轴\n"}}`))
		}
	}
	c, _ := newCNEnv(t, neteasePlain, qqHit)
	res, err := c.Fetch(context.Background(), model.Track{Title: "病态", Artist: "薛之謙 JokerXue", Duration: 280.0})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(res.Lyrics.Lines) != 2 {
		t.Errorf("网易云纯文本应被拒，走 QQ: got %+v", res.Lyrics.Lines)
	}
}

// TestEnhancedCNUnknownDurationNeedsMatch 候选时长未知（duration==0）：
// 只有歌名+歌手双匹配才接受（QQ 联想接口无时长），歌手不符则跳过。
func TestEnhancedCNUnknownDurationNeedsMatch(t *testing.T) {
	neteaseNoDur := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/search/get" {
			_, _ = w.Write([]byte(`{"code":200,"result":{"songs":[
				{"id":1,"name":"病态","artists":[{"name":"别的歌手"}],"duration":0}]}}`))
			return
		}
		if r.URL.Path == "/api/song/lyric" {
			// 歌手不符的未知时长候选被放行会取到这份歌词（测试应失败）
			_, _ = w.Write([]byte(`{"code":200,"lrc":{"lyric":"[00:01.00]时长未知的歌"}}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}
	c, _ := newCNEnv(t, neteaseNoDur, qqHit)
	res, err := c.Fetch(context.Background(), model.Track{Title: "病态", Artist: "薛之謙", Duration: 280.0})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(res.Lyrics.Lines) != 2 || res.Lyrics.Lines[1].Text != "这星球像一颗胚胎" {
		t.Errorf("歌手不符的未知时长候选应跳过（走 QQ 命中）: got %+v", res.Lyrics.Lines)
	}
}

// TestEnhancedCNUnknownDurationArtistMatch 时长未知但歌名+歌手双匹配
// （QQ 联想接口形态）→ 接受。
func TestEnhancedCNUnknownDurationArtistMatch(t *testing.T) {
	neteaseNoDur := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/search/get" {
			_, _ = w.Write([]byte(`{"code":200,"result":{"songs":[
				{"id":1,"name":"病态","artists":[{"name":"薛之谦"}],"duration":0}]}}`))
			return
		}
		if r.URL.Path == "/api/song/lyric" {
			_, _ = w.Write([]byte(`{"code":200,"lrc":{"lyric":"[00:01.00]时长未知但双匹配\n"}}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}
	c, _ := newCNEnv(t, neteaseNoDur, nil)
	res, err := c.Fetch(context.Background(), model.Track{Title: "病态", Artist: "薛之謙", Duration: 280.0})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(res.Lyrics.Lines) != 1 || res.Lyrics.Lines[0].Text != "时长未知但双匹配" {
		t.Errorf("歌名+歌手双匹配的未知时长候选应被接受: got %+v", res.Lyrics.Lines)
	}
}

// TestEnhancedCNUnknownTargetDuration 目标时长未知（Duration==0）：
// 任何候选都无法验证时长 → 全部跳过 → 兜底。
func TestEnhancedCNUnknownTargetDuration(t *testing.T) {
	c, _ := newCNEnv(t, neteaseHit, nil)
	_, err := c.Fetch(context.Background(), model.Track{Title: "病态", Artist: "薛之謙", Duration: 0})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound（目标时长未知，中文源全部跳过）", err)
	}
}

// TestEnhancedCNClosestDurationFirst 多候选通过时长过滤时按时长差距
// 升序取词（差距最小者优先，与 lrclib 严格路径 chooseBestWithin 语义
// 一致）：源返回顺序 A(Δ=2.9s) 在前、B(Δ=0.5s) 在后 → 应取 B，且只
// 请求 B 的歌词（排序后才试取，不浪费请求在更远候选上）。
func TestEnhancedCNClosestDurationFirst(t *testing.T) {
	var lyricCalls []string
	netease := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/search/get":
			_, _ = w.Write([]byte(`{"code":200,"result":{"songs":[
				{"id":1001,"name":"病态","artists":[{"name":"薛之谦"}],"duration":282900},
				{"id":1002,"name":"病态","artists":[{"name":"薛之谦"}],"duration":280500}]}}`)) // Δ=2.9s / Δ=0.5s
		case "/api/song/lyric":
			lyricCalls = append(lyricCalls, r.URL.Query().Get("id"))
			switch r.URL.Query().Get("id") {
			case "1001":
				_, _ = w.Write([]byte(`{"code":200,"lrc":{"lyric":"[00:01.00]远距候选\n"}}`))
			case "1002":
				_, _ = w.Write([]byte(`{"code":200,"lrc":{"lyric":"[00:01.00]近距候选\n"}}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
	c, _ := newCNEnv(t, netease, nil)
	res, err := c.Fetch(context.Background(), model.Track{Title: "病态", Artist: "薛之謙 JokerXue", Duration: 280.0})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(res.Lyrics.Lines) != 1 || res.Lyrics.Lines[0].Text != "近距候选" {
		t.Errorf("应取时长差距最小的候选 B（Δ=0.5s）: got %+v", res.Lyrics.Lines)
	}
	if len(lyricCalls) != 1 || lyricCalls[0] != "1002" {
		t.Errorf("应只请求最近候选的歌词, got %v", lyricCalls)
	}
}

// TestEnhancedCNClosestLyricErrorFallsToNext 同源内最近候选取词失败 →
// 继续尝试次近候选（不弃源）；源返回顺序与排序顺序相反时按排序试取：
// 源返回 [B(Δ=1.0s, 取词成功), A(Δ=0.5s, 取词 500)] → 应先试 A（最近），
// 失败后试 B 成功，取词请求序列 = [A, B]。
func TestEnhancedCNClosestLyricErrorFallsToNext(t *testing.T) {
	var lyricCalls []string
	netease := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/search/get":
			_, _ = w.Write([]byte(`{"code":200,"result":{"songs":[
				{"id":2001,"name":"病态","artists":[{"name":"薛之谦"}],"duration":281000},
				{"id":2002,"name":"病态","artists":[{"name":"薛之谦"}],"duration":280500}]}}`)) // Δ=1.0s / Δ=0.5s
		case "/api/song/lyric":
			lyricCalls = append(lyricCalls, r.URL.Query().Get("id"))
			if r.URL.Query().Get("id") == "2002" { // 最近候选取词失败
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`{"code":200,"lrc":{"lyric":"[00:01.00]次近候选\n"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
	c, _ := newCNEnv(t, netease, nil)
	res, err := c.Fetch(context.Background(), model.Track{Title: "病态", Artist: "薛之謙 JokerXue", Duration: 280.0})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(res.Lyrics.Lines) != 1 || res.Lyrics.Lines[0].Text != "次近候选" {
		t.Errorf("最近候选取词失败应继续同源次近候选: got %+v", res.Lyrics.Lines)
	}
	if len(lyricCalls) != 2 || lyricCalls[0] != "2002" || lyricCalls[1] != "2001" {
		t.Errorf("取词请求应按差距升序 [2002, 2001], got %v", lyricCalls)
	}
}

// TestEnhancedCNExactBoundaryAccepted 边界：Δ=3.0s 恰好在阈值内、Δ=3.01s
// 弃用（严格查询与确定性兜底统一 ±3s）。3002（Δ=3.0）被尝试但取词失败，
// 3001（Δ=3.01）两轮都被阈值过滤 → 全 miss → ErrNotFound。取词序列 =
// [3002, 3002]：若 3001 被请求，说明阈值被放宽。
func TestEnhancedCNExactBoundaryAccepted(t *testing.T) {
	var lyricCalls []string
	netease := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/search/get":
			_, _ = w.Write([]byte(`{"code":200,"result":{"songs":[
				{"id":3001,"name":"病态","artists":[{"name":"薛之谦"}],"duration":283010},
				{"id":3002,"name":"病态","artists":[{"name":"薛之谦"}],"duration":283000}]}}`)) // Δ=3.01s / Δ=3.0s
		case "/api/song/lyric":
			lyricCalls = append(lyricCalls, r.URL.Query().Get("id"))
			switch r.URL.Query().Get("id") {
			case "3002": // Δ=3.0 在阈值内被采用（被尝试），但取词失败
				w.WriteHeader(http.StatusInternalServerError)
			case "3001": // Δ=3.01 超出 ±3s 阈值，不应被请求
				_, _ = w.Write([]byte(`{"code":200,"lrc":{"lyric":"[00:01.00]超界候选\n"}}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
	c, _ := newCNEnv(t, netease, nil)
	_, err := c.Fetch(context.Background(), model.Track{Title: "病态", Artist: "薛之謙", Duration: 280.0})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound（Δ=3.01 被 ±3s 阈值过滤）", err)
	}
	want := []string{"3002", "3002"}
	if len(lyricCalls) != len(want) {
		t.Fatalf("取词序列 = %v, want %v", lyricCalls, want)
	}
	for i := range want {
		if lyricCalls[i] != want[i] {
			t.Fatalf("取词序列 = %v, want %v", lyricCalls, want)
		}
	}
}

// TestEnhancedRefreshBypassesCaches 强制刷新必须绕过 AI 结果缓存与歌词缓存：
// 首次获取后普通重取零请求；Refresh 重新调用 AI 并重新严格重查 lrclib。
func TestEnhancedRefreshBypassesCaches(t *testing.T) {
	var lrclibGets int32
	c, aiCalls, _ := newEnhancedTestEnv(t, lrclibAIMatch(&lrclibGets), aiOK)
	track := model.Track{Title: "测试标题", Artist: "测试频道", Duration: 269}

	if _, err := c.Fetch(context.Background(), track); err != nil {
		t.Fatalf("首次 Fetch: %v", err)
	}
	if got := atomic.LoadInt32(aiCalls); got != 1 {
		t.Fatalf("首次 Fetch 后 AI 调用 = %d, want 1", got)
	}
	if got := atomic.LoadInt32(&lrclibGets); got != 1 {
		t.Fatalf("首次 Fetch 后 lrclib 严格查询 = %d, want 1", got)
	}

	// 普通重取：AI 结果缓存 + LRC 缓存双命中，零网络请求。
	if _, err := c.Fetch(context.Background(), track); err != nil {
		t.Fatalf("二次 Fetch: %v", err)
	}
	if got := atomic.LoadInt32(aiCalls); got != 1 {
		t.Errorf("二次 Fetch 不应再调 AI，AI 调用 = %d", got)
	}
	if got := atomic.LoadInt32(&lrclibGets); got != 1 {
		t.Errorf("二次 Fetch 不应再查 lrclib，查询 = %d", got)
	}

	// 强制刷新：AI 缓存与歌词缓存都已清除，必须重新识别并重新查询。
	res, err := c.Refresh(context.Background(), track)
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if res.Lyrics == nil || res.Title != aiHitSong.TrackName || res.Artist != aiHitSong.ArtistName {
		t.Errorf("Refresh 结果 = %+v, want 标题/歌手/歌词", res)
	}
	if got := atomic.LoadInt32(aiCalls); got != 2 {
		t.Errorf("Refresh 后 AI 调用 = %d, want 2", got)
	}
	if got := atomic.LoadInt32(&lrclibGets); got != 2 {
		t.Errorf("Refresh 后 lrclib 严格查询 = %d, want 2", got)
	}
}

// TestEnhancedFetchManualBypassesAI 手动获取不走 AI；命中同步歌词后写入手动
// 键的 LRC 缓存与 AI 映射，后续普通 Fetch 直接复用手动结果、零 AI/零网络。
func TestEnhancedFetchManualBypassesAI(t *testing.T) {
	manualSong := lrclibSong{
		TrackName: "手动歌名", ArtistName: "手动歌手", Duration: 200,
		SyncedLyrics: "[00:01.00]手动歌词",
	}
	handler := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/get" {
			q := r.URL.Query()
			if q.Get("track_name") == "手动歌名" && q.Get("artist_name") == "手动歌手" {
				_ = json.NewEncoder(w).Encode(manualSong)
				return
			}
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode([]lrclibSong{})
	}
	c, aiCalls, lrclibCalls := newEnhancedTestEnv(t, handler, aiOK)
	track := model.Track{Title: "YouTube 原标题", Artist: "频道", Duration: 200}

	res, err := c.FetchManual(context.Background(), track, "手动歌名", "手动歌手")
	if err != nil {
		t.Fatalf("FetchManual: %v", err)
	}
	if res.Lyrics == nil || len(res.Lyrics.Lines) != 1 || res.Lyrics.Lines[0].Text != "手动歌词" {
		t.Errorf("FetchManual 歌词 = %+v", res.Lyrics)
	}
	if res.Title != "手动歌名" || res.Artist != "手动歌手" {
		t.Errorf("FetchManual 标题/歌手 = %q/%q, want 手动值", res.Title, res.Artist)
	}
	if got := atomic.LoadInt32(aiCalls); got != 0 {
		t.Errorf("FetchManual 不应调用 AI，AI 调用 = %d", got)
	}

	// 后续普通 Fetch：AI 缓存映射到手动值 + LRC 缓存命中 → 不调用 AI/不联网。
	before := atomic.LoadInt32(lrclibCalls)
	res2, err := c.Fetch(context.Background(), track)
	if err != nil {
		t.Fatalf("手动后二次 Fetch: %v", err)
	}
	if res2.Title != "手动歌名" || res2.Artist != "手动歌手" {
		t.Errorf("二次 Fetch 标题/歌手 = %q/%q, want 手动值", res2.Title, res2.Artist)
	}
	if got := atomic.LoadInt32(aiCalls); got != 0 {
		t.Errorf("二次 Fetch 不应调用 AI，AI 调用 = %d", got)
	}
	if got := atomic.LoadInt32(lrclibCalls); got != before {
		t.Errorf("二次 Fetch 不应联网，lrclib 调用 = %d, want %d", got, before)
	}
}

// TestEnhancedDeleteCacheRemovesCaches 删除缓存后 AI 结果与 LRC 文件均消失，
// 再次 Fetch 必须重新识别与查询。
func TestEnhancedDeleteCacheRemovesCaches(t *testing.T) {
	var lrclibGets int32
	c, aiCalls, _ := newEnhancedTestEnv(t, lrclibAIMatch(&lrclibGets), aiOK)
	track := model.Track{Title: "测试标题", Artist: "测试频道", Duration: 269}

	if _, err := c.Fetch(context.Background(), track); err != nil {
		t.Fatalf("首次 Fetch: %v", err)
	}
	key := aiCacheKey(track.Title, track.Artist)
	if _, ok := c.aiCache.Get(key); !ok {
		t.Fatal("前置: AI 结果缓存应存在")
	}
	if _, ok := c.lrcCache.Get(aiHitSong.TrackName, aiHitSong.ArtistName); !ok {
		t.Fatal("前置: 歌词缓存应存在")
	}

	if err := c.DeleteCache(track, aiHitSong.TrackName, aiHitSong.ArtistName); err != nil {
		t.Fatalf("DeleteCache: %v", err)
	}
	if _, ok := c.aiCache.Get(key); ok {
		t.Error("AI 结果缓存未删除")
	}
	if _, ok := c.lrcCache.Get(aiHitSong.TrackName, aiHitSong.ArtistName); ok {
		t.Error("歌词缓存未删除")
	}

	if _, err := c.Fetch(context.Background(), track); err != nil {
		t.Fatalf("删除后 Fetch: %v", err)
	}
	if got := atomic.LoadInt32(aiCalls); got != 2 {
		t.Errorf("删除后 Fetch 应重新调用 AI，调用 = %d, want 2", got)
	}
	if got := atomic.LoadInt32(&lrclibGets); got != 2 {
		t.Errorf("删除后 Fetch 应重新严格查询，查询 = %d, want 2", got)
	}
}
