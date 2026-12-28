package protocol

// CachePolicy is the effective policy, not the sparse operator override.
// The rate limit applies to background reads only. Zero is unlimited.
type CachePolicy struct {
	Enabled               bool   `json:"enabled"`
	MaxBytes              int64  `json:"maxBytes"`
	MinFreeBytes          int64  `json:"minFreeBytes"`
	BackgroundBytesPerSec int64  `json:"backgroundBytesPerSec"`
	ClearID               string `json:"clearId,omitempty"`
}

func DefaultCachePolicy() CachePolicy {
	return CachePolicy{Enabled: true, MaxBytes: 8 << 30, MinFreeBytes: 2 << 30, BackgroundBytesPerSec: 250_000}
}

const MaxCacheEntries = 4096

type CacheEntry struct {
	Digest string `json:"digest"`
	Bytes  int64  `json:"bytes"`
	State  string `json:"state"` // ready, partial, pinned
}

type CacheReport struct {
	UsedBytes      int64        `json:"usedBytes"`
	ReservedBytes  int64        `json:"reservedBytes"`
	FreeBytes      int64        `json:"freeBytes"`
	BudgetBytes    int64        `json:"budgetBytes,omitempty"` // Unknown until the player learns its first policy.
	BytesFetched   int64        `json:"bytesFetched"`
	BytesServed    int64        `json:"bytesServed"`
	Files          []CacheEntry `json:"files"`
	Truncated      bool         `json:"truncated"`
	LastError      string       `json:"lastError,omitempty"`
	ClearedID      string       `json:"clearedId,omitempty"`
	ReclaimedBytes int64        `json:"reclaimedBytes"`
	ProtectedBytes int64        `json:"protectedBytes"`
	// DiskUnknown means free space could not be measured, so FreeBytes says nothing.
	DiskUnknown bool `json:"diskUnknown,omitempty"`
}
