package rpc

import (
	"context"
	"encoding/json"
	"io"
)

// DeviceDescriptor is pushed to the host when a physical device is discovered.
type DeviceDescriptor struct {
	ExternalID   string            `json:"externalId"`
	Name         string            `json:"name"`
	Protocol     string            `json:"protocol,omitempty"`
	Model        string            `json:"model,omitempty"`
	Host         string            `json:"host,omitempty"`
	Port         int               `json:"port,omitempty"`
	Capabilities []string          `json:"capabilities,omitempty"`
	Metadata     map[string]string `json:"metadata,omitempty"`
}

// StatePatch is a best-effort status push to the host. Online is a pointer so
// a patch can stay a pure playback update (nil) or explicitly report
// reachability (set) — the host marks the device offline only when a plugin
// says so.
type StatePatch struct {
	ExternalID string  `json:"externalId"`
	PlayState  string  `json:"playState"`
	Volume     float64 `json:"volume"`
	Position   float64 `json:"position"`
	Duration   float64 `json:"duration"`
	URI        string  `json:"uri,omitempty"`
	Online     *bool   `json:"online,omitempty"`
}

// PluginHandler dispatches host→plugin method calls.
type PluginHandler func(host *Host, method string, params json.RawMessage) (any, error)

// Host is the plugin-side view of the host bridge.
type Host struct {
	conn *Conn
}

// NewHost wires up the plugin side of the RPC channel and starts reading.
func NewHost(r io.Reader, w io.Writer, handler PluginHandler) *Host {
	h := &Host{}
	h.conn = NewConn(r, w, func(msg Message) (json.RawMessage, error) {
		if handler == nil {
			return nil, NewError(-32601, "no handler")
		}
		res, err := handler(h, msg.Method, msg.Params)
		if err != nil {
			return nil, err
		}
		if res == nil {
			return MustResult(map[string]any{"ok": true}), nil
		}
		return MustResult(res), nil
	})
	h.conn.Start()
	return h
}

func (h *Host) Wait() { <-h.conn.Done() }

func (h *Host) RegisterDevice(d DeviceDescriptor) error {
	return h.conn.Notify("registerDevice", d)
}

func (h *Host) UnregisterDevice(externalID string) error {
	return h.conn.Notify("unregisterDevice", map[string]any{"externalId": externalID})
}

func (h *Host) UpdateState(p StatePatch) error {
	return h.conn.Notify("updateState", p)
}

func (h *Host) Log(level, message string) error {
	return h.conn.Notify("log", map[string]any{"level": level, "message": message})
}

func (h *Host) GetSecret(ctx context.Context, key string) (string, error) {
	res, err := h.conn.Call(ctx, "getSecret", map[string]any{"key": key})
	if err != nil {
		return "", err
	}
	var out struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return "", err
	}
	return out.Value, nil
}
