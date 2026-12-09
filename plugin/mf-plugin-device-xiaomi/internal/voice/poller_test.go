package voice

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"
)

func TestParseConversations_AllShapes(t *testing.T) {
	cases := []string{
		// data as JSON string (real Xiaomi response)
		`{"code":0,"data":"{\"records\":[{\"query\":\"播放歌曲晴天\",\"time\":1700000000000,\"did\":\"did1\",\"answers\":[{\"tts\":{\"text\":\"好的\"}}]}]}"}`,
		// data as object with records
		`{"code":0,"data":{"records":[{"query":"播放歌曲晴天","time":1700000000000,"did":"did1"}]}}`,
		// raw records array (what do() returns after unwrapping the string)
		`[{"query":"播放歌曲晴天","timestamp":1700000000000,"did":"did1"}]`,
		// what XiaomiClient.do returns: the `data` payload ALREADY unwrapped from
		// {code,data} into a bare JSON string containing bitSet + records. This is
		// the real live shape, and must NOT be mistaken for a single record.
		`"{\"bitSet\":[0,1,1],\"records\":[{\"query\":\"播放歌曲晴天\",\"time\":1700000000000,\"did\":\"did1\",\"bitSet\":[0,1]}],\"nextEndTime\":0}"`,
	}
	for i, body := range cases {
		got, err := ParseConversations([]byte(body))
		if err != nil {
			t.Errorf("case %d: parse error: %v", i, err)
			continue
		}
		if len(got) != 1 {
			t.Fatalf("case %d: got %d records, want 1", i, len(got))
		}
		if got[0].Query != "播放歌曲晴天" {
			t.Errorf("case %d: query = %q", i, got[0].Query)
		}
		if got[0].Timestamp != 1700000000000 {
			t.Errorf("case %d: timestamp = %d", i, got[0].Timestamp)
		}
	}
	if got, _ := ParseConversations([]byte(`{"code":0,"data":"{\"records\":[]}"}`)); len(got) != 0 {
		t.Fatalf("empty records: got %d", len(got))
	}
}

// TestParseConversations_RecordsAsObject guards the live bug where Xiaomi
// returned `records` as a single object instead of an array, producing
// "json: cannot unmarshal object into Go value of type []struct ..." and
// silently breaking voice recognition.
func TestParseConversations_RecordsAsObject(t *testing.T) {
	cases := map[string]string{
		"data string, records object": `{"code":0,"data":"{\"records\":{\"query\":\"播放笑看风云\",\"time\":1700000000000,\"did\":\"did1\"}}"}`,
		"data object, records object": `{"code":0,"data":{"records":{"query":"播放笑看风云","timestamp":1700000000000,"did":"did1"}}}`,
		"raw records object":          `{"query":"播放笑看风云","time":1700000000000,"did":"did1"}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := ParseConversations([]byte(body))
			if err != nil {
				t.Fatalf("parse error: %v", err)
			}
			if len(got) != 1 || got[0].Query != "播放笑看风云" || got[0].Timestamp != 1700000000000 {
				t.Fatalf("got %+v", got)
			}
		})
	}
	// Empty object must be treated as no records, not a bogus empty entry.
	for _, body := range []string{
		`{"code":0,"data":"{\"records\":{}}"}`,
		`{"code":0,"data":{"records":{}}}`,
	} {
		got, err := ParseConversations([]byte(body))
		if err != nil {
			t.Fatalf("empty object parse error: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("empty records object: got %d entries", len(got))
		}
	}
}

// fakeFetcher returns a scripted list of conversation batches per call.
type fakeFetcher struct {
	mu      sync.Mutex
	batches [][]Conversation
	idx     int
}

func (f *fakeFetcher) FetchConversations(ctx context.Context, externalID, hardware string) ([]Conversation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.idx >= len(f.batches) {
		return nil, nil
	}
	b := f.batches[f.idx]
	f.idx++
	return b, nil
}

type fakeSink struct {
	mu       sync.Mutex
	commands []Action
}

func (s *fakeSink) OnCommand(ctx context.Context, externalID string, action Action) {
	s.mu.Lock()
	s.commands = append(s.commands, action)
	s.mu.Unlock()
}

func (s *fakeSink) snapshot() []Action {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Action(nil), s.commands...)
}

func TestPoller_WatermarkSkipsHistoryAndDedup(t *testing.T) {
	now := time.Now().UnixMilli()
	fetcher := &fakeFetcher{batches: [][]Conversation{
		// first read: establishes watermark, must NOT dispatch
		{{Query: "播放歌曲历史歌", Timestamp: now - 10000, DID: "d1"}},
		// second read: one new command + one old (below watermark)
		{
			{Query: "播放歌曲晴天", Timestamp: now, DID: "d1"},
			{Query: "播放歌曲历史歌", Timestamp: now - 10000, DID: "d1"},
		},
		// third read: same new command again (dedup)
		{{Query: "播放歌曲晴天", Timestamp: now, DID: "d1"}},
	}}
	sink := &fakeSink{}
	p := NewPoller(fetcher, sink, nil, PollerConfig{Interval: time.Hour, Tolerance: 120 * time.Second})
	p.AddDevice("spk1", "LX05")
	p.SetLogger(func(string, ...any) {})

	// Drive pollOne directly (deterministic, no goroutine timing).
	p.pollOne(context.Background(), "spk1")
	if got := sink.snapshot(); len(got) != 0 {
		t.Fatalf("first read dispatched %d commands, want 0", len(got))
	}
	p.pollOne(context.Background(), "spk1")
	if got := sink.snapshot(); len(got) != 1 || got[0].Keyword != "晴天" {
		t.Fatalf("second read commands = %+v", got)
	}
	p.pollOne(context.Background(), "spk1")
	if got := sink.snapshot(); !reflect.DeepEqual(got, []Action{{Type: ActionPlay, Keyword: "晴天", Raw: "播放歌曲晴天"}}) {
		t.Fatalf("third read should dedup, got %+v", got)
	}
}

func TestPoller_DropsStaleCommands(t *testing.T) {
	now := time.Now().UnixMilli()
	fetcher := &fakeFetcher{batches: [][]Conversation{
		{{Query: "hi", Timestamp: now, DID: "d1"}},                // watermark
		{{Query: "播放歌曲很早以前", Timestamp: now - 300000, DID: "d1"}}, // 5 min old
	}}
	sink := &fakeSink{}
	p := NewPoller(fetcher, sink, nil, PollerConfig{Interval: time.Hour, Tolerance: 120 * time.Second})
	p.AddDevice("spk1", "LX05")
	p.SetLogger(func(string, ...any) {})
	p.pollOne(context.Background(), "spk1")
	p.pollOne(context.Background(), "spk1")
	if got := sink.snapshot(); len(got) != 0 {
		t.Fatalf("stale command was dispatched: %+v", got)
	}
}

// TestParseConversations_NoZeroTimestamp guards the watermark-poisoning bug:
// if the outer {bitSet,records,...} container is mistaken for a single record,
// parsing yields a bogus entry with time=0 which stalls the poller forever.
func TestParseConversations_NoZeroTimestamp(t *testing.T) {
	cases := map[string]string{
		"bare data string (live shape)": `"{\"bitSet\":[0,1,1],\"records\":[{\"query\":\"播放笑看风云\",\"time\":1700000000000,\"did\":\"did1\"}],\"nextEndTime\":0}"`,
		"full envelope":                 `{"code":0,"message":"Success","data":"{\"bitSet\":[0,1,1],\"records\":[{\"query\":\"播放笑看风云\",\"time\":1700000000000,\"did\":\"did1\"}],\"nextEndTime\":0}"}`,
		"object data with container":    `{"code":0,"data":{"bitSet":[0,1],"records":[{"query":"播放笑看风云","time":1700000000000,"did":"did1"}]}}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := ParseConversations([]byte(body))
			if err != nil {
				t.Fatalf("parse error: %v", err)
			}
			if len(got) != 1 {
				t.Fatalf("got %d records, want 1: %+v", len(got), got)
			}
			if got[0].Timestamp != 1700000000000 {
				t.Fatalf("timestamp = %d, want 1700000000000 (watermark would be poisoned)", got[0].Timestamp)
			}
			if got[0].Query != "播放笑看风云" {
				t.Fatalf("query = %q", got[0].Query)
			}
		})
	}
}
