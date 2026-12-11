package player

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os/exec"
	"strings"
	"time"
)

const maxAlternateUploads = 8

var alternateSlots = make(chan struct{}, 4)

func sameRecording(reference media, candidate media) bool {
	duration := reference.duration()
	otherDuration := candidate.duration()
	if duration <= 0 || otherDuration <= 0 || otherDuration < duration-10*time.Second || otherDuration > duration+10*time.Second {
		return false
	}
	title, artist := lyricTrack(reference.Title, reference.Artist)
	otherTitle, otherArtist := lyricTrack(candidate.Title, candidate.Artist)
	equal := func(a, b string) bool {
		return strings.EqualFold(strings.Join(strings.Fields(a), " "), strings.Join(strings.Fields(b), " "))
	}
	return title != "" && artist != "" &&
		((equal(title, otherTitle) && equal(artist, otherArtist)) ||
			(equal(title, otherArtist) && equal(artist, otherTitle)))
}

func (p *Player) resolveTrackAudio(ctx context.Context, t track, chosenID string) (media, string, error) {
	if chosenID != "" {
		result, err := p.resolveAudio(ctx, chosenID)
		return result, chosenID, err
	}
	result, err := p.resolveAudio(ctx, t.id)
	if !errors.Is(err, errNoPlayableStream) || t.query == "" || youtubeID(t.query) != "" || t.duration() <= 0 || ctx.Err() != nil {
		return result, t.id, err
	}
	alternate, id := p.findAlternate(ctx, t)
	if id == "" {
		return result, t.id, err
	}
	return alternate, id, nil
}

func (p *Player) findAlternate(ctx context.Context, t track) (media, string) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	title, artist := lyricTrack(t.Title, t.Artist)
	queries := []string{artist + " " + title, artist + " " + title + " official audio", artist + " " + title + " lyrics"}
	searches := make(chan []media, len(queries))
	for _, query := range queries {
		go func() {
			select {
			case alternateSlots <- struct{}{}:
				defer func() { <-alternateSlots }()
			case <-ctx.Done():
				searches <- nil
				return
			}
			var candidates []media
			data, err := extractOutput(ctx, p.extractor, p.mediaProxy, "alternates", query)
			if err == nil && json.Unmarshal(data, &candidates) != nil {
				candidates = nil
			}
			searches <- candidates
		}()
	}

	type match struct {
		media
		id string
	}
	results := make(chan match, maxAlternateUploads)
	seen := map[string]bool{t.id: true}
	attempts, pending := 0, 0
	start := func(id string) {
		attempts++
		pending++
		go func() {
			outcome := match{}
			defer func() { results <- outcome }()
			select {
			case alternateSlots <- struct{}{}:
				defer func() { <-alternateSlots }()
			case <-ctx.Done():
				return
			}
			stream, err := extract(ctx, p.extractor, p.mediaProxy, "resolve", id)
			if err != nil || !sameRecording(t.media, stream) {
				return
			}
			args, err := decoderArgs(stream.URL, p.mediaProxy, 0)
			if err != nil {
				return
			}
			args = append(args, "-t", "0.25", "-f", "s16le", "pipe:1")
			pcm, err := exec.CommandContext(ctx, "ffmpeg", args...).Output()
			if err == nil && len(pcm) >= pcmFrameBytes {
				outcome = match{media: stream, id: id}
			}
		}()
	}
	searchesLeft := len(queries)
	defer func() {
		slog.Info("checked alternate uploads", "video", t.id, "candidates", attempts, "remaining_checks", pending)
	}()
	for searchesLeft > 0 || pending > 0 {
		select {
		case <-ctx.Done():
			return media{}, ""
		case candidates := <-searches:
			searchesLeft--
			for _, candidate := range candidates {
				if attempts == maxAlternateUploads {
					break
				}
				id := youtubeID(candidate.URL)
				if id == "" || seen[id] || !sameRecording(t.media, candidate) {
					continue
				}
				seen[id] = true
				start(id)
			}
		case result := <-results:
			pending--
			if result.id != "" {
				slog.Info("selected alternate upload", "video", t.id, "alternate", result.id)
				return result.media, result.id
			}
		}
	}
	return media{}, ""
}
