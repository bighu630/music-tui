package search

import (
	"context"
	"runtime"
	"testing"
)

// 视频条目的 channel_url/uploader_url 也指向频道，不能被当成歌手分类。
func TestCategoryParsingKeepsVideosAsTracks(t *testing.T) {
	entries := []ytdlpEntry{
		{ID: "v1", Title: "song", URL: "https://www.youtube.com/watch?v=v1", ChannelURL: "https://www.youtube.com/channel/UC1", UploaderURL: "https://www.youtube.com/@one", Channel: "歌手甲"},
		{ID: "PL1", Title: "民谣列表", URL: "https://www.youtube.com/playlist?list=PL1", Channel: "上传者"},
		{ID: "UC1", Title: "歌手甲", URL: "https://www.youtube.com/channel/UC1", Channel: "歌手甲", ChannelURL: "https://www.youtube.com/channel/UC1", ChannelFollowerCount: 100},
	}
	if tracks := tracksFromEntries(entries); len(tracks) != 1 || tracks[0].ID != "v1" {
		t.Fatalf("tracks = %+v, want 仅视频条目", tracks)
	}
	pls := playlistsFromEntries(entries)
	if len(pls) != 1 || pls[0].ID != "PL1" || pls[0].Owner != "上传者" {
		t.Fatalf("playlists = %+v", pls)
	}
	artists := artistsFromEntries(entries)
	if len(artists) != 1 || artists[0].Name != "歌手甲" || artists[0].Followers != 100 {
		t.Fatalf("artists = %+v", artists)
	}
}

func TestCategoryParsingDedupes(t *testing.T) {
	entries := []ytdlpEntry{
		{ID: "PL1", Title: "A", URL: "https://www.youtube.com/playlist?list=PL1"},
		{ID: "PL1", Title: "A again", URL: "https://www.youtube.com/playlist?list=PL1"},
		{ID: "UC1", Title: "C", URL: "https://www.youtube.com/@c", Channel: "C"},
		{ID: "UC1", Title: "C again", URL: "https://www.youtube.com/@c", Channel: "C"},
	}
	if got := len(playlistsFromEntries(entries)); got != 1 {
		t.Fatalf("播放列表去重后 = %d, want 1", got)
	}
	if got := len(artistsFromEntries(entries)); got != 1 {
		t.Fatalf("歌手去重后 = %d, want 1", got)
	}
}

func TestParseYTDLPEntriesSkipsGarbage(t *testing.T) {
	raw := "WARNING: not json\n" + `{"id":"v1","title":"x"}` + "\n"
	entries, err := parseYTDLPEntries([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
	tracks, _ := parseYTDLPOutput([]byte(raw))
	if len(tracks) != 1 || tracks[0].ID != "v1" {
		t.Fatalf("tracks = %+v", tracks)
	}
}

func TestSearchAllRunsThreeCategories(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 无法执行 POSIX sh 假 yt-dlp 脚本（%1 not a valid Win32 application），skip")
	}
	a := NewYouTubeAdapter(writeScript(t, `#!/bin/sh
case "$*" in
*EgIQAw*) cat <<'EOF'
{"id":"PL1","title":"民谣列表","url":"https://www.youtube.com/playlist?list=PL1","channel":"up"}
EOF
;;
*EgIQAg*) cat <<'EOF'
{"_type":"url","id":"UC1","title":"歌手甲","url":"https://www.youtube.com/channel/UC1","channel":"歌手甲","channel_follower_count":12}
EOF
;;
*) cat <<'EOF'
{"id":"v1","title":"歌曲","url":"https://www.youtube.com/watch?v=v1","channel":"歌手甲","channel_url":"https://www.youtube.com/channel/UC1"}
EOF
;;
esac
`))
	res, err := a.SearchAll(context.Background(), "民谣")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Tracks) != 1 || len(res.Playlists) != 1 || len(res.Artists) != 1 {
		t.Fatalf("分类结果 = %d/%d/%d, want 1/1/1", len(res.Tracks), len(res.Playlists), len(res.Artists))
	}
	if res.Playlists[0].Owner != "up" || res.Artists[0].Followers != 12 {
		t.Fatalf("playlist=%+v artist=%+v", res.Playlists[0], res.Artists[0])
	}
}
