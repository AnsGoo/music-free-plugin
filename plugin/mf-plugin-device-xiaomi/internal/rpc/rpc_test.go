package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"
	"time"
)

func TestCallRequestResponse(t *testing.T) {
	pluginRead, hostWrite := io.Pipe()
	hostRead, pluginWrite := io.Pipe()

	plugin := NewConn(pluginRead, pluginWrite, func(msg Message) (json.RawMessage, error) {
		if msg.Method == "play" {
			var p struct {
				URL string `json:"url"`
			}
			_ = DecodeParams(msg, &p)
			if p.URL != "http://x" {
				return nil, NewError(-32602, "bad url")
			}
			return MustResult(map[string]any{"ok": true}), nil
		}
		return nil, NewError(-32601, "no method")
	})
	plugin.Start()
	defer plugin.Close()
	host := NewConn(hostRead, hostWrite, nil)
	host.Start()
	defer host.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	res, err := host.Call(ctx, "play", map[string]any{"url": "http://x"})
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	var out struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal(res, &out); err != nil || !out.OK {
		t.Fatalf("result %s err %v", res, err)
	}
}

func TestErrorPropagation(t *testing.T) {
	pluginRead, hostWrite := io.Pipe()
	hostRead, pluginWrite := io.Pipe()
	plugin := NewConn(pluginRead, pluginWrite, func(msg Message) (json.RawMessage, error) {
		return nil, NewError(-32601, "unknown method")
	})
	plugin.Start()
	defer plugin.Close()
	host := NewConn(hostRead, hostWrite, nil)
	host.Start()
	defer host.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := host.Call(ctx, "nope", map[string]any{})
	var re *RPCError
	if !errors.As(err, &re) || re.Code != -32601 {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestHostNotifyAndGetSecret(t *testing.T) {
	hostRead, pluginWrite := io.Pipe()
	pluginRead, hostWrite := io.Pipe()

	gotRegister := make(chan string, 1)
	hostConn := NewConn(hostRead, hostWrite, func(msg Message) (json.RawMessage, error) {
		if msg.Method == "getSecret" {
			return MustResult(map[string]any{"value": "s3cret"}), nil
		}
		if msg.Method == "registerDevice" {
			var d DeviceDescriptor
			_ = DecodeParams(msg, &d)
			gotRegister <- d.ExternalID
		}
		return nil, nil
	})
	hostConn.Start()
	defer hostConn.Close()

	h := NewHost(pluginRead, pluginWrite, func(host *Host, method string, params json.RawMessage) (any, error) {
		return map[string]any{"ok": true}, nil
	})
	defer pluginWrite.Close()

	if err := h.RegisterDevice(DeviceDescriptor{ExternalID: "dev1", Name: "Speaker"}); err != nil {
		t.Fatalf("register: %v", err)
	}
	select {
	case id := <-gotRegister:
		if id != "dev1" {
			t.Fatalf("registered id %q", id)
		}
	case <-time.After(time.Second):
		t.Fatal("registerDevice not received")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	v, err := h.GetSecret(ctx, "token")
	if err != nil || v != "s3cret" {
		t.Fatalf("getSecret = %q, %v", v, err)
	}
}
