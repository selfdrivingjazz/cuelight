package mcpapi

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/signals"
)

func randomID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&15 | 64
	b[8] = b[8]&63 | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

type event struct {
	Origin                        string `json:"origin"`
	Outcome                       string `json:"outcome"`
	Resource                      string `json:"resource,omitempty"`
	Node                          string `json:"nodeId,omitempty"`
	Target                        string `json:"target,omitempty"`
	SignalID                      string `json:"signalId,omitempty"`
	SignalType                    string `json:"signalType,omitempty"`
	Assignment                    string `json:"assignmentId,omitempty"`
	Previous                      *int64 `json:"previousVersion,omitempty"`
	Version                       *int64 `json:"version,omitempty"`
	Destructive                   bool   `json:"destructive,omitempty"`
	operation, actor, correlation string
	revision                      json.RawMessage
}

func validID(v any) string {
	x, _ := v.(string)
	if uuid.MatchString(x) {
		return x
	}
	return ""
}
func newEvent(p principal, name string, args map[string]any) *event {
	e := &event{Origin: p.origin, operation: name, actor: p.actor.ID, correlation: p.correlation, Node: validID(args["nodeId"])}
	if e.Origin == "" {
		e.Origin = "unverified"
	}
	if e.correlation == "" {
		e.correlation = randomID()
	}
	if name == "node_signal" {
		e.SignalID = validID(args["requestId"])
		e.Node = validID(args["node"])
		if kind := text(args["type"]); signals.Type.MatchString(kind) {
			e.SignalType = kind
		}
	}
	if name == "create_screenshot" {
		e.Node = validID(objectValue(args["body"])["nodeId"])
	}
	for _, key := range []string{"jobId", "assetId", "profileId", "releaseId", "id", "placementId", "mediaId", "compositionId", "playlistId", "uploadId", "nodeId"} {
		if e.Resource = validID(args[key]); e.Resource != "" {
			break
		}
	}
	return e
}
func (e *event) record(ctx context.Context, tx *sql.Tx, outcome string) error {
	e.Outcome = outcome
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	id := randomID()
	if _, err = tx.ExecContext(ctx, `INSERT INTO audit_events(id,actor_id,action,result,correlation_id) VALUES($1,NULLIF($2,'')::uuid,$3,$4,$5)`, id, e.actor, "mcp."+e.operation, data, e.correlation); err != nil {
		return err
	}
	if len(e.revision) > 0 && outcome == "ok" {
		_, err = tx.ExecContext(ctx, `INSERT INTO mcp_revisions VALUES($1,$2)`, id, e.revision)
	}
	return err
}
func (s *service) receipt(ctx context.Context, e *event, callErr error) error {
	outcome := "ok"
	if errors.Is(callErr, denied) {
		outcome = "denied"
	} else if callErr != nil {
		outcome = "failed"
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	return s.store.MCPTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error { return e.record(ctx, tx, outcome) })
}
func (s *service) history(ctx context.Context, p principal, args map[string]any) (json.RawMessage, error) {
	limit := 50
	if n, ok := args["limit"].(float64); ok {
		limit = int(n)
	}
	var actions []string
	for _, op := range s.ops {
		if op.allowed(p) {
			actions = append(actions, "mcp."+op.Name)
			if op.Name == "node_signal" {
				actions = append(actions, "mcp.signal_ack")
			}
		}
	}
	var data []byte
	err := s.store.MCPTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT COALESCE(jsonb_agg(entry),'[]') FROM (
 SELECT jsonb_build_object('at',created_at,'operation',substr(action,5),'actorId',actor_id,'correlation',correlation_id)||result entry
 FROM audit_events WHERE action LIKE 'mcp.%' AND action=ANY($1::text[]) AND ($2='' OR result->>'resource'=$2 OR result->>'nodeId'=$2 OR result->>'target'=$2)
 ORDER BY created_at DESC LIMIT $3) recent`, actions, validID(args["resourceId"]), limit).Scan(&data)
	})
	return data, err
}

// Lock the same rows as the domain mutation. An edit that removes other
// authors' work cannot sneak through as a replacement or a reassignment.
func (e *event) before(ctx context.Context, tx *sql.Tx, p principal, id string, r *http.Request, body map[string]any) error {
	restricted := p.role != "organizer"
	var owner string
	var err error
	switch id {
	case "updateMedia", "deleteMedia":
		var app bool
		err = tx.QueryRowContext(ctx, `SELECT created_by::text,version,app_access,to_jsonb(m) FROM media m WHERE id=$1 FOR UPDATE`, e.Resource).Scan(&owner, &e.Previous, &app, &e.revision)
		if err == nil && p.grant != nil && app {
			return denied
		}
		if err == nil && id == "deleteMedia" {
			e.Destructive = true
			var used bool
			err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM profile_screens WHERE media_id=$1) OR EXISTS(SELECT FROM playlist_items WHERE media_id=$1) OR EXISTS(SELECT FROM (SELECT DISTINCT ON(node_id) media_id FROM assignments ORDER BY node_id,desired_generation DESC) a WHERE media_id=$1)`, e.Resource).Scan(&used)
			if used {
				return conflict
			}
		}
	case "updateComposition", "deleteComposition":
		err = tx.QueryRowContext(ctx, `SELECT created_by::text,version,to_jsonb(c) FROM compositions c WHERE id=$1 FOR UPDATE`, e.Resource).Scan(&owner, &e.Previous, &e.revision)
		e.Destructive = id == "deleteComposition"
		if err == nil && !e.Destructive && restricted {
			var old struct{ Layers []struct{ ID string } }
			if err = json.Unmarshal(e.revision, &old); err != nil {
				return err
			}
			next := map[string]bool{}
			for _, item := range arrayValue(body["layers"]) {
				next[text(objectValue(item)["id"])] = true
			}
			removed := 0
			for _, item := range old.Layers {
				if !next[item.ID] {
					removed++
				}
			}
			if removed > 1 {
				return denied
			}
			e.Destructive = removed > 0
		}
	case "updatePlaylist":
		err = tx.QueryRowContext(ctx, `SELECT created_by::text,version,to_jsonb(p) FROM playlists p WHERE id=$1 FOR UPDATE`, e.Resource).Scan(&owner, &e.Previous, &e.revision)
		if err != nil {
			break
		}
		var items []byte
		err = tx.QueryRowContext(ctx, `SELECT COALESCE(jsonb_agg(to_jsonb(i)||jsonb_build_object('media_id',coalesce(i.media_id,m.id)) ORDER BY position),'[]') FROM playlist_items i LEFT JOIN media m ON m.asset_id=i.asset_id WHERE playlist_id=$1`, e.Resource).Scan(&items)
		if err != nil {
			return err
		}
		e.revision, err = json.Marshal(map[string]json.RawMessage{"playlist": e.revision, "items": items})
		if err != nil {
			return err
		}
		var old []struct {
			Media string `json:"media_id"`
			Asset string `json:"asset_id"`
		}
		if err = json.Unmarshal(items, &old); err != nil {
			return err
		}
		counts := map[string]int{}
		for _, item := range arrayValue(body["items"]) {
			v := objectValue(item)
			counts[text(v["mediaId"])] += 1
			counts[text(v["assetId"])] += 1
		}
		removed := 0
		for _, item := range old {
			switch {
			case item.Media != "" && counts[item.Media] > 0:
				counts[item.Media]--
			case item.Asset != "" && counts[item.Asset] > 0:
				counts[item.Asset]--
			default:
				removed++
			}
		}
		if restricted && removed > 1 {
			return denied
		}
		e.Destructive = removed > 0
	case "appendUpload", "completeUpload":
		err = tx.QueryRowContext(ctx, `SELECT created_by::text,received_length FROM uploads WHERE id=$1 FOR UPDATE`, e.Resource).Scan(&owner, &e.Previous)
		if err == nil && restricted && owner != p.actor.ID {
			return denied
		}
	case "updateNode", "updateScreenPreferences", "putNodeAssignment", "createNodePlacement", "deleteNodePlacement", "clearNodePlacements":
		var generation, revision int64
		err = tx.QueryRowContext(ctx, `SELECT desired_generation,screen_preferences_revision,jsonb_build_object('name',name,'galleryMode',gallery_mode,'uiScale',ui_scale) FROM nodes WHERE id=$1 AND credential_state<>'revoked' FOR UPDATE`, e.Node).Scan(&generation, &revision, &e.revision)
		if err != nil {
			break
		}
		e.Previous = &revision
		switch id {
		case "updateNode":
			e.Previous = nil
		case "putNodeAssignment":
			e.Previous = &generation
			if r.Header.Get("If-Match") != fmt.Sprintf(`"generation:%d"`, generation) {
				return conflict
			}
			for _, key := range []string{"mediaId", "playlistId", "compositionId"} {
				if e.Target = validID(body[key]); e.Target != "" {
					break
				}
			}
			var n int
			var own bool
			err = tx.QueryRowContext(ctx, `SELECT count(*),coalesce(bool_and(created_by=$2),true) FROM node_placements WHERE node_id=$1 AND expires_at>now()`, e.Node, p.actor.ID).Scan(&n, &own)
			if err != nil {
				return err
			}
			if restricted && (!own || n > 1) {
				return denied
			}
			e.Destructive = n > 0
			err = tx.QueryRowContext(ctx, `SELECT jsonb_build_object('assignment',(SELECT to_jsonb(a) FROM assignments a WHERE node_id=$1 ORDER BY desired_generation DESC LIMIT 1),'placements',(SELECT jsonb_agg(p) FROM node_placements p WHERE node_id=$1))`, e.Node).Scan(&e.revision)
		case "createNodePlacement", "deleteNodePlacement", "clearNodePlacements":
			err = tx.QueryRowContext(ctx, `SELECT coalesce((SELECT revision FROM node_placement_state WHERE node_id=$1),0)`, e.Node).Scan(&e.Previous)
			if err != nil {
				return err
			}
			switch id {
			case "deleteNodePlacement":
				e.Destructive = true
				err = tx.QueryRowContext(ctx, `SELECT created_by::text,to_jsonb(p) FROM node_placements p WHERE id=$1 AND node_id=$2 FOR UPDATE`, e.Resource, e.Node).Scan(&owner, &e.revision)
			case "clearNodePlacements":
				e.Destructive = true
				err = tx.QueryRowContext(ctx, `SELECT coalesce(jsonb_agg(p),'[]') FROM node_placements p WHERE node_id=$1`, e.Node).Scan(&e.revision)
			case "createNodePlacement":
				err = tx.QueryRowContext(ctx, `SELECT created_by::text,to_jsonb(p) FROM node_placements p WHERE node_id=$1 AND zone_id=$2 AND expires_at>now() FOR UPDATE`, e.Node, r.PathValue("zoneId")).Scan(&owner, &e.revision)
				if errors.Is(err, sql.ErrNoRows) {
					err = nil
					e.revision = nil
				} else {
					e.Destructive = true
				}
			}
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		return notFound
	}
	if err != nil {
		return err
	}
	if restricted && e.Destructive && owner != "" && owner != p.actor.ID {
		return denied
	}
	if e.Destructive && p.grant != nil {
		if _, err := tx.ExecContext(ctx, `SELECT id FROM actors WHERE id=$1 FOR NO KEY UPDATE`, p.actor.ID); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE actor_id=$1 AND action LIKE 'mcp.%' AND created_at>now()-interval '1 minute' AND result->>'outcome'='ok' AND result->>'destructive'='true'`, p.actor.ID).Scan(&n); err != nil {
			return err
		}
		if n >= 5 {
			return denied
		}
	}
	return nil
}
func (e *event) after(ctx context.Context, tx *sql.Tx, id string, result json.RawMessage, p principal) error {
	var out struct {
		ID                                       string
		Version, DesiredGeneration, UploadOffset *int64
		AppAccess                                bool
	}
	if err := json.Unmarshal(result, &out); err != nil {
		return err
	}
	if id == "createMedia" && p.grant != nil && out.AppAccess {
		return denied
	}
	if out.ID != "" {
		if e.Resource == "" || id == "createNodePlacement" {
			e.Resource = validID(out.ID)
		} else if id == "completeUpload" {
			e.Target = validID(out.ID)
		}
	}
	e.Version = out.Version
	switch id {
	case "updateScreenPreferences":
		return tx.QueryRowContext(ctx, `SELECT screen_preferences_revision FROM nodes WHERE id=$1`, e.Node).Scan(&e.Version)
	case "putNodeAssignment":
		e.Version = out.DesiredGeneration
	case "appendUpload":
		e.Version = out.UploadOffset
	case "createNodePlacement", "deleteNodePlacement", "clearNodePlacements":
		return tx.QueryRowContext(ctx, `SELECT coalesce((SELECT revision FROM node_placement_state WHERE node_id=$1),0)`, e.Node).Scan(&e.Version)
	}
	return nil
}
