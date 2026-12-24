package store

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestMemberEventPoint(t *testing.T) {
	f := journalScaleDatabase(t)
	ws, wid := f.data.Workspace.URLKey, f.data.Workspace.ID
	team, actor := f.data.Teams[0], f.data.Viewer
	view := coldIncrementalReloadedView(t, f, ws)
	ctx, cancel := context.WithTimeout(ContextWithActor(WithColdWork(t.Context(), "team member audit"), actor), 12*time.Second)
	defer cancel()
	ctx = WithMetadataFields(WithAuditRequest(ctx, AuditRequest{UserID: actor.ID, ActorType: AuditActorAPIKey, ActorID: "key_38"}), "auditLog")
	view.SetWorkspaceCoordinator(scaleColdWriteCoordinator(func(context.Context, string, func() error) error {
		return errors.New("membership audit reached workspace coordinator")
	}))
	var live []domain.RealtimeEvent
	var hooks []domain.DomainEvent
	view.SetRealtimeSink(func(key string, e domain.RealtimeEvent) {
		if key != ws {
			t.Errorf("live workspace = %s", key)
		}
		live = append(live, e)
	})
	view.SetWebhookSink(func(key string, e domain.DomainEvent) {
		if key != ws {
			t.Errorf("webhook workspace = %s", key)
		}
		hooks = append(hooks, e)
	})
	// appendTeamMemberAudit shares one timestamp across the batch. Listing
	// orders by timestamp first, and then by the committed sequence.
	now := time.Now().UTC()
	entry := func(action string) domain.AuditLogEntry {
		return domain.AuditLogEntry{ID: idgen.New("audit_"), Actor: actor, Action: action, ResourceType: "team_member", ResourceID: actor.ID, Metadata: map[string]any{"teamId": team.ID}, CreatedAt: now}
	}
	pending := []domain.AuditLogEntry{entry("second"), entry("first")}
	defer view.db.SetMaxOpenConns(view.db.Stats().MaxOpenConnections)
	view.db.SetMaxOpenConns(1)
	record := func(id, aggregate string) (bool, error) {
		view.writeMu.Lock()
		defer view.writeMu.Unlock()
		return view.TryRecordTeamMemberAudit(ctx, ws, id, aggregate, pending)
	}
	if ok, err := record(wid, team.ID); !ok || err != nil {
		t.Fatalf("point event handled=%t err=%v team=%s", ok, err, team.ID)
	}
	if len(hooks) != 1 || len(live) != 1 || hooks[0].ID != live[0].ID || live[0].ActorID != actor.ID || live[0].AggregateID != team.ID || live[0].Type != "team_member.updated" {
		t.Fatalf("fanout live=%d hooks=%d", len(live), len(hooks))
	}
	var payload struct {
		AuditEntries int
		Entity       domain.Team
	}
	if err := json.Unmarshal(live[0].Payload, &payload); err != nil || payload.AuditEntries != 2 || payload.Entity.ID != team.ID || payload.Entity.Name != team.Name {
		t.Fatalf("wrong member event projection: %v %s", err, live[0].Payload)
	}
	if ok, err := record(wid, team.ID); !ok || err == nil {
		t.Fatalf("duplicate audit handled=%t err=%v", ok, err)
	}
	if ok, err := record("wrong-id", team.ID); !ok || !errors.Is(err, ErrResourceAccessChanged) {
		t.Fatalf("wrong workspace handled=%t err=%v", ok, err)
	}
	for _, aggregate := range []string{"team_resource_38", "legacy", "team_missing_38"} {
		if ok, err := record(wid, aggregate); ok || err != nil {
			t.Fatalf("unsupported %s handled=%t err=%v", aggregate, ok, err)
		}
	}
	var n int
	if err := view.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type=? AND aggregate_id=?", wid, "team_member.updated", team.ID).Scan(&n); err != nil || n != 1 || len(live) != 1 || len(hooks) != 1 {
		t.Fatalf("failed commit leaked event rows=%d live=%d hooks=%d err=%v", n, len(live), len(hooks), err)
	}
	entries, err := view.ListAuditEntries(ctx, wid, AuditQuery{})
	if err != nil || len(entries) < 2 || entries[0].ID != pending[0].ID || entries[1].ID != pending[1].ID || entries[0].Seq != entries[1].Seq+1 || entries[0].ActorID != "key_38" || entries[0].Hash == "" {
		t.Fatalf("audit ordering or chain changed count=%d err=%v", len(entries), err)
	}
	if report, err := view.VerifyAuditChain(ctx, wid); err != nil || !report.Valid || report.Entries != 2 {
		t.Fatalf("audit chain after rollback = %+v err=%v", report, err)
	}
}

func TestTeamMemberAuditRetriesRolledBackWrites(t *testing.T) {
	f := journalScaleDatabase(t)
	ws, team, actor := f.data.Workspace, f.data.Teams[0], f.data.Viewer
	view := coldIncrementalReloadedView(t, f, ws.URLKey)
	ctx := ContextWithActor(WithColdWork(t.Context(), "team member audit"), actor)
	ctx = WithMetadataFields(WithAuditRequest(ctx, AuditRequest{UserID: actor.ID}), "auditLog")
	var live, hooks int
	view.SetRealtimeSink(func(string, domain.RealtimeEvent) { live++ })
	view.SetWebhookSink(func(string, domain.DomainEvent) { hooks++ })
	record := func() (bool, error) {
		entry := domain.AuditLogEntry{ID: idgen.New("audit_"), Actor: actor, Action: "added", ResourceType: "team_member", ResourceID: actor.ID, CreatedAt: time.Now().UTC()}
		return view.TryRecordTeamMemberAudit(ctx, ws.URLKey, ws.ID, team.ID, []domain.AuditLogEntry{entry})
	}
	attempts := 0
	prior := view.db.commitHooks.Swap(&commitHooks{beforeCommit: func(tx *sqlTx) {
		if tx.audit == nil {
			return
		}
		attempts++
		switch attempts {
		case 1:
			tx.writeErr = &pgconn.PgError{Code: "40P01"}
		case 2:
			tx.writeErr = &mysql.MySQLError{Number: 1205}
		}
	}})
	defer view.db.commitHooks.Store(prior)
	if ok, err := record(); !ok || err != nil || attempts != 3 || live != 1 || hooks != 1 {
		t.Fatalf("handled=%v err=%v attempts=%d live=%d hooks=%d", ok, err, attempts, live, hooks)
	}
	attempts = 0
	view.db.commitHooks.Store(&commitHooks{commitAnswer: func(tx *sqlTx) error {
		if tx.audit == nil {
			return nil
		}
		attempts++
		return &mysql.MySQLError{Number: 1205}
	}})
	if ok, err := record(); !ok || !errors.Is(err, ErrCommitOutcomeUnknown) || attempts != 1 || live != 1 || hooks != 1 {
		t.Fatalf("commit reply: handled=%v err=%v attempts=%d live=%d hooks=%d", ok, err, attempts, live, hooks)
	}
	view.db.commitHooks.Store(prior)
	var events int
	if err := view.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='team_member.updated'", ws.ID).Scan(&events); err != nil || events != 2 {
		t.Fatalf("stored events=%d err=%v", events, err)
	}
	if report, err := view.VerifyAuditChain(ctx, ws.ID); err != nil || !report.Valid || report.Entries != 2 {
		t.Fatalf("audit chain=%+v err=%v", report, err)
	}
}
