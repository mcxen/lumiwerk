package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"math"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo/ui"
)

// ffmpegDecoder streams real video frames from ffmpeg into MyGo's VideoPlayer.
type ffmpegDecoder struct {
	path        string
	cmd         *exec.Cmd
	stdout      *bufio.Reader
	stderr      *strings.Builder
	mu          sync.Mutex
	started     bool
	closed      bool
	frameDur    time.Duration
	sourceFrame time.Duration
	startAt     float64
	hwaccel     string // requested FFmpeg input accelerator; empty selects software
	plain       bool
	delivered   bool // current process returned at least one frame
	edge        int
	audioMap    int
	videoMap    int
	quit        chan struct{}
}

// audio playback is owned by the view, not the frame decoder.

func newFFmpegDecoder(path string) *ffmpegDecoder {
	return newFFmpegDecoderAt(path, 0)
}

func newFFmpegDecoderAt(path string, startAt float64) *ffmpegDecoder {
	accel := ffmpegHWAccel(runtime.GOOS)
	return &ffmpegDecoder{path: path, hwaccel: accel, plain: accel == "", startAt: startAt, edge: playbackEdge(1), audioMap: -1, videoMap: -1, quit: make(chan struct{})}
}

// Request a platform decoder, not hardware-frame output: the PAM/RGBA
// presenter still consumes host pixels. Other platforms keep software by
// default until their device selection and copy-back paths are verified.
func ffmpegHWAccel(goos string) string {
	switch goos {
	case "windows":
		return "d3d11va"
	case "darwin":
		return "videotoolbox"
	default:
		return ""
	}
}

func (d *ffmpegDecoder) softwareOnly() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.plain
}

func (d *ffmpegDecoder) start() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.startLocked()
}

func (d *ffmpegDecoder) startLocked() error {
	if d.closed {
		return io.EOF
	}
	if d.started {
		return nil
	}
	if _, err := lookTool("ffmpeg"); err != nil {
		return fmt.Errorf("ffmpeg not found: %w", err)
	}
	if d.sourceFrame <= 0 {
		d.sourceFrame = probeFrameDuration(d.path)
	}
	d.frameDur = playbackFrameDuration(d.sourceFrame)
	d.stderr = &strings.Builder{}
	accel := d.hwaccel
	if d.plain {
		accel = ""
	}
	args := playbackArgsMapped(d.path, d.startAt, d.sourceFrame, accel, d.edge, d.audioMap, d.videoMap)
	cmd := execCommand(toolPath("ffmpeg"), args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = d.stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	d.cmd = cmd
	d.stdout = bufio.NewReaderSize(stdout, 4<<20)
	d.started = true
	d.delivered = false
	return nil
}

func probeFrameDuration(path string) time.Duration {
	if dur, ok := probeFrameDurationNative(path); ok {
		return dur
	}
	const fallback = 100 * time.Millisecond
	out, err := execCommand(toolPath("ffprobe"), "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=avg_frame_rate,r_frame_rate",
		"-of", "default=noprint_wrappers=1", path).Output()
	if err != nil {
		return fallback
	}
	for _, line := range strings.Split(string(out), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		var fps float64
		if numerator, denominator, found := strings.Cut(value, "/"); found {
			n, nErr := strconv.ParseFloat(numerator, 64)
			d, dErr := strconv.ParseFloat(denominator, 64)
			if nErr != nil || dErr != nil || d == 0 {
				continue
			}
			fps = n / d
		} else {
			fps, err = strconv.ParseFloat(value, 64)
			if err != nil {
				continue
			}
		}
		if key == "avg_frame_rate" && fps > 0 && fps <= 240 {
			return time.Duration(float64(time.Second) / fps)
		}
		if key == "r_frame_rate" && fps > 0 && fps <= 240 {
			return time.Duration(float64(time.Second) / fps)
		}
	}
	return fallback
}

// playbackEdge raises the decode size as the user zooms past fit. Frames
// travel as raw RGBA, so the fit size stays at 1920 (≈8 MiB a frame at
// 30 fps through the pipe) and deep zoom stops at 2560: the old 3840/5120
// tiers could not be decoded, piped and uploaded in real time, so the
// picture fell behind the sound.
func playbackEdge(zoom float32) int {
	if zoom <= 1.25 {
		return 1920
	}
	return 2560
}

// maxPlaybackFPS caps the fallback's output rate; each frame is a full raw
// picture through a pipe and an upload.
const maxPlaybackFPS = 30

// playbackFrameDuration is the constant frame interval the fallback emits for
// a source whose average interval is source: the source rate, capped at
// maxPlaybackFPS, or maxPlaybackFPS when the rate is unknown.
func playbackFrameDuration(source time.Duration) time.Duration {
	if source <= 0 || source < time.Second/maxPlaybackFPS {
		return time.Second / maxPlaybackFPS
	}
	return source
}

// playbackArgs decodes (with an optional platform accelerator) into a stream of
// raw RGBA PAM pictures.
//
// The fps filter always runs: it turns variable-frame-rate sources (screen
// recordings, phone clips) into a constant rate, so frame n is exactly at
// startAt + n·interval, the time the pump stamps on it. Without it the pump's
// synthesized times drifted from the real ones and the picture slid out of
// sync with the sound. PAM carries each frame's size in its header, so
// rotated sources need no probing, and raw pixels cost no JPEG encode in
// ffmpeg nor decode and colour conversion in the app.
func playbackArgs(path string, startAt float64, frameDur time.Duration, accel string, edge int) []string {
	if edge <= 0 {
		edge = playbackEdge(1)
	}
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-threads", "0"}
	if accel != "" {
		args = append(args, "-hwaccel", accel)
	}
	if startAt > 0 {
		args = append(args, "-ss", fmt.Sprintf("%.3f", startAt))
	}
	interval := playbackFrameDuration(frameDur)
	fps := float64(time.Second) / float64(interval)
	vf := fmt.Sprintf("fps=%s,scale=w='min(%d,iw)':h='min(%d,ih)':force_original_aspect_ratio=decrease:flags=bicubic",
		strconv.FormatFloat(fps, 'f', 6, 64), edge, edge)
	args = append(args, "-i", path, "-an", "-sn", "-dn", "-vf", vf,
		"-pix_fmt", "rgba", "-f", "image2pipe", "-vcodec", "pam", "-")
	return args
}

// playbackArgsMapped preserves the playback input flags when selecting streams.
func playbackArgsMapped(path string, startAt float64, frameDur time.Duration, accel string, edge, audioMap, videoMap int) []string {
	return insertStreamMaps(playbackArgs(path, startAt, frameDur, accel, edge), path, audioMap, videoMap)
}

// insertStreamMaps places -map after the matching -i. Ordinals are among
// streams of that type (0:v:N, 0:a:N), and the audio map is optional.
func insertStreamMaps(args []string, path string, audioMap, videoMap int) []string {
	if audioMap < 0 && videoMap < 0 {
		return args
	}
	for i := 0; i+1 < len(args); i++ {
		if args[i] != "-i" || args[i+1] != path {
			continue
		}
		var maps []string
		if videoMap >= 0 {
			maps = append(maps, "-map", fmt.Sprintf("0:v:%d", videoMap))
		}
		if audioMap >= 0 {
			maps = append(maps, "-map", fmt.Sprintf("0:a:%d?", audioMap))
		}
		out := append([]string{}, args[:i+2]...)
		out = append(out, maps...)
		return append(out, args[i+2:]...)
	}
	return args
}

// decodeFrame reads one RGBA PAM picture into a tight *image.RGBA, which
// ui.Bitmap.Update shows without a copy or conversion.
func decodeFrame(r *bufio.Reader) (image.Image, error) {
	w, h, err := readPAMHeader(r)
	if err != nil {
		return nil, err
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	if _, err := io.ReadFull(r, img.Pix); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			err = io.EOF
		}
		return nil, err
	}
	return img, nil
}

// readPAMHeader parses a "P7" header and accepts only 8-bit RGB_ALPHA.
func readPAMHeader(r *bufio.Reader) (width, height int, err error) {
	magic, err := r.ReadString('\n')
	if err != nil {
		return 0, 0, err
	}
	if strings.TrimSpace(magic) != "P7" {
		return 0, 0, fmt.Errorf("pam: bad magic %q", strings.TrimSpace(magic))
	}
	depth, maxval := 0, 0
	tuple := ""
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return 0, 0, fmt.Errorf("pam header: %w", err)
		}
		key, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		value = strings.TrimSpace(value)
		switch key {
		case "ENDHDR":
			if width <= 0 || height <= 0 || width > 16384 || height > 16384 {
				return 0, 0, fmt.Errorf("pam: bad size %dx%d", width, height)
			}
			if depth != 4 || maxval != 255 || (tuple != "" && tuple != "RGB_ALPHA") {
				return 0, 0, fmt.Errorf("pam: want 8-bit RGB_ALPHA, got depth=%d maxval=%d tuple=%s", depth, maxval, tuple)
			}
			return width, height, nil
		case "WIDTH":
			width, _ = strconv.Atoi(value)
		case "HEIGHT":
			height, _ = strconv.Atoi(value)
		case "DEPTH":
			depth, _ = strconv.Atoi(value)
		case "MAXVAL":
			maxval, _ = strconv.Atoi(value)
		case "TUPLTYPE":
			tuple = value
		}
	}
}

// grabVideoStill extracts one high-quality frame at the paused timestamp.
func grabVideoStill(ctx context.Context, path string, at float64) (image.Image, error) {
	if at < 0 {
		at = 0
	}
	cmd := execCommandContext(ctx, toolPath("ffmpeg"), "-hide_banner", "-loglevel", "error", "-nostdin",
		"-ss", fmt.Sprintf("%.3f", at), "-i", path,
		"-frames:v", "1", "-f", "image2pipe", "-vcodec", "mjpeg", "-q:v", "2", "-")
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	return jpeg.Decode(bytes.NewReader(out))
}

func (d *ffmpegDecoder) Next() (ui.VideoFrame, error) {
	if err := d.start(); err != nil {
		return ui.VideoFrame{}, err
	}
	img, err := d.readFrame()
	if err == nil {
		d.mu.Lock()
		d.delivered = true
		d.mu.Unlock()
		return ui.VideoFrame{Image: img, Duration: d.frameDuration()}, nil
	}
	// Only retry hardware startup. After a successful read, EOF belongs to
	// this stream, not a second copy of the clip starting at the last seek.
	d.mu.Lock()
	retry := !d.closed && !d.plain && !d.delivered
	at := d.startAt
	if retry {
		d.plain = true
	}
	d.mu.Unlock()
	if retry {
		if seekErr := d.SeekTo(at); seekErr == nil {
			return d.Next()
		}
	}
	return ui.VideoFrame{}, io.EOF
}

func (d *ffmpegDecoder) frameDuration() time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.frameDur <= 0 {
		return 100 * time.Millisecond
	}
	return d.frameDur
}

func (d *ffmpegDecoder) readFrame() (image.Image, error) {
	d.mu.Lock()
	if d.closed || d.stdout == nil {
		d.mu.Unlock()
		return nil, io.EOF
	}
	stdout := d.stdout
	d.mu.Unlock()
	// Decode outside the lock so Close can kill ffmpeg while a frame is in flight.
	return decodeFrame(stdout)
}

func (d *ffmpegDecoder) Rewind() error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return fmt.Errorf("decoder closed")
	}
	if d.cmd != nil {
		_ = d.cmd.Process.Kill()
		_ = d.cmd.Wait()
	}
	d.started = false
	d.cmd = nil
	d.stdout = nil
	d.stderr = nil
	d.mu.Unlock()
	return d.start()
}

// SeekTo restarts decoding at a timestamp so playback follows real media time.
func (d *ffmpegDecoder) SeekTo(seconds float64) error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return fmt.Errorf("decoder closed")
	}
	if seconds < 0 {
		seconds = 0
	}
	if d.cmd != nil {
		_ = d.cmd.Process.Kill()
		_ = d.cmd.Wait()
	}
	d.startAt = seconds
	d.started = false
	d.cmd = nil
	d.stdout = nil
	d.stderr = nil
	d.mu.Unlock()
	return d.start()
}

func (d *ffmpegDecoder) signalLocked() {
	if d.quit == nil {
		return
	}
	select {
	case <-d.quit:
	default:
		close(d.quit)
	}
}

func (d *ffmpegDecoder) Close() error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	d.signalLocked()
	cmd := d.cmd
	d.started = false
	d.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}
	return nil
}

const soundtrackRate = 48000

// mediaClock is the only playhead. The picture shows the frame due at this
// time, and the soundtrack is started at the same origin. It is not a second
// clock, and nothing seeks the sound back onto the picture later.
type mediaClock struct {
	origin float64
	wall   time.Time
}

func (c mediaClock) at(now time.Time) float64 {
	if c.wall.IsZero() {
		return c.origin
	}
	return c.origin + now.Sub(c.wall).Seconds()
}

func (c *mediaClock) play(now time.Time) {
	if c.wall.IsZero() {
		c.wall = now
	}
}

func (c *mediaClock) pause(now time.Time) {
	c.origin = c.at(now)
	c.wall = time.Time{}
}

func (c *mediaClock) seek(at float64, playing bool, now time.Time) {
	if at < 0 {
		at = 0
	}
	c.origin = at
	if playing {
		c.wall = now
		return
	}
	c.wall = time.Time{}
}

// soundtrackAt is the media time a new soundtrack must join. It is the clock
// origin, never a corrected audio position.
func soundtrackAt(c mediaClock) float64 { return c.origin }

// timedFrame is one decoded picture and the media time it belongs to.
type timedFrame struct {
	img image.Image
	at  float64
	err error
}

// shownFrame keeps the newest frame at or before now and the first frame
// that is still ahead of the clock.
func shownFrame(frames []timedFrame, now float64) (show timedFrame, ok bool, ahead timedFrame, hasAhead bool) {
	const lead = 0.0005
	for _, frame := range frames {
		if frame.err != nil {
			if ok {
				return show, true, timedFrame{}, false
			}
			return frame, true, timedFrame{}, false
		}
		if frame.at <= now+lead {
			show = frame
			ok = true
			continue
		}
		return show, ok, frame, true
	}
	return show, ok, timedFrame{}, false
}

func startFramePump(d *ffmpegDecoder) chan timedFrame {
	return startFramePumpFrom(d, 0)
}

func startFramePumpFrom(d *ffmpegDecoder, startIndex int) chan timedFrame {
	frames := make(chan timedFrame, 6)
	safeGo("video.framePump", func() { d.runPump(frames, startIndex) })
	return frames
}

func (d *ffmpegDecoder) runPump(frames chan<- timedFrame, startIndex int) {
	start := d.startAt
	if start < 0 {
		start = 0
	}
	// Frame n is at start + n·interval: the fps filter makes the output
	// constant-rate, and multiplying (not adding) keeps rounding from
	// accumulating over a long file.
	for n := startIndex; ; n++ {
		select {
		case <-d.quit:
			return
		default:
		}
		frame, err := d.Next()
		if err != nil {
			select {
			case frames <- timedFrame{err: err}:
			case <-d.quit:
			}
			return
		}
		dur := frame.Duration.Seconds()
		if dur <= 0 {
			dur = 1.0 / maxPlaybackFPS
		}
		select {
		case frames <- timedFrame{img: frame.Image, at: start + float64(n)*dur}:
		case <-d.quit:
			return
		}
	}
}

// soundtrackArgs extracts float32 stereo from the same timestamp as the picture.
func soundtrackArgs(path string, at float64) []string {
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin"}
	if at > 0.05 {
		args = append(args, "-ss", fmt.Sprintf("%.3f", at))
	}
	return append(args, "-i", path, "-vn", "-ac", "2", "-ar", strconv.Itoa(soundtrackRate), "-f", "f32le", "-")
}

func soundtrackArgsMapped(path string, at float64, audioMap, videoMap int) []string {
	return insertStreamMaps(soundtrackArgs(path, at), path, audioMap, videoMap)
}

// soundtrack streams decoded audio from the shared playhead. The player
// consumes it at that rate; playback does not seek it to catch the picture.
type soundtrack struct {
	path     string
	base     float64
	cmd      *exec.Cmd
	stdout   io.ReadCloser
	pending  []byte
	speed    float64
	volume   float64
	audioMap int
	videoMap int
	mu       sync.Mutex
	closed   bool
}

var errSoundtrackLate = errors.New("soundtrack late")

func newSoundtrackRate(path string, at, speed float64) (*soundtrack, error) {
	if _, err := lookTool("ffmpeg"); err != nil {
		return nil, err
	}
	if at < 0 {
		at = 0
	}
	return &soundtrack{path: path, base: at, speed: normalizedPlaybackSpeed(speed), volume: 1, audioMap: -1, videoMap: -1}, nil
}

func newSoundtrack(path string, at float64) (*soundtrack, error) {
	return newSoundtrackRate(path, at, 1)
}

func (d *soundtrack) SetVolume(volume float64) {
	d.mu.Lock()
	d.volume = normalizedPlaybackVolume(volume)
	d.mu.Unlock()
}

func (d *soundtrack) SampleRate() int { return soundtrackRate }
func (d *soundtrack) Channels() int   { return 2 }
func (d *soundtrack) Len() int64      { return -1 }

func (d *soundtrack) startLocked(at float64) error {
	if d.cmd != nil && d.cmd.Process != nil {
		_ = d.cmd.Process.Kill()
		_ = d.cmd.Wait()
	}
	if d.stdout != nil {
		_ = d.stdout.Close()
		d.stdout = nil
	}
	d.pending = nil
	cmd := execCommand(toolPath("ffmpeg"), soundtrackArgsMapped(d.path, at, d.audioMap, d.videoMap)...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		return err
	}
	d.cmd = cmd
	d.stdout = stdout
	return nil
}

// prime waits until the first samples exist, so the playhead and the sound
// can start together instead of the picture running ahead of ffmpeg.
func (d *soundtrack) prime() error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return io.EOF
	}
	if err := d.startLocked(d.base); err != nil {
		d.mu.Unlock()
		return err
	}
	stdout := d.stdout
	d.mu.Unlock()
	buf := make([]byte, 8192)
	type got struct {
		n   int
		err error
	}
	done := make(chan got, 1)
	safeGo("video.go:495", func() {
		n, err := io.ReadFull(stdout, buf)
		done <- got{n, err}
	})
	select {
	case res := <-done:
		if res.n < 8 {
			if res.err == nil {
				res.err = io.ErrUnexpectedEOF
			}
			return res.err
		}
		res.n -= res.n % 8
		d.mu.Lock()
		d.pending = append([]byte(nil), buf[:res.n]...)
		d.mu.Unlock()
		return nil
	case <-time.After(800 * time.Millisecond):
		return errSoundtrackLate
	}
}

func decodeSamples(buf []float32, raw []byte) int {
	n := len(raw) - len(raw)%8
	samples := n / 4
	if samples > len(buf) {
		samples = len(buf) - len(buf)%2
		n = samples * 4
	}
	if samples < 2 {
		return 0
	}
	for i := 0; i < samples; i++ {
		buf[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[i*4 : i*4+4]))
	}
	return samples
}

func (d *soundtrack) Read(buf []float32) (int, error) {
	if len(buf) < 2 {
		return 0, nil
	}
	need := (len(buf) / 2) * 2
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return 0, io.EOF
	}
	volume := d.volume
	if len(d.pending) >= 8 {
		n := len(d.pending)
		if n > need*4 {
			n = need * 4
		}
		n -= n % 8
		raw := append([]byte(nil), d.pending[:n]...)
		d.pending = d.pending[n:]
		d.mu.Unlock()
		return scaleSamples(buf, decodeSamples(buf, raw), volume), nil
	}
	if d.stdout == nil {
		if err := d.startLocked(d.base); err != nil {
			d.mu.Unlock()
			return 0, err
		}
	}
	stdout := d.stdout
	d.mu.Unlock()
	raw := make([]byte, need*4)
	n, err := io.ReadFull(stdout, raw)
	n -= n % 8
	if n >= 8 {
		return scaleSamples(buf, decodeSamples(buf, raw[:n]), volume), nil
	}
	if err == nil || err == io.EOF || err == io.ErrUnexpectedEOF {
		return 0, io.EOF
	}
	return 0, err
}

func scaleSamples(buf []float32, n int, volume float64) int {
	if volume != 1 {
		for i := 0; i < n; i++ {
			buf[i] = float32(float64(buf[i]) * volume)
		}
	}
	return n
}

func (d *soundtrack) SetPosition(frame int64) error {
	if frame < 0 {
		frame = 0
	}
	at := d.base + float64(frame)/float64(soundtrackRate)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return io.EOF
	}
	return d.startLocked(at)
}

func (d *soundtrack) Close() error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	cmd := d.cmd
	stdout := d.stdout
	d.stdout = nil
	d.pending = nil
	d.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}
	if stdout != nil {
		_ = stdout.Close()
	}
	return nil
}

// videoKernel returns the open video's playback session, or nil when no
// video or kernel exists.
func (a *appState) videoKernel() *playbackSession {
	if a.Video == nil {
		return nil
	}
	return a.Video.kernel
}

func (a *appState) shutdownVideo() {
	if a.Video != nil {
		a.Video.discardStill()
	}
	if kernel := a.videoKernel(); kernel != nil {
		kernel.Close()
	}
}

var videoParkIdleTimeout = 30 * time.Second

func (a *appState) cancelVideoParkTimer() {
	if a == nil {
		return
	}
	a.videoParkMu.Lock()
	a.videoParkSeq++
	if a.videoParkTimer != nil {
		a.videoParkTimer.Stop()
		a.videoParkTimer = nil
	}
	a.videoParkMu.Unlock()
}

func (a *appState) scheduleVideoParkRelease() {
	if a == nil || videoParkIdleTimeout <= 0 {
		return
	}
	a.videoParkMu.Lock()
	a.videoParkSeq++
	seq := a.videoParkSeq
	if a.videoParkTimer != nil {
		a.videoParkTimer.Stop()
	}
	a.videoParkTimer = time.AfterFunc(videoParkIdleTimeout, func() {
		a.update(func() { a.releaseParkedVideoIfIdle(seq) })
	})
	a.videoParkMu.Unlock()
}

func (a *appState) releaseParkedVideoIfIdle(seq int) {
	a.videoParkMu.Lock()
	if seq != a.videoParkSeq {
		a.videoParkMu.Unlock()
		return
	}
	a.videoParkTimer = nil
	a.videoParkMu.Unlock()
	if a.Video != nil && a.Video.path == "" {
		a.closeVideo()
	}
}

func (a *appState) closeVideo() {
	a.cancelVideoParkTimer()
	a.flushPlayProgress()
	a.shutdownVideo()
	a.Video = nil
	a.playerEndSeen = false
}

func (a *appState) videoSnapshot() playbackSnapshot {
	kernel := a.videoKernel()
	if kernel == nil {
		return playbackSnapshot{}
	}
	return kernel.Snapshot()
}

func (a *appState) videoPlaying() bool {
	return a.videoKernel() != nil && a.videoSnapshot().Playing
}

func (a *appState) playhead() float64 {
	return a.videoSnapshot().Position
}

func (a *appState) holdVideo(sharp bool) {
	kernel := a.videoKernel()
	if kernel == nil {
		return
	}
	kernel.SetPlaying(false)
	if sharp {
		a.requestSharpFrame()
	}
}

func (a *appState) playVideo() {
	kernel := a.videoKernel()
	if kernel == nil {
		return
	}
	a.Video.discardStill()
	a.Video.err = nil
	kernel.SetPlaying(true)
}

func (a *appState) stepVideo(direction int) {
	kernel := a.videoKernel()
	if kernel == nil {
		return
	}
	a.Video.discardStill()
	if err := kernel.Step(direction); err != nil {
		a.toast("逐帧播放不可用")
	}
}

func shouldRestartVideoEdge(decodedEdge int, zoom float32, due, now time.Time) bool {
	if due.IsZero() || now.Before(due) {
		return false
	}
	return decodedEdge != playbackEdge(zoom)
}

func (a *appState) noteVideoZoom() {
	kernel := a.videoKernel()
	if kernel == nil || !a.videoPlaying() {
		return
	}
	decodedEdge, ok := kernel.RenderEdge()
	if !ok {
		return
	}
	if decodedEdge == playbackEdge(a.Zoom) {
		a.videoEdgeDue = time.Time{}
		return
	}
	a.videoEdgeDue = time.Now().Add(zoomSettle)
}

// flushPlayProgress writes the current playhead for the open video, then
// persists when dirty. Safe when nothing is playing.
func (a *appState) flushPlayProgress() {
	if a.Video == nil || a.Video.path == "" || a.Video.kernel == nil {
		return
	}
	if !a.Profiles.rememberPlay() {
		return
	}
	snap := a.videoSnapshot()
	playProgress.Remember(a.Video.path, snap.Position, snap.Duration)
	playProgress.Flush()
}

// maybeAutosavePlayProgress records the playhead every few seconds while
// a video is on screen, so a crash still keeps recent progress.
func (a *appState) maybeAutosavePlayProgress() {
	if a.Video == nil || a.Video.path == "" || a.Video.kernel == nil {
		return
	}
	if !a.Profiles.rememberPlay() {
		return
	}
	snap := a.videoSnapshot()
	if snap.Duration <= 0 {
		return
	}
	playProgress.Remember(a.Video.path, snap.Position, snap.Duration)
	playProgress.FlushSoon()
}

// resumePlayAt is the stored offset for path when resume is enabled.
func (a *appState) resumePlayAt(path string) float64 {
	if path == "" || !a.Profiles.rememberPlay() {
		return 0
	}
	at, ok := playProgress.Lookup(path)
	if !ok {
		return 0
	}
	return at
}

func (a *appState) openPlayback(path string, at float64, playing bool) {
	if path == "" {
		return
	}
	a.cancelVideoParkTimer()
	// Save the previous clip before retargeting the backend.
	if a.Video != nil && a.Video.path != "" && pathKey(a.Video.path) != pathKey(path) {
		a.flushPlayProgress()
	}
	if at == 0 {
		at = a.resumePlayAt(path)
	}
	a.videoEdgeDue = time.Time{}
	a.revealControlBar()
	a.playerEndSeen = false
	a.playerSkipClick = false
	volume := a.VideoVolume
	if volume < 0 {
		volume = 0
	}
	// Keep one libmpv/FFmpeg backend across image↔video and video↔video
	// switches: tearing it down and recreating the render thread is what
	// made stepping through a mixed folder feel janky.
	if a.Video != nil && a.Video.kernel != nil {
		a.Video.path = path
		a.Video.frame = nil
		a.Video.discardStill()
		a.Video.err = nil
		a.Video.kernel.SetVolume(volume)
		if err := a.Video.kernel.Open(path, at, playing); err != nil {
			a.Video.err = err
			logErrorf("video.open: path=%s err=%v", path, err)
			return
		}
		a.wirePlaybackBackend(a.Video.kernel)
		if !playing {
			a.requestSharpFrame()
		}
		return
	}
	kernel := newPlaybackSession()
	kernel.SetVolume(volume)
	if warmed := a.takeWarmedBackend(); warmed != nil {
		kernel.backend = warmed
	}
	v := &videoView{kernel: kernel, path: path}
	a.Video = v
	if err := kernel.Open(path, at, playing); err != nil {
		v.err = err
		logErrorf("video.open: path=%s err=%v", path, err)
		return
	}
	a.wirePlaybackBackend(kernel)
	if !playing {
		a.requestSharpFrame()
	}
}

// newPlaybackBackend initializes the preferred playback backend (libmpv when
// available, falling back to FFmpeg). Safe to run off the UI thread.
func newPlaybackBackend() (playbackBackend, error) {
	backend, err := playbackProbe()
	if err != nil || backend == nil {
		if err != nil {
			logInfof("video.kernel: libmpv unavailable, using FFmpeg: %v", err)
		}
		return newFallbackPlayback()
	}
	return backend, nil
}

// warmPlaybackBackend pre-initializes a playback backend in the background
// when a scanned folder contains video files, hiding cold libmpv startup
// latency before the user opens a clip.
func (a *appState) warmPlaybackBackend() {
	if a == nil {
		return
	}
	a.warmVideoMu.Lock()
	if a.warmVideoClosed || a.warmVideoStarted || a.warmVideoBackend != nil {
		a.warmVideoMu.Unlock()
		return
	}
	a.warmVideoStarted = true
	done := make(chan struct{})
	a.warmVideoDone = done
	idle := videoParkIdleTimeout
	a.warmVideoMu.Unlock()

	safeGo("video.warm", func() {
		backend, err := newPlaybackBackend()
		a.warmVideoMu.Lock()
		defer func() {
			close(done)
			a.warmVideoMu.Unlock()
		}()
		if err != nil || backend == nil {
			return
		}
		if a.warmVideoClosed {
			_ = backend.Close()
			return
		}
		a.warmVideoBackend = backend
		if idle > 0 {
			if a.warmVideoTimer != nil {
				a.warmVideoTimer.Stop()
			}
			a.warmVideoTimer = time.AfterFunc(idle, func() {
				a.releaseWarmedVideoIfUnused()
			})
		}
	})
}

func (a *appState) releaseWarmedVideoIfUnused() {
	if a == nil {
		return
	}
	a.warmVideoMu.Lock()
	if a.warmVideoTimer != nil {
		a.warmVideoTimer.Stop()
		a.warmVideoTimer = nil
	}
	b := a.warmVideoBackend
	a.warmVideoBackend = nil
	if b != nil {
		a.warmVideoStarted = false
		a.warmVideoDone = nil
	}
	a.warmVideoMu.Unlock()
	if b != nil {
		_ = b.Close()
	}
}

// takeWarmedBackend returns a pre-warmed backend (waiting briefly if one is
// still initializing) so openPlayback reuses it instead of cold-starting.
func (a *appState) takeWarmedBackend() playbackBackend {
	if a == nil {
		return nil
	}
	a.warmVideoMu.Lock()
	if a.warmVideoClosed {
		a.warmVideoMu.Unlock()
		return nil
	}
	if b := a.warmVideoBackend; b != nil {
		a.warmVideoBackend = nil
		if a.warmVideoTimer != nil {
			a.warmVideoTimer.Stop()
			a.warmVideoTimer = nil
		}
		a.warmVideoMu.Unlock()
		return b
	}
	done := a.warmVideoDone
	a.warmVideoMu.Unlock()
	if done == nil {
		return nil
	}
	select {
	case <-done:
	case <-time.After(150 * time.Millisecond):
		return nil
	}
	a.warmVideoMu.Lock()
	defer a.warmVideoMu.Unlock()
	if a.warmVideoClosed {
		return nil
	}
	b := a.warmVideoBackend
	a.warmVideoBackend = nil
	if a.warmVideoTimer != nil {
		a.warmVideoTimer.Stop()
		a.warmVideoTimer = nil
	}
	return b
}

// closeWarmedVideo tears down any pre-warmed backend held at app quit.
func (a *appState) closeWarmedVideo() {
	if a == nil {
		return
	}
	a.warmVideoMu.Lock()
	a.warmVideoClosed = true
	if a.warmVideoTimer != nil {
		a.warmVideoTimer.Stop()
		a.warmVideoTimer = nil
	}
	b := a.warmVideoBackend
	a.warmVideoBackend = nil
	a.warmVideoMu.Unlock()
	if b != nil {
		_ = b.Close()
	}
}

// parkVideo pauses and unloads the current file but keeps the playback
// backend alive for the next video. Used when the large view shows an image.
func (a *appState) parkVideo() {
	kernel := a.videoKernel()
	if kernel == nil {
		return
	}
	a.flushPlayProgress()
	kernel.Park()
	a.Video.path = ""
	a.Video.frame = nil
	a.Video.discardStill()
	a.Video.err = nil
	a.playerEndSeen = false
	a.scheduleVideoParkRelease()
}

func (a *appState) presentVideo(c *ui.Context, snapshot playbackSnapshot) *ui.Bitmap {
	v := a.Video
	if v == nil {
		return nil
	}
	a.maybeAutosavePlayProgress()
	v.err = snapshot.Err
	// A backend that announces its frames redraws the view itself at the
	// video's own rate; the timer then only keeps the timeline moving.
	// Polling at a fixed 30 Hz beat against 24/25/60 fps sources and
	// showed frames unevenly.
	// The fallback picks the frame for the audio clock when the view asks,
	// so ask at display rate: a 30 Hz poll beat against 30 fps output and
	// showed some frames twice and skipped others.
	poll := 16 * time.Millisecond
	if snapshot.FramePushed {
		poll = 250 * time.Millisecond
	}
	switch snapshot.Phase {
	case playLoading, playPlaying, playBuffering:
		c.After(poll)
	default:
		if snapshot.Seeking || snapshot.Scrubbing {
			c.After(poll)
		}
	}
	if snapshot.Frame == nil {
		return v.frame
	}
	// Redraws for other reasons (pointer moves, the timeline tick) see the
	// same frame again: converting and uploading it again is wasted work.
	if v.frame != nil && v.shown == snapshot.Frame {
		return v.frame
	}
	if v.frame == nil {
		v.frame = ui.NewBitmap(snapshot.Frame)
	} else {
		v.frame.Update(snapshot.Frame)
	}
	v.shown = snapshot.Frame
	return v.frame
}

// framePusher is a backend that tells the view when a new frame is ready.
type framePusher interface{ SetFrameNotify(func()) }

// wirePlaybackBackend lets the backend redraw the window when it has a new
// frame, coalesced through the window's update queue.
func (a *appState) wirePlaybackBackend(kernel *playbackSession) {
	if kernel == nil {
		return
	}
	redraw := func() { a.update(func() {}) }
	if edgeBackend, ok := kernel.backend.(edgeRenderer); ok {
		edgeBackend.SetRenderEdge(playbackEdge(a.Zoom))
	}
	if notifier, ok := kernel.backend.(backendNotifier); ok {
		notifier.SetNotify(redraw)
	}
	if pusher, ok := kernel.backend.(framePusher); ok {
		pusher.SetFrameNotify(redraw)
	}
}

func (a *appState) videoLayer(c *ui.Context, transformed bool) {
	if a.Video == nil {
		ui.Spinner(c)
		return
	}
	snapshot := a.videoSnapshot()
	var pic *ui.Bitmap
	frozen := snapshot.Phase == playPaused && !snapshot.Scrubbing && !snapshot.Seeking
	if a.Video.Still != nil && frozen {
		pic = a.Video.Still
	} else {
		pic = a.presentVideo(c, snapshot)
	}
	if pic == nil {
		if snapshot.Err != nil || snapshot.Phase == playError {
			if snapshot.Err != nil {
				ui.Textf(c, "视频解码失败: %v", snapshot.Err).TextColor(c.Theme().Danger)
				return
			}
			ui.Text(c, "视频解码失败").TextColor(c.Theme().Danger)
			return
		}
		// Show the grid thumbnail immediately while libmpv warms up the
		// first frame — avoids a blank stage on image→video switches. It
		// fills the stage like the frame that replaces it: the stage
		// centers its children, so an unsized image shrank to the
		// thumbnail's own few hundred points.
		if item := a.currentItem(); item != nil && item.Bitmap != nil {
			ui.Box(c).Fill().Children(func() {
				img := ui.Image(c, item.Bitmap).Fit(ui.Contain).Fill()
				if transformed {
					img.Transform(a.transform())
				}
				playbackBadge(c, playbackWaitLabel(snapshot), playbackBadgeStyle{
					at: ui.AnchorCenter, self: ui.AnchorCenter, alpha: 0.55, size: 12, color: ui.RGB(255, 255, 255),
				})
			})
			return
		}
		ui.Column(c).AlignItems(ui.Center).Gap(8).Children(func() {
			ui.Spinner(c)
			ui.Text(c, playbackWaitLabel(snapshot)).FontSize(13).TextColor(c.Theme().TextMuted)
		})
		return
	}
	ui.Box(c).Fill().Children(func() {
		image := ui.Image(c, pic).Fit(ui.Contain).Fill()
		if transformed {
			image.Transform(a.transform())
		}
		if label := playbackStatusLabel(snapshot); label != "" {
			playbackBadge(c, label, playbackBadgeStyle{
				at: ui.AnchorCenter, self: ui.AnchorCenter, alpha: 0.62, size: 13, color: ui.RGB(245, 245, 247),
			})
		}
	})
}

// playbackWaitLabel is the caption while no frame is shown yet.
func playbackWaitLabel(snapshot playbackSnapshot) string {
	if snapshot.Phase == playBuffering {
		return "正在缓冲"
	}
	return "正在加载"
}

// playbackBadgeStyle places and colors a playbackBadge; the call sites keep
// slightly different contrast on the thumbnail and on a live frame.
type playbackBadgeStyle struct {
	at, self ui.Anchor // Attach anchors
	alpha    float32   // black background opacity
	size     float32   // label font size
	color    ui.Color  // label color
}

// playbackBadge is the dark translucent pill with a spinner and a label
// shown over the video stage while it loads or buffers.
func playbackBadge(c *ui.Context, label string, style playbackBadgeStyle) {
	badge := ui.Row(c).Attach(style.at, style.self).Gap(8).
		Padding(8, 12).Radius(8).Background(ui.RGBA(0, 0, 0, style.alpha)).AlignItems(ui.Center)
	badge.Children(func() {
		ui.Spinner(c)
		ui.Text(c, label).FontSize(style.size).TextColor(style.color)
	})
}
