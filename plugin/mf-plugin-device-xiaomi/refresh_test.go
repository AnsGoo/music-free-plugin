package main

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

// accountRedirect sends account.xiaomi.com requests to the mock server so we
// can test the real refresh path without touching the network.
type accountRedirect struct{ base string }

func (rt accountRedirect) RoundTrip(req *http.Request) (*http.Response, error) {
	u, _ := url.Parse(rt.base)
	clone := req.Clone(req.Context())
	clone.URL.Scheme = u.Scheme
	clone.URL.Host = u.Host
	clone.Host = u.Host
	return http.DefaultTransport.RoundTrip(clone)
}

// refreshServer simulates both the Mina API (401 until token refreshed) and
// the Xiaomi account renewal endpoints.
type refreshServer struct {
	ts        *httptest.Server
	apiCalls  int32
	refreshN  int32
	refreshOK bool
}

func newRefreshServer(t *testing.T, refreshOK bool) *refreshServer {
	t.Helper()
	s := &refreshServer{refreshOK: refreshOK}
	s.ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case strings.Contains(path, "device_list"):
			atomic.AddInt32(&s.apiCalls, 1)
			// Stale token always yields 401; renewed token succeeds. This models
			// the real API and tolerates concurrent callers retrying in any order.
			if r.Header.Get("serviceToken") != "renewed-token" {
				_, _ = w.Write([]byte(`{"code":401,"message":"expired"}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"data":[{"deviceID":"dev1","name":"Speaker"}]}`))
		case strings.Contains(path, "serviceLogin"):
			atomic.AddInt32(&s.refreshN, 1)
			if !strings.Contains(r.Header.Get("Cookie"), "passToken=PASS") {
				t.Errorf("renewal cookie missing passToken: %s", r.Header.Get("Cookie"))
			}
			if !s.refreshOK {
				_, _ = w.Write([]byte(`&&&START&&&{"code":70016,"result":"error"}`))
				return
			}
			// Xiaomi omits ssecurity in the renewal response; it must come from
			// the QR-login credentials supplied via SetRenewCredentials.
			_, _ = w.Write([]byte(`&&&START&&&{"code":0,"userId":"USER","passToken":"PASS","nonce":789,"location":"` + s.ts.URL + `/sts"}`))
		case strings.Contains(path, "sts"):
			sum := sha1.Sum([]byte("nonce=789&sec3"))
			want := base64.StdEncoding.EncodeToString(sum[:])
			if got := r.URL.Query().Get("clientSign"); got != want {
				t.Errorf("clientSign = %q, want %q", got, want)
			}
			http.SetCookie(w, &http.Cookie{Name: "serviceToken", Value: "renewed-token"})
			_, _ = w.Write([]byte(`{"S":"OK"}`))
		default:
			t.Errorf("unexpected path %s", path)
			_, _ = w.Write([]byte(`{"code":0}`))
		}
	}))
	return s
}

func TestAutoRefreshOn401(t *testing.T) {
	s := newRefreshServer(t, true)
	defer s.ts.Close()

	c := NewXiaomiClient("stale-token")
	c.baseURL = s.ts.URL
	c.httpClient = &http.Client{Transport: accountRedirect{s.ts.URL}}
	c.SetRenewCredentials("PASS", "DEVICE", "sec3")
	c.SetUserID("USER")

	devices, err := c.ListDevices(context.Background())
	if err != nil {
		t.Fatalf("list after auto-refresh: %v", err)
	}
	if len(devices) != 1 || devices[0].DeviceID != "dev1" {
		t.Fatalf("unexpected devices %+v", devices)
	}
	if got := atomic.LoadInt32(&s.apiCalls); got != 2 {
		t.Fatalf("api calls = %d, want 2 (one 401 + one retry)", got)
	}
	if got := atomic.LoadInt32(&s.refreshN); got != 1 {
		t.Fatalf("renewal calls = %d, want 1", got)
	}
	c.mu.Lock()
	newToken := c.serviceToken
	c.mu.Unlock()
	if newToken != "renewed-token" {
		t.Fatalf("in-memory token = %q, want renewed-token", newToken)
	}
}

func TestRefreshFailureDoesNotRetry(t *testing.T) {
	s := newRefreshServer(t, false)
	defer s.ts.Close()

	c := NewXiaomiClient("stale-token")
	c.baseURL = s.ts.URL
	c.httpClient = &http.Client{Transport: accountRedirect{s.ts.URL}}
	c.SetRenewCredentials("PASS", "DEVICE", "sec3")

	if _, err := c.ListDevices(context.Background()); err == nil {
		t.Fatal("expected error when renewal fails")
	}
	if got := atomic.LoadInt32(&s.apiCalls); got != 1 {
		t.Fatalf("api calls = %d, want 1 (no retry after failed renewal)", got)
	}
}

func TestRefreshSerializedUnderConcurrency(t *testing.T) {
	s := newRefreshServer(t, true)
	defer s.ts.Close()

	c := NewXiaomiClient("stale-token")
	c.baseURL = s.ts.URL
	c.httpClient = &http.Client{Transport: accountRedirect{s.ts.URL}}
	c.SetRenewCredentials("PASS", "DEVICE", "sec3")
	c.SetUserID("USER")

	done := make(chan error, 5)
	for i := 0; i < 5; i++ {
		go func() {
			_, err := c.ListDevices(context.Background())
			done <- err
		}()
	}
	for i := 0; i < 5; i++ {
		if err := <-done; err != nil {
			t.Errorf("concurrent list: %v", err)
		}
	}
	// The staleToken double-check guarantees exactly one network exchange even
	// when all five goroutines observe the 401 at the same time.
	if got := atomic.LoadInt32(&s.refreshN); got != 1 {
		t.Fatalf("renewal calls = %d, want exactly 1 under concurrency", got)
	}
}

func TestEnsureTokenWithOnlyPassToken(t *testing.T) {
	s := newRefreshServer(t, true)
	defer s.ts.Close()

	c := NewXiaomiClient("")
	c.baseURL = s.ts.URL
	c.httpClient = &http.Client{Transport: accountRedirect{s.ts.URL}}
	c.SetRenewCredentials("PASS", "DEVICE", "sec3")
	c.SetUserID("USER")

	if err := c.EnsureToken(context.Background()); err != nil {
		t.Fatalf("ensure token: %v", err)
	}
	c.mu.Lock()
	token := c.serviceToken
	c.mu.Unlock()
	if token != "renewed-token" {
		t.Fatalf("token = %q, want renewed-token", token)
	}
}
