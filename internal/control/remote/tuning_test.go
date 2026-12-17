package remote

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestTuning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var tuner Tuning
		screen := Screen{"node", "media", 1}
		guide := Report{State: "guide"}
		cmd := Command{ID: "one", Key: "ChannelUp"}
		ctx := t.Context()
		result := make(chan Report, 1)
		go func() { result <- tuner.Tune(ctx, screen, cmd) }()
		synctest.Wait()
		for _, ack := range []string{"", "wrong"} {
			got, err := tuner.Exchange(ctx, screen, Report{State: "guide", Ack: ack})
			if err != nil || got == nil || *got != cmd {
				t.Fatal(got, err)
			}
		}
		report := Report{State: "opening", Channel: &Channel{ID: "1", Name: "one", Number: 1}, Ack: "one"}
		go tuner.Exchange(ctx, screen, report)
		synctest.Wait()
		if len(result) != 0 {
			t.Fatal("opening is not playing")
		}
		report.State = "playing"
		go tuner.Exchange(ctx, screen, report)
		if got := <-result; got.State != "playing" {
			t.Fatal(got)
		}
		if got, _ := tuner.Exchange(ctx, screen, guide); got != nil || tuner.Current(screen).Channel != nil {
			t.Fatal("replayed or stale")
		}
		time.Sleep(26 * time.Second)
		if tuner.Current(screen).State != "unknown" {
			t.Fatal("stale report")
		}
		tuner.LegacyPoll(screen)
		if tuner.Tune(ctx, screen, cmd).State != "unsupported" {
			t.Fatal("legacy guide")
		}
		screen.Generation++
		expired, cancel := context.WithCancel(ctx)
		cancel()
		if tuner.Tune(expired, screen, cmd).State != "pending" {
			t.Fatal("cold startup")
		}
		time.Sleep(46 * time.Second)
		if got, _ := tuner.Exchange(ctx, screen, guide); got != nil {
			t.Fatal("expired")
		}
		tuner.Tune(expired, screen, cmd)
		next := screen
		next.Generation++
		if got, _ := tuner.Exchange(ctx, next, guide); got != nil {
			t.Fatal("cross-generation delivery")
		}
		if _, err := tuner.Exchange(ctx, screen, guide); err != ErrStale {
			t.Fatal("old app won")
		}
	})
}
