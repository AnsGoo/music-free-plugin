package voice

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"
)

// ConversationFetcher reads the most recent spoken commands from Xiaomi's
// cloud. Implemented by the plugin using the authenticated XiaomiClient.
type ConversationFetcher interface {
	FetchConversations(ctx context.Context, externalID, hardware string) ([]Conversation, error)
}

// Conversation is one entry from the dialog history.
type Conversation struct {
	Query     string // the user's spoken text
	Answer    string // XiaoAI's reply (used to timing, not matching)
	Timestamp int64  // milliseconds
	DID       string // device did, used as the watermark key
}

// CommandSink receives a recognized command for a device.
type CommandSink interface {
	OnCommand(ctx context.Context, externalID string, action Action)
}

// PollerConfig tunes the conversation poller.
type PollerConfig struct {
	Interval    time.Duration // poll interval (default 1s)
	Tolerance   time.Duration // discard commands older than this (default 120s)
	ObserveOnly bool          // log-only mode; commands still dispatched but flagged
	Mode        string        // "observe" | "takeover"
}

// Poller polls each registered speaker's conversation history and dispatches
// new commands. Startup does a watermark-only first read so historical commands
// are never replayed.
type Poller struct {
	fetcher ConversationFetcher
	sink    CommandSink
	parser  *parser
	cfg     PollerConfig
	logf    func(format string, args ...any)

	mu       sync.Mutex
	devices  map[string]string // externalID -> hardware
	lastSeen map[string]int64  // externalID -> last timestamp (watermark)
	started  map[string]bool   // externalID -> watermark initialized
	busy     map[string]bool   // externalID -> command being handled (pause polling)
}

func NewPoller(fetcher ConversationFetcher, sink CommandSink, words CommandWords, cfg PollerConfig) *Poller {
	if cfg.Interval <= 0 {
		cfg.Interval = time.Second
	}
	if cfg.Tolerance <= 0 {
		cfg.Tolerance = 120 * time.Second
	}
	return &Poller{
		fetcher:  fetcher,
		sink:     sink,
		parser:   newParser(words),
		cfg:      cfg,
		logf:     func(format string, args ...any) { log.Printf("[voice] "+format, args...) },
		devices:  map[string]string{},
		lastSeen: map[string]int64{},
		started:  map[string]bool{},
		busy:     map[string]bool{},
	}
}

func (p *Poller) SetLogger(fn func(string, ...any)) {
	if fn != nil {
		p.logf = fn
	}
}

// AddDevice registers a speaker (by external id) for conversation polling.
func (p *Poller) AddDevice(externalID, hardware string) {
	p.mu.Lock()
	p.devices[externalID] = hardware
	p.mu.Unlock()
}

// Run blocks until ctx is cancelled, polling all registered devices.
func (p *Poller) Run(ctx context.Context) {
	ticker := time.NewTicker(p.cfg.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.mu.Lock()
			ids := make([]string, 0, len(p.devices))
			for id := range p.devices {
				ids = append(ids, id)
			}
			p.mu.Unlock()
			for _, id := range ids {
				select {
				case <-ctx.Done():
					return
				default:
				}
				p.pollOne(ctx, id)
			}
		}
	}
}

func (p *Poller) pollOne(ctx context.Context, externalID string) {
	p.mu.Lock()
	if p.busy[externalID] {
		p.mu.Unlock()
		return
	}
	hardware := p.devices[externalID]
	p.mu.Unlock()

	convos, err := p.fetcher.FetchConversations(ctx, externalID, hardware)
	if err != nil {
		p.logf("fetch conversations for %s: %v", externalID, err)
		return
	}
	if len(convos) == 0 {
		return
	}

	p.mu.Lock()
	if !p.started[externalID] {
		// First read only establishes the watermark: never replay history.
		var maxTS int64
		for _, c := range convos {
			if c.Timestamp > maxTS {
				maxTS = c.Timestamp
			}
		}
		p.lastSeen[externalID] = maxTS
		p.started[externalID] = true
		p.mu.Unlock()
		p.logf("watermark established for %s at %d", externalID, maxTS)
		return
	}
	watermark := p.lastSeen[externalID]
	p.mu.Unlock()

	now := time.Now().UnixMilli()
	// Conversations are returned newest-first; process in chronological order.
	for i := len(convos) - 1; i >= 0; i-- {
		c := convos[i]
		if c.Timestamp <= watermark {
			continue
		}
		// Update watermark past this record even if we don't act on it.
		p.mu.Lock()
		if c.Timestamp > p.lastSeen[externalID] {
			p.lastSeen[externalID] = c.Timestamp
		}
		p.mu.Unlock()

		if p.cfg.Tolerance > 0 && now-c.Timestamp > p.cfg.Tolerance.Milliseconds() {
			p.logf("drop stale command (%dms old): %q", now-c.Timestamp, c.Query)
			continue
		}
		action, ok := p.parser.Parse(c.Query)
		if !ok {
			continue
		}
		p.logf("recognized %s from %s: %q -> %q", action.Type, externalID, c.Query, action.Keyword)

		// Pause polling for this device while the command is handled, so one
		// utterance is never processed twice.
		p.mu.Lock()
		p.busy[externalID] = true
		p.mu.Unlock()
		func() {
			defer func() {
				p.mu.Lock()
				p.busy[externalID] = false
				p.mu.Unlock()
			}()
			p.sink.OnCommand(ctx, externalID, action)
		}()
	}
}

// ParseConversations parses a XiaoAI dialog response into conversation records.
//
// The Xiaomi endpoint is inconsistent across firmware: `data` may be a JSON
// string holding the records array, an object with a `records` key, or the raw
// array. Callers may pass either the full envelope ({code,data}) or just the
// data payload (what XiaomiClient.do returns after unwrapping). All forms are
// accepted here.
func ParseConversations(body []byte) ([]Conversation, error) {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return []Conversation{}, nil
	}

	records := json.RawMessage(body)

	// Peel nested wrappers until we reach the records array/object. Xiaomi's
	// shape varies and callers may hand us either the full {code,data}
	// envelope or only `data` (XiaomiClient.do unwraps the envelope itself).
	// Crucially the {records:...} and JSON-string peeling must apply to BOTH
	// paths: an earlier version only peeled in the envelope branch, so a bare
	// data string left the whole {"bitSet":..,"records":[..]} object intact;
	// it was then mistaken for a single record, yielding a bogus time=0 entry
	// that poisoned the poller watermark and disabled all takeover.
	for depth := 0; depth < 6; depth++ {
		t := strings.TrimSpace(string(records))
		if strings.HasPrefix(t, "[") {
			break // reached the array
		}
		// A JSON string: unwrap to its contents (e.g. "{\"records\":[...]}").
		var s string
		if err := json.Unmarshal(records, &s); err == nil {
			records = json.RawMessage(s)
			continue
		}
		// {code,data} envelope.
		var env struct {
			Code int             `json:"code"`
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(records, &env); err == nil && len(env.Data) > 0 {
			records = env.Data
			continue
		}
		// {records: [...]} (or {records: {...}}) container.
		var withRecords struct {
			Records json.RawMessage `json:"records"`
		}
		if err := json.Unmarshal(records, &withRecords); err == nil && len(withRecords.Records) > 0 {
			records = withRecords.Records
			continue
		}
		break
	}

	// Xiaomi occasionally returns `records` as a single JSON object instead of
	// an array (observed on the live LX05 speaker; the log error
	// "cannot unmarshal object into []struct" came from this). Normalize a
	// single object into a one-element array; treat an empty object as empty.
	// At this point `records` must already be the records value, never the
	// outer {bitSet,records,...} container.
	trimmedRecords := strings.TrimSpace(string(records))
	if strings.HasPrefix(trimmedRecords, "{") {
		if trimmedRecords == "{}" {
			records = json.RawMessage("[]")
		} else {
			records = json.RawMessage("[" + trimmedRecords + "]")
		}
	}

	var raw []struct {
		Query     string `json:"query"`
		Answer    string `json:"answer"`
		Time      int64  `json:"time"`
		Timestamp int64  `json:"timestamp"`
		DID       string `json:"did"`
		Answers   []struct {
			TTS struct {
				Text string `json:"text"`
			} `json:"tts"`
		} `json:"answers"`
	}
	if err := json.Unmarshal(records, &raw); err != nil {
		return nil, fmt.Errorf("parse records: %w", err)
	}
	out := make([]Conversation, 0, len(raw))
	for _, r := range raw {
		ts := r.Time
		if ts == 0 {
			ts = r.Timestamp
		}
		answer := r.Answer
		if answer == "" && len(r.Answers) > 0 {
			answer = r.Answers[0].TTS.Text
		}
		out = append(out, Conversation{Query: strings.TrimSpace(r.Query), Answer: answer, Timestamp: ts, DID: r.DID})
	}
	return out, nil
}
