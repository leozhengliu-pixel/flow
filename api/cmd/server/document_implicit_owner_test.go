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

func TestDocumentTitleKeepsImplicitOwner(t *testing.T) {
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
	legacy.Permissions = nil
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
	if err := r.probe.ReloadWorkspace(ctx, r.workspace); err != nil {
		t.Fatal(err)
	}
	var reads int
	resolve := func() string {
		t.Helper()
		a, err := s.readEventAuthority(ctx, r.workspace)
		if err != nil {
			t.Fatal(err)
		}
		policy, err := s.sharedEventPolicy(ctx, r.workspace, a.version)
		if err != nil {
			t.Fatal(err)
		}
		reads = 0
		observed := store.WithSQLStatementObserver(ctx, func(q string) {
			if strings.Contains(q, "FROM workspace_memberships m JOIN auth_users") {
				reads++
			}
		})
		if _, err = s.cachedEventAccess(observed, policy, a, r.data.Viewer.ID, nil); err != nil {
			t.Fatal(err)
		}
		return a.epoch
	}
	before := resolve()
	if before == "" || reads != 1 {
		t.Fatalf("expected one cold principal lookup, got %d", reads)
	}
	outcome := r.edit(r.probe, r.data.Viewer, nil, r.plain, map[string]any{"title": "Only the title"})
	if outcome.code != http.StatusOK {
		t.Fatal(outcome.code)
	}
	doc := decodeInto[domain.Document](t, []byte(outcome.body))
	if len(doc.Permissions) != 1 || doc.Permissions[0].Role != "owner" || doc.Permissions[0].SubjectID != doc.Creator.ID {
		t.Fatal("missing owner in receipt")
	}
	if after := resolve(); before != after || reads != 0 {
		t.Errorf("title edit changed epoch=%t, principal reads=%d, want 0", before != after, reads)
	}
	var stored struct {
		Title       string
		Permissions []domain.DocumentPermission
	}
	if err := json.Unmarshal(readRow(), &stored); err != nil {
		t.Fatal(err)
	}
	if len(stored.Permissions) != 0 || stored.Title != "Only the title" {
		t.Error("stored title or implicit owner changed unexpectedly")
	}
}
