package payment

import (
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"math/big"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/mock/gomock"

	"github.com/islu/x402-facilitator/internal/domain/payment"
	"github.com/islu/x402-facilitator/internal/domain/ratelimit"
	"github.com/islu/x402-facilitator/internal/domain/telemetry"
	mocks "github.com/islu/x402-facilitator/internal/mocks/domain"
)

// test data
const (
	testPayer   = "0xabcdef0123456789012345678901234567890123"
	testNetwork = "eip155:84532"
	testScheme  = "exact"
	testAsset   = "0x036cbd53842c5426634e7929541ec2318f3dcf7e"
)

// testSupported is the processor's registration in these tests: the kind
// evmRequest pays with.
var testSupported = payment.Supported{Kinds: []payment.Kind{
	{Version: 2, Scheme: testScheme, Network: testNetwork},
}}

type serviceDeps struct {
	processor *mocks.MockProcessor
	limiter   ratelimit.Limiter
	metrics   telemetry.Recorder
	policy    payment.Policy
	logger    *slog.Logger
}

func newServiceDeps(ctrl *gomock.Controller) serviceDeps {
	processor := mocks.NewMockProcessor(ctrl)
	processor.EXPECT().Describe(gomock.Any()).DoAndReturn(describe).AnyTimes()
	return serviceDeps{
		processor: processor,
		limiter:   disabledLimiter{},
		metrics:   discardRecorder{},
		policy:    payment.Policy{},
		logger:    slog.New(slog.DiscardHandler),
	}
}

func newService(deps serviceDeps) *Service {
	return &Service{
		processor:   deps.processor,
		limiter:     deps.limiter,
		metrics:     deps.metrics,
		policy:      deps.policy,
		logger:      deps.logger,
		settlements: newSettlementLog(newTestLedger()),
		labels:      newKindLabels(testSupported),
	}
}

// evmRequest builds a v2 EVM exact payment from testPayer for the given amount.
func evmRequest(t *testing.T, amount string) payment.Request {
	t.Helper()

	payload, err := json.Marshal(map[string]any{
		"x402Version": 2,
		"accepted": map[string]any{
			"scheme":  testScheme,
			"network": testNetwork,
			"amount":  amount,
			"asset":   testAsset,
		},
		"payload": map[string]any{
			"signature":     "0xsig",
			"authorization": map[string]any{"from": testPayer},
		},
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	requirements, err := json.Marshal(map[string]any{
		"scheme":  testScheme,
		"network": testNetwork,
		"amount":  amount,
		"asset":   testAsset,
	})
	if err != nil {
		t.Fatalf("marshal requirements: %v", err)
	}

	return payment.Request{Payload: payload, Requirements: requirements}
}

// testLedger is a Ledger without retention, for the settlement log's tests.
// The real one, with its retention, is infra/ledger's.
type testLedger struct {
	mu       sync.Mutex
	outcomes map[string]payment.Outcome
}

func newTestLedger() *testLedger { return &testLedger{outcomes: map[string]payment.Outcome{}} }

func (l *testLedger) Outcome(_ context.Context, key string) (payment.Outcome, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	o, ok := l.outcomes[key]
	return o, ok, nil
}

func (l *testLedger) RecordOutcome(_ context.Context, key string, o payment.Outcome) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.outcomes[key] = o
	return nil
}

// The pending records belong to the mechanism, which these tests mock.
func (*testLedger) Pending(context.Context, string) (string, bool, error) { return "", false, nil }
func (*testLedger) RecordPending(context.Context, string, string) error   { return nil }
func (*testLedger) ForgetPending(context.Context, string) error           { return nil }
func (*testLedger) ForgetPendingTransaction(context.Context, string) error {
	return nil
}

// describe stands in for Processor.Describe on the documents these tests
// build: the requirements' kind, asset and amount, and the EIP-3009 payer. The
// real decoding is infra/x402's, tested there.
func describe(req payment.Request) payment.Metadata {
	var requirements struct {
		Scheme, Network, Asset, Amount string
	}
	var payload struct {
		X402Version int `json:"x402Version"`
		Payload     struct {
			Authorization struct {
				From string `json:"from"`
			} `json:"authorization"`
		} `json:"payload"`
	}
	_ = json.Unmarshal(req.Requirements, &requirements)
	_ = json.Unmarshal(req.Payload, &payload)
	meta := payment.Metadata{
		Version: payload.X402Version,
		Scheme:  requirements.Scheme,
		Network: requirements.Network,
		Asset:   payment.NormalizeAddress(requirements.Asset),
		Payer:   payment.NormalizeAddress(payload.Payload.Authorization.From),
	}
	meta.Amount, _ = new(big.Int).SetString(requirements.Amount, 10)
	return meta
}

// disabledLimiter is the default: tests that care about rate limiting install
// countingLimiter instead.
type disabledLimiter struct{}

func (disabledLimiter) Allow(string) bool    { return true }
func (disabledLimiter) Exceeded(string) bool { return false }

// countingLimiter allows the first n recorded calls.
type countingLimiter struct {
	remaining int
}

func (l *countingLimiter) Allow(string) bool {
	if l.remaining <= 0 {
		return false
	}
	l.remaining--
	return true
}

func (l *countingLimiter) Exceeded(string) bool { return l.remaining <= 0 }

// discardRecorder drops metrics; tests that assert on them use recordingRecorder.
type discardRecorder struct{}

func (discardRecorder) Inc(string, telemetry.Labels)                    {}
func (discardRecorder) SetGauge(string, telemetry.Labels, float64)      {}
func (discardRecorder) Observe(string, telemetry.Labels, time.Duration) {}
func (discardRecorder) Describe(string, string)                         {}

// recordingRecorder captures counter increments keyed by name and labels.
type recordingRecorder struct {
	counters map[string]int
	observed []string
}

func newRecordingRecorder() *recordingRecorder {
	return &recordingRecorder{counters: map[string]int{}}
}

func (r *recordingRecorder) Inc(name string, labels telemetry.Labels) {
	r.counters[key(name, labels)]++
}

func (r *recordingRecorder) SetGauge(name string, labels telemetry.Labels, _ float64) {
	r.counters[key(name, labels)]++
}

func (r *recordingRecorder) Observe(name string, _ telemetry.Labels, _ time.Duration) {
	r.observed = append(r.observed, name)
}

func (r *recordingRecorder) Describe(string, string) {}

func (r *recordingRecorder) count(name string, labels telemetry.Labels) int {
	return r.counters[key(name, labels)]
}

func key(name string, labels telemetry.Labels) string {
	var b strings.Builder
	b.WriteString(name)
	for _, k := range slices.Sorted(maps.Keys(labels)) {
		b.WriteString("|" + k + "=" + labels[k])
	}
	return b.String()
}
