package ledger

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/islu/x402-facilitator/internal/domain/payment"
)

func newClockedMemory() (*Memory, *time.Time) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	m := NewMemory()
	m.now = func() time.Time { return now }
	return m, &now
}

func Test_Memory_Outcome(t *testing.T) {
	ctx := context.Background()
	m, now := newClockedMemory()
	settled := payment.Outcome{Result: payment.SettleResult{Success: true, Transaction: "0xdead"}}
	require.NoError(t, m.RecordOutcome(ctx, "key", settled))

	got, ok, err := m.Outcome(ctx, "key")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, settled, got)
	require.NoError(t, got.Err())

	*now = now.Add(OutcomeRetention + time.Second)
	_, ok, _ = m.Outcome(ctx, "key")
	assert.False(t, ok, "an outcome past retention is forgotten")
}

// A reconcilable failure marks a retry that skips the rate limit; it must last
// as long as the pending broadcast, or a late retry is refused with no hash.
func Test_Memory_ReconcilableOutcomeLastsAsLongAsPending(t *testing.T) {
	ctx := context.Background()
	m, now := newClockedMemory()
	failed := payment.NewSettlementError("settlement_pending", "", "0xpayer", "eip155:1", "0xdead")
	failed.Reconcilable = true
	require.NoError(t, m.RecordOutcome(ctx, "key", payment.Outcome{Failure: failed}))

	*now = now.Add(30 * time.Minute)
	_, ok, _ := m.Outcome(ctx, "key")
	assert.True(t, ok, "kept past OutcomeRetention")

	*now = now.Add(PendingRetention)
	_, ok, _ = m.Outcome(ctx, "key")
	assert.False(t, ok, "expires with the pending record")
}

func Test_Memory_Pending(t *testing.T) {
	ctx := context.Background()
	m, now := newClockedMemory()
	require.NoError(t, m.RecordPending(ctx, "sig", "0xdead"))

	// Past the outcome log and the SDK's five-minute default, a retry must
	// still find the broadcast to wait on.
	*now = now.Add(30 * time.Minute)
	hash, ok, err := m.Pending(ctx, "sig")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, "0xdead", hash)

	*now = now.Add(PendingRetention)
	_, ok, _ = m.Pending(ctx, "sig")
	assert.False(t, ok, "a pending broadcast past retention expires")

	require.NoError(t, m.RecordPending(ctx, "sig", "0xbeef"))
	require.NoError(t, m.ForgetPending(ctx, "sig"))
	_, ok, _ = m.Pending(ctx, "sig")
	assert.False(t, ok, "a confirmed settlement is forgotten")

	require.NoError(t, m.RecordPending(ctx, "a", "0xfail"))
	require.NoError(t, m.RecordPending(ctx, "b", "0xfail"))
	require.NoError(t, m.ForgetPendingTransaction(ctx, "0xfail"))
	for _, key := range []string{"a", "b"} {
		_, ok, _ = m.Pending(ctx, key)
		assert.False(t, ok, "every record of a failed transaction is dropped")
	}
}

// Retention keeps the pending record past the outcome it may outlive.
func Test_Retention(t *testing.T) {
	assert.Greater(t, PendingRetention, OutcomeRetention)
}
