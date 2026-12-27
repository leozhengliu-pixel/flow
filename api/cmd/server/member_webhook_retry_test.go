package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

// Release the work room at the first refusal, before the retry can start.
type memberWebhookRetryLog struct {
	lockedBuffer
	held atomic.Pointer[func()]
}

func (l *memberWebhookRetryLog) release() {
	if release := l.held.Swap(nil); release != nil {
		(*release)()
	}
}

func (l *memberWebhookRetryLog) Write(p []byte) (int, error) {
	if strings.Contains(string(p), store.ErrMetadataWorkBudget.Error()) {
		l.release()
	}
	return l.lockedBuffer.Write(p)
}

func TestMemberWebhookReconcileRetry(t *testing.T) {
	oldPause := applicationMemberPause
	applicationMemberPause = 100 * time.Millisecond
	t.Cleanup(func() { applicationMemberPause = oldPause })
	f := scaleTeamCreateSetup(t)
	workspace, workspaceID := f.data.Workspace.URLKey, f.data.Workspace.ID
	const client = "member-retry"
	_, member := resourceAccessScaleJoin(t, f.scalePlatformFixture, client, idgen.New("member-")+"@example.test", "member", f.public)
	f.scaleTriageWriterFixture.prepare = f.prepare(func(t *testing.T) {
		f.mutate(t, "application_grants.seed", func(data *domain.Bootstrap) {
			data.OAuthApplications = append(data.OAuthApplications, domain.OAuthApplication{ID: "app-" + client, ClientID: client, Name: client, Scopes: []string{"read"}, WebhookEnabled: true, WebhookURL: "https://hooks.example.test/changed", WebhookResourceTypes: []string{"Issue"}, CreatorID: f.data.Viewer.ID})
			data.OAuthAuthorizations = append(data.OAuthAuthorizations, domain.OAuthAuthorization{ID: client + member.ID, ClientID: client, UserID: member.ID, Scopes: []string{"read"}})
		})
	})

	for _, step := range []string{"member", "restart", "installations", "overlapping-roles", "team-audit", "invitation", "member-reply", "provider-reply"} {
		t.Run(step, func(t *testing.T) {
			if err := f.repository.UpdateMemberRole(t.Context(), workspaceID, member.ID, "member"); err != nil {
				t.Fatal(err)
			}
			s := f.service(t, "warm")
			b := s.backgroundWork()
			defer func() { <-b.stop() }()
			idle := func() bool {
				b.mu.Lock()
				defer b.mu.Unlock()
				return b.running == 0
			}
			check := func(want bool) {
				t.Helper()
				hook, err := s.store.WebhookForDelivery(t.Context(), workspace, managedWebhookID(workspace, client))
				if err != nil || slices.Contains(hook.TeamIDs, "tm-parent") != want {
					t.Fatalf("webhook teams %v (%v), want tm-parent=%t", hook.TeamIDs, err, want)
				}
			}
			s.reconcileApplicationWebhooks(t.Context(), workspace)
			check(true)
			if step == "member-reply" || step == "provider-reply" {
				update := s.setMemberRole
				if step == "provider-reply" {
					update = s.setProviderRole
				}
				ctx := store.WithSQLStatementObserver(t.Context(), func(string) {})
				defer s.store.SetObservedCommitAnswerForTesting(func() error { return sql.ErrConnDone })()
				if err := update(ctx, workspaceID, workspace, member.ID, "guest"); !errors.Is(err, store.ErrCommitOutcomeUnknown) {
					t.Fatalf("role reply = %v, want unconfirmed", err)
				}
				if _, ok := s.webhookReconciles.Load(applicationReconcileKey{workspace, true}); !ok {
					t.Fatal("unconfirmed role save did not schedule a refresh")
				}
				if role, _, err := s.store.WorkspaceRole(t.Context(), workspaceID, member.ID); err != nil || role != "guest" {
					t.Fatalf("saved role = %q, err = %v", role, err)
				}
				return
			}
			if step == "overlapping-roles" {
				// The other change and its reconcile finish before the role writer reads.
				changed := false
				ctx := store.WithSQLStatementObserver(t.Context(), func(query string) {
					if !changed && strings.Contains(query, "SELECT role FROM workspace_memberships") {
						changed = true
						if err := f.repository.UpdateMemberRole(t.Context(), workspaceID, member.ID, "guest"); err != nil {
							t.Fatal(err)
						}
						s.reconcileApplicationWebhooks(t.Context(), workspace)
						check(false)
					}
				})
				if err := s.setMemberRole(ctx, workspaceID, workspace, member.ID, "member"); err != nil || !changed {
					t.Fatalf("role change: %v, overlapped=%t", err, changed)
				}
				streamWait(t, "role reconcile", idle)
				check(true)
				return
			}
			if err := s.store.UpdateMemberRole(t.Context(), workspaceID, member.ID, "guest"); err != nil {
				t.Fatal(err)
			}
			if step == "invitation" {
				// A returning member can accept a new role without joining a team.
				s.recordTeamMemberAudit(t.Context(), workspace, teamMemberAuditActor{}, teamMemberReasonInvitationAccepted, nil, nil)
				streamWait(t, "invitation reconcile", idle)
				check(false)
				return
			}
			logs := &memberWebhookRetryLog{}
			defer log.SetOutput(log.Writer())
			log.SetOutput(logs)
			defer logs.release()
			if step == "restart" {
				previous := &server{store: s.store}
				<-previous.backgroundWork().stop()
				for range 3 {
					previous.queueApplicationWebhookReconcile(workspace, true)
				}
				if count := strings.Count(logs.String(), errServerShutdown.Error()); count != 1 {
					t.Errorf("logged shutdown %d times, want once", count)
				}
			}
			var reads atomic.Int32
			hold := func() {
				release, err := s.store.HoldMetadataWorkForTesting(s.store.MetadataWorkLimitForTesting() - s.store.MetadataWorkUsedForTesting())
				if err != nil {
					t.Errorf("hold work room: %v", err)
					return
				}
				logs.held.Store(&release)
			}
			if step == "installations" {
				// Refuse the installation list's reservation on both attempts.
				b.ctx = store.WithSQLStatementObserver(b.ctx, func(query string) {
					if strings.Contains(query, "FROM application_installations WHERE workspace_key=?") && strings.Contains(query, "COUNT(*)") {
						reads.Add(1)
						hold()
					}
				})
			} else {
				hold()
			}
			switch step {
			case "restart":
				// This server received no member event. Its first sweep must recover.
				s.reconcileAllApplicationWebhooks(t.Context())
			case "team-audit":
				changes := []domain.TeamMemberChange{{TeamID: f.public, UserID: member.ID, Action: domain.TeamMemberAdded}}
				s.recordTeamMemberAudit(t.Context(), workspace, teamMemberAuditActor{}, "", changes, nil)
			default:
				s.queueApplicationWebhookReconcile(workspace, true)
			}
			streamWait(t, "webhook retry", idle)
			logs.release()
			if count := strings.Count(logs.String(), store.ErrMetadataWorkBudget.Error()); count != 1 {
				t.Errorf("logged the work refusal %d times, want once", count)
			}
			if step == "installations" {
				if reads.Load() != 2 {
					t.Errorf("installation reads = %d, want two", reads.Load())
				}
				check(true)
			} else {
				check(false)
			}
			// Even with the old hook, the send must stop before HTTP.
			delivery := domain.WebhookDelivery{WorkspaceKey: workspace, WebhookID: managedWebhookID(workspace, client), Kind: domain.WebhookDeliveryKindEvent, EventType: "Issue", PublicTeamIDs: []string{"tm-parent"}}
			var outcome store.WebhookDeliveryOutcome
			_, err := s.sendWebhookAttempt(t.Context(), delivery, time.Now(), func(_ context.Context, d domain.WebhookDelivery, result store.WebhookDeliveryOutcome) (domain.WebhookDelivery, error) {
				outcome = result
				return d, nil
			})
			if err != nil || !outcome.Canceled || !strings.Contains(outcome.Error, "no longer has access") {
				t.Errorf("send after role change: canceled=%t reason=%q err=%v", outcome.Canceled, outcome.Error, err)
			}
		})
	}
}

func TestPeriodicApplicationWebhookRetry(t *testing.T) {
	f := resourceAccessScaleFixture(t, scaleServerStore(t))
	key := f.data.Workspace.URLKey
	s := exportScheduler(t, f.repository, key)
	logs := &memberWebhookRetryLog{}
	defer log.SetOutput(log.Writer())
	log.SetOutput(logs)
	defer logs.release()
	refuse := func() {
		release, err := s.store.HoldMetadataWorkForTesting(s.store.MetadataWorkLimitForTesting() - s.store.MetadataWorkUsedForTesting())
		if err != nil {
			t.Fatal(err)
		}
		logs.held.Store(&release)
	}
	refuse()
	if err := s.processDueDeliveries(store.WithColdWork(t.Context(), "delivery-scheduler"), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "Application webhooks workspace="+key+": "+store.ErrMetadataWorkBudget.Error()) {
		t.Fatal("periodic pass did not report the refused index read")
	}
	if _, queued := s.webhookReconciles.Load(applicationReconcileKey{key, true}); queued {
		t.Fatal("periodic pass queued a second scan")
	}
	refuse()
	s.reconcileAllApplicationWebhooks(t.Context())
	if _, queued := s.webhookReconciles.Load(applicationReconcileKey{key, true}); !queued {
		t.Fatal("event pass lost its retry")
	}
}
