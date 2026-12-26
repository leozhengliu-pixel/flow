package store

import (
	"context"
	"errors"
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
	for _, change := range []string{"summary", "document", "both"} {
		for _, when := range []string{"prepare", "commit", "both"} {
			t.Run(change+"/"+when, func(t *testing.T) {
				f, d, target := commentRestartFixture(t, false)
				peer := coldIncrementalReloadedView(t, f.scaleFixture, f.ws)
				write := func(phase string) {
					if when != phase && when != "both" {
						return
					}
					if change != "document" {
						ctx := WithProjectResourceSession(summaryEditContext(f.actor(t), d.actor), f.token, allowProjectFixtureMethod)
						if err := editSummary(ctx, peer, f.ws, phase, nil); err != nil {
							t.Fatal(err)
						}
					}
					if change != "summary" {
						edit := documentPointEdit{ref: "ci-doc-2", title: phase}
						if err := documentPointWrite(peer, f.ws, edit, time.Now().UTC())(f.actor(t)); err != nil {
							t.Fatal(err)
						}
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
			})
		}
	}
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
		d.activity(data, data.Issues[0], "comment.created", id, at)
		return nil
	})
	return calls, err
}

func TestStandaloneCommentChangedInputs(t *testing.T) {
	if journalScaleDatabaseConfig(t).Driver != "sqlite" {
		t.Skip("SQLite journal snapshots")
	}
	for _, change := range []string{"role", "private", "removed", "preferences", "push", "sla", "project", "label", "state", "user", "timezone", "unsubscribe"} {
		t.Run(change, func(t *testing.T) {
			f, d, target := commentRestartFixture(t, true)
			recipient := target.Assignee.ID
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
