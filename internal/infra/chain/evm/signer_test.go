package evm

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"math/big"
	"testing"

	ethmath "github.com/ethereum/go-ethereum/common/math"
	gethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/signer/core/apitypes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	evmmech "github.com/x402-foundation/x402/go/v2/mechanisms/evm"
)

// eip3009Types is the TransferWithAuthorization payload every EVM exact payment
// is signed over.
var eip3009Types = map[string][]evmmech.TypedDataField{
	"TransferWithAuthorization": {
		{Name: "from", Type: "address"},
		{Name: "to", Type: "address"},
		{Name: "value", Type: "uint256"},
		{Name: "validAfter", Type: "uint256"},
		{Name: "validBefore", Type: "uint256"},
		{Name: "nonce", Type: "bytes32"},
	},
}

func usdcDomain() evmmech.TypedDataDomain {
	return evmmech.TypedDataDomain{
		Name:              "USDC",
		Version:           "2",
		ChainID:           big.NewInt(84532),
		VerifyingContract: "0x036CbD53842c5426634e7929541eC2318f3dCF7e",
	}
}

// permit2Domain has no version field, which is the case that breaks a naive
// EIP-712 domain encoder.
func permit2Domain() evmmech.TypedDataDomain {
	return evmmech.TypedDataDomain{
		Name:              "Permit2",
		ChainID:           big.NewInt(84532),
		VerifyingContract: "0x000000000022D473030F116dDEE9F6B43aC78BA3",
	}
}

func eip3009Message(from string) map[string]any {
	return map[string]any{
		"from":        from,
		"to":          "0x1111111111111111111111111111111111111111",
		"value":       "1000",
		"validAfter":  "0",
		"validBefore": "9999999999",
		"nonce":       "0x0000000000000000000000000000000000000000000000000000000000000001",
	}
}

// typedDataDigest builds the EIP-712 digest a payer's wallet signs. It is
// written independently of VerifyTypedData, so the test would catch a change in
// how the production path hashes a payment.
func typedDataDigest(
	t *testing.T,
	domain evmmech.TypedDataDomain,
	fieldTypes map[string][]evmmech.TypedDataField,
	primaryType string,
	message map[string]any,
) []byte {
	t.Helper()

	domainFields := []apitypes.Type{{Name: "name", Type: "string"}}
	if domain.Version != "" {
		domainFields = append(domainFields, apitypes.Type{Name: "version", Type: "string"})
	}
	domainFields = append(domainFields,
		apitypes.Type{Name: "chainId", Type: "uint256"},
		apitypes.Type{Name: "verifyingContract", Type: "address"},
	)

	typed := apitypes.TypedData{
		Types:       apitypes.Types{"EIP712Domain": domainFields},
		PrimaryType: primaryType,
		Domain: apitypes.TypedDataDomain{
			Name:              domain.Name,
			Version:           domain.Version,
			ChainId:           (*ethmath.HexOrDecimal256)(domain.ChainID),
			VerifyingContract: domain.VerifyingContract,
		},
		Message: message,
	}
	for name, fields := range fieldTypes {
		converted := make([]apitypes.Type, len(fields))
		for i, field := range fields {
			converted[i] = apitypes.Type{Name: field.Name, Type: field.Type}
		}
		typed.Types[name] = converted
	}

	structHash, err := typed.HashStruct(primaryType, typed.Message)
	require.NoError(t, err, "hash message")
	domainSeparator, err := typed.HashStruct("EIP712Domain", typed.Domain.Map())
	require.NoError(t, err, "hash domain")

	preimage := append([]byte{0x19, 0x01}, domainSeparator...)
	preimage = append(preimage, structHash...)
	return crypto.Keccak256(preimage)
}

func Test_VerifyTypedData(t *testing.T) {
	payerKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	otherKey, err := crypto.GenerateKey()
	require.NoError(t, err)

	payer := crypto.PubkeyToAddress(payerKey.PublicKey).Hex()
	simpleTypes := map[string][]evmmech.TypedDataField{
		"Simple": {{Name: "from", Type: "address"}},
	}

	tests := []struct {
		name        string
		domain      evmmech.TypedDataDomain
		fieldTypes  map[string][]evmmech.TypedDataField
		primaryType string
		// signed is what the wallet put its signature over; verified is what the
		// facilitator checks. They differ only in the tampering cases.
		signed      map[string]any
		verified    map[string]any
		signWith    *ecdsa.PrivateKey
		claimed     string
		legacyVFlag bool
		signature   []byte
		wantValid   bool
		wantErr     bool
	}{
		{
			name:        "a valid EIP-3009 signature is accepted",
			domain:      usdcDomain(),
			fieldTypes:  eip3009Types,
			primaryType: "TransferWithAuthorization",
			signed:      eip3009Message(payer),
			signWith:    payerKey,
			claimed:     payer,
			wantValid:   true,
		},
		{
			// Wallets return v as 27/28 while go-ethereum signs with 0/1; both
			// encodings have to verify or every wallet payment is rejected.
			name:        "a signature with the wallet v encoding is accepted",
			domain:      usdcDomain(),
			fieldTypes:  eip3009Types,
			primaryType: "TransferWithAuthorization",
			signed:      eip3009Message(payer),
			signWith:    payerKey,
			claimed:     payer,
			legacyVFlag: true,
			wantValid:   true,
		},
		{
			name:        "a signature from another key is rejected",
			domain:      usdcDomain(),
			fieldTypes:  eip3009Types,
			primaryType: "TransferWithAuthorization",
			signed:      eip3009Message(payer),
			signWith:    otherKey,
			claimed:     payer,
			wantValid:   false,
		},
		{
			// This is what stops a payer being charged more than they authorized.
			name:        "a tampered amount is rejected",
			domain:      usdcDomain(),
			fieldTypes:  eip3009Types,
			primaryType: "TransferWithAuthorization",
			signed:      eip3009Message(payer),
			verified: func() map[string]any {
				m := eip3009Message(payer)
				m["value"] = "100000"
				return m
			}(),
			signWith:  payerKey,
			claimed:   payer,
			wantValid: false,
		},
		{
			// Permit2's domain declares no version. Naming a dropped domain
			// field makes hashing fail outright, rejecting every Permit2 payment.
			name:        "a version-less domain verifies",
			domain:      permit2Domain(),
			fieldTypes:  simpleTypes,
			primaryType: "Simple",
			signed:      map[string]any{"from": payer},
			signWith:    payerKey,
			claimed:     payer,
			wantValid:   true,
		},
		{
			name:        "a signature of the wrong length is an error, not a verdict",
			domain:      usdcDomain(),
			fieldTypes:  eip3009Types,
			primaryType: "TransferWithAuthorization",
			signed:      eip3009Message(payer),
			claimed:     payer,
			signature:   []byte{0x01, 0x02},
			wantErr:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			signature := tt.signature
			if signature == nil {
				digest := typedDataDigest(t, tt.domain, tt.fieldTypes, tt.primaryType, tt.signed)
				signature, err = crypto.Sign(digest, tt.signWith)
				require.NoError(t, err)
				if tt.legacyVFlag {
					signature[64] += 27
				}
			}

			verified := tt.verified
			if verified == nil {
				verified = tt.signed
			}

			signer := &Signer{}
			valid, err := signer.VerifyTypedData(context.Background(), tt.claimed, tt.domain,
				tt.fieldTypes, tt.primaryType, verified, signature)

			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantValid, valid)
		})
	}
}

func Test_replacementFees(t *testing.T) {
	tests := []struct {
		name                 string
		stuckTip, stuckCap   int64
		marketTip, marketCap int64
		wantTip, wantCap     int64
	}{
		{
			// Nodes refuse a replacement that does not raise both by 10%.
			name:     "a calm market bumps both fees 25%",
			stuckTip: 100, stuckCap: 1000,
			marketTip: 50, marketCap: 500,
			wantTip: 125, wantCap: 1250,
		},
		{
			// A fee spike is usually why the transaction got stuck; bumping
			// 25% over a price that is already too low would get stuck again.
			name:     "a market above the bump wins",
			stuckTip: 100, stuckCap: 1000,
			marketTip: 300, marketCap: 5000,
			wantTip: 300, wantCap: 5000,
		},
		{
			name:     "the fee cap never falls below the tip",
			stuckTip: 100, stuckCap: 1000,
			marketTip: 2000, marketCap: 500,
			wantTip: 2000, wantCap: 2000,
		},
		{
			// 25% of a fee under 4 wei rounds to nothing, and nodes refuse a
			// replacement that does not strictly raise both fees.
			name:     "a zero fee still rises",
			stuckTip: 0, stuckCap: 0,
			wantTip: 1, wantCap: 1,
		},
		{
			name:     "a 1 wei fee still rises",
			stuckTip: 1, stuckCap: 1,
			marketTip: 1, marketCap: 1,
			wantTip: 2, wantCap: 2,
		},
		{
			name:     "a 3 wei fee still rises",
			stuckTip: 2, stuckCap: 3,
			marketTip: 2, marketCap: 3,
			wantTip: 3, wantCap: 4,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stuck := gethtypes.NewTx(&gethtypes.DynamicFeeTx{
				GasTipCap: big.NewInt(tt.stuckTip),
				GasFeeCap: big.NewInt(tt.stuckCap),
			})
			tip, feeCap := replacementFees(stuck, big.NewInt(tt.marketTip), big.NewInt(tt.marketCap))

			assert.Equal(t, tt.wantTip, tip.Int64())
			assert.Equal(t, tt.wantCap, feeCap.Int64())
		})
	}
}

func Test_dynamicFees(t *testing.T) {
	tests := []struct {
		name             string
		tip, baseFee     int64
		maxFee           int64 // 0 is uncapped
		wantTip, wantCap int64
		wantErr          bool
	}{
		{
			name: "uncapped leaves room for two base-fee rises",
			tip:  2, baseFee: 40,
			wantTip: 2, wantCap: 82,
		},
		{
			name: "a cap above the padded fee changes nothing",
			tip:  2, baseFee: 40, maxFee: 100,
			wantTip: 2, wantCap: 82,
		},
		{
			// The transaction pays base fee + tip (42), well under the cap; only
			// the headroom is trimmed.
			name: "a cap under the padding but over the price trims the headroom",
			tip:  2, baseFee: 40, maxFee: 50,
			wantTip: 2, wantCap: 50,
		},
		{
			name: "a price over the cap is refused",
			tip:  2, baseFee: 49, maxFee: 50,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var maxFee *big.Int
			if tt.maxFee > 0 {
				maxFee = big.NewInt(tt.maxFee)
			}
			tip, feeCap, err := dynamicFees(big.NewInt(tt.tip), big.NewInt(tt.baseFee), maxFee)
			if tt.wantErr {
				require.ErrorIs(t, err, ErrGasPriceTooHigh)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantTip, tip.Int64())
			assert.Equal(t, tt.wantCap, feeCap.Int64())
		})
	}
}

func Test_isAlreadyKnown(t *testing.T) {
	tests := []struct {
		err  string
		want bool
	}{
		{err: "already known", want: true},
		{err: "ALREADY_EXISTS: already known", want: true},
		{err: "known transaction: 0xabc", want: true},
		{err: "transaction already imported", want: true},
		{err: "nonce too low", want: false},
		{err: "insufficient funds for gas * price + value", want: false},
		{err: "context deadline exceeded", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.err, func(t *testing.T) {
			assert.Equal(t, tt.want, isAlreadyKnown(errors.New(tt.err)))
		})
	}
}
