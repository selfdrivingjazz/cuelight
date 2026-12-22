package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/selfdrivingjazz/cuelight/internal/client"
	"github.com/selfdrivingjazz/cuelight/internal/control/app"
	"github.com/selfdrivingjazz/cuelight/internal/control/composition"
	"github.com/selfdrivingjazz/cuelight/internal/control/media"
	"github.com/selfdrivingjazz/cuelight/internal/control/store"
	"github.com/selfdrivingjazz/cuelight/internal/media/localcas"
)

func TestMediaIngestFullStack(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is needed to generate a video")
	}
	db, config := newControlIntegration(t)
	ctx := context.Background()
	dir := t.TempDir()
	config.MediaRoots = []string{dir}
	config.FFmpegPath = ffmpeg
	handler, err := composition.HandlerFactory(app.Runtime{Config: config, Database: db})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = "192.0.2.10:40000"
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	api, err := client.New(server.URL, "", server.Client(), client.AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "clip.mp4")
	output, err := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-f", "lavfi", "-i", "color=s=64x32:r=4",
		"-f", "lavfi", "-i", "anullsrc=r=44100", "-t", "1.25", "-c:v", "mpeg4", "-c:a", "aac", path).CombinedOutput()
	if err != nil {
		t.Fatalf("generate test media: %v: %s", err, output)
	}
	create := func(asset client.Asset, key string) {
		t.Helper()
		_, err := api.CreateMedia(ctx, media.MediaInput{Title: asset.Name, AssetID: asset.ID, Playback: media.Playback{Fit: "fit", Volume: 100}}, key)
		if err != nil {
			t.Fatal(err)
		}
	}
	assertMetadata := func(asset client.Asset, known bool) {
		t.Helper()
		item, found, err := api.MediaForAsset(ctx, asset.ID)
		if err != nil || !found {
			t.Fatalf("read media: %v (found %v)", err, found)
		}
		if known {
			if item["durationSeconds"] != 1.25 || item["width"] != float64(64) || item["height"] != float64(32) || item["videoCodec"] != "mpeg4" || item["audioCodec"] != "aac" {
				t.Fatalf("incorrect metadata: %+v", item)
			}
		} else if value, exists := item["durationSeconds"]; !exists || value != nil {
			t.Fatalf("expected explicit null duration: %+v", item)
		}
	}
	local, err := api.RegisterLocalAsset(ctx, path, "register-local-clip")
	if err != nil {
		t.Fatal(err)
	}
	create(local, "create-local-media")
	assertMetadata(local, true)

	// Drain the real post-commit queue. A small MPEG-4 Part 2 clip needs
	// H.264 but neither an upscale nor a second encode for a larger screen.
	repo, err := store.New(db)
	if err != nil {
		t.Fatal(err)
	}
	cas, err := localcas.New(config.CASPath)
	if err != nil {
		t.Fatal(err)
	}
	worker := media.VideoWorker{Repository: repo, CAS: cas, Probe: media.NewFileProbe("", ffmpeg), TempDir: dir}
	for {
		job, err := repo.ClaimVideoJob(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if job == nil {
			break
		}
		if err := worker.Process(ctx, *job); err != nil {
			t.Fatal(err)
		}
	}
	item, err := repo.UploadedVideo(ctx, local.Artifact.Digest)
	if err != nil || item.Thumbnail == nil || len(item.Renditions) != 1 || item.Renditions[0].Profile != "720p" {
		t.Fatalf("missing or duplicate video derivatives: %+v, %v", item, err)
	}
	rendition := item.Renditions[0]
	obj, err := cas.Stat(rendition.Digest)
	if err != nil || obj.Size != rendition.Size || obj.Digest == local.Artifact.Digest {
		t.Fatalf("incorrect encoded object %+v: %v", obj, err)
	}
	encoded := worker.Probe.Probe(ctx, obj.Path, rendition.MediaType)
	if encoded.DurationSeconds == nil || *encoded.DurationSeconds != 1.25 ||
		encoded.VideoCodec != "h264" || encoded.AudioCodec != "aac" || rendition.Width != 64 || rendition.Height != 32 {
		t.Fatalf("timing, dimensions or codecs changed: %+v %+v", encoded, rendition)
	}
	assertMetadata(local, true)

	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	end, err := file.Seek(0, io.SeekEnd)
	if err != nil {
		t.Fatal(err)
	}
	// A sparse free atom makes a valid MP4 larger than the default PATCH limit
	// without encoding or storing a long test video.
	const pad = 17 << 20
	var atom [8]byte
	binary.BigEndian.PutUint32(atom[:4], pad)
	copy(atom[4:], "free")
	if _, err := file.Write(atom[:]); err != nil {
		t.Fatal(err)
	}
	length := end + pad
	if err := file.Truncate(length); err != nil {
		t.Fatal(err)
	}
	const key = "upload-clip-resume"
	upload, err := api.CreateUpload(ctx, "large.mp4", length, "video/mp4", key)
	if err != nil {
		t.Fatal(err)
	}
	const partial = 3333
	if _, err := api.AppendUpload(ctx, upload.ID, 0, partial, io.NewSectionReader(file, 0, partial)); err != nil {
		t.Fatal(err)
	}
	asset, err := api.UploadAsset(ctx, "large.mp4", "video/mp4", length, io.NewSectionReader(file, 0, length), key)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, io.NewSectionReader(file, 0, length)); err != nil {
		t.Fatal(err)
	}
	if digest := fmt.Sprintf("%x", hash.Sum(nil)); asset.Artifact.Digest != digest || asset.Artifact.Size != length {
		t.Fatalf("uploaded %d bytes with digest %s, want %d bytes with digest %s", asset.Artifact.Size, asset.Artifact.Digest, length, digest)
	}
	if replay, err := api.UploadAsset(ctx, "large.mp4", "video/mp4", length, nil, key); err != nil || replay.ID != asset.ID {
		t.Fatalf("completed replay: %+v, %v", replay, err)
	}
	create(asset, "create-upload-media")
	var snapshots int
	if err := db.QueryRow(`SELECT count(*) FROM media_imports WHERE entry_point='cli' AND
 (asset_id=$1 AND filename='clip.mp4' AND upload_id IS NULL OR asset_id=$2 AND filename='large.mp4' AND upload_id IS NOT NULL)
 AND digest IS NOT NULL AND size_bytes>0`, local.ID, asset.ID).Scan(&snapshots); err != nil || snapshots != 4 {
		t.Fatalf("local registration and resumed CLI upload: %d import snapshots: %v", snapshots, err)
	}
	assertMetadata(asset, true)

	// This has an MP4 signature but no playable streams. Optional probing must
	// not prevent certification and registration under the existing MIME policy.
	const invalid = "\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom"
	invalidAsset, err := api.UploadAsset(ctx, "damaged.mp4", "video/mp4", int64(len(invalid)), strings.NewReader(invalid), "upload-damaged-clip")
	if err != nil {
		t.Fatal(err)
	}
	create(invalidAsset, "create-damaged-media")
	assertMetadata(invalidAsset, false)

	// Simulate media that was present before the migration.
	if _, err := db.ExecContext(ctx, `UPDATE artifacts SET duration_seconds = NULL, width = NULL, height = NULL, video_codec = NULL, audio_codec = NULL WHERE digest = $1`, asset.Artifact.Digest); err != nil {
		t.Fatal(err)
	}
	assertMetadata(asset, false)
	values := map[string]string{
		"CUELIGHT_CONTROL_DATABASE_URL": config.DatabaseURL,
		"CUELIGHT_CONTROL_CAS_PATH":     config.CASPath,
		"CUELIGHT_CONTROL_FFPROBE_PATH": filepath.Join(dir, "no-ffprobe"),
		"CUELIGHT_CONTROL_FFMPEG_PATH":  ffmpeg,
	}
	lookup := func(name string) (string, bool) { value, ok := values[name]; return value, ok }
	for _, want := range []string{"Recorded: 1; unknown: 1\n", "Recorded: 0; unknown: 1\n"} {
		var stdout, stderr bytes.Buffer
		code := run(ctx, []string{"media", "probe", "--missing"}, lookup, &stdout, &stderr)
		if code != 0 || stdout.String() != want {
			t.Fatalf("backfill exit %d: %q (stderr %q), want %q", code, stdout.String(), stderr.String(), want)
		}
		assertMetadata(asset, true)
	}
}
