package main

import (
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

func TestPlatformDecodeRequestMatchesOutputPipeline(t *testing.T) {
	for goos, want := range map[string]string{"windows": "d3d11va", "darwin": "videotoolbox", "linux": ""} {
		accel := ffmpegHWAccel(goos)
		if accel != want {
			t.Fatalf("%s requests %q, want %q", goos, accel, want)
		}
		args := playbackArgs("clip.mp4", 0, 0, accel, 1920)
		i := slices.Index(args, "-hwaccel")
		if want == "" && i != -1 || want != "" && (i < 0 || args[i+1] != want || i >= slices.Index(args, "-i")) {
			t.Fatalf("%s: %v", goos, args)
		}
		if slices.Contains(args, "-hwaccel_output_format") || !slices.Contains(args, "rgba") {
			t.Fatalf("unexpected hardware-surface presentation on %s", goos)
		}
	}
}

// Feed a real synthetic clip through FFmpeg, with the Windows request on
// a non-Windows host (where D3D11 cannot be selected), or a deliberately
// unavailable accelerator on Windows. Startup must retry in software once,
// produce each frame exactly once and stop. This does not emulate a GPU.
func TestUnavailableHardwareDecoderFallsBackForWholeClip(t *testing.T) {
	tool, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg unavailable")
	}
	path := filepath.Join(t.TempDir(), "four.mp4")
	if out, err := exec.Command(tool, "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=size=96x64:rate=4:duration=1", "-c:v", "mpeg4", path).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	d := newFFmpegDecoder(path)
	defer d.Close()
	d.hwaccel = ffmpegHWAccel("windows")
	if runtime.GOOS == "windows" {
		d.hwaccel = "unavailable-for-test"
	}
	d.plain = false
	for i := 0; i < 4; i++ {
		f, err := d.Next()
		if err != nil || f.Image == nil {
			t.Fatalf("frame %d: %v", i, err)
		}
	}
	if _, err := d.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF, got %v", err)
	}
	if !d.softwareOnly() {
		t.Fatal("did not fall back to software")
	}
	b := &ffmpegBackend{decoder: d}
	if b.decodeStatus() != "software decoding; output=RGBA" {
		t.Fatal(b.decodeStatus())
	}
}
