package store

import (
	"context"
	"strings"
	"testing"

	"github.com/selfdrivingjazz/cuelight/internal/control/media"
)

func TestPostgresArtifactMetadataSurvivesUnprobedRegistration(t *testing.T) {
	repository, _ := newPostgresTestStore(t)
	ctx := context.Background()
	const actor = "00000000-0000-4000-8000-0000000000aa"
	if err := repository.EnsureActor(ctx, actor, "operator"); err != nil {
		t.Fatal(err)
	}
	duration, width, height := 2.375, 720, 480
	artifact := media.Artifact{Digest: strings.Repeat("b", 64), Size: 2345, MediaType: "video/mp4", State: media.ArtifactReady}
	assetIDs := []string{"00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"}
	register := func(id string) {
		t.Helper()
		if _, err := repository.RegisterAsset(ctx, media.Mutation{ActorID: actor, IdempotencyKey: id}, media.Asset{ID: id, Name: "clip.mp4", Artifact: artifact}); err != nil {
			t.Fatal(err)
		}
	}
	register(assetIDs[0])
	missing, err := repository.ArtifactsMissingDuration(ctx, "", 100)
	if err != nil || len(missing) != 1 || missing[0].Digest != artifact.Digest {
		t.Fatalf("missing candidates: %+v (%v)", missing, err)
	}
	if err := repository.SaveArtifactMetadata(ctx, artifact.Digest, media.FileMetadata{
		DurationSeconds: &duration, Width: &width, Height: &height, VideoCodec: "h264", AudioCodec: "aac",
	}); err != nil {
		t.Fatal(err)
	}
	register(assetIDs[1])
	for _, id := range assetIDs {
		item, err := repository.CreateMedia(ctx, media.Mutation{ActorID: actor, IdempotencyKey: id}, media.Media{
			ID: id, AssetID: id, Title: "Clip", Playback: media.Playback{Fit: "fit", Volume: 100},
		})
		if err != nil {
			t.Fatal(err)
		}
		if item.DurationSeconds == nil || *item.DurationSeconds != duration || item.Width == nil || *item.Width != width ||
			item.Height == nil || *item.Height != height || item.VideoCodec != "h264" || item.AudioCodec != "aac" {
			t.Fatalf("metadata lost for %s: %+v", id, item.FileMetadata)
		}
	}
	missing, err = repository.ArtifactsMissingDuration(ctx, "", 100)
	if err != nil || len(missing) != 0 {
		t.Fatalf("known duration returned as missing: %+v (%v)", missing, err)
	}
}
