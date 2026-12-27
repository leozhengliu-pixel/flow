package main

import (
	"io"
	"net/url"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestTeammateDownloadsFileFromIssueDetail(t *testing.T) {
	db := newScaleDatabase(t)
	base := accountWorkspaceServer(t, db)
	author := db.login(t, base, db.users[0])
	reader := db.login(t, base, db.users[1])
	issues := base + "/api/issue-records"
	issue := authRequest[domain.Issue](t, author, "POST", issues, map[string]string{"teamId": db.bootstrap(t).Teams[0].ID, "title": "Review the brief"}, db.key, 201)
	file := uploadAuthAttachment(t, author, base, issue.ID, db.key, 201)
	opened := authRequest[domain.Issue](t, reader, "GET", issues+"/"+issue.Identifier, nil, db.key, 200)
	index := slices.IndexFunc(opened.Attachments, func(item domain.Attachment) bool { return item.ID == file.ID })
	if index < 0 {
		t.Fatal("attachment missing from issue detail")
	}
	response, err := reader.Get(base + opened.Attachments[index].URL)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	contents, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != 200 || string(contents) != "private attachment" {
		t.Fatalf("download status %d, bytes %d, err %v", response.StatusCode, len(contents), err)
	}
}

func TestMentionedMemberOpensCommentFromInbox(t *testing.T) {
	db := newScaleDatabase(t)
	base := accountWorkspaceServer(t, db)
	author := db.login(t, base, db.users[0])
	person := db.users[1]
	reader := db.login(t, base, person)
	api := base + "/api"
	issue := authRequest[domain.Issue](t, author, "POST", api+"/issue-records", map[string]string{"teamId": db.bootstrap(t).Teams[0].ID, "title": "Review schedule"}, db.key, 201)
	comment := authRequest[domain.Comment](t, author, "POST", api+"/issues/"+issue.ID+"/comments", map[string]any{"body": "Please review", "bodyData": mentioningDocument("Please review ", person.ID)}, db.key, 201)
	inbox := authRequest[domain.NotificationList](t, reader, "GET", api+"/notifications", nil, db.key, 200)
	for _, notice := range inbox.Notifications {
		if notice.Category != "mentions" || notice.CommentID != comment.ID || notice.RecipientID != person.ID {
			continue
		}
		data := &domain.Bootstrap{Issues: []domain.Issue{issue}}
		root := base + "/" + db.key
		mail, mailErr := notificationSummary(data, root, notice)
		chat, chatErr := chatPersonalSummary(chatLanguageEnglish, "UTC", data, root, notice)
		if mailErr != nil || chatErr != nil {
			t.Fatalf("mail: %v, chat: %v", mailErr, chatErr)
		}
		for _, link := range []string{mail.URL, chat.URL} {
			page, err := url.Parse(link)
			if err != nil || page.Fragment != "comment-"+comment.ID || !strings.HasPrefix(page.Path, "/"+db.key+"/issue/") {
				t.Fatal("mention link does not name the comment")
			}
			identifier := strings.TrimPrefix(page.Path, "/"+db.key+"/issue/")
			opened := authRequest[domain.Issue](t, reader, "GET", api+"/issue-records/"+url.PathEscape(identifier), nil, db.key, 200)
			if opened.ID != issue.ID {
				t.Fatal("mention link opened a different issue")
			}
		}
		history := authRequest[store.IssueHistory](t, reader, "GET", api+"/issue-records/"+notice.IssueID+"/history", nil, db.key, 200)
		if !slices.ContainsFunc(history.Comments, func(item domain.Comment) bool { return item.ID == notice.CommentID && item.Body == comment.Body }) {
			t.Fatal("comment missing at the inbox destination")
		}
		return
	}
	t.Fatal("mention missing from recipient inbox")
}

func TestEmailPreferenceControlsNewMentionMail(t *testing.T) {
	db := newScaleDatabase(t)
	base := accountWorkspaceServer(t, db)
	author := db.login(t, base, db.users[0])
	person := db.users[1]
	reader := db.login(t, base, person)
	api := base + "/api"
	mailer, sink := newSinkMailer(t)
	sender := &server{store: db.repo, mailer: mailer}
	preferences := authRequest[domain.NotificationPreferences](t, reader, "GET", api+"/notification-preferences", nil, db.key, 200)
	preferences.EmailFormat = "immediate"
	for _, enabled := range []bool{false, true, false} {
		preferences.Email.Enabled = enabled
		authRequest[any](t, reader, "PATCH", api+"/notification-preferences", preferences, db.key, 200)
		issue := authRequest[domain.Issue](t, author, "POST", api+"/issue-records", map[string]string{"teamId": db.bootstrap(t).Teams[0].ID, "title": "Schedule"}, db.key, 201)
		authRequest[domain.Comment](t, author, "POST", api+"/issues/"+issue.ID+"/comments", map[string]any{"body": "Please review", "bodyData": mentioningDocument("Please review ", person.ID)}, db.key, 201)
		sender.dispatchNotificationEmails(t.Context(), db.key)
		got := subjectsTo(t, sink.take(), person.Email)
		if len(got) != 0 && !enabled || enabled && len(got) != 1 {
			t.Fatalf("email enabled=%t, received %d messages", enabled, len(got))
		}
	}
}
