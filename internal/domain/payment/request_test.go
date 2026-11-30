package payment

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_NewRequest(t *testing.T) {
	tests := []struct {
		name         string
		payload      string
		requirements string
		wantErr      string
	}{
		{name: "both documents", payload: `{"x402Version":2}`, requirements: `{"scheme":"exact"}`},
		{name: "no payload", requirements: `{"scheme":"exact"}`, wantErr: "paymentPayload is required"},
		{name: "no requirements", payload: `{"x402Version":2}`, wantErr: "paymentRequirements is required"},
		{
			name:         "an ambiguous document names its field",
			payload:      `{"x402Version":2}`,
			requirements: `{"asset":"0xa","Asset":"0xb"}`,
			wantErr:      `paymentRequirements repeats the member name "Asset"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, err := NewRequest([]byte(tt.payload), []byte(tt.requirements))
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.payload, string(req.Payload))
			assert.Equal(t, tt.requirements, string(req.Requirements))
		})
	}
}

func Test_checkMemberNames(t *testing.T) {
	tests := []struct {
		name string
		doc  string
		// wantErr is the refusal, or empty for a document that passes.
		wantErr string
	}{
		{name: "distinct names", doc: `{"asset":"0xa","amount":"1","extra":{"name":"USDC"}}`},
		{
			// The SDK's struct decoding takes the last spelling, so the order of
			// these members decides which asset is settled.
			name:    "a case variant at the top level",
			doc:     `{"asset":"0xa","Asset":"0xb"}`,
			wantErr: `repeats the member name "Asset"`,
		},
		{
			name:    "an exact repeat",
			doc:     `{"amount":"1","amount":"2"}`,
			wantErr: `repeats the member name "amount"`,
		},
		{
			name:    "a case variant nested in an array of objects",
			doc:     `{"accepted":[{"payTo":"0xa"},{"payTo":"0xb","PAYTO":"0xc"}]}`,
			wantErr: `repeats the member name "PAYTO"`,
		},
		{
			// encoding/json folds Unicode case too: K is KELVIN SIGN.
			name:    "a Unicode case variant",
			doc:     `{"kind":"a","Kind":"b"}`,
			wantErr: `repeats the member name "Kind"`,
		},
		{
			// 1e1000 is valid JSON but overflows a float64; scanning must not
			// stop there and miss the repeat after it.
			name:    "a repeat after a number too large for a float64",
			doc:     `{"padding":1e1000,"amount":"2","Amount":"1"}`,
			wantErr: `repeats the member name "Amount"`,
		},
		{
			name:    "the same repeat in the other order",
			doc:     `{"padding":1e1000,"Amount":"1","amount":"2"}`,
			wantErr: `repeats the member name "amount"`,
		},
		{
			// Whatever stops the scan, the document is refused, not passed.
			name:    "a document the scan cannot finish",
			doc:     `{"amount":"1","asset":`,
			wantErr: "cannot be read: it ends inside an object or array",
		},
		{
			name: "one name in separate objects",
			doc:  `{"payload":{"from":"0xa"},"authorization":{"from":"0xb"}}`,
		},
		{
			name: "a value that spells an earlier name",
			doc:  `{"asset":"asset","list":["asset","Asset"]}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkMemberNames([]byte(tt.doc))

			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.EqualError(t, err, tt.wantErr)
		})
	}
}
