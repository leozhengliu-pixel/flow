package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"flow/api/internal/coding"
	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestZZWebhookIssueCount(t *testing.T) {
	enableConnectorSecrets(t)
	repo := openOutageStore(t, store.DatabaseConfig{Driver: "sqlite", Path: filepath.Join(t.TempDir(), "payload.db")}, false)
	service := &server{store: repo, coordinationContext: t.Context(), deliverySchedulerInterval: time.Hour, coding: &codingServices{service: new(coding.Service)}}
	handler := newHandler(service)
	slots := webhookDeliverySlots
	webhookDeliverySlots = make(chan struct{}, 1)
	webhookDeliverySlots <- struct{}{}
	defer func() { webhookDeliverySlots = slots }()
	metadata, _ := repo.WorkspaceSettingsMetadata("")
	workspace := metadata.Workspace.URLKey
	admin, token := outageSession(t, repo)
	cookie := outageCookie(workspace, token)
	member, _, err := repo.Login(t.Context(), "member@example.test", "test-password")
	if err != nil {
		t.Fatal(err)
	}
	team := outageResponse[connection[domain.Team]](t, handler, outageRequest{http.MethodGet, "/api/teams", "", cookie}, http.StatusOK).Nodes[0].ID
	body, _ := json.Marshal(apiKeyCreateInput{Name: "Hook key", Scopes: []string{"read", "write", "admin"}, TeamRestriction: "selected", TeamIDs: []string{team}})
	secret := outageResponse[struct{ Secret string }](t, handler, outageRequest{http.MethodPost, "/api/api-keys", string(body), cookie}, http.StatusCreated).Secret
	bearer := func(r *http.Request) { r.Header.Set("X-Workspace-Key", workspace); outageBearer(secret)(r) }
	hook := outageResponse[domain.Webhook](t, handler, outageRequest{http.MethodPost, "/api/webhooks",
		fmt.Sprintf(`{"name":"Key hook","url":"https://example.test/hook","resourceTypes":["projects"],"teamRestriction":"selected","teamIds":[%q]}`, team), bearer}, http.StatusCreated)
	for _, mode := range []string{"warm", "reloaded"} {
		project := outageResponse[domain.Project](t, handler, outageRequest{http.MethodPost, "/api/projects",
			fmt.Sprintf(`{"name":"Counted %s","teamIds":[%q]}`, mode, team), cookie}, http.StatusCreated)
		outageResponse[domain.Issue](t, handler, outageRequest{http.MethodPost, "/api/issue-records",
			fmt.Sprintf(`{"title":"Visible issue","teamId":%q,"projectId":%q}`, team, project.ID), cookie}, http.StatusCreated)
		drainPostCommitJobs(t, &server{store: repo})
		for _, edit := range []struct{ name, body string }{
			{"lead", fmt.Sprintf(`{"leadId":%q}`, member.User.ID)},
			{"members", fmt.Sprintf(`{"memberIds":[%q,%q]}`, admin.ID, member.User.ID)},
			{"summary-and-teams", fmt.Sprintf(`{"summary":"With teams","teamIds":[%q]}`, team)},
			{"priority", `{"priority":2}`},
			{"summary", `{"summary":"Alone"}`},
		} {
			if mode == "reloaded" {
				if err := repo.ForgetInstalledMetadataRevisionForTesting(workspace); err != nil {
					t.Fatal(err)
				}
				if err := repo.ReloadWorkspace(t.Context(), workspace); err != nil {
					t.Fatal(err)
				}
			}
			list := func() map[string]bool {
				page, err := repo.WebhookDeliveries(t.Context(), store.WebhookDeliveryQuery{Workspace: workspace, WebhookID: hook.ID, Limit: 100})
				if err != nil {
					t.Fatal(err)
				}
				ids := map[string]bool{}
				for _, item := range page.Items {
					ids[item.ID] = true
				}
				return ids
			}
			known := list()
			w := outageRequest{http.MethodPatch, "/api/projects/" + project.ID, edit.body, cookie}.serve(t.Context(), handler)
			var response map[string]any
			_ = json.Unmarshal(w.Body.Bytes(), &response)
			fmt.Printf("ZZ %s %s status=%d response.issueCount=%v\n", mode, edit.name, w.Code, response["issueCount"])
			found := 0
			for range 50 {
				for id := range list() {
					if known[id] {
						continue
					}
					known[id] = true
					found++
					delivery, err := repo.WebhookDelivery(t.Context(), workspace, id)
					if err != nil {
						t.Fatal(err)
					}
					zzPayload(mode+" "+edit.name+" delivered", delivery.Payload)
					read := outageRequest{http.MethodGet, "/api/webhooks/" + hook.ID + "/deliveries/" + id, "", bearer}.serve(t.Context(), handler)
					var stored struct{ Payload json.RawMessage }
					_ = json.Unmarshal(read.Body.Bytes(), &stored)
					fmt.Printf("ZZ key read status=%d\n", read.Code)
					zzPayload(mode+" "+edit.name+" read with the key", stored.Payload)
				}
				if found > 0 {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			if found == 0 {
				fmt.Printf("ZZ %s %s no delivery\n", mode, edit.name)
			}
			drainPostCommitJobs(t, &server{store: repo})
		}
		w := outageRequest{http.MethodGet, "/api/projects/" + project.ID, "", cookie}.serve(t.Context(), handler)
		var got map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &got)
		fmt.Printf("ZZ %s GET project status=%d issueCount=%v\n", mode, w.Code, got["issueCount"])
	}
}

func zzPayload(label string, raw json.RawMessage) {
	var body struct {
		EventType   string                     `json:"eventType"`
		Data        map[string]json.RawMessage `json:"data"`
		UpdatedFrom json.RawMessage            `json:"updatedFrom"`
	}
	err := json.Unmarshal(raw, &body)
	fmt.Printf("ZZ %s: event=%s data.issueCount=%s updatedFrom=%s err=%v\n", label, body.EventType, body.Data["issueCount"], body.UpdatedFrom, err)
}
