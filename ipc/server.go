package ipc

import (
	"bufio"
	"encoding/json"
	"net"
	"sync"
	"time"

	"music-tui/proto"
)

const (
	// handshakeTimeout 握手读写超时（避免慢/恶意连接长期占用）。
	handshakeTimeout = 5 * time.Second
	// writeTimeout 单条消息写超时；写失败即断开该客户端（不影响其他客户端）。
	writeTimeout = 10 * time.Second
	// maxNoticeQueue 每客户端待发提示上限（超出丢弃，不阻塞播放线程）。
	maxNoticeQueue = 64
)

// Server 通过 net.Listener 提供 Backend 的 IPC 服务。一个 Server 同时服务多个
// 客户端：订阅一次 Backend，把 state/data/notice 广播给所有连接；每个连接独立
// 读取命令、独立写队列（state/data 合并保留最新，提示有界，reply 必达）。
type Server struct {
	backend proto.Backend
	ln      net.Listener

	mu        sync.Mutex
	clients   map[*serverClient]struct{}
	latestSt  proto.State
	hasState  bool
	latestDt  proto.Data
	hasData   bool
	subCancel func()
	closed    bool

	done      chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// NewServer 创建 IPC 服务端（尚未开始 Accept；调用 Serve 启动）。
func NewServer(b proto.Backend, ln net.Listener) *Server {
	return &Server{
		backend: b,
		ln:      ln,
		clients: map[*serverClient]struct{}{},
		done:    make(chan struct{}),
	}
}

// Serve 订阅 Backend 并进入 Accept 循环（阻塞）。监听关闭/Server.Close 后返回
// nil；其他 Accept 错误返回 err。
func (s *Server) Serve() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()

	ch, cancel := s.backend.Subscribe()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		cancel()
		return nil
	}
	s.subCancel = cancel
	s.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
		s.pump(ch)
	}()

	for {
		conn, err := s.ln.Accept()
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed {
				return nil
			}
			return err
		}
		// 在锁内检查 closed 并 Add：与 Close 的“置 closed + Wait”互斥，
		// 保证不会有 Add 发生在 Wait 之后。
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = conn.Close()
			return nil
		}
		s.wg.Add(1)
		s.mu.Unlock()
		go func() {
			defer s.wg.Done()
			s.handleConn(conn)
		}()
	}
}

// Close 关闭监听、断开所有客户端、停止事件转发（幂等）。
func (s *Server) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		cancel := s.subCancel
		s.subCancel = nil
		clients := make([]*serverClient, 0, len(s.clients))
		for c := range s.clients {
			clients = append(clients, c)
		}
		s.clients = map[*serverClient]struct{}{}
		s.mu.Unlock()

		close(s.done)
		if cancel != nil {
			cancel()
		}
		_ = s.ln.Close()
		for _, c := range clients {
			c.close()
		}
		s.wg.Wait()
	})
	return nil
}

// pump 把 Backend 事件转成广播。
func (s *Server) pump(ch <-chan proto.Event) {
	for {
		select {
		case <-s.done:
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			s.broadcast(ev)
		}
	}
}

// broadcast 更新最新快照并推送给所有客户端（在 s.mu 内 push，保证新连接注册
// 时的初始快照先于后续增量进入该连接的队列）。
func (s *Server) broadcast(ev proto.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case ev.State != nil:
		s.latestSt = *ev.State
		s.hasState = true
		for c := range s.clients {
			c.pushState(*ev.State)
		}
	case ev.Data != nil:
		s.latestDt = *ev.Data
		s.hasData = true
		for c := range s.clients {
			c.pushData(*ev.Data)
		}
	case ev.Notice != nil:
		for c := range s.clients {
			c.pushNotice(*ev.Notice)
		}
	case ev.Disconnected:
		// Backend 自身断开（如进程内 service 关闭）：通知所有客户端后断开。
		for c := range s.clients {
			c.close()
		}
		s.clients = map[*serverClient]struct{}{}
	}
}

// handleConn 处理一条客户端连接：握手 → 注册 → 读命令循环。
func (s *Server) handleConn(conn net.Conn) {
	defer conn.Close()

	dec := json.NewDecoder(bufio.NewReader(conn))
	enc := json.NewEncoder(conn)

	// 握手：首条消息必须是匹配版本的 hello。
	_ = conn.SetReadDeadline(time.Now().Add(handshakeTimeout))
	var hello wireMessage
	if err := dec.Decode(&hello); err != nil {
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	if hello.Type != "hello" {
		_ = enc.Encode(wireMessage{Type: "error", Error: "首条消息必须是 hello"})
		return
	}
	if hello.Protocol != ProtocolVersion {
		_ = enc.Encode(wireMessage{Type: "error",
			Error: "协议版本不支持（服务端 " + itoa(ProtocolVersion) + "，客户端 " + itoa(hello.Protocol) + "）"})
		return
	}
	if err := enc.Encode(wireMessage{Type: "hello", Protocol: ProtocolVersion}); err != nil {
		return
	}

	c := newServerClient(conn)
	// 注册并写入当前快照（与 broadcast 用同一把锁保序）。
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		c.close()
		return
	}
	s.clients[c] = struct{}{}
	if s.hasState {
		c.pushState(s.latestSt)
	}
	if s.hasData {
		c.pushData(s.latestDt)
	}
	s.mu.Unlock()

	go c.writeLoop(enc)

	for {
		var m wireMessage
		if err := dec.Decode(&m); err != nil {
			break
		}
		if m.Type != "cmd" || m.Command == nil {
			c.pushReply(wireMessage{Type: "reply", ID: m.ID, Error: "无效消息"})
			continue
		}
		err := executeCommand(s.backend, *m.Command)
		reply := wireMessage{Type: "reply", ID: m.ID}
		if err != nil {
			reply.Error = err.Error()
		}
		c.pushReply(reply)
	}

	// 连接结束：注销并关闭写协程。
	s.mu.Lock()
	delete(s.clients, c)
	s.mu.Unlock()
	c.close()
	c.waitWriter()
}

// itoa 简单整数转字符串（避免引入 strconv 仅为此用途）。
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// serverClient 一个服务端连接：独立写队列。
type serverClient struct {
	conn net.Conn

	mu      sync.Mutex
	state   *proto.State
	data    *proto.Data
	notices []proto.Notice
	replies []wireMessage
	closed  bool

	wake       chan struct{}
	done       chan struct{}
	closeOnce  sync.Once
	writerDone chan struct{}
}

func newServerClient(conn net.Conn) *serverClient {
	return &serverClient{
		conn:       conn,
		wake:       make(chan struct{}, 1),
		done:       make(chan struct{}),
		writerDone: make(chan struct{}),
	}
}

func (c *serverClient) signal() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *serverClient) pushState(st proto.State) {
	c.mu.Lock()
	if !c.closed {
		cp := st
		c.state = &cp
	}
	c.mu.Unlock()
	c.signal()
}

func (c *serverClient) pushData(d proto.Data) {
	c.mu.Lock()
	if !c.closed {
		cp := d
		c.data = &cp
	}
	c.mu.Unlock()
	c.signal()
}

func (c *serverClient) pushNotice(n proto.Notice) {
	c.mu.Lock()
	if !c.closed && len(c.notices) < maxNoticeQueue {
		c.notices = append(c.notices, n)
	}
	c.mu.Unlock()
	c.signal()
}

func (c *serverClient) pushReply(m wireMessage) {
	c.mu.Lock()
	if !c.closed {
		c.replies = append(c.replies, m)
	}
	c.mu.Unlock()
	c.signal()
}

func (c *serverClient) close() {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.state = nil
		c.data = nil
		c.notices = nil
		c.replies = nil
		c.mu.Unlock()
		close(c.done)
		_ = c.conn.Close()
	})
}

func (c *serverClient) waitWriter() {
	<-c.writerDone
}

// writeLoop 唯一写者：按 reply → state → data → notice 顺序取消息并写出。
func (c *serverClient) writeLoop(enc *json.Encoder) {
	defer close(c.writerDone)
	for {
		msg, ok := c.nextMessage()
		if !ok {
			return
		}
		_ = c.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
		if err := enc.Encode(msg); err != nil {
			c.close()
			return
		}
	}
}

// nextMessage 阻塞取下一批待写消息（state/data 合并、reply FIFO、notice 有界）。
func (c *serverClient) nextMessage() (wireMessage, bool) {
	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return wireMessage{}, false
		}
		if m, ok := c.popLocked(); ok {
			c.mu.Unlock()
			return m, true
		}
		c.mu.Unlock()
		select {
		case <-c.wake:
		case <-c.done:
			return wireMessage{}, false
		}
	}
}

func (c *serverClient) popLocked() (wireMessage, bool) {
	if len(c.replies) > 0 {
		m := c.replies[0]
		c.replies = c.replies[1:]
		return m, true
	}
	if c.state != nil {
		m := wireMessage{Type: "state", State: c.state}
		c.state = nil
		return m, true
	}
	if c.data != nil {
		m := wireMessage{Type: "data", Data: c.data}
		c.data = nil
		return m, true
	}
	if len(c.notices) > 0 {
		n := c.notices[0]
		c.notices = c.notices[1:]
		return wireMessage{Type: "notice", Notice: &n}, true
	}
	return wireMessage{}, false
}
