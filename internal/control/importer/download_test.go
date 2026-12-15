package importer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPublicURL(t *testing.T) {
	for _, raw := range []string{
		"file:///etc/hosts", "ftp://1.1.1.1/movie", "https://me@1.1.1.1/", "https://1.1.1.1:99999/", "https://1.1.1.1\\@127.0.0.1/",
		"https://1.1.1.1/\nhttp://localhost", "http://localhost/", "https://host/", "https://host.internal./", "http://router.home.arpa/",
		"http://video.LOCAL", "http://127.1", "http://0x7f.0.0.1", "http://0177.0.0.1", "http://2130706433", "http://127.0.0.1./",
		"http://127.0.0.1:8470", "http://0.0.0.0", "http://10.0.0.1", "http://169.254.169.254/", "http://172.31.0.1/", "http://192.168.1.1",
		"http://100.64.0.1", "http://198.18.0.1", "http://192.0.2.1", "http://239.255.255.255", "http://240.0.0.1",
		"http://[::]", "http://[::1]", "https://[::ffff:127.0.0.1]", "http://[fd00::1]", "http://[fe80::1%25eth0]", "http://[2001:db8::1]",
		"https://[64:ff9b::a00:1]", "http://[2002:7f00:1::]", "http://[::127.0.0.1]", "https://[2606:4700::1111%25eth0]",
	} {
		if err := ValidateURL(t.Context(), raw); !errors.Is(err, errPublic) {
			t.Errorf("%q: %v", raw, err)
		}
	}
	for _, raw := range []string{"https://1.1.1.1/movie.mp4?sig=abc", "http://[2606:4700:4700::1111]:8080/index.html"} {
		if err := ValidateURL(t.Context(), raw); err != nil {
			t.Errorf("%q: %v", raw, err)
		}
	}
}

func TestRedirectAndRebinding(t *testing.T) {
	answers := [][]netip.Addr{
		{netip.MustParseAddr("1.1.1.1")},
		{netip.MustParseAddr("10.1.2.3")},
		{netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("fc00::a")},
		nil,
	}
	dials := 0
	g := gateway{
		dns: func(ctx context.Context, network, host string) ([]netip.Addr, error) {
			if network != "ip" || host != "video.example.org." {
				t.Fatalf("unexpected lookup: %s %s", network, host)
			}
			ips := answers[0]
			answers = answers[1:]
			return ips, nil
		},
		dial: func(_ context.Context, network, address string) (net.Conn, error) {
			dials++
			if address != "1.1.1.1:443" || network != "tcp" {
				t.Fatalf("unpinned dial to %q", address)
			}
			conn, peer := net.Pipe()
			peer.Close()
			return conn, nil
		},
	}
	for _, tc := range []struct {
		host string
		want error
	}{{"video.example.org", nil}, {"127.0.0.1", errPublic}, {"video.example.org", errPublic}, {"video.example.org", errPublic}, {"video.example.org", errDNS}} {
		conn, err := g.connect(t.Context(), tc.host, 443)
		if conn != nil {
			conn.Close()
		}
		if !errors.Is(err, tc.want) {
			t.Fatalf("connect to %q: %v, want %v", tc.host, err, tc.want)
		}
	}
	if dials != 1 {
		t.Fatalf("unexpected dials: %d", dials)
	}
}

func TestMetadataAndOutputLimits(t *testing.T) {
	for _, tc := range []struct {
		info   metadata
		direct bool
		want   error
	}{
		{metadata{Duration: 900, FileSize: maxBytes}, false, nil},
		{metadata{}, true, nil}, {metadata{}, false, errDuration},
		{metadata{Duration: 900.01}, true, errDuration}, {metadata{Duration: 1, Live: true}, false, errDuration},
		{metadata{Duration: 1, FileSize: maxBytes + 1}, false, errSize}, {metadata{FileSizeApprox: maxBytes + 1}, true, errSize},
	} {
		if err := tc.info.check(tc.direct); !errors.Is(err, tc.want) {
			t.Errorf("%+v: %v, want %v", tc, err, tc.want)
		}
	}
	// The wire limit is shared across all proxy connections for this stage.
	var left atomic.Int64
	left.Store(10)
	out := new(bytes.Buffer)
	for _, chunk := range []string{"123", "4567890"} {
		if _, err := io.WriteString(quota{out, &left}, chunk); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := io.WriteString(quota{out, &left}, "x"); !errors.Is(err, errSize) || out.String() != "1234567890" {
		t.Errorf("unbounded proxy: %v %q", err, out.String())
	}
}

func TestValidateMP4(t *testing.T) {
	const valid = `{"format":{"duration":"900","tags":{"major_brand":"isom"}},"streams":[{"codec_type":"video","height":720,"codec_name":"h264"}%s]}`
	const audio = `,{"codec_type":"audio","codec_name":"aac"}`
	withAudio := fmt.Sprintf(valid, audio)
	for _, data := range []string{withAudio, fmt.Sprintf(valid, "")} {
		if err := validateMP4([]byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	for _, change := range [][2]string{
		{"isom", "qt  "}, {"900", "NaN"}, {"900", "900.01"}, {"900", "0"}, {"720", "1080"}, {"720", "0"},
		{"h264", "hevc"}, {"aac", "opus"}, {"video", "subtitle"}, {"\"height\":720", `"height":720,"disposition":{"attached_pic":1}`},
		{audio, audio + `,{"codec_type":"audio","codec_name":"opus"}`}, {audio, audio + `,{"codec_type":"audio","codec_name":"aac","duration":"901"}`},
	} {
		if err := validateMP4([]byte(strings.Replace(withAudio, change[0], change[1], 1))); err == nil {
			t.Errorf("accepted %q", change)
		}
	}
}

func TestWebFallbackClassification(t *testing.T) {
	const html5 = "ERROR: [html5] page-1: Requested format is not available. Use --list-formats for a list of available formats"
	const unsupportedURL = "ERROR: Unsupported URL: https://video.example.org/page"
	for _, tc := range []struct {
		path, detail string
		want         bool
	}{
		{"/", unsupportedURL, true}, {"/news", html5 + "\r\n" + html5, true}, {"/clip.MP4", unsupportedURL, false},
		{"/clip.webm", html5, false}, {"/", html5 + "\nERROR: HTTP 403", false}, {"/", "", false},
		{"/", strings.Replace(html5, "html5", "youtube", 1), false}, {"/", "ERROR: Failed: " + unsupportedURL, false},
	} {
		if webPage(tc.path, tc.detail) != tc.want {
			t.Errorf("unexpected fallback for %q: %s", tc.path, tc.detail)
		}
	}
}
