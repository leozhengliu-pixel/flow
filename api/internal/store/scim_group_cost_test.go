package store

import (
	"strings"
	"testing"
	"time"
)

func TestSCIMGroupReadBatches(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.ID
	const size = 5000
	f.SeedAgentBudgetMembersForTesting(t, f.data.Workspace.URLKey, ws, size)
	g, err := f.CreateSCIMGroup(ctx, ws, "", "Administrators", "admin")
	if err != nil {
		t.Fatal(err)
	}
	now := formatStoredTime(time.Now())
	owner := f.data.Viewer.ID
	// An unchanged replacement exercises both resolution and role selection,
	// without counting membership writes or audit output for changed roles.
	for _, statement := range []string{
		"INSERT INTO auth_identities(id,user_id,provider,issuer,subject,identity_key,username,claims_json,created_at,last_login_at) SELECT user_id,user_id,'scim',workspace_id,user_id,user_id,user_id,'{}',joined_at,joined_at FROM workspace_memberships WHERE workspace_id=? AND user_id<>?",
		"UPDATE workspace_memberships SET role='admin' WHERE workspace_id=? AND user_id<>?",
	} {
		if _, err := f.db.ExecContext(ctx, statement, ws, owner); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.db.ExecContext(ctx, "INSERT INTO scim_group_memberships(workspace_id,group_id,user_id,updated_at) SELECT workspace_id,?,user_id,? FROM workspace_memberships WHERE workspace_id=? AND user_id<>?", g.ID, now, ws, owner); err != nil {
		t.Fatal(err)
	}
	ids, err := queryStrings(ctx, f.db, "SELECT user_id FROM scim_group_memberships WHERE group_id=?", g.ID)
	if err != nil || len(ids) != size {
		t.Fatalf("fixture members %d: %v", len(ids), err)
	}
	total, resolve, roles := 0, 0, 0
	observed := WithSQLStatementObserver(ctx, func(q string) {
		total++
		if strings.Contains(q, "FROM auth_identities i JOIN auth_users") {
			resolve++
		}
		if strings.Contains(q, "JOIN scim_groups g ON") {
			roles++
		}
	})
	group, err := f.ReplaceSCIMGroupMembers(observed, ws, g.ID, ids)
	t.Logf("unchanged %d-member group, %d statements, %d identity and %d role reads", size, total, resolve, roles)
	if err != nil || len(group.Members) != size || resolve != 10 || roles != 10 {
		t.Fatalf("members %d, resolution %d, roles %d: %v", len(group.Members), resolve, roles, err)
	}
}

func TestSCIMGroupAccountIDCase(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx, ws := t.Context(), f.data.Workspace.ID
	first, err := f.CreateSCIMUser(ctx, ws, SCIMUserInput{UserName: ws + "-one@example.test", ExternalID: "Exact-Subject", Active: true})
	if err != nil {
		t.Fatal(err)
	}
	alias := strings.ToUpper(first.User.ID)
	second, err := f.CreateSCIMUser(ctx, ws, SCIMUserInput{UserName: ws + "-two@example.test", ExternalID: alias, Active: true})
	if err != nil {
		t.Fatal(err)
	}
	want, err := f.SCIMUser(ctx, ws, alias)
	if err != nil {
		t.Fatal(err)
	}
	if f.dialect == "mysql" && want.User.ID != first.User.ID || f.dialect != "mysql" && want.User.ID != second.User.ID {
		t.Fatal("unexpected account lookup")
	}
	group, err := f.CreateSCIMGroup(ctx, ws, "", "Case", "")
	if err != nil {
		t.Fatal(err)
	}
	reads := 0
	observed := WithSQLStatementObserver(ctx, func(q string) {
		if strings.Contains(q, "FROM auth_identities i JOIN auth_users") {
			reads++
		}
	})
	updated, err := f.ReplaceSCIMGroupMembers(observed, ws, group.ID, []string{alias, alias})
	if err != nil || len(updated.Members) != 1 || updated.Members[0].UserID != want.User.ID || reads != 1 {
		t.Fatalf("replacement: %d members, %d reads, %v", len(updated.Members), reads, err)
	}
	if got, err := f.ResolveSCIMMembers(ctx, ws, []string{"exact-subject"}, true); err != nil || len(got) != 0 {
		t.Fatalf("external ID: %v", err)
	}
}
