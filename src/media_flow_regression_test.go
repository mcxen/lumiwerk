package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/egoist/mygo/ui"
)

// Exercise the actual next/back commands with seeded, decoded neighbors. A
// resident neighbor should not turn into a placeholder on the first frame.
func TestLargeViewBackKeepsDecodedNeighbor(t *testing.T) {
	root := navTree(t)
	a, te, _ := navApp(t, root)
	a.openLargeImage(a.visibleIndexOf(filepath.Join(root, "b.png")))
	for _, name := range []string{"a.png", "b.png", "c.png"} {
		item := a.visibleItem(a.visibleIndexOf(filepath.Join(root, name)))
		bmp, err := decodeLargeBitmap(item.Path, 1600)
		if err != nil {
			t.Fatal(err)
		}
		item.Large = bmp
	}
	saved := a.currentItem().Large
	a.nextImage()
	a.prevImage()
	if a.currentItem().Large != saved {
		t.Fatal("next/back discarded the already decoded current photo")
	}
	te.Frame()
	a.closeLargeImage()
	for i := range a.Items {
		if a.Items[i].Large != nil {
			t.Fatal("exit kept a full-size bitmap")
		}
	}
}

// Run a successful process to EOF. Linux cannot run VideoToolbox, so start
// a software process and then exercise the same retry-eligible decoder
// state as a successful hardware attempt; the PAM output and EOF are real.
func TestFFmpegSuccessfulStreamEndsOnce(t *testing.T) {
	tool, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg unavailable")
	}
	path := filepath.Join(t.TempDir(), "ten.mp4")
	if out, err := exec.Command(tool, "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=size=96x64:rate=10:duration=1", "-c:v", "mpeg4", path).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	d := newFFmpegDecoder(path)
	defer d.Close()
	d.plain = true
	if err := d.start(); err != nil {
		t.Fatal(err)
	}
	d.plain = false
	for count := 0; ; count++ {
		_, err := d.Next()
		if errors.Is(err, io.EOF) {
			if count != 10 {
				t.Fatalf("decoded %d frames for a 10-frame clip", count)
			}
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if count >= 25 {
			t.Fatal("stream did not end")
		}
	}
}

func TestPausedStillInvalidatedByPlaybackCommands(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for label, act := range map[string]func(*appState){
		"timeline": func(a *appState) { a.seekVideo(5) },
		"tray":     func(a *appState) { a.traySeek(3) },
		"step":     func(a *appState) { a.stepVideo(1) },
		"resume":   func(a *appState) { a.playVideo() },
		"park":     func(a *appState) { a.parkVideo(); a.cancelVideoParkTimer() },
	} {
		t.Run(label, func(t *testing.T) {
			a := fakeVideoState(&fakePlaybackBackend{duration: 120})
			v := a.Video
			token := v.stillToken
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			v.stillCancel = cancel
			v.Still = ui.NewBitmap(image.NewRGBA(image.Rect(0, 0, 2, 2)))
			act(a)
			if token == v.stillToken || v.Still != nil || ctx.Err() == nil {
				t.Fatal("previous paused frame or extraction survived")
			}
		})
	}
}

func TestLargeBrowseRapidNavigationBoundsWork(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	h := newNavHarness(t)
	a := &appState{Chosen: -1, LargeIndex: -1}
	dir := t.TempDir()
	for i := 0; i < 36; i++ {
		name := fmt.Sprintf("%02d.png", i)
		path := filepath.Join(dir, name)
		writePNG(t, path)
		a.Items = append(a.Items, mediaItem{Path: path, Name: name, Decoded: true, InfoLoaded: true})
		a.Visible = append(a.Visible, i)
	}
	release := make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	var calls atomic.Int32
	a.largeDecode = func(path string, edge int) (*ui.Bitmap, error) {
		calls.Add(1)
		<-release
		return decodeLargeBitmap(path, edge)
	}
	a.openLargeImage(1)
	for i := 0; i < 30; i++ {
		a.nextImage()
	}
	if a.largeActive != maxLargeDecodes {
		t.Fatalf("rapid navigation started %d active tasks", a.largeActive)
	}
	once.Do(func() { close(release) })
	h.drain(t, nil, func() bool { return a.largeActive == 0 })
	if got := calls.Load(); got != 6 {
		t.Fatalf("got %d decodes, want only first and final windows (6)", got)
	}
	for i, it := range a.Items {
		if (it.Large != nil) != a.largeNeighborWanted(i) || it.LargeLoading {
			t.Fatalf("item %d resident=%v loading=%v", i, it.Large != nil, it.LargeLoading)
		}
	}
	t.Logf("30 next commands: %d decodes, %d active limit", calls.Load(), maxLargeDecodes)
}

func TestTransparentPanoramaFitsLongEdge(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alpha.png")
	s := image.NewNRGBA(image.Rect(0, 0, 3200, 100))
	for y := 0; y < 100; y++ {
		for x := 1600; x < 3200; x++ {
			s.SetNRGBA(x, y, color.NRGBA{R: 255, A: 255})
		}
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(f, s); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := decodeLargeImage(path, 1600)
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if got.Bounds() != image.Rect(0, 0, 1600, 50) {
		t.Fatalf("bounds %v", got.Bounds())
	}
	_, _, _, clear := got.At(10, 10).RGBA()
	r, _, _, solid := got.At(1200, 10).RGBA()
	if clear != 0 || solid != 0xffff || r < 65000 {
		t.Fatalf("alpha/color changed, %d %d %d", clear, solid, r)
	}
}
