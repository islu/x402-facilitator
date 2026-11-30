package payment

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"
)

// NewRequest builds a Request from the two raw payment documents, refusing
// any a caller cannot mean: a missing document, or one that repeats a member
// name (see checkMemberNames).
//
// Every entry point builds its Request here. The settlement log keys a payment
// by its documents with member names sorted, which is only sound for documents
// this has accepted. An error is the caller's fault, never the facilitator's.
func NewRequest(payload, requirements []byte) (Request, error) {
	docs := []struct {
		field string
		doc   []byte
	}{
		{"paymentPayload", payload},
		{"paymentRequirements", requirements},
	}
	for _, d := range docs {
		if len(d.doc) == 0 {
			return Request{}, fmt.Errorf("%s is required", d.field)
		}
	}
	for _, d := range docs {
		if err := checkMemberNames(d.doc); err != nil {
			return Request{}, fmt.Errorf("%s %w", d.field, err)
		}
	}
	return Request{Payload: payload, Requirements: requirements}, nil
}

// checkMemberNames refuses doc if a member name repeats within one of its
// objects, compared the way encoding/json matches a member to a struct field:
// case insensitively.
//
// The SDK decodes the documents into structs, where {"asset":"A","Asset":"B"}
// silently resolves to its last spelling, so the same members in another order
// are another payment. Anything that reads the document by other rules (the
// settlement key sorts member names) would then take two payments for one.
// No client means anything by such a document, so it is refused here, once,
// for every reader downstream. A document the scan cannot finish is refused
// too, rather than passed unchecked.
func checkMemberNames(doc []byte) error {
	dec := json.NewDecoder(bytes.NewReader(doc))
	// Numbers stay text: a valid 1e1000 overflows a float64 and would end the
	// scan before the members after it.
	dec.UseNumber()
	// One entry per open container: an object's member names so far, or nil
	// for an array.
	var open []map[string]bool
	expectName := false
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			if len(open) > 0 { // Token reports a document cut off inside a container as a plain EOF
				return errors.New("cannot be read: it ends inside an object or array")
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("cannot be read: %w", err)
		}
		if name, ok := tok.(string); ok && expectName {
			folded := foldName(name)
			if open[len(open)-1][folded] {
				return fmt.Errorf("repeats the member name %q", name)
			}
			open[len(open)-1][folded] = true
			expectName = false
			continue
		}
		switch tok {
		case json.Delim('{'):
			open = append(open, map[string]bool{})
			expectName = true
			continue
		case json.Delim('['):
			open = append(open, nil)
			continue
		case json.Delim('}'), json.Delim(']'):
			open = open[:len(open)-1]
		}
		// A value just ended, a scalar or a closed container: inside an object,
		// a member name or '}' comes next.
		expectName = len(open) > 0 && open[len(open)-1] != nil
	}
}

// foldName maps every case variant of name to one key: each rune becomes the
// smallest rune of its Unicode simple-folding orbit, so foldName(a) ==
// foldName(b) exactly when strings.EqualFold(a, b), the rule encoding/json uses.
func foldName(name string) string {
	return strings.Map(func(r rune) rune {
		smallest := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			smallest = min(smallest, f)
		}
		return smallest
	}, name)
}
