package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/player/client"
)

type cacheRetrySource struct {
	*managedSource
	desired           client.Assignment
	pollErr, fetchErr error
}

func (s *cacheRetrySource) GetAssignment(_ context.Context, etag string, _ time.Duration) (client.AssignmentResult, error) {
	if s.pollErr != nil {
		err := s.pollErr
		s.pollErr = nil
		return client.AssignmentResult{}, err
	}
	if s.desired.ID == "" {
		return client.AssignmentResult{}, &client.StatusError{StatusCode: http.StatusNotFound}
	}
	if etag == s.desired.ReleaseID {
		return client.AssignmentResult{NotModified: true, ServerTime: time.Now()}, nil
	}
	return client.AssignmentResult{Assignment: s.desired, ETag: s.desired.ReleaseID, ServerTime: time.Now()}, nil
}

func (s *cacheRetrySource) FetchRelease(ctx context.Context, id string) (client.ReleaseEnvelope, error) {
	if s.fetchErr != nil {
		err := s.fetchErr
		s.fetchErr = nil
		return client.ReleaseEnvelope{}, err
	}
	return s.fakeController.FetchRelease(ctx, id)
}

func TestCacheFirstPolicyRetriesOnlyCurrentAssignment(t *testing.T) {
	for _, mode := range []string{"unchanged", "poll disconnected", "retry disconnected", "superseded while waiting", "superseded at retry", "withdrawn", "offline", "limit too small"} {
		t.Run(mode, func(t *testing.T) {
			// Use the production journal: the failed generation is already
			// recorded when the controller responds Not Modified.
			h, source, _, _ := assetHarness(t, 64)
			h.clock.now = time.Now()
			install := func(n int64, body string) client.Assignment {
				h.installRelease(t, []byte(body), DeliveryCacheThenPlay)
				source.artifacts[h.artifactDigest] = []byte(body)
				return h.assignment(n, DeliveryCacheThenPlay)
			}
			c := &cacheRetrySource{managedSource: &managedSource{assetController: source, err: errors.New("offline")}, desired: install(1, "old")}
			c.policy.MaxBytes = 64
			r := h.runtime
			r.deps.Controller = c
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c.afterReport = func() {
				poll := len(c.reports)
				if poll <= 2 && (len(c.gets) > 0 || len(h.renderer.commits) > 0) {
					t.Fatal("wrote or started an artifact before learning the limit")
				}
				switch poll {
				case 1:
					payload, err := json.Marshal(c.report)
					var wire map[string]json.RawMessage
					if err != nil || json.Unmarshal(payload, &wire) != nil || wire["budgetBytes"] != nil {
						t.Fatalf("reported an unknown player limit as a number: %s %v", payload, err)
					}
					if mode == "superseded while waiting" {
						c.desired = install(2, "new")
					}
				case 2:
					if mode != "offline" {
						c.err = nil
					}
					switch mode {
					case "poll disconnected":
						c.pollErr = errors.New("offline")
					case "retry disconnected":
						c.fetchErr = &client.StatusError{StatusCode: http.StatusServiceUnavailable}
					case "superseded at retry":
						c.desired = install(2, "new")
					case "withdrawn":
						c.desired = client.Assignment{}
					case "limit too small":
						c.policy.MaxBytes = 1
					}
				case 5:
					cancel()
				}
			}
			if err := r.Run(ctx); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			if mode != "offline" && c.report.BudgetBytes != c.policy.MaxBytes {
				t.Fatalf("missing effective budget: %+v", c.report)
			}
			if mode == "offline" || mode == "withdrawn" || mode == "limit too small" {
				wantFetches := 1
				if mode == "limit too small" {
					wantFetches++
				}
				if len(c.gets) != 0 || h.renderer.starts != 0 || c.fetches != wantFetches {
					t.Fatalf("unexpected retry: downloads=%v starts=%d fetches=%d", c.gets, h.renderer.starts, c.fetches)
				}
				return
			}
			if !slices.Equal(c.gets, []string{string(c.artifact)}) || len(h.renderer.commits) != 1 || r.Snapshot().ObservedGeneration != uint64(c.desired.DesiredGeneration) {
				t.Fatalf("failed to recover current generation: downloads=%v commits=%d status=%+v", c.gets, len(h.renderer.commits), r.Snapshot())
			}
			if data, err := os.ReadFile(h.renderer.commits[0].Source); err != nil || string(data) != string(c.artifact) {
				t.Fatalf("wrong local media: %q %v", data, err)
			}
		})
	}
}
