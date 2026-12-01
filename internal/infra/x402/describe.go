package x402

import (
	"cmp"
	"encoding/json"
	"math/big"

	"github.com/x402-foundation/x402/go/v2/types"

	"github.com/islu/x402-facilitator/internal/domain/payment"
)

// payerPaths are the payload locations that hold the paying address, in the
// order they are tried. EVM exact uses EIP-3009 authorizations; exact and upto
// Permit2 use a permit2Authorization; some payloads carry a bare payer.
var payerPaths = [][]string{
	{"authorization", "from"},
	{"permit2Authorization", "from"},
	{"payer"},
	{"from"},
}

// Describe reads a request's Metadata with the SDK's own decoders — the
// version detection and the v1/v2 document types Settle uses — so the policy
// judges the asset and amount that will actually be settled: encoding/json's
// case-insensitive, last-wins field matching included, and the amount field
// the version settles (v1 maxAmountRequired, v2 amount).
//
// It is forgiving: a document it cannot read still reaches the mechanism,
// which rejects it with a precise reason. The requirements document wins over
// the payload's copy of the same field, since settlement is measured against
// it. A v1 network alias is reported as its CAIP-2 network, and kept as
// RequestNetwork.
func (p *Processor) Describe(req payment.Request) payment.Metadata {
	version, _ := types.DetectVersion(req.Payload)

	var scheme, network, asset, amount string
	if version == 1 {
		if r, err := types.ToPaymentRequirementsV1(req.Requirements); err == nil {
			scheme, network, asset, amount = r.Scheme, r.Network, r.Asset, r.MaxAmountRequired
		}
		if doc, err := types.ToPaymentPayloadV1(req.Payload); err == nil {
			scheme, network = cmp.Or(scheme, doc.Scheme), cmp.Or(network, doc.Network)
		}
	} else {
		if r, err := types.ToPaymentRequirements(req.Requirements); err == nil {
			scheme, network, asset, amount = r.Scheme, r.Network, r.Asset, r.Amount
		}
		if doc, err := types.ToPaymentPayload(req.Payload); err == nil {
			scheme = cmp.Or(scheme, doc.Accepted.Scheme)
			network = cmp.Or(network, doc.Accepted.Network)
			asset = cmp.Or(asset, doc.Accepted.Asset)
			amount = cmp.Or(amount, doc.Accepted.Amount)
		}
	}

	// The payer sits in the scheme-specific "payload" object, which the SDK too
	// keeps as a plain map, so it is read from the raw document: a payload the
	// typed decoders refuse (no valid accepted network) still names the payer
	// its rate limit applies to. The root is searched too, for callers that
	// hand over the inner object directly.
	root := decodeObject(req.Payload)
	inner, _ := root["payload"].(map[string]any)

	canonical := network
	if version == 1 { // aliases are v1 names; a v2 network is already CAIP-2
		canonical = cmp.Or(p.caip2[network], network)
	}
	meta := payment.Metadata{
		Version:        version,
		Scheme:         scheme,
		Network:        canonical,
		RequestNetwork: network,
		Asset:          payment.NormalizeAddress(asset),
		Payer:          payment.NormalizeAddress(lookupPayer(inner, root)),
	}
	if parsed, ok := new(big.Int).SetString(amount, 10); ok {
		meta.Amount = parsed
	}
	return meta
}

func decodeObject(raw []byte) map[string]any {
	var out map[string]any
	if json.Unmarshal(raw, &out) != nil {
		return nil
	}
	return out
}

// lookupPayer searches each source in order for a known payer location.
func lookupPayer(sources ...map[string]any) string {
	for _, source := range sources {
		for _, path := range payerPaths {
			if value, ok := stringAtPath(source, path); ok {
				return value
			}
		}
	}
	return ""
}

func stringAtPath(doc map[string]any, path []string) (string, bool) {
	current := doc
	for i, key := range path {
		value, ok := current[key]
		if !ok {
			return "", false
		}
		if i == len(path)-1 {
			str, isString := value.(string)
			return str, isString && str != ""
		}
		if current, ok = value.(map[string]any); !ok {
			return "", false
		}
	}
	return "", false
}
