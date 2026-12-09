package store

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestLegacyResourceWindowSnapshotAuthorization(t *testing.T) {
	f := journalScaleDatabase(t)
	workspace, principal := f.data.Workspace.URLKey, f.data.Viewer.ID
	for _, test := range []struct {
		name        string
		cold        bool
		policyWrite bool
	}{
		{name: "installed revision churn"},
		{name: "canonical revision churn", cold: true},
		{name: "policy change after projection", policyWrite: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := f.ReloadWorkspace(t.Context(), workspace); err != nil {
				t.Fatal(err)
			}
			advanceRevision := func() {
				result, err := f.db.ExecContext(t.Context(), `UPDATE workspace_cache_revisions SET revision=revision+1 WHERE workspace_key=? AND kind=?`, workspace, cacheKindMetadata)
				if err != nil {
					t.Fatal(err)
				}
				if count, err := result.RowsAffected(); err != nil || count == 0 {
					t.Fatalf("advance metadata revision: rows=%d err=%v", count, err)
				}
			}
			membersRead, changed := false, false
			checks := 0
			var stamp copyStamp
			var epoch string
			ctx := WithSQLStatementObserver(t.Context(), func(query string) {
				if strings.HasPrefix(query, workspaceMembersSQL+` ORDER BY`) {
					membersRead = true
				}
				if !membersRead || !strings.HasPrefix(query, "SELECT "+metadataStampColumns) {
					return
				}
				checks++
				// The first check after ListMembers resolves the projected policy.
				// Change SQL just before the window performs its final live check.
				if checks != 2 {
					return
				}
				changed = true
				if !test.policyWrite {
					advanceRevision()
					return
				}
				teamID := f.data.Teams[0].ID
				scope := MetadataRecordScope{Write: []RecordKey{{Kind: "teams", ID: teamID}}}
				if err := f.MutateWorkspaceScoped(t.Context(), workspace, "team.updated", teamID, nil, scope, func(data *domain.Bootstrap) error {
					data.Teams[0].Private = true
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			})
			var data domain.Bootstrap
			var revision string
			readErr := f.withColdMetadataRead(ctx, func(ctx context.Context, facade *SQLiteStore) error {
				if test.cold {
					advanceRevision()
				}
				var err error
				stamp, epoch, err = f.accessStampAndEpoch(t.Context(), workspace)
				if err != nil || epoch == "" {
					t.Fatalf("read window authority: epoch=%q err=%v", epoch, err)
				}
				data, revision, err = facade.ResourceWindowMetadata(ctx, workspace, principal, nil, "members")
				return err
			})
			current, currentEpoch, err := f.accessStampAndEpoch(t.Context(), workspace)
			if err != nil || !changed || current == stamp || (currentEpoch != epoch) != test.policyWrite {
				t.Fatalf("write did not interleave as planned: %t, stamp %v -> %v, epoch %q -> %q, err=%v", changed, stamp, current, epoch, currentEpoch, err)
			}
			if test.policyWrite {
				if !errors.Is(readErr, ErrAuthForbidden) || !errors.Is(readErr, ErrResourceAccessChanged) || len(data.Members) != 0 {
					t.Fatal("window escaped after a policy change", readErr)
				}
				return
			}
			if readErr != nil || revision != strconv.FormatInt(stamp.revision, 10) || !slices.ContainsFunc(data.Members, func(member domain.WorkspaceMember) bool { return member.User.ID == principal }) {
				t.Fatalf("member window after revision churn: revision=%q want=%d err=%v", revision, stamp.revision, readErr)
			}
		})
	}
}

func TestScaleCanonicalDirectoryAndCursorBindings(t *testing.T) {
	t.Setenv("FLOW_CONNECTOR_SECRET_KEY", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("p", 32))))
	for driver, repo := range resourceAccessScaleStores(t) {
		t.Run(driver, func(t *testing.T) {
			workspace, principal := repo.data.Workspace.URLKey, repo.data.Viewer.ID
			if err := repo.MutateWorkspace(WithColdWork(ContextWithActor(t.Context(), repo.data.Viewer), "workspace fixture"), workspace, "p20.fixture", "", nil, func(data *domain.Bootstrap) error {
				at := time.Now().UTC()
				doc := domain.Document{ID: "p20-doc", Title: "P20 header", Creator: data.Viewer, CreatedAt: at, UpdatedAt: at, Content: strings.Repeat("body", 1<<18), Revisions: []domain.DocumentRevision{{ID: "p20-history", Content: strings.Repeat("history", 1<<17)}}}
				data.Documents = append(data.Documents, doc)
				data.DocumentTemplates = append(data.DocumentTemplates, domain.DocumentTemplate{ID: "p20-template", Name: "P20 template", Content: "Template body"})
				data.ThreadSubscriptions = append(data.ThreadSubscriptions, domain.ThreadSubscription{ID: "p20-thread-subscription", UserID: principal, IssueID: doc.ID, CommentID: "p20-comment", State: "muted", CreatedAt: at, UpdatedAt: at})
				raw, _ := json.Marshal(doc)
				data.Trash = append(data.Trash, domain.TrashEntry{ID: "p20-trash", ResourceType: "document", ResourceID: doc.ID, Title: doc.Title, DeletedBy: data.Viewer, DeletedAt: time.Now().UTC(), Payload: raw})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
				t.Fatal(err)
			}
			for _, kind := range []string{"users", "documents", "trash"} {
				installed, revision, err := repo.ResourceWindowMetadata(scaleResourceOutputContext(t), workspace, principal, nil, kind)
				if err != nil {
					t.Fatal(kind, err)
				}
				canonical, stamp, epoch, err := repo.resourceWindowCanonicalMetadata(t.Context(), workspace, kind)
				if err != nil {
					t.Fatal(kind, err)
				}
				canonical, _, err = repo.resourceWindowProjectAt(t.Context(), workspace, principal, nil, canonical, stamp, epoch)
				if err != nil {
					t.Fatal(err)
				}
				if kind == "documents" && (!reflect.DeepEqual(installed.Documents, canonical.Documents) || canonical.Documents[len(canonical.Documents)-1].Content != "") {
					a, _ := json.Marshal(installed.Documents)
					b, _ := json.Marshal(canonical.Documents)
					t.Fatalf("canonical summary differs or fetched a body: installed=%s canonical=%s", a, b)
				}
				if kind == "users" && !reflect.DeepEqual(installed.Users, canonical.Users) {
					t.Fatal("canonical directory differs")
				}
				if len(installed.DocumentTemplates) != 1 || installed.DocumentTemplates[0].Content != "Template body" || !reflect.DeepEqual(installed.DocumentTemplates, canonical.DocumentTemplates) || !reflect.DeepEqual(installed.ThreadSubscriptions, canonical.ThreadSubscriptions) || len(canonical.ThreadSubscriptions) != 1 {
					t.Fatal("document actions lost templates or thread preferences")
				}
				if kind == "trash" && (len(canonical.Trash) != len(installed.Trash) || len(canonical.Trash[len(canonical.Trash)-1].Payload) > 4096) {
					t.Fatal("trash headers include a restore body")
				}
				access, err := repo.ResolveAccess(t.Context(), workspace, principal, nil)
				if err != nil {
					t.Fatal(err)
				}
				query := PageRequest{Kind: kind, Filter: "search"}
				cursor, err := SealResourceWindowCursor(access, query, revision, 7)
				if err != nil {
					t.Fatal(err)
				}
				query.Cursor = cursor
				if index, err := ResourceWindowCursor(access, query, revision); err != nil || index != 7 {
					t.Fatal("cursor did not round trip", err)
				}
				if _, err := ResourceWindowCursor(access, query, revision+"1"); err == nil {
					t.Fatal("cursor crossed a revision")
				}
				query.Filter = "different"
				if _, err := ResourceWindowCursor(access, query, revision); err == nil {
					t.Fatal("cursor crossed a query")
				}
			}
		})
	}
}
