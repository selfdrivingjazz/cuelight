package screenshot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"

	"github.com/selfdrivingjazz/cuelight/internal/control/preview"
)

type fakeJobs struct {
	job       preview.ScreenshotJob
	completed preview.Completion
	bytes     []byte
}

func (f *fakeJobs) Next(context.Context) (preview.ScreenshotJob, bool, error) {
	return f.job, f.job.ID != "" && f.job.Status == preview.StatusQueued, nil
}
func (f *fakeJobs) Claim(context.Context, string) (preview.ScreenshotJob, error) {
	f.job.Status = preview.StatusClaimed
	return f.job, nil
}
func (f *fakeJobs) Complete(_ context.Context, _ string, c preview.Completion) (preview.ScreenshotJob, error) {
	f.completed = c
	f.job.Status = c.Status
	return f.job, nil
}
func (f *fakeJobs) CompletePNG(_ context.Context, _ string, digest string, body []byte) (preview.ScreenshotJob, error) {
	f.bytes = body
	f.completed = preview.Completion{Status: preview.StatusCompleted, ArtifactDigest: digest, MediaType: "image/png"}
	f.job.Status = preview.StatusCompleted
	return f.job, nil
}

type fakeCapture struct {
	bytes []byte
	err   error
}

func (f fakeCapture) Capture(context.Context) ([]byte, error) { return f.bytes, f.err }

func TestRunOnceUploadsExactPNGAndCompletes(t *testing.T) {
	const pngData = "\x89PNG\r\n\x1a\n\x00\x00\x00\x0dIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89\x00\x00\x00\x0dIDAT\x08\xd7c\xf8\xcf\xc0\xf0\x1f\x00\x05\x00\x01\xff\x89\x99=\x1d\x00\x00\x00\x00IEND\xaeB\x60\x82"
	jobs := &fakeJobs{job: preview.ScreenshotJob{ID: "job", NodeID: "node", Status: preview.StatusQueued}}
	exec, err := New(Config{NodeID: "node", MaxBytes: 1 << 20}, jobs, fakeCapture{bytes: []byte(pngData)})
	if err != nil {
		t.Fatal(err)
	}
	ok, err := exec.RunOnce(context.Background())
	if err != nil || !ok {
		t.Fatalf("run: ok=%v err=%v", ok, err)
	}
	if jobs.completed.Status != preview.StatusCompleted || string(jobs.bytes) != pngData {
		t.Fatalf("completion=%#v bytes=%d", jobs.completed, len(jobs.bytes))
	}
	sum := sha256.Sum256(jobs.bytes)
	if jobs.completed.ArtifactDigest != hex.EncodeToString(sum[:]) {
		t.Fatal("completion digest differs from uploaded bytes")
	}
	jobs.job.Status, jobs.bytes = preview.StatusQueued, nil
	exec.MaxBytes = int64(len(pngData) - 1)
	if _, err := exec.RunOnce(context.Background()); !errors.Is(err, ErrCaptureTooLarge) || jobs.bytes != nil || jobs.job.Status != preview.StatusFailed {
		t.Fatalf("oversized capture: status=%s, err=%v", jobs.job.Status, err)
	}
}

func TestRunOnceUnsupportedIsTerminalWithoutImage(t *testing.T) {
	jobs := &fakeJobs{job: preview.ScreenshotJob{ID: "job", NodeID: "node", Status: preview.StatusQueued}}
	exec, err := New(Config{NodeID: "node"}, jobs, fakeCapture{err: ErrUnsupported})
	if err != nil {
		t.Fatal(err)
	}
	_, err = exec.RunOnce(context.Background())
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("run err=%v", err)
	}
}
