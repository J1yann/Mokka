package player

import (
	"context"
	"encoding/binary"
	"fmt"
	"os/exec"
	"testing"
	"time"

	"github.com/disgoorg/disgo/voice"
)

func TestCrossfadeMixAndQueueChange(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprint("replace=", replace), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			a := track{id: "next", requestID: "first"}
			source := makePCMSource(50, 1000)
			incoming := &preparedAudio{track: a, source: source, media: media{DurationSeconds: 2}, cancel: func() {}}
			tr := &transition{next: &preparation{track: a, audio: incoming, cancel: func() {}}}
			p := &Player{fade: 1, queue: []track{a}}
			r := &transitionReader{ctx: ctx, lifetime: ctx, player: p, transition: tr, source: makePCMSource(50, -1000), remaining: time.Second}
			for i := 1; i <= 50; i++ {
				if replace && i == 26 {
					p.queue = nil
				}
				if err := r.readFrame(); err != nil {
					t.Fatal(err)
				}
				want := -1000 + 40*i
				if replace && i >= 26 {
					want = -1000
				}
				if got := int(int16(binary.LittleEndian.Uint16(r.frame[len(r.frame)-2:]))); got != want {
					t.Fatalf("frame %d: sample %d, want %d", i, got, want)
				}
			}
			wantOffset := time.Second
			if replace {
				wantOffset /= 2
			}
			if incoming.offset != wantOffset {
				t.Fatalf("mixed %s, want %s", incoming.offset, wantOffset)
			}
		})
	}
}

func makePCMSource(frames int, sample int16) *pcmSource {
	source := &pcmSource{frames: make(chan pcmFrame, frames), cancel: func() {}}
	var frame pcmFrame
	for i := 0; i < len(frame); i += 2 {
		binary.LittleEndian.PutUint16(frame[i:], uint16(sample))
	}
	for range frames {
		source.frames <- frame
	}
	close(source.frames)
	return source
}

type timedVoiceUDP struct {
	voice.UDPConn
	writes []time.Time
}

func (u *timedVoiceUDP) Write(frame []byte) (int, error) {
	u.writes = append(u.writes, time.Now())
	return len(frame), nil
}

func TestPreparedAudioHandoff(t *testing.T) {
	if err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "anullsrc", "-t", "0.02",
		"-af", "azmq", "-c:a", "libopus", "-f", "null", "-").Run(); err != nil {
		t.Skip("FFmpeg with azmq and libopus required")
	}
	for _, tc := range []struct {
		fade   int
		length string
	}{{0, "1"}, {1, "1"}, {1, "0.6"}} {
		fade := tc.fade
		t.Run(fmt.Sprintf("fade=%d/actual=%s", fade, tc.length), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
			defer cancel()
			nextCtx, cancelNext := context.WithCancel(ctx)
			a := track{id: "queued"}
			next := &preparedAudio{ctx: nextCtx, cancel: cancelNext, track: a,
				media: media{DurationSeconds: 2}, source: makePCMSource(100, 2000)}
			defer next.close()
			var clock time.Time
			tr := &transition{clock: &clock, next: &preparation{track: a, audio: next, cancel: cancelNext}}
			p := &Player{fade: fade, queue: []track{a}, opusBitrate: 96, volume: 100}
			udp := &timedVoiceUDP{}
			conn := testVoiceConn{udp: udp}
			outgoing := &preparedAudio{}
			source := decodeAudio(ctx, []string{"-nostdin", "-loglevel", "error", "-f", "lavfi",
				"-i", "sine=frequency=440:sample_rate=48000", "-t", tc.length, "-ac", "2"}, 16)
			defer source.cancel()
			first := &transitionReader{lifetime: ctx, player: p, transition: tr, remaining: time.Second, source: source}
			if _, err := playAudio(ctx, conn, outgoing, first, 0, time.Second, 96, 100, nil, nil); err != nil {
				t.Fatal(err)
			}
			if next.encoder == nil || next.offset != time.Duration(fade)*time.Second {
				t.Fatalf("next track not primed correctly: encoder=%t, offset=%s", next.encoder != nil, next.offset)
			}
			boundary := len(udp.writes)
			p.queue = nil
			second := &transitionReader{lifetime: ctx, player: p, transition: &transition{clock: &clock},
				source: next.source, remaining: next.media.duration() - next.offset - next.warmed}
			played, err := playAudio(ctx, conn, next, second, next.offset, next.media.duration(), 96, 100, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := played + next.offset; got < 2*time.Second || got > 2*time.Second+opusFrameDuration {
				t.Fatalf("next song duration including the overlap: %s", got)
			}
			gap := udp.writes[boundary].Sub(udp.writes[boundary-1])
			t.Logf("packet spacing at the handoff: %s", gap)
			if gap > 80*time.Millisecond {
				t.Fatalf("handoff took %s", gap)
			}
		})
	}
}

func TestCrossfadeNeedsACompleteBuffer(t *testing.T) {
	ctx := context.Background()
	a := track{id: "next"}
	next := &preparedAudio{track: a, source: makePCMSource(49, 1000), media: media{DurationSeconds: 2}}
	tr := &transition{next: &preparation{track: a, audio: next}}
	p := &Player{fade: 1, queue: []track{a}}
	r := &transitionReader{ctx: ctx, lifetime: ctx, player: p, transition: tr, remaining: time.Second, source: makePCMSource(50, -1000)}
	for range 50 {
		if err := r.readFrame(); err != nil {
			t.Fatal(err)
		}
		if int16(binary.LittleEndian.Uint16(r.frame[:])) != -1000 || next.offset != 0 {
			t.Fatal("an incomplete buffer interrupted the outgoing track")
		}
	}
}

func TestTenSecondCrossfadeDoesNotOverflow(t *testing.T) {
	var a, b pcmFrame
	binary.LittleEndian.PutUint16(a[len(a)-2:], 32767)
	binary.LittleEndian.PutUint16(b[len(b)-2:], 32767)
	mixPCM(&a, &b, int(fadeFrames/2), int(fadeFrames))
	if got := binary.LittleEndian.Uint16(a[len(a)-2:]); got != 32767 {
		t.Fatalf("mixing two loud frames overflowed: %d", got)
	}
}
