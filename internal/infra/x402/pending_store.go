package x402

import (
	"context"

	x402sdk "github.com/x402-foundation/x402/go/v2"

	"github.com/islu/x402-facilitator/internal/domain/payment"
)

// pendingStore presents the settlement ledger's pending broadcasts as the
// SDK's PendingSettlementStore, so a scheme's retry of a pending settlement
// waits on the transaction already broadcast — and keeps it for as long as the
// ledger does, not the SDK default's five minutes.
type pendingStore struct {
	ledger payment.Ledger
}

var _ x402sdk.PendingSettlementStore = pendingStore{}

func (s pendingStore) Get(ctx context.Context, key string) (string, bool, error) {
	return s.ledger.Pending(ctx, key)
}

func (s pendingStore) Set(ctx context.Context, key, txHash string) error {
	return s.ledger.RecordPending(ctx, key, txHash)
}

func (s pendingStore) Delete(ctx context.Context, key string) error {
	return s.ledger.ForgetPending(ctx, key)
}
