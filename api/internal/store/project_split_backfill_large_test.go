package store

import (
	"errors"
	"strings"
	"testing"
)

func TestProjectSplitBackfillLargeIndexBounds(t *testing.T) {
	part := func(raw string) legacySessionJSONPart {
		return legacySessionJSONPart{input: strings.NewReader(raw), size: int64(len(raw))}
	}
	ctx := t.Context()
	// A store with no process-wide work pool still has a per-index bound.
	l := &largeProjectBackfill{owner: &ResourceRead{store: &SQLiteStore{}}}
	defer l.close()
	const slot = 256
	remaining := uint64(2 * (slot + 768 + 128))
	if _, err := l.indexParts(ctx, part("[{},{},{}]"), slot, &remaining); !errors.Is(err, ErrMetadataWorkBudget) || remaining != 0 {
		t.Fatalf("index limit ignored: remaining=%d err=%v", remaining, err)
	}
	remaining = uint64((slot + 768 + 128) * 256)
	if parts, err := l.indexParts(ctx, part("[{}]"), slot, &remaining); err != nil || len(parts) != 1 {
		t.Fatalf("first array: %v", err)
	}
	if _, err := l.indexParts(ctx, part("[{}]"), slot, &remaining); !errors.Is(err, ErrMetadataWorkBudget) {
		t.Fatalf("forgot prior reservations: %v", err)
	}
	if parts, err := l.indexParts(ctx, part("null"), slot, &remaining); err != nil || parts != nil {
		t.Fatalf("null array: %v", err)
	}
	names := strings.Repeat("x", 512)
	raw := "{\"" + names + "\":false,\"id\":\"" + strings.Repeat("\\u0061", 191) + "\"}"
	fields, err := projectBackfillFields(ctx, part(raw), "id")
	if err != nil || len(fields) != 1 {
		t.Fatalf("unexpected retained fields: %d err=%v", len(fields), err)
	}
	if id, err := projectBackfillID(fields["id"]); err != nil || id != strings.Repeat("a", 191) {
		t.Fatalf("escaped ID: %v", err)
	}
	if _, err := projectBackfillFields(ctx, part(`{"id":"one","ID":"two"}`), "id"); !errors.Is(err, errProjectChildRows) {
		t.Fatalf("duplicate identity: %v", err)
	}
	if _, err := projectBackfillID(part(strings.Repeat("x", 191*6+3))); !errors.Is(err, errProjectChildRows) {
		t.Fatalf("oversized identity: %v", err)
	}
}
