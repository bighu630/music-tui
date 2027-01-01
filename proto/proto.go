// Package proto 定义后端（播放服务）与前端（TUI / IPC 客户端）之间的共享契约：
// Backend 接口、状态/数据快照、事件与用户提示类型。保持 leaf 依赖（只依赖数据
// 类型包），供 service、ipc、ui、daemon 共同引用。
package proto

import (
	"music-tui/history"
	"music-tui/lyrics"
	"music-tui/model"
	"music-tui/playlists"
	"music-tui/queue"
	"music-tui/ytm"
)

// NoticeKind 用户提示级别（跨进程用字符串表示，避免依赖前端样式枚举）。
type NoticeKind string

const (
	NoticeInfo    NoticeKind = "info"
	NoticeSuccess NoticeKind = "success"
	NoticeWarning NoticeKind = "warning"
	NoticeError   NoticeKind = "error"
)

// Notice 一条用户可见提示（由后端广播给所有客户端）。
type Notice struct {
	Text string     `json:"text"`
	Kind NoticeKind `json:"kind"`
}

// State 播放状态快照（小、高频变化；进度类变化可合并推送）。
type State struct {
	Track      *model.Track `json:"track,omitempty"`
	Playing    bool         `json:"playing"`
	Position   float64      `json:"position"`
	Duration   float64      `json:"duration"`
	Ended      bool         `json:"ended"`
	Loading    bool         `json:"loading"`
	Mode       queue.Mode   `json:"mode"`
	QueueIndex int          `json:"queueIndex"`
	QueueLen   int          `json:"queueLen"`
	PlayGen    int          `json:"playGen"`
	YtSyncing  bool         `json:"ytSyncing,omitempty"`
	YtInvalid  bool         `json:"ytInvalid,omitempty"`
}

// LyricsState 当前曲目的歌词状态（随 Data 快照发布，低频变化）。服务端拥有
// 歌词获取/缓存/AI 标题识别；前端只消费状态与展示。
type LyricsState struct {
	TrackID string         `json:"trackId,omitempty"`
	Rev     uint64         `json:"rev,omitempty"` // 单调递增版本：前端据此跳过未变化的歌词重放
	Loading bool           `json:"loading,omitempty"`
	Lyrics  *lyrics.Lyrics `json:"lyrics,omitempty"`
	// Title/Artist 为当前曲目的展示标题覆盖（AI 识别或手动输入；空 = 用原始
	// 标题）。daemon 同时用它驱动 MPRIS Metadata。
	Title  string `json:"title,omitempty"`
	Artist string `json:"artist,omitempty"`
	// Offset 当前曲目累计歌词时间偏移（秒；换歌/重新获取/删除后归零），
	// 仅用于前端展示偏移量与多客户端一致。
	Offset float64 `json:"offset,omitempty"`
}

// Data 低变化频率的数据快照：队列、历史、播放列表、YTM 登录与同步映射。
type Data struct {
	Queue     queue.Snapshot   `json:"queue"`
	History   []history.Entry  `json:"history"`
	Playlists []playlists.List `json:"playlists"`
	YtLogin   ytm.LoginConfig  `json:"ytLogin"`
	YtSyncs   []ytm.SyncEntry  `json:"ytSyncs"`
	Lyrics    *LyricsState     `json:"lyrics,omitempty"`
}

// Snapshot 完整只读快照（初始状态/重连用）。
type Snapshot struct {
	State State `json:"state"`
	Data  Data  `json:"data"`
}

// Event 后端推送给前端的事件（可空字段联合）。
type Event struct {
	State        *State  `json:"state,omitempty"`
	Data         *Data   `json:"data,omitempty"`
	Notice       *Notice `json:"notice,omitempty"`
	Disconnected bool    `json:"disconnected,omitempty"`
}

// Backend 是前端唯一的数据与播放入口。本地模式由 service.Service 进程内实现，
// Linux daemon 模式由 ipc.Client 实现；两者语义一致。
//
// 约定：
//   - 播放/队列命令只表示「已受理」，最终结果经 State/Notice 推送体现；
//   - store 类命令返回最终成功/失败（错误文案由前端转成 toast）；
//   - YT 验证/同步/导入/刷新立即返回，完成结果经 State/Data/Notice 体现；
//   - Subscribe 建立时先推送当前 State 与 Data，随后增量推送变化与 Notice。
type Backend interface {
	// ---- 播放 ----
	PlayTrack(track model.Track) error
	PlayTracks(tracks []model.Track, startIndex int, title string) error
	TogglePlay() error
	Next() error
	Previous() error
	Seek(seconds float64) error
	CycleMode() error
	SetMode(mode queue.Mode) error

	// ---- 队列 ----
	AppendTrack(track model.Track) error
	AppendTracks(tracks []model.Track) error
	InsertNextTrack(track model.Track) error
	InsertNextTracks(tracks []model.Track) error
	QueuePlay(index int) error
	QueueDelete(index int) error
	QueueMove(from, to int) error
	QueueClear() error

	// ---- 历史 ----
	HistoryRemove(id, source string) error
	HistoryClear() error

	// ---- 播放列表 ----
	PlaylistLoad(name string, index int) error
	PlaylistCreate(name string) error
	PlaylistRename(oldName, newName string) error
	PlaylistDelete(name string) error
	PlaylistRemoveTrack(name string, index int) error
	PlaylistAddTracks(name string, tracks []model.Track) error
	PlaylistLocalImport(name string, tracks []model.Track) error

	// ---- YT Music ----
	YTSetLogin(cfg ytm.LoginConfig) error
	YTSetPastedLogin(text string) error
	YTLogout() error
	YTVerify() error
	YTSyncAll() error
	YTImport(url string) error
	YTRefresh(listName string) error

	// ---- 歌词（daemon 获取/缓存/AI 识别；前端只展示与发命令） ----
	LyricsRefresh() error                         // 强制刷新（AI 重新识别 + 清缓存）
	LyricsFetchManual(title, artist string) error // 按手动歌名/歌手获取（跳过 AI）
	LyricsDeleteCache() error                     // 删除当前曲目歌词缓存并清空展示
	LyricsShift(delta float64) error              // 累计时间偏移（秒）

	// ---- MPRIS 补充（无 MPRIS 的本地模式为 no-op） ----
	RefreshMetadata() error
	SetTrackDisplay(trackID, title, artist string) error

	// ---- 订阅与关闭 ----
	Snapshot() Snapshot
	Subscribe() (<-chan Event, func())
	Close() error
}
