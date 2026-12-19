package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/appassets"
	"github.com/selfdrivingjazz/cuelight/internal/media/localcas"
)

// Renditions share the authored ID and source timeline, not the source bytes.
type Rendition struct {
	Profile   string `json:"profile"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
	MediaType string `json:"mediaType"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
}

type VideoJob struct {
	Source    Artifact
	Profile   string
	Lease     time.Time
	HasPoster bool
}

type VideoRepository interface {
	ClaimVideoJob(context.Context) (*VideoJob, error)
	FinishVideoJob(context.Context, VideoJob, Artifact) error
}

type VideoWorker struct {
	Repository VideoRepository
	CAS        CAS
	Probe      FileProbe
	TempDir    string
}

// Run drains committed uploads and the migration backlog one file at a time.
// No upload transaction, SQL connection or HTTP request waits for an encode.
func (w VideoWorker) Run(ctx context.Context) {
	if w.Probe.ffmpeg == "" {
		slog.Warn("video posters and renditions require ffmpeg")
		return
	}
	for ctx.Err() == nil {
		job, err := w.Repository.ClaimVideoJob(ctx)
		if err != nil {
			slog.Warn("claim video job", "error", err)
		}
		if job == nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
				continue
			}
		}
		if err := w.Process(ctx, *job); err != nil && ctx.Err() == nil {
			slog.Warn("generate video derivative", "digest", job.Source.Digest, "profile", job.Profile, "error", err)
		}
	}
}

func (w VideoWorker) Process(ctx context.Context, job VideoJob) error {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Minute)
	defer cancel()
	if job.Profile == "poster" && job.HasPoster {
		return w.Repository.FinishVideoJob(ctx, job, Artifact{})
	}
	source, err := w.CAS.Stat(job.Source.Digest)
	if err != nil {
		return err
	}
	if source.Size != job.Source.Size {
		return ErrArtifactUnavailable
	}
	meta := job.Source.Metadata
	if meta.DurationSeconds == nil || meta.Width == nil || meta.Height == nil {
		meta = w.Probe.Probe(ctx, source.Path, job.Source.MediaType)
	}
	var result Artifact
	if job.Profile == "poster" {
		result, err = w.poster(ctx, source.Path, meta)
	} else {
		if meta.DurationSeconds == nil || meta.Width == nil || meta.Height == nil {
			return ErrMediaUncertified
		}
		job.Source.Metadata = meta
		result, err = w.encode(ctx, job, source)
	}
	if err != nil {
		return err
	}
	return w.Repository.FinishVideoJob(ctx, job, result)
}

func videoInput(path string) []string {
	return []string{"-nostdin", "-v", "error", "-protocol_whitelist", "file", "-format_whitelist", probeFormats, "-threads", "2", "-filter_threads", "2", "-i", path, "-map", "0:V:0", "-map_metadata", "-1", "-map_chapters", "-1"}
}

func (w VideoWorker) poster(ctx context.Context, path string, meta FileMetadata) (Artifact, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	args := videoInput(path)
	scale := fmt.Sprintf("scale='min(iw,%d)':'min(ih,%d)':force_original_aspect_ratio=decrease", ThumbnailMaxEdge, ThumbnailMaxEdge)
	args = append(args, "-frames:v", "1", "-vf", scale, "-q:v", "4", "-threads", "1", "-f", "image2pipe", "-c:v", "mjpeg")
	// Skip opening fades, but still capture single-frame or audio-heavy clips.
	var seek []string
	if meta.DurationSeconds != nil {
		seek = []string{"-ss", fmt.Sprintf("%.6f", min(3, *meta.DurationSeconds/10))}
	}
	data, err := exec.CommandContext(ctx, w.Probe.ffmpeg, append(append(args, seek...), "pipe:1")...).Output()
	if err == nil && len(data) == 0 && len(seek) > 0 {
		data, err = exec.CommandContext(ctx, w.Probe.ffmpeg, append(args, "pipe:1")...).Output()
	}
	if err != nil {
		return Artifact{}, fmt.Errorf("extract poster: %w", err)
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return Artifact{}, err
	}
	obj, err := w.CAS.Put(bytes.NewReader(data), "")
	return Artifact{Digest: obj.Digest, Size: obj.Size, MediaType: ThumbnailMediaType, State: ArtifactReady, Metadata: FileMetadata{Width: &cfg.Width, Height: &cfg.Height}}, err
}

func (w VideoWorker) encode(ctx context.Context, job VideoJob, source localcas.Object) (Artifact, error) {
	meta := job.Source.Metadata
	long, short := max(*meta.Width, *meta.Height), min(*meta.Width, *meta.Height)
	width, height, kbps := 1280, 720, 2000
	if job.Profile == "1080p" {
		if long <= width && short <= height {
			return Artifact{}, nil // The 720p choice already covers the source.
		}
		width, height, kbps = 1920, 1080, 4000
	}
	seconds := *meta.DurationSeconds
	if long <= width && short <= height && job.Source.MediaType == "video/mp4" && meta.VideoCodec == "h264" && (meta.AudioCodec == "" || meta.AudioCodec == "aac") && source.Size <= appassets.MaxAssetBytes && float64(source.Size)*8 <= seconds*float64(kbps+128)*1000 && w.reusable(ctx, source, seconds) {
		return job.Source, nil
	}
	// Downscaling a lean 1080p original should not grow the download. Leave
	// room for muxing, audio and rate variation within the smaller budget.
	budget := min(source.Size, int64(appassets.MaxAssetBytes))
	if capKbps := float64(budget)*8*0.9/seconds/1000 - 128; capKbps < float64(kbps) {
		kbps = max(256, int(capKbps))
	}
	if *meta.Width < *meta.Height {
		width, height = height, width
	}
	scale := fmt.Sprintf("scale='min(iw,%d)':'min(ih,%d)':force_original_aspect_ratio=decrease:force_divisible_by=2", width, height)
	dir, err := os.MkdirTemp(w.TempDir, "video-*")
	if err != nil {
		return Artifact{}, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "video.mp4")
	// Keep native cadence below 30 fps. Clamp AAC padding at the authored
	// duration so repeats do not drift by a partial audio packet per pass.
	args := append(videoInput(source.Path), "-map", "0:a:0?", "-t", fmt.Sprintf("%.6f", seconds),
		"-vf", scale, "-fpsmax", "30", "-pix_fmt", "yuv420p", "-c:v", "libx264", "-preset", "veryfast",
		"-threads", "4", "-g", "60", "-force_key_frames", "expr:gte(t,n_forced*2)",
		"-b:v", strconv.Itoa(kbps)+"k", "-maxrate", strconv.Itoa(kbps*6/5)+"k", "-bufsize", strconv.Itoa(2*kbps)+"k",
		"-c:a", "aac", "-ac", "2", "-b:a", "128k", "-movflags", "+faststart", "-fs", strconv.Itoa(appassets.MaxAssetBytes), path)
	if err := exec.CommandContext(ctx, w.Probe.ffmpeg, args...).Run(); err != nil {
		return Artifact{}, fmt.Errorf("encode %s: %w", job.Profile, err)
	}
	out := w.Probe.Probe(ctx, path, "video/mp4")
	if out.DurationSeconds == nil || math.Abs(*out.DurationSeconds-seconds) > 1.0/30+0.001 || out.VideoCodec != "h264" || out.Width == nil || out.Height == nil || (meta.AudioCodec != "" && out.AudioCodec != "aac") {
		return Artifact{}, errors.New("encoded video did not preserve the source timeline and tracks")
	}
	file, err := os.Open(path)
	if err != nil {
		return Artifact{}, err
	}
	defer file.Close()
	obj, err := (StreamCopier{}).Copy(ctx, w.CAS, file, appassets.MaxAssetBytes)
	return Artifact{Digest: obj.Digest, Size: obj.Size, MediaType: "video/mp4", State: ArtifactReady, Metadata: out}, err
}

// Reuse only faststart, 8-bit 4:2:0 originals with bounded cadence and seeks.
// If ffprobe cannot certify the keyframes, generate a known-good copy.
func (w VideoWorker) reusable(ctx context.Context, source localcas.Object, duration float64) bool {
	if w.Probe.ffprobe == "" || !fastStart(source.Path, source.Size) {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, w.Probe.ffprobe, "-v", "error", "-protocol_whitelist", "file", "-format_whitelist", probeFormats, "-select_streams", "V:0", "-skip_frame", "nokey", "-threads", "2", "-show_entries", "stream=pix_fmt,r_frame_rate:frame=best_effort_timestamp_time", "-of", "json", "-i", source.Path)
	var data probeOutput
	cmd.Stdout = &data
	var info struct {
		Streams []struct {
			Format string `json:"pix_fmt"`
			Rate   string `json:"r_frame_rate"`
		}
		Frames []struct {
			Time string `json:"best_effort_timestamp_time"`
		}
	}
	if cmd.Run() != nil || json.Unmarshal(data.buffer.Bytes(), &info) != nil || len(info.Streams) != 1 || info.Streams[0].Format != "yuv420p" || len(info.Frames) == 0 {
		return false
	}
	n, d, _ := strings.Cut(info.Streams[0].Rate, "/")
	if seconds(n) == 0 || seconds(n) > 30*seconds(d) {
		return false
	}
	last := 0.0
	for _, frame := range info.Frames {
		at, err := strconv.ParseFloat(frame.Time, 64)
		if err != nil || at < last || at-last > 2.01 {
			return false
		}
		last = at
	}
	return duration-last <= 2.01
}

func fastStart(path string, size int64) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	var box [8]byte
	for offset := int64(0); offset+8 <= size && offset < 1<<20; {
		if _, err := file.ReadAt(box[:], offset); err != nil {
			return false
		}
		length := int64(binary.BigEndian.Uint32(box[:4]))
		if length < 8 || length > size-offset {
			return false
		}
		switch string(box[4:]) {
		case "moov":
			return true
		case "mdat":
			return false
		}
		offset += length
	}
	return false
}
