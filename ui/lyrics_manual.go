package ui

import (
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// lyricQueryModel 首页 Ctrl+Shift+O 弹出的手动歌词查询框：歌手/歌名两栏，
// Tab/Shift+Tab（或 ↑/↓）切换焦点，Enter 提交，Esc 取消。提交后由 root
// 按输入值获取歌词（不走 AI）。
type lyricQueryModel struct {
	artist textinput.Model
	title  textinput.Model
	focus  int // 0 = 歌手，1 = 歌名

	err       string // 校验错误（红字展示，不清除输入）
	closed    bool   // Esc 关闭或 Enter 提交后置位，root 据此收起弹窗
	submitted bool   // true = 提交；false = 取消

	queryTitle  string
	queryArtist string

	width, height int
}

// newLyricQueryModel 构造输入框并预填当前歌名/歌手；初始焦点在歌手栏。
func newLyricQueryModel(title, artist string) (lyricQueryModel, tea.Cmd) {
	a := textinput.New()
	a.Prompt = ""
	a.Placeholder = "歌手"
	a.CharLimit = 200
	t := textinput.New()
	t.Prompt = ""
	t.Placeholder = "歌曲名"
	t.CharLimit = 200
	a.SetValue(artist)
	t.SetValue(title)
	q := lyricQueryModel{artist: a, title: t}
	cmd := q.switchFocus(0)
	return q, cmd
}

// switchFocus 切换输入焦点并返回光标闪烁 cmd。
func (q *lyricQueryModel) switchFocus(i int) tea.Cmd {
	q.focus = i
	q.err = ""
	if i == 0 {
		q.title.Blur()
		return q.artist.Focus()
	}
	q.artist.Blur()
	return q.title.Focus()
}

// Update 处理弹窗按键；回车校验歌名非空后提交，Esc 取消，Tab/方向键切换栏位，
// 其余按键交给当前聚焦的输入框。
func (q lyricQueryModel) Update(msg tea.Msg) (lyricQueryModel, tea.Cmd) {
	if msg, ok := msg.(tea.KeyPressMsg); ok {
		switch msg.String() {
		case "esc":
			q.closed = true
			return q, nil
		case "enter":
			title := strings.TrimSpace(q.title.Value())
			artist := strings.TrimSpace(q.artist.Value())
			if title == "" {
				q.err = "歌曲名不能为空"
				return q, nil
			}
			q.queryTitle, q.queryArtist = title, artist
			q.closed = true
			q.submitted = true
			return q, nil
		case "tab", "down":
			return q, q.switchFocus(1 - q.focus)
		case "shift+tab", "up":
			return q, q.switchFocus(1 - q.focus)
		}
	}
	var cmd tea.Cmd
	if q.focus == 0 {
		q.artist, cmd = q.artist.Update(msg)
	} else {
		q.title, cmd = q.title.Update(msg)
	}
	return q, cmd
}

// setSize 响应窗口尺寸变化：输入栏宽度随窗口收缩，最小 10 列。
func (q lyricQueryModel) setSize(width, height int) lyricQueryModel {
	q.width, q.height = width, height
	w := width - 16
	if w > 40 {
		w = 40
	}
	if w < 10 {
		w = 10
	}
	q.artist.SetWidth(w)
	q.title.SetWidth(w)
	return q
}

// view 渲染居中弹窗（全屏占用页面区，设计风格与全局选择器一致）。
func (q lyricQueryModel) view() string {
	active := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("212"))
	idle := lipgloss.NewStyle().Faint(true)
	label := func(text string, focused bool) string {
		if focused {
			return active.Render(text)
		}
		return idle.Render(text)
	}
	lines := []string{
		active.Render("手动获取歌词"),
		"",
		label("歌手: ", q.focus == 0) + q.artist.View(),
		label("歌名: ", q.focus == 1) + q.title.View(),
		"",
		idle.Render("Tab/↑↓ 切换 · Enter 确认 · Esc 取消"),
	}
	if q.err != "" {
		lines = append(lines, lipgloss.NewStyle().Foreground(lipgloss.Color("9")).Render("⚠ "+q.err))
	}
	box := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(lipgloss.Color("212")).
		Padding(1, 2).
		Render(strings.Join(lines, "\n"))
	return lipgloss.Place(q.width, q.height, lipgloss.Center, lipgloss.Center, box)
}
