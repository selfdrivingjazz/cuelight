package operatorapi

import (
	"net/http"

	"github.com/selfdrivingjazz/cuelight/internal/control/auth"
	"github.com/selfdrivingjazz/cuelight/internal/control/placement"
)

// MCPHandlers binds reviewed operation IDs directly to the same decoders and
// services as REST. No route lookup or forwarding of an Authorization header.
func MCPHandlers(deps Dependencies) map[string]http.HandlerFunc {
	h := &Handler{deps: deps}
	placementHandler := func(fn func(http.ResponseWriter, *http.Request, placement.Principal)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			a, _ := auth.ActorFromContext(r.Context())
			fn(w, r, placement.Principal{ActorID: a.ID, TokenID: a.TokenID})
		}
	}
	handlers := map[string]http.HandlerFunc{
		"listNodes": h.listNodes, "getNode": h.getNode, "getNodeStatus": h.getNodeStatus, "getNodeCapabilities": h.getNodeCapabilities,
		"listAssets": h.listAssets, "getAsset": h.getAsset, "getActiveProfile": h.getActiveProfile,
		"updateNode": h.updateNode, "updateScreenPreferences": h.updateScreenPreferences,
		"listAssignments": h.listAssignments, "getNodeAssignment": h.getNodeAssignment, "putNodeAssignment": h.putNodeAssignment,
		"getNodePlacements": placementHandler(h.getPlacements), "createNodePlacement": placementHandler(h.postPlacement), "deleteNodePlacement": placementHandler(h.deletePlacement), "clearNodePlacements": h.clearPlacements,
		"listUploads": h.listUploads, "headUpload": h.headUpload, "createUpload": h.createUpload, "appendUpload": h.appendUpload, "completeUpload": h.completeUpload,
		"listPlaylists": h.listPlaylists, "createPlaylist": h.createPlaylist, "getPlaylist": h.getPlaylist, "updatePlaylist": h.updatePlaylist,
		"listCompositions": h.listCompositions, "createComposition": h.createComposition, "getComposition": h.getComposition, "updateComposition": h.updateComposition, "deleteComposition": h.deleteComposition,
	}
	for id, fn := range handlers {
		handlers[id] = func(w http.ResponseWriter, r *http.Request) {
			actor, ok := auth.ActorFromContext(r.Context())
			if !ok || placementAgent(actor) {
				writeError(w, ErrForbidden)
				return
			}
			if err := h.authorize(actor, OperationScopes[id], r); err != nil {
				writeError(w, err)
				return
			}
			fn(w, r)
		}
	}
	return handlers
}
