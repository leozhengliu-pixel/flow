package store

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Loading a legacy document may synthesize its creator permission. A title
// edit holding a shared epoch lock must not write a policy change as well.
func TestAuthzEpochEditorSaveLegacyOwner(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace, ref := f.data.Workspace.URLKey, "document_point_00"
	seedDocumentPointDocuments(t, f, time.Now().UTC())
	if report, err := f.PrepareBoundedMetadata(t.Context()); err != nil || !report.Ready {
		t.Fatalf("prepare ready=%v err=%v", report.Ready, err)
	}
	read := func() (domain.Document, string) {
		t.Helper()
		var raw []byte
		if err := f.db.QueryRowContext(t.Context(), "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?", workspace, ref).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var d domain.Document
		if err := json.Unmarshal(raw, &d); err != nil {
			t.Fatal(err)
		}
		epoch, err := readAuthzEpoch(t.Context(), f.db, f.data.Workspace.ID)
		if err != nil {
			t.Fatal(err)
		}
		return d, epoch
	}
	initial, _ := read()
	if len(initial.Permissions) != 0 || initial.Creator.ID == "" {
		t.Fatal("fixture requires an original creator and no stored permissions")
	}
	view := coldIncrementalReloadedView(t, f, workspace)
	if !view.DocumentPointSaveEnabled() {
		t.Fatal("point save disabled")
	}
	for i, title := range []string{"First edit", "Next edit"} {
		before, epoch := read()
		ctx := WithMetadataOutputOwner(withMutationAggregateID(t.Context(), ref), func(close func()) bool { t.Cleanup(close); return true })
		var shared, exclusive bool
		ctx = WithSQLStatementObserver(ctx, func(q string) {
			if strings.Contains(q, "SELECT epoch FROM workspace_authz_epochs WHERE workspace_id=") {
				shared = shared || strings.Contains(q, "FOR SHARE")
				exclusive = exclusive || strings.Contains(q, "FOR UPDATE")
			}
		})
		profile := &documentUpdateImageProfile{request: DocumentUpdateWriteRequest{Ref: ref, EditorSave: true}}
		outcome := &residentWriteOutcome{}
		handled, err := view.writeResidentDocument(ctx, workspace, "document.updated", nil, profile, func(data *domain.Bootstrap) (string, error) {
			if len(data.Documents[0].Permissions) == 0 {
				t.Error("creator permission missing from loaded document")
			}
			data.Documents[0].Title = title
			return ref, nil
		}, false, outcome)
		if err != nil || !handled || !outcome.written {
			t.Fatalf("edit=%d handled=%v written=%v err=%v", i, handled, outcome.written, err)
		}
		after, now := read()
		t.Logf("edit=%d stored grants=%d->%d epoch changed=%t shared=%t exclusive=%t", i, len(before.Permissions), len(after.Permissions), epoch != now, shared, exclusive)
		if after.Title != title {
			t.Fatal("title not saved")
		}
		if epoch != now && view.dialect != "sqlite" && (!exclusive || shared) {
			t.Error("editor save changed policy without an exclusive epoch lock")
		}
		if i == 1 && (epoch != now || view.dialect != "sqlite" && !shared) {
			t.Error("ordinary second edit must be policy neutral")
		}
	}
}

func TestAuthzEpochEditorSaveStoredPaths(t *testing.T) {
	for _, tc := range []struct {
		field, before, after string
		neutral              bool
	}{
		{"documents", `{"id":"x","creator":{"id":"u"}}`, `{"id":"x","creator":{"id":"u"},"permissions":[{"userId":"u"}]}`, false},
		{"documents", `{"id":"x","creator":{"id":"u"}}`, `{"id":"x","creator":{"id":"u","name":"A"},"title":"edit"}`, true},
		{"documents", `{"id":"x","creator":{"id":"u"}}`, `{"id":"x","creator":{"id":"v"}}`, false},
		{"documents", `{"id":"x","teamIds":[]}`, `{"id":"x"}`, false},
		{"projects", `{"id":"x","teamIds":["t"]}`, `{"id":"x","teamIds":["t"],"resources":[]}`, true},
		{"projects", `{"id":"x","teamIds":["a"]}`, `{"id":"x","teamIds":["b"]}`, false},
	} {
		if editorPolicyUnchanged(tc.field, []byte(tc.before), []byte(tc.after)) != tc.neutral {
			t.Errorf("incorrect classification of %s -> %s", tc.before, tc.after)
		}
	}
}

func TestAuthzEpochLockMissingIssueRowRace(t *testing.T) {
	f := newAuthzEpochLockFixture(t)
	ctx := t.Context()
	if _, err := f.writer.db.ExecContext(ctx, "DELETE FROM workspace_authz_epochs WHERE workspace_id=?", f.workspaceID); err != nil {
		t.Fatal(err)
	}
	epoch := f.epoch(t)
	held := f.begin(t, f.writer)
	inserted := false
	observe := WithSQLStatementObserver(ctx, func(q string) {
		if !inserted && strings.Contains(q, "INSERT INTO workspace_authz_epochs") {
			inserted = true
			if _, err := f.waiter.db.ExecContext(ctx, "INSERT INTO workspace_authz_epochs(workspace_id,epoch) VALUES(?,0)", f.workspaceID); err != nil {
				t.Fatal(err)
			}
		}
	})
	if err := f.issueCheck(observe, f.writer, held, true, epoch); err != nil {
		t.Fatal(err)
	}
	if !inserted {
		t.Fatal("did not exercise concurrent initialization")
	}
	policy := f.begin(t, f.waiter)
	if err := f.policyWrite(ctx, policy, f.otherRole()); !databaseLockWait(err) {
		t.Fatalf("policy writer passed after concurrent initialization: %v", err)
	}
}
