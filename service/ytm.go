package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"music-tui/proto"
	"music-tui/ytm"
)

// ---- YT Music 命令（登录/验证/同步/导入/刷新） ----
//
// 行为对齐旧 ui/root.go 的 YT 编排：长任务异步执行，完成后以 notice + 状态/数据
// 更新广播；登录验证不占 ytSyncing，同步/导入/刷新占 ytSyncing。

const ytVerifyBudget = 30 * time.Second

// ytVerifyErrorText 把登录验证错误映射为可操作的友好文案。
func ytVerifyErrorText(err error) string {
	switch {
	case errors.Is(err, ytm.ErrNotLoggedIn):
		return "登录无效，请重新导出 cookie"
	case errors.Is(err, ytm.ErrSessionInvalid):
		return "登录已失效，请重新导出 cookie"
	case errors.Is(err, ytm.ErrNoLogin):
		return "未配置登录"
	}
	return err.Error()
}

// ytInvalidAfterSync 按同步/导入/刷新结果更新验证失败标记：
// 成功 → 清除；ErrNotLoggedIn/ErrSessionInvalid → 置位；其他错误 → 保持。
func ytInvalidAfterSync(prev bool, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ytm.ErrNotLoggedIn) || errors.Is(err, ytm.ErrSessionInvalid) {
		return true
	}
	return prev
}

// syncAllBudget 按歌单数计算同步总预算：30s 枚举余量 + 每歌单 30s，上限 10min。
func syncAllBudget(n int) time.Duration {
	budget := 30*time.Second + 30*time.Second*time.Duration(n)
	if budget > 10*time.Minute {
		return 10 * time.Minute
	}
	return budget
}

// tryStartYTSync 尝试占用同步状态（yt 为空或同步中返回 false）。
func (s *Service) tryStartYTSync() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ytm == nil || s.ytSyncing || s.ctx.Err() != nil {
		return false
	}
	s.ytSyncing = true
	return true
}

// finishYTSync 结束同步/导入/刷新：复位计数、更新验证失败标记并广播。
func (s *Service) finishYTSync(err error) {
	s.mu.Lock()
	s.ytSyncing = false
	s.ytInvalid = ytInvalidAfterSync(s.ytInvalid, err)
	s.mu.Unlock()
	s.publishStateData(true, true)
}

// startYTVerify 异步校验登录（30s 预算）。
func (s *Service) startYTVerify() {
	if s.ytm == nil || s.ctx.Err() != nil {
		return
	}
	yt := s.ytm
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ctx, cancel := context.WithTimeout(s.ctx, ytVerifyBudget)
		defer cancel()
		err := yt.VerifyLogin(ctx)
		s.mu.Lock()
		s.ytInvalid = err != nil
		s.mu.Unlock()
		if err != nil {
			s.notify(ytVerifyErrorText(err), proto.NoticeError)
		} else {
			s.notify("YT Music 登录有效", proto.NoticeSuccess)
		}
		s.publishStateData(true, true)
	}()
}

// YTSetLogin 保存登录配置并异步验证（对应旧 ytLoginMsg / ytLoginFileMsg）。
func (s *Service) YTSetLogin(cfg ytm.LoginConfig) error {
	if s.ytm == nil {
		return nil
	}
	if err := s.ytm.SetLogin(cfg); err != nil {
		return err
	}
	s.mu.Lock()
	s.ytInvalid = false // 新配置未验证
	s.mu.Unlock()
	s.publishStateData(true, true)
	s.notify("已保存登录配置，验证中…", proto.NoticeInfo)
	s.startYTVerify()
	return nil
}

// YTSetPastedLogin 保存粘贴的 Cookie 并异步验证（对应旧 ytLoginPasteMsg）。
func (s *Service) YTSetPastedLogin(text string) error {
	if s.ytm == nil {
		return nil
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if _, err := s.ytm.SetPastedLogin(text); err != nil {
		return err
	}
	s.mu.Lock()
	s.ytInvalid = false
	s.mu.Unlock()
	s.publishStateData(true, true)
	s.notify("已保存登录配置，验证中…", proto.NoticeInfo)
	s.startYTVerify()
	return nil
}

// YTLogout 退出登录并清除验证失败标记（对应旧 ytLogoutMsg）。
func (s *Service) YTLogout() error {
	if s.ytm == nil {
		return nil
	}
	if err := s.ytm.ClearLogin(); err != nil {
		return err
	}
	s.mu.Lock()
	s.ytInvalid = false
	s.mu.Unlock()
	s.publishStateData(true, true)
	s.notify("已退出 YT Music 登录", proto.NoticeSuccess)
	return nil
}

// YTVerify 手动发起登录验证（异步，结果经 notice/state 体现）。
func (s *Service) YTVerify() error {
	s.startYTVerify()
	return nil
}

// YTSyncAll 异步同步全部歌单（枚举 30s + 每歌单 30s，上限 10min）。
func (s *Service) YTSyncAll() error {
	if s.ytm == nil || s.playlists == nil {
		return nil
	}
	if !s.tryStartYTSync() {
		return nil
	}
	s.publishStateData(true, false)
	yt := s.ytm
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
		remotes, err := yt.ListPlaylists(ctx)
		cancel()
		var results []ytm.SyncResult
		if err == nil {
			ctx, cancel = context.WithTimeout(s.ctx, syncAllBudget(len(remotes)))
			results, err = yt.SyncAll(ctx, s.playlists)
			cancel()
		}
		s.finishYTSync(err)
		if err != nil {
			s.notify("同步失败: "+err.Error(), proto.NoticeError)
			return
		}
		total := 0
		for _, r := range results {
			total += r.TrackCount
		}
		s.notify(fmt.Sprintf("已同步 %d 个歌单 · 共 %d 首", len(results), total), proto.NoticeSuccess)
	}()
	return nil
}

// YTImport 异步导入歌单 URL（2min 预算）。
func (s *Service) YTImport(url string) error {
	if s.ytm == nil || s.playlists == nil {
		return nil
	}
	url = strings.TrimSpace(url)
	if url == "" {
		return nil
	}
	if !s.tryStartYTSync() {
		return nil
	}
	s.publishStateData(true, false)
	yt := s.ytm
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ctx, cancel := context.WithTimeout(s.ctx, 2*time.Minute)
		res, err := yt.ImportURL(ctx, s.playlists, url)
		cancel()
		s.finishYTSync(err)
		if err != nil {
			s.notify("导入失败: "+err.Error(), proto.NoticeError)
			return
		}
		s.notify(fmt.Sprintf("已导入「%s」%d 首", res.Remote.Title, res.TrackCount), proto.NoticeSuccess)
	}()
	return nil
}

// YTRefresh 异步刷新单个同步列表（2min 预算）。listName 非同步列表时返回错误。
func (s *Service) YTRefresh(listName string) error {
	if s.ytm == nil || s.playlists == nil {
		return nil
	}
	// 与旧 UI 一致：同步中忽略（先判同步中，再判列表是否存在）。
	s.mu.Lock()
	syncing := s.ytSyncing
	s.mu.Unlock()
	if syncing {
		return nil
	}
	playlistID := ""
	found := false
	for _, e := range s.ytm.SyncEntries() {
		if e.ListName == listName {
			playlistID = e.PlaylistID
			found = true
			break
		}
	}
	if !found {
		return errors.New("该列表不是 YT Music 同步列表")
	}
	if !s.tryStartYTSync() {
		return nil
	}
	s.publishStateData(true, false)
	yt := s.ytm
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ctx, cancel := context.WithTimeout(s.ctx, 2*time.Minute)
		res, err := yt.SyncOne(ctx, s.playlists, playlistID)
		cancel()
		s.finishYTSync(err)
		if err != nil {
			s.notify("刷新失败: "+err.Error(), proto.NoticeError)
			return
		}
		s.notify(fmt.Sprintf("已刷新「%s」%d 首", res.ListName, res.TrackCount), proto.NoticeSuccess)
	}()
	return nil
}
