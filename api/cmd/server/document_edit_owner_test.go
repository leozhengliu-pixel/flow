package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestDocumentEditPersistsOwner(t *testing.T) {
	for _, withTeam := range []bool{false, true} {
		t.Run(map[bool]string{false: "owner", true: "team"}[withTeam], func(t *testing.T) {
			config := platformDatabaseFixtureScaleDatabaseConfig(t)
			repo := openScaleServerTestStore(t, config)
			db := (&scaleDatabase{config: config}).sqlDB(t)
			defer db.Close()
			r := scaleResidentSetup(t, repo)
			s := &server{store: r.probe, realtime: newRealtimeHub()}
			ctx := t.Context()
			// Seed an older row with the creator as its implicit owner.
			readRow := func() []byte {
				t.Helper()
				query := "SELECT data FROM workspace_metadata_records WHERE field='documents' AND record_key=?"
				if config.Driver == "postgres" {
					query = strings.Replace(query, "?", "$1", 1)
				}
				var raw []byte
				if err := db.QueryRowContext(ctx, query, r.plain).Scan(&raw); err != nil {
					t.Fatal(err)
				}
				return raw
			}
			legacy := decodeInto[domain.Document](t, readRow())
			legacy.TeamIDs = nil
			legacy.Permissions = nil
			if withTeam {
				legacy.Permissions = []domain.DocumentPermission{{ID: "team", DocumentID: r.plain, SubjectType: "team", SubjectID: r.public, Role: "editor"}}
			}
			legacy.CreatedAt = time.Now().UTC().Add(-time.Hour)
			raw, err := json.Marshal(legacy)
			if err != nil {
				t.Fatal(err)
			}
			update := "UPDATE workspace_metadata_records SET data=? WHERE field='documents' AND record_key=?"
			if config.Driver == "postgres" {
				update = "UPDATE workspace_metadata_records SET data=$1 WHERE field='documents' AND record_key=$2"
			}
			if _, err := db.ExecContext(ctx, update, raw, r.plain); err != nil {
				t.Fatal(err)
			}
			// Bring the fixture through the same journal repair as a row
			// written by an older server after the data migrations.
			if _, err := repo.RepairRecordJournalPass(ctx); err != nil {
				t.Fatal(err)
			}
			// The probe can keep a matching stamp after a direct SQL edit.
			// Load the row on the owner and give the probe that exact view.
			if err := repo.ReloadWorkspaceFromSQLForTesting(ctx, r.workspace); err != nil {
				t.Fatal(err)
			}
			if err := r.probe.RefreshInstalledMetadataViewForTesting(ctx, repo, r.workspace); err != nil {
				t.Fatal(err)
			}
			outcome := r.edit(r.probe, r.data.Viewer, nil, r.plain, map[string]any{"title": "Only the title"})
			if outcome.code != http.StatusOK {
				t.Fatal(outcome.code)
			}
			doc := decodeInto[domain.Document](t, []byte(outcome.body))

			check := func(where string, grants []domain.DocumentPermission) {
				t.Helper()
				for _, g := range grants {
					if g.SubjectType == "user" && g.SubjectID == legacy.Creator.ID && g.Role == "owner" && len(grants) == len(legacy.Permissions)+1 {
						return
					}
				}
				t.Errorf("%s: expected owner and %d existing grants, got %d grants", where, len(legacy.Permissions), len(grants))
			}
			check("receipt", doc.Permissions)
			check("stored", decodeInto[struct{ Permissions []domain.DocumentPermission }](t, readRow()).Permissions)
			event, err := s.BuildEventSource(ctx, r.workspace, domain.RealtimeEvent{Type: "document.updated", ID: "edited", AggregateID: r.plain})
			if err != nil || event.document == nil {
				t.Errorf("document event: %v", err)
			} else {
				check("event", event.document.Permissions)
			}
			if !withTeam {
				actor := r.principals[2].user
				get := scaleDocRoutesServe(r.policyDifferentialFixture, r.probe, r.tokens[actor.ID], actor, nil, http.MethodGet, "/api/documents/"+r.plain, nil)
				policy := r.data
				policy.Viewer, policy.ViewerRole = actor, "member"
				query := store.SearchMetadataQuery{Scope: store.IssueRecordQuery{Workspace: r.workspace, Access: &store.IssueRecordAccess{UserID: actor.ID}}, Types: map[string]bool{"document": true}, Terms: []string{"title"}, SkipSharedCache: true}
				results, err := r.probe.SearchMetadata(ctx, policy, query)
				if err != nil {
					t.Fatal(err)
				}
				if get.code != http.StatusNotFound && get.code != http.StatusForbidden {
					t.Errorf("document detail status %d", get.code)
				}
				for _, candidate := range results.Documents {
					if candidate.ID == r.plain {
						t.Error("member search must follow document detail")
					}
				}
				query.Scope.Access.Admin = true
				policy.Viewer, policy.ViewerRole = r.data.Viewer, "admin"
				query.Scope.Access.UserID = policy.Viewer.ID
				found, err := r.probe.SearchMetadata(ctx, policy, query)
				if err != nil {
					t.Fatal(err)
				}
				for _, candidate := range found.Documents {
					if candidate.ID == r.plain {
						return
					}
				}
				t.Fatal("missing owner search result")
			}
		})
	}
}
