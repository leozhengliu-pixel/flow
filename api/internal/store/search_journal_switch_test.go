package store

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestSearchJournalSwitchEvents(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	other, err := f.CreateWorkspace(ContextWithActor(ctx, f.data.Viewer), "Event isolation", idgen.New("events-"), "us")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := f.DeleteWorkspace(ctx, other.Workspace.URLKey); err != nil {
			t.Error(err)
		}
	}()
	g := scaleFixture{f.SQLiteStore, other}
	for _, forceGo := range []bool{false, true} {
		if forceGo {
			f.setRecordJournalCommitHook(func(context.Context, *sqlTx, string, []RecordDelta) error { return nil })
			defer f.setRecordJournalCommitHook(nil)
		}
		a, b := issueSearchCursor(t, f), issueSearchCursor(t, g)
		tx := issueSearchApplyTx(t, f)
		defer tx.Rollback()
		scaleEvent(t, f, tx, []byte(`{}`))
		scaleEvent(t, g, tx, []byte(`{}`))
		key := idgen.New("mixed-")
		journalScalePut(t, tx, b.workspace, "projects", key, domain.Project{ID: key, Name: "Mixed"})
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		scaleHead(t, f)
		scaleHead(t, g)
		public, err := f.ReadCommittedChanges(ctx, a.workspaceID, strconv.FormatInt(a.after, 10), 2, 4096)
		if err != nil || len(public.Transactions) != 1 || len(public.Transactions[0].Invalidations) != 1 || public.Transactions[0].Invalidations[0] != "workspace" {
			t.Fatal("lost public invalidation", err)
		}
		read := issueSearchApplyTx(t, f)
		defer read.Rollback()
		owner := &ResourceRead{store: f.SQLiteStore}
		defer owner.Close()
		first, err := readSearchJournalPage(ctx, read, owner, a)
		if err != nil || first.next != a.after+1 || len(first.records) != 0 {
			t.Fatalf("event only %+v err=%v", first, err)
		}
		second, err := readSearchJournalPage(ctx, read, owner, b)
		if err != nil || second.next != b.after+1 || len(second.records) != 1 || second.records[0].Key.ID != key {
			t.Fatalf("event and record %+v err=%v", second, err)
		}
		read.Rollback()
	}
}

func TestSearchJournalSwitchCoarse(t *testing.T) {
	for _, mode := range []string{"repair", "oversize", "dirty", "legacy", "event"} {
		p := pendingRecordJournal{change: CommittedChange{Invalidations: []string{"workspace"}}, events: []string{"e"}}
		switch mode {
		case "repair":
			p.oversize = true
		case "oversize":
			p.add(RecordDelta{Key: RecordKey{"projects", strings.Repeat("x", recordJournalMaxBytes)}})
		case "dirty":
			p.hasDirty = true
		case "legacy":
			p.events = nil
		}
		raw, err := p.marshal()
		if err != nil {
			t.Fatal(err)
		}
		var evidence struct {
			EventOnly bool `json:"eventOnly"`
		}
		if err := json.Unmarshal(raw, &evidence); err != nil || evidence.EventOnly != (mode == "event") {
			t.Fatalf("%s evidence=%t err=%v", mode, evidence.EventOnly, err)
		}
	}
}
