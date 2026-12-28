package appaccess

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/selfdrivingjazz/cuelight/internal/appassets"
	"github.com/selfdrivingjazz/cuelight/internal/control/auth"
	"github.com/selfdrivingjazz/cuelight/internal/release"
)

type AssetScope struct {
	AppMediaID   string   `json:"appMediaId"`
	AppOrigin    string   `json:"appOrigin"`
	DeploymentID string   `json:"deploymentId"`
	MediaIDs     []string `json:"mediaIds"`
	ReadyFiles   bool     `json:"readyFiles,omitempty"`
}

type AssetGrant struct {
	ID string `json:"id"`
	AssetScope
}

type Nomination struct {
	Managed      bool   `json:"-"`
	DeploymentID string `json:"deploymentId"`
	Assets       []struct {
		ID        string `json:"id"`
		Priority  *int   `json:"priority"`
		Streaming bool   `json:"streaming,omitempty"`
		SHA256    string `json:"sha256,omitempty"`
	} `json:"assets"`
}

var (
	assetID             = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	ErrAssetGrantExists = errors.New("revoke the existing grant for this app first")
)

type AssetRepository interface {
	CreateAssetGrant(context.Context, string, AssetScope, []byte) (string, error)
	AssetGrants(context.Context) ([]AssetGrant, error)
	RevokeAssetGrant(context.Context, string, string) error
	NominateAssets(context.Context, []byte, []byte, Nomination) error
	CurrentAssets(context.Context, string, string) (*appassets.Envelope, error)
}

type AssetHandler struct {
	Repository AssetRepository
	Native     Identity
}

func decodeAssets(w http.ResponseWriter, r *http.Request, dst any, limit int64) bool {
	w.Header().Set("Cache-Control", "no-store")
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	dec.DisallowUnknownFields()
	err := dec.Decode(dst)
	if err == nil {
		err = dec.Decode(new(any))
		if err == io.EOF {
			return true
		}
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeProblem(w, http.StatusRequestEntityTooLarge, tooLarge)
	} else {
		writeError(w, ErrInvalid)
	}
	return false
}

func (h AssetHandler) Create(w http.ResponseWriter, r *http.Request) {
	var scope AssetScope
	if !decodeAssets(w, r, &scope, appassets.MaxEnvelopeBytes) {
		return
	}
	if !assetID.MatchString(scope.AppMediaID) || !assetID.MatchString(scope.DeploymentID) || (scope.ReadyFiles && scope.MediaIDs != nil) || (!scope.ReadyFiles && len(scope.MediaIDs) == 0) || len(scope.MediaIDs) > 1024 {
		writeError(w, ErrInvalid)
		return
	}
	seen := make(map[string]bool, len(scope.MediaIDs))
	for _, id := range scope.MediaIDs {
		if seen[id] || !assetID.MatchString(id) {
			writeError(w, ErrInvalid)
			return
		}
		seen[id] = true
	}
	actor, _ := auth.ActorFromContext(r.Context())
	token, err := newToken(rand.Reader)
	if err != nil {
		writeError(w, err)
		return
	}
	id, err := h.Repository.CreateAssetGrant(r.Context(), actor.ID, scope, hashToken(token))
	if errors.Is(err, ErrAssetGrantExists) {
		writeProblem(w, http.StatusConflict, err)
		return
	}
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"id": id, "token": token, "deploymentId": scope.DeploymentID})
}

func (h AssetHandler) List(w http.ResponseWriter, r *http.Request) {
	items, err := h.Repository.AssetGrants(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h AssetHandler) Revoke(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("grantId")
	if !assetID.MatchString(id) {
		writeError(w, ErrInvalid)
		return
	}
	actor, _ := auth.ActorFromContext(r.Context())
	if err := h.Repository.RevokeAssetGrant(r.Context(), actor.ID, id); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h AssetHandler) Nominate(w http.ResponseWriter, r *http.Request) {
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	app := r.Header.Get("X-Cuelight-App-Token")
	if !strings.EqualFold(scheme, "Bearer") || token == "" || app == "" {
		writeError(w, ErrUnauthorized)
		return
	}
	input := Nomination{Managed: r.Header.Get("X-Cuelight-Managed-Cache") == "2"}
	limit, count := int64(appassets.MaxEnvelopeBytes), appassets.MaxAssets
	if input.Managed {
		limit, count = appassets.MaxManagedBytes, appassets.MaxManagedAssets
	}
	if !decodeAssets(w, r, &input, limit) {
		return
	}
	if !assetID.MatchString(input.DeploymentID) || input.Assets == nil || len(input.Assets) > count {
		writeError(w, ErrInvalid)
		return
	}
	seen := make(map[string]bool, len(input.Assets))
	for _, a := range input.Assets {
		if !assetID.MatchString(a.ID) || seen[a.ID] || a.Priority == nil || *a.Priority < 0 || *a.Priority >= count ||
			(a.Streaming && !input.Managed) || (a.SHA256 != "" && release.ValidateDigest(a.SHA256) != nil) {
			writeError(w, ErrInvalid)
			return
		}
		seen[a.ID] = true
	}
	if err := h.Repository.NominateAssets(r.Context(), hashToken(token), hashToken(app), input); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h AssetHandler) current(r *http.Request) (*appassets.Envelope, error) {
	node, err := h.Native(r)
	if err != nil {
		return nil, ErrUnauthorized
	}
	return h.Repository.CurrentAssets(r.Context(), node, r.TLS.PeerCertificates[0].SerialNumber.String())
}

func (h AssetHandler) Poll(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	e, err := h.current(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if e == nil || (e.Manifest.V == 2 && r.Header.Get("X-Cuelight-Managed-Cache") != "2") {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// Recheck the live grant on *every* page and conditional poll. Pages
	// share a single signature, verified only after atomic reassembly.
	tag := `"` + e.Signature + `"`
	w.Header().Set("ETag", tag)
	if r.Header.Get("If-None-Match") == tag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if e.Manifest.V == 1 {
		writeJSON(w, http.StatusOK, e)
		return
	}
	first := 0
	if offset := r.Header.Get("X-Cuelight-Offset"); offset != "" {
		if r.Header.Get("If-Match") != tag {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		first, err = strconv.Atoi(offset)
		if err != nil || first <= 0 || first%appassets.PageAssets != 0 || first >= len(e.Manifest.Assets) {
			writeError(w, ErrInvalid)
			return
		}
	}
	page := *e
	last := min(first+appassets.PageAssets, len(e.Manifest.Assets))
	page.Manifest.Assets = e.Manifest.Assets[first:last]
	if last < len(e.Manifest.Assets) {
		w.Header().Set("X-Cuelight-Next", strconv.Itoa(last))
	}
	writeJSON(w, http.StatusOK, page)
}

// Authorize is the native-only fallback when the signed release and live
// placements do not already authorize the digest. Never grant by CAS presence.
func (h AssetHandler) Authorize(r *http.Request, digest string) (bool, error) {
	e, err := h.current(r)
	if err != nil || e == nil {
		return false, err
	}
	return slices.ContainsFunc(e.Manifest.Assets, func(a appassets.Asset) bool { return a.SHA256 == digest }), nil
}
