package ui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"music-tui/model"
	"music-tui/search"
)

func searchWithCategories(t *testing.T, fa *fakeSearchAdapter) Model {
	t.Helper()
	m := newTestModel(t, newFakePlayer(), fa, nil)
	m, _ = update(m, tea.KeyPressMsg{Text: "4", Code: '4'})
	m, _ = update(m, tea.KeyPressMsg{Text: "民谣"})
	m, cmd := update(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	for _, msg := range execSearchCmds(cmd) {
		if res, ok := msg.(searchResultsMsg); ok {
			m, _ = update(m, res)
		}
	}
	return m
}

func TestSearchCategoriesDefaultSongsAndHideMissingArtists(t *testing.T) {
	m := searchWithCategories(t, &fakeSearchAdapter{
		tracks:    []model.Track{testTrack("t1")},
		playlists: []search.PlaylistResult{{ID: "PL1", Title: "民谣精选", Owner: "up", URL: "https://www.youtube.com/playlist?list=PL1"}},
	})
	if m.searchPage.category != searchCatSongs {
		t.Fatalf("默认分类 = %v, want 歌曲", m.searchPage.category)
	}
	view := m.searchPage.categoryTabsView()
	if !strings.Contains(view, "歌曲 1") || !strings.Contains(view, "播放列表 1") {
		t.Fatalf("分类标签缺少歌曲/播放列表: %q", view)
	}
	if strings.Contains(view, "歌手") {
		t.Fatalf("无歌手数据时不应展示歌手标签: %q", view)
	}
}

func TestSearchTabCyclesCategoriesAndPlaylistExpands(t *testing.T) {
	fa := &fakeSearchAdapter{
		tracks:         []model.Track{testTrack("t1")},
		playlists:      []search.PlaylistResult{{ID: "PL1", Title: "民谣精选", Owner: "up", URL: "https://www.youtube.com/playlist?list=PL1"}},
		artists:        []search.ArtistResult{{ID: "UC1", Name: "歌手甲", URL: "https://www.youtube.com/@singer"}},
		playlistTracks: []model.Track{testTrack("p1")},
		artistTracks: []model.Track{{
			ID: "a1", Title: "歌手歌曲", URL: "https://www.youtube.com/watch?v=a1", Source: "youtube",
		}},
	}
	m := searchWithCategories(t, fa)

	m, _ = update(m, tea.KeyPressMsg{Code: tea.KeyTab})
	if m.searchPage.category != searchCatPlaylists {
		t.Fatalf("Tab 后分类 = %v, want 播放列表", m.searchPage.category)
	}
	items := m.searchPage.list.Items()
	if len(items) != 1 {
		t.Fatalf("播放列表默认应收起: items=%d", len(items))
	}
	group, ok := items[0].(groupItem)
	if !ok || group.expanded {
		t.Fatalf("首项应为收起的播放列表分组: %+v", items[0])
	}

	// 首次展开：先进入加载态，异步结果到达后出现缩进子歌曲。
	m, cmd := update(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("首次展开应发起加载 cmd")
	}
	for _, msg := range execCmds(cmd) {
		m, _ = update(m, msg)
	}
	items = m.searchPage.list.Items()
	if len(items) != 2 {
		t.Fatalf("展开后应含分组+1 首子歌曲: items=%d", len(items))
	}
	child, ok := items[1].(trackItem)
	if !ok || !child.indent || child.track.ID != "p1" {
		t.Fatalf("子歌曲应缩进: %+v", items[1])
	}
	if !strings.HasPrefix(child.Title(), "  ") {
		t.Fatalf("子歌曲标题应缩进一格: %q", child.Title())
	}

	// 收起后子歌曲消失。
	m, _ = update(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if items = m.searchPage.list.Items(); len(items) != 1 {
		t.Fatalf("收起后 items=%d, want 1", len(items))
	}

	// Tab 到歌手并展开。
	m, _ = update(m, tea.KeyPressMsg{Code: tea.KeyTab})
	if m.searchPage.category != searchCatArtists {
		t.Fatalf("分类 = %v, want 歌手", m.searchPage.category)
	}
	m, cmd = update(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	for _, msg := range execCmds(cmd) {
		m, _ = update(m, msg)
	}
	items = m.searchPage.list.Items()
	if len(items) != 2 {
		t.Fatalf("歌手展开后 items=%d, want 2", len(items))
	}
	if child, ok := items[1].(trackItem); !ok || !child.indent || child.track.Artist != "歌手甲" {
		t.Fatalf("歌手子歌曲应补歌手名并缩进: %+v", items[1])
	}
}

func TestSearchEnterPlaysChildTrack(t *testing.T) {
	fa := &fakeSearchAdapter{
		tracks:         []model.Track{testTrack("t1")},
		playlists:      []search.PlaylistResult{{ID: "PL1", Title: "民谣精选", URL: "https://www.youtube.com/playlist?list=PL1"}},
		playlistTracks: []model.Track{testTrack("p1")},
	}
	m := searchWithCategories(t, fa)
	m, _ = update(m, tea.KeyPressMsg{Code: tea.KeyTab})
	m, cmd := update(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	for _, msg := range execCmds(cmd) {
		m, _ = update(m, msg)
	}
	m, _ = update(m, tea.KeyPressMsg{Code: tea.KeyDown}) // 选中子歌曲
	m, cmd = update(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	var selected trackSelectedMsg
	for _, msg := range execCmds(cmd) {
		if sm, ok := msg.(trackSelectedMsg); ok {
			selected = sm
		}
	}
	if selected.track.ID != "p1" {
		t.Fatalf("子歌曲 Enter 应播放 p1, got %q", selected.track.ID)
	}
}

func TestSearchCategoryClickSwitches(t *testing.T) {
	fa := &fakeSearchAdapter{
		tracks:    []model.Track{testTrack("t1")},
		playlists: []search.PlaylistResult{{ID: "PL1", Title: "民谣精选", URL: "https://www.youtube.com/playlist?list=PL1"}},
	}
	m := searchWithCategories(t, fa)
	var x int
	for _, seg := range m.searchPage.categorySegments() {
		if seg.category == searchCatPlaylists {
			x = seg.col + seg.width/2
		}
	}
	// 页面从屏幕第 3 行开始：分类标签在第 2 行 → 屏幕 Y=5。
	m, _ = update(m, tea.MouseClickMsg{X: x, Y: 5, Button: tea.MouseLeft})
	if m.searchPage.category != searchCatPlaylists {
		t.Fatalf("点击播放列表标签后分类 = %v", m.searchPage.category)
	}
}

func TestSearchChildTrackPPlaysDirectly(t *testing.T) {
	fa := &fakeSearchAdapter{
		tracks:         []model.Track{testTrack("t1")},
		playlists:      []search.PlaylistResult{{ID: "PL1", Title: "民谣精选", URL: "https://www.youtube.com/playlist?list=PL1"}},
		playlistTracks: []model.Track{testTrack("p1")},
	}
	m := searchWithCategories(t, fa)
	m, _ = update(m, tea.KeyPressMsg{Code: tea.KeyTab})
	m, cmd := update(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	for _, msg := range execCmds(cmd) {
		m, _ = update(m, msg)
	}
	m, _ = update(m, tea.KeyPressMsg{Code: tea.KeyDown})
	m, cmd = update(m, tea.KeyPressMsg{Text: "p", Code: 'p'})
	var selected trackSelectedMsg
	for _, msg := range execCmds(cmd) {
		if sm, ok := msg.(trackSelectedMsg); ok {
			selected = sm
		}
	}
	if selected.track.ID != "p1" {
		t.Fatalf("子歌曲 p 应直接播放 p1, got %q", selected.track.ID)
	}
}

func TestSearchChildTrackAAddsToNewPlaylist(t *testing.T) {
	fa := &fakeSearchAdapter{
		tracks:         []model.Track{testTrack("t1")},
		playlists:      []search.PlaylistResult{{ID: "PL1", Title: "民谣精选", URL: "https://www.youtube.com/playlist?list=PL1"}},
		playlistTracks: []model.Track{testTrack("p1")},
	}
	m := searchWithCategories(t, fa)
	m, _ = update(m, tea.KeyPressMsg{Code: tea.KeyTab})
	m, cmd := update(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	for _, msg := range execCmds(cmd) {
		m, _ = update(m, msg)
	}
	m, _ = update(m, tea.KeyPressMsg{Code: tea.KeyDown})
	m, _ = update(m, tea.KeyPressMsg{Text: "a", Code: 'a'})
	if m.plPicker == nil {
		t.Fatal("子歌曲按 a 应打开“添加到”选择器")
	}
	if m.plPicker.track.ID != "p1" {
		t.Fatalf("选择器曲目 = %q, want p1", m.plPicker.track.ID)
	}
	// 无既有列表：下一首播放 → 当前播放队列 → ＋ 新建列表。
	m, _ = update(m, tea.KeyPressMsg{Code: tea.KeyDown})
	m, _ = update(m, tea.KeyPressMsg{Code: tea.KeyDown})
	m, _ = update(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if !m.plPicker.naming {
		t.Fatal("选中“＋ 新建列表”后应进入命名输入")
	}
	m, _ = update(m, tea.KeyPressMsg{Text: "我的收藏"})
	m, _ = update(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.plPicker != nil {
		t.Fatal("创建成功后选择器应关闭")
	}
	trs := m.pl.Tracks("我的收藏")
	if len(trs) != 1 || trs[0].ID != "p1" {
		t.Fatalf("新建列表应包含子歌曲 p1: %+v", trs)
	}
}

// 播放列表分组 p：未展开也直接拉取整列表并从第一首开始播放。
func TestSearchPlaylistGroupPPlaysWholeList(t *testing.T) {
	fa := &fakeSearchAdapter{
		tracks:         []model.Track{testTrack("t1")},
		playlists:      []search.PlaylistResult{{ID: "PL1", Title: "民谣精选", URL: "https://www.youtube.com/playlist?list=PL1"}},
		playlistTracks: []model.Track{testTrack("p1"), testTrack("p2")},
	}
	fp := newFakePlayer()
	m := newTestModel(t, fp, fa, nil)
	m, _ = update(m, tea.KeyPressMsg{Text: "4", Code: '4'})
	m, _ = update(m, tea.KeyPressMsg{Text: "民谣"})
	m, cmd := update(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	for _, msg := range execSearchCmds(cmd) {
		m, _ = update(m, msg)
	}
	m, _ = update(m, tea.KeyPressMsg{Code: tea.KeyTab})

	m, cmd = update(m, tea.KeyPressMsg{Text: "p", Code: 'p'})
	for _, msg := range execCmds(cmd) {
		m, _ = update(m, msg)
	}
	if m.queue.Len() != 2 {
		t.Fatalf("整列表播放后队列 = %d 首, want 2", m.queue.Len())
	}
	if fp.playCount() != 1 || fp.lastPlayed() != testTrack("p1").URL {
		t.Fatalf("应从第一首开始播放: playCount=%d lastPlayed=%q", fp.playCount(), fp.lastPlayed())
	}
	if m.current != pageHome {
		t.Fatalf("播放后应回首页, current=%v", m.current)
	}
}

// 播放列表分组 a：整列表打开“添加到”，可选择“＋ 新建列表”创建本地列表。
func TestSearchPlaylistGroupACreatesLocalPlaylist(t *testing.T) {
	fa := &fakeSearchAdapter{
		tracks:         []model.Track{testTrack("t1")},
		playlists:      []search.PlaylistResult{{ID: "PL1", Title: "民谣精选", URL: "https://www.youtube.com/playlist?list=PL1"}},
		playlistTracks: []model.Track{testTrack("p1"), testTrack("p2")},
	}
	m := newTestModel(t, newFakePlayer(), fa, nil)
	m, _ = update(m, tea.KeyPressMsg{Text: "4", Code: '4'})
	m, _ = update(m, tea.KeyPressMsg{Text: "民谣"})
	m, cmd := update(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	for _, msg := range execSearchCmds(cmd) {
		m, _ = update(m, msg)
	}
	m, _ = update(m, tea.KeyPressMsg{Code: tea.KeyTab})

	m, cmd = update(m, tea.KeyPressMsg{Text: "a", Code: 'a'})
	for _, msg := range execCmds(cmd) {
		m, _ = update(m, msg)
	}
	if m.plPicker == nil {
		t.Fatal("整列表按 a 应打开“添加到”选择器")
	}
	if got := len(m.plPicker.allTracks()); got != 2 {
		t.Fatalf("选择器应携带整列表 2 首, got %d", got)
	}
	if !strings.Contains(m.plPicker.list.Title, "2 首") {
		t.Errorf("选择器标题 = %q, want 含 2 首", m.plPicker.list.Title)
	}
	// 下一首播放 → 当前播放队列 → ＋ 新建列表
	m, _ = update(m, tea.KeyPressMsg{Code: tea.KeyDown})
	m, _ = update(m, tea.KeyPressMsg{Code: tea.KeyDown})
	m, _ = update(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if !m.plPicker.naming {
		t.Fatal("选中“＋ 新建列表”后应进入命名输入")
	}
	m, _ = update(m, tea.KeyPressMsg{Text: "平台收藏"})
	m, _ = update(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.plPicker != nil {
		t.Fatal("创建成功后选择器应关闭")
	}
	trs := m.pl.Tracks("平台收藏")
	if len(trs) != 2 || trs[0].ID != "p1" || trs[1].ID != "p2" {
		t.Fatalf("新建本地列表应包含整列表歌曲: %+v", trs)
	}
}

// 歌手分组 p：拉取歌手歌曲后整列表播放。
func TestSearchArtistGroupPPlaysWholeList(t *testing.T) {
	fa := &fakeSearchAdapter{
		tracks:       []model.Track{testTrack("t1")},
		artists:      []search.ArtistResult{{ID: "UC1", Name: "歌手甲", URL: "https://www.youtube.com/@singer"}},
		artistTracks: []model.Track{testTrack("a1"), testTrack("a2")},
	}
	fp := newFakePlayer()
	m := newTestModel(t, fp, fa, nil)
	m, _ = update(m, tea.KeyPressMsg{Text: "4", Code: '4'})
	m, _ = update(m, tea.KeyPressMsg{Text: "民谣"})
	m, cmd := update(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	for _, msg := range execSearchCmds(cmd) {
		m, _ = update(m, msg)
	}
	m, _ = update(m, tea.KeyPressMsg{Code: tea.KeyTab}) // 歌曲 → 歌手
	m, cmd = update(m, tea.KeyPressMsg{Text: "p", Code: 'p'})
	for _, msg := range execCmds(cmd) {
		m, _ = update(m, msg)
	}
	if m.queue.Len() != 2 || fp.lastPlayed() != testTrack("a1").URL {
		t.Fatalf("歌手整列表播放异常: queue=%d lastPlayed=%q", m.queue.Len(), fp.lastPlayed())
	}
}
