package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// FileMetadata describes immutable source bytes, independent of playback settings.
type FileMetadata struct {
	DurationSeconds *float64 `json:"durationSeconds"`
	Width           *int     `json:"width,omitempty"`
	Height          *int     `json:"height,omitempty"`
	VideoCodec      string   `json:"videoCodec,omitempty"`
	AudioCodec      string   `json:"audioCodec,omitempty"`
}

// FileProbe inspects local audio and video files without making ingestion depend on FFmpeg.
type FileProbe struct {
	ffprobe string
	ffmpeg  string
}

func NewFileProbe(ffprobePath, ffmpegPath string) FileProbe {
	ffprobe := findExecutable(ffprobePath, "ffprobe")
	if ffprobe != "" {
		return FileProbe{ffprobe: ffprobe}
	}
	return FileProbe{ffmpeg: findExecutable(ffmpegPath, "ffmpeg")}
}

func findExecutable(path, name string) string {
	if path == "" {
		path = name
	}
	resolved, err := exec.LookPath(path)
	if err != nil {
		return ""
	}
	return resolved
}

func (p FileProbe) Available() bool { return p.ffprobe != "" || p.ffmpeg != "" }

// Disallow network protocols and demuxers that read independent inputs, such as
// concat and HLS. The input is an absolute CAS path, not an operator-supplied URL.
const probeFormats = "aac,ac3,aiff,amr,asf,avi,eac3,flac,flv,matroska,webm,mov,mp4,m4a,3gp,3g2,mj2,mp3,mpeg,mpegts,ogg,wav"

func (p FileProbe) Probe(ctx context.Context, path, mediaType string) FileMetadata {
	if !p.Available() || (!strings.HasPrefix(mediaType, "video/") && !strings.HasPrefix(mediaType, "audio/")) {
		return FileMetadata{}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var output probeOutput
	input := []string{"-protocol_whitelist", "file", "-format_whitelist", probeFormats, "-i", path}
	if p.ffprobe != "" {
		args := []string{"-v", "error", "-of", "json", "-show_entries", "format=duration:stream=codec_type,codec_name,width,height,duration:stream_disposition=attached_pic"}
		cmd := exec.CommandContext(ctx, p.ffprobe, append(args, input...)...)
		cmd.Stdout = &output
		if cmd.Run() != nil {
			return FileMetadata{}
		}
		return parseFFprobe(output.buffer.Bytes())
	}
	cmd := exec.CommandContext(ctx, p.ffmpeg, append([]string{"-hide_banner", "-nostdin"}, input...)...)
	cmd.Stderr = &output
	// Without an output file, ffmpeg reports the input and exits with status 1.
	var exit *exec.ExitError
	if err := cmd.Run(); ctx.Err() != nil || (err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 1)) {
		return FileMetadata{}
	}
	return parseFFmpeg(output.buffer.String())
}

type probeOutput struct{ buffer bytes.Buffer }

func (out *probeOutput) Write(data []byte) (int, error) {
	if out.buffer.Len()+len(data) > 64<<10 {
		return 0, errors.New("media probe output exceeded limit")
	}
	return out.buffer.Write(data)
}

func parseFFprobe(data []byte) FileMetadata {
	var info struct {
		Format  struct{ Duration string }
		Streams []struct {
			Type        string `json:"codec_type"`
			Codec       string `json:"codec_name"`
			Width       int
			Height      int
			Duration    string
			Disposition struct {
				AttachedPic int `json:"attached_pic"`
			}
		}
	}
	if json.Unmarshal(data, &info) != nil {
		return FileMetadata{}
	}
	var result FileMetadata
	var streamDuration float64
	var videoFound, audioFound bool
	for _, stream := range info.Streams {
		switch {
		case stream.Type == "video" && stream.Disposition.AttachedPic == 0:
			if !videoFound {
				result.VideoCodec = stream.Codec
				result.Width, result.Height = positiveDimension(stream.Width), positiveDimension(stream.Height)
				videoFound = true
			}
		case stream.Type == "audio":
			if !audioFound {
				result.AudioCodec = stream.Codec
				audioFound = true
			}
		default:
			continue
		}
		streamDuration = max(streamDuration, seconds(stream.Duration))
	}
	if duration := seconds(info.Format.Duration); duration > 0 {
		result.DurationSeconds = &duration
	} else if streamDuration > 0 {
		result.DurationSeconds = &streamDuration
	}
	return result
}

var (
	ffmpegDuration   = regexp.MustCompile(`(?m)^  Duration: (\d+):(\d{2}):(\d{2}(?:\.\d+)?),`)
	ffmpegStream     = regexp.MustCompile(`(?m)^\s+Stream #[^\n]+?: (Video|Audio): ([\w]+)([^\n]*)`)
	ffmpegDimensions = regexp.MustCompile(`(?:^|,\s*)([1-9]\d*)x([1-9]\d*)(?:[ ,]|$)`)
)

func parseFFmpeg(text string) FileMetadata {
	var result FileMetadata
	if fields := ffmpegDuration.FindStringSubmatch(text); fields != nil {
		duration := seconds(fields[1])*3600 + seconds(fields[2])*60 + seconds(fields[3])
		if duration > 0 && !math.IsInf(duration, 0) {
			result.DurationSeconds = &duration
		}
	}
	for _, stream := range ffmpegStream.FindAllStringSubmatch(text, -1) {
		switch {
		case stream[1] == "Audio" && result.AudioCodec == "":
			result.AudioCodec = stream[2]
		case stream[1] == "Video" && result.VideoCodec == "" && !strings.Contains(stream[3], "(attached pic)"):
			result.VideoCodec = stream[2]
			if dimensions := ffmpegDimensions.FindStringSubmatch(stream[3]); dimensions != nil {
				width, _ := strconv.ParseInt(dimensions[1], 10, 32)
				height, _ := strconv.ParseInt(dimensions[2], 10, 32)
				result.Width, result.Height = positiveDimension(int(width)), positiveDimension(int(height))
			}
		}
	}
	return result
}

func seconds(value string) float64 {
	duration, err := strconv.ParseFloat(value, 64)
	if err != nil || duration <= 0 || math.IsNaN(duration) || math.IsInf(duration, 0) {
		return 0
	}
	return duration
}

func positiveDimension(value int) *int {
	if value <= 0 || value > math.MaxInt32 {
		return nil
	}
	return &value
}
