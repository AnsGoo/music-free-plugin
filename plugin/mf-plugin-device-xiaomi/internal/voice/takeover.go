package voice

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// DeviceControl is the narrow subset of speaker controls the takeover flow
// needs. Implemented by the plugin on top of XiaomiClient.
type DeviceControl interface {
	Hush(ctx context.Context, deviceID string) error
	Pause(ctx context.Context, deviceID string) error
	Stop(ctx context.Context, deviceID string) error
	PlayURL(ctx context.Context, deviceID, hardware, streamURL, title string) error
	GetVolume(ctx context.Context, deviceID string) (float64, error)
	SetVolume(ctx context.Context, deviceID string, volume int) error
	IsPlayingOurAudio(ctx context.Context, deviceID string) (bool, error)
}

// Result of a takeover attempt, primarily for logging/state push.
type Result string

const (
	ResultConfirmed  Result = "confirmed"  // playback confirmed via status readback
	ResultStreaming  Result = "streaming"  // speaker fetched the stream but not confirmed
	ResultDispatched Result = "dispatched" // command sent, no further evidence
	ResultFailed     Result = "failed"
	ResultObserve    Result = "observe" // observe-only: not acted upon
)

const (
	// guardPollInterval 守卫窗口内的状态回读间隔。
	guardPollInterval = 700 * time.Millisecond
	// playStartGrace 推送后播放器需要先拉流/缓冲才可能上报 playing。宽限期内的
	// 回读一律不作为"被抢占"的证据——否则 0.7s 的首轮回读就能把两次重推全部
	// 用光，把刚开始的播放 stop 掉，听感上就是开头断续、反复从头开始。
	playStartGrace = 6 * time.Second
	// negStreakToRepush 连续多少次回读都不是我们的音频才判定被抢占。
	negStreakToRepush = 2
	// muteWindow 为盖住小爱"好的，为你播放…"而静音的最长时间；到点无条件恢复
	// 音量，避免守卫窗口迟迟不确认时整段开头都是静音。
	muteWindow = 3 * time.Second
	// maxRepush 守卫窗口内最多重推次数。
	maxRepush = 2
)

// Takeover orchestrates the "hush → interrupt → push stream → guard → restore"
// sequence for a single device. Commands are serialized per device and carry a
// version so a newer command cancels an in-flight older one.
type Takeover struct {
	control  DeviceControl
	music    MusicSource
	logf     func(format string, args ...any)
	onResult func(externalID string, res Result, song *Song, err error)

	mu          sync.Mutex
	version     map[string]uint64 // externalID -> latest command version
	running     map[string]bool
	strength    string // "normal" | "strong" | "wait"
	mode        string // "observe" | "takeover"
	guard       time.Duration
	searchLimit int

	// 守卫窗口的三个时间参数，生产值见下方常量；测试里按需缩短。
	pollInterval time.Duration
	startGrace   time.Duration
	muteWindow   time.Duration
}

type TakeoverConfig struct {
	Mode        string // observe | takeover
	Strength    string // normal | strong | wait
	Guard       time.Duration
	SearchLimit int // number of candidate songs to fetch
}

func NewTakeover(control DeviceControl, music MusicSource, cfg TakeoverConfig) *Takeover {
	if cfg.Mode == "" {
		cfg.Mode = "observe"
	}
	if cfg.Strength == "" {
		cfg.Strength = "normal"
	}
	if cfg.Guard <= 0 {
		// 20s 才容得下"起播宽限 + 两次重推后重新起播"的完整周期；守卫本身不再
		// 影响听感（静音窗口只有 muteWindow），只是结果上报晚一点。
		cfg.Guard = 20 * time.Second
	}
	if cfg.SearchLimit <= 0 {
		cfg.SearchLimit = 5
	}
	return &Takeover{
		control:      control,
		music:        music,
		version:      map[string]uint64{},
		running:      map[string]bool{},
		strength:     cfg.Strength,
		mode:         cfg.Mode,
		guard:        cfg.Guard,
		searchLimit:  cfg.SearchLimit,
		pollInterval: guardPollInterval,
		startGrace:   playStartGrace,
		muteWindow:   muteWindow,
		logf:         func(format string, args ...any) {},
	}
}

func (t *Takeover) SetLogger(fn func(string, ...any)) {
	if fn != nil {
		t.logf = fn
	}
}

func (t *Takeover) SetResultHandler(fn func(string, Result, *Song, error)) {
	t.onResult = fn
}

func (t *Takeover) report(externalID string, res Result, song *Song, err error) {
	if t.onResult != nil {
		t.onResult(externalID, res, song, err)
	}
}

// Handle processes a recognized command. Safe to call concurrently; a newer
// call cancels an older in-flight one for the same device.
func (t *Takeover) Handle(ctx context.Context, externalID, deviceID, hardware string, action Action) {
	t.mu.Lock()
	t.version[externalID]++
	v := t.version[externalID]
	if t.running[externalID] {
		// A previous sequence is in flight; bumping the version lets it notice
		// and abort at its next checkpoint. We still start the new one.
	}
	t.running[externalID] = true
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		t.running[externalID] = false
		t.mu.Unlock()
	}()

	if t.mode == "observe" {
		t.logf("observe-only: would %s %q on %s", action.Type, action.Keyword, externalID)
		t.report(externalID, ResultObserve, nil, nil)
		return
	}

	// Control-only actions don't need a library search.
	if action.Type != ActionPlay {
		t.applyControl(ctx, externalID, deviceID, action)
		return
	}

	t.playFromLibrary(ctx, externalID, deviceID, hardware, v, action)
}

func (t *Takeover) cancelled(externalID string, v uint64) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.version[externalID] != v
}

func (t *Takeover) applyControl(ctx context.Context, externalID, deviceID string, action Action) {
	var err error
	switch action.Type {
	case ActionNext, ActionPrev:
		// MusicFree queue control is not exposed to the plugin; skip with a log.
		t.logf("%s requested on %s (queue control not available to device plugin)", action.Type, externalID)
		t.report(externalID, ResultDispatched, nil, nil)
		return
	case ActionStop:
		err = t.control.Stop(ctx, deviceID)
	default:
		err = fmt.Errorf("unsupported action %s", action.Type)
	}
	if err != nil {
		t.logf("control %s on %s failed: %v", action.Type, externalID, err)
		t.report(externalID, ResultFailed, nil, err)
	} else {
		t.report(externalID, ResultDispatched, nil, nil)
	}
}

// playFromLibrary is the core takeover sequence.
func (t *Takeover) playFromLibrary(ctx context.Context, externalID, deviceID, hardware string, v uint64, action Action) {
	if action.Keyword == "" {
		err := fmt.Errorf("empty play keyword")
		t.report(externalID, ResultFailed, nil, err)
		return
	}
	songs, err := t.music.Search(ctx, action.Keyword, t.searchLimit)
	if err != nil {
		t.logf("search %q failed: %v", action.Keyword, err)
		t.report(externalID, ResultFailed, nil, err)
		return
	}
	if len(songs) == 0 {
		err := fmt.Errorf("no library match for %q", action.Keyword)
		t.logf("%v", err)
		t.report(externalID, ResultFailed, nil, err)
		return
	}
	song := songs[0]
	if t.cancelled(externalID, v) {
		return
	}

	// 1) Remember the original volume, then mute so XiaoAI's interruption is
	//    silent. Volume restore is guaranteed on every exit path, and never later
	//    than muteWindow after the push.
	origVol, volErr := t.control.GetVolume(ctx, deviceID)
	if volErr == nil && origVol >= 0 {
		_ = t.control.SetVolume(ctx, deviceID, 0)
	}
	restored := false
	restore := func() {
		if restored {
			return
		}
		restored = true
		t.restoreVolume(ctx, deviceID, origVol, volErr)
	}

	// 2) Interrupt XiaoAI: pause + stop, twice for strong takeover.
	_ = t.control.Hush(ctx, deviceID)
	_ = t.control.Stop(ctx, deviceID)
	if t.strength == "strong" {
		_ = t.control.Pause(ctx, deviceID)
		_ = t.control.Stop(ctx, deviceID)
	}
	if t.cancelled(externalID, v) {
		restore()
		return
	}

	// 3) Push the library stream URL.
	streamURL := t.music.StreamURL(song.ID)
	if err := t.control.PlayURL(ctx, deviceID, hardware, streamURL, song.Title); err != nil {
		t.logf("push %q to %s failed: %v", song.Title, externalID, err)
		restore()
		t.report(externalID, ResultFailed, &song, err)
		return
	}

	// 4) Guard window: read status repeatedly; if XiaoAI steals playback back,
	//    re-push (at most twice). Confirm only via status readback.
	//
	// 关键：状态回读要等播放器"起播"。音箱收到 URL 后要先拉流、缓冲，这段
	// 时间里 get_play_status 报的是 stopped/idle，若据此立刻 stop+重推，两次
	// 重推会在 1~2 秒内被用光，把刚开始的播放硬生生打断，听感就是开头断续、
	// 反复从头开始。因此有一个起播宽限期，且要求连续多次回读都不是我们的
	// 音频才判定被抢占。
	result := ResultDispatched
	deadline := time.Now().Add(t.guard)
	pushedAt := time.Now()
	retries := 0
	negStreak := 0

	for time.Now().Before(deadline) {
		if t.cancelled(externalID, v) {
			restore()
			return
		}
		select {
		case <-ctx.Done():
			restore()
			return
		case <-time.After(t.pollInterval):
		}
		// 静音只为盖住小爱的语音回应，不能跟着守卫窗口一起拖长。
		if time.Since(pushedAt) >= t.muteWindow {
			restore()
		}
		playing, err := t.control.IsPlayingOurAudio(ctx, deviceID)
		if err != nil {
			continue
		}
		if playing {
			result = ResultConfirmed
			restore()
			break
		}
		// 仍在起播宽限期内：播放器还没拉起来，不构成被抢占的证据。
		if time.Since(pushedAt) < t.startGrace {
			continue
		}
		negStreak++
		if negStreak < negStreakToRepush {
			continue
		}
		negStreak = 0
		if retries >= maxRepush {
			continue
		}
		retries++
		t.logf("takeover %q on %s: still not playing %s after push, re-push #%d",
			song.Title, externalID, time.Since(pushedAt).Truncate(100*time.Millisecond), retries)
		_ = t.control.Stop(ctx, deviceID)
		_ = t.control.PlayURL(ctx, deviceID, hardware, streamURL, song.Title)
		pushedAt = time.Now()
	}

	// 5) Restore volume and report.
	restore()
	t.logf("takeover %q on %s: %s", song.Title, externalID, result)
	t.report(externalID, result, &song, nil)
}

func (t *Takeover) restoreVolume(ctx context.Context, deviceID string, origVol float64, volErr error) {
	// 恢复音量是"善后"：命令上下文中途被取消（新指令覆盖、插件退出）时也必须
	// 完成，否则音箱会一直停在静音状态。
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if volErr != nil || origVol < 0 {
		// Could not read original volume: best-effort restore to a sane default.
		_ = t.control.SetVolume(ctx, deviceID, 50)
		return
	}
	_ = t.control.SetVolume(ctx, deviceID, int(origVol))
}
