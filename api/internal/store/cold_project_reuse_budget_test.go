package store

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestColdIncrementalPublicationProjectRowBudget(t *testing.T) {
	s := &SQLiteStore{metadataResidency: newMetadataResidency()}
	for _, tc := range []struct {
		name  string
		limit int
		keep  bool
	}{{"declined", 1 << 20, false}, {"admitted", 8 << 20, true}} {
		t.Run(tc.name, func(t *testing.T) {
			b := newMetadataWorkBudget(tc.limit)
			s.metadataResidency.work = b
			ctx, demand := withMetadataWorkDemand(t.Context())
			plan := &coldPublishPlan{rows: map[string]map[string]reflect.Value{}}
			p := &coldProjectPatch{plan: plan, budget: newMetadataHydrationBudget()}
			value := reflect.ValueOf(domain.Project{ID: "p"})
			if p.keep(ctx, s, "too-large", make([]byte, MetadataRecordPageMaxBytes+1), value) || b.used != 0 {
				t.Fatal("oversized row retained or charged")
			}
			raw := []byte(`{"id":"p"}`)
			if p.keep(ctx, s, "p", raw, value) != tc.keep || plan.rows["projects"]["p"].IsValid() != tc.keep {
				t.Fatalf("unexpected optional admission for limit %d", tc.limit)
			}
			if tc.keep {
				if b.used != 2<<20 || demand.active != b.used {
					t.Fatalf("missing reservation: used=%d active=%d", b.used, demand.active)
				}
				if p.keep(ctx, s, "over-page", make([]byte, MetadataRecordPageMaxBytes), value) || len(plan.rows["projects"]) != 1 {
					t.Fatal("retained more than one page")
				}
			}
			p.close()
			if b.used != 0 || demand.active != 0 || demand.need != 0 {
				t.Fatalf("after release: used=%d active=%d need=%d", b.used, demand.active, demand.need)
			}
		})
	}
}

func TestColdIncrementalPublicationProjectRowOwnership(t *testing.T) {
	peer, view, ws := coldIncrementalFixture(t)
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	var key string
	if err := peer.MutateWorkspace(WithColdWork(t.Context(), "archive project"), ws, "project.archived", "", nil, func(data *domain.Bootstrap) error {
		for i := range data.Projects {
			if data.Projects[i].ID == "ci-project-03" {
				key = data.Projects[i].ID
				data.Projects[i].ArchivedAt = &at
				data.Projects[i].Summary = "private patch body"
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	tx, err := view.db.BeginTx(ctx, metadataReadOptions(view.dialect))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	after, err := view.readColdPublishState(ctx, tx, ws)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := after.records["projects"][key]; !ok || key == "" {
		t.Fatal("missing archived project")
	}
	labels := newColdLabelUses(view, ws, after)
	plan := &coldPublishPlan{rows: map[string]map[string]reflect.Value{}}
	p := &coldProjectPatch{plan: plan, budget: newMetadataHydrationBudget()}
	defer p.close()
	if _, err := labels.use(ctx, tx, after, key, p); err != nil {
		t.Fatal(err)
	}
	row := plan.rows["projects"][key]
	if !row.IsValid() {
		t.Fatal("patch row was not retained")
	}
	project := row.Interface().(domain.Project)
	if project.Summary != "private patch body" || project.ArchivedAt == nil || len(project.LabelIDs) != 1 {
		t.Fatal("missing project patch input")
	}
	label := project.LabelIDs[0]
	project.LabelIDs[0] = "mutated"
	*project.ArchivedAt = time.Time{}
	cached, err := labels.use(ctx, tx, after, key, nil)
	if err != nil || cached.Summary != "" || cached.ArchivedAt == nil || !cached.ArchivedAt.Equal(at) || len(cached.LabelIDs) != 1 || cached.LabelIDs[0] != label {
		t.Fatalf("patch storage leaked to the label cache: %v", err)
	}
}

func TestColdIncrementalPublicationProjectRowRace(t *testing.T) {
	peer, view, ws := coldIncrementalFixture(t)
	edit := func(text string) {
		t.Helper()
		if err := peer.MutateWorkspace(WithColdWork(t.Context(), "peer edits"), ws, "project.updated", "", nil, func(data *domain.Bootstrap) error {
			data.Projects[3].Summary = text
			data.Projects[4].Summary = text
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	edit("earlier")
	hook := func() {
		residentReloadBeforeInstall.Store(nil)
		edit("later")
	}
	residentReloadBeforeInstall.Store(&hook)
	defer residentReloadBeforeInstall.Store(nil)
	var trace WorkspaceReloadTrace
	reads := 0
	ctx := WithSQLStatementArgsObserverForTesting(WithWorkspaceReloadTrace(t.Context(), &trace), func(query string, args []any) {
		if len(args) == 4 && args[1] == ws && args[2] == "projects" &&
			strings.Contains(query, "FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?") {
			reads++
		}
	})
	if err := view.RefreshInstalledMetadataSource(ctx, ws); err != nil {
		t.Fatal(err)
	}
	got := coldIncrementalAssertExact(t, peer, view, ws, "newer peer project rows")
	if got.Projects[3].Summary != "later" || got.Projects[4].Summary != "later" ||
		trace.DeltaRaces != 1 || trace.DeltaAttempts != 2 || reads != 4 {
		t.Fatalf("project rows must be read once each per snapshot: reads=%d trace=%+v", reads, trace)
	}
}
