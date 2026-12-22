package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// A summary-only PATCH uses updatePortfolioProject's scoped selection, not
// UpdatePortfolioProject. A peer's unrelated edit must survive the commit
// without making this writer catch up the entire workspace.
func TestProjectScopedSummaryBehindPeer(t *testing.T) {
	peer, view, workspace := coldIncrementalFixture(t)
	const projectID, keyID = "ci-project-05", "ci-key-1"
	const event, peerName = "project.updated", "Peer renamed"
	if err := view.checkResidentMutationCopy(t.Context(), workspace); err != nil {
		t.Fatal("initial copy", err)
	}
	if err := peer.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), workspace, "api_key.updated", keyID, nil, func(data *domain.Bootstrap) error {
		for i := range data.APIKeys {
			if data.APIKeys[i].ID == keyID {
				data.APIKeys[i].Name = peerName
				return nil
			}
		}
		return errors.New("missing peer key")
	}); err != nil {
		t.Fatal(err)
	}
	if err := view.checkResidentMutationCopy(t.Context(), workspace); !errors.Is(err, errMutationCopyStale) {
		t.Fatalf("expected a behind replica, got %v", err)
	}

	var locks, rootLocks atomic.Int64
	view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(_ context.Context, _ string, apply func() error) error {
		locks.Add(1)
		return apply()
	}))
	var published []domain.RealtimeEvent
	view.SetRealtimeSink(func(ws string, e domain.RealtimeEvent) {
		if ws != workspace {
			t.Errorf("published to %q", ws)
		}
		published = append(published, e)
	})

	actor := peer.data.Viewer
	ctx, _ := WithInteractiveWrite(ContextWithActor(t.Context(), actor), time.Time{})
	ctx, plan := WithPostCommitPlan(ctx, event)
	ctx = WithScopedSelectionWrite(ctx)
	var trace WorkspaceReloadTrace
	ctx = WithWorkspaceReloadTrace(ctx, &trace)
	ctx = WithSQLStatementObserver(ctx, func(q string) {
		q = strings.ToUpper(q)
		if strings.Contains(q, "FROM WORKSPACE_STATES ") && strings.Contains(q, "FOR UPDATE") {
			rootLocks.Add(1)
		}
	})

	summary := "Scoped summary after peer edit"
	input := domain.ProjectMutationInput{Summary: &summary}
	scope := MetadataRecordScope{Write: []RecordKey{{Kind: "projects", ID: projectID}}}
	at := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	var callbacks, projects, users, keys int
	beforeFull, beforeDelta := residentReloadFulls.Load(), residentReloadIncrementals.Load()
	beforeDecodes := view.WorkspaceMetadataDecodes()
	err := view.MutateWorkspaceScoped(ctx, workspace, event, projectID, input, scope, func(data *domain.Bootstrap) error {
		plan.Reset()
		callbacks++
		projects, users, keys = len(data.Projects), len(data.Users), len(data.APIKeys)
		if data.Viewer.ID != actor.ID {
			return fmt.Errorf("wrong actor %q", data.Viewer.ID)
		}
		for i := range data.Projects {
			p := &data.Projects[i]
			if p.ID == projectID {
				p.Summary, p.UpdatedAt = *input.Summary, at
				return nil
			}
		}
		return errors.New("missing selected project")
	})
	if err != nil {
		t.Fatal(err)
	}
	full, delta := residentReloadFulls.Load()-beforeFull, residentReloadIncrementals.Load()-beforeDelta
	decodes := view.WorkspaceMetadataDecodes() - beforeDecodes

	// Read SQL directly. The local installed image can still be behind.
	read := func(field, id string, target any) {
		t.Helper()
		var raw []byte
		if err := peer.db.QueryRowContext(t.Context(), "SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field=? AND record_key=?", workspace, field, id).Scan(&raw); err != nil {
			t.Fatal(field, err)
		}
		if err := json.Unmarshal(raw, target); err != nil {
			t.Fatal(field, err)
		}
	}
	var stored domain.Project
	read("projects", projectID, &stored)
	if stored.ID != projectID || stored.Summary != summary || !stored.UpdatedAt.Equal(at) || stored.Description != "R&D <notes>" {
		t.Fatal("summary or timestamp not persisted, or unrelated description changed")
	}
	var key domain.APIKey
	read("apiKeys", keyID, &key)
	if key.ID != keyID || key.Name != peerName {
		t.Fatal("peer edit lost")
	}
	var events int
	if err := peer.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type=? AND aggregate_id=?", peer.data.Workspace.ID, event, projectID).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if callbacks != 1 || events != 1 || len(published) != 1 {
		t.Fatalf("callbacks=%d events=%d published=%d", callbacks, events, len(published))
	}
	if e := published[0]; e.Type != event || e.AggregateID != projectID || e.ActorID != actor.ID {
		t.Fatal("wrong project event or actor")
	}

	t.Logf("callbacks=%d events=%d published=%d selected projects=%d users=%d keys=%d locks=%d rootForUpdate=%d full=%d delta=%d workspaceDecodes=%d trace=%+v",
		callbacks, events, len(published), projects, users, keys, locks.Load(), rootLocks.Load(), full, delta, decodes, trace)
	if projects != 1 || users > 1 || keys != 0 || locks.Load() != 0 || rootLocks.Load() != 0 || full != 0 || delta != 0 ||
		decodes != 0 || trace.DeltaAttempts != 0 || trace.FullAttempts != 0 || trace.LockedReload != 0 {
		t.Fatal("scoped project summary exceeded the selected records, locked the workspace or reloaded it")
	}
}
