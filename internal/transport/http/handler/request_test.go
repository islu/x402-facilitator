package handler

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"
)

// An ambiguous document is refused before it reaches the use case, where the
// settlement log would key it.
func Test_AmbiguousDocumentRefused(t *testing.T) {
	ctrl := gomock.NewController(t)
	router, _ := newTestRouter(ctrl) // the processor expects no call
	body := `{
  "x402Version": 2,
  "paymentPayload": {"x402Version": 2, "payload": {"authorization": {"from": "0xabc"}}},
  "paymentRequirements": {"scheme": "exact", "network": "eip155:84532", "asset": "0xb", "Asset": "0xa", "amount": "1000"}
}`

	for _, path := range []string{"/verify", "/settle"} {
		rec := post(t, router, path, body)

		assert.Equal(t, http.StatusBadRequest, rec.Code, path)
		assert.Contains(t, rec.Body.String(), `paymentRequirements repeats the member name \"Asset\"`, path)
	}
}
