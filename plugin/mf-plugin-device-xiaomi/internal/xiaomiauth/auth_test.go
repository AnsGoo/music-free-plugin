package xiaomiauth

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestNewDeviceID(t *testing.T) {
	id := NewDeviceID()
	if len(id) != 16 || strings.ToUpper(id) != id {
		t.Fatalf("device id = %q, want 16 uppercase chars", id)
	}
	if id == NewDeviceID() {
		t.Fatal("device ids should be random")
	}
}

func TestRequestQRLoginStripsPrefix(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "longPolling/loginUrl") {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if got := r.URL.Query().Get("sid"); got != QRLoginSid {
			t.Errorf("sid = %q, want %q", got, QRLoginSid)
		}
		_, _ = w.Write([]byte(`&&&START&&&{"qr":"https://qr/x.png","loginUrl":"https://login","lp":"https://lp/s?k=1","timeout":300}`))
	}))
	defer srv.Close()

	// Point the package host at the test server via a custom transport.
	client := &http.Client{Transport: rewriteTransport{srv.URL}}
	qr, err := RequestQRLogin(context.Background(), client, "DEV123")
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if qr.QR != "https://qr/x.png" || qr.LongPoll != "https://lp/s?k=1" || qr.Timeout != 300 {
		t.Fatalf("unexpected QR login %+v", qr)
	}
}

// rewriteTransport redirects any host to the test server while preserving the
// request path, so we can test against the real endpoint strings in code.
type rewriteTransport struct{ base string }

func (rt rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	u, _ := url.Parse(rt.base)
	clone := req.Clone(req.Context())
	clone.URL.Scheme = u.Scheme
	clone.URL.Host = u.Host
	clone.Host = u.Host
	return http.DefaultTransport.RoundTrip(clone)
}

// Xiaomi returns userId as a JSON number on the long-poll confirm response.
// A plain string field would make json.Unmarshal fail, silently dropping the
// confirmed login. Verify both string and number forms decode correctly.
func TestFlexStringUserID(t *testing.T) {
	var s scanResult
	if err := json.Unmarshal([]byte(`{"userId":34607161,"location":"http://x","nonce":1,"ssecurity":"s","passToken":"p"}`), &s); err != nil {
		t.Fatalf("number userId should decode: %v", err)
	}
	if s.userID() != "34607161" {
		t.Fatalf("userID = %q, want 34607161", s.userID())
	}
	var s2 scanResult
	if err := json.Unmarshal([]byte(`{"userId":"34607161"}`), &s2); err != nil {
		t.Fatalf("string userId should decode: %v", err)
	}
	if s2.userID() != "34607161" {
		t.Fatalf("userID = %q, want 34607161", s2.userID())
	}
}

func TestExchangeServiceTokenSignAndCookie(t *testing.T) {
	var gotSign string
	var gotCookie string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSign = r.URL.Query().Get("clientSign")
		gotCookie = r.Header.Get("Cookie")
		http.SetCookie(w, &http.Cookie{Name: "serviceToken", Value: "fresh-token"})
		_, _ = w.Write([]byte(`{"S":"OK"}`))
	}))
	defer srv.Close()

	client := &http.Client{Transport: rewriteTransport{srv.URL}}
	token, err := ExchangeServiceToken(context.Background(), client, srv.URL+"/sts?x=1", json.Number("123"), "sec", "DEVICE", "USER", "PASS")
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	if token != "fresh-token" {
		t.Fatalf("token = %q", token)
	}
	sum := sha1.Sum([]byte("nonce=123&sec"))
	want := base64.StdEncoding.EncodeToString(sum[:])
	if gotSign != want {
		t.Fatalf("clientSign = %q, want %q", gotSign, want)
	}
	for _, part := range []string{"deviceId=DEVICE", "userId=USER", "passToken=PASS"} {
		if !strings.Contains(gotCookie, part) {
			t.Errorf("cookie missing %q: %s", part, gotCookie)
		}
	}
}

func TestRefreshServiceToken(t *testing.T) {
	var loginCookie string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "serviceLogin") {
			loginCookie = r.Header.Get("Cookie")
			// Real Xiaomi renewal responses omit ssecurity; the value captured
			// at QR-login time must be used instead.
			_, _ = w.Write([]byte(`&&&START&&&{"code":0,"userId":"USER","passToken":"PASS","nonce":456,"location":"` + "http://replace.invalid" + `/sts?sid=micoapi"}`))
			return
		}
		sum := sha1.Sum([]byte("nonce=456&s2"))
		want := base64.StdEncoding.EncodeToString(sum[:])
		if got := r.URL.Query().Get("clientSign"); got != want {
			t.Errorf("clientSign = %q, want %q (from stored ssecurity)", got, want)
		}
		http.SetCookie(w, &http.Cookie{Name: "serviceToken", Value: "renewed"})
		_, _ = w.Write([]byte(`{"S":"OK"}`))
	}))
	defer srv.Close()

	client := &http.Client{Transport: rewriteTransport{srv.URL}}
	token, err := RefreshServiceToken(context.Background(), client, "DEVICE", "USER", "PASS", "s2")
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if token != "renewed" {
		t.Fatalf("token = %q", token)
	}
	if !strings.Contains(loginCookie, "passToken=PASS") || !strings.Contains(loginCookie, "deviceId=DEVICE") {
		t.Fatalf("serviceLogin cookie wrong: %s", loginCookie)
	}
}

func TestRefreshWithoutSSecurity(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "serviceLogin") {
			_, _ = w.Write([]byte(`&&&START&&&{"code":0,"userId":"USER","nonce":456,"location":"http://replace.invalid/sts"}`))
			return
		}
	}))
	defer srv.Close()
	client := &http.Client{Transport: rewriteTransport{srv.URL}}
	if _, err := RefreshServiceToken(context.Background(), client, "DEVICE", "USER", "PASS", ""); err == nil {
		t.Fatal("expected error when ssecurity is missing everywhere")
	}
}

func TestRefreshWithoutCredentials(t *testing.T) {
	if _, err := RefreshServiceToken(context.Background(), nil, "", "", "", ""); err == nil {
		t.Fatal("expected error without passToken/deviceId")
	}
}

// The plugin's login RPC polls in steps instead of blocking on WaitForScan, so
// the split between "not scanned yet" and "confirmed" has to be explicit.
func TestBeginAndPollQRLogin(t *testing.T) {
	confirmed := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "loginUrl") {
			_, _ = w.Write([]byte(`&&&START&&&{"qr":"https://qr/x.png","loginUrl":"https://login","lp":"https://lp/s?k=1","timeout":300}`))
			return
		}
		if strings.Contains(r.URL.Path, "/sts") {
			http.SetCookie(w, &http.Cookie{Name: "serviceToken", Value: "tok-xyz"})
			_, _ = w.Write([]byte(`{"S":"OK"}`))
			return
		}
		if !confirmed {
			_, _ = w.Write([]byte(`&&&START&&&{"code":0,"result":"ok"}`))
			return
		}
		// userId arrives as a JSON number on the real endpoint.
		_, _ = w.Write([]byte(`&&&START&&&{"code":0,"userId":34607161,"passToken":"PASS","nonce":99,"ssecurity":"SEC","location":"http://replace.invalid/sts?sid=micoapi"}`))
	}))
	defer srv.Close()
	client := &http.Client{Transport: rewriteTransport{srv.URL}}

	sess, err := BeginQRLogin(context.Background(), client)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if len(sess.DeviceID) != 16 {
		t.Fatalf("deviceID = %q, want 16 chars", sess.DeviceID)
	}
	if sess.QR.QR != "https://qr/x.png" {
		t.Fatalf("qr = %q", sess.QR.QR)
	}

	creds, done, err := PollQRLogin(context.Background(), client, sess)
	if err != nil {
		t.Fatalf("poll (pending): %v", err)
	}
	if done || creds.ServiceToken != "" {
		t.Fatalf("pending poll must not complete: %+v done=%v", creds, done)
	}

	confirmed = true
	creds, done, err = PollQRLogin(context.Background(), client, sess)
	if err != nil {
		t.Fatalf("poll (done): %v", err)
	}
	if !done {
		t.Fatal("expected confirmed login")
	}
	if creds.ServiceToken != "tok-xyz" || creds.UserID != "34607161" ||
		creds.PassToken != "PASS" || creds.SSecurity != "SEC" || creds.DeviceID != sess.DeviceID {
		t.Fatalf("credentials incomplete: %+v", creds)
	}
}

// A long poll that is cut off by the caller's deadline means "still waiting",
// not "login failed": the engine retries a second later.
func TestPollQRLoginTimeoutIsPending(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
			_, _ = w.Write([]byte(`&&&START&&&{"code":0}`))
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	client := &http.Client{Transport: rewriteTransport{srv.URL}}

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	_, done, err := PollQRLogin(ctx, client, QRLoginSession{
		QR:       QRLogin{LongPoll: "https://lp/s?k=1"},
		DeviceID: "DEVICE1234567890",
	})
	if err != nil {
		t.Fatalf("timeout must not surface as an error: %v", err)
	}
	if done {
		t.Fatal("timeout must not report a completed login")
	}
}

func TestPollQRLoginRejectsBlockedAccount(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`&&&START&&&{"code":0,"userId":1,"passToken":"P","nonce":1,"securityStatus":3,"location":"http://replace.invalid/sts"}`))
	}))
	defer srv.Close()
	client := &http.Client{Transport: rewriteTransport{srv.URL}}

	_, done, err := PollQRLogin(context.Background(), client, QRLoginSession{
		QR:       QRLogin{LongPoll: "https://lp/s?k=1"},
		DeviceID: "DEVICE1234567890",
	})
	if err == nil || done {
		t.Fatalf("expected a blocked-account error, got done=%v err=%v", done, err)
	}
	if !strings.Contains(err.Error(), "securityStatus") {
		t.Fatalf("error should explain the block, got %v", err)
	}
}

// The admin UI never talks to account.xiaomi.com directly (ad blockers drop
// that host as a tracker), so the plugin has to hand the browser a data URI.
func TestFetchQRImageInlinesPNG(t *testing.T) {
	png := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 64)...)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer srv.Close()

	uri, err := FetchQRImage(context.Background(), nil, srv.URL)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if !strings.HasPrefix(uri, "data:image/png;base64,") {
		t.Fatalf("not a png data uri: %.40s", uri)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(uri, "data:image/png;base64,"))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if string(raw) != string(png) {
		t.Fatal("inlined bytes differ from the served image")
	}
}

// An error page returned with 200 must not be inlined as if it were an image,
// otherwise the UI renders a broken <img> with no explanation.
func TestFetchQRImageRejectsNonImage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<html><body>login required</body></html>"))
	}))
	defer srv.Close()

	if _, err := FetchQRImage(context.Background(), nil, srv.URL); err == nil {
		t.Fatal("expected an error for a non-image response")
	}
}

func TestFetchQRImageRejectsEmpty(t *testing.T) {
	if _, err := FetchQRImage(context.Background(), nil, ""); err == nil {
		t.Fatal("empty url should be rejected")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
	}))
	defer srv.Close()
	if _, err := FetchQRImage(context.Background(), nil, srv.URL); err == nil {
		t.Fatal("empty body should be rejected")
	}
}
