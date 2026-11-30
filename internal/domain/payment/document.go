package payment

import "strings"

// NormalizeAddress lowercases hex addresses so mixed-case (EIP-55 checksummed)
// spellings of one address are treated as the same account. Non-hex identifiers
// such as Solana base58 keys are case-sensitive and left untouched.
func NormalizeAddress(address string) string {
	if strings.HasPrefix(address, "0x") || strings.HasPrefix(address, "0X") {
		return strings.ToLower(address)
	}
	return address
}

// AssetKey identifies one asset on one network, in the form the settlement
// policy is keyed by.
func AssetKey(network, asset string) string {
	return network + "/" + NormalizeAddress(asset)
}
