package release

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/assignment"
	"github.com/selfdrivingjazz/cuelight/internal/control/media"
	canonical "github.com/selfdrivingjazz/cuelight/internal/release"
)

type catalogFixture struct {
	media     map[string]TargetMedia
	playlists map[string][]PlaylistEntry
}

func (c catalogFixture) TargetMedia(_ context.Context, id string) (TargetMedia, error) {
	value, ok := c.media[id]
	if !ok {
		return TargetMedia{}, assignment.ErrTargetNotFound
	}
	return value, nil
}

func (c catalogFixture) TargetPlaylist(_ context.Context, id string) ([]PlaylistEntry, error) {
	value, ok := c.playlists[id]
	if !ok {
		return nil, assignment.ErrTargetNotFound
	}
	return value, nil
}

func targetFixture(t *testing.T, catalog catalogFixture) TargetPublisher {
	t.Helper()
	repository := newReleaseRepositoryFixture()
	service := publishFixture(t, repository, &artifactFixture{artifacts: []Artifact{readyArtifact()}}, compatibleProfile())
	return TargetPublisher{
		Media: service, Catalog: catalog, Releases: repository, Signer: service.Signer,
		MinimumProtocolVersion: canonical.ProtocolV1,
		Now:                    func() time.Time { return time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC) },
	}
}

func TestTargetPublisherMarksAppAccessWebMedia(t *testing.T) {
	publisher := targetFixture(t, catalogFixture{media: map[string]TargetMedia{
		"page": {ID: "page", Kind: media.KindWeb, URL: "https://example.com/board"},
		"app":  {ID: "app", Kind: media.KindWeb, URL: "https://apps.example/guide", AppAccess: true},
	}})
	plain, err := publisher.PublishTarget(context.Background(), "actor", "key-1", "page", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if web, ok := plain.Payload.WebPresentation(); !ok || web.URL != "https://example.com/board" || web.AppAccess || web.MediaID != "" {
		t.Fatalf("plain web release = %#v", plain.Payload.Presentation)
	}
	app, err := publisher.PublishTarget(context.Background(), "actor", "key-2", "app", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if web, ok := app.Payload.WebPresentation(); !ok || web.URL != "https://apps.example/guide" || !web.AppAccess || web.MediaID != "app" {
		t.Fatalf("app web release = %#v", app.Payload.Presentation)
	}
}

func TestGalleryReleaseKeepsOldPlayerSignatureValid(t *testing.T) {
	ctx := context.Background()
	display := canonical.DisplayMetadata{Title: "Tide Geometry", Artist: "Screen Study", Source: "Artist archive", Credit: "Courtesy of the artist"}
	publisher := targetFixture(t, catalogFixture{media: map[string]TargetMedia{
		"media": {ID: "media", Kind: media.KindFile, AssetID: "asset-one", Playback: media.Playback{Fit: "fit", Volume: 100}, Display: display},
	}})
	for _, gallery := range []bool{false, true} {
		envelope, err := publisher.PublishTarget(ctx, "actor", fmt.Sprint(gallery), "media", "", "", gallery)
		if err != nil {
			t.Fatal(err)
		}
		privateKey := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
		envelope, err = canonical.Sign(envelope.ID, "publisher", envelope.Payload, privateKey)
		if err != nil {
			t.Fatal(err)
		}
		if err := canonical.Verify(envelope, "publisher", privateKey.Public().(ed25519.PublicKey), "1.0"); err != nil {
			t.Fatal(err)
		}
		// 0.2.10 decoded known fields and re-encoded them to verify the
		// digest. An unknown signed field would disappear on re-encoding.
		var old struct {
			SchemaVersion          string `json:"schemaVersion"`
			MinimumProtocolVersion string `json:"minimumProtocolVersion"`
			Presentation           struct {
				Kind  string `json:"kind"`
				Media struct {
					Playback struct {
						AssetID              string   `json:"assetId"`
						Fit                  string   `json:"fit"`
						Loop                 bool     `json:"loop"`
						Muted                bool     `json:"muted"`
						Volume               int      `json:"volume"`
						ImageDurationSeconds int      `json:"imageDurationSeconds,omitempty"`
						Orientation          int      `json:"orientation"`
						Delivery             []string `json:"allowedDeliveryModes"`
					} `json:"playback"`
				} `json:"media"`
			} `json:"presentation"`
			Artifacts        []canonical.Artifact `json:"artifacts"`
			RequiredFeatures []string             `json:"requiredFeatures"`
		}
		payload, err := json.Marshal(envelope.Payload)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(payload, &old); err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(old)
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(encoded)
		signature, err := base64.StdEncoding.DecodeString(envelope.Signature)
		if err != nil {
			t.Fatal(err)
		}
		acceptedByOld := ed25519.Verify(privateKey.Public().(ed25519.PublicKey), []byte(hex.EncodeToString(digest[:])), signature)
		if gallery {
			playback, _ := envelope.Payload.MediaPlayback()
			if acceptedByOld || playback.Display == nil || *playback.Display != display || !slices.Contains(old.RequiredFeatures, canonical.FeatureGallery) {
				t.Fatalf("gallery payload not attributed and gated: %s", payload)
			}
			playback.Display.Title = "Tampered"
			if err := canonical.Verify(envelope, "publisher", privateKey.Public().(ed25519.PublicKey), "1.0"); err == nil {
				t.Fatal("changing attribution did not invalidate signature")
			}
		} else if !acceptedByOld || slices.Contains(old.RequiredFeatures, canonical.FeatureGallery) {
			t.Fatalf("0.2.10 would reject compatible payload: %s", payload)
		}
	}
}

func TestTargetPublisherLoopsPlaylistsAndRequiresWebFeatureForWebItems(t *testing.T) {
	artifact := readyArtifact()
	artifact.MediaType = "image/png"
	fileOnly := []PlaylistEntry{{ID: "a", DurationSeconds: 3600, AssetID: "asset-one", Artifact: artifact, Display: canonical.DisplayMetadata{Title: "After the Rain", Artist: "The Circle"}}}
	mixed := append(slices.Clone(fileOnly), PlaylistEntry{ID: "w", DurationSeconds: 1800, Web: &TargetMedia{Kind: media.KindWeb, URL: "https://example.com/board"}})
	publisher := targetFixture(t, catalogFixture{playlists: map[string][]PlaylistEntry{"files": fileOnly, "mixed": mixed, "empty": nil}})

	files, err := publisher.PublishTarget(context.Background(), "actor", "files-key", "", "files", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(files.Payload.RequiredFeatures, canonical.FeatureWeb) || len(files.Payload.Presentation.MediaSchedule.Items) != 24 {
		t.Fatalf("file playlist release = features %v items %d", files.Payload.RequiredFeatures, len(files.Payload.Presentation.MediaSchedule.Items))
	}

	envelope, err := publisher.PublishTarget(context.Background(), "actor", "mixed-key", "", "mixed", "", false)
	if err != nil {
		t.Fatal(err)
	}
	schedule := envelope.Payload.Presentation.MediaSchedule
	if !slices.Contains(envelope.Payload.RequiredFeatures, canonical.FeatureWeb) || schedule.Window.StartsAt != "2026-10-04T12:00:00Z" || schedule.Window.EndsAt != "2026-10-05T12:00:00Z" {
		t.Fatalf("mixed playlist release = features %v window %#v", envelope.Payload.RequiredFeatures, schedule.Window)
	}
	if len(schedule.Items) != 32 || schedule.Items[1].Web == nil || schedule.Items[1].Web.URL != "https://example.com/board" || schedule.Items[2].ArtifactDigest != artifact.Digest {
		t.Fatalf("mixed playlist items = %#v", schedule.Items[:3])
	}
	if !envelope.Payload.AllowsDeliveryMode(DeliveryCacheThenPlay) {
		t.Fatal("playlist release must allow cache_then_play for its file items")
	}

	gallery, err := publisher.PublishTarget(context.Background(), "actor", "gallery-key", "", "mixed", "", true)
	if err != nil {
		t.Fatal(err)
	}
	gallerySchedule, _ := gallery.Payload.MediaSchedulePlayback()
	if gallerySchedule.Items[0].Display == nil || *gallerySchedule.Items[0].Display != fileOnly[0].Display ||
		gallerySchedule.Items[2].Display == nil || *gallerySchedule.Items[2].Display != fileOnly[0].Display || gallerySchedule.Items[1].Display != nil {
		t.Fatalf("wrong placement of playlist attribution: %#v", gallerySchedule.Items[:3])
	}

	if _, err := publisher.PublishTarget(context.Background(), "actor", "empty-key", "", "empty", "", false); err != ErrPlaylistEmpty {
		t.Fatalf("empty playlist error = %v", err)
	}
}
