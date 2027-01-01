package ipc

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"music-tui/model"
	"music-tui/proto"
	"music-tui/queue"
	"music-tui/ytm"
)

// errDisconnected 客户端连接已断开（后台退出/崩溃/主动关闭）。
var errDisconnected = errors.New("ipc: 后台连接已断开")

// Client 连接到 daemon 的 IPC 客户端，实现 proto.Backend。
// 命令经请求/应答同步返回；状态/数据/提示由后台推送并缓存最新值，
// 供 Subscribe 建立时初始下发。
type Client struct {
	conn net.Conn
	enc  *json.Encoder

	writeMu sync.Mutex
	nextID  atomic.Uint64

	pendingMu sync.Mutex
	pending   map[uint64]chan error

	closed    atomic.Bool
	closeOnce sync.Once
	done      chan struct{}

	eventsMu     sync.Mutex
	subs         map[int]*clientSub
	nextSub      int
	latestState  proto.State
	hasState     bool
	latestData   proto.Data
	hasData      bool
	disconnected bool
}

type clientSub struct {
	ch   chan proto.Event
	done chan struct{}
}

// 编译期检查：IPC 客户端实现 proto.Backend。
var _ proto.Backend = (*Client)(nil)

// Dial 连接后台 socket 并完成协议握手（含超时）。失败返回错误。
func Dial(path string) (*Client, error) {
	conn, err := net.DialTimeout("unix", path, 2*time.Second)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(handshakeTimeout))
	enc := json.NewEncoder(conn)
	if err := enc.Encode(wireMessage{Type: "hello", Protocol: ProtocolVersion}); err != nil {
		_ = conn.Close()
		return nil, err
	}
	dec := json.NewDecoder(bufio.NewReader(conn))
	var ack wireMessage
	if err := dec.Decode(&ack); err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	switch {
	case ack.Type == "error":
		_ = conn.Close()
		return nil, errors.New(ack.Error)
	case ack.Type != "hello" || ack.Protocol != ProtocolVersion:
		_ = conn.Close()
		return nil, fmt.Errorf("ipc 握手失败：服务端应答不符合预期")
	}
	c := &Client{
		conn:    conn,
		enc:     enc,
		pending: map[uint64]chan error{},
		done:    make(chan struct{}),
		subs:    map[int]*clientSub{},
	}
	go c.readLoop(dec)
	return c, nil
}

// readLoop 唯一读者：分发 reply/state/data/notice；连接结束触发断连。
func (c *Client) readLoop(dec *json.Decoder) {
	for {
		var m wireMessage
		if err := dec.Decode(&m); err != nil {
			c.disconnect()
			return
		}
		switch m.Type {
		case "state":
			if m.State != nil {
				c.onState(*m.State)
			}
		case "data":
			if m.Data != nil {
				c.onData(*m.Data)
			}
		case "notice":
			if m.Notice != nil {
				c.onNotice(*m.Notice)
			}
		case "reply":
			c.onReply(m.ID, m.Error)
		case "error":
			c.disconnect()
			return
		}
	}
}

func (c *Client) onReply(id uint64, errText string) {
	c.pendingMu.Lock()
	ch, ok := c.pending[id]
	delete(c.pending, id)
	c.pendingMu.Unlock()
	if !ok {
		return
	}
	if errText == "" {
		ch <- nil
		return
	}
	if errText == queue.ErrEmpty.Error() {
		ch <- queue.ErrEmpty
		return
	}
	ch <- errors.New(errText)
}

func (c *Client) onState(st proto.State) {
	c.eventsMu.Lock()
	c.latestState = st
	c.hasState = true
	subs := c.copySubsLocked()
	c.eventsMu.Unlock()
	c.sendToSubs(subs, proto.Event{State: &st})
}

func (c *Client) onData(d proto.Data) {
	c.eventsMu.Lock()
	c.latestData = d
	c.hasData = true
	subs := c.copySubsLocked()
	c.eventsMu.Unlock()
	c.sendToSubs(subs, proto.Event{Data: &d})
}

func (c *Client) onNotice(n proto.Notice) {
	c.eventsMu.Lock()
	subs := c.copySubsLocked()
	c.eventsMu.Unlock()
	c.sendToSubs(subs, proto.Event{Notice: &n})
}

func (c *Client) copySubsLocked() []*clientSub {
	subs := make([]*clientSub, 0, len(c.subs))
	for _, sb := range c.subs {
		subs = append(subs, sb)
	}
	return subs
}

func (c *Client) sendToSubs(subs []*clientSub, ev proto.Event) {
	for _, sb := range subs {
		select {
		case sb.ch <- ev:
		case <-sb.done:
		case <-c.done:
			return
		}
	}
}

// disconnect 标记断连、关闭连接、唤醒所有等待中的命令与订阅者（幂等）。
func (c *Client) disconnect() {
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		_ = c.conn.Close()
		close(c.done)

		c.pendingMu.Lock()
		for id, ch := range c.pending {
			select {
			case ch <- errDisconnected:
			default:
			}
			delete(c.pending, id)
		}
		c.pendingMu.Unlock()

		c.eventsMu.Lock()
		c.disconnected = true
		subs := c.copySubsLocked()
		c.eventsMu.Unlock()
		for _, sb := range subs {
			select {
			case sb.ch <- proto.Event{Disconnected: true}:
			case <-sb.done:
			}
		}
	})
}

// Close 关闭客户端（幂等）。订阅者会收到 Disconnected 事件。
func (c *Client) Close() error {
	c.disconnect()
	return nil
}

// call 发送命令并同步等待应答（正常返回 nil；后端错误原样返回）。
func (c *Client) call(cmd Command) error {
	if c.closed.Load() {
		return errDisconnected
	}
	id := c.nextID.Add(1)
	reply := make(chan error, 1)
	c.pendingMu.Lock()
	c.pending[id] = reply
	c.pendingMu.Unlock()

	c.writeMu.Lock()
	err := c.enc.Encode(wireMessage{Type: "cmd", ID: id, Command: &cmd})
	c.writeMu.Unlock()
	if err != nil {
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		c.disconnect()
		return err
	}
	select {
	case err := <-reply:
		return err
	case <-c.done:
		return errDisconnected
	}
}

// Snapshot 返回客户端缓存的最新快照（初始握手后随推送更新）。
func (c *Client) Snapshot() proto.Snapshot {
	c.eventsMu.Lock()
	defer c.eventsMu.Unlock()
	st := c.latestState
	if st.Track != nil {
		cp := *st.Track
		st.Track = &cp
	}
	return proto.Snapshot{State: st, Data: c.latestData}
}

// Subscribe 订阅事件：先收到当前缓存的 State/Data，再收增量；断连时收到
// Disconnected 事件。取消函数幂等。
func (c *Client) Subscribe() (<-chan proto.Event, func()) {
	ch := make(chan proto.Event, 64)
	sb := &clientSub{ch: ch, done: make(chan struct{})}
	c.eventsMu.Lock()
	if c.disconnected {
		c.eventsMu.Unlock()
		ch <- proto.Event{Disconnected: true}
		return ch, func() {}
	}
	id := c.nextSub
	c.nextSub++
	c.subs[id] = sb
	var initial []proto.Event
	if c.hasState {
		st := c.latestState
		initial = append(initial, proto.Event{State: &st})
	}
	if c.hasData {
		d := c.latestData
		initial = append(initial, proto.Event{Data: &d})
	}
	// 初始事件在仍持有 eventsMu 时写入（缓冲 64，最多 2 条必不阻塞），
	// 防止后续推送插到初始快照之前。
	for _, ev := range initial {
		ch <- ev
	}
	c.eventsMu.Unlock()
	var once sync.Once
	cancel := func() {
		once.Do(func() {
			c.eventsMu.Lock()
			delete(c.subs, id)
			c.eventsMu.Unlock()
			close(sb.done)
		})
	}
	return ch, cancel
}

// ---- proto.Backend：播放/队列 ----

func (c *Client) PlayTrack(track model.Track) error {
	return c.call(Command{Kind: KindPlayTrack, Track: &track})
}

func (c *Client) PlayTracks(tracks []model.Track, startIndex int, title string) error {
	return c.call(Command{Kind: KindPlayTracks, Tracks: tracks, Index: startIndex, Title: title})
}

func (c *Client) TogglePlay() error {
	return c.call(Command{Kind: KindTogglePlay})
}

func (c *Client) Next() error {
	return c.call(Command{Kind: KindNext})
}

func (c *Client) Previous() error {
	return c.call(Command{Kind: KindPrevious})
}

func (c *Client) Seek(seconds float64) error {
	return c.call(Command{Kind: KindSeek, Position: seconds})
}

func (c *Client) CycleMode() error {
	return c.call(Command{Kind: KindCycleMode})
}

func (c *Client) SetMode(mode queue.Mode) error {
	return c.call(Command{Kind: KindSetMode, Mode: &mode})
}

func (c *Client) AppendTrack(track model.Track) error {
	return c.call(Command{Kind: KindAppendTrack, Track: &track})
}

func (c *Client) AppendTracks(tracks []model.Track) error {
	return c.call(Command{Kind: KindAppendTracks, Tracks: tracks})
}

func (c *Client) InsertNextTrack(track model.Track) error {
	return c.call(Command{Kind: KindInsertNextTrack, Track: &track})
}

func (c *Client) InsertNextTracks(tracks []model.Track) error {
	return c.call(Command{Kind: KindInsertNextTracks, Tracks: tracks})
}

func (c *Client) QueuePlay(index int) error {
	return c.call(Command{Kind: KindQueuePlay, Index: index})
}

func (c *Client) QueueDelete(index int) error {
	return c.call(Command{Kind: KindQueueDelete, Index: index})
}

func (c *Client) QueueMove(from, to int) error {
	return c.call(Command{Kind: KindQueueMove, From: from, To: to})
}

func (c *Client) QueueClear() error {
	return c.call(Command{Kind: KindQueueClear})
}

// ---- proto.Backend：历史 ----

func (c *Client) HistoryRemove(id, source string) error {
	return c.call(Command{Kind: KindHistoryRemove, TrackID: id, Source: source})
}

func (c *Client) HistoryClear() error {
	return c.call(Command{Kind: KindHistoryClear})
}

// ---- proto.Backend：播放列表 ----

func (c *Client) PlaylistLoad(name string, index int) error {
	return c.call(Command{Kind: KindPlaylistLoad, Name: name, Index: index})
}

func (c *Client) PlaylistCreate(name string) error {
	return c.call(Command{Kind: KindPlaylistCreate, Name: name})
}

func (c *Client) PlaylistRename(oldName, newName string) error {
	return c.call(Command{Kind: KindPlaylistRename, OldName: oldName, NewName: newName})
}

func (c *Client) PlaylistDelete(name string) error {
	return c.call(Command{Kind: KindPlaylistDelete, Name: name})
}

func (c *Client) PlaylistRemoveTrack(name string, index int) error {
	return c.call(Command{Kind: KindPlaylistRemoveTrack, Name: name, Index: index})
}

func (c *Client) PlaylistAddTracks(name string, tracks []model.Track) error {
	return c.call(Command{Kind: KindPlaylistAddTracks, Name: name, Tracks: tracks})
}

func (c *Client) PlaylistLocalImport(name string, tracks []model.Track) error {
	return c.call(Command{Kind: KindPlaylistLocalImport, Name: name, Tracks: tracks})
}

// ---- proto.Backend：YT Music ----

func (c *Client) YTSetLogin(cfg ytm.LoginConfig) error {
	return c.call(Command{Kind: KindYTSetLogin, Login: &cfg})
}

func (c *Client) YTSetPastedLogin(text string) error {
	return c.call(Command{Kind: KindYTSetPastedLogin, Text: text})
}

func (c *Client) YTLogout() error {
	return c.call(Command{Kind: KindYTLogout})
}

func (c *Client) YTVerify() error {
	return c.call(Command{Kind: KindYTVerify})
}

func (c *Client) YTSyncAll() error {
	return c.call(Command{Kind: KindYTSyncAll})
}

func (c *Client) YTImport(url string) error {
	return c.call(Command{Kind: KindYTImport, URL: url})
}

func (c *Client) YTRefresh(listName string) error {
	return c.call(Command{Kind: KindYTRefresh, ListName: listName})
}

// ---- proto.Backend：歌词 ----

func (c *Client) LyricsRefresh() error {
	return c.call(Command{Kind: KindLyricsRefresh})
}

func (c *Client) LyricsFetchManual(title, artist string) error {
	return c.call(Command{Kind: KindLyricsFetchManual, Title: title, Artist: artist})
}

func (c *Client) LyricsDeleteCache() error {
	return c.call(Command{Kind: KindLyricsDeleteCache})
}

func (c *Client) LyricsShift(delta float64) error {
	return c.call(Command{Kind: KindLyricsShift, Delta: delta})
}

// ---- proto.Backend：MPRIS 补充 ----

func (c *Client) RefreshMetadata() error {
	return c.call(Command{Kind: KindRefreshMetadata})
}

func (c *Client) SetTrackDisplay(trackID, title, artist string) error {
	return c.call(Command{Kind: KindSetTrackDisplay, TrackID: trackID, Title: title, Artist: artist})
}
