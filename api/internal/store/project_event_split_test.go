package store

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectEventSplitDisplay(t *testing.T) {
	ctx := t.Context()
	user := domain.User{ID: "display-one", DisplayName: "Alice"}
	p := domain.Project{ID: "a", TeamIDs: []string{"t"}, Lead: &user, Creator: &user, Milestones: []domain.ProjectMilestone{{ID: "first", Name: "Release"}}, Comments: []domain.Comment{{ID: "child", Body: "detail"}}}
	f := projectCompactFixture(t, p)
	w := f.data.Workspace
	put := func() {
		t.Helper()
		tx := projectSplitTx(t, f)
		journalScalePut(t, tx, w.URLKey, "users", user.ID, user)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	put()
	splitDetailCompactOne(t, f)
	if !bytes.Contains(projectCompactData(t, f, p.ID), []byte("v2:")) {
		t.Fatal("display not compacted")
	}
	_, epoch, err := f.RealtimeSourceVersionAndEpoch(ctx, w.URLKey)
	if err != nil || epoch == "" {
		t.Fatal("epoch", err)
	}
	before := f.MetadataWorkUsedForTesting()
	read := func() string {
		t.Helper()
		item, _, refs, proof, err := f.ReadLiveProjectEvent(ctx, w.URLKey, w.ID, epoch, p.ID)
		if err != nil || item.ID != p.ID || len(refs) != 0 || item.Lead == nil || item.Creator == nil || item.Lead.DisplayName != user.DisplayName || item.Creator.DisplayName != user.DisplayName || len(item.Milestones) != 1 || len(item.Comments) != 1 || !strings.Contains(proof, "@users=") {
			t.Fatalf("missing compact image or directory fence: %q %v", proof, err)
		}
		return proof
	}
	check := func(proof string, want bool) {
		t.Helper()
		calls := 0
		measured := WithSQLStatementObserver(ctx, func(string) { calls++ })
		ok, err := f.LinkedProjectEventCurrent(measured, w.URLKey, w.ID, epoch, p.ID, proof, nil)
		if err != nil || ok != want || calls != 1 {
			t.Fatalf("current=%t want=%t calls=%d err=%v", ok, want, calls, err)
		}
	}
	prior := read()
	check(prior, true)
	version, _, _ := projectEventFence(prior)
	old, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	prove := func(want string) {
		t.Helper()
		got, err := f.ProveLiveProject(ctx, w.URLKey, w.ID, epoch, p.ID, version, old)
		if err != nil || got != want {
			t.Fatalf("installed image proof=%q want=%q err=%v", got, want, err)
		}
	}
	prove(prior)
	user.DisplayName = "Carol"
	put()
	check(prior, false)
	prove("")
	current := read()
	oldRoot, _, _ := projectEventFence(prior)
	root, _, _ := projectEventFence(current)
	if prior == current || root != oldRoot {
		t.Fatal("directory change did not isolate display version")
	}
	check(current, true)
	if _, _, _, ok, err := f.ReadLinkedProjectEvent(ctx, w.URLKey, w.ID, epoch, p.ID, current); ok || err != nil {
		t.Fatalf("live token accepted for replay: %v", err)
	}
	if f.MetadataWorkUsedForTesting() != before {
		t.Fatal("event proof retained scratch")
	}
}

func TestProjectEventSplitLimit(t *testing.T) {
	p := domain.Project{ID: "a", Comments: []domain.Comment{{ID: "child", Body: strings.Repeat("a", ProjectEventProofBytes)}}}
	f := projectCompactFixture(t, p)
	splitDetailCompactOne(t, f)
	w := f.data.Workspace
	_, epoch, err := f.RealtimeSourceVersionAndEpoch(t.Context(), w.URLKey)
	if err != nil || epoch == "" {
		t.Fatal("epoch", err)
	}
	if len(projectCompactData(t, f, p.ID)) >= ProjectEventProofBytes {
		t.Fatal("expected a small physical parent")
	}
	item, _, _, proof, err := f.ReadLiveProjectEvent(t.Context(), w.URLKey, w.ID, epoch, p.ID)
	if err != nil || item.ID != "" || proof != "" {
		t.Fatalf("oversized logical project: proof=%q err=%v", proof, err)
	}
}
