package payment

import "context"

//go:generate go tool mockgen -destination=../../mocks/domain/ledger.go -package=mocks -source=ledger.go

// Ledger remembers settlements between attempts at the same payment, so a
// retry is answered from what already happened instead of broadcasting again.
// It keeps two kinds of record:
//
//   - An outcome: a settlement that ended for good — it settled, or it failed
//     after broadcasting a transaction. A retry gets the same answer, which
//     keeps a payer charged by the first attempt from being told the payment
//     failed ("nonce already used").
//   - A pending broadcast: a transaction sent but not confirmed in time,
//     keyed by the mechanism. A retry waits on that transaction instead of
//     sending another, which would revert and pay gas twice.
//
// How long each is kept is the implementation's choice, made for both
// together: a pending broadcast has to outlive a retry that may come after
// the outcome log has forgotten the attempt, and a reconcilable failure's
// outcome — which lets that retry past the rate limit — has to last as long
// as the pending broadcast.
type Ledger interface {
	// Outcome returns the recorded outcome for a settlement key.
	Outcome(ctx context.Context, key string) (Outcome, bool, error)
	// RecordOutcome records how the settlement under key ended.
	RecordOutcome(ctx context.Context, key string, outcome Outcome) error

	// Pending returns the transaction broadcast for a mechanism key and not yet
	// confirmed.
	Pending(ctx context.Context, key string) (txHash string, ok bool, err error)
	// RecordPending records that the payment under key broadcast txHash.
	RecordPending(ctx context.Context, key, txHash string) error
	// ForgetPending drops key's pending broadcast, once it confirmed or failed.
	ForgetPending(ctx context.Context, key string) error
	// ForgetPendingTransaction drops every pending record of txHash, for a
	// transaction known to have failed for good.
	ForgetPendingTransaction(ctx context.Context, txHash string) error
}

// Outcome is how a settlement ended: Result when it settled, Failure when it
// failed after broadcasting.
type Outcome struct {
	Result  SettleResult
	Failure *SettlementError
}

// Err is the outcome as the error a settlement returns: nil when it settled.
func (o Outcome) Err() error {
	if o.Failure != nil {
		return o.Failure
	}
	return nil
}
