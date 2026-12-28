package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	routes "github.com/selfdrivingjazz/cuelight/internal/control/mcpapi/internal/inventory"
)

var adapterDescriptions = map[string]string{
	"headMediaContent":     "Get the file size, media type and ETag before reading byte ranges.",
	"getMediaContent":      "Read one byte range as base64. Pass the ETag as ifRange to pin the file revision.",
	"getMediaThumbnail":    "Read a saved poster as base64 (up to 512 KiB). Screen captures are private.",
	"getMediaUsage":        "Count matching signed content releases and the subset containing schedules. Excludes external schedules.",
	"getNodeCapabilities":  "Check media types, renderer features and output readiness. Organizers also see platform and software versions.",
	"getResourceUsage":     "Find direct references. Continue with nextCursor.",
	"listProfiles":         "List saved screen profiles and screen counts.",
	"getProfile":           "Read a saved profile's screen assignments without activating it.",
	"listReleases":         "List signed content releases by ID and digest.",
	"getRelease":           "Read the content release digest, presentation kind and artifact count.",
	"createScreenshot":     "Queue one screen capture. Check its status with get_screenshot. Only the operator API returns the image.",
	"getScreenshot":        "Check a screen capture's status and expiry.",
	"listNodeEvents":       "List event types and times. Pass page.nextCursor to continue.",
	"getCachePolicy":       "Read the default disk limits and background download rate for screens.",
	"getNodeCache":         "Read one screen's cache settings, last report, free space, saved files and pending clear.",
	"listPlaybackHistory":  "Show what played on a screen or where a media item played. Supply nodeId, mediaId or both. Use from and until for dates and page.nextCursor to continue.",
	"listBrowserNodes":     "List paired browser screens and last contact times.",
	"getSoftwareOverview":  "Check the controller version, latest release and last feed check.",
	"listSoftwareReleases": "List imported player versions by publication date, newest first.",
	"getSoftwareRelease":   "Get player version, publication date and artifact count.",
	"listNodeSoftware":     "Compare installed and targeted player versions by screen.",
	"getNodeSoftware":      "Check one screen's installed and targeted player versions.",
}

type entry struct {
	Method, Path, Name, Role, Effect string
	Scopes, Credentials              []string
}

func (e entry) route() string {
	prefix := "/api/v1"
	if e.Path == "/health" || strings.HasPrefix(e.Path, "/updates/") {
		prefix = ""
	}
	return e.Method + " " + prefix + e.Path
}

func (e entry) review(id string) string {
	switch e.Role {
	case "native":
		switch id {
		case "getNowPlaying", "playNow", "clearOverride", "adoptOverride", "getImports":
			return "Operator dashboard; MCP uses screen-name workflows"
		case "getScreenshotContent":
			return "Private pixels can include phone links or QR credentials"
		case "getOperatorMe", "listPlacementTokens", "listAdminTokens", "listAppAssetGrants":
			return "Native identity or grant inventory"
		}
		return map[string]string{"credential": "Credential, pairing or revocation authority", "host": "Host files, browser or outbound feed", "fleet": "Changes a fleet-wide activation template", "publish": "Signs or imports a release", "replace": "Unversioned poster replacement", "rollout": "Changes fleet state or update targets"}[e.Effect]
	case "protocol":
		if len(e.Credentials) == 0 {
			switch id {
			case "readPhoneControls", "postRemoteEvent":
				return "Phone session token"
			case "enrollPlayer", "recoverPlayer":
				return "One-use bootstrap credential"
			case "startBrowserNodeClaim":
				return "Browser pairing bootstrap"
			default:
				return "Public system or signed distribution endpoint"
			}
		}
	}
	return e.Effect
}

func coverage(data []byte) []byte {
	var inventory map[string]entry
	if err := json.Unmarshal(data, &inventory); err != nil {
		panic(err)
	}
	rows := map[string]string{}
	counts := map[string]int{"protocol": len(routes.ProtocolRoutes)}
	for route, why := range routes.ProtocolRoutes {
		rows[route] = "protocol-only | — | — | " + why
	}
	for id, e := range inventory {
		route := e.route()
		tool, role, reason := "—", e.Role, e.review(id)
		switch e.Role {
		case "member", "organizer":
			tool = "`" + e.Name + "`"
		case "native", "protocol":
			role += "-only"
		default:
			panic("unknown role: " + id)
		}
		if _, ok := rows[route]; ok || reason == "" {
			panic("duplicate or unreviewed route: " + route)
		}
		switch id {
		case "getPlayerAssignment", "getPlayerPlacements", "getBrowserNodePlacements", "pollAppRemoteEvents", "pollPlayerRemoteEvents", "exchangeAppSignals", "exchangePlayerSignals", "exchangeBrowserNodeSignals":
			reason += "; long poll"
		case "getPlayerArtifact", "getAppMediaContent", "getAppMediaThumbnail", "getPlayerSoftwareArtifact", "downloadSoftwareArtifact", "getMediaContent", "getMediaThumbnail", "appendUpload", "completeScreenshot":
			reason += "; binary"
		case "getScreenshot", "createScreenshot", "listNodeEvents", "getProfile", "listProfiles", "listReleases", "getRelease", "listBrowserNodes", "getSoftwareOverview", "listSoftwareReleases", "getSoftwareRelease", "listNodeSoftware", "getNodeSoftware":
			reason += "; metadata only"
		}
		counts[e.Role]++
		rows[route] = strings.Join([]string{role, tool, strings.Join(append(e.Credentials, e.Scopes...), ", "), reason}, " | ")
	}
	var out bytes.Buffer
	fmt.Fprintln(&out, "# Control endpoint coverage\n\nGenerated by `go generate ./internal/control/mcpapi`.")
	fmt.Fprintf(&out, "\n%d OpenAPI operations plus %d additional runtime routes: %d member, %d organizer, %d native-only, %d protocol-only.\n", len(inventory), len(routes.ProtocolRoutes), counts["member"], counts["organizer"], counts["native"], counts["protocol"])
	fmt.Fprintln(&out, ` 
Member and organizer rows require operator scopes or a signed delegation within those scopes. Organizer is a minimum role. On dual-auth routes only the operator path is bound; placement credentials never authenticate MCP. Native-only requires the original operator API. Protocol-only routes keep their own authentication, including digest-limited app and browser query tokens. GET implies HEAD unless separately shown. * denotes a transport or UI mount.

Additional MCP workflows: create_editor_link (editor_mint; verified requester through the configured service only), import_media (member; import), play (member; import, node_read, media_read, media_write, assignment_write), clear_override (member or kiosk; node_read, assignment_write), now_playing (member; node_read, assignment_read), node_signal (member; node_signal; optional pinned launch needs delegated launch_program), get_program_state (member; program_state), audit_events (organizer; scoped history, security_admin for direct operators).

Route | Access | MCP tool | HTTP credentials and scopes | Review
--- | --- | --- | --- | ---`)
	for _, route := range slices.Sorted(maps.Keys(rows)) {
		fmt.Fprintf(&out, "`%s` | %s\n", route, rows[route])
	}
	return out.Bytes()
}
