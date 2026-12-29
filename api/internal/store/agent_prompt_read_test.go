package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// A stored document can keep its body packed in another record, or let its
// current version refer to the document's body. An agent prompt reads both.
func TestAgentPromptReadsStoredDocumentBodies(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prompt.db")
	for _, packed := range []bool{false, true} {
		name := map[bool]string{false: "version refers to the document", true: "packed"}[packed]
		t.Run(name, func(t *testing.T) {
			config := DatabaseConfig{Driver: "sqlite", Path: path, FixtureProfile: "test", FixturePassword: "test-password", DocumentCheckpoints: new(packed), SearchIndexMaxChars: 1000}
			if driver := os.Getenv("FLOW_TEST_DATABASE_DRIVER"); driver != "" && driver != "sqlite" {
				config.Driver, config.URL, config.MaxOpenConns = driver, os.Getenv("FLOW_TEST_DATABASE_URL"), 4
				if packed {
					config.DocumentCheckpoints = nil
				}
			}
			repo, err := OpenDatabase(config)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = repo.Close() })
			id := idgen.New("prompt-doc-")
			workspace := strings.ReplaceAll(id, "_", "-")
			policy, err := repo.CreateWorkspace(t.Context(), "Agent prompt", workspace, "us")
			if err != nil {
				t.Fatal(err)
			}
			content, history := strings.Repeat("current body ", 20_000), strings.Repeat("earlier body ", 20_000)
			if packed {
				content = strings.Repeat("current body ", packedDocumentMin/10)
			}
			if err := repo.MutateWorkspace(WithColdWork(t.Context(), "agent prompt fixture"), workspace, "document.created", id, nil, func(data *domain.Bootstrap) error {
				data.Documents = append(data.Documents, domain.Document{
					ID: id, SlugID: id + "-slug", Title: "Brief", Content: content, ContentState: "AAA=", Version: 1, ContentVersion: 1, Creator: data.Viewer,
					Revisions: []domain.DocumentRevision{{ID: id + "-current", Content: content, ContentState: "AAA=", Title: "Brief"}, {ID: id + "-old", Content: history}},
				})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			var raw []byte
			if err := repo.db.QueryRowContext(t.Context(), `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?`, workspace, id).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			if isPackedDocumentRecord("documents", raw) != packed || !packed && !bytes.Contains(raw, documentMarkerBytes) {
				t.Fatalf("the document is stored in another form: %.200s", raw)
			}
			for _, selection := range []AgentPromptSelection{{Documents: []string{id}}, {DocumentLinks: []string{id + "-slug"}}} {
				selection.Unrestricted = true
				read, err := repo.ReadAgentPromptRecords(context.Background(), policy, selection)
				if err != nil {
					t.Fatalf("%+v: %v", selection, err)
				}
				if len(read.Data.Documents) != 1 {
					t.Fatalf("%+v returned %d documents", selection, len(read.Data.Documents))
				}
				doc := read.Data.Documents[0]
				if doc.ID != id || doc.Content != content || len(doc.Revisions) != 2 || doc.Revisions[0].Content != content || doc.Revisions[1].Offloaded["body"].Key == "" {
					t.Errorf("%+v lost the body or the history", selection)
				}
				read.Close()
			}
		})
	}
}

func TestAgentPromptMemberColumnCollation(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	policy := f.data
	ws, team := policy.Workspace, policy.Teams[0].ID
	f.SeedAgentBudgetMembersForTesting(t, ws.URLKey, ws.ID, 3)
	self, shared, unrelated := ws.URLKey+"-member0", ws.URLKey+"-member1", ws.URLKey+"-member2"
	if _, err := f.db.ExecContext(ctx, "UPDATE workspace_memberships SET role='guest' WHERE workspace_id=? AND user_id=?", ws.ID, self); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, "INSERT INTO team_memberships(workspace_id,team_id,user_id,role,joined_at) VALUES(?,?,?,'member',?)", ws.ID, team, shared, "2025-01-01T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	if f.dialect == "mysql" {
		// Keep the session setting on the connection that starts the prompt reads.
		defer f.db.SetMaxOpenConns(f.db.Stats().MaxOpenConnections)
		f.db.SetMaxOpenConns(1)
		var stored, membership, connection string
		if err := f.db.QueryRowContext(ctx, "SELECT COLLATION(u.id),COLLATION(m.user_id) FROM auth_users u JOIN workspace_memberships m ON u.id=m.user_id WHERE m.workspace_id=? AND u.id=?", ws.ID, self).Scan(&stored, &membership); err != nil {
			t.Fatal(err)
		}
		target := "utf8mb4_unicode_ci"
		if stored == target || membership == target {
			target = "utf8mb4_0900_ai_ci"
		}
		if _, err := f.db.ExecContext(ctx, "SET NAMES utf8mb4 COLLATE "+target); err != nil {
			t.Fatal(err)
		}
		if err := f.db.QueryRowContext(ctx, "SELECT @@collation_connection").Scan(&connection); err != nil || connection != target || connection == stored || connection == membership {
			t.Fatalf("user %s, membership %s, connection %s: %v", stored, membership, connection, err)
		}
	}
	policy.Users = nil
	policy.Viewer = domain.User{ID: self}
	// The supplied guest scope includes one team. Only the shared member
	// has a row there, so the guest's own ID needs its separate self check.
	policy.TeamMembers = []domain.TeamMember{{TeamID: team, UserID: self, Role: "member"}}
	for _, tc := range []struct {
		role string
		ids  []string
	}{
		{"member", []string{shared}},
		{"member", []string{unrelated, shared}},
		{"member", []string{strings.ToUpper(shared), shared}},
		{"guest", []string{self}},
		{"guest", []string{unrelated}},
		{"guest", []string{shared, self}},
		{"guest", []string{self, unrelated}},
	} {
		policy.ViewerRole = tc.role
		var want []domain.User
		for _, id := range tc.ids {
			query, args := workspaceMembersSQL+" AND u.id=?", []any{ws.ID, id}
			if tc.role == "guest" && id != self {
				query += " AND EXISTS (SELECT 1 FROM team_memberships tm WHERE tm.workspace_id=m.workspace_id AND tm.user_id=u.id AND tm.team_id=?)"
				args = append(args, team)
			}
			member, err := scanWorkspaceMember(f.db.QueryRowContext(ctx, query, args...))
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			want = append(want, member.User)
		}
		read, err := f.ReadAgentPromptRecords(ctx, policy, AgentPromptSelection{Users: tc.ids})
		if err != nil {
			t.Errorf("%s %v: %v", tc.role, tc.ids, err)
			continue
		}
		got := read.Data.Users
		read.Close()
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s %v: prompt members differ from ordered column comparisons", tc.role, tc.ids)
		}
	}
}
