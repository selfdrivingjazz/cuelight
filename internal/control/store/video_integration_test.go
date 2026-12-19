package store

import (
	"errors"
	"strings"
	"testing"

	"github.com/selfdrivingjazz/cuelight/internal/control/media"
)

func TestPostgresVideoJobsRespectManualPosterAndWithdrawal(t *testing.T) {
	repo, db := newPostgresTestStore(t)
	ctx := t.Context()
	const actor = "00000000-0000-4000-8000-0000000000aa"
	if err := repo.EnsureActor(ctx, actor, "operator"); err != nil {
		t.Fatal(err)
	}
	source := media.Artifact{Digest: strings.Repeat("a", 64), MediaType: "video/mp4", Size: 200, State: media.ArtifactReady}
	for _, id := range []string{"00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"} {
		mutation := media.Mutation{ActorID: actor, IdempotencyKey: id}
		if _, err := repo.RegisterAsset(ctx, mutation, media.Asset{ID: id, Name: "repeat.mp4", Artifact: source}); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.CreateMedia(ctx, mutation, media.Media{ID: id, AssetID: id, Title: "Repeat", Playback: media.Playback{Fit: "fit"}}); err != nil {
			t.Fatal(err)
		}
	}
	claim := func(profile string) media.VideoJob {
		t.Helper()
		job, err := repo.ClaimVideoJob(ctx)
		if err != nil || job == nil || job.Profile != profile {
			t.Fatalf("wanted %s job, got %+v: %v", profile, job, err)
		}
		return *job
	}
	poster := claim("poster")
	manual := media.Thumbnail{Digest: strings.Repeat("b", 64), MediaType: media.ThumbnailMediaType, Width: 100, Height: 50}
	if err := repo.PutMediaThumbnail(ctx, source.Digest, manual, 50); err != nil {
		t.Fatal(err)
	}
	auto := media.Artifact{Digest: strings.Repeat("c", 64), Size: 60, MediaType: media.ThumbnailMediaType, State: media.ArtifactReady,
		Metadata: media.FileMetadata{Width: &manual.Width, Height: &manual.Height}}
	if err := repo.FinishVideoJob(ctx, poster, auto); err != nil {
		t.Fatal(err)
	}
	item, err := repo.UploadedVideo(ctx, source.Digest)
	if err != nil || item.Thumbnail == nil || *item.Thumbnail != manual {
		t.Fatalf("manual poster overwritten: %+v, %v", item.Thumbnail, err)
	}
	job := claim("720p")
	claim("1080p")
	if next, err := repo.ClaimVideoJob(ctx); err != nil || next != nil {
		t.Fatalf("duplicate work while leased: %+v, %v", next, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE artifacts SET state='quarantined' WHERE digest=$1`, source.Digest); err != nil {
		t.Fatal(err)
	}
	if err := repo.FinishVideoJob(ctx, job, source); !errors.Is(err, media.ErrArtifactUnavailable) {
		t.Fatalf("withdrawn source reused: %v", err)
	}
}
