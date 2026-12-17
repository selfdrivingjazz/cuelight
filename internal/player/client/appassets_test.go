package client

import (
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/appassets"
)

func TestAppAssetsAuthenticatedPoll(t *testing.T) {
	var status atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.RequestURI != "/player/app-assets" || len(r.TLS.PeerCertificates) != 1 {
			t.Errorf("invalid poll: %s %s", r.Method, r.RequestURI)
		}
		w.Header().Set("Date", "Thu, 17 Dec 2026 20:30:00 GMT")
		switch status.Load() {
		case 200:
			io.WriteString(w, `{"manifest":{"revision":42}}`)
		case 1:
			w.Header().Set("Date", "bad")
			io.WriteString(w, `{}`)
		case 2:
			io.WriteString(w, `{}`+strings.Repeat(" ", appassets.MaxEnvelopeBytes))
		default:
			w.WriteHeader(int(status.Load()))
		}
	}))
	server.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert}
	server.StartTLS()
	defer server.Close()
	cert, _ := makeCertificate(t, false)
	c := newTestClient(t, server, &cert)
	defer c.CloseIdleConnections()
	for _, code := range []int32{200, 204, 404, 403, 500, 1, 2} {
		status.Store(code)
		e, date, err := c.GetAppAssets(t.Context())
		switch code {
		case 200:
			if err != nil || e == nil || e.Manifest.Revision != 42 || !date.Equal(time.Date(2026, 12, 17, 20, 30, 0, 0, time.UTC)) {
				t.Fatalf("unexpected poll: %v %v %v", e, date, err)
			}
		case 204, 404:
			if err != nil || e != nil {
				t.Fatalf("withdrawal %d: %v %v", code, e, err)
			}
		case 403, 500:
			var st *StatusError
			if !errors.As(err, &st) || st.StatusCode != int(code) {
				t.Fatalf("lost status %d: %v", code, err)
			}
		default:
			var protocol *ProtocolError
			if !errors.As(err, &protocol) {
				t.Fatalf("bad date or oversized manifest accepted: %v", err)
			}
		}
	}
}
