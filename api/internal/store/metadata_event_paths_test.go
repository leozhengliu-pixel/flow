package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

type metadataEventCase struct {
	event, aggregate string
	apply            func(*domain.Bootstrap)
}

// Keep one case per audited callback, including its nested record changes.
func metadataEventCases() []metadataEventCase {
	at := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	return []metadataEventCase{
		{"release_pipeline.access_key_used", "pipeline_metadata", func(data *domain.Bootstrap) { data.ReleasePipelines[0].AccessKeyLastUsedAt = &at }},
		{"agent.message_feedback", "session_metadata", func(data *domain.Bootstrap) {
			data.AgentSessions[0].Messages[0].Feedback = &domain.AgentFeedback{Rating: "positive", Comment: "Useful", UpdatedAt: at}
		}},
		{"agent.session_feedback", "session_metadata", func(data *domain.Bootstrap) {
			data.AgentSessions[0].Feedback = append(data.AgentSessions[0].Feedback, domain.AgentFeedback{Comment: "Useful conversation", UpdatedAt: at})
		}},
		{"agent.message_changes", "session_metadata", func(data *domain.Bootstrap) {
			data.AgentSessions[0].Messages[0].Parts[0].ToolCall.Change = &domain.AgentChange{State: "undone", UpdatedAt: &at}
		}},
		{"agent.approval_resolved", "session_metadata", func(data *domain.Bootstrap) {
			data.AgentSessions[0].Messages[0].Parts[1].Question.Approval.Decision = "approved"
		}},
		{"release_pipeline.access_key_revoked", "pipeline_metadata", func(data *domain.Bootstrap) {
			data.ReleasePipelines[0].AccessKeyRevokedAt = &at
			data.ReleasePipelines[0].UpdatedAt = at
		}},
		{"document.attachment_created", "document_metadata", func(data *domain.Bootstrap) {
			data.Documents[0].Attachments = append(data.Documents[0].Attachments, domain.Attachment{ID: "created", URL: "/uploads/metadata", Creator: data.Viewer, CreatedAt: at})
		}},
		{"document.attachment_saved", "document_metadata", func(data *domain.Bootstrap) {
			data.Documents[0].Attachments[0].Title = "Saved link"
			data.Documents[0].Attachments[0].UpdatedAt = &at
		}},
		{"document.attachment_deleted", "document_metadata", func(data *domain.Bootstrap) { data.Documents[0].Attachments = data.Documents[0].Attachments[:1] }},
		{"email_intake.updated", "intake_metadata", func(data *domain.Bootstrap) {
			data.EmailIntakeAddresses[0].SenderName = "Updated intake"
			data.EmailIntakeAddresses[0].TemplateID = data.IssueTemplates[0].ID
			data.EmailIntakeAddresses[0].UpdatedAt = at
		}},
		{"oauth_application.secret_rotated", "application_metadata", func(data *domain.Bootstrap) {
			data.OAuthApplications[0].ClientSecret = "rotated-fixture"
			data.OAuthApplications[0].CredentialsAuthorizedBy = data.Viewer.ID
			data.OAuthApplications[0].UpdatedAt = at
		}},
		{"review.written_back", "review_metadata", func(data *domain.Bootstrap) {
			data.Reviews[0].Events[0].Remote = &domain.ReviewEventRemote{ID: "remote", Kind: "note"}
			data.Reviews[0].Events[0].Sync = nil
			data.Reviews[0].Events[0].UpdatedAt = &at
		}},
		{"migration.previewed", "migration_preview_metadata", func(data *domain.Bootstrap) {
			job := domain.MigrationJob{ID: "migration_preview_metadata", UserID: data.Viewer.ID, Status: "mapping", Bundle: json.RawMessage(`{"version":1,"source":"flow"}`), CreatedAt: at, UpdatedAt: at}
			data.MigrationJobs = append([]domain.MigrationJob{job}, data.MigrationJobs...)
			data.AuditLog = append([]domain.AuditLogEntry{{ID: "audit_metadata_preview", Actor: data.Viewer, Action: "previewed", ResourceType: "migration", ResourceID: job.ID, CreatedAt: at}}, data.AuditLog...)
		}},
		{"migration.mappings_updated", "migration_metadata", func(data *domain.Bootstrap) {
			index := slices.IndexFunc(data.MigrationJobs, func(job domain.MigrationJob) bool { return job.ID == "migration_metadata" })
			data.MigrationJobs[index].Mappings[0].Action = "invite"
			data.MigrationJobs[index].UpdatedAt = at
		}},
		{"migration.users_invited", "migration_metadata", func(data *domain.Bootstrap) {
			index := slices.IndexFunc(data.MigrationJobs, func(job domain.MigrationJob) bool { return job.ID == "migration_metadata" })
			data.MigrationJobs[index].Mappings[0].Status, data.MigrationJobs[index].Mappings[0].TargetID = "invited", "invitation_metadata"
			data.MigrationJobs[index].UpdatedAt = at
		}},
		{"integration.token_updated", "integration_metadata", func(data *domain.Bootstrap) {
			data.IntegrationConnections[0].Config["tokenName"] = "Updated"
			data.IntegrationConnections[0].Scopes = []string{"read"}
			data.IntegrationConnections[0].UpdatedAt = at
		}},
		{"integration.token_rotated", "integration_metadata", func(data *domain.Bootstrap) {
			data.IntegrationConnections[0].Config["lastRotatedAt"] = at.Format(time.RFC3339)
			delete(data.IntegrationConnections[0].Config, "rotationFailureReason")
			data.IntegrationConnections[0].UpdatedAt = at
		}},
		{"integration.token_rotation_failed", "integration_metadata", func(data *domain.Bootstrap) {
			data.IntegrationConnections[0].Config["rotationFailureReason"] = "Scripted failure"
			data.IntegrationConnections[0].UpdatedAt = at
		}},
		{"integration.token_rotation_updated", "integration_metadata", func(data *domain.Bootstrap) {
			data.IntegrationConnections[0].Config["rotationEnabled"] = "false"
			delete(data.IntegrationConnections[0].Config, "rotationFailureReason")
			data.IntegrationConnections[0].UpdatedAt = at
		}},
		{"oauth_sync_group.approved", "sync_metadata", func(data *domain.Bootstrap) {
			data.OAuthSyncGroupRequests[0].Status, data.OAuthSyncGroupRequests[0].ReviewedBy, data.OAuthSyncGroupRequests[0].ReviewedAt = "approved", data.Viewer.ID, &at
		}},
		{"oauth_sync_group.denied", "sync_metadata", func(data *domain.Bootstrap) {
			data.OAuthSyncGroupRequests[0].Status, data.OAuthSyncGroupRequests[0].ReviewedBy, data.OAuthSyncGroupRequests[0].ReviewedAt = "denied", data.Viewer.ID, &at
		}},
	}
}

func seedMetadataEvents(data *domain.Bootstrap) {
	data.Webhooks = []domain.Webhook{{ID: "webhook_metadata", URL: "https://example.test/events", Enabled: true}}
	data.Documents = []domain.Document{{ID: "document_metadata", Creator: data.Viewer, InheritedTeamIDs: []string{data.Teams[0].ID}, Attachments: []domain.Attachment{{ID: "saved", URL: "https://example.test/link"}, {ID: "deleted"}}}}
	data.IssueTemplates = []domain.IssueTemplate{{ID: "template_metadata", TeamID: data.Teams[0].ID}}
	data.EmailIntakeAddresses = []domain.EmailIntakeAddress{{ID: "intake_metadata", TeamID: data.Teams[0].ID, Enabled: true}}
	data.OAuthApplications = []domain.OAuthApplication{{ID: "application_metadata", ClientSecret: "seed-fixture"}}
	data.Reviews = []domain.CodeReview{{ID: "review_metadata", Events: []domain.ReviewEvent{{ID: "review_event_metadata", Sync: &domain.ReviewEventSync{State: "pending", Op: "create"}}}}}
	data.MigrationJobs = []domain.MigrationJob{{ID: "migration_metadata", Status: "mapping", Mappings: []domain.MigrationEntityMapping{{ID: "mapping_metadata", EntityType: "user", SourceID: "source", Action: "review"}}, Bundle: json.RawMessage(`{"source":"flow"}`)}}
	data.IntegrationConnections = []domain.IntegrationConnection{{ID: "integration_metadata", Config: map[string]string{"rotationFailureReason": "Previous failure"}}}
	data.OAuthSyncGroupRequests = []domain.OAuthSyncGroupRequest{{ID: "sync_metadata", Status: "pending"}}
	data.ReleasePipelines = []domain.ReleasePipeline{{ID: "pipeline_metadata", Name: "Metadata", AccessKeyHash: "fixture", TeamIDs: []string{data.Teams[0].ID}}}
	data.AgentSessions = []domain.AgentSession{{ID: "session_metadata", UserID: data.Viewer.ID, Messages: []domain.AgentMessage{{ID: "message_metadata", Role: "assistant", Parts: []domain.AgentMessagePart{
		{ID: "tool", Type: "toolCall", ToolCall: &domain.AgentToolCall{Change: &domain.AgentChange{Undoable: true}}},
		{ID: "approval", Type: "question", Question: &domain.AgentQuestion{Approval: &domain.AgentApproval{}}},
	}}}}}
}

func TestAuditedMetadataEventsAvoidIssueHydration(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off") // Check the compatibility dispatcher's metadata-only path.
	for _, test := range metadataEventCases() {
		t.Run(test.event, func(t *testing.T) {
			repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "metadata.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer repo.Close()
			data := repo.Bootstrap()
			seedMetadataEvents(&data)
			writeFullMetadata(t, repo, data.Workspace.URLKey, data)
			repo.installWorkspace(data.Workspace.URLKey, collectionMetadata(data), false)
			// A full-path fallback fails before the callback, not just a trace assertion.
			if _, err := repo.db.ExecContext(t.Context(), `UPDATE issue_records SET data='not-json' WHERE workspace_key=?`, data.Workspace.URLKey); err != nil {
				t.Fatal(err)
			}
			ctx, trace := startMutationTrace(t.Context())
			err = repo.dispatchMutation(ctx, data.Workspace.URLKey, test.event, nil, func(next *domain.Bootstrap) (string, error) {
				if len(next.Issues)+len(next.Comments)+len(next.Activities)+len(next.Notifications)+len(next.NotificationDeliveries) != 0 {
					t.Fatal("metadata callback loaded issue/content collections")
				}
				test.apply(next)
				return test.aggregate, nil
			})
			if err != nil || trace.path != "metadata" {
				t.Fatalf("path=%s error=%v", trace.path, err)
			}
		})
	}
}

func TestAuditedMetadataEventsGolden(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off") // The metadata-only dispatcher is the writer under test.
	t.Setenv("FLOW_RECORD_JOURNAL", "on")
	seed, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "seed.db"))
	if err != nil {
		t.Fatal(err)
	}
	base := seed.Bootstrap()
	seedMetadataEvents(&base)
	seed.Close()
	for _, test := range metadataEventCases() {
		t.Run(test.event, func(t *testing.T) {
			repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "events.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer repo.Close()
			data := cloneBootstrap(base)
			workspace, workspaceID := data.Workspace.URLKey, data.Workspace.ID
			writeFullMetadata(t, repo, workspace, data)
			repo.installWorkspace(workspace, collectionMetadata(data), false)
			prior := eventIDs(t, repo, workspace)
			head, err := repo.WorkspaceChangeHead(t.Context(), workspace)
			if err != nil {
				t.Fatal(err)
			}
			var order []string
			var hook domain.DomainEvent
			var realtime domain.RealtimeEvent
			repo.SetWebhookSink(func(_ string, event domain.DomainEvent) { hook = event; order = append(order, "webhook") })
			repo.SetRealtimeSink(func(_ string, event domain.RealtimeEvent) { realtime = event; order = append(order, "realtime") })
			ctx := WithColdWork(t.Context(), "workspace fixture")
			payload := map[string]string{"fixture": "metadata"}
			if err := repo.MutateWorkspace(ctx, workspace, test.event, test.aggregate, payload, func(next *domain.Bootstrap) error { test.apply(next); return nil }); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(order, []string{"webhook", "realtime"}) || hook.ID == "" || realtime.ID != hook.ID ||
				hook.Type != test.event || realtime.Type != test.event || hook.AggregateID != test.aggregate || realtime.AggregateID != test.aggregate ||
				!reflect.DeepEqual(discussionWriterJSON(t, hook.Payload), discussionWriterJSON(t, payload)) {
				t.Fatal("incorrect webhook and realtime sequence", order)
			}
			wantEvent := []any{test.event, test.aggregate, hook.Payload, hook.PreviousValues}
			if !reflect.DeepEqual(discussionWriterJSON(t, newEvents(t, repo, workspace, prior)), discussionWriterJSON(t, []any{wantEvent})) {
				t.Fatal("persisted event differs from webhook")
			}
			checkDiscussionWriterCommit(t, repo, workspace, head, []domain.DomainEvent{hook}, []domain.RealtimeEvent{realtime}, test.event, test.aggregate, hook.ActorID, []string{test.event})
			// Encode the expected postimage from the seed and the case's edit.
			// Only compare the changed records here. Loader-owned defaults may
			// live in the SQL root independently of these callbacks.
			want := cloneBootstrap(data)
			test.apply(&want)
			want.AuditLog = nil // Audits have their own SQL records and cursor.
			encoded, err := repo.encodeWorkspaceMetadata(want)
			if err != nil {
				t.Fatal(err)
			}
			_, _, records, err := splitWorkspaceMetadata(encoded)
			if err != nil {
				t.Fatal(err)
			}
			committed := dumpWorkspaceMetadata(t, repo, workspace)
			for key, row := range records {
				name := key.field + "/" + key.key
				order := row.order
				if test.event == "migration.previewed" && key.field == "migrationJobs" {
					// The prepend preserves the seeded job's SQL ordinal.
					order--
				}
				if committed.records[name] != fmt.Sprintf("%d:%s", order, row.data) {
					t.Fatalf("metadata row %s differs from its expected postimage", name)
				}
			}
			if len(committed.records) != len(records) {
				t.Fatal("unexpected metadata rows")
			}
			audit, err := repo.AuditEntriesAfter(ctx, workspaceID, 0, time.Time{}, "", 10)
			if err != nil {
				t.Fatal(err)
			}
			if test.event == "migration.previewed" {
				if len(audit) != 1 || audit[0].ID != "audit_metadata_preview" || audit[0].ResourceID != test.aggregate || audit[0].Action != "previewed" || audit[0].Actor.ID != data.Viewer.ID {
					t.Fatal("preview audit missing")
				}
				var raw []byte
				if err := repo.db.QueryRowContext(ctx, `SELECT data FROM workspace_content_records WHERE workspace_key=? AND kind='migration_input' AND id=?`, workspace, test.aggregate).Scan(&raw); err != nil ||
					!strings.Contains(string(raw), `"source":"flow"`) {
					t.Fatal("preview input was not retained", err)
				}
			} else if len(audit) != 0 {
				t.Fatal("unexpected audit entry")
			}
			// ErrNoMutation is the callback contract for unchanged feedback.
			writes := auditWrites(t, repo)
			if _, err := repo.db.ExecContext(t.Context(), `CREATE TRIGGER audit_metadata_events AFTER INSERT ON domain_events BEGIN INSERT INTO write_audit VALUES('domain_events'); END`); err != nil {
				t.Fatal(err)
			}
			err = repo.MutateWorkspace(ctx, workspace, test.event, test.aggregate, nil, func(*domain.Bootstrap) error { return ErrNoMutation })
			if err != nil || len(writes()) != 0 {
				t.Fatalf("no-op wrote rows: %v", err)
			}
			// Callback errors retain identity and never publish or write.
			sentinel := errors.New("callback failure")
			err = repo.MutateWorkspace(ctx, workspace, test.event, test.aggregate, nil, func(next *domain.Bootstrap) error { test.apply(next); return sentinel })
			if !errors.Is(err, sentinel) || len(writes()) != 0 {
				t.Fatalf("callback error=%v", err)
			}
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			err = repo.MutateWorkspace(canceled, workspace, test.event, test.aggregate, nil, func(*domain.Bootstrap) error {
				t.Fatal("canceled callback ran")
				return nil
			})
			if !errors.Is(err, context.Canceled) || len(writes()) != 0 || len(order) != 2 ||
				!reflect.DeepEqual(committed, dumpWorkspaceMetadata(t, repo, workspace)) {
				t.Fatalf("cancellation, error or no-op wrote or published: %v", err)
			}
		})
	}
}

func TestIssueCountCallbacksKeepLoadedIssues(t *testing.T) {
	t.Setenv("FLOW_BOUNDED_METADATA", "off") // Observe the compatibility dispatcher's full callback.
	for _, event := range []string{"workspace_invitation.accepted", "workspace_invite_link.joined"} {
		t.Run(event, func(t *testing.T) {
			repo, err := OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "count.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer repo.Close()
			data := repo.Bootstrap()
			ctx, trace := startMutationTrace(t.Context())
			err = repo.dispatchMutation(ctx, data.Workspace.URLKey, event, nil, func(next *domain.Bootstrap) (string, error) {
				if len(next.Issues) != len(data.Issues) || len(next.Issues) == 0 {
					t.Fatal("membership response would silently report an empty issue count")
				}
				return "", ErrNoMutation
			})
			if err != nil || trace.path != "full" {
				t.Fatalf("path=%s error=%v", trace.path, err)
			}
		})
	}
}
