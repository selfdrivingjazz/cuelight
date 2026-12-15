// Package importer turns public URLs into library items and single-screen assignments.
package importer

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/page"
)

// Call is bound to the authenticated caller. Upload data is consumed synchronously.
type Call func(ctx context.Context, operation string, args map[string]any) (json.RawMessage, error)

type HTTPError struct{ Status int }

func (e *HTTPError) Error() string { return fmt.Sprintf("Cuelight HTTP %d", e.Status) }

var errResponse = errors.New("invalid response from Cuelight")

func invoke[T any](ctx context.Context, call Call, operation string, args map[string]any) (T, error) {
	var result T
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	data, err := call(ctx, operation, args)
	if err != nil {
		return result, err
	}
	if json.Unmarshal(data, &result) != nil {
		return result, errResponse
	}
	return result, nil
}

// Only project the fields an import-only caller needs, including on reuse.
// In particular, existing catalog rows may contain signed URLs or private notes.
type item struct {
	ID              string   `json:"id"`
	Kind            string   `json:"kind"`
	Title           string   `json:"title"`
	DurationSeconds *float64 `json:"durationSeconds,omitempty"`
	Artifact        artifact `json:"artifact,omitzero"`
}

type artifact struct {
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
	MediaType string `json:"mediaType"`
}

// Keep scratch and extractor resource use bounded across concurrent requests.
var slots = make(chan struct{}, 2)
var publishing = make(chan struct{}, 1)

func Import(ctx context.Context, call Call, raw string) (json.RawMessage, error) {
	media, err := importMedia(ctx, call, raw)
	if err != nil {
		return nil, err
	}
	return json.Marshal(media)
}

func importMedia(ctx context.Context, call Call, raw string) (item, error) {
	ctx, cancel := context.WithTimeout(ctx, 210*time.Second)
	defer cancel()
	source, err := publicURL(ctx, raw)
	if err != nil {
		return item{}, err
	}
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	default:
		return item{}, errors.New("both video import slots are busy")
	}
	worker, err := newWorker()
	if err != nil {
		return item{}, err
	}
	defer os.RemoveAll(worker.dir)
	title, err := worker.download(ctx, source)
	if errors.Is(err, errWebPage) {
		// The URL is an untrusted live page, never a grant to read the library.
		return create(ctx, call, map[string]any{"kind": "web", "url": raw, "title": source.Hostname()})
	}
	if err != nil {
		return item{}, err
	}
	file, err := worker.openVideo()
	if err != nil {
		return item{}, err
	}
	defer file.Close()
	return publish(ctx, call, file, title)
}

func create(ctx context.Context, call Call, body map[string]any) (item, error) {
	media, err := invoke[item](ctx, call, "createMedia", map[string]any{"idempotencyKey": rand.Text(), "body": body})
	if err == nil && (media.ID == "" || media.Kind != body["kind"]) {
		return item{}, errResponse
	}
	return media, err
}

func publish(ctx context.Context, call Call, file *os.File, title string) (item, error) {
	h := sha256.New()
	size, err := io.Copy(h, io.LimitReader(file, maxBytes+1))
	if err != nil || size <= 0 || size > maxBytes {
		return item{}, errSize
	}
	digest := hex.EncodeToString(h.Sum(nil))
	// Serialize lookup + creation, not the download or the acknowledgement.
	// User-editable source tags cannot certify that the bytes are the same.
	select {
	case publishing <- struct{}{}:
		defer func() { <-publishing }()
	case <-ctx.Done():
		return item{}, ctx.Err()
	}
	args := map[string]any{"kind": "file", "mediaType": "video", "playable": true, "limit": page.MaxLimit}
	for {
		list, err := invoke[page.Response[item]](ctx, call, "listMedia", args)
		if err != nil {
			return item{}, err
		}
		for _, existing := range list.Items {
			if existing.Artifact.Digest == digest {
				return existing, nil
			}
		}
		if list.Page.NextCursor == nil {
			break
		}
		args["cursor"] = *list.Page.NextCursor
	}
	upload, err := invoke[struct {
		ID            string
		MaxChunkBytes int64
	}](ctx, call, "createUpload", map[string]any{
		"idempotencyKey": rand.Text(),
		"body":           map[string]any{"name": "video.mp4", "length": size, "mediaType": "video/mp4"},
	})
	if err != nil {
		return item{}, err
	}
	if upload.ID == "" || upload.MaxChunkBytes <= 0 {
		return item{}, errResponse
	}
	buf := make([]byte, min(size, upload.MaxChunkBytes, 4<<20))
	for offset := int64(0); offset < size; {
		chunk := buf[:min(int64(len(buf)), size-offset)]
		if _, err := file.ReadAt(chunk, offset); err != nil {
			return item{}, errors.New("could not read downloaded video")
		}
		chunkCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		_, err := call(chunkCtx, "appendUpload", map[string]any{"uploadId": upload.ID, "uploadOffset": offset, "data": chunk})
		cancel()
		if err != nil {
			return item{}, err
		}
		offset += int64(len(chunk))
	}
	asset, err := invoke[struct {
		ID       string
		Artifact artifact
	}](ctx, call, "completeUpload", map[string]any{"uploadId": upload.ID, "idempotencyKey": rand.Text()})
	if err != nil {
		return item{}, err
	}
	if asset.ID == "" || asset.Artifact.Digest != digest {
		return item{}, errors.New("uploaded video digest mismatch")
	}
	return create(ctx, call, map[string]any{
		"kind": "file", "assetId": asset.ID, "title": title,
		"playback": map[string]any{"fit": "fit", "loop": true, "muted": true, "volume": 0, "orientation": 0},
	})
}

type node struct {
	ID                string `json:"id"`
	Name              string `json:"name"`
	DesiredGeneration int64  `json:"desiredGeneration"`
}

func findNode(ctx context.Context, call Call, name string) (node, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var target node
	args := map[string]any{"limit": page.MaxLimit}
	noMatch := errors.New("node name must match exactly one screen")
	for {
		list, err := invoke[page.Response[node]](ctx, call, "listNodes", args)
		if err != nil {
			return node{}, err
		}
		for _, n := range list.Items {
			if strings.EqualFold(n.Name, name) {
				if target.ID != "" {
					return node{}, noMatch
				}
				target = n
			}
		}
		if list.Page.NextCursor == nil {
			break
		}
		args["cursor"] = *list.Page.NextCursor
	}
	if target.ID == "" {
		return node{}, noMatch
	}
	return target, nil
}

func Play(ctx context.Context, call Call, name, raw string) (json.RawMessage, error) {
	target, err := findNode(ctx, call, name)
	if err != nil {
		return nil, err
	}
	media, err := importMedia(ctx, call, raw)
	if err != nil {
		return nil, err
	}
	return assign(ctx, call, target, media, raw)
}

func assign(ctx context.Context, call Call, target node, media item, raw string) (json.RawMessage, error) {
	assignCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	assignment, err := call(assignCtx, "putNodeAssignment", map[string]any{
		"nodeId": target.ID, "idempotencyKey": rand.Text(), "ifMatch": fmt.Sprintf(`"generation:%d"`, target.DesiredGeneration),
		"body": map[string]any{"mediaId": media.ID, "expectedGeneration": target.DesiredGeneration, "deliveryMode": "stream"},
	})
	if err != nil {
		return nil, err
	}
	var assigned struct {
		DesiredGeneration int64
		ReleaseDigest     string
	}
	if json.Unmarshal(assignment, &assigned) != nil || assigned.DesiredGeneration <= target.DesiredGeneration || assigned.ReleaseDigest == "" {
		return nil, errResponse
	}
	source, _ := url.Parse(raw)
	source.RawQuery, source.Fragment, source.ForceQuery = "", "", false
	result := map[string]any{"node": target, "url": source.String(), "mediaId": media.ID, "mediaKind": media.Kind,
		"assignedGeneration": assigned.DesiredGeneration, "assignment": assignment, "playing": false}
	if media.Artifact.Digest != "" {
		result["mediaDigest"] = media.Artifact.Digest
	}
	// An unassigned browser sleeps 25 seconds between polls. Allow its
	// first poll and the same rendering window as an already active screen.
	wait := 10 * time.Second
	if target.DesiredGeneration == 0 {
		wait += 25 * time.Second
	}
	ctx, stop := context.WithTimeout(ctx, wait)
	defer stop()
	for ctx.Err() == nil {
		report, err := invoke[status](ctx, call, "getNodeStatus", map[string]any{"nodeId": target.ID})
		if err == nil {
			result["player"] = report
			age := time.Since(report.ReportedAt)
			if report.ObservedGeneration == assigned.DesiredGeneration && report.RenderingReleaseDigest == assigned.ReleaseDigest &&
				report.CurrentContent.ReleaseDigest == assigned.ReleaseDigest && report.CurrentContent.State == "playing" && age >= 0 && age < 30*time.Second {
				result["playing"] = true
				return json.Marshal(result)
			}
		} else if failure, ok := errors.AsType[*HTTPError](err); !ok || failure.Status != http.StatusNotFound {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
	result["reportError"] = "Assignment succeeded but playback is unconfirmed"
	return json.Marshal(result)
}

type status struct {
	ObservedGeneration     int64     `json:"observedGeneration"`
	RenderingReleaseDigest string    `json:"renderingReleaseDigest"`
	ReportedAt             time.Time `json:"reportedAt,omitzero"`
	CurrentContent         struct {
		ReleaseDigest string `json:"releaseDigest"`
		State         string `json:"state"`
	} `json:"currentContent,omitzero"`
}
