package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/appassets"
	"github.com/selfdrivingjazz/cuelight/internal/control/app"
	"github.com/selfdrivingjazz/cuelight/internal/control/appaccess"
	"github.com/selfdrivingjazz/cuelight/internal/control/composition"
	"github.com/selfdrivingjazz/cuelight/internal/control/media"
	"github.com/selfdrivingjazz/cuelight/internal/control/operatorapi"
	"github.com/selfdrivingjazz/cuelight/internal/media/localcas"
	"github.com/selfdrivingjazz/cuelight/internal/player/client"
	"github.com/selfdrivingjazz/cuelight/internal/protocol"
)

// Drive the actual operator, app, native and range handlers with one signed
// web assignment and real CAS objects. Only the TLS termination is simulated.
func TestAppAssetAuthority(t *testing.T) {
	db, config := newControlIntegration(t)
	h, err := composition.HandlerFactory(app.Runtime{Config: config, Database: db})
	if err != nil {
		t.Fatal(err)
	}
	pemData, err := os.ReadFile(config.PublisherPrivateKeyPath)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(pemData)
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	publisher := key.(ed25519.PrivateKey)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	const (
		node        = "30000000-0000-4000-8000-000000000001"
		web         = "30000000-0000-4000-8000-000000000002"
		deployment  = "30000000-0000-4000-8000-000000000003"
		allowed     = "30000000-0000-4000-8000-000000000004"
		other       = "30000000-0000-4000-8000-000000000005"
		actor       = operatorapi.TrustedNetworkActorID
		grants      = "/app-assets/grants"
		poll        = "/player/app-assets"
		nominations = "/app-assets/nominations"
	)
	exec(`INSERT INTO nodes(id,name,event_epoch,credential_state) VALUES($1,'screen',$1,'active')`, node)
	exec(`INSERT INTO node_credentials(node_id,serial,not_after) VALUES($1,'42',now()+interval '1 day')`, node)
	exec(`INSERT INTO media(id,title,kind,url,app_access,created_by,updated_by) VALUES($1,'App','web','https://app.example/show?a=1',true,$2,$2)`, web, actor)
	cas, err := localcas.New(config.CASPath)
	if err != nil {
		t.Fatal(err)
	}
	add := func(id, text string) string {
		t.Helper()
		file, err := cas.Put(strings.NewReader(text), "")
		if err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO artifacts(digest,size_bytes,media_type,state) VALUES($1,$2,'video/mp4','ready')`, file.Digest, file.Size)
		exec(`INSERT INTO assets(id,name) VALUES($1,'Clip')`, id)
		exec(`INSERT INTO asset_artifacts(asset_id,artifact_digest,role) VALUES($1,$2,'original')`, id, file.Digest)
		exec(`INSERT INTO media(id,asset_id,title,created_by,updated_by) VALUES($1,$1,'Clip',$2,$2)`, id, actor)
		return file.Digest
	}
	digest := add(allowed, "0123456789")
	excluded := add(other, "private file")
	path := func(d string) string { return "/player/artifacts/" + d + "/content" }
	var backend, appToken string
	generation := 0
	managed := false
	do := func(method, target, body, as string, want int) []byte {
		t.Helper()
		r := httptest.NewRequest(method, "https://cuelight.test:8470/api/v1"+target, strings.NewReader(body))
		r.RemoteAddr = "198.51.100.7:9000"
		r.Header.Set("Content-Type", "application/json")
		if managed {
			r.Header.Set("X-Cuelight-Managed-Cache", "2")
		}
		switch as {
		case "operator":
			r.RemoteAddr = "192.0.2.10:40000"
			r.Header.Set("If-Match", fmt.Sprintf(`"generation:%d"`, generation))
			r.Header.Set("Idempotency-Key", fmt.Sprintf("app-asset-assignment-%d", generation))
		case "service":
			r.Header.Set("Authorization", "Bearer "+backend)
			r.Header.Set("X-Cuelight-App-Token", appToken)
		case "app":
			r.Header.Set("Authorization", "Bearer "+appToken)
		case "native", "range":
			leaf := &x509.Certificate{DNSNames: []string{protocol.NodeSANPrefix + node}, SerialNumber: big.NewInt(42)}
			r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf}}}
			if as == "range" {
				r.Header.Set("Range", "bytes=2-5")
			}
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s as %s: %d, want %d (%s)", method, target, as, w.Code, want, http.StatusText(w.Code))
		}
		return w.Body.Bytes()
	}
	assign := func() {
		t.Helper()
		do("PUT", "/nodes/"+node+"/assignment", fmt.Sprintf(`{"mediaId":%q,"expectedGeneration":%d}`, web, generation), "operator", 201)
		generation++
	}
	mint := func(wantAssets bool) {
		t.Helper()
		var a appaccess.Token
		if err := json.Unmarshal(do("POST", "/player/app-tokens", `{"mediaId":"`+web+`"}`, "native", 201), &a); err != nil {
			t.Fatal(err)
		}
		if a.AppAssets != wantAssets {
			t.Fatalf("launch appAssets = %t, want %t", a.AppAssets, wantAssets)
		}
		appToken = a.Token
	}
	assign()
	mint(false)
	scope := fmt.Sprintf(`{"appMediaId":%q,"appOrigin":"https://app.example","deploymentId":%q,"mediaIds":[%q]}`, web, deployment, allowed)
	var grant struct{ ID, Token string }
	issue := func() {
		t.Helper()
		if err := json.Unmarshal(do("POST", grants, scope, "operator", 201), &grant); err != nil {
			t.Fatal(err)
		}
		backend = grant.Token
	}
	body := func(items string) string { return `{"deploymentId":"` + deployment + `","assets":[` + items + `]}` }
	item := `{"id":"` + allowed + `","priority":0}`
	input := body(item + `,{"id":"` + other + `","priority":1}`)
	nominate := func() { t.Helper(); do("POST", nominations, input, "service", 204) }
	read := func() appassets.Envelope {
		t.Helper()
		e, err := appassets.Decode(bytes.NewReader(do("GET", poll, "", "native", 200)))
		if err != nil {
			t.Fatal(err)
		}
		if err := appassets.Verify(e, config.PublisherKeyID, publisher.Public().(ed25519.PublicKey), time.Now()); err != nil {
			t.Fatal(err)
		}
		return e
	}
	withdrawn := func() {
		t.Helper()
		do("GET", poll, "", "native", 204)
		do("HEAD", path(digest), "", "native", 403)
	}
	withdrawn()
	do("GET", poll, "", "app", 401)
	do("POST", grants, scope, "app", 401)
	do("POST", grants, strings.ReplaceAll(scope, "app.example", "other.example"), "operator", 400)
	do("POST", grants, strings.ReplaceAll(scope, allowed, web), "operator", 400)
	issue()
	mint(true)
	do("POST", grants, scope, "operator", 409)
	if data := do("GET", grants, "", "operator", 200); !bytes.Contains(data, []byte(grant.ID)) || bytes.Contains(data, []byte(backend)) {
		t.Fatal("unsafe grant inventory")
	}
	do("POST", nominations, input, "app", 401)
	do("POST", nominations, strings.ReplaceAll(input, deployment, other), "service", 401)
	backend = "wrong"
	do("POST", nominations, input, "service", 401)
	backend = grant.Token
	for _, invalid := range []string{body(item + "," + item), body(`{"id":"` + allowed + `"}`), body(`{"id":"` + allowed + `","priority":128}`), body(`{"id":"` + digest + `","priority":1}`), body(`{"id":"/local/file","priority":0}`), body(`{"url":"https://example.com/"}`), input + ` {}`, body(strings.Repeat(item+",", 128) + item)} {
		do("POST", nominations, invalid, "service", 400)
	}
	do("POST", nominations, input+strings.Repeat(" ", 65536), "service", 413)
	// Exercise the count limit independently of duplicate-ID validation.
	entries := make([]string, 129)
	for i := range entries {
		entries[i] = fmt.Sprintf(`{"id":"30000000-0000-4000-8000-%012d","priority":1}`, 100+i)
	}
	do("POST", nominations, body(strings.Join(entries[:128], ",")), "service", 204)
	do("POST", nominations, body(strings.Join(entries, ",")), "service", 400)
	nominate()
	e := read()
	m := e.Manifest
	if m.Node != node || m.Generation != 1 || m.CredentialEpoch != node || m.AppOrigin != "https://app.example" || len(m.Assets) != 1 || m.Assets[0] != (appassets.Asset{ID: allowed, SHA256: digest, Bytes: 10, MIME: "video/mp4"}) {
		t.Fatalf("scope mismatch: %+v", m)
	}
	if got := string(do("GET", path(digest), "", "range", 206)); got != "2345" {
		t.Fatalf("range %q", got)
	}
	do("GET", path(excluded), "", "native", 403)
	do("GET", path(digest), "", "app", 401)
	do("GET", "/browser-node"+path(digest), "", "app", 401)

	// The same ID has three byte choices. Both screen sizes must reach
	// exactly the selected file through both streaming and native caching.
	const content = "/app/media/" + allowed + "/content?v="
	if got := string(do("GET", content+digest, "", "app", 200)); got != "0123456789" {
		t.Fatal("source changed", got)
	}
	do("GET", content+excluded, "", "app", 404)
	selected := func(sha string) string {
		return body(fmt.Sprintf(`{"id":%q,"priority":0,"sha256":%q}`, allowed, sha))
	}
	do("POST", nominations, selected("bad"), "service", 400)
	do("POST", nominations, selected(excluded), "service", 204)
	if len(read().Manifest.Assets) != 0 {
		t.Fatal("unrelated digest inherited this ID's grant")
	}
	for _, profile := range []string{"720p", "1080p"} {
		text := "rendition-" + profile
		file, err := cas.Put(strings.NewReader(text), "")
		if err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO artifacts(digest,size_bytes,media_type,state,width,height) VALUES($1,$2,'video/mp4','ready',640,360)`, file.Digest, file.Size)
		exec(`INSERT INTO video_derivatives(source_digest,profile,available_at,rendition_digest) VALUES($1,$2,NULL,$3)`, digest, profile, file.Digest)
		var catalog media.Media
		if err := json.Unmarshal(do("GET", "/app/media/"+allowed, "", "app", 200), &catalog); err != nil {
			t.Fatal(err)
		}
		var picked media.Rendition
		for _, r := range catalog.Renditions {
			if r.Profile == profile {
				picked = r
			}
		}
		if catalog.ID != allowed || catalog.Artifact.Digest != digest || picked.Digest != file.Digest || picked.Size != file.Size {
			t.Fatalf("wrong catalog binding: %+v", catalog)
		}
		if got := string(do("GET", content+picked.Digest, "", "app", 200)); got != text {
			t.Fatalf("streamed %q instead of %q", got, text)
		}
		do("POST", nominations, selected(picked.Digest), "service", 204)
		got := read().Manifest.Assets
		if len(got) != 1 || got[0] != (appassets.Asset{ID: allowed, SHA256: file.Digest, Bytes: file.Size, MIME: "video/mp4"}) {
			t.Fatalf("mismatched rendition in signed manifest: %+v", got)
		}
		do("GET", path(digest), "", "native", 403)
		if got := string(do("GET", path(file.Digest), "", "range", 206)); got != text[2:6] {
			t.Fatalf("wrong cached bytes: %s", got)
		}
		exec(`UPDATE artifacts SET state='quarantined' WHERE digest=$1`, file.Digest)
		do("GET", content+file.Digest, "", "app", 404)
		do("GET", poll, "", "native", 204)
		do("GET", path(file.Digest), "", "native", 403)
	}
	do("POST", nominations, body(""), "service", 204)
	empty := read().Manifest
	if len(empty.Assets) != 0 || empty.Revision <= m.Revision {
		t.Fatal("withdrawal did not supersede previous revision")
	}
	do("GET", path(digest), "", "native", 403)
	store := func(e appassets.Envelope) {
		data, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		exec(`UPDATE app_asset_manifests SET envelope=$1`, data)
	}
	store(e) // valid signature, earlier revision
	withdrawn()
	nominate()
	e = read()
	e.Manifest.Assets[0].SHA256 = excluded
	store(e)
	withdrawn()
	do("GET", path(excluded), "", "native", 403)
	nominate()
	m = read().Manifest
	m.IssuedAt = time.Now().Add(-time.Hour)
	m.ExpiresAt = time.Now().Add(-time.Minute)
	expired, err := appassets.Sign(m, config.PublisherKeyID, publisher)
	if err != nil {
		t.Fatal(err)
	}
	store(expired)
	withdrawn()
	nominate()
	for _, change := range []string{"state='quarantined'", "size_bytes=536870913", "media_type='image/svg+xml'"} {
		exec(`UPDATE artifacts SET `+change+` WHERE digest=$1`, digest)
		withdrawn()
		nominate()
		if len(read().Manifest.Assets) != 0 {
			t.Fatal("ineligible media:", change)
		}
		exec(`UPDATE artifacts SET state='ready',size_bytes=10,media_type='video/mp4' WHERE digest=$1`, digest)
		nominate()
	}
	exec(`INSERT INTO screenshot_jobs(id,node_id,expected,requested_at,expires_at,status,result_artifact_digest,result_media_type,retention_policy,retention_until,artifact_retention_until,created_by) VALUES(gen_random_uuid(),$1,'{}',now(),now()+interval '1 minute','completed',$2,'image/png','test',now()+interval '1 hour',now()+interval '1 day',$3)`, node, digest, actor)
	withdrawn()
	nominate()
	if len(read().Manifest.Assets) != 0 {
		t.Fatal("screenshot was nominated")
	}
	exec(`DELETE FROM screenshot_jobs`)
	nominate()
	// A catalog revision cannot inherit the previous digest's authority.
	exec(`UPDATE asset_artifacts SET artifact_digest=$1 WHERE asset_id=$2`, excluded, allowed)
	withdrawn()
	do("GET", path(excluded), "", "native", 403)
	nominate()
	if files := read().Manifest.Assets; len(files) != 1 || files[0].ID != allowed || files[0].SHA256 != excluded {
		t.Fatal("nomination did not resolve the new revision")
	}
	exec(`UPDATE asset_artifacts SET artifact_digest=$1 WHERE asset_id=$2`, digest, allowed)
	nominate()
	exec(`UPDATE media SET url='https://app.example/other' WHERE id=$1`, web)
	withdrawn()
	do("POST", nominations, input, "service", 401)
	exec(`UPDATE media SET url='https://app.example/show?a=1' WHERE id=$1`, web)
	var signature []byte
	if err := db.QueryRow(`SELECT signature FROM releases`).Scan(&signature); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE releases SET signature='broken'::bytea`)
	withdrawn()
	do("POST", nominations, input, "service", 403)
	exec(`UPDATE releases SET signature=$1`, signature)
	nominate()
	assign()
	withdrawn()
	do("POST", nominations, input, "service", 401)
	mint(true)
	nominate()
	exec(`UPDATE nodes SET event_epoch=gen_random_uuid()`)
	withdrawn()
	do("POST", nominations, input, "service", 401)
	mint(true)
	nominate()
	exec(`UPDATE app_tokens SET created_at=now()-interval '1 day', expires_at=now()-interval '1 second'`)
	withdrawn()
	do("POST", nominations, input, "service", 401)
	mint(true)
	nominate()
	exec(`UPDATE node_credentials SET revoked_at=now()`)
	do("GET", poll, "", "native", 401)
	do("GET", path(digest), "", "native", 401)
	do("POST", nominations, input, "service", 401)
	exec(`UPDATE node_credentials SET revoked_at=NULL`)
	do("DELETE", grants+"/"+grant.ID, "", "operator", 204)
	mint(false)
	withdrawn()
	do("POST", nominations, input, "service", 401)
	issue()
	withdrawn()
	nominate()
	if read().Manifest.Revision <= empty.Revision {
		t.Fatal("reused revision after revocation")
	}
	var count int
	var leaked bool
	if err := db.QueryRow(`SELECT count(DISTINCT action),bool_or(strpos(result::text,$1)>0 OR strpos(result::text,$2)>0) FROM audit_events WHERE action LIKE 'app_assets.%'`, backend, appToken).Scan(&count, &leaked); err != nil || count != 3 || leaked {
		t.Fatal("audit", count, leaked, err)
	}
	do("DELETE", grants+"/"+grant.ID, "", "operator", 204)
	scope = fmt.Sprintf(`{"appMediaId":%q,"appOrigin":"https://app.example","deploymentId":%q,"readyFiles":true}`, web, deployment)
	do("POST", grants, strings.TrimSuffix(scope, "}")+`,"mediaIds":["`+allowed+`"]}`, "operator", 400)
	issue()
	mint(false) // old players keep streaming
	managed = true
	do("POST", nominations, input, "service", 401) // backend cannot opt a legacy player in
	mint(true)
	do("POST", nominations, input, "service", 403) // must have a current report
	do("POST", "/player/cache", `{"files":[]}`, "native", 200)
	do("POST", "/player/cache/prefetch?lease=first", "", "native", 200)
	do("DELETE", "/player/cache/prefetch?lease=first", "", "native", 204)
	const late = "f0000000-1234-4012-8000-123456789abc"
	lateDigest := add(late, "newly programmed")
	exec(`UPDATE artifacts SET size_bytes=2147483648 WHERE digest=$1`, lateDigest)
	input = body(item + `,{"id":"` + late + `","priority":129}`)
	nominate()
	m = read().Manifest
	if m.V != 2 || len(m.Assets) != 2 || m.Assets[1].SHA256 != lateDigest || m.Assets[1].Bytes != 2<<30 {
		t.Fatal("new file not eligible under managed scope", m)
	}
	managed = false
	do("GET", poll, "", "native", 204)
	do("POST", nominations, body(item), "service", 401)
	managed = true
	exec(`UPDATE node_cache SET enabled=false`)
	do("GET", path(digest), "", "native", 200)
	do("POST", nominations, input, "service", 403)
	do("POST", nominations, body(""), "service", 204)
	exec(`UPDATE node_cache SET enabled=true`)
	if len(read().Manifest.Assets) != 0 {
		t.Fatal("re-enabling saving restored an abandoned lineup")
	}
	nominate()
	if read().Manifest.Revision <= m.Revision {
		t.Fatal("re-enable must supersede the withdrawn authority")
	}
	// Page an actual signed rotation through the player client. Each ID
	// references the same source, so only one stored file is needed.
	exec(`WITH added AS (
		INSERT INTO assets(id,name) SELECT gen_random_uuid(),'Clip' FROM generate_series(1,513) RETURNING id
	), bound AS (
		INSERT INTO asset_artifacts(asset_id,artifact_digest,role) SELECT id,$1,'original' FROM added RETURNING asset_id
	) INSERT INTO media(id,asset_id,title,created_by,updated_by)
		SELECT asset_id,asset_id,'Paged',$2,$2 FROM bound`, digest, actor)
	if err := db.QueryRow(`SELECT json_build_object('deploymentId',$1::text,'assets',
		json_agg(json_build_object('id',id,'priority',0,'streaming',true,'sha256',$2::text) ORDER BY id))::text
		FROM media WHERE title='Paged'`, deployment, digest).Scan(&input); err != nil {
		t.Fatal(err)
	}
	nominate()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaf := &x509.Certificate{DNSNames: []string{protocol.NodeSANPrefix + node}, SerialNumber: big.NewInt(42)}
		r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf}}}
		r.RemoteAddr = "198.51.100.7:9000"
		h.ServeHTTP(w, r)
	}))
	defer server.Close()
	consumer, err := client.New(client.Config{BaseURL: server.URL + "/api/v1", ServerCAPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})})
	if err != nil {
		t.Fatal(err)
	}
	defer consumer.CloseIdleConnections()
	all, date, err := consumer.GetAppAssets(t.Context())
	if err != nil || all == nil || len(all.Manifest.Assets) != 513 || !all.Manifest.Assets[512].Streaming ||
		appassets.Verify(*all, config.PublisherKeyID, publisher.Public().(ed25519.PublicKey), date) != nil {
		t.Fatalf("incomplete or unauthenticated rotation: %v", err)
	}
	if same, _, err := consumer.GetAppAssets(t.Context()); err != nil || same != all {
		t.Fatalf("conditional poll changed signed authority: %v", err)
	}
	do("DELETE", grants+"/"+grant.ID, "", "operator", 204)
	if revoked, _, err := consumer.GetAppAssets(t.Context()); err != nil || revoked != nil {
		t.Fatal("conditional poll retained revoked authority", err)
	}
	withdrawn()
	do("POST", nominations, input, "service", 401)
}
