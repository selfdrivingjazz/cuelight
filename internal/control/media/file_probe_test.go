package media

import (
	"context"
	"path/filepath"
	"testing"
)

func TestParseFFprobePrefersContainerDurationAndIgnoresCoverArt(t *testing.T) {
	got := parseFFprobe([]byte(`{
	  "streams":[
	    {"codec_type":"video","codec_name":"mjpeg","width":500,"height":500,"disposition":{"attached_pic":1}},
	    {"codec_type":"video","codec_name":"h264","width":1920,"height":1080,"duration":"10.99"},
	    {"codec_type":"audio","codec_name":"aac","duration":"11.25"}
	  ], "format":{"duration":"11.5"}
	}`))
	if got.DurationSeconds == nil || *got.DurationSeconds != 11.5 || got.Width == nil || *got.Width != 1920 ||
		got.Height == nil || *got.Height != 1080 || got.VideoCodec != "h264" || got.AudioCodec != "aac" {
		t.Fatalf("incorrect metadata: %+v", got)
	}
}

func TestParseFFprobeKeepsUnknownDurationNull(t *testing.T) {
	for _, input := range []string{
		`{"format":{"duration":"NaN"}}`,
		`{"format":{"duration":"Inf"}}`,
		`{"format":{"duration":"0"}}`,
		`{"format":{"duration":"N/A"}}`,
		`{truncated`,
	} {
		if got := parseFFprobe([]byte(input)); got.DurationSeconds != nil {
			t.Errorf("%s: got duration %v", input, *got.DurationSeconds)
		}
	}
	got := parseFFprobe([]byte(`{"streams":[{"codec_type":"audio","duration":"4.5"},{"codec_type":"subtitle","duration":"12"}]}`))
	if got.DurationSeconds == nil || *got.DurationSeconds != 4.5 {
		t.Fatalf("incorrect audio stream fallback: %+v", got)
	}
}

func TestParseFFmpegInputSummary(t *testing.T) {
	const summary = `Input #0, mov,mp4,m4a,3gp,3g2,mj2, from '/tmp/media':
  Duration: 01:03:04.56, start: 0.000000, bitrate: 1863 kb/s
  Stream #0:0(und): Video: h264 (High) (avc1 / 0x31637661), yuv420p, 1280x720 [SAR 1:1 DAR 16:9], 29.97 fps
  Stream #0:1(eng): Audio: aac (LC), 48000 Hz, stereo, fltp, 128 kb/s (default)
At least one output file must be specified`
	got := parseFFmpeg(summary)
	if got.DurationSeconds == nil || *got.DurationSeconds != 3784.56 || got.VideoCodec != "h264" || got.AudioCodec != "aac" ||
		got.Width == nil || *got.Width != 1280 || got.Height == nil || *got.Height != 720 {
		t.Fatalf("incorrect metadata: %+v", got)
	}
}

func TestFileProbeFailureLeavesMetadataUnknown(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	for _, probe := range []FileProbe{{}, {ffprobe: missing}, {ffmpeg: missing}} {
		if got := probe.Probe(context.Background(), "clip.mp4", "video/mp4"); got != (FileMetadata{}) {
			t.Fatalf("unavailable probe returned %+v", got)
		}
	}
}
