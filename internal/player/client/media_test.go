package client

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"
)

type pacedTransfer struct{}

func (pacedTransfer) RoundTrip(req *http.Request) (*http.Response, error) {
	r, w := io.Pipe()
	go func() {
		for _, chunk := range []byte("abc") {
			time.Sleep(8 * time.Second)
			if _, err := w.Write([]byte{chunk}); err != nil {
				return
			}
		}
		<-req.Context().Done()
		w.CloseWithError(req.Context().Err())
	}()
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Etag": {`"movie"`}}, Body: r}, nil
}

func TestArtifactTimeoutBoundsStallsNotMovieLength(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, err := New(Config{BaseURL: "https://control.example", RequestTimeout: 10 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		c.httpClient.Transport = pacedTransfer{}
		content, err := c.GetArtifact(t.Context(), testDigest, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		defer content.Body.Close()
		var buf [3]byte
		if _, err := io.ReadFull(content.Body, buf[:]); err != nil || string(buf[:]) != "abc" {
			t.Fatalf("progressing download was cut short: %q, %v", buf, err)
		}
		time.Sleep(time.Minute) // renderer paused downstream
		start := time.Now()
		if _, err := content.Body.Read(buf[:]); !errors.Is(err, context.Canceled) || time.Since(start) != 10*time.Second {
			t.Fatalf("stalled read: %v after %v", err, time.Since(start))
		}
	})
}
