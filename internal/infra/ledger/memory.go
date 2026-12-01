// Package ledger stores the settlement ledger: the outcomes replayed to
// retries and the pending broadcasts a retry waits on (domain payment.Ledger).
package ledger

import (
	"context"
	"sync"
	"time"

	"github.com/islu/x402-facilitator/internal/domain/payment"
)

// Retention, chosen together because they depend on each other.
const (
	// OutcomeRetention is how long an outcome is replayed. It only has to
	// outlast a resource server's retry loop. A reconcilable failure is kept
	// for PendingRetention instead: it marks a retry that skips admission
	// checks for as long as the broadcast it reconciles against is kept.
	OutcomeRetention = 10 * time.Minute
	// PendingRetention is how long a pending broadcast stays reconcilable. A
	// pending settlement is not an outcome, so a retry finds nothing in the
	// outcome log and relies on this record alone; after it expires the retry
	// is verified afresh, which for a payment that landed meanwhile answers
	// "authorization already used" — a charged payer told they did not pay.
	// The SDK's own store keeps five minutes; an hour covers any sane retry
	// policy. Records exist only while a settlement is pending, so the map
	// stays small.
	PendingRetention = time.Hour
)

// pruneEvery bounds how often a lookup sweeps expired records.
const pruneEvery = time.Minute

// Memory is the in-process Ledger.
//
// ponytail: process memory. A retry routed to another replica, or arriving
// after a restart, finds nothing: it is verified afresh, and the on-chain
// nonce still prevents a double charge. Replace Memory with a durable store
// shared by the replicas (this package, same interface) to deduplicate across
// them.
type Memory struct {
	mu        sync.Mutex
	outcomes  map[string]record[payment.Outcome]
	pending   map[string]record[string]
	lastPrune time.Time
	now       func() time.Time
}

type record[T any] struct {
	value  T
	stored time.Time
}

var _ payment.Ledger = (*Memory)(nil)

// NewMemory returns an empty in-process ledger.
func NewMemory() *Memory {
	return &Memory{
		outcomes: map[string]record[payment.Outcome]{},
		pending:  map[string]record[string]{},
		now:      time.Now,
	}
}

// Outcome returns the outcome recorded for key within OutcomeRetention.
func (m *Memory) Outcome(_ context.Context, key string) (payment.Outcome, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.pruneLocked()
	r, ok := m.outcomes[key]
	if !ok || m.now().Sub(r.stored) > outcomeRetention(r.value) {
		return payment.Outcome{}, false, nil
	}
	return r.value, true, nil
}

// RecordOutcome records how key's settlement ended.
func (m *Memory) RecordOutcome(_ context.Context, key string, outcome payment.Outcome) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.outcomes[key] = record[payment.Outcome]{value: outcome, stored: m.now()}
	return nil
}

// Pending returns the broadcast recorded for key within PendingRetention.
func (m *Memory) Pending(_ context.Context, key string) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.pruneLocked()
	r, ok := m.pending[key]
	if !ok || m.now().Sub(r.stored) > PendingRetention {
		return "", false, nil
	}
	return r.value, true, nil
}

// RecordPending records that key's payment broadcast txHash, unconfirmed.
func (m *Memory) RecordPending(_ context.Context, key, txHash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.pending[key] = record[string]{value: txHash, stored: m.now()}
	return nil
}

// ForgetPending drops key's pending broadcast.
func (m *Memory) ForgetPending(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	delete(m.pending, key)
	return nil
}

// ForgetPendingTransaction drops every pending record of txHash.
func (m *Memory) ForgetPendingTransaction(_ context.Context, txHash string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	for key, r := range m.pending {
		if r.value == txHash {
			delete(m.pending, key)
		}
	}
	return nil
}

// outcomeRetention is how long o is kept (see OutcomeRetention).
func outcomeRetention(o payment.Outcome) time.Duration {
	if o.Failure != nil && o.Failure.Reconcilable {
		return PendingRetention
	}
	return OutcomeRetention
}

// pruneLocked drops expired records, at most once per pruneEvery. Callers
// must hold m.mu.
func (m *Memory) pruneLocked() {
	now := m.now()
	if now.Sub(m.lastPrune) < pruneEvery {
		return
	}
	m.lastPrune = now
	for key, r := range m.outcomes {
		if now.Sub(r.stored) > outcomeRetention(r.value) {
			delete(m.outcomes, key)
		}
	}
	for key, r := range m.pending {
		if now.Sub(r.stored) > PendingRetention {
			delete(m.pending, key)
		}
	}
}
