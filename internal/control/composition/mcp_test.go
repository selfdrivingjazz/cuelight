package composition

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/auth"
	"github.com/selfdrivingjazz/cuelight/internal/control/mcpapi"
	"github.com/selfdrivingjazz/cuelight/internal/control/media"
	"github.com/selfdrivingjazz/cuelight/internal/control/operatorapi"
	"github.com/selfdrivingjazz/cuelight/internal/control/pki"
	"github.com/selfdrivingjazz/cuelight/internal/control/store"
	"github.com/selfdrivingjazz/cuelight/internal/control/testdb"
	"github.com/selfdrivingjazz/cuelight/internal/media/localcas"
)

func TestMCPRetryUploadAfterAuditRollback(t *testing.T) {
	ctx := t.Context()
	repo, db := testdb.New(t)
	actor := randomID()
	if err := repo.EnsureActor(ctx, actor, "uploader"); err != nil {
		t.Fatal(err)
	}
	authn := auth.NewService(repo, pki.SystemClock(), rand.Reader)
	token, err := authn.Create(ctx, actor, []string{"media_read", "media_write"})
	if err != nil {
		t.Fatal(err)
	}
	tmp, err := newTemporaryStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cas, err := localcas.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc, err := media.NewService(repo, tmp, cas, contentProbe{}, randomID, media.Limits{MaxUploadBytes: 4096, MaxChunkBytes: 4096, MaxNameBytes: 120, MaxMediaTypeBytes: 120})
	if err != nil {
		t.Fatal(err)
	}
	library, err := media.NewAuthoredService(store.NewOperatorAdapter(repo), randomID)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := mcpapi.New("test", "", repo, authn, mcpapi.Services{
		Operator: operatorapi.Dependencies{Auth: authn, Media: svc, Assets: repo},
		Media:    media.OperatorDependencies{Service: library, Content: media.NewLocalCASContent(cas), MaxJSONBytes: 1 << 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	type args = map[string]any
	call := func(name string, input args, wantError bool) args {
		t.Helper()
		data, err := json.Marshal(args{"jsonrpc": "2.0", "method": "tools/call", "id": 1, "params": args{"name": name, "arguments": input}})
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "https://control.example/mcp", bytes.NewReader(data))
		r.Header.Set("Authorization", "Bearer "+token.Secret)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		r.Header.Set("MCP-Protocol-Version", "2025-11-25")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		var reply struct {
			Result struct {
				IsError bool
				Content []struct{ Text string }
			}
		}
		if json.Unmarshal(w.Body.Bytes(), &reply) != nil || len(reply.Result.Content) != 1 || reply.Result.IsError != wantError {
			t.Fatalf("%s: %s", name, w.Body.String())
		}
		if wantError {
			return nil
		}
		var result args
		if err = json.Unmarshal([]byte(reply.Result.Content[0].Text), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	var data bytes.Buffer
	if err = png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	id := call("create_upload", args{"body": args{"name": "image.png", "length": data.Len(), "mediaType": "image/png"}, "idempotencyKey": randomID()}, false)["id"].(string)
	chunk := args{"uploadId": id, "uploadOffset": 0, "data": base64.StdEncoding.EncodeToString(data.Bytes())}
	for range 2 {
		if call("append_upload", chunk, false)["uploadOffset"] != float64(data.Len()) {
			t.Fatal("chunk retry changed offset")
		}
	}
	complete := args{"uploadId": id, "idempotencyKey": randomID()}
	if _, err = db.Exec(`ALTER TABLE audit_events ADD CONSTRAINT fail_success CHECK (action <> 'mcp.complete_upload' OR result->>'outcome' <> 'ok') NOT VALID`); err != nil {
		t.Fatal(err)
	}
	call("complete_upload", complete, true)
	if source, err := os.ReadFile(tmp.path(id)); err != nil || !bytes.Equal(source, data.Bytes()) {
		t.Fatalf("lost upload after rollback: %v", err)
	}
	if _, err = db.Exec(`ALTER TABLE audit_events DROP CONSTRAINT fail_success`); err != nil {
		t.Fatal(err)
	}
	asset := call("complete_upload", complete, false)
	if asset["id"] == nil || call("complete_upload", complete, false)["id"] != asset["id"] {
		t.Fatal("completion retry changed asset")
	}
	if _, err = os.Stat(tmp.path(id)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary file after commit: %v", err)
	}
	call("get_asset", args{"assetId": asset["id"]}, false)
	file := call("create_media", args{"idempotencyKey": randomID(), "body": args{
		"kind": "file", "title": "Poster", "assetId": asset["id"], "playback": args{"fit": "fit", "loop": true, "muted": true, "volume": 0, "orientation": 0},
	}}, false)
	head := call("head_media_content", args{"mediaId": file["id"]}, false)
	if head["length"] != float64(data.Len()) || head["data"] != nil || head["etag"] == nil {
		t.Fatalf("unexpected HEAD: %v", head)
	}
	digest := file["artifact"].(args)["digest"]
	call("head_media_content", args{"mediaId": file["id"], "v": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, true)
	part := call("get_media_content", args{"mediaId": file["id"], "v": digest, "range": "bytes=2-7", "ifRange": head["etag"]}, false)
	if part["data"] != base64.StdEncoding.EncodeToString(data.Bytes()[2:8]) || part["length"] != float64(6) || part["etag"] != head["etag"] {
		t.Fatalf("wrong range: %v", part)
	}
	for _, value := range []string{"bytes=0-524288", "bytes=0-", "bytes=2-1", "bytes=0-5,7-8"} {
		call("get_media_content", args{"mediaId": file["id"], "range": value}, true)
	}
	call("get_media_content", args{"mediaId": file["id"], "range": "bytes=2-7", "ifRange": `"stale"`}, true)
	t.Run("adopted screenshots remain native", func(t *testing.T) {
		web := randomID()
		if _, err := db.Exec(`INSERT INTO media(id,kind,url,title,created_by,updated_by) VALUES($1,'web','https://example.com','Poster',$2,$2)`, web, actor); err != nil {
			t.Fatal(err)
		}
		captures := store.WebCaptureRepository{Store: repo, CAS: cas}
		now := time.Now()
		if err := captures.StoreWebThumbnail(ctx, web, data.Bytes(), "server", now); err != nil {
			t.Fatal(err)
		}
		if out := call("get_media_thumbnail", args{"mediaId": web}, false); out["data"] != chunk["data"] {
			t.Fatal("poster unavailable")
		}
		if err := captures.StoreWebThumbnail(ctx, web, data.Bytes(), "node", now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		call("get_media_thumbnail", args{"mediaId": web}, true)
		native := media.NewOperatorHandler(media.OperatorDependencies{Service: library, Content: media.NewLocalCASContent(cas)})
		r := httptest.NewRequestWithContext(auth.WithActor(ctx, auth.Actor{ID: actor}), "GET", "/media/"+web+"/thumbnail", nil)
		w := httptest.NewRecorder()
		native.ServeHTTP(w, r)
		if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), data.Bytes()) {
			t.Fatal("native thumbnail blocked", w.Code)
		}
	})
}
