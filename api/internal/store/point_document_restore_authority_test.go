package store

import "testing"

// A credential can resolve to the same member as a browser session while
// imposing additional restrictions. Only a matching user audit may use
// the session restore fence. Otherwise leave the ordinary writer in charge.
func TestPointDocumentRestoreCredentials(t *testing.T) {
	peer, view, workspace := pointRestoreFixture(t)
	actor := peer.data.Viewer
	for _, tc := range []struct {
		name, kind, credential, user string
		want                         bool
	}{
		{"session", AuditActorUser, actor.ID, actor.ID, true},
		{"key", AuditActorAPIKey, "key", actor.ID, false},
		{"oauth", AuditActorOAuthApp, "client", actor.ID, false},
		{"other-user", AuditActorUser, actor.ID, "another", false},
		{"other-actor", AuditActorUser, "another", actor.ID, false},
		{"unknown", "", "", actor.ID, false},
		{"missing-user", AuditActorUser, actor.ID, "", false},
		{"missing-actor", AuditActorUser, "", actor.ID, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := WithAuditRequest(ContextWithActor(t.Context(), actor), AuditRequest{ActorType: tc.kind, ActorID: tc.credential, UserID: tc.user})
			source, err := view.retainMetadataLogicalSource(ctx, workspace)
			if err != nil {
				t.Fatal(err)
			}
			owner := &ResourceRead{store: view, source: source}
			defer owner.Close()
			if err := owner.reserve(ctx, 128<<10); err != nil {
				t.Fatal(err)
			}
			profile := &portfolioDocumentImage{ref: restorePeerEntryID, restore: &portfolioDocumentRestore{}}
			f, err := view.beginDocumentRestore(ctx, owner, workspace, profile)
			if f != nil {
				defer f.entry.source.Release()
			}
			if err != nil || (f != nil) != tc.want {
				t.Fatalf("point restore=%v want=%v err=%v", f != nil, tc.want, err)
			}
		})
	}
}
