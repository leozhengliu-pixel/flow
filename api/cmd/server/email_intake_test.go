package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func intakeRequest(f policyDifferentialFixture, user domain.User, key *domain.APIKey, team, address string, body any) *http.Request {
	r := f.request(user, key, body)
	r.URL.Path = "/api/teams/" + team + "/email-intake-addresses"
	r.SetPathValue("id", team)
	r.SetPathValue("addressId", address)
	return r
}

func TestEmailIntakeLegacySourceMatrix(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		workspace := f.data.Workspace.URLKey
		addressID := idgen.New("email_intake_sw15_")
		stamp := time.Date(2026, 11, 13, 1, 2, 3, 4, time.FixedZone("wire-zone", 3661))
		if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21_sw15.intake_fixture", "", nil, func(data *domain.Bootstrap) error {
			data.EmailIntakeAddresses = []domain.EmailIntakeAddress{{
				ID: addressID, TeamID: f.public, LocalPart: "help", Domain: "intake.example.test", Address: "help@intake.example.test",
				InboundTokenHash: "private-current-token", VerificationToken: "verification", VerificationState: "verified",
				VerifiedAt: &stamp, Aliases: []domain.EmailIntakeAlias{{Address: "old@example.test", TokenHash: "private-old-token", ExpiresAt: stamp}},
				Enabled: true, Type: "asks", System: true, TemplateID: "hidden-template-reference", SenderName: "Help<&>\x00",
				ForwardingEmailAddress: "help@sender.example.test", ForwardingDomainVerified: &stamp, CustomerRequestsEnabled: true,
				CreatedAt: stamp, UpdatedAt: stamp,
			}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		list := func(service *server) http.Handler {
			mux := http.NewServeMux()
			mux.HandleFunc("GET /api/teams/{id}/email-intake-addresses", service.listEmailIntakeAddresses)
			return service.withColdMetadataRouteMux(mux, mux)
		}
		handler := list(&server{store: repo})
		var expected []byte
		f.matrix(t, func(t *testing.T, user domain.User, key *domain.APIKey) {
			r := intakeRequest(f, user, key, f.public, addressID, nil)
			r.Method = http.MethodGet
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			var result []emailIntakeAddressView
			// Team intake addresses are team settings: a key whose team
			// selection leaves the team out sees none of them (records
			// without a team stay in every projection).
			if key != nil && apiKeyTeamRestrictionSelected(*key) && !slices.Contains(key.TeamIDs, f.public) {
				if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil || result == nil || len(result) != 0 {
					t.Fatal("key outside the address's team still reads its team intake directory", w.Code, w.Body.String())
				}
				return
			}
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result) != 1 {
				t.Fatal("legacy active workspace principal lost unfiltered intake directory", w.Code, w.Body.String())
			}
			if result[0].ID != addressID || result[0].InboundTokenHash != "" || len(result[0].Aliases) != 1 ||
				result[0].Aliases[0].TokenHash != "" || result[0].TemplateID != "hidden-template-reference" {
				t.Fatal("legacy token redaction/reference semantics changed")
			}
			if expected == nil {
				expected = append([]byte(nil), w.Body.Bytes()...)
			} else if string(expected) != w.Body.String() {
				t.Fatal("legacy directory unexpectedly intersects key/team content scope")
			}
		})
		probe, err := repo.BoundedMetadataViewForTesting(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		r := intakeRequest(f, f.data.Viewer, nil, f.public, addressID, nil)
		r.Method = http.MethodGet
		list(&server{store: probe, authDisabled: true}).ServeHTTP(w, r)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), addressID) {
			t.Fatal("admitted intake route lost its address", w.Code, w.Body.String())
		}
		owner := httptest.NewRecorder()
		list(&server{store: repo, authDisabled: true}).ServeHTTP(owner, r)
		if owner.Code != w.Code || owner.Body.String() != w.Body.String() {
			t.Fatal("intake output differed across installed generations", owner.Code, owner.Body.String())
		}
		allocations := testing.AllocsPerRun(3, func() {
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, r.Clone(r.Context()))
			if response.Code != http.StatusOK {
				t.Fatal(response.Code)
			}
		})
		t.Logf("legacy list baseline allocations/op=%.0f with M2 unrelated body/settings fixture; no migrated-path gain claimed", allocations)
	}
}

func TestEmailIntakeLegacyAggregateClosure(t *testing.T) {
	for _, repo := range scaleServerTestStores(t) {
		f := setupPolicyDifferential(t, repo)
		workspace := f.data.Workspace.URLKey
		addressID := idgen.New("email_intake_sw15_")
		stamp := time.Date(2026, 11, 13, 1, 2, 3, 0, time.UTC)
		for _, operation := range []struct {
			name string
			body any
			call func(*server, http.ResponseWriter, *http.Request)
			want int
		}{
			{"update", map[string]any{"senderName": "Changed"}, (*server).updateEmailIntakeAddress, http.StatusOK},
			{"verify", map[string]any{"txtValue": "flow-verification=sw15-token"}, (*server).verifyEmailIntakeAddress, http.StatusOK},
			{"rotate", nil, (*server).rotateEmailIntakeAddress, http.StatusOK},
			{"delete", nil, (*server).deleteEmailIntakeAddress, http.StatusNoContent},
		} {
			t.Run(operation.name, func(t *testing.T) {
				repo.SetWebhookSink(nil)
				repo.SetRealtimeSink(nil)
				if err := repo.MutateWorkspace(workspaceFixtureContext(t.Context()), workspace, "scale_p21_sw15.intake_reset", "", nil, func(data *domain.Bootstrap) error {
					data.Documents = []domain.Document{{
						ID: idgen.New("doc_sw15_"), Title: "Earlier aggregate reference", Creator: f.data.Viewer,
						ContentData: map[string]any{"id": addressID, "marker": "earlier-typed-document-map", "hiddenCount": 37},
					}}
					data.EmailIntakeAddresses = []domain.EmailIntakeAddress{{
						ID: addressID, TeamID: f.public, LocalPart: "help", Domain: "intake.example.test", Address: "help@intake.example.test",
						InboundTokenHash: "hash", VerificationToken: "sw15-token", VerificationState: "pending", Aliases: []domain.EmailIntakeAlias{},
						Enabled: true, System: true, SenderName: "Before", ForwardingEmailAddress: "help@sender.example.test", CreatedAt: stamp, UpdatedAt: stamp,
					}}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				var event domain.DomainEvent
				var realtime domain.RealtimeEvent
				repo.SetWebhookSink(func(_ string, next domain.DomainEvent) { event = next })
				repo.SetRealtimeSink(func(_ string, next domain.RealtimeEvent) { realtime = next })
				r := intakeRequest(f, f.data.Viewer, nil, f.public, addressID, operation.body)
				r = r.WithContext(workspaceFixtureContext(r.Context()))
				w := httptest.NewRecorder()
				operation.call(&server{store: repo, authDisabled: true}, w, r)
				if w.Code != operation.want {
					t.Fatal("legacy operation fixture failed", w.Code, w.Body.String())
				}
				var payload map[string]any
				if json.Unmarshal(realtime.Payload, &payload) != nil || event.AggregateID != addressID {
					t.Fatal("missing legacy effects", event, string(realtime.Payload))
				}
				want := map[string]any{"id": addressID, "marker": "earlier-typed-document-map", "hiddenCount": float64(37)}
				if !reflect.DeepEqual(payload["entity"], want) || len(event.PreviousValues) != 0 {
					t.Fatal("unknown-prefix aggregate no longer selects earlier nested object", payload, string(event.PreviousValues))
				}
			})
		}
	}
}
