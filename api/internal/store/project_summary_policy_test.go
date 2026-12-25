package store

import (
	"errors"
	"flow/api/internal/domain"
	"reflect"
	"testing"
)

func TestProjectScopedSummaryNextPolicy(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	actor, token := rotationMember(t, f, true)
	view := coldIncrementalReloadedView(t, f, ws)
	ctx := t.Context()
	write := WithProjectResourceSession(summaryEditContext(ctx, actor), token, allowProjectFixtureMethod)
	initial := view.MetadataWorkUsedForTesting()
	before, _, _ := view.residentStamp(ws)
	for i, value := range []string{"one", "two"} {
		if err := editSummary(write, view, ws, value, nil); err != nil {
			t.Fatal(err)
		}
		stamp, _, known := view.residentStamp(ws)
		pinned, err := view.retainMetadataLogicalSource(ctx, ws)
		if err != nil {
			t.Fatal(err)
		}
		// The edit changes no field of the policy, which stays current with it.
		exact := known && pinned.Stamp().revision > before.revision && pinned.Stamp() == stamp && !pinned.behind.Load()
		source, behind := pinned.Stamp(), pinned.behind.Load()
		pinned.Release()
		if !exact {
			t.Fatalf("edit %d: need a current source and policy: source=%+v behind=%t policy=%+v known=%t", i, source, behind, stamp, known)
		}
		fresh := coldIncrementalReloadedView(t, f, ws)
		want, ok := fresh.IssueAccessMetadata(ctx, ws)
		if !ok || len(want.Teams) == 0 {
			t.Fatal("missing policy")
		}
		if i == 1 {
			view.mu.Lock()
			other := cloneBootstrap(view.workspaces[ws])
			other.Teams[0].Key = "OTHER"
			other.TeamSettings = map[string]domain.TeamSettings{}
			view.workspaces[ws] = other
			// An older policy must not answer for the newer source.
			view.metadataResidency.mu.Lock()
			view.metadataResidency.stamps[ws] = before
			view.metadataResidency.mu.Unlock()
			view.mu.Unlock()
		}
		for _, behind := range []bool{false, true} {
			if behind && i == 0 {
				continue
			}
			if behind {
				view.metadataResidency.mu.Lock()
				view.metadataResidency.logical[ws].behind.Store(true)
				view.metadataResidency.mu.Unlock()
			}
			queries := 0
			traced := WithSQLStatementObserver(ctx, func(string) { queries++ })
			read, err := view.BeginIssueReadSnapshot(traced, ws)
			if err != nil {
				t.Fatal(err)
			}
			count := queries
			got, ok := view.IssueAccessMetadata(read.Context(), ws)
			_, endErr := read.End()
			if behind {
				if _, err := f.db.ExecContext(ctx, "UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?", f.data.Workspace.ID); err != nil {
					read.Close()
					t.Fatal(err)
				}
			}
			allowed := read.Validate()
			read.Close()
			if !ok || endErr != nil || !reflect.DeepEqual(got, want) || (behind && !errors.Is(allowed, ErrResourceAccessChanged)) || (!behind && allowed != nil) {
				t.Fatalf("policy mismatch at %d behind=%t ok=%t equal=%t end=%v validation=%v", i, behind, ok, reflect.DeepEqual(got, want), endErr, allowed)
			}
			if work := view.MetadataWorkUsedForTesting(); work != initial {
				t.Fatalf("work=%d initial=%d", work, initial)
			}
			t.Logf("iteration=%d behind=%t policy statements=%d", i, behind, count)
			if (!behind && count != 1) || (behind && count <= 1) {
				t.Errorf("unexpected policy SQL count %d behind=%t", count, behind)
			}
		}
	}
}
