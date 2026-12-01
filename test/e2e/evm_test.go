//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	gethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	x402sdk "github.com/x402-foundation/x402/go/v2"
	"github.com/x402-foundation/x402/go/v2/mechanisms/evm"
	evmclient "github.com/x402-foundation/x402/go/v2/mechanisms/evm/exact/client"
	exactevm "github.com/x402-foundation/x402/go/v2/mechanisms/evm/exact/facilitator"
	evmsigners "github.com/x402-foundation/x402/go/v2/signers/evm"
	"github.com/x402-foundation/x402/go/v2/types"
)

const evmNetwork = "eip155:31337" // anvil's default chain

var (
	tokenABI abi.ABI
	tokenBin []byte
)

func compileToken() error {
	out, err := exec.Command("solc", "--optimize", "--combined-json", "abi,bin", "testdata/TestToken.sol").Output()
	if err != nil {
		return fmt.Errorf("compile TestToken.sol (is solc on PATH? run inside devbox): %w", err)
	}
	var compiled struct {
		Contracts map[string]struct {
			ABI json.RawMessage `json:"abi"`
			Bin string          `json:"bin"`
		} `json:"contracts"`
	}
	if err := json.Unmarshal(out, &compiled); err != nil {
		return fmt.Errorf("parse solc output: %w", err)
	}
	contract, ok := compiled.Contracts["testdata/TestToken.sol:TestToken"]
	if !ok {
		return errors.New("solc output has no TestToken")
	}
	if tokenABI, err = abi.JSON(bytes.NewReader(contract.ABI)); err != nil {
		return fmt.Errorf("parse TestToken ABI: %w", err)
	}
	tokenBin = common.FromHex(contract.Bin)
	return nil
}

// ── Tests ────────────────────────────────────────────────────────────────────

// evmSetup is one anvil chain with a token, a facilitator wallet with gas, a
// buyer holding 1 token, and a seller.
type evmSetup struct {
	chain       *chain
	token       common.Address
	facilitator common.Address
	buyer       common.Address
	payTo       common.Address
	pay         func(amount string) []byte
}

func newEVMSetup(t *testing.T, extraEnv ...string) (*evmSetup, *facilitator) {
	t.Helper()
	s, env := prepareEVM(t)
	// A later entry wins, so extraEnv can override the defaults.
	return s, startFacilitator(t, append(env, extraEnv...)...)
}

// prepareEVM sets up the chain and returns the facilitator environment for it,
// for tests that change how the facilitator reaches the chain before starting
// it.
func prepareEVM(t *testing.T) (*evmSetup, []string) {
	t.Helper()
	c := startChain(t)
	token := c.deployToken()
	key, facilitatorAddr := c.newAccount()
	buyerKey, buyer := newEVMKey(t)
	_, payTo := newEVMKey(t)
	c.mint(token, buyer, 1_000_000)

	s := &evmSetup{
		chain:       c,
		token:       token,
		facilitator: facilitatorAddr,
		buyer:       buyer,
		payTo:       payTo,
		pay: func(amount string) []byte {
			return evmPay(t, buyerKey, evmRequirements(token, payTo, amount))
		},
	}
	return s, []string{
		"EVM_RPC_URLS=" + evmNetwork + "=" + c.url,
		"EVM_PRIVATE_KEY=" + hex.EncodeToString(crypto.FromECDSA(key)),
		"ALLOWED_ASSETS=" + evmNetwork + "/" + token.Hex() + "=1000:10000000",
	}
}

func TestEVMSettle(t *testing.T) {
	t.Parallel()
	s, f := newEVMSetup(t)
	body := s.pay("10000")

	verified := f.verify(body)
	require.True(t, verified.IsValid, verified.InvalidReason)
	assert.True(t, strings.EqualFold(s.buyer.Hex(), verified.Payer))

	// Concurrent retries of one payment: one transaction, every caller gets its hash.
	settled := f.settleOnce(body, 3)

	receipt, err := s.chain.eth.TransactionReceipt(context.Background(), common.HexToHash(settled.Transaction))
	require.NoError(t, err)
	assert.Equal(t, uint64(1), receipt.Status)
	assert.Equal(t, int64(10000), s.chain.balance(s.token, s.payTo))
	assert.Equal(t, int64(990000), s.chain.balance(s.token, s.buyer))
	assert.Equal(t, uint64(1), s.chain.nonce(s.facilitator), "gas paid once")

	// A retry after the fact gets the recorded outcome, not "nonce already used".
	assert.Equal(t, settled, f.settle(body))
	assert.Equal(t, uint64(1), s.chain.nonce(s.facilitator))
	assert.Equal(t, int64(10000), s.chain.balance(s.token, s.payTo))

	// The authorization is spent, so the payment no longer verifies.
	assert.False(t, f.verify(body).IsValid)
}

func TestEVMPolicyRejectsWithoutGas(t *testing.T) {
	t.Parallel()
	s, f := newEVMSetup(t)

	tests := []struct {
		name   string
		body   []byte
		reason string
	}{
		{"above maximum", s.pay("10000001"), "amount_exceeds_limit"},
		{"below minimum", s.pay("999"), "amount_below_minimum"},
		{"asset not allowed", func() []byte {
			other := s.chain.deployToken()
			key, _ := newEVMKey(t)
			return evmPay(t, key, evmRequirements(other, s.payTo, "10000"))
		}(), "asset_not_allowed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { f.refuses(t, tt.body, tt.reason) })
	}
	assert.Equal(t, uint64(0), s.chain.nonce(s.facilitator), "no transaction sent")
}

// A settlement whose receipt never arrives is replaced at the same nonce so it
// stops blocking the wallet. Once the cancellation lands, the caller sees the
// original hash and a failure; the payer is not charged.
func TestEVMStuckSettlementIsCancelled(t *testing.T) {
	t.Parallel()
	s, f := newEVMSetup(t, "RECEIPT_TIMEOUT=2s")
	body := s.pay("10000")

	s.chain.setAutomine(false)
	answer := f.settleAsync(body)
	// The cancellation has replaced the payment in the pool, so mining lands it.
	s.chain.pooled(s.facilitator, s.facilitator)
	s.chain.mine()

	settled := answer()
	require.False(t, settled.Success)
	require.NotEmpty(t, settled.Transaction, "a broadcast settlement reports its hash")
	// Not settlement_pending: the payment was replaced, so there is nothing to wait for.
	assert.Equal(t, exactevm.ErrTransactionFailed, settled.ErrorReason)

	_, err := s.chain.eth.TransactionReceipt(context.Background(), common.HexToHash(settled.Transaction))
	require.ErrorIs(t, err, ethereum.NotFound, "the stuck payment must not land")
	assert.Equal(t, uint64(1), s.chain.nonce(s.facilitator), "nonce consumed by the cancellation")
	assert.Equal(t, int64(0), s.chain.balance(s.token, s.payTo))
	assert.Equal(t, int64(1_000_000), s.chain.balance(s.token, s.buyer))
	assert.Equal(t, false, s.chain.tokenCall(s.token, "authorizationState", s.buyer, authorizationNonce(t, body)))

	// A retry replays the recorded failure instead of broadcasting again.
	assert.Equal(t, settled, f.settle(body))
	s.chain.mine()
	assert.Equal(t, uint64(1), s.chain.nonce(s.facilitator))

	// The wallet is unblocked: the next payment settles.
	s.chain.setAutomine(true)
	next := f.settle(s.pay("20000"))
	require.True(t, next.Success, next.ErrorReason)
	assert.Equal(t, int64(20000), s.chain.balance(s.token, s.payTo))
}

// A fee cap trimmed to MAX_GAS_PRICE_GWEI leaves a cancellation no room under
// the cap to outbid it. It must still be sent, or the stuck nonce blocks every
// later settlement until fees fall.
func TestEVMStuckSettlementAtTheFeeCapIsCancelled(t *testing.T) {
	t.Parallel()
	const maxGwei = 30
	s, f := newEVMSetup(t, "RECEIPT_TIMEOUT=2s", fmt.Sprintf("MAX_GAS_PRICE_GWEI=%d", maxGwei))
	// base + tip fits under 30 gwei, tip + 2×base does not: the cap is trimmed.
	s.chain.do(nil, "anvil_setNextBlockBaseFeePerGas", hexutil.EncodeBig(big.NewInt(20e9)))
	s.chain.mine()
	body := s.pay("10000")

	s.chain.setAutomine(false)
	answer := f.settleAsync(body)
	payment := s.chain.pooled(s.facilitator, s.token)
	s.chain.pooled(s.facilitator, s.facilitator) // the cancellation replaced it
	s.chain.mine()

	settled := answer()
	require.False(t, settled.Success)
	assert.Equal(t, exactevm.ErrTransactionFailed, settled.ErrorReason)
	assert.True(t, strings.EqualFold(payment.Hex(), settled.Transaction))
	assert.Equal(t, uint64(1), s.chain.nonce(s.facilitator), "nonce consumed by the cancellation")
	assert.Equal(t, int64(1_000_000), s.chain.balance(s.token, s.buyer))
	assert.Equal(t, false, s.chain.tokenCall(s.token, "authorizationState", s.buyer, authorizationNonce(t, body)))
}

// The node accepting a cancellation does not settle the race: a block builder
// that already holds the original payment can still mine it. The payer is then
// charged, so the caller must hear that the payment settled.
func TestEVMStuckSettlementLandsAnyway(t *testing.T) {
	t.Parallel()
	s, f := newEVMSetup(t, "RECEIPT_TIMEOUT=2s")
	body := s.pay("10000")

	s.chain.setAutomine(false)
	answer := f.settleAsync(body)
	payment := s.chain.pooled(s.facilitator, s.token)
	raw := s.chain.rawTx(payment) // gone from the pool once replaced
	cancellation := s.chain.pooled(s.facilitator, s.facilitator)

	// Play that builder: leave the cancellation out, include the original.
	s.chain.drop(cancellation)
	s.chain.sendRaw(raw)
	s.chain.mine()

	settled := answer()
	require.True(t, settled.Success, settled.ErrorReason)
	assert.True(t, strings.EqualFold(payment.Hex(), settled.Transaction))
	assert.Equal(t, int64(10000), s.chain.balance(s.token, s.payTo))
	assert.Equal(t, int64(990000), s.chain.balance(s.token, s.buyer))
	assert.Equal(t, uint64(1), s.chain.nonce(s.facilitator), "one transaction landed")
	assert.Equal(t, true, s.chain.tokenCall(s.token, "authorizationState", s.buyer, authorizationNonce(t, body)))

	// A retry replays the success.
	assert.Equal(t, settled, f.settle(body))
}

// MAX_GAS_PRICE_GWEI caps what a transaction pays (base fee + tip), not the
// headroom its fee cap leaves for a rising base fee. A market priced under the
// cap settles, with the fee cap trimmed to it.
func TestEVMFeeCapBelowHeadroom(t *testing.T) {
	t.Parallel()
	const maxGwei = 30
	s, f := newEVMSetup(t, fmt.Sprintf("MAX_GAS_PRICE_GWEI=%d", maxGwei))

	// A base fee of 20 gwei: base + tip fits under 30, but tip + 2×base does not.
	s.chain.do(nil, "anvil_setNextBlockBaseFeePerGas", hexutil.EncodeBig(big.NewInt(20e9)))
	s.chain.mine()

	settled := f.settle(s.pay("10000"))
	require.True(t, settled.Success, settled.ErrorReason)

	tx, _, err := s.chain.eth.TransactionByHash(context.Background(), common.HexToHash(settled.Transaction))
	require.NoError(t, err)
	assert.LessOrEqual(t, tx.GasFeeCap().Cmp(big.NewInt(maxGwei*1e9)), 0, "fee cap %s above the maximum", tx.GasFeeCap())
	assert.Equal(t, uint64(1), s.chain.nonce(s.facilitator))
	assert.Equal(t, int64(10000), s.chain.balance(s.token, s.payTo))
}

// A settlement the node drops, cancellation and all, leaves its nonce unused.
// The wallet must resync instead of numbering every later transaction past the
// gap, where none of them could ever be mined.
func TestEVMDroppedSettlementDoesNotBlockTheWallet(t *testing.T) {
	t.Parallel()
	s, f := newEVMSetup(t, "RECEIPT_TIMEOUT=2s")
	body := s.pay("10000")

	s.chain.setAutomine(false)
	answer := f.settleAsync(body)
	payment := s.chain.pooled(s.facilitator, s.token)
	s.chain.drop(s.chain.pooled(s.facilitator, s.facilitator)) // the cancellation, which replaced it

	settled := answer()
	require.False(t, settled.Success)
	assert.Equal(t, x402sdk.ErrSettlementPending, settled.ErrorReason)
	assert.True(t, strings.EqualFold(payment.Hex(), settled.Transaction))
	assert.Equal(t, uint64(0), s.chain.nonce(s.facilitator), "nothing landed")
	assert.Equal(t, int64(1_000_000), s.chain.balance(s.token, s.buyer))

	s.chain.setAutomine(true)
	next := f.settle(s.pay("20000"))
	require.True(t, next.Success, next.ErrorReason)
	assert.Equal(t, uint64(1), s.chain.nonce(s.facilitator), "the next payment took the free nonce")
	assert.Equal(t, int64(20000), s.chain.balance(s.token, s.payTo))
}

// A pending settlement is not a verdict: the transaction can land after the
// caller was answered. A retry must then hear that the payment settled, with
// the original hash, and must not broadcast again.
func TestEVMPendingSettlementLandsBeforeTheRetry(t *testing.T) {
	t.Parallel()
	s, f := newEVMSetup(t, "RECEIPT_TIMEOUT=2s")
	body := s.pay("10000")

	s.chain.setAutomine(false)
	answer := f.settleAsync(body)
	payment := s.chain.pooled(s.facilitator, s.token)
	raw := s.chain.rawTx(payment) // gone from the pool once replaced
	s.chain.drop(s.chain.pooled(s.facilitator, s.facilitator))

	pending := answer()
	require.False(t, pending.Success)
	require.Equal(t, x402sdk.ErrSettlementPending, pending.ErrorReason)
	require.True(t, strings.EqualFold(payment.Hex(), pending.Transaction))

	// The payment lands after the answer went out: the payer is charged.
	s.chain.sendRaw(raw)
	s.chain.mine()
	assert.Equal(t, int64(990000), s.chain.balance(s.token, s.buyer))

	settled := f.settle(body)
	require.True(t, settled.Success, settled.ErrorReason)
	assert.True(t, strings.EqualFold(payment.Hex(), settled.Transaction), "the retry reports the original transaction")
	s.chain.mine()
	assert.Equal(t, uint64(1), s.chain.nonce(s.facilitator), "the retry broadcast nothing")
	assert.Equal(t, int64(10000), s.chain.balance(s.token, s.payTo))
	assert.Equal(t, true, s.chain.tokenCall(s.token, "authorizationState", s.buyer, authorizationNonce(t, body)))
}

// A send can fail after the node accepted it — a timeout on the reply, a
// dropped connection. Reported as a failure without a hash, it would make a
// retry broadcast a second transaction (gas twice) and tell a charged payer
// the payment failed.
func TestEVMBroadcastErrorAfterAcceptance(t *testing.T) {
	t.Parallel()
	s, env := prepareEVM(t)
	node := newLossyRPC(t, s.chain.url)
	f := startFacilitator(t, append(env, "EVM_RPC_URLS="+evmNetwork+"="+node.URL)...)
	body := s.pay("10000")

	settled := f.settle(body)
	require.Equal(t, 1, node.lost(), "the send's reply was lost")
	require.True(t, settled.Success, settled.ErrorReason)
	assert.Equal(t, uint64(1), s.chain.nonce(s.facilitator), "gas paid once")
	assert.Equal(t, int64(10000), s.chain.balance(s.token, s.payTo))
	assert.Equal(t, int64(990000), s.chain.balance(s.token, s.buyer))

	// A retry replays the success instead of broadcasting again.
	assert.Equal(t, settled, f.settle(body))
	assert.Equal(t, uint64(1), s.chain.nonce(s.facilitator))
}

// The send's reply is lost and every check after it gets no answer either:
// nothing proves the node refused the transaction, so its hash must be kept —
// the receipt wait then finds the payment that charged the payer.
func TestEVMBroadcastChecksUnanswered(t *testing.T) {
	t.Parallel()
	s, env := prepareEVM(t)
	node := newLossyRPC(t, s.chain.url, "eth_getTransactionByHash", "eth_sendRawTransaction")
	f := startFacilitator(t, append(env, "EVM_RPC_URLS="+evmNetwork+"="+node.URL)...)
	body := s.pay("10000")

	settled := f.settle(body)
	require.Equal(t, 1, node.lost(), "the send's reply was lost")
	require.True(t, settled.Success, settled.ErrorReason)
	// The answer names the transaction that was mined: the wallet's only one.
	receipt, err := s.chain.eth.TransactionReceipt(context.Background(), common.HexToHash(settled.Transaction))
	require.NoError(t, err, "the reported hash is not on chain")
	assert.Equal(t, gethtypes.ReceiptStatusSuccessful, receipt.Status)
	assert.Equal(t, uint64(1), s.chain.nonce(s.facilitator), "gas paid once")
	assert.Equal(t, int64(10000), s.chain.balance(s.token, s.payTo))
	assert.Equal(t, true, s.chain.tokenCall(s.token, "authorizationState", s.buyer, authorizationNonce(t, body)))

	assert.Equal(t, settled, f.settle(body))
	assert.Equal(t, uint64(1), s.chain.nonce(s.facilitator))
}

// The send's reply is lost and the payment is mined before the checks; the
// lookup by hash misses it (an index that lags) and the reoffer is refused as
// "nonce too low". That refusal is the payment itself having landed, so its
// hash must be kept.
func TestEVMBroadcastCheckFindsTheNonceUsed(t *testing.T) {
	t.Parallel()
	s, env := prepareEVM(t)
	node := newLossyRPC(t, s.chain.url, "eth_getTransactionByHash")
	f := startFacilitator(t, append(env, "EVM_RPC_URLS="+evmNetwork+"="+node.URL)...)
	body := s.pay("10000")

	settled := f.settle(body)
	require.Equal(t, 1, node.lost(), "the send's reply was lost")
	require.True(t, settled.Success, settled.ErrorReason)
	// The answer names the transaction that was mined: the wallet's only one.
	receipt, err := s.chain.eth.TransactionReceipt(context.Background(), common.HexToHash(settled.Transaction))
	require.NoError(t, err, "the reported hash is not on chain")
	assert.Equal(t, gethtypes.ReceiptStatusSuccessful, receipt.Status)
	assert.Equal(t, uint64(1), s.chain.nonce(s.facilitator), "gas paid once")
	assert.Equal(t, int64(10000), s.chain.balance(s.token, s.payTo))
	assert.Equal(t, true, s.chain.tokenCall(s.token, "authorizationState", s.buyer, authorizationNonce(t, body)))

	assert.Equal(t, settled, f.settle(body))
	assert.Equal(t, uint64(1), s.chain.nonce(s.facilitator))
}

// lossyRPC forwards JSON-RPC to a node, but answers the first
// eth_sendRawTransaction with an error after the node has accepted it, the way
// a reply lost to a timeout looks to the caller. Every later call to one of the
// unanswered methods gets no JSON-RPC answer at all (a 502), the way an
// unreachable node looks.
type lossyRPC struct {
	*httptest.Server
	mu    sync.Mutex
	sends int
}

func newLossyRPC(t *testing.T, upstream string, unanswered ...string) *lossyRPC {
	t.Helper()
	p := &lossyRPC{}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		resp, err := http.Post(upstream, "application/json", bytes.NewReader(body))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		reply, _ := io.ReadAll(resp.Body)

		var call struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.Unmarshal(body, &call)
		switch {
		case call.Method == "eth_sendRawTransaction" && p.drop():
			waitMined(t, upstream, reply) // the reply is lost only after the payment landed
			reply = []byte(`{"jsonrpc":"2.0","id":` + string(call.ID) +
				`,"error":{"code":-32000,"message":"upstream request timeout"}}`)
		case slices.Contains(unanswered, call.Method):
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(reply)
	}))
	t.Cleanup(p.Close)
	return p
}

// waitMined waits until the transaction whose eth_sendRawTransaction reply is
// sendReply has a receipt upstream.
func waitMined(t *testing.T, upstream string, sendReply []byte) {
	var sent struct {
		Result string `json:"result"`
	}
	if json.Unmarshal(sendReply, &sent) != nil || sent.Result == "" {
		return // the node refused it: nothing to wait for
	}
	query := `{"jsonrpc":"2.0","id":1,"method":"eth_getTransactionReceipt","params":["` + sent.Result + `"]}`
	// assert, not require: this runs on the proxy's goroutine.
	assert.Eventually(t, func() bool {
		resp, err := http.Post(upstream, "application/json", strings.NewReader(query))
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		var receipt struct {
			Result json.RawMessage `json:"result"`
		}
		return json.NewDecoder(resp.Body).Decode(&receipt) == nil && string(receipt.Result) != "null" && len(receipt.Result) > 0
	}, 5*time.Second, 50*time.Millisecond, "sent transaction not mined")
}

// drop reports whether to lose this reply: only the first send's.
func (p *lossyRPC) drop() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sends++
	return p.sends == 1
}

// lost is how many replies were lost.
func (p *lossyRPC) lost() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return min(p.sends, 1)
}

// ── Chain ────────────────────────────────────────────────────────────────────

// chain is one anvil instance. Its prefunded, unlocked account deploys and
// mints; the accounts under test get fresh keys.
type chain struct {
	t      *testing.T
	url    string
	rpc    *rpc.Client
	eth    *ethclient.Client
	funder common.Address
}

func startChain(t *testing.T) *chain {
	t.Helper()
	port := freePort(t)
	cmd := exec.Command("anvil", "--port", port, "--silent")
	require.NoError(t, cmd.Start(), "start anvil (is it on PATH? run inside devbox)")
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	url := "http://127.0.0.1:" + port
	client, err := rpc.Dial(url)
	require.NoError(t, err)
	t.Cleanup(client.Close)

	c := &chain{t: t, url: url, rpc: client, eth: ethclient.NewClient(client)}
	waitFor(t, 10*time.Second, "anvil did not come up", func() bool {
		_, err := c.eth.ChainID(context.Background())
		return err == nil
	})

	var accounts []common.Address
	c.do(&accounts, "eth_accounts")
	c.funder = accounts[0]
	return c
}

func (c *chain) do(result any, method string, args ...any) {
	c.t.Helper()
	require.NoError(c.t, c.rpc.CallContext(context.Background(), result, method, args...), method)
}

// newAccount returns a fresh key holding 10 ETH for gas.
func (c *chain) newAccount() (*ecdsa.PrivateKey, common.Address) {
	c.t.Helper()
	key, addr := newEVMKey(c.t)
	c.do(nil, "anvil_setBalance", addr, hexutil.EncodeBig(new(big.Int).Mul(big.NewInt(10), big.NewInt(1e18))))
	return key, addr
}

// send executes a transaction from the funder and returns its receipt. It
// relies on automine.
func (c *chain) send(to *common.Address, data []byte) *gethtypes.Receipt {
	c.t.Helper()
	tx := map[string]any{"from": c.funder, "data": hexutil.Bytes(data)}
	if to != nil {
		tx["to"] = *to
	}
	var hash common.Hash
	c.do(&hash, "eth_sendTransaction", tx)
	var receipt *gethtypes.Receipt
	waitFor(c.t, 5*time.Second, "transaction not mined", func() bool {
		var err error
		receipt, err = c.eth.TransactionReceipt(context.Background(), hash)
		return err == nil
	})
	require.Equal(c.t, gethtypes.ReceiptStatusSuccessful, receipt.Status)
	return receipt
}

func (c *chain) deployToken() common.Address {
	c.t.Helper()
	return c.send(nil, tokenBin).ContractAddress
}

func (c *chain) mint(token, to common.Address, amount int64) {
	c.t.Helper()
	data, err := tokenABI.Pack("mint", to, big.NewInt(amount))
	require.NoError(c.t, err)
	c.send(&token, data)
}

func (c *chain) tokenCall(token common.Address, method string, args ...any) any {
	c.t.Helper()
	data, err := tokenABI.Pack(method, args...)
	require.NoError(c.t, err)
	out, err := c.eth.CallContract(context.Background(), ethereum.CallMsg{To: &token, Data: data}, nil)
	require.NoError(c.t, err)
	values, err := tokenABI.Unpack(method, out)
	require.NoError(c.t, err)
	return values[0]
}

func (c *chain) balance(token, holder common.Address) int64 {
	c.t.Helper()
	return c.tokenCall(token, "balanceOf", holder).(*big.Int).Int64()
}

// nonce is the account's mined transaction count.
func (c *chain) nonce(addr common.Address) uint64 {
	c.t.Helper()
	n, err := c.eth.NonceAt(context.Background(), addr, nil)
	require.NoError(c.t, err)
	return n
}

// setAutomine off leaves transactions in the mempool until mine is called.
func (c *chain) setAutomine(on bool) { c.do(nil, "evm_setAutomine", on) }

func (c *chain) mine() { c.do(nil, "evm_mine") }

// pooled waits until from has a transaction to `to` in the pool, and returns
// its hash.
func (c *chain) pooled(from, to common.Address) common.Hash {
	c.t.Helper()
	var found common.Hash
	waitFor(c.t, 30*time.Second, "transaction never reached the pool", func() bool {
		var pool struct {
			Pending map[string]map[string]struct {
				Hash common.Hash     `json:"hash"`
				To   *common.Address `json:"to"`
			} `json:"pending"`
		}
		c.do(&pool, "txpool_content")
		for sender, txs := range pool.Pending {
			if !strings.EqualFold(sender, from.Hex()) {
				continue
			}
			for _, tx := range txs {
				if tx.To != nil && *tx.To == to {
					found = tx.Hash
					return true
				}
			}
		}
		return false
	})
	return found
}

func (c *chain) rawTx(hash common.Hash) hexutil.Bytes {
	var raw hexutil.Bytes
	c.do(&raw, "eth_getRawTransactionByHash", hash)
	require.NotEmpty(c.t, raw, "raw transaction %s", hash)
	return raw
}

func (c *chain) drop(hash common.Hash) { c.do(nil, "anvil_dropTransaction", hash) }

func (c *chain) sendRaw(raw hexutil.Bytes) { c.do(nil, "eth_sendRawTransaction", raw) }

// ── Payments ─────────────────────────────────────────────────────────────────

func evmRequirements(token, payTo common.Address, amount string) types.PaymentRequirements {
	return types.PaymentRequirements{
		Scheme:            "exact",
		Network:           evmNetwork,
		Asset:             token.Hex(),
		Amount:            amount,
		PayTo:             payTo.Hex(),
		MaxTimeoutSeconds: 60,
		Extra:             map[string]any{"name": "USD Coin", "version": "2"},
	}
}

// evmPay signs an EIP-3009 authorization for req with the SDK's client.
func evmPay(t *testing.T, buyer *ecdsa.PrivateKey, req types.PaymentRequirements) []byte {
	t.Helper()
	signer, err := evmsigners.NewClientSignerFromPrivateKey(hex.EncodeToString(crypto.FromECDSA(buyer)))
	require.NoError(t, err)
	payload, err := evmclient.NewExactEvmScheme(signer, nil).CreatePaymentPayload(context.Background(), req, x402sdk.PaymentPayloadContext{})
	require.NoError(t, err)
	return paymentBody(t, payload, req)
}

// authorizationNonce reads the EIP-3009 nonce back out of a payment body.
func authorizationNonce(t *testing.T, body []byte) common.Hash {
	t.Helper()
	var doc struct {
		PaymentPayload types.PaymentPayload `json:"paymentPayload"`
	}
	require.NoError(t, json.Unmarshal(body, &doc))
	payload, err := evm.PayloadFromMap(doc.PaymentPayload.Payload)
	require.NoError(t, err)
	return common.HexToHash(payload.Authorization.Nonce)
}

func newEVMKey(t *testing.T) (*ecdsa.PrivateKey, common.Address) {
	t.Helper()
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	return key, crypto.PubkeyToAddress(key.PublicKey)
}
