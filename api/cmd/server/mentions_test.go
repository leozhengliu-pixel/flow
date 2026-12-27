package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"

	"github.com/Deln0r/ygo"
)

type mentionsWork struct {
	ctx        context.Context
	used, peak uint64
	limit      uint64
}

func (w *mentionsWork) admit(cost uint64) (func(), error) {
	if err := w.ctx.Err(); err != nil {
		return nil, err
	}
	if cost > w.limit-w.used {
		return nil, store.ErrMetadataWorkBudget
	}
	w.used += cost
	w.peak = max(w.peak, w.used)
	live := true
	return func() {
		if live {
			live = false
			w.used -= cost
		}
	}, nil
}

func TestMentionDifferential(t *testing.T) {
	former := "sw189-former"
	state := mentioningCollaborationState(former)
	pending, err := base64.StdEncoding.DecodeString(state)
	if err != nil {
		t.Fatal(err)
	}
	doc := ygo.NewDoc()
	fragment := ygo.NewXmlFragment(doc, "prosemirror")
	txn := doc.WriteTxn()
	mention := fragment.InsertXmlElement(txn, 0, "mention")
	mention.SetAttribute(txn, "id", former)
	mention.SetAttribute(txn, "mentionType", "user")
	txn.Commit()
	txn = doc.WriteTxn()
	fragment.Delete(txn, 0, 1)
	txn.Commit()
	deleted := base64.StdEncoding.EncodeToString(ygo.EncodeStateAsUpdate(doc))
	for _, test := range []struct {
		name, before, after string
		data                any
		updates             [][]byte
		want                error
	}{
		{name: "new", after: state, want: errFormerMemberMention},
		{name: "retained-state", before: state, after: state},
		{name: "retained-rich", data: mentioningDocument("before", former), after: state},
		{name: "retained-raw", data: json.RawMessage(fmt.Sprintf(`{"type":"mention","attrs":{"id":%q,"mentionType":"user"}}`, former)), after: state},
		{name: "retained-pending", updates: [][]byte{pending}, after: state},
		{name: "old-invalid", before: "invalid", after: state, want: errFormerMemberMention},
		{name: "new-invalid", after: "invalid", want: errInvalid},
		{name: "queued-invalid", updates: [][]byte{{255}}, after: state, want: errInvalid},
		{name: "deleted-history", after: deleted},
		{name: "empty"},
	} {
		t.Run(test.name, func(t *testing.T) {
			original := domain.Bootstrap{
				FormerMembers:        func() map[string]bool { return map[string]bool{former: true} },
				CollaborationUpdates: func(string) ([][]byte, error) { return test.updates, nil },
			}
			old := refuseFormerMemberStateMentions(&original, test.data, test.before, test.after, "document")
			work := &mentionsWork{ctx: t.Context(), limit: 256 << 20}
			bounded := original
			bounded.CollaborationWork = func() domain.CollaborationWork {
				return domain.CollaborationWork{Context: work.ctx, Admit: work.admit}
			}
			got := refuseFormerMemberStateMentions(&bounded, test.data, test.before, test.after, "document")
			if (old == nil) != (got == nil) || old != nil && old.Error() != got.Error() {
				t.Fatalf("legacy=%v bounded=%v", old, got)
			}
			if test.want != nil && !errors.Is(got, test.want) {
				t.Fatalf("got %v want %v", got, test.want)
			}
			if work.used != 0 {
				t.Fatalf("document check retained %d bytes", work.used)
			}
			t.Logf("peak admitted=%d", work.peak)
		})
	}
}

func TestContentStatePermissions(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	state := mentioningCollaborationState(f.data.Viewer.ID)
	users := []domain.User{f.data.Viewer, f.principals[1].user, f.principals[2].user, f.principals[3].user, f.principals[4].user}
	keys := []*domain.APIKey{
		nil,
		{ID: "sw189-unrestricted", Scopes: []string{"read", "write", "admin"}},
		{ID: "sw189-empty", Scopes: []string{"read", "write", "admin"}, TeamRestriction: "selected", TeamIDs: []string{}},
		{ID: "sw189-selected", Scopes: []string{"read", "write", "admin"}, TeamRestriction: "selected", TeamIDs: []string{f.public}},
	}
	// The guest has a viewer grant on the private issue. The inherited
	// member can edit the private issue but has only public-team visibility.
	publicStatus := []int{200, 200, 200, 200, 403}
	privateStatus := []int{404, 200, 404, 403, 200}
	var cases []scaleIssueUpdateCase
	for principal, user := range users {
		for credential, key := range keys {
			for _, issue := range []string{f.triage.ID, f.hidden.ID} {
				code := publicStatus[principal]
				if issue == f.hidden.ID {
					code = privateStatus[principal]
				}
				if credential == 2 || credential == 3 && issue == f.hidden.ID {
					code = http.StatusNotFound
				}
				cases = append(cases, scaleIssueUpdateCase{
					name: fmt.Sprintf("principal-%d/key-%d/%s", principal, credential, issue),
					user: user, key: key, issue: issue, body: map[string]any{"contentState": state}, code: code,
				})
			}
		}
	}
	cases = append(cases, scaleIssueUpdateCase{
		name: "old-identifier", user: f.data.Viewer, issue: f.triage.ID, patchIdentifier: "OLD-CONTENT-1",
		body: map[string]any{"contentState": state}, code: http.StatusOK,
		edit: func(issue *domain.Issue) {
			issue.PreviousIdentifiers = append(issue.PreviousIdentifiers, "OLD-CONTENT-1")
		},
	})
	f.runCases(t, cases)
}

func TestMentionFailureIsNotInvalidOldState(t *testing.T) {
	state := mentioningCollaborationState("former")
	for _, failure := range []error{store.ErrMetadataWorkBudget, context.Canceled} {
		t.Run(failure.Error(), func(t *testing.T) {
			data := domain.Bootstrap{FormerMembers: func() map[string]bool { return map[string]bool{"former": true} }}
			data.CollaborationWork = func() domain.CollaborationWork {
				return domain.CollaborationWork{
					Context: t.Context(),
					Admit:   func(uint64) (func(), error) { return nil, failure },
				}
			}
			if err := refuseFormerMemberRichMentions(&data, nil, state, mentioningDocument("before", "former"), ""); !errors.Is(err, failure) {
				t.Fatalf("old-state work failure treated as malformed: %v", err)
			}
		})
	}
}

func TestContentStateRouteDifferential(t *testing.T) {
	f := scaleIssueUpdateSetup(t)
	former := mentioningCollaborationState(f.former.ID)
	active := mentioningCollaborationState(f.data.Viewer.ID)
	f.runCases(t, []scaleIssueUpdateCase{
		{name: "content-state-new-former", user: f.data.Viewer, issue: f.triage.ID, body: map[string]any{"contentState": former}, code: 400},
		{name: "content-state-active", user: f.data.Viewer, issue: f.triage.ID, body: map[string]any{"contentState": active}, code: 200},
		{name: "content-state-retained", user: f.data.Viewer, issue: f.triage.ID, body: map[string]any{"contentState": former}, code: 200, edit: func(issue *domain.Issue) {
			issue.DocumentContent = &domain.DocumentContent{ID: "document_content_" + issue.ID, ContentState: former}
		}},
		{name: "content-state-malformed", user: f.data.Viewer, issue: f.triage.ID, body: map[string]any{"contentState": "invalid"}, code: 400},
	})
	f.runBatchCases(t, []scaleIssueBatchCase{
		{name: "content-state-active", user: f.data.Viewer, ids: []string{f.triage.ID, f.visible.ID}, update: map[string]any{"contentState": active}, code: 200},
		{name: "content-state-new-former-rollback", user: f.data.Viewer, ids: []string{f.triage.ID, f.visible.ID}, update: map[string]any{"contentState": former}, code: 400},
	})
}

func BenchmarkBoundedMentions(b *testing.B) {
	for _, count := range []int{100, 1000} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			ids := make([]string, count)
			for index := range ids {
				ids[index] = fmt.Sprintf("former-%d", index)
			}
			state := mentioningCollaborationState(ids...)
			work := &mentionsWork{ctx: b.Context(), limit: 256 << 20}
			data := domain.Bootstrap{FormerMembers: func() map[string]bool { return map[string]bool{ids[0]: true} }}
			data.CollaborationWork = func() domain.CollaborationWork {
				return domain.CollaborationWork{Context: work.ctx, Admit: work.admit}
			}
			b.ReportAllocs()
			b.SetBytes(int64(len(state)))
			b.ResetTimer()
			for range b.N {
				if err := refuseFormerMemberStateMentions(&data, nil, state, state, ""); err != nil {
					b.Fatal(err)
				}
				if work.used != 0 {
					b.Fatal("document work leaked")
				}
			}
		})
	}
}

func TestErasedMentionLabelsOnSave(t *testing.T) {
	for name, repo := range favoriteTabTestStores(t) {
		t.Run(name, func(t *testing.T) {
			f := newPersonalDataFixture(t, repo, "mentions")
			ws := f.database.key
			issue := f.baseURL + "/api/issues/" + f.issue.ID
			body := func(text, label string) map[string]any {
				return map[string]any{"type": "doc", "content": []any{map[string]any{"type": "paragraph", "content": []any{
					map[string]any{"type": "text", "text": text},
					mentionAttrs{Kind: "user", ID: f.user.ID, Label: label}.node(),
					mentionAttrs{Kind: "user", ID: f.database.users[0].ID, Label: " Editor & reviewer "}.node(),
				}}}}
			}
			original := body("Before", f.user.DisplayName)
			comment := authRequest[domain.Comment](t, f.admin, http.MethodPost, issue+"/comments", map[string]any{"body": "Before", "bodyData": original}, ws, http.StatusCreated)
			authRequest[domain.Issue](t, f.admin, http.MethodPatch, issue, map[string]any{"description": "Before", "descriptionData": original}, ws, http.StatusOK)
			doc := authRequest[domain.Document](t, f.admin, http.MethodPost, f.baseURL+"/api/documents", map[string]any{"title": "Mentions", "content": "Before", "contentData": original}, ws, http.StatusCreated)
			document := f.baseURL + "/api/documents/" + doc.ID
			authRequest[map[string]string](t, f.admin, http.MethodPost, f.baseURL+"/api/workspaces/"+ws+"/members/"+f.user.ID+"/erase", map[string]string{"confirmation": f.user.Email}, ws, http.StatusOK)

			edited := body("After", f.user.DisplayName)
			state, err := json.Marshal(edited)
			if err != nil {
				t.Fatal(err)
			}
			authRequest[domain.Comment](t, f.admin, http.MethodPatch, issue+"/comments/"+comment.ID, map[string]any{"body": "After", "bodyData": edited}, ws, http.StatusOK)
			authRequest[domain.Issue](t, f.admin, http.MethodPatch, issue, map[string]any{"description": "After", "descriptionData": edited, "descriptionState": string(state)}, ws, http.StatusOK)
			authRequest[domain.Document](t, f.admin, http.MethodPatch, document, map[string]any{"content": "After", "contentData": edited}, ws, http.StatusOK)

			detail := issueContext(t, f)
			saved := authRequest[domain.Document](t, f.admin, http.MethodGet, document, nil, ws, http.StatusOK)
			want := body("After", domain.DeletedUserDisplayName)
			t.Run("document", func(t *testing.T) { scaleEqualJSON(t, want, saved.ContentData) })
			t.Run("issue", func(t *testing.T) {
				if detail.Issue.DocumentContent == nil {
					t.Fatal("missing issue content")
				}
				scaleEqualJSON(t, want, detail.Issue.DocumentContent.ContentData)
				var stored map[string]any
				if err := json.Unmarshal([]byte(detail.Issue.DescriptionState), &stored); err != nil {
					t.Fatal(err)
				}
				scaleEqualJSON(t, want, stored)
			})
			t.Run("comment", func(t *testing.T) {
				for _, item := range detail.Comments {
					if item.ID == comment.ID {
						scaleEqualJSON(t, want, item.BodyData)
						return
					}
				}
				t.Fatal("missing edited comment")
			})
		})
	}
}

func TestRetainedMentionLabels(t *testing.T) {
	for _, bounded := range []bool{false, true} {
		t.Run(fmt.Sprintf("bounded=%t", bounded), func(t *testing.T) {
			data := domain.Bootstrap{
				Users:         []domain.User{domain.DeletedUserIdentity("erased"), {ID: "former"}},
				FormerMembers: func() map[string]bool { return map[string]bool{"erased": true, "former": true} },
			}
			if bounded {
				work := &mentionsWork{ctx: t.Context(), limit: 256 << 20}
				data.CollaborationWork = func() domain.CollaborationWork {
					return domain.CollaborationWork{Context: work.ctx, Admit: work.admit}
				}
			}
			body := func(label string) []any {
				return []any{
					map[string]any{"type": "userMention", "userId": "erased", "label": label},
					map[string]any{"type": "mention", "attrs": map[string]any{"id": "erased", "label": label}},
					mentionAttrs{Kind: "issue", ID: "erased", Label: "ABC-1"}.node(),
					mentionAttrs{Kind: "user", ID: "former", Label: " Original label "}.node(),
				}
			}
			after := body("Client label")
			if err := refuseFormerMemberRichMentions(&data, mentioningDocument("Before", "erased", "former"), "", after, ""); err != nil {
				t.Fatal(err)
			}
			scaleEqualJSON(t, body(domain.DeletedUserDisplayName), after)

			// A lookup for this ID would return a deleted identity. The former
			// member list excludes it, so the editor must leave the label alone.
			data.Users = append(data.Users, domain.DeletedUserIdentity("outside"))
			untouched := mentioningDocument("Keep ", "outside")
			state := "  " + string(jsonSnapshot(untouched))
			original := state
			input := domain.IssueUpdateInput{DescriptionData: untouched, DescriptionState: &state}
			if err := refuseNewFormerMemberDescriptionMentions(&data, nil, input); err != nil {
				t.Fatal(err)
			}
			scaleEqualJSON(t, mentioningDocument("Keep ", "outside"), untouched)
			if state != original {
				t.Fatal("description state changed without a former member mention")
			}
		})
	}
}
