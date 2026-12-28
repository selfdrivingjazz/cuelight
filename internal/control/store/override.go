package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/assignment"
	"github.com/selfdrivingjazz/cuelight/internal/control/pki"
)

var (
	ErrRateLimited = errors.New("too many interruptions")
	ErrNoBase      = errors.New("assign content to the screen first")
	ErrDuration    = errors.New("duration unknown; specify a return time")
)

type PlaybackRequest struct {
	Route, ID              string
	Policy                 *ReturnPolicy
	ExpectedName           string
	ExpectedChoiceRevision *int64
}
type playbackKey struct{}

func WithPlayback(ctx context.Context, request PlaybackRequest) context.Context {
	return context.WithValue(ctx, playbackKey{}, request)
}

type ReturnPolicy struct {
	ForSeconds *int64     `json:"for_seconds,omitempty"`
	UntilTime  *time.Time `json:"until_time,omitempty"`
	UntilEnd   bool       `json:"until_end,omitempty"`
}

func (p ReturnPolicy) Validate() error {
	n := 0
	if p.ForSeconds != nil {
		n++
		if *p.ForSeconds <= 0 || *p.ForSeconds > 253402300799-time.Now().Unix() {
			return assignment.ErrInvalidAssignment
		}
	}
	if p.UntilTime != nil {
		n++
		if !p.UntilTime.After(time.Now()) {
			return assignment.ErrInvalidAssignment
		}
	}
	if p.UntilEnd {
		n++
	}
	if n > 1 {
		return assignment.ErrInvalidAssignment
	}
	return nil
}

func (t *assignmentTransaction) interrupt(v assignment.Assignment, policy ReturnPolicy) error {
	if err := policy.Validate(); err != nil {
		return err
	}
	if v.ExpectedGeneration == 0 {
		return ErrNoBase
	}
	// Node lock serializes screen quotas. Lock the actor too for cross-screen bursts.
	if _, err := t.tx.ExecContext(t.ctx, `SELECT id FROM actors WHERE id=$1 FOR NO KEY UPDATE`, v.CreatedBy); err != nil {
		return err
	}
	var limited bool
	if err := t.tx.QueryRowContext(t.ctx, `SELECT count(*) FILTER(WHERE actor_id=$1)>=4 OR count(*) FILTER(WHERE node_id=$2)>=4 FROM playback_requests WHERE temporary AND stop_reason IS DISTINCT FROM 'republished' AND requested_at>statement_timestamp()-interval '10 seconds'`, v.CreatedBy, v.NodeID).Scan(&limited); err != nil {
		return err
	}
	if limited {
		return ErrRateLimited
	}
	kind := "until_cleared"
	var deadline *time.Time
	var duration *float64
	switch {
	case policy.ForSeconds != nil:
		kind = "for_seconds"
		now := time.Now()
		at := time.Unix(now.Unix()+*policy.ForSeconds, int64(now.Nanosecond())).UTC()
		deadline = &at
	case policy.UntilTime != nil:
		kind = "until_time"
		deadline = policy.UntilTime
	case policy.UntilEnd:
		kind = "until_end"
		if err := t.tx.QueryRowContext(t.ctx, `SELECT r.duration_seconds FROM media m LEFT JOIN asset_artifacts a ON a.asset_id=m.asset_id AND a.role='original' LEFT JOIN artifacts r ON r.digest=a.artifact_digest WHERE m.id=$1`, v.MediaID).Scan(&duration); err != nil {
			return err
		}
		if duration == nil {
			return ErrDuration
		}
	}
	// Preserve the original base, including its signed release and remote policy,
	// across replacements. Never retain the app's arbitrary state payload.
	_, err := t.tx.ExecContext(t.ctx, `INSERT INTO node_overrides(node_id,assignment_id,media_id,base_id,base_media,base_playlist,base_composition,policy,deadline,duration_seconds,resume_label)
 SELECT a.node_id,$2,$7,a.id,a.media_id,a.playlist_id,a.composition_id,$4,$5,$6,left(playback_label(s.state->>'resumeLabel'),160)
 FROM assignments a JOIN nodes n ON n.id=a.node_id LEFT JOIN node_program_state s ON s.assignment_id=a.id AND s.event_epoch=n.event_epoch
 WHERE a.node_id=$1 AND a.desired_generation=$3
 ON CONFLICT(node_id) DO UPDATE SET assignment_id=excluded.assignment_id,media_id=excluded.media_id,policy=excluded.policy,deadline=excluded.deadline,duration_seconds=excluded.duration_seconds,adopted=false`, v.NodeID, v.ID, v.ExpectedGeneration, kind, deadline, duration, v.MediaID)
	return err
}

func (t *assignmentTransaction) trackAssignment(v assignment.Assignment, restoring string) error {
	req, _ := t.ctx.Value(playbackKey{}).(PlaybackRequest)
	reason := "reassigned"
	if req.Route == "" {
		req.Route = "operator"
	}
	if restoring != "" {
		reason = restoring
	} else if req.Policy != nil {
		reason = "replaced"
	}
	if _, err := t.tx.ExecContext(t.ctx, `UPDATE playback_requests SET stop_reason=$3 WHERE assignment_id=(SELECT id FROM assignments WHERE node_id=$1 AND desired_generation=$2)`, v.NodeID, v.ExpectedGeneration, reason); err != nil {
		return err
	}
	if req.Policy != nil {
		if err := t.interrupt(v, *req.Policy); err != nil {
			return err
		}
	} else if _, err := t.tx.ExecContext(t.ctx, `DELETE FROM node_overrides WHERE node_id=$1`, v.NodeID); err != nil {
		return err
	}
	actor := v.CreatedBy
	if restoring != "" && (req.Route == "phone" || req.Route == "automatic") {
		actor = ""
	}
	if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO playback_requests(assignment_id,node_id,media_id,title,actor_id,requester,route,request_id,temporary,resumed)
 SELECT a.id,a.node_id,a.media_id,playback_label(m.title),u.id,u.name,$3,coalesce(nullif($4,'')::uuid,gen_random_uuid()),$5,$6 FROM assignments a LEFT JOIN media m ON m.id=a.media_id LEFT JOIN actors u ON u.id=nullif($2,'')::uuid WHERE a.id=$1`, v.ID, actor, req.Route, req.ID, req.Policy != nil, restoring != ""); err != nil {
		return err
	}
	if restoring != "" {
		if _, err := t.tx.ExecContext(t.ctx, `UPDATE node_placements SET assignment_id=$2 WHERE node_id=$1 AND expires_at>clock_timestamp()`, v.NodeID, v.ID); err != nil {
			return err
		}
	}
	if restoring != "" || req.Policy != nil {
		return bumpPlacementRevision(t.ctx, t.tx, v.NodeID)
	}
	return endPlacements(t.ctx, t.tx, v.NodeID)
}

// ClearOverride serializes all return paths with permanent assignments. A
// nonzero generation guards timers, player failures and stale phone presses.
// A pinned tune can restore only its own app; otherwise the caller must use
// the normal, fully authorized launch path.
func (s *Store) ClearOverride(ctx context.Context, node string, generation int64, actor, reason, pin string) (assignment.Assignment, bool, error) {
	var restored assignment.Assignment
	var changed bool
	err := s.Transact(ctx, node, func(tx assignment.Transaction) error {
		t := tx.(*assignmentTransaction)
		base, found, err := t.assignment(`SELECT b.id::text,b.node_id::text,coalesce(b.media_id::text,''),coalesce(b.playlist_id::text,''),coalesce(b.composition_id::text,''),b.release_id::text,b.release_digest,b.delivery_mode,n.desired_generation,n.desired_generation+1,b.remote_input,b.show_qr,b.created_by::text
 FROM node_overrides o JOIN nodes n ON n.id=o.node_id JOIN assignments a ON a.id=o.assignment_id AND a.desired_generation=n.desired_generation JOIN assignments b ON b.id=o.base_id
 WHERE o.node_id=$1 AND ($2::bigint=0 OR n.desired_generation=$2)
 AND ($3='' OR b.media_id::text=$3 AND EXISTS (SELECT FROM assignments a JOIN releases r ON r.id=a.release_id WHERE a.id=b.id AND `+signedAppSQL+`))
 AND ($4<>'expired' OR o.deadline<=clock_timestamp())`, node, generation, pin, reason)
		if err != nil || !found {
			return err
		}
		base.ID, err = t.NewAssignmentID()
		if err != nil {
			return err
		}
		if actor != "" {
			base.CreatedBy = actor
		}
		if err = t.insertAssignment(base, reason); err != nil {
			return err
		}
		if err = (assignment.Service{Assignments: s}).RecomputeAuthorizations(t.ctx, node); err != nil {
			return err
		}
		restored, changed = base, true
		return nil
	})
	return restored, changed, err
}

func (s *Store) expireOverrides(ctx context.Context, node string) error {
	rows, err := s.q(ctx).QueryContext(ctx, `SELECT o.node_id::text,a.desired_generation FROM node_overrides o JOIN assignments a ON a.id=o.assignment_id WHERE o.deadline<=statement_timestamp() AND ($1='' OR o.node_id::text=$1)`, node)
	if err != nil {
		return err
	}
	type due struct {
		node       string
		generation int64
	}
	var pending []due
	for rows.Next() {
		var d due
		if err := rows.Scan(&d.node, &d.generation); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	ctx = WithPlayback(ctx, PlaybackRequest{Route: "automatic"})
	var failures error
	for _, d := range pending {
		if _, _, err := s.ClearOverride(ctx, d.node, d.generation, "", "expired", ""); err != nil {
			failures = errors.Join(failures, err)
		}
	}
	return failures
}

func (s *Store) expirePlayback(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `UPDATE playback_intervals i SET ended_at=last_seen,outcome='unknown',stop_reason='observation_gap'
 WHERE ended_at IS NULL AND last_seen<statement_timestamp()-interval '1 second' * CASE
 WHEN NOT app_program THEN $1::float8
 WHEN EXISTS (SELECT FROM nodes n WHERE n.id=i.node_id AND n.desired_generation=i.generation
              AND n.event_epoch=i.app_epoch AND n.credential_state='active') THEN $2::float8
 ELSE $3::float8 END`, playbackFreshness.Seconds(), programContinuity.Seconds(), programFreshness.Seconds())
	return err
}

func (s *Store) RunOverrides(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if err := s.expireOverrides(ctx, ""); err != nil && ctx.Err() == nil {
			slog.Error("return expired overrides", "error", err)
		}
		if err := s.expirePlayback(ctx); err != nil && ctx.Err() == nil {
			slog.Error("close stale playback intervals", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// AdoptOverride attaches a known previous app assignment to a stranded direct
// assignment without touching the generation, authorizations, or player.
func (s *Store) AdoptOverride(ctx context.Context, node, media string, generation, revision int64) error {
	return s.Transact(ctx, node, func(tx assignment.Transaction) error {
		t := tx.(*assignmentTransaction)
		result, err := t.tx.ExecContext(t.ctx, `INSERT INTO node_overrides(node_id,assignment_id,media_id,base_id,base_media,policy,resume_label,adopted)
 SELECT n.id,c.id,c.media_id,a.id,a.media_id,'until_cleared',left(playback_label(s.state->>'resumeLabel'),160),true
 FROM nodes n JOIN assignments c ON c.node_id=n.id AND c.desired_generation=n.desired_generation
 JOIN assignments a ON a.node_id=n.id AND a.desired_generation<c.desired_generation
 JOIN releases r ON r.id=a.release_id JOIN media m ON m.id=a.media_id AND m.app_access
 LEFT JOIN node_program_state s ON s.assignment_id=a.id AND s.event_epoch=n.event_epoch
 WHERE n.id=$1 AND n.desired_generation=$2 AND n.choice_revision=$4 AND a.media_id=$3 AND `+signedAppSQL+`
 AND c.media_id IS NOT NULL AND NOT EXISTS (
   SELECT FROM assignments a JOIN releases r ON r.id=a.release_id WHERE a.id=c.id AND `+signedAppSQL+`)
 ORDER BY a.desired_generation DESC LIMIT 1 FOR SHARE OF m
 ON CONFLICT (node_id) DO UPDATE SET adopted=true
 WHERE node_overrides.adopted AND node_overrides.assignment_id=excluded.assignment_id AND node_overrides.base_id=excluded.base_id`, node, generation, media, revision)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return assignment.ErrGenerationConflict
		}
		return nil
	})
}

// NowPlaying separates the desired interruption from fresh player evidence.
func (s *Store) NowPlaying(ctx context.Context, node string) (json.RawMessage, error) {
	if err := s.expireOverrides(ctx, node); err != nil {
		return nil, err
	}
	var out json.RawMessage
	err := s.q(ctx).QueryRowContext(ctx, `SELECT jsonb_build_object('node',n.name,'nodeId',n.id,'generation',n.desired_generation,'choiceRevision',n.choice_revision,
 'base',CASE WHEN b.id IS NOT NULL THEN jsonb_strip_nulls(jsonb_build_object('mediaId',b.media_id,'playlistId',b.playlist_id,'compositionId',b.composition_id,'title',playback_label(coalesce(bm.title,p.name,c.name)),'resumeLabel',o.resume_label,'deliveryMode',b.delivery_mode,'remoteInput',b.remote_input,'showQr',b.show_qr)) END,
 'override',CASE WHEN o.node_id IS NOT NULL THEN jsonb_strip_nulls(jsonb_build_object('mediaId',a.media_id,'title',coalesce(q.title,playback_label(m.title)),'requestedBy',coalesce(q.requester,u.name),'route',q.route,'requestId',q.request_id,'returnPolicy',o.policy,'deadline',o.deadline,'fallbackSeconds',o.duration_seconds)) END,
 'state',CASE WHEN least(s.updated_at,(s.report->>'reportedAt')::timestamptz)>statement_timestamp()-$2*interval '1 second'
 AND s.report->>'observedGeneration'=n.desired_generation::text AND s.report->>'renderingReleaseDigest'=a.release_digest
 AND s.report#>>'{currentContent,releaseDigest}'=a.release_digest
 AND (a.media_id IS NULL OR m.app_access OR coalesce(nullif(s.report#>>'{currentContent,mediaId}',''),a.media_id::text)=a.media_id::text)
 THEN coalesce(s.report#>>'{currentContent,state}','unknown') ELSE 'unknown' END)
 FROM nodes n LEFT JOIN assignments a ON a.node_id=n.id AND a.desired_generation=n.desired_generation LEFT JOIN node_overrides o ON o.assignment_id=a.id LEFT JOIN assignments b ON b.id=coalesce(o.base_id,a.id) LEFT JOIN media m ON m.id=a.media_id LEFT JOIN media bm ON bm.id=b.media_id LEFT JOIN playlists p ON p.id=b.playlist_id LEFT JOIN compositions c ON c.id=b.composition_id LEFT JOIN actors u ON u.id=a.created_by LEFT JOIN playback_requests q ON q.assignment_id=a.id LEFT JOIN node_report_snapshots s ON s.node_id=n.id AND s.event_epoch=n.event_epoch WHERE n.id=$1 AND n.credential_state<>'revoked'`, node, playbackFreshness.Seconds()).Scan(&out)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, pki.ErrNodeNotFound
	}
	return out, err
}
