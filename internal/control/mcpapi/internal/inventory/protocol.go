// Package inventory describes protocol endpoints for inventory generation and authorization tests.
package inventory

// Explicit runtime routes outside OpenAPI. Browser players share handlers with
// native players, but not their identity or mTLS artifact access.
var ProtocolRoutes = map[string]string{
	"GET /ready": "Readiness probe", "GET /version": "Build probe",
	"OPTIONS /api/v1/app/":                                               "App CORS preflight",
	"POST /api/v1/player/credentials/rotate":                             "Player mTLS rotation (alternate path)",
	"PUT /api/v1/browser-node/player/capabilities":                       "Browser credential",
	"GET /api/v1/browser-node/player/assignment":                         "Browser credential; long poll",
	"GET /api/v1/browser-node/player/releases/{releaseId}":               "Browser credential",
	"POST /api/v1/browser-node/player/reports":                           "Browser credential",
	"POST /api/v1/browser-node/player/events:append":                     "Browser credential",
	"GET /api/v1/browser-node/player/artifacts/{digest}/content":         "Browser credential or scoped media token; binary",
	"HEAD /api/v1/browser-node/player/artifacts/{digest}/content":        "Browser credential or scoped media token; metadata",
	"POST /api/v1/browser-node/player/remote-sessions":                   "Browser credential; session issuance",
	"GET /api/v1/browser-node/player/remote-sessions/{sessionId}/events": "Browser credential; long poll",
	"* /control/":                 "Loopback editor ingress only; library_edit and unexpired editor bearer for API requests",
	"GET /control/api/v1/session": "Current editor identity and expiry only",
	"* /mcp":                      "Authenticated MCP transport; see tools below",
	"* /node":                     "Browser player redirect", "* /node/": "Browser player UI", "* /": "Dashboard and phone UI",
}
