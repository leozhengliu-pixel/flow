package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestChatGroupHelpDelivery(t *testing.T) {
	f, _, _ := chatFixture(t)
	for _, tc := range []struct {
		name                   string
		dmStatus, replyStatus  int
		dmBody                 string
		wantRetry, wantFailure bool
	}{
		{"unavailable", 400, 200, `{"code":230013}`, false, false},
		{"reply unavailable", 400, 400, `{"code":230013}`, false, true},
		{"reply transient", 400, 503, `{"code":230013}`, true, true},
		{"DM transient", 503, 0, `{"code":999}`, true, true},
		{"DM transient with unavailable code", 503, 0, `{"code":230013}`, true, true},
		{"DM rate limited", 429, 0, `{"code":99991400}`, true, true},
		{"DM other refusal", 400, 0, `{"code":230027}`, false, true},
		{"DM delivered", 200, 0, `{"code":0}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inner := http.DefaultTransport
			http.DefaultTransport = chatWorkflowTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost && r.URL.Path == "/open-apis/im/v1/messages" {
					switch r.URL.Query().Get("receive_id_type") {
					case "open_id":
						return chatTestResponse(tc.dmStatus, tc.dmBody), nil
					case "chat_id":
						if tc.replyStatus != 200 {
							return chatTestResponse(tc.replyStatus, `{"code":230013}`), nil
						}
					}
				}
				return inner.RoundTrip(r)
			})
			t.Cleanup(func() { http.DefaultTransport = inner })
			platform := f.threadPlatform(t)
			command, key, accepted, err := f.s.chatCommandForEnvelope(t.Context(), f.record, f.mentionEnvelope(f.identity.OpenID, "om_help", "帮助", ""))
			if err != nil || !accepted || command.Kind != "group_help" {
				t.Fatal("help command not accepted", err)
			}
			payload, _ := json.Marshal(command)
			job := domain.ChatJob{Kind: "inbound", WorkspaceKey: f.record.WorkspaceKey, ConnectionID: f.record.ConnectionID, DedupKey: key, Payload: payload, Attempts: 1}
			err = f.s.processChatJob(t.Context(), job)
			var failure *chatPlatformError
			if (err != nil) != tc.wantFailure || err != nil && (!errors.As(err, &failure) || chatJobFinal(err, job) == tc.wantRetry) {
				t.Errorf("unexpected job result: %v", err)
			}
			want := 1
			if tc.replyStatus != 0 {
				want++
			}
			if len(platform.calls) != want {
				t.Fatalf("got %d message attempts, want %d", len(platform.calls), want)
			}
			dm := platform.calls[0].body
			if dm["receive_id"] != f.identity.OpenID || !strings.Contains(dm["content"].(string), "此群中的 Flow") {
				t.Fatal("expected help DM first")
			}
			if want == 2 {
				reply := platform.calls[1].body
				if reply["receive_id"] != f.binding.ChatID || reply["content"] != dm["content"] || reply["uuid"] == dm["uuid"] || reply["uuid"] == nil {
					t.Fatal("expected the same help card in the source group with its own UUID")
				}
			}
		})
	}
}
