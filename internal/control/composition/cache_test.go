package composition

import (
	"testing"
	"time"
)

func TestPrefetchLeaseExpiresWithoutEvictingActiveNode(t *testing.T) {
	var h cacheHandler
	start := time.Unix(100, 0)
	if !h.acquire("a", start) || !h.acquire("b", start) || h.acquire("c", start) {
		t.Fatal("more than two optional downloads admitted")
	}
	if !h.acquire("a", start.Add(20*time.Second)) || h.acquire("c", start.Add(24*time.Second)) {
		t.Fatal("a new download displaced an active player")
	}
	if !h.acquire("c", start.Add(25*time.Second)) || h.acquire("b", start.Add(26*time.Second)) {
		t.Fatal("a disconnected player did not release exactly one slot")
	}
}
