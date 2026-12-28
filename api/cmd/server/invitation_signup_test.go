package main

import (
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

func TestInvitedSignupOpensWorkspaceFromVerificationMail(t *testing.T) {
	db := newScaleDatabase(t)
	mailer, sink := newSinkMailer(t)
	service := &server{store: db.repo, uploadPath: t.TempDir(), mailer: mailer}
	host := httptest.NewServer(newHandler(service))
	t.Cleanup(host.Close)
	if err := service.stopDeliveryScheduler(t.Context()); err != nil {
		t.Fatal(err)
	}
	email := idgen.New("reader-") + "@example.test"
	invite, err := db.repo.Invite(t.Context(), db.workspaceID, db.users[0].ID, email, "member", nil)
	if err != nil {
		t.Fatal(err)
	}
	reader := authClient(t)
	base := host.URL + "/api"
	signup := map[string]string{"name": "Reader", "email": email, "password": scalePassword, "invitationToken": invite.Token}
	registered := authRequest[struct{ User domain.User }](t, reader, "POST", base+"/auth/register", signup, "", 201)
	db.users = append(db.users, registered.User)
	var query url.Values
	for _, resend := range []bool{false, true} {
		if resend {
			authRequest[any](t, reader, "POST", base+"/auth/resend-verification", map[string]string{"email": email, "invitationToken": invite.Token}, "", 200)
		}
		messages := sink.take()
		if len(messages) != 1 {
			t.Fatalf("got %d verification messages", len(messages))
		}
		words := strings.Fields(messages[0].text)
		link, err := url.Parse(words[len(words)-1])
		if err != nil || link.Path != "/verify-email" || link.Query().Get("returnTo") != "/invite/"+invite.Token {
			t.Fatal("verification mail did not return to the invitation")
		}
		query = link.Query()
	}
	authRequest[any](t, reader, "POST", base+"/auth/verify-email", map[string]string{"token": query.Get("token")}, "", 200)
	authRequest[any](t, reader, "POST", base+"/auth/login", map[string]string{"email": query.Get("email"), "password": scalePassword}, "", 200)
	membership := authRequest[domain.WorkspaceMembership](t, reader, "POST", base+"/invitations/accept", map[string]string{"token": strings.TrimPrefix(query.Get("returnTo"), "/invite/")}, "", 200)
	opened := authRequest[domain.Bootstrap](t, reader, "GET", base+"/bootstrap", nil, membership.Workspace.URLKey, 200)
	if opened.Workspace.ID != db.workspaceID || opened.Viewer.ID != registered.User.ID {
		t.Fatal("expected the new member in the invited workspace")
	}
}
