package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func (f teamSyncFixture) firstSyncDescendant(t *testing.T, children []string, person string) string {
	t.Helper()
	for _, child := range children {
		var role string
		err := f.db.QueryRow("SELECT role FROM team_memberships WHERE workspace_id=? AND team_id=? AND user_id=?", f.data.Workspace.ID, child, person).Scan(&role)
		if err == sql.ErrNoRows {
			continue
		}
		personalCheck(t, err)
		return child
	}
	return ""
}

func TestTeamSyncDescendantDifferential(t *testing.T) {
	t.Run("pages", testSyncDescendantPages)
	t.Run("traversal", func(t *testing.T) {
		at := time.Now()
		data := domain.Bootstrap{Teams: []domain.Team{
			{ID: "root"}, {ID: "a"}, {ID: "b"}, {ID: "c"}, {ID: "retired", RetiredAt: &at}, {ID: "hidden"},
		}}
		domain.RebuildTeamDirectory(&data)
		data.TeamChildren = map[string][]string{
			"root": {"a", "retired", "a", "b"}, "a": {"c", "root"},
			"b": {"c"}, "c": {"a"}, "retired": {"hidden"},
		}
		want := oldSyncDescendants(&data, "root")
		if got := domain.TeamDescendantIDs(&data, "root"); !slices.Equal(got, want) || !slices.Equal(want, []string{"a", "b", "c"}) {
			t.Fatalf("descendants %v, old subtree %v", got, want)
		}
	})
	f := newTeamSyncFixture(t, 11)
	ctx, repo, ws := t.Context(), f.repository, f.data.Workspace
	u := slices.DeleteFunc(slices.Clone(f.users), func(id string) bool { return id == f.data.Viewer.ID })
	if len(u) != 10 {
		t.Fatalf("expected ten sync candidates, got %d", len(u))
	}
	const n = 501
	root := teamSyncRoot(n)
	archived, private := root+"-000", root+"-001"
	joining, branch := root+"-002", root+"-003"
	at := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	personalCheck(t, repo.MutateWorkspace(workspaceFixtureContext(ctx), ws.URLKey, "test.teams", "", nil, func(d *domain.Bootstrap) error {
		seedSyncTree(d, n)
		for i := range d.Teams {
			id := d.Teams[i].ID
			if d.TeamSettings[id].ParentTeamID == root && id != joining && id != branch {
				settings := d.TeamSettings[id]
				settings.ParentTeamID = branch
				d.TeamSettings[id] = settings
			}
			switch id {
			case archived:
				d.Teams[i].ArchivedAt = &at
			case private:
				d.Teams[i].Private = true
				d.TeamSettings[private] = domain.TeamSettings{TeamID: private, ParentTeamID: branch, Access: "private"}
			}
		}
		return nil
	}))
	f.prepare(t)
	data, ok := repo.IssueAccessMetadata(ctx, ws.URLKey)
	children := oldSyncDescendants(&data, root)
	if !ok || len(children) != n {
		t.Fatalf("got %d descendants", len(children))
	}
	last := children[n-1]
	exec := func(t *testing.T, q string, args ...any) {
		t.Helper()
		_, err := f.db.Exec(q, args...)
		personalCheck(t, err)
	}
	exec(t, "UPDATE workspace_memberships SET role='guest' WHERE workspace_id=? AND user_id=?", ws.ID, u[1])
	exec(t, "INSERT INTO scim_team_memberships(workspace_id,team_id,group_id,user_id,managed,updated_at) VALUES(?,?,?,?,1,?)", ws.ID, root, ws.ID, u[9], at.Format(time.RFC3339Nano))
	t.Cleanup(func() { exec(t, "DELETE FROM scim_team_memberships WHERE workspace_id=? AND group_id=?", ws.ID, ws.ID) })
	// In order, the cases cover a miss, guest, owner, manual origin, archived
	// team, private team, two matches, last match, peer join and managed row.
	for _, link := range [][2]string{{private, u[1]}, {archived, u[4]}, {private, u[5]}, {branch, u[6]}, {last, u[6]}, {last, u[7]}} {
		exec(t, "INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at,origin) VALUES(?,?,?,'member',?,'api')", ws.ID, link[0], link[1], at.Format(time.RFC3339Nano))
	}
	f.prepare(t)
	// Preserve the old ordered point lookup independently of the server.
	// The control projects each hit onto the one public child left under
	// the root, so the HTTP request uses the original single-row SQL.
	first := map[string]string{}
	for _, person := range []string{u[0], u[4], u[5], u[6], u[7], u[8]} {
		if hit := f.firstSyncDescendant(t, children, person); hit != "" {
			first[person] = hit
		}
	}
	peer := openScaleServerTestStore(t, f.config)
	other := newTestHandler(t, &server{store: peer, uploadPath: t.TempDir()})
	for _, mode := range []string{"preview", "sync", "partial"} {
		t.Run(mode, func(t *testing.T) {
			run := func(original bool) any {
				personalCheck(t, repo.MutateWorkspace(workspaceFixtureContext(ctx), ws.URLKey, "test.teams", "", nil, func(d *domain.Bootstrap) error {
					settings := d.TeamSettings[branch]
					settings.ParentTeamID = root
					if original {
						settings.ParentTeamID = ""
					}
					d.TeamSettings[branch] = settings
					return nil
				}))
				exec(t, "DELETE FROM team_memberships WHERE workspace_id=? AND team_id IN (?,?)", ws.ID, root, joining)
				if original {
					for person := range first {
						exec(t, "INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at,origin) VALUES(?,?,?,'member',?,'api')", ws.ID, joining, person, at.Format(time.RFC3339Nano))
					}
				}
				f.seedRoster(t, root, u)
				exec(t, "UPDATE team_memberships SET role='owner' WHERE workspace_id=? AND team_id=? AND user_id=?", ws.ID, root, u[2])
				exec(t, "UPDATE team_memberships SET origin='manual' WHERE workspace_id=? AND team_id=? AND user_id=?", ws.ID, root, u[3])
				if mode == "partial" {
					exec(t, "UPDATE workspace_memberships SET status='suspended' WHERE workspace_id=? AND user_id=?", ws.ID, u[1])
				}
				f.prepare(t)
				personalCheck(t, peer.ReloadWorkspaceFromSQLForTesting(ctx, ws.URLKey))
				var peerStatus int
				reads := syncDescendantReads{}
				requestCtx := store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
					reads.observe(t, root, q, args)
					if mode == "sync" && peerStatus == 0 && strings.HasPrefix(q, "SELECT id,assignee_id FROM issue_records WHERE workspace_key=? AND team_id=? AND ") && args[1] == root && args[2] == u[0] {
						// The first removal committed. Join a later person on the
						// other server after sync has already listed the roster.
						r := draftRequest(ctx, f.scalePlatformFixture, f.admin, "PUT", "/api/teams/"+joining+"/members/"+u[8], `{"origin":"api"}`)
						w := httptest.NewRecorder()
						other.ServeHTTP(w, r)
						peerStatus = w.Code
					}
				})
				effects := f.syncEffects(t, requestCtx, mode, root, joining, u)
				if mode == "sync" && peerStatus != 200 {
					t.Fatalf("peer HTTP=%d", peerStatus)
				}
				eligible := []string{u[0]}
				if mode != "partial" {
					eligible = append(eligible, u[4:9]...)
				}
				want := syncDescendantReads{}
				for _, person := range eligible {
					if original {
						want[person] = [][]string{{joining}}
						continue
					}
					hit := first[person]
					if mode == "sync" && person == u[8] {
						hit = joining
					}
					for page := range slices.Chunk(children, 100) {
						want[person] = append(want[person], page)
						if slices.Contains(page, hit) {
							break
						}
					}
				}
				reads.check(t, want)
				return effects
			}
			want, got := run(true), run(false)
			if !reflect.DeepEqual(want, got) {
				t.Error(policyFirstDifference(want, got))
			}
		})
	}
}

func testSyncDescendantPages(t *testing.T) {
	f := newTeamSyncFixture(t, 6)
	ws := f.data.Workspace
	users := slices.DeleteFunc(slices.Clone(f.users), func(id string) bool { return id == f.data.Viewer.ID })
	widths := []int{0, 1, 5, 16, 17, 100, 101}
	const unrelated = 512
	personalCheck(t, f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws.URLKey, "test.teams", "", nil, func(d *domain.Bootstrap) error {
		seedSyncTree(d, unrelated)
		for _, n := range widths {
			seedSyncTree(d, n)
			for i := len(d.Teams) - n; i < len(d.Teams); i++ {
				team := &d.Teams[i]
				delete(d.TeamSettings, team.ID)
				team.ID += "-MiXeD-é東京"
				d.TeamSettings[team.ID] = domain.TeamSettings{TeamID: team.ID, ParentTeamID: teamSyncRoot(n), Access: "public"}
			}
		}
		return nil
	}))
	f.prepare(t)
	data, ok := f.repository.IssueAccessMetadata(t.Context(), ws.URLKey)
	if !ok {
		t.Fatal("missing team metadata")
	}
	links := scaleInserter{t: t, db: f.db, prefix: "INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at,origin)", columns: 6}
	add := func(team, user string) {
		links.add(ws.ID, team, user, "member", "2025-01-01T00:00:00Z", domain.TeamMemberOriginSync)
	}
	other := oldSyncDescendants(&data, teamSyncRoot(unrelated))
	if len(other) != unrelated {
		t.Fatal("missing unrelated teams")
	}
	for _, id := range other {
		add(id, users[3])
		add(id, users[4])
	}
	links.flush()
	for _, n := range widths {
		t.Run(fmt.Sprintf("teams=%d", n), func(t *testing.T) {
			links.t = t
			root := teamSyncRoot(n)
			children := oldSyncDescendants(&data, root)
			if len(children) != n {
				t.Fatalf("got %d descendants, want %d", len(children), n)
			}
			if n > 0 {
				add(children[0], users[0])
				add(children[n-1], users[1])
				add(strings.ToUpper(children[0]), users[2])
				add(children[n-1], users[4])
			}
			links.flush()
			f.seedRoster(t, root, users)
			// Let the database's point comparison decide even the case variant.
			want := syncDescendantReads{}
			var kept, removed []string
			for _, user := range users {
				hit := f.firstSyncDescendant(t, children, user)
				for page := range slices.Chunk(children, 100) {
					want[user] = append(want[user], page)
					if slices.Contains(page, hit) {
						break
					}
				}
				if hit != "" {
					kept = append(kept, user)
				} else {
					removed = append(removed, user)
				}
			}
			for _, preview := range []bool{true, false} {
				reads := syncDescendantReads{}
				ctx := store.WithSQLStatementArgsObserverForTesting(t.Context(), func(q string, args []any) {
					if reads.observe(t, root, q, args) {
						small := len(args) > 3 && slices.Contains(users[:3], args[1].(string))
						checkSyncPage(t, ws.ID, q, args, f.db.driver == "mysql" && small)
					}
				})
				r := draftRequest(ctx, f.scalePlatformFixture, f.admin, "POST", "/api/teams/"+root+"/members/sync", fmt.Sprintf(`{"members":[],"dryRun":%t}`, preview))
				w := httptest.NewRecorder()
				f.host.Config.Handler.ServeHTTP(w, r)
				var result domain.TeamMemberSyncResult
				personalCheck(t, json.Unmarshal(w.Body.Bytes(), &result))
				if w.Code != 200 || result.DryRun != preview || len(result.Added)+len(result.Skipped) != 0 || len(result.Kept) != len(kept) || len(result.Removed) != len(removed) {
					t.Fatalf("preview=%t HTTP=%d kept=%d removed=%d, want %d and %d", preview, w.Code, len(result.Kept), len(result.Removed), len(kept), len(removed))
				}
				for i, item := range result.Kept {
					if item.TeamID != root || item.UserID != kept[i] || item.Reason != domain.TeamMemberKeptSubTeamMember {
						t.Errorf("unexpected kept member at %d", i)
					}
				}
				for i, item := range result.Removed {
					if item.TeamID != root || item.UserID != removed[i] {
						t.Errorf("unexpected removal at %d", i)
					}
				}
				reads.check(t, want)
			}
		})
	}
}

func (f teamSyncFixture) syncEffects(t *testing.T, requestCtx context.Context, mode, root, joining string, u []string) any {
	t.Helper()
	ctx, repo, ws := t.Context(), f.repository, f.data.Workspace
	members := func() []domain.TeamMember {
		rows, err := repo.ListTeamMembers(ctx, ws.ID)
		personalCheck(t, err)
		return rows
	}
	before := members()
	head := journalHead(t, repo, ws.ID)
	epoch, err := repo.AuthzEpoch(ctx, ws.ID)
	personalCheck(t, err)
	var auditHead int64
	personalCheck(t, f.db.QueryRow("SELECT COALESCE(MAX(seq),0) FROM audit_events WHERE workspace_id=?", ws.ID).Scan(&auditHead))
	eventHead, err := repo.WorkspaceChangeHeadByID(ctx, ws.ID)
	personalCheck(t, err)
	versions := map[store.RecordKey]int64{}
	rows, err := f.db.Query("SELECT field,record_key,version FROM record_versions WHERE workspace_key=?", ws.URLKey)
	personalCheck(t, err)
	defer rows.Close()
	for rows.Next() {
		var key store.RecordKey
		var version int64
		personalCheck(t, rows.Scan(&key.Kind, &key.ID, &version))
		versions[key] = version
	}
	personalCheck(t, rows.Err())
	personalCheck(t, rows.Close())
	preview := mode == "preview"
	r := draftRequest(requestCtx, f.scalePlatformFixture, f.admin, "POST", "/api/teams/"+root+"/members/sync", fmt.Sprintf(`{"members":["unknown"],"dryRun":%t}`, preview))
	w := httptest.NewRecorder()
	f.host.Config.Handler.ServeHTTP(w, r)
	var answer map[string]any
	personalCheck(t, json.Unmarshal(w.Body.Bytes(), &answer))
	delete(answer, "requestId")
	removed := []string{u[0], u[1]}
	if mode == "partial" {
		removed = removed[:1]
		if w.Code != 403 {
			t.Fatalf("partial sync HTTP %d", w.Code)
		}
	} else {
		var result domain.TeamMemberSyncResult
		personalCheck(t, json.Unmarshal(w.Body.Bytes(), &result))
		kept := map[string]string{u[2]: "owner", u[3]: "origin_mismatch", u[4]: "sub_team_member", u[5]: "sub_team_member", u[6]: "sub_team_member", u[7]: "sub_team_member", u[9]: "scim_managed"}
		if preview {
			removed = append(removed, u[8])
		} else {
			kept[u[8]] = "sub_team_member"
		}
		if w.Code != 200 || result.DryRun != preview || len(result.Added) != 0 || len(result.Removed) != len(removed) || len(result.Kept) != len(kept) || len(result.Skipped) != 1 || result.Skipped[0].Reason != "unknown_user" {
			t.Fatalf("sync HTTP %d removed=%d kept=%d skipped=%d", w.Code, len(result.Removed), len(result.Kept), len(result.Skipped))
		}
		for i, c := range result.Removed {
			if c.UserID != removed[i] || c.TeamID != root || c.Origin != "sync" || c.RoleBefore != "member" {
				t.Errorf("wrong removal %d", i)
			}
		}
		for _, k := range result.Kept {
			if k.TeamID != root || kept[k.UserID] != k.Reason {
				t.Errorf("wrong kept member %+v", k)
			}
			delete(kept, k.UserID)
		}
		if len(kept) != 0 {
			t.Fatalf("missing kept members %v", kept)
		}
	}
	if preview {
		removed = nil
	}
	expected := slices.DeleteFunc(before, func(m domain.TeamMember) bool { return m.TeamID == root && slices.Contains(removed, m.UserID) })
	after := members()
	if mode == "sync" {
		i := slices.IndexFunc(after, func(m domain.TeamMember) bool { return m.TeamID == joining && m.UserID == u[8] })
		if i < 0 || after[i].Role != "member" || after[i].Origin != "api" || after[i].JoinedAt.IsZero() {
			t.Fatal("missing peer membership")
		}
		after = slices.Delete(after, i, i+1)
	}
	if !reflect.DeepEqual(after, expected) {
		t.Fatal("unexpected membership, role or origin change")
	}
	// Both requests must preserve every preexisting child row. Exclude the
	// control's projected rows only after verifying the entire roster.
	after = slices.DeleteFunc(after, func(m domain.TeamMember) bool { return m.TeamID == joining })
	audit, err := repo.AuditEntriesAfter(ctx, ws.ID, auditHead, time.Time{}, "", 100)
	personalCheck(t, err)
	for i := range audit {
		a := &audit[i]
		a.ID, a.Hash, a.CreatedAt, a.Seq = "", "", time.Time{}, a.Seq-auditHead
	}
	chain, err := repo.VerifyAuditChain(ctx, ws.ID)
	personalCheck(t, err)
	if !chain.Valid {
		t.Fatal("invalid audit chain")
	}
	events, err := repo.WorkspaceChanges(ctx, ws.ID, eventHead, 100)
	personalCheck(t, err)
	wantAudit, wantEvents := len(removed), len(removed)
	if !preview {
		wantEvents++ // One audit event for all committed removals.
	}
	if mode == "sync" {
		wantAudit++ // The peer's addition.
		wantEvents++
	}
	if events.HasMore || events.ResyncRequired || len(audit) != wantAudit || len(events.Records) != wantEvents {
		t.Fatalf("events=%d audit=%d, want %d and %d", len(events.Records), len(audit), wantEvents, wantAudit)
	}
	page, err := repo.ReadCommittedChanges(ctx, ws.ID, head, 100, 0)
	personalCheck(t, err)
	if page.HasMore || page.ResyncRequired || page.Head != page.Next || preview && page.Head != head {
		t.Fatal("incomplete or unexpected journal")
	}
	number := func(s string) int64 {
		n, err := strconv.ParseInt(s[strings.LastIndexByte(s, ':')+1:], 10, 64)
		personalCheck(t, err)
		return n
	}
	var eventPositions []int64
	changes := events.Records
	for i := range changes {
		changes[i].Seq -= eventHead
		e := &changes[i].Event
		seq, err := repo.RecordJournalEventSeq(ctx, e.ID)
		personalCheck(t, err)
		if number(seq) <= number(head) || number(seq) > number(page.Head) {
			t.Fatal("event missing from journal interval")
		}
		eventPositions = append(eventPositions, number(seq)-number(head))
		e.ID, e.CreatedAt = "", time.Time{}
	}
	var invalidations int
	latest := map[store.RecordKey]store.RecordDelta{}
	for i := range page.Transactions {
		c := &page.Transactions[i]
		if number(c.Seq) != number(head)+int64(i+1) || c.TxID == "" {
			t.Fatal("missing journal transaction")
		}
		c.Seq, c.TxID, c.AuthzEpoch = "", "", strconv.FormatInt(number(c.AuthzEpoch)-number(epoch), 10)
		if slices.Contains(c.Invalidations, "authz") {
			invalidations++
		}
		for j, delta := range c.Records {
			latest[delta.Key] = delta
			c.Records[j].Version = strconv.FormatInt(number(delta.Version)-versions[delta.Key], 10)
		}
	}
	for key, delta := range latest {
		v, deleted, err := repo.RecordVersion(ctx, ws.URLKey, key)
		personalCheck(t, err)
		if v == "" || v != delta.Version || deleted != delta.Deleted {
			t.Fatal("journal version disagrees with row")
		}
	}
	if invalidations < len(removed) || preview && page.AuthzEpoch != epoch {
		t.Fatal("unexpected membership invalidations")
	}
	return []any{w.Code, answer, after, audit, changes, eventPositions, page.Transactions, number(page.AuthzEpoch) - number(epoch)}
}
