package voice

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Song is the minimal track shape the takeover flow needs from a search.
type Song struct {
	ID       string
	Title    string
	Artist   string
	Album    string
	Duration float64
}

// MusicSource resolves a spoken keyword to a streamable URL from the user's
// own library. Kept as an interface so the poller/takeover can be unit-tested
// without a live MusicFree server.
type MusicSource interface {
	Search(ctx context.Context, keyword string, limit int) ([]Song, error)
	StreamURL(songID string) string
}

// HTTPMusicSource talks to MusicFree's Subsonic-compatible REST API using a
// per-user API key configured in the plugin. The key determines which user's
// library is searched and which user's stream URL is minted.
type HTTPMusicSource struct {
	baseURL    string // e.g. http://127.0.0.1:14533/rest
	apiKey     string
	httpClient *http.Client
}

// NewHTTPMusicSource builds a source. baseURL may be the external URL with or
// without the /rest suffix; apiKey is stored in the plugin config.
func NewHTTPMusicSource(externalURL, apiKey string) *HTTPMusicSource {
	base := strings.TrimRight(strings.TrimSpace(externalURL), "/")
	if !strings.HasSuffix(base, "/rest") {
		base += "/rest"
	}
	return &HTTPMusicSource{
		baseURL:    base,
		apiKey:     strings.TrimSpace(apiKey),
		httpClient: &http.Client{Timeout: 10 * time.Second},
	}
}

// Search performs GET /rest/search2 and returns the song hits. Authentication
// uses the X-API-Key header (the plugin is an HTTP client and can set headers).
func (s *HTTPMusicSource) Search(ctx context.Context, keyword string, limit int) ([]Song, error) {
	if s.apiKey == "" {
		return nil, fmt.Errorf("apiKey not configured for voice search")
	}
	if limit <= 0 {
		limit = 5
	}
	q := url.Values{}
	q.Set("query", keyword)
	q.Set("songCount", fmt.Sprintf("%d", limit))
	q.Set("artistCount", "0")
	q.Set("albumCount", "0")
	q.Set("f", "json")
	q.Set("v", "1.16.1")
	q.Set("c", "deviceplugin-voice")

	endpoint := s.baseURL + "/search2?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-API-Key", s.apiKey)
	req.Header.Set("Accept", "application/json")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("search http %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var envelope struct {
		SubsonicResponse struct {
			Status string `json:"status"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
			SearchResult2 struct {
				Song []struct {
					ID       string  `json:"id"`
					Title    string  `json:"title"`
					Artist   string  `json:"artist"`
					Album    string  `json:"album"`
					Duration float64 `json:"duration"`
				} `json:"song"`
			} `json:"searchResult2"`
		} `json:"subsonic-response"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("parse search response: %w", err)
	}
	sr := envelope.SubsonicResponse
	if sr.Status == "failed" {
		if sr.Error != nil {
			return nil, fmt.Errorf("search failed: code=%d %s", sr.Error.Code, sr.Error.Message)
		}
		return nil, fmt.Errorf("search failed")
	}
	out := make([]Song, 0, len(sr.SearchResult2.Song))
	for _, it := range sr.SearchResult2.Song {
		if it.ID == "" {
			continue
		}
		out = append(out, Song{ID: it.ID, Title: it.Title, Artist: it.Artist, Album: it.Album, Duration: it.Duration})
	}
	return out, nil
}

// StreamURL builds a URL the speaker can GET directly. Two constraints shape
// the format:
//
//  1. Speakers cannot set headers, so the api key must travel in the URL.
//  2. XiaoAI speakers rewrite every '&' in a pushed URL to '+', so a
//     multi-parameter query string arrives as "id=...+apiKey=..." and the
//     server answers "Song not found" (232 bytes of JSON). That is the "plays
//     ~10 seconds then 播放失败" symptom. Path segments are passed through
//     verbatim, so the key and id go into the path instead of the query.
func (s *HTTPMusicSource) StreamURL(songID string) string {
	return s.baseURL + "/device-stream/" + url.PathEscape(s.apiKey) + "/" + url.PathEscape(songID) + ".mp3"
}
