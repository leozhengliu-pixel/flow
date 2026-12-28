package store

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Count actual struct header traversals, including planner and event reads.
// Reading an array's child offsets does not inspect any session fields.
func TestAgentSessionReplyHeaders(t *testing.T) {
	for _, ref := range []string{"agent_session_000", "agent_session_079", "plain-last"} {
		t.Run(ref, func(t *testing.T) {
			f := sessionPointFixture(t, 80, false)
			ws := f.data.Workspace.URLKey
			if ref == "plain-last" {
				if err := f.MutateWorkspace(WithColdWork(t.Context(), "reply order"), ws, "test.seed", "", nil, func(d *domain.Bootstrap) error {
					for i := range d.AgentSessions[:79] {
						d.AgentSessions[i].Messages = nil
					}
					d.AgentSessions[79].ID = ref
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			view := coldIncrementalReloadedView(t, f, ws)
			if ref == "agent_session_079" {
				session := scaleColdTeamNative(t, view, ws).AgentSessions[79]
				session.Title = "peer"
				tx := beginFenceTx(t, view)
				defer tx.Rollback()
				journalScalePut(t, tx, ws, agentSessionField, ref, session)
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				before := residentReloadIncrementals.Load()
				if err := view.ReloadWorkspace(t.Context(), ws); err != nil || residentReloadIncrementals.Load() != before+1 {
					t.Fatalf("incremental install: %v", err)
				}
			}
			check := func(label string, wantOther bool) {
				t.Helper()
				target, other := 0, 0
				ctx := context.WithValue(t.Context(), sessionHeaderObserverKey{}, func(n metadataLogicalNode) {
					field, err := legacyMetadataRecordField(t.Context(), n, "ID")
					if err != nil {
						t.Fatal(err)
					}
					id, ok, err := metadataLogicalPlainString(t.Context(), field)
					if err != nil || !ok {
						t.Fatal("session ID", err)
					}
					if id == ref {
						target++
					} else {
						other++
					}
				})
				start := legacyMetadataPointPlans.Load()
				err := saveSessionPoint(ctx, f, view, ref, "partial", func(d *domain.Bootstrap) error {
					if len(d.AgentSessions) != 1 || d.AgentSessions[0].ID != ref {
						return fmt.Errorf("wrong session")
					}
					d.AgentSessions[0].Messages[0].Content = label
					return nil
				})
				if err != nil || target == 0 || (other != 0) != wantOther || !wantOther && legacyMetadataPointPlans.Load() != start+1 {
					t.Fatalf("%s target=%d other=%d plans=%d err=%v", label, target, other, legacyMetadataPointPlans.Load()-start, err)
				}
			}
			check("one", false)
			check("two", false)
			check("three", false)
			ctx := WithMetadataFields(ContextWithActor(t.Context(), f.data.Viewer), "agentSessions")
			if err := view.MutateAgentConversation(ctx, ws, f.data.Viewer.ID, ref, "agent.message_updated", nil, false, func(s *domain.AgentSession) (*domain.AgentActivity, error) {
				s.Messages[1].Content = "another save"
				return nil, nil
			}); err != nil {
				t.Fatal(err)
			}
			check("after conversation edit", false)
			if ref == "agent_session_000" {
				previous := legacyMetadataPointRefusedForTesting.Swap(true)
				defer legacyMetadataPointRefusedForTesting.Store(previous)
				start := legacyMetadataPointPlans.Load()
				check("refused", true)
				if legacyMetadataPointPlans.Load() != start+1 {
					t.Fatal("expected one point attempt before the full retry")
				}
				return
			}
			old := legacyMetadataPointPlansOff.Swap(true)
			defer legacyMetadataPointPlansOff.Store(old)
			check("full", true)
		})
	}
}

func TestAgentSessionReplyLookup(t *testing.T) {
	typ := reflect.TypeFor[domain.AgentSession]()
	fields := aggregateSearchPlanFor(typ, map[reflect.Type]bool{}).fields
	if len(fields) != 1 || typ.Field(fields[0]).Name != "Messages" {
		t.Fatal("review nested aggregate precedence for new session fields")
	}
	f := sessionPointFixture(t, 5, false)
	ws, owner := f.data.Workspace.URLKey, f.data.Viewer.ID
	at := time.Unix(99, 0).UTC()
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "session references"), ws, "test.seed", "", nil, func(d *domain.Bootstrap) error {
		d.AgentSessions[0].SlugID = "agent_session_004"
		d.AgentSessions[0].UserID = "other"
		d.AgentSessions[1].SlugID = "agent_session_004"
		d.AgentSessions[1].DeletedAt = &at
		d.AgentSessions[2].SlugID = "agent_session_004"
		d.AgentSessions[0].Messages[0].ID = "plain"
		d.AgentSessions[3].ID = "plain"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view := coldIncrementalReloadedView(t, f, ws)
	src, err := view.retainMetadataLogicalSource(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Release()
	index, _, _ := metadataLogicalField(agentSessionField)
	frame := src.fields[index]
	layout := frame.sessionLayout()
	if layout == nil || len(layout.ids) != 5 || layout.slugs["agent_session_004"] != -1 || layout.firstMessages != 0 {
		t.Fatal("unexpected installed session index")
	}
	// A frame that fits only the order proof still has a complete scan.
	native := scaleColdTeamNative(t, view, ws)
	for _, limited := range []bool{true, false} {
		candidate, err := captureMetadataLogicalSource(t.Context(), native, src.Stamp())
		if err != nil {
			t.Fatal(err)
		}
		before := directoryIndexBytes.Load()
		func() {
			defer candidate.Release()
			if limited {
				fill := directoryIndexLimit - before - 1024
				if fill <= 0 || !reserveMetadataLogicalBytes(&directoryIndexBytes, fill, directoryIndexLimit) {
					t.Fatal("reserve directory space")
				}
				defer directoryIndexBytes.Add(-fill)
			}
			candidate.checkSessionLayout(t.Context(), src.fenceState.Load())
			got := candidate.fields[index].sessionLayout()
			if got == nil || (got.ids == nil) != limited || got.count != 5 || !limited && directoryIndexBytes.Load() < before+got.bytes {
				t.Fatalf("index accounting, limited=%t", limited)
			}
			in, err := view.loadAgentSessionLifecycleInputs(t.Context(), candidate, AgentSessionLifecycleScope{ID: "slug-3", MatchSlug: true})
			if err != nil {
				t.Fatal(err)
			}
			defer in.Close()
			if !reflect.DeepEqual(in.ordinals, []int{3}) {
				t.Fatalf("ordinals %v", in.ordinals)
			}
		}()
		if directoryIndexBytes.Load() != before {
			t.Fatal("session index charge retained")
		}
	}
	for _, c := range []struct {
		ref  string
		slug bool
		want int
	}{
		{"agent_session_004", true, 2}, {"agent_session_004", false, 4}, {"slug-3", true, 3}, {"slug-3", false, -1}, {"missing", true, -1},
	} {
		in, err := view.loadAgentSessionLifecycleInputs(t.Context(), src, AgentSessionLifecycleScope{ID: c.ref, MatchSlug: c.slug, FirstSession: true, OwnerID: &owner, ExcludeDeleted: true})
		if err != nil {
			t.Fatal(err)
		}
		got := -1
		if len(in.ordinals) > 0 {
			got = in.ordinals[0]
		}
		in.Close()
		if got != c.want {
			t.Fatalf("%s slug=%t ordinal=%d", c.ref, c.slug, got)
		}
	}
	var payload string
	view.SetRealtimeSink(func(_ string, e domain.RealtimeEvent) { payload = string(e.Payload) })
	if err := saveSessionPoint(t.Context(), f, view, "plain", "partial", func(d *domain.Bootstrap) error {
		d.AgentSessions[0].Messages[0].Content = "new"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	want := enrichRealtimePayload([]byte("null"), realtimeJSONValue(scaleColdTeamNative(t, view, ws).AgentSessions[0].Messages[0]), "agent.message_updated")
	if payload != string(want) {
		t.Fatalf("earlier message changed: %s", payload)
	}
}
