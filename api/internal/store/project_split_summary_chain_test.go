package store

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestProjectSplitSummaryChain(t *testing.T) {
	for _, order := range []string{"summary-first", "progress-first"} {
		t.Run(order, func(t *testing.T) {
			f, writer, peer, ws := completeProjectInsertFixture(t)
			ctx := t.Context()
			base, reason := peer.captureColdPublishBase(ctx, ws)
			if base == nil {
				t.Fatal(reason)
			}
			defer base.release()
			id := "summary-chain"
			parent, progress := RecordKey{"projects", id}, projectSplitProgressKey(id)
			check := func(p, g string) {
				t.Helper()
				for key, want := range map[RecordKey]string{parent: p, progress: g} {
					if v, deleted, err := f.RecordVersion(ctx, ws, key); err != nil || deleted || v != want {
						t.Fatalf("key %v version %q deleted %v want %q: %v", key, v, deleted, want, err)
					}
				}
			}
			if err := pointProjectCreate(ContextWithActor(ctx, f.data.Viewer), writer, ws, id, nil); err != nil {
				t.Fatal(err)
			}
			check("1", "1")
			summary := "summary retained across progress"
			edit := func() {
				t.Helper()
				scope := MetadataRecordScope{Write: []RecordKey{parent}}
				handled, err := writer.TryProjectSummary(summaryEditContext(ctx, f.data.Viewer), ws, f.data.Workspace.ID, id, domain.ProjectMutationInput{Summary: &summary}, scope, func(b *domain.Bootstrap) error {
					if len(b.Projects) != 1 || b.Projects[0].ID != id {
						return ErrMetadataRecordQuery
					}
					b.Projects[0].Summary = summary
					b.Projects[0].UpdatedAt = time.Now().UTC()
					return nil
				})
				if !handled || err != nil {
					t.Fatalf("summary handled=%t: %v", handled, err)
				}
			}
			if order == "summary-first" {
				edit()
				check("2", "1")
			}
			team, state := f.data.Teams[0], f.data.States[0]
			input := domain.IssueCreateInput{TeamID: team.ID, Title: "Progress probe", ProjectID: &id}
			create := WithIssueRecordMutations(ContextWithActor(scaleResourceOutputContext(t), f.data.Viewer))
			err := writer.MutateWorkspaceWithAggregate(create, ws, "issue.created", input, func(data *domain.Bootstrap) (string, error) {
				now := time.Now().UTC()
				issue := domain.Issue{ID: "summary-chain-issue", Identifier: "CHAIN-1", Number: data.NextIssueNumber, Title: input.Title, Version: 1, Team: team, State: state, Creator: data.Viewer, Project: &domain.ProjectSummary{ID: id, Name: id}, CreatedAt: now, UpdatedAt: now}
				data.Issues = append(data.Issues, issue)
				return issue.ID, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			runProjectProgressFixture(t, writer, ws)
			if order == "progress-first" {
				check("2", "2")
				edit()
			}
			check("3", "2")
			checkOmittedSummaryProgress(t, f, peer, base, progress)

			var trace WorkspaceReloadTrace
			if err := peer.ReloadWorkspace(WithWorkspaceReloadTrace(WithPeerInstall(ctx), &trace), ws); err != nil || trace.DeltaAttempts != 1 || trace.FullAttempts != 0 {
				t.Fatalf("expected one incremental publication: %+v %v", trace, err)
			}
			coldIncrementalAssertExact(t, f, peer, ws, order)
			want := expandedProgressFixture(t, f, id)
			h := want.IssueCountHistory
			if want.Summary != summary || len(h) == 0 || h[len(h)-1].Value != 1 {
				t.Fatalf("unexpected SQL result: summary=%q counts=%v", want.Summary, h)
			}
			source, err := peer.retainMetadataLogicalSource(ctx, ws)
			if err != nil {
				t.Fatal(err)
			}
			defer source.Release()
			data, err := source.Select(ctx, MetadataRecordScope{Fields: []string{"projects"}}, 2<<20)
			if err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(data.Projects, func(p domain.Project) bool { return p.ID == id })
			if i < 0 || data.Projects[i].Summary != summary || !sameSplitProgress(&data.Projects[i], &want) {
				t.Fatal("installed project lost summary or progress")
			}
		})
	}
}

// Hiding the last progress delta makes its paired parent look like a
// legitimate summary edit. Only the final content version exposes the gap.
func checkOmittedSummaryProgress(t *testing.T, f scaleFixture, peer *SQLiteStore, base *coldPublishBase, key RecordKey) {
	t.Helper()
	ctx, ws, id := t.Context(), base.workspace, f.data.Workspace.ID
	tx := projectSplitTx(t, f)
	defer tx.Rollback()
	head, err := residentJournalHead(ctx, tx, id)
	if err != nil {
		t.Fatal(err)
	}
	for seq := head; seq > base.state.journal.head; seq-- {
		var raw []byte
		if err := tx.QueryRowContext(ctx, "SELECT payload FROM record_journal WHERE workspace_id=? AND seq=?", id, seq).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var change projectJournalEntry
		if err := json.Unmarshal(raw, &change); err != nil {
			t.Fatal(err)
		}
		n := len(change.Records)
		change.Records = slices.DeleteFunc(change.Records, func(d RecordDelta) bool { return d.Key == key && d.Version == "2" })
		if len(change.Records) == n {
			continue
		}
		raw, err = json.Marshal(change)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE record_journal SET payload=? WHERE workspace_id=? AND seq=?", raw, id, seq); err != nil {
			t.Fatal(err)
		}
		stamp, err := readMetadataStamp(ctx, tx, ws)
		if err != nil {
			t.Fatal(err)
		}
		owner := &ResourceRead{store: peer}
		defer owner.Close()
		source, _, _, _, err := peer.deriveColdPublication(ctx, tx, base, stamp, owner)
		if source != nil {
			source.Release()
		}
		if source != nil || !errors.Is(err, errColdPublishInexact) || !strings.Contains(err.Error(), "ambiguous project child version") {
			t.Fatalf("expected progress version mismatch: %v", err)
		}
		return
	}
	t.Fatal("missing worker delta in fixture")
}

func TestProjectSplitSummaryChainProof(t *testing.T) {
	key, progress := RecordKey{"projects", "new"}, projectSplitProgressKey("new")
	p1, p2, p3 := RecordDelta{Key: key, Version: "1"}, RecordDelta{Key: key, Version: "2"}, RecordDelta{Key: key, Version: "3"}
	g1, g2 := RecordDelta{Key: progress, Version: "1"}, RecordDelta{Key: progress, Version: "2"}
	for _, tc := range []struct {
		name  string
		edits [][]RecordDelta
		ok    bool
	}{
		{"summary then progress", [][]RecordDelta{{p1, g1}, {p2}, {g2, p3}}, true},
		{"progress then summary", [][]RecordDelta{{g1, p1}, {p2, g2}, {p3}}, true},
		{"two summaries", [][]RecordDelta{{p1, g1}, {p2}, {p3}}, true},
		{"missing initial progress", [][]RecordDelta{{p1}, {p2, g1}}, false},
		{"initial progress not first", [][]RecordDelta{{p1, g2}, {p2}}, false},
		{"parent gap", [][]RecordDelta{{p1, g1}, {p3}}, false},
		{"progress alone", [][]RecordDelta{{p1, g1}, {p2}, {g2}}, false},
		{"progress gap", [][]RecordDelta{{p1, g1}, {p2}, {p3, {Key: progress, Version: "3"}}}, false},
		{"duplicate progress", [][]RecordDelta{{p1, g1}, {p2}, {p3, g2, g2}}, false},
		{"deleted progress", [][]RecordDelta{{p1, g1}, {p2}, {p3, {Key: progress, Version: "2", Deleted: true}}}, false},
		{"changed owner", [][]RecordDelta{{p1, g1}, {p2}, {p3, {Key: projectSplitProgressKey("other"), Version: "2"}}}, false},
		{"added child", [][]RecordDelta{{p1, g1}, {p2}, {p3, {Key: projectMilestoneKey("new", "m"), Version: "1"}}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := projectChangeProof{before: &coldPublishState{projectPhase: projectSplitComplete}, latest: map[RecordKey]int64{}, verifyFinalContent: true}
			accepted := true
			for _, records := range tc.edits {
				if !p.accept(CommittedChange{Records: records}) {
					accepted = false
					break
				}
			}
			if accepted != tc.ok {
				t.Fatalf("accepted=%v latest=%v", accepted, p.latest)
			}
		})
	}
}
