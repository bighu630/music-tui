package service

import (
	"context"
	"errors"
	"time"

	"music-tui/engine"
	"music-tui/logger"
	"music-tui/lyrics"
	"music-tui/model"
	"music-tui/proto"
)

// 歌词获取（多源 + 可选 AI 增强）由 daemon 统一负责：
//   - 播放轮次/曲目变化时自动获取（切歌、同曲重播、恢复会话）；
//   - 前端只能通过 LyricsRefresh / LyricsFetchManual / LyricsDeleteCache /
//     LyricsShift 触发操作，并通过 Data.Lyrics 消费状态；
//   - MPRIS 标题覆盖（AI/手动清洗结果）也由这里的展示状态驱动。
//
// 行为对齐旧 ui 本地实现：40s 请求预算、请求代际（seq）丢弃过期结果、
// 自动获取仅在 AI/结果成功时覆盖标题、刷新/手动始终覆盖标题、删除清空展示与
// 缓存、偏移累计并写回 LRC 缓存。

const lyricsBudget = 40 * time.Second

type lyricsFetchKind int

const (
	lyricsKindAuto lyricsFetchKind = iota
	lyricsKindRefresh
	lyricsKindManual
)

// autoLyricsOnStateLocked 根据最新播放状态推进歌词状态（调用方持有 s.mu）：
//   - 无当前曲目 → 清空歌词状态并作废在途请求；
//   - 曲目或 PlayGen 变化（切歌/重播）→ 清空旧歌词/标题覆盖、进入加载态并
//     排队自动获取；
//   - 未变化 → 不动。
//
// 返回 (Data 是否变化, 自动获取启动闭包或 nil)。闭包应在加载态 Data 广播后再调用。
func (s *Service) autoLyricsOnStateLocked(st engine.State) (bool, func()) {
	if s.lyricsClient == nil {
		return false, nil
	}
	if st.Track == nil {
		if s.lyricsTrackID == "" && !s.lyricsLoading && s.lyricsData == nil &&
			s.lyricsTitle == "" && s.lyricsArtist == "" {
			return false, nil
		}
		s.lyricsSeq++
		s.lyricsTrackID = ""
		s.lyricsPlayGen = 0
		s.lyricsLoading = false
		s.lyricsData = nil
		s.lyricsTitle, s.lyricsArtist = "", ""
		s.lyricsOffset = 0
		s.lyricsRev++
		return true, nil
	}
	if st.Track.ID == s.lyricsTrackID && st.PlayGen == s.lyricsPlayGen {
		return false, nil
	}
	track := *st.Track
	s.lyricsSeq++
	seq := s.lyricsSeq
	s.lyricsTrackID = track.ID
	s.lyricsPlayGen = st.PlayGen
	s.lyricsLoading = true
	s.lyricsData = nil
	s.lyricsTitle, s.lyricsArtist = "", ""
	s.lyricsOffset = 0
	s.lyricsRev++
	return true, func() {
		s.launchLyricsFetch(track, lyricsKindAuto, "", "", seq)
	}
}

// launchLyricsFetch 异步执行一次获取（受 s.ctx 取消；Close 等待其结束）。
func (s *Service) launchLyricsFetch(track model.Track, kind lyricsFetchKind, title, artist string, seq int) {
	if s.ctx.Err() != nil {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.runLyricsFetch(track, kind, title, artist, seq)
	}()
}

func (s *Service) runLyricsFetch(track model.Track, kind lyricsFetchKind, title, artist string, seq int) {
	c := s.lyricsClient
	if c == nil {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, lyricsBudget)
	defer cancel()

	var res lyrics.FetchResult
	var err error
	switch kind {
	case lyricsKindRefresh:
		if r, ok := c.(lyrics.Refresher); ok {
			res, err = r.Refresh(ctx, track)
		} else {
			res, err = c.Fetch(ctx, track)
		}
	case lyricsKindManual:
		if mf, ok := c.(lyrics.ManualFetcher); ok {
			res, err = mf.FetchManual(ctx, track, title, artist)
		} else {
			q := track
			q.Title, q.Artist = title, artist
			res, err = c.Fetch(ctx, q)
		}
		// 手动输入始终作为展示标题/歌手（即使未找到歌词/请求失败）。
		res.Title, res.Artist = title, artist
	default:
		res, err = c.Fetch(ctx, track)
	}
	if err != nil && !errors.Is(err, lyrics.ErrNotFound) {
		logger.Warn("歌词拉取失败（多源歌词链）: %v", err)
	}
	s.applyLyricsResult(track, kind, seq, res, err)
}

func (s *Service) applyLyricsResult(track model.Track, kind lyricsFetchKind, seq int, res lyrics.FetchResult, err error) {
	s.pubMu.Lock()
	defer s.pubMu.Unlock()

	s.mu.Lock()
	if seq != s.lyricsSeq || s.lyricsTrackID != track.ID {
		s.mu.Unlock()
		return // 过期结果（切歌/新请求/删除后）
	}
	s.lyricsLoading = false
	s.lyricsData = res.Lyrics
	switch kind {
	case lyricsKindAuto:
		// 自动获取仅在结果成功且 AI 给出清洗标题时覆盖；否则保留旧覆盖。
		if err == nil && res.Title != "" {
			s.lyricsTitle, s.lyricsArtist = res.Title, res.Artist
		}
	default:
		// 刷新/手动：即使无歌词/失败也以本次标题为准（空 = 清除覆盖）。
		s.lyricsTitle, s.lyricsArtist = res.Title, res.Artist
	}
	s.lyricsRev++
	var events []proto.Event
	if s.updateDataLocked() {
		d := s.curData
		events = append(events, proto.Event{Data: &d})
	}
	subs := s.copySubsLocked()
	s.mu.Unlock()
	s.sendEvents(subs, events)
}

// beginManualLyricsLocked 进入一次用户触发的歌词获取（刷新/手动）：清空当前
// 歌词、进入加载态、累计偏移归零并作废在途请求；保留标题覆盖直到结果返回。
func (s *Service) beginManualLyricsLocked(track model.Track, playGen int) (seq int, events []proto.Event, subs []*sub) {
	s.lyricsTrackID = track.ID
	s.lyricsPlayGen = playGen
	s.lyricsSeq++
	seq = s.lyricsSeq
	s.lyricsLoading = true
	s.lyricsData = nil
	s.lyricsOffset = 0
	s.lyricsRev++
	if s.updateDataLocked() {
		d := s.curData
		events = append(events, proto.Event{Data: &d})
	}
	subs = s.copySubsLocked()
	return seq, events, subs
}

// LyricsRefresh 强制刷新当前曲目歌词（AI 重新识别 + 清缓存）。
func (s *Service) LyricsRefresh() error {
	s.pubMu.Lock()
	defer s.pubMu.Unlock()

	s.mu.Lock()
	if s.lyricsClient == nil {
		s.mu.Unlock()
		return errors.New("歌词服务不可用")
	}
	if s.engState.Track == nil {
		s.mu.Unlock()
		return errors.New("当前没有播放的歌曲")
	}
	track := *s.engState.Track
	seq, events, subs := s.beginManualLyricsLocked(track, s.engState.PlayGen)
	s.mu.Unlock()

	s.sendEvents(subs, events)
	s.launchLyricsFetch(track, lyricsKindRefresh, "", "", seq)
	return nil
}

// LyricsFetchManual 按手动输入的歌名/歌手获取歌词（跳过 AI）。
func (s *Service) LyricsFetchManual(title, artist string) error {
	s.pubMu.Lock()
	defer s.pubMu.Unlock()

	s.mu.Lock()
	if s.lyricsClient == nil {
		s.mu.Unlock()
		return errors.New("歌词服务不可用")
	}
	if s.engState.Track == nil {
		s.mu.Unlock()
		return errors.New("当前没有播放的歌曲")
	}
	track := *s.engState.Track
	seq, events, subs := s.beginManualLyricsLocked(track, s.engState.PlayGen)
	s.mu.Unlock()

	s.sendEvents(subs, events)
	s.launchLyricsFetch(track, lyricsKindManual, title, artist, seq)
	return nil
}

// LyricsDeleteCache 删除当前曲目歌词缓存并清空展示/标题覆盖（作废在途请求）。
func (s *Service) LyricsDeleteCache() error {
	s.pubMu.Lock()
	s.mu.Lock()
	if s.engState.Track == nil {
		s.mu.Unlock()
		s.pubMu.Unlock()
		return nil
	}
	track := *s.engState.Track
	title, artist := s.lyricsTitle, s.lyricsArtist
	if title == "" {
		title, artist = track.Title, track.Artist
	}
	s.lyricsSeq++ // 作废在途请求
	s.lyricsLoading = false
	s.lyricsData = nil
	s.lyricsTitle, s.lyricsArtist = "", ""
	s.lyricsOffset = 0
	s.lyricsRev++
	var events []proto.Event
	if s.updateDataLocked() {
		d := s.curData
		events = append(events, proto.Event{Data: &d})
	}
	subs := s.copySubsLocked()
	s.mu.Unlock()
	s.sendEvents(subs, events)
	s.pubMu.Unlock()

	if d, ok := s.lyricsClient.(lyrics.CacheDeleter); ok {
		return d.DeleteCache(track, title, artist)
	}
	return nil
}

// LyricsShift 把当前同步歌词整体平移 delta 秒（并写回 LRC 缓存）。
func (s *Service) LyricsShift(delta float64) error {
	s.pubMu.Lock()
	s.mu.Lock()
	if s.lyricsClient == nil || s.lyricsLoading || s.lyricsData == nil || s.lyricsData.Plain {
		s.mu.Unlock()
		s.pubMu.Unlock()
		return nil
	}
	shifted := cloneLyrics(s.lyricsData)
	shifted.Shift(delta)
	s.lyricsData = shifted
	s.lyricsOffset += delta
	s.lyricsRev++
	var events []proto.Event
	if s.updateDataLocked() {
		d := s.curData
		events = append(events, proto.Event{Data: &d})
	}
	subs := s.copySubsLocked()
	title, artist := s.lyricsTitle, s.lyricsArtist
	if title == "" && s.engState.Track != nil {
		title, artist = s.engState.Track.Title, s.engState.Track.Artist
	}
	rw, _ := s.lyricsClient.(lyrics.CacheRewriter)
	s.mu.Unlock()

	s.sendEvents(subs, events)
	s.pubMu.Unlock()
	if rw != nil {
		rw.RewriteCache(title, artist, shifted)
	}
	return nil
}

// cloneLyrics 深拷贝歌词（Lines 切片独立），用于偏移时避免改写已发布的快照。
func cloneLyrics(l *lyrics.Lyrics) *lyrics.Lyrics {
	if l == nil {
		return nil
	}
	cp := *l
	cp.Lines = append([]lyrics.LyricLine(nil), l.Lines...)
	return &cp
}
