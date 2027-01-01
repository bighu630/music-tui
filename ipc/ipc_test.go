package ipc

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"music-tui/model"
	"music-tui/proto"
	"music-tui/queue"
)

// ---- fake backend（嵌入接口只实现测试涉及的方法） ----

type fakeBackend struct {
	proto.Backend

	mu          sync.Mutex
	subs        map[int]chan proto.Event
	nextSub     int
	state       proto.State
	data        proto.Data
	hasState    bool
	hasData     bool
	played      []model.Track
	nextErr     error
	lyricsCalls []string
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{subs: map[int]chan proto.Event{}}
}

func (f *fakeBackend) Subscribe() (<-chan proto.Event, func()) {
	ch := make(chan proto.Event, 64)
	f.mu.Lock()
	id := f.nextSub
	f.nextSub++
	f.subs[id] = ch
	var initial []proto.Event
	if f.hasState {
		st := f.state
		initial = append(initial, proto.Event{State: &st})
	}
	if f.hasData {
		d := f.data
		initial = append(initial, proto.Event{Data: &d})
	}
	f.mu.Unlock()
	for _, ev := range initial {
		ch <- ev
	}
	return ch, func() {
		f.mu.Lock()
		delete(f.subs, id)
		f.mu.Unlock()
	}
}

func (f *fakeBackend) publish(ev proto.Event) {
	f.mu.Lock()
	subs := make([]chan proto.Event, 0, len(f.subs))
	for _, ch := range f.subs {
		subs = append(subs, ch)
	}
	f.mu.Unlock()
	for _, ch := range subs {
		ch <- ev
	}
}

func (f *fakeBackend) setInitialState(st proto.State) {
	f.mu.Lock()
	f.state = st
	f.hasState = true
	f.mu.Unlock()
}

func (f *fakeBackend) setInitialData(d proto.Data) {
	f.mu.Lock()
	f.data = d
	f.hasData = true
	f.mu.Unlock()
}

func (f *fakeBackend) PlayTrack(t model.Track) error {
	f.mu.Lock()
	f.played = append(f.played, t)
	st := f.state
	st.Track = &t
	st.Playing = true
	f.state = st
	f.hasState = true
	f.mu.Unlock()
	f.publish(proto.Event{State: &st})
	return nil
}

func (f *fakeBackend) Next() error { return f.nextErr }

func (f *fakeBackend) PlayTracks(tracks []model.Track, startIndex int, title string) error {
	return nil
}

func (f *fakeBackend) LyricsRefresh() error {
	f.mu.Lock()
	f.lyricsCalls = append(f.lyricsCalls, "refresh")
	f.mu.Unlock()
	return nil
}

func (f *fakeBackend) LyricsFetchManual(title, artist string) error {
	f.mu.Lock()
	f.lyricsCalls = append(f.lyricsCalls, "manual:"+title+":"+artist)
	f.mu.Unlock()
	return nil
}

func (f *fakeBackend) LyricsDeleteCache() error {
	f.mu.Lock()
	f.lyricsCalls = append(f.lyricsCalls, "delete")
	f.mu.Unlock()
	return nil
}

func (f *fakeBackend) LyricsShift(delta float64) error {
	f.mu.Lock()
	f.lyricsCalls = append(f.lyricsCalls, fmt.Sprintf("shift:%g", delta))
	f.mu.Unlock()
	return nil
}

func (f *fakeBackend) Close() error { return nil }

func (f *fakeBackend) lastPlayed() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.played) == 0 {
		return ""
	}
	return f.played[len(f.played)-1].ID
}

// ---- 测试工具 ----

func startServer(t *testing.T, b proto.Backend) (sock string, srv *Server) {
	t.Helper()
	sock = filepath.Join(t.TempDir(), "daemon.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv = NewServer(b, ln)
	go func() { _ = srv.Serve() }()
	t.Cleanup(func() { _ = srv.Close() })
	return sock, srv
}

func waitEvent(t *testing.T, ch <-chan proto.Event, pred func(proto.Event) bool, msg string) proto.Event {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev := <-ch:
			if pred(ev) {
				return ev
			}
		case <-deadline:
			t.Fatalf("等待事件超时: %s", msg)
			return proto.Event{}
		}
	}
}

func testTrack(id string) model.Track {
	return model.Track{ID: id, Title: "曲 " + id, Artist: "歌手", URL: "https://youtu.be/" + id, Duration: 100, Source: "youtube"}
}

// ---- 测试 ----

func TestHandshakeAndCommandRoundTrip(t *testing.T) {
	b := newFakeBackend()
	b.setInitialState(proto.State{Mode: queue.Sequential, QueueIndex: -1})
	b.setInitialData(proto.Data{Queue: queue.Snapshot{CurrentIdx: -1}})
	sock, _ := startServer(t, b)

	c, err := Dial(sock)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer c.Close()

	ch, cancel := c.Subscribe()
	defer cancel()
	// 初始 state/data 应被缓存或经广播送达。
	waitEvent(t, ch, func(ev proto.Event) bool { return ev.State != nil }, "应收到初始 state")
	waitEvent(t, ch, func(ev proto.Event) bool { return ev.Data != nil }, "应收到初始 data")

	if err := c.PlayTrack(testTrack("a")); err != nil {
		t.Fatalf("PlayTrack: %v", err)
	}
	if got := b.lastPlayed(); got != "a" {
		t.Errorf("后端 PlayTrack = %q, want a", got)
	}
	ev := waitEvent(t, ch, func(ev proto.Event) bool {
		return ev.State != nil && ev.State.Track != nil && ev.State.Track.ID == "a"
	}, "应收到 track=a 的 state 推送")
	if !ev.State.Playing {
		t.Errorf("state.Playing = false, want true")
	}
	if got := c.Snapshot().State.Track; got == nil || got.ID != "a" {
		t.Errorf("客户端 Snapshot 未缓存最新 state: %+v", got)
	}
}

func TestProtocolVersionMismatchRejected(t *testing.T) {
	b := newFakeBackend()
	sock, _ := startServer(t, b)

	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	enc := json.NewEncoder(conn)
	if err := enc.Encode(wireMessage{Type: "hello", Protocol: ProtocolVersion + 1}); err != nil {
		t.Fatalf("encode: %v", err)
	}
	dec := json.NewDecoder(bufio.NewReader(conn))
	var resp wireMessage
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if err := dec.Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Type != "error" || resp.Error == "" {
		t.Errorf("版本不匹配应答 = %+v, want error", resp)
	}
}

func TestErrorReplyMappedToQueueErrEmpty(t *testing.T) {
	b := newFakeBackend()
	b.nextErr = queue.ErrEmpty
	sock, _ := startServer(t, b)
	c, err := Dial(sock)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer c.Close()
	if err := c.Next(); !errors.Is(err, queue.ErrEmpty) {
		t.Errorf("Next error = %v, want queue.ErrEmpty", err)
	}
}

func TestLyricsCommandsRoundTrip(t *testing.T) {
	b := newFakeBackend()
	sock, _ := startServer(t, b)
	c, err := Dial(sock)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer c.Close()

	if err := c.LyricsRefresh(); err != nil {
		t.Fatalf("LyricsRefresh: %v", err)
	}
	if err := c.LyricsFetchManual("歌名", "歌手"); err != nil {
		t.Fatalf("LyricsFetchManual: %v", err)
	}
	if err := c.LyricsDeleteCache(); err != nil {
		t.Fatalf("LyricsDeleteCache: %v", err)
	}
	if err := c.LyricsShift(0.5); err != nil {
		t.Fatalf("LyricsShift: %v", err)
	}

	b.mu.Lock()
	calls := append([]string(nil), b.lyricsCalls...)
	b.mu.Unlock()
	want := []string{"refresh", "manual:歌名:歌手", "delete", "shift:0.5"}
	if len(calls) != len(want) {
		t.Fatalf("后端歌词命令 = %v, want %v", calls, want)
	}
	for i := range want {
		if calls[i] != want[i] {
			t.Errorf("第 %d 条歌词命令 = %q, want %q", i, calls[i], want[i])
		}
	}
}

func TestBroadcastToMultipleClients(t *testing.T) {
	b := newFakeBackend()
	b.setInitialState(proto.State{Mode: queue.Sequential, QueueIndex: -1})
	sock, _ := startServer(t, b)

	c1, err := Dial(sock)
	if err != nil {
		t.Fatalf("Dial c1: %v", err)
	}
	defer c1.Close()
	c2, err := Dial(sock)
	if err != nil {
		t.Fatalf("Dial c2: %v", err)
	}
	defer c2.Close()

	ch1, cancel1 := c1.Subscribe()
	defer cancel1()
	ch2, cancel2 := c2.Subscribe()
	defer cancel2()

	// 任意客户端命令触发后端广播，另一个客户端也应收到。
	if err := c1.PlayTrack(testTrack("b")); err != nil {
		t.Fatalf("PlayTrack: %v", err)
	}
	pred := func(ev proto.Event) bool {
		return ev.State != nil && ev.State.Track != nil && ev.State.Track.ID == "b"
	}
	waitEvent(t, ch1, pred, "发送方应收到 state")
	waitEvent(t, ch2, pred, "另一客户端也应收到 state 广播")
}

func TestClientDisconnectDoesNotAffectOthers(t *testing.T) {
	b := newFakeBackend()
	b.setInitialState(proto.State{Mode: queue.Sequential, QueueIndex: -1})
	sock, _ := startServer(t, b)
	c1, err := Dial(sock)
	if err != nil {
		t.Fatalf("Dial c1: %v", err)
	}
	c2, err := Dial(sock)
	if err != nil {
		t.Fatalf("Dial c2: %v", err)
	}
	defer c2.Close()
	_ = c1.Close()

	ch2, cancel2 := c2.Subscribe()
	defer cancel2()
	if err := c2.PlayTrack(testTrack("c")); err != nil {
		t.Fatalf("断开的客户端不应影响其他连接: %v", err)
	}
	waitEvent(t, ch2, func(ev proto.Event) bool {
		return ev.State != nil && ev.State.Track != nil && ev.State.Track.ID == "c"
	}, "剩余客户端应正常工作")
}

func TestServerCloseSignalsDisconnected(t *testing.T) {
	b := newFakeBackend()
	b.setInitialState(proto.State{Mode: queue.Sequential, QueueIndex: -1})
	sock, srv := startServer(t, b)
	c, err := Dial(sock)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer c.Close()
	ch, cancel := c.Subscribe()
	defer cancel()
	waitEvent(t, ch, func(ev proto.Event) bool { return ev.State != nil }, "先收到初始 state")

	if err := srv.Close(); err != nil {
		t.Fatalf("srv.Close: %v", err)
	}
	waitEvent(t, ch, func(ev proto.Event) bool { return ev.Disconnected }, "服务端关闭后客户端应收到 Disconnected")
}

func TestServerClientCoalescesStateAndKeepsRepliesFIFO(t *testing.T) {
	c := newServerClient(nil)
	s1 := proto.State{Position: 1}
	s2 := proto.State{Position: 2}
	c.pushState(s1)
	c.pushState(s2)
	c.pushReply(wireMessage{Type: "reply", ID: 1})
	c.pushReply(wireMessage{Type: "reply", ID: 2})

	c.mu.Lock()
	m1, ok := c.popLocked()
	if !ok || m1.Type != "reply" || m1.ID != 1 {
		c.mu.Unlock()
		t.Fatalf("首条应为 reply#1: %+v (ok=%v)", m1, ok)
	}
	m2, ok := c.popLocked()
	if !ok || m2.Type != "reply" || m2.ID != 2 {
		c.mu.Unlock()
		t.Fatalf("第二条应为 reply#2: %+v (ok=%v)", m2, ok)
	}
	m3, ok := c.popLocked()
	if !ok || m3.Type != "state" || m3.State == nil || m3.State.Position != 2 {
		c.mu.Unlock()
		t.Fatalf("state 应合并为最新 Position=2: %+v", m3)
	}
	c.mu.Unlock()
}

func TestServerClientNoticeQueueBounded(t *testing.T) {
	c := newServerClient(nil)
	for i := 0; i < maxNoticeQueue+10; i++ {
		c.pushNotice(proto.Notice{Text: "n", Kind: proto.NoticeInfo})
	}
	c.mu.Lock()
	n := len(c.notices)
	c.mu.Unlock()
	if n != maxNoticeQueue {
		t.Errorf("待发提示数 = %d, want %d（有界丢弃）", n, maxNoticeQueue)
	}
}
