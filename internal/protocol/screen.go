package protocol

import canonical "github.com/selfdrivingjazz/cuelight/internal/release"

// Placement is one temporary zone replacement on a composition screen.
// CreatedAt and ExpiresAt are absolute RFC 3339 UTC times; nodes expire a
// placement locally at ExpiresAt even while offline. Media content carries
// the resolved artifactDigest and mediaType fetched through the normal
// player artifact API.
type Placement struct {
	ID           string                       `json:"id"`
	NodeID       string                       `json:"nodeId"`
	AssignmentID string                       `json:"assignmentId"`
	ZoneID       string                       `json:"zoneId"`
	Content      canonical.CompositionContent `json:"content"`
	CreatedBy    string                       `json:"createdBy"`
	CreatedAt    string                       `json:"createdAt"`
	ExpiresAt    string                       `json:"expiresAt"`
}

// PlacementSnapshot is the complete set of unexpired placements bound to a
// node's current assignment. Revision is a node-local monotonic decimal
// counter, independent of assignment generations; ServerTime lets clients
// correct for clock skew before scheduling local expiry. AssignmentID is
// empty, and Placements empty, when the node has no assignment.
type PlacementSnapshot struct {
	Revision     string      `json:"revision"`
	AssignmentID string      `json:"assignmentId"`
	ServerTime   string      `json:"serverTime"`
	Placements   []Placement `json:"placements"`
}
