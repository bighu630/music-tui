package engine

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"music-tui/local"
	"music-tui/logger"
	"music-tui/model"
	"music-tui/player"
	"music-tui/queue"
	"music-tui/session"
)

// clearLoading 结束加载态（TrackStarted/TrackEnded/Error/播放失败等结论路径）。
func (e *Engine) clearLoading() {
	e.loadingSince = time.Time{}
}

// refreshPreload 重算预加载目标：仅「有当前曲、未结束、非 RepeatOne」时预载
// 队列下一首；回绕同 ID 与本地曲目不设目标（语义同旧 ui.refreshPreload）。
func (e *Engine) refreshPreload() {
	if e.ended || e.state.Track == nil || e.queue.Mode() == queue.RepeatOne {
		e.preloader.SetTarget(nil)
		return
	}
	if next, ok := e.queue.PeekNext(); ok && next.ID != e.state.Track.ID && next.Source != model.SourceLocal {
		e.preloader.SetTarget(&next)
		return
	}
	e.preloader.SetTarget(nil)
}

// restoreSession 读取磁盘会话并恢复队列/暂停态（New 构造期调用，无并发）。
func (e *Engine) restoreSession() {
	if e.session == nil {
		return
	}
	st := e.session.State()
	if st == nil {
		return
	}
	e.queue.Restore(st.Queue)
	cur, ok := e.queue.Current()
	if !ok {
		// 队列无当前曲目（损坏/手改数据）：丢弃会话内存态，磁盘会话保留。
		e.queue.Restore(queue.Snapshot{})
		return
	}
	pos := st.Position
	if st.Ended {
		// 退出时已播完：有下一首则从下一首开头（暂停），否则当前曲从头
		if next, ok := e.queue.Next(); ok {
			cur = next
		}
		pos = 0
	}
	if pos < 0 {
		pos = 0
	}
	cur = refreshLocalMetadata(cur)
	if cur.Duration > 0 && pos > cur.Duration {
		pos = cur.Duration
	}
	e.state = model.PlaybackState{Track: &cur, Position: pos, Duration: cur.Duration, Playing: false}
	e.resume = &resumeInfo{track: cur, pos: pos}
	e.resuming = true
	// 恢复后首个 ProgressEvent 会触发保存：先置节流基准，避免把恢复进度
	// 立刻覆盖为 0（语义同旧 ui.NewModel）。
	e.lastSave = time.Now()
}

// saveSession 把当前播放会话写入磁盘（尽力而为，失败仅记日志）。
// 无播放中曲目时删除会话文件（会话自然结束，避免恢复陈旧状态）。
func (e *Engine) saveSession() {
	if e.session == nil {
		return
	}
	if e.state.Track == nil {
		if err := e.session.Clear(); err != nil {
			logger.Warn("清除会话失败: %v", err)
		}
		return
	}
	st := session.State{
		Queue:    e.queue.Snapshot(),
		Position: e.state.Position,
		Ended:    e.ended,
	}
	if err := e.session.Save(st); err != nil {
		logger.Warn("保存会话失败: %v", err)
	}
}

// runResume 续播恢复：PlayPaused 静默加载当前曲目并定位（不发声）。
// 结果经 onResumeResult 回到 loop。
func (e *Engine) runResume(r resumeInfo) {
	track := r.track
	pos := r.pos
	target := track.URL
	fromCache := false
	// 本地曲目不参与网络缓存：直接播放本地路径（语义同旧 resumeCmd）。
	if track.Source != model.SourceLocal {
		if path, ok := e.cache.Lookup(track.ID); ok {
			target = path
			fromCache = true
		}
	}
	logger.Info("续播恢复: %s - %s (id=%s) pos=%.1f fromCache=%v", track.Title, track.Artist, track.ID, pos, fromCache)
	err := e.player.PlayPaused(target, pos)
	if err != nil {
		logger.Error("续播恢复失败: %v", err)
	}
	e.send(func() { e.onResumeResult(err, fromCache) })
}

// onResumeResult 处理续播恢复命令结果（对应旧 ui resumeResultMsg 分支）。
func (e *Engine) onResumeResult(err error, fromCache bool) {
	// 命中/未命中标记回填（成功分支据此在异步 LoadFailed 时移除损坏缓存）。
	e.playingFromCache = fromCache
	if err != nil {
		// 恢复失败：状态重置、队列保留展示；磁盘会话保留，下次启动重试。
		// 不依据 fromCache 移除缓存条目——IPC 层错误与缓存文件损坏无关。
		e.resuming = false
		e.clearLoading()
		e.notify("恢复播放失败: "+err.Error(), NoticeError)
		e.state = model.PlaybackState{}
		e.queueSkip = false
		return
	}
	// 恢复成功：不在成功分支清除 resuming——PlayPaused 成功只代表命令被接受，
	// 异步取流失败仍要走「恢复播放失败」语义（resuming 保持到 TrackStarted/
	// LoadFailedError/beginPlay）。
	if e.state.Track == nil {
		return
	}
	e.loadingSince = time.Now()
	e.playStarted = false
	// 按当前模式补 SetLoop（单曲循环模式下恢复也要保留 mpv loop-file 语义）。
	if err := e.player.SetLoop(e.queue.Mode() == queue.RepeatOne); err != nil {
		e.notify("设置循环失败: "+err.Error(), NoticeError)
	}
}

// onPlayerEvent 是播放器事件的状态机入口（等价旧 ui.onPlayerEvent）。
func (e *Engine) onPlayerEvent(ev player.Event) {
	switch ev := ev.(type) {
	case player.ProgressEvent:
		if ev.Position > 0 {
			// 真正推进 = mpv 已开始播放：卡住重启计数清零，解除本曲“重启无效”标记。
			e.stallRestarts = 0
			if e.state.Track != nil {
				delete(e.stallHopeless, e.state.Track.ID)
			}
		}
		e.state.Position = ev.Position
		e.state.Duration = ev.Duration
		// 自动保存（节流）：播放中定期持久化会话，崩溃/断电也能恢复。
		if time.Since(e.lastSave) >= saveInterval {
			e.lastSave = time.Now()
			e.saveSession()
		}
	case player.StateEvent:
		e.state.Playing = ev.Playing
	case player.TrackStartedEvent:
		e.retryCount = 0
		e.failedTracks = map[string]bool{} // 任何曲目加载成功 = 新一轮
		e.resuming = false
		e.playStarted = true
		e.ended = false
		e.clearLoading()
		// mpv 已开始播放：缓存兜底状态作废（挂起的兜底超时消息不再生效）。
		if e.state.Track != nil {
			e.fallback = fallbackState{trackID: e.state.Track.ID, gen: e.playGen}
			logger.Info("新曲就绪: %s - %s (id=%s)", e.state.Track.Title, e.state.Track.Artist, e.state.Track.ID)
		}
		// 缓存预热：mpv 取流成功后才启动后台下载，避免与 mpv 内置 yt-dlp
		// 并发访问同一 URL 放大 403 风控。
		if e.cache != nil && e.state.Track != nil && e.state.Track.Source != model.SourceLocal {
			e.cache.CacheAsync(*e.state.Track)
		}
		e.refreshPreload()
		// 仅在拿到真实时长时覆盖（Duration=0 表示无法获取，保留元数据时长）。
		if ev.Duration > 0 {
			e.state.Duration = ev.Duration
		}
	case player.TrackEndedEvent:
		e.retryCount = 0
		e.clearLoading()
		e.handleTrackEnded()
	case player.ErrorEvent:
		e.handleErrorEvent(ev)
	case player.StalledEvent:
		e.handleStall()
	}
}

// handleTrackEnded 自动连播（含删除当前曲导致的指针解耦语义）。
func (e *Engine) handleTrackEnded() {
	if e.queueSkip {
		e.queueSkip = false
		if tr, ok := e.queue.Current(); ok {
			logger.Info("曲目结束(删除解耦): 连播顺延曲目 %s - %s", tr.Title, tr.Artist)
			e.beginPlay(tr)
			return
		}
		if tr, ok := e.queue.Next(); ok {
			logger.Info("曲目结束(删除解耦): 连播下一首 %s - %s", tr.Title, tr.Artist)
			e.beginPlay(tr)
			return
		}
		logger.Info("曲目结束: 队列为空，停止播放")
		e.stopAfterEnd()
		return
	}
	if tr, ok := e.queue.Next(); ok {
		logger.Info("曲目结束: 连播下一首 %s - %s", tr.Title, tr.Artist)
		e.beginPlay(tr)
		return
	}
	logger.Info("曲目结束: 无下一首，停止播放")
	e.stopAfterEnd()
}

// handleErrorEvent 处理 ErrorEvent（取流失败重试/缓存兜底/恢复失败/其他错误）。
func (e *Engine) handleErrorEvent(ev player.ErrorEvent) {
	e.clearLoading()
	var le *player.LoadFailedError
	var lte *player.LoadTimeoutError
	isLoadTimeout := errors.As(ev.Err, &lte)
	if errors.As(ev.Err, &le) || isLoadTimeout {
		// 播放自缓存文件时取流失败 → 缓存条目损坏：移除条目 + 复位标记。
		// 加载超时不触发移除（可能是本地文件卡死，删健康缓存有害）。
		fromCache := e.playingFromCache && e.state.Track != nil && !isLoadTimeout
		if fromCache {
			_ = e.cache.Remove(e.state.Track.ID)
			e.playingFromCache = false
		}
		var hint string
		switch {
		case isLoadTimeout:
			hint = "取流超时（网络卡顿/风控/取流悬挂）"
		case fromCache:
			hint = "缓存文件损坏，已移除（下次播放将重新下载）"
		default:
			hint = e.failureHint(le)
		}
		logger.Warn("播放失败(%s): %v", hint, ev.Err)
		// 续播恢复期间撞取流失败：不自动重试（恢复语义已作废，重试会走
		// beginPlay 发声/从头），保留“恢复播放失败”语义。
		if e.resuming {
			e.resuming = false
			e.notify("恢复播放失败: "+hint, NoticeError)
			e.state = model.PlaybackState{}
			e.queueSkip = false
			return
		}
		// 缓存兜底：URL 取流失败/超时且未播本地文件 → 缓存已命中立即切本地；
		// 未命中则启动/接入下载并限时等待。fromCache 失败（缓存损坏）不兜底。
		if !fromCache && !e.playingFromCache && e.state.Track != nil && !e.fallback.active && e.state.Track.Source != model.SourceLocal {
			tr := e.state.Track
			if path, ok := e.cache.Lookup(tr.ID); ok {
				logger.Warn("播放失败，改用缓存文件: %s - %s (id=%s) 文件=%s", tr.Title, tr.Artist, tr.ID, path)
				e.beginPlay(*tr) // beginPlay 内部重新 Lookup 自动命中缓存
				e.notify("播放失败，已改用缓存文件播放", NoticeSuccess)
				return
			}
			done := e.cache.CacheAsync(*tr)
			// 已在途：接既有信号。
			if done == nil {
				done = e.cache.WaitDone(tr.ID)
			}
			if done != nil {
				e.fallback = fallbackState{active: true, trackID: tr.ID, gen: e.playGen, hint: hint, isLoadTimeout: isLoadTimeout}
				e.notify("缓存下载中，完成后将自动播放…", NoticeWarning)
				trackID, gen := e.fallback.trackID, e.fallback.gen
				e.waitDone(done, func() { e.onCacheFallbackDone(trackID, gen) })
				e.after(FallbackWaitTimeout, func() { e.onCacheFallbackTimeout(gen) })
				return
			}
			// done == nil：缓存禁用/无 yt-dlp/既不在途 → 兜底不可用，走重试链路。
		} else if e.fallback.active && e.state.Track != nil && e.fallback.trackID == e.state.Track.ID {
			// 兜底等待中再次收到播放失败：忽略（不重复启动下载/不消耗重试预算）。
			logger.Debug("缓存兜底等待中再次收到播放失败，忽略: %v", ev.Err)
			return
		}
		e.retryOrSkipLoadFailure(hint, isLoadTimeout)
		return
	}
	e.retryCount = 0
	logger.Warn("播放器错误: %v", ev.Err)
	e.ended = true
	e.refreshPreload()
	e.notify(ev.Err.Error(), NoticeError)
	e.state.Playing = false
}

// onCacheFallbackDone 兜底等待下载完成（对应旧 ui cacheFallbackDoneMsg 分支）。
func (e *Engine) onCacheFallbackDone(trackID string, gen int) {
	if gen != e.playGen || e.fallback.canceled || e.fallback.trackID != trackID {
		return
	}
	if e.state.Track == nil || e.state.Track.ID != trackID {
		return
	}
	if e.playStarted || e.playingFromCache || e.ended || e.queueSkip {
		return
	}
	if path, ok := e.cache.Lookup(trackID); ok {
		logger.Warn("缓存下载完成，改用本地文件: %s", path)
		e.beginPlay(*e.state.Track)
		e.notify("已改用缓存文件播放", NoticeSuccess)
		return
	}
	// 下载失败（信号关闭但未命中）：放弃兜底，走现有重试链路。
	if e.fallback.active {
		e.fallback.active = false
		e.retryOrSkipLoadFailure(e.fallback.hint, e.fallback.isLoadTimeout)
	}
}

// onCacheFallbackTimeout 兜底等待超时：放弃等待，恢复自动重试链路。
func (e *Engine) onCacheFallbackTimeout(gen int) {
	if gen != e.playGen || !e.fallback.active || e.playStarted || e.ended {
		return
	}
	logger.Warn("缓存兜底等待超时(%s)，恢复自动重试", FallbackWaitTimeout)
	e.fallback.active = false
	e.retryOrSkipLoadFailure(e.fallback.hint, e.fallback.isLoadTimeout)
}

// handleStall 处理 StalledEvent：重启 mpv 重播同曲（上限 + 协调）。
func (e *Engine) handleStall() {
	if e.state.Track == nil || !e.playStarted || e.ended {
		return
	}
	// 缓存兜底等待中 / 恢复进行中：不动（各自机制会处理）。
	if e.fallback.active || e.resuming {
		logger.Info("播放无进展但缓存兜底/恢复进行中，跳过重启: %s", e.state.Track.Title)
		return
	}
	// 网络流卡住但后台下载已完成：先用本地文件，再花重启预算。
	if !e.playingFromCache && e.state.Track.Source != model.SourceLocal {
		if path, ok := e.cache.Lookup(e.state.Track.ID); ok {
			track := *e.state.Track
			logger.Warn("播放无进展，改用缓存文件: %s - %s (id=%s) 文件=%s", track.Title, track.Artist, track.ID, path)
			delete(e.stallHopeless, track.ID)
			e.beginPlay(track)
			e.notify("播放无进展，已改用缓存文件播放", NoticeSuccess)
			return
		}
	}
	// 已判定“重启无效”且未再真实推进：直接跳过/停止，避免重启风暴。
	if e.stallHopeless[e.state.Track.ID] {
		logger.Warn("播放无进展但该曲已判定重启无效，直接跳过/停止: %s", e.state.Track.Title)
		e.exhaustedOrSkip(stallFailHint)
		return
	}
	if e.stallRestarts >= MaxStallRestarts {
		logger.Warn("播放无进展，已重启 %d 次仍卡住，标记重启无效并跳过/停止", MaxStallRestarts)
		e.stallRestarts = 0
		e.stallHopeless[e.state.Track.ID] = true
		e.exhaustedOrSkip(stallFailHint)
		return
	}
	e.stallRestarts++
	track := *e.state.Track
	gen := e.playGen
	e.notify("播放无进展，正在重启播放器…", NoticeWarning)
	e.goAsync(func() {
		err := e.player.Restart()
		e.send(func() { e.onStalledRestartDone(track, gen, err) })
	})
}

// onStalledRestartDone 处理卡住自动重启结果（对应旧 ui stalledRestartDoneMsg 分支）。
func (e *Engine) onStalledRestartDone(track model.Track, gen int, err error) {
	if gen != e.playGen {
		return
	}
	if err != nil {
		logger.Warn("播放器重启失败: %v", err)
		e.stallRestarts = 0
		e.retryOrSkipLoadFailure("播放器重启失败", false)
		return
	}
	logger.Info("播放器已重启，重播同曲: %s - %s (id=%s)", track.Title, track.Artist, track.ID)
	kept := e.stallRestarts
	e.beginPlay(track)
	if e.state.Track == nil {
		// beginPlay 失败路径：已复位为空态 + 错误通知，无需回填。
		return
	}
	// beginPlay 清零了 stallRestarts；回填保留计数供上限判定。
	e.stallRestarts = kept
}

// retryOrSkipLoadFailure 取流失败重试/跳过链路。
func (e *Engine) retryOrSkipLoadFailure(hint string, isLoadTimeout bool) {
	if e.retryCount < MaxPlayRetries {
		e.retryCount++
		if t := e.state.Track; t != nil {
			logger.Warn("播放失败，自动重试 %d/%d: %s - %s (id=%s)", e.retryCount, MaxPlayRetries, t.Title, t.Artist, t.ID)
		} else {
			logger.Warn("播放失败，自动重试 %d/%d", e.retryCount, MaxPlayRetries)
		}
		e.notify(fmt.Sprintf("播放失败：%s，正在自动重试（%d/%d）…", hint, e.retryCount, MaxPlayRetries), NoticeWarning)
		e.state.Playing = false
		gen := e.playGen
		e.after(RetryBackoff, func() { e.onRetry(gen) })
		return
	}
	e.exhaustedOrSkip(hint)
}

// onRetry 定时重试触发（对应旧 ui retryPlayMsg 分支）：代际不匹配丢弃。
func (e *Engine) onRetry(gen int) {
	if gen != e.playGen {
		return
	}
	e.queueSkip = false
	if _, ok := e.queue.Current(); !ok {
		e.ended = true
		e.refreshPreload()
		e.notify("播放失败：队列已清空，已停止自动重试", NoticeError)
		e.state.Playing = false
		return
	}
	e.playQueueTrack()
}

// exhaustedOrSkip 重试预算耗尽后的跳过/停止链路（唯一求必然终止的路径）。
func (e *Engine) exhaustedOrSkip(hint string) {
	var skip *model.Track
	if e.queueSkip {
		e.queueSkip = false
		if tr, ok := e.queue.Current(); ok {
			skip = &tr
		} else if tr, ok := e.queue.Next(); ok {
			skip = &tr
		}
	} else if tr, ok := e.queue.Next(); ok {
		skip = &tr
	}
	if skip != nil && (e.state.Track == nil || skip.ID != e.state.Track.ID) && !e.failedTracks[skip.ID] && !e.stallHopeless[skip.ID] {
		if failed := e.state.Track; failed != nil {
			logger.Warn("重试耗尽，跳过失败曲目: %s - %s (id=%s)，继续播放: %s - %s (id=%s)",
				failed.Title, failed.Artist, failed.ID, skip.Title, skip.Artist, skip.ID)
		}
		e.skipFailedTrack(*skip, hint)
		e.refreshPreload()
		return
	}
	logger.Error("播放失败，重试 %d 次耗尽，停止播放: %v", MaxPlayRetries, hint)
	e.ended = true
	e.refreshPreload()
	e.notify(fmt.Sprintf("播放失败：%s，已重试 %d 次。请稍后重试或更换歌曲", hint, MaxPlayRetries), NoticeError)
	e.state.Playing = false
}

// skipFailedTrack 重试耗尽后跳过失败曲目：播放 tr 并发出提示。
func (e *Engine) skipFailedTrack(tr model.Track, hint string) {
	failed := e.state.Track
	e.retryCount = 0
	// 本轮已证明取流失败的曲目记入失败集合：队列回绕再次撞上它时停止而非重播。
	if failed != nil {
		e.failedTracks[failed.ID] = true
	}
	e.beginPlay(tr)
	failedTitle := "当前歌曲"
	if failed != nil {
		failedTitle = failed.Title
	}
	e.notify(fmt.Sprintf("「%s」播放失败：%s，已重试 %d 次，跳过继续播放", failedTitle, hint, MaxPlayRetries), NoticeWarning)
}

// stopAfterEnd 播放结束且无下一首：停在当前位置等待用户操作。
func (e *Engine) stopAfterEnd() {
	e.ended = true
	e.refreshPreload()
	e.clearLoading()
	e.state.Playing = false
}

// startPlay 手动播放某曲（替换队列语义）。
func (e *Engine) startPlay(track model.Track) {
	e.queue.Replace(track)
	e.retryCount = 0
	e.queueSkip = false
	e.stallHopeless = map[string]bool{}
	e.playQueueTrack()
	e.refreshPreload()
}

// startPlayList 用整个列表替换队列并从 startIdx 开始播放。
func (e *Engine) startPlayList(tracks []model.Track, startIdx int, title string) {
	if len(tracks) == 0 {
		return
	}
	e.queue.ReplaceAll(tracks, startIdx)
	e.retryCount = 0
	e.queueSkip = false
	e.stallHopeless = map[string]bool{}
	e.playQueueTrack()
	e.refreshPreload()
	if title != "" {
		e.notify(fmt.Sprintf("已载入「%s」（%d 首）", title, len(tracks)), NoticeInfo)
	}
}

// playQueueTrack 播放队列当前曲目（不修改队列结构）。
func (e *Engine) playQueueTrack() {
	tr, ok := e.queue.Current()
	if !ok {
		return
	}
	e.beginPlay(tr)
}

// beginPlay 核心播放流程（对应旧 ui.beginPlay，不含前端歌词/封面/spinner）。
func (e *Engine) beginPlay(track model.Track) {
	e.stallRestarts = 0
	track = refreshLocalMetadata(track)
	e.resuming = false
	e.playGen++ // 播放代际递增：使在途重试/兜底消息过期
	e.playStarted = false
	// fallback 重置：新播放代际下旧兜底状态作废。
	e.fallback = fallbackState{trackID: track.ID, gen: e.playGen}
	e.ended = false
	e.state = model.PlaybackState{Track: &track, Playing: true, Duration: track.Duration}
	target := track.URL
	var cacheDone <-chan struct{}
	if track.Source == model.SourceLocal {
		e.playingFromCache = false
		logger.Info("播放(本地文件): %s - %s path=%s", track.Title, track.Artist, track.URL)
	} else {
		if path, ok := e.cache.Lookup(track.ID); ok {
			target = path
			e.playingFromCache = true
			logger.Info("播放(缓存命中): %s - %s (id=%s) 文件=%s", track.Title, track.Artist, track.ID, path)
		} else {
			e.playingFromCache = false
			logger.Info("播放: %s - %s (id=%s) url=%s", track.Title, track.Artist, track.ID, track.URL)
			// 缓存预热不在 beginPlay 触发：TrackStarted 后才启动下载。
		}
		// 缓存兜底监听（仅 URL 路径）：本曲已有在途下载时注册监听，下载完成若
		// 仍未开始播放则自动改用本地缓存（只监听不启动下载，避免 403 放大）。
		if done := e.cache.WaitDone(track.ID); done != nil {
			cacheDone = done
		}
	}
	if err := e.player.Play(target); err != nil {
		logger.Error("播放命令失败: %s - %s (id=%s): %v", track.Title, track.Artist, track.ID, err)
		e.clearLoading()
		e.notify("播放失败: "+err.Error(), NoticeError)
		e.state = model.PlaybackState{}
		return
	}
	e.loadingSince = time.Now()
	// 按模式设置单曲循环（loop-file 是 per-file 属性，换文件自动重置）。
	if err := e.player.SetLoop(e.queue.Mode() == queue.RepeatOne); err != nil {
		e.notify("设置循环失败: "+err.Error(), NoticeError)
	}
	// 播放成功才写历史（失败播放不进历史）。
	if e.history != nil {
		if err := e.history.Add(track); err != nil {
			logger.Warn("写入历史失败（不影响播放）: %v", err)
		}
	}
	if cacheDone != nil {
		trackID, gen := track.ID, e.playGen
		e.waitDone(cacheDone, func() { e.onCacheFallbackDone(trackID, gen) })
	}
}

// restartSameTrack 播放结束/出错后重播当前歌曲（不动队列）。
func (e *Engine) restartSameTrack() {
	if e.state.Track == nil {
		return
	}
	e.retryCount = 0
	e.queueSkip = false
	e.stallHopeless = map[string]bool{}
	e.beginPlay(*e.state.Track)
	e.refreshPreload()
}

// next 手动下一首（与旧 nextTrackMsg 同路径）。
func (e *Engine) next() {
	if tr, ok := e.queue.Next(); ok {
		e.retryCount = 0
		e.queueSkip = false
		e.beginPlay(tr)
		e.refreshPreload()
	}
}

// previous 手动上一首（与旧 prevTrackMsg 同路径）。
func (e *Engine) previous() {
	if tr, ok := e.queue.Prev(); ok {
		e.retryCount = 0
		e.queueSkip = false
		e.beginPlay(tr)
		e.refreshPreload()
	}
}

// applyMode 绝对模式切换（同模式 no-op）。
func (e *Engine) applyMode(mode queue.Mode) {
	if e.queue.Mode() == mode {
		return
	}
	e.queue.SetMode(mode)
	e.refreshPreload()
	if err := e.player.SetLoop(mode == queue.RepeatOne); err != nil {
		e.notify("设置循环失败: "+err.Error(), NoticeError)
	}
}

// cycleMode 三态循环切换：Sequential→Shuffle→RepeatOne→Sequential。
func (e *Engine) cycleMode() {
	switch e.queue.Mode() {
	case queue.Sequential:
		e.applyMode(queue.Shuffle)
	case queue.Shuffle:
		e.applyMode(queue.RepeatOne)
	default:
		e.applyMode(queue.Sequential)
	}
}

// togglePlay 全局空格语义（暂停/继续/取消兜底/重播同曲）。
func (e *Engine) togglePlay() {
	if e.ended {
		e.restartSameTrack()
		return
	}
	if e.state.Track == nil {
		return
	}
	if e.state.Playing {
		// 缓存兜底等待期间用户暂停 = 取消兜底（下载完成不再切本地）。
		if e.fallback.active {
			logger.Warn("用户暂停，取消缓存兜底等待")
			e.fallback.active = false
			e.fallback.canceled = true
			e.ended = true
			e.refreshPreload()
			e.clearLoading()
			e.state.Playing = false
			e.notify("已取消缓存兜底："+e.fallback.hint, NoticeError)
			return
		}
		e.goAsync(func() {
			if err := e.player.Pause(); err != nil {
				e.send(func() { e.notify(err.Error(), NoticeError) })
			}
		})
		return
	}
	logger.Debug("用户继续播放")
	e.goAsync(func() {
		if err := e.player.Resume(); err != nil {
			e.send(func() { e.notify(err.Error(), NoticeError) })
		}
	})
}

// refreshLocalMetadata 对本地曲目重新读取标签元数据（仅 Duration<1 的陈旧
// 快照触发，避免每次切歌阻塞 loop）。
func refreshLocalMetadata(track model.Track) model.Track {
	if track.Source != model.SourceLocal || track.Duration >= 1 {
		return track
	}
	fresh, err := local.FromPath(track.URL)
	if err != nil {
		logger.Debug("本地曲目元数据刷新失败，沿用快照值: %s: %v", track.URL, err)
		return track
	}
	return fresh
}

// loadFailureHint 把 mpv 的 file_error 诊断文本映射为可操作的中文提示。
func loadFailureHint(fileErr string) string {
	switch {
	case strings.Contains(fileErr, "no audio or video data played"):
		return "YouTube 未返回可播放音轨（可能被风控、视频不可用或地区限制）"
	case strings.Contains(fileErr, "403"):
		return "YouTube 拒绝访问（风控/限流），可稍后重试"
	case strings.Contains(fileErr, "Couldn't resolve") || strings.Contains(fileErr, "resolve"):
		return "网络解析失败，请检查网络连接"
	case strings.Contains(fileErr, "unavailable"):
		return "视频不可用"
	case fileErr == "":
		return "mpv 无法播放该地址"
	default:
		return "播放出错：" + fileErr
	}
}

// failureHint 取流失败提示：在诊断基础上对未配置 cookie 且风控类失败附加引导。
func (e *Engine) failureHint(le *player.LoadFailedError) string {
	h := loadFailureHint(le.FileError)
	if !e.ytdlpConfigured &&
		(strings.Contains(h, "风控") || strings.Contains(h, "拒绝访问") || strings.Contains(le.FileError, "403")) {
		h += "；可在设置中配置 YT Music 登录（cookie）降低风控失败，重启生效"
	}
	return h
}
