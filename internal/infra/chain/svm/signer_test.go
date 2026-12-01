package svm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	solana "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/rpc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	svmmech "github.com/x402-foundation/x402/go/v2/mechanisms/svm"
)

const (
	mainnetGenesis = "5eykt4UsFv8P8NJdTREpY1vzqKqZKvdpKuc147dw2N9d"
	devnetGenesis  = "EtWTRABZaYq6iMfeYKouRu166VU2xqa1wcaWoxPkrZBG"
)

func Test_checkGenesis(t *testing.T) {
	tests := []struct {
		name    string
		network string
		genesis string
		wantErr bool
	}{
		{
			name:    "mainnet RPC for the mainnet network",
			network: "solana:5eykt4UsFv8P8NJdTREpY1vzqKqZKvdp",
			genesis: mainnetGenesis,
		},
		{
			name:    "devnet RPC for the devnet network",
			network: "solana:EtWTRABZaYq6iMfeYKouRu166VU2xqa1",
			genesis: devnetGenesis,
		},
		{
			// The case the check exists for: settlements would be broadcast to
			// a cluster the payer never signed for.
			name:    "devnet RPC configured for mainnet",
			network: "solana:5eykt4UsFv8P8NJdTREpY1vzqKqZKvdp",
			genesis: devnetGenesis,
			wantErr: true,
		},
		{
			// An empty reference is a prefix of every hash; it must not pass.
			name:    "a network id with no reference",
			network: "solana:",
			genesis: mainnetGenesis,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkGenesis(tt.network, tt.genesis)

			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
		})
	}
}

// statusRPC answers getSignatureStatuses with status, the way a node reports a
// transaction it has processed (or nil for one it has not seen).
func statusRPC(t *testing.T, status string) *Signer {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var call struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&call)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"context":{"slot":1},"value":[%s]}}`, call.ID, status)
	}))
	t.Cleanup(server.Close)
	return &Signer{
		client: rpc.New(server.URL),
		cfg:    Config{ConfirmTimeout: 600 * time.Millisecond},
		failed: map[solana.Signature]string{},
	}
}

func Test_ConfirmTransaction(t *testing.T) {
	signature := solana.Signature{1, 2, 3}

	t.Run("a confirmed transaction", func(t *testing.T) {
		s := statusRPC(t, `{"slot":1,"confirmations":null,"err":null,"confirmationStatus":"confirmed"}`)
		require.NoError(t, s.ConfirmTransaction(context.Background(), signature, ""))
	})

	// Final: waiting changes nothing, and the payer was not charged.
	t.Run("an on-chain failure is final and remembered", func(t *testing.T) {
		s := statusRPC(t, `{"slot":1,"confirmations":null,"err":{"InstructionError":[0,"Custom"]},"confirmationStatus":"confirmed"}`)

		err := s.ConfirmTransaction(context.Background(), signature, "")

		var onchain *svmmech.TransactionOnchainFailureError
		require.ErrorAs(t, err, &onchain)
		msg, ok := s.TakeOnchainFailure(signature)
		assert.True(t, ok)
		assert.Contains(t, msg, "failed on-chain")
		_, ok = s.TakeOnchainFailure(signature)
		assert.False(t, ok, "read once")
	})

	// A processed block can be skipped, its failure with it.
	t.Run("a failure seen only at processed is not a verdict", func(t *testing.T) {
		s := statusRPC(t, `{"slot":1,"confirmations":null,"err":{"InstructionError":[0,"Custom"]},"confirmationStatus":"processed"}`)

		err := s.ConfirmTransaction(context.Background(), signature, "")

		require.Error(t, err)
		var onchain *svmmech.TransactionOnchainFailureError
		assert.NotErrorAs(t, err, &onchain)
		_, ok := s.TakeOnchainFailure(signature)
		assert.False(t, ok)
	})

	// Not final: the transaction may still land.
	t.Run("an unseen transaction times out without a verdict", func(t *testing.T) {
		s := statusRPC(t, `null`)

		err := s.ConfirmTransaction(context.Background(), signature, "")

		require.Error(t, err)
		var onchain *svmmech.TransactionOnchainFailureError
		assert.NotErrorAs(t, err, &onchain)
		_, ok := s.TakeOnchainFailure(signature)
		assert.False(t, ok)
	})
}
