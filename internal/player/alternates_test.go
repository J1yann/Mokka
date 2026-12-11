package player

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestSameRecording(t *testing.T) {
	original := media{Title: "fitterkarma - Kalapastangan (Official Lyric Visualizer)", Artist: "fitterkarma", DurationSeconds: 276}
	for _, tc := range []struct {
		name      string
		candidate media
		want      bool
	}{
		{"matching lyric upload", media{Title: "Kalapastangan - fitterkarma (Lyrics)", Artist: "Lyrics channel", DurationSeconds: 275}, true},
		{"official audio", media{Title: "Kalapastangan", Artist: "fitterkarma - Topic", DurationSeconds: 276}, true},
		{"compilation", media{Title: "fitterkarma - Kalapastangan (Lyrics) | Best OPM Tagalog Love Songs", DurationSeconds: 276}, false},
		{"same metadata but album length", media{Title: "fitterkarma - Kalapastangan (Lyrics)", DurationSeconds: 900}, false},
		{"live recording", media{Title: "fitterkarma - Kalapastangan (Live)", DurationSeconds: 276}, false},
		{"short film", media{Title: "Kalapastangan - fitterkarma (Short Film)", DurationSeconds: 276}, false},
		{"different artist", media{Title: "Another Artist - Kalapastangan", Artist: "fitterkarma", DurationSeconds: 276}, false},
		{"unknown length", media{Title: "fitterkarma - Kalapastangan (Lyrics)"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sameRecording(original, tc.candidate); got != tc.want {
				t.Fatalf("sameRecording = %t; want %t", got, tc.want)
			}
		})
	}
}

func TestFindAlternateAcrossSearches(t *testing.T) {
	dir := t.TempDir()
	extractor := filepath.Join(dir, "extractor")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	script := `#!/bin/sh
case "$1:$2" in
  "alternates:Artist Song lyrics")
    printf '[{"url":"https://youtu.be/abcdefghijk","title":"Artist - Song (Lyrics)","duration_seconds":200}]' ;;
  alternates:*)
    printf '[{"url":"https://youtu.be/lmnopqrstuv","title":"Artist - Song | Best OPM Songs","duration_seconds":200}]' ;;
  "resolve:abcdefghijk")
    printf '{"url":"https://example.googlevideo.com/audio","title":"Artist - Song (Lyrics)","duration_seconds":200}' ;;
  *) exit 1 ;;
esac
`
	for file, content := range map[string]string{extractor: script, filepath.Join(dir, "ffmpeg"): "#!/bin/sh\nhead -c 3840 /dev/zero\n"} {
		if err := os.WriteFile(file, []byte(content), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	p := Player{extractor: extractor}
	original := track{id: "12345678901", media: media{Title: "Artist - Song", DurationSeconds: 200}}
	result, id := p.findAlternate(context.Background(), original)
	if id != "abcdefghijk" || result.URL == "" {
		t.Fatalf("alternate = %q, %v", id, result)
	}
}
