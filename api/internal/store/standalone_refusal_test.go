package store

import (
	"testing"
	"time"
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
