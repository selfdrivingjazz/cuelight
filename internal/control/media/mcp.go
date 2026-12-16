package media

import "net/http"

// MCPHandlers leaves binary response limits to the MCP adapter. Delegated
// pages are never rendered by the control service's Chromium instance.
func MCPHandlers(deps OperatorDependencies) map[string]http.HandlerFunc {
	deps.Web = nil
	h := &operatorHandler{deps: deps, excludeNodeCaptures: true}
	return map[string]http.HandlerFunc{
		"listMedia": h.list, "getMedia": h.get, "createMedia": h.create, "updateMedia": h.update, "deleteMedia": h.delete,
		"getMediaUsage": h.usage, "headMediaContent": h.content, "getMediaContent": h.content, "getMediaThumbnail": h.thumbnail,
	}
}
