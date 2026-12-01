package x402

import (
	"context"
	"errors"
	"fmt"
	"testing"

	solana "github.com/gagliardetto/solana-go"
	exactsvm "github.com/x402-foundation/x402/go/v2/mechanisms/svm/exact/facilitator"
	exactsvmv1 "github.com/x402-foundation/x402/go/v2/mechanisms/svm/exact/v1/facilitator"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	x402sdk "github.com/x402-foundation/x402/go/v2"

	"github.com/islu/x402-facilitator/internal/domain/payment"
	"github.com/islu/x402-facilitator/internal/infra/ledger"
)

var errRPCDown = errors.New("rpc endpoint unreachable")

func Test_translateVerifyError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		// wantVerdict means the error is a verdict on the payment and must
		// arrive as *payment.VerificationError.
		wantVerdict bool
		wantReason  string
		// wantDetail is the SDK's message: kept for the log, never in Message,
		// which goes to the caller.
		wantDetail string
		wantPayer  string
	}{
		{
			name:        "an SDK verify error becomes a domain verification error",
			err:         x402sdk.NewVerifyError("invalid_signature", "0xabc", "bad signature"),
			wantVerdict: true,
			wantReason:  "invalid_signature",
			wantDetail:  "bad signature",
			wantPayer:   "0xabc",
		},
		{
			name:        "a wrapped SDK verify error is still a verdict",
			err:         fmt.Errorf("mechanism: %w", x402sdk.NewVerifyError("insufficient_funds", "", "")),
			wantVerdict: true,
			wantReason:  "insufficient_funds",
		},
		{
			// An outage is not a verdict: it must stay a plain error so the use
			// case reports "could not verify" rather than "payment invalid".
			name:        "a system error passes through unchanged",
			err:         errRPCDown,
			wantVerdict: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := translateVerifyError(tt.err)

			var invalid *payment.VerificationError
			if !tt.wantVerdict {
				require.ErrorIs(t, err, tt.err)
				assert.NotErrorAs(t, err, &invalid)
				return
			}
			require.ErrorAs(t, err, &invalid)
			assert.Equal(t, tt.wantReason, invalid.Reason)
			assert.Empty(t, invalid.Message)
			assert.Contains(t, invalid.Error(), tt.wantDetail)
			assert.Equal(t, tt.wantPayer, invalid.Payer)
		})
	}
}

func Test_translateSettleError(t *testing.T) {
	tests := []struct {
		name            string
		err             error
		wantVerdict     bool
		wantReason      string
		wantNetwork     string
		wantTransaction string
		wantDetail      string
		// canReconcile is whether the settling scheme keeps pending state.
		canReconcile     bool
		wantReconcilable bool
	}{
		{
			// The transaction hash has to survive: it is the only handle on a
			// payment that was broadcast and then failed.
			name: "an SDK settle error keeps the broadcast transaction",
			err: x402sdk.NewSettleError(
				"transaction_failed", "0xabc", "eip155:84532", "0xdead", "reverted"),
			wantVerdict:     true,
			wantReason:      "transaction_failed",
			wantNetwork:     "eip155:84532",
			wantTransaction: "0xdead",
			wantDetail:      "reverted",
		},
		{
			// The scheme waits on the broadcast hash when the payment is retried.
			name: "a pending settlement from a scheme with a pending store is reconcilable",
			err: x402sdk.NewSettleError(
				x402sdk.ErrSettlementPending, "0xabc", "eip155:84532", "0xdead", "receipt timeout"),
			canReconcile:     true,
			wantVerdict:      true,
			wantReason:       x402sdk.ErrSettlementPending,
			wantNetwork:      "eip155:84532",
			wantTransaction:  "0xdead",
			wantDetail:       "receipt timeout",
			wantReconcilable: true,
		},
		{
			// A v1 scheme keeps no pending state: its retry would broadcast again.
			name: "a pending settlement from a scheme without one is not",
			err: x402sdk.NewSettleError(
				x402sdk.ErrSettlementPending, "0xabc", "base-sepolia", "0xdead", "receipt timeout"),
			wantVerdict:     true,
			wantReason:      x402sdk.ErrSettlementPending,
			wantNetwork:     "base-sepolia",
			wantTransaction: "0xdead",
			wantDetail:      "receipt timeout",
		},
		{
			name:        "a failure before broadcast carries no transaction",
			err:         x402sdk.NewSettleError("insufficient_funds", "0xabc", "eip155:84532", "", ""),
			wantVerdict: true,
			wantReason:  "insufficient_funds",
			wantNetwork: "eip155:84532",
		},
		{
			name:        "a system error passes through unchanged",
			err:         errRPCDown,
			wantVerdict: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := translateSettleError(tt.err, tt.canReconcile)

			var failed *payment.SettlementError
			if !tt.wantVerdict {
				require.ErrorIs(t, err, tt.err)
				assert.NotErrorAs(t, err, &failed)
				return
			}
			require.ErrorAs(t, err, &failed)
			assert.Equal(t, tt.wantReason, failed.Reason)
			assert.Equal(t, tt.wantNetwork, failed.Network)
			assert.Equal(t, tt.wantTransaction, failed.Transaction)
			assert.Empty(t, failed.Message)
			assert.Contains(t, failed.Error(), tt.wantDetail)
			assert.Equal(t, tt.wantReconcilable, failed.Reconcilable)
		})
	}
}

func Test_reconcilable(t *testing.T) {
	assert.True(t, reconcilable(payment.Request{Payload: []byte(`{"x402Version":2}`)}))
	assert.False(t, reconcilable(payment.Request{Payload: []byte(`{"x402Version":1}`)}))
	assert.False(t, reconcilable(payment.Request{Payload: []byte(`not json`)}))
}

type fakeOnchain map[solana.Signature]string

func (f fakeOnchain) TakeOnchainFailure(sig solana.Signature) (string, bool) {
	msg, ok := f[sig]
	delete(f, sig)
	return msg, ok
}

// The SDK reports a Solana transaction that failed on-chain as pending; the
// processor must answer with the final failure instead, or the resource server
// waits for a payment that will never land.
func Test_onchainFailure(t *testing.T) {
	sig := solana.Signature{9, 9, 9}
	pendingErr := x402sdk.NewSettleError(x402sdk.ErrSettlementPending, "payer", "solana:test", sig.String(), "not confirmed")

	t.Run("a failed transaction becomes a final failure", func(t *testing.T) {
		store := ledger.NewMemory()
		require.NoError(t, store.RecordPending(context.Background(), "message-hash", sig.String()))
		p := &Processor{ledger: store, onchain: []onchainFailures{fakeOnchain{sig: "failed on-chain: InstructionError"}}}

		err := p.onchainFailure(context.Background(), pendingErr)

		var failed *payment.SettlementError
		require.ErrorAs(t, err, &failed)
		assert.Equal(t, exactsvm.ErrTransactionFailed, failed.Reason)
		assert.Equal(t, sig.String(), failed.Transaction)
		assert.False(t, failed.Reconcilable)
		assert.Contains(t, failed.Error(), "InstructionError")
		_, ok, _ := store.Pending(context.Background(), "message-hash")
		assert.False(t, ok, "a retry must not wait on it again")
	})

	t.Run("a transaction still unconfirmed stays pending", func(t *testing.T) {
		p := &Processor{ledger: ledger.NewMemory(), onchain: []onchainFailures{fakeOnchain{}}}
		assert.NoError(t, p.onchainFailure(context.Background(), pendingErr))
	})

	// v1 already answers a failed confirmation as final; the signer's record of
	// it must still be taken, or it stays for the process lifetime.
	t.Run("a v1 confirmation failure is taken, not overridden", func(t *testing.T) {
		onchain := fakeOnchain{sig: "failed on-chain"}
		p := &Processor{ledger: ledger.NewMemory(), onchain: []onchainFailures{onchain}}
		v1 := x402sdk.NewSettleError(exactsvmv1.ErrTransactionConfirmationFailed, "payer", "solana-devnet", sig.String(), "")

		require.NoError(t, p.onchainFailure(context.Background(), v1))
		assert.Empty(t, onchain)
	})

	t.Run("an EVM hash is not a Solana signature", func(t *testing.T) {
		p := &Processor{ledger: ledger.NewMemory(), onchain: []onchainFailures{fakeOnchain{}}}
		evm := x402sdk.NewSettleError(x402sdk.ErrSettlementPending, "payer", "eip155:1", "0xdead", "")
		assert.NoError(t, p.onchainFailure(context.Background(), evm))
	})
}
