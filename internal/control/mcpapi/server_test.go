package mcpapi

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/appaccess"
	"github.com/selfdrivingjazz/cuelight/internal/control/assignment"
	"github.com/selfdrivingjazz/cuelight/internal/control/auth"
	"github.com/selfdrivingjazz/cuelight/internal/control/importer"
	"github.com/selfdrivingjazz/cuelight/internal/control/media"
	"github.com/selfdrivingjazz/cuelight/internal/control/operatorapi"
	"github.com/selfdrivingjazz/cuelight/internal/control/pki"
	"github.com/selfdrivingjazz/cuelight/internal/control/placement"
	"github.com/selfdrivingjazz/cuelight/internal/control/preview"
	"github.com/selfdrivingjazz/cuelight/internal/control/profile"
	"github.com/selfdrivingjazz/cuelight/internal/control/release"
	"github.com/selfdrivingjazz/cuelight/internal/control/signals"
	"github.com/selfdrivingjazz/cuelight/internal/control/software"
	"github.com/selfdrivingjazz/cuelight/internal/control/store"
	"github.com/selfdrivingjazz/cuelight/internal/control/testdb"
	"github.com/selfdrivingjazz/cuelight/internal/control/usage"
	"github.com/selfdrivingjazz/cuelight/internal/player/client"
)

func TestGeneratedPageURL(t *testing.T) {
	const site = "https://pages.example:8443"
	const directory = "/bell-below/chiba-pages/"
	const prefix = site + directory
	g := &grant{PageService: "service:generator", PagePrefix: prefix}
	p := principal{origin: g.PageService, grant: g, role: "member"}
	body := fields{"kind": "web", "appAccess": false, "entryPoint": "chiba-generated", "generationRef": randomID()}
	file := strings.Repeat("a", 64) + "/index.html"
	for _, tc := range []struct {
		name, base string
		want       bool
	}{
		{"canonical", prefix, true},
		{"parent", prefix + "../", false},
		{"encoded parent", prefix + "%2e%2e/", false},
		{"encoded percent", prefix + "%252e/", false},
		{"extra slash", prefix + "/", false},
		{"backslash", prefix + `\`, false},
		{"other host", "https://other.example:8443" + directory, false},
		{"userinfo", "https://user@pages.example:8443" + directory, false},
		{"absolute host", "https://pages.example.:8443" + directory, false},
		{"mixed case", "https://Pages.example:8443" + directory, false},
		{"other port", "https://pages.example:8444" + directory, false},
		{"other scheme", "http://pages.example:8443" + directory, false},
		{"query", site + "/?" + directory, false},
		{"fragment", site + "/#" + directory, false},
		{"sibling", site + "/bell-below/chiba-pages-x/", false},
		{"Cable", site + "/bell-below/", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body["url"] = tc.base + file
			if got := generatedPage(p, "createMedia", body); got != tc.want {
				t.Fatalf("accepted = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestGeneratedPageGrant(t *testing.T) {
	const prefix = "https://127.0.0.1:8443/pages/"
	g := &grant{PageService: "service:generator", PagePrefix: prefix}
	p := principal{origin: g.PageService, grant: g, role: "member"}
	url := prefix + strings.Repeat("b", 64) + "/index.html"
	if importer.ValidateURL(context.Background(), url) == nil {
		t.Fatal("general import accepted private page URL")
	}
	body := fields{"url": url, "kind": "web", "appAccess": false, "entryPoint": "chiba-generated", "generationRef": randomID()}
	if !generatedPage(p, "createMedia", body) || generatedPage(p, "updateMedia", body) {
		t.Fatal("incorrect allowed operation")
	}
	for _, v := range []string{url + "?x", url + "#x", prefix + "../index.html", strings.Replace(url, "/pages/", "/other/", 1), strings.Replace(url, "index.html", "%2e%2e", 1)} {
		body["url"] = v
		if generatedPage(p, "createMedia", body) {
			t.Fatalf("accepted %q", v)
		}
	}
	body["url"] = url
	for _, origin := range []string{"oauth", "service:other", "eval"} {
		p.origin = origin
		if generatedPage(p, "createMedia", body) {
			t.Fatal(origin)
		}
	}
	p.origin = g.PageService
	body["appAccess"] = true
	if generatedPage(p, "createMedia", body) {
		t.Fatal("accepted app")
	}
}

type args = map[string]any

func TestCatalog(t *testing.T) {
	ops, err := operations(Services{})
	if err != nil {
		t.Fatal(err)
	}
	member := principal{grant: &grant{}, actor: auth.Actor{Scopes: scopes}, role: "member"}
	for _, name := range []string{"activateProfile", "rolloutSoftware", "createEnrollmentToken", "clearNodePlacements", "createPlacementToken", "refreshMedia", "registerLocalAsset", "createNodeRemoteLink"} {
		if op, ok := ops[name]; ok && op.allowed(member) {
			t.Fatal(name)
		}
	}
	library := principal{grant: &grant{}, actor: auth.Actor{Scopes: []string{"import"}}, role: "organizer"}
	for key, op := range ops {
		if op.allowed(library) != (key == "importMedia") {
			t.Fatal(key)
		}
	}
	for _, scope := range []string{"node_signal", "program_state"} {
		for _, delegated := range []*grant{nil, {ProgramMediaID: randomID()}} {
			sender := principal{grant: delegated, actor: auth.Actor{Scopes: []string{scope}}, role: "member"}
			for key, op := range ops {
				if op.allowed(sender) != (key == "nodeSignal" && scope == "node_signal" || key == "getProgramState" && scope == "program_state") {
					t.Fatal(key, scope)
				}
			}
		}
	}
	kiosk := principal{grant: &grant{KioskSubject: "kiosk:lobby"}, actor: auth.Actor{Scopes: scopes}, role: "kiosk"}
	for id, op := range ops {
		if op.allowed(kiosk) != (id == "listNodes" || id == "clearOverride") {
			t.Fatal("unexpected kiosk access", id)
		}
	}
	kiosk.grant.ProgramMediaID = randomID()
	for id, op := range ops {
		if op.allowed(kiosk) != (id == "importMedia" || id == "nodeSignal" || id == "getProgramState") {
			t.Fatal("unexpected program access", id)
		}
	}
	if ops["putNodeAssignment"].validate.Validate(args{"nodeId": randomID(), "body": args{"expectedGeneration": 0.0, "mediaId": randomID()}}) == nil {
		t.Fatal("accepted missing precondition")
	}
	if ops["updateMedia"].validate.Validate(args{"mediaId": randomID(), "body": args{"AppAccess": true}, "ifMatch": "x", "idempotencyKey": randomID()}) == nil {
		t.Fatal("accepted unknown field")
	}
	if ops["putNodeAssignment"].validate.Validate(args{"nodeId": randomID(), "ifMatch": `"generation:0"`, "body": args{"expectedGeneration": 0.0, "mediaId": randomID(), "playlistId": randomID()}}) == nil {
		t.Fatal("accepted two assignment targets")
	}
	playback := args{"fit": "fit", "loop": true, "muted": true, "volume": 0.0, "orientation": 0.0}
	file := args{"kind": "file", "assetId": randomID(), "title": "File", "playback": playback}
	request := args{"body": file}
	if ops["createMedia"].validate.Validate(request) == nil {
		t.Fatal("accepted file without idempotency key")
	}
	request["idempotencyKey"] = randomID()
	if err := ops["createMedia"].validate.Validate(request); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"title", "playback"} {
		value := file[field]
		delete(file, field)
		if ops["createMedia"].validate.Validate(request) == nil {
			t.Fatalf("accepted file without %s", field)
		}
		file[field] = value
	}
	playback["fit"] = "invalid"
	if ops["createMedia"].validate.Validate(request) == nil {
		t.Fatal("accepted invalid fit")
	}
	for _, body := range []args{{}, {"name": " "}} {
		if ops["updateNode"].validate.Validate(args{"nodeId": randomID(), "body": body, "ifMatch": `"v1"`}) == nil {
			t.Fatal("accepted blank rename")
		}
	}
	r, _, err := ops["appendUpload"].request(t.Context(), args{"uploadId": randomID(), "uploadOffset": 1500000.0, "data": "YQ=="})
	if err != nil || r.Header.Get("Upload-Offset") != "1500000" {
		t.Fatalf("invalid offset: %v", err)
	}
}
func enc(x any) []byte {
	data, err := json.Marshal(x)
	if err != nil {
		panic(err)
	}
	return data
}
func TestDelegatedWorkflows(t *testing.T) {
	st, db := testdb.New(t)
	ctx := t.Context()
	clock := pki.SystemClock()
	authn := auth.NewService(st, clock, rand.Reader)
	adminID, node := randomID(), randomID()
	if err := st.EnsureActor(ctx, adminID, "operator"); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, v ...any) {
		t.Helper()
		if _, err := db.Exec(query, v...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO nodes(id,name,credential_state,event_epoch) VALUES($1,'QA','active',$1)`, node)
	exec(`INSERT INTO node_capability_reports(node_id,report,updated_at) VALUES($1,'{"features":["composition"],"outputReady":true,"acceptedMediaTypes":["video/mp4"],"platform":"linux","architecture":"amd64","softwareVersion":"1.0.0","protocolVersion":"1","rendererVersion":"2","channel":"stable","updateMethod":"desktop","profileId":"private","freeBytes":123}',now())`, node)
	native, err := authn.Create(ctx, adminID, []string{"node_read"})
	if err != nil {
		t.Fatal(err)
	}
	pub, key, _ := ed25519.GenerateKey(nil)
	der, _ := x509.MarshalPKIXPublicKey(pub)
	b64 := base64.RawURLEncoding.EncodeToString
	bearer := randomID() + randomID()
	g := grant{TokenSHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(bearer))), PublicKey: b64(der), Issuer: "https://mount.example", Audience: "https://control.example/mcp", Role: "organizer", Scopes: scopes}
	g.ProgramMediaID = randomID()
	g.EditorService = "service:test"
	g.SignalTypes = []string{"slides.next"}
	g.NodeIDs = []string{"*"}
	for _, mutate := range []func(*grant){
		func(bad *grant) { bad.ProgramMediaID = "" },
		func(bad *grant) { bad.NodeIDs = nil },
		func(bad *grant) { bad.NodeIDs = []string{"*", node} },
		func(bad *grant) { bad.SignalTypes = []string{"*"} },
		func(bad *grant) { bad.Scopes, bad.SignalTypes = []string{"program_state", "launch_program"}, nil },
	} {
		bad := g
		mutate(&bad)
		if _, err := parseGrants(string(enc([]grant{bad}))); err == nil {
			t.Fatal("accepted an unrestricted program grant")
		}
	}
	adapter := store.NewOperatorAdapter(st)
	lib, err := media.NewAuthoredService(adapter, randomID)
	if err != nil {
		t.Fatal(err)
	}
	_, signKey, _ := ed25519.GenerateKey(nil)
	signer, err := release.NewEd25519Signer("test", signKey)
	if err != nil {
		t.Fatal(err)
	}
	publisher := release.TargetPublisher{Catalog: st, Compositions: st, Releases: st, Signer: signer, MinimumProtocolVersion: "1.0"}
	operator := operatorapi.Dependencies{Auth: authn, Nodes: adapter, Assignments: st, AssignmentPages: st, Playlists: st, Compositions: st, Placements: placement.Service{Repository: st}, Assigner: assignment.Service{Assignments: st, Releases: publisher, Features: st}}
	operator.Assets = st
	operator.ReleasePages = st
	operator.Profiles = profile.Service{Repository: store.ProfileRepository{Store: st}}
	list := g
	list.ProgramMediaID, list.NodeIDs, list.SignalTypes = "", nil, nil
	list.EditorService = ""
	list.Scopes = []string{"node_read", "assignment_write", "import", "media_write", "media_read"}
	list.KioskSubject = "kiosk:lobby"
	list.TokenSHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte("list-only")))
	restricted := g
	restricted.TokenSHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte("single-screen")))
	restricted.NodeIDs = []string{node}
	invalidList := list
	invalidList.NodeIDs = restricted.NodeIDs
	if _, err := parseGrants(string(enc([]grant{invalidList}))); err == nil {
		t.Fatal("accepted a program screen list on a non-program grant")
	}
	program := g
	program.EditorService = ""
	program.KioskSubject = list.KioskSubject
	program.TokenSHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte("program")))
	program.Scopes = []string{"node_signal", "launch_program"}
	handler, err := New("test", string(enc([]grant{g, list, program, restricted})), st, authn, Services{
		Operator: operator, Media: media.OperatorDependencies{Service: lib, MaxJSONBytes: 1 << 20},
		Usage: usage.NewService(st, nil), Screenshots: &preview.Service{Repository: store.NewPreviewRepository(st)},
		Software: &software.Service{Repository: st, ControlVersion: "0.5.0", Feed: software.Feed{URL: "https://feed.example/?sensitive=1"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	rest := operatorapi.NewHandler(operator)
	r := httptest.NewRequest("GET", "/nodes", nil)
	r.Header.Set("Authorization", "Bearer "+bearer)
	w := httptest.NewRecorder()
	rest.ServeHTTP(w, r)
	if w.Code != 401 {
		t.Fatalf("mount REST status %d", w.Code)
	}
	rpc := func(token, sig, method string, params args) args {
		t.Helper()
		body := enc(args{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		r := httptest.NewRequest("POST", g.Audience, bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		r.Header.Set("MCP-Protocol-Version", "2025-11-25")
		r.Header.Set("Authorization", "Bearer "+token)
		if sig != "" {
			r.Header.Set("X-MCP-Delegation", sig)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		var reply args
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &reply) != nil || reply["error"] != nil {
			t.Fatalf("%s: %d %s", method, w.Code, w.Body.String())
		}
		return objectValue(reply["result"])
	}
	catalog := rpc(native.Secret, "", "tools/list", args{})
	if !bytes.Contains(enc(catalog), []byte(`"list_nodes"`)) || bytes.Contains(enc(catalog), []byte(`"play"`)) {
		t.Fatal("wrong operator catalog")
	}
	if len(arrayValue(rpc(bearer, "", "tools/list", args{})["tools"])) == 0 {
		t.Fatal("empty mount")
	}
	delegation := func(sub, role, via, name string, input args) string {
		now := time.Now().Unix()
		claims := args{"type": "mcp-delegation-v1", "iss": g.Issuer, "aud": g.Audience, "sub": sub, "name": sub, "role": role, "via": via, "jti": randomID(), "op": name, "iat": now, "exp": now + 45, "hash": fmt.Sprintf("%x", sha256.Sum256(enc(input)))}
		data := b64(enc(claims))
		return data + "." + b64(ed25519.Sign(key, []byte(data)))
	}
	signature := func(sub, name string, input args) string {
		role := "member"
		if sub == "organizer" {
			role = "organizer"
		}
		return delegation(sub, role, "oauth", name, input)
	}
	call := func(sub, name string, input args, wantError bool) args {
		t.Helper()
		reply := rpc(bearer, signature(sub, name, input), "tools/call", args{"name": name, "arguments": input})
		msg := text(objectValue(arrayValue(reply["content"])[0])["text"])
		if (reply["isError"] == true) != wantError {
			t.Fatalf("%s: %s", name, msg)
		}
		if wantError {
			return nil
		}
		var result args
		if json.Unmarshal([]byte(msg), &result) != nil {
			t.Fatalf("%s: %s", name, msg)
		}
		return result
	}
	t.Run("import and play return a public reason without the supplied URL", func(t *testing.T) {
		for _, op := range []string{"import_media", "play"} {
			input := args{"url": "https://10.1.2.3/?signature=private"}
			if op == "play" {
				input["node"] = "QA"
			} else {
				input["frameOrigin"] = "https://guide.example.org"
			}
			result := rpc(bearer, signature("one", op, input), "tools/call", args{"name": op, "arguments": input})
			if result["isError"] != true || text(objectValue(arrayValue(result["content"])[0])["text"]) != "The URL or a redirect is not a public address. Use a public HTTPS URL without credentials." {
				t.Fatalf("%s: %v", op, result)
			}
		}
	})
	t.Run("signed kiosk identity requires a pinned grant and records reads", func(t *testing.T) {
		for _, tc := range []struct{ token, sub, role, op string }{
			{bearer, "kiosk:lobby", "kiosk", "list_nodes"},
			{"list-only", "kiosk:other", "kiosk", "list_nodes"},
			{"list-only", "kiosk:lobby", "member", "list_nodes"},
			{"list-only", "kiosk:lobby", "kiosk", "get_node"},
			{"list-only", "kiosk:lobby", "kiosk", "play"},
			{"list-only", "kiosk:lobby", "kiosk", "list_nodes"},
		} {
			body := args{}
			if tc.op == "get_node" {
				body["nodeId"] = node
			}
			sig := delegation(tc.sub, tc.role, "service:bridge", tc.op, body)
			result := rpc(tc.token, sig, "tools/call", args{"name": tc.op, "arguments": body})
			want := tc.token == "list-only" && tc.sub == list.KioskSubject && tc.role == "kiosk" && tc.op == "list_nodes"
			if (result["isError"] == true) == want {
				t.Fatalf("wrong permission: %+v", tc)
			}
		}
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM audit_events e JOIN actors a ON e.actor_id=a.id WHERE a.mcp_subject='kiosk:lobby' AND action='mcp.list_nodes' AND result->>'outcome'='ok'`).Scan(&n); err != nil || n != 1 {
			t.Fatalf("kiosk read receipts: %d %v", n, err)
		}
	})
	t.Run("capabilities use signed role, not grant ceiling", func(t *testing.T) {
		for _, sub := range []string{"organizer", "one", "organizer"} {
			out := call(sub, "get_node_capabilities", args{"nodeId": node}, false)
			if out["outputReady"] != true || arrayValue(out["features"])[0] != "composition" || arrayValue(out["acceptedMediaTypes"])[0] != "video/mp4" || out["profileId"] != nil {
				t.Fatal("unsafe or incomplete capabilities", sub)
			}
			for _, key := range []string{"platform", "architecture", "softwareVersion", "protocolVersion", "rendererVersion", "channel", "updateMethod", "freeBytes"} {
				if _, ok := out[key]; ok != (sub == "organizer") {
					t.Fatal(sub, key)
				}
			}
		}
	})
	t.Run("cache inventory and disk limits are organizer reads", func(t *testing.T) {
		exec(`INSERT INTO node_cache(node_id,enabled,report,reported_at)
			VALUES ($1,false,'{"usedBytes":42,"freeBytes":321,"files":[]}',now())`, node)
		query := args{"nodeId": node}
		call("one", "get_node_cache", query, true)
		call("one", "get_cache_policy", args{}, true)
		fleet := call("organizer", "get_cache_policy", args{}, false)
		screen := call("organizer", "get_node_cache", query, false)
		if fleet["enabled"] != true || fmt.Sprint(screen["supported"]) != "false" ||
			!strings.Contains(string(enc(screen)), `"freeBytes":321`) || !strings.Contains(string(enc(screen["policy"])), `"enabled":false`) {
			t.Fatal("missing cache status or override", screen)
		}
	})
	t.Run("events continue across recovery", func(t *testing.T) {
		epoch1, epoch2 := randomID(), randomID()
		screen := randomID()
		exec(`INSERT INTO nodes(id,name,credential_state,event_epoch) VALUES($1,'Recovery','active',$2)`, screen, epoch1)
		appendEvent := func(epoch string, seq int, when string) string {
			id := randomID()
			exec(`INSERT INTO node_events(node_id,event_epoch,sequence,event_id,event,created_at) VALUES($1,$2,$3,$4,$5,$6)`, screen, epoch, seq, id, enc(args{"id": id, "epoch": epoch, "sequence": seq, "type": "status", "data": args{"secret": true}}), when)
			return id
		}
		first := appendEvent(epoch1, 1, "2026-01-01T00:00:00Z")
		second := appendEvent(epoch1, 2, "2026-01-01T00:00:00Z")
		input := args{"nodeId": screen, "limit": 1}
		call("one", "list_node_events", input, true)
		read := func(want string) {
			result := call("organizer", "list_node_events", input, false)
			if len(arrayValue(result["items"])) != 1 || objectValue(arrayValue(result["items"])[0])["id"] != want || bytes.Contains(enc(result), []byte("secret")) {
				t.Fatal("bad event page")
			}
			input["cursor"] = objectValue(result["page"])["nextCursor"]
		}
		read(first)
		call("organizer", "list_node_events", args{"nodeId": node, "cursor": input["cursor"]}, true)
		exec(`UPDATE nodes SET event_epoch=$2 WHERE id=$1`, screen, epoch2)
		third := appendEvent(epoch2, 1, "2026-01-02T00:00:00Z")
		read(second)
		read(third)
		if input["cursor"] != nil {
			t.Fatal("spurious continuation")
		}
	})
	t.Run("raw condition messages stay native", func(t *testing.T) {
		exec(`INSERT INTO node_report_snapshots(node_id,event_epoch,sequence,report,updated_at) VALUES($1,$1,1,
			'{"observedGeneration":3,"conditions":[{"type":"CacheReady","status":false,"reason":"NoSpace","message":"need 2048 bytes, have 42"}]}',now())`, node)
		for _, subject := range []string{"one", "organizer"} {
			out := call(subject, "get_node_status", args{"nodeId": node}, false)
			condition := objectValue(arrayValue(out["conditions"])[0])
			if out["observedGeneration"] != float64(3) || condition["type"] != "CacheReady" || condition["status"] != false || condition["reason"] != "NoSpace" || condition["message"] != nil {
				t.Fatal("wrong status projection", subject)
			}
		}
		r := httptest.NewRequest("GET", "/nodes/"+node+"/status", nil)
		r.Header.Set("Authorization", "Bearer "+native.Secret)
		w := httptest.NewRecorder()
		rest.ServeHTTP(w, r)
		if w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte("need 2048 bytes, have 42")) {
			t.Fatal("missing native condition message", w.Code)
		}
	})
	sig := signature("one", "list_nodes", args{})
	for i, s := range []string{"", sig, sig} {
		reply := rpc(bearer, s, "tools/call", args{"name": "list_nodes", "arguments": args{}})
		if (reply["isError"] == true) != (i != 1) {
			t.Fatalf("nonce check %d", i)
		}
	}
	set := args{"nodeId": node, "body": args{"galleryMode": true}}
	call("one", "update_screen_preferences", set, false)
	if rpc(bearer, signature("one", "update_screen_preferences", set), "tools/call", args{"name": "update_screen_preferences", "arguments": args{"nodeId": node, "body": args{"galleryMode": false}}})["isError"] != true {
		t.Fatal("digest not checked")
	}
	call("one", "create_media", args{"body": args{"kind": "web", "appAccess": true, "url": "https://example.com"}}, true)
	var actor string
	if err := db.QueryRow(`SELECT id::text FROM actors WHERE mcp_subject='one'`).Scan(&actor); err != nil {
		t.Fatal(err)
	}
	mediaID := randomID()
	exec(`INSERT INTO media(id,kind,url,title,created_by,updated_by) VALUES($1,'web','https://example.com/?sensitive=1','news',$2,$2)`, mediaID, actor)
	playlist := args{"name": "News", "items": []any{args{"position": 1, "mediaId": mediaID, "durationSeconds": 30}}}
	create := args{"body": playlist, "idempotencyKey": randomID()}
	first := call("one", "create_playlist", create, false)
	if call("one", "create_playlist", create, false)["id"] != first["id"] {
		t.Fatal("duplicate creation")
	}
	playlist["name"] = "Edition"
	edit := args{"playlistId": first["id"], "ifMatch": first["etag"], "body": playlist}
	call("two", "update_playlist", edit, false)
	call("two", "update_playlist", edit, true)
	call("one", "delete_media", args{"mediaId": mediaID}, true)
	layer := args{"id": "banner", "name": "Banner", "x": 0, "y": 0, "width": 640, "height": 480, "zIndex": 0, "allowPlacements": true, "allowedKinds": []string{"text"}, "maxTtlSeconds": 100}
	layout := args{"name": "Title", "width": 640, "height": 480, "layers": []any{layer}}
	comp := call("one", "create_composition", args{"idempotencyKey": randomID(), "body": layout}, false)
	layout["name"] = "Updated"
	call("two", "update_composition", args{"body": layout, "ifMatch": comp["etag"], "compositionId": comp["id"]}, false)
	del := args{"compositionId": comp["id"]}
	call("two", "delete_composition", del, true)
	compositionAssignment := args{"nodeId": node, "body": args{"compositionId": comp["id"], "expectedGeneration": 0}, "ifMatch": `"generation:0"`, "idempotencyKey": randomID()}
	call("one", "put_node_assignment", compositionAssignment, false)
	call("one", "delete_composition", del, true)
	post := args{"nodeId": node, "zoneId": "banner", "idempotencyKey": randomID(), "body": args{"ttlSeconds": 90, "content": args{"kind": "text", "text": "private revision"}}}
	placement := call("one", "create_node_placement", post, false)
	remove := args{"nodeId": node, "placementId": placement["id"], "idempotencyKey": randomID()}
	call("two", "delete_node_placement", remove, true)
	call("two", "create_node_placement", post, true)
	call("two", "clear_node_placements", args{"nodeId": node, "idempotencyKey": randomID()}, true)
	call("one", "delete_node_placement", remove, false)
	call("one", "audit_events", args{}, true)
	audit := rpc(bearer, signature("organizer", "audit_events", args{"resourceId": placement["id"]}), "tools/call", args{"name": "audit_events", "arguments": args{"resourceId": placement["id"]}})
	if audit["isError"] == true || !bytes.Contains(enc(audit), []byte("denied")) || bytes.Contains(enc(audit), []byte("private revision")) {
		t.Fatal("organizer history did not provide bounded metadata")
	}
	// A profile's media FK cascades. Refuse before any screen is removed.
	profile := randomID()
	exec(`INSERT INTO profiles(id,name,created_by,updated_by) VALUES($1,'Profile',$2,$2)`, profile, actor)
	protected := randomID()
	exec(`INSERT INTO media(id,kind,url,title,created_by,updated_by) VALUES($1,'web','https://example.com/protected','profile',$2,$2)`, protected, actor)
	exec(`INSERT INTO profile_screens(profile_id,node_id,media_id) VALUES($1,$2,$3)`, profile, node, protected)
	call("one", "delete_media", args{"mediaId": protected}, true)
	if result := call("one", "get_resource_usage", args{"kind": "media", "id": mediaID}, false); len(arrayValue(result["references"])) == 0 {
		t.Fatal("missing playlist reference")
	}
	t.Run("usage counts immutable releases, not occurrences", func(t *testing.T) {
		target := randomID()
		exec(`INSERT INTO nodes(id,name,credential_state,event_epoch) VALUES($1,'Usage','active',$1)`, target)
		assign := func(key string, id any, expected int) {
			call("one", "put_node_assignment", args{"nodeId": target, "body": args{key: id, "deliveryMode": "stream", "expectedGeneration": expected}, "ifMatch": fmt.Sprintf(`"generation:%d"`, expected), "idempotencyKey": randomID()}, false)
		}
		assign("mediaId", mediaID, 0)
		assign("playlistId", first["id"], 1)
		if out := call("one", "get_media_usage", args{"mediaId": mediaID}, false); out["releaseCount"] != float64(2) || out["scheduleCount"] != float64(1) {
			t.Fatal(out)
		}
	})
	call("one", "list_assets", args{"limit": 1}, false)
	if result := call("one", "list_releases", args{"limit": 1}, false); len(arrayValue(result["items"])) != 1 || bytes.Contains(enc(result), []byte("payload")) {
		t.Fatal("missing or unredacted release")
	}
	exec(`UPDATE profile_screens SET settings='{"private":"sensitive"}' WHERE profile_id=$1`, profile)
	if result := call("one", "get_profile", args{"profileId": profile}, false); bytes.Contains(enc(result), []byte("sensitive")) || len(arrayValue(result["screens"])) != 1 {
		t.Fatal("profile projection")
	}
	exec(`INSERT INTO profiles(id,name,created_by,updated_by) VALUES($1,'Other',$2,$2)`, randomID(), actor)
	pageOne := call("one", "list_profiles", args{"limit": 1}, false)
	cursor := text(objectValue(pageOne["page"])["nextCursor"])
	pageTwo := call("one", "list_profiles", args{"limit": 1, "cursor": cursor}, false)
	if cursor == "" || objectValue(arrayValue(pageOne["items"])[0])["id"] == objectValue(arrayValue(pageTwo["items"])[0])["id"] || objectValue(pageTwo["page"])["hasMore"] != false {
		t.Fatal("profile cursor")
	}
	call("organizer", "list_browser_nodes", args{"cursor": cursor}, true)
	for _, tool := range []string{"list_browser_nodes", "get_software_overview", "list_node_software", "list_software_releases", "get_active_profile"} {
		call("one", tool, args{}, true)
		if bytes.Contains(enc(call("organizer", tool, args{}, false)), []byte("sensitive")) {
			t.Fatal("sensitive response", tool)
		}
	}
	t.Run("fleet metadata pages exclude native detail", func(t *testing.T) {
		for i := range 2 {
			id := randomID()
			exec(`INSERT INTO nodes(id,name,credential_state,node_class,event_epoch) VALUES($1,'Browser','active','browser',$1)`, id)
			exec(`INSERT INTO browser_node_claims(id,node_id,user_agent,code_hash,poll_token_hash,expires_at,created_at) VALUES($1,$1,'sensitive', $2, $2,now(),now())`, id, []byte(id))
			exec(`INSERT INTO software_releases(version,channel,published_at,minimum_protocol_version,key_id,envelope,source)
				VALUES($1,'stable','2026-01-01T00:00:00Z','1','sensitive','sensitive','cli')`, fmt.Sprintf("1.0.%d", i))
		}
		for _, tool := range []string{"list_browser_nodes", "list_node_software", "list_software_releases"} {
			first := call("organizer", tool, args{"limit": 1}, false)
			next := text(objectValue(first["page"])["nextCursor"])
			second := call("organizer", tool, args{"limit": 1, "cursor": next}, false)
			one, two := arrayValue(first["items"]), arrayValue(second["items"])
			if next == "" || len(one) != 1 || len(two) != 1 || objectValue(one[0])["id"] == objectValue(two[0])["id"] || bytes.Contains(enc([]args{first, second}), []byte("sensitive")) {
				t.Fatal("unsafe page", tool)
			}
		}
	})
	capture := args{"idempotencyKey": randomID(), "body": args{"nodeId": node}}
	call("one", "create_screenshot", capture, true)
	shot := call("organizer", "create_screenshot", capture, false)
	if shot["status"] != "queued" || call("organizer", "create_screenshot", capture, false)["id"] != shot["id"] {
		t.Fatal("screenshot replay")
	}
	call("one", "get_screenshot", args{"jobId": shot["id"]}, true)
	call("organizer", "get_screenshot", args{"jobId": shot["id"]}, false)
	var receipts int
	if err := db.QueryRow(`SELECT count(*) FROM audit_events WHERE action='mcp.create_screenshot' AND result->>'nodeId'=$1 AND result->>'resource'=$2 AND result->>'outcome'='ok'`, node, shot["id"]).Scan(&receipts); err != nil || receipts != 1 {
		t.Fatal("screenshot audit", receipts, err)
	}
	for i := range 6 {
		id := randomID()
		exec(`INSERT INTO media(id,kind,url,title,created_by,updated_by) VALUES($1,'web',$2,'sample',$3,$3)`, id, "https://example.com/"+id, actor)
		call("two", "delete_media", args{"mediaId": id}, true)
		call("organizer", "delete_media", args{"mediaId": id}, i >= 5)
	}
	var successes, refusals int
	var leaked bool
	if err := db.QueryRow(`SELECT count(*) FILTER(WHERE action='mcp.create_playlist' AND result->>'outcome'='ok'),count(*) FILTER(WHERE result->>'outcome'='denied' AND result->>'resource'=$1),bool_or(result::text LIKE '%private revision%' OR result::text LIKE '%sensitive%') FROM audit_events`, placement["id"]).Scan(&successes, &refusals, &leaked); err != nil || successes != 1 || refusals == 0 || leaked {
		t.Fatalf("audit: %d %d %t %v", successes, refusals, leaked, err)
	}
	t.Run("signals are pinned, attributed, and rate limited independently by actor and node", func(t *testing.T) {
		id, second := randomID(), randomID()
		exec(`INSERT INTO nodes(id,name,credential_state,event_epoch) VALUES($1,'Bedroom','active',$1),($2,'Living','active',$2)`, id, second)
		exec(`INSERT INTO media(id,kind,url,title,app_access,created_by,updated_by) VALUES($1,'web','https://example.com/slides','Slides',true,$2,$2)`, g.ProgramMediaID, actor)
		request := func(node string) args {
			return args{"node": node, "ensureMediaId": g.ProgramMediaID, "requestId": randomID(), "type": "slides.next", "payload": args{"title": "private slide"}}
		}
		receive := func(node string, generation, seq int64) {
			t.Helper()
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				cmd, err := st.ExchangeSignals(t.Context(), node, g.ProgramMediaID, signals.Exchange{Generation: generation}, nil)
				if err != nil && err != signals.ErrStale {
					t.Fatal(err)
				}
				if cmd == nil {
					time.Sleep(10 * time.Millisecond)
					continue
				}
				if cmd.Type != "slides.next" || !bytes.Contains(cmd.Payload, []byte("private slide")) {
					t.Fatalf("wrong delivery: %v", cmd)
				}
				exec(`INSERT INTO node_credentials(node_id,serial,not_after) VALUES($1,'serial',now()+interval '1 day') ON CONFLICT DO NOTHING`, node)
				apps := appaccess.Service{Repository: st}
				token, err := apps.Mint(t.Context(), node, g.ProgramMediaID)
				if err != nil {
					t.Fatal(err)
				}
				_, err = st.ExchangeSignals(t.Context(), node, g.ProgramMediaID, signals.Exchange{
					Generation: generation, Seq: seq, State: enc(args{"slide": seq}), CausedBy: cmd.ID,
					Ack: &client.SignalAck{ID: cmd.ID, Result: "accepted", Status: enc(args{"note": "private receipt"})},
				}, func(ctx context.Context) bool {
					_, err := apps.Authenticate(ctx, token.Token)
					return err == nil
				})
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			t.Fatal("signal did not arrive")
		}
		t.Run("signed play, member and kiosk return, pinned tune", func(t *testing.T) {
			screen := randomID()
			exec(`INSERT INTO nodes(id,name,credential_state,event_epoch) VALUES($1,'left-3','active',$1)`, screen)
			call("one", "put_node_assignment", args{"nodeId": screen, "body": args{"mediaId": g.ProgramMediaID, "deliveryMode": "stream", "expectedGeneration": 0, "remoteInput": true, "showQr": true}, "ifMatch": `"generation:0"`, "idempotencyKey": randomID()}, false)
			target := args{"node": "left-3"}
			call("one", "play", args{"node": "left-3", "mediaId": mediaID, "until_end": true, "for_seconds": 60}, true)
			for _, input := range []args{
				{"node": "left-3", "nodeId": screen, "expectedGeneration": 0, "expectedChoiceRevision": 1, "mediaId": mediaID},
				{"node": "left-3", "nodeId": randomID(), "expectedGeneration": 1, "expectedChoiceRevision": 1, "mediaId": mediaID},
				{"node": "LEFT-3", "nodeId": screen, "expectedGeneration": 1, "expectedChoiceRevision": 1, "mediaId": mediaID},
				{"node": "old-left-name", "nodeId": screen, "expectedGeneration": 1, "expectedChoiceRevision": 1, "mediaId": mediaID},
			} {
				reply := rpc(bearer, signature("ana", "play", input), "tools/call", args{"name": "play", "arguments": input})
				if reply["isError"] != true || !bytes.Contains(enc(reply), []byte("The screen changed.")) {
					t.Fatal("pinned play followed a stale screen", reply)
				}
			}
			for i, who := range []string{"member", "kiosk", "tune"} {
				generation := int64(2 + i*2)
				done := make(chan args, 1)
				go func() {
					done <- call("ana", "play", args{"node": "left-3", "nodeId": screen, "expectedGeneration": generation - 1, "expectedChoiceRevision": generation - 1, "mediaId": mediaID, "for_seconds": 604800}, false)
				}()
				deadline := time.Now().Add(3 * time.Second)
				for {
					current, ok, err := st.CurrentAssignment(ctx, screen)
					if err != nil || !ok || time.Now().After(deadline) {
						t.Fatalf("waiting for generation %d: %+v %v", generation, current, err)
					}
					if current.DesiredGeneration == generation {
						if current.MediaID != mediaID {
							t.Fatal("wrong override", current)
						}
						if _, err := st.RecordReport(ctx, screen, client.NodeReport{EventEpoch: screen, Sequence: generation, ObservedGeneration: generation, DesiredGenerationSeen: generation, RenderingReleaseDigest: &current.ReleaseDigest, CurrentContent: &client.CurrentContent{ReleaseDigest: current.ReleaseDigest, State: "playing"}}); err != nil {
							t.Fatal(err)
						}
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
				if out := <-done; out["playing"] != true {
					t.Fatal(out)
				}
				out := call("one", "now_playing", target, false)
				if out["state"] != "playing" || objectValue(out["override"])["requestedBy"] != "ana" || objectValue(out["base"])["mediaId"] != g.ProgramMediaID {
					t.Fatal(out)
				}
				switch who {
				case "member":
					query := args{"nodeId": screen, "limit": 1}
					call("one", "list_playback_history", query, true)
					call("organizer", "list_playback_history", args{}, true)
					history := call("organizer", "list_playback_history", query, false)
					entries := arrayValue(history["items"])
					if len(entries) != 1 || objectValue(entries[0])["requester"] != "ana" || objectValue(entries[0])["source"] != "direct" || objectValue(entries[0])["mediaId"] != mediaID {
						t.Fatal(history)
					}
					if out := call("two", "clear_override", target, false); out["cleared"] != true {
						t.Fatal(out)
					}
				case "kiosk":
					unauthorized := delegation("ana", "member", "service:bridge", "clear_override", target)
					if out := rpc("single-screen", unauthorized, "tools/call", args{"name": "clear_override", "arguments": target}); out["isError"] != true {
						t.Fatal("out-of-scope screen", out)
					}
					sig := delegation(list.KioskSubject, "kiosk", "service:bridge", "clear_override", target)
					if out := rpc("list-only", sig, "tools/call", args{"name": "clear_override", "arguments": target}); out["isError"] == true {
						t.Fatal(out)
					}
				case "tune":
					go func() { done <- call("tuner", "node_signal", request(screen), false) }()
					receive(screen, generation+1, 1)
					if out := <-done; out["delivery"] != "accepted" {
						t.Fatal(out)
					}
				}
				restored, ok, err := st.CurrentAssignment(ctx, screen)
				if err != nil || !ok || restored.DesiredGeneration != generation+1 || restored.MediaID != g.ProgramMediaID || !restored.ShowQR {
					t.Fatal(restored, err)
				}
			}
		})
		t.Run("a tune on the current guide supersedes a generated upload without republishing", func(t *testing.T) {
			screen := randomID()
			exec(`INSERT INTO nodes(id,name,credential_state,event_epoch) VALUES($1,'Corner','active',$1)`, screen)
			call("one", "put_node_assignment", args{"nodeId": screen, "body": args{"mediaId": g.ProgramMediaID, "expectedGeneration": 0}, "ifMatch": `"generation:0"`, "idempotencyKey": randomID()}, false)
			tune := request(screen)
			tune["expectedChoiceRevision"] = 1
			done := make(chan args, 1)
			go func() { done <- call("fresh-viewer", "node_signal", tune, false) }()
			receive(screen, 1, 1)
			if result := <-done; result["choiceRevision"] != 2.0 || result["generation"] != 1.0 {
				t.Fatal("tune did not fence pending play", result)
			}
			if result := call("fresh-viewer", "node_signal", tune, false); result["choiceRevision"] != 2.0 {
				t.Fatal("replay advanced the choice", result)
			}
			program := args{"state": "playing", "program": "Morning", "mediaId": mediaID, "channel": args{"number": 7, "name": "News"}, "payload": "private"}
			if _, err := st.ExchangeSignals(ctx, screen, g.ProgramMediaID, signals.Exchange{Generation: 1, Seq: 2, State: enc(program), CausedBy: tune["requestId"].(string)}, func(context.Context) bool { return true }); err != nil {
				t.Fatal(err)
			}
			history := call("organizer", "list_playback_history", args{"nodeId": screen, "mediaId": mediaID}, false)
			items := arrayValue(history["items"])
			if len(items) != 1 || objectValue(items[0])["source"] != "app" || objectValue(items[0])["requester"] != "fresh-viewer" || objectValue(items[0])["channel"] != "7 News" || bytes.Contains(enc(history), []byte("private")) {
				t.Fatal(history)
			}
			late := args{"node": "Corner", "nodeId": screen, "expectedGeneration": 1, "expectedChoiceRevision": 1, "mediaId": mediaID}
			reply := rpc(bearer, signature("ana", "play", late), "tools/call", args{"name": "play", "arguments": late})
			if reply["isError"] != true || !bytes.Contains(enc(reply), []byte("The screen changed.")) {
				t.Fatal(reply)
			}
			tune["requestId"] = randomID()
			call("fresh-viewer", "node_signal", tune, true)
			call("one", "clear_override", args{"node": screen, "expectedChoiceRevision": 1}, true)
			if result := call("one", "now_playing", args{"node": screen}, false); result["generation"] != 1.0 || result["choiceRevision"] != 2.0 || result["override"] != nil {
				t.Fatal(result)
			}
		})
		t.Run("tuning a temporary guide makes it permanent", func(t *testing.T) {
			screen := randomID()
			exec(`INSERT INTO nodes(id,name,credential_state,event_epoch) VALUES($1,'Guest room','active',$1)`, screen)
			call("one", "put_node_assignment", args{"nodeId": screen, "body": args{"mediaId": mediaID, "expectedGeneration": 0}, "ifMatch": `"generation:0"`, "idempotencyKey": randomID()}, false)
			seconds := int64(120)
			temp, err := operator.Assigner.AssignTarget(store.WithPlayback(ctx, store.PlaybackRequest{Policy: &store.ReturnPolicy{ForSeconds: &seconds}}), assignment.Mutation{ActorID: adminID, IdempotencyKey: randomID()}, screen, assignment.Target{MediaID: g.ProgramMediaID})
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan args, 1)
			go func() { done <- call("temporary-viewer", "node_signal", request(screen), false) }()
			receive(screen, 3, 1)
			if out := <-done; out["generation"] != 3.0 || out["delivery"] != "accepted" {
				t.Fatal(out)
			}
			if _, changed, err := st.ClearOverride(ctx, screen, temp.Assignment.DesiredGeneration, "", "expired", ""); err != nil || changed {
				t.Fatal(err)
			}
			if out := call("one", "now_playing", args{"node": screen}, false); out["override"] != nil || objectValue(out["base"])["mediaId"] != g.ProgramMediaID {
				t.Fatal(out)
			}
		})
		t.Run("a kiosk launch cannot remove a contributor's placement", func(t *testing.T) {
			screen := randomID()
			exec(`INSERT INTO nodes(id,name,credential_state,event_epoch) VALUES($1,'Lobby','active',$1)`, screen)
			call("one", "put_node_assignment", args{"nodeId": screen, "body": args{"compositionId": comp["id"], "expectedGeneration": 0}, "ifMatch": `"generation:0"`, "idempotencyKey": randomID()}, false)
			banner := call("one", "create_node_placement", args{"nodeId": screen, "zoneId": "banner", "idempotencyKey": randomID(), "body": post["body"]}, false)
			body := request(screen)
			sig := delegation(program.KioskSubject, "kiosk", "service:bridge", "node_signal", body)
			result := rpc("program", sig, "tools/call", args{"name": "node_signal", "arguments": body})
			var intact bool
			err := db.QueryRow(`SELECT EXISTS(SELECT FROM node_placements WHERE id=$1 AND node_id=$2 AND expires_at>now()) AND (SELECT desired_generation=1 FROM nodes WHERE id=$2)`, banner["id"], screen).Scan(&intact)
			if err != nil || !intact || result["isError"] != true {
				t.Fatalf("kiosk replaced a placement: %v %v %v", intact, err, result)
			}
		})
		t.Run("pinned launch replaces an ordinary release of the same media", func(t *testing.T) {
			plain := randomID()
			exec(`INSERT INTO nodes(id,name,credential_state,event_epoch) VALUES($1,'Ordinary','active',$1)`, plain)
			exec(`UPDATE media SET app_access=false WHERE id=$1`, g.ProgramMediaID)
			call("one", "put_node_assignment", args{"nodeId": plain, "body": args{"mediaId": g.ProgramMediaID, "deliveryMode": "stream", "expectedGeneration": 0}, "ifMatch": `"generation:0"`, "idempotencyKey": randomID()}, false)
			call("viewer-plain", "node_signal", request(plain), true)
			exec(`UPDATE media SET app_access=true WHERE id=$1`, g.ProgramMediaID)
			done := make(chan args, 1)
			go func() { done <- call("viewer-plain", "node_signal", request(plain), false) }()
			receive(plain, 2, 1)
			select {
			case out := <-done:
				if out["generation"] != 2.0 || out["delivery"] != "accepted" {
					t.Fatal(out)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("missing app receipt after republishing")
			}
		})
		t.Run("concurrent requests can reference the same operator", func(t *testing.T) {
			// A concurrent request's idempotency claim holds this actor FK lock
			// until commit, even when the requests target different screens.
			claim, err := db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer claim.Rollback()
			if _, err := claim.Exec(`SELECT FROM actors WHERE id=$1 FOR KEY SHARE`, adminID); err != nil {
				t.Fatal(err)
			}
			tx, err := db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := tx.Exec(`SET LOCAL lock_timeout='500ms'`); err != nil {
				t.Fatal(err)
			}
			if err := signalQuota(t.Context(), tx, adminID, id); err != nil {
				t.Fatal("concurrent operator send blocked", err)
			}
		})
		t.Run("simultaneous cold signals create one assignment", func(t *testing.T) {
			cold := randomID()
			exec(`INSERT INTO nodes(id,name,credential_state,event_epoch) VALUES($1,'Cold','active',$1)`, cold)
			// Both statements must start before either can create its assignment.
			lock, err := db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Rollback()
			if _, err = lock.Exec(`SELECT FROM nodes WHERE id=$1 FOR UPDATE`, cold); err != nil {
				t.Fatal(err)
			}
			done := make(chan args, 2)
			for _, viewer := range []string{"first", "second"} {
				go func() {
					done <- call(viewer, "node_signal", request(cold), false)
				}()
			}
			deadline := time.Now().Add(3 * time.Second)
			for {
				var waiting int
				if err := db.QueryRow(`SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
				if waiting >= 2 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("both sends did not reach node lock")
				}
				time.Sleep(time.Millisecond)
			}
			if err := lock.Commit(); err != nil {
				t.Fatal(err)
			}
			deadline = time.Now().Add(3 * time.Second)
			for {
				var sent int
				if err := db.QueryRow(`SELECT count(*) FROM audit_events WHERE action='mcp.node_signal' AND result->>'nodeId'=$1 AND result->>'outcome'='ok'`, cold).Scan(&sent); err != nil {
					t.Fatal(err)
				}
				if sent == 2 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("concurrent sends did not commit")
				}
				time.Sleep(10 * time.Millisecond)
			}
			receive(cold, 1, 1)
			outcomes := map[string]int{}
			for range 2 {
				select {
				case out := <-done:
					outcomes[text(out["delivery"])]++
				case <-time.After(3 * time.Second):
					t.Fatal("sender failed to see receipt")
				}
			}
			if outcomes["accepted"] != 1 || outcomes["superseded"] != 1 {
				t.Fatal(outcomes)
			}
			var n int
			if err := db.QueryRow(`SELECT count(*) FROM assignments WHERE node_id=$1`, cold).Scan(&n); err != nil || n != 1 {
				t.Fatal(n, err)
			}
		})
		for key, value := range (args{"ensureMediaId": mediaID, "type": "other.next", "expectedGeneration": 1, "payload": args{"oversize": string(bytes.Repeat([]byte("x"), 4096))}}) {
			input := request(id)
			input[key] = value
			call("viewer", "node_signal", input, true)
		}
		status := args{"node": id, "expectedMediaId": g.ProgramMediaID}
		if out := call("viewer", "get_program_state", status, false); out["delivery"] != "not_assigned" {
			t.Fatal(out)
		}
		for seq := int64(1); seq <= 4; seq++ {
			input := request("bedroom")
			done := make(chan args, 1)
			go func() { done <- call("viewer", "node_signal", input, false) }()
			receive(id, 1, seq)
			select {
			case out := <-done:
				if out["delivery"] != "accepted" || out["causedBy"] != input["requestId"] || objectValue(out["state"])["slide"] != float64(seq) {
					t.Fatal(out)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("missing receipt")
			}
			if out := call("viewer", "node_signal", input, false); out["delivery"] != "accepted" {
				t.Fatal("replayed send lost receipt", out)
			}
			input["payload"] = args{"different": true}
			call("viewer", "node_signal", input, true)
		}
		call("other-viewer", "node_signal", request(id), true)
		call("viewer", "node_signal", request(second), true)
		if out := call("viewer", "get_program_state", status, false); objectValue(out["state"])["slide"] != 4.0 || out["ack"] != nil {
			t.Fatal(out)
		}
		var count, acks int
		var leaked bool
		if err := db.QueryRow(`SELECT count(*) FILTER(WHERE action='mcp.node_signal' AND result->>'outcome'='ok'),count(*) FILTER(WHERE action='mcp.signal_ack' AND result->>'outcome'='accepted'),bool_or(result::text LIKE '%private%') FROM audit_events e JOIN actors a ON e.actor_id=a.id WHERE a.mcp_subject='viewer' AND result->>'nodeId'=$1 AND result->>'signalType'='slides.next'`, id).Scan(&count, &acks, &leaked); err != nil || count != 4 || acks != 4 || leaked {
			t.Fatal(count, acks, leaked, err)
		}
	})
	exec(`ALTER TABLE audit_events ADD CONSTRAINT reject_edit CHECK (action <> 'mcp.update_playlist' OR result->>'outcome'<>'ok') NOT VALID`)
	edit["ifMatch"] = `"v2"`
	playlist["name"] = "Should roll back"
	call("two", "update_playlist", edit, true)
	if call("one", "get_playlist", args{"playlistId": first["id"]}, false)["name"] != "Edition" {
		t.Fatal("mutation escaped failed audit")
	}
}
