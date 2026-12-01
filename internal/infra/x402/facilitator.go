// Package x402 adapts the x402 Go SDK to the facilitator's payment.Processor
// port. It owns everything protocol-specific: which schemes are registered for
// which networks, and how the SDK's results and errors map onto domain types.
//
// Keeping the SDK behind this package means the use cases in internal/app —
// and their tests — never touch the protocol or a chain.
package x402

import (
	"context"
	"errors"
	"log/slog"

	solana "github.com/gagliardetto/solana-go"

	x402sdk "github.com/x402-foundation/x402/go/v2"
	exactevm "github.com/x402-foundation/x402/go/v2/mechanisms/evm/exact/facilitator"
	exactevmv1 "github.com/x402-foundation/x402/go/v2/mechanisms/evm/exact/v1/facilitator"
	uptoevm "github.com/x402-foundation/x402/go/v2/mechanisms/evm/upto/facilitator"
	svmmech "github.com/x402-foundation/x402/go/v2/mechanisms/svm"
	exactsvm "github.com/x402-foundation/x402/go/v2/mechanisms/svm/exact/facilitator"
	exactsvmv1 "github.com/x402-foundation/x402/go/v2/mechanisms/svm/exact/v1/facilitator"
	"github.com/x402-foundation/x402/go/v2/types"

	"github.com/islu/x402-facilitator/internal/config"
	"github.com/islu/x402-facilitator/internal/domain/payment"
	"github.com/islu/x402-facilitator/internal/infra/chain/evm"
	"github.com/islu/x402-facilitator/internal/infra/chain/svm"
)

// sdkFacilitator is the part of the SDK facilitator this adapter uses. The SDK
// constructor returns an unexported type, so this interface is how we hold a
// reference to it.
type sdkFacilitator interface {
	Verify(ctx context.Context, payloadBytes, requirementsBytes []byte) (*x402sdk.VerifyResponse, error)
	Settle(ctx context.Context, payloadBytes, requirementsBytes []byte) (*x402sdk.SettleResponse, error)
	GetSupported() x402sdk.SupportedResponse
}

// Processor implements payment.Processor on top of the x402 SDK.
type Processor struct {
	facilitator sdkFacilitator
	ledger      payment.Ledger
	// caip2 maps each registered v1 alias to its CAIP-2 network.
	caip2 map[string]string
	// onchain reports a Solana transaction confirmation saw fail on-chain.
	onchain []onchainFailures
}

// onchainFailures is the part of a Solana signer that remembers transactions
// that failed on-chain (svm.Signer.TakeOnchainFailure).
type onchainFailures interface {
	TakeOnchainFailure(signature solana.Signature) (string, bool)
}

var _ payment.Processor = (*Processor)(nil)

// NewProcessor registers a payment scheme for every configured network and
// returns the processor those schemes sit behind.
//
// Schemes are registered per network rather than by wildcard so /supported
// advertises exactly the networks this instance holds a funded wallet for.
func NewProcessor(
	cfg *config.Config,
	evmSigners evm.Signers,
	svmSigners svm.Signers,
	ledger payment.Ledger,
	logger *slog.Logger,
) *Processor {
	facilitator := x402sdk.Newx402Facilitator()
	// One store for every scheme that takes one: a retry of a pending
	// settlement waits on the transaction already broadcast instead of sending
	// another. The v1 schemes keep no pending state in this SDK version.
	pending := pendingStore{ledger: ledger}
	caip2 := map[string]string{}
	onchain := make([]onchainFailures, 0, len(svmSigners))

	for _, network := range cfg.EVMNetworks {
		signer, ok := evmSigners[network.Network]
		if !ok {
			continue
		}

		networks := []x402sdk.Network{x402sdk.Network(network.Network)}
		exact := exactevm.NewExactEvmScheme(signer, &exactevm.ExactEvmSchemeConfig{
			EIP6492AllowedFactories: cfg.EIP6492AllowedFactories,
			SimulateInSettle:        cfg.SimulateInSettle,
		})
		exact.SetPendingSettlementStore(pending)
		facilitator.Register(networks, exact)
		upto := uptoevm.NewUptoEvmScheme(signer, &uptoevm.UptoEvmSchemeConfig{
			SimulateInSettle: cfg.SimulateInSettle,
		})
		upto.SetPendingSettlementStore(pending)
		facilitator.Register(networks, upto)

		if network.V1Alias != "" {
			caip2[network.V1Alias] = network.Network
			facilitator.RegisterV1([]x402sdk.Network{x402sdk.Network(network.V1Alias)},
				exactevmv1.NewExactEvmSchemeV1(signer, &exactevmv1.ExactEvmSchemeV1Config{
					EIP6492AllowedFactories: cfg.EIP6492AllowedFactories,
					SimulateInSettle:        cfg.SimulateInSettle,
				}))
		}

		logger.Info("registered EVM network",
			"network", network.Network,
			"chain_id", network.ChainID.String(),
			"address", signer.Address(),
			"v1_alias", network.V1Alias,
		)
	}

	for _, network := range cfg.SVMNetworks {
		signer, ok := svmSigners[network.Network]
		if !ok {
			continue
		}

		// One cache shared by the V1 and V2 schemes on this network: it rejects
		// a second /settle for a transaction still awaiting confirmation, which
		// is what stops a client from spending one Solana payment twice.
		cache := svmmech.NewSettlementCache()
		exact := exactsvm.NewExactSvmScheme(signer, &exactsvm.Config{SettlementCache: cache})
		exact.SetPendingSettlementStore(pending)
		facilitator.Register([]x402sdk.Network{x402sdk.Network(network.Network)}, exact)
		onchain = append(onchain, signer)
		if network.V1Alias != "" {
			caip2[network.V1Alias] = network.Network
			facilitator.RegisterV1([]x402sdk.Network{x402sdk.Network(network.V1Alias)},
				exactsvmv1.NewExactSvmSchemeV1(signer, cache))
		}

		logger.Info("registered SVM network",
			"network", network.Network,
			"address", signer.Address(),
			"v1_alias", network.V1Alias,
		)
	}

	return &Processor{facilitator: facilitator, ledger: ledger, caip2: caip2, onchain: onchain}
}

// Verify checks a payment signature against its requirements.
func (p *Processor) Verify(ctx context.Context, req payment.Request) (payment.VerifyResult, error) {
	result, err := p.facilitator.Verify(ctx, req.Payload, req.Requirements)
	if err != nil {
		return payment.VerifyResult{}, translateVerifyError(err)
	}

	return payment.VerifyResult{
		IsValid:    result.IsValid,
		Payer:      result.Payer,
		Extensions: result.Extensions,
		Extra:      result.Extra,
	}, nil
}

// Settle broadcasts a payment and waits for confirmation.
func (p *Processor) Settle(ctx context.Context, req payment.Request) (payment.SettleResult, error) {
	result, err := p.facilitator.Settle(ctx, req.Payload, req.Requirements)
	if err != nil {
		if failed := p.onchainFailure(ctx, err); failed != nil {
			return payment.SettleResult{}, failed
		}
		return payment.SettleResult{}, translateSettleError(err, reconcilable(req))
	}

	return payment.SettleResult{
		Success:     result.Success,
		Transaction: result.Transaction,
		Network:     string(result.Network),
		Payer:       result.Payer,
		Amount:      result.Amount,
		Extensions:  result.Extensions,
		Extra:       result.Extra,
	}, nil
}

// onchainFailure turns a settlement_pending answer for a Solana transaction
// that failed on-chain into the final failure it is.
//
// The SDK's exact scheme reports any confirmation error as pending and keeps
// the signature for a retry, which would then wait on a transaction that can
// no longer land and answer pending again until the entry expires — telling
// the resource server to wait for a payment that will never arrive. The payer
// was not charged. The pending entry is dropped and the failure reported with
// its signature, which the settlement log then replays to retries.
//
// The v1 scheme already reports a failed confirmation as final; its recorded
// failure is only taken, so the signer does not keep it for the process
// lifetime.
func (p *Processor) onchainFailure(ctx context.Context, err error) error {
	var settleErr *x402sdk.SettleError
	if !errors.As(err, &settleErr) {
		return nil
	}
	signature, sigErr := solana.SignatureFromBase58(settleErr.Transaction)
	if sigErr != nil {
		return nil // not a Solana transaction
	}
	switch settleErr.ErrorReason {
	case x402sdk.ErrSettlementPending:
	case exactsvmv1.ErrTransactionConfirmationFailed:
		for _, signer := range p.onchain {
			signer.TakeOnchainFailure(signature)
		}
		return nil
	default:
		return nil
	}
	for _, signer := range p.onchain {
		if msg, ok := signer.TakeOnchainFailure(signature); ok {
			_ = p.ledger.ForgetPendingTransaction(ctx, settleErr.Transaction) // at worst a retry waits on it again
			return payment.NewSettlementError(exactsvm.ErrTransactionFailed, "",
				settleErr.Payer, string(settleErr.Network), settleErr.Transaction).WithDetail(msg)
		}
	}
	return nil
}

// reconcilable reports whether the scheme settling req keeps a pending
// settlement for its retry: the v2 schemes share the pending store, the v1
// schemes have none in this SDK version.
func reconcilable(req payment.Request) bool {
	version, err := types.DetectVersion(req.Payload)
	return err == nil && version >= 2
}

// Supported lists the registered payment kinds.
func (p *Processor) Supported(context.Context) payment.Supported {
	supported := p.facilitator.GetSupported()

	kinds := make([]payment.Kind, 0, len(supported.Kinds))
	for _, kind := range supported.Kinds {
		kinds = append(kinds, payment.Kind{
			Version: kind.X402Version,
			Scheme:  kind.Scheme,
			Network: kind.Network,
			Extra:   kind.Extra,
		})
	}

	return payment.Supported{
		Kinds:      kinds,
		Extensions: supported.Extensions,
		Signers:    supported.Signers,
	}
}
