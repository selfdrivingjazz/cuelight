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

// A page renews its lease using the node bearer, never just the URL token.
// An expired lease is replaced, not resurrected. The raw token lives only in
// the page, not in the browser's persisted enrollment record.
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
	now := s.now()
	reused, err := s.Repository.LeaseBrowserMedia(r.Context(), credential.ID, previous, Hash(token), now, now.Add(mediaTTL))
	if err != nil {
		writeError(w, err)
		return
	}
	if reused {
		token = body.Token
	}
	writeJSON(w, http.StatusOK, struct {
		Token            string `json:"token"`
		ExpiresInSeconds int    `json:"expiresInSeconds"`
	}{token, int(mediaTTL / time.Second)})
}

func isArtifactRead(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	path, ok := strings.CutPrefix(r.URL.Path, "/player/artifacts/")
	digest, content := strings.CutSuffix(path, "/content")
	return ok && content && digest != "" && !strings.Contains(digest, "/")
}
