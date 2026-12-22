package app

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestDrainPollsPreservesWrites(t *testing.T) {
	for _, target := range []struct {
		method, path string
		poll         bool
	}{
		{"GET", "/api/v1/browser-node/player/assignment?waitSeconds=25", true},
		{"GET", "/api/v1/app/remote/events?after=5&waitSeconds=25", true},
		{"GET", "/api/v1/remote/sessions/id/controls?after=&waitSeconds=20", true},
		{"POST", "/api/v1/app/signals:exchange", true},
		{"PUT", "/api/v1/nodes/id/assignment", false},
	} {
		lifetime, stop := context.WithCancel(t.Context())
		r := httptest.NewRequest(target.method, target.path, nil)
		h := drainPolls(lifetime, http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
			stop()
			if !target.poll {
				if req.Context() != r.Context() {
					t.Fatal("assignment inherited the shutdown signal")
				}
				return
			}
			select {
			case <-req.Context().Done():
			case <-time.After(time.Second):
				t.Fatal("long poll blocked shutdown:", target.path)
			}
		}))
		h.ServeHTTP(httptest.NewRecorder(), r)
	}
}

func TestServeMarksUnreadyBeforeGracefulShutdown(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &controlledServer{
		started:          make(chan struct{}),
		stop:             make(chan struct{}),
		shutdownDeadline: make(chan bool, 1),
	}
	readiness := NewReadiness()
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		result <- Serve(ctx, server, listener, readiness, time.Second)
	}()

	<-server.started
	if err := readiness.Check(context.Background()); err != nil {
		t.Fatalf("server was not marked ready: %v", err)
	}
	cancel()
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if err := readiness.Check(context.Background()); err == nil {
		t.Fatal("server remained ready after shutdown started")
	}
	if hasDeadline := <-server.shutdownDeadline; !hasDeadline {
		t.Fatal("shutdown context had no deadline")
	}
	if server.closeCalled {
		t.Fatal("healthy graceful shutdown called Close")
	}
}

type controlledServer struct {
	started          chan struct{}
	stop             chan struct{}
	shutdownDeadline chan bool
	closeCalled      bool
}

func (server *controlledServer) Serve(listener net.Listener) error {
	close(server.started)
	<-server.stop
	_ = listener.Close()
	return http.ErrServerClosed
}

func (server *controlledServer) Shutdown(ctx context.Context) error {
	_, hasDeadline := ctx.Deadline()
	server.shutdownDeadline <- hasDeadline
	close(server.stop)
	return nil
}

func (server *controlledServer) Close() error {
	server.closeCalled = true
	select {
	case <-server.stop:
	default:
		close(server.stop)
	}
	return nil
}
