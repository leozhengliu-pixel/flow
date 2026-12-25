package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func pointProjectCreate(ctx context.Context, view *SQLiteStore, workspace, id string, before func(float64) error) error {
	return view.CreateProjectRecord(ctx, workspace, domain.ProjectMutationInput{}, func(data *domain.Bootstrap, position *float64) (string, error) {
		if position == nil {
			return "", ErrBoundedMetadataCoverage
		}
		if before != nil {
			if err := before(*position); err != nil {
				return "", err
			}
		}
		now := time.Now().UTC()
		data.Projects = []domain.Project{{ID: id, Name: id, Position: *position, CreatedAt: now, UpdatedAt: now}}
		return id, nil
	})
}

func TestPointProjectCreateInsertionRace(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	peer := coldIncrementalReloadedView(t, f, workspace)
	var trace WorkspaceReloadTrace
	ctx := WithWorkspaceReloadTrace(ContextWithActor(t.Context(), f.data.Viewer), &trace)
	var events []domain.RealtimeEvent
	var hooks []domain.DomainEvent
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { events = append(events, e) })
	view.SetWebhookSink(func(_ string, e domain.DomainEvent) { hooks = append(hooks, e) })
	const local, other = "created-local", "created-peer"
	var positions []float64
	err := pointProjectCreate(ctx, view, workspace, local, func(pos float64) error {
		positions = append(positions, pos)
		if len(positions) == 1 {
			return pointProjectCreate(ctx, peer, workspace, other, nil)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(positions) != 2 || positions[1] != positions[0]+1 || len(events) != 1 || events[0].AggregateID != local || len(hooks) != 1 || hooks[0].AggregateID != local {
		t.Fatalf("positions=%v events=%d hooks=%d", positions, len(events), len(hooks))
	}
	for _, id := range []string{local, other} {
		want := positions[1]
		if id == other {
			want = positions[0]
		}
		if got := documentPointStoredProject(t, f, id); got.Position != want {
			t.Fatalf("%s position=%g want=%g", id, got.Position, want)
		}
		var count int
		if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='project.created' AND aggregate_id=?`, f.data.Workspace.ID, id).Scan(&count); err != nil || count != 1 {
			t.Fatalf("%s events=%d err=%v", id, count, err)
		}
	}
	var first, second int
	if err := f.db.QueryRowContext(ctx, `SELECT MIN(collection_order),MAX(collection_order) FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key IN (?,?)`, workspace, local, other).Scan(&first, &second); err != nil || second-first != 1 {
		t.Fatalf("orders=%d,%d err=%v", first, second, err)
	}
	if err := pointProjectCreate(ctx, view, workspace, "created-next", func(pos float64) error {
		if pos != positions[1]+1 {
			t.Fatalf("follow-up position=%g after %v", pos, positions)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if trace.DeltaAttempts != 0 || trace.FullAttempts != 0 {
		t.Fatalf("workspace reload: %+v", trace)
	}
}

// Only a request without a credential may leave the team to the callback. With
// one, the fence has authorized no team, so choosing one later is refused.
func TestPointProjectCreateDefaultTeam(t *testing.T) {
	f, _, workspace := coldIncrementalFixture(t)
	team := f.data.Teams[0].ID
	key := domain.APIKey{ID: "default-team-key", CreatorID: f.data.Viewer.ID, Actor: "user", SecretHash: "test-hash", Scopes: []string{"write"}}
	tx := beginFenceTx(t, f.SQLiteStore)
	journalScalePut(t, tx, workspace, "apiKeys", key.ID, key)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, workspace)
	_, token, err := f.createSession(t.Context(), f.data.Viewer)
	if err != nil {
		t.Fatal(err)
	}
	var events int
	view.SetRealtimeSink(func(_ string, _ domain.RealtimeEvent) { events++ })
	bare := ContextWithActor(t.Context(), f.data.Viewer)
	for _, test := range []struct {
		name string
		ctx  context.Context
		want error
	}{
		{"none", bare, nil},
		{"session", WithProjectResourceSession(bare, token, allowProjectFixtureMethod), ErrBoundedMetadataCoverage},
		{"key", WithProjectResourceCredential(bare, key, func(*domain.Bootstrap, string, []string) bool { return true }), ErrBoundedMetadataCoverage},
	} {
		t.Run(test.name, func(t *testing.T) {
			events = 0
			id := "default-team-" + test.name
			err := view.CreateProjectRecord(test.ctx, workspace, domain.ProjectMutationInput{}, func(data *domain.Bootstrap, position *float64) (string, error) {
				if position == nil {
					return "", ErrBoundedMetadataCoverage
				}
				now := time.Now().UTC()
				data.Projects = []domain.Project{{ID: id, Name: id, TeamIDs: []string{team}, Position: *position, CreatedAt: now, UpdatedAt: now}}
				return id, nil
			})
			if !errors.Is(err, test.want) {
				t.Fatalf("create = %v, want %v", err, test.want)
			}
			var stored int
			if err := f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?`, workspace, id).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if test.want != nil {
				if stored != 0 || events != 0 {
					t.Fatalf("refused create stored %d rows and sent %d events", stored, events)
				}
				return
			}
			if got := documentPointStoredProject(t, f, id); stored != 1 || events != 1 || !slices.Equal(got.TeamIDs, []string{team}) {
				t.Fatalf("rows=%d events=%d teams=%v", stored, events, got.TeamIDs)
			}
		})
	}
}

func TestPointProjectCreateRejectsOccupiedKey(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	peer := coldIncrementalReloadedView(t, f, workspace)
	ctx := ContextWithActor(t.Context(), f.data.Viewer)
	var callbacks, events int
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { events++ })
	const id = "occupied-project"
	err := pointProjectCreate(ctx, view, workspace, id, func(float64) error {
		callbacks++
		if callbacks == 1 {
			return pointProjectCreate(ctx, peer, workspace, id, nil)
		}
		return nil
	})
	if !errors.Is(err, ErrConcurrentWrite) || events != 0 {
		t.Fatalf("err=%v events=%d", err, events)
	}
	var count int
	if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM domain_events WHERE workspace_id=? AND event_type='project.created' AND aggregate_id=?`, f.data.Workspace.ID, id).Scan(&count); err != nil || count != 1 {
		t.Fatalf("events=%d err=%v", count, err)
	}
}

func TestPointProjectCreateUnrelatedDuringCallback(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	ctx := ContextWithActor(t.Context(), f.data.Viewer)
	var callbacks, events int
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { events++ })
	delta, full := residentReloadIncrementals.Load(), residentReloadFulls.Load()
	err := pointProjectCreate(ctx, view, workspace, "created-local", func(float64) error {
		callbacks++
		if callbacks != 1 {
			return nil
		}
		return f.MutateWorkspace(WithColdWork(t.Context(), "unrelated saved view"), workspace, "saved_view.updated", "", nil, func(data *domain.Bootstrap) error {
			data.SavedViews[0].Name = "peer"
			return nil
		})
	})
	if err != nil || callbacks != 1 || events != 1 || delta != residentReloadIncrementals.Load() || full != residentReloadFulls.Load() {
		t.Fatalf("callbacks=%d events=%d err=%v delta=%d full=%d", callbacks, events, err, residentReloadIncrementals.Load()-delta, residentReloadFulls.Load()-full)
	}
	final, err := readMetadataStamp(ctx, f.db, workspace)
	if err != nil || view.residentPeerSourceCurrent(workspace, final) {
		t.Fatalf("partial installation certified as current: %v", err)
	}
}

func TestPointProjectCreatePeerRankChanges(t *testing.T) {
	for _, mode := range []string{"resource", "position", "pruned", "missing-sequence"} {
		t.Run(mode, func(t *testing.T) {
			f, view, workspace := coldIncrementalFixture(t)
			peer := coldIncrementalReloadedView(t, f, workspace)
			const id = "ci-project-05"
			var trace WorkspaceReloadTrace
			ctx := WithWorkspaceReloadTrace(ContextWithActor(t.Context(), f.data.Viewer), &trace)
			var callbacks, events int
			view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { events++ })
			var initial float64
			err := pointProjectCreate(ctx, view, workspace, "created-local", func(position float64) error {
				callbacks++
				if callbacks > 1 {
					if mode == "position" && position != initial+3.25 {
						t.Fatalf("position=%g initial=%g", position, initial)
					}
					return nil
				}
				initial = position
				if mode == "position" {
					p := documentPointStoredProject(t, f, id)
					p.Position = position + 2.25
					tx := beginFenceTx(t, f.SQLiteStore)
					journalScalePut(t, tx, workspace, "projects", id, p)
					return tx.Commit()
				}
				if err := pointProjectAdd(ctx, peer, workspace, id, "peer-resource", nil); err != nil {
					return err
				}
				if mode == "resource" {
					return nil
				}
				workspaceID := f.data.Workspace.ID
				if mode == "pruned" {
					_, err := f.db.ExecContext(ctx, `UPDATE workspace_record_journal_heads SET pruned=head WHERE workspace_id=?`, workspaceID)
					return err
				}
				_, err := f.db.ExecContext(ctx, `UPDATE record_journal SET seq=NULL WHERE workspace_id=? AND seq=(SELECT head FROM workspace_record_journal_heads WHERE workspace_id=?)`, workspaceID, workspaceID)
				return err
			})
			want := 2
			if mode == "resource" {
				want = 1
			}
			if err != nil || callbacks != want || events != 1 || trace.DeltaAttempts != 0 || trace.FullAttempts != 0 {
				t.Fatalf("callbacks=%d want=%d events=%d trace=%+v err=%v", callbacks, want, events, trace, err)
			}
			if mode != "position" {
				requirePointResources(t, documentPointStoredProject(t, f, id), "peer-resource")
			}
		})
	}
}

func TestPointProjectCreateJournalWindow(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	const own = "new-project"
	peer := RecordKey{"projects", "peer"}
	for _, tc := range []struct {
		name                string
		start, head, pruned int64
		seqs                []int64 // zero represents a pending row
		padding             int
		want                []RecordKey
		retry               bool
	}{
		{name: "first-pending", seqs: []int64{0}},
		{name: "mixed", start: 2, head: 4, pruned: 2, seqs: []int64{0, 4, 0, 3}, want: []RecordKey{peer}},
		{name: "pending-peer", start: 2, head: 3, seqs: []int64{3, 0}, want: []RecordKey{peer}},
		{name: "missing-head", start: 1, seqs: []int64{0}, retry: true},
		{name: "head-regressed", start: 2, head: 1, seqs: []int64{0}, retry: true},
		{name: "pruned", start: 1, head: 2, pruned: 2, seqs: []int64{2}, retry: true},
		{name: "gap", start: 1, head: 4, seqs: []int64{2, 4, 0}, retry: true},
		{name: "tail-missing", start: 1, head: 3, seqs: []int64{2, 0}, retry: true},
		{name: "missing-own", start: 2, head: 2, seqs: []int64{2}, retry: true},
		{name: "at-limit", seqs: make([]int64, 16), want: []RecordKey{peer}},
		{name: "pending-overflow", seqs: make([]int64, 17), retry: true},
		{name: "mixed-overflow", head: 1, seqs: append([]int64{1}, make([]int64, 16)...), retry: true},
		{name: "large-pending", seqs: []int64{0}, padding: recordJournalMaxBytes, retry: true},
		{name: "large-numbered", head: 1, seqs: []int64{1}, padding: recordJournalMaxBytes, retry: true},
		{name: "combined-bytes", head: 1, seqs: []int64{1, 0}, padding: recordJournalMaxBytes / 2, retry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := beginFenceTx(t, f.SQLiteStore)
			ws := idgen.New("ws")
			if tc.head != 0 {
				if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_record_journal_heads(workspace_id,head,pruned) VALUES(?,?,?)`, ws, tc.head, tc.pruned); err != nil {
					t.Fatal(err)
				}
			}
			for i, seq := range tc.seqs {
				key := peer
				if i == 0 {
					key.ID = own
				}
				change := CommittedChange{TxID: idgen.New("rj"), Records: []RecordDelta{{Key: key, Version: strings.Repeat("1", tc.padding)}}}
				raw, err := json.Marshal(change)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO record_journal(id,workspace_id,seq,authz_epoch,payload,created_at) VALUES(?,?,NULLIF(?,0),?,?,?)`,
					change.TxID, ws, seq, "0", raw, formatStoredTime(time.Now())); err != nil {
					t.Fatal(err)
				}
			}
			var statement string
			var args []any
			observe := WithSQLStatementArgsObserverForTesting(ctx, func(query string, values []any) {
				if statement != "" {
					t.Fatal("head and changes must share a single statement snapshot")
				}
				statement, args = query, slices.Clone(values)
			})
			order := projectCreateOrder{head: tc.start}
			keys, err := order.changed(observe, &smallRecordAttempt{tx: tx, base: copyStamp{workspaceID: ws}}, own)
			if tc.retry {
				if !errors.Is(err, ErrConcurrentWrite) {
					t.Fatalf("expected retry, got keys=%v err=%v", keys, err)
				}
				return
			}
			if err != nil || !slices.Equal(keys, tc.want) {
				t.Fatalf("keys=%v want=%v err=%v", keys, tc.want, err)
			}
			if tx.dialect == "sqlite" && tc.name == "mixed" {
				requireProjectCreateJournalSeeks(t, tx, statement, args)
			}
		})
	}
}

func requireProjectCreateJournalSeeks(t *testing.T, tx *sqlTx, statement string, args []any) {
	t.Helper()
	rows, err := tx.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+statement, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan += detail + "\n"
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	const index = "record_journal_workspace_idx (workspace_id=? AND seq"
	if strings.Contains(plan, "MULTI-INDEX OR") || !strings.Contains(plan, index+">?)") || !strings.Contains(plan, index+"=?)") {
		t.Fatalf("expected journal seeks for numbered and pending changes, got\n%s", plan)
	}
}

func TestPointProjectCreateFirstStatus(t *testing.T) {
	_, view, _ := coldIncrementalFixture(t)
	ctx := t.Context()
	first := domain.ProjectStatus{ID: "first", Name: "Initial"}
	data := domain.Bootstrap{Projects: []domain.Project{{ID: "first-project", Status: first}, {ID: "second-project", Status: domain.ProjectStatus{ID: "second"}}}}
	source, err := captureMetadataLogicalSource(ctx, data, copyStamp{})
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	index, err := buildDocumentProjectIndex(ctx, source, nil, nil, false)
	if err != nil || index == nil {
		t.Fatalf("index: %v", err)
	}
	owner := &ResourceRead{store: view}
	defer owner.Close()
	a := &smallRecordAttempt{owner: owner}
	var result domain.Bootstrap
	if err := a.projectCreateFirstStatus(ctx, index, &result); err != nil || len(result.ProjectStatuses) != 1 || result.ProjectStatuses[0].ID != first.ID {
		t.Fatalf("fallback status=%+v err=%v", result.ProjectStatuses, err)
	}
}

func TestPointProjectCreateSessionRevoked(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	_, token, err := f.createSession(t.Context(), f.data.Viewer)
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithProjectResourceSession(ContextWithActor(t.Context(), f.data.Viewer), token, allowProjectFixtureMethod)
	var callbacks, events int
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { events++ })
	err = pointProjectCreate(ctx, view, workspace, "created-local", func(float64) error {
		callbacks++
		if callbacks != 1 {
			t.Fatal("ran callback after revocation")
		}
		tx := beginFenceTx(t, f.SQLiteStore)
		journalScalePut(t, tx, workspace, "workspaceSettings", "requireTwoFactor", true)
		return tx.Commit()
	})
	if !errors.Is(err, ErrAuthForbidden) || callbacks != 1 || events != 0 {
		t.Fatalf("callbacks=%d events=%d err=%v", callbacks, events, err)
	}
}

func TestPointProjectCreateApplicationHome(t *testing.T) {
	ctx, _, view, workspace, revoke := pointProjectApplicationFixture(t)
	if err := pointProjectCreate(ctx, view, workspace, "allowed-project", nil); err != nil {
		t.Fatal(err)
	}
	var callbacks, events int
	view.SetRealtimeSink(func(_ string, _ domain.RealtimeEvent) { events++ })
	err := pointProjectCreate(ctx, view, workspace, "cancelled-project", func(float64) error {
		callbacks++
		if callbacks != 1 {
			t.Fatal("unexpected second callback")
		}
		return revoke()
	})
	if !errors.Is(err, ErrAuthForbidden) || callbacks != 1 || events != 0 {
		t.Fatalf("callbacks=%d events=%d err=%v", callbacks, events, err)
	}
	var count int
	if err := view.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?", workspace, "cancelled-project").Scan(&count); err != nil || count != 0 {
		t.Fatalf("unexpected project rows=%d err=%v", count, err)
	}
}

// A project that an application creates for a person names the application.
func TestPointProjectCreateApplicationAttribution(t *testing.T) {
	ctx, f, view, workspace, _ := pointProjectApplicationFixture(t)
	actor := f.data.Viewer
	actor.Via = &domain.ActorBot{ID: "fixture-client", Type: domain.ActorBotTypeOAuthApplication, Name: "Project fixture"}
	ctx = ContextWithActor(ctx, actor)
	calls := 0
	err := view.CreateProjectRecord(ctx, workspace, domain.ProjectMutationInput{}, func(data *domain.Bootstrap, position *float64) (string, error) {
		calls++
		if position == nil {
			return "", ErrBoundedMetadataCoverage
		}
		if data.Viewer.ID != actor.ID || !reflect.DeepEqual(data.Viewer.Via, actor.Via) || data.Viewer.Via == actor.Via {
			t.Errorf("callback viewer %q acts via %+v", data.Viewer.ID, data.Viewer.Via)
		}
		now := time.Now().UTC()
		data.Projects = []domain.Project{{ID: "attributed-project", Name: "attributed-project", Position: *position, CreatedAt: now, UpdatedAt: now}}
		return "attributed-project", nil
	})
	if err != nil || calls != 1 {
		t.Fatalf("callbacks=%d err=%v", calls, err)
	}
}

func TestFirstProjectLocksRootBeforeVersion(t *testing.T) {
	f := journalScaleDatabase(t)
	if f.dialect == "sqlite" {
		t.Skip("one writer")
	}
	ws := f.data.Workspace.URLKey
	ctx := ContextWithActor(t.Context(), f.data.Viewer)
	var raw []byte
	if err := f.db.QueryRowContext(ctx, "SELECT data FROM workspace_states WHERE workspace_key=?", ws).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var root map[string]json.RawMessage
	var shapes map[string]string
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(root[metadataCollectionsKey], &shapes); err != nil {
		t.Fatal(err)
	}
	delete(shapes, "projects")
	root[metadataCollectionsKey], _ = json.Marshal(shapes)
	root["projects"] = json.RawMessage("[]")
	raw, err := json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.db.ExecContext(ctx, "UPDATE workspace_states SET data=? WHERE workspace_key=?", raw, ws); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, ws)
	requireLockOrder(t, f, rowLock{"SELECT workspace_id FROM workspace_states WHERE workspace_key=?", []any{ws}},
		rowLock{"SELECT version FROM record_versions WHERE workspace_key=? AND field='@core' AND record_key='root'", []any{ws}},
		func() error { return pointProjectCreate(ctx, view, ws, "first-project", nil) })
}

func TestPointProjectCreateWithoutIndex(t *testing.T) {
	f, view, workspace := coldIncrementalFixture(t)
	ctx := WithColdWork(ContextWithActor(t.Context(), f.data.Viewer), "project creation")
	const id = "project-without-index"
	source, err := view.retainMetadataLogicalSource(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	var reserved int64
	defer func() { documentProjectIndexBytes.Add(-reserved) }()
	prepared, legacy := false, false
	err = view.CreateProjectRecord(ctx, workspace, domain.ProjectMutationInput{}, func(data *domain.Bootstrap, position *float64) (string, error) {
		project := domain.Project{ID: id, Name: id}
		if position != nil {
			// The position was computed before the index was evicted.
			prepared = true
			project.Position = *position
			field, _, _ := metadataLogicalField("projects")
			frame := source.fields[field]
			frame.source.pendingMu.Lock()
			frame.source.dropFrameMemo(frame.offset, frame.offset+frame.size)
			frame.source.pendingMu.Unlock()
			reserved = documentProjectIndexLimit - documentProjectIndexBytes.Load()
			documentProjectIndexBytes.Add(reserved)
		} else {
			legacy = true
		}
		data.Projects = append([]domain.Project{project}, data.Projects...)
		return id, nil
	})
	if err != nil || !prepared || !legacy {
		t.Fatalf("prepared=%t legacy=%t err=%v", prepared, legacy, err)
	}
	if got := documentPointStoredProject(t, f, id); got.Name != id {
		t.Fatal("missing project")
	}
}
