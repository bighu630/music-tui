package lyrics

import (
	"context"
	"errors"
	"math"
	"sort"
	"strings"
	"sync"
	"unicode"

	"music-tui/logger"
	"music-tui/model"
)

// plainLyricSource 纯文本歌词源抽象（无时间轴，如 lyrics.ovh）：仅在各
// 同步歌词源全部未命中时兜底，结果以 Lyrics.Plain 标记。
type plainLyricSource interface {
	Name() string
	Plain(ctx context.Context, title, artist string) ([]string, error)
}

// MultiClient 是多源歌词客户端（确定性路径）：并发查询 lrclib 与各开放
// 同步歌词源（网易云/QQ/酷狗/咪咕），首个命中即返回；全部未命中时再查
// 纯文本源（lyrics.ovh）兜底。无 AI 依赖，作为无 OpenAI key 时的默认实现。
//
// 并发模型：开放源均为匿名无配额接口（用户要求可并发），与 lrclib 同时
// 发起；任一源命中后取消其余请求。各源内部仍按「时长过滤 → 差距升序 →
// 依次取词」的顺序语义，保持宁缺毋滥。
type MultiClient struct {
	lrclib *Client
	synced []cnLyricSource
	plain  []plainLyricSource
}

// NewMultiClient 组装多源客户端；lrclib 客户端不能为 nil（与
// EnhancedClient 的约束一致）。
func NewMultiClient(l *Client) *MultiClient {
	return &MultiClient{lrclib: l}
}

// Fetch 实现 Fetcher：同步源并发竞争 → 纯文本兜底。
func (m *MultiClient) Fetch(ctx context.Context, track model.Track) (FetchResult, error) {
	ly, err := m.FetchSynced(ctx, track)
	if err == nil {
		return FetchResult{Lyrics: ly}, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return FetchResult{}, err
	}
	if ly, ok := m.FetchPlain(ctx, sourceQuery(track.Title), track.Artist); ok {
		return FetchResult{Lyrics: ly}, nil
	}
	return FetchResult{}, ErrNotFound
}

// Refresh 实现 Refresher：MultiClient 没有本地缓存，直接重新获取。
func (m *MultiClient) Refresh(ctx context.Context, track model.Track) (FetchResult, error) {
	return m.Fetch(ctx, track)
}

// FetchManual 实现 ManualFetcher：按手动输入的歌名/歌手走确定性多源链
// （不经 AI），返回结果携带手动输入值作为展示标题/歌手。
func (m *MultiClient) FetchManual(ctx context.Context, track model.Track, title, artist string) (FetchResult, error) {
	q := track
	q.Title, q.Artist = title, artist
	res, err := m.Fetch(ctx, q)
	if err != nil {
		return FetchResult{Title: title, Artist: artist}, err
	}
	res.Title, res.Artist = title, artist
	return res, nil
}

// DeleteCache 实现 CacheDeleter：MultiClient 无本地歌词缓存，no-op。
func (m *MultiClient) DeleteCache(track model.Track, title, artist string) error {
	return nil
}

// FetchSynced 并发查询 lrclib 确定性候选与各同步源（时长阈值 ±3s），
// 返回首个命中；全未命中返回 ErrNotFound，lrclib 服务端错误透传。
func (m *MultiClient) FetchSynced(ctx context.Context, track model.Track) (*Lyrics, error) {
	return m.fetchSynced(ctx, track, sourceQuery(track.Title), track.Artist)
}

// FetchSyncedFor 同 FetchSynced，但开放源使用指定的 title/artist（AI 增强
// 兜底路径传入 AI 清洗结果，避免 YouTube 频道名/繁简差异导致相关性过滤
// 误杀正确候选）；lrclib 仍按 track 原始标题走多候选。
func (m *MultiClient) FetchSyncedFor(ctx context.Context, track model.Track, title, artist string) (*Lyrics, error) {
	return m.fetchSynced(ctx, track, title, artist)
}

// fetchSynced 并发查询 lrclib 确定性候选与各同步源。
func (m *MultiClient) fetchSynced(ctx context.Context, track model.Track, title, artist string) (*Lyrics, error) {
	return fetchRace(ctx, func(c context.Context) (*Lyrics, error) {
		res, err := m.lrclib.Fetch(c, track)
		return res.Lyrics, err
	}, m.synced, title, artist, track.Duration, maxDurationDelta)
}

// FetchStrict 并发查询 lrclib 严格重查（AI 清洗后的 title/artist）与各
// 同步源（时长阈值 3s）：两者都只接受与目标时长高度一致的候选。
func (m *MultiClient) FetchStrict(ctx context.Context, title, artist string, duration float64) (*Lyrics, error) {
	return fetchRace(ctx, func(c context.Context) (*Lyrics, error) {
		return m.lrclib.FetchForQuery(c, title, artist, duration)
	}, m.synced, title, artist, duration, maxDurationDelta)
}

// FetchPlain 依次查询纯文本源，首个有内容的源即返回（Lyrics.Plain=true，
// Lines 仅承载文本、Time 无意义）。全部未命中返回 (nil, false)。
func (m *MultiClient) FetchPlain(ctx context.Context, title, artist string) (*Lyrics, bool) {
	for _, src := range m.plain {
		lines, err := src.Plain(ctx, title, artist)
		if err != nil {
			logger.Warn("纯文本歌词源 %s 查询失败（继续下一源）: %v", src.Name(), err)
			continue
		}
		if len(lines) == 0 {
			continue
		}
		ly := &Lyrics{Plain: true, Lines: make([]LyricLine, 0, len(lines))}
		for _, text := range lines {
			ly.Lines = append(ly.Lines, LyricLine{Text: text})
		}
		return ly, true
	}
	return nil, false
}

// EnableCNSources 启用同步歌词源（main 注入真源、测试注入 mock 基地址）。
func (m *MultiClient) EnableCNSources(srcs ...cnLyricSource) {
	m.synced = append(m.synced, srcs...)
}

// EnablePlainSources 启用纯文本歌词源（兜底）。
func (m *MultiClient) EnablePlainSources(srcs ...plainLyricSource) {
	m.plain = append(m.plain, srcs...)
}

// NewSyncedSources 返回默认同步歌词源列表（网易云/QQ/酷狗/咪咕，均匿名）。
func NewSyncedSources() []cnLyricSource {
	return []cnLyricSource{
		NewNeteaseClient(),
		NewQQMusicClient(),
		NewKugouClient(),
		NewMiguClient(),
	}
}

// NewPlainSources 返回默认纯文本歌词源列表（lyrics.ovh）。
func NewPlainSources() []plainLyricSource {
	return []plainLyricSource{NewLyricsOvhClient()}
}

// sourceQuery 返回开放源搜索用标题：剥离 YouTube 噪声（括号内容/官方 MV
// 等后缀），清洗后为空则回落原始标题。开放源按关键词模糊匹配，带噪声的
// 原标题（如 "周杰伦 - 晴天 (Official Music Video)"）更容易搜偏。
func sourceQuery(title string) string {
	if cleaned := strings.TrimSpace(stripNoise(title)); cleaned != "" {
		return cleaned
	}
	return strings.TrimSpace(title)
}

// fetchRace 并发发起 lrclib 查询与各同步源查询，返回首个命中的歌词。
// lrclibFn 为 lrclib 查询闭包（确定性多候选或严格重查），sources 为开放
// 源（各自内部完成搜索 → 时长过滤 → 取词）。命中后立即取消其余请求。
//
// 错误语义：全部未命中时，lrclib 返回非 ErrNotFound 错误则透传（服务端
// 故障诊断价值高于「无歌词」）；否则统一 ErrNotFound。源错误只记日志。
func fetchRace(
	ctx context.Context,
	lrclibFn func(context.Context) (*Lyrics, error),
	sources []cnLyricSource,
	title, artist string,
	duration, maxDelta float64,
) (*Lyrics, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// 缓冲 = 源数 + 1：无人接收时发送也不会阻塞（泄漏防护）。
	hits := make(chan *Lyrics, len(sources)+1)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var lrErr error

	wg.Add(1)
	go func() {
		defer wg.Done()
		ly, err := lrclibFn(ctx)
		if err != nil {
			mu.Lock()
			lrErr = err
			mu.Unlock()
			return
		}
		select {
		case hits <- ly:
		case <-ctx.Done():
		}
	}()

	for _, src := range sources {
		src := src
		wg.Add(1)
		go func() {
			defer wg.Done()
			ly := fetchSyncedFrom(ctx, src, title, artist, duration, maxDelta)
			if ly == nil {
				return
			}
			select {
			case hits <- ly:
			case <-ctx.Done():
			}
		}()
	}

	go func() {
		wg.Wait()
		close(hits)
	}()

	for ly := range hits {
		if ly != nil {
			return ly, nil
		}
	}
	mu.Lock()
	err := lrErr
	mu.Unlock()
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	return nil, ErrNotFound
}

// fetchSyncedFrom 在单个同步源内取词：
//  1. 相关性过滤：候选歌名必须与查询歌名相关（归一化后相等或互为子串），
//     否则丢弃——搜索接口会返回完全不相关的歌（实测咪咕把中文歌
//     《对手》搜成 Romeo Santos 的西班牙语歌《Rival》）；
//  2. 时长过滤：候选时长未知或与目标差距 >maxDelta（±3s）跳过——同名
//     翻唱/现场/错歌即使歌名相同，时长也不在 3s 内；
//  3. 通过过滤者按差距升序试取（差距最小优先），时长未知但歌名+歌手双
//     匹配的候选排在最后。
//
// 同源内取词失败继续下一候选，全部失败返回 nil。源请求失败记日志返回
// nil（不阻断其他源）。
func fetchSyncedFrom(ctx context.Context, src cnLyricSource, title, artist string, duration, maxDelta float64) *Lyrics {
	songs, err := src.Search(ctx, title, artist)
	if err != nil {
		if ctx.Err() != nil {
			return nil // 并发竞争已结束（其他源命中/整体取消）：不记噪音日志
		}
		logger.Warn("歌词源 %s 搜索失败（忽略该源）: %v", src.Name(), err)
		return nil
	}
	var cands, unknownDur []cnSong
	for _, s := range songs {
		if !titleMatches(title, s.Title) {
			logger.Debug("歌词源 %s 候选歌名不相关，跳过: %q（查询 %q）", src.Name(), s.Title, title)
			continue
		}
		if s.Duration == 0 {
			// 时长未知（如 QQ 联想接口）：仅歌名+歌手双匹配才收，排在可靠候选后。
			if artistMatches(artist, s.Artist) {
				unknownDur = append(unknownDur, s)
			}
			continue
		}
		delta := math.Abs(s.Duration - duration)
		if delta > maxDelta {
			continue
		}
		cands = append(cands, s)
	}
	sort.SliceStable(cands, func(i, j int) bool {
		return math.Abs(cands[i].Duration-duration) < math.Abs(cands[j].Duration-duration)
	})
	cands = append(cands, unknownDur...)
	for _, s := range cands {
		ly, err := src.Lyric(ctx, s.ID)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			logger.Warn("歌词源 %s 取词失败（继续下一候选）: %v", src.Name(), err)
			continue
		}
		if ly != nil {
			return ly
		}
	}
	return nil
}

// normalizeForMatch 归一化歌名/歌手用于相关性比较：小写并只保留字母/
// 数字/汉字（去空格、标点、括号），使 "对手 OPPONENT" 与 "对手"、
// "Adventure of a Lifetime" 与 "Adventure Of A Lifetime" 可比较。
func normalizeForMatch(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// titleMatches 候选歌名与查询歌名是否相关：归一化后相等，或互为子串
// （兼容 "歌名 (Live)"、"对手" vs "对手 OPPONENT"）。任一侧不足 2 个
// 字符时只接受完全相等，避免单字标题被长标题包含造成误匹配。
func titleMatches(query, cand string) bool {
	q, c := normalizeForMatch(query), normalizeForMatch(cand)
	if q == "" || c == "" {
		return false
	}
	if q == c {
		return true
	}
	if len([]rune(q)) < 2 || len([]rune(c)) < 2 {
		return false
	}
	return strings.Contains(q, c) || strings.Contains(c, q)
}

// artistMatches 候选歌手与查询歌手是否相关：归一化后互为子串，兼容
// "A/B" 多歌手列表与 "歌手 - Topic" 频道名。
func artistMatches(query, cand string) bool {
	q, c := normalizeForMatch(query), normalizeForMatch(cand)
	if q == "" || c == "" {
		return false
	}
	return strings.Contains(q, c) || strings.Contains(c, q)
}
