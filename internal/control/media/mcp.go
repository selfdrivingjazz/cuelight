package media

import "net/http"

// MCPHandlers excludes content streams and server-side browsing. Delegated
// pages are never rendered by the control service's Chromium instance.
func MCPHandlers(deps OperatorDependencies) map[string]http.HandlerFunc {
	deps.Web = nil
	h := &operatorHandler{deps: deps}
	return map[string]http.HandlerFunc{"listMedia": h.list, "getMedia": h.get, "createMedia": h.create, "updateMedia": h.update, "deleteMedia": h.delete}
}
