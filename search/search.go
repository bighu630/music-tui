// Package search 定义搜索适配器接口与 YouTube 实现。
package search

import (
	"context"

	"music-tui/model"
)

// SearchAdapter 是音乐搜索适配器接口；未来新增来源（如网易云）
// 只需再实现一个适配器。
type SearchAdapter interface {
	// Search 按关键词搜索，返回歌曲列表；ctx 用于超时与取消。
	Search(ctx context.Context, query string) ([]model.Track, error)
	// SearchAll 按关键词搜索歌曲、平台播放列表与歌手。播放列表/歌手为空时
	// 调用方隐藏对应分类。
	SearchAll(ctx context.Context, query string) (Results, error)
	// FetchPlaylist 拉取远端歌单内容（标题 + 歌曲列表）；ctx 用于超时与取消。
	FetchPlaylist(ctx context.Context, playlistURL string, cookies CookieArgs) (model.Playlist, error)
	// FetchArtistTracks 拉取歌手（频道）的代表歌曲；limit 为条数上限。
	FetchArtistTracks(ctx context.Context, artistURL string, limit int) ([]model.Track, error)
}

// Results 是一次搜索的分类结果。
type Results struct {
	Tracks    []model.Track
	Playlists []PlaylistResult
	Artists   []ArtistResult
}

// PlaylistResult 是平台搜索结果中的播放列表条目。
type PlaylistResult struct {
	ID    string
	Title string
	Owner string
	URL   string
}

// ArtistResult 是平台搜索结果中的歌手（频道）条目。
type ArtistResult struct {
	ID        string
	Name      string
	URL       string
	Followers int64
}

// CookieArgs 传给 yt-dlp 的 cookie 参数（File 优先于 FromBrowser）。
type CookieArgs struct {
	FromBrowser string // --cookies-from-browser 值（保留备用）
	File        string // --cookies 文件路径
}
