// Package xiaomiauth implements the Xiaomi account flows shared by the
// standalone login helper and the device plugin runtime:
//   - QR-code login (long polling) -> credentials
//   - passToken-based serviceToken renewal (no password)
//
// It deliberately depends only on the standard library so both binaries can
// embed the exact same protocol implementation.
package xiaomiauth

import (
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// Account endpoints. The Mina sid is required for speaker serviceTokens.
	AccountHost  = "https://account.xiaomi.com"
	LongPollHost = "https://cn.account.xiaomi.com"
	QRLoginSid   = "micoapi"

	userAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0 Safari/537.36"
)

// Credentials is the full credential set the login helper prints and the
// plugin stores as secrets. Password is never included.
type Credentials struct {
	ServiceToken string `json:"serviceToken"`
	UserID       string `json:"userId"`
	PassToken    string `json:"passToken"`
	DeviceID     string `json:"deviceId"`
	// SSecurity is captured at QR-login time and is REQUIRED to compute the
	// clientSign when renewing serviceToken from passToken. Xiaomi's renewal
	// response does not return ssecurity, so it must be persisted alongside the
	// other long-lived credentials; otherwise renewal silently fails and the
	// user must scan the QR code again on every token expiry.
	SSecurity string `json:"ssecurity,omitempty"`
}

// QRLogin describes the payload returned by longPolling/loginUrl.
type QRLogin struct {
	QR       string `json:"qr"`
	LoginURL string `json:"loginUrl"`
	LongPoll string `json:"lp"`
	Timeout  int    `json:"timeout"`
}

// scanResult is the login result delivered by the long-poll endpoint after
// the user confirms on the phone.
// flexString accepts a JSON value that Xiaomi emits as either a string or a
// number (notably `userId`, which some endpoints return as an integer). Using
// a plain `string` field makes json.Unmarshal fail the whole response when the
// number form arrives, which previously made WaitForScan silently discard the
// confirmed-login result and poll forever.
type flexString string

func (f *flexString) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "null" || s == `""` {
		*f = ""
		return nil
	}
	if len(s) >= 2 && s[0] == '"' {
		var v string
		if err := json.Unmarshal(b, &v); err != nil {
			return err
		}
		*f = flexString(v)
		return nil
	}
	*f = flexString(s) // number or bare token
	return nil
}

func (f flexString) String() string { return string(f) }

type scanResult struct {
	Code           int         `json:"code"`
	Result         string      `json:"result"`
	SecurityStatus int         `json:"securityStatus"`
	UserID         flexString  `json:"userId"`
	PassToken      string      `json:"passToken"`
	Nonce          json.Number `json:"nonce"`
	SSecurity      string      `json:"ssecurity"`
	Location       string      `json:"location"`
}

// userID returns the userId as a plain string for downstream cookie/credential
// use, tolerating both the string and number forms Xiaomi returns.
func (s scanResult) userID() string { return s.UserID.String() }

// NewDeviceID returns the random 16-character uppercase alphanumeric device
// id Xiaomi account endpoints expect as a cookie (same as miservice's
// get_random(16).upper()). Stable reuse of this value is what keeps a login
// and its verification in the same security context.
func NewDeviceID() string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%016X", time.Now().UnixNano())
	}
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}

// stripPrefix removes the "&&&START&&&" marker Xiaomi account APIs prepend.
func stripPrefix(data []byte) []byte {
	s := strings.TrimSpace(string(data))
	if i := strings.Index(s, "{"); i >= 0 {
		return []byte(s[i:])
	}
	return []byte(s)
}

func cookieHeader(deviceID, userID, passToken string) string {
	parts := []string{"sdkVersion=3.9", "deviceId=" + deviceID}
	if userID != "" {
		parts = append(parts, "userId="+userID)
	}
	if passToken != "" {
		parts = append(parts, "passToken="+passToken)
	}
	return strings.Join(parts, "; ")
}

func getJSON(ctx context.Context, client *http.Client, rawURL, cookie string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("http %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if err := json.Unmarshal(stripPrefix(body), out); err != nil {
		return fmt.Errorf("parse response %q: %w", strings.TrimSpace(string(body)), err)
	}
	return nil
}

// RequestQRLogin starts a QR login session and returns the QR image URL, the
// long-poll URL and the login page URL.
func RequestQRLogin(ctx context.Context, client *http.Client, deviceID string) (QRLogin, error) {
	if client == nil {
		client = http.DefaultClient
	}
	u := LongPollHost + "/longPolling/loginUrl?sid=" + QRLoginSid + "&_json=true"
	var out QRLogin
	if err := getJSON(ctx, client, u, cookieHeader(deviceID, "", ""), &out); err != nil {
		return QRLogin{}, err
	}
	if out.LongPoll == "" || out.QR == "" {
		return QRLogin{}, fmt.Errorf("incomplete QR login response: %+v", out)
	}
	return out, nil
}

// maxQRImageBytes caps the download: Xiaomi serves a ~6 KB PNG, anything far
// larger is not a QR code and should not be inlined into an RPC reply.
const maxQRImageBytes = 512 << 10

// FetchQRImage downloads the QR PNG and returns it as a data URI.
//
// The browser must never be the one talking to account.xiaomi.com: ad blockers
// and privacy filters routinely drop that host as a tracking domain, and a
// stale xiaomi.com cookie can turn the image request into a redirect. Doing the
// fetch here keeps the admin UI on a single origin and makes the code render
// regardless of what the user's browser profile does.
func FetchQRImage(ctx context.Context, client *http.Client, rawURL string) (string, error) {
	if strings.TrimSpace(rawURL) == "" {
		return "", fmt.Errorf("empty QR url")
	}
	if client == nil {
		client = http.DefaultClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "image/png,image/*;q=0.8,*/*;q=0.5")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("qr image http %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxQRImageBytes+1))
	if err != nil {
		return "", err
	}
	if len(body) == 0 {
		return "", fmt.Errorf("qr image is empty")
	}
	if len(body) > maxQRImageBytes {
		return "", fmt.Errorf("qr image too large (%d bytes)", len(body))
	}
	// Only accept raster formats a browser can render from a data URI; an HTML
	// error page served with 200 must not become an "image".
	mime := http.DetectContentType(body)
	switch {
	case strings.HasPrefix(mime, "image/png"), strings.HasPrefix(mime, "image/jpeg"),
		strings.HasPrefix(mime, "image/gif"), strings.HasPrefix(mime, "image/webp"):
	default:
		return "", fmt.Errorf("qr image is not an image (content-type %s)", mime)
	}
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(body), nil
}

// WaitForScan polls the long-poll endpoint until the user confirms on the
// phone, then returns an intermediate login result (no serviceToken yet).
// Long-poll requests that time out are retried silently until ctx is done.
func WaitForScan(ctx context.Context, client *http.Client, pollURL, deviceID string, onTick func()) (scanResult, error) {
	if client == nil {
		client = http.DefaultClient
	}
	// A dedicated client with a shorter per-request timeout: a long poll that
	// hangs must not consume the whole login window.
	pc := &http.Client{Timeout: 40 * time.Second}
	if client.Transport != nil {
		pc.Transport = client.Transport
	}
	for {
		select {
		case <-ctx.Done():
			return scanResult{}, ctx.Err()
		default:
		}
		if onTick != nil {
			onTick()
		}
		var out scanResult
		err := getJSON(ctx, pc, pollURL, cookieHeader(deviceID, "", ""), &out)
		if err != nil {
			// Long-poll transports commonly return timeouts with no payload;
			// treat them as "not scanned yet".
			if ctx.Err() != nil {
				return scanResult{}, ctx.Err()
			}
			select {
			case <-ctx.Done():
				return scanResult{}, ctx.Err()
			case <-time.After(500 * time.Millisecond):
			}
			continue
		}
		if out.Location != "" && out.UserID != "" {
			if out.SecurityStatus != 0 {
				return scanResult{}, fmt.Errorf("login blocked: securityStatus=%d (complete verification in the Xiaomi app and retry)", out.SecurityStatus)
			}
			return out, nil
		}
		select {
		case <-ctx.Done():
			return scanResult{}, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// ExchangeServiceToken performs the final STS hop: sign nonce+ssecurity and
// read the serviceToken cookie from the redirect response.
func ExchangeServiceToken(ctx context.Context, client *http.Client, location string, nonce json.Number, ssecurity, deviceID, userID, passToken string) (string, error) {
	if client == nil {
		client = http.DefaultClient
	}
	n := "nonce=" + nonce.String() + "&" + ssecurity
	sum := sha1.Sum([]byte(n))
	sign := base64.StdEncoding.EncodeToString(sum[:])
	sep := "&"
	if !strings.Contains(location, "?") {
		sep = "?"
	}
	u := location + sep + "clientSign=" + url.QueryEscape(sign)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Cookie", cookieHeader(deviceID, userID, passToken))

	// Do not follow redirects: the serviceToken is set on the STS response.
	redirected := &http.Client{
		Timeout: client.Timeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	if client.Transport != nil {
		redirected.Transport = client.Transport
	}
	resp, err := redirected.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	for _, c := range resp.Cookies() {
		if c.Name == "serviceToken" && c.Value != "" {
			return c.Value, nil
		}
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return "", fmt.Errorf("no serviceToken cookie (status %d, body %q)", resp.StatusCode, strings.TrimSpace(string(body)))
}

// RefreshServiceToken renews serviceToken from passToken/deviceId without a
// password. This is the exact path the plugin runtime uses on code 401/999.
//
// ssecurity must be the value captured at QR-login time: Xiaomi's serviceLogin
// renewal response omits it, so without the stored value we cannot compute a
// valid clientSign. If the response happens to include ssecurity we prefer that
// (it tolerates Xiaomi rotating the value), otherwise we fall back to the
// persisted one.
func RefreshServiceToken(ctx context.Context, client *http.Client, deviceID, userID, passToken, ssecurity string) (string, error) {
	if deviceID == "" || passToken == "" {
		return "", fmt.Errorf("passToken/deviceId not configured")
	}
	if client == nil {
		client = http.DefaultClient
	}
	u := AccountHost + "/pass/serviceLogin?sid=" + QRLoginSid + "&_json=true"
	var out scanResult
	if err := getJSON(ctx, client, u, cookieHeader(deviceID, userID, passToken), &out); err != nil {
		return "", err
	}
	if out.Code != 0 || out.Location == "" {
		return "", fmt.Errorf("refresh rejected: code=%d result=%q securityStatus=%d", out.Code, out.Result, out.SecurityStatus)
	}
	sec := out.SSecurity
	if sec == "" {
		sec = ssecurity
	}
	if sec == "" {
		return "", fmt.Errorf("ssecurity not available: re-run xiaomi-login QR helper (a fresh login is required to capture it)")
	}
	uid := out.userID()
	if uid == "" {
		uid = userID
	}
	pt := out.PassToken
	if pt == "" {
		pt = passToken
	}
	return ExchangeServiceToken(ctx, client, out.Location, out.Nonce, sec, deviceID, uid, pt)
}

// Login performs the full QR flow and returns all four credentials.
func Login(ctx context.Context, client *http.Client, onQR func(QRLogin)) (Credentials, error) {
	deviceID := NewDeviceID()
	qr, err := RequestQRLogin(ctx, client, deviceID)
	if err != nil {
		return Credentials{}, err
	}
	if onQR != nil {
		onQR(qr)
	}
	scan, err := WaitForScan(ctx, client, qr.LongPoll, deviceID, nil)
	if err != nil {
		return Credentials{}, err
	}
	token, err := ExchangeServiceToken(ctx, client, scan.Location, scan.Nonce, scan.SSecurity, deviceID, scan.userID(), scan.PassToken)
	if err != nil {
		return Credentials{}, err
	}
	return Credentials{
		ServiceToken: token,
		UserID:       scan.userID(),
		PassToken:    scan.PassToken,
		DeviceID:     deviceID,
		SSecurity:    scan.SSecurity,
	}, nil
}

// QRLoginSession is one in-flight QR login. The device id is generated once and
// reused for every request in the flow: Xiaomi ties the scan, the confirmation
// and the STS exchange to that security context, so reusing it is what lets the
// login be polled in steps instead of one blocking call.
type QRLoginSession struct {
	QR       QRLogin
	DeviceID string
}

// BeginQRLogin starts a QR login and returns the code to display.
func BeginQRLogin(ctx context.Context, client *http.Client) (QRLoginSession, error) {
	deviceID := NewDeviceID()
	qr, err := RequestQRLogin(ctx, client, deviceID)
	if err != nil {
		return QRLoginSession{}, err
	}
	return QRLoginSession{QR: qr, DeviceID: deviceID}, nil
}

// PollQRLogin performs ONE long-poll attempt. pending=true means the phone has
// not confirmed yet (including a poll that timed out with ctx), which callers
// treat as "keep waiting" rather than an error. done=true carries the full
// credential set, serviceToken included.
func PollQRLogin(ctx context.Context, client *http.Client, s QRLoginSession) (creds Credentials, done bool, err error) {
	pc := &http.Client{Timeout: 25 * time.Second}
	if client != nil {
		pc.Transport = client.Transport
		// Respect the caller's deadline via ctx, not the transport timeout.
		pc.Timeout = 25 * time.Second
	}
	var out scanResult
	if err := getJSON(ctx, pc, s.QR.LongPoll, cookieHeader(s.DeviceID, "", ""), &out); err != nil {
		// A long poll that timed out or blipped is not a login failure; the
		// engine polls again a second later.
		return Credentials{}, false, nil
	}
	if out.Location == "" || out.UserID.String() == "" {
		return Credentials{}, false, nil
	}
	if out.SecurityStatus != 0 {
		return Credentials{}, false, fmt.Errorf("login blocked: securityStatus=%d (complete verification in the Xiaomi app and retry)", out.SecurityStatus)
	}
	token, err := ExchangeServiceToken(ctx, client, out.Location, out.Nonce, out.SSecurity, s.DeviceID, out.userID(), out.PassToken)
	if err != nil {
		return Credentials{}, false, err
	}
	return Credentials{
		ServiceToken: token,
		UserID:       out.userID(),
		PassToken:    out.PassToken,
		DeviceID:     s.DeviceID,
		SSecurity:    out.SSecurity,
	}, true, nil
}
