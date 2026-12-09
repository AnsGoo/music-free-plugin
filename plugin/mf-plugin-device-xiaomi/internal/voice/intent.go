// Package voice implements optional voice-triggered playback for the Xiaomi
// speaker plugin. It polls XiaoAI's cloud conversation history, recognizes
// play/control phrases, and takes over playback with a track from the user's
// MusicFree library.
//
// The design mirrors xiaomusic / trackferry: the speech recognition itself
// stays in Xiaomi's cloud; we only read its result (the user's spoken query)
// and claim the phrases addressed to our library.
package voice

import (
	"regexp"
	"strings"
	"unicode"
)

// Action is a parsed voice command.
type Action struct {
	Type    ActionType
	Keyword string // extracted song name / artist name, normalized
	Raw     string // original spoken text
}

type ActionType string

const (
	ActionPlay     ActionType = "play"
	ActionNext     ActionType = "next"
	ActionPrev     ActionType = "prev"
	ActionStop     ActionType = "stop"
	ActionFavorite ActionType = "favorite"
)

// CommandWords is the configurable phrase table. Keys are Chinese phrases,
// values map to an action type. An empty value means "ignore this phrase".
type CommandWords map[string]ActionType

// DefaultCommandWords is the first-release phrase set. Order matters: longer
// and more specific phrases are matched first by the parser.
func DefaultCommandWords() CommandWords {
	return CommandWords{
		"播放歌曲": ActionPlay,
		"播放音乐": ActionPlay,
		"放一首":  ActionPlay,
		"来一首":  ActionPlay,
		"播放":   ActionPlay,
		"下一首":  ActionNext,
		"切歌":   ActionNext,
		"上一首":  ActionPrev,
		"暂停":   ActionStop,
		"停止播放": ActionStop,
		"收藏这首": ActionFavorite,
	}
}

// parser compiles the phrase table into regexes. More specific phrases
// (play song/music/放一首) are tried before the generic "播放" so the latter
// doesn't swallow the keyword.
type parser struct {
	// playLeaders are ordered prefixes that introduce a song name.
	playLeaders []string
	words       CommandWords
}

func newParser(words CommandWords) *parser {
	if len(words) == 0 {
		words = DefaultCommandWords()
	}
	p := &parser{words: words}
	for _, w := range []string{"播放歌曲", "播放音乐", "放一首", "来一首", "播放"} {
		if _, ok := words[w]; ok {
			p.playLeaders = append(p.playLeaders, w)
		}
	}
	if len(p.playLeaders) == 0 {
		for w, a := range words {
			if a == ActionPlay {
				p.playLeaders = append(p.playLeaders, w)
			}
		}
	}
	return p
}

// Parse recognizes a command from a spoken query. Returns ok=false for
// unrelated conversation. Control phrases without a keyword (next/prev/stop)
// are returned with an empty Keyword.
func (p *parser) Parse(raw string) (Action, bool) {
	q := normalizeSpoken(raw)
	if q == "" {
		return Action{}, false
	}

	// "播放周杰伦的歌" -> artist play.
	if m := artistPlayRE.FindStringSubmatch(q); len(m) == 2 {
		kw := strings.TrimSpace(m[1])
		if kw != "" {
			return Action{Type: ActionPlay, Keyword: normalizeKeyword(kw), Raw: raw}, true
		}
	}

	// Song-name play phrases, longest leader first.
	for _, leader := range p.playLeaders {
		idx := strings.Index(q, leader)
		if idx < 0 {
			continue
		}
		kw := strings.TrimSpace(q[idx+len(leader):])
		// Drop common filler/count words that XiaoAI inserts.
		kw = trimFillers(kw)
		if kw == "" {
			continue
		}
		return Action{Type: ActionPlay, Keyword: normalizeKeyword(kw), Raw: raw}, true
	}

	// Exact / contains control phrases.
	for phrase, typ := range p.words {
		if typ == ActionPlay || typ == "" {
			continue
		}
		if strings.Contains(q, phrase) {
			return Action{Type: typ, Raw: raw}, true
		}
	}
	return Action{}, false
}

var (
	artistPlayRE = regexp.MustCompile(`^播放(.{1,20})的歌$`)
)

// trimFillers removes leading count/filler words from a song query, e.g.
// "一首晴天" -> "晴天", "一下晴天" -> "晴天".
func trimFillers(s string) string {
	for {
		trimmed := false
		for _, f := range []string{"一首", "一下", "一遍", "个", "那首", "这首"} {
			if strings.HasPrefix(s, f) {
				s = strings.TrimSpace(strings.TrimPrefix(s, f))
				trimmed = true
				break
			}
		}
		if !trimmed {
			break
		}
	}
	return s
}

// normalizeSpoken trims whitespace and common punctuation but keeps Chinese
// characters and letters intact.
func normalizeSpoken(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case r == '。' || r == '!' || r == '！' || r == '~' || r == '～':
			return -1
		default:
			return r
		}
	}, s))
}

// normalizeKeyword canonicalizes a song/artist name for search: lowercased,
// whitespace collapsed, surrounding quotes/brackets removed. Traditional→
// simplified conversion is left to the search backend (SQLite FTS / LX).
func normalizeKeyword(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.Trim(s, `"'“”‘’《》【】[]()（）`)
	return strings.Join(strings.Fields(s), " ")
}
