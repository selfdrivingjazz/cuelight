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

func TestPiQueuePreservesLiveWaitersAcrossWindows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, err := NewPiRollout("UTC,00:00-00:10")
		if err != nil {
			t.Fatal(err)
		}
		// The first Pi repeatedly fetches and rejects the release, using
		// the whole first window. It also polls first at every opening.
		installed := map[string]bool{}
		start := time.Now()
		for time.Since(start) < 24*time.Hour+7*time.Minute {
			for _, node := range []string{"rejecting", "a", "b", "c", "d"} {
				if installed[node] || !p.offer(node) {
					continue
				}
				if now := time.Now().UTC(); now.Hour() != 0 || now.Minute() >= 7 {
					t.Fatalf("off-window offer to %s at %v", node, now)
				}
				w := httptest.NewRecorder()
				p.serve(w, httptest.NewRequest("GET", "/", nil), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
				}), node, true)
				if w.Code != http.StatusOK {
					t.Fatalf("offered %s but refused download: %d", node, w.Code)
				}
				if node != "rejecting" {
					installed[node] = true
				}
			}
			time.Sleep(30 * time.Second)
		}
		for _, id := range []string{"a", "b", "c", "d"} {
			if !installed[id] {
				t.Errorf("%s starved behind a rejecting screen", id)
			}
		}
	})
}

func TestPiTurnCutoffStillReservesStagger(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, err := NewPiRollout("UTC,00:00-01:00")
		if err != nil {
			t.Fatal(err)
		}
		if !p.offer("slow") {
			t.Fatal("missing first turn")
		}
		// Run the transfer to its 15-minute deadline, well before closing.
		p.serve(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil), http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}), "slow", true)
		if p.offer("next") || p.offer("slow") {
			t.Fatal("granted a turn at cutoff")
		}
		time.Sleep(2*time.Minute - time.Second)
		if p.offer("next") {
			t.Fatal("shortened the stagger after timeout")
		}
		time.Sleep(time.Second)
		if !p.offer("next") {
			t.Fatal("next screen did not start after the stagger")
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
