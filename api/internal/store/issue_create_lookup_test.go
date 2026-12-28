package store

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"flow/api/internal/domain"
)

func TestIssueCreateHistorySelection(t *testing.T) {
	type selection struct {
		slas        []domain.IssueSLA
		suggestions []domain.IssueSuggestion
		positions   map[string][]int
		events      int
	}
	selectRows := func(ctx context.Context, src *metadataLogicalSource) selection {
		data := domain.Bootstrap{NextIssueNumber: 7, Issues: []domain.Issue{{ID: "parent"}}}
		read, err := new(SQLiteStore).loadIssueCreateInputs(ctx, src, &data, domain.IssueCreateInput{TeamID: "team"})
		if err != nil {
			t.Fatal(err)
		}
		defer read.close()
		return selection{read.data.IssueSLAs, read.data.IssueSuggestions, read.ordinals, read.events}
	}
	for _, ids := range [][]string{nil, {}, {"other"}, {"issue_7"}, {"issue_7", "", "other", "parent", "issue_7", ""}} {
		var history domain.Bootstrap
		if ids != nil {
			history.IssueSLAs = []domain.IssueSLA{}
			history.IssueSuggestions = []domain.IssueSuggestion{}
			history.SLAEvents = []domain.SLAEvent{}
		}
		for i, id := range ids {
			history.IssueSLAs = append(history.IssueSLAs, domain.IssueSLA{ID: "duplicate", IssueID: id, RemainingMinutes: i})
			history.IssueSuggestions = append(history.IssueSuggestions, domain.IssueSuggestion{ID: "duplicate", IssueID: id, State: fmt.Sprint(i)})
			history.SLAEvents = append(history.SLAEvents, domain.SLAEvent{ID: fmt.Sprint(i)})
		}
		if len(ids) > 1 {
			for i := range 4000 {
				history.IssueSuggestions = append(history.IssueSuggestions, domain.IssueSuggestion{IssueID: "other"})
				history.SLAEvents = append(history.SLAEvents, domain.SLAEvent{ID: fmt.Sprint(i + 100)})
			}
		}
		src := logicalCloneSource(t, history)
		want := selectRows(t.Context(), src)
		if want.events != len(history.SLAEvents) {
			t.Fatal("event count", want.events)
		}
		for _, field := range []string{"issueSlas", "issueSuggestions"} {
			src.prepareIssueRows(t.Context(), field)
			index, _, _ := metadataLogicalField(field)
			if _, ok := src.fields[index].issueRows(t.Context(), nil, nil); !ok {
				t.Fatalf("missing %s index", field)
			}
		}
		count := &issueReadCounter{Context: t.Context()}
		if got := selectRows(count, src); !reflect.DeepEqual(got, want) || count.checks.Load() >= 4000 {
			t.Fatalf("%v: got %+v, walk %+v, checks %d", ids, got, want, count.checks.Load())
		}
		if len(ids) > 1 {
			for _, field := range []string{"issueSlas", "issueSuggestions"} {
				if !reflect.DeepEqual(want.positions[field], []int{0, 1, 3, 4, 5}) {
					t.Fatal(field, want.positions)
				}
			}
			history.IssueSLAs[0].IssueID = "other"
			history.IssueSuggestions[0].IssueID = "other"
			changed := logicalCloneSource(t, history)
			fill := directoryIndexLimit - directoryIndexBytes.Load()
			if !reserveMetadataLogicalBytes(&directoryIndexBytes, fill, directoryIndexLimit) {
				t.Fatal("directory budget")
			}
			defer directoryIndexBytes.Add(-fill)
			for _, field := range []string{"issueSlas", "issueSuggestions"} {
				changed.prepareIssueRows(t.Context(), field)
				index, _, _ := metadataLogicalField(field)
				if _, ok := changed.fields[index].issueRows(t.Context(), nil, nil); ok {
					t.Fatal("unexpected changed frame index", field)
				}
			}
			got := selectRows(t.Context(), changed)
			for _, field := range []string{"issueSlas", "issueSuggestions"} {
				if !reflect.DeepEqual(got.positions[field], []int{1, 3, 4, 5}) {
					t.Fatal(field, got.positions)
				}
			}
		}
	}
}

func TestIssueCreateSessionHistoryLookup(t *testing.T) {
	p := newIssueCreateFixture(t)
	workspace := p.data.Workspace.URLKey
	before := scaleColdTeamNative(t, p.store, workspace)
	for i := range 2 {
		src, err := p.store.retainMetadataLogicalSource(t.Context(), workspace)
		if err != nil {
			t.Fatal(err)
		}
		defer src.Release()
		n, err := p.create(p.bind(t), func(data *domain.Bootstrap) error {
			data.SLAEvents = append(data.SLAEvents, domain.SLAEvent{ID: "sla_event_created_0", IssueID: data.Issues[0].ID, Type: "started", CreatedAt: data.Issues[0].CreatedAt})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, field := range []string{"issueSlas", "issueSuggestions"} {
			index, _, _ := metadataLogicalField(field)
			if _, ok := src.fields[index].issueRows(t.Context(), nil, nil); !ok {
				t.Fatalf("create %d did not prepare %s", n, field)
			}
		}
		after := scaleColdTeamNative(t, p.store, workspace)
		pos := len(before.SLAEvents) + i
		if len(after.SLAEvents) != pos+1 || after.SLAEvents[pos].ID != fmt.Sprintf("sla_event_created_%d", pos) || after.SLAEvents[pos].IssueID != fmt.Sprintf("issue_%d", n) {
			t.Fatalf("creation %d events %+v", n, after.SLAEvents)
		}
	}
}
