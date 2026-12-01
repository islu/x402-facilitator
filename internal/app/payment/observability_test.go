package payment

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/islu/x402-facilitator/internal/domain/payment"
	"github.com/islu/x402-facilitator/internal/domain/telemetry"
)

// requestFor builds a v2 payment whose kind and payer are whatever the caller
// says, the way an untrusted client can.
func requestFor(t *testing.T, scheme, network, payer string) payment.Request {
	t.Helper()

	requirements := map[string]any{"scheme": scheme, "network": network, "amount": "1000", "asset": testAsset}
	payload, err := json.Marshal(map[string]any{
		"x402Version": 2,
		"accepted":    requirements,
		"payload":     map[string]any{"authorization": map[string]any{"from": payer}},
	})
	require.NoError(t, err)
	raw, err := json.Marshal(requirements)
	require.NoError(t, err)
	return payment.Request{Payload: payload, Requirements: raw}
}

// Network and scheme come from the request body; as metric labels they would
// let any caller add a time series per request.
func Test_MetricLabels_UnsupportedKind(t *testing.T) {
	const network, scheme = "made-up:1", "made-up-scheme"

	tests := []struct {
		name string
		run  func(*testing.T, serviceDeps)
		want map[string]telemetry.Labels
	}{
		{
			name: "a rejected verification",
			run: func(t *testing.T, d serviceDeps) {
				d.processor.EXPECT().Verify(gomock.Any(), gomock.Any()).
					Return(payment.VerifyResult{}, payment.NewVerificationError("unsupported_scheme", "", ""))
				_, err := newService(d).VerifyPayment(context.Background(), requestFor(t, scheme, network, testPayer))
				require.Error(t, err)
			},
			want: map[string]telemetry.Labels{
				metricVerifications:  {"network": otherLabel, "scheme": otherLabel, "valid": "false"},
				metricVerifyFailures: {"network": otherLabel, "reason": "unsupported_scheme"},
			},
		},
		{
			name: "a failed settlement",
			run: func(t *testing.T, d serviceDeps) {
				d.processor.EXPECT().Settle(gomock.Any(), gomock.Any()).
					Return(payment.SettleResult{}, payment.NewSettlementError("unsupported_scheme", "", "", "", ""))
				_, err := newService(d).SettlePayment(context.Background(), requestFor(t, scheme, network, testPayer))
				require.Error(t, err)
			},
			want: map[string]telemetry.Labels{
				metricSettlements:    {"network": otherLabel, "scheme": otherLabel, "success": "false"},
				metricSettleFailures: {"network": otherLabel, "reason": "unsupported_scheme"},
			},
		},
		{
			name: "a settlement refused by policy",
			run: func(t *testing.T, d serviceDeps) {
				d.policy = ceilingPolicy(1)
				_, err := newService(d).SettlePayment(context.Background(), requestFor(t, scheme, network, testPayer))
				require.Error(t, err)
			},
			want: map[string]telemetry.Labels{
				metricRejected: {"network": otherLabel, "reason": payment.ReasonAssetNotAllowed},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deps := newServiceDeps(gomock.NewController(t))
			metrics := newRecordingRecorder()
			deps.metrics = metrics

			tt.run(t, deps)

			for name, labels := range tt.want {
				assert.Equal(t, 1, metrics.count(name, labels), "metric %s%v", name, labels)
			}
			for k := range metrics.counters {
				assert.NotContains(t, k, network, "the request's network reached a label")
				assert.NotContains(t, k, scheme, "the request's scheme reached a label")
			}
		})
	}
}

func Test_NewService_LabelsSupportedKinds(t *testing.T) {
	ctrl := gomock.NewController(t)
	deps := newServiceDeps(ctrl)
	deps.processor.EXPECT().Supported(gomock.Any()).Return(testSupported)

	s := NewService(deps.processor, deps.limiter, deps.metrics, deps.policy, newTestLedger(), deps.logger)

	assert.Equal(t, testNetwork, s.labels.network.label(testNetwork))
	assert.Equal(t, testScheme, s.labels.scheme.label(testScheme))
	assert.Equal(t, otherLabel, s.labels.network.label("eip155:1"))
	assert.Equal(t, otherLabel, s.labels.scheme.label("upto"))
}

// slog already escapes line breaks; what a request field could still do is
// flood the log, one capped field at a time.
func Test_Logs_RequestFieldsAreCapped(t *testing.T) {
	huge := "0x" + strings.Repeat("a", 64*1024)

	var buf bytes.Buffer
	deps := newServiceDeps(gomock.NewController(t))
	deps.logger = slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	deps.processor.EXPECT().Verify(gomock.Any(), gomock.Any()).
		Return(payment.VerifyResult{}, payment.NewVerificationError("invalid_signature", "bad signature for "+huge, ""))

	_, err := newService(deps).VerifyPayment(context.Background(), requestFor(t, huge, huge, huge))
	require.Error(t, err)

	assert.NotEmpty(t, buf.String())
	assert.NotContains(t, buf.String(), strings.Repeat("a", 4096), "a request field reached the log uncapped")
}
