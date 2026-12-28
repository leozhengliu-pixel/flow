package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// A second view commits to the same SQLite database without installing its
// image on the comment server. Both writes happen outside the SQL snapshots.
func TestStandaloneCommentOverlap(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "sqlite" {
		t.Skip("SQLite journal snapshots")
	}
	for _, change := range []string{"summary", "document", "both", "history"} {
		for _, when := range []string{"prepare", "commit", "both"} {
			t.Run(change+"/"+when, func(t *testing.T) {
				f, d, target := commentRestartFixture(t, false)
				other := target
				if change == "history" {
					other.ID, other.Identifier, other.Number, other.Project = idgen.New("issue_"), "DISC-2", 2, nil
					if err := f.ImportIssues(t.Context(), f.ws, []domain.Issue{other}); err != nil {
						t.Fatal(err)
					}
				}
				peer := coldIncrementalReloadedView(t, f.scaleFixture, f.ws)
				saves := keptIndexFixture{scaleFixture: f.scaleFixture, ws: f.ws, view: peer}
				write := func(phase string) {
					if when != phase && when != "both" {
						return
					}
					if change == "history" {
						editCommentPeerTitle(t, f, peer, other.ID, phase)
					}
					if change != "document" {
						ctx := WithProjectResourceSession(summaryEditContext(f.actor(t), d.actor), f.token, allowProjectFixtureMethod)
						if err := editSummary(ctx, peer, f.ws, phase, nil); err != nil {
							t.Fatal(err)
						}
					}
					if change == "document" || change == "both" {
						saves.save(t, t.Context(), peer, "ci-doc-2", false)
					}
				}
				var reload WorkspaceReloadTrace
				ctx, trace := startMutationTrace(WithWorkspaceReloadTrace(f.actor(t), &reload))
				calls, err := runRestartComment(t, ctx, d, target, write)
				pauses := 0
				for _, stage := range trace.stages {
					if stage.name == "retry" || stage.name == "deadlock-retry" {
						pauses++
					}
				}
				if err != nil || calls != 1 || pauses != 0 || reload.DeltaAttempts != 0 || reload.FullAttempts != 0 || reload.BuildID != 0 {
					t.Fatalf("callbacks=%d pauses=%d reload=%+v err=%v", calls, pauses, reload, err)
				}
				checkRestartComment(t, f, target.ID)
			})
		}
	}
}

func editCommentPeerTitle(t *testing.T, f standaloneFixture, peer *SQLiteStore, id, title string) {
	t.Helper()
	head, err := f.RecordJournalHead(t.Context(), f.data.Workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	scope := IssueMutationScope{Payload: domain.IssueUpdateInput{Title: &title}}
	if _, err := peer.UpdateIssueRecord(f.actor(t), f.ws, id, nil, scope, func(_ *domain.Bootstrap, issue *domain.Issue) error {
		issue.Title = title
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	changes, _ := readAllChanges(t, peer, f.data.Workspace.ID, head)
	pair, err := json.Marshal([]string{id, id})
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range changes {
		var issue, history bool
		for _, delta := range change.Records {
			if !delta.Deleted {
				issue = issue || delta.Key == (RecordKey{"issues", id})
				history = history || delta.Key == (RecordKey{issueFieldHistoryKind, string(pair)})
			}
		}
		if issue && history {
			return
		}
	}
	t.Fatal("missing issue and history pair in title edit")
}

func checkRestartComment(t *testing.T, f standaloneFixture, id string) {
	t.Helper()
	var comments, events int
	err := f.db.QueryRowContext(t.Context(), `SELECT
        (SELECT COUNT(*) FROM workspace_content_records WHERE workspace_key=? AND kind='comment' AND resource_id=?),
        (SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='comment.created' AND aggregate_id=?)`,
		f.ws, id, f.data.Workspace.ID, id).Scan(&comments, &events)
	if err != nil || comments != 1 || events != 1 {
		t.Fatalf("comments=%d events=%d err=%v", comments, events, err)
	}
}

func TestStandaloneCommentTargetEdit(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "sqlite" {
		t.Skip("SQLite journal snapshots")
	}
	f, d, target := commentRestartFixture(t, false)
	peer := coldIncrementalReloadedView(t, f.scaleFixture, f.ws)
	calls, err := runRestartComment(t, f.actor(t), d, target, func(phase string) {
		if phase == "commit" {
			editCommentPeerTitle(t, f, peer, target.ID, "Renamed")
		}
	})
	if err != nil || calls != 2 {
		t.Fatalf("callbacks=%d err=%v", calls, err)
	}
	checkRestartComment(t, f, target.ID)
}

func commentRestartFixture(t *testing.T, multi bool) (standaloneFixture, *discussionWriteFixture, domain.Issue) {
	t.Helper()
	f := newStandaloneFixture(t)
	actor := f.data.Viewer
	now := time.Now().UTC()
	target := domain.Issue{ID: idgen.New("issue_"), Title: "Target", Version: 1, Number: 1, Identifier: "DISC-1", Team: f.data.Teams[0], Creator: actor,
		State: domain.WorkflowState{ID: "ci-state-0"}, Labels: []domain.IssueLabel{{ID: "ci-label-0"}}, Project: &domain.ProjectSummary{ID: "ci-project-01"},
		CreatedAt: now, UpdatedAt: now, SubscriberIDs: []string{actor.ID}}
	if multi {
		recipient := scaleUser(t, f.SQLiteStore)
		if err := f.EnsureWorkspaceMembership(t.Context(), f.data.Workspace.ID, recipient.ID); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			if ok, err := f.HasWorkspaceMembership(ctx, f.data.Workspace.ID, recipient.ID); err != nil {
				t.Error(err)
			} else if ok {
				if err := f.RemoveMember(ctx, f.data.Workspace.ID, recipient.ID); err != nil {
					t.Error(err)
				}
			}
		})
		target.Assignee = &recipient
		target.SubscriberIDs = append(target.SubscriberIDs, recipient.ID)
	}
	if err := f.ImportIssues(t.Context(), f.ws, []domain.Issue{target}); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f.scaleFixture, f.ws)
	return f, &discussionWriteFixture{scaleFixture: f.scaleFixture, view: view, ws: f.ws, actor: actor, session: f.token}, target
}

func runRestartComment(t *testing.T, ctx context.Context, d *discussionWriteFixture, target domain.Issue, write func(string)) (int, error) {
	t.Helper()
	input := domain.CommentCreateInput{Body: "Comment"}
	ctx = d.native(t, ctx, target.ID, input, func(*domain.Bootstrap) {})
	write("prepare")
	calls := 0
	payload := map[string]string{"body": input.Body}
	err := d.view.MutateIssueCommentCreation(ctx, d.ws, target.ID, input, payload, func(data *domain.Bootstrap) error {
		calls++
		if calls == 1 {
			write("commit")
		}
		id, at := idgen.New("comment_"), time.Now().UTC()
		payload["commentId"] = id
		data.Comments[target.ID] = []domain.Comment{{ID: id, Version: 1, Body: input.Body, User: data.Viewer, CreatedAt: at}}
		RecordIssueActivity(data, target.ID, domain.ActivityEvent{ID: idgen.New("activity_"), Type: "comment.created",
			Actor: data.Viewer, Metadata: map[string]string{"commentId": id}, CreatedAt: at})
		return nil
	})
	return calls, err
}

func TestStandaloneCommentChangedInputs(t *testing.T) {
	// On every dialect the first callback follows the preparation rollback.
	// Commit the peer change through f before d.view locks the session and issue.
	for _, change := range []string{"role", "private", "removed", "preferences", "push", "remove device", "disable device", "sla", "project", "label", "state", "user", "timezone", "unsubscribe"} {
		t.Run(change, func(t *testing.T) {
			f, d, target := commentRestartFixture(t, true)
			recipient := target.Assignee.ID
			if change == "remove device" || change == "disable device" {
				if err := f.MutateWorkspace(WithColdWork(t.Context(), "comment device"), f.ws, "test.device", "", nil, func(data *domain.Bootstrap) error {
					data.PushSubscriptions = []domain.PushSubscription{{ID: "push", UserID: recipient, Enabled: true}}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if err := d.view.ReloadWorkspaceFromSQLForTesting(t.Context(), f.ws); err != nil {
					t.Fatal(err)
				}
			}
			write := func(phase string) {
				if phase != "commit" {
					return
				}
				ctx := t.Context()
				var err error
				switch change {
				case "role":
					err = f.UpdateMemberRole(ctx, f.data.Workspace.ID, recipient, "admin")
				case "removed":
					err = f.RemoveMember(ctx, f.data.Workspace.ID, recipient)
				case "unsubscribe":
					target.SubscriberIDs = []string{d.actor.ID}
					target.Version++
					err = f.ImportIssues(ctx, f.ws, []domain.Issue{target})
				default:
					err = f.MutateWorkspace(WithColdWork(ctx, "comment inputs"), f.ws, "test.comment_input", "", nil, func(data *domain.Bootstrap) error {
						switch change {
						case "private":
							data.Teams[0].Private = true
						case "preferences":
							if data.NotificationPreferences == nil {
								data.NotificationPreferences = map[string]domain.NotificationPreferences{}
							}
							data.NotificationPreferences[recipient] = domain.NotificationPreferences{UserID: recipient, EmailFormat: "digest"}
						case "push":
							data.PushSubscriptions = append(data.PushSubscriptions, domain.PushSubscription{ID: "push", UserID: recipient, Enabled: true})
						case "remove device":
							data.PushSubscriptions = nil
						case "disable device":
							data.PushSubscriptions[0].Enabled = false
						case "sla":
							data.IssueSLAs = append(data.IssueSLAs, domain.IssueSLA{ID: "sla", IssueID: target.ID, Status: "breached"})
						case "project":
							for i := range data.Projects {
								if data.Projects[i].ID == target.Project.ID {
									data.Projects[i].Name = "Renamed"
								}
							}
						case "label":
							for i := range data.Labels {
								if data.Labels[i].ID == target.Labels[0].ID {
									data.Labels[i].Name = "Renamed"
								}
							}
						case "state":
							for i := range data.States {
								if data.States[i].ID == target.State.ID {
									data.States[i].Name = "Renamed"
								}
							}
						case "user":
							for i := range data.Users {
								if data.Users[i].ID == recipient {
									data.Users[i].DisplayName = "Renamed"
								}
							}
						case "timezone":
							if data.TeamSettings == nil {
								data.TeamSettings = map[string]domain.TeamSettings{}
							}
							settings := data.TeamSettings[target.Team.ID]
							settings.Timezone = "Asia/Tokyo"
							data.TeamSettings[target.Team.ID] = settings
						}
						return nil
					})
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			calls, err := runRestartComment(t, f.actor(t), d, target, write)
			if err == nil && calls != 2 || err != nil && (calls != 1 || !errors.Is(err, ErrAuthForbidden)) {
				t.Fatalf("expected fresh callback or authorization refusal, callbacks=%d err=%v", calls, err)
			}
		})
	}
}

// A replacement can start its own range only at an exact preparation.
// A commit still awaiting installation at that point needs the normal retry.
func TestStandaloneCommentReplacement(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "sqlite" {
		t.Skip("SQLite journal snapshots")
	}
	for _, when := range []string{"prepare", "commit"} {
		t.Run(when, func(t *testing.T) {
			f, d, target := commentRestartFixture(t, false)
			ctx, trace := startMutationTrace(f.actor(t))
			write := func(phase string) {
				if phase == "prepare" {
					if err := editSummary(summaryEditContext(f.actor(t), d.actor), d.view, f.ws, "installed", nil); err != nil {
						t.Fatal(err)
					}
					if err := d.view.ReloadWorkspaceFromSQLForTesting(t.Context(), f.ws); err != nil {
						t.Fatal(err)
					}
				}
				if phase == when {
					peer := coldIncrementalReloadedView(t, f.scaleFixture, f.ws)
					saves := keptIndexFixture{scaleFixture: f.scaleFixture, ws: f.ws, view: peer}
					saves.save(t, t.Context(), peer, "ci-doc-2", false)
				}
			}
			calls, err := runRestartComment(t, ctx, d, target, write)
			retried := false
			for _, stage := range trace.stages {
				retried = retried || stage.name == "retry"
			}
			if err != nil || calls != 1 || retried != (when == "prepare") {
				t.Fatalf("callbacks=%d retried=%t error=%v", calls, retried, err)
			}
		})
	}
}

// Check every delta, including entries after a permitted document change.
func TestCommentJournalRange(t *testing.T) {
	policy := commentCreationPolicy{workspaceID: "workspace", issue: "target", epoch: "generation:3"}
	live := copyStamp{workspaceID: policy.workspaceID, revision: 11}
	for _, tc := range []struct {
		kind, id string
		ok       bool
	}{
		{"documents", "doc", true}, {"projects", "other", true}, {"projects", "linked", false},
		{"issues", "other", true}, {"issues", "target", false},
		{"comments", `["other","reply"]`, true}, {"activities", `["other","activity"]`, true}, {"notifications", `["other","notice"]`, true},
		{"comments", `["target","reply"]`, false}, {"activities", "other", false}, {"notifications", `["","unknown"]`, false},
		{"notificationDeliveries", `["","delivery"]`, false}, {"threadSubscriptions", "subscription", false},
		{"webhooks", "hook", false}, {"integrationConnections", "connection", false}, {"loops", "loop", false},
		{"oauthApplications", "app", false}, {"subscriptions", "subscription", false}, {"pushSubscriptions", "push", false},
		{issueFieldHistoryKind, `["other","other"]`, true},
		{issueFieldHistoryKind, `["target","target"]`, false},
		{issueFieldHistoryKind, `["target","other"]`, false},
		{issueFieldHistoryKind, `["other","target"]`, false},
		{issueFieldHistoryKind, `["other","different"]`, false},
		{issueFieldHistoryKind, `["",""]`, false},
		{issueFieldHistoryKind, `[null,null]`, false},
		{issueFieldHistoryKind, `null`, false},
		{issueFieldHistoryKind, `[]`, false},
		{issueFieldHistoryKind, `["other"]`, false},
		{issueFieldHistoryKind, `["other","other","other"]`, false},
		{issueFieldHistoryKind, `[1,1]`, false},
		{issueFieldHistoryKind, `["other","other"`, false},
		{"documents", "", false}, {"unknown", "other", false},
	} {
		t.Run(tc.kind+"/"+tc.id, func(t *testing.T) {
			change := CommittedChange{TxID: "entry", AuthzEpoch: policy.epoch, Invalidations: []string{}, Records: []RecordDelta{
				{Key: RecordKey{"documents", "first"}, Version: "2"}, {Key: RecordKey{tc.kind, tc.id}, Version: "3"},
			}}
			body, err := json.Marshal(change)
			if err != nil {
				t.Fatal(err)
			}
			rows, err := json.Marshal([]map[string]any{{"seq": 21, "epoch": policy.epoch, "id": change.TxID, "body": string(body)}})
			if err != nil {
				t.Fatal(err)
			}
			w := commentWindow{start: commentCursor{stamp: copyStamp{workspaceID: policy.workspaceID, revision: 10}, head: 20}, project: "linked", head: 21, rows: rows}
			if w.covers(live, policy, policy.epoch) != tc.ok {
				t.Fatalf("want accepted=%t", tc.ok)
			}
		})
	}

	for _, scenario := range []string{"mixed", "history-first", "history-last", "history-mixed", "history-refused", "history-revision", "missing", "duplicate", "overflow", "workspace", "generation", "revision", "invalidated", "pruned"} {
		t.Run(scenario, func(t *testing.T) {
			w := commentWindow{start: commentCursor{stamp: copyStamp{workspaceID: policy.workspaceID, revision: 10}, head: 20}, head: 22}
			n := 2
			end := live
			switch scenario {
			case "history-mixed":
				n, w.head = 1, 21
			case "missing":
				n = 1
			case "overflow":
				n = 9
				w.head = 29
			case "workspace":
				w.start.stamp.workspaceID = "different"
			case "revision", "history-revision":
				end.revision++
			}
			var entries []map[string]any
			for i := range n {
				seq := 21 + i
				if scenario == "duplicate" {
					seq = 21
				}
				delta := RecordDelta{Key: RecordKey{"issues", "other"}, Version: "1"}
				if i == 0 && scenario != "history-first" || i == 1 && scenario == "history-first" {
					delta.Key = RecordKey{"documents", "doc"}
				}
				change := CommittedChange{TxID: idgen.New("entry_"), AuthzEpoch: policy.epoch, Invalidations: []string{}, Records: []RecordDelta{delta}}
				if scenario == "history-mixed" {
					change.Records = append(change.Records, RecordDelta{Key: RecordKey{"issues", "other"}, Version: "1"})
				}
				if strings.HasPrefix(scenario, "history-") && (delta.Key.Kind == "issues" || scenario == "history-mixed") {
					change.Records = append(change.Records, RecordDelta{Key: RecordKey{issueFieldHistoryKind, `["other","other"]`}, Version: "1"})
					if scenario == "history-refused" {
						change.Records = append(change.Records, RecordDelta{Key: RecordKey{"users", "viewer"}, Version: "1"})
					}
				}
				if i == 1 && scenario == "invalidated" {
					change.Invalidations = []string{"workspace"}
				}
				if i == 1 && scenario == "generation" {
					change.AuthzEpoch = "different:3"
				}
				body, err := json.Marshal(change)
				if err != nil {
					t.Fatal(err)
				}
				entries = append(entries, map[string]any{"seq": seq, "id": change.TxID, "epoch": change.AuthzEpoch, "body": string(body)})
			}
			raw, err := json.Marshal(entries)
			if err != nil {
				t.Fatal(err)
			}
			if scenario != "pruned" {
				w.rows = raw
			}
			want := scenario == "mixed" || scenario == "history-first" || scenario == "history-last" || scenario == "history-mixed"
			if w.covers(end, policy, policy.epoch) != want {
				t.Fatal("unexpected journal decision")
			}
		})
	}
}
