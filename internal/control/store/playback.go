package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/player/client"
)

// Native players flush after a 30s long poll; browsers heartbeat after 25s.
// Allow for one polling cycle plus delivery and renderer work, not a second
// missed native poll. Unknown gaps end at the last actual observation.
const playbackFreshness = 55 * time.Second

// Report and event ingestion already hold the node lock and have checked the
// epoch and sequence. Never turn a desired assignment into playback evidence.
func (s *Store) observePlayback(ctx context.Context, tx *sql.Tx, node string, report *client.NodeReport) error {
	for _, c := range report.Conditions {
		if c.Type == "Rendering" && !c.Status && (c.Reason == "PlaybackFailed" || c.Reason == "UnsupportedPresentation") {
			return s.failedPlayback(ctx, tx, node, report.DesiredGenerationSeen)
		}
		if c.Type != "PlaybackHealthy" {
			continue
		}
		if (!c.Status && c.Reason == "CandidateFailed") || c.Reason == "RolledBackToLastKnownGood" {
			if err := s.failedPlayback(ctx, tx, node, report.DesiredGenerationSeen); err != nil {
				return err
			}
			if report.ObservedGeneration == report.DesiredGenerationSeen {
				return nil
			}
		} else if !c.Status && c.Reason == "ActiveRendererDied" {
			return s.failedPlayback(ctx, tx, node, report.ObservedGeneration)
		}
	}
	state := "unknown"
	digest := reportDigest(report.RenderingReleaseDigest)
	// An offline gap is not a continuous interval, even if the controller was
	// offline too and its periodic sweep has not yet run.
	var now time.Time
	if err := tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return err
	}
	var active string
	cutoff := now.Add(-playbackFreshness)
	fresh := report.ReportedAt == nil || !report.ReportedAt.Before(cutoff)
	if c := report.CurrentContent; fresh && digest != "" && report.ObservedGeneration > 0 {
		if c == nil {
			// Older players report the rendering generation but not per-item
			// state. Start the fallback clock without inventing a play interval.
			if _, err := tx.ExecContext(ctx, `UPDATE node_overrides o SET deadline=$4::timestamptz+o.duration_seconds*interval '1 second'
 FROM assignments a WHERE a.id=o.assignment_id AND o.node_id=$1 AND a.desired_generation=$2 AND a.release_digest=$3 AND o.policy='until_end' AND o.deadline IS NULL`, node, report.ObservedGeneration, digest, now); err != nil {
				return err
			}
		} else if c.ReleaseDigest == digest {
			var direct bool
			err := tx.QueryRowContext(ctx, `SELECT a.id::text,a.media_id IS NOT NULL AND NOT `+signedAppSQL+`
 FROM assignments a JOIN releases r ON r.id=a.release_id WHERE a.node_id=$1 AND a.desired_generation=$2 AND a.release_digest=$3
 AND ($4='' OR a.media_id IS NULL OR a.media_id::text=$4 OR `+signedAppSQL+`)`, node, report.ObservedGeneration, digest, c.MediaID).Scan(&active, &direct)
			if err == nil {
				state = c.State
			} else if err != sql.ErrNoRows {
				return err
			}
			if !direct || state != client.ContentStatePlaying {
				active = ""
			}
		}
	}
	// Seeing the host web page (or no per-item state on an older player)
	// neither confirms nor ends a programme. A new renderer or an explicit
	// stop does. Delayed player reports cannot replace a newer app interval.
	if _, err := tx.ExecContext(ctx, `WITH closing AS (
 SELECT id,last_seen < CASE WHEN app_program THEN $7::timestamptz ELSE $5::timestamptz END AS gap
 FROM playback_intervals WHERE node_id=$1 AND ended_at IS NULL AND
 ((NOT app_program AND (assignment_id::text<>$2 OR last_seen<$5)) OR
  (app_program AND ($6>generation OR ($6=generation AND $4 IN ('paused','ended','off_air')))))
 ) UPDATE playback_intervals i SET
 ended_at=CASE WHEN gap OR $4 IN ('stale','unknown') THEN last_seen ELSE $3 END,
 outcome=CASE WHEN gap OR $4 IN ('stale','unknown') THEN 'unknown' ELSE 'played' END,
 stop_reason=CASE WHEN gap THEN 'observation_gap' WHEN $4 IN ('stale','unknown') THEN 'unknown' ELSE coalesce((SELECT stop_reason FROM playback_requests WHERE assignment_id=i.assignment_id),$4) END
 FROM closing c WHERE i.id=c.id AND i.ended_at IS NULL`, node, active, now, state, cutoff, report.ObservedGeneration, now.Add(-programFreshness)); err != nil {
		return err
	}
	if active == "" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE node_overrides SET deadline=$2::timestamptz+duration_seconds*interval '1 second' WHERE assignment_id=$1 AND policy='until_end' AND deadline IS NULL`, active, now); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO playback_intervals(assignment_id,node_id,screen,generation,media_id,title,actor_id,requester,route,request_id,started_at,last_seen,outcome)
 SELECT a.id,n.id,n.name,a.desired_generation,a.media_id,coalesce(p.title,playback_label(m.title)),p.actor_id,p.requester,p.route,p.request_id,$2,$2,'playing' FROM assignments a JOIN nodes n ON n.id=a.node_id JOIN media m ON m.id=a.media_id LEFT JOIN playback_requests p ON p.assignment_id=a.id WHERE a.id=$1
 ON CONFLICT(node_id) WHERE ended_at IS NULL DO UPDATE SET last_seen=excluded.last_seen
 WHERE playback_intervals.assignment_id=excluded.assignment_id`, active, now)
	return err
}

// The native renderer can report rollback with the previous release still
// playing. A failed attempt has no fabricated start time.
func (s *Store) failedPlayback(ctx context.Context, tx *sql.Tx, node string, generation int64) error {
	if generation <= 0 {
		return nil
	}
	// Observed failure ends a live interval even on permanent assignments.
	// The same generation may recover and fail again without a reassignment.
	result, err := tx.ExecContext(ctx, `UPDATE playback_intervals SET
 ended_at=CASE WHEN app_program AND last_seen<statement_timestamp()-$3*interval '1 second' THEN last_seen ELSE clock_timestamp() END,
 outcome=CASE WHEN app_program AND last_seen<statement_timestamp()-$3*interval '1 second' THEN 'unknown' ELSE 'failed' END,
 stop_reason=CASE WHEN app_program AND last_seen<statement_timestamp()-$3*interval '1 second' THEN 'observation_gap' ELSE 'failed' END
 WHERE node_id=$1 AND generation=$2 AND ended_at IS NULL`, node, generation, programFreshness.Seconds())
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	var id string
	if err := tx.QueryRowContext(ctx, `SELECT coalesce((SELECT o.assignment_id::text FROM node_overrides o JOIN assignments a ON a.id=o.assignment_id WHERE o.node_id=$1 AND a.desired_generation=$2),'')`, node, generation).Scan(&id); err != nil || id == "" {
		return err
	}
	if count == 0 {
		if _, err := tx.ExecContext(ctx, `INSERT INTO playback_intervals(assignment_id,node_id,screen,generation,media_id,title,actor_id,requester,route,request_id,last_seen,ended_at,outcome,stop_reason)
 SELECT a.id,n.id,n.name,a.desired_generation,a.media_id,coalesce(p.title,playback_label(m.title)),p.actor_id,p.requester,p.route,p.request_id,now(),now(),'failed','failed' FROM assignments a JOIN nodes n ON n.id=a.node_id JOIN media m ON m.id=a.media_id LEFT JOIN playback_requests p ON p.assignment_id=a.id WHERE a.id=$1`, id); err != nil {
			return err
		}
	}
	_, _, err = s.ClearOverride(WithPlayback(ctx, PlaybackRequest{Route: "automatic"}), node, generation, "", "failed", "")
	return err
}
