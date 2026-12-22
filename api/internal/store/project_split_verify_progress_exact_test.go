package store

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSplitExactProgress(t *testing.T) {
	ctx := t.Context()
	owner := &ResourceRead{store: &SQLiteStore{}}
	defer owner.Close()
	for _, tc := range []struct {
		raw    string
		mask   uint8
		reject bool
	}{
		{`{}`, 0, false},
		{`{"scopeHistory":[],"completedScopeHistory":null,"_flowProgressCompact":false}`, 38, false},
		{`{"issueCountHistory":null,"scopeHistory":null,"completedScopeHistory":null,"inProgressScopeHistory":null,"progressHistory":null,"_flowProgressCompact":true}`, 63, false},
		{`{"progressHistory":[{"date":"0001-01-01T00:00:00Z","value":-0}]}`, 16, false},
		{`{"progressHistory":[{"date":"0001-01-01T00:00:00Z","value":9007199254740993}]}`, 0, true},
		{`{"progressHistory":[{"date":"0001-01-01T00:00:00Z","value":0,"future":null}]}`, 0, true},
		{`{"_flowProgressCompact":null}`, 0, true},
	} {
		raw := []byte(tc.raw)
		fields, err := projectSplitBackfillFields(ctx, legacySessionJSONPart{input: bytes.NewReader(raw), size: int64(len(raw))})
		if err != nil {
			t.Fatal(err)
		}
		p := domain.Project{ID: "p"}
		if _, err := decodeProjectBackfillProgress(ctx, owner, fields, &p); err != nil {
			t.Fatal(err)
		}
		got, err := projectSplitExactProgress(ctx, owner, fields, &p)
		if got != tc.mask || tc.reject && !errors.Is(err, errProjectSplitMismatch) || !tc.reject && err != nil {
			t.Fatalf("%s mask=%d err=%v", tc.raw, got, err)
		}
	}
	p := domain.Project{ID: "p", ScopeHistory: []domain.ProjectProgressHistoryPoint{}}
	if _, err := projectSplitExactProgress(ctx, owner, nil, &p); !errors.Is(err, errProjectSplitMismatch) {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := projectSplitExactProgress(canceled, owner, nil, &p); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
