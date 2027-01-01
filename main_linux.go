//go:build linux

package main

import (
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"

	"music-tui/config"
	"music-tui/cover"
	"music-tui/coverrender"
	"music-tui/engine"
	"music-tui/ipc"
	"music-tui/logger"
	"music-tui/lyrics"
	"music-tui/lyricshm"
	"music-tui/model"
	"music-tui/mpris"
	"music-tui/player"
	"music-tui/proto"
	"music-tui/queue"
	"music-tui/search"
	"music-tui/service"
	"music-tui/singleinstance"
	"music-tui/ui"
	"music-tui/ytm"
)

const daemonStartTimeout = 15 * time.Second

// runPlatform Linux 分发：--daemon 进入后台守护进程，否则作为 TUI 客户端连接/拉起
// 后台 daemon（mpd/mpc 模型）。
func runPlatform() error {
	fs := flag.NewFlagSet("music-tui", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	daemon := fs.Bool("daemon", false, "以后台 daemon 模式运行（无 TUI）")
	ownerFD := fs.Int("owner-fd", -1, "owner 管道读端 fd（由 TUI 拉起时传入）")
	if err := fs.Parse(os.Args[1:]); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if *daemon {
		if *ownerFD != -1 && *ownerFD < 3 {
			return fmt.Errorf("--owner-fd 非法: %d", *ownerFD)
		}
		var owner *os.File
		if *ownerFD >= 3 {
			owner = os.NewFile(uintptr(*ownerFD), "owner-pipe")
		}
		return runDaemon(owner)
	}
	if *ownerFD != -1 {
		return fmt.Errorf("--owner-fd 仅用于 --daemon")
	}
	return runLinuxClient()
}

// ---- 路径与连接 ----

// daemonRuntimeDir 后台运行目录：${XDG_RUNTIME_DIR}/music-tui；未设时使用
// TempDir/music-tui-<uid>（避免多用户冲突）。
func daemonRuntimeDir() (string, error) {
	if d := os.Getenv("XDG_RUNTIME_DIR"); d != "" {
		return filepath.Join(d, "music-tui"), nil
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("music-tui-%d", os.Getuid())), nil
}

func daemonSocketPath() (string, error) {
	dir, err := daemonRuntimeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "daemon.sock"), nil
}

func daemonStartLogPath(dir string) string {
	return filepath.Join(dir, "daemon-start.log")
}

// connectOrStartDaemon 优先连接已有后台；连接失败则拉起自身 --daemon 并等待就绪。
// 返回的 ownerPipe 非 nil 表示本次 TUI 拉起了 daemon（退出时关闭写端触发其退出）。
func connectOrStartDaemon() (*ipc.Client, *os.File, error) {
	sockPath, err := daemonSocketPath()
	if err != nil {
		return nil, nil, err
	}
	if c, err := ipc.Dial(sockPath); err == nil {
		return c, nil, nil
	}

	// 需要拉起后台：先做依赖检测，避免启动后才失败。
	if _, err := requireTool("mpv"); err != nil {
		return nil, nil, err
	}
	dir, err := daemonRuntimeDir()
	if err != nil {
		return nil, nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, fmt.Errorf("创建后台运行目录: %w", err)
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, nil, fmt.Errorf("获取可执行文件路径: %w", err)
	}

	// owner 管道：子进程读端经 ExtraFiles 传为 fd 3；父进程保留写端。
	pipeR, pipeW, err := os.Pipe()
	if err != nil {
		return nil, nil, fmt.Errorf("创建 owner 管道: %w", err)
	}
	logPath := daemonStartLogPath(dir)
	errFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		_ = pipeR.Close()
		_ = pipeW.Close()
		return nil, nil, fmt.Errorf("创建后台启动日志: %w", err)
	}

	cmd := exec.Command(exe, "--daemon", "--owner-fd=3")
	cmd.ExtraFiles = []*os.File{pipeR}
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = errFile
	// 独立会话：不接收终端 SIGHUP/SIGINT（生命周期由 owner 管道/信号处理器控制）。
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	startErr := cmd.Start()
	_ = pipeR.Close()
	_ = errFile.Close()
	if startErr != nil {
		_ = pipeW.Close()
		return nil, nil, fmt.Errorf("拉起后台失败: %w", startErr)
	}
	go func() { _ = cmd.Wait() }()

	deadline := time.Now().Add(daemonStartTimeout)
	for {
		if c, err := ipc.Dial(sockPath); err == nil {
			return c, pipeW, nil
		}
		if time.Now().After(deadline) {
			_ = pipeW.Close() // 让已启动的后台在 owner 管道 EOF 时退出
			detail := strings.TrimSpace(readFileTail(logPath, 2048))
			if detail != "" {
				return nil, nil, fmt.Errorf("启动后台超时: %s", detail)
			}
			return nil, nil, fmt.Errorf("启动后台超时（可查看 %s）", logPath)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// readFileTail 读取文件末尾最多 max 字节（失败返回空串）。
func readFileTail(path string, max int) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return ""
	}
	start := int64(0)
	if st.Size() > int64(max) {
		start = st.Size() - int64(max)
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return ""
	}
	b, err := io.ReadAll(io.LimitReader(f, int64(max)))
	if err != nil {
		return ""
	}
	return string(b)
}

// ---- TUI 客户端 ----

func runLinuxClient() error {
	logger.Init(logger.LevelInfo)
	cfgRoot, err := os.UserConfigDir()
	if err != nil {
		return fmt.Errorf("获取用户配置目录失败: %w", err)
	}
	cfg, err := loadConfig(filepath.Join(cfgRoot, "music-tui", "config.json"))
	if err != nil {
		return fmt.Errorf("加载配置失败: %w", err)
	}
	logger.SetLevel(logger.ParseLevel(cfg.Log.Level))

	// 客户端本地搜索依赖 yt-dlp；mpv 由后台 daemon 负责（拉起时检测）。
	ytdlpPath, err := requireYtdlp(cfg.Ytdlp.Path)
	if err != nil {
		return err
	}

	client, ownerPipe, err := connectOrStartDaemon()
	if err != nil {
		return err
	}
	defer func() {
		_ = client.Close()
		if ownerPipe != nil {
			_ = ownerPipe.Close()
		}
	}()

	// YT Music 登录 cookie：只读本地配置（daemon 已启动并负责导出/更新 cookie 文件）。
	var cookieFile string
	if ytStore, err := ytm.NewStore(filepath.Join(cfgRoot, "music-tui", "ytm.json")); err == nil {
		if p := ytStore.Login().CookiesPath; p != "" {
			if _, serr := os.Stat(p); serr == nil {
				cookieFile = p
			}
		}
	}
	cacheRoot, err := os.UserCacheDir()
	if err != nil {
		return fmt.Errorf("获取用户缓存目录失败: %w", err)
	}
	covers, err := cover.NewFetcher(filepath.Join(cacheRoot, "music-tui", "covers"))
	if err != nil {
		return fmt.Errorf("初始化封面缓存失败: %w", err)
	}
	searchAdapter := search.NewYouTubeAdapter(ytdlpPath)
	searchAdapter.SetGlobalYTDlp(cookieFile, cfg.Ytdlp.Headers)
	searchAdapter.SetGlobalProxy(cfg.Ytdlp.Proxy)

	var lyricFile *lyricshm.Writer
	if cfg.LyricFile.Enabled {
		lyricFile = lyricshm.New(lyricshm.DefaultPath)
	}
	model := ui.NewClientModel(client, searchAdapter, covers, lyricFile)
	queryTerminalCapability()
	p := tea.NewProgram(model)
	if _, err := p.Run(); err != nil {
		return fmt.Errorf("TUI 运行失败: %w", err)
	}
	return nil
}

// buildLyricsFetcher 构建歌词获取客户端（多源并发 + 可选 OpenAI 增强）。
// daemon 侧使用：歌词获取/缓存/AI 识别全部在后台，TUI 只消费歌词状态。
func buildLyricsFetcher(cfg *config.Config) lyrics.Fetcher {
	lc := lyrics.NewClient(userAgent)
	syncedSources := lyrics.NewSyncedSources()
	plainSources := lyrics.NewPlainSources()
	multi := lyrics.NewMultiClient(lc)
	multi.EnableCNSources(syncedSources...)
	multi.EnablePlainSources(plainSources...)
	var lyClient lyrics.Fetcher = multi
	if cfg.OpenAI.APIKey != "" {
		ai := lyrics.NewOpenAIClientWithBaseURL(cfg.OpenAI.APIKey, cfg.OpenAI.Model, cfg.OpenAI.BaseURL)
		enhanced, err := lyrics.NewEnhancedClient(lc, ai, filepath.Join(cfg.Cache.Dir, "lyrics"))
		if err != nil {
			fmt.Fprintf(os.Stderr, "music-tui: 警告：AI 歌词缓存初始化失败，已降级确定性匹配: %v\n", err)
			logger.Warn("AI 歌词缓存初始化失败，已降级确定性匹配: %v", err)
		} else {
			enhanced.EnableCNSources(syncedSources...)
			enhanced.EnablePlainSources(plainSources...)
			lyClient = enhanced
		}
	}
	return lyClient
}

// queryTerminalCapability 查询终端图形能力（封面渲染用）；必须在 TUI 接管 stdin 前完成。
func queryTerminalCapability() {
	if mode, ok := coverrender.QueryCapability(250 * time.Millisecond); ok {
		coverrender.SetCapability(mode)
		logger.Info("终端能力查询: %v（应答 %q）", mode, coverrender.LastQueryRaw())
	} else if r := coverrender.LastQueryRaw(); r != "" {
		logger.Info("终端能力查询: 未确认（应答 %q）", r)
	} else {
		logger.Info("终端能力查询: 无应答")
	}
	if os.Getenv("TMUX") != "" {
		if termName, ok := tmuxClientTermName(); ok && strings.Contains(strings.ToLower(termName), "kitty") {
			coverrender.SetCapability(coverrender.ModeKitty)
			coverrender.SetTMUXKittyRelay(true)
			logger.Info("tmux 外层终端 %q 支持 kitty，允许中继", termName)
		}
	}
}

// ---- daemon 守护进程 ----

func runDaemon(owner *os.File) error {
	logger.Init(logger.LevelInfo)
	cfgRoot, err := os.UserConfigDir()
	if err != nil {
		return fmt.Errorf("获取用户配置目录失败: %w", err)
	}
	cfg, err := loadConfig(filepath.Join(cfgRoot, "music-tui", "config.json"))
	if err != nil {
		return fmt.Errorf("加载配置失败: %w", err)
	}
	logger.SetLevel(logger.ParseLevel(cfg.Log.Level))

	mpvPath, err := requireTool("mpv")
	if err != nil {
		return err
	}
	ytdlpPath, err := requireYtdlp(cfg.Ytdlp.Path)
	if err != nil {
		return err
	}

	dir, err := daemonRuntimeDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("创建后台运行目录: %w", err)
	}
	lock, err := singleinstance.Acquire(filepath.Join(dir, "daemon.lock"))
	if err != nil {
		return fmt.Errorf("后台已在运行或无法获取后台锁: %w", err)
	}
	defer lock.Close()
	if owner != nil {
		defer owner.Close()
	}

	hist, err := loadHistory(filepath.Join(cfgRoot, "music-tui", "history.json"))
	if err != nil {
		return fmt.Errorf("加载历史记录失败: %w", err)
	}
	sess, err := loadSession(filepath.Join(cfgRoot, "music-tui", "session.json"))
	if err != nil {
		return fmt.Errorf("加载会话失败: %w", err)
	}
	pls, err := loadPlaylists(filepath.Join(cfgRoot, "music-tui", "playlists.json"))
	if err != nil {
		return fmt.Errorf("加载播放列表失败: %w", err)
	}
	ytStore, err := loadYTM(filepath.Join(cfgRoot, "music-tui", "ytm.json"))
	if err != nil {
		return fmt.Errorf("加载 YT Music 配置失败: %w", err)
	}
	cacheRoot, err := os.UserCacheDir()
	if err != nil {
		return fmt.Errorf("获取用户缓存目录失败: %w", err)
	}
	cookieFile, _ := ytStore.CookieFile()
	ytdlpHeaders := cfg.Ytdlp.Headers
	cm := loadCache(cfg.Cache, ytdlpPath, cfg.Ytdlp.Proxy, cookieFile, ytdlpHeaders)

	// 启动 mpv（defer 保证退出时清理进程与 socket）。
	mpv := player.NewMpvPlayer(mpvPath, ipcSocketPath(), cookieFile, ytdlpHeaders)
	mpv.SetYtdlpOptions(cfg.Ytdlp.Path, cfg.Ytdlp.Proxy)
	if err := mpv.Start(); err != nil {
		return fmt.Errorf("启动 mpv 失败: %w", err)
	}
	defer mpv.Close()
	// daemon 启动默认暂停：避免 mpv 空闲时 pause=false 被 MPRIS/TUI 误判为
	// Playing；后续 Play/PlayPaused 会分别显式复位/保持暂停态。
	if err := mpv.Pause(); err != nil {
		logger.Warn("后台启动初始暂停失败（继续启动）: %v", err)
	}

	// 播放引擎：New 内同步恢复会话状态（队列/当前曲），Start（由 service.New
	// 触发）才真正启动循环并 PlayPaused。
	eng := engine.New(engine.Deps{
		Player:          mpv,
		Cache:           cm,
		History:         hist,
		Session:         sess,
		YtdlpConfigured: cookieFile != "" || len(ytdlpHeaders) > 0,
	})

	// MPRIS 必须在 engine 开始恢复加载前启动（避免错过初始 StateEvent /
	// TrackStarted），并预置恢复后的当前曲目供 TrackStarted 发布 Metadata。
	ctrl := mprisAdapter{eng: eng}
	mprisSrv := mpris.NewServer(mpv)
	mprisSrv.SetCoverCacheDir(filepath.Join(cacheRoot, "music-tui", "covers"))
	if tr := eng.Snapshot().State.Track; tr != nil {
		mprisSrv.SetTrack(tr)
	}
	mprisSrv.SetController(ctrl)
	if err := mprisSrv.Start(); err != nil {
		logger.Warn("MPRIS 服务不可用（不影响播放器）: %v", err)
	} else {
		defer mprisSrv.Close()
	}

	searchAdapter := search.NewYouTubeAdapter(ytdlpPath)
	searchAdapter.SetGlobalYTDlp(cookieFile, ytdlpHeaders)
	searchAdapter.SetGlobalProxy(cfg.Ytdlp.Proxy)
	ytClient := ytm.NewClient(ytStore, searchAdapter)
	lyClient := buildLyricsFetcher(cfg)
	svc := service.New(service.Deps{
		Engine:    eng,
		History:   hist,
		Playlists: pls,
		YTM:       ytClient,
		Lyrics:    lyClient,
	})
	defer svc.Close()

	// MPRIS 元数据/状态桥：在 engine 启动后接收曲目与模式快照。
	bridge := newMPRISBridge(mprisSrv, svc, ctrl)
	bridge.Start()
	defer bridge.Close()

	// IPC 监听（放在组装完成后：就绪即可服务 TUI）。
	sockPath := filepath.Join(dir, "daemon.sock")
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return fmt.Errorf("监听后台 socket: %w", err)
	}
	defer os.Remove(sockPath)
	backend := &backendWithMPRIS{Backend: svc, bridge: bridge}
	srv := ipc.NewServer(backend, ln)
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve() }()
	defer srv.Close()

	// 退出触发：信号 / owner 管道 EOF / IPC 服务异常退出。
	shutdown := make(chan struct{})
	var once sync.Once
	trigger := func() { once.Do(func() { close(shutdown) }) }

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	signal.Ignore(syscall.SIGHUP)
	go func() {
		select {
		case <-sigCh:
			trigger()
		}
	}()

	if owner != nil {
		go func() {
			_, _ = io.Copy(io.Discard, owner)
			trigger()
		}()
	}
	go func() {
		if serr := <-serveDone; serr != nil {
			logger.Warn("IPC 服务退出: %v", serr)
		}
		trigger()
	}()

	<-shutdown
	logger.Info("后台服务退出")
	return nil
}

// ---- MPRIS 适配 ----

// mprisAdapter 把 engine 暴露的队列/模式能力适配给 mpris.Server 的 controller 接口。
type mprisAdapter struct{ eng *engine.Engine }

func (a mprisAdapter) PlayNext() error     { return a.eng.Next() }
func (a mprisAdapter) PlayPrevious() error { return a.eng.Previous() }
func (a mprisAdapter) SetMode(m queue.Mode) {
	a.eng.SetMode(m)
}
func (a mprisAdapter) Mode() queue.Mode { return a.eng.Mode() }
func (a mprisAdapter) Len() int         { return a.eng.Len() }

// mprisBridge 监听 service 状态快照，驱动 MPRIS Metadata/模式投影，并转发
// 前端发来的标题覆盖/封面刷新请求。
type mprisBridge struct {
	srv  *mpris.Server
	svc  *service.Service
	ctrl mprisAdapter

	mu             sync.Mutex
	cur            *model.Track
	curGen         int
	overrideID     string
	overrideTitle  string
	overrideArtist string
	lastMode       queue.Mode
	hasMode        bool

	cancel    func()
	done      chan struct{}
	wg        sync.WaitGroup
	closeOnce sync.Once
}

func newMPRISBridge(srv *mpris.Server, svc *service.Service, ctrl mprisAdapter) *mprisBridge {
	return &mprisBridge{srv: srv, svc: svc, ctrl: ctrl, curGen: -1, done: make(chan struct{})}
}

// Start 订阅 service 事件（独立于 IPC 客户端）。
func (b *mprisBridge) Start() {
	ch, cancel := b.svc.Subscribe()
	b.cancel = cancel
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		for {
			select {
			case <-b.done:
				return
			case ev, ok := <-ch:
				if !ok {
					return
				}
				b.handle(ev)
			}
		}
	}()
}

// Close 停止桥接（幂等）。
func (b *mprisBridge) Close() {
	b.closeOnce.Do(func() {
		close(b.done)
		if b.cancel != nil {
			b.cancel()
		}
		b.wg.Wait()
	})
}

func (b *mprisBridge) handle(ev proto.Event) {
	switch {
	case ev.State != nil:
		st := *ev.State
		b.mu.Lock()
		trackChanged := st.PlayGen != b.curGen ||
			(st.Track == nil) != (b.cur == nil) ||
			(st.Track != nil && b.cur != nil && st.Track.ID != b.cur.ID)
		if trackChanged {
			b.curGen = st.PlayGen
			if st.Track != nil {
				cp := *st.Track
				b.cur = &cp
			} else {
				b.cur = nil
			}
			b.setOverrideLocked("", "", "")
		}
		var track *model.Track
		if b.cur != nil {
			cp := *b.cur
			if b.overrideID == cp.ID && b.overrideTitle != "" {
				cp.Title, cp.Artist = b.overrideTitle, b.overrideArtist
			}
			track = &cp
		}
		modeChanged := !b.hasMode || st.Mode != b.lastMode
		b.lastMode = st.Mode
		b.hasMode = true
		b.mu.Unlock()
		if trackChanged {
			b.srv.SetTrack(track)
		}
		if modeChanged {
			b.srv.SyncMode(st.Mode)
		}
	case ev.Data != nil:
		// 队列长度变化（增删/清空）时刷新 CanGoNext/CanGoPrevious。
		b.srv.SetController(b.ctrl)
		// 歌词获取（含 AI 识别/手动标题）归 service 所有：展示标题覆盖随
		// Data.Lyrics 到达时同步到 MPRIS Metadata。
		if ev.Data.Lyrics != nil {
			b.applyLyricsDisplay(*ev.Data.Lyrics)
		}
	}
}

// setOverrideLocked 设置/清除当前曲目的展示标题覆盖（空标题 = 清除），返回
// 是否发生变化。调用方持有 b.mu。
func (b *mprisBridge) setOverrideLocked(trackID, title, artist string) bool {
	newID, newTitle, newArtist := "", "", ""
	if title != "" {
		newID, newTitle, newArtist = trackID, title, artist
	}
	if b.overrideID == newID && b.overrideTitle == newTitle && b.overrideArtist == newArtist {
		return false
	}
	b.overrideID, b.overrideTitle, b.overrideArtist = newID, newTitle, newArtist
	return true
}

// applyLyricsDisplay 把歌词状态中的标题覆盖同步到 MPRIS（只在值变化时重发）。
func (b *mprisBridge) applyLyricsDisplay(ls proto.LyricsState) {
	b.mu.Lock()
	if b.cur == nil || b.cur.ID != ls.TrackID {
		b.mu.Unlock()
		return
	}
	if !b.setOverrideLocked(ls.TrackID, ls.Title, ls.Artist) {
		b.mu.Unlock()
		return
	}
	cp := *b.cur
	if b.overrideTitle != "" {
		cp.Title, cp.Artist = b.overrideTitle, b.overrideArtist
	}
	b.mu.Unlock()
	b.srv.SetTrack(&cp)
}

// SetTrackDisplay 应用/清除 MPRIS 标题覆盖（AI/手动歌词识别后）。
func (b *mprisBridge) SetTrackDisplay(trackID, title, artist string) error {
	b.mu.Lock()
	if b.cur == nil || b.cur.ID != trackID {
		b.mu.Unlock()
		return nil
	}
	if !b.setOverrideLocked(trackID, title, artist) {
		b.mu.Unlock()
		return nil
	}
	cp := *b.cur
	if b.overrideTitle != "" {
		cp.Title, cp.Artist = b.overrideTitle, b.overrideArtist
	}
	b.mu.Unlock()
	b.srv.SetTrack(&cp)
	return nil
}

// RefreshMetadata 封面缓存更新后重发 Metadata（artUrl 优先 file://）。
func (b *mprisBridge) RefreshMetadata() { b.srv.RefreshMetadata() }

// backendWithMPRIS 在 service 之上拦截 MPRIS 补充命令（其余方法直接透传）。
type backendWithMPRIS struct {
	proto.Backend
	bridge *mprisBridge
}

func (b *backendWithMPRIS) RefreshMetadata() error {
	b.bridge.RefreshMetadata()
	return nil
}

func (b *backendWithMPRIS) SetTrackDisplay(trackID, title, artist string) error {
	return b.bridge.SetTrackDisplay(trackID, title, artist)
}
