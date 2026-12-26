package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestKeptDocumentSnapshot(t *testing.T) {
	for _, mode := range []string{"control", "before", "swap", "partial", "peer", "document", "access"} {
		t.Run(mode, func(t *testing.T) {
			f := newKeptIndexFixture(t)
			ctx, s, ws := t.Context(), f.view, f.ws
			const id = "ci-doc-2"
			project := func(view *SQLiteStore) {
				t.Helper()
				if err := editSummary(summaryEditContext(ctx, f.data.Viewer), view, ws, "snapshot summary", nil); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "before" {
				project(s)
			}
			work := s.MetadataWorkUsedForTesting()
			original := s.metadataResidency.logical[ws]
			snap, err := s.BeginIssueReadSnapshot(ctx, ws, &WriteCollections{DocumentDetail: mode != "control"})
			if err != nil {
				t.Fatal(err)
			}
			defer snap.Close()
			var raw []byte
			if err := snap.tx.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?", ws, id).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var expected domain.Document
			if err := json.Unmarshal(raw, &expected); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "swap", "control", "access":
				project(s)
				if mode == "access" {
					advanceCommentEpoch(t, ctx, f.scaleFixture)
				}
			case "peer":
				project(coldIncrementalReloadedView(t, f.scaleFixture, ws))
			case "document":
				t.Run("writer", func(t *testing.T) { f.save(t, ctx, s, id, false) })
			case "partial":
				peer := coldIncrementalReloadedView(t, f.scaleFixture, ws)
				project(peer)
				base := s.metadataResidency.logical[ws]
				next, err := base.Transform(ctx, func(_ string, node metadataLogicalNode) (metadataAggregateNode, bool, error) {
					return metadataAggregateStoredNode{node}, false, nil
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := next.setPublicationStamp(copyStamp{workspaceID: snap.workspaceID, revision: -1}, peer.metadataResidency.logical[ws].committedStamp(), true, false); err != nil {
					t.Fatal(err)
				}
				s.installLogicalCandidate(ws, next, base, nil)
				if s.metadataResidency.logical[ws] != next || !next.behind.Load() {
					t.Fatal("missing partial swap")
				}
			}

			if mode != "peer" && mode != "before" && original == s.metadataResidency.logical[ws] {
				t.Fatal("expected replacement")
			}
			recoverySQL := 0
			observed := WithSQLStatementObserver(snap.Context(), func(q string) {
				if strings.Contains(q, "FROM workspace_metadata_records") || strings.Contains(q, "FROM workspace_cache_revisions") {
					recoverySQL++
				}
			})
			read, err := s.BeginDocumentDetailRead(observed, ws, f.data.Viewer.ID, nil, DocumentReadRequest{Ref: id, ReadOnly: true, Versioned: true})
			if err != nil {
				t.Fatal(err)
			}
			defer read.Close()
			if len(read.Data.Documents) != 1 || read.Data.Documents[0].ID != expected.ID || read.Data.Documents[0].Title != expected.Title || read.Data.Documents[0].Content != expected.Content {
				t.Fatal("answer differs from pinned SQL")
			}
			if mode == "control" {
				if recoverySQL == 0 {
					t.Fatal("control did not recover from SQL")
				}
			} else if read.owner.source != original || recoverySQL != 0 {
				t.Fatalf("original source=%t recovery statements=%d", read.owner.source == original, recoverySQL)
			}
			live, err := snap.End()
			if err != nil {
				t.Fatal(err)
			}
			snap.Close()
			if read.owner.source == nil || len(read.owner.source.fields) == 0 {
				t.Fatal("document outlived its source")
			}
			if mode == "access" {
				if !errors.Is(snap.Validate(), ErrResourceAccessChanged) || !errors.Is(read.ValidateAuthority(live), ErrResourceAccessChanged) {
					t.Fatal("live authority must refuse the old answer")
				}
			}
			read.Close()
			if got := s.MetadataWorkUsedForTesting(); got != work {
				t.Fatalf("work %d -> %d", work, got)
			}
		})
	}
}
