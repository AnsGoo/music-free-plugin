package voice

import (
	"context"
	"errors"
	"testing"
	"time"
)

type fakeControl struct {
	currentVol  float64
	playing     bool
	playCalls   int
	setVolCalls []int
	playErr     error
	playURL     string

	// 模拟状态回读滞后：第 N 次回读（1 起）之后才上报 playing。
	playingAfterPolls int
	polls             int
}

func (c *fakeControl) Hush(ctx context.Context, id string) error  { return nil }
func (c *fakeControl) Pause(ctx context.Context, id string) error { return nil }
func (c *fakeControl) Stop(ctx context.Context, id string) error  { return nil }
func (c *fakeControl) PlayURL(ctx context.Context, id, hw, url, title string) error {
	c.playCalls++
	c.playURL = url
	return c.playErr
}
func (c *fakeControl) GetVolume(ctx context.Context, id string) (float64, error) {
	return c.currentVol, nil
}
func (c *fakeControl) SetVolume(ctx context.Context, id string, v int) error {
	c.setVolCalls = append(c.setVolCalls, v)
	return nil
}
func (c *fakeControl) IsPlayingOurAudio(ctx context.Context, id string) (bool, error) {
	c.polls++
	if c.playing {
		return true, nil
	}
	return c.playingAfterPolls > 0 && c.polls >= c.playingAfterPolls, nil
}

type fakeMusic struct {
	songs []Song
	err   error
	url   string
}

func (m *fakeMusic) Search(ctx context.Context, keyword string, limit int) ([]Song, error) {
	return m.songs, m.err
}
func (m *fakeMusic) StreamURL(id string) string {
	if m.url != "" {
		return m.url
	}
	return "http://stream/" + id
}

func TestTakeover_ObserveModeDoesNothing(t *testing.T) {
	ctl := &fakeControl{currentVol: 30}
	tk := NewTakeover(ctl, &fakeMusic{songs: []Song{{ID: "s1"}}}, TakeoverConfig{Mode: "observe"})
	var got Result
	tk.SetResultHandler(func(_ string, r Result, _ *Song, _ error) { got = r })
	tk.Handle(context.Background(), "spk", "dev", "LX05", Action{Type: ActionPlay, Keyword: "晴天"})
	if got != ResultObserve {
		t.Fatalf("result = %s, want observe", got)
	}
	if ctl.playCalls != 0 || len(ctl.setVolCalls) != 0 {
		t.Fatalf("observe mode touched the speaker: play=%d vol=%v", ctl.playCalls, ctl.setVolCalls)
	}
}

func TestTakeover_PlayConfirmedRestoresVolume(t *testing.T) {
	ctl := &fakeControl{currentVol: 42, playing: true}
	music := &fakeMusic{songs: []Song{{ID: "s1", Title: "晴天"}}, url: "http://nas/s1"}
	tk := NewTakeover(ctl, music, TakeoverConfig{Mode: "takeover"})
	tk.guard = 50 * time.Millisecond
	var got Result
	var gotSong *Song
	tk.SetResultHandler(func(_ string, r Result, s *Song, _ error) { got, gotSong = r, s })
	tk.Handle(context.Background(), "spk", "dev", "LX05", Action{Type: ActionPlay, Keyword: "晴天"})

	if got != ResultConfirmed {
		t.Fatalf("result = %s, want confirmed", got)
	}
	if gotSong == nil || gotSong.Title != "晴天" {
		t.Fatalf("song = %+v", gotSong)
	}
	if ctl.playCalls != 1 {
		t.Fatalf("play calls = %d, want 1", ctl.playCalls)
	}
	if ctl.playURL != "http://nas/s1" {
		t.Errorf("pushed URL = %q", ctl.playURL)
	}
	// Must mute to 0 then restore to original 42.
	if len(ctl.setVolCalls) < 2 {
		t.Fatalf("volume calls = %v, want mute + restore", ctl.setVolCalls)
	}
	if ctl.setVolCalls[0] != 0 {
		t.Errorf("first volume = %d, want 0 (mute)", ctl.setVolCalls[0])
	}
	if ctl.setVolCalls[len(ctl.setVolCalls)-1] != 42 {
		t.Errorf("last volume = %d, want 42 (restored)", ctl.setVolCalls[len(ctl.setVolCalls)-1])
	}
}

func TestTakeover_NoLibraryMatch(t *testing.T) {
	ctl := &fakeControl{currentVol: 30}
	tk := NewTakeover(ctl, &fakeMusic{songs: nil}, TakeoverConfig{Mode: "takeover"})
	var got Result
	var gotErr error
	tk.SetResultHandler(func(_ string, r Result, _ *Song, e error) { got, gotErr = r, e })
	tk.Handle(context.Background(), "spk", "dev", "LX05", Action{Type: ActionPlay, Keyword: "不存在的歌"})
	if got != ResultFailed || gotErr == nil {
		t.Fatalf("result=%s err=%v, want failed with error", got, gotErr)
	}
	if ctl.playCalls != 0 {
		t.Fatalf("should not push anything without a match")
	}
}

func TestTakeover_PlayFailureRestoresVolume(t *testing.T) {
	ctl := &fakeControl{currentVol: 25, playErr: errors.New("network down")}
	tk := NewTakeover(ctl, &fakeMusic{songs: []Song{{ID: "s1"}}}, TakeoverConfig{Mode: "takeover"})
	var got Result
	tk.SetResultHandler(func(_ string, r Result, _ *Song, _ error) { got = r })
	tk.Handle(context.Background(), "spk", "dev", "LX05", Action{Type: ActionPlay, Keyword: "晴天"})
	if got != ResultFailed {
		t.Fatalf("result = %s, want failed", got)
	}
	last := ctl.setVolCalls[len(ctl.setVolCalls)-1]
	if last != 25 {
		t.Errorf("volume not restored after failure: last=%d", last)
	}
}

// 起播比首轮回读慢时不能被判成"被抢占"：宽限期内不重推，避免把刚开始的
// 播放 stop 掉（这是"开头断断续续、反复从头播"的直接原因）。
func TestTakeover_SlowStartIsNotTreatedAsStolen(t *testing.T) {
	ctl := &fakeControl{currentVol: 40, playingAfterPolls: 7}
	music := &fakeMusic{songs: []Song{{ID: "s1", Title: "漠河舞厅"}}}
	tk := NewTakeover(ctl, music, TakeoverConfig{Mode: "takeover", Guard: 2 * time.Second})
	tk.pollInterval = 10 * time.Millisecond
	tk.startGrace = 60 * time.Millisecond
	tk.muteWindow = 20 * time.Millisecond

	var got Result
	tk.SetResultHandler(func(_ string, r Result, _ *Song, _ error) { got = r })
	tk.Handle(context.Background(), "spk", "dev", "LX05", Action{Type: ActionPlay, Keyword: "漠河舞厅"})

	if got != ResultConfirmed {
		t.Fatalf("result = %s, want confirmed", got)
	}
	if ctl.playCalls != 1 {
		t.Fatalf("play calls = %d, want 1 (no early re-push)", ctl.playCalls)
	}
	if last := ctl.setVolCalls[len(ctl.setVolCalls)-1]; last != 40 {
		t.Errorf("volume not restored: last=%d", last)
	}
}

// 真正被抢走（一直不是我们的音频）时仍然重推，但只重推 maxRepush 次。
func TestTakeover_RepushCappedWhenNeverPlaying(t *testing.T) {
	ctl := &fakeControl{currentVol: 33}
	music := &fakeMusic{songs: []Song{{ID: "s1", Title: "漠河舞厅"}}}
	tk := NewTakeover(ctl, music, TakeoverConfig{Mode: "takeover", Guard: 500 * time.Millisecond})
	tk.pollInterval = 10 * time.Millisecond
	tk.startGrace = 30 * time.Millisecond
	tk.muteWindow = 20 * time.Millisecond

	var got Result
	tk.SetResultHandler(func(_ string, r Result, _ *Song, _ error) { got = r })
	tk.Handle(context.Background(), "spk", "dev", "LX05", Action{Type: ActionPlay, Keyword: "漠河舞厅"})

	if got != ResultDispatched {
		t.Fatalf("result = %s, want dispatched", got)
	}
	if want := 1 + maxRepush; ctl.playCalls != want {
		t.Fatalf("play calls = %d, want %d", ctl.playCalls, want)
	}
	if last := ctl.setVolCalls[len(ctl.setVolCalls)-1]; last != 33 {
		t.Errorf("volume not restored: last=%d", last)
	}
}
