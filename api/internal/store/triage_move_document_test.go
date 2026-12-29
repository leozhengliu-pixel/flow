package store

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestTriageMoveDocumentSelection(t *testing.T) {
	docs := make([]domain.Document, 4096)
	for i := range docs {
		docs[i] = domain.Document{ID: fmt.Sprint(i), IssueID: "other"}
	}
	docs[1].ID, docs[1].IssueID = "shared", "b"
	docs[2].ID, docs[3].ID, docs[3].IssueID = "shared", "shared", "a"
	docs[3].Creator.Via = &domain.ActorBot{}
	docs[3].ProjectedRole = "editor"
	docs[4095].IssueID = "a"
	src := logicalCloneSource(t, domain.Bootstrap{Documents: docs})
	full, err := cloneMetadataLogicalSnapshot(t.Context(), src)
	if err != nil {
		t.Fatal(err)
	}
	defer full.Release()
	selectDocs := func(ctx context.Context, source *metadataLogicalSource) ([]domain.Document, []int) {
		var data domain.Bootstrap
		read, err := new(SQLiteStore).loadIssueSuggestionInputs(ctx, source, &data, []string{"a", "b"}, IssueSuggestionWrite{}, true)
		if err != nil {
			t.Fatal(err)
		}
		defer read.close()
		return data.Documents, read.move.documents
	}
	want, positions := selectDocs(t.Context(), full)
	if !slices.Equal(positions, []int{1, 3, 4095}) || want[1].Creator.Via != nil || want[1].ProjectedRole != "" {
		t.Fatalf("snapshot selection %v", positions)
	}
	field, _, _ := metadataLogicalField("documents")
	if points, err := buildDocumentPointIndex(t.Context(), src.fields[field], nil, nil); err != nil || points == nil {
		t.Fatal("document index", err)
	}
	for _, indexed := range []bool{false, true} {
		if indexed {
			src.prepareIssueRows(t.Context(), "documents")
		}
		count := &issueReadCounter{Context: t.Context()}
		got, ordinals := selectDocs(count, src)
		if !reflect.DeepEqual(got, want) || !slices.Equal(ordinals, positions) || indexed && count.checks.Load() >= int64(len(docs)) {
			t.Fatalf("indexed=%t ordinals=%v checks=%d documents=%+v", indexed, ordinals, count.checks.Load(), got)
		}
	}
}

func TestTriageMoveDocumentDifferential(t *testing.T) {
	for _, shape := range []string{"consecutive", "inline", "many", "peer"} {
		t.Run(shape, func(t *testing.T) {
			defer legacyMetadataPointPlansOff.Store(legacyMetadataPointPlansOff.Load())
			legacyMetadataPointPlansOff.Store(true)
			want, walk := triageDocumentMoves(t, shape, false)
			legacyMetadataPointPlansOff.Store(false)
			got, indexed := triageDocumentMoves(t, shape, true)
			if diff := firstDiff(want, got, shape); diff != "" {
				t.Fatal(diff)
			}
			if shape == "consecutive" {
				for phase, n := range indexed {
					if n <= 0 || walk[phase]-n < 128 {
						t.Fatalf("second move %s cursor checks: walk %d, indexed %d", phase, walk[phase], n)
					}
				}
			}
		})
	}
}

func triageDocumentMoves(t *testing.T, shape string, points bool) (any, map[string]int64) {
	t.Helper()
	f := newIssueRowCopyFixture(t, false)
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	ids := []string{"move-first", "move-second"}
	for i, id := range ids {
		f.seedIssue(t, id, 9600+i, func(issue *domain.Issue) {
			issue.CreatedAt, issue.UpdatedAt = at, at
			issue.Creator, issue.SubscriberIDs = domain.User{}, nil
			issue.State = domain.WorkflowState{ID: "from-triage", TeamID: f.teamA.ID, Type: "triage", Name: "Triage"}
		})
	}
	err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), f.workspace, "test.seed_move", "", nil, func(data *domain.Bootstrap) error {
		data.Documents, data.IssueSuggestions = nil, nil
		for i := range 128 {
			id := fmt.Sprintf("doc-%03d", 128-i)
			doc := domain.Document{ID: id, SlugID: id, Title: id, Content: "body", CreatedAt: at, UpdatedAt: at}
			switch {
			case i == 1:
				doc.IssueID = ids[0]
			case i == 3 || i == 126 || shape == "many" && i >= 4 && i <= 66:
				doc.IssueID = ids[1]
			}
			if i == 3 {
				doc.ProjectIDs = []string{f.project.ID}
			}
			if shape == "inline" && (i == 4 || i == 126) {
				doc.ID = "doc-125" // Two attached copies and one unattached.
			}
			if doc.IssueID != "" {
				doc.IssueTeamID = f.teamA.ID
				doc.InheritedTeamIDs = domain.InheritedDocumentTeams(doc.IssueTeamID, doc.ProjectIDs, data.Projects, data.Teams)
			}
			data.Documents = append(data.Documents, doc)
		}
		for _, id := range []string{ids[1], "other", ids[0]} {
			data.IssueSuggestions = append(data.IssueSuggestions, domain.IssueSuggestion{ID: "suggest-" + id, IssueID: id, Type: "team", SuggestedTeamID: f.teamB.ID, State: "active", StateChangedAt: at, CreatedAt: at, UpdatedAt: at})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if inline, err := metadataFieldStoredInline(t.Context(), f.db, f.dialect, f.workspace, "documents"); err != nil || inline != (shape == "inline") {
		t.Fatalf("inline=%t: %v", inline, err)
	}
	f.reloadView(t)
	reloads := residentReloadFulls.Load()
	editor := &keptIndexFixture{scaleFixture: f.scaleFixture, ws: f.workspace, view: f.view}
	if shape != "inline" {
		editor.save(t, t.Context(), f.view, "doc-002", true)
	}
	var outcome []any
	checks := map[string]int64{}
	var events []json.RawMessage
	f.view.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
		events = append(events, event.Payload)
	})
	field, _, _ := metadataLogicalField("documents")
	for step, id := range ids {
		peer := step == 1 && shape == "peer"
		if peer {
			editor.save(t, t.Context(), coldIncrementalReloadedView(t, f.scaleFixture, f.workspace), "doc-002", true)
		}
		before := assertInstalled(t, f.view, f.workspace, nil, false)
		defer before.Release()
		start := legacyMetadataPointPlans.Load()
		attempts := IssueSuggestionWriteAttemptsForTesting()
		ctx := WithIssueRenumbering(WithIssueRecordMutations(scaleResourceOutputContext(t), id))
		ctx = ContextWithIssueSuggestionWrite(ctx, IssueSuggestionWrite{Teams: []string{f.teamB.ID}})
		// Isolate selection after the sequence lock and index construction
		// after the last metadata upsert. Neither includes directory preparation.
		counter := &issueReadCounter{Context: ctx}
		var locked, upsert int64
		ctx = WithSQLStatementObserver(counter, func(query string) {
			if strings.Contains(query, "SELECT last_number FROM issue_number_sequences") {
				locked = counter.checks.Load()
			}
			if strings.Contains(query, "INSERT INTO workspace_metadata_records") {
				upsert = counter.checks.Load()
			}
		})
		var receipt domain.Issue
		err := f.view.MutateWorkspace(ctx, f.workspace, "issue.suggestion_accepted", id, map[string]string{"issueId": id}, func(data *domain.Bootstrap) error {
			if locked == 0 {
				return fmt.Errorf("missing sequence read")
			}
			checks["selection"] = counter.checks.Load() - locked
			want := 1 + step
			if step == 1 && shape == "many" {
				want = 65
			}
			if len(data.Documents) != want || len(data.IssueSuggestions) != 1 || data.IssueSuggestions[0].IssueID != id {
				return fmt.Errorf("move %s selected %d documents and %d suggestions", id, len(data.Documents), len(data.IssueSuggestions))
			}
			item := &data.Issues[0]
			item.Team, item.State, item.Number = f.teamB, f.stateB1, data.NextIssueNumber
			item.Identifier = fmt.Sprintf("%s-%d", item.Team.Key, item.Number)
			data.IssueSuggestions[0].State = "accepted"
			for i := range data.Documents {
				doc := &data.Documents[i]
				if doc.IssueID != id {
					return fmt.Errorf("unexpected attachment %s", doc.Title)
				}
				doc.IssueTeamID = item.Team.ID
				doc.InheritedTeamIDs = domain.InheritedDocumentTeams(item.Team.ID, doc.ProjectIDs, data.Projects, data.Teams)
			}
			receipt = *item
			return nil
		})
		if err != nil {
			t.Fatal(id, err)
		}
		if shape == "consecutive" {
			if upsert == 0 || residentReloadFulls.Load() != reloads {
				t.Fatalf("%s metadata upsert at %d, full reloads %d", id, upsert, residentReloadFulls.Load()-reloads)
			}
			checks["publication"] = counter.checks.Load() - upsert
		}
		var raw []byte
		if err := f.db.QueryRowContext(t.Context(), "SELECT data FROM issue_records WHERE workspace_key=? AND id=?", f.workspace, id).Scan(&raw); err != nil || !equalDecodedIssueRecordData(receipt, raw) {
			t.Fatalf("%s receipt differs from stored issue: %v", id, err)
		}
		wantPlans := int64(0)
		if points && shape != "inline" && !peer && !(step == 1 && shape == "many") {
			wantPlans = 1
		}
		if n := legacyMetadataPointPlans.Load() - start; n != wantPlans || !peer && IssueSuggestionWriteAttemptsForTesting()-attempts != 1 {
			t.Fatalf("%s point plans %d, want %d, attempts %d", id, n, wantPlans, IssueSuggestionWriteAttemptsForTesting()-attempts)
		}
		if _, ok := before.fields[field].issueRows(t.Context(), nil, nil); points && !ok {
			t.Fatalf("%s missing issue lookup", id)
		}
		after := assertInstalled(t, f.view, f.workspace, before, false)
		defer after.Release()
		image, err := after.Select(t.Context(), MetadataRecordScope{Fields: []string{"documents", "issueSuggestions"}}, 16<<20)
		if err != nil {
			t.Fatal(err)
		}
		if len(image.Documents) != 128 || len(image.IssueSuggestions) != 3 || image.IssueSuggestions[2-2*step].State != "accepted" {
			t.Fatalf("%s installed %d documents and %d suggestions", id, len(image.Documents), len(image.IssueSuggestions))
		}
		if shape != "inline" && image.Documents[126].SlugID != fmt.Sprintf("slug-%d", editor.saves) {
			t.Fatalf("%s editor save missing from installed image", id)
		}
		for i, doc := range image.Documents {
			if doc.Title != fmt.Sprintf("doc-%03d", 128-i) && (i != 126 || shape == "inline") {
				t.Fatalf("%s changed document order at %d", id, i)
			}
			if doc.IssueID == id {
				want := domain.InheritedDocumentTeams(f.teamB.ID, doc.ProjectIDs, []domain.Project{f.project}, []domain.Team{f.teamA, f.teamB})
				if doc.IssueTeamID != f.teamB.ID || !slices.Equal(doc.InheritedTeamIDs, want) {
					t.Fatalf("%s document %d scope %q %q, want %q", id, i, doc.IssueTeamID, doc.InheritedTeamIDs, want)
				}
			} else if doc.IssueID == "" && (doc.IssueTeamID != "" || len(doc.InheritedTeamIDs) != 0) {
				t.Fatalf("unattached document %d changed scope", i)
			}
		}
		outcome = append(outcome, receipt, image.Documents, image.IssueSuggestions)
	}
	editor.check(t, "second move", true, true)
	stored := storedState(t, f.SQLiteStore, f.workspace)
	if len(events) != len(ids) {
		t.Fatalf("got %d realtime events", len(events))
	}
	outcome = append(outcome, stored.Documents, stored.IssueSuggestions, events)
	raw, err := json.Marshal(outcome)
	if err != nil {
		t.Fatal(err)
	}
	var result any
	if err := json.Unmarshal([]byte(strings.ReplaceAll(string(raw), f.teamA.ID, "source-team")), &result); err != nil {
		t.Fatal(err)
	}
	return result, checks
}
