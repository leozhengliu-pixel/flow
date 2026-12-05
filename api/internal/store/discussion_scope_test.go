package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestDiscussionOrdinalScopeGolden(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off")
	t.Setenv("FLOW_RECORD_HYDRATION", "on")
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	for _, reload := range []bool{false, true} {
		for _, shape := range []string{"empty-id", "overlong-id", "many-keys"} {
			for _, mode := range []string{"changed", "rollback", "canceled"} {
				t.Run(fmt.Sprintf("reload=%t/%s/%s", reload, shape, mode), func(t *testing.T) {
					f, issue := scaleIssuePersistenceFixture(t, nil, nil)
					workspace := f.data.Workspace.URLKey
					at := time.Date(2026, 11, 16, 4, 5, 6, 7, time.UTC)
					discussionWriterSeed(t, f, issue, at)
					var subscriptions []domain.ThreadSubscription
					count := 1
					if shape == "many-keys" {
						count = MetadataRecordBatchMaxKeys + 1
					}
					if err := f.MutateWorkspace(t.Context(), workspace, "scale_p21.sw196_seed", "", nil, func(data *domain.Bootstrap) error {
						selected, foreign := data.ThreadSubscriptions[0], data.ThreadSubscriptions[1]
						data.ThreadSubscriptions = []domain.ThreadSubscription{foreign}
						for index := range count {
							item := selected
							item.ID = fmt.Sprintf("%s-selected-%d", issue.ID, index)
							if shape == "empty-id" {
								item.ID = ""
							} else if shape == "overlong-id" {
								item.ID = strings.Repeat("long-subscription-id", 32)
							}
							data.ThreadSubscriptions = append(data.ThreadSubscriptions, item)
						}
						foreign.ID += "-last"
						data.ThreadSubscriptions = append(data.ThreadSubscriptions, foreign)
						subscriptions = slices.Clone(data.ThreadSubscriptions)
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					repo := scaleIssuePersistenceView(t, f, true, reload)
					before := businessRows(t, repo, workspace, issue.ID)
					head, err := repo.WorkspaceChangeHead(t.Context(), workspace)
					if err != nil {
						t.Fatal(err)
					}
					var closes []func()
					closeOutput := func() {
						for _, close := range closes {
							close()
							close()
						}
					}
					t.Cleanup(closeOutput)
					ctx := WithMetadataOutputOwner(t.Context(), func(close func()) bool {
						closes = append(closes, close)
						return true
					})
					ctx = ContextWithActor(WithIssueDiscussionMutation(ctx, issue.ID, issue.ID+"-root"), f.data.Viewer)
					ctx, cancel := context.WithCancel(ctx)
					defer cancel()
					var hooks []domain.DomainEvent
					var realtime []domain.RealtimeEvent
					repo.SetWebhookSink(func(_ string, event domain.DomainEvent) {
						hooks = append(hooks, event)
					})
					repo.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) {
						realtime = append(realtime, event)
					})
					calls := 0
					var captured *domain.Bootstrap
					callback := func(data *domain.Bootstrap) (string, error) {
						calls++
						captured = data
						metadataBefore := domain.Bootstrap{ThreadSubscriptions: append([]domain.ThreadSubscription(nil), data.ThreadSubscriptions...)}
						changed := 0
						for index := range data.ThreadSubscriptions {
							item := &data.ThreadSubscriptions[index]
							if item.IssueID == issue.ID {
								item.State, item.UpdatedAt = "muted", at.Add(time.Hour)
								changed++
							}
						}
						if changed != count {
							t.Fatalf("selected subscription count=%d want=%d", changed, count)
						}
						metadataNext := domain.Bootstrap{ThreadSubscriptions: data.ThreadSubscriptions}
						scope, scopeErr := boundedDiscussionMetadataScope(ctx, nil, metadataBefore, metadataNext)
						if shape != "empty-id" && (scopeErr == nil || !discussionNeedsOrdinalScope(metadataBefore, metadataNext, issue.ID, scope, scopeErr)) {
							t.Fatal("fixture did not require the ordinal fallback", scopeErr)
						}
						comment := &data.Comments[issue.ID][0]
						comment.Body, comment.Version = "After ordinal scope", comment.Version+1
						comment.EditedAt = new(at.Add(time.Hour))
						if mode == "rollback" {
							return issue.ID, ErrIssueQuery
						}
						if mode == "canceled" {
							cancel()
						}
						return issue.ID, nil
					}
					payload := map[string]string{"commentId": issue.ID + "-root", "body": "After ordinal scope"}
					err = repo.mutateBoundedIssueDiscussion(ctx, workspace, "comment.updated", payload, callback)
					repo.SetWebhookSink(nil)
					repo.SetRealtimeSink(nil)
					if mode == "changed" && err != nil ||
						mode == "rollback" && !errors.Is(err, ErrIssueQuery) ||
						mode == "canceled" && !errors.Is(err, context.Canceled) {
						t.Fatal("discussion result", mode, err)
					}
					if calls != 1 {
						t.Fatal("callback count", calls)
					}
					got := businessRows(t, repo, workspace, issue.ID)
					if mode == "changed" {
						for index := range subscriptions {
							if subscriptions[index].IssueID == issue.ID {
								subscriptions[index].State, subscriptions[index].UpdatedAt = "muted", at.Add(time.Hour)
							}
						}
						var root domain.Comment
						for _, raw := range got.Content {
							row := raw.([]any)
							if row[0] == "comment" && row[1] == issue.ID && row[2] == issue.ID+"-root" {
								if err := json.Unmarshal(row[3].(json.RawMessage), &root); err != nil {
									t.Fatal(err)
								}
							}
						}
						if root.Version != 4 || root.Body != payload["body"] || root.EditedAt == nil || !root.EditedAt.Equal(at.Add(time.Hour)) || !reflect.DeepEqual(got.Issue, before.Issue) {
							t.Fatal("ordinal scope wrote the wrong issue or comment rows")
						}
						checkDiscussionWriterCommit(t, repo, workspace, head, hooks, realtime, "comment.updated", issue.ID, f.data.Viewer.ID, []string{"comment.updated"})
					} else if !reflect.DeepEqual(before, got) || len(hooks)+len(realtime) != 0 {
						t.Fatal("failed discussion changed durable rows or published")
					}
					if installed := legacyDiscussionWriteInstalled(t, repo, workspace).ThreadSubscriptions; !reflect.DeepEqual(installed, subscriptions) {
						t.Fatal("ordinal scope changed subscription order or an unselected subscription")
					}
					if len(closes) != 1 || repo.MetadataWorkUsedForTesting() == 0 || captured == nil {
						t.Fatal("discussion output lost response ownership")
					}
					closeOutput()
					if !reflect.DeepEqual(*captured, domain.Bootstrap{}) ||
						repo.MetadataWorkUsedForTesting() != 0 || repo.WorkspaceMetadataDecodes() != 0 {
						t.Fatal("discussion output leaked work or fully hydrated metadata")
					}
				})
			}
		}
	}
}
