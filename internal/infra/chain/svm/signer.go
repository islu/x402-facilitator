// Package svm is the Solana half of the facilitator's chain access: it
// co-signs, simulates, broadcasts and confirms payment transactions for one
// network.
//
// The Signer here satisfies two consumers — the x402 mechanisms, through the
// SDK's FacilitatorSvmSigner interface, and the wallet use cases, through
// domain/wallet.BalanceReader.
package svm

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	solana "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/rpc"
	svmmech "github.com/x402-foundation/x402/go/v2/mechanisms/svm"

	"github.com/islu/x402-facilitator/internal/domain/wallet"
)

// lamportsPerSOL converts the chain's atomic unit to whole SOL.
const lamportsPerSOL = 1e9

// Config configures a Solana facilitator signer.
type Config struct {
	// PrivateKey is the fee payer key in base58 form.
	PrivateKey string
	// RPCURL overrides the network default endpoint. Empty uses the default.
	RPCURL string
	// ConfirmTimeout bounds how long settlement waits for confirmation, the
	// Solana counterpart of the EVM receipt timeout. Zero uses
	// svmmech.MaxConfirmAttempts × ConfirmRetryDelay.
	ConfirmTimeout time.Duration
}

// Signer implements svmmech.FacilitatorSvmSigner for a single Solana network.
//
// The facilitator is the fee payer: it co-signs the client's transaction,
// simulates it, broadcasts it and waits for confirmation.
type Signer struct {
	cfg     Config
	key     solana.PrivateKey
	client  *rpc.Client
	network string

	// failed holds transactions confirmation saw fail on-chain, until the
	// processor reads them (TakeOnchainFailure). The SDK's exact scheme
	// reports any confirmation error as settlement_pending, so this is how a
	// failure that is final reaches the caller as one.
	failedMu sync.Mutex
	failed   map[solana.Signature]string
}

var _ svmmech.FacilitatorSvmSigner = (*Signer)(nil)

// New builds a Solana signer for network.
//
// It fails if the key is unusable, the endpoint is unreachable, or the endpoint
// serves a different cluster than the CAIP-2 network id names — the Solana
// counterpart of the EVM chain ID check, so a devnet URL configured for
// mainnet fails the boot instead of every settlement.
func New(ctx context.Context, network string, cfg Config) (*Signer, error) {
	key, err := solana.PrivateKeyFromBase58(cfg.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("parse solana private key for %s: %w", network, err)
	}

	rpcURL := cfg.RPCURL
	if rpcURL == "" {
		networkConfig, cfgErr := svmmech.GetNetworkConfig(network)
		if cfgErr != nil {
			return nil, fmt.Errorf("resolve RPC URL for %s: %w", network, cfgErr)
		}
		rpcURL = networkConfig.RPCURL
	}
	if cfg.ConfirmTimeout <= 0 {
		cfg.ConfirmTimeout = svmmech.MaxConfirmAttempts * svmmech.ConfirmRetryDelay
	}

	client := rpc.New(rpcURL)
	genesis, err := client.GetGenesisHash(ctx)
	if err != nil {
		return nil, fmt.Errorf("read genesis hash for %s: %w", network, err)
	}
	if err := checkGenesis(network, genesis.String()); err != nil {
		return nil, err
	}

	return &Signer{
		cfg:     cfg,
		key:     key,
		client:  client,
		network: network,
		failed:  map[solana.Signature]string{},
	}, nil
}

// checkGenesis compares a cluster's genesis hash with the network id. A
// Solana CAIP-2 reference is the first 32 characters of the base58 genesis
// hash, e.g. solana:5eykt4UsFv8P8NJdTREpY1vzqKqZKvdp for mainnet.
func checkGenesis(network, genesis string) error {
	reference := strings.TrimPrefix(network, "solana:")
	if reference == "" || !strings.HasPrefix(genesis, reference) {
		return fmt.Errorf("RPC for %s serves the cluster with genesis hash %s", network, genesis)
	}
	return nil
}

// Address returns the fee payer address in base58 form.
func (s *Signer) Address() string { return s.key.PublicKey().String() }

// GetAddresses returns the fee payer addresses available for network.
func (s *Signer) GetAddresses(context.Context, string) []solana.PublicKey {
	return []solana.PublicKey{s.key.PublicKey()}
}

// SignTransaction adds the facilitator's fee-payer signature in place.
func (s *Signer) SignTransaction(_ context.Context, tx *solana.Transaction, feePayer solana.PublicKey, _ string) error {
	own := s.key.PublicKey()
	if !feePayer.Equals(own) {
		return fmt.Errorf("no signer for fee payer %s (have %s)", feePayer, own)
	}
	// PartialSign writes only the slots of keys the getter knows, leaving the
	// client's signatures in place; it would skip ours silently if the message
	// did not list the fee payer as a signer.
	if !tx.Message.IsSigner(own) {
		return fmt.Errorf("fee payer %s is not a signer of the transaction", own)
	}
	if _, err := tx.PartialSign(func(key solana.PublicKey) *solana.PrivateKey {
		if key.Equals(own) {
			return &s.key
		}
		return nil
	}); err != nil {
		return fmt.Errorf("sign transaction: %w", err)
	}
	return nil
}

// SimulateTransaction checks the transaction would succeed before broadcasting.
//
// The SDK simulates during verify, before the fee payer signs, and checks the
// client's signatures locally; nil opts therefore leave RPC sigVerify off.
func (s *Signer) SimulateTransaction(ctx context.Context, tx *solana.Transaction, _ string, opts *svmmech.FacilitatorSimulateTransactionOptions) error {
	result, err := s.client.SimulateTransactionWithOpts(ctx, tx, svmmech.SimulationRPCOpts(opts))
	if err != nil {
		return fmt.Errorf("simulate transaction: %w", err)
	}
	if result != nil && result.Value != nil && result.Value.Err != nil {
		return fmt.Errorf("simulation failed: %v", result.Value.Err)
	}
	return nil
}

// SendTransaction broadcasts the co-signed transaction.
//
// Preflight is skipped because SimulateTransaction already ran; re-simulating
// on send would double the RPC cost of every settlement.
func (s *Signer) SendTransaction(ctx context.Context, tx *solana.Transaction, _ string) (solana.Signature, error) {
	signature, err := s.client.SendTransactionWithOpts(ctx, tx, rpc.TransactionOpts{
		SkipPreflight:       true,
		PreflightCommitment: svmmech.DefaultCommitment,
	})
	if err != nil {
		return solana.Signature{}, fmt.Errorf("send transaction: %w", err)
	}
	return signature, nil
}

// ConfirmTransaction polls until the transaction reaches the configured
// commitment level, fails on-chain, or ConfirmTimeout passes. It polls on the
// SDK's schedule: quickly at first, since most transactions confirm within a
// few slots, then once a second.
//
// An on-chain failure is final — the payer was not charged, and waiting
// longer changes nothing — so it is returned as the SDK's
// TransactionOnchainFailureError and remembered for TakeOnchainFailure. Any
// other error means the transaction may still land.
func (s *Signer) ConfirmTransaction(ctx context.Context, signature solana.Signature, _ string) error {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.ConfirmTimeout)
	defer cancel()

	for attempt := 0; ; attempt++ {
		statuses, err := s.client.GetSignatureStatuses(ctx, true, signature)
		// A processed block can still be skipped, its outcome with it, so
		// neither success nor failure counts below confirmed.
		if err == nil && statuses != nil && len(statuses.Value) > 0 && statuses.Value[0] != nil &&
			(statuses.Value[0].ConfirmationStatus == rpc.ConfirmationStatusConfirmed ||
				statuses.Value[0].ConfirmationStatus == rpc.ConfirmationStatusFinalized) {
			if status := statuses.Value[0]; status.Err != nil {
				msg := fmt.Sprintf("transaction %s failed on-chain: %v", signature, status.Err)
				s.recordFailure(signature, msg)
				return &svmmech.TransactionOnchainFailureError{Message: msg}
			}
			return nil
		}

		delay := svmmech.ConfirmRetryDelay
		if attempt < svmmech.ConfirmInitialAttempts {
			delay = svmmech.ConfirmInitialRetryDelay
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("transaction %s not confirmed within %s: %w", signature, s.cfg.ConfirmTimeout, ctx.Err())
		case <-time.After(delay):
		}
	}
}

func (s *Signer) recordFailure(signature solana.Signature, msg string) {
	s.failedMu.Lock()
	defer s.failedMu.Unlock()
	s.failed[signature] = msg
}

// TakeOnchainFailure reports whether confirmation saw signature fail on-chain,
// and forgets it. Entries exist only between a failed confirmation and the
// processor reading it, so the map stays small.
func (s *Signer) TakeOnchainFailure(signature solana.Signature) (string, bool) {
	s.failedMu.Lock()
	defer s.failedMu.Unlock()
	msg, ok := s.failed[signature]
	delete(s.failed, signature)
	return msg, ok
}

// Balance returns the fee payer's SOL balance, implementing
// domain/wallet.BalanceReader for the gas monitor.
func (s *Signer) Balance(ctx context.Context) (wallet.Balance, error) {
	result, err := s.client.GetBalance(ctx, s.key.PublicKey(), svmmech.DefaultCommitment)
	if err != nil {
		return wallet.Balance{}, fmt.Errorf("read SOL balance: %w", err)
	}
	if result == nil {
		return wallet.Balance{}, errors.New("empty balance response")
	}

	return wallet.Balance{
		Network:     s.network,
		Address:     s.Address(),
		Atomic:      new(big.Int).SetUint64(result.Value),
		UnitDivisor: lamportsPerSOL,
	}, nil
}
