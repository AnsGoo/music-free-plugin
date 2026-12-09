// Package rpc is this plugin's local copy of the device-plugin wire protocol.
//
// The protocol is a contract documented in
// plugin/DEVICE-PLUGIN-ARCHITECTURE.md, not a shared library: the Go engine and
// plugins written in any language each implement the same newline-delimited
// JSON-RPC 2.0 frames. Keeping the code local means this plugin has no module
// dependency on the engine or an SDK.
package rpc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
)

// Message is one newline-delimited JSON-RPC 2.0 frame.
type Message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *int64          `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("rpc error %d: %s", e.Code, e.Message)
}

func NewError(code int, message string) *RPCError {
	return &RPCError{Code: code, Message: message}
}

type Handler func(msg Message) (json.RawMessage, error)

// Conn owns one bidirectional RPC channel.
type Conn struct {
	w     io.Writer
	r     io.Reader
	write sync.Mutex

	nextID atomic.Int64

	mu      sync.Mutex
	pending map[int64]chan Message

	handler Handler
	done    chan struct{}
	once    sync.Once
}

func NewConn(r io.Reader, w io.Writer, handler Handler) *Conn {
	return &Conn{
		r:       r,
		w:       w,
		pending: make(map[int64]chan Message),
		handler: handler,
		done:    make(chan struct{}),
	}
}

func (c *Conn) Start() { go c.readLoop() }

func (c *Conn) Done() <-chan struct{} { return c.done }

func (c *Conn) readLoop() {
	defer c.Close()
	scanner := bufio.NewScanner(c.r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var msg Message
		if err := json.Unmarshal(line, &msg); err != nil {
			continue
		}
		if msg.ID != nil && msg.Method == "" {
			c.mu.Lock()
			ch := c.pending[*msg.ID]
			delete(c.pending, *msg.ID)
			c.mu.Unlock()
			if ch != nil {
				select {
				case ch <- msg:
				default:
				}
			}
			continue
		}
		if c.handler == nil {
			continue
		}
		result, err := c.handler(msg)
		if msg.ID == nil {
			continue
		}
		reply := Message{JSONRPC: "2.0", ID: msg.ID}
		if err != nil {
			var re *RPCError
			if errors.As(err, &re) {
				reply.Error = re
			} else {
				reply.Error = &RPCError{Code: -32000, Message: err.Error()}
			}
		} else {
			reply.Result = result
		}
		_ = c.writeJSON(reply)
	}
}

func (c *Conn) writeJSON(msg Message) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	c.write.Lock()
	defer c.write.Unlock()
	_, err = c.w.Write(data)
	return err
}

func (c *Conn) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	payload, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	id := c.nextID.Add(1)
	ch := make(chan Message, 1)
	c.mu.Lock()
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()

	if err := c.writeJSON(Message{JSONRPC: "2.0", ID: &id, Method: method, Params: payload}); err != nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.done:
		return nil, errors.New("rpc connection closed")
	case msg := <-ch:
		if msg.Error != nil {
			return nil, msg.Error
		}
		return msg.Result, nil
	}
}

func (c *Conn) Notify(method string, params any) error {
	payload, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return c.writeJSON(Message{JSONRPC: "2.0", Method: method, Params: payload})
}

func (c *Conn) Close() {
	c.once.Do(func() { close(c.done) })
}

func DecodeParams(msg Message, out any) error {
	if len(msg.Params) == 0 {
		return nil
	}
	return json.Unmarshal(msg.Params, out)
}

func MustResult(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}
