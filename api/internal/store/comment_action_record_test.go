package store

import (
	"bytes"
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

func (f *discussionWriteFixture) claimAction(ctx context.Context, view *SQLiteStore, issue string) (bool, error) {
	id := issue + "-root"
	ctx = WithIssueAncestorInputs(WithIssueDiscussionMutation(ContextWithActor(ctx, f.actor), issue, id))
	ctx = ContextWithCommentActionProposal(ctx, CommentActionProposal{IssueID: issue, CommentID: id})
	won := false
	err := view.MutateWorkspace(ctx, f.ws, "comment.actions_started", issue, nil, func(data *domain.Bootstrap) error {
		won = false
		for i, c := range data.Comments[issue] {
			if c.ID == id && c.Body == "Root" && c.ActionsGeneratedAt == nil {
				at := f.at.Add(time.Minute)
				data.Comments[issue][i].ActionsGeneratedAt = &at
				won = true
				return nil
			}
		}
		return ErrNoMutation
	})
	return won, err
}

func TestCommentActionClaimAcrossStores(t *testing.T) {
	f := newDiscussionWriteFixture(t)
	issue := f.issues[0].ID
	type result struct {
		won bool
		err error
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	for _, view := range []*SQLiteStore{f.view, coldIncrementalReloadedView(t, f.scaleFixture, f.ws)} {
		ctx := scaleResourceOutputContext(t)
		go func() { <-start; won, err := f.claimAction(ctx, view, issue); results <- result{won, err} }()
	}
	close(start)
	winners := 0
	for range 2 {
		got := <-results
		if got.err != nil {
			t.Error(got.err)
		}
		if got.won {
			winners++
		}
	}
	var count int
	if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND aggregate_id=? AND event_type='comment.actions_started'`, f.data.Workspace.ID, issue).Scan(&count); err != nil || winners != 1 || count != 1 {
		t.Fatalf("claims won=%d events=%d: %v", winners, count, err)
	}
}

func (f *discussionWriteFixture) appendActions(ctx context.Context, view *SQLiteStore, issue string) error {
	id := issue + "-root"
	// Deliberately different insertion and key orders. The middle proposal
	// does not survive validation and consumes no ordinal.
	var proposed []domain.CommentAction
	for i, key := range []string{"z", "m", "a"} {
		priority := i + 1
		proposed = append(proposed, domain.CommentAction{ID: issue + "-" + key, IssueID: issue, CommentID: id, CommentVersion: 1, TargetUserID: f.actor.ID, Status: "pending", Action: "priority", Arguments: domain.CommentActionArguments{Priority: &priority}, CreatedAt: f.at.Add(2 * time.Minute)})
	}
	ctx = WithIssueAncestorInputs(WithIssueDiscussionMutation(ContextWithActor(ctx, f.actor), issue, id))
	ctx = ContextWithCommentActionProposal(ctx, CommentActionProposal{IssueID: issue, CommentID: id, Proposed: proposed})
	return view.MutateWorkspace(ctx, f.ws, "comment.actions_updated", issue, map[string]any{"commentId": id}, func(data *domain.Bootstrap) error {
		if !slices.ContainsFunc(data.Comments[issue], func(c domain.Comment) bool {
			return c.ID == id && c.ActionsGeneratedAt != nil && c.Version == 1 && c.Body == "Root"
		}) {
			return fmt.Errorf("missing claim on %s", id)
		}
		if slices.ContainsFunc(data.CommentActions, func(a domain.CommentAction) bool { return a.CommentID == id }) {
			return ErrNoMutation
		}
		data.CommentActions = append(data.CommentActions, proposed[0], proposed[2])
		return nil
	})
}

func (f *discussionWriteFixture) actionRows(t *testing.T) []domain.CommentAction {
	t.Helper()
	rows, err := f.db.QueryContext(t.Context(), `SELECT collection_order,record_key,data FROM workspace_metadata_records WHERE workspace_key=? AND field='commentActions' ORDER BY collection_order,record_key`, f.ws)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var result []domain.CommentAction
	for rows.Next() {
		var ordinal int
		var key string
		var raw []byte
		if err := rows.Scan(&ordinal, &key, &raw); err != nil {
			t.Fatal(err)
		}
		var action domain.CommentAction
		if err := json.Unmarshal(raw, &action); err != nil || ordinal != len(result) || key != action.ID {
			t.Fatalf("action %d ordinal=%d key=%q: %v", len(result), ordinal, key, err)
		}
		result = append(result, action)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestCommentActionRowsAndEvents(t *testing.T) {
	f := newDiscussionWriteFixture(t)
	issue := f.issues[0].ID
	id := issue + "-root"
	head, err := f.WorkspaceChangeHead(t.Context(), f.ws)
	if err != nil {
		t.Fatal(err)
	}
	sideEffects := func() int {
		t.Helper()
		var count int
		if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind IN ('activity','notification','delivery')`, f.ws).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	before := sideEffects()
	var live []domain.RealtimeEvent
	var hooks []domain.DomainEvent
	f.view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { live = append(live, e) })
	f.view.SetWebhookSink(func(_ string, e domain.DomainEvent) { hooks = append(hooks, e) })
	if won, err := f.claimAction(scaleResourceOutputContext(t), f.view, issue); err != nil || !won {
		t.Fatalf("claim won=%v: %v", won, err)
	}
	if err := f.appendActions(scaleResourceOutputContext(t), f.view, issue); err != nil {
		t.Fatal(err)
	}
	if after := sideEffects(); after != before {
		t.Fatalf("activities, notifications and deliveries changed from %d to %d", before, after)
	}
	page, err := f.WorkspaceChanges(t.Context(), f.data.Workspace.ID, head, 10)
	if err != nil || len(page.Records) != 2 || len(live) != 2 || len(hooks) != 2 || page.Head != head+2 {
		t.Fatalf("changes=%d realtime=%d hooks=%d: %v", len(page.Records), len(live), len(hooks), err)
	}
	for i, want := range []struct{ event, input, comment string }{{"comment.actions_started", "null", ""}, {"comment.actions_updated", `{"commentId":"` + id + `"}`, id}} {
		rec := page.Records[i]
		e, h, l := rec.Event, hooks[i], live[i]
		var fields struct {
			Entity    domain.Issue
			CommentID string
		}
		if err := json.Unmarshal(l.Payload, &fields); err != nil {
			t.Fatal(err)
		}
		if rec.Seq != head+int64(i)+1 || !strings.HasPrefix(e.ID, "evt_") || e.Type != want.event || e.AggregateID != issue || rec.ActorID != f.actor.ID || string(e.Payload) != want.input ||
			e.CreatedAt.IsZero() || l.ID != e.ID || h.ID != e.ID || l.ActorID != rec.ActorID || h.ActorID != rec.ActorID || l.Type != e.Type || h.Type != e.Type || !l.CreatedAt.Equal(e.CreatedAt) || !h.CreatedAt.Equal(e.CreatedAt) ||
			len(h.PreviousValues) != 0 || string(h.Payload) != want.input || !bytes.Equal(h.Snapshot, l.Payload) || fields.Entity.ID != issue || fields.Entity.Title != "Target" || fields.CommentID != want.comment {
			t.Fatalf("unexpected event %d: %+v, payload %s", i, rec, l.Payload)
		}
	}
	stamp := f.at.Add(time.Minute)
	want := domain.Comment{ID: id, Body: "Root", Version: 1, CreatedAt: f.at, User: f.actor, Reactions: map[string][]string{}, ActionsGeneratedAt: &stamp}
	var raw []byte
	if err := f.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='comment' AND resource_id=? AND id=?`, f.ws, issue, id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var got domain.Comment
	if err := json.Unmarshal(raw, &got); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("stored comment %+v want %+v: %v", got, want, err)
	}
	one, three := 1, 3
	created := f.at.Add(2 * time.Minute)
	expected := []domain.CommentAction{
		{ID: issue + "-z", IssueID: issue, CommentID: id, CommentVersion: 1, TargetUserID: f.actor.ID, Status: "pending", Action: "priority", Arguments: domain.CommentActionArguments{Priority: &one}, CreatedAt: created},
		{ID: issue + "-a", IssueID: issue, CommentID: id, CommentVersion: 1, TargetUserID: f.actor.ID, Status: "pending", Action: "priority", Arguments: domain.CommentActionArguments{Priority: &three}, CreatedAt: created},
	}
	if rows := f.actionRows(t); !reflect.DeepEqual(rows, expected) {
		t.Fatalf("stored actions %+v", rows)
	}
	if rows := scaleColdTeamNative(t, f.view, f.ws).CommentActions; !reflect.DeepEqual(rows, expected) {
		t.Fatalf("installed actions %+v", rows)
	}
}

func TestCommentActionConcurrentAppendAndResolution(t *testing.T) {
	f := newDiscussionWriteFixture(t)
	first, second := f.issues[0].ID, f.issues[1].ID
	seed := domain.CommentAction{ID: first + "-seed", IssueID: first, CommentID: first + "-reply", CommentVersion: 1, Status: "pending", TargetUserID: f.actor.ID, Action: "subIssue", Arguments: domain.CommentActionArguments{Title: "Follow up"}, CreatedAt: f.at}
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "discussion fixture"), f.ws, "test.action_fixture", "", nil, func(data *domain.Bootstrap) error { data.CommentActions = []domain.CommentAction{seed}; return nil }); err != nil {
		t.Fatal(err)
	}
	repairDiscussionJournal(t, f)
	f.view = coldIncrementalReloadedView(t, f.scaleFixture, f.ws)
	for _, issue := range []string{first, second} {
		if won, err := f.claimAction(scaleResourceOutputContext(t), f.view, issue); err != nil || !won {
			t.Fatalf("claim %s: %v %v", issue, won, err)
		}
	}
	start := make(chan struct{})
	results := make(chan error, 3)
	for _, issue := range []string{first, second} {
		view, ctx := coldIncrementalReloadedView(t, f.scaleFixture, f.ws), scaleResourceOutputContext(t)
		go func() { <-start; results <- f.appendActions(ctx, view, issue) }()
	}
	ctx := WithMutationScope(ContextWithActor(scaleResourceOutputContext(t), f.actor), MutationScope{IssueIDs: []string{first}, StatusAutomation: true, CreateIssues: true})
	ctx = ContextWithCommentActionResolution(ctx, CommentActionResolution{IssueID: first, ActionID: seed.ID, Status: "dismissed"})
	go func() {
		<-start
		results <- f.view.MutateWorkspace(ctx, f.ws, "issue.updated", first, map[string]any{"commentActionsChanged": true}, func(data *domain.Bootstrap) error {
			for i, action := range data.CommentActions {
				if action.ID == seed.ID {
					resolved := f.at.Add(3 * time.Minute)
					data.CommentActions[i].Status = "dismissed"
					data.CommentActions[i].ResolvedAt = &resolved
					data.CommentActions[i].ResolvedBy = f.actor.ID
					return nil
				}
			}
			return fmt.Errorf("missing action for dismissal")
		})
	}()
	close(start)
	for range 3 {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	rows := f.actionRows(t)
	if len(rows) != 5 || rows[0].ID != seed.ID || rows[0].Status != "dismissed" || rows[0].ResolvedBy != f.actor.ID {
		t.Fatalf("resolved and appended rows %+v", rows)
	}
	if rows[1].IssueID == second {
		first, second = second, first
	}
	for i, key := range []string{first + "-z", first + "-a", second + "-z", second + "-a"} {
		if rows[i+1].ID != key || rows[i+1].Status != "pending" {
			t.Fatalf("action %d: %+v", i+1, rows[i+1])
		}
	}
}
