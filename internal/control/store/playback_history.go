package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/page"
)

var ErrHistoryFilter = errors.New("choose a screen or media item and a valid date range")

// PlaybackHistory reads the immutable labels, not today's library or screen
// names. A day includes programmes already in progress at its start. Use the
// last observation, never the wall clock, as the extent of an open interval.
func (s *Store) PlaybackHistory(ctx context.Context, req page.PageRequest) (page.Response[json.RawMessage], error) {
	var out page.Response[json.RawMessage]
	q, err := req.Normalize()
	if err != nil || q.Sort != "" || q.Search != "" {
		return out, ErrHistoryFilter
	}
	for key := range q.Filters {
		switch key {
		case "nodeId", "mediaId", "from", "until":
		default:
			return out, ErrHistoryFilter
		}
	}
	node, media := q.Filters["nodeId"], q.Filters["mediaId"]
	if node == "" && media == "" || node != "" && !webItemIDPattern.MatchString(node) || media != "" && !webItemIDPattern.MatchString(media) {
		return out, ErrHistoryFilter
	}
	var from, until *time.Time
	for key, dest := range map[string]**time.Time{"from": &from, "until": &until} {
		if value, ok := q.Filters[key]; ok {
			t, err := time.Parse(time.RFC3339Nano, value)
			if err != nil || t.Year() < 1 {
				return out, ErrHistoryFilter
			}
			*dest = &t
		}
	}
	if from != nil && until != nil && !from.Before(*until) {
		return out, ErrHistoryFilter
	}
	resource := "playback:" + node + ":" + media + ":" + q.Filters["from"] + ":" + q.Filters["until"]
	var before *time.Time
	var id int64
	if q.Cursor != "" {
		pos, err := page.DecodeCursor(q.Cursor)
		if err != nil || pos.Resource != resource || pos.Sequence <= 0 {
			return out, page.ErrCursorInvalid
		}
		t, err := time.Parse(time.RFC3339Nano, pos.Value)
		if err != nil {
			return out, page.ErrCursorInvalid
		}
		before, id = &t, pos.Sequence
	}
	// Keep the leading index key explicit even for a generic prepared plan.
	where, key := "node_id=$1", node
	if node == "" {
		where, key = "media_id=$1", media
	} else if media != "" {
		where += " AND media_id=$8"
	}
	if from != nil {
		// Span indexes include single observations and failed starts.
		// Exclude older plays that ended exactly at the boundary; cap
		// open spans at the last observation, not the current time.
		where += ` AND tstzrange(coalesce(started_at,ended_at),ended_at,'[]') && tstzrange($2,$3,'[)')
 AND (coalesce(started_at,ended_at)>=$2 OR ended_at>$2 OR (ended_at IS NULL AND last_seen>=$2))`
	} else {
		where += " AND $2::timestamptz IS NULL"
	}
	args := []any{key, from, until, before, id, q.Limit + 1, programFreshness.Seconds()}
	if node != "" && media != "" {
		args = append(args, media)
	}
	rows, err := s.q(ctx).QueryContext(ctx, `SELECT id,coalesce(started_at,ended_at),jsonb_strip_nulls(jsonb_build_object(
 'id',id,'nodeId',node_id,'screen',screen,'generation',generation,'source',CASE WHEN app_program THEN 'app' ELSE 'direct' END,
 'mediaId',media_id,'title',title,'channel',channel_label,'requester',requester,'startedAt',started_at,
 'lastSeen',last_seen,'endedAt',ended_at,'stopReason',stop_reason,
 'outcome',CASE WHEN app_program AND ended_at IS NULL AND last_seen<statement_timestamp()-$7*interval '1 second' THEN 'unknown' ELSE outcome END,
 'gapCount',nullif(gap_count,0),'gapSeconds',CASE WHEN gap_count>0 THEN extract(epoch FROM gap_duration) END))
 FROM playback_intervals WHERE `+where+`
 AND coalesce(started_at,ended_at)<coalesce($3::timestamptz,'infinity')
 AND (coalesce(started_at,ended_at),id)<(coalesce($4::timestamptz,'infinity'),$5)
 ORDER BY coalesce(started_at,ended_at) DESC,id DESC LIMIT $6`, args...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	items := make([]json.RawMessage, 0, q.Limit)
	var at time.Time
	var next *string
	for rows.Next() {
		if len(items) == q.Limit {
			token, err := page.EncodeCursor(page.Position{Resource: resource, Value: at.UTC().Format(time.RFC3339Nano), Sequence: id})
			if err != nil {
				return out, err
			}
			next = &token
			break
		}
		var data json.RawMessage
		if err := rows.Scan(&id, &at, &data); err != nil {
			return out, err
		}
		items = append(items, data)
	}
	return page.NewResponse(items, next, nil, next != nil), rows.Err()
}
