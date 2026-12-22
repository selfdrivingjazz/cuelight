package mcpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/selfdrivingjazz/cuelight/internal/control/assignment"
	"github.com/selfdrivingjazz/cuelight/internal/control/signals"
	"github.com/selfdrivingjazz/cuelight/internal/control/store"
)

func playbackOperations(ops map[string]*operation) {
	const node = `"node":{"type":"string","minLength":1,"maxLength":200}`
	const screen = `{"type":"object","properties":{` + node + `},"required":["node"],"additionalProperties":false}`
	ops["play"] = &operation{Name: "play", Role: "member", Effect: "replace", DestructiveHint: true, Scopes: []string{"node_read", "media_read", "media_write", "assignment_write", "import"}, Description: "Play a library item or public HTTPS URL on one screen until cleared. Choose at most one return time. until_end uses the measured duration after playback starts. Only playing=true confirms playback. Set override=false only for a permanent assignment.", InputSchema: json.RawMessage(`{"type":"object","properties":{` + node + `,"nodeId":{"type":"string","format":"uuid"},"expectedGeneration":{"type":"integer","minimum":0,"maximum":9007199254740991},"expectedChoiceRevision":{"type":"integer","minimum":0,"maximum":9007199254740991},"url":{"type":"string","minLength":1,"maxLength":2048},"mediaId":{"type":"string","format":"uuid"},"override":{"type":"boolean","default":true},"for_seconds":{"type":"integer","minimum":1},"until_time":{"type":"string","format":"date-time"},"until_end":{"type":"boolean"}},"additionalProperties":false,"required":["node"],"oneOf":[{"required":["url"]},{"required":["mediaId"]}]}`)}
	ops["clearOverride"] = &operation{Name: "clear_override", Role: "member", Effect: "replace", Kiosk: true, Scopes: []string{"node_read", "assignment_write"}, Description: "Back to TV. Clear the screen's interruption and restore its base assignment.", InputSchema: json.RawMessage(`{"type":"object","properties":{` + node + `,"expectedChoiceRevision":{"type":"integer","minimum":0,"maximum":9007199254740991}},"required":["node"],"additionalProperties":false}`)}
	ops["nowPlaying"] = &operation{Name: "now_playing", Role: "member", Effect: "read", ReadOnlyHint: true, IdempotentHint: true, Scopes: []string{"node_read", "assignment_read"}, Description: "Check playback evidence, the current override, return time and base assignment.", InputSchema: json.RawMessage(screen)}
}

func (s *service) playback(ctx context.Context, p principal, args fields, e *event, clear bool) (json.RawMessage, error) {
	var target signals.Program
	var changed bool
	err := s.store.MCPTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := s.resolveProgram(ctx, tx, p, text(args["node"]), &target, e); err != nil {
			return err
		}
		if !clear {
			return nil
		}
		if observed, ok := args["expectedChoiceRevision"].(float64); ok && int64(observed) != target.ChoiceRevision {
			return screenChanged
		}
		ctx = store.WithPlayback(ctx, store.PlaybackRequest{Route: p.origin + ":clear", ID: p.correlation, ExpectedChoiceRevision: &target.ChoiceRevision})
		restored, ok, err := s.store.ClearOverride(ctx, target.NodeID, target.Generation, p.actor.ID, "cleared", "")
		if err != nil {
			return err
		}
		changed = ok
		if ok {
			e.Version = &restored.DesiredGeneration
			e.Assignment = restored.ID
			e.Target = restored.MediaID
		}
		return e.record(ctx, tx, "ok")
	})
	if err != nil {
		return nil, err
	}
	if clear {
		return json.Marshal(fields{"node": target.Node, "nodeId": target.NodeID, "cleared": changed, "generation": *e.Version})
	}
	return s.store.NowPlaying(ctx, target.NodeID)
}

func (s *service) playMedia(ctx context.Context, p principal, input, request fields, req store.PlaybackRequest) (json.RawMessage, error) {
	node := text(input["nodeId"])
	body := objectValue(input["body"])
	expected := body["expectedGeneration"].(int64)
	media := text(body["mediaId"])
	if generation, ok := request["expectedGeneration"].(float64); ok {
		if text(request["nodeId"]) != node || int64(generation) != expected || int64(request["expectedChoiceRevision"].(float64)) != *req.ExpectedChoiceRevision {
			return nil, screenChanged
		}
		req.ExpectedName = text(request["node"])
	}
	ctx = store.WithPlayback(ctx, req)
	result, err := s.assigner.AssignTarget(ctx, assignment.Mutation{ActorID: p.actor.ID, IdempotencyKey: text(input["idempotencyKey"])}, node, assignment.Target{MediaID: media, DeliveryMode: assignment.DeliveryStream, ExpectedGeneration: &expected})
	switch {
	case errors.Is(err, store.ErrRateLimited):
		return nil, StatusError(429)
	case errors.Is(err, assignment.ErrGenerationConflict):
		return nil, screenChanged
	case errors.Is(err, assignment.ErrTargetNotFound):
		return nil, notFound
	case err != nil:
		return nil, err
	}
	a := result.Assignment
	return json.Marshal(fields{"id": a.ID, "nodeId": node, "mediaId": media, "releaseDigest": a.ReleaseDigest, "desiredGeneration": a.DesiredGeneration, "deliveryMode": a.DeliveryMode, "override": true})
}
