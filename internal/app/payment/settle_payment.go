package payment

import (
	"cmp"
	"context"
	"errors"
	"time"

	"github.com/islu/x402-facilitator/internal/domain/payment"
	"github.com/islu/x402-facilitator/internal/domain/telemetry"
)

// SettlePayment broadcasts a payment and waits for it to be confirmed.
//
// A payment is settled at most once at a time: a retry that arrives while the
// first attempt is in flight waits for it, and a retry after a transaction was
// broadcast gets the recorded outcome instead of a second transaction — or,
// when that outcome was still pending, the mechanism's reconciliation against
// the same transaction (see settlementLog.finish).
func (s *Service) SettlePayment(ctx context.Context, req payment.Request) (payment.SettleResult, error) {
	key := settlementKey(req)
	entry, leader := s.settlements.begin(ctx, key)
	if !leader {
		s.logger.InfoContext(ctx, "duplicate settlement joined the recorded attempt")
		return entry.wait(ctx)
	}

	// The settlement outlives its caller: a resource server that times out and
	// retries must find it still running and get its real outcome, not an
	// abandoned wait reported as pending. Only the deadline stays.
	settleCtx := context.WithoutCancel(ctx)
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		settleCtx, cancel = context.WithDeadline(settleCtx, deadline)
		defer cancel()
	}

	// finish runs even if settle panics (gin's recovery turns the panic into a
	// 500): an entry left in flight would make every retry of this payment
	// wait out its deadline until the process restarts. An aborted attempt is
	// forgotten like an outage, so a retry gets a fresh attempt; if the panic
	// came after a broadcast, the retry's transaction reverts on the used
	// on-chain nonce and no hash reaches the caller for the aborted one.
	result, err := payment.SettleResult{}, errSettlementAborted
	defer func() {
		// Recorded even past the settle deadline: the outcome is what a retry needs.
		if recordErr := s.settlements.finish(context.WithoutCancel(ctx), key, entry, result, err); recordErr != nil {
			s.logger.ErrorContext(ctx, "settlement outcome not recorded: a retry will be verified afresh",
				"error", telemetry.LogError(recordErr))
		}
	}()
	result, err = s.settle(settleCtx, req, entry.reconcile)
	return result, err
}

// errSettlementAborted is the outcome recorded for a settlement that ended
// without one, by a panic.
var errSettlementAborted = errors.New("settlement aborted before it reported an outcome")

// settle runs local policy, then the mechanism.
//
// Local policy runs first — the rate limit and the asset allowlist — because
// once the transaction is broadcast the facilitator has spent gas and the payer
// may have been charged, whatever happens next. A reconcile retry skips it:
// its transaction is already out, and only the mechanism can say how it ended.
func (s *Service) settle(ctx context.Context, req payment.Request, reconcile bool) (payment.SettleResult, error) {
	meta := s.processor.Describe(req)

	if !reconcile {
		if err := s.admit(ctx, meta); err != nil {
			return payment.SettleResult{}, err
		}
	}

	s.logger.InfoContext(ctx, "settlement started",
		"network", telemetry.LogValue(meta.Network),
		"scheme", telemetry.LogValue(meta.Scheme),
		"payer", telemetry.LogValue(meta.Payer),
		"amount", logAmount(meta.Amount))

	start := time.Now()
	result, err := s.processor.Settle(ctx, req)
	s.metrics.Observe(metricSettleDuration, nil, time.Since(start))

	if err != nil {
		s.recordSettleFailure(ctx, meta, err)
		return payment.SettleResult{}, err
	}

	s.metrics.Inc(metricSettlements, telemetry.Labels{
		// meta's network, not the SDK's echo: a v1 payment's echo is the alias.
		"network": s.labels.network.label(cmp.Or(meta.Network, result.Network)),
		"scheme":  s.labels.scheme.label(meta.Scheme),
		"success": "true",
	})
	s.recordPayer(meta)
	// The only point where the transaction hash and the payer are both known —
	// extend here to record settlements in a durable store.
	s.logger.InfoContext(ctx, "payment settled",
		"network", telemetry.LogValue(cmp.Or(meta.Network, result.Network)),
		"scheme", telemetry.LogValue(meta.Scheme),
		"transaction", telemetry.LogValue(result.Transaction),
		"payer", telemetry.LogValue(result.Payer),
	)

	return result, nil
}

// admit applies the rate limit and policy to a payment not yet broadcast.
// A refusal echoes the network as the request named it (a v1 alias stays one).
func (s *Service) admit(ctx context.Context, meta payment.Metadata) error {
	network := cmp.Or(meta.RequestNetwork, meta.Network)
	if s.rateLimited("settle", meta) {
		s.logger.WarnContext(ctx, "settle rate limited",
			"payer", telemetry.LogValue(meta.Payer), "network", telemetry.LogValue(meta.Network))
		return payment.NewSettlementError(
			payment.ReasonRateLimited, "too many requests for this payer", meta.Payer, network, "")
	}

	if reason, message := s.policy.Check(meta); reason != "" {
		s.metrics.Inc(metricRejected, telemetry.Labels{
			"network": s.labels.network.label(meta.Network),
			"reason":  reason,
		})
		s.logger.WarnContext(ctx, "settlement refused by policy",
			"payer", telemetry.LogValue(meta.Payer),
			"network", telemetry.LogValue(meta.Network),
			"asset", telemetry.LogValue(meta.Asset),
			"amount", logAmount(meta.Amount),
			"reason", reason)
		return payment.NewSettlementError(reason, message, meta.Payer, network, "")
	}
	return nil
}

func (s *Service) recordSettleFailure(ctx context.Context, meta payment.Metadata, err error) {
	var failed *payment.SettlementError
	if !errors.As(err, &failed) {
		s.logger.ErrorContext(ctx, "settlement could not be completed",
			"network", telemetry.LogValue(meta.Network),
			"scheme", telemetry.LogValue(meta.Scheme),
			"payer", telemetry.LogValue(meta.Payer),
			"error", telemetry.LogError(err))
		return
	}

	network := cmp.Or(meta.Network, failed.Network) // CAIP-2, also for v1
	s.metrics.Inc(metricSettlements, telemetry.Labels{
		"network": s.labels.network.label(network),
		"scheme":  s.labels.scheme.label(meta.Scheme),
		"success": "false",
	})
	s.metrics.Inc(metricSettleFailures, telemetry.Labels{
		"network": s.labels.network.label(network),
		"reason":  reasonLabel(failed.Reason),
	})
	// Retrying here would re-broadcast a payment that may still land, so the
	// failure is reported rather than recovered.
	s.logger.ErrorContext(ctx, "settlement failed",
		"network", telemetry.LogValue(network),
		"scheme", telemetry.LogValue(meta.Scheme),
		"payer", telemetry.LogValue(cmp.Or(failed.Payer, meta.Payer)),
		"reason", telemetry.LogValue(failed.Reason),
		// The error, not just Message: it carries the mechanism's detail, which
		// is for the log only.
		"error", telemetry.LogError(failed),
		"transaction", telemetry.LogValue(failed.Transaction),
	)
}
