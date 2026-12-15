package playerapi

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"
	"time"
)

// Match the local CAS adapter's file-backed reads without writing a movie.
type rangeFile string

func (path rangeFile) Stat(_ context.Context, digest string) (ArtifactStat, error) {
	info, err := os.Stat(string(path))
	if err != nil {
		return ArtifactStat{}, err
	}
	return ArtifactStat{Digest: digest, Size: info.Size()}, nil
}

func (path rangeFile) Open(context.Context, string) (io.ReadSeekCloser, error) {
	return os.Open(string(path))
}

func TestSuffixRangesAndAuthorizedRevalidation(t *testing.T) {
	repo := &fakeRepository{authorized: map[string]bool{"node-a:" + testDigest: true}}
	handler := NewHandler(testService(repo))
	for _, tc := range []struct {
		spec string
		want string
	}{
		{"bytes=-2", "ef"},
		{"bytes=3-", "def"},
		{"bytes=4-999", "ef"},
		{"bytes=-99", "abcdef"},
	} {
		r := httptest.NewRequest(http.MethodGet, "/player/artifacts/"+testDigest+"/content", nil)
		r.Header.Set("Range", tc.spec)
		r.Header.Set("If-None-Match", `"old"`)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != http.StatusPartialContent || w.Body.String() != tc.want || w.Header().Get("ETag") != `"`+testDigest+`"` {
			t.Fatalf("%s: %d %q %v", tc.spec, w.Code, w.Body.String(), w.Header())
		}
	}
	for _, method := range []string{http.MethodHead, http.MethodGet} {
		r := httptest.NewRequest(method, "/player/artifacts/"+testDigest+"/content", nil)
		r.Header.Set("If-None-Match", `"old", W/"`+testDigest+`"`)
		r.Header.Set("Range", "bytes=80-")
		for _, status := range []int{http.StatusNotModified, http.StatusForbidden} {
			repo.authorized["node-a:"+testDigest] = status == http.StatusNotModified
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != status || status == http.StatusNotModified && (w.Body.Len() != 0 || w.Header().Get("Cache-Control") != "private, no-cache") {
				t.Fatalf("%s: got %d headers=%v, want %d", method, w.Code, w.Header(), status)
			}
		}
	}
}

func BenchmarkLateRange(b *testing.B) {
	const offset = 128 << 20
	file, err := os.CreateTemp(b.TempDir(), "movie")
	if err != nil {
		b.Fatal(err)
	}
	if _, err := file.WriteAt([]byte{'x'}, offset); err != nil {
		b.Fatal(err)
	}
	if err := file.Close(); err != nil {
		b.Fatal(err)
	}
	service := testService(&fakeRepository{authorized: map[string]bool{"node-a:" + testDigest: true}})
	service.CASReader = rangeFile(file.Name())
	server := httptest.NewServer(NewHandler(service))
	defer server.Close()
	request, err := http.NewRequest(http.MethodGet, server.URL+"/player/artifacts/"+testDigest+"/content", nil)
	if err != nil {
		b.Fatal(err)
	}
	request.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	samples := make([]time.Duration, b.N)
	var first [1]byte
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		start := time.Now()
		response, err := server.Client().Do(request)
		if err != nil {
			b.Fatal(err)
		}
		_, err = io.ReadFull(response.Body, first[:])
		samples[i] = time.Since(start)
		response.Body.Close()
		if err != nil || first[0] != 'x' || response.StatusCode != http.StatusPartialContent {
			b.Fatalf("late range: byte %q, status %d, error %v", first, response.StatusCode, err)
		}
	}
	b.StopTimer()
	slices.Sort(samples)
	b.ReportMetric(float64(samples[(b.N-1)/2].Nanoseconds())/1e3, "p50-us")
	b.ReportMetric(float64(samples[(b.N*95-1)/100].Nanoseconds())/1e3, "p95-us")
}
