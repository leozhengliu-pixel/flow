package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
)

// Use different spellings in different tables too. A case-insensitive
// primary key can hold only one spelling in any one table.
func (f identityPlanFixture) checkIdentityCase(t *testing.T, ctx context.Context) {
	for _, variant := range []struct {
		suffix string
		change func(string) string
	}{
		{"", strings.ToUpper}, {"-space", func(id string) string { return id + " " }},
	} {
		key := variant.change(f.key)
		for _, name := range []string{"access", "access-coverage", "write-access", "save-access", "save-split", "save-queued"} {
			t.Run(name+variant.suffix, func(t *testing.T) {
				input := key
				var gaps *int
				var fields *WriteCollections
				var save *documentSaveStamp
				if name == "access-coverage" {
					gaps = new(int)
				}
				if name == "write-access" || name == "save-access" || name == "save-queued" {
					fields = &WriteCollections{Documents: true, Projects: true}
				}
				if strings.HasPrefix(name, "save-") {
					save = &documentSaveStamp{id: "doc"}
					gaps = &save.gaps
				}
				if name == "save-queued" {
					input = variant.change(f.queued)
				}
				if _, _, err := f.readAccessStampForWrite(ctx, f.db, input, gaps, fields, save); !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("other workspace spelling: %v", err)
				}
			})
		}
		if _, _, _, err := f.ReadMemberJournalStamp(ctx, key, f.user); !errors.Is(err, ErrAuthForbidden) {
			t.Errorf("member: %v", err)
		}
		if _, err := f.workspacePeerState(ctx, key, true); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("installed peer: %v", err)
		}
		for i := range 4 {
			args := []string{f.key, f.id, f.user, f.event}
			args[i] = variant.change(args[i])
			if _, err := f.ReadJournalBarrier(ctx, args[0], args[1], args[2], args[3]); !errors.Is(err, ErrRecordJournalUnavailable) {
				t.Errorf("barrier key %d: %v", i, err)
			}
		}
		for _, mapping := range []struct{ column, value string }{
			{"event_id", f.event}, {"workspace_id", f.id}, {"journal_id", f.event},
		} {
			set := func(value string) {
				t.Helper()
				if _, err := f.db.DB.ExecContext(ctx, "UPDATE record_journal_events SET "+mapping.column+"=? WHERE event_id=? OR event_id=?", value, f.event, variant.change(f.event)); err != nil {
					t.Fatal(err)
				}
			}
			set(variant.change(mapping.value))
			if _, err := f.ReadJournalBarrier(ctx, f.key, f.id, f.user, f.event); !errors.Is(err, ErrRecordJournalUnavailable) {
				t.Errorf("barrier mapping %s%s: %v", mapping.column, variant.suffix, err)
			}
			set(mapping.value)
			if _, err := f.ReadJournalBarrier(ctx, f.key, f.id, f.user, f.event); err != nil {
				t.Fatalf("restored mapping: %v", err)
			}
		}
	}
	// Leave the root and membership in place, but give the sidecars an
	// ID differing only in case. Neither the epoch nor the head belongs
	// to the selected workspace. The fixture owns both spellings.
	otherID := f.key + "-ID"
	for _, table := range []string{"workspace_authz_epochs", "workspace_record_journal_heads"} {
		if _, err := f.db.DB.ExecContext(ctx, "UPDATE "+table+" SET workspace_id=? WHERE workspace_id=?", otherID, f.id); err != nil {
			t.Fatal(err)
		}
	}
	zero := strings.TrimSuffix(f.epoch, ":1") + ":0"
	if id, epoch, head, err := f.ReadMemberJournalStamp(ctx, f.key, f.user); err != nil || id != f.id || epoch != zero || head != "0" {
		t.Errorf("member sidecars: %q %q %q: %v", id, epoch, head, err)
	}
	if state, err := f.workspacePeerState(ctx, f.key, true); err != nil || state.Head != 0 || state.AuthzEpoch != "0" || !state.unproven {
		t.Errorf("installed peer sidecars: %+v: %v", state, err)
	}
	if _, err := f.ReadJournalBarrier(ctx, f.key, f.id, f.user, f.event); !errors.Is(err, ErrRecordJournalUnavailable) {
		t.Errorf("barrier sidecars: %v", err)
	}
	if stamp, epoch, err := f.accessStampAndEpoch(ctx, f.key); err != nil || stamp.workspaceID != f.id || epoch != zero {
		t.Errorf("access sidecar: %+v %q: %v", stamp, epoch, err)
	}

	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	change := func(q string, args ...any) {
		t.Helper()
		r, err := tx.ExecContext(ctx, q, args...)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := r.RowsAffected(); err != nil || n != 1 {
			t.Fatalf("%s: changed %d rows: %v", q, n, err)
		}
	}
	change("UPDATE record_journal_events SET event_id=? WHERE event_id=?", strings.ToUpper(f.key+"-9"), f.key+"-9")
	prefix := "pg" + progressJobKey(f.id, "project_one") + ":"
	job := PostCommitJob{ID: prefix + f.event, Workspace: f.key, Subject: f.event, Token: "held", Kind: PostCommitProjectProgress, IDs: []string{"project_one"}}
	page := progressPage{workspaceID: f.id}
	if err := page.collect(ctx, tx, job, prefix); err != nil || page.seq != 10 || len(page.jobs) != 2 {
		t.Errorf("progress mapping: head %d peers %v: %v", page.seq, page.jobs, err)
	}
	for _, id := range page.jobs {
		if id == prefix+f.key+"-9" {
			t.Error("progress included another event spelling")
		}
	}

	// The journal entry is stranded until the exact queue pair exists.
	check := func(w string, want int) {
		t.Helper()
		save := documentSaveStamp{id: "doc"}
		if _, _, err := f.readAccessStampForWrite(ctx, tx, w, &save.gaps, nil, &save); err != nil || save.markers != want {
			t.Errorf("save: markers %d, want %d: %v", save.markers, want, err)
		}
	}
	check(f.queued, 0)
	change("UPDATE domain_event_sequencing SET event_id=? WHERE event_id=?", strings.ToUpper(f.queued+"-10"), f.queued+"-10")
	check(f.queued, 1)
	change("UPDATE domain_event_sequencing SET event_id=? WHERE event_id=?", f.queued+"-10", strings.ToUpper(f.queued+"-10"))
	change("UPDATE domain_event_sequencing SET workspace_id=? WHERE event_id=?", strings.ToUpper(f.queued+"-id"), f.queued+"-10")
	check(f.queued, 1)
	change("INSERT INTO record_journal_event_pending(tx_id,event_id,workspace_id) VALUES('',?,?)", f.key+"-case", strings.ToUpper(f.id))
	change("UPDATE record_journal SET workspace_id=?,seq=NULL WHERE id=?", otherID, f.key+"-8")
	check(f.key, 0)
	checkUnion := func() {
		t.Helper()
		// Both unpaged reports and the repair page use this union. Restrict
		// the result, never the marker tables, to this fixture's two keys.
		for _, op := range []string{"", ">=?"} {
			var args []any
			if op != "" {
				args = []any{f.queued, f.queued, f.queued}
			}
			q := "SELECT workspace_key FROM (" + f.recordJournalUncoveredSQL(op) + ") u WHERE workspace_key IN (?,?)"
			keys, err := queryStrings(ctx, tx, q, append(args, f.key, f.queued)...)
			if err != nil || len(keys) != 1 || keys[0] != f.queued {
				t.Errorf("repair %q: %v: %v", op, keys, err)
			}
		}
	}
	checkUnion()
	change("UPDATE domain_event_sequencing SET workspace_id=? WHERE event_id=?", f.queued+"-id ", f.queued+"-10")
	change("UPDATE record_journal_event_pending SET workspace_id=? WHERE event_id=?", f.id+" ", f.key+"-case")
	change("UPDATE record_journal SET workspace_id=? WHERE id=?", f.id+" ", f.key+"-8")
	check(f.queued, 1)
	check(f.key, 0)
	checkUnion()
}

func (f identityPlanFixture) checkEmptyQueue(t *testing.T, ctx context.Context) {
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	r, err := tx.ExecContext(ctx, "UPDATE record_journal SET seq=NULL WHERE id=?", f.event)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := r.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("stranded event: %d rows: %v", n, err)
	}
	keys, err := queryStrings(ctx, tx, f.recordJournalUncoveredSQL(""))
	if err != nil || len(keys) != 1 || keys[0] != f.key {
		t.Fatalf("empty queue: %v, want only %s: %v", keys, f.key, err)
	}
}
