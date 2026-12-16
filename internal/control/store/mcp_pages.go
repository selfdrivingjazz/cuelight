package store

import (
	"context"
	"encoding/json"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/page"
)

// These native lists are snapshots or expose a sequence-only cursor. Select
// only the fields allowed over MCP, before transferring a page from Postgres.
// No profile settings, browser credentials, event data or signed envelopes.
const profilePage = `
	SELECT p.id::text, jsonb_build_object('id',p.id,'name',p.name,'version',p.version,
		'active',COALESCE(p.id = (SELECT profile_id FROM profile_activations ORDER BY activated_at DESC, id DESC LIMIT 1),false),
		'screenCount',(SELECT count(*) FROM profile_screens WHERE profile_id = p.id))
	FROM profiles p WHERE p.id::text > $1 ORDER BY p.id::text LIMIT $2`

const browserPage = `
	SELECT n.id::text, jsonb_build_object('id',n.id,'name',n.name,'createdAt',n.created_at,
		'lastSeenAt',(SELECT last_seen_at FROM browser_node_credentials WHERE node_id=n.id AND revoked_at IS NULL ORDER BY created_at DESC LIMIT 1))
	FROM nodes n WHERE n.node_class='browser' AND n.credential_state <> 'revoked'
	AND n.id::text > $1 ORDER BY n.id::text LIMIT $2`

const softwareNodePage = `
	SELECT n.id::text, jsonb_build_object('id',n.id,'nodeId',n.id,'nodeName',n.name,
		'running',COALESCE(r.report->>'softwareVersion',''),'target',COALESCE(t.version,''))
	FROM nodes n LEFT JOIN node_capability_reports r ON r.node_id=n.id
	LEFT JOIN node_software_targets t ON t.node_id=n.id
	WHERE n.credential_state <> 'revoked' AND n.id::text > $1 ORDER BY n.id::text LIMIT $2`

const softwareReleasePage = `
	SELECT r.version, jsonb_build_object('id',r.version,'version',r.version,'channel',r.channel,
		'publishedAt',r.published_at,'minimumProtocolVersion',r.minimum_protocol_version,
		'artifactCount',(SELECT count(*) FROM software_release_artifacts WHERE version=r.version))
	FROM software_releases r
	WHERE $1='' OR (r.published_at,r.version)<((SELECT published_at FROM software_releases WHERE version=$1),$1)
	ORDER BY r.published_at DESC, r.version DESC LIMIT $2`

// A batch shares an ingestion timestamp. Include the full primary key as
// the tie-breaker; sequences restart at one on recovery. Use the server's
// ingestion order so a newly issued epoch sorts after the prior one.
const eventPage = `
	SELECT event_epoch::text, jsonb_build_object('id',event_id,'epoch',event_epoch,
		'sequence',sequence,'type',event->>'type','occurredAt',event->'occurredAt'),created_at,sequence
	FROM node_events WHERE node_id=$3 AND (created_at,event_epoch::text,sequence)>($4,$1,$5)
	ORDER BY created_at,event_epoch::text,sequence LIMIT $2`

func (s *Store) MCPMetadataPage(ctx context.Context, operation, nodeID string, req page.PageRequest) (page.Response[json.RawMessage], error) {
	var out page.Response[json.RawMessage]
	q, err := req.Normalize()
	if err != nil {
		return out, err
	}
	resource := operation + ":" + nodeID
	var pos page.Position
	if q.Cursor != "" {
		pos, err = page.DecodeCursor(q.Cursor)
		if err != nil || pos.Resource != resource || pos.ID == "" {
			return out, page.ErrCursorInvalid
		}
	}
	args := []any{pos.ID, q.Limit + 1}
	var query string
	var at time.Time
	switch operation {
	case "listProfiles":
		query = profilePage
	case "listBrowserNodes":
		query = browserPage
	case "listNodeSoftware":
		query = softwareNodePage
	case "listSoftwareReleases":
		query = softwareReleasePage
	case "listNodeEvents":
		query = eventPage
		if q.Cursor != "" {
			at, err = time.Parse(time.RFC3339Nano, pos.Value)
			if err != nil || pos.Sequence < 1 {
				return out, page.ErrCursorInvalid
			}
		}
		args = append(args, nodeID, at, pos.Sequence)
	default:
		return out, page.ErrSortInvalid
	}
	rows, err := s.q(ctx).QueryContext(ctx, query, args...)
	if err != nil {
		return out, wrap("read metadata page", err)
	}
	defer rows.Close()
	items := make([]json.RawMessage, 0, q.Limit)
	var data []byte
	dest := []any{&pos.ID, &data}
	if query == eventPage {
		dest = append(dest, &at, &pos.Sequence)
	}
	for rows.Next() {
		if len(items) == q.Limit {
			pos.Resource = resource
			if query == eventPage {
				pos.Value = at.UTC().Format(time.RFC3339Nano)
			}
			next, err := page.EncodeCursor(pos)
			if err != nil {
				return out, err
			}
			return page.NewResponse(items, &next, nil, true), nil
		}
		if err := rows.Scan(dest...); err != nil {
			return out, wrap("scan metadata", err)
		}
		items = append(items, data)
	}
	return page.NewResponse(items, nil, nil, false), wrap("iterate metadata", rows.Err())
}
