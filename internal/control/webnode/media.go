package webnode

import (
	"net/http"
	"strings"
	"time"
)

const (
	mediaPrefix = "cm1."
	mediaTTL    = 2 * time.Hour
)

// Only an enrollment bearer may mint a URL grant. Presenting the same grant
// can recover its remaining lifetime, never extend its original deadline.
func (s *Service) mediaToken(w http.ResponseWriter, r *http.Request) {
	credential, err := s.Authenticate(r.Context(), bearer(r))
	if err != nil {
		writeError(w, err)
		return
	}
	var body struct {
		Token string `json:"token"`
	}
	if err := decodeOptionalJSON(w, r, &body); err != nil {
		writeError(w, err)
		return
	}
	var previous []byte
	if strings.HasPrefix(body.Token, mediaPrefix) {
		previous = Hash(body.Token)
	}
	fresh, err := randomToken()
	if err != nil {
		writeError(w, err)
		return
	}
	token := mediaPrefix + fresh
	reused, expires, err := s.Repository.LeaseBrowserMedia(r.Context(), credential.ID, previous, Hash(token), s.now, mediaTTL)
	if err != nil {
		writeError(w, err)
		return
	}
	if reused {
		token = body.Token
	}
	remaining := int(expires.Sub(s.now()) / time.Second)
	if remaining < 1 {
		writeError(w, ErrUnauthorized)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Token            string `json:"token"`
		ExpiresInSeconds int    `json:"expiresInSeconds"`
	}{token, remaining})
}

// AdmitArtifact is mounted only on the artifact GET/HEAD route. Resolve the
// credential and digest together; no URL token can become a general identity.
func (s *Service) AdmitArtifact(r *http.Request, digest string) (bool, error) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false, ErrUnauthorized
	}
	token := bearer(r)
	grants, query := r.URL.Query()["access_token"]
	if query {
		if len(grants) != 1 || !strings.HasPrefix(grants[0], mediaPrefix) || r.Header.Get("Authorization") != "" {
			return false, ErrUnauthorized
		}
		token = grants[0]
	} else if token == "" || strings.HasPrefix(token, mediaPrefix) {
		return false, ErrUnauthorized
	}
	return s.Repository.AuthorizeBrowserArtifact(r.Context(), Hash(token), query, digest, s.now())
}
