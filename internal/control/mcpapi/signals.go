package mcpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/auth"
	"github.com/selfdrivingjazz/cuelight/internal/control/signals"
	"github.com/selfdrivingjazz/cuelight/internal/control/store"
)

func signalOperation(send bool) *operation {
	const node = `"node":{"type":"string","minLength":1,"maxLength":200}`
	if send {
		return &operation{Name: "node_signal", Role: "member", Effect: "replace", DestructiveHint: true, Scopes: []string{"node_signal"},
			Description: "Send a signal to one assigned program. Reuse requestId for retries. Only a pinned launch grant may replace content with ensureMediaId.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{` + node + `,"type":{"type":"string","pattern":"` + signals.Type.String() + `"},"payload":{"type":"object","additionalProperties":true},"requestId":{"type":"string","format":"uuid"},"expectedGeneration":{"type":"integer","minimum":0,"maximum":9007199254740991},"expectedChoiceRevision":{"type":"integer","minimum":0,"maximum":9007199254740991},"ensureMediaId":{"type":"string","format":"uuid"}},"required":["node","type","payload","requestId"],"additionalProperties":false}`)}
	}
	return &operation{Name: "get_program_state", Role: "member", Effect: "read", ReadOnlyHint: true, IdempotentHint: true, Scopes: []string{"program_state"},
		Description: "Read the current program’s latest report and optional signal receipt. Reports older than 25 seconds are omitted.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{` + node + `,"signalId":{"type":"string","format":"uuid"},"expectedMediaId":{"type":"string","format":"uuid"},"afterSeq":{"type":"integer","minimum":0,"maximum":9007199254740991},"waitMs":{"type":"integer","minimum":0,"maximum":6000}},"required":["node"],"additionalProperties":false}`)}
}

func allowsNode(p principal, node string) bool {
	return p.grant == nil || len(p.grant.NodeIDs) == 0 || slices.Contains(p.grant.NodeIDs, "*") || slices.Contains(p.grant.NodeIDs, node)
}

// Resolve before authorizing, but never pick the first ambiguous name. At
// READ COMMITTED the assignment needs its own snapshot AFTER the node lock.
func (s *service) resolveProgram(ctx context.Context, tx *sql.Tx, p principal, node string, target *signals.Program, e *event) error {
	rows, err := tx.QueryContext(ctx, `SELECT id::text,name,desired_generation,choice_revision FROM nodes
 WHERE credential_state='active' AND (id::text=lower($1) OR lower(name)=lower($1)) ORDER BY id LIMIT 2 FOR UPDATE`, strings.TrimSpace(node))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if target.NodeID != "" {
			return conflict
		}
		if err := rows.Scan(&target.NodeID, &target.Node, &target.Generation, &target.ChoiceRevision); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if target.NodeID == "" {
		return notFound
	}
	e.Resource, e.Node, e.Version = target.NodeID, target.NodeID, &target.Generation
	if !allowsNode(p, target.NodeID) {
		return denied
	}
	if target.Generation == 0 {
		return nil
	}
	e.Assignment, target.MediaID, target.App, err = s.store.SignalAssignment(ctx, target.NodeID, target.Generation)
	return err
}

func (s *service) program(ctx context.Context, p principal, args fields, e *event, send bool, raw json.RawMessage) (json.RawMessage, error) {
	var target signals.Program
	for _, key := range []string{"signalId", "requestId", "ensureMediaId", "expectedMediaId"} {
		if args[key] != nil && validID(args[key]) == "" {
			return nil, invalid
		}
	}
	pin := strings.ToLower(text(args["expectedMediaId"]))
	ensure := strings.ToLower(text(args["ensureMediaId"]))
	if p.grant != nil {
		if pin != "" && pin != p.grant.ProgramMediaID {
			return nil, denied
		}
		pin = p.grant.ProgramMediaID
	}
	if ensure != "" && (p.grant == nil || ensure != pin || !slices.Contains(p.actor.Scopes, "launch_program")) {
		return nil, denied
	}
	id := strings.ToLower(text(args["signalId"]))
	after, hasCursor := args["afterSeq"].(float64)
	if !hasCursor {
		after = -1
	}
	ms, _ := args["waitMs"].(float64)
	if send {
		id = strings.ToLower(text(args["requestId"]))
		e.SignalID, e.SignalType = id, text(args["type"])
		if p.grant != nil && !slices.Contains(p.grant.SignalTypes, e.SignalType) {
			return nil, denied
		}
		// Keep opaque JSON as bytes, including integers beyond float64 precision.
		var input struct {
			Payload json.RawMessage `json:"payload"`
		}
		if err := json.Unmarshal(raw, &input); err != nil || len(input.Payload) > 4096 {
			return nil, tooLarge
		}
		resp, replay, err := s.replay.Execute(auth.WithIdempotencyKey(ctx, id), "mcp.node_signal", raw, func(ctx context.Context) (auth.IdempotentResponse, error) {
			err := s.store.MCPTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
				if err := s.resolveProgram(ctx, tx, p, text(args["node"]), &target, e); err != nil {
					return err
				}
				if gen, ok := args["expectedGeneration"].(float64); ok && int64(gen) != target.Generation {
					return conflict
				}
				if revision, ok := args["expectedChoiceRevision"].(float64); ok && int64(revision) != target.ChoiceRevision {
					return conflict
				}
				before := target.Generation
				if ensure == "" && (target.Generation == 0 || pin != "" && target.MediaID != pin) {
					return conflict
				}
				if err := signalQuota(ctx, tx, p.actor.ID, target.NodeID); err != nil {
					return err
				}
				if ensure != "" {
					if err := s.ensureProgram(ctx, tx, p, &target, ensure, e); err != nil {
						return err
					}
				}
				// An app launch already advanced the revision. A tune within
				// the same app is equally explicit, without a new release.
				if before == target.Generation && (ensure != "" || e.SignalType == "cable.tune.v1" || e.SignalType == "remote.tune.v1") {
					if err := s.store.AdvanceChoice(ctx, target.NodeID, target.Generation, target.ChoiceRevision); err != nil {
						return err
					}
				}
				e.Target = target.MediaID
				_, err := tx.ExecContext(ctx, `INSERT INTO node_signals (node_id,event_epoch,assignment_id,id,type,payload,expires_at,result)
 SELECT n.id,n.event_epoch,$2,$3,$4,$5,clock_timestamp()+interval '45 seconds',CASE WHEN NOT $6 AND EXISTS (
 SELECT FROM node_capability_reports WHERE node_id=n.id AND NOT coalesce((report->'features') ? 'signals-v1',false))
 THEN 'unsupported' END FROM nodes n WHERE n.id=$1 ON CONFLICT(node_id) DO UPDATE SET
 assignment_id=excluded.assignment_id,event_epoch=excluded.event_epoch,id=excluded.id,type=excluded.type,payload=excluded.payload,
 expires_at=excluded.expires_at,result=excluded.result,status=NULL`, target.NodeID, e.Assignment, id, e.SignalType, input.Payload, target.App)
				if err != nil {
					return err
				}
				return e.record(ctx, tx, "ok")
			})
			if err != nil {
				return auth.IdempotentResponse{}, err
			}
			data, err := json.Marshal(target)
			return auth.IdempotentResponse{Status: 200, Body: data}, err
		})
		if err != nil {
			return nil, err
		}
		if replay {
			if err := json.Unmarshal(resp.Body, &target); err != nil {
				return nil, err
			}
			if !allowsNode(p, target.NodeID) || pin != "" && target.MediaID != pin {
				return nil, denied
			}
		}
		ms = 6000
	} else {
		err := s.store.MCPTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
			return s.resolveProgram(ctx, tx, p, text(args["node"]), &target, e)
		})
		if err != nil {
			return nil, err
		}
		if target.Generation == 0 || pin != "" && target.MediaID != pin {
			target.MediaID = ""
			return json.Marshal(signals.Snapshot{Program: target, Delivery: "not_assigned"})
		}
	}
	out, err := s.store.ProgramState(ctx, target, id, int64(after), time.Duration(ms)*time.Millisecond)
	if errors.Is(err, signals.ErrStale) {
		return nil, conflict
	}
	if err != nil {
		return nil, err
	}
	if !slices.Contains(p.actor.Scopes, "program_state") {
		out.State, out.Seq, out.CausedBy = nil, 0, ""
	}
	return json.Marshal(out)
}

func signalQuota(ctx context.Context, tx *sql.Tx, actor, node string) error {
	// Idempotency claims already hold an FK key-share lock on this actor.
	// Serialize quota checks without a lock upgrade against other claims.
	if _, err := tx.ExecContext(ctx, `SELECT id FROM actors WHERE id=$1 FOR NO KEY UPDATE`, actor); err != nil {
		return err
	}
	var limited bool
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE actor_id=$1)>=4 OR count(*) FILTER (WHERE result->>'nodeId'=$2)>=4 FROM audit_events WHERE action='mcp.node_signal' AND created_at>clock_timestamp()-interval '10 seconds' AND result->>'outcome'='ok'`, actor, node).Scan(&limited); err != nil {
		return err
	}
	if limited {
		return StatusError(429)
	}
	return nil
}

// Only the grant's app can be launched. Preserve assignment audit, placement
// ownership and optimistic concurrency checks; the caller supplies no options.
func (s *service) ensureProgram(ctx context.Context, tx *sql.Tx, p principal, target *signals.Program, media string, send *event) error {
	var approved bool
	if err := tx.QueryRowContext(ctx, `SELECT kind='web' AND app_access FROM media WHERE id=$1 FOR SHARE`, media).Scan(&approved); err != nil || !approved {
		return denied
	}
	ctx = store.WithPlayback(ctx, store.PlaybackRequest{Route: p.origin + ":tune", ID: send.SignalID})
	restored, changed, err := s.store.ClearOverride(ctx, target.NodeID, target.Generation, p.actor.ID, "tuned", media)
	if err != nil {
		return err
	}
	if changed {
		target.Generation = restored.DesiredGeneration
		send.Assignment, target.MediaID, target.App, err = s.store.SignalAssignment(ctx, target.NodeID, target.Generation)
		if err != nil {
			return err
		}
		if !target.App || target.MediaID != media {
			return conflict
		}
		return nil
	}
	if target.MediaID == media && target.App {
		var temporary bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM node_overrides WHERE assignment_id=$1)`, send.Assignment).Scan(&temporary); err != nil {
			return err
		}
		if !temporary {
			return nil
		}
	}
	op := s.ops["putNodeAssignment"]
	a := p.actor
	a.Scopes = op.Scopes
	input := fields{"nodeId": target.NodeID, "ifMatch": fmt.Sprintf(`"generation:%d"`, target.Generation), "idempotencyKey": randomID(), "body": fields{"mediaId": media, "expectedGeneration": target.Generation, "deliveryMode": "stream"}}
	req, body, err := op.request(auth.WithActor(ctx, a), input)
	if err != nil {
		return err
	}
	e := newEvent(p, op.Name, input)
	if err = e.before(ctx, tx, p, "putNodeAssignment", req, body); err != nil {
		return err
	}
	out, err := op.execute(req)
	if err != nil {
		return err
	}
	if err = e.after(ctx, tx, "putNodeAssignment", out, p); err != nil {
		return err
	}
	if e.Version == nil || *e.Version <= target.Generation {
		return conflict
	}
	target.Generation = *e.Version
	send.Assignment, target.MediaID, target.App, err = s.store.SignalAssignment(ctx, target.NodeID, target.Generation)
	if err != nil {
		return err
	}
	if !target.App || target.MediaID != media {
		return conflict
	}
	return e.record(ctx, tx, "ok")
}
