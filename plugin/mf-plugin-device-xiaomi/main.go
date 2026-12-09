package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"musicfree-plugin-device-xiaomi/internal/rpc"
	"musicfree-plugin-device-xiaomi/internal/voice"
	"musicfree-plugin-device-xiaomi/internal/xiaomiauth"
)

// Xiaomi device plugin process. Speaks JSON-RPC over stdio with the host and
// controls one Xiaomi account's speakers through the Mina cloud API.

type speaker struct {
	deviceID    string
	hardware    string
	name        string
	model       string
	volume      float64
	playState   string
	position    float64
	duration    float64
	expectedURL string
	// online mirrors reachability from the Xiaomi cloud. It starts from the
	// device_list presence field and is refreshed by the status poller, so the
	// host can stop showing a cloud-offline speaker as "online".
	online bool
}

// authFlow is one in-flight QR login driven by the host's auth.* RPC. The host
// owns the session id and lifetime; the plugin owns the vendor-specific steps.
type authFlow struct {
	id       string
	method   string
	login    xiaomiauth.QRLoginSession
	deadline time.Time
	// qrImage is the QR code as a data URI, fetched by the plugin itself. See
	// ensureQRImage for why the browser is kept out of this request.
	qrImage string
	qrTries int

	// The upstream long poll is owned by a watcher goroutine (watchQRLogin);
	// host polls only read these fields. Driving the long poll from the host's
	// request budget instead meant every request was aborted after a couple of
	// seconds, and a confirmation landing on an aborted request was lost.
	state   string // waiting | done | failed | expired
	errMsg  string
	secrets map[string]string
	cancel  context.CancelFunc
}

type plugin struct {
	host     *rpc.Host
	client   xiaomiAPI
	mu       sync.Mutex
	speakers map[string]*speaker
	ctx      context.Context
	cancel   context.CancelFunc

	// login flows, keyed by the host's session id
	authMu sync.Mutex
	flows  map[string]*authFlow

	// voice playback (optional, enabled via config)
	voiceOn      bool
	poller       *voice.Poller
	takeover     *voice.Takeover
	music        voice.MusicSource
	voiceLog     func(format string, args ...any)
	voiceStarted bool
}

// xiaomiAPI is the transport surface the plugin needs. Keeping it as an
// interface lets tests inject a fake without touching the network.
type xiaomiAPI interface {
	ListDevices(ctx context.Context) ([]miDevice, error)
	PlayURL(ctx context.Context, deviceID, hardware, streamURL, title string) error
	Pause(ctx context.Context, deviceID string) error
	Resume(ctx context.Context, deviceID string) error
	Stop(ctx context.Context, deviceID string) error
	SetVolume(ctx context.Context, deviceID string, volume int) error
	Hush(ctx context.Context, deviceID string) error
	GetPlayStatus(ctx context.Context, deviceID string) (playStatus, error)
	Speak(ctx context.Context, deviceID, text string) error
	SetMusicAPIModels(models []string)
	SetTokenExpiredHandler(fn func())
	FetchDialog(ctx context.Context, deviceID, hardware string) ([]byte, error)
	IsPlayingOurAudio(ctx context.Context, deviceID string) (bool, error)
}

type adapter struct{ *XiaomiClient }

func main() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := &plugin{
		speakers: make(map[string]*speaker),
		ctx:      ctx,
		cancel:   cancel,
		flows:    make(map[string]*authFlow),
	}

	host := rpc.NewHost(os.Stdin, os.Stdout, p.handle)
	p.host = host
	host.Wait()
	cancel()
}

func (p *plugin) handle(host *rpc.Host, method string, params json.RawMessage) (any, error) {
	switch method {
	case "initialize":
		var in struct {
			Config      map[string]any    `json:"config"`
			Secrets     map[string]string `json:"secrets"`
			ExternalURL string            `json:"externalURL"`
		}
		if err := decodeJSON(params, &in); err != nil {
			return nil, err
		}
		token := in.Secrets["serviceToken"]
		if token == "" {
			token = stringValue(in.Config, "serviceToken")
		}
		userID := in.Secrets["userId"]
		if userID == "" {
			userID = stringValue(in.Config, "userId")
		}
		passToken := in.Secrets["passToken"]
		if passToken == "" {
			passToken = stringValue(in.Config, "passToken")
		}
		deviceID := in.Secrets["deviceId"]
		if deviceID == "" {
			deviceID = stringValue(in.Config, "deviceId")
		}
		ssecurity := in.Secrets["ssecurity"]
		if ssecurity == "" {
			ssecurity = stringValue(in.Config, "ssecurity")
		}
		client := NewXiaomiClient(token)
		client.SetUserID(userID)
		client.SetRenewCredentials(passToken, deviceID, ssecurity)
		client.SetMusicAPIModels(stringSlice(in.Config["musicApiModels"]))
		if v := stringValue(in.Config, "audioId"); v != "" {
			client.audioID = v
		}
		client.SetTokenExpiredHandler(func() {
			_ = host.Log("warn", "serviceToken 已过期且自动续期失败，请在设备插件页重新扫码登录")
		})
		// If only passToken/deviceId were configured (no serviceToken), mint one
		// up front so the first discover/control call already works.
		if token == "" && passToken != "" {
			if err := client.EnsureToken(context.Background()); err != nil {
				return nil, fmt.Errorf("initial serviceToken exchange failed: %w", err)
			}
			_ = host.Log("info", "serviceToken obtained from passToken at startup")
		}
		p.client = &adapter{client}
		p.setupVoice(host, in.Config, in.ExternalURL)
		return map[string]any{"ok": true}, nil

	case "discover":
		if p.client == nil {
			return nil, fmt.Errorf("plugin not initialized")
		}
		devices, err := p.client.ListDevices(p.ctx)
		if err != nil {
			return nil, err
		}
		for _, d := range devices {
			// deviceID is the stable identifier ubus needs for every control
			// call. Never fall back to the display name: Xiaomi rejects ubus
			// calls addressed by name with "code 1: invalid admin".
			deviceID := firstNonEmpty(d.DeviceID, d.MID)
			if deviceID == "" {
				continue
			}
			name := firstNonEmpty(d.Alias, d.Name, deviceID)
			// Optimistic when the field is absent: only a literal "offline"
			// grays the device out, and the status poller corrects it either way.
			online := !strings.EqualFold(strings.TrimSpace(d.Presence), "offline")
			p.mu.Lock()
			sp, known := p.speakers[deviceID]
			if known {
				// discovery is the cheapest presence read: refresh it on every pass.
				sp.online = online
			} else {
				sp = &speaker{
					deviceID: deviceID, hardware: d.Hardware, name: name, model: d.Model,
					playState: "stopped", online: online,
				}
				p.speakers[deviceID] = sp
			}
			p.mu.Unlock()
			_ = host.RegisterDevice(rpc.DeviceDescriptor{
				ExternalID:   deviceID,
				Name:         name,
				Protocol:     "xiaomi_lan",
				Model:        firstNonEmpty(d.Hardware, d.Model),
				Capabilities: []string{"play_url", "pause", "resume", "stop", "volume", "state_push"},
				Metadata: map[string]string{
					"hardware": d.Hardware,
					"model":    d.Model,
					"deviceId": deviceID,
					"miotDID":  d.MiotDID,
					// presence is what Xiaomi's cloud reports now: "online" or
					// "offline". The host uses it to mark the device offline
					// instead of claiming every bound speaker is reachable.
					"presence": d.Presence,
				},
			})
			if !known {
				// Announce the initial presence: a speaker that is already
				// cloud-offline must be grayed out before the first status poll,
				// otherwise the UI promises a device that cannot be played to.
				p.pushState(sp)
			}
			if p.voiceOn && p.poller != nil {
				p.poller.AddDevice(deviceID, d.Hardware)
			}
		}
		p.startPolling()
		p.startVoice()
		return map[string]any{"count": len(devices)}, nil

	case "play":
		var in struct {
			ExternalID string `json:"externalId"`
			URL        string `json:"url"`
			Title      string `json:"title"`
		}
		if err := decodeJSON(params, &in); err != nil {
			return nil, err
		}
		sp, err := p.getSpeaker(in.ExternalID)
		if err != nil {
			return nil, err
		}
		// TrackFerry-style takeover: hush first, best-effort.
		_ = p.client.Hush(p.ctx, sp.deviceID)
		if err := p.client.PlayURL(p.ctx, sp.deviceID, sp.hardware, in.URL, in.Title); err != nil {
			if IsDeviceOffline(err) {
				p.setOnline(sp, false, err.Error())
				return nil, fmt.Errorf("%s: %w", sp.name, err)
			}
			return nil, err
		}
		p.setOnline(sp, true, "play accepted")
		p.mu.Lock()
		sp.expectedURL = in.URL
		sp.playState = "playing"
		sp.position = 0
		p.mu.Unlock()
		p.pushState(sp)
		return map[string]any{"ok": true}, nil

	case "pause":
		return p.controlOne(params, func(sp *speaker) error { return p.client.Pause(p.ctx, sp.deviceID) }, "paused")
	case "resume":
		return p.controlOne(params, func(sp *speaker) error { return p.client.Resume(p.ctx, sp.deviceID) }, "playing")
	case "stop":
		return p.controlOne(params, func(sp *speaker) error { return p.client.Stop(p.ctx, sp.deviceID) }, "stopped")

	case "setVolume":
		var in struct {
			ExternalID string  `json:"externalId"`
			Volume     float64 `json:"volume"`
		}
		if err := decodeJSON(params, &in); err != nil {
			return nil, err
		}
		sp, err := p.getSpeaker(in.ExternalID)
		if err != nil {
			return nil, err
		}
		if err := p.client.SetVolume(p.ctx, sp.deviceID, int(in.Volume)); err != nil {
			if IsDeviceOffline(err) {
				p.setOnline(sp, false, err.Error())
			}
			return nil, err
		}
		p.setOnline(sp, true, "volume accepted")
		p.mu.Lock()
		sp.volume = in.Volume
		p.mu.Unlock()
		p.pushState(sp)
		return map[string]any{"ok": true}, nil

	case "getVolume":
		sp, err := p.speakerFromParams(params)
		if err != nil {
			return nil, err
		}
		p.mu.Lock()
		vol := sp.volume
		p.mu.Unlock()
		return map[string]any{"volume": vol}, nil

	case "getPosition":
		sp, err := p.speakerFromParams(params)
		if err != nil {
			return nil, err
		}
		p.mu.Lock()
		pos, dur := sp.position, sp.duration
		p.mu.Unlock()
		return map[string]any{"position": pos, "duration": dur}, nil

	case "getPlayState":
		sp, err := p.speakerFromParams(params)
		if err != nil {
			return nil, err
		}
		p.mu.Lock()
		state := sp.playState
		p.mu.Unlock()
		return map[string]any{"playState": state}, nil

	case "speak":
		var in struct {
			ExternalID string `json:"externalId"`
			Text       string `json:"text"`
		}
		if err := decodeJSON(params, &in); err != nil {
			return nil, err
		}
		sp, err := p.getSpeaker(in.ExternalID)
		if err != nil {
			return nil, err
		}
		err = p.client.Speak(p.ctx, sp.deviceID, in.Text)
		return map[string]any{"ok": err == nil}, err

	case "shutdown":
		if p.cancel != nil {
			p.cancel()
		}
		return map[string]any{"ok": true}, nil

	// --- login (host-driven session, plugin-implemented steps) ---

	case "auth.begin":
		var in struct {
			SessionID string            `json:"sessionId"`
			Method    string            `json:"method"`
			Input     map[string]string `json:"input"`
		}
		if err := decodeJSON(params, &in); err != nil {
			return nil, err
		}
		method := strings.TrimSpace(in.Method)
		if method == "" {
			method = "qr"
		}
		if method != "qr" {
			return nil, fmt.Errorf("unsupported login method %q", method)
		}
		ctx, cancel := context.WithTimeout(p.ctx, 30*time.Second)
		defer cancel()
		sess, err := xiaomiauth.BeginQRLogin(ctx, nil)
		if err != nil {
			return nil, fmt.Errorf("申请扫码登录失败: %w", err)
		}
		flow := &authFlow{
			id: strings.TrimSpace(in.SessionID), method: method, login: sess,
			// Xiaomi's QR codes are short-lived; the host also enforces its own
			// method expiresIn, this is the plugin-side stop.
			deadline: time.Now().Add(3 * time.Minute),
		}
		if flow.id == "" {
			flow.id = fmt.Sprintf("local-%d", time.Now().UnixNano())
		}
		flow.state = "waiting"
		watchCtx, watchCancel := context.WithCancel(p.ctx)
		flow.cancel = watchCancel
		p.authMu.Lock()
		p.flows = map[string]*authFlow{flow.id: flow}
		p.authMu.Unlock()
		p.ensureQRImage(flow, 5*time.Second)
		go p.watchQRLogin(watchCtx, flow)
		_ = host.Log("info", "二维码登录已发起，等待扫码确认")
		return map[string]any{
			"sessionId": flow.id,
			"state":     "waiting",
			"challenge": qrChallenge(p, flow),
		}, nil

	case "auth.poll":
		// A pure state read: the watcher owns the upstream connection, so this
		// can never abort a long poll that is about to receive the confirmation.
		// timeoutMs is accepted for protocol compatibility and ignored.
		var in struct {
			SessionID string `json:"sessionId"`
			TimeoutMs int    `json:"timeoutMs"`
		}
		if err := decodeJSON(params, &in); err != nil {
			return nil, err
		}
		flow := p.getFlow(in.SessionID)
		if flow == nil {
			return map[string]any{"state": "failed", "error": "登录会话已失效，请重新开始"}, nil
		}
		return p.flowStep(flow), nil

	case "auth.submit":
		// QR login has no input field; answer with the live state so a UI that
		// re-submits by mistake keeps showing the same code.
		var in struct {
			SessionID string `json:"sessionId"`
		}
		if err := decodeJSON(params, &in); err != nil {
			return nil, err
		}
		flow := p.getFlow(in.SessionID)
		if flow == nil {
			return map[string]any{"state": "failed", "error": "登录会话已失效，请重新开始"}, nil
		}
		return p.flowStep(flow), nil

	case "auth.cancel":
		var in struct {
			SessionID string `json:"sessionId"`
		}
		if err := decodeJSON(params, &in); err != nil {
			return nil, err
		}
		p.dropFlow(in.SessionID)
		return map[string]any{"ok": true}, nil

	default:
		return nil, fmt.Errorf("unknown method: %s", method)
	}
}

func (p *plugin) getSpeaker(externalID string) (*speaker, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	sp, ok := p.speakers[externalID]
	if !ok {
		return nil, fmt.Errorf("unknown speaker %q (run discover first)", externalID)
	}
	return sp, nil
}

func (p *plugin) speakerFromParams(params json.RawMessage) (*speaker, error) {
	var in struct {
		ExternalID string `json:"externalId"`
	}
	if err := decodeJSON(params, &in); err != nil {
		return nil, err
	}
	return p.getSpeaker(in.ExternalID)
}

func (p *plugin) controlOne(params json.RawMessage, fn func(*speaker) error, state string) (any, error) {
	sp, err := p.speakerFromParams(params)
	if err != nil {
		return nil, err
	}
	if err := fn(sp); err != nil {
		if IsDeviceOffline(err) {
			p.setOnline(sp, false, err.Error())
		}
		return nil, err
	}
	p.setOnline(sp, true, "control accepted")
	p.mu.Lock()
	sp.playState = state
	p.mu.Unlock()
	p.pushState(sp)
	return map[string]any{"ok": true}, nil
}

func (p *plugin) pushState(sp *speaker) {
	p.mu.Lock()
	online := sp.online
	patch := rpc.StatePatch{
		ExternalID: sp.deviceID,
		PlayState:  sp.playState,
		Volume:     sp.volume,
		Position:   sp.position,
		Duration:   sp.duration,
		Online:     &online,
	}
	p.mu.Unlock()
	_ = p.host.UpdateState(patch)
}

// setOnline records reachability and pushes a state patch only when it
// changes, so a permanently offline speaker does not spam the host every poll.
func (p *plugin) setOnline(sp *speaker, online bool, reason string) {
	p.mu.Lock()
	changed := sp.online != online
	sp.online = online
	p.mu.Unlock()
	if !changed {
		return
	}
	level := "info"
	if !online {
		level = "warn"
	}
	_ = p.host.Log(level, fmt.Sprintf("speaker %s reachable=%v (%s)", sp.name, online, reason))
	p.pushState(sp)
}

func (p *plugin) startPolling() {
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-p.ctx.Done():
				return
			case <-ticker.C:
				p.mu.Lock()
				ids := make([]string, 0, len(p.speakers))
				for id := range p.speakers {
					ids = append(ids, id)
				}
				p.mu.Unlock()
				for _, id := range ids {
					sp, err := p.getSpeaker(id)
					if err != nil || p.client == nil {
						continue
					}
					st, err := p.client.GetPlayStatus(p.ctx, sp.deviceID)
					if err != nil {
						// A failed status read is the cheapest reachability probe
						// we have: cloud-offline speakers answer 101/608.
						if IsDeviceOffline(err) {
							p.setOnline(sp, false, err.Error())
						}
						continue
					}
					p.setOnline(sp, true, "status ok")
					p.mu.Lock()
					if st.Volume >= 0 {
						sp.volume = st.Volume
					}
					if st.Position >= 0 {
						sp.position = st.Position
					}
					if st.Duration >= 0 {
						sp.duration = st.Duration
					}
					if sp.playState == "playing" && st.PlayState == "paused" {
						sp.playState = "paused"
					}
					p.mu.Unlock()
					p.pushState(sp)
				}
			}
		}
	}()
}

// --- voice playback integration ---

// setupVoice wires the optional voice-polling pipeline. Voice is off unless
// config.voiceEnabled is true; observe mode (default) logs recognized commands
// without taking over playback.
func (p *plugin) setupVoice(host *rpc.Host, cfg map[string]any, externalURL string) {
	if !boolValue(cfg["voiceEnabled"]) {
		p.voiceOn = false
		return
	}
	apiKey := stringValue(cfg, "apiKey")
	if apiKey == "" {
		_ = host.Log("warn", "voiceEnabled=true but apiKey is empty; voice search will fail until configured")
	}
	mode := strings.ToLower(stringValue(cfg, "takeoverMode"))
	if mode == "" {
		mode = "observe"
	}
	strength := strings.ToLower(stringValue(cfg, "takeoverStrength"))
	if strength == "" {
		strength = "normal"
	}
	interval := time.Duration(intValue(cfg["pullIntervalSec"], 1)) * time.Second
	tolerance := time.Duration(intValue(cfg["delayToleranceSec"], 120)) * time.Second

	logf := func(format string, args ...any) {
		_ = host.Log("info", "voice: "+fmt.Sprintf(format, args...))
	}
	p.voiceLog = logf

	searchLimit := intValue(cfg["searchLimit"], 5)

	p.music = voice.NewHTTPMusicSource(externalURL, apiKey)
	p.takeover = voice.NewTakeover(p, p.music, voice.TakeoverConfig{
		Mode: mode, Strength: strength, SearchLimit: searchLimit,
	})
	p.takeover.SetLogger(logf)
	p.takeover.SetResultHandler(func(externalID string, res voice.Result, song *voice.Song, err error) {
		title := ""
		if song != nil {
			title = song.Title
		}
		msg := fmt.Sprintf("takeover on %s result=%s title=%q", externalID, res, title)
		if err != nil {
			msg += " err=" + err.Error()
			_ = host.Log("warn", msg)
		} else {
			_ = host.Log("info", msg)
		}
	})
	p.poller = voice.NewPoller(p, p, parseWords(cfg["keywords"]), voice.PollerConfig{
		Interval: interval, Tolerance: tolerance, Mode: mode, ObserveOnly: mode == "observe",
	})
	p.poller.SetLogger(logf)
	p.voiceOn = true
	_ = host.Log("info", "voice playback enabled (mode="+mode+", strength="+strength+")")
}

// startVoice launches the conversation poller once devices have been discovered.
func (p *plugin) startVoice() {
	if !p.voiceOn || p.poller == nil || p.voiceStarted {
		return
	}
	p.voiceStarted = true
	go p.poller.Run(p.ctx)
}

// FetchConversations implements voice.ConversationFetcher.
func (p *plugin) FetchConversations(ctx context.Context, externalID, hardware string) ([]voice.Conversation, error) {
	if p.client == nil {
		return nil, fmt.Errorf("client not initialized")
	}
	// externalID is the speaker's device UUID; the conversation endpoint needs
	// it as the cookie deviceId (the login deviceId returns an empty list).
	body, err := p.client.FetchDialog(ctx, externalID, hardware)
	if err != nil {
		return nil, err
	}
	return voice.ParseConversations(body)
}

// OnCommand implements voice.CommandSink: resolve the speaker's device id and
// hand the command to the takeover state machine.
func (p *plugin) OnCommand(ctx context.Context, externalID string, action voice.Action) {
	sp, err := p.getSpeaker(externalID)
	if err != nil {
		if p.voiceLog != nil {
			p.voiceLog("unknown speaker for command: %s (%v)", externalID, err)
		}
		return
	}
	if p.takeover != nil {
		p.takeover.Handle(ctx, externalID, sp.deviceID, sp.hardware, action)
	}
}

// DeviceControl implementation (voice takeover operates on the raw deviceID).

func (p *plugin) Hush(ctx context.Context, deviceID string) error {
	return p.client.Hush(ctx, deviceID)
}
func (p *plugin) Pause(ctx context.Context, deviceID string) error {
	return p.client.Pause(ctx, deviceID)
}
func (p *plugin) Stop(ctx context.Context, deviceID string) error {
	return p.client.Stop(ctx, deviceID)
}
func (p *plugin) PlayURL(ctx context.Context, deviceID, hardware, streamURL, title string) error {
	return p.client.PlayURL(ctx, deviceID, hardware, streamURL, title)
}
func (p *plugin) GetVolume(ctx context.Context, deviceID string) (float64, error) {
	st, err := p.client.GetPlayStatus(ctx, deviceID)
	if err != nil {
		return -1, err
	}
	return st.Volume, nil
}
func (p *plugin) SetVolume(ctx context.Context, deviceID string, volume int) error {
	return p.client.SetVolume(ctx, deviceID, volume)
}
func (p *plugin) IsPlayingOurAudio(ctx context.Context, deviceID string) (bool, error) {
	return p.client.IsPlayingOurAudio(ctx, deviceID)
}

// --- helpers ---

// ensureQRImage inlines the QR code into the challenge as a data URI.
//
// Why not let the <img> load Xiaomi's URL directly: ad blockers and privacy
// filter lists treat account.xiaomi.com as a tracking host and drop the
// request, and a stale xiaomi.com cookie in the browser can turn it into a
// redirect. Fetching it here makes the code render no matter what the user's
// browser profile does. Failures are non-fatal — qrChallenge then falls back to
// the raw URL, which the UI shows as a copyable link.
func (p *plugin) ensureQRImage(flow *authFlow, timeout time.Duration) {
	p.authMu.Lock()
	have := flow.qrImage != "" || flow.qrTries >= 3
	flow.qrTries++
	p.authMu.Unlock()
	if have {
		return
	}
	ctx, cancel := context.WithTimeout(p.ctx, timeout)
	defer cancel()
	data, err := xiaomiauth.FetchQRImage(ctx, nil, flow.login.QR.QR)
	if err != nil {
		_ = p.host.Log("warn", "二维码图片内联失败，退回图片链接: "+err.Error())
		return
	}
	p.authMu.Lock()
	flow.qrImage = data
	p.authMu.Unlock()
}

// qrChallenge renders the current QR login as a host-renderable challenge.
// The image is normally an inline data URI produced by ensureQRImage; the raw
// Xiaomi URL rides along as `url` so the UI can offer it when rendering fails.
func qrChallenge(p *plugin, flow *authFlow) map[string]any {
	remaining := int(time.Until(flow.deadline).Seconds())
	if remaining < 0 {
		remaining = 0
	}
	p.authMu.Lock()
	image := flow.qrImage
	p.authMu.Unlock()
	link := ""
	if image == "" {
		// Nothing inlined: hand the browser the original URL, and give the UI a
		// link so the user can still open it manually if their browser blocks it.
		image, link = flow.login.QR.QR, flow.login.QR.QR
	}
	return map[string]any{
		"kind":     "qr",
		"label":    "请用米家 / 小爱音箱 App 扫码登录",
		"imageUrl": image,
		"url":      link,
		"hint":     fmt.Sprintf("二维码约 %d 秒后失效；确认后凭据会自动保存并重启插件", remaining),
	}
}

func (p *plugin) getFlow(sessionID string) *authFlow {
	p.authMu.Lock()
	defer p.authMu.Unlock()
	return p.flows[strings.TrimSpace(sessionID)]
}

func (p *plugin) dropFlow(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	p.authMu.Lock()
	flow := p.flows[sessionID]
	delete(p.flows, sessionID)
	p.authMu.Unlock()
	if flow != nil && flow.cancel != nil {
		flow.cancel()
	}
}

// finishFlow records a terminal state once; later steps cannot rewrite it.
func (p *plugin) finishFlow(flow *authFlow, state, errMsg string, secrets map[string]string) {
	p.authMu.Lock()
	if flow.state != "done" && flow.state != "failed" && flow.state != "expired" {
		flow.state = state
		flow.errMsg = errMsg
		if secrets != nil {
			flow.secrets = secrets
		}
	}
	p.authMu.Unlock()
}

// flowStep renders the flow's current state for the host. Secrets travel only
// together with the terminal "done" reply.
func (p *plugin) flowStep(flow *authFlow) map[string]any {
	p.authMu.Lock()
	state, errMsg, secrets := flow.state, flow.errMsg, flow.secrets
	p.authMu.Unlock()
	switch state {
	case "done":
		return map[string]any{
			"state":     "done",
			"challenge": map[string]any{"kind": "message", "text": "登录成功，凭据已保存"},
			"secrets":   secrets,
		}
	case "failed":
		return map[string]any{"state": "failed", "error": errMsg}
	case "expired":
		return map[string]any{"state": "expired", "error": errMsg}
	}
	return map[string]any{"state": "waiting", "challenge": qrChallenge(p, flow)}
}

// watchQRLogin owns the upstream long poll for one QR session.
//
// One connection at a time, retried on timeout, never aborted on an arbitrary
// schedule: Xiaomi answers the pending poll at the moment the user confirms, so
// tearing the request down every few seconds (which is what a host-driven poll
// did) can silently drop the confirmation and leave the login spinning forever.
func (p *plugin) watchQRLogin(ctx context.Context, flow *authFlow) {
	// Retry the inline image here too: begin already tried once, but a cold
	// DNS/TLS handshake can lose that race.
	p.ensureQRImage(flow, 5*time.Second)

	for {
		if ctx.Err() != nil {
			return
		}
		remaining := time.Until(flow.deadline)
		if remaining <= 0 {
			p.finishFlow(flow, "expired", "二维码已过期，请重新扫码", nil)
			return
		}
		attempt := 25 * time.Second
		if remaining < attempt {
			attempt = remaining
		}
		pollCtx, cancel := context.WithTimeout(ctx, attempt)
		creds, done, err := xiaomiauth.PollQRLogin(pollCtx, nil, flow.login)
		canceled := pollCtx.Err() != nil
		cancel()

		if err != nil {
			if canceled {
				// Our own deadline/cancel, not the server's verdict: loop and
				// re-check the session (cancel or QR expiry).
				continue
			}
			p.finishFlow(flow, "failed", err.Error(), nil)
			_ = p.host.Log("warn", "扫码登录失败: "+err.Error())
			return
		}
		if done {
			p.finishFlow(flow, "done", "", map[string]string{
				"serviceToken": creds.ServiceToken,
				"userId":       creds.UserID,
				"passToken":    creds.PassToken,
				"deviceId":     creds.DeviceID,
				"ssecurity":    creds.SSecurity,
			})
			_ = p.host.Log("info", "扫码登录成功，移交凭据给宿主保存")
			return
		}
		// Not confirmed yet. A long poll normally blocks for a while; if the
		// upstream answers instantly, back off instead of hammering it.
		select {
		case <-ctx.Done():
			return
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func decodeJSON(data []byte, out any) error {
	if len(data) == 0 {
		return nil
	}
	return json.Unmarshal(data, out)
}

func stringValue(m map[string]any, key string) string {
	if v, ok := m[key]; ok {
		if s, ok := v.(string); ok {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func boolValue(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		return strings.EqualFold(strings.TrimSpace(t), "true") || t == "1"
	case float64:
		return t != 0
	default:
		return false
	}
}

func intValue(v any, def int) int {
	switch t := v.(type) {
	case float64:
		return int(t)
	case int:
		return t
	case json.Number:
		if n, err := t.Int64(); err == nil {
			return int(n)
		}
	case string:
		var n int
		if _, err := fmt.Sscanf(t, "%d", &n); err == nil {
			return n
		}
	}
	return def
}

func parseWords(v any) voice.CommandWords {
	out := voice.CommandWords{}
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			if s, ok := val.(string); ok {
				out[k] = voice.ActionType(strings.ToLower(strings.TrimSpace(s)))
			}
		}
	}
	if len(out) == 0 {
		return nil // voice parser falls back to defaults
	}
	return out
}

func stringSlice(v any) []string {
	switch t := v.(type) {
	case []string:
		return t
	case []any:
		out := make([]string, 0, len(t))
		for _, x := range t {
			if s, ok := x.(string); ok {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	case string:
		return strings.Fields(t)
	default:
		return nil
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
