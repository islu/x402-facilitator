package x402

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/islu/x402-facilitator/internal/domain/payment"
)

func Test_Describe(t *testing.T) {
	// base-sepolia is registered as the v1 alias of eip155:84532.
	p := &Processor{caip2: map[string]string{"base-sepolia": "eip155:84532"}}

	tests := []struct {
		name         string
		payload      string
		requirements string
		want         payment.Metadata
	}{
		{
			name: "v2 EVM exact payment",
			payload: `{
				"x402Version": 2,
				"accepted": {"scheme": "exact", "network": "eip155:84532", "amount": "1000"},
				"payload": {"signature": "0xsig", "authorization": {"from": "0xAbC"}}
			}`,
			requirements: `{"scheme": "exact", "network": "eip155:84532", "amount": "1000"}`,
			want: payment.Metadata{
				Version:        2,
				Scheme:         "exact",
				Network:        "eip155:84532",
				RequestNetwork: "eip155:84532",
				Amount:         big.NewInt(1000),
				Payer:          "0xabc",
			},
		},
		{
			// v1 keeps scheme and network at the top level and calls the amount
			// maxAmountRequired.
			name: "v1 payment",
			payload: `{
				"x402Version": 1,
				"scheme": "exact",
				"network": "base-sepolia",
				"payload": {"authorization": {"from": "0xDEF"}}
			}`,
			requirements: `{"scheme": "exact", "network": "base-sepolia", "maxAmountRequired": "2500"}`,
			want: payment.Metadata{
				Version:        1,
				Scheme:         "exact",
				Network:        "eip155:84532", // reported by its CAIP-2 network
				RequestNetwork: "base-sepolia",
				Amount:         big.NewInt(2500),
				Payer:          "0xdef",
			},
		},
		{
			name: "Permit2 authorization",
			payload: `{
				"x402Version": 2,
				"payload": {"permit2Authorization": {"from": "0x123"}}
			}`,
			requirements: `{"scheme": "upto", "network": "eip155:8453", "amount": "50"}`,
			want: payment.Metadata{
				Version:        2,
				Scheme:         "upto",
				Network:        "eip155:8453",
				RequestNetwork: "eip155:8453",
				Amount:         big.NewInt(50),
				Payer:          "0x123",
			},
		},
		{
			// Solana payloads carry an opaque transaction: no payer is readable
			// without chain access, and that must not become a parse failure.
			name:         "SVM payment has no readable payer",
			payload:      `{"x402Version": 2, "payload": {"transaction": "AQAAA"}}`,
			requirements: `{"scheme": "exact", "network": "solana:EtWTRABZaYq6iMfeYKouRu166VU2xqa1", "amount": "10"}`,
			want: payment.Metadata{
				Version:        2,
				Scheme:         "exact",
				Network:        "solana:EtWTRABZaYq6iMfeYKouRu166VU2xqa1",
				RequestNetwork: "solana:EtWTRABZaYq6iMfeYKouRu166VU2xqa1",
				Amount:         big.NewInt(10),
			},
		},
		{
			name:         "malformed JSON yields empty metadata rather than failing",
			payload:      `{"x402Version":`,
			requirements: `not json`,
			want:         payment.Metadata{},
		},
		{
			name:         "an unparseable amount is left unset",
			payload:      `{"x402Version": 2, "payload": {"authorization": {"from": "0xabc"}}}`,
			requirements: `{"scheme": "exact", "network": "eip155:1", "amount": "1e18"}`,
			want: payment.Metadata{
				Version:        2,
				Scheme:         "exact",
				Network:        "eip155:1",
				RequestNetwork: "eip155:1",
				Payer:          "0xabc",
			},
		},
		{
			name:         "a wrongly typed payer field is ignored",
			payload:      `{"x402Version": 2, "payload": {"authorization": {"from": 42}}}`,
			requirements: `{"scheme": "exact", "network": "eip155:1", "amount": "1"}`,
			want: payment.Metadata{
				Version:        2,
				Scheme:         "exact",
				Network:        "eip155:1",
				RequestNetwork: "eip155:1",
				Amount:         big.NewInt(1),
			},
		},
		{
			name:         "the inner payload object is accepted directly",
			payload:      `{"authorization": {"from": "0xabc"}}`,
			requirements: `{"scheme": "exact", "network": "eip155:1", "amount": "1"}`,
			want: payment.Metadata{
				Scheme:         "exact",
				Network:        "eip155:1",
				RequestNetwork: "eip155:1",
				Amount:         big.NewInt(1),
				Payer:          "0xabc",
			},
		},
		{
			// Checksummed and lowercase spellings of one address must resolve to
			// the same payer, or a rate limit is bypassed by re-casing the hex.
			name:         "a checksummed hex payer is lowercased",
			payload:      `{"payload":{"authorization":{"from":"0xAbCdEf0123456789012345678901234567890123"}}}`,
			requirements: `{}`,
			want:         payment.Metadata{Payer: "0xabcdef0123456789012345678901234567890123"},
		},
		{
			// Base58 Solana keys are case-sensitive, so normalization must only
			// touch hex.
			name:         "a base58 payer is left untouched",
			payload:      `{"payload":{"payer":"EtWTRABZaYq6iMfeYKouRu166VU2xqa1"}}`,
			requirements: `{}`,
			want:         payment.Metadata{Payer: "EtWTRABZaYq6iMfeYKouRu166VU2xqa1"},
		},
		{
			// The SDK decodes requirements into a typed struct, where a field
			// spelled twice resolves case-insensitively to the last one. The
			// policy must judge that same asset, or an allowed spelling smuggles
			// an unlisted token past the allowlist.
			name:         "a field spelled twice resolves as the SDK resolves it",
			payload:      `{"x402Version": 2}`,
			requirements: `{"network": "eip155:1", "asset": "0xAAA", "Asset": "0xBBB", "amount": "1"}`,
			want: payment.Metadata{
				Version:        2,
				Network:        "eip155:1",
				RequestNetwork: "eip155:1",
				Asset:          "0xbbb",
				Amount:         big.NewInt(1),
			},
		},
		{
			// v1 settles maxAmountRequired; an unrelated amount field must not
			// lift a payment over the minimum.
			name:         "a v1 payment is measured by maxAmountRequired even beside amount",
			payload:      `{"x402Version": 1}`,
			requirements: `{"network": "base-sepolia", "amount": "1000", "maxAmountRequired": "1"}`,
			want: payment.Metadata{
				Version:        1,
				Network:        "eip155:84532",
				RequestNetwork: "eip155:84532",
				Amount:         big.NewInt(1),
			},
		},
		{
			// An alias this instance does not register is left as it is; the
			// mechanism will refuse the network.
			name:         "an unregistered v1 network is left as named",
			payload:      `{"x402Version": 1}`,
			requirements: `{"network": "unknown-chain", "maxAmountRequired": "1"}`,
			want: payment.Metadata{
				Version:        1,
				Network:        "unknown-chain",
				RequestNetwork: "unknown-chain",
				Amount:         big.NewInt(1),
			},
		},
		{
			name:         "an empty request yields empty metadata",
			payload:      ``,
			requirements: ``,
			want:         payment.Metadata{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := p.Describe(payment.Request{
				Payload:      []byte(tc.payload),
				Requirements: []byte(tc.requirements),
			})

			assert.Equal(t, tc.want.Version, got.Version, "version")
			assert.Equal(t, tc.want.Scheme, got.Scheme, "scheme")
			assert.Equal(t, tc.want.Network, got.Network, "network")
			assert.Equal(t, tc.want.Asset, got.Asset, "asset")
			assert.Equal(t, tc.want.Payer, got.Payer, "payer")
			if tc.want.Amount == nil {
				assert.Nil(t, got.Amount, "amount")
				return
			}
			require.NotNil(t, got.Amount, "amount")
			assert.Zero(t, tc.want.Amount.Cmp(got.Amount), "amount: want %s, got %s", tc.want.Amount, got.Amount)
		})
	}
}

// Aliases are v1 names. A v2 network is CAIP-2 already, even one an operator's
// alias map lists as an alias (EVM_V1_ALIASES=eip155:8453=eip155:84532).
func Test_Describe_V2NetworkIsNotAnAlias(t *testing.T) {
	p := &Processor{caip2: map[string]string{"eip155:84532": "eip155:8453"}}

	meta := p.Describe(payment.Request{
		Payload:      []byte(`{"x402Version": 2}`),
		Requirements: []byte(`{"scheme": "exact", "network": "eip155:84532", "amount": "1"}`),
	})

	assert.Equal(t, "eip155:84532", meta.Network)
}
