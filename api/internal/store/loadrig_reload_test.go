//go:build loadtest

package store

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"flow/api/internal/coordination"
)

func TestLoadRigReloadRefusal(t *testing.T) {
	_, view, ws := summaryCompactFixture(t)
	ctx := t.Context()
	before := LoadRigColdCounters()
	if err := view.tryReloadKnownPublication(ctx, ws, true); !errors.Is(err, errColdPublishInexact) {
		t.Fatal("expected compact phase transition to need a full reload", err)
	}
	after := LoadRigColdCounters()
	var count int64
	for k, n := range after {
		if strings.HasPrefix(k, "delta.peer.") {
			count += n - before[k]
		}
	}
	if count != 1 {
		t.Fatalf("peer refusals = %d", count)
	}
	for _, tc := range []struct {
		err          error
		lane, reason string
	}{
		{coldPublishInexact("project journal outside window"), "writer", "window"},
		{coldPublishInexact("unsettled project journal"), "peer", "unsettled"},
		{fmt.Errorf("private detail: %w", coldPublishInexact("project baseline changed")), "peer", "other"},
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
	before := LoadRigColdCounters()
	testNativeCommentSnapshot(t, "epoch", "missingSession", "unrelated")
	after := LoadRigColdCounters()
	for _, stage := range []string{"membership", "binding", "target", "workspace", "epochSnapshot", "epochLocked", "session"} {
		key := "commentRefusal." + stage
		var want int64
		if stage == "epochLocked" || stage == "session" {
			want = 1
		}
		if got := after[key] - before[key]; got != want {
			t.Errorf("%s change=%d want=%d", key, got, want)
		}
	}
}
