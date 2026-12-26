package store

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestDuplicateTeamIDsBeforeStartupWrites(t *testing.T) {
	config, workspace := admissionDriftFixture(t)
	repo := openAdmissionDrift(t, config)
	ctx := WithColdWork(t.Context(), "workspace fixture")
	if err := repo.MutateWorkspace(ctx, workspace, "test.inline_collections", "", nil, func(data *domain.Bootstrap) error {
		team := domain.Team{ID: "team_same", Name: "Private name", Key: "ONE"}
		data.Teams = append(data.Teams, team, team, domain.Team{ID: "another"}, team)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	root := func() []byte {
		t.Helper()
		var raw []byte
		if err := repo.db.QueryRowContext(ctx, `SELECT data FROM workspace_states WHERE workspace_key=?`, workspace).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	// Only the last encoding differs. Comparing decoded teams would miss it.
	raw := root()
	const id = `"id":"team_same"`
	if bytes.Count(raw, []byte(id)) != 3 {
		t.Fatal("expected three inline team entries")
	}
	last := bytes.LastIndex(raw, []byte(id))
	before := append(bytes.Clone(raw[:last]), ' ')
	before = append(before, raw[last:]...)
	if _, err := repo.db.DB.ExecContext(ctx, rewriteSQL(`UPDATE workspace_states SET data=? WHERE workspace_key=?`, repo.dialect), before, workspace); err != nil {
		t.Fatal(err)
	}
	check := func(err error) {
		t.Helper()
		if !errors.Is(err, ErrBoundedMetadataCoverage) || !strings.Contains(err.Error(), `workspace "`+workspace+`"`) ||
			!strings.Contains(err.Error(), `duplicate team ID "team_same" occurs 3 times (stored entries differ)`) ||
			!strings.Contains(err.Error(), "docs/bounded-metadata-activation.md#duplicate-team-ids") || strings.Contains(err.Error(), "Private name") {
			t.Errorf("unexpected team coverage error %v", err)
		}
	}
	check(repo.ReloadWorkspaceFromSQLForTesting(ctx, workspace))
	// Normal startup preparation would process this checkpoint.
	if _, err := repo.db.ExecContext(ctx, `INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')`, workspace); err != nil {
		t.Fatal(err)
	}
	opened, err := OpenDatabaseContext(ctx, config)
	if err == nil {
		_ = opened.Close()
	}
	check(err)
	var pending int
	if err := repo.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM record_journal_coverage WHERE workspace_key=? AND phase=0`, workspace).Scan(&pending); err != nil || pending != 1 {
		t.Errorf("pending checkpoint count %d, error %v", pending, err)
	}
	if !bytes.Equal(root(), before) {
		t.Error("stored workspace changed")
	}
}

func TestDuplicateTeamIDsBeforeLegacyMigration(t *testing.T) {
	config := preparationDatabase(t)
	repo := openAdmissionDrift(t, config)
	ctx := t.Context()
	raw := []byte(`{"workspace":{"id":"old","urlKey":"legacy-key"},"teams":[{"id":"same","name":"First"},{"id":"same","name":"Second"}]}`)
	if _, err := repo.db.ExecContext(ctx, `INSERT INTO workspace_state(id,data,updated_at) VALUES(1,?,'2026-01-01')`, raw); err != nil {
		t.Fatal(err)
	}
	opened, err := OpenDatabaseContext(ctx, config)
	if err == nil {
		_ = opened.Close()
	}
	if !errors.Is(err, ErrBoundedMetadataCoverage) || !strings.Contains(err.Error(), `workspace "legacy-key"`) ||
		!strings.Contains(err.Error(), `duplicate team ID "same" occurs 2 times (stored entries differ)`) ||
		strings.Contains(err.Error(), "First") || strings.Contains(err.Error(), "Second") {
		t.Errorf("unexpected legacy startup error %v", err)
	}
	var count int
	if err := repo.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspace_states`).Scan(&count); err != nil || count != 0 {
		t.Errorf("migrated %d workspaces, error %v", count, err)
	}
}
