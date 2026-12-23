//go:build !android && !ios && !nompv

package main

import (
	"fmt"
	"image"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
	mpv "github.com/gen2brain/go-mpv"
)

// mpvBackend drives libmpv through gen2brain/go-mpv.
//
// The UI thread never waits for libmpv on the hot path:
//
//   - A render goroutine, locked to one OS thread, owns the software render
//     context. mpv's update callback wakes it when a new frame is due; it
//     renders straight into a pooled *image.RGBA (rows 4×width bytes, the
//     layout ui.Bitmap.Update takes without a copy) and publishes it.
//   - An event goroutine drains the client queue and keeps every property the
//     view reads (time-pos, duration, cache, size, tracks, eof) in a cache fed
//     by observe_property, so Position/Duration/Buffered/Stalled/tracks are
//     plain memory reads instead of synchronous mpv_get_property calls.
//   - Frame returns the newest published frame and never renders itself.
//   - Seeks, volume and speed go out asynchronously; only pause stays
//     synchronous so the session's paused picture matches the core.
type mpvBackend struct {
	// life guards core against destruction while a caller is inside libmpv.
	life   sync.RWMutex
	core   *mpv.Mpv
	render *mpv.RenderContext

	wake       chan struct{}
	closed     chan struct{}
	eventsDone chan struct{}
	renderDone chan struct{}
	stop       sync.Once

	st mpvState

	frames mpvFramePool
	// scratch receives frames rendered only to release libmpv's video
	// output; touched by the render goroutine alone.
	scratch []byte
	// notify is called (coalesced) after a new frame is published.
	notify        atomic.Pointer[func()]
	notifyPending atomic.Bool
}

// mpvState is the property cache the event loop fills. Every field is read
// and written under mu, which is never held across a libmpv call.
type mpvState struct {
	mu          sync.Mutex
	accepting   bool // false between loadfile/stop and the next start-file
	position    float64
	duration    float64
	cacheDur    float64
	cacheTime   float64
	stalled     bool
	eof         bool
	width       int // dwidth/dheight: display size after aspect correction
	height      int
	audioTracks []playbackTrack
	videoTracks []playbackTrack
	// loaded is set once mpv reports the current file loaded (file-loaded
	// or video-reconfig). Before that the video output may still hold the
	// previous file's picture, which must not be shown as the new one.
	loaded bool
	// deferred records a frame update that arrived before the file was
	// loaded or its size known; it is rendered once both are.
	deferred bool
	// redraw asks the render loop to render even without a frame update.
	redraw bool
}

func init() {
	// The bundled dylibs ship among the app's resources (Contents/Resources
	// in a macOS bundle, the executable's directory elsewhere), plus the repo's
	// resources/<platform> folder during local `go run`/`go test`. The loader
	// tries those before bare system names and Homebrew's libmpv.
	mpv.SetSearchPaths(mpvResourceDirs)
}

func mpvResourceDirs() []string {
	var dirs []string
	seen := map[string]bool{}
	add := func(dir string) {
		if dir == "" {
			return
		}
		dir = filepath.Clean(dir)
		if seen[dir] {
			return
		}
		seen[dir] = true
		dirs = append(dirs, dir)
	}
	addExisting := func(dir string) {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			add(dir)
		}
	}
	if dir, err := mygo.App.Path(mygo.PathResources); err == nil {
		add(dir)
	}
	sub := runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "darwin" {
		sub = "darwin-universal"
	}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		add(exeDir)
		cur := exeDir
		for range 5 {
			addExisting(filepath.Join(cur, "resources", sub))
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
	}
	if wd, err := os.Getwd(); err == nil {
		addExisting(filepath.Join(wd, "resources", sub))
		addExisting(filepath.Join(wd, "..", "resources", sub))
	}
	for _, dir := range mpvSystemDirs {
		add(dir)
	}
	return dirs
}

// mpvSystemDirs are tried after the app's own copy: Homebrew on Apple
// silicon and on Intel.
var mpvSystemDirs = func() []string {
	if runtime.GOOS != "darwin" {
		return nil
	}
	return []string{"/opt/homebrew/lib", "/usr/local/lib"}
}()

// mpvRequiredOptions must all apply or the backend is unusable.
var mpvRequiredOptions = [][2]string{
	{"config", "no"}, {"input-default-bindings", "no"}, {"input-vo-keyboard", "no"},
	{"terminal", "no"}, {"vo", "libmpv"}, {"keep-open", "yes"}, {"idle", "yes"},
	{"video-timing-offset", "0"}, {"osd-level", "0"},
}

// mpvTunedOptions are best effort: an older libmpv may not know a value.
//
// On macOS decoding starts on the CPU: opening a VideoToolbox decoder costs about
// 220 ms per file, while the first software frame of a 1080p clip takes
// ~15 ms, and the software render API copies every frame back to memory
// anyway. markLoaded turns hardware decoding on for the file when its video
// is larger than mpvSoftwareDecodePixels, where the CPU would struggle.
var mpvTunedOptions = [][]string{
	{"vd-lavc-threads", "0"},
	{"sws-fast", "yes"},
	{"zimg-fast", "yes"},
	{"hr-seek-framedrop", "yes"},
	{"demuxer-readahead-secs", "2"},
	{"load-scripts", "no"},
	{"osc", "no"},
	{"ytdl", "no"},
	{"sub-auto", "no"},
	{"audio-file-auto", "no"},
	{"audio-stream-silence", "no"},
}

// The macOS CPU-first threshold was measured with VideoToolbox, not on
// Windows. Ask libmpv to auto-select a compatible copy-back decoder before
// it opens the stream on Windows, with automatic software fallback.
func mpvInitialHWDec(goos string) string {
	if goos == "windows" {
		return "auto-copy"
	}
	return "no"
}

func newMPVBackend() (playbackBackend, error) {
	core := mpv.New()
	if core == nil {
		return nil, fmt.Errorf("libmpv: %w", mpv.LoadError())
	}
	for _, kv := range mpvRequiredOptions {
		if err := core.SetOptionString(kv[0], kv[1]); err != nil {
			core.TerminateDestroy()
			return nil, fmt.Errorf("mpv option %s: %w", kv[0], err)
		}
	}
	if err := core.SetOptionString("hwdec", mpvInitialHWDec(runtime.GOOS)); err != nil {
		logDebugf("video.mpv.hwdec: startup policy: %v", err)
	}
	for _, opt := range mpvTunedOptions {
		for _, value := range opt[1:] {
			if err := core.SetOptionString(opt[0], value); err == nil {
				break
			} else {
				logDebugf("video.mpv.option: %s=%s err=%v", opt[0], value, err)
			}
		}
	}
	if err := core.Initialize(); err != nil {
		core.TerminateDestroy()
		return nil, fmt.Errorf("mpv_initialize: %w", err)
	}
	for _, p := range []struct {
		name   string
		format mpv.Format
	}{
		{"time-pos", mpv.FormatDouble}, {"duration", mpv.FormatDouble},
		{"demuxer-cache-duration", mpv.FormatDouble}, {"demuxer-cache-time", mpv.FormatDouble},
		{"paused-for-cache", mpv.FormatFlag}, {"eof-reached", mpv.FormatFlag},
		{"dwidth", mpv.FormatInt64}, {"dheight", mpv.FormatInt64},
		{"track-list", mpv.FormatNode},
	} {
		if err := core.ObserveProperty(0, p.name, p.format); err != nil {
			logDebugf("video.mpv.observe: property=%s err=%v", p.name, err)
		}
	}
	b := &mpvBackend{
		core: core, wake: make(chan struct{}, 1),
		closed: make(chan struct{}), eventsDone: make(chan struct{}),
		renderDone: make(chan struct{}),
	}
	ready := make(chan error, 1)
	go b.renderLoop(ready)
	if err := <-ready; err != nil {
		core.TerminateDestroy()
		return nil, err
	}
	return b, nil
}

// withCore runs fn with the live core, or returns false once it is gone.
func (b *mpvBackend) withCore(fn func(core *mpv.Mpv)) bool {
	b.life.RLock()
	defer b.life.RUnlock()
	if b.core == nil {
		return false
	}
	fn(b.core)
	return true
}

func (b *mpvBackend) signal() {
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

// renderLoop owns the render context on one locked OS thread.
func (b *mpvBackend) renderLoop(ready chan<- error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(b.renderDone)
	render, err := b.core.NewRenderContextSW()
	if err != nil {
		ready <- fmt.Errorf("mpv software renderer: %w", err)
		return
	}
	b.render = render
	// The callback runs on an mpv thread: it may only signal.
	render.SetUpdateCallback(b.signal)
	go b.eventLoop()
	ready <- nil
	for {
		select {
		case <-b.wake:
		case <-b.closed:
			b.shutdownRender(render)
			return
		}
		flags := render.Update()
		b.st.mu.Lock()
		want := flags&mpv.RenderUpdateFrame != 0 || b.st.redraw
		b.st.redraw = false
		width, height := mpvRenderSize(b.st.width, b.st.height)
		ready := b.st.accepting && b.st.loaded && width >= 2 && height >= 2
		if want && !ready {
			// A frame before the file is loaded or its size known: show
			// it once both are (markLoaded / the size event).
			b.st.deferred = true
		}
		b.st.mu.Unlock()
		switch {
		case !want:
		case ready:
			b.renderFrame(render, width, height)
		default:
			// libmpv's video output waits for every announced frame to
			// be rendered and stalls 200 ms per unrendered one ("render()
			// not being called or stuck"), twice per file open. Consume it
			// into a scratch buffer and drop the picture.
			b.discardFrame(render)
		}
	}
}

// mpvScratchEdge is the size of the throwaway render that releases a frame
// the view cannot use yet.
const mpvScratchEdge = 16

func (b *mpvBackend) discardFrame(render *mpv.RenderContext) {
	if b.scratch == nil {
		b.scratch = make([]byte, mpvScratchEdge*mpvScratchEdge*4)
	}
	if err := render.RenderSW(mpvScratchEdge, mpvScratchEdge, mpvScratchEdge*4, "rgb0", b.scratch); err != nil {
		logDebugf("video.mpv.discard: %v", err)
		return
	}
	render.ReportSwap()
}

func (b *mpvBackend) renderFrame(render *mpv.RenderContext, width, height int) {
	frame := b.frames.acquire(width, height)
	if err := render.RenderSW(width, height, frame.Stride, "rgb0", frame.Pix); err != nil {
		b.frames.release(frame)
		logWarnf("video.mpv.render: %v", err)
		return
	}
	render.ReportSwap()
	opaque(frame.Pix)
	b.frames.publish(frame)
	if b.notifyPending.CompareAndSwap(false, true) {
		if fn := b.notify.Load(); fn != nil && *fn != nil {
			(*fn)()
		}
	}
}

// eventLoop is the one goroutine that calls WaitEvent. Draining the queue
// also keeps mpv_set_property("pause") effective: a full queue stops it.
func (b *mpvBackend) eventLoop() {
	defer close(b.eventsDone)
	core := b.core
	for {
		select {
		case <-b.closed:
			return
		default:
		}
		ev := core.WaitEvent(1)
		if ev == nil {
			continue
		}
		switch ev.EventID {
		case mpv.EventShutdown:
			return
		case mpv.EventStart:
			b.st.mu.Lock()
			b.st.resetLocked()
			b.st.accepting = true
			b.st.mu.Unlock()
		case mpv.EventPropertyChange:
			b.applyProperty(ev.Property())
		case mpv.EventFileLoaded:
			b.markLoaded(core, true)
		case mpv.EventVideoReconfig:
			b.markLoaded(core, false)
		}
	}
}

// markLoaded reads the properties a new file needs straight from the core.
// mpv only reports an observed property when its value changes, so after
// beginLoad cleared the cache, a second clip with the same size, duration
// or tracks as the first never got them back: the render loop waited for a
// size forever and the view stayed on "loading". It runs on the event
// goroutine, never on the UI thread.
func (b *mpvBackend) markLoaded(core *mpv.Mpv, selectDecoder bool) {
	tracks, _ := core.GetProperty("track-list", mpv.FormatNode)
	list, hasTracks := tracks.([]any)
	if selectDecoder && hasTracks && runtime.GOOS != "windows" {
		b.chooseDecoder(core, list)
	}
	width, _ := core.GetProperty("dwidth", mpv.FormatInt64)
	height, _ := core.GetProperty("dheight", mpv.FormatInt64)
	duration, _ := core.GetProperty("duration", mpv.FormatDouble)
	b.st.mu.Lock()
	if !b.st.accepting {
		b.st.mu.Unlock()
		return
	}
	if w, ok := mpvInt(width); ok && w > 1 {
		b.st.width = w
	}
	if h, ok := mpvInt(height); ok && h > 1 {
		b.st.height = h
	}
	if d := mpvFloat(duration); d > 0 {
		b.st.duration = d
	}
	if hasTracks {
		b.st.audioTracks, b.st.videoTracks = mpvParseTracks(list)
	}
	b.st.loaded = true
	b.st.releaseDeferredLocked()
	b.st.mu.Unlock()
	b.signal()
}

// mpvSoftwareDecodePixels is the largest video decoded on the CPU; larger
// ones (1440p, 4K and up) use the copy-back hardware decoders.
const mpvSoftwareDecodePixels = 1920 * 1088

// mpvHardwareDecoders are tried in order; the copy-back variants keep
// VideoToolbox decoding and only copy the decoded planes back, which the
// software render API needs.
var mpvHardwareDecoders = []string{"auto-copy-safe", "auto-copy"}

// chooseDecoder turns on hardware decoding for this file only (it resets
// on the next loadfile) when its video track is too large for the CPU.
func (b *mpvBackend) chooseDecoder(core *mpv.Mpv, list []any) {
	if mpvSelectedVideoPixels(list) <= mpvSoftwareDecodePixels {
		return
	}
	for _, value := range mpvHardwareDecoders {
		err := core.SetPropertyString("file-local-options/hwdec", value)
		if err == nil {
			return
		}
		logDebugf("video.mpv.hwdec: %s err=%v", value, err)
	}
}

// mpvSelectedVideoPixels is width×height of the selected video track as the
// demuxer reports it, or 0 when unknown.
func mpvSelectedVideoPixels(list []any) int {
	for _, raw := range list {
		item, ok := raw.(map[string]any)
		if !ok || item["type"] != "video" || !mpvBool(item["selected"]) {
			continue
		}
		w, _ := mpvInt(item["demux-w"])
		h, _ := mpvInt(item["demux-h"])
		return w * h
	}
	return 0
}

// releaseDeferredLocked turns a frame update that arrived too early into a
// redraw once the file is loaded and its size known.
func (s *mpvState) releaseDeferredLocked() {
	if s.deferred && s.loaded && s.width > 1 && s.height > 1 {
		s.deferred = false
		s.redraw = true
	}
}

func (s *mpvState) resetLocked() {
	s.position, s.duration, s.cacheDur, s.cacheTime = 0, 0, 0, 0
	s.stalled, s.eof = false, false
	s.width, s.height = 0, 0
	s.audioTracks, s.videoTracks = nil, nil
	s.loaded, s.deferred, s.redraw = false, false, false
}

func (b *mpvBackend) applyProperty(p mpv.EventProperty) {
	b.st.mu.Lock()
	defer b.st.mu.Unlock()
	if !b.st.accepting {
		return
	}
	switch p.Name {
	case "time-pos":
		b.st.position = mpvFloat(p.Data)
	case "duration":
		b.st.duration = mpvFloat(p.Data)
	case "demuxer-cache-duration":
		b.st.cacheDur = mpvFloat(p.Data)
	case "demuxer-cache-time":
		b.st.cacheTime = mpvFloat(p.Data)
	case "paused-for-cache":
		b.st.stalled = mpvBool(p.Data)
	case "eof-reached":
		b.st.eof = mpvBool(p.Data)
	case "dwidth", "dheight":
		n, _ := mpvInt(p.Data)
		if p.Name == "dwidth" {
			b.st.width = n
		} else {
			b.st.height = n
		}
		if b.st.deferred {
			b.st.releaseDeferredLocked()
			if b.st.redraw {
				b.signal()
			}
		}
	case "track-list":
		list, _ := p.Data.([]any)
		b.st.audioTracks, b.st.videoTracks = mpvParseTracks(list)
	}
}

func mpvFloat(v any) float64 {
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0
		}
		return n
	case int64:
		return float64(n)
	}
	return 0
}

func mpvBool(v any) bool {
	switch f := v.(type) {
	case bool:
		return f
	case int:
		return f != 0
	case int32:
		return f != 0
	case int64:
		return f != 0
	}
	return false
}

// shutdownRender runs on the render thread. The event loop must leave
// before the core is destroyed; Wakeup unblocks WaitEvent.
func (b *mpvBackend) shutdownRender(render *mpv.RenderContext) {
	b.core.Wakeup()
	<-b.eventsDone
	render.Free()
	b.life.Lock()
	core := b.core
	b.core = nil
	b.render = nil
	b.life.Unlock()
	if core != nil {
		core.TerminateDestroy()
	}
}

// Read this only on the user's diagnostics request. hwdec is a requested
// policy; hwdec-current is the mode libmpv actually activated.
func (b *mpvBackend) decodeStatus() string {
	actual := ""
	b.withCore(func(core *mpv.Mpv) { actual = core.GetPropertyString("hwdec-current") })
	return mpvDecodeStatus(actual)
}

func mpvDecodeStatus(actual string) string {
	if actual == "" {
		actual = "unknown"
	}
	return "hwdec-current=" + actual + "; rendering=software (RGBA)"
}

func (b *mpvBackend) Name() string { return "libmpv" }

// SetFrameNotify registers fn to run, off the main thread, when a new frame is
// ready. Calls are coalesced until the next Frame.
func (b *mpvBackend) SetFrameNotify(fn func()) {
	b.notify.Store(&fn)
	b.notifyPending.Store(false)
}

// beginLoad drops the cached state of the previous file and ignores its late
// property events until mpv reports the next start-file.
func (b *mpvBackend) beginLoad() {
	b.st.mu.Lock()
	b.st.resetLocked()
	b.st.accepting = false
	b.st.mu.Unlock()
	b.frames.clear()
}

func (b *mpvBackend) Open(path string, at float64, playing bool) error {
	b.SetPlaying(playing)
	b.beginLoad()
	var opts []string
	if at > 0 {
		opts = append(opts, "start="+strconv.FormatFloat(at, 'f', 3, 64))
	}
	if !playing {
		opts = append(opts, "pause=yes")
	}
	cmd := []string{"loadfile", path, "replace", "-1"}
	if len(opts) > 0 {
		cmd = append(cmd, strings.Join(opts, ","))
	}
	var err error
	if !b.withCore(func(core *mpv.Mpv) { err = core.CommandAsync(0, cmd) }) {
		return fmt.Errorf("mpv closed")
	}
	if err != nil {
		return fmt.Errorf("mpv loadfile: %w", err)
	}
	// Keep pause synced even if loadfile options ignore pause on older cores.
	if !playing {
		b.SetPlaying(false)
	}
	return nil
}

func (b *mpvBackend) Close() error {
	b.stop.Do(func() {
		close(b.closed)
		b.withCore(func(core *mpv.Mpv) { core.Wakeup() })
		select {
		case <-b.renderDone:
		case <-time.After(2 * time.Second):
			logWarnf("video.mpv.close: timed out waiting for render loop shutdown")
		}
	})
	return nil
}

// Park unloads the file but keeps the libmpv core and software renderer.
func (b *mpvBackend) Park() {
	b.beginLoad()
	b.withCore(func(core *mpv.Mpv) { _ = core.CommandString("stop") })
}

// Frame returns the newest rendered frame. It never blocks on libmpv.
func (b *mpvBackend) Frame() image.Image {
	b.notifyPending.Store(false)
	if frame := b.frames.take(); frame != nil {
		return frame
	}
	return nil // not a typed nil: the session tests frame != nil
}

func (b *mpvBackend) setAsync(name string, value float64) {
	b.withCore(func(core *mpv.Mpv) {
		if err := core.SetPropertyAsync(name, 0, mpv.FormatDouble, value); err != nil {
			logDebugf("video.mpv.set: property=%s err=%v", name, err)
		}
	})
}

// Position is the cached playhead. At the end of a keep-open file mpv parks
// time-pos on the last frame, a frame short of the duration; report the
// duration so the session sees the end.
func (b *mpvBackend) Position() float64 {
	b.st.mu.Lock()
	defer b.st.mu.Unlock()
	if b.st.eof && b.st.duration > 0 {
		return b.st.duration
	}
	return b.st.position
}

func (b *mpvBackend) Duration() float64 {
	b.st.mu.Lock()
	defer b.st.mu.Unlock()
	return b.st.duration
}

func (b *mpvBackend) SetPlaying(playing bool) {
	// String form, not FormatFlag: the flag pointer used to be a stack slot
	// that a later call could overwrite before libmpv read it, so pause was
	// stored as false and the file kept playing.
	value := "yes"
	if playing {
		value = "no"
	}
	b.withCore(func(core *mpv.Mpv) {
		if err := core.SetPropertyString("pause", value); err != nil {
			logWarnf("video.mpv.pause: playing=%t err=%v", playing, err)
		}
	})
}

// Seek is asynchronous: mpv coalesces queued seeks, so a scrub never waits
// for the previous seek to finish on the UI thread.
func (b *mpvBackend) Seek(seconds float64) {
	b.st.mu.Lock()
	at := clampPlaybackTime(seconds, b.st.duration)
	b.st.eof = false
	b.st.mu.Unlock()
	b.setAsync("time-pos", at)
}

func (b *mpvBackend) SetVolume(volume float64) { b.setAsync("volume", volume*100) }

func (b *mpvBackend) SetSpeed(speed float64) {
	b.setAsync("speed", normalizedPlaybackSpeed(speed))
}

// FrameStep steps one frame and waits briefly for its picture and time, so
// the paused session takes the stepped frame instead of the previous one.
func (b *mpvBackend) FrameStep(direction int) (float64, error) {
	b.SetPlaying(false)
	command := "frame-step"
	if direction < 0 {
		command = "frame-back-step"
	}
	gen := b.frames.generation()
	before := b.Position()
	var err error
	if !b.withCore(func(core *mpv.Mpv) { err = core.CommandString(command) }) {
		return before, fmt.Errorf("mpv closed")
	}
	if err != nil {
		return before, fmt.Errorf("mpv %s: %w", command, err)
	}
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		if b.frames.generation() != gen && b.Position() != before {
			break
		}
		time.Sleep(4 * time.Millisecond)
	}
	return b.Position(), nil
}

func (b *mpvBackend) Buffered() float64 {
	b.st.mu.Lock()
	defer b.st.mu.Unlock()
	pos := b.st.position
	buf := pos + b.st.cacheDur
	if b.st.cacheTime > buf {
		buf = b.st.cacheTime
	}
	if dur := b.st.duration; dur > 0 && buf > dur {
		buf = dur
	}
	if buf < pos {
		buf = pos
	}
	return buf
}

func (b *mpvBackend) Stalled() bool {
	b.st.mu.Lock()
	defer b.st.mu.Unlock()
	return b.st.stalled
}

func (b *mpvBackend) AudioTracks() []playbackTrack {
	b.st.mu.Lock()
	defer b.st.mu.Unlock()
	return append([]playbackTrack(nil), b.st.audioTracks...)
}

func (b *mpvBackend) VideoTracks() []playbackTrack {
	b.st.mu.Lock()
	defer b.st.mu.Unlock()
	return append([]playbackTrack(nil), b.st.videoTracks...)
}

func (b *mpvBackend) SelectAudio(id int) error { return b.selectMPVTrack("aid", id, true) }

func (b *mpvBackend) SelectVideo(id int) error { return b.selectMPVTrack("vid", id, false) }

func (b *mpvBackend) selectMPVTrack(prop string, id int, audio bool) error {
	var err error
	if !b.withCore(func(core *mpv.Mpv) { err = core.SetProperty(prop, mpv.FormatInt64, int64(id)) }) {
		return fmt.Errorf("mpv closed")
	}
	if err != nil {
		return err
	}
	// Show the choice now; the track-list event confirms it shortly.
	b.st.mu.Lock()
	tracks := b.st.videoTracks
	if audio {
		tracks = b.st.audioTracks
	}
	for i := range tracks {
		tracks[i].Selected = tracks[i].ID == id
	}
	b.st.mu.Unlock()
	return nil
}

func mpvParseTracks(list []any) (audio, video []playbackTrack) {
	audioN, videoN := 0, 0
	for _, raw := range list {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		kind, _ := item["type"].(string)
		id, ok := mpvInt(item["id"])
		if !ok {
			continue
		}
		selected := mpvBool(item["selected"])
		switch kind {
		case "audio":
			audioN++
			audio = append(audio, playbackTrack{ID: id, Label: mpvTrackLabel("音轨", audioN, item), Selected: selected})
		case "video":
			videoN++
			video = append(video, playbackTrack{ID: id, Label: mpvTrackLabel("画质", videoN, item), Selected: selected})
		}
	}
	return audio, video
}

func mpvInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	default:
		return 0, false
	}
}

func mpvTrackLabel(fallback string, n int, item map[string]any) string {
	title, _ := item["title"].(string)
	lang, _ := item["lang"].(string)
	codec, _ := item["codec"].(string)
	label := strings.TrimSpace(title)
	if label == "" {
		label = strings.TrimSpace(lang)
	}
	if label == "" {
		label = strings.TrimSpace(codec)
	}
	if w, ok := mpvInt(item["demux-w"]); ok && w > 0 {
		if h, ok := mpvInt(item["demux-h"]); ok && h > 0 {
			size := fmt.Sprintf("%d×%d", w, h)
			if label == "" {
				label = size
			} else {
				label += " " + size
			}
		}
	}
	if label == "" {
		return fmt.Sprintf("%s %d", fallback, n)
	}
	return label
}
