package playerapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/selfdrivingjazz/cuelight/internal/control/assignment"
	"github.com/selfdrivingjazz/cuelight/internal/player/client"
	"github.com/selfdrivingjazz/cuelight/internal/protocol"
	canonical "github.com/selfdrivingjazz/cuelight/internal/release"
)

var (
	ErrUnauthorized       = errors.New("player identity is not authorized")
	ErrForbidden          = errors.New("player is not authorized for this resource")
	ErrNotFound           = errors.New("player resource not found")
	ErrInvalidRequest     = errors.New("invalid player request")
	ErrBodyTooLarge       = errors.New("player request body is too large")
	ErrBatchTooLarge      = errors.New("player event batch is too large")
	ErrWaitTooLong        = errors.New("assignment wait is too long")
	ErrEpochMismatch      = errors.New("event epoch does not match current epoch")
	ErrEventConflict      = errors.New("event conflicts with an existing event")
	ErrEventGap           = errors.New("event sequence has a gap")
	ErrRangeUnsatisfiable = errors.New("artifact range is unsatisfiable")
)

type Repository interface {
	PutCapabilities(context.Context, string, client.CapabilityReport) error
	CurrentAssignment(context.Context, string) (assignment.Assignment, bool, error)
	ScreenPreferences(context.Context, string) (protocol.ScreenPreferences, int64, error)
	// WaitForAssignment returns when content, software or screen preferences change.
	WaitForAssignment(ctx context.Context, nodeID string, generation, softwareGeneration, preferencesRevision int64, wait time.Duration) error
	AssignedRelease(context.Context, string, string) (assignment.Assignment, bool, error)
	AuthorizeArtifact(context.Context, string, string) (bool, error)
	RecordReport(context.Context, string, client.NodeReport) (bool, error)
	AppendEvents(context.Context, string, client.EventBatch) (client.EventAcknowledgement, error)
}

// ReleaseLoader loads an immutable release envelope after Repository has
// authorized the requesting node for that release.
type ReleaseLoader interface {
	LoadRelease(context.Context, string) (canonical.EnvelopeV1, error)
}

// SoftwareResolver supplies Assignment.software and the node's software
// generation, which changes whenever its target is set or cleared.
type SoftwareResolver interface {
	PlayerTarget(ctx context.Context, nodeID string) (*client.SoftwareTarget, int64, error)
}

type ArtifactStat struct {
	Digest string
	Size   int64
}

// CASReader is deliberately read-only. The control plane never accepts an
// artifact body from a player.
type CASReader interface {
	Stat(context.Context, string) (ArtifactStat, error)
	Open(context.Context, string) (io.ReadSeekCloser, error)
}

type Identity func(*http.Request) (string, error)

// PlacementFeed serves a node's placement long poll; placement.Service
// satisfies it. Feed returns at once for an empty after, otherwise once the
// revision differs from after or wait elapses.
type PlacementFeed interface {
	Feed(ctx context.Context, nodeID, after string, wait time.Duration) (protocol.PlacementSnapshot, error)
}

// RevocationChecker is used by the default identity resolver. A custom
// Identity may be supplied for tests or a server that already verified mTLS.
type RevocationChecker interface {
	Revoked(nodeID, serial string) bool
}

type Limits struct {
	MaxBodyBytes int64
	MaxEvents    int
	MaxWait      time.Duration
}

func (l Limits) normalized() Limits {
	if l.MaxBodyBytes <= 0 {
		l.MaxBodyBytes = 4 << 20
	}
	if l.MaxEvents <= 0 {
		l.MaxEvents = 100
	}
	if l.MaxWait <= 0 {
		l.MaxWait = 30 * time.Second
	}
	return l
}

type Service struct {
	Repository    Repository
	ReleaseLoader ReleaseLoader
	CASReader     CASReader
	// Software is optional; without it assignments never carry software.
	Software SoftwareResolver
	// Placements is optional; without it the placement feed is not found.
	Placements        PlacementFeed
	Identity          Identity
	RevocationChecker RevocationChecker
	Limits            Limits
	// BrowserArtifact checks both identity and closure atomically for hosted
	// players. Native players use mTLS and AuthorizeArtifact.
	BrowserArtifact func(*http.Request, string) (bool, error)
	// AppAsset grants additional native-only reads for a live app manifest.
	AppAsset func(*http.Request, string) (bool, error)
}

func (s *Service) configured() error {
	if s == nil || s.Repository == nil || s.ReleaseLoader == nil || s.CASReader == nil {
		return errors.New("player API is not configured")
	}
	return nil
}

type Problem struct {
	Type   string `json:"type"`
	Title  string `json:"title"`
	Status int    `json:"status"`
	Detail string `json:"detail,omitempty"`
}
