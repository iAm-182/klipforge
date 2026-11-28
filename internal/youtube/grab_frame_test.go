package youtube

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestGrabVideoFrameStrict_DistinctMD5AndNeverReturnsPoster(t *testing.T) {
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg tidak tersedia di PATH untuk test GrabVideoFrameStrict")
	}

	dir := t.TempDir()
	// Generate a 20s synthetic MP4 with changing video content every second (testsrc2)
	vidPath := filepath.Join(dir, "sample.mp4")
	gen := exec.Command(ffmpegPath,
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=5:duration=20",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-preset", "ultrafast",
		vidPath,
	)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("failed generating synthetic test MP4: %v (%s)", err, string(out))
	}

	client := &Client{}

	// 1. Two seeks 15s apart MUST return different MD5s and IsPoster == false
	f1 := filepath.Join(dir, "f1.jpg")
	f2 := filepath.Join(dir, "f2.jpg")
	r1, err := client.GrabVideoFrameStrict(context.Background(), vidPath, 2.0, f1)
	if err != nil {
		t.Fatalf("GrabVideoFrameStrict(2s) failed: %v", err)
	}
	r2, err := client.GrabVideoFrameStrict(context.Background(), vidPath, 17.0, f2)
	if err != nil {
		t.Fatalf("GrabVideoFrameStrict(17s) failed: %v", err)
	}
	if r1.IsPoster || r2.IsPoster {
		t.Fatalf("strict grab must never report IsPoster=true: r1=%+v r2=%+v", r1, r2)
	}
	if r1.MD5 == "" || r2.MD5 == "" || r1.MD5 == r2.MD5 {
		t.Fatalf("expected distinct non-empty MD5 for 2s vs 17s seeks, got r1=%q r2=%q", r1.MD5, r2.MD5)
	}
	if r1.Bytes <= 1024 || r2.Bytes <= 1024 {
		t.Fatalf("expected real JPEG bytes > 1024, got r1=%d r2=%d", r1.Bytes, r2.Bytes)
	}

	// 2. Broken/missing media MUST return explicit error and MUST NOT write a poster file
	badDest := filepath.Join(dir, "bad.jpg")
	if _, err := client.GrabVideoFrameStrict(context.Background(), filepath.Join(dir, "missing.mp4"), 5.0, badDest); err == nil {
		t.Fatalf("expected error on missing video source, got nil")
	}
	if _, statErr := os.Stat(badDest); !os.IsNotExist(statErr) {
		t.Fatalf("strict grab must not leave output file on error")
	}
}
