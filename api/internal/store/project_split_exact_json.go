package store

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"unicode/utf16"
	"unicode/utf8"
)

// Compare one original child with the unwrapped stored fragment. The caller
// owns both inputs and checks the row identity and typed field aliases
// separately. Object keys here are case-sensitive, including in rich text.
func projectSplitExactJSON(ctx context.Context, owner *ResourceRead, left, right []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if owner == nil || owner.closed || owner.store == nil {
		return ErrMetadataRecordQuery
	}
	if len(left) > projectSplitBatchBytes || len(right) > projectSplitBatchBytes {
		return ErrMetadataWorkBudget
	}
	// Cover the syntax scanner's stack even for invalid, deeply nested
	// input. The duplicate-key pass charges its own temporary maps.
	const scratch = 256 << 10
	release, err := owner.retain(ctx, scratch)
	if err != nil {
		return err
	}
	defer release()
	same := bytes.Equal(left, right)
	var work uint64
	for _, raw := range [][]byte{left, right} {
		if !utf8.Valid(raw) || !json.Valid(raw) || !projectSplitPairedEscapes(raw) {
			return errProjectSplitMismatch
		}
		// A nil type uses decoded names at every level. Validate before
		// decoding into maps, which would discard duplicate members.
		if err := projectSplitChildKeys(ctx, owner, raw, nil); err != nil {
			return err
		}
		if same {
			return ctx.Err()
		}
		cost, err := metadataAggregatePayloadJSONWork(ctx, raw)
		if err != nil {
			return err
		}
		work += cost
		if work+scratch > uint64(metadataWorkBytes()) {
			return ErrMetadataWorkBudget
		}
	}

	// Admit both decoded trees together. The payload estimator includes
	// decoder buffers, per-member storage and a per-container allowance
	// for the comparison walk. No decoded value escapes this call.
	releaseTrees, err := owner.retain(ctx, work)
	if err != nil {
		return err
	}
	defer releaseTrees()
	var values [2]any
	for i, raw := range [][]byte{left, right} {
		if err := ctx.Err(); err != nil {
			return err
		}
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		if err := d.Decode(&values[i]); err != nil {
			return errProjectSplitMismatch
		}
	}
	// JSON numbers are now json.Number strings, distinct from both
	// ordinary strings and other spellings of the same numeric value.
	if !reflect.DeepEqual(values[0], values[1]) {
		return errProjectSplitMismatch
	}
	return ctx.Err()
}

// json.Valid checks escape syntax but encoding/json silently replaces lone
// surrogates with U+FFFD. Consume complete escapes so a literal backslash
// followed by u is never interpreted as a Unicode escape.
func projectSplitPairedEscapes(raw []byte) bool {
	for {
		i := bytes.IndexByte(raw, '\\')
		if i < 0 {
			return true
		}
		raw = raw[i+1:]
		if len(raw) == 0 {
			return false
		}
		if raw[0] != 'u' {
			raw = raw[1:]
			continue
		}
		if len(raw) < 5 {
			return false
		}
		high, ok := metadataJSONStringHexRune(raw[1:5])
		if !ok {
			return false
		}
		raw = raw[5:]
		if !utf16.IsSurrogate(high) {
			continue
		}
		if len(raw) < 6 || raw[0] != '\\' || raw[1] != 'u' {
			return false
		}
		low, ok := metadataJSONStringHexRune(raw[2:6])
		if !ok || utf16.DecodeRune(high, low) == utf8.RuneError {
			return false
		}
		raw = raw[6:]
	}
}
