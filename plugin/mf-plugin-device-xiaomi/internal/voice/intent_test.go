package voice

import "testing"

func TestParse_PlayPhrases(t *testing.T) {
	p := newParser(nil)
	cases := []struct {
		raw     string
		typ     ActionType
		keyword string
	}{
		{"播放歌曲晴天", ActionPlay, "晴天"},
		{"播放音乐成都", ActionPlay, "成都"},
		{"放一首周杰伦的稻香", ActionPlay, "周杰伦的稻香"},
		{"来一首晴天", ActionPlay, "晴天"},
		{"播放晴天", ActionPlay, "晴天"},
		{"播放一首晴天", ActionPlay, "晴天"},
		{"播放周杰伦的歌", ActionPlay, "周杰伦"},
	}
	for _, c := range cases {
		a, ok := p.Parse(c.raw)
		if !ok {
			t.Errorf("Parse(%q) returned no action", c.raw)
			continue
		}
		if a.Type != c.typ {
			t.Errorf("Parse(%q).Type = %s, want %s", c.raw, a.Type, c.typ)
		}
		if a.Keyword != c.keyword {
			t.Errorf("Parse(%q).Keyword = %q, want %q", c.raw, a.Keyword, c.keyword)
		}
	}
}

func TestParse_ControlPhrases(t *testing.T) {
	p := newParser(nil)
	cases := []struct {
		raw string
		typ ActionType
	}{
		{"下一首", ActionNext},
		{"切歌", ActionNext},
		{"上一首", ActionPrev},
		{"暂停", ActionStop},
		{"停止播放", ActionStop},
		{"收藏这首", ActionFavorite},
	}
	for _, c := range cases {
		a, ok := p.Parse(c.raw)
		if !ok {
			t.Errorf("Parse(%q) returned no action", c.raw)
			continue
		}
		if a.Type != c.typ {
			t.Errorf("Parse(%q).Type = %s, want %s", c.raw, a.Type, c.typ)
		}
	}
}

func TestParse_IgnoresUnrelatedConversation(t *testing.T) {
	p := newParser(nil)
	for _, raw := range []string{
		"今天天气怎么样",
		"设一个早上七点的闹钟",
		"你好",
		"",
	} {
		if _, ok := p.Parse(raw); ok {
			t.Errorf("Parse(%q) should not match a command", raw)
		}
	}
}

func TestParse_CustomWords(t *testing.T) {
	p := newParser(CommandWords{"来点音乐": ActionPlay, "切": ActionNext})
	a, ok := p.Parse("来点音乐晴天")
	if !ok || a.Type != ActionPlay || a.Keyword != "晴天" {
		t.Fatalf("custom play phrase failed: action=%+v ok=%v", a, ok)
	}
	if a, ok := p.Parse("切"); !ok || a.Type != ActionNext {
		t.Fatalf("custom control phrase failed: action=%+v ok=%v", a, ok)
	}
}

func TestNormalizeKeyword(t *testing.T) {
	cases := map[string]string{
		"  《晴天》  ":      "晴天",
		"Hello   World": "hello world",
		"（晴天）":          "晴天",
	}
	for in, want := range cases {
		if got := normalizeKeyword(in); got != want {
			t.Errorf("normalizeKeyword(%q) = %q, want %q", in, got, want)
		}
	}
}
