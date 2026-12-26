package store

import (
	"context"
	"errors"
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

func TestOAuthCredentialRefreshFailure(t *testing.T) {
	for _, mode := range []string{"issue", "peer", "behind", "prior mark", "revoke", "unknown"} {
		t.Run(mode, func(t *testing.T) {
			f := journalScaleDatabase(t)
			ctx, ws := t.Context(), f.data.Workspace.URLKey
			now := time.Now().UTC()
			grant := domain.OAuthRefreshGrant{WorkspaceKey: ws, UserID: f.data.Viewer.ID, ClientID: "refresh-client", AuthorizationID: "refresh-grant", FamilyID: "refresh-family", Scopes: []string{"read"}, ExpiresAt: now.Add(time.Hour)}
			oldKey := domain.APIKey{ID: "existing", CreatorID: grant.UserID, SecretHash: tokenHash(ws + "-existing"), RefreshFamilyID: grant.FamilyID, CreatedAt: now}
			if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), ws, "test.credentials", "", nil, func(data *domain.Bootstrap) error {
				data.APIKeys = []domain.APIKey{oldKey}
				data.OAuthAuthorizations = []domain.OAuthAuthorization{{ID: grant.AuthorizationID, ClientID: grant.ClientID, UserID: grant.UserID, Scopes: grant.Scopes, CreatedAt: now}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := f.CreateOAuthRefreshToken(ctx, ws+"-refresh", grant); err != nil {
				t.Fatal(err)
			}
			view := coldIncrementalReloadedView(t, f, ws)
			// A peer advances the base. Cancel only the post-commit reload.
			writerPeerChange(t, f, ws, 1)
			before, err := view.retainMetadataLogicalSource(ctx, ws)
			if err != nil {
				t.Fatal(err)
			}
			defer before.Release()
			if mode == "behind" {
				before.behind.Store(true)
			}
			if mode == "prior mark" {
				view.markUnpublished(ws)
			}
			wakes := 0
			view.SetSaveCatchUpSink(func(string) { wakes++ }, func() bool { return mode == "peer" })
			write, cancel := context.WithCancel(ctx)
			defer cancel()
			prior := f.db.commitHooks.Swap(&commitHooks{
				commitAnswer: func(tx *sqlTx) error {
					if mode == "unknown" && tx.metadataCommitStamps[ws] != nil {
						return errors.New("commit answer unavailable")
					}
					return nil
				},
				afterSequence: func(tx *sqlTx) {
					if tx.metadataCommitStamps[ws] != nil {
						cancel()
					}
				},
			})
			defer f.db.commitHooks.Store(prior)
			key := domain.APIKey{ID: "issued", SecretHash: tokenHash(ws + "-issued"), CreatedAt: now, ExpiresAt: &grant.ExpiresAt}
			if mode == "revoke" {
				err = view.revokeOAuthAccessFamily(write, ws, grant.FamilyID)
			} else {
				_, err = view.ExchangeOAuthGrant(write, "refresh_token", ws+"-refresh", grant.ClientID, ws+"-next", key, nil, nil)
			}
			f.db.commitHooks.Store(prior)
			if mode == "unknown" {
				if !errors.Is(err, ErrCommitOutcomeUnknown) || !view.WorkspaceNeedsRefresh(ws) || wakes != 0 {
					t.Fatalf("unknown commit err=%v wakes=%d", err, wakes)
				}
				return
			}
			if err != nil || write.Err() == nil || before.lacksOwnCommit() != (mode == "behind") {
				t.Fatalf("commit err=%v canceled=%t lacks own commit=%t", err, write.Err() != nil, before.lacksOwnCommit())
			}
			if mode == "revoke" {
				if _, err := view.APIKeyAuthenticationByID(ctx, ws, oldKey.ID, nil); !errors.Is(err, ErrAuthForbidden) {
					t.Fatalf("revoked key check: %v", err)
				}
			} else if auth, err := view.AuthenticateAPIKeyRecord(ctx, ws, key.SecretHash, nil); err != nil || auth.Key.ID != key.ID {
				t.Fatalf("issued key check: %v", err)
			}
			switch mode {
			case "issue":
				if wakes == 0 || !view.WorkspaceUnpublished(ws) || view.WorkspaceNeedsRefresh(ws) {
					t.Fatal("issuance should wake catch-up without blocking reads")
				}
				if !view.TrySaveCatchUp(ctx, ws) || view.WorkspaceUnpublished(ws) {
					t.Fatal("issued key was not installed by catch-up")
				}
			case "peer":
				if wakes != 0 || view.WorkspaceUnpublished(ws) {
					t.Fatal("peer refresh already checks the revision")
				}
			default:
				if !view.WorkspaceNeedsRefresh(ws) {
					t.Fatal("expected required refresh")
				}
			}
		})
	}
}

func TestStandaloneCredentialPublication(t *testing.T) {
	for _, withdraw := range []bool{false, true} {
		f := journalScaleDatabase(t)
		ctx, ws := t.Context(), f.data.Workspace.URLKey
		const family = "publication-family"
		if err := f.MutateWorkspace(WithColdWork(ctx, "workspace fixture"), ws, "test.stamp_seed", "", nil, func(data *domain.Bootstrap) error {
			data.APIKeys = append(data.APIKeys, domain.APIKey{ID: "publication-key", RefreshFamilyID: family, CreatedAt: time.Now().UTC()})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := f.ReloadWorkspace(ctx, ws); err != nil {
			t.Fatal(err)
		}
		committed, reads := false, 0
		old := f.db.commitHooks.Swap(&commitHooks{afterCommit: func(tx *sqlTx) {
			if _, ok := oauthMetadataBoundedTxs.Load(tx); !ok {
				return
			}
			committed = true
			if withdraw {
				if err := f.WithdrawInstalledWorkspaceForTesting(ws); err != nil {
					t.Fatal(err)
				}
			}
		}})
		write := WithSQLStatementObserver(ctx, func(q string) {
			if committed && q == metadataStampSelectForTest(f.db) {
				reads++
			}
		})
		err := f.revokeOAuthAccessFamily(write, ws, family)
		f.db.commitHooks.Store(old)
		if err != nil || !committed || reads != 0 || f.InstalledWorkspaceForTesting(ws) == withdraw {
			t.Fatalf("withdraw=%v committed=%v reads=%d installed=%v err=%v", withdraw, committed, reads, f.InstalledWorkspaceForTesting(ws), err)
		}
		if withdraw {
			if err := f.ReloadWorkspace(ctx, ws); err != nil {
				t.Fatal(err)
			}
		}
	}
}
