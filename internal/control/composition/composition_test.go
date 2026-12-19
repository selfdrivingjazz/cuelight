package composition

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/selfdrivingjazz/cuelight/internal/control/app"
	"github.com/selfdrivingjazz/cuelight/internal/control/remote"
)

type remotePolicies struct{}

func (remotePolicies) CurrentRemotePolicy(context.Context, string) (remote.Policy, int64, error) {
	return remote.Policy{Enabled: true, ShowQR: true}, 1, nil
}

func (p remotePolicies) RemotePolicy(ctx context.Context, nodeID string, since int64) (remote.Policy, int64, error) {
	return p.CurrentRemotePolicy(ctx, nodeID)
}

func TestPhoneLinkOrigins(t *testing.T) {
	for override, want := range map[string]string{
		"":                            "https://control.example",
		"https://phone.example:8486/": "https://phone.example:8486",
		"http://phone.example:8443":   "http://phone.example:8443",
	} {
		config := app.Config{PublicURL: "https://control.example", RemotePublicURL: override}
		if override == "http://phone.example:8443" {
			if _, err := newRemoteService(config, remotePolicies{}).Create(t.Context(), "screen", 1); err == nil {
				t.Fatal("issued an HTTP phone link without opt-in")
			}
			config.RemoteAllowHTTP = true
		}
		service := newRemoteService(config, remotePolicies{})
		check := func(link remote.SessionCreated, err error) {
			t.Helper()
			if err != nil || link.RemoteURL != want+"/remote/"+link.ID+"#token="+link.Token {
				t.Fatalf("wrong phone link for override %q, err = %v", override, err)
			}
		}
		check(service.Create(t.Context(), "screen", 1))
		check(service.AppSession(t.Context(), "screen"))
		check(service.Link(t.Context(), "screen"))
	}
}

func TestPKIRouteHandlerClaimsProvisioningPaths(t *testing.T) {
	handler := newPKIHandler(nil, 1024)
	for _, path := range []string{"/player/enroll", "/player/recover", "/player/credentials:rotate", "/player/credentials/rotate"} {
		t.Run(path, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, path, nil))
			if recorder.Code == http.StatusNotFound {
				t.Fatalf("provisioning route %s was not claimed", path)
			}
			if recorder.Code != http.StatusInternalServerError {
				t.Fatalf("status = %d, want configured-dependency failure", recorder.Code)
			}
		})
	}
}
