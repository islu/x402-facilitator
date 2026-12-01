package payment

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/islu/x402-facilitator/internal/domain/payment"
)

// settlementLog makes /settle idempotent per payment.
//
// Without it a retry is expensive or wrong either way: one that races the
// first attempt broadcasts a second transaction that reverts (gas spent for
// nothing), and one that arrives after success fails with the mechanism's
// "nonce already used" — telling the resource server a charged payer did not
// pay.
//
// It joins a retry to the attempt still running for the same payment, and
// answers one that comes after from the outcome recorded in the ledger. The
// in-flight attempts live here because joining them is a matter of this
// process; what is remembered after lives in the ledger, whose retention and
// reach (one process, or a store shared by replicas) is the ledger's choice.
type settlementLog struct {
	mu       sync.Mutex
	inFlight map[string]*settlementEntry
	ledger   payment.Ledger
}

// settlementEntry is one payment's settlement: in flight until done closes,
// then its outcome.
type settlementEntry struct {
	done   chan struct{}
	result payment.SettleResult
	err    error
	// reconcile marks a retry of a reconcilable failure: its transaction is
	// already broadcast, so admission checks meant for new payments are skipped.
	reconcile bool
}

func newSettlementLog(ledger payment.Ledger) *settlementLog {
	return &settlementLog{inFlight: map[string]*settlementEntry{}, ledger: ledger}
}

// settlementKey identifies a settlement by its signed payload and the
// requirements it is settled against: a recorded outcome is replayed only to
// the same request, never to one naming another payee or amount, which the
// mechanism would have refused. Both documents are canonicalized so a retry
// that re-serializes them still matches.
func settlementKey(req payment.Request) string {
	h := sha256.New()
	for _, doc := range [][]byte{req.Payload, req.Requirements} {
		h.Write(canonicalJSON(doc))
		h.Write([]byte{0}) // separator: no document contains a NUL byte
	}
	return hex.EncodeToString(h.Sum(nil))
}

// canonicalJSON re-encodes doc with its object keys sorted (encoding/json sorts
// map keys), its spacing dropped and its numbers kept verbatim (json.Number),
// so field order and formatting do not change the key. A document that is not
// a single JSON value is used as is.
//
// Sorting is only sound because payment.NewRequest, which every entry point
// builds its Request with, refuses documents that repeat a member name
// case-insensitively: the SDK resolves such a repeat by order, which sorting
// would erase.
func canonicalJSON(doc []byte) []byte {
	dec := json.NewDecoder(bytes.NewReader(doc))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil || dec.More() {
		return doc
	}
	out, err := json.Marshal(value)
	if err != nil {
		return doc
	}
	return out
}

// begin returns the entry for key and whether the caller is the one that must
// run the settlement. Any other caller waits on the returned entry, which is
// already finished when the ledger holds the payment's outcome — except a
// reconcilable failure, which is not a verdict: its retry leads again, marked
// reconcile.
//
// The in-flight check and the ledger lookup happen under one lock, and finish
// records the outcome before it drops the in-flight entry under the same
// lock: a retry sees either the attempt or its outcome, never neither, so it
// cannot become a second leader for a payment that just settled.
func (l *settlementLog) begin(ctx context.Context, key string) (*settlementEntry, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if entry, ok := l.inFlight[key]; ok {
		return entry, false
	}
	outcome, recorded, err := l.ledger.Outcome(ctx, key)
	if err == nil && recorded && outcome.Failure != nil && outcome.Failure.Reconcilable {
		entry := &settlementEntry{done: make(chan struct{}), reconcile: true}
		l.inFlight[key] = entry
		return entry, true
	}
	if err != nil || recorded {
		// A ledger that cannot be read gives no verdict: answering as if
		// nothing were recorded could broadcast the payment a second time.
		entry := &settlementEntry{done: make(chan struct{}), result: outcome.Result, err: outcome.Err()}
		if err != nil {
			entry.err = fmt.Errorf("read settlement ledger: %w", err)
		}
		close(entry.done)
		return entry, false
	}
	entry := &settlementEntry{done: make(chan struct{})}
	l.inFlight[key] = entry
	return entry, true
}

// finish releases waiters and records the outcome, if it is one to keep.
//
// Only outcomes that must not be repeated are kept: a success, or a failure
// after a transaction was broadcast. Anything else — a policy refusal, an RPC
// outage before broadcast — is forgotten, so a retry gets a fresh attempt.
//
// A reconcilable failure (broadcast, not confirmed in time, and the mechanism
// can pick it up again) is kept but not replayed (see begin): replaying it
// would tell a payer charged by a late confirmation that the payment never
// settled. Its retry goes to the mechanism, past the rate limit and policy —
// a quota used up since must not hide a transaction already sent — and the
// mechanism waits on the broadcast transaction, kept in the ledger's pending
// records, instead of sending another; the retry sees the original hash,
// settled or still pending. A pending failure the mechanism cannot reconcile
// is replayed: a retry would broadcast a second transaction.
//
// ponytail: the reconcilable mark lives as long as an outcome
// (ledger.OutcomeRetention), not as long as the pending record; a retry after
// it is admitted like a new payment again. Keep it with the pending record if
// retries that late matter.
//
// The error is the ledger's, when it could not record: the waiters already
// have their answer, but a later retry will not find it.
func (l *settlementLog) finish(ctx context.Context, key string, entry *settlementEntry, result payment.SettleResult, err error) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	entry.result, entry.err = result, err
	close(entry.done)
	defer delete(l.inFlight, key)

	var failed *payment.SettlementError
	switch {
	case err == nil:
		return l.ledger.RecordOutcome(ctx, key, payment.Outcome{Result: result})
	case errors.As(err, &failed) && failed.Transaction != "":
		return l.ledger.RecordOutcome(ctx, key, payment.Outcome{Failure: failed})
	default:
		return nil
	}
}

// wait blocks until the entry's settlement finishes or ctx ends.
func (e *settlementEntry) wait(ctx context.Context) (payment.SettleResult, error) {
	select {
	case <-e.done:
		return e.result, e.err
	case <-ctx.Done():
		return payment.SettleResult{}, ctx.Err()
	}
}
