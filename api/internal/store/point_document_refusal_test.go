package store

import (
	"database/sql"
	"testing"
	"time"
)

// Exercise one attempt directly so a retry cannot hide the first refusal.
// Every change to the fixture rolls back with that attempt.
func TestPointDocumentRefusalOrder(t *testing.T) {
	f, view, workspace, ctx := attachmentFenceFixture(t)
	_, session, err := f.createSession(ctx, f.data.Viewer)
	if err != nil {
		t.Fatal(err)
	}
	const id = fencedAttachmentID
	for _, tc := range []struct {
		name string
		want error
	}{
		{"attach/expired-session", ErrAuthForbidden},
		{"attach/expired-policy", ErrAuthForbidden},
		{"attach/revoked", ErrConcurrentWrite},
		{"attach/changed-policy", ErrAttachmentPolicyChanged},
		{"attach/disabled-journal", ErrAttachmentPolicyChanged},
		{"attach/moved-root", ErrConcurrentWrite},
		{"attach/missing-root", sql.ErrNoRows},
		{"attach/changed-settings", errFieldVersionConflict},
		{"attach/changed-version", ErrConcurrentWrite},
		{"attach/gap", ErrRecordJournalCoverage},
		{"attach/duplicate-slug", ErrConcurrentWrite},
		{"delete/moved-root", ErrConcurrentWrite},
		{"delete/changed-version", ErrConcurrentWrite},
		{"delete/gap", ErrRecordJournalCoverage},
		{"delete/missing-mode", sql.ErrNoRows},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := beginFenceTx(t, view)
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := tx.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			stamp, err := readMetadataStampWithCoverage(ctx, tx, workspace)
			if err != nil {
				t.Fatal(err)
			}
			a := newSmallRecordAttempt(view, tx, nil, workspace, stamp, nil)
			root, err := a.lockRootVersion(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			var version int64
			if err := tx.QueryRowContext(ctx, "SELECT version FROM record_versions WHERE workspace_key=? AND field='documents' AND record_key=?", workspace, id).Scan(&version); err != nil {
				t.Fatal(err)
			}
			epoch, err := a.authorizationEpoch(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			policy, err := view.documentBodySocketEpoch(ctx, tx, workspace)
			if err != nil {
				t.Fatal(err)
			}
			generation, err := residentJournalGeneration(ctx, tx)
			if err != nil {
				t.Fatal(err)
			}
			upload := documentAttachmentFence{root: root, epoch: epoch, proof: documentAttachmentProof{stamp.workspaceID, generation, id, version}}
			var settings int64
			err = tx.QueryRowContext(ctx, "SELECT version FROM metadata_field_versions WHERE workspace_key=? AND field='workspaceSettings'", workspace).Scan(&settings)
			if err == nil {
				upload.settings = map[string]int64{"workspaceSettings": settings}
			} else if err != sql.ErrNoRows {
				t.Fatal(err)
			}
			auth := WithDocumentAttachmentAuthority(ctx, stamp.workspaceID, f.data.Viewer.ID, session)
			auth, err = WithAttachmentSessionPolicy(auth, policy, time.Now().Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			deletion := documentDeleteFence{root: root, key: RecordKey{"documents", id}, version: version}
			exec("INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')", workspace)
			switch tc.name {
			case "attach/expired-session":
				exec("UPDATE auth_sessions SET expires_at=? WHERE token_hash=?", formatStoredTime(time.Unix(1, 0)), tokenHash(session))
			case "attach/expired-policy":
				// The browser's workspace deadline can precede session expiry.
				*auth.Value(attachmentAuthorityKey{}).(attachmentAuthority).expires = time.Unix(1, 0)
			case "attach/revoked":
				exec("INSERT INTO workspace_authz_epochs(workspace_id,epoch) VALUES(?,1) ON CONFLICT(workspace_id) DO UPDATE SET epoch=workspace_authz_epochs.epoch+1", stamp.workspaceID)
			case "attach/changed-policy":
				exec("UPDATE record_journal_mode SET generation='changed' WHERE id=1")
			case "attach/disabled-journal":
				exec("UPDATE record_journal_mode SET enabled=0 WHERE id=1")
			case "attach/moved-root", "delete/moved-root":
				exec("UPDATE record_versions SET version=version+1 WHERE workspace_key=? AND field='@core' AND record_key='root'", workspace)
			case "attach/changed-version", "delete/changed-version":
				exec("UPDATE record_versions SET version=version+1 WHERE workspace_key=? AND field='documents' AND record_key=?", workspace, id)
			case "attach/missing-root":
				exec("DELETE FROM record_versions WHERE workspace_key=? AND field='@core' AND record_key='root'", workspace)
			case "attach/changed-settings":
				exec("INSERT INTO metadata_field_versions(workspace_key,field,version) VALUES(?,'workspaceSettings',1) ON CONFLICT(workspace_key,field) DO UPDATE SET version=metadata_field_versions.version+1", workspace)
			case "attach/duplicate-slug":
				if ok, err := a.attachmentIDUnambiguous(ctx, id); err != nil || !ok {
					t.Fatalf("initial ID lookup = %t, %v", ok, err)
				}
				exec("INSERT INTO metadata_catalog_relations(workspace_key,field,record_key,relation,value_hash,value) VALUES(?,'documents','other','slugId',?,?)", workspace, metadataFingerprint([]byte(id)), id)
				exec("UPDATE record_journal_mode SET capturing=0 WHERE id=1")
			}
			switch tc.name {
			case "delete/missing-mode":
				exec("DELETE FROM record_journal_mode WHERE id=1")
				deletion.generation = generation
				err = deletion.check(ctx, a, "", nil)
			case "delete/moved-root", "delete/changed-version", "delete/gap":
				err = deletion.lock(ctx, a)
			case "attach/duplicate-slug":
				err = upload.check(ctx, a, nil)
			default:
				err = upload.lock(auth, a, nil)
			}
			if err != tc.want {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

// Restore locks the trash row before the root and uses the consumed
// entry's generation check after the flush.
func TestPointDocumentRestoreRefusalOrder(t *testing.T) {
	peer, view, workspace := pointRestoreFixture(t)
	ctx := ContextWithActor(t.Context(), peer.data.Viewer)
	source, err := view.retainMetadataLogicalSource(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	owner := &ResourceRead{store: view, source: source}
	defer owner.Close()
	if err := owner.reserve(ctx, 128<<10); err != nil {
		t.Fatal(err)
	}
	profile := &portfolioDocumentImage{ref: restorePeerEntryID, restore: &portfolioDocumentRestore{}}
	f, err := view.beginDocumentRestore(ctx, owner, workspace, profile)
	if err != nil || f == nil {
		t.Fatalf("restore fence present=%v, error=%v", f != nil, err)
	}
	defer f.entry.source.Release()
	for _, tc := range []struct {
		name string
		want error
	}{
		{"moved-root", ErrConcurrentWrite},
		{"missing-mode", sql.ErrNoRows},
		{"capture-off-missing-workspace", ErrRecordJournalCoverage},
		{"missing-workspace", sql.ErrNoRows},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := beginFenceTx(t, view)
			a := newSmallRecordAttempt(view, tx, owner, workspace, f.entry.stamp, source)
			if _, err := tx.ExecContext(ctx, "INSERT INTO record_journal_coverage(workspace_key,phase,last_field,last_key) VALUES(?,0,'','')", workspace); err != nil {
				t.Fatal(err)
			}
			var got error
			switch tc.name {
			case "moved-root":
				if _, err := tx.ExecContext(ctx, "UPDATE record_versions SET version=version+1 WHERE workspace_key=? AND field='@core' AND record_key='root'", workspace); err != nil {
					t.Fatal(err)
				}
				got = f.lock(ctx, a, *profile.restore.document, func() error { return a.lockAuthorizationEpoch(ctx, f.entry.epoch) })
			case "missing-mode":
				if _, err := tx.ExecContext(ctx, "DELETE FROM record_journal_mode WHERE id=1"); err != nil {
					t.Fatal(err)
				}
				got = f.entry.check(ctx, a, "", nil)
			default:
				a.workspace += "-missing"
				if tc.name == "capture-off-missing-workspace" {
					if _, err := tx.ExecContext(ctx, "UPDATE record_journal_mode SET capturing=0 WHERE id=1"); err != nil {
						t.Fatal(err)
					}
				}
				got = f.entry.check(ctx, a, "", nil)
			}
			if got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
