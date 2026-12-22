package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSplitVerifyExactChild(t *testing.T) {
	ctx := t.Context()
	p := domain.Project{
		ID:                   "p<&",
		Comments:             []domain.Comment{{ID: "x\"<&"}, {ID: "c", BodyData: map[string]any{"projectPreviousId": "keep"}}},
		DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "r", Author: domain.User{ID: "person"}}, {ID: "old"}},
		Milestones:           []domain.ProjectMilestone{{ID: strings.Repeat("m", 191), DescriptionRevisions: []domain.ProjectDescriptionRevision{{ID: "nested"}}}},
	}
	part := func(raw []byte) legacySessionJSONPart {
		return legacySessionJSONPart{input: bytes.NewReader(append([]byte("prefix"), raw...)), start: 6, size: int64(len(raw))}
	}
	for _, tc := range []struct {
		kind  string
		index int
		value any
	}{
		{projectCommentKind, 1, p.Comments[1]},
		{projectRevisionKind, 0, p.DescriptionRevisions[0]},
		{projectMilestoneField, 0, p.Milestones[0]},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			owner := &ResourceRead{store: &SQLiteStore{}}
			defer owner.Close()
			raw, err := json.Marshal(tc.value)
			if err != nil {
				t.Fatal(err)
			}
			parts := make([]legacySessionJSONPart, tc.index+1)
			parts[tc.index] = part(raw)
			l := largeProjectBackfill{workspace: "w", owner: owner, child: p, parts: map[string][]legacySessionJSONPart{tc.kind: parts}}
			// This unit test uses the bytes the SQL equality check must
			// prove. No successful comparison alone certifies a snapshot.
			row, err := l.expectedRow(ctx, tc.kind, tc.index, owner)
			if err != nil {
				t.Fatal(err)
			}
			check := func(original []byte, actual contentRecordRow, want error) {
				t.Helper()
				parts[tc.index] = part(original)
				if err := l.verifyExactChild(ctx, tc.kind, tc.index, actual); !errors.Is(err, want) {
					t.Fatalf("want %v, got %v", want, err)
				}
			}
			check(raw, row, nil)
			check(append([]byte("{  "), raw[1:]...), row, nil)
			check(append([]byte(`{"future":null,`), raw[1:]...), row, errProjectSplitMismatch)
			bad := row
			bad.raw = append([]byte(`{"future":null,`), row.raw[1:]...)
			check(raw, bad, errProjectSplitMismatch)
			bad = row
			bad.id = "other"
			check(raw, bad, errProjectSplitMismatch)
			bad = row
			if tc.kind == projectMilestoneField {
				bad.raw = bytes.Replace(row.raw, []byte(`"milestoneProjectId"`), []byte(`"projectId"`), 1)
				check(bytes.Replace(raw, []byte(`"nested"`), []byte(`"stale"`), 1), row, errProjectSplitMismatch)
			} else {
				bad.raw = bytes.Replace(row.raw, []byte(`,"projectPreviousId":`), []byte(`,"projectPreviousId":"wrong","discard":`), 1)
				wrong := row
				wrong.resource = "other"
				check(raw, wrong, errProjectSplitMismatch)
			}
			check(raw, bad, errProjectSplitMismatch)
		})
	}
}

func TestProjectSplitVerifyExactChildLoss(t *testing.T) {
	ctx := t.Context()
	budget := newMetadataWorkBudget(8 << 20)
	owner := &ResourceRead{store: &SQLiteStore{metadataResidency: &metadataResidency{work: budget}}}
	defer owner.Close()
	comment := domain.Comment{ID: "c", BodyData: map[string]any{"n": json.Number("9007199254740993"), "zero": json.Number("-0")}}
	raw, err := json.Marshal(comment)
	if err != nil {
		t.Fatal(err)
	}
	parts := []legacySessionJSONPart{{input: bytes.NewReader(raw), size: int64(len(raw))}}
	l := largeProjectBackfill{workspace: "w", owner: owner, child: domain.Project{ID: "p", Comments: []domain.Comment{comment}}, parts: map[string][]legacySessionJSONPart{projectCommentKind: parts}}
	canonical, err := json.Marshal(projectCommentRow{Comment: comment})
	if err != nil {
		t.Fatal(err)
	}
	row, err := buildContentRecordRow(l.workspace, projectCommentKind, l.child.ID, canonical)
	if err != nil {
		t.Fatal(err)
	}
	check := func(ctx context.Context, actual contentRecordRow, want error) {
		t.Helper()
		err := l.verifyExactChild(ctx, projectCommentKind, 0, actual)
		if !errors.Is(err, want) || budget.used != 0 || budget.waiting != 0 {
			t.Fatalf("want %v, got %v used=%d waiting=%d", want, err, budget.used, budget.waiting)
		}
	}
	check(ctx, row, nil)
	// The S3 expectation itself projects rich-text numbers through float64.
	// Passing its wire equality check alone would lose this integer.
	group := &ResourceRead{store: owner.store}
	rounded, err := l.expectedRow(ctx, projectCommentKind, 0, group)
	if err != nil {
		group.Close()
		t.Fatal(err)
	}
	if !errors.Is(l.verifyExactChild(ctx, projectCommentKind, 0, rounded), errProjectSplitMismatch) {
		group.Close()
		t.Fatal("approved a rounded S3 expectation")
	}
	group.Close()
	for _, tc := range []struct{ before, after string }{
		{"9007199254740993", "9007199254740992"},
		{`"zero":-0`, `"zero":0`},
		{`"projectPreviousId":""`, `"projectPreviousId":"wrong"`},
	} {
		other := row
		other.raw = bytes.Replace(row.raw, []byte(tc.before), []byte(tc.after), 1)
		check(ctx, other, errProjectSplitMismatch)
	}
	// A typed expectedRow can match SQL despite a lossy projection.
	for _, extra := range []string{`"future":1`, `"parentId":null`, `"anchorId":""`, `"resolved":false`, `"attachmentIds":[]`} {
		original := append([]byte("{"+extra+","), raw[1:]...)
		parts[0] = legacySessionJSONPart{input: bytes.NewReader(original), size: int64(len(original))}
		check(ctx, row, errProjectSplitMismatch)
	}
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	check(stopped, row, context.Canceled)
	parts[0].size = projectSplitBatchBytes + 1
	check(ctx, row, ErrMetadataWorkBudget)
}
