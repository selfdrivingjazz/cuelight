package importer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/media/localcas"
)

func TestPublishChunkedAndReuseDigest(t *testing.T) {
	cas, err := localcas.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.CreateTemp(t.TempDir(), "mp4")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	const content = "verified video bytes"
	if _, err := file.WriteString(content); err != nil {
		t.Fatal(err)
	}
	type key struct{}
	ctx := context.WithValue(t.Context(), key{}, "caller")
	var staged bytes.Buffer
	var object localcas.Object
	var stored json.RawMessage
	call := func(ctx context.Context, op string, args map[string]any) (json.RawMessage, error) {
		if ctx.Value(key{}) != "caller" {
			t.Fatal("lost actor context")
		}
		if op != "appendUpload" && op != "listMedia" {
			if k, _ := args["idempotencyKey"].(string); len(k) < 16 {
				t.Fatal("missing idempotency key")
			}
		}
		switch op {
		case "listMedia":
			if args["cursor"] == nil {
				return json.RawMessage(`{"items":[{"id":"other","kind":"file","artifact":{"digest":"different"}}],"page":{"nextCursor":"second"}}`), nil
			}
			return json.RawMessage(`{"items":[` + string(stored) + `]}`), nil
		case "createUpload":
			if stored != nil {
				t.Fatal("uploaded duplicate video")
			}
			if args["body"].(map[string]any)["length"] != int64(len(content)) {
				t.Fatal("incorrect length")
			}
			return json.RawMessage(`{"id":"upload","maxChunkBytes":7}`), nil
		case "appendUpload":
			chunk := args["data"].([]byte)
			if len(chunk) > 7 || args["uploadId"] != "upload" || args["uploadOffset"] != int64(staged.Len()) {
				t.Fatalf("bad chunk: %v", args)
			}
			staged.Write(chunk)
			return nil, nil
		case "completeUpload":
			object, err = cas.Put(&staged, "")
			if err != nil {
				t.Fatal(err)
			}
			return json.RawMessage(fmt.Sprintf(`{"id":"asset","artifact":{"digest":%q}}`, object.Digest)), nil
		case "createMedia":
			body := args["body"].(map[string]any)
			if body["kind"] != "file" || body["assetId"] != "asset" || body["title"] != "Original" {
				t.Fatalf("wrong media: %v", body)
			}
			stored = json.RawMessage(fmt.Sprintf(`{"id":"media","kind":"file","title":"Original","description":"private notes","artifact":{"digest":%q}}`, object.Digest))
			return stored, nil
		default:
			t.Fatalf("unexpected %s", op)
			return nil, nil
		}
	}
	for _, title := range []string{"Original", "Repost"} {
		if _, err := file.Seek(0, 0); err != nil {
			t.Fatal(err)
		}
		got, err := publish(ctx, call, file, title)
		if err != nil || got.ID != "media" || got.Title != "Original" || got.Artifact.Digest != object.Digest {
			t.Fatalf("published %+v: %v", got, err)
		}
	}
	if data, err := os.ReadFile(object.Path); err != nil || string(data) != content {
		t.Fatalf("wrong CAS object: %s %v", data, err)
	}
}

func TestRejectAmbiguousNameBeforeImport(t *testing.T) {
	call := func(ctx context.Context, op string, args map[string]any) (json.RawMessage, error) {
		if op != "listNodes" {
			t.Fatalf("unexpected %s", op)
		}
		if args["cursor"] == nil {
			return json.RawMessage(`{"items":[{"id":"a","name":"Hall"}],"page":{"nextCursor":"second"}}`), nil
		}
		return json.RawMessage(`{"items":[{"id":"b","name":"HALL"}]}`), nil
	}
	if _, err := Play(t.Context(), call, "hall", "https://1.1.1.1"); err == nil || !strings.Contains(err.Error(), "exactly one") {
		t.Fatalf("ambiguous name: %v", err)
	}
}

func TestFirstAssignmentWaitsForIdleBrowserPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		call := func(ctx context.Context, op string, args map[string]any) (json.RawMessage, error) {
			if op == "putNodeAssignment" {
				return json.RawMessage(`{"desiredGeneration":1,"releaseDigest":"active"}`), nil
			}
			if time.Since(start) < 25*time.Second {
				return nil, &HTTPError{Status: 404}
			}
			s := status{ObservedGeneration: 1, RenderingReleaseDigest: "active", ReportedAt: time.Now()}
			s.CurrentContent.State = "playing"
			s.CurrentContent.ReleaseDigest = "active"
			return json.Marshal(s)
		}
		out, err := assign(t.Context(), call, node{ID: "idle"}, item{ID: "first"}, "https://example.org/")
		if err != nil || !bytes.Contains(out, []byte(`"playing":true`)) {
			t.Fatalf("late browser poll: %s %v", out, err)
		}
	})
}

func TestAckFreshMatchingReportOnly(t *testing.T) {
	for _, mode := range []string{"fresh", "timeout", "unavailable", "stale-generation"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				reports := 0
				call := func(ctx context.Context, op string, args map[string]any) (json.RawMessage, error) {
					if args["nodeId"] != "target" {
						t.Fatal("wrong node")
					}
					if op == "putNodeAssignment" {
						body := args["body"].(map[string]any)
						if args["ifMatch"] != `"generation:7"` || body["expectedGeneration"] != int64(7) || body["mediaId"] != "media" || body["deliveryMode"] != "stream" {
							t.Fatalf("incorrect assignment: %v", args)
						}
						if mode == "stale-generation" {
							return nil, &HTTPError{Status: 412}
						}
						return json.RawMessage(`{"desiredGeneration":8,"releaseDigest":"release"}`), nil
					}
					if op != "getNodeStatus" {
						t.Fatalf("unexpected %s", op)
					}
					reports++
					if mode == "unavailable" {
						return nil, &HTTPError{Status: 503}
					}
					s := status{ObservedGeneration: 8, RenderingReleaseDigest: "release", ReportedAt: time.Now()}
					s.CurrentContent.State = "playing"
					s.CurrentContent.ReleaseDigest = "release"
					switch reports {
					case 1:
						return nil, &HTTPError{Status: 404}
					case 2:
						s.ReportedAt = time.Time{}
					case 3:
						s.ReportedAt = time.Now().Add(-30 * time.Second)
					case 4:
						s.ObservedGeneration--
					case 5:
						s.RenderingReleaseDigest = "old"
					case 6:
						s.CurrentContent.ReleaseDigest = "old"
					case 7:
						s.CurrentContent.State = "loading"
					case 8:
						s.ReportedAt = time.Now().Add(time.Second)
					default:
						if mode == "timeout" {
							<-ctx.Done()
							return nil, ctx.Err()
						}
					}
					return json.Marshal(s)
				}
				data, err := assign(t.Context(), call, node{ID: "target", DesiredGeneration: 7}, item{ID: "media", Kind: "file"}, "https://1.1.1.1/video.mp4?private=1#private")
				if mode == "stale-generation" {
					failure, ok := errors.AsType[*HTTPError](err)
					if !ok || failure.Status != 412 || reports != 0 {
						t.Fatalf("conflict: %v, reports=%d", err, reports)
					}
					return
				}
				var result struct {
					Playing            bool
					AssignedGeneration int64
					ReportError        string
				}
				if err != nil || json.Unmarshal(data, &result) != nil || result.AssignedGeneration != 8 || bytes.Contains(data, []byte("private")) {
					t.Fatalf("assignment: %s %v", data, err)
				}
				if result.Playing != (mode == "fresh") || result.Playing != (result.ReportError == "") {
					t.Fatalf("ack: %s", data)
				}
				want := map[string]time.Duration{"fresh": 8 * time.Second, "timeout": 10 * time.Second, "unavailable": 0}[mode]
				if elapsed := time.Since(start); elapsed != want {
					t.Fatalf("waited %v, want %v", elapsed, want)
				}
			})
		})
	}
}
