package store

import (
	"database/sql"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// Check the first refusal directly. Roll back all competing changes.
func standaloneRefusalAttempt(t *testing.T, f standaloneFixture) (*smallRecordAttempt, func(string, ...any)) {
	t.Helper()
	tx := beginFenceTx(t, f.view)
	stamp, err := readMetadataStampWithCoverage(t.Context(), tx, f.ws)
	if err != nil {
		t.Fatal(err)
	}
	return newSmallRecordAttempt(f.view, tx, nil, f.ws, stamp, nil), func(query string, args ...any) {
		t.Helper()
		if _, err := tx.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStandaloneCreateRefusalOrder(t *testing.T) {
	f := newStandaloneFixture(t)
	if f.dialect != "sqlite" {
		return
	}
	for _, tc := range []struct {
		name string
		want error
	}{
		{"expired", ErrAuthForbidden},
		{"ended", ErrAuthForbidden},
		{"gap", ErrRecordJournalCoverage},
		{"capture off", ErrResourceAccessChanged},
		{"journal disabled", ErrResourceAccessChanged},
		{"missing mode", ErrResourceAccessChanged},
		{"missing workspace", ErrRecordJournalCoverage},
		{"missing root", ErrRecordJournalCoverage},
		{"duplicate versions", ErrRecordJournalCoverage},
		{"live key", ErrConcurrentWrite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := WithProjectResourceSession(t.Context(), f.token, allowProjectFixtureMethod)
			a, exec := standaloneRefusalAttempt(t, f)
			fence := projectCreateFence{exactSQLite: true}
			fence.actor.Viewer = f.data.Viewer
			var err error
			fence.auth.root, err = a.lockRootVersion(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			fence.auth.generation, err = residentJournalGeneration(ctx, a.tx)
			if err != nil {
				t.Fatal(err)
			}
			fence.auth.epoch, err = a.authorizationEpoch(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			if err = a.tx.QueryRowContext(ctx, "SELECT (SELECT version FROM metadata_field_versions WHERE workspace_key=? AND field='workspaceSettings')", f.ws).Scan(&fence.auth.createSettings); err != nil {
				t.Fatal(err)
			}
			const id = "project_refusal"
			exec("INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')", f.ws)
			const insert = "INSERT INTO record_versions(workspace_key,field,record_key,version,deleted) VALUES(?,'projects',?,1,?)"
			switch tc.name {
			case "expired":
				expired := time.Unix(1, 0)
				fence.auth.expires = &expired
			case "ended":
				exec("DELETE FROM auth_sessions WHERE token_hash=?", tokenHash(f.token))
			case "capture off":
				exec("UPDATE record_journal_mode SET capturing=0 WHERE id=1")
			case "journal disabled":
				exec("UPDATE record_journal_mode SET enabled=0 WHERE id=1")
			case "missing mode":
				exec("DELETE FROM record_journal_mode WHERE id=1")
			case "missing workspace":
				a.workspace += "-missing"
			case "missing root":
				exec("DELETE FROM record_versions WHERE workspace_key=? AND field='@core' AND record_key='root'", f.ws)
			case "duplicate versions":
				exec(insert, f.ws, id, 1)
				exec(insert, f.ws, []byte(id), 1)
			case "live key":
				exec(insert, f.ws, id, 0)
			}
			if err := fence.lock(ctx, a, id); err != tc.want {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

func TestStandaloneCommentRefusalOrder(t *testing.T) {
	f := newStandaloneFixture(t)
	if f.dialect != "sqlite" {
		return
	}
	ctx := t.Context()
	now := time.Now().UTC()
	issue := domain.Issue{ID: idgen.New("issue_"), Title: "Target", Version: 1, Number: 1, Identifier: "DISC-1", Team: f.data.Teams[0], Creator: f.data.Viewer, CreatedAt: now, UpdatedAt: now}
	if err := f.ImportIssues(ctx, f.ws, []domain.Issue{issue}); err != nil {
		t.Fatal(err)
	}
	a, exec := standaloneRefusalAttempt(t, f)
	var raw []byte
	if err := a.tx.QueryRowContext(ctx, "SELECT data FROM issue_records WHERE workspace_key=? AND id=?", f.ws, issue.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	stamp, epoch, version, err := f.view.sqliteCommentBase(ctx, a.tx, f.ws, issue.ID, raw, nil)
	if err != nil || version <= 0 {
		t.Fatalf("base version %d: %v", version, err)
	}
	policy := commentCreationPolicy{workspace: f.ws, workspaceID: stamp.workspaceID, issue: issue.ID, epoch: epoch, credential: true}
	exec("INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')", f.ws)
	if err := f.view.lockCommentIssue(ctx, a.tx, policy, stamp, version, raw, nil); err != ErrRecordJournalCoverage {
		t.Fatalf("gap: %v", err)
	}
	exec("INSERT INTO workspace_authz_epochs(workspace_id,epoch) VALUES(?,1) ON CONFLICT(workspace_id) DO UPDATE SET epoch=workspace_authz_epochs.epoch+1", stamp.workspaceID)
	if err := f.view.lockCommentIssue(ctx, a.tx, policy, stamp, version, raw, nil); err != errCommentEpochChanged {
		t.Fatalf("epoch and gap: %v", err)
	}
}

func TestStandaloneDirectoryRefusalOrder(t *testing.T) {
	f := newStandaloneFixture(t)
	if f.dialect != "sqlite" {
		return
	}
	for _, tc := range []struct {
		name, field string
		want        error
	}{
		{"restore missing teams", "teams", sql.ErrNoRows},
		{"occupied restore", "teams", ErrRecordJournalCoverage},
		{"archive missing teams", "teams", sql.ErrNoRows},
		{"archive missing settings", "teamSettings", sql.ErrNoRows},
		{"archive missing statuses", "projectStatuses", sql.ErrNoRows},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			a, exec := standaloneRefusalAttempt(t, f)
			exec("INSERT INTO metadata_field_versions(workspace_key,field,version) VALUES(?,?,1) ON CONFLICT(workspace_key,field) DO NOTHING", f.ws, tc.field)
			archive := projectArchiveFence{standalone: true}
			if split, err := archive.begin(ctx, a); err != nil || !split {
				t.Fatalf("archive split %v: %v", split, err)
			}
			if _, present := archive.fields[tc.field]; !present {
				t.Fatal("expected a field version")
			}
			exec("DELETE FROM metadata_field_versions WHERE workspace_key=? AND field=?", f.ws, tc.field)
			var got error
			switch tc.name {
			case "restore missing teams", "occupied restore":
				id := "missing-document"
				if tc.name == "occupied restore" {
					id = "ci-doc-2"
					exec("DELETE FROM record_versions WHERE workspace_key=? AND field='documents' AND record_key IN (?,?)", f.ws, id, []byte(id))
				}
				restore := documentRestoreFence{id: id, entry: &documentDeleteFence{generation: archive.generation}, insert: &documentCreateFence{teams: archive.fields}}
				got = restore.lockSQLiteInsert(ctx, a, domain.Document{ID: id}, func() error { t.Fatal("reached epoch check"); return nil })
			default:
				got = archive.checkSQLiteInputs(ctx, a)
			}
			if got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
