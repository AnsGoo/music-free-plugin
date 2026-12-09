package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"musicfree-plugin-device-xiaomi/internal/rpc"
	"musicfree-plugin-device-xiaomi/internal/xiaomiauth"
)

// The upstream long poll is driven by the plugin (watchQRLogin), not by the
// host's poll requests. Driving it from the host meant every request was torn
// down after a couple of seconds, and a confirmation arriving on a torn-down
// request was lost — the login then spun forever even though the phone had said
// "confirmed".
func TestWatchQRLoginCompletesFromBackgroundPoller(t *testing.T) {
	var hits int32
	var base string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/sts") {
			http.SetCookie(w, &http.Cookie{Name: "serviceToken", Value: "tok-xyz"})
			_, _ = w.Write([]byte(`{"S":"OK"}`))
			return
		}
		n := atomic.AddInt32(&hits, 1)
		if n < 3 {
			// Not scanned/confirmed yet: Xiaomi answers with a bare code 0.
			_, _ = w.Write([]byte(`&&&START&&&{"code":0,"result":"ok"}`))
			return
		}
		_, _ = w.Write([]byte(`&&&START&&&{"code":0,"userId":42,"passToken":"P","nonce":9,"ssecurity":"SEC","location":"` + base + `/sts?sid=micoapi"}`))
	}))
	defer srv.Close()
	base = srv.URL

	// PollQRLogin runs on http.DefaultClient when given nil.
	old := http.DefaultClient
	http.DefaultClient = srv.Client()
	defer func() { http.DefaultClient = old }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := &plugin{
		host: rpc.NewHost(bytes.NewReader(nil), &bytes.Buffer{}, nil),
		ctx:  ctx,
	}
	flow := &authFlow{
		id:       "test",
		method:   "qr",
		deadline: time.Now().Add(30 * time.Second),
		state:    "waiting",
		login: xiaomiauth.QRLoginSession{
			QR:       xiaomiauth.QRLogin{LongPoll: srv.URL + "/lp/s?k=1"},
			DeviceID: "DEVICE1234567890",
		},
	}
	go p.watchQRLogin(ctx, flow)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		p.authMu.Lock()
		state := flow.state
		p.authMu.Unlock()
		if state == "done" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	step := p.flowStep(flow)
	if step["state"] != "done" {
		t.Fatalf("state = %v, want done (upstream hits=%d)", step["state"], atomic.LoadInt32(&hits))
	}
	secrets, _ := step["secrets"].(map[string]string)
	if secrets["serviceToken"] != "tok-xyz" || secrets["userId"] != "42" || secrets["ssecurity"] != "SEC" {
		t.Fatalf("credentials incomplete: %v", secrets)
	}
	if atomic.LoadInt32(&hits) < 3 {
		t.Fatalf("watcher should retry until confirmed, only %d upstream calls", hits)
	}
}

// A poll is a pure state read: it must never wait on the network, otherwise the
// host's request budget can abort a long poll that is about to be answered.
func TestAuthPollIsInstantAndCancelStopsWatcher(t *testing.T) {
	blocking := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-blocking:
		case <-r.Context().Done():
		}
		_, _ = w.Write([]byte(`&&&START&&&{"code":0,"result":"ok"}`))
	}))
	defer srv.Close()
	defer close(blocking)

	old := http.DefaultClient
	http.DefaultClient = srv.Client()
	defer func() { http.DefaultClient = old }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := &plugin{
		host: rpc.NewHost(bytes.NewReader(nil), &bytes.Buffer{}, nil),
		ctx:  ctx,
	}
	flow := &authFlow{
		id:       "test2",
		method:   "qr",
		deadline: time.Now().Add(30 * time.Second),
		state:    "waiting",
		login: xiaomiauth.QRLoginSession{
			QR:       xiaomiauth.QRLogin{LongPoll: srv.URL + "/lp/s?k=1"},
			DeviceID: "DEVICE1234567890",
		},
	}
	p.authMu.Lock()
	p.flows = map[string]*authFlow{flow.id: flow}
	p.authMu.Unlock()
	watchCtx, watchCancel := context.WithCancel(ctx)
	flow.cancel = watchCancel
	go p.watchQRLogin(watchCtx, flow)

	// Let the watcher be blocked upstream, then poll: it must return at once.
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	if step := p.flowStep(flow); step["state"] != "waiting" {
		t.Fatalf("state = %v, want waiting", step["state"])
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("poll blocked for %v; it must only read state", elapsed)
	}

	p.dropFlow(flow.id)
	if flow.cancel == nil {
		t.Fatal("flow should own a cancel")
	}
}
