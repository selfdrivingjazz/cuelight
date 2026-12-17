package mcpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/auth"
	"github.com/selfdrivingjazz/cuelight/internal/control/remote"
)

func cableOperation(tune bool) *operation {
	const common = `"node":{"type":"string","minLength":1,"maxLength":200},"mediaId":{"type":"string","format":"uuid"}`
	op := &operation{Name: "cable_now_playing", Role: "member", Effect: "read", ReadOnlyHint: true, IdempotentHint: true, Scopes: []string{"tune"}, Description: "Read the latest Cable app report for one screen.", InputSchema: json.RawMessage(`{"type":"object","properties":{` + common + `},"required":["node","mediaId"],"additionalProperties":false}`)}
	if tune {
		op.Name, op.Effect, op.ReadOnlyHint, op.IdempotentHint, op.DestructiveHint = "cable_tune", "replace", false, false, true
		op.Description = "Tune one screen, assigning the grant's Cable app if necessary."
		op.InputSchema = json.RawMessage(`{"type":"object","properties":{` + common + `,"key":{"type":"string","pattern":"^(Guide|ChannelUp|ChannelDown|ChannelNumber:[1-9][0-9]{0,3})$"},"channelId":{"type":"string","format":"uuid"}},"required":["node","mediaId","key"],"additionalProperties":false}`)
	}
	return op
}

func (s *service) cable(ctx context.Context, p principal, args fields, e *event, tune bool) (json.RawMessage, error) {
	media := validID(args["mediaId"])
	if media == "" || media != p.grant.CableMediaID || s.tuning == nil {
		return nil, denied
	}
	cmd := remote.Command{ID: e.correlation, Key: text(args["key"]), ChannelID: validID(args["channelId"])}
	if strings.HasPrefix(cmd.Key, "ChannelNumber:") != (cmd.ChannelID != "") {
		return nil, invalid
	}
	target := remote.Screen{MediaID: media}
	var name string
	var assigned bool
	err := s.store.MCPTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		// Lock the resolved node before checking both the generation and the rate
		// window. Never pick the first of multiple case-insensitive name matches.
		rows, err := tx.QueryContext(ctx, `SELECT id::text,name,desired_generation FROM nodes
 WHERE credential_state='active' AND (id::text=lower($1) OR lower(name)=lower($1)) ORDER BY id LIMIT 2 FOR UPDATE`, strings.TrimSpace(text(args["node"])))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if target.NodeID != "" {
				return conflict
			}
			if err := rows.Scan(&target.NodeID, &name, &target.Generation); err != nil {
				return err
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if target.NodeID == "" {
			return notFound
		}
		// READ COMMITTED takes a new snapshot here, after a competing tune
		// releases the node lock. Its assignment may not have existed above.
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM assignments WHERE node_id=$1 AND desired_generation=$2 AND media_id=$3)`, target.NodeID, target.Generation, media).Scan(&assigned); err != nil {
			return err
		}
		if !tune {
			return nil
		}
		e.Resource, e.Node, e.Target, e.TuneKey = target.NodeID, target.NodeID, cmd.ChannelID, cmd.Key
		if _, err := tx.ExecContext(ctx, `SELECT id FROM actors WHERE id=$1 FOR UPDATE`, p.actor.ID); err != nil {
			return err
		}
		var limited bool
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE actor_id=$1)>=4 OR count(*) FILTER (WHERE result->>'nodeId'=$2)>=4 FROM audit_events WHERE action='mcp.cable_tune' AND created_at>clock_timestamp()-interval '10 seconds' AND result->>'outcome'='ok'`, p.actor.ID, target.NodeID).Scan(&limited); err != nil {
			return err
		}
		if limited {
			return StatusError(429)
		}
		if !assigned {
			var approved bool
			if err := tx.QueryRowContext(ctx, `SELECT kind='web' AND app_access FROM media WHERE id=$1 FOR SHARE`, media).Scan(&approved); err != nil || !approved {
				return denied
			}
			if err := s.assignCable(ctx, tx, p, &target); err != nil {
				return err
			}
			assigned = true
		}
		e.Version = &target.Generation
		return e.record(ctx, tx, "ok")
	})
	if err != nil {
		return nil, err
	}
	r := remote.Report{State: "not_assigned"}
	if tune {
		wait, cancel := context.WithTimeout(ctx, 6*time.Second)
		defer cancel()
		r = s.tuning.Tune(wait, target, cmd)
	} else if assigned {
		r = s.tuning.Current(target)
	}
	confirmed := r.State == "playing" || r.State == "guide"
	if tune && (r.Rejected || r.Ack != cmd.ID || (cmd.Key == "Guide") != (r.State == "guide") || cmd.ChannelID != "" && (r.Channel == nil || r.Channel.ID != cmd.ChannelID)) {
		confirmed = false
		if r.Rejected || r.State == "playing" || r.State == "guide" {
			r = remote.Report{State: "error"}
		}
	}
	r.Ack, r.AckChannelID, r.Rejected = "", "", false
	return json.Marshal(struct {
		remote.Report
		Node      string `json:"node"`
		NodeID    string `json:"nodeId"`
		Confirmed bool   `json:"confirmed"`
	}{r, name, target.NodeID, confirmed})
}

// Reuse the operator's assignment publisher and MCP placement protections
// inside the tune transaction. The caller cannot choose any assignment field.
func (s *service) assignCable(ctx context.Context, tx *sql.Tx, p principal, target *remote.Screen) error {
	op := s.ops["putNodeAssignment"]
	a := p.actor
	a.Scopes = op.Scopes
	input := fields{"nodeId": target.NodeID, "ifMatch": fmt.Sprintf(`"generation:%d"`, target.Generation), "idempotencyKey": randomID(), "body": fields{"mediaId": target.MediaID, "expectedGeneration": target.Generation, "deliveryMode": "stream"}}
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
		return errors.New("missing Cable generation")
	}
	target.Generation = *e.Version
	return e.record(ctx, tx, "ok")
}
