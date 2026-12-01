// Package app holds the facilitator's use cases, one package per area, plus
// the wire set that provides them.
package app

import (
	"math/big"

	appwallet "github.com/islu/x402-facilitator/internal/app/wallet"
	"github.com/islu/x402-facilitator/internal/config"
	"github.com/islu/x402-facilitator/internal/domain/payment"
)

// ProvidePaymentPolicy narrows the process config down to the limits the
// payment use cases enforce, keyed by CAIP-2 network. A v1 payment that names
// its network by the legacy alias meets the same entry: Processor.Describe
// reports it under its CAIP-2 network.
func ProvidePaymentPolicy(cfg *config.Config) payment.Policy {
	policy := payment.Policy{Assets: map[string]payment.AssetLimit{}}
	for _, a := range cfg.AllowedAssets {
		policy.Assets[payment.AssetKey(a.Network, a.Asset)] = payment.AssetLimit{Min: a.Min, Max: a.Max}
	}
	return policy
}

// ProvideWalletConfig narrows the process config down to the wallet thresholds,
// in each network's own atomic unit.
func ProvideWalletConfig(cfg *config.Config) appwallet.Config {
	thresholds := map[string]*big.Int{}
	for _, n := range cfg.EVMNetworks {
		thresholds[n.Network] = cfg.MinBalanceWei
	}
	for _, n := range cfg.SVMNetworks {
		thresholds[n.Network] = cfg.MinBalanceLamports
	}
	return appwallet.Config{MinBalance: thresholds}
}
