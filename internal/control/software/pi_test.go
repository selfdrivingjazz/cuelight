package software

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"
)

func TestPiQueueSkipsLostScreensAndRejectsReplay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, err := NewPiRollout("UTC,00:00-01:00")
		if err != nil {
			t.Fatal(err)
		}
		if !p.offer("stalled") || p.offer("powered-off") || p.offer("waiting") {
			t.Fatal("simultaneous slot offers")
		}
		for range 3 {
			time.Sleep(30 * time.Second)
			if !p.offer("stalled") || p.offer("waiting") {
				t.Fatal("lost exclusivity before expiry")
			}
		}
		time.Sleep(30 * time.Second)
		if p.offer("stalled") || !p.offer("waiting") {
			t.Fatal("an offline or non-downloading screen blocked a live one")
		}
		for _, tc := range []struct {
			node    string
			pending bool
		}{{"stalled", true}, {"waiting", false}} {
			w := httptest.NewRecorder()
			p.serve(w, httptest.NewRequest("GET", "/", nil), http.NotFoundHandler(), tc.node, tc.pending)
			if w.Code != http.StatusTooManyRequests {
				t.Fatalf("stale or cancelled update reached the mirror: %d", w.Code)
			}
		}
	})
}

func TestPiWindowRejectsUnusableSchedule(t *testing.T) {
	for _, spec := range []string{"missing-zone", "Nowhere/Here,10:00-11:00", "UTC,11:00-10:00", "UTC,10:00-10:02"} {
		if _, err := NewPiRollout(spec); err == nil {
			t.Errorf("allowed unusable window %q", spec)
		}
	}
}
