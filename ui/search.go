package ui

import (
	"context"
	"strings"
	"time"

	"charm.land/bubbles/v2/list"
	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"music-tui/logger"
	"music-tui/model"
	"music-tui/search"
	"music-tui/searchhistory"
)

// searchState 搜索页状态。
type searchState int

const (
	searchIdle    searchState = iota // 未搜索
	searchLoading                    // 搜索中
	searchDone                       // 有结果/错误/空（已失焦输入框）
)

// searchResultsMsg 搜索结果（search 页 cmd 产出，root 路由回 search 页）。
type searchResultsMsg struct {
	tracks []model.Track
	err    error
}

// trackItem 适配 list.Item：标题 - 作者 · 时长（单行）。
type trackItem struct {
	track model.Track
}

func (i trackItem) Title() string {
	return formatTrackLine(i.track.Title, i.track.Artist, formatTrackDuration(i.track.Duration))
}
func (i trackItem) Description() string { return "" }
func (i trackItem) FilterValue() string { return i.track.Title + " " + i.track.Artist }

// searchModel 搜索页：输入框 + 结果列表 + 加载/空/错误态。
type searchModel struct {
	adapter search.SearchAdapter

	input   textinput.Model
	list    list.Model
	spinner spinner.Model

	state   searchState
	err     string
	results []model.Track

	width, height int

	hist         *searchhistory.Store
	histEntries  []string
	histFiltered []string
	histIdx      int
}

func newSearchModel(adapter search.SearchAdapter, hist *searchhistory.Store) searchModel {
	delegate := list.NewDefaultDelegate()
	delegate.ShowDescription = false // 单行条目（标题 - 作者 · 时长）
	delegate.Styles.NormalTitle = delegate.Styles.NormalTitle.Foreground(lipgloss.Color("252"))
	delegate.Styles.DimmedTitle = lipgloss.NewStyle().Foreground(lipgloss.Color("240")).Padding(0, 0, 0, 2)
	l := list.New(nil, delegate, 80, 24)
	s := l.Styles
	s.ActivePaginationDot = s.ActivePaginationDot.Foreground(lipgloss.Color("212"))
	s.InactivePaginationDot = s.InactivePaginationDot.Foreground(lipgloss.Color("240"))
	l.Styles = s
	l.Title = "搜索结果"
	l.SetShowHelp(false)
	l.SetFilteringEnabled(false)
	l.SetShowStatusBar(false)

	ti := textinput.New()
	ti.Placeholder = "输入关键词，Enter 搜索"
	ti.CharLimit = 120
	ti.Focus()

	m := searchModel{
		adapter: adapter,
		input:   ti,
		list:    l,
		spinner: spinner.New(spinner.WithSpinner(spinner.Dot), spinner.WithStyle(lipgloss.NewStyle().Foreground(lipgloss.Color("63")))),
		state:   searchIdle,
		hist:    hist,
		histIdx: -1,
	}
	if hist != nil {
		m.histEntries = hist.Entries()
	} else {
		m.histEntries = nil
	}
	m.applyHistoryFilter()
	return m
}

// setHistoryEntries 供外部刷新使用：NewModel 已通过 newSearchModel 初始化历史，
// 此函数保留用于外部（如测试或重载）刷新历史条目，避免被判死代码。
func (s searchModel) setHistoryEntries(entries []string) searchModel {
	s.histEntries = append([]string(nil), entries...)
	s.applyHistoryFilter()
	return s
}

func (s *searchModel) applyHistoryFilter() {
	kw := s.input.Value()
	var out []string
	for _, e := range s.histEntries {
		if filterMatches(kw, e) {
			out = append(out, e)
		}
	}
	// 尽量按值保持选中
	var oldVal string
	if s.histIdx >= 0 && s.histIdx < len(s.histFiltered) {
		oldVal = s.histFiltered[s.histIdx]
	}
	s.histFiltered = out
	if oldVal != "" {
		for i, v := range s.histFiltered {
			if v == oldVal {
				s.histIdx = i
				return
			}
		}
	}
	// clamp
	if len(s.histFiltered) == 0 {
		s.histIdx = -1
		return
	}
	if s.histIdx >= len(s.histFiltered) {
		s.histIdx = len(s.histFiltered) - 1
	}
	if s.histIdx < -1 {
		s.histIdx = -1
	}
}

// typing 返回输入框是否聚焦（聚焦时空格/q/p 让位给输入；数字 1-5
// 仍由 root 全局切页，其余数字字符由输入框消费）。
func (s searchModel) typing() bool { return s.input.Focused() }

// selectedTrack 返回当前选中的搜索结果（供全局 a 键添加到播放列表）；
// 未完成搜索/无结果/无选中项时返回 false。
func (s searchModel) selectedTrack() (model.Track, bool) {
	if s.state != searchDone || len(s.results) == 0 {
		return model.Track{}, false
	}
	if item, ok := s.list.SelectedItem().(trackItem); ok {
		return item.track, true
	}
	return model.Track{}, false
}

// Update 处理搜索页局部按键。
func (s searchModel) Update(msg tea.Msg) (searchModel, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		// searchIdle 时历史交互优先
		if s.state == searchIdle {
			switch msg.String() {
			case "up":
				if len(s.histFiltered) > 0 {
					if s.histIdx == -1 {
						s.histIdx = len(s.histFiltered) - 1
					} else {
						s.histIdx--
						if s.histIdx < 0 {
							s.histIdx = len(s.histFiltered) - 1
						}
					}
				}
				return s, nil
			case "down":
				if len(s.histFiltered) > 0 {
					if s.histIdx == -1 {
						s.histIdx = 0
					} else {
						s.histIdx++
						if s.histIdx >= len(s.histFiltered) {
							s.histIdx = 0
						}
					}
				}
				return s, nil
			case "d":
				if s.histIdx >= 0 && s.histIdx < len(s.histFiltered) {
					query := s.histFiltered[s.histIdx]
					if s.hist != nil {
						if err := s.hist.Remove(query); err != nil {
							logger.Warn("搜索历史持久化失败: %v", err)
						}
						s.histEntries = s.hist.Entries()
					} else {
						// 本地移除
						out := make([]string, 0, len(s.histEntries))
						for _, e := range s.histEntries {
							if e != query {
								out = append(out, e)
							}
						}
						s.histEntries = out
					}
					s.applyHistoryFilter()
					if len(s.histFiltered) == 0 {
						s.histIdx = -1
					} else if s.histIdx >= len(s.histFiltered) {
						s.histIdx = len(s.histFiltered) - 1
					}
					return s, nil
				}
				// 无选中时 d 作为输入字符处理，下方 typing 分支会消费
				break
			case "c":
				if s.histIdx >= 0 && s.histIdx < len(s.histFiltered) {
					if s.hist != nil {
						if err := s.hist.Clear(); err != nil {
							logger.Warn("搜索历史持久化失败: %v", err)
						}
						s.histEntries = s.hist.Entries()
					} else {
						s.histEntries = nil
					}
					s.histFiltered = nil
					s.histIdx = -1
					return s, nil
				}
				break
			case "esc":
				if s.input.Value() != "" {
					s.input.SetValue("")
					s.histIdx = -1
					s.applyHistoryFilter()
					return s, nil
				}
				return s, nil
			case "enter":
				if s.typing() {
					var query string
					if s.histIdx >= 0 && s.histIdx < len(s.histFiltered) {
						query = s.histFiltered[s.histIdx]
						s.input.SetValue(query)
					} else {
						query = strings.TrimSpace(s.input.Value())
						if query == "" {
							return s, nil
						}
					}
					// 同步持久化
					if s.hist != nil {
						if err := s.hist.Add(query); err != nil {
							logger.Warn("搜索历史持久化失败: %v", err)
						}
						s.histEntries = s.hist.Entries()
					} else {
						// 本地维护：去重后置顶，最多 MaxEntries
						q := strings.TrimSpace(query)
						if q != "" {
							out := []string{q}
							for _, e := range s.histEntries {
								if e != q {
									out = append(out, e)
								}
							}
							if len(out) > searchhistory.MaxEntries {
								out = out[:searchhistory.MaxEntries]
							}
							s.histEntries = out
						}
					}
					s.histIdx = -1
					s.applyHistoryFilter()
					s.state = searchLoading
					s.err = ""
					return s, s.doSearch(query)
				}
				// 非 typing 的 enter 在 idle 不应该出现（已聚焦），忽略
				return s, nil
			case "left", "right":
				// 交给 textinput 处理光标
				break
			}
			// 普通 typing 输入：交给 input 并重算过滤
			if s.typing() {
				oldVal := s.input.Value()
				var cmd tea.Cmd
				s.input, cmd = s.input.Update(msg)
				newVal := s.input.Value()
				if oldVal != newVal {
					s.histIdx = -1
					s.applyHistoryFilter()
				}
				return s, cmd
			}
			// fallback：非 typing 时交给 list（idle 理论上 typing 恒 true）
			var cmd tea.Cmd
			s.list, cmd = s.list.Update(msg)
			return s, cmd
		}
		// 非 idle（loading/done）保持原有逻辑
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
				if s.hist != nil {
					if err := s.hist.Add(query); err != nil {
						logger.Warn("搜索历史持久化失败: %v", err)
					}
					s.histEntries = s.hist.Entries()
				} else {
					q := strings.TrimSpace(query)
					if q != "" {
						out := []string{q}
						for _, e := range s.histEntries {
							if e != q {
								out = append(out, e)
							}
						}
						if len(out) > searchhistory.MaxEntries {
							out = out[:searchhistory.MaxEntries]
						}
						s.histEntries = out
					}
				}
				s.histIdx = -1
				s.applyHistoryFilter()
				s.state = searchLoading
				s.err = ""
				return s, s.doSearch(query)
			}
			// 列表选中项 → 播放
			if s.state == searchDone && len(s.results) > 0 {
				if item, ok := s.list.SelectedItem().(trackItem); ok {
					return s, emitTrackSelected(item.track)
				}
			}
			return s, nil
		case "p":
			if s.typing() {
				break
			}
			if s.state == searchDone && len(s.results) > 0 {
				if item, ok := s.list.SelectedItem().(trackItem); ok {
					return s, emitTrackSelected(item.track)
				}
			}
			return s, nil
		case "esc":
			if !s.typing() {
				s.state = searchIdle
				s.err = ""
				s.results = nil
				s.list.SetItems(nil)
				return s, s.input.Focus()
			}
			return s, nil
		}
	}
	if s.typing() {
		// 非 idle 的 typing 分支（loading/done 时输入框可能聚焦：失败后）
		var cmd tea.Cmd
		s.input, cmd = s.input.Update(msg)
		return s, cmd
	}
	var cmd tea.Cmd
	s.list, cmd = s.list.Update(msg)
	return s, cmd
}

// tick 由 root 在 spinner.TickMsg 时调用。
func (s searchModel) tick(msg tea.Msg) searchModel {
	s.spinner, _ = s.spinner.Update(msg)
	return s
}

// doSearch 异步执行搜索（适配器自带 10s 超时，外层 15s 兜底）。
func (s searchModel) doSearch(query string) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		tracks, err := s.adapter.Search(ctx, query)
		return searchResultsMsg{tracks: tracks, err: err}
	}
}

// withResults 应用搜索结果（root 路由；无论结果如何都让输入框失焦，
// 使 ↑↓ 操作列表、空格/数字等恢复全局语义）。
func (s searchModel) withResults(msg searchResultsMsg) searchModel {
	s.state = searchDone
	s.err = ""
	if msg.err != nil {
		s.err = msg.err.Error()
		s.results = nil
		s.input.Focus()
		return s
	}
	s.results = msg.tracks
	s.input.Blur()
	items := make([]list.Item, 0, len(msg.tracks))
	for _, tr := range msg.tracks {
		items = append(items, trackItem{track: tr})
	}
	s.list.SetItems(items)
	return s
}

// setSize 响应窗口尺寸变化。
func (s searchModel) setSize(width, height int) searchModel {
	s.width, s.height = width, height
	s.input.SetWidth(width - 6)
	if s.input.Width() < 10 {
		s.input.SetWidth(10)
	}
	s.list.SetSize(width, height-5)
	return s
}

// view 渲染搜索页。
func (s searchModel) view() string {
	var sb strings.Builder
	sb.WriteString(s.input.View())
	sb.WriteString("\n\n")
	switch s.state {
	case searchIdle:
		if len(s.histFiltered) == 0 {
			if strings.TrimSpace(s.input.Value()) == "" {
				// 无历史
				if len(s.histEntries) == 0 {
					sb.WriteString(lipgloss.NewStyle().Faint(true).Render("暂无搜索历史"))
				} else {
					sb.WriteString(lipgloss.NewStyle().Faint(true).Render("无匹配历史"))
				}
			} else {
				sb.WriteString(lipgloss.NewStyle().Faint(true).Render("无匹配历史"))
			}
		} else {
			n := len(s.histFiltered)
			start, end := 0, n
			if n > 10 {
				if s.histIdx == -1 {
					start, end = 0, 10
				} else {
					start = s.histIdx - 4
					if start < 0 {
						start = 0
					}
					if start > n-10 {
						start = n - 10
					}
					end = start + 10
					if end > n {
						end = n
					}
				}
			}
			for i := start; i < end; i++ {
				q := s.histFiltered[i]
				var style lipgloss.Style
				if i == s.histIdx {
					style = lipgloss.NewStyle().Foreground(lipgloss.Color("212")).Padding(0, 0, 0, 2)
				} else {
					style = lipgloss.NewStyle().Foreground(lipgloss.Color("252")).Padding(0, 0, 0, 2)
				}
				sb.WriteString(style.Render(q))
				if i < end-1 {
					sb.WriteString("\n")
				}
			}
		}
		// hint
		sb.WriteString("\n\n")
		var hint string
		if s.histIdx >= 0 && s.histIdx < len(s.histFiltered) {
			hint = "↑↓ 浏览历史 · Enter 搜索 · d 删除 · c 清空"
		} else {
			hint = "输入过滤历史 · ↑↓ 选择"
		}
		sb.WriteString(lipgloss.NewStyle().Faint(true).Render(hint))
	case searchLoading:
		sb.WriteString(s.spinner.View() + " 搜索中…")
	case searchDone:
		switch {
		case s.err != "":
			sb.WriteString(lipgloss.NewStyle().Foreground(lipgloss.Color("9")).Render("搜索失败: " + s.err + "（再次 Enter 重试）"))
		case len(s.results) == 0:
			sb.WriteString(lipgloss.NewStyle().Faint(true).Render("无结果"))
		default:
			sb.WriteString(s.list.View())
			sb.WriteString("\n" + lipgloss.NewStyle().Faint(true).Render("↑↓ 选择 · Enter/p 播放 · a 添加到…"))
		}
	}
	return sb.String()
}
