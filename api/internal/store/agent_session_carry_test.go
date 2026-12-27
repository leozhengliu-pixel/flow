package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func createReplySession(ctx context.Context, f scaleFixture, view *SQLiteStore, id, slug string) error {
	return view.MutateAgentConversation(ContextWithActor(ctx, f.data.Viewer), f.data.Workspace.URLKey, f.data.Viewer.ID,
		id, "agent.session_created", nil, true, func(session *domain.AgentSession) (*domain.AgentActivity, error) {
			session.SlugID = slug
			session.Messages = []domain.AgentMessage{{ID: "reply", Role: "assistant", Content: "old", Status: "streaming"}}
			return nil, nil
		})
}

func writeReplySession(ctx context.Context, f scaleFixture, view *SQLiteStore, id, text string) error {
	return saveSessionPoint(ctx, f, view, id, "partial", func(d *domain.Bootstrap) error {
		if len(d.AgentSessions) != 1 || d.AgentSessions[0].ID != id || len(d.AgentSessions[0].Messages) != 1 {
			return fmt.Errorf("wrong reply for %s", id)
		}
		d.AgentSessions[0].Messages[0].Content = text
		return nil
	})
}

func installedReplyFrame(t *testing.T, view *SQLiteStore, ws string, visit func(metadataLogicalNode)) {
	t.Helper()
	source, err := view.retainMetadataLogicalSource(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Release()
	index, _, _ := metadataLogicalField(agentSessionField)
	visit(source.fields[index])
}

func TestAgentSessionReplyLayoutCarry(t *testing.T) {
	small := -1
	for _, total := range []int{1, 30, 3000} {
		n := total - 1
		t.Run(fmt.Sprint(total), func(t *testing.T) {
			f := sessionPointFixture(t, n, false)
			ws := f.data.Workspace.URLKey
			firstMessages := 0
			if total == 30 {
				firstMessages = n
				if err := f.MutateWorkspace(WithColdWork(t.Context(), "empty chats"), ws, "test.seed", "", nil, func(d *domain.Bootstrap) error {
					for i := range d.AgentSessions {
						d.AgentSessions[i].Messages = nil
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			a := coldIncrementalReloadedView(t, f, ws)
			var b *SQLiteStore
			if n > 0 {
				b = coldIncrementalReloadedView(t, f, ws)
			}
			const id = "agent_session_added"
			headers := 0
			ctx := context.WithValue(t.Context(), sessionHeaderObserverKey{}, func(item metadataLogicalNode) {
				headers++
				field, err := legacyMetadataRecordField(t.Context(), item, "ID")
				if err != nil {
					t.Fatal(err)
				}
				got, ok, err := metadataLogicalPlainString(t.Context(), field)
				if err != nil || !ok || got != id {
					t.Fatalf("unexpected header %q, %v", got, err)
				}
			})
			if err := createReplySession(ctx, f, a, id, "added"); err != nil {
				t.Fatal(err)
			}
			want := "old"
			check := func(view *SQLiteStore) {
				t.Helper()
				installedReplyFrame(t, view, ws, func(frame metadataLogicalNode) {
					layout := frame.sessionLayout()
					first := id
					if n > 0 {
						first = "agent_session_000"
					}
					if layout == nil || layout.first != first || layout.last != id || layout.count != n+1 || layout.firstMessages != firstMessages ||
						len(layout.ids) != n+1 || len(layout.slugs) != n+1 || layout.ids[id] != n || layout.slugs["added"] != n || layout.bytes != int64(n+1)*768 {
						t.Fatal("missing or incorrect append layout")
					}
					node, err := frame.sessionAt(t.Context(), n)
					if err != nil {
						t.Fatal(err)
					}
					v, err := node.Value(t.Context(), 1<<20)
					if err != nil {
						t.Fatal(err)
					}
					messages := v.Interface().(domain.AgentSession).Messages
					if len(messages) != 1 || messages[0].Content != want {
						t.Fatalf("installed reply differs from %q", want)
					}
					for i := range n {
						if layout.ids[fmt.Sprintf("agent_session_%03d", i)] != i || layout.slugs[fmt.Sprintf("slug-%d", i)] != i {
							t.Fatalf("moved chat %d", i)
						}
					}
				})
			}
			check(a)
			save := func(view *SQLiteStore, text string) {
				t.Helper()
				headers = 0
				before := legacyMetadataPointPlans.Load()
				if err := writeReplySession(ctx, f, view, id, text); err != nil || headers == 0 || legacyMetadataPointPlans.Load() != before+1 {
					t.Fatalf("%s headers=%d err=%v", text, headers, err)
				}
				want = text
				check(view)
			}
			if b == nil {
				b = coldIncrementalReloadedView(t, f, ws)
			} else {
				start := residentReloadIncrementals.Load()
				if err := b.ReloadWorkspace(WithPeerInstall(ctx), ws); err != nil || residentReloadIncrementals.Load() != start+1 {
					t.Fatalf("peer append %v", err)
				}
			}
			check(b)
			for i := range 2 {
				save(a, fmt.Sprintf("peer %d", i))
				headers = 0
				start := residentReloadIncrementals.Load()
				if err := b.ReloadWorkspace(WithPeerInstall(ctx), ws); err != nil || residentReloadIncrementals.Load() != start+1 {
					t.Fatalf("peer delta %v", err)
				}
				t.Logf("peer catch-up headers=%d", headers)
				if small < 0 {
					small = headers
				}
				if headers != small {
					t.Fatalf("peer headers=%d, want %d", headers, small)
				}
				check(b)
			}
			save(b, "after peer")
		})
	}
}

func TestAgentSessionReplyLayoutFallback(t *testing.T) {
	for _, mode := range []string{"order", "duplicate slug", "deleted", "removed", "append duplicate slug"} {
		t.Run(mode, func(t *testing.T) {
			f := sessionPointFixture(t, 8, false)
			ws := f.data.Workspace.URLKey
			b := coldIncrementalReloadedView(t, f, ws)
			if mode == "append duplicate slug" {
				if err := createReplySession(t.Context(), f, b, "agent_session_added", "slug-1"); err != nil {
					t.Fatal(err)
				}
			} else {
				session := scaleColdTeamNative(t, b, ws).AgentSessions[1]
				tx := beginFenceTx(t, b)
				switch mode {
				case "order":
					if _, err := tx.ExecContext(t.Context(), "UPDATE workspace_metadata_records SET collection_order=1000 WHERE workspace_key=? AND field='agentSessions' AND record_key=?", ws, session.ID); err != nil {
						t.Fatal(err)
					}
				case "removed":
					if _, err := tx.ExecContext(t.Context(), "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='agentSessions' AND record_key=?", ws, session.ID); err != nil {
						t.Fatal(err)
					}
				default:
					if mode == "deleted" {
						at := time.Unix(700, 0).UTC()
						session.DeletedAt = &at
					} else {
						session.SlugID = "slug-2"
					}
					journalScalePut(t, tx, ws, agentSessionField, session.ID, session)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				start := residentReloadIncrementals.Load()
				if err := b.ReloadWorkspace(WithPeerInstall(t.Context()), ws); err != nil || residentReloadIncrementals.Load() != start+1 {
					t.Fatalf("peer delta %v", err)
				}
			}
			installedReplyFrame(t, b, ws, func(frame metadataLogicalNode) {
				if frame.sessionLayout() != nil {
					t.Fatal("retained unverified layout")
				}
			})
			count := 0
			ctx := context.WithValue(t.Context(), sessionHeaderObserverKey{}, func(metadataLogicalNode) { count++ })
			before := legacyMetadataPointPlans.Load()
			if err := writeReplySession(ctx, f, b, "agent_session_007", "fallback"); err != nil || count < 7 || legacyMetadataPointPlans.Load() != before {
				t.Fatalf("complete plan headers=%d err=%v", count, err)
			}
		})
	}
}
