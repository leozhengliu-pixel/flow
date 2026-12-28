package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func sessionPointFixture(t *testing.T, count int, duplicate bool) scaleFixture {
	t.Helper()
	return sessionPointFixtureWithConfig(t, journalScaleDatabaseConfig(t), count, duplicate)
}

func sessionPointFixtureWithConfig(t *testing.T, config DatabaseConfig, count int, duplicate bool) scaleFixture {
	t.Helper()
	f := openJournalScaleDatabase(t, config)
	at := time.Unix(500, 0).UTC()
	err := f.MutateWorkspace(WithColdWork(t.Context(), "reply fixture"), f.data.Workspace.URLKey, "test.seed", "", nil, func(d *domain.Bootstrap) error {
		d.Webhooks = []domain.Webhook{{ID: "hook", Enabled: true, URL: "https://example.test/"}}
		d.AgentActivities = []domain.AgentActivity{{ID: "prior", Body: "keep"}}
		for i := range count {
			id := fmt.Sprintf("agent_session_%03d", i)
			if duplicate && i == 1 {
				id = "agent_session_000"
			}
			d.AgentSessions = append(d.AgentSessions, domain.AgentSession{ID: id, SlugID: fmt.Sprintf("slug-%d", i), UserID: f.data.Viewer.ID, CreatedAt: at, UpdatedAt: at, Messages: []domain.AgentMessage{
				{ID: "keep", Role: "user", Content: "untouched", CreatedAt: at},
				{ID: "reply", Role: "assistant", Content: "old", Status: "streaming", CreatedAt: at, UpdatedAt: &at},
			}})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// singleJournalID is the journal identity of a transaction's only event.
// SQLite derives it from the event instead of storing a mapping.
func singleJournalID(s *SQLiteStore, event string) string {
	if s.dialect == "sqlite" {
		return "'rje:'||" + event
	}
	return "NULL"
}

func saveSessionPoint(ctx context.Context, f scaleFixture, view *SQLiteStore, ref, op string, edit func(*domain.Bootstrap) error) error {
	output := &ResourceRead{store: view}
	defer output.Close()
	ctx = output.metadataOutputContext(ContextWithActor(ctx, f.data.Viewer))
	event, message := "agent.message_updated", "reply"
	scope := AgentSessionLifecycleScope{ID: ref, FirstSession: true, OwnerID: &f.data.Viewer.ID, MatchSlug: true, ExcludeDeleted: true, MessageID: &message}
	switch op {
	case "read":
		scope.HeaderOnly, scope.PersistActor, event = true, true, "agent.session_read"
	case "complete", "sweep":
		event = "agent.message_completed"
		scope.AppendActivities = true
		if op == "sweep" {
			scope.FirstSession, scope.StreamingMessages, scope.MessageID = false, true, nil
		}
		ctx = WithMetadataFields(ctx, "agentSessions", "agentActivities")
	default:
		ctx = WithMetadataFields(ctx, "agentSessions")
	}
	return view.MutateAgentSessionLifecycle(ctx, f.data.Workspace.URLKey, event, ref, scope, edit)
}

func TestAgentSessionPointDifferential(t *testing.T) {
	prior := legacyMetadataPointPlansOff.Load()
	defer legacyMetadataPointPlansOff.Store(prior)
	for _, duplicate := range []bool{false, true} {
		var want []string
		for _, full := range []bool{true, false} {
			legacyMetadataPointPlansOff.Store(full)
			f := sessionPointFixture(t, 4, duplicate)
			ws := f.data.Workspace.URLKey
			view := coldIncrementalReloadedView(t, f, ws)
			var got []string
			// Compare payload bytes directly. The two workspaces have
			// independent owner IDs, transaction IDs and journal generations.
			view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) {
				got = append(got, e.Type, e.AggregateID, e.ActorID, string(e.Payload))
			})
			view.SetWebhookSink(func(_ string, e domain.DomainEvent) { got = append(got, string(e.PreviousValues), string(e.Snapshot)) })
			for i, step := range []struct{ op, ref string }{
				{"partial", "agent_session_003"}, {"partial", "agent_session_003"}, {"partial", "agent_session_003"},
				{"read", "agent_session_002"}, {"complete", "agent_session_003"}, {"sweep", "agent_session_000"},
			} {
				before := legacyMetadataPointPlans.Load()
				var statements atomic.Int64
				ctx := WithSQLStatementObserver(t.Context(), func(string) { statements.Add(1) })
				err := saveSessionPoint(ctx, f, view, step.ref, step.op, func(d *domain.Bootstrap) error {
					at := time.Unix(int64(600+i), 0).UTC()
					for j := range d.AgentSessions {
						s := &d.AgentSessions[j]
						if step.op == "read" {
							s.LastReadAt = &at
							continue
						}
						if len(s.Messages) != 1 || s.Messages[0].ID != "reply" {
							return fmt.Errorf("wrong message selection")
						}
						m := &s.Messages[0]
						m.Content, m.UpdatedAt = fmt.Sprintf("update %d", i), &at
						m.Parts = []domain.AgentMessagePart{{ID: "part", Type: "text", Text: m.Content}}
						if step.op == "partial" {
							m.WorkerCursor = &domain.AgentWorkerCursor{Run: "run", Attempt: 1, Seq: int64(i + 1)}
							continue
						}
						s.UpdatedAt, m.Status, m.WorkerCursor = at, "", nil
						m.Outcome = &domain.AgentReplyOutcome{Status: "completed"}
						if step.op == "sweep" {
							m.Outcome.Status = "interrupted"
						}
						d.AgentActivities = append(d.AgentActivities, domain.AgentActivity{ID: fmt.Sprintf("activity-%d-%d", i, j), SessionID: s.ID, Body: m.Content})
					}
					return nil
				})
				if err != nil {
					t.Fatal(step, err)
				}
				planned := legacyMetadataPointPlans.Load() - before
				if (!full && !duplicate && planned != 1) || (full || duplicate) && planned != 0 {
					t.Fatalf("%v full=%t duplicate=%t plans=%d", step, full, duplicate, planned)
				}
				got = append(got, fmt.Sprint(statements.Load()))
				tx := beginFenceTx(t, view)
				rows := noticeResultRows(t, tx, ws, `SELECT field,record_key,collection_order,data FROM workspace_metadata_records WHERE workspace_key=? AND field IN ('agentSessions','agentActivities') ORDER BY field,record_key`)
				for _, row := range rows {
					got = append(got, row...)
				}
				if duplicate {
					var root []byte
					if err := tx.QueryRowContext(t.Context(), "SELECT data FROM workspace_states WHERE workspace_key=?", ws).Scan(&root); err != nil {
						t.Fatal(err)
					}
					var inline map[string]json.RawMessage
					if err := json.Unmarshal(root, &inline); err != nil {
						t.Fatal(err)
					}
					got = append(got, string(inline["agentSessions"]))
				}
				generation, err := residentJournalGeneration(t.Context(), tx)
				if err != nil || generation == "" {
					tx.Rollback()
					t.Fatalf("journal generation missing: %v", err)
				}
				events := noticeResultRows(t, tx, f.data.Workspace.ID, `SELECT d.event_type,d.aggregate_id,d.payload,COALESCE(d.previous_values,''),j.id,j.payload FROM domain_events d LEFT JOIN record_journal_events l ON l.event_id=d.id AND l.workspace_id=d.workspace_id JOIN record_journal j ON j.id=COALESCE(l.journal_id,`+singleJournalID(view, "d.id")+`) AND j.workspace_id=d.workspace_id WHERE d.workspace_id=? AND d.event_type LIKE 'agent.%' ORDER BY d.created_at,d.id`)
				tx.Rollback()
				if len(events) != i+1 {
					t.Fatalf("%v events=%d", step, len(events))
				}
				for _, row := range events {
					got = append(got, row[:4]...)
					payload := strings.ReplaceAll(row[5], row[4], "<transaction>")
					got = append(got, strings.Replace(payload, `"authzEpoch":"`+generation+":", `"authzEpoch":"<generation>:`, 1))
				}
				installed := scaleColdTeamNative(t, view, ws)
				for _, field := range []any{installed.AgentSessions, installed.AgentActivities} {
					raw, err := json.Marshal(field)
					if err != nil {
						t.Fatal(err)
					}
					got = append(got, string(raw))
				}
			}
			for i := range got {
				got[i] = strings.ReplaceAll(got[i], f.data.Viewer.ID, "<owner>")
			}
			if full {
				want = got
			} else if !reflect.DeepEqual(want, got) {
				for i := range min(len(want), len(got)) {
					if want[i] != got[i] {
						t.Fatalf("duplicate=%t first difference at %d: %.200s vs %.200s", duplicate, i, want[i], got[i])
					}
				}
				t.Fatalf("result lengths %d vs %d", len(want), len(got))
			}
		}
	}
}

func TestAgentSessionPointTwoWriters(t *testing.T) {
	for _, same := range []bool{false, true} {
		f := sessionPointFixture(t, 3, false)
		ws := f.data.Workspace.URLKey
		a, b := coldIncrementalReloadedView(t, f, ws), coldIncrementalReloadedView(t, f, ws)
		other := "agent_session_002"
		if same {
			other = "agent_session_000"
		}
		stale := errors.New("reply changed")
		calls := 0
		err := saveSessionPoint(t.Context(), f, a, "agent_session_000", "partial", func(d *domain.Bootstrap) error {
			calls++
			if calls == 1 {
				err := saveSessionPoint(t.Context(), f, b, other, "partial", func(peer *domain.Bootstrap) error {
					peer.AgentSessions[0].Messages[0].Content = "peer"
					return nil
				})
				if err != nil {
					return err
				}
			}
			m := &d.AgentSessions[0].Messages[0]
			if m.Content != "old" {
				return stale
			}
			m.Content = "local"
			return nil
		})
		if same && !errors.Is(err, stale) || !same && err != nil {
			t.Fatalf("same=%t calls=%d err=%v", same, calls, err)
		}
		sessions := scaleColdTeamNative(t, coldIncrementalReloadedView(t, f, ws), ws).AgentSessions
		left, right := "local", "peer"
		if same {
			left, right = "peer", "old"
		}
		if sessions[0].Messages[1].Content != left || sessions[2].Messages[1].Content != right {
			t.Fatalf("wrong committed replies, same=%t", same)
		}
	}
}

func TestAgentSessionPointAfterDocumentSave(t *testing.T) {
	f := seedKeptIndexFixture(t, sessionPointFixture(t, 5, false))
	for i := range 3 {
		f.save(t, t.Context(), f.view, "ci-doc-2", false)
		start := legacyMetadataPointPlans.Load()
		err := saveSessionPoint(t.Context(), f.scaleFixture, f.view, "agent_session_004", "partial", func(d *domain.Bootstrap) error {
			d.AgentSessions[0].Messages[0].Content = fmt.Sprint(i)
			return nil
		})
		if err != nil || legacyMetadataPointPlans.Load() != start+1 {
			t.Fatalf("reply after document save %d: %v, point plans %d", i, err, legacyMetadataPointPlans.Load()-start)
		}
	}
}

func TestAgentSessionPointLayoutFallback(t *testing.T) {
	ctx := t.Context()
	f := sessionPointFixture(t, 3, false)
	ws := f.data.Workspace.URLKey
	view := coldIncrementalReloadedView(t, f, ws)
	source, err := view.retainMetadataLogicalSource(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	index, _, _ := metadataLogicalField("agentSessions")
	base := source.fields[index]
	if base.sessionLayout() == nil {
		t.Fatal("no verified session array")
	}
	d := scaleColdTeamNative(t, view, ws)
	for _, op := range []string{"order", "add", "remove", "duplicate", "missing"} {
		next := cloneBootstrap(d)
		sessions := next.AgentSessions
		switch op {
		case "order":
			sessions[0], sessions[1] = sessions[1], sessions[0]
		case "add":
			next.AgentSessions = append(sessions, domain.AgentSession{ID: "new"})
		case "remove":
			next.AgentSessions = sessions[1:]
		case "duplicate":
			sessions[0].ID = sessions[1].ID
		}
		target, err := captureMetadataLogicalSource(ctx, next, source.Stamp())
		if err != nil {
			t.Fatal(err)
		}
		if op != "missing" {
			target.checkSessionLayout(ctx, source.fenceState.Load())
		}
		field := &legacyMetadataWriteField{before: base, next: target.fields[index]}
		req := newLegacyMetadataPointRequest([]string{"agentSessions"})
		req.sessionID = sessions[0].ID
		write := context.WithValue(withLegacyMetadataPointFields(ctx, req), agentSessionLifecycleWriteKey{}, true)
		planned, err := (&legacyMetadataWritePlan{}).sessionPointHeaders(write, field)
		layout := field.next.sessionLayout()
		target.Release()
		if planned || err != nil || field.point != nil || layout != nil {
			t.Fatalf("%s: planned=%t err=%v", op, planned, err)
		}
	}
}
