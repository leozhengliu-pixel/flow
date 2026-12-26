//go:build loadtest

package store

import (
	"fmt"
	"strings"
	"testing"

	"flow/api/internal/coordination"
)

func TestLoadRigReloadRefusal(t *testing.T) {
	for _, tc := range []struct {
		err          error
		lane, reason string
	}{
		{coldPublishInexact("manifest presence changed"), "writer", "layout"},
		{coldPublishInexact("journal generation changed"), "peer", "generation"},
		{fmt.Errorf("private detail: %w", coldPublishInexact("journal generation changed")), "peer", "other"},
		{coldPublishInexact("root: private detail"), "writer", "other"},
	} {
		key := "delta." + tc.lane + "." + tc.reason
		before := LoadRigColdCounters()[key]
		observeDeltaRefusal(tc.err, tc.lane == "peer", tc.lane == "writer")
		got := LoadRigColdCounters()
		if got[key] != before+1 {
			t.Fatal("incorrect counter", key)
		}
		for name := range got {
			if strings.Contains(name, "private detail") {
				t.Fatal("error detail in metric")
			}
		}
	}
}

func TestLoadRigIssueOpen(t *testing.T) {
	f, view, ws := coldIncrementalFixture(t)
	const route = "GET /api/issue-records/{id}"
	ctx := coordination.WithRoute(t.Context(), route)
	check := func(workspace, source string) {
		t.Helper()
		before := LoadRigColdCounters()
		snapshot, err := view.BeginIssueReadSnapshot(ctx, workspace)
		if err == nil {
			if source == "resident" {
				if _, endErr := snapshot.End(); endErr != nil {
					t.Fatal(endErr)
				}
			}
			snapshot.Close()
			snapshot.Close()
		}
		if (err != nil) != (source == "error") {
			t.Fatalf("source %s err=%v", source, err)
		}
		after := LoadRigColdCounters()
		for _, name := range []string{"resident", "logical", "sql", "error"} {
			prefix := "issueOpen." + name + "."
			delta := after[prefix+"count"] - before[prefix+"count"]
			hold := "issueHold." + name + "."
			if n := after[hold+"count"] - before[hold+"count"]; n != delta {
				t.Fatalf("source %s ended %d, opened %d", name, n, delta)
			}
			for _, stage := range []string{"openNanos", "useNanos"} {
				key := hold + stage
				if _, ok := after[key]; !ok || after[key] < before[key] {
					t.Fatalf("missing or decreasing %s", key)
				}
			}
			if name != source {
				if delta != 0 {
					t.Fatalf("unexpected %s count %d", name, delta)
				}
				continue
			}
			if delta != 1 {
				t.Fatalf("source %s count %d", source, delta)
			}
			var sum, held int64
			for _, stage := range []string{"admit", "begin", "stamp", "installed", "policy"} {
				key := prefix + stage + "Nanos"
				if _, ok := after[key]; !ok || after[key] < before[key] {
					t.Fatalf("missing or decreasing %s", key)
				}
				sum += after[key] - before[key]
				if stage != "admit" && stage != "begin" {
					held += after[key] - before[key]
				}
			}
			open := after[hold+"openNanos"] - before[hold+"openNanos"]
			use := after[hold+"useNanos"] - before[hold+"useNanos"]
			if name == "error" && (open > held || use != 0) || name != "error" && open != held {
				t.Fatalf("source %s open=%d use=%d expected open=%d", name, open, use, held)
			}
			kind := name
			if name == "resident" || name == "logical" {
				kind = "installed"
			}
			key := IssueReadSnapshotCounterPrefix + route + " " + kind + "OpenNanos"
			if total := after[key] - before[key]; total != sum {
				t.Fatalf("stages %d, total %d", sum, total)
			}
		}
	}
	check(ws, "resident")
	// The logical source can still match the SQL revision after the
	// resident policy has fallen behind.
	r := view.metadataResidency
	r.mu.Lock()
	delete(r.stamps, ws)
	r.mu.Unlock()
	check(ws, "logical")
	check("missing-open-workspace", "error")
	if _, err := f.db.ExecContext(ctx, "UPDATE workspace_metadata_records SET data=? WHERE workspace_key=? AND field='apiKeys' AND record_key='ci-key-3'",
		[]byte(`{"id":"ci-key-3","name":"Peer","prefix":"flw_p","scopes":["read"],"teamIds":[]}`), ws); err != nil {
		t.Fatal(err)
	}
	check(ws, "sql")
}

func TestLoadRigCommentRefusal(t *testing.T) {
	// The callback changes the epoch before the issue preimage is rechecked.
	before := LoadRigColdCounters()
	testNativeCommentSnapshot(t, "epoch", "missingSession", "unrelated")
	after := LoadRigColdCounters()
	for _, stage := range []string{"membership", "binding", "target", "workspace", "epochSnapshot", "epochLocked", "session"} {
		key := "commentRefusal." + stage
		var want int64
		if stage == "epochSnapshot" || stage == "session" {
			want = 1
		}
		if got := after[key] - before[key]; got != want {
			t.Errorf("%s change=%d want=%d", key, got, want)
		}
	}

	// Exercise the final check separately, with an epoch from before the change.
	f := journalScaleDatabase(t)
	id := f.data.Workspace.ID
	epoch, err := f.AuthzEpoch(t.Context(), id)
	if err != nil || epoch == "" {
		t.Fatalf("comment epoch: %v", err)
	}
	advanceCommentEpoch(t, t.Context(), f)
	tx := beginFenceTx(t, f.SQLiteStore)
	before = LoadRigColdCounters()
	if err := f.checkCommentEpoch(t.Context(), tx, id, epoch, true, false); !CommentEpochChanged(err) {
		t.Fatalf("expected a locked epoch refusal, got %v", err)
	}
	after = LoadRigColdCounters()
	if after["commentRefusal.epochLocked"] != before["commentRefusal.epochLocked"]+1 ||
		after["commentRefusal.epochSnapshot"] != before["commentRefusal.epochSnapshot"] {
		t.Fatal("expected only the locked epoch counter to advance")
	}
}
