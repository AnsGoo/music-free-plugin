package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestListDevices(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("serviceToken"); got != "tok" {
			t.Errorf("missing serviceToken header: %q", got)
		}
		if !strings.HasPrefix(r.URL.Path, "/admin/v2/device_list") {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": []map[string]any{
				{"deviceID": "b228598b-54a9-493a-9b42-0692ac209a7f", "name": "小爱音箱Play", "hardware": "LX05", "miotDID": "289590680", "presence": "online"},
			},
		})
	}))
	defer srv.Close()

	c := NewXiaomiClient("tok")
	c.baseURL = srv.URL
	devices, err := c.ListDevices(context.Background())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	// Regression: Xiaomi returns "deviceID", NOT "mid". Reading the wrong
	// field made the plugin address ubus by display name -> "invalid admin".
	if len(devices) != 1 || devices[0].DeviceID != "b228598b-54a9-493a-9b42-0692ac209a7f" || devices[0].Hardware != "LX05" {
		t.Fatalf("unexpected devices %+v", devices)
	}
}

// TestUbusFormShape guards the exact bug found during live testing: the Mina
// API requires the form field "message" (not "params") and path "mediaplayer"
// (not "minaservice"). A regression here produces code 601 on real speakers.
func TestUbusFormShape(t *testing.T) {
	var got url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		got = r.Form
		_, _ = w.Write([]byte(`{"code":0,"data":{"info":"{}"}}`))
	}))
	defer srv.Close()

	c := NewXiaomiClient("tok")
	c.baseURL = srv.URL
	_, _ = c.GetPlayStatus(context.Background(), "dev1")

	if got.Get("message") == "" {
		t.Fatalf("missing 'message' form field; got %v", got)
	}
	if _, ok := got["params"]; ok {
		t.Fatalf("obsolete 'params' form field present; got %v", got)
	}
	if got.Get("path") != ubusPlayer {
		t.Fatalf("path = %q, want %q", got.Get("path"), ubusPlayer)
	}
	if got.Get("deviceId") != "dev1" || got.Get("method") != "player_get_play_status" {
		t.Fatalf("unexpected ubus call %v", got)
	}
	if !strings.HasPrefix(got.Get("requestId"), "app_ios_") {
		t.Fatalf("missing requestId in %v", got)
	}
}

func TestPlayURLAndPlayMusicBranch(t *testing.T) {
	var calls []url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		calls = append(calls, r.Form)
		_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
	}))
	defer srv.Close()

	c := NewXiaomiClient("tok")
	c.baseURL = srv.URL
	c.SetMusicAPIModels([]string{"OH2P"}) // only OH2P uses play_music
	if err := c.PlayURL(context.Background(), "dev1", "LX99", "http://stream/song.mp3", "song"); err != nil {
		t.Fatalf("play url: %v", err)
	}
	if len(calls) != 1 || calls[0].Get("method") != "player_play_url" {
		t.Fatalf("unexpected calls %+v", calls)
	}
	if calls[0].Get("path") != ubusPlayer {
		t.Fatalf("unexpected path %q", calls[0].Get("path"))
	}
	msg := map[string]any{}
	_ = json.Unmarshal([]byte(calls[0].Get("message")), &msg)
	if msg["url"] != "http://stream/song.mp3" {
		t.Fatalf("unexpected message %+v", msg)
	}

	calls = nil
	if err := c.PlayURL(context.Background(), "dev2", "OH2P", "http://x", "song"); err != nil {
		t.Fatalf("play music: %v", err)
	}
	if len(calls) != 1 || calls[0].Get("method") != "player_play_music" {
		t.Fatalf("unexpected calls %+v", calls)
	}
	msg = map[string]any{}
	_ = json.Unmarshal([]byte(calls[0].Get("message")), &msg)
	if msg["startaudioid"] != ourAudioID {
		t.Fatalf("unexpected play_music message %+v", msg)
	}
	music := map[string]any{}
	_ = json.Unmarshal([]byte(msg["music"].(string)), &music)
	if music["play_behavior"] != "REPLACE_ALL" {
		t.Fatalf("unexpected music payload %+v", music)
	}
}

// TestDefaultMusicAPIModelsIncludesLX05 pins the fix for the user's LX05
// speaker, which requires player_play_music rather than player_play_url.
func TestDefaultMusicAPIModelsIncludesLX05(t *testing.T) {
	c := NewXiaomiClient("tok")
	c.mu.Lock()
	ok := c.musicAPIModels["lx05"]
	c.mu.Unlock()
	if !ok {
		t.Fatal("LX05 not in default music API models")
	}
}

func TestGetPlayStatusInfoString(t *testing.T) {
	info := `{"status":1,"volume":42,"play_song_detail":{"audio_id":1732418460076477549,"position":12500,"duration":200000}}`
	raw, _ := json.Marshal(map[string]any{"info": info})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"data":` + string(raw) + `}`))
	}))
	defer srv.Close()
	c := NewXiaomiClient("tok")
	c.baseURL = srv.URL
	st, err := c.GetPlayStatus(context.Background(), "dev1")
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if st.PlayState != "playing" || st.Status != 1 || st.Volume != 42 {
		t.Fatalf("unexpected status %+v", st)
	}
	if st.Position != 12.5 || st.Duration != 200 {
		t.Fatalf("position/duration not converted from ms: %+v", st)
	}
	if st.AudioID != ourAudioID {
		t.Fatalf("audio id = %q, want %q", st.AudioID, ourAudioID)
	}
}

func TestTokenExpiredDetection(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":999,"message":"expired"}`))
	}))
	defer srv.Close()
	c := NewXiaomiClient("tok")
	c.baseURL = srv.URL
	_, err := c.ListDevices(context.Background())
	if err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expected expired error, got %v", err)
	}
	c.mu.Lock()
	expired := c.sessionExpired
	c.mu.Unlock()
	if !expired {
		t.Fatal("sessionExpired flag not set")
	}
}

// TestFetchDialogUsesSpeakerUUID guards the root cause of "spoken commands
// never recognized": the conversation endpoint keys records off the speaker's
// device UUID. Using the 16-char login deviceId returns code=0 with an empty
// records array, silently hiding every voice command. The fix passes the
// speaker UUID (externalID) as the cookie deviceId override.
func TestFetchDialogUsesSpeakerUUID(t *testing.T) {
	const (
		loginDeviceID  = "Z9125QS7LS982L08"
		speakerUUID    = "b228598b-54a9-493a-9b42-0692ac209a7f"
		wantUserID     = "34607161"
		wantServiceTok = "tok"
	)
	var gotCookie string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCookie = r.Header.Get("Cookie")
		if !strings.HasPrefix(r.URL.Path, "/device_profile/v2/conversation") {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": `{"records":[{"query":"播放笑看风云","time":1700000000000}]}`,
		})
	}))
	defer srv.Close()

	c := NewXiaomiClient(wantServiceTok)
	c.profileURL = srv.URL
	c.deviceID = loginDeviceID
	c.userID = wantUserID
	body, err := c.FetchDialog(context.Background(), speakerUUID, "LX05")
	if err != nil {
		t.Fatalf("fetch dialog: %v", err)
	}
	if !strings.Contains(string(body), "播放笑看风云") {
		t.Fatalf("records not returned: %s", body)
	}
	// The cookie must carry the speaker UUID as deviceId, NOT the login id.
	if !strings.Contains(gotCookie, "deviceId="+speakerUUID) {
		t.Errorf("cookie missing speaker UUID deviceId: %s", gotCookie)
	}
	if strings.Contains(gotCookie, "deviceId="+loginDeviceID) {
		t.Errorf("cookie still uses login deviceId: %s", gotCookie)
	}
	if !strings.Contains(gotCookie, "userId="+wantUserID) {
		t.Errorf("cookie missing userId: %s", gotCookie)
	}
	if !strings.Contains(gotCookie, "serviceToken="+wantServiceTok) {
		t.Errorf("cookie missing serviceToken: %s", gotCookie)
	}
}

// TestIsPlayingOurAudio_NoDetail guards the takeover guard window: a URL pushed
// by us plays without any play_song_detail, so the readback has an empty
// audio_id. Treating that as "not ours" made the guard stop and re-push the
// track twice, restarting it from the beginning on every voice request.
func TestIsPlayingOurAudio_NoDetail(t *testing.T) {
	cases := []struct {
		name string
		info string
		want bool
	}{
		{"playing without detail (pushed URL)", `{"status":1,"volume":20}`, true},
		{"playing with empty detail", `{"status":1,"play_song_detail":{"audio_id":0,"duration":0}}`, true},
		{"playing our audio id", `{"status":1,"play_song_detail":{"audio_id":1732418460076477549,"duration":200000}}`, true},
		{"playing foreign audio id", `{"status":1,"play_song_detail":{"audio_id":3188999074862858383,"duration":200000}}`, false},
		{"paused", `{"status":2}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, _ := json.Marshal(map[string]any{"info": tc.info})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"code":0,"data":` + string(raw) + `}`))
			}))
			defer srv.Close()
			c := NewXiaomiClient("tok")
			c.baseURL = srv.URL
			got, err := c.IsPlayingOurAudio(context.Background(), "dev1")
			if err != nil {
				t.Fatalf("IsPlayingOurAudio: %v", err)
			}
			if got != tc.want {
				t.Fatalf("IsPlayingOurAudio = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestUbusDeviceOfflineIsUnwrapped guards the diagnostic that mattered in
// production: the Mina gateway only says "code 101: ubus server or device
// returned invalid result", while the speaker's own verdict ("Device is
// offline", code 608) is nested in data.device_data. Dropping it made an
// unplugged speaker look like a malformed request.
func TestUbusDeviceOfflineIsUnwrapped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":101,"message":"ubus server or device returned invalid result","data":{"device_data":"{\"msg\":\"Device is offline\",\"code\":608}","reqID":"app_ios_x"}}`))
	}))
	defer srv.Close()

	c := NewXiaomiClient("tok")
	c.baseURL = srv.URL
	_, err := c.GetPlayStatus(context.Background(), "b228598b-54a9-493a-9b42-0692ac209a7f")
	if err == nil {
		t.Fatal("expected error for offline device")
	}
	if !IsDeviceOffline(err) {
		t.Fatalf("expected offline error, got %v", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "608") || !strings.Contains(strings.ToLower(msg), "offline") {
		t.Fatalf("error should expose device code and reason, got %q", msg)
	}
	if strings.Contains(msg, "invalid result") {
		t.Fatalf("gateway wording should be replaced by the device reason, got %q", msg)
	}
}

// A device-side failure that is not about reachability keeps its identity so
// callers do not gray the device out for a real command error.
func TestDeviceErrorNotOffline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":101,"message":"ubus server or device returned invalid result","data":{"device_data":"{\"msg\":\"invalid admin\",\"code\":1}"}}`))
	}))
	defer srv.Close()

	c := NewXiaomiClient("tok")
	c.baseURL = srv.URL
	err := c.PlayURL(context.Background(), "dev1", "LX05", "http://x/a.mp3", "t")
	if err == nil {
		t.Fatal("expected error")
	}
	if IsDeviceOffline(err) {
		t.Fatalf("invalid admin must not be treated as offline: %v", err)
	}
	if !strings.Contains(err.Error(), "invalid admin") {
		t.Fatalf("device reason missing: %v", err)
	}
}

// A freshly installed plugin has no credentials at all. That is "not logged
// in", not "token expired": confusing the two made the admin UI point at a
// broken renewal instead of the login button.
func TestEmptyCredentialsReportNotConfigured(t *testing.T) {
	c := NewXiaomiClient("")
	_, err := c.ListDevices(context.Background())
	if err == nil {
		t.Fatal("expected an error without credentials")
	}
	if !IsNotConfigured(err) {
		t.Fatalf("want not-configured, got %v", err)
	}
	if strings.Contains(err.Error(), "expired") {
		t.Fatalf("must not claim the token expired: %q", err.Error())
	}
}

// passToken without deviceId (or vice versa) is equally unusable for renewal,
// so it is reported the same way rather than as an expiry.
func TestPartialCredentialsReportNotConfigured(t *testing.T) {
	c := NewXiaomiClient("")
	c.SetRenewCredentials("pass-only", "", "")
	if _, err := c.ListDevices(context.Background()); !IsNotConfigured(err) {
		t.Fatalf("want not-configured, got %v", err)
	}
}
