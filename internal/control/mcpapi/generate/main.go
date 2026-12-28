// Command generate compiles the reviewed MCP inventory. Run from mcpapi with go generate.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/oasdiff/yaml"
	"github.com/selfdrivingjazz/cuelight/api"
)

type object = map[string]any

// Each operation is reviewed by effect, including native and protocol routes.
// Unlisted operations never inherit the permissions of a sibling HTTP method.
var policies = []struct{ role, effect, ids string }{
	{"member", "read", `listNodes getNode getNodeStatus getNodeCapabilities getNodeAssignment listAssignments getNodePlacements listUploads headUpload listMedia getMedia listPlaylists getPlaylist listCompositions getComposition`},
	{"member", "create", `createUpload createPlaylist createComposition createMedia`},
	{"member", "edit", `updateNode updateScreenPreferences updateMedia appendUpload completeUpload`},
	{"member", "replace", `updatePlaylist updateComposition createNodePlacement putNodeAssignment`},
	{"member", "delete", `deleteMedia deleteComposition deleteNodePlacement`},
	{"organizer", "clear", `clearNodePlacements`},
	{"member", "read", `listAssets getAsset getMediaUsage headMediaContent getMediaContent getMediaThumbnail getResourceUsage listProfiles getProfile listReleases getRelease`},
	{"organizer", "read", `listNodeEvents getActiveProfile getScreenshot listBrowserNodes getSoftwareOverview listSoftwareReleases getSoftwareRelease listNodeSoftware getNodeSoftware`},
	{"organizer", "read", `listPlaybackHistory`},
	{"organizer", "read", `getCachePolicy getNodeCache`},
	{"organizer", "create", `createScreenshot`},
	{"native", "read", `getOperatorMe listAdminTokens listPlacementTokens listAppAssetGrants getScreenshotContent`},
	{"native", "playback", `getNowPlaying playNow clearOverride adoptOverride getImports`},
	{"native", "credential", `createAppAssetGrant revokeAppAssetGrant`},
	{"protocol", "read", `getPlayerAppAssets`},
	{"protocol", "publish", `nominateAppAssets`},
	{"protocol", "edit", `syncPlayerCache acquirePlayerPrefetch releasePlayerPrefetch`},
	{"native", "credential", `createEnrollmentToken revokeAdminToken unregisterNode createNodeRecoveryToken createNodeRemoteLink createPlacementToken revokePlacementToken claimBrowserNode revokeBrowserNode`},
	{"native", "host", `registerLocalAsset refreshMedia checkSoftwareFeed`},
	{"native", "replace", `putMediaThumbnail`},
	{"native", "fleet", `createProfile updateProfile deleteProfile`},
	{"native", "publish", `publishRelease importSoftwareRelease`},
	{"native", "rollout", `activateProfile setNodeSoftwareTarget clearNodeSoftwareTarget rolloutSoftware updateCachePolicy updateNodeCache clearNodeCache`},
	{"protocol", "read", `getHealth getOpenApiSpec getNextScreenshot getPlayerAssignment getPlayerRelease headPlayerArtifact getPlayerArtifact getPlayerPlacements readPhoneControls pollPlayerRemoteEvents getAppContext listAppMedia getAppMedia headAppMediaContent getAppMediaContent getAppMediaThumbnail listAppPlaylists getAppPlaylist pollAppRemoteEvents pollBrowserNodeClaim getBrowserNodePlacements getPlayerSoftwareRelease headPlayerSoftwareArtifact getPlayerSoftwareArtifact downloadSoftwareArtifact`},
	{"protocol", "edit", `claimScreenshot completeScreenshot putPlayerCapabilities postPlayerReport appendPlayerEvents setAppControls appChoice exchangeAppSignals exchangePlayerSignals exchangeBrowserNodeSignals postRemoteEvent`},
	{"protocol", "credential", `enrollPlayer recoverPlayer rotatePlayerCredential createPlayerRemoteSession createAppToken renewAppToken startBrowserNodeClaim renewBrowserNodeCredential leaseBrowserNodeMediaToken createBrowserNodeAppToken`},
}

var capitals = regexp.MustCompile(`[A-Z]`)
var validName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,44}$`)

func toolName(id string) string { return strings.ToLower(capitals.ReplaceAllString(id, "_$0")) }
func headerKey(name string) string {
	v := strings.ReplaceAll(name, "-", "")
	return strings.ToLower(v[:1]) + v[1:]
}
func array(x any) []any {
	if x == nil {
		return nil
	}
	return x.([]any)
}

// Resolve local references recursively, retaining 3.1 schema siblings, oneOf,
// anyOf, enums and constraints. External references are not build inputs.
func resolve(doc object, v any, depth int) any {
	if depth > 80 {
		panic("cyclic input schema")
	}
	switch x := v.(type) {
	case object:
		out := object{}
		if ref, ok := x["$ref"].(string); ok {
			if !strings.HasPrefix(ref, "#/components/") {
				panic(ref)
			}
			var target any = doc
			for _, part := range strings.Split(ref[2:], "/") {
				target = target.(object)[part]
			}
			maps.Copy(out, resolve(doc, target, depth+1).(object))
		}
		for k, val := range x {
			if k != "$ref" {
				out[k] = resolve(doc, val, depth+1)
			}
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = resolve(doc, val, depth+1)
		}
		return out
	}
	return v
}
func manifest() []byte {
	var doc object
	if _, err := yaml.Unmarshal(api.OpenAPI, &doc, yaml.DecodeOpts{}); err != nil {
		panic(err)
	}
	classified := map[string]object{}
	for _, p := range policies {
		for _, id := range strings.Fields(p.ids) {
			if classified[id] != nil || p.role == "" || p.effect == "" {
				panic("invalid policy: " + id)
			}
			classified[id] = object{"role": p.role, "effect": p.effect}
		}
	}
	inventory := object{}
	names := map[string]bool{"play": true, "import_media": true, "audit_events": true, "node_signal": true, "get_program_state": true}
	for path, item := range doc["paths"].(object) {
		methods := item.(object)
		for method, value := range methods {
			if method == "parameters" || method == "servers" {
				continue
			}
			op := value.(object)
			id := op["operationId"].(string)
			entry := classified[id]
			if entry == nil {
				panic("unclassified or duplicate: " + id)
			}
			delete(classified, id)
			name := toolName(id)
			if names[name] || !validName.MatchString(name) {
				panic("name collision or invalid name: " + name)
			}
			names[name] = true
			inventory[id] = entry
			entry["name"] = name
			if id == "listNodes" {
				entry["kiosk"] = true
			}
			entry["path"] = path
			entry["method"] = strings.ToUpper(method)
			read := entry["effect"] == "read"
			entry["readOnlyHint"] = read
			entry["destructiveHint"] = entry["effect"] == "replace" || !read && entry["effect"] != "create" && !strings.HasPrefix(id, "create") && id != "appendUpload" && id != "completeUpload"
			entry["idempotentHint"] = read || method == "put" || method == "delete" || id == "appendUpload" || id == "updateScreenPreferences" || id == "updateNode"
			operator := false
			var auth []string
			for _, scheme := range array(op["security"]) {
				for key := range scheme.(object) {
					operator = operator || key == "operatorToken"
					auth = append(auth, key)
				}
			}
			sort.Strings(auth)
			entry["credentials"] = auth
			if operator != (entry["role"] != "protocol") {
				panic("credential class changed: " + id)
			}
			if !operator {
				continue
			}
			scopes := op["x-required-scopes"].([]any)
			if len(scopes) == 0 && id != "getOperatorMe" {
				panic("no scope: " + id)
			}
			entry["scopes"] = scopes
			props := object{}
			params := object{}
			var required []string
			add := func(key string, schema any, req bool) {
				if _, ok := props[key]; ok {
					panic(id + ": duplicate " + key)
				}
				props[key] = schema
				if req {
					required = append(required, key)
				}
			}
			parameters := append(array(methods["parameters"]), array(op["parameters"])...)
			switch id {
			case "listProfiles", "listBrowserNodes", "listSoftwareReleases", "listNodeSoftware":
				// MCP pages the projected metadata rather than the native snapshot.
				parameters = append(parameters, object{"$ref": "#/components/parameters/PageCursor"}, object{"$ref": "#/components/parameters/PageLimit"})
			}
			for _, raw := range parameters {
				p := resolve(doc, raw, 0).(object)
				key := p["name"].(string)
				if p["in"] == "header" {
					key = headerKey(key)
				}
				schema := p["schema"].(object)
				if desc := p["description"]; desc != nil {
					schema["description"] = desc
				}
				if id == "listNodeEvents" && key == "cursor" {
					// Sequence alone cannot identify events across recovery epochs.
					schema = resolve(doc, object{"$ref": "#/components/parameters/PageCursor"}, 0).(object)["schema"].(object)
					schema["description"] = "Opaque page.nextCursor from this screen's events."
				}
				if id == "getMediaContent" && key == "range" {
					schema["pattern"] = `^bytes=[0-9]{1,18}-[0-9]{1,18}$`
					schema["description"] = "One inclusive range of up to 524288 bytes, e.g. bytes=0-65535."
					p["required"] = true
				}
				if key == "version" {
					schema["maxLength"] = 128
				}
				if key == "ifMatch" {
					schema["description"] = `Quoted ETag from the current resource. For a new assignment use "generation:0".`
				}
				add(key, schema, p["required"] == true)
				params[key] = object{"in": p["in"], "name": p["name"]}
				if key == "idempotencyKey" && p["required"] == true {
					entry["idempotentHint"] = true
				}
			}
			if raw := op["requestBody"]; raw != nil {
				body := resolve(doc, raw, 0).(object)
				content := body["content"].(object)
				var types []string
				for mime := range content {
					types = append(types, mime)
				}
				sort.Strings(types)
				entry["contentTypes"] = types
				if jsonBody, ok := content["application/json"]; ok {
					add("body", jsonBody.(object)["schema"], body["required"] == true)
				} else if len(types) == 1 && types[0] == "multipart/form-data" {
					add("body", content[types[0]].(object)["schema"], true)
				} else {
					add("data", object{"type": "string", "contentEncoding": "base64", "minLength": 4, "maxLength": 1000000}, true)
				}
			}
			schema := object{"type": "object", "properties": props, "additionalProperties": false}
			if len(required) > 0 {
				schema["required"] = required
			}
			// These exclusive targets and conditional key are specified in prose in
			// the HTTP contract. Make them machine-readable for MCP clients.
			switch id {
			case "createScreenshot":
				body := props["body"].(object)
				body["additionalProperties"] = false
				fields := body["properties"].(object)
				fields["ttlSeconds"].(object)["maximum"] = 900
				expected := fields["expected"].(object)
				expected["additionalProperties"] = false
				expected["properties"].(object)["itemId"].(object)["maxLength"] = 128
			case "putNodeAssignment":
				props["body"].(object)["oneOf"] = []object{{"required": []string{"mediaId"}}, {"required": []string{"playlistId"}}, {"required": []string{"compositionId"}}}
			case "createPlaylist", "updatePlaylist":
				item := props["body"].(object)["properties"].(object)["items"].(object)["items"].(object)
				item["oneOf"] = []object{{"required": []string{"mediaId"}}, {"required": []string{"assetId"}}}
			case "updateNode":
				body := props["body"].(object)
				body["required"] = []string{"name"}
				body["properties"].(object)["name"].(object)["pattern"] = `\S`
			case "createMedia":
				props["body"].(object)["oneOf"] = []object{
					{"required": []string{"kind", "url"}, "properties": object{"kind": object{"const": "web"}}},
					{"required": []string{"assetId", "title", "playback"}, "properties": object{"kind": object{"const": "file"}, "title": object{"pattern": `\S`}}},
				}
				schema["if"] = object{"properties": object{"body": object{"required": []string{"kind"}, "properties": object{"kind": object{"const": "web"}}}}}
				schema["else"] = object{"required": []string{"idempotencyKey"}}
			}
			entry["inputSchema"] = schema
			entry["parameters"] = params
			if description, ok := adapterDescriptions[id]; ok {
				entry["description"] = description
			} else if summary, ok := op["summary"].(string); ok {
				entry["description"] = summary
			} else {
				switch id {
				case "listNodes":
					entry["description"] = "List Cuelight screens with IDs, names, and desired generations."
				case "getNodeStatus":
					entry["description"] = "Read the latest screen report. Compare observed generation and release with the assignment."
				case "putNodeAssignment":
					entry["description"] = `Assign one media item, playlist or composition to one screen. Use ifMatch '"generation:N"' with expectedGeneration N. This ends active placements.`
				case "createNodePlacement":
					entry["description"] = "Place content in one screen zone, replacing its active placement."
				case "clearNodePlacements":
					entry["description"] = "Remove every placement from one screen."
				case "updatePlaylist":
					entry["description"] = "Replace the playlist, including the ordered item list. Supply the current ETag."
				case "updateComposition":
					entry["description"] = "Replace the composition, including its layers. Supply the current ETag."
				case "appendUpload":
					entry["description"] = "Append base64 data at the current upload offset (up to 750,000 decoded bytes)."
				case "deleteMedia":
					entry["description"] = "Delete one web page from the library. Uploaded files cannot be deleted."
				default:
					entry["description"] = strings.ToUpper(name[:1]) + strings.ReplaceAll(name[1:], "_", " ") + "."
				}
			}
		}
	}
	if len(classified) > 0 {
		panic(fmt.Sprint("obsolete policies: ", classified))
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(inventory); err != nil {
		panic(err)
	}
	return buf.Bytes()
}
func main() {
	data := manifest()
	if err := os.WriteFile("coverage.md", coverage(data), 0644); err != nil {
		panic(err)
	}
	if err := os.WriteFile("manifest.json", data, 0644); err != nil {
		panic(err)
	}
}
