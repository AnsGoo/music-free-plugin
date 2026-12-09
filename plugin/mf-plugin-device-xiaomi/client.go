package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"musicfree-plugin-device-xiaomi/internal/xiaomiauth"
)

// errTokenExpired is the sentinel used by do() to trigger a silent
// serviceToken renewal. Keeping it distinct from other API errors means only
// genuine auth failures cause a refresh + single retry.
var errTokenExpired = errors.New("serviceToken expired")

// errNotConfigured means no credentials exist at all — the user has never
// logged in. It must stay distinct from expiry: reporting "token expired" for
// an empty secrets map sends people to look for a broken renewal instead of
// the login button.
var errNotConfigured = errors.New("尚未登录：请在设备插件页点「登录」扫码完成授权")

// IsNotConfigured reports whether err is simply "no login yet".
func IsNotConfigured(err error) bool { return errors.Is(err, errNotConfigured) }

// configured reports whether any usable credential is present.
func (c *XiaomiClient) configured() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.serviceToken != "" || (c.passToken != "" && c.deviceID != "")
}

// deviceOfflineCode is the speaker-side ubus code for "not reachable from the
// Xiaomi cloud". It is relayed inside data.device_data of a code 101 response.
const deviceOfflineCode = 608

// DeviceError is a speaker-side failure relayed by the Mina gateway. The
// gateway only surfaces "code 101: ubus server or device returned invalid
// result"; the speaker's own reply (code + msg) is nested in device_data.
type DeviceError struct {
	Code    int    `json:"code"`
	Message string `json:"msg"`
}

func (e *DeviceError) Error() string {
	if e.IsOffline() {
		return fmt.Sprintf("device offline (code %d): %s — 音箱未连上小米云，请确认已通电联网，"+
			"米家/小爱音箱 App 显示在线后重试", e.Code, e.Message)
	}
	return fmt.Sprintf("device error %d: %s", e.Code, e.Message)
}

// IsOffline reports whether the speaker is unreachable from the cloud, which
// is a device/network condition rather than a bug in the request.
func (e *DeviceError) IsOffline() bool {
	if e == nil {
		return false
	}
	if e.Code == deviceOfflineCode {
		return true
	}
	return strings.Contains(strings.ToLower(e.Message), "offline")
}

// IsDeviceOffline reports whether err is a "speaker unreachable" failure.
func IsDeviceOffline(err error) bool {
	var de *DeviceError
	if errors.As(err, &de) {
		return de.IsOffline()
	}
	return false
}

// deviceErrorFrom unwraps data.device_data of a code 101 reply. device_data is
// normally a JSON *string* holding the speaker's reply; tolerate an object too.
func deviceErrorFrom(data json.RawMessage) *DeviceError {
	if len(data) == 0 {
		return nil
	}
	var wrap struct {
		DeviceData json.RawMessage `json:"device_data"`
	}
	if err := json.Unmarshal(data, &wrap); err != nil || len(wrap.DeviceData) == 0 {
		return nil
	}
	raw := wrap.DeviceData
	var encoded string
	if err := json.Unmarshal(raw, &encoded); err == nil {
		raw = json.RawMessage(encoded)
	}
	var dev DeviceError
	if err := json.Unmarshal(raw, &dev); err != nil {
		msg := strings.TrimSpace(string(raw))
		if msg == "" {
			return nil
		}
		return &DeviceError{Message: msg}
	}
	if dev.Code == 0 && strings.TrimSpace(dev.Message) == "" {
		return nil
	}
	return &dev
}

// XiaomiClient implements the subset of the Mina cloud API that TrackFerry
// uses: device list, ubus playback commands, and play-status reads. It is
// intentionally transport-only; token acquisition/login is supplied by the
// user through plugin secrets (serviceToken), matching our plugin model where
// the host owns credentials.
//
// IMPORTANT: the ubus request shape below follows TrackFerry's verified
// implementation (internal/xiaomi/player.go). Getting the form field name
// ("message", NOT "params") or the ubus path wrong results in
// "code 601 MissingServletRequestParameterException".
type XiaomiClient struct {
	httpClient   *http.Client
	baseURL      string
	profileURL   string
	serviceToken string
	userID       string

	// musicAPIModels are hardware models that require player_play_music with a
	// fixed audio_id instead of player_play_url. Configurable per deployment.
	musicAPIModels map[string]bool
	audioID        string

	mu             sync.Mutex
	sessionExpired bool
	onTokenExpired func()

	// Renewal material from the standalone login helper. passToken + deviceId
	// allow silent serviceToken refresh without ever storing a password.
	passToken   string
	deviceID    string
	ssecurity   string
	refreshMu   sync.Mutex // serialize refreshes; do() may be called concurrently by the poller and controls
	onRefreshed func(string)
}

// musicAPIModels play pushed URLs through player_play_music with REPLACE_ALL
// instead of player_play_url. Model list from songloft-plugin-miot / TrackFerry.
var defaultMusicAPIModels = []string{
	"X08C", "X08E", "X8S", "X8F", "X4B", "LX05", "OH11", "OH2", "OH2P",
	"X6A", "LX04", "L05B", "L05C", "LX06", "L06A", "X08A", "X10A",
	"L15A", "L16A", "L17A",
}

const (
	ourAudioID = "1732418460076477549"
	musicCPID  = "355454500"

	// ubus paths: player controls live under "mediaplayer", TTS under "mibrain".
	ubusPlayer  = "mediaplayer"
	ubusBrain   = "mibrain"
	ubusTimeout = 5 * time.Second
)

func NewXiaomiClient(serviceToken string) *XiaomiClient {
	models := map[string]bool{}
	for _, m := range defaultMusicAPIModels {
		models[strings.ToLower(m)] = true
	}
	return &XiaomiClient{
		httpClient:     &http.Client{Timeout: 15 * time.Second},
		baseURL:        "https://api2.mina.mi.com",
		profileURL:     "https://userprofile.mina.mi.com",
		serviceToken:   strings.TrimSpace(serviceToken),
		musicAPIModels: models,
		audioID:        ourAudioID,
	}
}

// SetUserID stores the Xiaomi userId so ubus calls can send the cookie form
// (userId + serviceToken) some firmware versions require. Optional.
func (c *XiaomiClient) SetUserID(id string) {
	c.mu.Lock()
	c.userID = strings.TrimSpace(id)
	c.mu.Unlock()
}

func (c *XiaomiClient) SetMusicAPIModels(models []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.musicAPIModels = map[string]bool{}
	for _, m := range models {
		c.musicAPIModels[strings.ToLower(strings.TrimSpace(m))] = true
	}
}

func (c *XiaomiClient) SetTokenExpiredHandler(fn func()) {
	c.mu.Lock()
	c.onTokenExpired = fn
	c.mu.Unlock()
}

// SetRenewCredentials enables silent serviceToken renewal. All values come
// from the standalone QR login helper and are stored as plugin secrets.
// ssecurity is required to compute clientSign during renewal.
func (c *XiaomiClient) SetRenewCredentials(passToken, deviceID, ssecurity string) {
	c.mu.Lock()
	c.passToken = strings.TrimSpace(passToken)
	c.deviceID = strings.TrimSpace(deviceID)
	c.ssecurity = strings.TrimSpace(ssecurity)
	c.mu.Unlock()
}

// SetRefreshedHandler is notified with the new token after a successful
// renewal (used by tests and for future secret persistence).
func (c *XiaomiClient) SetRefreshedHandler(fn func(string)) {
	c.mu.Lock()
	c.onRefreshed = fn
	c.mu.Unlock()
}

// refreshServiceToken renews the in-memory serviceToken from passToken and
// deviceId. staleToken is the value that produced the 401: if another caller
// has already replaced it while we waited for refreshMu, we skip the network
// round trip. Concurrent 401 bursts therefore trigger exactly one exchange.
func (c *XiaomiClient) refreshServiceToken(ctx context.Context, staleToken string) error {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()

	c.mu.Lock()
	current, pt, did, uid, sec := c.serviceToken, c.passToken, c.deviceID, c.userID, c.ssecurity
	c.mu.Unlock()
	if current != staleToken {
		// Someone else refreshed first; our caller will retry with the new token.
		return nil
	}
	if pt == "" || did == "" {
		return errNotConfigured
	}
	token, err := xiaomiauth.RefreshServiceToken(ctx, c.httpClient, did, uid, pt, sec)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.serviceToken = token
	fn := c.onRefreshed
	c.mu.Unlock()
	if fn != nil {
		fn(token)
	}
	return nil
}

// EnsureToken refreshes the serviceToken up front when it is missing or when
// the caller only supplied passToken/deviceId (called from initialize).
func (c *XiaomiClient) EnsureToken(ctx context.Context) error {
	c.mu.Lock()
	token := c.serviceToken
	c.mu.Unlock()
	if token != "" {
		return nil
	}
	return c.refreshServiceToken(ctx, token)
}

// do wraps doOnce with a single silent refresh-and-retry on auth expiry.
func (c *XiaomiClient) do(ctx context.Context, method, endpoint string, form url.Values) ([]byte, error) {
	return c.doWithDevice(ctx, method, endpoint, form, "")
}

// doWithDevice is do() with an explicit cookie deviceId override (used by the
// conversation endpoint). The silent refresh-and-retry is identical.
func (c *XiaomiClient) doWithDevice(ctx context.Context, method, endpoint string, form url.Values, cookieDeviceID string) ([]byte, error) {
	if !c.configured() {
		// No point sending an unauthenticated request just to be told 401.
		return nil, errNotConfigured
	}
	data, err := c.doOnce(ctx, method, endpoint, form, cookieDeviceID)
	if !errors.Is(err, errTokenExpired) {
		return data, err
	}
	c.mu.Lock()
	staleToken := c.serviceToken
	c.mu.Unlock()
	if refreshErr := c.refreshServiceToken(ctx, staleToken); refreshErr != nil {
		c.mu.Lock()
		fn := c.onTokenExpired
		c.mu.Unlock()
		if fn != nil {
			go fn()
		}
		return nil, fmt.Errorf("%w; renewal failed: %v", errTokenExpired, refreshErr)
	}
	// Retry exactly once. If the fresh token is also rejected, surface the
	// error instead of looping forever.
	return c.doOnce(ctx, method, endpoint, form, cookieDeviceID)
}

// doOnce sends one authenticated request. cookieDeviceID, when non-empty,
// overrides the login deviceId in the Cookie header. The conversation-history
// endpoint (conversation.go) requires the speaker's DEVICE UUID here (the same
// id ubus calls are addressed to), NOT the 16-char login deviceId; using the
// login id returns code 0 with an empty records array, silently hiding every
// spoken command. All other endpoints keep the login deviceId (pass "").
func (c *XiaomiClient) doOnce(ctx context.Context, method, endpoint string, form url.Values, cookieDeviceID string) ([]byte, error) {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	token, uid, did := c.serviceToken, c.userID, c.deviceID
	c.mu.Unlock()
	if cookieDeviceID != "" {
		did = cookieDeviceID
	}
	req.Header.Set("serviceToken", token)
	req.Header.Set("User-Agent", "MusicFree-DevicePlugin/1.0")
	// Cookie form: userId + serviceToken are required by some firmware. The
	// deviceId must be the speaker UUID for the conversation endpoint and the
	// login id for ubus; callers pick via cookieDeviceID.
	parts := make([]string, 0, 3)
	if did != "" {
		parts = append(parts, "deviceId="+did)
	}
	if uid != "" {
		parts = append(parts, "userId="+uid)
	}
	parts = append(parts, "serviceToken="+token)
	req.Header.Set("Cookie", strings.Join(parts, "; "))
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	// The Mina gateway rejects an expired serviceToken at the HTTP layer with
	// a bare 401/403 HTML page (no JSON envelope). Treat it as auth expiry so
	// do() can silently renew via passToken/deviceId and retry once. Without
	// this, an expired token surfaces as an opaque "http 401: <html>" error and
	// the renewal path is never entered.
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		c.mu.Lock()
		c.sessionExpired = true
		c.mu.Unlock()
		return nil, fmt.Errorf("%w (http %d)", errTokenExpired, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("http %d: %s", resp.StatusCode, string(data))
	}
	var envelope struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(data, &envelope); err == nil {
		if envelope.Code == 999 || envelope.Code == 401 {
			c.mu.Lock()
			c.sessionExpired = true
			c.mu.Unlock()
			return nil, fmt.Errorf("%w (code %d)", errTokenExpired, envelope.Code)
		}
		if envelope.Code != 0 && envelope.Code != 200 {
			// code 101 means the gateway could reach the speaker but the
			// speaker's own ubus reply was an error; the real reason lives in
			// data.device_data (e.g. 608 "Device is offline"). Without this
			// unwrap the log only says "ubus server or device returned invalid
			// result", which is unactionable.
			if devErr := deviceErrorFrom(envelope.Data); devErr != nil {
				return nil, devErr
			}
			return nil, fmt.Errorf("api code %d: %s", envelope.Code, envelope.Message)
		}
		if len(envelope.Data) > 0 {
			return envelope.Data, nil
		}
	}
	return data, nil
}

type miDevice struct {
	// Xiaomi device_list returns "deviceID" (e.g. b228598b-...). "mid" is kept
	// only as a compatibility fallback. Using the human-readable name here is
	// WRONG: ubus requires the real deviceID or it replies "invalid admin".
	DeviceID string `json:"deviceID"`
	MID      string `json:"mid"`
	Name     string `json:"name"`
	Alias    string `json:"alias"`
	Hardware string `json:"hardware"`
	Model    string `json:"model"`
	MiotDID  string `json:"miotDID"`
	Presence string `json:"presence"`
}

// ListDevices returns speakers bound to the account.
func (c *XiaomiClient) ListDevices(ctx context.Context) ([]miDevice, error) {
	endpoint := c.baseURL + "/admin/v2/device_list?master=0"
	data, err := c.do(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	var out []miDevice
	// Some responses wrap the list in {"devices": [...]}.
	var wrapper struct {
		Devices []miDevice `json:"devices"`
	}
	if err := json.Unmarshal(data, &wrapper); err == nil && len(wrapper.Devices) > 0 {
		return wrapper.Devices, nil
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("parse device list: %w", err)
	}
	return out, nil
}

// ubus relays one call to a speaker and returns the speaker's own reply (data).
// The form field MUST be named "message" — using "params" makes the Mina API
// reject the call with code 601.
func (c *XiaomiClient) ubus(ctx context.Context, deviceID, path, method string, message any) ([]byte, error) {
	msg, err := json.Marshal(message)
	if err != nil {
		return nil, err
	}
	form := url.Values{}
	form.Set("deviceId", deviceID)
	form.Set("path", path)
	form.Set("method", method)
	form.Set("message", string(msg))
	form.Set("requestId", "app_ios_"+newRequestID())

	ctx, cancel := context.WithTimeout(ctx, ubusTimeout)
	defer cancel()
	return c.do(ctx, http.MethodPost, c.baseURL+"/remote/ubus", form)
}

func newRequestID() string {
	b := make([]byte, 15)
	if _, err := rand.Read(b); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return hex.EncodeToString(b)
}

// PlayURL starts playback of an external URL on the speaker. Music-API models
// need player_play_music with a REPLACE_ALL queue; others use player_play_url.
func (c *XiaomiClient) PlayURL(ctx context.Context, deviceID, hardware, streamURL, title string) error {
	c.mu.Lock()
	useMusicAPI := c.musicAPIModels[strings.ToLower(strings.TrimSpace(hardware))]
	audioID := c.audioID
	c.mu.Unlock()

	if useMusicAPI {
		music := map[string]any{
			"payload": map[string]any{
				"audio_type": "",
				"audio_items": []any{map[string]any{
					"item_id": map[string]any{
						"audio_id": audioID,
						"cp": map[string]any{
							"album_id": "-1", "episode_index": 0,
							"id": musicCPID, "name": "xiaowei",
						},
					},
					"stream": map[string]any{"url": streamURL},
				}},
				"list_params": map[string]any{
					"listId": "-1", "loadmore_offset": 0,
					"origin": "xiaowei", "type": "MUSIC",
				},
			},
			"play_behavior": "REPLACE_ALL",
		}
		raw, err := json.Marshal(music)
		if err != nil {
			return err
		}
		_, err = c.ubus(ctx, deviceID, ubusPlayer, "player_play_music", map[string]any{
			"startaudioid": audioID,
			"music":        string(raw),
		})
		return err
	}
	_, err := c.ubus(ctx, deviceID, ubusPlayer, "player_play_url", map[string]any{
		"url": streamURL, "type": 2, "media": "app_ios",
	})
	return err
}

func (c *XiaomiClient) operation(ctx context.Context, deviceID, op string) error {
	_, err := c.ubus(ctx, deviceID, ubusPlayer, "player_play_operation", map[string]any{
		"action": op, "media": "app_ios",
	})
	return err
}

func (c *XiaomiClient) Pause(ctx context.Context, deviceID string) error {
	return c.operation(ctx, deviceID, "pause")
}
func (c *XiaomiClient) Resume(ctx context.Context, deviceID string) error {
	return c.operation(ctx, deviceID, "resume")
}
func (c *XiaomiClient) Stop(ctx context.Context, deviceID string) error {
	return c.operation(ctx, deviceID, "stop")
}

func (c *XiaomiClient) SetVolume(ctx context.Context, deviceID string, volume int) error {
	if volume < 0 {
		volume = 0
	}
	if volume > 100 {
		volume = 100
	}
	_, err := c.ubus(ctx, deviceID, ubusPlayer, "player_set_volume", map[string]any{
		"volume": volume, "media": "app_ios",
	})
	return err
}

// Hush attempts to interrupt XiaoAI before taking over playback. Models differ;
// we use the broadly-supported pause and restore volume later in the state machine.
func (c *XiaomiClient) Hush(ctx context.Context, deviceID string) error {
	_ = c.operation(ctx, deviceID, "pause")
	return nil
}

type playStatus struct {
	PlayState string  `json:"play_state"` // normalized: playing / paused / stopped / idle
	Status    int     `json:"status"`     // raw firmware status
	Volume    float64 `json:"volume"`     // -1 when unreported
	Position  float64 `json:"position"`   // seconds, -1 when unreported
	Duration  float64 `json:"duration"`   // seconds
	AudioID   string  `json:"audio_id"`
}

func mapPlayState(status int) string {
	switch status {
	case 1:
		return "playing"
	case 2:
		return "paused"
	case 3:
		return "idle"
	default:
		return "stopped"
	}
}

// GetPlayStatus reads device state. The Mina reply wraps a JSON *string* in
// {"info": "{\"status\":...,\"play_song_detail\":{...}}"} and reports position
// / duration in milliseconds. Firmware is known to misreport; treat this as a
// hint and correlate with the expected audio id / stream fetch.
func (c *XiaomiClient) GetPlayStatus(ctx context.Context, deviceID string) (playStatus, error) {
	data, err := c.ubus(ctx, deviceID, ubusPlayer, "player_get_play_status", map[string]any{})
	if err != nil {
		return playStatus{}, err
	}
	var wrap struct {
		Info string `json:"info"`
	}
	if err := json.Unmarshal(data, &wrap); err != nil || wrap.Info == "" {
		return playStatus{}, fmt.Errorf("play status without info: %s", string(data))
	}
	var info struct {
		Status *int `json:"status"`
		Volume *int `json:"volume"`
		Detail *struct {
			AudioID  json.Number `json:"audio_id"`
			Position *int64      `json:"position"`
			Duration int64       `json:"duration"`
		} `json:"play_song_detail"`
	}
	dec := json.NewDecoder(strings.NewReader(wrap.Info))
	dec.UseNumber()
	if err := dec.Decode(&info); err != nil || info.Status == nil || *info.Status < 0 {
		return playStatus{}, fmt.Errorf("play status unreadable: %s", wrap.Info)
	}
	st := playStatus{
		Status:    *info.Status,
		PlayState: mapPlayState(*info.Status),
		Volume:    -1,
		Position:  -1,
		Duration:  -1,
	}
	if info.Volume != nil {
		st.Volume = float64(*info.Volume)
	}
	if d := info.Detail; d != nil {
		st.AudioID = d.AudioID.String()
		if d.Position != nil {
			st.Position = float64(*d.Position) / 1000.0
		}
		st.Duration = float64(d.Duration) / 1000.0
	}
	return st, nil
}

// Speak sends a TTS announcement via mibrain.
func (c *XiaomiClient) Speak(ctx context.Context, deviceID, text string) error {
	_, err := c.ubus(ctx, deviceID, ubusBrain, "text_to_speech", map[string]any{
		"text": text, "save": 0,
	})
	return err
}

// FetchDialog reads XiaoAI's recent conversation records for one speaker.
// deviceID MUST be the speaker's device UUID (the same id ubus calls use), not
// the 16-char login deviceId: the conversation endpoint keys records off that
// UUID and returns code=0 with an empty list when the login id is used, which
// silently hides every spoken command. Verified live on an LX05 speaker.
// It reuses doWithDevice so an expired serviceToken triggers the same silent
// renewal. Returns the raw response body; voice.parseConversations decodes it.
func (c *XiaomiClient) FetchDialog(ctx context.Context, deviceID, hardware string) ([]byte, error) {
	q := url.Values{}
	q.Set("source", "dialogu")
	q.Set("hardware", hardware)
	q.Set("timestamp", strconv.FormatInt(time.Now().UnixMilli(), 10))
	q.Set("limit", "5")
	endpoint := c.profileURL + "/device_profile/v2/conversation?" + q.Encode()
	return c.doWithDevice(ctx, http.MethodGet, endpoint, nil, strings.TrimSpace(deviceID))
}

// IsPlayingOurAudio reads the play status and reports whether the speaker is
// currently playing a track we pushed (identified by our audio_id). This is
// the readback that distinguishes "command accepted" from "audio actually
// playing" in the takeover guard loop.
func (c *XiaomiClient) IsPlayingOurAudio(ctx context.Context, deviceID string) (bool, error) {
	st, err := c.GetPlayStatus(ctx, deviceID)
	if err != nil {
		return false, err
	}
	if st.PlayState != "playing" {
		return false, nil
	}
	id := strings.TrimSpace(st.AudioID)
	// A URL pushed to the speaker carries a synthetic audio id, and the
	// readback reports the stream without any play_song_detail, so AudioID
	// comes back empty (or "0"). Treat that as ours: otherwise the guard
	// window concludes the takeover failed and stops + re-pushes the track,
	// restarting it from 0s twice in the first seconds of every request.
	if id == "" || id == "0" {
		return true, nil
	}
	return id == strings.TrimSpace(c.audioID), nil
}

func (c *XiaomiClient) readWithBody(ctx context.Context, method, endpoint string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	token, uid := c.serviceToken, c.userID
	c.mu.Unlock()
	req.Header.Set("serviceToken", token)
	if uid != "" {
		req.Header.Set("Cookie", "userId="+uid+"; serviceToken="+token)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(io.LimitReader(resp.Body, 2<<20))
}
