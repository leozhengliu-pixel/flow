package store

import (
	"reflect"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestHotCacheErasedAttachmentCreator(t *testing.T) {
	for name, pair := range peerStoreSets(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			writer, reader := pair[0], pair[1]
			person := scaleUser(t, writer)
			workspace, base := cacheWindowWorkspace(t, writer)
			workspaceID, err := writer.WorkspaceIDForKey(ctx, workspace)
			if err != nil {
				t.Fatal(err)
			}
			if err := writer.EnsureWorkspaceMembership(ctx, workspaceID, person.ID); err != nil {
				t.Fatal(err)
			}
			// The credit when the file was added differs from the directory today.
			credit := person
			credit.DisplayName = "Original credit"
			external := domain.User{ID: "external-author", DisplayName: "Outside author"}
			// createPeerIssue uses the ID as the numeric suffix of the identifier.
			const issueID = "1"
			base.Attachments = []domain.Attachment{
				{ID: "file", IssueID: issueID, Creator: credit},
				{ID: "link", IssueID: issueID, Creator: external},
			}
			base.PreviousIdentifiers = []string{"OLD-1"}
			issue := createPeerIssue(t, writer, workspace, issueID, base)
			query := IssueRecordQuery{Workspace: workspace}
			if err := writer.RemoveMember(ctx, workspaceID, person.ID); err != nil {
				t.Fatal(err)
			}
			refs, err := writer.readIssueReferences(ctx, workspace, []string{person.ID})
			if err != nil || refs.users[person.ID].DisplayName != person.DisplayName || refs.users[person.ID].Deleted {
				t.Fatalf("departed user missing from directory: %v", err)
			}
			check := func(path string, got domain.Issue, err error, want domain.User) {
				t.Helper()
				if err != nil || got.Version != issue.Version || len(got.Attachments) != 2 {
					t.Fatalf("%s: version %d, attachments %d, error %v", path, got.Version, len(got.Attachments), err)
				}
				if !reflect.DeepEqual(got.Attachments[0].Creator, want) || !reflect.DeepEqual(got.Attachments[1].Creator, external) {
					t.Errorf("%s: unexpected attachment credits %q, %q", path, got.Attachments[0].Creator.DisplayName, got.Attachments[1].Creator.DisplayName)
				}
			}
			current, err := reader.AuthorizedIssueRecord(ctx, query, issue.Identifier)
			check("peer before erasure", current, err, credit)
			before, err := reader.IssueRecord(ctx, workspace, "OLD-1")
			check("left workspace", before, err, credit)
			keys := []string{issue.ID, issue.Identifier, "OLD-1"}
			cache := reader.hotCache()
			stale := make(map[string][]byte)
			for _, key := range keys[:2] {
				raw, err := cache.CacheGet(ctx, cache.CacheKey(workspace, "issue", key))
				if err != nil || len(raw) == 0 {
					t.Fatalf("warm %s: %v", key, err)
				}
				stale[key] = raw
			}
			// Former identifiers are not cached here, but an older server may still store them.
			if raw, err := cache.CacheGet(ctx, cache.CacheKey(workspace, "issue", "OLD-1")); err == nil && len(raw) != 0 {
				t.Fatal("former identifier was cached")
			}
			stale["OLD-1"] = stale[issue.ID]

			// Check the directory change independently of rewriting stored bodies.
			deleted := domain.DeletedUserIdentity(person.ID)
			tx := beginFenceTx(t, writer)
			journalScalePut(t, tx, workspace, "users", person.ID, deleted)
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			memory := domain.Bootstrap{Users: []domain.User{deleted}, Issues: []domain.Issue{before}}
			refreshIssueReferences(&memory)
			check("memory", memory.Issues[0], nil, deleted)
			candidates := []domain.Issue{before}
			held := &ResourceRead{store: reader}
			defer held.Close()
			err = reader.resolveIssueCandidateReferences(ctx, workspace, held, candidates)
			check("candidate", candidates[0], err, deleted)
			check("original copy", before, nil, credit)
			reads := 0
			observed := WithSQLStatementObserver(ctx, func(sql string) {
				if strings.Contains(sql, "FROM workspace_metadata_records") {
					reads++
				}
			})
			direct, err := reader.AuthorizedIssueRecordByID(observed, query, issue.ID)
			check("SQL detail", direct, err, deleted)
			version, err := reader.RealtimeSourceVersion(ctx, workspace)
			if err != nil {
				t.Fatal(err)
			}
			source, err := reader.ReadRealtimeIssueSource(observed, workspace, []string{issue.ID}, version)
			if err != nil {
				t.Fatal(err)
			}
			projected := source.project(query, []string{issue.ID})
			if len(projected) != 1 {
				t.Fatal("missing realtime issue")
			}
			check("realtime", projected[0], nil, deleted)
			if count, err := writer.ScrubPersonCopies(ctx, workspace, person.ID); err != nil || count == 0 {
				t.Fatalf("scrubbed %d values: %v", count, err)
			}
			// A peer may still publish the earlier body under any of its aliases.
			for key, raw := range stale {
				if err := cache.CacheSet(ctx, cache.CacheKey(workspace, "issue", key), raw, 0); err != nil {
					t.Fatal(err)
				}
			}
			detail, err := reader.AuthorizedIssueRecord(observed, query, issue.Identifier)
			check("peer detail", detail, err, deleted)
			if reads != 3 {
				t.Errorf("directory reads = %d, want one each for SQL, realtime and cached detail", reads)
			}
			for _, key := range keys {
				got, err := writer.IssueRecord(ctx, workspace, key)
				check(key, got, err, deleted)
			}
		})
	}
}
