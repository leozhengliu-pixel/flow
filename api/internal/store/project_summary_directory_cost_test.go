package store

import (
	"bytes"
	"errors"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSummaryDirectoryCost(t *testing.T) {
	f := journalScaleDatabase(t)
	ws := f.data.Workspace.URLKey
	actor := domain.User{ID: "summary-directory-editor", Name: "Editor", Active: true}
	raw, err := marshalMetadataRecord(actor)
	if err != nil {
		t.Fatal(err)
	}
	// Trailing whitespace changes only the byte limit, not the decoded user.
	limit := append(raw, bytes.Repeat([]byte(" "), MetadataRecordPageMaxBytes-len(raw))...)
	tooBig := append(limit, ' ')
	type directoryCase struct {
		name    string
		body    []byte
		version int
		deleted int
		insert  bool
		want    error
	}
	cases := []directoryCase{
		{"absent", nil, -1, 0, true, nil},
		{"version-only", nil, 1, 0, false, ErrConcurrentWrite},
		{"tombstone", nil, 1, 1, false, ErrConcurrentWrite},
		{"body-only", raw, -1, 0, false, ErrRecordJournalCoverage},
		{"deleted", raw, 1, 1, false, ErrRecordJournalCoverage},
		{"zero-version", raw, 0, 0, false, ErrRecordJournalCoverage},
		{"existing", raw, 1, 0, false, nil},
		{"at-limit", limit, 1, 0, false, nil},
		{"over-limit", tooBig, 1, 0, false, ErrRecordJournalCoverage},
	}
	if f.dialect == "sqlite" {
		cases = append(cases,
			directoryCase{"duplicate-body", raw, 1, 0, false, ErrRecordJournalCoverage},
			directoryCase{"duplicate-version", raw, 1, 0, false, ErrRecordJournalCoverage},
		)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			tx, err := f.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			exec := func(q string, args ...any) {
				t.Helper()
				if _, err := tx.ExecContext(ctx, q, args...); err != nil {
					t.Fatal(err)
				}
			}
			const put = "INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'users',?,900,?)"
			if tc.body != nil {
				if tc.name == "duplicate-body" {
					dropHistoricalSQLiteMetadataTriggers(t, tx)
					exec(put, ws, []byte(actor.ID), tc.body)
				}
				exec(put, ws, actor.ID, tc.body)
			}
			// Replace any trigger-generated versions in this rollback-only fixture.
			where, args := recordFencePredicate(ws, []RecordKey{{"users", actor.ID}}, f.dialect == "sqlite")
			exec("DELETE FROM record_versions WHERE "+where, args...)
			const version = "INSERT INTO record_versions(workspace_key,field,record_key,version,deleted) VALUES(?,'users',?,?,?)"
			if tc.version >= 0 {
				exec(version, ws, actor.ID, tc.version, tc.deleted)
			}
			if tc.name == "duplicate-version" {
				exec(version, ws, []byte(actor.ID), tc.version, tc.deleted)
			}
			owner := &ResourceRead{store: f.SQLiteStore}
			defer owner.Close()
			a := newSmallRecordAttempt(f.SQLiteStore, tx, owner, ws, copyStamp{}, nil)
			var member summaryMemberWrite
			reads := 0
			err = member.readDirectory(WithSQLStatementObserver(ctx, func(string) { reads++ }), a, actor)
			if !errors.Is(err, tc.want) || err == nil && member.insert != tc.insert {
				t.Fatalf("insert=%v err=%v, want insert=%v err=%v", member.insert, err, tc.insert, tc.want)
			}
			if reads != 1 {
				t.Errorf("directory statements=%d, want 1", reads)
			}
		})
	}
}
