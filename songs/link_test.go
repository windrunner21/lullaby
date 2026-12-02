package songs

import "testing"

func TestYouTubeID(t *testing.T) {
	tests := []struct {
		link string
		want string // empty when it isn't a YouTube video link
	}{
		{"https://www.youtube.com/watch?v=LDY_XyxBu8A", "LDY_XyxBu8A"},
		{"https://www.youtube.com/watch?v=LDY_XyxBu8A&list=RDLDY_XyxBu8A&t=42s", "LDY_XyxBu8A"},
		{"https://m.youtube.com/watch?v=LDY_XyxBu8A", "LDY_XyxBu8A"},
		{"https://music.youtube.com/watch?v=ZqSlV5LmrTg&si=abc", "ZqSlV5LmrTg"},
		{"https://youtu.be/LDY_XyxBu8A?si=abc", "LDY_XyxBu8A"},
		{"https://www.youtube.com/shorts/LDY_XyxBu8A", "LDY_XyxBu8A"},
		{"https://www.youtube.com/live/LDY_XyxBu8A?feature=share", "LDY_XyxBu8A"},
		{"https://www.youtube-nocookie.com/embed/LDY_XyxBu8A", "LDY_XyxBu8A"},
		{"youtu.be/LDY_XyxBu8A", "LDY_XyxBu8A"},
		{"  https://YouTube.com/watch?v=LDY_XyxBu8A  ", "LDY_XyxBu8A"},

		{"https://www.youtube.com/playlist?list=PL123", ""},
		{"https://www.youtube.com/@SZA", ""},
		{"https://www.youtube.com/watch?v=short", ""},
		{"https://www.youtube.com/watch?v=LDY_XyxBu8A%22", ""},
		{"https://www.youtube.com/watch/extra?v=LDY_XyxBu8A", ""},
		{"https://www.youtube.com/watch?v=LDY_XyxBu8A#t=10", "LDY_XyxBu8A"},
		{"https://www.youtube.com:443/watch?v=LDY_XyxBu8A", "LDY_XyxBu8A"},
		{"https://[::1]/watch?v=LDY_XyxBu8A", ""},
		{"https://notyoutube.com/watch?v=LDY_XyxBu8A", ""},
		{"https://soundcloud.com/sza/snooze", ""},
		{"sza snooze", ""},
		{"", ""},
	}
	for _, tt := range tests {
		got, ok := YouTubeID(tt.link)
		if got != tt.want || ok != (tt.want != "") {
			t.Errorf("YouTubeID(%q) = %q, %v; want %q", tt.link, got, ok, tt.want)
		}
	}
	if !IsYouTube("https://M.YouTube.com/playlist?list=PL1") || IsYouTube("youtube.com/watch?v=LDY_XyxBu8A") {
		t.Error("IsYouTube mismatch")
	}
	if !IsSoundCloud("https://on.soundcloud.com/abc") || IsSoundCloud("soundcloud.com/a/b") {
		t.Error("IsSoundCloud mismatch")
	}
}

func BenchmarkYouTubeID(b *testing.B) {
	b.Run("watch", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, ok := YouTubeID("https://www.youtube.com/watch?v=LDY_XyxBu8A&si=abc"); !ok {
				b.Fatal("missed")
			}
		}
	})
	b.Run("query", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, ok := YouTubeID("sza snooze"); ok {
				b.Fatal("matched")
			}
		}
	})
}
