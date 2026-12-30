package lyrics

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"music-tui/logger"
	"music-tui/model"
)

// LyricsSourceAI 标记歌词来自 AI 增强路径（UI 据此显示来源标识）；
// 确定性路径与缓存文件本身不携带该标记，读取时按路径重新标注。
const LyricsSourceAI = "ai"

// CacheRewriter 由支持把歌词写回本地 LRC 缓存文件的服务实现（*EnhancedClient）。
// UI 层用类型断言检测（不扩展 Fetcher 接口本身，测试 fake 可不实现）。
type CacheRewriter interface {
	RewriteCache(title, artist string, ly *Lyrics)
}

// EnhancedClient 是 AI 增强歌词客户端：AI 识别成功后并发查询 lrclib
// 严格重查与各开放同步源（严格时长规则），未命中再走确定性多源兜底，
// 最后以纯文本源（无时间轴）兜底；并维护双缓存：
//   - AI 结果缓存（JSONL）：识别结果与负缓存（is_song=false），
//     同一标题不重复调用 AI；
//   - 歌词缓存（LRC 文件）：拉取到的歌词落盘，命中免 lrclib 请求。
//
// AI 未配置（nil）或调用失败时整体降级为确定性多源匹配（等价
// MultiClient，含并发开放源与纯文本兜底）。
type EnhancedClient struct {
	ai       *OpenAIClient // nil = AI 禁用
	aiCache  *aiCache
	lrcCache *lrcCache
	// inner 多源歌词客户端：lrclib（确定性候选/严格重查）+ 开放同步源 +
	// 纯文本源。默认无源（需 EnableCNSources/EnablePlainSources 显式启用，
	// 测试注入 mock）。
	inner *MultiClient
}

// EnableCNSources 启用同步歌词源（main 层调用；测试注入 mock 基地址）。
func (e *EnhancedClient) EnableCNSources(srcs ...cnLyricSource) {
	e.inner.EnableCNSources(srcs...)
}

// EnablePlainSources 启用纯文本歌词源（无时间轴，兜底用）。
func (e *EnhancedClient) EnablePlainSources(srcs ...plainLyricSource) {
	e.inner.EnablePlainSources(srcs...)
}

// RewriteCache 把偏移后的歌词覆盖写回本地 LRC 缓存文件：仅当该键已有
// 缓存文件（曾落盘，即 AI 增强路径）才改写，否则静默不创建（确定性路径
// 的真实歌词从不落盘，无需也无法持久化偏移）；lrcCache 为 nil 时安全返回。
// nil/空 Lines 由 rewriteIfExists 的守卫拦截。实现 lyrics.CacheRewriter 接口。
func (e *EnhancedClient) RewriteCache(title, artist string, ly *Lyrics) {
	if e == nil || e.lrcCache == nil {
		return
	}
	e.lrcCache.rewriteIfExists(title, artist, ly)
}

// NewEnhancedClient 组装增强客户端；cacheDir 存放 ai.jsonl 与 LRC 文件
// （建议 <缓存根>/lyrics）。缓存初始化失败返回错误（由调用方降级）。
func NewEnhancedClient(l *Client, ai *OpenAIClient, cacheDir string) (*EnhancedClient, error) {
	if l == nil {
		return nil, fmt.Errorf("lrclib 客户端不能为 nil")
	}
	aiCache, err := newAICache(cacheDir + "/ai.jsonl")
	if err != nil {
		return nil, err
	}
	lrcCache, err := newLRCCache(cacheDir + "/lrc")
	if err != nil {
		return nil, err
	}
	return &EnhancedClient{inner: NewMultiClient(l), ai: ai, aiCache: aiCache, lrcCache: lrcCache}, nil
}

// aiIdentifyBudget AI 识别子预算：大模型首 token 慢（实测 qwen3.7-plus
// 11.4s，高峰期可达 20s+；识别失败时终端会打印原因）。独立限时防止
// 吃光总预算饿死严格重查/确定性兜底；包级变量（测试可调小）。
var aiIdentifyBudget = 25 * time.Second

// Fetch 执行 AI 优先的增强匹配流程（用户确认：所有歌词请求都走 AI 判断）：
//  1. AI 未配置 → 纯确定性匹配（行为与无增强一致）；
//  2. AI 识别（结果缓存优先 + single-flight，子预算 aiIdentifyBudget）
//     失败/非歌曲/空标题 → 确定性匹配兜底（Title/Artist 空）；
//  3. AI 识别成功 → 歌词缓存命中直接返回；否则并发查询 lrclib 严格重查
//     与各开放同步源（≤3s 时长规则，首个命中即取）→ 命中入缓存并返回；
//  4. 严格查询未命中 → 确定性多源兜底（原始标题，同样 ±3s 阈值）→ 命中
//     入缓存（AI title-artist 键）并返回；lrclib 服务端错误原样透传；
//  5. 同步源全未命中 → 纯文本源兜底（AI 清洗标题优先，其次原始标题，
//     结果标 Plain，无时间轴，不落 LRC 缓存）。
//
// AI 识别成功时 FetchResult.Title/Artist 携带清洗后歌名/歌手（展示层
// 覆盖原始标题），Source 标 ai；纯确定性兜底（2 步）不携带。
func (e *EnhancedClient) Fetch(ctx context.Context, track model.Track) (FetchResult, error) {
	return e.fetch(ctx, track, false)
}

// Refresh 实现 Refresher：强制从 AI 分析 title 开始重新获取歌词——先清除
// 该曲目的 AI 结果缓存（含负缓存）与旧歌词缓存，再以忽略缓存的方式走完
// 完整流程（AI 重新识别 → 严格重查/中文源 → 确定性兜底 → 纯文本兜底），
// 成功结果重新写回缓存。无 AI 配置时等价于确定性重新获取。
func (e *EnhancedClient) Refresh(ctx context.Context, track model.Track) (FetchResult, error) {
	if e.ai == nil {
		return e.inner.Fetch(ctx, track)
	}
	key := aiCacheKey(track.Title, track.Artist)
	if old, ok := e.aiCache.Get(key); ok {
		_ = e.lrcCache.Delete(old.Title, old.Artist)
	}
	// 原始标题键的歌词缓存也一并清理，避免旧缓存残留（如手动/历史遗留）。
	_ = e.lrcCache.Delete(track.Title, track.Artist)
	if err := e.aiCache.Delete(key); err != nil {
		logger.Warn("清除 AI 歌词缓存失败（继续重新识别）: %v", err)
	}
	return e.fetch(ctx, track, true)
}

// FetchManual 实现 ManualFetcher：按用户输入的歌名/歌手走确定性多源链，
// 不调用 AI。先弃用该曲目旧的 AI 映射与旧歌词缓存（避免旧错配再次出现）；
// 命中歌词后把「原始标题 → 手动歌名/歌手」写入 AI 结果缓存（同步歌词同时
// 写入 LRC 缓存）——下次同曲直接复用手动结果，不再调用 AI。返回值
// Title/Artist 为手动输入值（展示覆盖）。
func (e *EnhancedClient) FetchManual(ctx context.Context, track model.Track, title, artist string) (FetchResult, error) {
	key := aiCacheKey(track.Title, track.Artist)
	if old, ok := e.aiCache.Get(key); ok {
		_ = e.lrcCache.Delete(old.Title, old.Artist)
	}
	_ = e.lrcCache.Delete(track.Title, track.Artist)
	if derr := e.aiCache.Delete(key); derr != nil {
		logger.Warn("清除旧 AI 歌词缓存失败（手动歌词）: %v", derr)
	}

	q := track
	q.Title, q.Artist = title, artist
	res, err := e.inner.Fetch(ctx, q)
	if err != nil {
		return FetchResult{Title: title, Artist: artist}, err
	}
	if res.Lyrics != nil && !res.Lyrics.Plain {
		e.lrcCache.Put(title, artist, res.Lyrics)
	}
	if res.Lyrics != nil {
		if serr := e.aiCache.Set(key, AIResult{IsSong: true, Title: title, Artist: artist}); serr != nil {
			logger.Warn("写入 AI 歌词缓存失败（手动歌词）: %v", serr)
		}
	}
	return FetchResult{Lyrics: res.Lyrics, Title: title, Artist: artist}, nil
}

// DeleteCache 实现 CacheDeleter：删除该曲目的 AI 结果缓存、旧 AI 映射对应的
// LRC 文件，以及当前展示键与原始标题键对应的 LRC 文件。尽力删除并返回首个
// 错误（缓存清理失败不影响 UI 清空展示）。
func (e *EnhancedClient) DeleteCache(track model.Track, title, artist string) error {
	var firstErr error
	key := aiCacheKey(track.Title, track.Artist)
	if old, ok := e.aiCache.Get(key); ok {
		if err := e.lrcCache.Delete(old.Title, old.Artist); err != nil {
			firstErr = err
		}
	}
	if err := e.aiCache.Delete(key); err != nil && firstErr == nil {
		firstErr = err
	}
	for _, k := range [][2]string{{title, artist}, {track.Title, track.Artist}} {
		if err := e.lrcCache.Delete(k[0], k[1]); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// fetch 是 Fetch/Refresh 共用的完整流程；force=true 表示强制刷新：
// 忽略 AI 结果缓存与歌词缓存（AI 成功后覆盖写回 AI 缓存，歌词结果重新落盘）。
func (e *EnhancedClient) fetch(ctx context.Context, track model.Track, force bool) (FetchResult, error) {
	if e.ai == nil {
		logger.Debug("歌词: AI 未配置，走确定性匹配: %s - %s", track.Title, track.Artist)
		return e.inner.Fetch(ctx, track)
	}
	aiCtx, cancel := context.WithTimeout(ctx, aiIdentifyBudget)
	defer cancel()
	var res AIResult
	var ok bool
	if force {
		res, ok = e.identifyFresh(aiCtx, track)
	} else {
		res, ok = e.identify(aiCtx, track)
	}
	if !ok || !res.IsSong || strings.TrimSpace(res.Title) == "" {
		// AI 失败/非歌曲/空标题：确定性匹配兜底（与无 AI 行为一致）
		logger.Debug("歌词: AI 未命中(%v/%v)，确定性兜底: %s - %s", ok, res.IsSong, track.Title, track.Artist)
		return e.inner.Fetch(ctx, track)
	}
	if force {
		// 强制刷新：目标键旧歌词缓存作废（即便 AI 缓存里原本没有映射），
		// 后续严格重查/兜底结果命中后重新写入。
		_ = e.lrcCache.Delete(res.Title, res.Artist)
	} else if cached, ok := e.lrcCache.Get(res.Title, res.Artist); ok {
		logger.Debug("歌词: AI 结果缓存命中: %s / %s", res.Title, res.Artist)
		cached.Source = LyricsSourceAI
		return FetchResult{Lyrics: cached, Title: res.Title, Artist: res.Artist}, nil
	}
	// 严格查询：lrclib 严格重查与开放同步源并发竞争，首个命中即取。
	ly, err := e.inner.FetchStrict(ctx, res.Title, res.Artist, track.Duration)
	if err == nil {
		logger.Debug("歌词: 严格查询命中（lrclib/开放源）: %s / %s", res.Title, res.Artist)
		e.lrcCache.Put(res.Title, res.Artist, ly)
		ly.Source = LyricsSourceAI
		return FetchResult{Lyrics: ly, Title: res.Title, Artist: res.Artist}, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return FetchResult{}, err // 服务端故障透传，兜底只会再撞一次
	}
	// 严格查询未命中 → 确定性多源兜底（lrclib 用原始标题多候选；开放源用
	// AI 清洗后的歌名/歌手，避免频道名/繁简差异误杀正确候选），同样 ±3s 阈值。
	ly, err = e.inner.FetchSyncedFor(ctx, track, res.Title, res.Artist)
	if err == nil {
		logger.Debug("歌词: 确定性兜底命中: %s - %s", track.Title, track.Artist)
		e.lrcCache.Put(res.Title, res.Artist, ly)
		ly.Source = LyricsSourceAI
		return FetchResult{Lyrics: ly, Title: res.Title, Artist: res.Artist}, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return FetchResult{}, err
	}
	// 同步源全未命中 → 纯文本兜底（无时间轴）：AI 清洗标题优先，其次原始标题。
	for _, q := range [][2]string{{res.Title, res.Artist}, {sourceQuery(track.Title), track.Artist}} {
		if ly, ok := e.inner.FetchPlain(ctx, q[0], q[1]); ok {
			logger.Debug("歌词: 纯文本源命中（无时间轴）: %s - %s", q[0], q[1])
			ly.Source = LyricsSourceAI
			return FetchResult{Lyrics: ly, Title: res.Title, Artist: res.Artist}, nil
		}
	}
	return FetchResult{}, ErrNotFound
}

// identifyFresh 强制重新调用 AI（不读/不等缓存），成功即覆盖写回结果缓存。
func (e *EnhancedClient) identifyFresh(ctx context.Context, track model.Track) (AIResult, bool) {
	r, err := e.ai.Identify(ctx, track.Title, track.Artist)
	if err != nil {
		logger.Warn("AI 歌词识别失败（降级确定性结果）: %v", err)
		return AIResult{}, false
	}
	logger.Debug("AI 识别完成(强制刷新): %q → %q / %q (is_song=%v)", track.Title, r.Title, r.Artist, r.IsSong)
	if serr := e.aiCache.Set(aiCacheKey(track.Title, track.Artist), r); serr != nil {
		logger.Warn("写入 AI 歌词缓存失败（强制刷新）: %v", serr)
	}
	return r, true
}

// identify 识别标题（AI 结果缓存优先，single-flight 合并并发重复识别）；
// 识别成功即缓存（含负缓存），调用失败不缓存（瞬时错误下次重试）。
func (e *EnhancedClient) identify(ctx context.Context, track model.Track) (AIResult, bool) {
	key := aiCacheKey(track.Title, track.Artist)
	r, ok, wait := e.aiCache.Begin(key)
	if ok {
		return r, true
	}
	if wait != nil {
		// 已有执行者（并发播放同一标题）：等其完成并复用结果；
		// 执行者失败时不重复尝试（避免惊群，下次播放自然重试）。
		select {
		case <-wait:
			r, ok := e.aiCache.Get(key)
			return r, ok
		case <-ctx.Done():
			return AIResult{}, false
		}
	}
	defer e.aiCache.End(key)
	r, err := e.ai.Identify(ctx, track.Title, track.Artist)
	if err != nil {
		// 失败不缓存（瞬时错误下次重试）；打日志便于诊断——
		// 曾静默降级导致无法区分「AI 未配置/超时/key 无效/网络」
		logger.Warn("AI 歌词识别失败（降级确定性结果）: %v", err)
		return AIResult{}, false
	}
	logger.Debug("AI 识别完成: %q → %q / %q (is_song=%v)", track.Title, r.Title, r.Artist, r.IsSong)
	e.aiCache.Put(key, r)
	return r, true
}
