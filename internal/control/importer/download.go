package importer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxBytes    = 256 << 20
	maxDuration = 900
)

var (
	errSandbox  = publicError("Video imports require a Linux worker with Landlock network support and executable media tools.")
	errSize     = publicError("Video import exceeded the size limit or returned an empty file. Use a video up to 256 MiB.")
	errDuration = publicError("Video import requires a non-live video with a known duration of at most 900 seconds.")
	errWebPage  = errors.New("not a video page")
	errMetadata = errors.New("could not extract video metadata")
	errExtract  = publicError("Could not extract a video from this URL. Try a direct MP4 link.")
	errProbe    = publicError("Could not read the video as MP4.")
)

type worker struct {
	dir, extractor, ffmpeg, ffprobe string
	gateway                         gateway
}

func newWorker() (worker, error) {
	w := worker{gateway: newGateway()}
	for key, dest := range map[string]*string{"YT_DLP": &w.extractor, "FFMPEG": &w.ffmpeg, "FFPROBE": &w.ffprobe} {
		path, err := filepath.EvalSymlinks(os.Getenv("CUELIGHT_CONTROL_" + key))
		if err != nil || !filepath.IsAbs(path) {
			return worker{}, publicError("Video import tools are not configured.")
		}
		*dest = path
	}
	root := os.Getenv("CUELIGHT_CONTROL_VIDEO_SCRATCH")
	if !filepath.IsAbs(root) || os.MkdirAll(root, 0700) != nil {
		return worker{}, publicError("Video import storage is not configured.")
	}
	dir, err := os.MkdirTemp(root, "import-")
	if err != nil {
		return worker{}, publicError("Could not create temporary storage for the video import.")
	}
	w.dir = dir
	return w, nil
}

var mediaPath = regexp.MustCompile(`(?i)\.(mp4|m4v|mov|webm|mkv|avi|ogv|mp3|m4a|aac|ogg|opus|wav|flac|m3u8|mpd)$`)
var unsupported = regexp.MustCompile(`^(?:ERROR: (?:\[generic\] )?)?Unsupported URL: .+$|^ERROR: \[html5\] .+: Requested format is not available\. Use --list-formats for a list of available formats$`)

func webPage(path, detail string) bool {
	if mediaPath.MatchString(path) {
		return false
	}
	for line := range strings.SplitSeq(strings.TrimSpace(detail), "\n") {
		if !unsupported.MatchString(strings.TrimSuffix(line, "\r")) {
			return false
		}
	}
	return true
}

type metadata struct {
	Title          string
	Duration       float64
	Live           bool `json:"is_live"`
	FileSize       float64
	FileSizeApprox float64 `json:"filesize_approx"`
}

func (m metadata) check(direct bool) error {
	if m.Live || m.Duration < 0 || m.Duration > maxDuration || (!direct && m.Duration == 0) {
		return errDuration
	}
	if m.FileSize > maxBytes || (m.FileSize == 0 && m.FileSizeApprox > maxBytes) {
		return errSize
	}
	return nil
}

func (w worker) download(ctx context.Context, source *url.URL) (string, error) {
	direct := strings.HasSuffix(strings.ToLower(source.Path), ".mp4")
	format := "bv[vcodec^=avc1][height<=720]+ba[acodec^=mp4a]/b[vcodec^=avc1][acodec^=mp4a][height<=720]"
	if direct {
		format = "b*[ext=mp4][protocol=" + source.Scheme + "]"
	}
	common := []string{"--ignore-config", "--no-plugin-dirs", "--no-cache-dir", "--no-remote-components", "--no-js-runtimes",
		"--no-playlist", "--playlist-end", "1", "--no-warnings", "--socket-timeout", "15", "--retries", "1", "--no-progress", "--quiet",
		"--downloader", "native", "--ffmpeg-location", w.ffmpeg, "-f", format, "--batch-file", "-"}
	// The URL may contain a signed query. Pass it on stdin, never in argv,
	// logging, file names or the media description.
	extract := func(metadataOnly bool, timeout time.Duration, limit int64, extra ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		out := limitedBuffer{max: 2 << 20}
		detail := limitedBuffer{max: 64 << 10}
		err := w.gateway.proxy(ctx, limit, func(ctx context.Context, proxy string, port int) error {
			args := append(common, "--proxy", proxy)
			return w.run(ctx, port, strings.NewReader(source.String()+"\n"), &out, &detail, w.extractor, append(args, extra...)...)
		})
		switch {
		case errors.Is(err, errPublic), errors.Is(err, errSandbox), errors.Is(err, errSize):
			return nil, err
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case out.exceeded || detail.exceeded:
			return nil, errExtract
		case err != nil:
			exit, failed := errors.AsType[*exec.ExitError](err)
			if failed && exit.ExitCode() == 1 {
				detail := detail.buf.String()
				if strings.Contains(detail, "timed out") {
					return nil, context.DeadlineExceeded
				}
				if metadataOnly && !mediaPath.MatchString(source.Path) {
					if webPage(source.Path, detail) {
						return nil, errWebPage
					}
					return nil, errMetadata
				}
			}
			return nil, errExtract
		}
		return out.buf.Bytes(), nil
	}
	data, err := extract(true, 30*time.Second, 16<<20, "--dump-single-json", "--skip-download")
	if err != nil {
		return "", err
	}
	var info metadata
	if json.Unmarshal(data, &info) != nil {
		return "", errExtract
	}
	if err := info.check(direct); err != nil {
		return "", err
	}
	args := []string{"--merge-output-format", "mp4", "--max-filesize", strconv.Itoa(maxBytes), "-o", "video.mp4"}
	if !direct {
		args = append(args, "--match-filter", "duration <= 900 & !is_live")
	}
	// Allow bounded protocol/metadata overhead on the wire. RLIMIT_FSIZE
	// independently enforces the exact file cap on chunked and merged output.
	if _, err := extract(false, 120*time.Second, maxBytes+(16<<20), args...); err != nil {
		return "", err
	}
	if err := w.probe(ctx); err != nil {
		return "", err
	}
	title := strings.TrimSpace(info.Title)
	if title == "" || strings.ContainsAny(title, "?\x00\r\n") {
		title = source.Hostname()
	}
	if len(title) > 255 {
		title = title[:255]
		for !utf8.ValidString(title) {
			title = title[:len(title)-1]
		}
	}
	return title, nil
}

type limitedBuffer struct {
	buf      bytes.Buffer
	max      int
	exceeded bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.max {
		b.exceeded = true
		return 0, errors.New("worker output exceeded limit")
	}
	return b.buf.Write(p)
}

func (w worker) probe(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out := limitedBuffer{max: 64 << 10}
	err := w.run(ctx, 0, nil, &out, nil, w.ffprobe, "-v", "error", "-protocol_whitelist", "file", "-f", "mov",
		"-show_entries", "format=duration:format_tags=major_brand:stream=codec_type,codec_name,height,duration:stream_disposition=attached_pic", "-of", "json", "video.mp4")
	if errors.Is(err, errSandbox) {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil || out.exceeded {
		return errProbe
	}
	return validateMP4(out.buf.Bytes())
}

func validDuration(raw string) bool {
	seconds, err := strconv.ParseFloat(raw, 64)
	return err == nil && seconds > 0 && seconds <= maxDuration
}

func validateMP4(data []byte) error {
	var probe struct {
		Format struct {
			Duration string
			Tags     struct {
				Brand string `json:"major_brand"`
			}
		}
		Streams []struct {
			Type        string `json:"codec_type"`
			Codec       string `json:"codec_name"`
			Height      int
			Duration    string
			Disposition struct {
				Attached int `json:"attached_pic"`
			}
		}
	}
	if json.Unmarshal(data, &probe) != nil {
		return errProbe
	}
	switch probe.Format.Tags.Brand {
	case "isom", "iso2", "iso3", "iso4", "iso5", "iso6", "iso7", "iso8", "iso9", "mp41", "mp42", "avc1", "dash", "M4V ", "MSNV", "cmfc", "cmfs":
	default:
		return errProbe
	}
	if !validDuration(probe.Format.Duration) {
		return errDuration
	}
	video := false
	for _, stream := range probe.Streams {
		if stream.Disposition.Attached != 0 {
			continue
		}
		if stream.Duration != "" && !validDuration(stream.Duration) {
			return errDuration
		}
		switch stream.Type {
		case "video":
			if stream.Codec != "h264" || stream.Height <= 0 || stream.Height > 720 {
				return publicError("Use H.264 video at 720p or lower.")
			}
			video = true
		case "audio":
			if stream.Codec != "aac" {
				return publicError("Use AAC audio or a video without audio.")
			}
		}
	}
	if !video {
		return publicError("The MP4 has no video track.")
	}
	return nil
}
