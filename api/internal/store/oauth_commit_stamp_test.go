package store

import (
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestOAuthCredentialCommitStamp(t *testing.T) {
	for _, mode := range []string{"revoked", "change", "change with peer"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			config := journalScaleDatabaseConfig(t)
			f := openJournalScaleDatabase(t, config)
			ws := f.data.Workspace.URLKey
			const family = "stamp-family"
			const project = "stamp-project"
			key := domain.APIKey{ID: "stamp-key", RefreshFamilyID: family, CreatedAt: time.Now().UTC()}
			if mode == "revoked" {
				key.RevokedAt = &key.CreatedAt
			}
			if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), ws, "test.stamp_seed", "", nil, func(data *domain.Bootstrap) error {
				data.APIKeys = append(data.APIKeys, key)
				data.Projects = append(data.Projects, domain.Project{ID: project, Name: "original"})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			peer, err := OpenDatabaseContext(ctx, config)
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			view := coldIncrementalReloadedView(t, f, ws)
			before, err := view.retainMetadataLogicalSource(ctx, ws)
			if err != nil {
				t.Fatal(err)
			}
			defer before.Release()
			scope := MetadataRecordScope{Write: []RecordKey{{Kind: "projects", ID: project}}}
			var capture *metadataCommitStamp
			old := f.db.commitHooks.Swap(&commitHooks{afterCommit: func(tx *sqlTx) {
				if _, ok := oauthMetadataBoundedTxs.Load(tx); ok {
					capture = tx.metadataCommitStamps[ws]
					// SQLite pins the base snapshot. Supply the peer's committed
					// stamp here to exercise read-committed visibility at publication.
					if mode == "revoked" && tx.dialect == "sqlite" && capture != nil {
						stamp, err := readMetadataStamp(ctx, peer.db, ws)
						if err != nil {
							t.Fatal(err)
						}
						capture.value = stamp
					}
				}
			}})
			defer f.db.commitHooks.Store(old)
			// The family lookup follows the base read. Complete a project edit
			// there so a read-committed transaction observes it at commit.
			edited := false
			var trace WorkspaceReloadTrace
			write := WithSQLStatementObserver(WithWorkspaceReloadTrace(ctx, &trace), func(q string) {
				if edited || mode == "change" || !strings.HasPrefix(q, "SELECT record_key FROM workspace_metadata_records WHERE workspace_key=? AND field='apiKeys'") {
					return
				}
				edited = true
				if err := peer.MutateWorkspaceScoped(ctx, ws, "project.updated", project, nil, scope, func(data *domain.Bootstrap) error {
					data.Projects[0].Name = "updated"
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			})
			if err := view.revokeOAuthAccessFamily(write, ws, family); err != nil {
				t.Fatal(err)
			}
			if capture == nil || edited != (mode != "change") {
				t.Fatal("missing credential transaction or project edit")
			}
			final, err := readMetadataStamp(ctx, f.db, ws)
			if err != nil {
				t.Fatal(err)
			}
			if edited && storedProject(t, f.SQLiteStore, ws, project).Name != "updated" {
				t.Fatal("peer project edit did not commit")
			}
			after, err := view.retainMetadataLogicalSource(ctx, ws)
			if err != nil {
				t.Fatal(err)
			}
			defer after.Release()
			data, err := after.Select(ctx, scope, 2<<20)
			if err != nil || len(data.Projects) != 1 {
				t.Fatal("installed project", err)
			}
			if edited && after.Stamp() == final && data.Projects[0].Name != "updated" {
				t.Error("installed project differs from the committed revision")
			}
			if mode == "revoked" {
				if final.revision != before.Stamp().revision+1 || capture.ownAdvance != 0 || after != before || trace.DeltaAttempts != 0 || trace.FullAttempts != 0 {
					t.Errorf("unchanged family: base=%d final=%d own=%d replaced=%t reloads=%d", before.Stamp().revision, final.revision, capture.ownAdvance, after != before, trace.DeltaAttempts+trace.FullAttempts)
				}
				return
			}
			if capture.ownAdvance != 1 || after.Stamp() != final || after.committedStamp() != final {
				t.Errorf("credential commit: own=%d installed=%d committed=%d final=%d", capture.ownAdvance, after.Stamp().revision, after.committedStamp().revision, final.revision)
			}
		})
	}
}
