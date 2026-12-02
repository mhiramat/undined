package api

import (
	"encoding/hex"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBootstrapStore_IssueConsumeAndReplay(t *testing.T) {
	store := NewBootstrapStore()
	cur := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return cur }

	tok, err := store.Issue(DefaultBootstrapTTL)
	if err != nil {
		t.Fatalf("Issue failed: %v", err)
	}
	if len(tok) != 64 {
		t.Fatalf("token length = %d, want 64", len(tok))
	}
	if _, err := hex.DecodeString(tok); err != nil {
		t.Fatalf("token is not valid hex: %v", err)
	}

	if !store.Consume(tok) {
		t.Fatal("first Consume(valid) = false, want true")
	}
	if store.Consume(tok) {
		t.Fatal("second Consume(replayed) = true, want false")
	}
}

func TestBootstrapStore_ExpirationAndInvalidInputs(t *testing.T) {
	store := NewBootstrapStore()
	cur := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	store.now = func() time.Time { return cur }

	// Non-positive TTL falls back to DefaultBootstrapTTL.
	tokValidAtBoundary, err := store.Issue(0)
	if err != nil {
		t.Fatalf("Issue(0) failed: %v", err)
	}
	cur = cur.Add(DefaultBootstrapTTL)
	if !store.Consume(tokValidAtBoundary) {
		t.Fatal("Consume at exact TTL boundary = false, want true")
	}

	tokExpired, err := store.Issue(5 * time.Second)
	if err != nil {
		t.Fatalf("Issue(5s) failed: %v", err)
	}
	tokStalePrune, err := store.Issue(5 * time.Second)
	if err != nil {
		t.Fatalf("Issue(5s) for prune failed: %v", err)
	}

	cur = cur.Add(6 * time.Second)
	if store.Consume(tokExpired) {
		t.Fatal("Consume(expired) = true, want false")
	}

	// Issuing a new token prunes expired stale tokens still in the map.
	tokFresh, err := store.Issue(DefaultBootstrapTTL)
	if err != nil {
		t.Fatalf("Issue(fresh) failed: %v", err)
	}
	store.mu.Lock()
	_, stalePresent := store.tokens[tokStalePrune]
	store.mu.Unlock()
	if stalePresent {
		t.Fatal("expected expired token to be pruned during Issue")
	}
	if !store.Consume(tokFresh) {
		t.Fatal("Consume(fresh) = false, want true")
	}

	if store.Consume("") {
		t.Fatal("Consume(\"\") = true, want false")
	}
	if store.Consume("nonexistent-token") {
		t.Fatal("Consume(unknown) = true, want false")
	}

	var nilStore *BootstrapStore
	if _, err := nilStore.Issue(DefaultBootstrapTTL); err == nil {
		t.Fatal("nil BootstrapStore Issue error = nil, want error")
	}
	if nilStore.Consume(tokFresh) {
		t.Fatal("nil BootstrapStore Consume = true, want false")
	}

	var zeroStore BootstrapStore
	zeroTok, err := zeroStore.Issue(DefaultBootstrapTTL)
	if err != nil {
		t.Fatalf("zero-value BootstrapStore Issue failed: %v", err)
	}
	if !zeroStore.Consume(zeroTok) {
		t.Fatal("zero-value BootstrapStore Consume = false, want true")
	}
}

func TestBootstrapStore_ConcurrentRace(t *testing.T) {
	store := NewBootstrapStore()
	tok, err := store.Issue(DefaultBootstrapTTL)
	if err != nil {
		t.Fatalf("Issue failed: %v", err)
	}

	const workers = 50
	var successes atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			if store.Consume(tok) {
				successes.Add(1)
			}
			// Concurrent Issue/Consume on separate tokens to exercise lock safety.
			if other, issueErr := store.Issue(time.Minute); issueErr == nil {
				if !store.Consume(other) {
					t.Errorf("Consume(other) = false, want true")
				}
			}
		}(i)
	}

	close(start)
	wg.Wait()

	if got := successes.Load(); got != 1 {
		t.Fatalf("concurrent Consume successes = %d, want 1", got)
	}
}
