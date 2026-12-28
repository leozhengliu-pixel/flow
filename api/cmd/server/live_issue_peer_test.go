package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestLiveIssueReadsPeerEdit(t *testing.T) {
	useProductionAggregateLookups(t)
	p := newSyncChangesPair(t)
	ctx, ws, team := t.Context(), p.data.Workspace.URLKey, p.data.Teams[0]
	member, user := resourceAccessScaleJoin(t, p.scalePlatformFixture, "Live reader", idgen.New("live-reader-")+"@example.test", "member", team.ID)
	start := p.head(t)
	at := time.Now().UTC()
	a := domain.Issue{ID: "live-a", Version: 3, Title: "First", Number: 1, Identifier: team.Key + "-1",
		Team: team, State: p.data.States[0], Creator: p.data.Viewer, CreatedAt: at, UpdatedAt: at}
	b := domain.Issue{ID: "live-b", Version: 7, Title: "Second", Number: 2, Identifier: team.Key + "-2",
		Team: team, State: p.data.States[0], Creator: p.data.Viewer, CreatedAt: at, UpdatedAt: at}
	ids := []string{b.ID, a.ID}
	write := func() map[string]store.RecordDelta {
		t.Helper()
		if err := p.repository.ImportIssues(ctx, ws, []domain.Issue{a, b}); err != nil {
			t.Fatal(err)
		}
		versions, err := p.repository.IssuePageVersions(ctx, ws, ids)
		if err != nil || len(versions) != 2 {
			t.Fatalf("expected both committed issue versions: %v", err)
		}
		return versions
	}
	before := write()
	if report, err := p.peer.store.PrepareBoundedMetadata(ctx); err != nil || !report.Ready {
		t.Fatalf("peer metadata not ready: %v", err)
	}
	if err := p.peer.store.RefreshInstalledMetadataSource(ctx, ws); err != nil {
		t.Fatal(err)
	}
	read := func(after, epoch string) syncV2ChangesResponse {
		t.Helper()
		q := "surface=projects-page&after=" + after + "&authzEpoch=" + url.QueryEscape(epoch)
		return decodeRecorder[syncV2ChangesResponse](t, p.read(t, member, "", q, 1, nil), http.StatusOK)
	}
	initial := read(start, "")
	if initial.ResyncRequired || initial.HasMore || initial.Next != p.head(t) || initial.AuthzEpoch == "" ||
		len(initial.Transactions) != 1 || len(initial.Transactions[0].Upserts) != 2 {
		t.Fatal("expected both issues at the initial cursor")
	}
	for _, u := range initial.Transactions[0].Upserts {
		if u.Key.Kind != "issues" || u.Version == "" || u.Version != before[u.Key.ID].Version {
			t.Fatalf("unexpected initial record version for %s", u.Key.ID)
		}
	}
	event := domain.RealtimeEvent{ID: initial.Transactions[0].TxID, Type: "issue.batch_updated", Payload: mustJSON(t, map[string]any{
		"issueIds": ids, "issueAccess": []deletedIssueAccess{{ID: b.ID, TeamID: team.ID}, {ID: a.ID, TeamID: team.ID}},
	})}
	project := func(versions map[string]store.RecordDelta, shown, removed []string) EventFrame {
		t.Helper()
		source, err := p.peer.BuildEventSource(ctx, ws, event)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range ids {
			if got := source.issues.RecordVersion(id); got == "" || got != versions[id].Version {
				t.Fatalf("%s source version %q, want %q", id, got, versions[id].Version)
			}
		}
		access, err := p.peer.store.ResolveEventAccess(ctx, ws, user.ID, nil)
		if err != nil {
			t.Fatal(err)
		}
		frame, err := ProjectEvent(ctx, source, access)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(frame.Close)
		got, err := frame.Event()
		var body struct {
			IssueIDs, RemovedIssueIDs []string
			Issues                    []domain.Issue
		}
		if err != nil || got.ID != event.ID || got.Type != event.Type || json.Unmarshal(got.Payload, &body) != nil ||
			!slices.Equal(body.IssueIDs, shown) || !slices.Equal(body.RemovedIssueIDs, removed) || len(body.Issues) != len(shown) {
			t.Fatalf("live batch ids=%v withdrawals=%v bodies=%d: %v", body.IssueIDs, body.RemovedIssueIDs, len(body.Issues), err)
		}
		for i, issue := range body.Issues {
			want := a
			if shown[i] == b.ID {
				want = b
			}
			if issue.ID != want.ID || issue.Title != want.Title || issue.Version != want.Version {
				t.Fatalf("expected %s version %d at position %d", want.ID, want.Version, i)
			}
		}
		return frame
	}

	selected := project(before, ids, nil)
	if err := selected.Validate(ctx); err != nil {
		t.Fatal(err)
	}
	// The writer commits both changes while the reader holds the selected frame.
	a.Version, a.Title, a.UpdatedAt = a.Version+1, "Edited", at.Add(time.Second)
	b.Version, b.Title, b.UpdatedAt = b.Version+1, "Moved", a.UpdatedAt
	b.Team, b.Identifier = domain.Team{ID: p.private, Key: "SYN", Private: true}, "SYN-2"
	after := write()
	for _, id := range ids {
		if after[id].Version == before[id].Version {
			t.Fatalf("%s record version did not advance", id)
		}
	}
	if err := selected.Validate(ctx); !errors.Is(err, errRealtimeProjectionStale) {
		t.Fatalf("expected stale selection at delivery, got %v", err)
	}
	selected.Close()
	fresh := project(after, []string{a.ID}, []string{b.ID})
	if err := fresh.Validate(ctx); err != nil {
		t.Fatal(err)
	}
	fresh.Close()

	head := p.head(t)
	reset := read(initial.Next, initial.AuthzEpoch)
	if !reset.ResyncRequired || reset.Next != initial.Next || reset.Head != head || len(reset.Transactions) != 0 ||
		reset.AuthzEpoch == "" || reset.AuthzEpoch == initial.AuthzEpoch {
		t.Fatal("expected a new access epoch without advancing the saved cursor")
	}
	recovered := read(reset.Next, reset.AuthzEpoch)
	if recovered.ResyncRequired || recovered.HasMore || recovered.Next != head || recovered.Head != head ||
		recovered.AuthzEpoch != reset.AuthzEpoch || len(recovered.Transactions) != 1 {
		t.Fatal("expected recovery through the peer commit")
	}
	tx := recovered.Transactions[0]
	if tx.Seq != head || len(tx.Upserts) != 1 || len(tx.Removals)+len(tx.Invalidations) != 0 {
		t.Fatal("expected only the visible edit on replay")
	}
	u := tx.Upserts[0]
	var summary struct{ ID, Title, Version string }
	if u.Key.Kind != "issues" || u.Key.ID != a.ID || u.Version != after[a.ID].Version || json.Unmarshal(u.Data, &summary) != nil ||
		summary.ID != a.ID || summary.Title != a.Title || summary.Version != strconv.FormatInt(a.Version, 10) {
		t.Fatal("recovered summary differs from the committed edit")
	}
	if tail := read(recovered.Next, recovered.AuthzEpoch); tail.ResyncRequired || tail.HasMore || tail.Next != head || len(tail.Transactions) != 0 {
		t.Fatal("recovered cursor did not stay at the head")
	}
}
