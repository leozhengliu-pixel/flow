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
				layout := frame.sessionLayout()
				if layout == nil {
					t.Fatal("missing publication layout")
				}
				switch mode {
				case "order":
					if layout.ids["agent_session_001"] != 7 || layout.last != "agent_session_001" {
						t.Fatal("old order retained")
					}
				case "duplicate slug", "append duplicate slug":
					slug := "slug-2"
					if mode == "append duplicate slug" {
						slug = "slug-1"
					}
					if layout.slugs[slug] != -1 {
						t.Fatal("ambiguous slug indexed as unique")
					}
				case "deleted":
					if i, ok := layout.ids["agent_session_001"]; !ok || i != 1 {
						t.Fatal("deleted chat moved")
					}
				case "removed":
					if _, ok := layout.ids["agent_session_001"]; ok || layout.count != 7 {
						t.Fatal("removed chat retained")
					}
				}
			})
			if mode == "duplicate slug" || mode == "append duplicate slug" {
				ref := "slug-2"
				if mode == "append duplicate slug" {
					ref = "slug-1"
				}
				src, err := b.retainMetadataLogicalSource(t.Context(), ws)
				if err != nil {
					t.Fatal(err)
				}
				defer src.Release()
				in, err := b.loadAgentSessionLifecycleInputs(t.Context(), src, AgentSessionLifecycleScope{ID: ref, MatchSlug: true})
				if err != nil {
					t.Fatal(err)
				}
				defer in.Close()
				if len(in.ordinals) != 2 || in.ordinals[0] != 1 {
					t.Fatalf("duplicate matches %v", in.ordinals)
				}
			}
			// The same write without installed evidence must still plan all rows.
			forgetReplyLayout(t, b, ws)
			count := 0
			ctx := context.WithValue(t.Context(), sessionHeaderObserverKey{}, func(metadataLogicalNode) { count++ })
			before := legacyMetadataPointPlans.Load()
			if err := writeReplySession(ctx, f, b, "agent_session_007", "fallback"); err != nil || count < 7 || legacyMetadataPointPlans.Load() != before {
				t.Fatalf("complete plan headers=%d err=%v", count, err)
			}
		})
	}
}

func TestAgentSessionReplyPeerChanges(t *testing.T) {
	for _, mode := range []string{"first", "create and reply", "rename", "remove", "128 rows", "129 rows"} {
		t.Run(mode, func(t *testing.T) {
			n := 300
			if mode == "first" {
				n = 0
			}
			f := sessionPointFixture(t, n, false)
			ws := f.data.Workspace.URLKey
			a, b := coldIncrementalReloadedView(t, f, ws), coldIncrementalReloadedView(t, f, ws)
			ctx := t.Context()
			target := "agent_session_299"
			switch mode {
			case "first", "create and reply":
				if n > 0 {
					if err := writeReplySession(ctx, f, a, target, "peer"); err != nil {
						t.Fatal(err)
					}
				}
				target = "agent_session_added"
				if err := createReplySession(ctx, f, a, target, "new"); err != nil {
					t.Fatal(err)
				}
			case "rename":
				if err := a.MutateAgentConversation(ContextWithActor(ctx, f.data.Viewer), ws, f.data.Viewer.ID, target, "agent.session_updated", nil, false, func(session *domain.AgentSession) (*domain.AgentActivity, error) {
					session.SlugID = "renamed"
					return nil, nil
				}); err != nil {
					t.Fatal(err)
				}
				installedReplyFrame(t, a, ws, func(frame metadataLogicalNode) {
					if layout := frame.sessionLayout(); layout == nil || layout.slugs["renamed"] != n-1 {
						t.Fatal("local rename")
					}
				})
			default:
				sessions := scaleColdTeamNative(t, a, ws).AgentSessions
				tx := beginFenceTx(t, a)
				if mode == "remove" {
					if _, err := tx.ExecContext(ctx, "DELETE FROM workspace_metadata_records WHERE workspace_key=? AND field='agentSessions' AND record_key=?", ws, sessions[0].ID); err != nil {
						t.Fatal(err)
					}
				} else {
					count := 128
					if mode == "129 rows" {
						count++
					}
					for i, session := range sessions[:count] {
						session.SlugID = fmt.Sprintf("changed-%d", i)
						journalScalePut(t, tx, ws, agentSessionField, session.ID, session)
					}
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			headers := 0
			observe := context.WithValue(ctx, sessionHeaderObserverKey{}, func(node metadataLogicalNode) {
				headers++
				if mode != "first" && mode != "129 rows" {
					field, err := legacyMetadataRecordField(ctx, node, "ID")
					if err != nil {
						t.Fatal(err)
					}
					id, _, err := metadataLogicalPlainString(ctx, field)
					if err != nil {
						t.Fatal(err)
					}
					switch mode {
					case "128 rows":
						if id > "agent_session_127" {
							t.Fatalf("visited unchanged chat %q", id)
						}
					case "create and reply":
						if id != target && id != "agent_session_299" {
							t.Fatalf("visited unchanged chat %q", id)
						}
					case "rename":
						if id != target {
							t.Fatalf("visited unchanged chat %q", id)
						}
					case "remove":
						if id != "agent_session_000" {
							t.Fatalf("visited unchanged chat %q", id)
						}
					}
				}
			})
			if err := b.ReloadWorkspace(WithPeerInstall(observe), ws); err != nil {
				t.Fatal(err)
			}
			t.Logf("peer headers %d", headers)
			if mode == "129 rows" && headers < n {
				t.Fatal("expected one complete index build")
			}
			installedReplyFrame(t, b, ws, func(frame metadataLogicalNode) {
				layout := frame.sessionLayout()
				if layout == nil || layout.last != target || layout.ids[target] != layout.count-1 || layout.bytes != int64(layout.count)*768 {
					t.Fatal("missing peer layout")
				}
				switch mode {
				case "first", "create and reply":
					if layout.count != n+1 || layout.slugs["new"] != n {
						t.Fatal("append position")
					}
				case "rename":
					if _, old := layout.slugs["slug-299"]; old || layout.slugs["renamed"] != n-1 {
						t.Fatal("rename")
					}
				case "remove":
					if _, old := layout.ids["agent_session_000"]; old || layout.count != n-1 || layout.first != "agent_session_001" || layout.slugs["slug-1"] != 0 {
						t.Fatal("removal")
					}
				default:
					if layout.slugs["changed-127"] != 127 {
						t.Fatal("batch")
					}
				}
			})
			seen := map[string]bool{}
			save := context.WithValue(ctx, sessionHeaderObserverKey{}, func(node metadataLogicalNode) {
				field, err := legacyMetadataRecordField(ctx, node, "ID")
				if err != nil {
					t.Fatal(err)
				}
				id, ok, err := metadataLogicalPlainString(ctx, field)
				if !ok || err != nil {
					t.Fatal("header", err)
				}
				seen[id] = true
			})
			start := legacyMetadataPointPlans.Load()
			if err := writeReplySession(save, f, b, target, "after peer"); err != nil || legacyMetadataPointPlans.Load() != start+1 || len(seen) != 1 || !seen[target] {
				t.Fatalf("reply headers %v, err=%v", seen, err)
			}
		})
	}
}
