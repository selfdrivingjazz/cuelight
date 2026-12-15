package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/media"
	"github.com/selfdrivingjazz/cuelight/internal/control/persistence"
	"github.com/selfdrivingjazz/cuelight/internal/control/store"
	"github.com/selfdrivingjazz/cuelight/internal/media/localcas"
)

func runMediaProbe(ctx context.Context, args []string, lookup func(string) (string, bool), stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("media probe", flag.ContinueOnError)
	flags.SetOutput(stderr)
	missing := flags.Bool("missing", false, "probe audio and video missing duration")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if !*missing || flags.NArg() != 0 {
		fmt.Fprintln(stderr, "usage: cuelight-control media probe --missing")
		return 2
	}
	read := func(name string) string {
		value, _ := lookup("CUELIGHT_CONTROL_" + name)
		return strings.TrimSpace(value)
	}
	databaseURL, casPath := read("DATABASE_URL"), read("CAS_PATH")
	if databaseURL == "" || casPath == "" {
		fmt.Fprintln(stderr, "media probe: set CUELIGHT_CONTROL_DATABASE_URL and CUELIGHT_CONTROL_CAS_PATH")
		return 2
	}
	probe := media.NewFileProbe(read("FFPROBE_PATH"), read("FFMPEG_PATH"))
	if !probe.Available() {
		fmt.Fprintln(stderr, "media probe: install ffprobe or ffmpeg, or set CUELIGHT_CONTROL_FFPROBE_PATH")
		return 1
	}
	if err := backfillMediaMetadata(ctx, databaseURL, casPath, probe, stdout); err != nil {
		fmt.Fprintf(stderr, "media probe: %v\n", err)
		return 1
	}
	return 0
}

func backfillMediaMetadata(ctx context.Context, databaseURL, casPath string, probe media.FileProbe, stdout io.Writer) error {
	if _, err := os.Stat(casPath); err != nil {
		return fmt.Errorf("open CAS: %w", err)
	}
	cas, err := localcas.New(casPath)
	if err != nil {
		return err
	}
	connectCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	db, err := persistence.OpenPostgres(connectCtx, databaseURL, persistence.PoolConfig{MaxOpenConnections: 1, MaxIdleConnections: 1})
	cancel()
	if err != nil {
		return err
	}
	defer db.Close()
	repository, err := store.New(db)
	if err != nil {
		return err
	}
	const batchSize = 100
	var filled, unknown int
	var after string
	for {
		artifacts, err := repository.ArtifactsMissingDuration(ctx, after, batchSize)
		if err != nil {
			return err
		}
		for _, artifact := range artifacts {
			after = artifact.Digest
			object, err := cas.Stat(artifact.Digest)
			if err != nil {
				unknown++
				continue
			}
			metadata := probe.Probe(ctx, object.Path, artifact.MediaType)
			if err := ctx.Err(); err != nil {
				return err
			}
			if metadata != (media.FileMetadata{}) {
				if err := repository.SaveArtifactMetadata(ctx, artifact.Digest, metadata); err != nil {
					return err
				}
			}
			if metadata.DurationSeconds != nil {
				filled++
			} else {
				unknown++
			}
		}
		if len(artifacts) < batchSize {
			_, err := fmt.Fprintf(stdout, "Recorded: %d; unknown: %d\n", filled, unknown)
			return err
		}
	}
}
