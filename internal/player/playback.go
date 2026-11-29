package player

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/disgoorg/disgo/voice"
	"github.com/go-zeromq/zmq4"
)

const opusFrameDuration = 20 * time.Millisecond

type voiceWriteError struct{ error }

type daveWriter struct {
	ctx     context.Context
	conn    voice.Conn
	onStart func()
	sent    time.Duration
}

func (w *daveWriter) Write(frame []byte) (int, error) {
	if state, ok := w.conn.DAVE().(interface{ ShouldHoldFrames() bool }); ok && state.ShouldHoldFrames() {
		ctx, cancel := context.WithTimeout(w.ctx, 12*time.Second)
		defer cancel()
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for state.ShouldHoldFrames() {
			select {
			case <-ctx.Done():
				return 0, voiceWriteError{fmt.Errorf("waiting for Discord voice encryption: %w", ctx.Err())}
			case <-ticker.C:
			}
		}
	}
	n, err := w.conn.UDP().Write(frame)
	if err != nil {
		return n, voiceWriteError{err}
	}
	if n != len(frame) {
		return n, voiceWriteError{io.ErrShortWrite}
	}
	w.sent += opusFrameDuration
	if w.onStart != nil {
		w.onStart()
		w.onStart = nil
	}
	return n, err
}

// FFmpeg writes Ogg pages. A lacing value below 255 marks the end of an Opus packet.
func sendOpus(ctx context.Context, input io.Reader, output io.Writer) error {
	return sendOpusWithClock(ctx, input, output, new(time.Time))
}

func sendOpusWithClock(ctx context.Context, input io.Reader, output io.Writer, next *time.Time) error {
	reader := bufio.NewReader(input)
	var header [27]byte
	var segments [255]byte
	var packet [65536]byte
	var size, headers int
	for {
		if _, err := io.ReadFull(reader, header[:]); err != nil {
			if err == io.EOF && headers == 2 && size == 0 && !next.IsZero() {
				return nil
			}
			return errors.New("incomplete Opus stream")
		}
		if string(header[:4]) != "OggS" || header[4] != 0 {
			return errors.New("invalid Ogg page")
		}
		lacing := segments[:header[26]]
		if _, err := io.ReadFull(reader, lacing); err != nil {
			return err
		}
		for _, length := range lacing {
			end := size + int(length)
			if end > len(packet) {
				return errors.New("Opus packet too large")
			}
			if _, err := io.ReadFull(reader, packet[size:end]); err != nil {
				return err
			}
			size = end
			if length == 255 {
				continue
			}
			frame := packet[:size]
			size = 0
			if headers < 2 {
				expected := [2]string{"OpusHead", "OpusTags"}
				if len(frame) < 8 || string(frame[:8]) != expected[headers] {
					return errors.New("invalid Opus header")
				}
				headers++
				continue
			}
			if delay := time.Until(*next); delay > 0 {
				timer := time.NewTimer(delay)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return ctx.Err()
				}
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if _, err := output.Write(frame); err != nil {
				return err
			}
			now := time.Now()
			// Keep the send clock anchored to the frame cadence. Rebase after
			// a full missed frame so a stall cannot trigger a burst of packets.
			if next.IsZero() || now.Sub(*next) >= opusFrameDuration {
				*next = now
			}
			*next = next.Add(opusFrameDuration)
		}
	}
}

func decoderArgs(stream, proxy string, start time.Duration) ([]string, error) {
	u, err := url.Parse(stream)
	if err != nil || u.Scheme != "https" || !strings.HasSuffix(u.Hostname(), ".googlevideo.com") {
		return nil, errors.New("unexpected stream URL")
	}
	args := []string{"-nostdin", "-loglevel", "error", "-xerror", "-threads", "1", "-rw_timeout", "10000000",
		"-reconnect", "1", "-reconnect_on_network_error", "1", "-reconnect_delay_max", "2"}
	protocols := "https,tls,tcp"
	if proxy != "" {
		args = append(args, "-http_proxy", proxy)
		protocols = "https,http,httpproxy,tls,tcp"
	}
	args = append(args, "-protocol_whitelist", protocols,
		"-analyzeduration", "2000000", "-probesize", "1000000")
	if start > 0 {
		args = append(args, "-ss", strconv.FormatFloat(start.Seconds(), 'f', 3, 64))
	}
	args = append(args, "-i", stream, "-map", "0:a:0", "-vn", "-ac", "2", "-ar", "48000")
	return args, nil
}

type opusEncoder struct {
	ctx         context.Context
	cancel      context.CancelFunc
	cmd         *exec.Cmd
	pipe        io.ReadCloser
	dir         string
	socket      string
	diagnostics ffmpegDiagnostics
}

func startEncoder(ctx context.Context, input io.Reader, bitrate, volume int) (*opusEncoder, error) {
	// A private directory keeps filter commands local to Mokka's user.
	dir, err := os.MkdirTemp("/tmp", "mokka-volume-")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	encoder := &opusEncoder{ctx: ctx, cancel: cancel, dir: dir, socket: dir + "/control.sock"}
	args := []string{"-nostdin", "-loglevel", "error", "-probesize", "32", "-analyzeduration", "0",
		"-f", "s16le", "-ar", "48000", "-ac", "2", "-i", "pipe:0", "-filter_threads", "1",
		"-af", volumeFilter(encoder.socket, volume),
		"-c:a", "libopus", "-threads", "1", "-frame_duration", "20", "-b:a", strconv.Itoa(bitrate) + "k",
		"-page_duration", "20000", "-f", "ogg", "pipe:1"}
	encoder.cmd = exec.CommandContext(ctx, "ffmpeg", args...)
	encoder.cmd.Stdin = input
	encoder.cmd.Stderr = &encoder.diagnostics
	encoder.pipe, err = encoder.cmd.StdoutPipe()
	if err == nil {
		err = encoder.cmd.Start()
	}
	if err != nil {
		cancel()
		os.RemoveAll(dir)
		return nil, err
	}
	return encoder, nil
}

func (e *opusEncoder) close() {
	e.cancel()
	_ = e.cmd.Wait()
	_ = os.RemoveAll(e.dir)
}

func playAudio(ctx context.Context, conn voice.Conn, audio *preparedAudio, input *transitionReader, start, expected time.Duration, bitrate, volume int, updates chan int, onStart func()) (time.Duration, error) {
	readCtx, stopReading := context.WithCancel(ctx)
	defer stopReading()
	input.ctx = readCtx
	encoder := audio.encoder
	if encoder == nil {
		var err error
		encoder, err = startEncoder(ctx, input, bitrate, volume)
		if err != nil {
			return 0, err
		}
	} else {
		audio.encoder = nil
		audio.gate.reader <- input
		if audio.volume != volume {
			select {
			case updates <- volume:
			default:
			}
		}
	}
	stop := context.AfterFunc(ctx, encoder.cancel)
	defer stop()
	defer os.RemoveAll(encoder.dir)
	volumeDone := make(chan struct{})
	go func() {
		defer close(volumeDone)
		updatePlaybackVolume(encoder.ctx, encoder.socket, updates)
	}()
	defer func() {
		encoder.cancel()
		<-volumeDone
	}()
	writer := &daveWriter{ctx: encoder.ctx, conn: conn, onStart: onStart}
	err := sendOpusWithClock(encoder.ctx, encoder.pipe, writer, input.transition.clock)
	if err != nil {
		stopReading()
		encoder.cancel()
	}
	waitErr := encoder.cmd.Wait()
	var voiceErr voiceWriteError
	if errors.As(err, &voiceErr) {
		return writer.sent, err
	}
	if err != nil || waitErr != nil {
		if category := encoder.diagnostics.category(); category != "" {
			return writer.sent, errors.New(category)
		}
		if err != nil {
			return writer.sent, err
		}
		return writer.sent, fmt.Errorf("FFmpeg: %w", waitErr)
	}
	return writer.sent, checkAudioDuration(start+writer.sent, expected)
}

func volumeFilter(socketPath string, volume int) string {
	return "azmq=b='ipc\\://" + socketPath + "',volume@music=" + strconv.Itoa(volume) + "/100"
}

func updatePlaybackVolume(ctx context.Context, socketPath string, updates <-chan int) {
	for {
		select {
		case <-ctx.Done():
			return
		case level := <-updates:
			if err := setPlaybackVolume(ctx, socketPath, level, updates); err != nil && ctx.Err() == nil {
				slog.Warn("could not update playback volume", "error", err)
			}
		}
	}
}

func setPlaybackVolume(ctx context.Context, socketPath string, level int, updates <-chan int) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	socket := zmq4.NewReq(ctx, zmq4.WithDialerRetry(50*time.Millisecond), zmq4.WithDialerMaxRetries(-1))
	defer socket.Close()
	if err := socket.Dial("ipc://" + socketPath); err != nil {
		return err
	}
	select {
	case level = <-updates:
	default:
	}
	command := fmt.Sprintf("volume@music volume %d/100", level)
	if err := socket.Send(zmq4.NewMsgString(command)); err != nil {
		return err
	}
	reply, err := socket.Recv()
	if err != nil {
		return err
	}
	if !strings.HasPrefix(string(reply.Bytes()), "0 ") {
		return fmt.Errorf("FFmpeg volume command rejected: %s", reply.Bytes())
	}
	return nil
}

func checkAudioDuration(sent, expected time.Duration) error {
	if expected > 0 && expected-sent > 2*time.Second {
		return fmt.Errorf("audio ended early: sent %s of %s", sent.Round(time.Millisecond), expected.Round(time.Millisecond))
	}
	return nil
}

type ffmpegDiagnostics struct{ output []byte }

func (d *ffmpegDiagnostics) Write(data []byte) (int, error) {
	d.output = append(d.output, data[:min(len(data), 4096-len(d.output))]...)
	return len(data), nil
}

func (d ffmpegDiagnostics) category() string {
	text := strings.ToLower(string(d.output))
	switch {
	case strings.Contains(text, "prematurely"), strings.Contains(text, "partial file"):
		return "FFmpeg input ended early"
	case strings.Contains(text, "timed out"):
		return "FFmpeg input timed out"
	case strings.Contains(text, "http error"), strings.Contains(text, "server returned"):
		return "FFmpeg media server rejected the request"
	case len(text) != 0:
		return "FFmpeg reported an audio input error"
	default:
		return ""
	}
}
