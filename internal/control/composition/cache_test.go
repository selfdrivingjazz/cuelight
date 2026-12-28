package composition

import (
	"testing"
	"time"
)

func TestPrefetchLeaseExpiresWithoutEvictingActiveNode(t *testing.T) {
	var h cacheHandler
	start := time.Unix(100, 0)
	if !h.acquire("a", "first", start) || !h.acquire("b", "two", start) || h.acquire("c", "three", start) {
		t.Fatal("more than two optional downloads admitted")
	}
	if !h.acquire("a", "next", start.Add(20*time.Second)) || h.acquire("c", "three", start.Add(24*time.Second)) {
		t.Fatal("a new download displaced an active player")
	}
	h.release("a", "first")
	if !h.acquire("c", "three", start.Add(25*time.Second)) || h.acquire("b", "two", start.Add(26*time.Second)) {
		t.Fatal("a disconnect or late release affected the wrong slot")
	}
	h.release("a", "next")
	if !h.acquire("b", "two", start.Add(27*time.Second)) {
		t.Fatal("released slot still blocks new work")
	}
}
