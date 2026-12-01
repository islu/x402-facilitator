package app

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/islu/x402-facilitator/internal/config"
	"github.com/islu/x402-facilitator/internal/domain/payment"
)

// The policy is keyed by CAIP-2 network only. A v1 payment meets it because
// Processor.Describe reports its alias as the CAIP-2 network (see
// infra/x402 Test_Describe).
func Test_ProvidePaymentPolicy(t *testing.T) {
	cfg := &config.Config{
		EVMNetworks:   []config.EVMNetwork{{Network: "eip155:84532", V1Alias: "base-sepolia"}},
		AllowedAssets: []config.AllowedAsset{{Network: "eip155:84532", Asset: "0xAAA", Max: big.NewInt(10)}},
	}

	policy := ProvidePaymentPolicy(cfg)

	reason, _ := policy.Check(payment.Metadata{Network: "eip155:84532", Asset: "0xaaa", Amount: big.NewInt(11)})
	assert.Equal(t, payment.ReasonAmountTooBig, reason)
	assert.Len(t, policy.Assets, 1, "one entry per asset, under its CAIP-2 network")
}
