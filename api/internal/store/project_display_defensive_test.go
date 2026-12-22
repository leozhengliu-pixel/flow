package store

import (
	"testing"
	"time"

	"flow/api/internal/domain"
)

// Contradictory identities are not proof of attribution. Keep an existing
// response reference rather than repairing it from the request's principal.
func TestProjectDisplayDefensiveIdentity(t *testing.T) {
	for _, tc := range []string{"deleted-actor", "deleted-reference", "stored-creator", "response-creator"} {
		t.Run(tc, func(t *testing.T) {
			before, next, _ := displayReceiptInput(t)
			response := next.Projects[0]
			switch tc {
			case "deleted-actor":
				next.Users[0].Deleted = true
			case "deleted-reference":
				next.Projects[0].Creator.Deleted = true
			case "stored-creator":
				next.Projects[0].CreatorID = "another"
			case "response-creator":
				response.CreatorID = "another"
			}
			changes, _, err := scaleRecordChanges(t.Context(), nil, before, next)
			if err != nil || len(changes) != 2 {
				t.Fatalf("delta count=%d error=%v", len(changes), err)
			}
			if changes[0].field == "users" {
				changes[0], changes[1] = changes[1], changes[0]
			}
			actor := next.Users[0]
			_, plan := WithPostCommitPlan(t.Context(), "project.updated")
			plan.projectDisplay = scopedProjectDisplay("ws", response.ID, actor, &next, changes)
			plan.ApplyProjectDisplay("ws", actor.ID, &response)
			if response.Creator == nil || response.Creator.DisplayName != "before" {
				t.Error("unconfirmed creator received a new display name")
			}
		})
	}
}

// If callers receive mutable response references, mutating one of them
// must not change the other role or the callback's original references.
func TestProjectDisplayDefensiveOwnership(t *testing.T) {
	before, next, _ := displayReceiptInput(t)
	actor, p := next.Users[0], next.Projects[0]
	at := time.Unix(1, 0).UTC()
	p.Lead.AppScopes = []string{"read"}
	p.Lead.AppTeamIDs = []string{"one"}
	p.Lead.OutOfOfficeUntil = &at
	changes, _, err := scaleRecordChanges(t.Context(), nil, before, next)
	if err != nil || len(changes) != 2 {
		t.Fatalf("delta count=%d error=%v", len(changes), err)
	}
	if changes[0].field == "users" {
		changes[0], changes[1] = changes[1], changes[0]
	}
	_, plan := WithPostCommitPlan(t.Context(), "project.updated")
	plan.projectDisplay = scopedProjectDisplay("ws", p.ID, actor, &next, changes)
	response := p
	plan.ApplyProjectDisplay("ws", actor.ID, &response)
	if response.Lead.DisplayName != actor.DisplayName || response.Creator.DisplayName != actor.DisplayName {
		t.Fatal("missing display projection")
	}
	response.Lead.AppScopes[0] = "changed"
	response.Lead.AppTeamIDs[0] = "changed"
	*response.Lead.OutOfOfficeUntil = time.Unix(2, 0).UTC()
	for _, u := range []*domain.User{response.Creator, p.Creator, p.Lead} {
		if u.AppScopes[0] != "read" || u.AppTeamIDs[0] != "one" || u.OutOfOfficeUntil.Unix() != 1 {
			t.Fatal("mutable response fields share callback storage")
		}
	}
}
