package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Hold a real dispatch just after admission. A peer commits while this
// request still has the original session, membership and policy in context.
// Neither the handler nor the writer gets another middleware pass.
func TestLabelDeletionAuthorityAfterAdmission(t *testing.T) {
	for _, change := range []string{"unchanged", "team-policy", "team-removal", "workspace-role", "workspace-policy", "logout", "key-revoked", "key-unchanged", "agent", "agent-team", "agent-second-factor"} {
		t.Run(change, func(t *testing.T) {
			f := scaleTeamCreateSetup(t)
			workspace, workspaceID := f.data.Workspace.URLKey, f.data.Workspace.ID
			member := f.principals[2].user
			f.scaleTriageWriterFixture.prepare = f.labelRoutesLabels
			service := f.service(t, "reloaded")
			peer := f.repository
			ctx := t.Context()

			path := "/api/labels/sw600-l-ws"
			switch change {
			case "team-policy":
				path = "/api/teams/" + f.public + "/label-groups/sw600-g-team"
			case "team-removal", "unchanged":
				path = "/api/teams/" + f.public + "/labels/sw600-l-public"
			case "workspace-role":
				path = "/api/label-groups/sw600-g-ws"
			}
			// The agent of the app deletes for the person who asked, with the
			// session of that request and without its cookie.
			agent := strings.HasPrefix(change, "agent")
			req := httptest.NewRequestWithContext(ctx, http.MethodDelete, path, nil)
			if agent {
				req = httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/agent/sessions/stream", nil)
				service.agent.ToolsEnabled, service.agent.WriteTools = true, true
			}
			req.Header.Set("X-Workspace-Key", workspace)
			token := oAuthClientLookupSession(member)
			if change == "key-revoked" || change == "key-unchanged" {
				req.Header.Set("Authorization", "Bearer sw600-secret-member")
			} else {
				now := time.Now().UTC()
				f.exec(t, `INSERT INTO auth_sessions(token_hash,user_id,expires_at,created_at,last_seen_at) VALUES(?,?,?,?,?)`,
					secretHash(token), member.ID, now.Add(time.Hour).Format(time.RFC3339Nano), now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano))
				req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token})
			}
			mux := http.NewServeMux()
			mux.HandleFunc("DELETE /api/labels/{id}", service.deleteWorkspaceLabel)
			mux.HandleFunc("DELETE /api/label-groups/{id}", service.deleteLabelGroup)
			mux.HandleFunc("DELETE /api/teams/{id}/labels/{labelId}", service.deleteTeamLabel)
			mux.HandleFunc("DELETE /api/teams/{id}/label-groups/{groupId}", service.deleteTeamLabelGroup)

			// Exclude credential activity and the peer's own policy writes.
			state := func() [][][]any {
				return [][][]any{
					f.rows(t, `SELECT field,record_key,data FROM workspace_metadata_records WHERE workspace_key=? AND field IN ('labels','labelGroups','projects','savedViews','favorites') ORDER BY field,record_key`, workspace),
					f.rows(t, `SELECT label_id FROM issue_label_tombstones WHERE workspace_key=? ORDER BY label_id`, workspace),
					f.rows(t, `SELECT id FROM post_commit_jobs WHERE workspace_key=? AND kind='cascade_issue_labels' ORDER BY id`, workspace),
					f.rows(t, `SELECT id FROM domain_events WHERE workspace_id=? AND event_type IN ('label.deleted','issue_label.deleted','label_group.deleted') ORDER BY id`, workspaceID),
				}
			}
			var before [][][]any
			dispatch := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if before != nil || authUser(r).ID != member.ID {
					t.Fatal("expected one authenticated member dispatch")
				}
				switch change {
				case "team-policy":
					f.seedPublicTeamSettings(t, func(settings *domain.TeamSettings) { settings.LabelPermission = "owners" })
				case "team-removal":
					if err := peer.SetTeamMembership(ctx, workspaceID, f.public, member.ID, "member", false); err != nil {
						t.Fatal(err)
					}
				case "workspace-role":
					if err := peer.UpdateMemberRole(ctx, workspaceID, member.ID, "guest"); err != nil {
						t.Fatal(err)
					}
				case "workspace-policy":
					f.mutate(t, "workspace.settings_updated", func(data *domain.Bootstrap) { data.WorkspaceSettings.LabelPermission = "owners" })
				case "logout":
					if err := peer.Logout(ctx, token); err != nil {
						t.Fatal(err)
					}
				case "key-revoked":
					f.mutate(t, "api_key.revoked", func(data *domain.Bootstrap) {
						for i := range data.APIKeys {
							if data.APIKeys[i].ID == "sw600-key-member" {
								now := time.Now().UTC()
								data.APIKeys[i].RevokedAt = &now
								return
							}
						}
						t.Fatal("missing fixture key")
					})
				}
				// A chat request hands its tools the viewer without the records.
				data := domain.Bootstrap{Workspace: f.data.Workspace, WorkspaceSettings: f.data.WorkspaceSettings, Viewer: member, ViewerRole: "member"}
				if change == "agent-second-factor" {
					f.mutate(t, "workspace.settings_updated", func(data *domain.Bootstrap) { data.WorkspaceSettings.RequireTwoFactor = true })
				}
				before = state()
				if !agent {
					mux.ServeHTTP(w, r)
					return
				}
				label := "sw600-l-ws"
				if change == "agent-team" {
					label = "sw600-l-public"
				}
				if _, err := service.executeAgentTool(r, data, domain.AgentToolCall{Name: "delete_label", Arguments: json.RawMessage(`{"id":"` + label + `"}`)}); err != nil {
					t.Log(err)
					if strings.Contains(err.Error(), "access was revoked") {
						t.Fatal("the tool never reached the deletion")
					}
					w.WriteHeader(http.StatusForbidden)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			})
			w := httptest.NewRecorder()
			service.withColdMetadataRouteMux(mux, service.authenticate(dispatch)).ServeHTTP(w, req)
			if before == nil {
				t.Fatalf("original admission failed, status=%d", w.Code)
			}
			after := state()
			if change == "unchanged" || change == "key-unchanged" || change == "agent" || change == "agent-team" {
				if w.Code != http.StatusNoContent || len(after[0]) >= len(before[0]) || len(after[3]) != len(before[3])+1 {
					t.Fatalf("authorized deletion failed, status=%d", w.Code)
				}
				return
			}
			if w.Code != http.StatusForbidden && w.Code != http.StatusUnauthorized || !reflect.DeepEqual(before, after) {
				t.Fatalf("deletion after authority changed: status=%d rows changed=%t tombstones=%d jobs=%d events=%d",
					w.Code, !reflect.DeepEqual(before[0], after[0]), len(after[1])-len(before[1]), len(after[2])-len(before[2]), len(after[3])-len(before[3]))
			}
		})
	}
}
