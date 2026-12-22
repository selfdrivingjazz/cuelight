package composition

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/selfdrivingjazz/cuelight/internal/control/assignment"
	"github.com/selfdrivingjazz/cuelight/internal/control/auth"
	"github.com/selfdrivingjazz/cuelight/internal/control/media"
	"github.com/selfdrivingjazz/cuelight/internal/control/operatorapi"
	"github.com/selfdrivingjazz/cuelight/internal/control/pki"
	"github.com/selfdrivingjazz/cuelight/internal/control/release"
	"github.com/selfdrivingjazz/cuelight/internal/control/testdb"
)

func TestDashboardPlayback(t *testing.T) {
	ctx := t.Context()
	repo, db := testdb.New(t)
	actor, node := randomID(), randomID()
	if err := repo.EnsureActor(ctx, actor, "Ana"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO nodes(id,name,credential_state,event_epoch) VALUES($1,'left-3','active',$1)`, node); err != nil {
		t.Fatal(err)
	}
	tokens := auth.NewService(repo, pki.SystemClock(), rand.Reader)
	token := func(scopes ...string) string {
		v, err := tokens.Create(ctx, actor, scopes)
		if err != nil {
			t.Fatal(err)
		}
		return v.Secret
	}
	read, write, library, admin := token("assignment_read"), token("assignment_write"), token("media_read"), token("security_admin")
	editor, err := tokens.CreateEditor(ctx, actor)
	if err != nil {
		t.Fatal(err)
	}
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := release.NewEd25519Signer("test", key)
	if err != nil {
		t.Fatal(err)
	}
	svc := assignment.Service{Assignments: repo, Releases: release.TargetPublisher{Catalog: repo, Releases: repo, Signer: signer, MinimumProtocolVersion: "1.0"}}
	add := func(title string, app bool) string {
		v, _, err := repo.CreateWebMedia(ctx, media.Mutation{ActorID: actor}, media.Media{ID: randomID(), Title: title, URL: "https://www.example.org/" + title + "?secret=private", AppAccess: app})
		if err != nil {
			t.Fatal(err)
		}
		return v.ID
	}
	guide, item := add("Guide", true), add("Poster", false)
	assign := func(id string) {
		if _, err := svc.AssignTarget(ctx, assignment.Mutation{ActorID: actor, IdempotencyKey: randomID()}, node, assignment.Target{MediaID: id}); err != nil {
			t.Fatal(err)
		}
	}
	assign(guide)
	mux := http.NewServeMux()
	mountPlayback(mux, repo, operatorapi.Dependencies{Auth: tokens, Assigner: svc})
	request := func(token, method, path, body string, status int) string {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != status || strings.Contains(w.Body.String(), "private") {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	path := "/nodes/" + node
	play := path + "/override"
	now := path + "/now-playing"
	body := `{"mediaId":"` + item + `","expectedGeneration":1,"expectedChoiceRevision":1}`
	request(read, "PUT", play, body, 403)
	request(library, "GET", now, "", 403)
	request(write, "GET", "/imports", "", 403)
	request(editor.Secret, "PUT", play, body, 401)
	if !strings.Contains(request(library, "GET", "/imports", "", 200), "Poster") {
		t.Fatal("missing poster")
	}
	request(write, "PUT", play, body, 204)
	request(write, "PUT", play, body, 409)
	var response struct {
		Generation int
		Base       struct{ Title string }
		Override   struct{ RequestedBy, Title, ReturnPolicy string }
	}
	if err := json.Unmarshal([]byte(request(read, "GET", now, "", 200)), &response); err != nil || response.Generation != 2 || response.Base.Title != "Guide" || response.Override.Title != "Poster" || response.Override.RequestedBy != "Ana" || response.Override.ReturnPolicy != "until_cleared" {
		t.Fatal(response, err)
	}
	request(write, "DELETE", play+"?expectedGeneration=1&expectedChoiceRevision=1", "", 409)
	request(write, "DELETE", play+"?expectedGeneration=2&expectedChoiceRevision=1", "", 409)
	request(write, "DELETE", play+"?expectedGeneration=2&expectedChoiceRevision=2", "", 204)
	assign(item)
	adopt := `{"baseMediaId":"` + guide + `","expectedGeneration":4,"expectedChoiceRevision":4}`
	request(admin, "POST", play+"/adopt", `{"baseMediaId":"`+guide+`","expectedGeneration":4,"expectedChoiceRevision":3}`, 409)
	request(write, "POST", play+"/adopt", adopt, 403)
	request(admin, "POST", play+"/adopt", adopt, 204)
	request(write, "DELETE", play+"?expectedGeneration=4&expectedChoiceRevision=4", "", 204)
	current, ok, err := repo.CurrentAssignment(ctx, node)
	if err != nil || !ok || current.MediaID != guide || current.DesiredGeneration != 5 {
		t.Fatal(current, err)
	}
}
