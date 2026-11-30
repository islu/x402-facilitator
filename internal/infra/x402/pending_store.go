package x402

import (
	"context"
	"sync"
	"time"

	x402sdk "github.com/x402-foundation/x402/go/v2"
)

// pendingRetention is how long a broadcast-but-unconfirmed settlement stays
// reconcilable. A retry within it waits on the original transaction; a retry
// after it is verified afresh, which for a payment that landed in the meantime
// answers "authorization already used" — a charged payer told they did not
// pay. The SDK's default store keeps entries for five minutes, shorter than a
// resource server's retry policy can be; an hour covers any sane one. Entries
// exist only while a settlement is pending, so the map stays small.
const pendingRetention = time.Hour

// pendingStore is the PendingSettlementStore the payment schemes share: the
// SDK's in-memory store with a retention this service chooses.
//
// ponytail: in-process memory, like the app's settlement log. A retry routed to
// another replica, or arriving after a restart, is verified afresh. Back it
// with the durable shared store planned for the settlement ledger when running
// more than one replica.
type pendingStore struct {
	mu      sync.Mutex
	entries map[string]pendingEntry
	now     func() time.Time
}

type pendingEntry struct {
	txHash   string
	storedAt time.Time
}

var _ x402sdk.PendingSettlementStore = (*pendingStore)(nil)

func newPendingStore() *pendingStore {
	return &pendingStore{entries: map[string]pendingEntry{}, now: time.Now}
}

// Get returns the broadcast hash stored for key, if it has not expired.
func (s *pendingStore) Get(_ context.Context, key string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.pruneLocked()
	entry, ok := s.entries[key]
	return entry.txHash, ok, nil
}

// Set records that key's payment broadcast txHash, unconfirmed.
func (s *pendingStore) Set(_ context.Context, key, txHash string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.entries[key] = pendingEntry{txHash: txHash, storedAt: s.now()}
	return nil
}

// Delete forgets key, once its transaction is confirmed or terminally failed.
func (s *pendingStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.entries, key)
	return nil
}

// forgetTransaction drops every entry waiting on txHash, for a transaction
// known to have failed for good.
func (s *pendingStore) forgetTransaction(txHash string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for key, entry := range s.entries {
		if entry.txHash == txHash {
			delete(s.entries, key)
		}
	}
}

func (s *pendingStore) pruneLocked() {
	cutoff := s.now().Add(-pendingRetention)
	for key, entry := range s.entries {
		if entry.storedAt.Before(cutoff) {
			delete(s.entries, key)
		}
	}
}
