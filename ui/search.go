package ui

import (
	"context"
	"fmt"
	"strings"
	"time"

	"charm.land/bubbles/v2/list"
	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"music-tui/model"
	"music-tui/search"
)

// searchState 搜索页状态。
type searchState int

const (
	searchIdle    searchState = iota // 未搜索
	searchLoading                    // 搜索中
	searchDone                       // 有结果/错误/空（已失焦输入框）
)

// searchCategory 搜索页结果分类标签。
type searchCategory int

const (
	searchCatSongs     searchCategory = iota // 歌曲（默认）
	searchCatPlaylists                       // 平台播放列表
	searchCatArtists                         // 歌手
)

// searchResultsMsg 搜索结果（search 页 cmd 产出，root 路由回 search 页）。
type searchResultsMsg struct {
	tracks    []model.Track
	playlists []search.PlaylistResult
	artists   []search.ArtistResult
	err       error
}

// playlistTracksMsg 播放列表展开结果。
type playlistTracksMsg struct {
	id     string
	tracks []model.Track
	err    error
	play   bool
	add    bool
	title  string
}

// artistTracksMsg 歌手展开结果。
type artistTracksMsg struct {
	id     string
	tracks []model.Track
	err    error
	play   bool
	add    bool
	title  string
}

// trackItem 适配 list.Item：标题 - 作者 · 时长（单行）；indent 用于分组
// 展开后的子歌曲缩进。
type trackItem struct {
	track  model.Track
	indent bool
}

func (i trackItem) Title() string {
	line := formatTrackLine(i.track.Title, i.track.Artist, formatTrackDuration(i.track.Duration))
	if i.indent {
		line = "  " + line
	}
	return line
}
func (i trackItem) Description() string { return "" }
func (i trackItem) FilterValue() string { return i.track.Title + " " + i.track.Artist }

// groupItem 是播放列表/歌手分组的可展开行。
type groupItem struct {
	category searchCategory
	index    int
	title    string
	details  string
	expanded bool
	loading  bool
	failed   bool
}

func (i groupItem) Title() string {
	marker := "▸"
	if i.expanded {
		marker = "▾"
	}
	line := marker + " " + i.title
	if i.details != "" {
		line += " · " + i.details
	}
	switch {
	case i.loading:
		line += "  加载中…"
	case i.failed:
		line += "  加载失败"
	}
	return line
}
func (i groupItem) Description() string { return "" }
func (i groupItem) FilterValue() string { return i.title + " " + i.details }

// playlistNode 平台播放列表的展开状态。
type playlistNode struct {
	item     search.PlaylistResult
	expanded bool
	loading  bool
	loaded   bool
	tracks   []model.Track
	err      string
}

// artistNode 歌手的展开状态。
type artistNode struct {
	item     search.ArtistResult
	expanded bool
	loading  bool
	loaded   bool
	tracks   []model.Track
	err      string
}

// searchModel 搜索页：输入框 + 分类标签 + 结果列表 + 加载/空/错误态。
type searchModel struct {
	adapter search.SearchAdapter

	input   textinput.Model
	list    list.Model
	spinner spinner.Model

	state    searchState
	err      string
	results  []model.Track
	category searchCategory
	// playlists/artists 保留展开状态与按需加载的子歌曲。
	playlists []playlistNode
	artists   []artistNode

	width, height int
}

func newSearchModel(adapter search.SearchAdapter) searchModel {
	delegate := list.NewDefaultDelegate()
	delegate.ShowDescription = false // 单行条目（标题 - 作者 · 时长）
	delegate.Styles.NormalTitle = delegate.Styles.NormalTitle.Foreground(lipgloss.Color("252"))
	delegate.Styles.DimmedTitle = lipgloss.NewStyle().Foreground(lipgloss.Color("240")).Padding(0, 0, 0, 2)
	l := list.New(nil, delegate, 80, 24)
	s := l.Styles
	s.ActivePaginationDot = s.ActivePaginationDot.Foreground(lipgloss.Color("212"))
	s.InactivePaginationDot = s.InactivePaginationDot.Foreground(lipgloss.Color("240"))
	l.Styles = s
	l.Title = "歌曲"
	l.SetShowHelp(false)
	l.SetFilteringEnabled(false)
	l.SetShowStatusBar(false)

	ti := textinput.New()
	ti.Placeholder = "输入关键词，Enter 搜索"
	ti.CharLimit = 120
	ti.Focus()

	return searchModel{
		adapter: adapter,
		input:   ti,
		list:    l,
		spinner: spinner.New(spinner.WithSpinner(spinner.Dot), spinner.WithStyle(lipgloss.NewStyle().Foreground(lipgloss.Color("63")))),
		state:   searchIdle,
	}
}

// typing 返回输入框是否聚焦（聚焦时空格/q/p 让位给输入；数字 1-5
// 仍由 root 全局切页，其余数字字符由输入框消费）。
func (s searchModel) typing() bool { return s.input.Focused() }

// selectedTrack 返回当前选中的搜索结果（供全局 a 键添加到播放列表）；
// 分组行不是歌曲，返回 false。
func (s searchModel) selectedTrack() (model.Track, bool) {
	if s.state != searchDone {
		return model.Track{}, false
	}
	if item, ok := s.list.SelectedItem().(trackItem); ok {
		return item.track, true
	}
	return model.Track{}, false
}

// availableCategories 返回当前结果中可切换的分类：歌曲恒有；播放列表/歌手
// 只有平台返回数据时才出现。
func (s searchModel) availableCategories() []searchCategory {
	cats := []searchCategory{searchCatSongs}
	if len(s.playlists) > 0 {
		cats = append(cats, searchCatPlaylists)
	}
	if len(s.artists) > 0 {
		cats = append(cats, searchCatArtists)
	}
	return cats
}

// canCycleCategory 判断 Tab 是否应切换搜索分类而不是切页：已出结果、
// 输入框失焦、且存在多个分类。
func (s searchModel) canCycleCategory() bool {
	return s.state == searchDone && s.err == "" && !s.typing() && len(s.availableCategories()) > 1
}

// cycleCategory 在可用分类间循环切换。
func (s searchModel) cycleCategory(delta int) searchModel {
	cats := s.availableCategories()
	idx := 0
	for i, c := range cats {
		if c == s.category {
			idx = i
			break
		}
	}
	idx = (idx + delta + len(cats)) % len(cats)
	return s.setCategory(cats[idx])
}

// setCategory 切换分类并重建列表（选择回到首项）。
func (s searchModel) setCategory(cat searchCategory) searchModel {
	s.category = cat
	s.list.Select(0)
	return s.rebuildItems()
}

func (s searchModel) categoryTitle(cat searchCategory) string {
	switch cat {
	case searchCatPlaylists:
		return "播放列表"
	case searchCatArtists:
		return "歌手"
	default:
		return "歌曲"
	}
}

// categorySegments 计算分类标签的渲染信息（渲染与鼠标命中共用）。
type categorySeg struct {
	category searchCategory
	label    string
	col      int
	width    int
}

func (s searchModel) categorySegments() []categorySeg {
	counts := map[searchCategory]int{
		searchCatSongs:     len(s.results),
		searchCatPlaylists: len(s.playlists),
		searchCatArtists:   len(s.artists),
	}
	var segs []categorySeg
	col := 0
	for _, cat := range s.availableCategories() {
		label := fmt.Sprintf("%s %d", s.categoryTitle(cat), counts[cat])
		style := tabInactiveStyle
		if cat == s.category {
			style = tabStyle
		}
		rendered := style.Render(label)
		segs = append(segs, categorySeg{category: cat, label: rendered, col: col, width: ansi.StringWidth(rendered)})
		col += ansi.StringWidth(rendered) + 3
	}
	return segs
}

func (s searchModel) categoryTabsView() string {
	var sb strings.Builder
	for i, seg := range s.categorySegments() {
		if i > 0 {
			sb.WriteString("   ")
		}
		sb.WriteString(seg.label)
	}
	return sb.String()
}

// Update 处理搜索页局部按键。
func (s searchModel) Update(msg tea.Msg) (searchModel, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.MouseMsg:
		if s.state == searchDone && s.err == "" {
			if click, ok := msg.(tea.MouseClickMsg); ok && click.Mouse().Button == tea.MouseLeft {
				// 页面从屏幕第 3 行开始（0 基）：输入框 0、空行 1、分类标签 2。
				if pageY := click.Mouse().Y - 3; pageY == 2 {
					if cat, ok := s.categoryAt(click.Mouse().X); ok {
						return s.setCategory(cat), nil
					}
				}
			}
		}
	case tea.KeyPressMsg:
		switch msg.String() {
		case "enter":
			if s.state == searchLoading {
				return s, nil
			}
			if s.typing() {
				query := strings.TrimSpace(s.input.Value())
				if query == "" {
					return s, nil
				}
				s.state = searchLoading
				s.err = ""
				return s, s.doSearch(query)
			}
			return s.enterSelected()
		case "p":
			// 输入框聚焦时 p 是输入字符（走下方 typing 分支插入）
			if s.typing() {
				break
			}
			return s.playSelected()
		case "esc":
			if !s.typing() {
				// 从结果/空结果态退回输入框：清空结果列表，回到干净的未搜索态
				// （输入框文字保留，可直接 Enter 重新搜索）。
				s.state = searchIdle
				s.err = ""
				s.results = nil
				s.playlists = nil
				s.artists = nil
				s.category = searchCatSongs
				s.list.SetItems(nil)
				return s, s.input.Focus()
			}
			return s, nil
		}
	}
	if s.typing() {
		var cmd tea.Cmd
		s.input, cmd = s.input.Update(msg)
		return s, cmd
	}
	var cmd tea.Cmd
	s.list, cmd = s.list.Update(msg)
	return s, cmd
}

// categoryAt 返回分类标签行横坐标命中的分类。
func (s searchModel) categoryAt(x int) (searchCategory, bool) {
	for _, seg := range s.categorySegments() {
		if x >= seg.col && x < seg.col+seg.width {
			return seg.category, true
		}
	}
	return 0, false
}

// enterSelected 处理 Enter：歌曲播放；分组行展开/收起（首次展开时异步加载）。
func (s searchModel) enterSelected() (searchModel, tea.Cmd) {
	switch item := s.list.SelectedItem().(type) {
	case trackItem:
		return s, emitTrackSelected(item.track)
	case groupItem:
		if item.category == searchCatPlaylists {
			return s.togglePlaylist(item.index)
		}
		return s.toggleArtist(item.index)
	}
	return s, nil
}

// playSelected 处理 p：歌曲直接播放；分组行播放整个列表
// （未加载时先拉取，完成后再播放）。
func (s searchModel) playSelected() (searchModel, tea.Cmd) {
	switch item := s.list.SelectedItem().(type) {
	case trackItem:
		return s, emitTrackSelected(item.track)
	case groupItem:
		if item.category == searchCatPlaylists {
			return s.playPlaylist(item.index)
		}
		return s.playArtist(item.index)
	}
	return s, nil
}

func (s searchModel) playPlaylist(index int) (searchModel, tea.Cmd) {
	if index < 0 || index >= len(s.playlists) {
		return s, nil
	}
	node := s.playlists[index]
	if node.loaded {
		if len(node.tracks) == 0 {
			return s, nil
		}
		return s, emitPlayTracks(node.tracks, node.item.Title)
	}
	if node.loading {
		return s, nil
	}
	s.playlists[index].expanded = true
	s.playlists[index].loading = true
	s.playlists[index].err = ""
	return s.rebuildItems(), loadPlaylistTracksCmd(s.adapter, node.item, true, false)
}

func (s searchModel) playArtist(index int) (searchModel, tea.Cmd) {
	if index < 0 || index >= len(s.artists) {
		return s, nil
	}
	node := s.artists[index]
	if node.loaded {
		if len(node.tracks) == 0 {
			return s, nil
		}
		return s, emitPlayTracks(node.tracks, node.item.Name)
	}
	if node.loading {
		return s, nil
	}
	s.artists[index].expanded = true
	s.artists[index].loading = true
	s.artists[index].err = ""
	return s.rebuildItems(), loadArtistTracksCmd(s.adapter, node.item, true, false)
}

// addSelectedGroup 处理分组行上的全局 a：整列表添加到本地播放列表。
// 已加载 → 打开批量“添加到”选择器；未加载 → 先拉取再打开。
// 选中歌曲时返回 ok=false，交回单曲添加路径。
func (s searchModel) addSelectedGroup() (searchModel, tea.Cmd, bool) {
	item, ok := s.list.SelectedItem().(groupItem)
	if !ok {
		return s, nil, false
	}
	if item.category == searchCatPlaylists {
		node := s.playlists[item.index]
		if node.loaded {
			if len(node.tracks) == 0 {
				return s, emitOpenAddPicker(nil, node.item.Title), true
			}
			return s, emitOpenAddPicker(node.tracks, node.item.Title), true
		}
		if node.loading {
			return s, nil, true
		}
		s.playlists[item.index].expanded = true
		s.playlists[item.index].loading = true
		s.playlists[item.index].err = ""
		return s.rebuildItems(), loadPlaylistTracksCmd(s.adapter, node.item, false, true), true
	}
	node := s.artists[item.index]
	if node.loaded {
		if len(node.tracks) == 0 {
			return s, emitOpenAddPicker(nil, node.item.Name), true
		}
		return s, emitOpenAddPicker(node.tracks, node.item.Name), true
	}
	if node.loading {
		return s, nil, true
	}
	s.artists[item.index].expanded = true
	s.artists[item.index].loading = true
	s.artists[item.index].err = ""
	return s.rebuildItems(), loadArtistTracksCmd(s.adapter, node.item, false, true), true
}

func (s searchModel) togglePlaylist(index int) (searchModel, tea.Cmd) {
	if index < 0 || index >= len(s.playlists) {
		return s, nil
	}
	node := s.playlists[index]
	if node.expanded {
		s.playlists[index].expanded = false
		return s.rebuildItems(), nil
	}
	if !node.loaded && !node.loading {
		s.playlists[index].expanded = true
		s.playlists[index].loading = true
		s.playlists[index].err = ""
		return s.rebuildItems(), loadPlaylistTracksCmd(s.adapter, node.item, false, false)
	}
	s.playlists[index].expanded = true
	return s.rebuildItems(), nil
}

func (s searchModel) toggleArtist(index int) (searchModel, tea.Cmd) {
	if index < 0 || index >= len(s.artists) {
		return s, nil
	}
	node := s.artists[index]
	if node.expanded {
		s.artists[index].expanded = false
		return s.rebuildItems(), nil
	}
	if !node.loaded && !node.loading {
		s.artists[index].expanded = true
		s.artists[index].loading = true
		s.artists[index].err = ""
		return s.rebuildItems(), loadArtistTracksCmd(s.adapter, node.item, false, false)
	}
	s.artists[index].expanded = true
	return s.rebuildItems(), nil
}

// tick 由 root 在 spinner.TickMsg 时调用。
func (s searchModel) tick(msg tea.Msg) searchModel {
	s.spinner, _ = s.spinner.Update(msg)
	return s
}

// doSearch 异步执行分类搜索（适配器 20s 总超时，外层 25s 兜底）。
func (s searchModel) doSearch(query string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		res, err := s.adapter.SearchAll(ctx, query)
		return searchResultsMsg{tracks: res.Tracks, playlists: res.Playlists, artists: res.Artists, err: err}
	}
}

// loadPlaylistTracksCmd 拉取播放列表歌曲；play/add 标记结果到达后的动作。
func loadPlaylistTracksCmd(adapter search.SearchAdapter, item search.PlaylistResult, play, add bool) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		pl, err := adapter.FetchPlaylist(ctx, item.URL, search.CookieArgs{})
		return playlistTracksMsg{id: item.ID, tracks: pl.Tracks, err: err, play: play, add: add, title: item.Title}
	}
}

// loadArtistTracksCmd 拉取歌手歌曲；play/add 标记结果到达后的动作。
func loadArtistTracksCmd(adapter search.SearchAdapter, item search.ArtistResult, play, add bool) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		tracks, err := adapter.FetchArtistTracks(ctx, item.URL, 15)
		if err == nil {
			for i := range tracks {
				if tracks[i].Artist == "" {
					tracks[i].Artist = item.Name
				}
			}
		}
		return artistTracksMsg{id: item.ID, tracks: tracks, err: err, play: play, add: add, title: item.Name}
	}
}

// withResults 应用搜索结果（root 路由；无论结果如何都让输入框失焦，
// 使 ↑↓ 操作列表、空格/数字等恢复全局语义）。默认分类始终为歌曲。
func (s searchModel) withResults(msg searchResultsMsg) searchModel {
	s.state = searchDone
	s.err = ""
	s.category = searchCatSongs
	if msg.err != nil {
		s.err = msg.err.Error()
		s.results = nil
		s.playlists = nil
		s.artists = nil
		s.list.SetItems(nil)
		s.input.Focus()
		return s
	}
	s.results = msg.tracks
	s.playlists = make([]playlistNode, 0, len(msg.playlists))
	for _, pl := range msg.playlists {
		s.playlists = append(s.playlists, playlistNode{item: pl})
	}
	s.artists = make([]artistNode, 0, len(msg.artists))
	for _, ar := range msg.artists {
		s.artists = append(s.artists, artistNode{item: ar})
	}
	s.input.Blur()
	s.list.Select(0)
	return s.rebuildItems()
}

// withPlaylistTracks 应用播放列表展开结果。
func (s searchModel) withPlaylistTracks(msg playlistTracksMsg) searchModel {
	for i := range s.playlists {
		if s.playlists[i].item.ID != msg.id {
			continue
		}
		s.playlists[i].loading = false
		s.playlists[i].loaded = msg.err == nil
		s.playlists[i].tracks = msg.tracks
		s.playlists[i].err = ""
		if msg.err != nil {
			s.playlists[i].err = msg.err.Error()
		}
		break
	}
	return s.rebuildItems()
}

// withArtistTracks 应用歌手展开结果。
func (s searchModel) withArtistTracks(msg artistTracksMsg) searchModel {
	for i := range s.artists {
		if s.artists[i].item.ID != msg.id {
			continue
		}
		s.artists[i].loading = false
		s.artists[i].loaded = msg.err == nil
		s.artists[i].tracks = msg.tracks
		s.artists[i].err = ""
		if msg.err != nil {
			s.artists[i].err = msg.err.Error()
		}
		break
	}
	return s.rebuildItems()
}

// rebuildItems 按当前分类重建列表，并尽量保留原选中项。
func (s searchModel) rebuildItems() searchModel {
	key := itemKey(s.list.SelectedItem())
	s.list.Title = s.categoryTitle(s.category)
	items := s.itemsForCategory()
	s.list.SetItems(items)
	if key != "" {
		for i, item := range items {
			if itemKey(item) == key {
				s.list.Select(i)
				break
			}
		}
	}
	return s
}

func (s searchModel) itemsForCategory() []list.Item {
	switch s.category {
	case searchCatPlaylists:
		items := make([]list.Item, 0, len(s.playlists))
		for i, node := range s.playlists {
			items = append(items, groupItem{
				category: searchCatPlaylists,
				index:    i,
				title:    node.item.Title,
				details:  node.item.Owner,
				expanded: node.expanded,
				loading:  node.loading,
				failed:   node.err != "",
			})
			if node.expanded && !node.loading {
				for _, tr := range node.tracks {
					items = append(items, trackItem{track: tr, indent: true})
				}
			}
		}
		return items
	case searchCatArtists:
		items := make([]list.Item, 0, len(s.artists))
		for i, node := range s.artists {
			details := ""
			if node.item.Followers > 0 {
				details = fmt.Sprintf("%d 粉丝", node.item.Followers)
			}
			items = append(items, groupItem{
				category: searchCatArtists,
				index:    i,
				title:    node.item.Name,
				details:  details,
				expanded: node.expanded,
				loading:  node.loading,
				failed:   node.err != "",
			})
			if node.expanded && !node.loading {
				for _, tr := range node.tracks {
					items = append(items, trackItem{track: tr, indent: true})
				}
			}
		}
		return items
	default:
		items := make([]list.Item, 0, len(s.results))
		for _, tr := range s.results {
			items = append(items, trackItem{track: tr})
		}
		return items
	}
}

// itemKey 返回列表项稳定标识（用于重建后恢复选中）。
func itemKey(item list.Item) string {
	switch it := item.(type) {
	case trackItem:
		return "t:" + it.track.ID
	case groupItem:
		return fmt.Sprintf("g:%d:%d", it.category, it.index)
	}
	return ""
}

// setSize 响应窗口尺寸变化。
func (s searchModel) setSize(width, height int) searchModel {
	s.width, s.height = width, height
	s.input.SetWidth(width - 6)
	if s.input.Width() < 10 {
		s.input.SetWidth(10)
	}
	listHeight := height - 7 // 输入框 + 空行 + 分类标签 + 空行 + 提示
	if listHeight < 1 {
		listHeight = 1
	}
	s.list.SetSize(width, listHeight)
	return s
}

// view 渲染搜索页。
func (s searchModel) view() string {
	var sb strings.Builder
	sb.WriteString(s.input.View())
	sb.WriteString("\n\n")
	switch s.state {
	case searchLoading:
		sb.WriteString(s.spinner.View() + " 搜索中…")
	case searchDone:
		switch {
		case s.err != "":
			sb.WriteString(lipgloss.NewStyle().Foreground(lipgloss.Color("9")).Render("搜索失败: " + s.err + "（再次 Enter 重试）"))
		default:
			sb.WriteString(s.categoryTabsView())
			sb.WriteString("\n\n")
			if len(s.list.Items()) == 0 {
				sb.WriteString(lipgloss.NewStyle().Faint(true).Render("无结果"))
			} else {
				sb.WriteString(s.list.View())
				sb.WriteString("\n" + lipgloss.NewStyle().Faint(true).Render("↑↓ 选择 · Enter 播放/展开 · p 播放整列表 · a 添加到… · Tab 切换分类"))
			}
		}
	}
	return sb.String()
}
