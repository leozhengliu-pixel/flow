//go:build loadtest

package store

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Use the load rig's project shape and phase transition. Let one peer miss
// several initial member writes, with no intervening directory refresh.
func TestProjectSplitSummaryPeerMiss(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, w := t.Context(), f.data.Workspace
	const count = 12
	spec := SyntheticMetadata{Projects: count, ProjectBytes: 4096, TeamIDs: []string{f.data.Teams[0].ID}}
	tx := projectSplitTx(t, f)
	for i := range count {
		p := scaleSyntheticProject(f.data.Viewer, spec, i, time.Unix(1700000000, 0).UTC())
		journalScalePut(t, tx, w.URLKey, "projects", p.ID, p)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := advanceRigProjects(ctx, f.SQLiteStore, w.URLKey, w.ID, SyntheticProjectID(0), projectSplitComplete); err != nil {
		t.Fatal(err)
	}
	var members [4]domain.User
	var tokens [4]string
	for i := range members {
		members[i], tokens[i] = rotationMember(t, f, false)
	}
	peer := coldIncrementalReloadedView(t, f, w.URLKey)
	writer := coldIncrementalReloadedView(t, f, w.URLKey)
	base, reason := peer.captureColdPublishBase(ctx, w.URLKey)
	if base == nil {
		t.Fatal(reason)
	}
	defer base.release()
	if len(base.state.records["projects"]) != count || !base.exactProjectBase() {
		t.Fatal("expected twelve independently stored projects")
	}
	var keys []string
	for i := range 7 {
		actor, token := members[i%len(members)], tokens[i%len(members)]
		id, summary := SyntheticProjectID(i), fmt.Sprintf("member edit %d", i)
		write := WithProjectResourceSession(summaryEditContext(ctx, actor), token, allowProjectFixtureMethod)
		scope := MetadataRecordScope{Write: []RecordKey{{"projects", id}}}
		handled, err := writer.TryProjectSummary(write, w.URLKey, w.ID, id, domain.ProjectMutationInput{Summary: &summary}, scope, func(data *domain.Bootstrap) error {
			if len(data.Projects) != 1 || data.Projects[0].ID != id || data.Viewer.ID != actor.ID {
				return ErrMetadataRecordQuery
			}
			data.Projects[0].Summary = summary
			data.Projects[0].UpdatedAt = time.Now().UTC()
			return nil
		})
		if err != nil || !handled {
			t.Fatalf("write %d handled=%v err=%v", i, handled, err)
		}
		keys = append(keys, id)
		if len(keys) != 1 && len(keys) != 4 && len(keys) != 7 {
			continue
		}
		queries, content := 0, 0
		observation := WithSQLStatementObserver(ctx, func(q string) {
			queries++
			if strings.Contains(q, "FROM workspace_content_records") {
				content++
			}
		})
		prepared, err := peer.prepareColdPublication(observation, base)
		if err != nil || prepared == nil {
			t.Fatalf("edits=%d prepare: %v", len(keys), err)
		}
		plan := prepared.plan
		users := prepared.changes["users"]
		if users == nil || len(users.keys) != min(len(keys), len(members)) {
			prepared.close()
			t.Fatalf("unexpected directory changes: %s", describeColdPublishChanges(prepared.changes))
		}
		_, exact, scanErr := compactProjectUserReaders(ctx, base.source, base.state, prepared.state, prepared.changes)
		t.Logf("edits=%d changes=[%s] usersExact=%t patch=%t rebuild=%t input=%t keys=%d sql=%d content=%d", len(keys), describeColdPublishChanges(prepared.changes), exact, plan.patch["projects"], plan.rebuild["projects"], plan.part["projects"], len(plan.keys["projects"]), queries, content)
		prepared.close()
		if scanErr != nil || !exact || !slices.Equal(plan.keys["projects"], keys) {
			t.Fatalf("directory evidence exact=%t err=%v", exact, scanErr)
		}
		if len(keys) <= count/2 && (!plan.patch["projects"] || plan.part["projects"] || plan.rebuild["projects"]) {
			t.Error("sparse edits caused a full project recovery")
		}
	}
}
