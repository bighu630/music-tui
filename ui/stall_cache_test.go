package ui

import (
	"testing"

	"music-tui/player"
)

func TestStallUsesCompletedCacheBeforeSkipping(t *testing.T) {
	m, fp, cm, dir := newCacheTestModel(t, nil)
	disabled := newTestModel(t, newFakePlayer(), &fakeSearchAdapter{}, nil).cache
	m.cache = disabled // Cache becomes available only after the restarted network stream loads.
	oldDuration := toastErrorDuration
	toastErrorDuration = 0
	t.Cleanup(func() { toastErrorDuration = oldDuration })
	track := testTrack("K5mS_HgFm5k")
	m, _ = update(m, trackSelectedMsg{track: track})
	m, _ = update(m, playerEventMsg{ev: player.TrackStartedEvent{Duration: 200}})
	m, cmd := update(m, playerEventMsg{ev: player.StalledEvent{}})
	m = execStallBatch(t, m, cmd, fp)
	m, _ = update(m, playerEventMsg{ev: player.TrackStartedEvent{Duration: 200}})
	local := presetCache(t, cm, dir, track.ID)
	m.cache = cm
	m, _ = update(m, playerEventMsg{ev: player.StalledEvent{}})
	if m.ended || m.stallHopeless[track.ID] || fp.lastPlayed() != local {
		t.Fatalf("下载完成后应改播缓存，ended=%v hopeless=%v lastPlayed=%q want=%q", m.ended, m.stallHopeless[track.ID], fp.lastPlayed(), local)
	}
	if !m.playingFromCache || m.stallRestarts != 0 {
		t.Fatal("改播本地文件应获得独立的卡住恢复预算")
	}
	// A genuinely unplayable cached file must still converge to a stop.
	m, _ = update(m, playerEventMsg{ev: player.TrackStartedEvent{Duration: 200}})
	m, cmd = update(m, playerEventMsg{ev: player.StalledEvent{}})
	m = execStallBatch(t, m, cmd, fp)
	m, _ = update(m, playerEventMsg{ev: player.TrackStartedEvent{Duration: 200}})
	m, _ = update(m, playerEventMsg{ev: player.StalledEvent{}})
	if !m.ended || fp.restartCount() != 2 {
		t.Fatalf("本地文件持续卡住也应有界停止，ended=%v restarts=%d", m.ended, fp.restartCount())
	}
}
