package player

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestLyricTrackFromYouTubeTitle(t *testing.T) {
	title, artist := lyricTrack("juan karlos - Shot Puno (Official Music Video)", "JuanKarlosLabajoVEVO")
	if title != "Shot Puno" || artist != "juan karlos" {
		t.Fatalf("got %q by %q", title, artist)
	}
	title, artist = lyricTrack("One More Time (Official Video)", "Daft Punk - Topic")
	if title != "One More Time" || artist != "Daft Punk" {
		t.Fatalf("got %q by %q", title, artist)
	}
}

func TestResolveAudioRetriesNoStreamOnce(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "extractor")
	script := `#!/bin/sh
printf '%s\n' "$1" >> "$0.attempts"
if [ "$2:$1" = "first:resolve-visionos" ] || [ "$2:$1" = "recover:resolve" ]; then
    printf '{"url":"https://example.googlevideo.com/audio"}\n'
    exit 0
fi
printf 'Error: "No playable stream found"\n' >&2
exit 1
`
	p := &Player{extractor: binary}
	for _, id := range []string{"first", "recover", "missing"} {
		if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(binary+".attempts", nil, 0o600); err != nil {
			t.Fatal(err)
		}
		result, err := p.resolveAudio(context.Background(), id)
		if id != "missing" && (err != nil || result.URL == "") {
			t.Fatalf("%s did not resolve: %v", id, err)
		}
		if id == "missing" && !errors.Is(err, errNoPlayableStream) {
			t.Fatalf("expected no playable stream, got %v", err)
		}
		attempts, err := os.ReadFile(binary + ".attempts")
		expected := "resolve-visionos\n"
		if id != "first" {
			expected += "resolve\n"
		}
		if err != nil || string(attempts) != expected {
			t.Fatalf("expected %q, got %q: %v", expected, attempts, err)
		}
	}
}
