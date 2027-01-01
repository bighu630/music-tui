//go:build !windows

package engine

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"music-tui/cache"
	"music-tui/history"
	"music-tui/model"
	"music-tui/player"
	"music-tui/session"
)

// ---- 假 yt-dlp 脚本（复用 cache 包测试的 POSIX sh 思路） ----

func fakeYtDlpBody(extra string) string {
	return `
out=""
prev=""
for a in "$@"; do
  if [ "$prev" = "-o" ]; then
    out=$(printf '%s' "$a" | sed 's/%(ext)s/webm/')
  fi
  prev="$a"
done
[ -n "$out" ] || exit 9
` + extra
}

const fakeAudioOut = `printf '\032\105\337\243' > "$out"
head -c 2044 /dev/zero >> "$out"`

func writeFakeYtDlpScript(t *testing.T, body string) string {
	t.Helper()
	script := filepath.Join(t.TempDir(), "yt-dlp")
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

func newFakeCacheManager(t *testing.T, script string) *cache.Manager {
	t.Helper()
	cm, err := cache.New(cache.Options{
		Enabled:    true,
		MaxEntries: 10,
		Dir:        filepath.Join(t.TempDir(), "cache"),
	}, script, "", "", nil)
	if err != nil {
		t.Fatalf("cache.New: %v", err)
	}
	return cm
}

func newCacheTestEnv(t *testing.T, cm *cache.Manager) *testEnv {
	t.Helper()
	dir := t.TempDir()
	hist, err := history.NewStore(filepath.Join(dir, "history.json"))
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	sess, err := session.NewStore(filepath.Join(dir, "session.json"))
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	fp := newFakePlayer()
	e := New(Deps{Player: fp, Cache: cm, History: hist, Session: sess})
	e.Start()
	t.Cleanup(e.Stop)
	return &testEnv{e: e, fp: fp, hist: hist, sess: sess, dir: dir}
}

func populateCache(t *testing.T, cm *cache.Manager, tr model.Track) string {
	t.Helper()
	done := cm.CacheAsync(tr)
	if done == nil {
		t.Fatalf("CacheAsync(%s) 应启动下载", tr.ID)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("缓存下载超时")
	}
	path, ok := cm.Lookup(tr.ID)
	if !ok {
		t.Fatalf("下载后缓存应命中: %s", tr.ID)
	}
	return path
}

func waitCacheFinished(t *testing.T, cm *cache.Manager, id string) {
	t.Helper()
	waitFor(t, func() bool { return cm.WaitDone(id) == nil }, "缓存下载应结束（inflight 清除）")
}

// ---- 缓存兜底 ----

func TestCacheFallbackSwitchesToCacheAvailableDuringPlayback(t *testing.T) {
	script := writeFakeYtDlpScript(t, fakeYtDlpBody(fakeAudioOut))
	cm := newFakeCacheManager(t, script)
	env := newCacheTestEnv(t, cm)
	notices, cancel := env.e.SubscribeNotices()
	defer cancel()

	tr := testTrack("a")
	env.e.PlayTrack(tr)
	waitPlayCount(t, env.fp, 1, "首曲应开始播放")
	if _, ok := cm.Lookup(tr.ID); ok {
		t.Fatal("初始不应有缓存")
	}
	// 播放期间缓存就绪（模拟预载/预热在后台完成）。
	cachePath := populateCache(t, cm, tr)

	env.fp.events <- player.ErrorEvent{Err: &player.LoadFailedError{FileError: "403"}}
	waitNotice(t, notices, "已改用缓存文件播放")
	waitFor(t, func() bool { return env.fp.lastPlayed() == cachePath }, "应改用缓存文件播放")
}

func TestCacheFallbackWaitsForInFlightDownloadThenPlaysLocal(t *testing.T) {
	release := filepath.Join(t.TempDir(), "release")
	script := writeFakeYtDlpScript(t, blockingBody(release, fakeAudioOut))
	cm := newFakeCacheManager(t, script)
	env := newCacheTestEnv(t, cm)
	notices, cancel := env.e.SubscribeNotices()
	defer cancel()

	tr := testTrack("a")
	env.e.PlayTrack(tr)
	waitPlayCount(t, env.fp, 1, "首曲应开始播放")
	if done := cm.CacheAsync(tr); done == nil {
		t.Fatal("CacheAsync 应启动后台下载")
	}
	env.fp.events <- player.ErrorEvent{Err: &player.LoadFailedError{FileError: "403"}}
	waitNotice(t, notices, "缓存下载中")

	if err := os.WriteFile(release, []byte("go"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitCacheFinished(t, cm, tr.ID)
	cachePath, ok := cm.Lookup(tr.ID)
	if !ok {
		t.Fatal("下载完成后缓存应命中")
	}
	waitNotice(t, notices, "已改用缓存文件播放")
	waitFor(t, func() bool { return env.fp.lastPlayed() == cachePath }, "下载完成应改用本地缓存")
}

func TestCacheFallbackDownloadFailureFallsThroughToRetry(t *testing.T) {
	oldAttempts, oldBackoff, oldRetry := cache.MaxDownloadAttempts, cache.DownloadRetryBackoff, RetryBackoff
	cache.MaxDownloadAttempts = 1
	cache.DownloadRetryBackoff = time.Millisecond
	RetryBackoff = 20 * time.Millisecond
	t.Cleanup(func() {
		cache.MaxDownloadAttempts = oldAttempts
		cache.DownloadRetryBackoff = oldBackoff
		RetryBackoff = oldRetry
	})

	release := filepath.Join(t.TempDir(), "release")
	body := fakeYtDlpBody(`while [ ! -f "` + release + `" ]; do sleep 0.02; done
echo "HTTP Error 403" >&2
exit 1`)
	cm := newFakeCacheManager(t, writeFakeYtDlpScript(t, body))
	env := newCacheTestEnv(t, cm)
	notices, cancel := env.e.SubscribeNotices()
	defer cancel()

	tr := testTrack("a")
	env.e.PlayTrack(tr)
	waitPlayCount(t, env.fp, 1, "首曲应开始播放")
	if done := cm.CacheAsync(tr); done == nil {
		t.Fatal("CacheAsync 应启动后台下载")
	}
	env.fp.events <- player.ErrorEvent{Err: &player.LoadFailedError{FileError: "403"}}
	waitNotice(t, notices, "缓存下载中")
	if err := os.WriteFile(release, []byte("go"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitCacheFinished(t, cm, tr.ID)
	waitNotice(t, notices, "正在自动重试")
}

func TestCacheFallbackTimeoutFallsThroughToRetry(t *testing.T) {
	oldWait, oldRetry := FallbackWaitTimeout, RetryBackoff
	FallbackWaitTimeout = 50 * time.Millisecond
	RetryBackoff = 20 * time.Millisecond
	t.Cleanup(func() {
		FallbackWaitTimeout = oldWait
		RetryBackoff = oldRetry
	})

	release := filepath.Join(t.TempDir(), "release")
	script := writeFakeYtDlpScript(t, blockingBody(release, fakeAudioOut))
	cm := newFakeCacheManager(t, script)
	env := newCacheTestEnv(t, cm)
	notices, cancel := env.e.SubscribeNotices()
	defer cancel()

	tr := testTrack("a")
	env.e.PlayTrack(tr)
	waitPlayCount(t, env.fp, 1, "首曲应开始播放")
	if done := cm.CacheAsync(tr); done == nil {
		t.Fatal("CacheAsync 应启动后台下载")
	}
	env.fp.events <- player.ErrorEvent{Err: &player.LoadFailedError{FileError: "403"}}
	waitNotice(t, notices, "缓存下载中")
	waitNotice(t, notices, "正在自动重试") // FallbackWaitTimeout 到期后恢复重试链路

	// 放行后台下载并等待其结束，避免遗留子进程。
	if err := os.WriteFile(release, []byte("go"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitCacheFinished(t, cm, tr.ID)
}

func TestCacheFallbackCanceledByPause(t *testing.T) {
	release := filepath.Join(t.TempDir(), "release")
	script := writeFakeYtDlpScript(t, blockingBody(release, fakeAudioOut))
	cm := newFakeCacheManager(t, script)
	env := newCacheTestEnv(t, cm)
	notices, cancel := env.e.SubscribeNotices()
	defer cancel()

	tr := testTrack("a")
	env.e.PlayTrack(tr)
	waitPlayCount(t, env.fp, 1, "首曲应开始播放")
	if done := cm.CacheAsync(tr); done == nil {
		t.Fatal("CacheAsync 应启动后台下载")
	}
	env.fp.events <- player.ErrorEvent{Err: &player.LoadFailedError{FileError: "403"}}
	waitNotice(t, notices, "缓存下载中")

	env.e.TogglePlay() // 缓存兜底等待中用户暂停 = 取消兜底
	waitNotice(t, notices, "已取消缓存兜底")
	waitFor(t, func() bool { return env.e.Snapshot().State.Ended }, "取消兜底应进入停止态")

	if err := os.WriteFile(release, []byte("go"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitCacheFinished(t, cm, tr.ID)
	time.Sleep(30 * time.Millisecond)
	if got := env.fp.lastPlayed(); got != tr.URL {
		t.Errorf("取消兜底后下载完成不应切本地文件: lastPlayed=%q want %q", got, tr.URL)
	}
}

func TestCachedFileLoadFailureRemovesEntryWithoutFallback(t *testing.T) {
	script := writeFakeYtDlpScript(t, fakeYtDlpBody(fakeAudioOut))
	cm := newFakeCacheManager(t, script)
	env := newCacheTestEnv(t, cm)
	notices, cancel := env.e.SubscribeNotices()
	defer cancel()

	tr := testTrack("a")
	cachePath := populateCache(t, cm, tr)
	env.e.PlayTrack(tr)
	waitFor(t, func() bool { return env.fp.lastPlayed() == cachePath }, "应直接播放缓存文件")

	env.fp.events <- player.ErrorEvent{Err: &player.LoadFailedError{FileError: "unexpected eof"}}
	waitNotice(t, notices, "缓存文件损坏")
	if _, ok := cm.Lookup(tr.ID); ok {
		t.Error("损坏缓存条目应被移除")
	}
}

// blockingBody 假脚本：等待 release 文件出现后执行 extra（extra 可用 $out）。
func blockingBody(release, extra string) string {
	return fakeYtDlpBody(`while [ ! -f "` + release + `" ]; do sleep 0.02; done
` + extra)
}
