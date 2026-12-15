package client

import (
	"context"
	"io"
	"net/http"
	"time"
)

// DoMedia bounds the wait for response headers and each blocked upstream
// read, not the running time of a movie or a renderer paused downstream.
// The caller's context still cancels the entire transfer.
func DoMedia(client *http.Client, request *http.Request, timeout time.Duration) (*http.Response, error) {
	ctx, cancel := context.WithCancel(request.Context())
	timer := time.AfterFunc(timeout, cancel)
	response, err := client.Do(request.WithContext(ctx))
	timer.Stop()
	if err != nil {
		cancel()
		return nil, err
	}
	response.Body = &mediaBody{ReadCloser: response.Body, cancel: cancel, timer: timer, timeout: timeout}
	return response, nil
}

type mediaBody struct {
	io.ReadCloser
	cancel  context.CancelFunc
	timer   *time.Timer
	timeout time.Duration
}

func (b *mediaBody) Read(p []byte) (int, error) {
	b.timer.Reset(b.timeout)
	n, err := b.ReadCloser.Read(p)
	b.timer.Stop()
	return n, err
}

func (b *mediaBody) Close() error {
	b.cancel()
	return b.ReadCloser.Close()
}
