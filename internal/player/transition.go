package player

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"time"
)

const (
	pcmFrameBytes = 48000 * 2 * 2 / 50
	prefetchLead  = 30 * time.Second
	fadeFrames    = 10 * time.Second / opusFrameDuration
)

type pcmFrame [pcmFrameBytes]byte

type pcmSource struct {
	frames chan pcmFrame
	cancel context.CancelFunc
	err    error // Read after frames closes.
}

func decodeAudio(ctx context.Context, args []string, buffer int) *pcmSource {
	ctx, cancel := context.WithCancel(ctx)
	source := &pcmSource{frames: make(chan pcmFrame, buffer), cancel: cancel}
	go func() {
		defer close(source.frames)
		cmd := exec.CommandContext(ctx, "ffmpeg", append(args, "-f", "s16le", "pipe:1")...)
		var diagnostics ffmpegDiagnostics
		cmd.Stderr = &diagnostics
		pipe, err := cmd.StdoutPipe()
		if err != nil {
			source.err = err
			return
		}
		if err := cmd.Start(); err != nil {
			source.err = err
			return
		}
		for ctx.Err() == nil {
			var frame pcmFrame
			n, readErr := io.ReadFull(pipe, frame[:])
			if n != 0 {
				select {
				case source.frames <- frame:
				case <-ctx.Done():
				}
			}
			if readErr != nil {
				break
			}
		}
		if err := cmd.Wait(); err != nil {
			source.err = fmt.Errorf("FFmpeg decoder: %w", err)
			if category := diagnostics.category(); category != "" {
				source.err = errors.New(category)
			}
		}
	}()
	return source
}

type preparedAudio struct {
	sourceID string
	ctx      context.Context
	track    track
	media    media
	source   *pcmSource
	offset   time.Duration
	cancel   context.CancelFunc
	encoder  *opusEncoder
	gate     *warmInput
	volume   int
	prefix   *bytes.Reader
	warmed   time.Duration
}

func (a *preparedAudio) close() {
	a.cancel()
	if a.encoder != nil {
		a.encoder.close()
	}
}

type warmInput struct {
	ctx    context.Context
	prefix *bytes.Reader
	reader chan io.Reader
	active io.Reader
}

func (w *warmInput) Read(data []byte) (int, error) {
	if w.prefix.Len() != 0 {
		return w.prefix.Read(data)
	}
	if w.active == nil {
		select {
		case <-w.ctx.Done():
			return 0, w.ctx.Err()
		case w.active = <-w.reader:
		}
	}
	return w.active.Read(data)
}

type preparation struct {
	track
	ready  chan *preparedAudio
	cancel context.CancelFunc
	audio  *preparedAudio
}

type recommendationLookup struct {
	ready  chan []track
	cancel context.CancelFunc
}

// A transition belongs to the playback worker. The encoder's input goroutine
// borrows it until the encoder exits.
type transition struct {
	sourceID string
	lifetime context.Context
	clock    *time.Time
	incoming *preparedAudio
	next     *preparation
	lookup   *recommendationLookup
	picks    []track
	recent   []track
	lookedUp bool
}

func (tr *transition) discardNext() {
	if tr.next != nil {
		if tr.next.audio != nil {
			tr.next.audio.close()
		} else {
			tr.next.cancel()
		}
		tr.next = nil
	}
}

func (tr *transition) discardLookup() {
	if tr.lookup != nil {
		tr.lookup.cancel()
		tr.lookup = nil
	}
}

func (p *Player) nextCandidate(tr *transition) track {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case p.leaving:
	case p.repeat:
		return p.current
	case len(p.queue) > 0:
		return p.queue[0]
	case p.autoplay && len(tr.picks) > 0:
		return tr.picks[0]
	}
	return track{}
}

func (p *Player) prepareNext(ctx context.Context, tr *transition) {
	if tr.lookup != nil {
		select {
		case tr.picks = <-tr.lookup.ready:
			tr.lookedUp = true
			tr.discardLookup()
		default:
		}
	}
	next := p.nextCandidate(tr)
	if next.id == "" && tr.lookup == nil && !tr.lookedUp {
		p.mu.Lock()
		current := p.current
		autoplay := p.canAutoplay(false) && !p.leaving
		p.mu.Unlock()
		if autoplay {
			lookupCtx, cancel := context.WithCancel(ctx)
			task := &recommendationLookup{ready: make(chan []track, 1), cancel: cancel}
			tr.lookup = task
			go func() {
				picks, err := p.nextTracks(lookupCtx, current, tr.recent)
				if err != nil && lookupCtx.Err() == nil {
					slog.Warn("autoplay prefetch failed", "video", current.id, "error", err)
				}
				task.ready <- picks
			}()
		}
	}
	if tr.next != nil && sameRequest(tr.next.track, next) {
		if tr.next.audio == nil {
			select {
			case tr.next.audio = <-tr.next.ready:
			default:
			}
		}
		return
	}
	tr.discardNext()
	if next.id == "" {
		return
	}
	nextCtx, cancel := context.WithCancel(ctx)
	task := &preparation{track: next, ready: make(chan *preparedAudio, 1), cancel: cancel}
	tr.next = task
	go func() {
		result, sourceID, err := p.resolveTrackAudio(nextCtx, next, "")
		if err != nil {
			return
		}
		args, err := decoderArgs(result.URL, p.mediaProxy, 0)
		if err != nil {
			return
		}
		task.ready <- &preparedAudio{ctx: nextCtx, track: next, sourceID: sourceID, media: result, source: decodeAudio(nextCtx, args, int(fadeFrames)), cancel: cancel}
	}()
}

func sameRequest(a, b track) bool {
	return a.id == b.id && a.requestID == b.requestID
}

type transitionReader struct {
	ctx        context.Context
	lifetime   context.Context
	player     *Player
	transition *transition
	source     *pcmSource
	remaining  time.Duration
	pending    []byte
	prefix     *bytes.Reader
	frame      pcmFrame
	overlap    int
	mixed      int
}

func (r *transitionReader) Read(data []byte) (int, error) {
	if len(data) == 0 {
		return 0, nil
	}
	if r.prefix != nil && r.prefix.Len() > 0 {
		return r.prefix.Read(data)
	}
	if len(r.pending) == 0 {
		if err := r.readFrame(); err != nil {
			return 0, err
		}
		r.pending = r.frame[:]
	}
	n := copy(data, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

func (r *transitionReader) readFrame() error {
	if err := r.ctx.Err(); err != nil {
		return err
	}
	if r.overlap > 0 && r.mixed == r.overlap {
		r.primeNext()
		return io.EOF
	}
	outgoingEnded := false
	select {
	case <-r.ctx.Done():
		return r.ctx.Err()
	case frame, ok := <-r.source.frames:
		if !ok {
			if r.source.err != nil {
				return r.source.err
			}
			if r.mixed == 0 {
				r.primeNext()
				return io.EOF
			}
			// The decoded track can end before its metadata predicts. Finish
			// fading in the buffered song with silence on the outgoing side.
			outgoingEnded = true
		}
		r.frame = frame
	}

	tr := r.transition
	if r.overlap == 0 && r.remaining <= prefetchLead {
		// Opening near the end keeps a stalled prefetched HTTP connection short-lived.
		// With unknown duration, keep a buffer ready for the next track.
		r.player.prepareNext(r.lifetime, tr)
		r.player.mu.Lock()
		fade := time.Duration(r.player.fade) * time.Second
		r.player.mu.Unlock()
		// shortcut: fade timing uses media duration, use sample counts if stream metadata proves unreliable.
		if fade > 0 && r.remaining > 0 && r.remaining <= fade && r.remaining > fade-opusFrameDuration && tr.next != nil && tr.next.audio != nil {
			frames := int((r.remaining + opusFrameDuration - 1) / opusFrameDuration)
			next := tr.next.audio
			if next.encoder == nil && next.prefix == nil && len(next.source.frames) >= frames && next.media.duration() > time.Duration(frames)*opusFrameDuration {
				r.overlap = frames
			}
		}
		if fade == 0 && r.remaining > 0 && r.remaining <= 500*time.Millisecond {
			r.primeNext()
		}
	}
	if r.overlap > 0 && !sameRequest(tr.next.track, r.player.nextCandidate(tr)) {
		tr.discardNext()
		r.overlap, r.mixed = 0, 0
		if outgoingEnded {
			r.primeNext()
			return io.EOF
		}
	}
	if r.overlap > 0 {
		next := tr.next.audio
		incoming := <-next.source.frames
		r.mixed++
		mixPCM(&r.frame, &incoming, r.mixed, r.overlap)
		next.offset += opusFrameDuration
	}
	if r.remaining > 0 {
		r.remaining = max(0, r.remaining-opusFrameDuration)
	}
	return nil
}

// Start the next encoder while the current encoder still has packets to send.
func (r *transitionReader) primeNext() {
	tr := r.transition
	r.player.prepareNext(r.lifetime, tr)
	if tr.next == nil || tr.next.audio == nil {
		return
	}
	next := tr.next.audio
	const warmFrames = 8
	if next.encoder != nil || next.prefix != nil || len(next.source.frames) < warmFrames {
		return
	}
	prefix := make([]byte, 0, warmFrames*pcmFrameBytes)
	for range warmFrames {
		frame := <-next.source.frames
		prefix = append(prefix, frame[:]...)
	}
	r.player.mu.Lock()
	next.volume = r.player.volume
	r.player.mu.Unlock()
	// primeNext shares the lifetime of the prepared decoder, not the outgoing track.
	next.gate = &warmInput{ctx: next.ctx, prefix: bytes.NewReader(prefix), reader: make(chan io.Reader, 1)}
	encoder, err := startEncoder(next.ctx, next.gate, r.player.opusBitrate, next.volume)
	if err != nil {
		next.prefix = bytes.NewReader(prefix)
		return
	}
	next.encoder = encoder
	next.warmed = warmFrames * opusFrameDuration
}

func mixPCM(outgoing, incoming *pcmFrame, step, total int) {
	const samples = pcmFrameBytes / 4
	scale := total * samples
	for i := 0; i < len(outgoing); i += 2 {
		a := int(int16(binary.LittleEndian.Uint16(outgoing[i:])))
		b := int(int16(binary.LittleEndian.Uint16(incoming[i:])))
		weight := (step-1)*samples + i/4 + 1
		mixed := (int64(a)*int64(scale-weight) + int64(b)*int64(weight)) / int64(scale)
		binary.LittleEndian.PutUint16(outgoing[i:], uint16(int16(mixed)))
	}
}
