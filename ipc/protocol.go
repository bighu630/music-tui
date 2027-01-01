// Package ipc 实现 TUI 与后台 daemon 之间的私有 IPC：
// Unix domain socket 上的 NDJSON（一行一个 JSON 对象），提供握手、命令应答、
// 状态/数据/提示广播与多客户端支持。
package ipc

import (
	"errors"
	"fmt"

	"music-tui/model"
	"music-tui/proto"
	"music-tui/queue"
	"music-tui/ytm"
)

// ProtocolVersion 当前协议版本；握手双方须一致。
const ProtocolVersion = 1

// 命令种类（稳定字符串，作为协议的一部分）。
const (
	KindPlayTrack           = "playTrack"
	KindPlayTracks          = "playTracks"
	KindTogglePlay          = "togglePlay"
	KindNext                = "next"
	KindPrevious            = "previous"
	KindSeek                = "seek"
	KindCycleMode           = "cycleMode"
	KindSetMode             = "setMode"
	KindAppendTrack         = "appendTrack"
	KindAppendTracks        = "appendTracks"
	KindInsertNextTrack     = "insertNextTrack"
	KindInsertNextTracks    = "insertNextTracks"
	KindQueuePlay           = "queuePlay"
	KindQueueDelete         = "queueDelete"
	KindQueueMove           = "queueMove"
	KindQueueClear          = "queueClear"
	KindHistoryRemove       = "historyRemove"
	KindHistoryClear        = "historyClear"
	KindPlaylistLoad        = "playlistLoad"
	KindPlaylistCreate      = "playlistCreate"
	KindPlaylistRename      = "playlistRename"
	KindPlaylistDelete      = "playlistDelete"
	KindPlaylistRemoveTrack = "playlistRemoveTrack"
	KindPlaylistAddTracks   = "playlistAddTracks"
	KindPlaylistLocalImport = "playlistLocalImport"
	KindYTSetLogin          = "ytSetLogin"
	KindYTSetPastedLogin    = "ytSetPastedLogin"
	KindYTLogout            = "ytLogout"
	KindYTVerify            = "ytVerify"
	KindYTSyncAll           = "ytSyncAll"
	KindYTImport            = "ytImport"
	KindYTRefresh           = "ytRefresh"
	KindLyricsRefresh       = "lyricsRefresh"
	KindLyricsFetchManual   = "lyricsFetchManual"
	KindLyricsDeleteCache   = "lyricsDeleteCache"
	KindLyricsShift         = "lyricsShift"
	KindRefreshMetadata     = "refreshMetadata"
	KindSetTrackDisplay     = "setTrackDisplay"
)

// Command 一条扁平命令（字段按 Kind 取用；内部协议，避免每命令一个类型）。
type Command struct {
	Kind     string           `json:"kind"`
	Track    *model.Track     `json:"track,omitempty"`
	Tracks   []model.Track    `json:"tracks,omitempty"`
	Title    string           `json:"title,omitempty"`
	Artist   string           `json:"artist,omitempty"`
	Name     string           `json:"name,omitempty"`
	OldName  string           `json:"oldName,omitempty"`
	NewName  string           `json:"newName,omitempty"`
	ListName string           `json:"listName,omitempty"`
	TrackID  string           `json:"trackId,omitempty"`
	Source   string           `json:"source,omitempty"`
	Text     string           `json:"text,omitempty"`
	URL      string           `json:"url,omitempty"`
	Index    int              `json:"index,omitempty"`
	From     int              `json:"from,omitempty"`
	To       int              `json:"to,omitempty"`
	Position float64          `json:"position,omitempty"`
	Delta    float64          `json:"delta,omitempty"`
	Mode     *queue.Mode      `json:"mode,omitempty"`
	Login    *ytm.LoginConfig `json:"login,omitempty"`
}

// wireMessage 线上消息。Type ∈ hello / error / cmd / reply / state / data / notice。
type wireMessage struct {
	Type     string        `json:"type"`
	Protocol int           `json:"protocol,omitempty"`
	ID       uint64        `json:"id,omitempty"`
	Error    string        `json:"error,omitempty"`
	Command  *Command      `json:"cmd,omitempty"`
	State    *proto.State  `json:"state,omitempty"`
	Data     *proto.Data   `json:"data,omitempty"`
	Notice   *proto.Notice `json:"notice,omitempty"`
}

// executeCommand 把协议命令分发到 Backend 对应方法（服务端命令处理）。
func executeCommand(b proto.Backend, c Command) error {
	switch c.Kind {
	case KindPlayTrack:
		if c.Track == nil {
			return errors.New("缺少 track")
		}
		return b.PlayTrack(*c.Track)
	case KindPlayTracks:
		return b.PlayTracks(c.Tracks, c.Index, c.Title)
	case KindTogglePlay:
		return b.TogglePlay()
	case KindNext:
		return b.Next()
	case KindPrevious:
		return b.Previous()
	case KindSeek:
		return b.Seek(c.Position)
	case KindCycleMode:
		return b.CycleMode()
	case KindSetMode:
		if c.Mode == nil {
			return errors.New("缺少 mode")
		}
		return b.SetMode(*c.Mode)
	case KindAppendTrack:
		if c.Track == nil {
			return errors.New("缺少 track")
		}
		return b.AppendTrack(*c.Track)
	case KindAppendTracks:
		return b.AppendTracks(c.Tracks)
	case KindInsertNextTrack:
		if c.Track == nil {
			return errors.New("缺少 track")
		}
		return b.InsertNextTrack(*c.Track)
	case KindInsertNextTracks:
		return b.InsertNextTracks(c.Tracks)
	case KindQueuePlay:
		return b.QueuePlay(c.Index)
	case KindQueueDelete:
		return b.QueueDelete(c.Index)
	case KindQueueMove:
		return b.QueueMove(c.From, c.To)
	case KindQueueClear:
		return b.QueueClear()
	case KindHistoryRemove:
		return b.HistoryRemove(c.TrackID, c.Source)
	case KindHistoryClear:
		return b.HistoryClear()
	case KindPlaylistLoad:
		return b.PlaylistLoad(c.Name, c.Index)
	case KindPlaylistCreate:
		return b.PlaylistCreate(c.Name)
	case KindPlaylistRename:
		return b.PlaylistRename(c.OldName, c.NewName)
	case KindPlaylistDelete:
		return b.PlaylistDelete(c.Name)
	case KindPlaylistRemoveTrack:
		return b.PlaylistRemoveTrack(c.Name, c.Index)
	case KindPlaylistAddTracks:
		return b.PlaylistAddTracks(c.Name, c.Tracks)
	case KindPlaylistLocalImport:
		return b.PlaylistLocalImport(c.Name, c.Tracks)
	case KindYTSetLogin:
		if c.Login == nil {
			return errors.New("缺少登录配置")
		}
		return b.YTSetLogin(*c.Login)
	case KindYTSetPastedLogin:
		return b.YTSetPastedLogin(c.Text)
	case KindYTLogout:
		return b.YTLogout()
	case KindYTVerify:
		return b.YTVerify()
	case KindYTSyncAll:
		return b.YTSyncAll()
	case KindYTImport:
		return b.YTImport(c.URL)
	case KindYTRefresh:
		return b.YTRefresh(c.ListName)
	case KindLyricsRefresh:
		return b.LyricsRefresh()
	case KindLyricsFetchManual:
		return b.LyricsFetchManual(c.Title, c.Artist)
	case KindLyricsDeleteCache:
		return b.LyricsDeleteCache()
	case KindLyricsShift:
		return b.LyricsShift(c.Delta)
	case KindRefreshMetadata:
		return b.RefreshMetadata()
	case KindSetTrackDisplay:
		return b.SetTrackDisplay(c.TrackID, c.Title, c.Artist)
	default:
		return fmt.Errorf("未知命令: %s", c.Kind)
	}
}
