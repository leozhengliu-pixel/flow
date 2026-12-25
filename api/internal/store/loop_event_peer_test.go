package store

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestLoopEventPeerEntities(t *testing.T) {
	for _, layout := range []string{"rows", "inline"} {
		t.Run(layout, func(t *testing.T) {
			f := newEventReceiverFixture(t)
			// The initial routing read agrees with SQL, but its generation
			// has no record for the incoming ID.
			initial, ok, err := f.view.BeginLoopScheduleRead(t.Context(), f.ws, "event")
			if err != nil || !ok || initial.routing != initial.source {
				t.Fatal("expected installed routing", err)
			}
			defer initial.Close()
			f.write(t, func(data *domain.Bootstrap) {
				data.Loops = []domain.Loop{receiverLoop("event", true)}
				data.Projects = []domain.Project{{ID: "target", Name: "New", TeamIDs: []string{f.team}, Description: "omit"}}
				data.Cycles = []domain.Cycle{{ID: "target", Name: "New", TeamID: f.team, Number: 3, Description: "omit"}}
				data.Initiatives = []domain.Initiative{{ID: "target", Name: "New", ProjectIDs: []string{"omit"}}}
				data.Releases = []domain.Release{{ID: "target", Name: "New", Description: "omit"}}
				data.CustomerRequests = []domain.CustomerRequest{{ID: "target", IssueID: "issue", Body: "omit"}}
				if layout == "inline" {
					data.Projects = append(data.Projects, domain.Project{ID: "repeat"}, domain.Project{ID: "repeat"})
					data.Cycles = append(data.Cycles, domain.Cycle{ID: "repeat"}, domain.Cycle{ID: "repeat"})
					data.Initiatives = append(data.Initiatives, domain.Initiative{ID: "repeat"}, domain.Initiative{ID: "repeat"})
					data.Releases = append(data.Releases, domain.Release{ID: "repeat"}, domain.Release{ID: "repeat"})
					data.CustomerRequests = append(data.CustomerRequests, domain.CustomerRequest{ID: "repeat"}, domain.CustomerRequest{ID: "repeat"})
				}
			})
			if layout == "rows" && f.dialect == "sqlite" {
				if _, err := f.db.ExecContext(t.Context(), "UPDATE workspace_metadata_records SET record_key=CAST(record_key AS BLOB) WHERE workspace_key=? AND field='cycles' AND record_key='target'", f.ws); err != nil {
					t.Fatal(err)
				}
			}
			read, ok, err := f.view.BeginLoopScheduleRead(t.Context(), f.ws, "event")
			if err != nil || !ok || read.routing == read.source {
				t.Fatal(err)
			}
			defer read.Close()
			ctx := WithSQLStatementObserver(t.Context(), func(query string) {
				_, where, _ := strings.Cut(strings.ToLower(query), "where")
				if strings.Contains(query, "workspace_metadata_records") && !strings.Contains(where, "record_key") {
					t.Error("unkeyed entity query", query)
				}
			})
			if err := initial.LoadTriggerEntity(ctx, domain.DomainEvent{Type: "project.updated", AggregateID: "target"}); err != nil ||
				len(initial.Data.Projects) != 1 || initial.Data.Projects[0].Name != "New" {
				t.Error("missing installed project was not resolved", err)
			}
			initial.Close()
			for _, entity := range []string{"project", "cycle", "initiative", "release", "customer_request"} {
				if err := read.LoadTriggerEntity(ctx, domain.DomainEvent{Type: entity + ".updated", AggregateID: "target"}); err != nil {
					t.Fatal(entity, err)
				}
			}
			got := read.Data
			if !reflect.DeepEqual(got.Projects, []domain.Project{{ID: "target", Name: "New", TeamIDs: []string{f.team}}}) ||
				!reflect.DeepEqual(got.Cycles, []domain.Cycle{{ID: "target", Name: "New", Number: 3, TeamID: f.team}}) ||
				!reflect.DeepEqual(got.Initiatives, []domain.Initiative{{ID: "target", Name: "New"}}) ||
				!reflect.DeepEqual(got.Releases, []domain.Release{{ID: "target", Name: "New"}}) ||
				!reflect.DeepEqual(got.CustomerRequests, []domain.CustomerRequest{{ID: "target", IssueID: "issue"}}) {
				t.Errorf("unexpected projections: projects=%v cycles=%v initiatives=%v releases=%v requests=%v", got.Projects, got.Cycles, got.Initiatives, got.Releases, got.CustomerRequests)
			}
			read.Close()
			if used := f.view.MetadataWorkUsedForTesting(); used != 0 {
				t.Errorf("retained %d bytes", used)
			}
		})
	}
}

func TestLoopEventPeerStampStatements(t *testing.T) {
	f := newEventReceiverFixture(t)
	const id = "unchanged"
	f.write(t, func(data *domain.Bootstrap) {
		data.Loops = []domain.Loop{receiverLoop(id, true)}
		data.LoopVersions = []domain.LoopVersion{{ID: id + "_v1", LoopID: id, Version: 1}}
	})
	view := coldIncrementalReloadedView(t, f.scaleFixture, f.ws)
	// Compare the ordinary stamp alone with the full read and bound stamp.
	// Between them only the last run time changes.
	count := func(bound bool, intervening func()) int {
		t.Helper()
		statements := 0
		ctx := WithSQLStatementObserver(t.Context(), func(string) { statements++ })
		var owner loopRunStartOwner
		defer owner.Close()
		if bound {
			read, ok, err := view.BeginLoopRunStartRead(ctx, f.ws, id)
			if err != nil || !ok {
				t.Fatal(err)
			}
			defer read.Close()
			if intervening != nil {
				intervening()
			}
			if ctx, err = read.MutationContext(ctx); err != nil {
				t.Fatal(err)
			}
		} else {
			ctx = owner.context(ctx)
		}
		var version domain.LoopVersion
		if err := view.MutateLoopRunStart(ctx, f.ws, id, nil, loopRunStartStamp(id, time.Now().UTC(), &version, nil)); err != nil {
			t.Fatal(err)
		}
		return statements
	}
	count(false, nil)
	want := count(false, nil)
	for _, intervening := range []func(){nil, func() { count(false, nil) }} {
		if got := count(true, intervening); got != want || want == 0 {
			t.Fatalf("bound start used %d statements, ordinary stamp used %d", got, want)
		}
	}
	t.Logf("unchanged loop stamp used %d statements", want)
}
