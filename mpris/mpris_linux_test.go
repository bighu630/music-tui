//go:build linux

package mpris

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/prop"

	"music-tui/model"
	"music-tui/player"
	"music-tui/queue"
)

// ---- fake 依赖 ----

// fakePlayer 实现 playerLike：记录调用并支持事件注入。
type fakePlayer struct {
	mu     sync.Mutex
	calls  []string
	volume float64
	volErr error
	events chan player.Event
}

func newFakePlayer() *fakePlayer {
	return &fakePlayer{volume: 80, events: make(chan player.Event, 64)}
}

func (f *fakePlayer) Subscribe() (<-chan player.Event, func()) { return f.events, func() {} }

func (f *fakePlayer) record(args ...interface{}) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := ""
	for i, a := range args {
		if i > 0 {
			s += ","
		}
		s += toString(a)
	}
	f.calls = append(f.calls, s)
	return nil
}

func toString(v interface{}) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		return fmt.Sprintf("%g", t)
	default:
		return fmt.Sprintf("%v", t)
	}
}

func (f *fakePlayer) Play(url string) error           { return f.record("Play", url) }
func (f *fakePlayer) Pause() error                    { return f.record("Pause") }
func (f *fakePlayer) Resume() error                   { return f.record("Resume") }
func (f *fakePlayer) Seek(seconds float64) error      { return f.record("Seek", seconds) }
func (f *fakePlayer) SetVolume(percent float64) error { return f.record("SetVolume", percent) }
func (f *fakePlayer) Volume() (float64, error)        { return f.volume, f.volErr }

func (f *fakePlayer) push(ev player.Event) { f.events <- ev }

func (f *fakePlayer) hasCall(prefix string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if len(c) >= len(prefix) && c[:len(prefix)] == prefix {
			return true
		}
	}
	return false
}

// fakeProps 实现 propsStore。
type fakeProps struct {
	mu sync.Mutex
	m  map[string]map[string]interface{}
}

func newFakeProps() *fakeProps {
	return &fakeProps{m: map[string]map[string]interface{}{
		ifacePlayer: {"PlaybackStatus": "Stopped", "Position": int64(0), "Metadata": map[string]dbus.Variant{}},
	}}
}

func (p *fakeProps) SetMust(iface, name string, v interface{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.m[iface] == nil {
		p.m[iface] = map[string]interface{}{}
	}
	p.m[iface][name] = v
}

func (p *fakeProps) GetMust(iface, name string) interface{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.m[iface][name]
}

// fakeBus 实现 bus 接口，记录 Emit。
type fakeBus struct {
	mu    sync.Mutex
	emits []struct {
		path   dbus.ObjectPath
		name   string
		values []interface{}
	}
}

func (b *fakeBus) Emit(path dbus.ObjectPath, name string, values ...interface{}) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.emits = append(b.emits, struct {
		path   dbus.ObjectPath
		name   string
		values []interface{}
	}{path, name, values})
	return nil
}

func (b *fakeBus) Close() error { return nil }

// newTestServer 组装不连总线的 Server（单测用）。
func newTestServer() *Server {
	return &Server{p: newFakePlayer(), conn: &fakeBus{}, props: newFakeProps()}
}

// fakeController 实现 controller：记录调用并支持注入队列状态/错误。
type fakeController struct {
	mu       sync.Mutex
	mode     queue.Mode
	len      int
	nextErr  error
	prevErr  error
	nexts    int
	prevs    int
	setModes []queue.Mode
}

func newFakeController() *fakeController { return &fakeController{} }

func (f *fakeController) PlayNext() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nexts++
	return f.nextErr
}
func (f *fakeController) PlayPrevious() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prevs++
	return f.prevErr
}
func (f *fakeController) SetMode(m queue.Mode) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setModes = append(f.setModes, m)
}
func (f *fakeController) Mode() queue.Mode {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mode
}
func (f *fakeController) Len() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.len
}

// TestSetControllerSyncsProperties 注入 controller 即初始化队列相关属性。
func TestSetControllerSyncsProperties(t *testing.T) {
	s := newTestServer()
	fpr := s.props.(*fakeProps)
	fc := newFakeController()
	fc.mode = queue.RepeatOne
	fc.len = 5

	s.SetController(fc)

	if got := fpr.GetMust(ifacePlayer, "LoopStatus"); got != "Track" {
		t.Errorf("LoopStatus = %v, want Track（RepeatOne 投影）", got)
	}
	if got := fpr.GetMust(ifacePlayer, "Shuffle"); got != false {
		t.Errorf("Shuffle = %v, want false", got)
	}
	if got := fpr.GetMust(ifacePlayer, "CanGoNext"); got != true {
		t.Errorf("CanGoNext = %v, want true（Len>1）", got)
	}
	if got := fpr.GetMust(ifacePlayer, "CanGoPrevious"); got != true {
		t.Errorf("CanGoPrevious = %v, want true", got)
	}
}

// TestSyncModeUpdatesProperties UI 模式变更后投影同步。
func TestSyncModeUpdatesProperties(t *testing.T) {
	s := newTestServer()
	fpr := s.props.(*fakeProps)
	s.SetController(newFakeController())

	s.SyncMode(queue.Shuffle)

	if got := fpr.GetMust(ifacePlayer, "LoopStatus"); got != "Playlist" {
		t.Errorf("LoopStatus = %v, want Playlist（Shuffle 投影）", got)
	}
	if got := fpr.GetMust(ifacePlayer, "Shuffle"); got != true {
		t.Errorf("Shuffle = %v, want true", got)
	}
}

// TestRefreshNav 单曲/空队列不可跳转；多曲可跳转。
func TestRefreshNav(t *testing.T) {
	s := newTestServer()
	fpr := s.props.(*fakeProps)
	fc := newFakeController()

	s.SetController(fc)
	fc.mu.Lock()
	fc.len = 1
	fc.mu.Unlock()
	s.refreshNav()
	if got := fpr.GetMust(ifacePlayer, "CanGoNext"); got != false {
		t.Errorf("单曲队列 CanGoNext = %v, want false", got)
	}

	fc.mu.Lock()
	fc.len = 2
	fc.mu.Unlock()
	s.refreshNav()
	if got := fpr.GetMust(ifacePlayer, "CanGoNext"); got != true {
		t.Errorf("多曲队列 CanGoNext = %v, want true", got)
	}
}

// ---- 纯函数测试 ----

func TestMetadataFor(t *testing.T) {
	tr := &model.Track{ID: "abc123", Title: "标题", Artist: "歌手", Duration: 217.5, CoverURL: "http://x/y.jpg"}
	m := newTestServer().metadataFor(tr)
	if m["mpris:trackid"] != dbus.MakeVariant(trackIDPath("abc123")) {
		t.Errorf("trackid 错误: %v", m["mpris:trackid"])
	}
	if m["mpris:length"] != dbus.MakeVariant(int64(217500000)) {
		t.Errorf("length 错误: %v", m["mpris:length"])
	}
	if m["xesam:title"] != dbus.MakeVariant("标题") {
		t.Errorf("title 错误: %v", m["xesam:title"])
	}
	// []string 不可比较，用 DeepEqual 对比 Variant。
	if !reflect.DeepEqual(m["xesam:artist"], dbus.MakeVariant([]string{"歌手"})) {
		t.Errorf("artist 错误: %v", m["xesam:artist"])
	}
	if m["mpris:artUrl"] != dbus.MakeVariant("http://x/y.jpg") {
		t.Errorf("artUrl 错误: %v", m["mpris:artUrl"])
	}
}

func TestMetadataForNoCover(t *testing.T) {
	m := newTestServer().metadataFor(&model.Track{ID: "x", Title: "t", Artist: "a", Duration: 10})
	if _, ok := m["mpris:artUrl"]; ok {
		t.Error("无封面时不应有 artUrl")
	}
}

func TestMetadataForEmptyArtist(t *testing.T) {
	m := newTestServer().metadataFor(&model.Track{ID: "x", Title: "t", Duration: 10})
	if !reflect.DeepEqual(m["xesam:artist"], dbus.MakeVariant([]string{})) {
		t.Errorf("空歌手应给空数组: %v", m["xesam:artist"])
	}
}

func TestMetadataForNil(t *testing.T) {
	m := newTestServer().metadataFor(nil)
	if len(m) != 0 {
		t.Errorf("nil 曲目应返回空字典: %v", m)
	}
}

// 真实 YouTube ID 可含 '-'（如 sF80I-TQiW0），而 D-Bus 对象路径元素只允许
// [A-Za-z0-9_]：trackid 必须编码为合法路径，否则 godbus 封送时直接 panic，
// 会把整个应用带崩（真实播放中实测复现）。
func TestMetadataForTrackIDWithDashIsValidObjectPath(t *testing.T) {
	tr := &model.Track{ID: "sF80I-TQiW0", Title: "t", Duration: 10}
	m := newTestServer().metadataFor(tr)
	tid, ok := m["mpris:trackid"].Value().(dbus.ObjectPath)
	if !ok {
		t.Fatalf("trackid 类型错误: %T", m["mpris:trackid"].Value())
	}
	// godbus 封送 ObjectPath 前用 IsValid 校验，非法直接 panic（见 encoder.go）
	if !tid.IsValid() {
		t.Fatalf("trackid %q 不是合法对象路径（godbus 封送会 panic 并带崩应用）", tid)
	}
	// SetPosition 校验依赖 currentTrackID 与 Metadata 的 trackid 一致
	s := newTestServer()
	s.SetTrack(tr)
	if got := s.currentTrackID(); got != tid {
		t.Errorf("currentTrackID = %v, want %v（SetPosition 校验会不一致）", got, tid)
	}
}

// TestMetadataForLocalCachedArt coversDir 注入 + 本地曲目（CoverURL 空）缓存
// 命中 → artUrl 为规范 file:// URI（本地歌曲封面可见）。
func TestMetadataForLocalCachedArt(t *testing.T) {
	// 预置缓存文件（命名与 cover.cacheFileName 一致：local-<id>.jpg；
	// ID 用无需转义的简单值，测试不重复实现转义规则）
	dest := filepath.Join(t.TempDir(), "local-song1.jpg")
	if err := os.WriteFile(dest, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := newTestServer()
	s.SetCoverCacheDir(filepath.Dir(dest))
	tr := &model.Track{ID: "song1", Source: model.SourceLocal, Title: "t", Artist: "a", Duration: 10}
	m := s.metadataFor(tr)
	if m["mpris:artUrl"] != dbus.MakeVariant("file://"+dest) {
		t.Errorf("artUrl = %v, want %q", m["mpris:artUrl"], "file://"+dest)
	}
}

// TestMetadataForCachePreferredOverURL 缓存命中优先于 CoverURL：YouTube 曲目
// 传原始 maxresdefault HTTP URL（常 404），缓存存在时必须用 file:// 路径。
func TestMetadataForCachePreferredOverURL(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "youtube-abc123.jpg")
	if err := os.WriteFile(dest, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := newTestServer()
	s.SetCoverCacheDir(filepath.Dir(dest))
	tr := &model.Track{ID: "abc123", Source: "youtube", Title: "t", Artist: "a", Duration: 10, CoverURL: "http://x/y.jpg"}
	m := s.metadataFor(tr)
	if m["mpris:artUrl"] != dbus.MakeVariant("file://"+dest) {
		t.Errorf("缓存存在时 artUrl 应优先 file:// 路径: %v", m["mpris:artUrl"])
	}
}

// TestMetadataForFallbackURL 无缓存 + CoverURL 非空 → 回退原始 HTTP URL
// （保持现状，不删除）。
func TestMetadataForFallbackURL(t *testing.T) {
	s := newTestServer()
	s.SetCoverCacheDir(t.TempDir()) // 空缓存目录
	tr := &model.Track{ID: "abc", Source: "youtube", Title: "t", Artist: "a", Duration: 10, CoverURL: "http://x/y.jpg"}
	m := s.metadataFor(tr)
	if m["mpris:artUrl"] != dbus.MakeVariant("http://x/y.jpg") {
		t.Errorf("无缓存时应回退 CoverURL: %v", m["mpris:artUrl"])
	}
}

// TestMetadataForNoCoverNoCache CoverURL 空 + 无缓存 → 不设 artUrl 键
// （本地歌曲无内嵌封面/下载失败时 artUrl 缺失）。
func TestMetadataForNoCoverNoCache(t *testing.T) {
	s := newTestServer()
	s.SetCoverCacheDir(t.TempDir())
	tr := &model.Track{ID: "x", Source: model.SourceLocal, Title: "t", Artist: "a", Duration: 10}
	if _, ok := s.metadataFor(tr)["mpris:artUrl"]; ok {
		t.Error("无缓存且 CoverURL 空时不应有 artUrl")
	}
}

// TestMetadataForPathEscaping 缓存路径含空格等特殊字符 → artUrl 为转义后的
// 规范 file:// URI（%20），不得原样拼接（否则 D-Bus 客户端无法解析）。
func TestMetadataForPathEscaping(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cover cache") // 目录名含空格
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(dir, "local-song1.jpg")
	if err := os.WriteFile(dest, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := newTestServer()
	s.SetCoverCacheDir(dir)
	tr := &model.Track{ID: "song1", Source: model.SourceLocal, Title: "t", Artist: "a", Duration: 10}
	m := s.metadataFor(tr)
	art, _ := m["mpris:artUrl"].Value().(string)
	if !strings.HasPrefix(art, "file://") {
		t.Fatalf("artUrl 应以 file:// 开头: %q", art)
	}
	if !strings.Contains(art, "%20") {
		t.Errorf("空格应转义为 %%20: %q", art)
	}
	if strings.Contains(art, " ") {
		t.Errorf("artUrl 不应含未转义空格: %q", art)
	}
}

// TestRefreshMetadata 重新广播当前曲目 Metadata（封面异步下载完成后调用）：
// 值变化才 SetMust（EmitTrue 属性每次 SetMust 都广播 PropertiesChanged）；
// track 为 nil、props 为 nil、值未变（无封面无缓存曲目重复刷新）→ 零广播。
func TestRefreshMetadata(t *testing.T) {
	cp := &countingProps{fakeProps: newFakeProps()}
	s := &Server{p: newFakePlayer(), conn: &fakeBus{}, props: cp}

	// props 为 nil：直接返回（不 panic）
	(&Server{p: newFakePlayer(), conn: &fakeBus{}}).RefreshMetadata()

	// track 为 nil：零广播
	s.RefreshMetadata()
	if cp.calls != 0 {
		t.Fatalf("track 为 nil 时不应广播: calls=%d", cp.calls)
	}

	// 无封面无缓存的曲目：首次广播（Metadata 从空字典变为曲目信息）；
	// 重复刷新值未变 → 零额外广播（下载失败后的刷新不得刷屏）
	tr := &model.Track{ID: "x", Source: model.SourceLocal, Title: "t", Artist: "a", Duration: 10}
	s.SetTrack(tr)
	s.RefreshMetadata()
	first := cp.calls
	if first == 0 {
		t.Fatal("首次 RefreshMetadata 应 SetMust 广播 Metadata")
	}
	s.RefreshMetadata()
	s.RefreshMetadata()
	if got := cp.calls; got != first {
		t.Fatalf("值未变时不应再广播: %d → %d", first, got)
	}

	// 封面缓存就绪（异步下载完成）→ artUrl 出现 → 值变化 → 重新广播
	dest := filepath.Join(t.TempDir(), "local-x.jpg")
	if err := os.WriteFile(dest, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	s.SetCoverCacheDir(filepath.Dir(dest))
	s.RefreshMetadata()
	if got := cp.calls; got != first+1 {
		t.Fatalf("缓存就绪后应重新广播 Metadata: calls=%d, want %d", got, first+1)
	}
}

// countingProps 包装 fakeProps 并计数 SetMust 调用（观测广播行为：真实
// godbus prop.set 对 EmitTrue 属性每次 SetMust 都广播 PropertiesChanged）。
type countingProps struct {
	*fakeProps
	calls int
}

func (p *countingProps) SetMust(iface, name string, v interface{}) {
	p.calls++
	p.fakeProps.SetMust(iface, name, v)
}

// TestRefreshNavSkipsUnchangedEmit CanGoNext/CanGoPrevious 是 EmitTrue 属性，
// godbus set() 不做值比较、每次 SetMust 都广播 PropertiesChanged；refreshNav
// 在每次播放器事件后调用（播放中 20fps 进度事件），值未变必须跳过 SetMust
// ——否则播放中 ~40 次 dbus 广播/秒（实测占播放中 CPU ~3%，CPU 优化热点）。
func TestRefreshNavSkipsUnchangedEmit(t *testing.T) {
	cp := &countingProps{fakeProps: newFakeProps()}
	s := &Server{p: newFakePlayer(), conn: &fakeBus{}, props: cp}
	fc := newFakeController()
	s.SetController(fc)

	fc.mu.Lock()
	fc.len = 2
	fc.mu.Unlock()
	s.refreshNav()
	first := cp.calls
	if first == 0 {
		t.Fatal("首次 refreshNav 应 SetMust（广播 CanGoNext/CanGoPrevious）")
	}
	// 值未变：不得重复 SetMust/广播
	s.refreshNav()
	if got := cp.calls; got != first {
		t.Fatalf("值未变时 refreshNav 不应再 SetMust: %d → %d", first, got)
	}
	// 值变化（2→1：can true→false）：重新广播
	fc.mu.Lock()
	fc.len = 1
	fc.mu.Unlock()
	s.refreshNav()
	if got := cp.calls; got != first+2 {
		t.Fatalf("队列长度变化后应重新 SetMust CanGoNext/CanGoPrevious: calls=%d, want %d", got, first+2)
	}
}

func TestShouldEmitSeeked(t *testing.T) {
	cases := []struct {
		last, cur float64
		want      bool
	}{
		{0, 0.05, false},  // 正常播放推进
		{10, 12.1, true},  // 正向跳变 > 2s
		{10, 7.9, true},   // 负向跳变 < -2s
		{10, 12.0, false}, // 恰好 2s：不触发（严格大于）
		{0, 0, false},
	}
	for _, c := range cases {
		if got := shouldEmitSeeked(c.last, c.cur); got != c.want {
			t.Errorf("shouldEmitSeeked(%v,%v)=%v, want %v", c.last, c.cur, got, c.want)
		}
	}
}

func TestPlaybackStatus(t *testing.T) {
	if playbackStatus(true) != "Playing" || playbackStatus(false) != "Paused" {
		t.Error("playbackStatus 映射错误")
	}
}

func TestClamp01(t *testing.T) {
	if clamp01(-0.1) != 0 || clamp01(1.5) != 1 || clamp01(0.5) != 0.5 {
		t.Error("clamp01 错误")
	}
}

// ---- 模式 ↔ MPRIS 属性映射 ----

func TestLoopStatusFor(t *testing.T) {
	cases := []struct {
		mode queue.Mode
		want string
	}{
		{queue.Sequential, "Playlist"}, // 列表循环（播完回绕）
		{queue.RepeatOne, "Track"},     // 单曲循环
		{queue.Shuffle, "Playlist"},    // 随机播完也回绕，语义即列表循环
	}
	for _, c := range cases {
		if got := loopStatusFor(c.mode); got != c.want {
			t.Errorf("loopStatusFor(%v) = %q, want %q", c.mode, got, c.want)
		}
	}
}

func TestShuffleFor(t *testing.T) {
	if !shuffleFor(queue.Shuffle) {
		t.Error("Shuffle 模式应映射 Shuffle=true")
	}
	for _, m := range []queue.Mode{queue.Sequential, queue.RepeatOne} {
		if shuffleFor(m) {
			t.Errorf("模式 %v 不应映射 Shuffle=true", m)
		}
	}
}

func TestModeForLoopStatus(t *testing.T) {
	cases := []struct {
		val  string
		cur  queue.Mode
		want queue.Mode
	}{
		{"Track", queue.Sequential, queue.RepeatOne},
		{"Track", queue.Shuffle, queue.RepeatOne},
		{"None", queue.Shuffle, queue.Sequential}, // 方案 A：None 归入列表循环
		{"None", queue.RepeatOne, queue.Sequential},
		{"Playlist", queue.RepeatOne, queue.Sequential},  // 列表循环：单曲循环切走
		{"Playlist", queue.Sequential, queue.Sequential}, // 已是列表循环：不变
		{"Playlist", queue.Shuffle, queue.Shuffle},       // 随机保持：投影已是 Playlist，写 Playlist 不应关随机
	}
	for _, c := range cases {
		if got := modeForLoopStatus(c.val, c.cur); got != c.want {
			t.Errorf("modeForLoopStatus(%q, %v) = %v, want %v", c.val, c.cur, got, c.want)
		}
	}
}

func TestModeForShuffle(t *testing.T) {
	cases := []struct {
		b    bool
		cur  queue.Mode
		want queue.Mode
	}{
		{true, queue.Sequential, queue.Shuffle},
		{true, queue.RepeatOne, queue.Shuffle},
		{false, queue.Shuffle, queue.Sequential},  // 关随机：随机模式切回列表循环
		{false, queue.RepeatOne, queue.RepeatOne}, // 关随机：不动单曲循环
		{false, queue.Sequential, queue.Sequential},
	}
	for _, c := range cases {
		if got := modeForShuffle(c.b, c.cur); got != c.want {
			t.Errorf("modeForShuffle(%v, %v) = %v, want %v", c.b, c.cur, got, c.want)
		}
	}
}

// ---- handleEvent 测试 ----

func TestHandleEventProgress(t *testing.T) {
	s := newTestServer()
	fp := s.p.(*fakePlayer)
	fb := s.conn.(*fakeBus)
	fpr := s.props.(*fakeProps)

	fp.push(player.ProgressEvent{Position: 1.0, Duration: 217})
	s.handleEvent(<-fp.events)
	if got := fpr.GetMust(ifacePlayer, "Position"); got != int64(1000000) {
		t.Errorf("Position = %v, want 1000000", got)
	}
	if len(fb.emits) != 0 {
		t.Errorf("正常推进不应发 Seeked: %v", fb.emits)
	}

	fp.push(player.ProgressEvent{Position: 6.0, Duration: 217}) // 跳变 5s
	s.handleEvent(<-fp.events)
	if got := fpr.GetMust(ifacePlayer, "Position"); got != int64(6000000) {
		t.Errorf("Position = %v, want 6000000", got)
	}
	if len(fb.emits) != 1 || fb.emits[0].name != ifacePlayer+".Seeked" ||
		fb.emits[0].values[0] != int64(6000000) {
		t.Errorf("Seeked 信号异常: %#v", fb.emits)
	}
}

func TestHandleEventStateAndLifecycle(t *testing.T) {
	s := newTestServer()
	fp := s.p.(*fakePlayer)
	fpr := s.props.(*fakeProps)

	// 空队列/空闲时 mpv 的 pause=false 初值不应让 MPRIS 误报 Playing：
	// 无活动曲目时保持 Stopped（daemon 初始 pause 修正前，旧实现这里会广播 Playing）。
	fp.push(player.StateEvent{Playing: true})
	s.handleEvent(<-fp.events)
	if got := fpr.GetMust(ifacePlayer, "PlaybackStatus"); got != "Stopped" {
		t.Errorf("无活动曲目 Playing 事件后 status = %v, want Stopped", got)
	}
	fp.push(player.StateEvent{Playing: false})
	s.handleEvent(<-fp.events)
	if got := fpr.GetMust(ifacePlayer, "PlaybackStatus"); got != "Stopped" {
		t.Errorf("无活动曲目 Paused 事件后 status = %v, want Stopped", got)
	}

	// TrackStarted：metadata 来自缓存，Position 归零。此时 playing=false
	// （PlayPaused 会话恢复场景：文件已加载但 mpv 仍暂停）→ 必须报告 Paused。
	s.SetTrack(&model.Track{ID: "vid1", Title: "T", Artist: "A", Duration: 100, CoverURL: "http://c"})
	fp.push(player.TrackStartedEvent{Duration: 100})
	s.handleEvent(<-fp.events)
	md := fpr.GetMust(ifacePlayer, "Metadata").(map[string]dbus.Variant)
	if md["xesam:title"] != dbus.MakeVariant("T") {
		t.Errorf("Metadata 未整包替换: %v", md)
	}
	if got := fpr.GetMust(ifacePlayer, "PlaybackStatus"); got != "Paused" {
		t.Errorf("暂停态 TrackStarted 后 status = %v, want Paused", got)
	}
	if got := fpr.GetMust(ifacePlayer, "Position"); got != int64(0) {
		t.Errorf("TrackStarted 后 Position = %v, want 0", got)
	}

	// 真实播放态由 StateEvent 驱动：有活动曲目时 Playing/Paused 切换。
	fp.push(player.StateEvent{Playing: true})
	s.handleEvent(<-fp.events)
	if got := fpr.GetMust(ifacePlayer, "PlaybackStatus"); got != "Playing" {
		t.Errorf("有活动曲目 Playing 事件后 status = %v, want Playing", got)
	}
	fp.push(player.StateEvent{Playing: false})
	s.handleEvent(<-fp.events)
	if got := fpr.GetMust(ifacePlayer, "PlaybackStatus"); got != "Paused" {
		t.Errorf("有活动曲目 Paused 事件后 status = %v, want Paused", got)
	}

	// 新曲目首帧进度不触发 Seeked（基准已重置）
	fb := s.conn.(*fakeBus)
	fp.push(player.ProgressEvent{Position: 0.3, Duration: 100})
	s.handleEvent(<-fp.events)
	if len(fb.emits) != 0 {
		t.Errorf("新曲目首帧不应发 Seeked: %v", fb.emits)
	}

	// TrackEnded：状态 Stopped、Metadata 保留
	fp.push(player.TrackEndedEvent{})
	s.handleEvent(<-fp.events)
	if got := fpr.GetMust(ifacePlayer, "PlaybackStatus"); got != "Stopped" {
		t.Errorf("TrackEnded 后 status = %v, want Stopped", got)
	}
	if got := fpr.GetMust(ifacePlayer, "Metadata").(map[string]dbus.Variant)["xesam:title"]; got != dbus.MakeVariant("T") {
		t.Errorf("TrackEnded 后 Metadata 应保留: %v", got)
	}
}

// TestPlayPauseAfterPausedTrackStartedResumes 回归：daemon 启动恢复会话时文件
// 已加载但 mpv 暂停；TrackStarted 不得把 PlaybackStatus 写成 Playing，否则
// MPRIS 客户端按 PlayPause 会误发 Pause，无法恢复播放。
func TestPlayPauseAfterPausedTrackStartedResumes(t *testing.T) {
	s := newTestServer()
	fp := s.p.(*fakePlayer)
	fpr := s.props.(*fakeProps)

	s.SetTrack(&model.Track{ID: "vid1", Title: "T", Artist: "A", Duration: 100})
	fp.push(player.TrackStartedEvent{Duration: 100})
	s.handleEvent(<-fp.events)
	if got := fpr.GetMust(ifacePlayer, "PlaybackStatus"); got != "Paused" {
		t.Fatalf("暂停态 TrackStarted 后 status = %v, want Paused", got)
	}

	if err := s.PlayPause(); err != nil {
		t.Fatalf("PlayPause: %v", err)
	}
	if !fp.hasCall("Resume") {
		t.Error("PlaybackStatus=Paused 时 PlayPause 应转调 Resume")
	}
	if fp.hasCall("Pause") {
		t.Error("PlaybackStatus=Paused 时 PlayPause 不应误转调 Pause")
	}
}

// ---- 方法测试 ----

// TestNextPreviousTransfer 非空队列转调 controller 并刷新导航属性。
func TestNextPreviousTransfer(t *testing.T) {
	s := newTestServer()
	fpr := s.props.(*fakeProps)
	fc := newFakeController()
	fc.mode = queue.Sequential
	fc.len = 3
	s.SetController(fc)

	if err := s.Next(); err != nil {
		t.Fatalf("Next 转调失败: %v", err)
	}
	if err := s.Previous(); err != nil {
		t.Fatalf("Previous 转调失败: %v", err)
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if fc.nexts != 1 || fc.prevs != 1 {
		t.Errorf("转调次数 nexts=%d prevs=%d, want 1/1", fc.nexts, fc.prevs)
	}
	_ = fpr // CanGoNext 已在 SetController 时置 true
}

// TestNextEmptyQueueNotSupported 空队列（ErrEmpty）→ NotSupported。
func TestNextEmptyQueueNotSupported(t *testing.T) {
	s := newTestServer()
	fc := newFakeController()
	fc.nextErr = queue.ErrEmpty
	s.SetController(fc)

	err := s.Next()
	if err == nil || err.Name != "org.freedesktop.DBus.Error.NotSupported" {
		t.Fatalf("空队列 Next 应返回 NotSupported, got %v", err)
	}
}

// TestNextPreviousNilController 未注入 controller → NotSupported。
func TestNextPreviousNilController(t *testing.T) {
	s := newTestServer()
	if err := s.Next(); err == nil || err.Name != "org.freedesktop.DBus.Error.NotSupported" {
		t.Fatalf("未注入 controller 时 Next 应返回 NotSupported, got %v", err)
	}
	if err := s.Previous(); err == nil || err.Name != "org.freedesktop.DBus.Error.NotSupported" {
		t.Fatalf("未注入 controller 时 Previous 应返回 NotSupported, got %v", err)
	}
}

func TestMethodsForwardToPlayer(t *testing.T) {
	s := newTestServer()
	fp := s.p.(*fakePlayer)

	if err := s.Play(); err != nil {
		t.Fatal(err)
	}
	if err := s.Pause(); err != nil {
		t.Fatal(err)
	}
	// PlayPause：当前 Paused → Resume
	if err := s.PlayPause(); err != nil {
		t.Fatal(err)
	}
	// PlayPause：当前 Playing → Pause
	s.props.(*fakeProps).SetMust(ifacePlayer, "PlaybackStatus", "Playing")
	if err := s.PlayPause(); err != nil {
		t.Fatal(err)
	}
	if err := s.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := s.Seek(5e6); err != nil { // +5s
		t.Fatal(err)
	}
	if !fp.hasCall("Resume") || !fp.hasCall("Pause") {
		t.Error("Resume/Pause 未转调")
	}
	// Stop = Pause + Seek(0)
	if !fp.hasCall("Seek,0") {
		t.Error("Stop 未 Seek(0)")
	}
	// Seek 目标 = 当前 Position(0) + 5s
	if !fp.hasCall("Seek,5") {
		t.Error("Seek 换算错误，需要 Seek,5")
	}
}

func TestSetPosition(t *testing.T) {
	s := newTestServer()
	fp := s.p.(*fakePlayer)

	// 无曲目时任何 trackId 都拒绝
	err := s.SetPosition(trackIDPath("vid1"), 3e6)
	if err == nil || err.Name != "org.freedesktop.DBus.Error.InvalidArgs" {
		t.Fatalf("无曲目应返回 InvalidArgs: %v", err)
	}
	// 无曲目 + 空 ObjectPath → InvalidArgs（旧校验会绕过 trackId 检查误放行到 Seek）
	err = s.SetPosition("", 3e6)
	if err == nil || err.Name != "org.freedesktop.DBus.Error.InvalidArgs" {
		t.Fatalf("无曲目 + 空 trackId 应返回 InvalidArgs: %v", err)
	}
	if fp.hasCall("Seek") {
		t.Fatal("拒绝场景不应转调 Seek")
	}

	s.SetTrack(&model.Track{ID: "vid1", Title: "T"})
	// 匹配 trackId → Seek(3)
	if err := s.SetPosition(trackIDPath("vid1"), 3e6); err != nil {
		t.Fatalf("合法 SetPosition 失败: %v", err)
	}
	if !fp.hasCall("Seek,3") {
		t.Fatal("SetPosition 未转调 Seek(3)")
	}
	// 不匹配 trackId → InvalidArgs
	if err := s.SetPosition(trackIDPath("other"), 3e6); err == nil ||
		err.Name != "org.freedesktop.DBus.Error.InvalidArgs" {
		t.Fatalf("不匹配 trackId 应返回 InvalidArgs: %v", err)
	}
}

func TestUnsupportedMethods(t *testing.T) {
	s := newTestServer()
	bad := []*dbus.Error{s.Next(), s.Previous(), s.OpenUri("http://x")}
	for _, err := range bad {
		if err == nil || err.Name != "org.freedesktop.DBus.Error.NotSupported" {
			t.Errorf("应返回 NotSupported: %v", err)
		}
	}
	// Raise/Quit：CanRaise/CanQuit=false，no-op 返回 nil
	if err := s.Raise(); err != nil {
		t.Errorf("Raise 应为 no-op nil: %v", err)
	}
	if err := s.Quit(); err != nil {
		t.Errorf("Quit 应为 no-op nil: %v", err)
	}
}

func TestVolumeCallback(t *testing.T) {
	s := newTestServer()
	fp := s.p.(*fakePlayer)
	fpr := s.props.(*fakeProps)

	// 合法：0.5 → SetVolume(50)，返回 nil
	if err := s.volumeCallback(&prop.Change{Value: 0.5}); err != nil {
		t.Fatalf("合法音量被拒: %v", err)
	}
	if !fp.hasCall("SetVolume,50") {
		t.Fatal("音量未转调 SetVolume(50)")
	}
	// 越界 → InvalidArgs 且不转调
	fp.mu.Lock()
	fp.calls = nil
	fp.mu.Unlock()
	if err := s.volumeCallback(&prop.Change{Value: 1.5}); err == nil {
		t.Fatal("越界音量应报错")
	}
	if fp.hasCall("SetVolume") {
		t.Fatal("越界音量不应转调 mpv")
	}
	// 类型错误
	if err := s.volumeCallback(&prop.Change{Value: "x"}); err == nil {
		t.Fatal("非数值音量应报错")
	}
	// 注意：props 未变化（回调失败时 prop 包不会写入）
	if got := fpr.GetMust(ifacePlayer, "Volume"); got != nil && got != 1.0 {
		t.Logf("Volume 属性当前值: %v（本测试不校验）", got)
	}
}

// TestLoopStatusCallback 合法值转调 SetMode（含保持逻辑），非法值 InvalidArgs。
func TestLoopStatusCallback(t *testing.T) {
	s := newTestServer()
	fc := newFakeController()
	fc.mode = queue.Sequential
	s.SetController(fc)

	// Track → RepeatOne
	if err := s.loopStatusCallback(&prop.Change{Value: "Track"}); err != nil {
		t.Fatalf("写 LoopStatus=Track 被拒: %v", err)
	}
	// None → Sequential
	if err := s.loopStatusCallback(&prop.Change{Value: "None"}); err != nil {
		t.Fatalf("写 LoopStatus=None 被拒: %v", err)
	}
	// Playlist + 当前 Shuffle → 保持 Shuffle
	fc.mu.Lock()
	fc.mode = queue.Shuffle
	fc.mu.Unlock()
	if err := s.loopStatusCallback(&prop.Change{Value: "Playlist"}); err != nil {
		t.Fatalf("写 LoopStatus=Playlist 被拒: %v", err)
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if len(fc.setModes) != 3 || fc.setModes[0] != queue.RepeatOne || fc.setModes[1] != queue.Sequential || fc.setModes[2] != queue.Shuffle {
		t.Errorf("setModes = %v, want [RepeatOne Sequential Shuffle]", fc.setModes)
	}

	// 非法值 → InvalidArgs 且不转调
	fc.setModes = nil
	if err := s.loopStatusCallback(&prop.Change{Value: "Loop"}); err == nil {
		t.Fatal("非法 LoopStatus 应报错")
	}
	if err := s.loopStatusCallback(&prop.Change{Value: 42}); err == nil {
		t.Fatal("非字符串 LoopStatus 应报错")
	}
	if len(fc.setModes) != 0 {
		t.Error("非法值不应转调 SetMode")
	}
}

// TestLoopStatusCallbackNilController 未注入 controller → Failed。
func TestLoopStatusCallbackNilController(t *testing.T) {
	s := newTestServer()
	if err := s.loopStatusCallback(&prop.Change{Value: "Track"}); err == nil {
		t.Fatal("未注入 controller 时应报错")
	}
}

// TestShuffleCallback 写 Shuffle 转调 SetMode（含保持逻辑）。
func TestShuffleCallback(t *testing.T) {
	s := newTestServer()
	fc := newFakeController()
	fc.mode = queue.Sequential
	s.SetController(fc)

	// true → Shuffle
	if err := s.shuffleCallback(&prop.Change{Value: true}); err != nil {
		t.Fatalf("写 Shuffle=true 被拒: %v", err)
	}
	// false + 当前 Shuffle → Sequential
	fc.mu.Lock()
	fc.mode = queue.Shuffle
	fc.mu.Unlock()
	if err := s.shuffleCallback(&prop.Change{Value: false}); err != nil {
		t.Fatalf("写 Shuffle=false 被拒: %v", err)
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if len(fc.setModes) != 2 || fc.setModes[0] != queue.Shuffle || fc.setModes[1] != queue.Sequential {
		t.Errorf("setModes = %v, want [Shuffle Sequential]", fc.setModes)
	}

	// 非 bool → InvalidArgs 且不转调
	fc.setModes = nil
	if err := s.shuffleCallback(&prop.Change{Value: "yes"}); err == nil {
		t.Fatal("非布尔 Shuffle 应报错")
	}
	if len(fc.setModes) != 0 {
		t.Error("非法值不应转调 SetMode")
	}
}

// TestCloseIdempotentAndPumpSafety Close 幂等且 Close 后 handleEvent 仍安全：
// 覆盖修复前的竞态 bug——Close 把 closeCh/conn/props 置 nil，pump goroutine
// 在 Close 后短暂存活期内读这些字段会空指针 panic。
func TestCloseIdempotentAndPumpSafety(t *testing.T) {
	s := newTestServer()
	fpr := s.props.(*fakeProps)

	// 连续两次 Close：不 panic、均返回 nil
	if err := s.Close(); err != nil {
		t.Fatalf("首次 Close 应返回 nil: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("重复 Close 应返回 nil: %v", err)
	}

	// Close 后 handleEvent 仍不 panic（模拟 pump 已出队、Close 后仍在处理的事件）
	s.SetTrack(&model.Track{ID: "vid1", Title: "T"})
	s.handleEvent(player.ProgressEvent{Position: 1.0, Duration: 100})
	if got := fpr.GetMust(ifacePlayer, "Position"); got != int64(1e6) {
		t.Errorf("Close 后 handleEvent 应仍更新属性: %v", got)
	}
}

// ---- 集成测试（真实 session bus，无总线时 Skip）----

// TestIntegrationMPRIS 在真实 session bus 上验证服务发现、属性读写、
// 方法调用与 Seeked 信号。CI 无总线时自动跳过。
func TestIntegrationMPRIS(t *testing.T) {
	if os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		t.Skip("无 session bus（DBUS_SESSION_BUS_ADDRESS 未设置），跳过集成测试")
	}

	fp := newFakePlayer()
	s := NewServer(fp)
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	client, err := dbus.ConnectSessionBus()
	if err != nil {
		t.Fatalf("连接客户端: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	obj := client.Object(serviceName, objectPath)

	// 服务名已注册
	if err := obj.Call("org.freedesktop.DBus.Peer.Ping", 0).Store(); err != nil {
		// Peer.Ping 可能未实现（godbus 自动处理），改用 NameHasOwner
		var has bool
		if err := client.Object("org.freedesktop.DBus", "/org/freedesktop/DBus").
			Call("org.freedesktop.DBus.NameHasOwner", 0, serviceName).Store(&has); err != nil || !has {
			t.Fatalf("服务名 %s 未被持有: %v", serviceName, err)
		}
	}

	// GetAll：Player 接口属性
	var all map[string]dbus.Variant
	if err := obj.Call("org.freedesktop.DBus.Properties.GetAll", 0, ifacePlayer).Store(&all); err != nil {
		t.Fatalf("GetAll: %v", err)
	}
	if all["PlaybackStatus"].Value() != "Stopped" {
		t.Errorf("初始 PlaybackStatus = %v, want Stopped", all["PlaybackStatus"])
	}
	if all["Rate"].Value() != 1.0 {
		t.Errorf("Rate = %v, want 1.0", all["Rate"])
	}
	if all["CanControl"].Value() != true {
		t.Errorf("CanControl = %v, want true", all["CanControl"])
	}
	if all["CanGoNext"].Value() != false {
		t.Errorf("CanGoNext = %v, want false", all["CanGoNext"])
	}
	// 根接口属性（另一个 GetAll）
	var rootAll map[string]dbus.Variant
	if err := obj.Call("org.freedesktop.DBus.Properties.GetAll", 0, ifaceRoot).Store(&rootAll); err != nil {
		t.Fatalf("GetAll(root): %v", err)
	}
	if rootAll["CanQuit"].Value() != false {
		t.Errorf("CanQuit = %v, want false", rootAll["CanQuit"])
	}
	if rootAll["Identity"].Value() != "music-tui" {
		t.Errorf("Identity = %v, want music-tui", rootAll["Identity"])
	}
	if rootAll["SupportedUriSchemes"].Value() == nil {
		t.Errorf("SupportedUriSchemes 缺失")
	}

	// 方法调用：Pause → fake 记录
	if err := obj.Call("org.mpris.MediaPlayer2.Player.Pause", 0).Err; err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if !fp.hasCall("Pause") {
		t.Fatal("Pause 未转调播放器")
	}

	// 不支持方法 → NotSupported
	if err := obj.Call("org.mpris.MediaPlayer2.Player.Next", 0).Err; err == nil {
		t.Fatal("Next 应返回错误")
	}

	// 音量写入（0-1）：Set → SetVolume(50)
	if err := obj.Call("org.freedesktop.DBus.Properties.Set", 0,
		ifacePlayer, "Volume", dbus.MakeVariant(0.5)).Err; err != nil {
		t.Fatalf("Set Volume: %v", err)
	}
	if !fp.hasCall("SetVolume,50") {
		t.Fatal("Volume 写入未转调 SetVolume(50)")
	}
	// 越界拒绝
	if err := obj.Call("org.freedesktop.DBus.Properties.Set", 0,
		ifacePlayer, "Volume", dbus.MakeVariant(2.0)).Err; err == nil {
		t.Fatal("越界音量应被拒绝")
	}

	// 事件 → 属性 + Seeked 信号
	sigCh := make(chan *dbus.Signal, 16)
	client.Signal(sigCh)
	if err := client.AddMatchSignal(dbus.WithMatchInterface(ifacePlayer), dbus.WithMatchMember("Seeked")); err != nil {
		t.Fatalf("AddMatchSignal: %v", err)
	}
	s.SetTrack(&model.Track{ID: "vid1", Title: "T", Artist: "A", Duration: 100})
	fp.push(player.TrackStartedEvent{Duration: 100})
	fp.push(player.ProgressEvent{Position: 1.0, Duration: 100})
	fp.push(player.ProgressEvent{Position: 6.0, Duration: 100}) // 跳变 5s → Seeked

	waitFor(t, 3*time.Second, func() bool {
		var pos int64
		if err := obj.Call("org.freedesktop.DBus.Properties.Get", 0,
			ifacePlayer, "Position").Store(&pos); err != nil {
			return false
		}
		return pos == 6e6
	})
	select {
	case sig := <-sigCh:
		if sig.Name != ifacePlayer+".Seeked" {
			t.Fatalf("信号名 = %v", sig.Name)
		}
		if len(sig.Body) != 1 || sig.Body[0] != int64(6e6) {
			t.Fatalf("Seeked 参数 = %v, want [6000000]", sig.Body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("未收到 Seeked 信号")
	}

	// Metadata 可见
	var md map[string]dbus.Variant
	if err := obj.Call("org.freedesktop.DBus.Properties.Get", 0,
		ifacePlayer, "Metadata").Store(&md); err != nil {
		t.Fatalf("Get Metadata: %v", err)
	}
	if md["xesam:title"].Value() != "T" {
		t.Errorf("Metadata title = %v, want T", md["xesam:title"])
	}

	// SetPosition：先错误 trackId（原始路径格式，正好验证旧格式被 hex 后拒绝），
	// 再正确 trackId（hex 编码后的合法路径）
	if err := obj.Call("org.mpris.MediaPlayer2.Player.SetPosition", 0,
		dbus.ObjectPath("/org/mpris/MediaPlayer2/TrackList/wrong"), int64(3e6)).Err; err == nil {
		t.Fatal("错误 trackId 应被拒绝")
	}
	if err := obj.Call("org.mpris.MediaPlayer2.Player.SetPosition", 0,
		trackIDPath("vid1"), int64(3e6)).Err; err != nil {
		t.Fatalf("SetPosition: %v", err)
	}
	if !fp.hasCall("Seek,3") {
		t.Fatal("SetPosition 未转调 Seek(3)")
	}
}

// waitFor 轮询直到 cond 为真或超时。
func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("等待条件超时")
}

// TestIntegrationServiceNameConflict 第二个实例抢名失败（降级路径）。
func TestIntegrationServiceNameConflict(t *testing.T) {
	if os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		t.Skip("无 session bus，跳过集成测试")
	}
	s1 := NewServer(newFakePlayer())
	if err := s1.Start(); err != nil {
		t.Fatalf("第一个实例 Start: %v", err)
	}
	defer s1.Close()
	s2 := NewServer(newFakePlayer())
	if err := s2.Start(); err == nil {
		t.Fatal("第二个实例应抢名失败")
	}
}

// TestIntegrationCloseWaitsForPump 验证 Close 等 pump 退出后再关连接：
// 关闭窗口内处理事件不 panic，Close 后推事件也不崩（pump 已退出）。
func TestIntegrationCloseWaitsForPump(t *testing.T) {
	if os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		t.Skip("无 session bus，跳过集成测试")
	}
	fp := newFakePlayer()
	s := NewServer(fp)
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	fp.push(player.StateEvent{Playing: true}) // 关闭窗口内的事件处理不应 panic
	fp.push(player.TrackStartedEvent{Duration: 100})
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	fp.push(player.StateEvent{Playing: true}) // Close 后推事件也不应崩（pump 已退出）
	select {
	case <-s.pumpDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Close 后 pump 未退出")
	}
	// 幂等
	if err := s.Close(); err != nil {
		t.Fatalf("第二次 Close: %v", err)
	}
	// Close 后 Start 应被拒绝
	if err := s.Start(); err == nil {
		t.Fatal("Close 后 Start 应被拒绝")
	}
}

// ---- 死锁与注入时序回归测试 ----

// syncController 模拟 main.go 真实接线：controller.SetMode 触发 SyncMode
// （ui 侧 applyMode→notifyModeChanged→SyncMode）。关键：SyncMode 必须等
// 回包之后执行——修复前 ui 在 applyMode（含 SyncMode→SetMust）完成前不
// 回包，而 SetMust 要抢 D-Bus 侧 prop.Set 持有的锁，循环等待死锁；修复后
// 先回包（callback 返回、prop.Set 释放锁）再执行 SyncMode。此处用独立
// goroutine 模拟 bubbletea 的异步执行，SetMode 立即返回（对应 dispatch 回包）；
// 若在回调内同步触发 SyncMode，SetMust 会自锁（本包内无法由 ui 修复打破）。
type syncController struct {
	inner    *fakeController
	srv      *Server
	syncDone chan struct{} // 每次 SetMode 触发一次同步完成信号（测试等它再断言）
}

func (c *syncController) PlayNext() error     { return c.inner.PlayNext() }
func (c *syncController) PlayPrevious() error { return c.inner.PlayPrevious() }
func (c *syncController) SetMode(m queue.Mode) {
	c.inner.SetMode(m)
	go func() {
		c.srv.SyncMode(m)
		c.syncDone <- struct{}{}
	}()
}
func (c *syncController) Mode() queue.Mode { return c.inner.Mode() }
func (c *syncController) Len() int         { return c.inner.Len() }

// TestLoopStatusSetNoDeadlock 全链路回归：客户端写 LoopStatus 时 controller.SetMode
// 触发 SyncMode（main.go 真实接线），不得死锁。修复前 props.Set 永挂
// （prop 锁 ↔ bubbletea reply 循环等待，reviewer 实证复现）：ui 在 applyMode
// （→notifyModeChanged→SyncMode→SetMust）完成前不回包，D-Bus 侧 prop.Set
// 持锁等 reply，SetMust 抢同一把锁——循环等待。修复后先回包释放锁，
// SyncMode 在 bubbletea goroutine 执行时锁已空闲。
func TestLoopStatusSetNoDeadlock(t *testing.T) {
	conn, err := dbus.SessionBusPrivateNoAutoStartup()
	if err != nil {
		t.Skipf("无 session bus: %v", err)
	}
	defer conn.Close()
	if err := conn.Auth(nil); err != nil {
		t.Skipf("session bus 认证失败: %v", err)
	}
	if err := conn.Hello(); err != nil {
		t.Skipf("session bus Hello 失败: %v", err)
	}

	s := &Server{p: newFakePlayer(), conn: &fakeBus{}}
	props, err := prop.Export(conn, "/org/mpris/MediaPlayer2/TestNoDeadlock", s.propertyMap())
	if err != nil {
		t.Fatalf("导出属性失败: %v", err)
	}
	s.props = props
	fc := newFakeController()
	fc.mode = queue.Sequential
	sc := &syncController{inner: fc, srv: s, syncDone: make(chan struct{}, 1)}
	s.SetController(sc)

	done := make(chan error, 1)
	go func() {
		// 注意：props.Set 返回 *dbus.Error（静态类型），直接发到 error 通道会
		// 退化为“非 nil 接口包装 nil 指针”，断言处误报失败——先判 nil 再发。
		if derr := props.Set(ifacePlayer, "LoopStatus", dbus.MakeVariant("Track")); derr != nil {
			done <- fmt.Errorf("Set 失败: %s", derr.Name)
			return
		}
		done <- nil
	}()
	select {
	case derr := <-done:
		if derr != nil {
			t.Fatalf("写 LoopStatus 失败: %v", derr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("死锁：props.Set(LoopStatus) 3 秒未返回（prop 锁 ↔ bubbletea reply 循环等待）")
	}
	// Set 返回后回调链路已结束：等 SyncMode（模拟的 bubbletea 侧）完成，
	// 再断言写生效与同步结果（并发可预期：锁已释放，SetMust 必然放行）。
	select {
	case <-sc.syncDone:
	case <-time.After(3 * time.Second):
		t.Fatal("SyncMode 未完成（回包后锁应已释放，SetMust 不应再阻塞）")
	}
	if got := props.GetMust(ifacePlayer, "LoopStatus"); got != "Track" {
		t.Errorf("LoopStatus = %v, want Track（写已生效）", got)
	}
}

// TestSetControllerBeforeStartSyncsLater SetController 在 Start 前调用时，
// props 建立后 syncFromController 补齐初始投影（LoopStatus/Shuffle/CanGoNext）。
func TestSetControllerBeforeStartSyncsLater(t *testing.T) {
	s := &Server{p: newFakePlayer()} // props 未建（模拟 Start 前）
	fc := newFakeController()
	fc.mode = queue.RepeatOne
	fc.len = 3
	s.SetController(fc)
	// 模拟 Start 导出 props 后补同步
	s.props = newFakeProps()
	s.syncFromController()
	fpr := s.props.(*fakeProps)
	if got := fpr.GetMust(ifacePlayer, "LoopStatus"); got != "Track" {
		t.Errorf("LoopStatus = %v, want Track", got)
	}
	if got := fpr.GetMust(ifacePlayer, "Shuffle"); got != false {
		t.Errorf("Shuffle = %v, want false", got)
	}
	if got := fpr.GetMust(ifacePlayer, "CanGoNext"); got != true {
		t.Errorf("CanGoNext = %v, want true（Len=3>1）", got)
	}
}

// TestSetTrackRefreshesMetadataAfterTrackStarted AI 识别结果异步到达后 ui
// 以同一 trackid 再次 SetTrack：已广播的 Metadata（TrackStarted 后）立即
// 更新标题/歌手；TrackStarted 前不同曲目的 SetTrack 不提前广播。
func TestSetTrackRefreshesMetadataAfterTrackStarted(t *testing.T) {
	s := newTestServer()
	fp := s.p.(*fakePlayer)
	tr := &model.Track{ID: "vid1", Title: "原始标题", Artist: "频道", Duration: 100}

	s.SetTrack(tr)
	md := s.props.GetMust(ifacePlayer, "Metadata").(map[string]dbus.Variant)
	if len(md) != 0 {
		t.Fatalf("TrackStarted 前 SetTrack 不应广播 Metadata: %v", md)
	}

	fp.push(player.TrackStartedEvent{Duration: 100})
	s.handleEvent(<-fp.events)
	md = s.props.GetMust(ifacePlayer, "Metadata").(map[string]dbus.Variant)
	if md["xesam:title"] != dbus.MakeVariant("原始标题") {
		t.Fatalf("TrackStarted 后 Metadata title = %v, want 原始标题", md["xesam:title"])
	}

	// AI 识别出更准确的歌名/歌手：同 trackid 的 SetTrack 立即重发 Metadata。
	cleaned := *tr
	cleaned.Title, cleaned.Artist = "晴天", "周杰伦"
	s.SetTrack(&cleaned)
	md = s.props.GetMust(ifacePlayer, "Metadata").(map[string]dbus.Variant)
	if md["xesam:title"] != dbus.MakeVariant("晴天") {
		t.Errorf("AI 标题更新后 Metadata title = %v, want 晴天", md["xesam:title"])
	}
	if !reflect.DeepEqual(md["xesam:artist"], dbus.MakeVariant([]string{"周杰伦"})) {
		t.Errorf("AI 标题更新后 Metadata artist = %v, want [周杰伦]", md["xesam:artist"])
	}

	// 新曲目（不同 trackid）在 TrackStarted 前 SetTrack 不得提前替换 Metadata。
	s.SetTrack(&model.Track{ID: "vid2", Title: "下一首", Artist: "某人"})
	md = s.props.GetMust(ifacePlayer, "Metadata").(map[string]dbus.Variant)
	if md["xesam:title"] != dbus.MakeVariant("晴天") {
		t.Errorf("新曲目 TrackStarted 前不应替换 Metadata，title = %v", md["xesam:title"])
	}
}
