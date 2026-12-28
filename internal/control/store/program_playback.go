package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/signals"
)

// The mailbox is live for 25 seconds. A matching programme can resume the
// same history row after brief network loss, but the entire gap is unobserved.
const (
	programFreshness  = 25 * time.Second
	programContinuity = 10 * time.Minute
)

// The app's media_read grant exposes the playable library, not arbitrary
// UUIDs or its own host assignment. Cache grants govern downloads separately.
func (p *programPicture) resolveMedia(ctx context.Context, tx *sql.Tx, app string) error {
	if !webItemIDPattern.MatchString(p.MediaID) || strings.EqualFold(p.MediaID, app) {
		p.MediaID = ""
		return nil
	}
	err := tx.QueryRowContext(ctx, `SELECT m.id::text FROM media m
 LEFT JOIN asset_artifacts aa ON aa.asset_id=m.asset_id AND aa.role='original'
 LEFT JOIN artifacts r ON r.digest=aa.artifact_digest
 WHERE m.id=$1 AND `+playableMediaSQL+`
 AND NOT EXISTS (SELECT FROM screenshot_jobs j WHERE j.result_artifact_digest=r.digest)
 AND NOT EXISTS (SELECT FROM media w WHERE w.thumbnail_source='node' AND w.thumbnail_digest=r.digest)`, p.MediaID).Scan(&p.MediaID)
	if err == sql.ErrNoRows {
		p.MediaID = ""
		return nil
	}
	return err
}

// Only this projection may outlive the current app state. programId identifies
// an occurrence, not the programme: it can change on every lap of a reel.
type programPicture struct {
	State   string `json:"state"`
	Program string `json:"program"`
	MediaID string `json:"mediaId"`
	Channel struct {
		ID     string `json:"id"`
		Number int    `json:"number"`
		Name   string `json:"name"`
	} `json:"channel"`
}

func (p programPicture) label() string {
	name := strings.TrimSpace(p.Channel.Name)
	if p.Channel.Number > 0 {
		return strings.TrimSpace(strconv.Itoa(p.Channel.Number) + " " + name)
	}
	return name
}

// The accepted mailbox upsert serializes app reports; the node lock also
// fences renderer observations and reassignments. A stale sequence, rejected
// grant or aborted transaction must leave no trace in the permanent ledger.
func observeProgram(ctx context.Context, tx *sql.Tx, node, assignment, epoch, app string, raw json.RawMessage, at time.Time, signal *string) error {
	var p programPicture
	if json.Unmarshal(raw, &p) != nil || len(p.Program) > 2048 || len(p.Channel.Name) > 512 ||
		strings.ContainsRune(p.Program, 0) || strings.ContainsRune(p.Channel.Name, 0) ||
		(p.Channel.ID != "" && !signals.Type.MatchString(p.Channel.ID)) {
		p = programPicture{}
	}
	if err := p.resolveMedia(ctx, tx, app); err != nil {
		return err
	}
	p.Program = strings.TrimSpace(p.Program)
	reason := "unknown"
	switch p.State {
	case "playing", "opening":
		if p.Program != "" || p.MediaID != "" {
			reason = "program_changed"
		}
	case "guide", "idle":
		reason = "app_idle"
	case "error":
		if p.Program != "" || p.MediaID != "" {
			reason = "app_error"
		}
	case "paused", "ended", "off_air":
		reason = p.State
	}
	playing := p.State == "playing" && reason == "program_changed"
	label := p.label()
	// Briefly reopening the same reel neither splits it nor advances its
	// last observation. An unresolved opening expires like any other gap.
	var continuing bool
	err := tx.QueryRowContext(ctx, `WITH current AS (
 SELECT i.id, $3::timestamptz-i.last_seen AS elapsed,
 i.last_seen < CASE WHEN i.app_program THEN $4::timestamptz ELSE $5::timestamptz END AS stale,
 CASE
 WHEN i.assignment_id<>$2 THEN coalesce((SELECT stop_reason FROM playback_requests WHERE assignment_id=i.assignment_id),'reassigned')
 WHEN i.app_epoch IS DISTINCT FROM $12::uuid THEN 'app_restarted'
 WHEN i.last_seen<$13 THEN 'observation_gap'
 WHEN $6::text NOT IN ('program_changed','app_error') THEN $6
 WHEN ($6<>'app_error' OR $7<>'' OR $8<>'') AND (i.channel_id IS DISTINCT FROM nullif($7,'') OR i.channel_label IS DISTINCT FROM playback_label(nullif($8,''))) THEN 'channel_changed'
 WHEN i.media_id IS DISTINCT FROM nullif($9,'')::uuid OR i.title IS DISTINCT FROM playback_label(nullif($10,'')) THEN 'program_changed'
 WHEN $6='app_error' THEN 'app_error'
 END AS reason FROM playback_intervals i WHERE i.node_id=$1 AND i.ended_at IS NULL FOR UPDATE
 ) UPDATE playback_intervals i SET
 last_seen=CASE WHEN c.reason IS NULL AND $11 THEN $3 ELSE i.last_seen END,
 gap_count=i.gap_count+CASE WHEN c.reason IS NULL AND $11 AND c.stale THEN 1 ELSE 0 END,
 gap_duration=i.gap_duration+CASE WHEN c.reason IS NULL AND $11 AND c.stale THEN c.elapsed ELSE interval '0' END,
 ended_at=CASE WHEN c.reason IS NULL THEN NULL WHEN c.stale OR c.reason IN ('unknown','app_restarted') THEN i.last_seen ELSE $3 END,
 outcome=CASE WHEN c.reason IS NULL THEN 'playing' WHEN c.stale OR c.reason IN ('unknown','app_restarted') THEN 'unknown'
              WHEN c.reason='app_error' THEN 'failed' ELSE 'played' END,
 stop_reason=CASE WHEN c.stale AND c.reason IS NOT NULL THEN 'observation_gap' ELSE c.reason END
 FROM current c WHERE i.id=c.id RETURNING i.ended_at IS NULL`,
		node, assignment, at, at.Add(-programFreshness), at.Add(-playbackFreshness), reason, p.Channel.ID, label,
		p.MediaID, p.Program, playing, epoch, at.Add(-programContinuity)).Scan(&continuing)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if !playing {
		return nil
	}
	// A choice can keep the current picture. Consume its attribution even
	// then: an automatic cut a moment later is not another user choice.
	if signal != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE node_program_state SET last_play_signal=caused_by WHERE node_id=$1`, node); err != nil {
			return err
		}
	}
	if continuing {
		return nil
	}
	// Only a live, accepted causal signal can identify the requester. The
	// person who assigned the app is not necessarily the person who tuned it.
	_, err = tx.ExecContext(ctx, `INSERT INTO playback_intervals(assignment_id,node_id,screen,generation,app_program,
 channel_id,channel_label,media_id,title,started_at,last_seen,outcome,actor_id,requester,route,request_id,app_epoch)
 SELECT a.id,n.id,n.name,a.desired_generation,true,nullif($2,''),playback_label(nullif($3,'')),nullif($4,'')::uuid,
 playback_label(nullif($5,'')),$6,$6,'playing',u.id,u.name,e.result->>'origin',$7::uuid,n.event_epoch
 FROM assignments a JOIN nodes n ON n.id=a.node_id
 LEFT JOIN audit_events e ON e.action='mcp.node_signal' AND e.result->>'outcome'='ok' AND e.result->>'signalId'=$7::uuid::text
 LEFT JOIN actors u ON u.id=e.actor_id WHERE a.id=$1`, assignment, p.Channel.ID, label, p.MediaID, p.Program, at, signal)
	return err
}
