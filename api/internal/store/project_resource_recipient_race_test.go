package store

import (
	"bytes"
	"encoding/json"
	"testing"

	"flow/api/internal/domain"
)

// A receiver can change without changing the project, root or membership.
// Use an independent connection while the mutation is still being prepared.
func TestPointProjectResourceRecipientDuringCallback(t *testing.T) {
	for _, mode := range []string{"enable", "disable"} {
		t.Run(mode, func(t *testing.T) {
			f, _, workspace := coldIncrementalFixture(t)
			const id = "ci-project-05"
			webhook := domain.Webhook{ID: "recipient", URL: "https://example.test/hook", Enabled: mode == "disable"}
			if err := f.MutateWorkspace(WithColdWork(t.Context(), "recipient fixture"), workspace, "webhook.updated", webhook.ID, nil, func(data *domain.Bootstrap) error {
				data.Webhooks = []domain.Webhook{webhook}
				data.Loops = nil
				data.IntegrationConnections = nil
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			view := coldIncrementalReloadedView(t, f, workspace)
			before := documentPointStoredProject(t, f, id)
			var events []domain.DomainEvent
			view.SetWebhookSink(func(_ string, e domain.DomainEvent) { events = append(events, e) })
			callbacks := 0
			err := pointProjectAdd(ContextWithActor(t.Context(), f.data.Viewer), view, workspace, id, "local", func() error {
				callbacks++
				if callbacks != 1 {
					return nil
				}
				tx := beginFenceTx(t, f.SQLiteStore)
				defer tx.Rollback()
				webhook.Enabled = mode == "enable"
				journalScalePut(t, tx, workspace, "webhooks", webhook.ID, webhook)
				return tx.Commit()
			})
			if err != nil || len(events) != 1 || callbacks > 2 {
				t.Fatalf("err=%v callbacks=%d events=%d", err, callbacks, len(events))
			}
			var stored []byte
			if err := f.db.QueryRowContext(t.Context(), "SELECT previous_values FROM domain_events WHERE id=?", events[0].ID).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			var want []byte
			if webhook.Enabled {
				after := documentPointStoredProject(t, f, id)
				want = aggregatePreviousValues(domain.Bootstrap{Projects: []domain.Project{before}}, domain.Bootstrap{Projects: []domain.Project{after}}, id)
				if len(want) == 0 {
					t.Fatal("empty preimage fixture")
				}
			}
			if !bytes.Equal(stored, want) || !bytes.Equal(events[0].PreviousValues, want) {
				t.Fatalf("callbacks=%d previous bytes stored=%d sink=%d want=%d", callbacks, len(stored), len(events[0].PreviousValues), len(want))
			}
		})
	}
}

func TestPointProjectResourceStoredDefaults(t *testing.T) {
	f, _, workspace := coldIncrementalFixture(t)
	const id = "ci-project-05"
	project := documentPointStoredProject(t, f, id)
	project.Resources = []domain.ProjectResource{{ID: "initial", ProjectID: id, Type: "link"}}
	tx := beginFenceTx(t, f.SQLiteStore)
	defer tx.Rollback()
	journalScalePut(t, tx, workspace, "projects", id, project)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, workspace)
	var events []domain.RealtimeEvent
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { events = append(events, e) })
	if err := pointProjectAdd(ContextWithActor(t.Context(), f.data.Viewer), view, workspace, id, "added", nil); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatal("event count", len(events))
	}
	var out struct{ Entity domain.Project }
	if err := json.Unmarshal(events[0].Payload, &out); err != nil {
		t.Fatal(err)
	}
	requirePointResources(t, out.Entity, "initial", "added")
	if out.Entity.Resources[0].PinnedTeamIDs == nil || out.Entity.Resources[1].PinnedTeamIDs == nil {
		t.Error("old resource lost normalized pins in event")
	}
	stored := documentPointStoredProject(t, f, id)
	requirePointResources(t, stored, "initial", "added")
	if stored.Resources[0].PinnedTeamIDs == nil || stored.Resources[1].PinnedTeamIDs == nil {
		t.Error("old resource lost normalized pins in SQL")
	}
}
