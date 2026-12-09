package voice

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHTTPMusicSource_Search(t *testing.T) {
	var gotKey, gotPath, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("X-API-Key")
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		_, _ = w.Write([]byte(`{"subsonic-response":{"status":"ok","searchResult2":{"song":[
			{"id":"s1","title":"晴天","artist":"周杰伦","album":"叶惠美","duration":269},
			{"id":"s2","title":"晴天(Instrumental)","artist":"周杰伦"},
			{"title":"no id"}
		]}}}`))
	}))
	defer srv.Close()

	src := NewHTTPMusicSource(srv.URL, "user-secret-key")
	songs, err := src.Search(context.Background(), "晴天", 5)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if gotKey != "user-secret-key" {
		t.Errorf("X-API-Key = %q", gotKey)
	}
	if gotPath != "/rest/search2" {
		t.Errorf("path = %q, want /rest/search2", gotPath)
	}
	if !strings.Contains(gotQuery, "query=") {
		t.Errorf("query missing keyword: %s", gotQuery)
	}
	if len(songs) != 2 {
		t.Fatalf("got %d songs, want 2 (one skipped for no id)", len(songs))
	}
	if songs[0].ID != "s1" || songs[0].Title != "晴天" || songs[0].Duration != 269 {
		t.Errorf("song[0] = %+v", songs[0])
	}
}

func TestHTTPMusicSource_SearchError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"subsonic-response":{"status":"failed","error":{"code":40,"message":"bad key"}}}`))
	}))
	defer srv.Close()
	src := NewHTTPMusicSource(srv.URL, "bad")
	if _, err := src.Search(context.Background(), "x", 5); err == nil {
		t.Fatal("expected error for failed status")
	}
}

func TestHTTPMusicSource_NoAPIKey(t *testing.T) {
	src := NewHTTPMusicSource("http://example.com", "")
	if _, err := src.Search(context.Background(), "x", 5); err == nil {
		t.Fatal("expected error when apiKey empty")
	}
}

func TestHTTPMusicSource_StreamURL(t *testing.T) {
	src := NewHTTPMusicSource("http://host:14533/", "my-key")
	u := src.StreamURL("song-42")
	// XiaoAI speakers rewrite '&' to '+', so the URL must not carry a query
	// string at all — everything lives in the path.
	if strings.Contains(u, "?") || strings.Contains(u, "&") {
		t.Fatalf("stream URL must not contain a query string: %q", u)
	}
	for _, want := range []string{"/rest/device-stream/my-key/song-42.mp3"} {
		if !strings.Contains(u, want) {
			t.Errorf("stream URL %q missing %q", u, want)
		}
	}
	if got, want := u, "http://host:14533/rest/device-stream/my-key/song-42.mp3"; got != want {
		t.Fatalf("stream URL = %q, want %q", got, want)
	}
}
