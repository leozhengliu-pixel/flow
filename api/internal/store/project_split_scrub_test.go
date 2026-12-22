package store

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Model the copies still on disk after the member directory was anonymized.
// Each project has just one affected child so an earlier mismatch cannot
// mask a failure in another projection.
func TestProjectSplitScrubPersonCopies(t *testing.T) {
	member := domain.User{
		ID: "former-member-09876543", Name: "private-name", DisplayName: "private-display",
		Email: "private-mail@example.test", AvatarURL: "/private-avatar.png", UserID: "private-account",
		Username: "private-handle", JobTitle: "private-title", Active: true, EmailVerified: true,
	}
	deleted := domain.DeletedUserIdentity(member.ID)
	deleted.Active, deleted.EmailVerified = member.Active, member.EmailVerified
	other := domain.User{ID: "other", Name: "other-name", DisplayName: "Keep me", Email: "other@example.test"}
	stamp := time.Unix(1700000000, 123).UTC()
	longID := strings.Repeat("m", 190)
	for _, kind := range []string{projectCommentKind, projectRevisionKind, projectMilestoneField} {
		t.Run(kind, func(t *testing.T) {
			project := func(person domain.User) domain.Project {
				root := "root"
				p := domain.Project{
					ID: "project", Name: "Keep project", Description: "Keep description",
					Comments: []domain.Comment{
						{ID: root, Body: "Keep thread", User: other, CreatedAt: stamp},
						{ID: "reply", Body: "Keep reply", User: other, ParentID: &root, CreatedAt: stamp},
					},
					DescriptionRevisions: []domain.ProjectDescriptionRevision{
						{ID: "new", ProjectID: "project", Description: "Keep recent", Author: other, CreatedAt: stamp},
						{ID: "old", ProjectID: "project", Description: "Keep previous", Author: other, CreatedAt: stamp},
					},
					Milestones: []domain.ProjectMilestone{
						{ID: "short", ProjectID: "project", Name: "Keep first"},
						{ID: longID, ProjectID: "project", Name: "Keep second", Description: "Keep milestone",
							DescriptionRevisions: []domain.ProjectDescriptionRevision{
								{ID: "nested", ProjectID: "project", Description: "Keep nested", Author: other, CreatedAt: stamp},
							}},
					},
					ProgressHistory:        []domain.ProjectProgressHistoryPoint{{Date: stamp, Value: 1.25, ScopeEstimate: 8}},
					ProgressHistoryCompact: true,
				}
				switch kind {
				case projectCommentKind:
					p.Comments[1].User = person
					p.Comments[1].BodyData = map[string]any{"mention": map[string]any{"id": person.ID, "label": person.DisplayName}}
				case projectRevisionKind:
					p.DescriptionRevisions[0].Author = person
				case projectMilestoneField:
					p.Milestones[1].DescriptionRevisions[0].Author = person
				}
				return p
			}
			before, want := project(member), project(deleted)
			f := verifiedProjectFixture(t, before)
			ctx, w := ContextWithActor(t.Context(), f.data.Viewer), f.data.Workspace
			if err := f.verifyProjectSplitWorkspace(ctx, w.URLKey, w.ID); err != nil {
				t.Fatalf("before scrub: %v", err)
			}
			probe, err := f.BoundedMetadataViewForTesting(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if !probe.BoundedMetadataEnabled() {
				t.Fatal("expected bounded scrub")
			}
			progressVersion := func() string {
				t.Helper()
				v, missing, err := f.RecordVersion(ctx, w.URLKey, projectSplitProgressKey(before.ID))
				if err != nil || missing || v == "" {
					t.Fatalf("missing progress: %v", err)
				}
				return v
			}
			private := []string{member.Name, member.DisplayName, member.Email, member.AvatarURL, member.UserID, member.Username, member.JobTitle}
			if leaks := probe.PersonalDataLeaks(ctx, w.URLKey, private...); len(leaks) == 0 {
				t.Fatal("missing stored identity before scrub")
			}
			version, head := progressVersion(), scaleHead(t, f)
			if n, err := probe.ScrubPersonCopies(ctx, w.URLKey, member.ID); err != nil || n != 2 {
				t.Fatalf("expected parent and one child, scrubbed %d: %v", n, err)
			}
			if leaks := probe.PersonalDataLeaks(ctx, w.URLKey, private...); len(leaks) != 0 {
				t.Errorf("identity left on disk: %v", leaks)
			}
			var raw []byte
			if err := f.db.QueryRowContext(ctx, "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", w.URLKey, before.ID).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var got domain.Project
			if err := json.Unmarshal(raw, &got); err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("unexpected project or anonymized identity: %v", err)
			}
			checkProjectChildRows(t, f, want)
			assertMilestoneRows(t, f, want)
			checkProjectSplitProgress(t, f, want)
			if progressVersion() != version {
				t.Error("rewrote unrelated progress")
			}
			milestone := projectMilestoneKey(before.ID, longID)
			child := milestone
			switch kind {
			case projectCommentKind:
				child = RecordKey{Kind: kind, ID: `["project","reply"]`}
			case projectRevisionKind:
				child = RecordKey{Kind: kind, ID: `["project","new"]`}
			}
			page, err := f.ReadCommittedChanges(ctx, w.ID, head, 10, 256<<10)
			if err != nil || len(page.Transactions) != 1 {
				t.Fatalf("expected one scrub transaction: %v", err)
			}
			keys := map[RecordKey]bool{}
			for _, delta := range page.Transactions[0].Records {
				keys[delta.Key] = !delta.Deleted
			}
			if len(keys) != 2 || !keys[RecordKey{Kind: "projects", ID: before.ID}] || !keys[child] {
				t.Errorf("expected one live parent and child delta, got %v", keys)
			}

			// Exercise the three consumers independently. A forward mismatch
			// would otherwise short-circuit the workspace scan before reverse.
			if err := f.verifyProjectSplit(ctx, w.URLKey, w.ID, before.ID); err != nil {
				t.Errorf("forward after scrub: %v", err)
			}
			var cursor projectOrphanCursor
			for cursor.source != projectOrphanEnd {
				next, err := f.checkProjectSplitOrphans(ctx, w.URLKey, w.ID, cursor, MetadataRecordBatchMaxKeys)
				if err != nil || next == cursor {
					t.Errorf("reverse after scrub: %v", err)
					break
				}
				cursor = next
			}
			tx := projectSplitTx(t, f)
			found, err := tx.lockLongMilestoneRow(ctx, w.URLKey, metadataRecordKey{milestone.Kind, milestone.ID}, before.ID, longID)
			_ = tx.Rollback()
			if !strings.HasPrefix(milestone.ID, "h") || err != nil || !found {
				t.Errorf("long milestone identity after scrub: %v", err)
			}
			head = scaleHead(t, f)
			if n, err := probe.ScrubPersonCopies(ctx, w.URLKey, member.ID); err != nil || n != 0 || scaleHead(t, f) != head {
				t.Errorf("repeat scrub wrote %d values: %v", n, err)
			}
		})
	}
}
