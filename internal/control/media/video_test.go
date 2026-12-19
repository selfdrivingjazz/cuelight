package media

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/selfdrivingjazz/cuelight/internal/media/localcas"
)

func TestVideoProfileReusesOnlySeekableLowRateOriginal(t *testing.T) {
	probe := NewFileProbe("", "")
	if probe.ffmpeg == "" || probe.ffprobe == "" {
		t.Skip("ffmpeg and ffprobe required")
	}
	cas, err := localcas.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	worker := VideoWorker{CAS: cas, Probe: probe, TempDir: t.TempDir()}
	for _, test := range []struct {
		name, fps, gop string
		reuse          bool
	}{
		{"efficient", "30", "60", true},
		{"high frame rate", "60", "60", false},
		{"long seek", "30", "120", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "original.mp4")
			cmd := exec.CommandContext(ctx, probe.ffmpeg, "-v", "error", "-f", "lavfi", "-i", "color=s=128x72:r="+test.fps, "-t", "3", "-c:v", "libx264", "-g", test.gop, "-threads", "1", "-movflags", "+faststart", path)
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("create original: %s: %v", output, err)
			}
			file, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			obj, err := cas.Put(file, "")
			if err != nil {
				t.Fatal(err)
			}
			job := VideoJob{Profile: "720p", Source: Artifact{Digest: obj.Digest, MediaType: "video/mp4", Size: obj.Size, Metadata: probe.Probe(ctx, path, "video/mp4")}}
			out, err := worker.encode(ctx, job, obj)
			if err != nil || (obj.Digest == out.Digest) != test.reuse {
				t.Fatalf("expected reuse=%t, got %+v: %v", test.reuse, out, err)
			}
			encoded, err := cas.Stat(out.Digest)
			if err != nil || *out.Metadata.DurationSeconds != 3 || !worker.reusable(ctx, encoded, 3) {
				t.Fatalf("rendition must be seekable at <=30fps and match source timing: %+v: %v", out, err)
			}
		})
	}
}
