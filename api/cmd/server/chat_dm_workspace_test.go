package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

func TestChatDMReplyKeepsDestinationWorkspace(t *testing.T) {
	for _, stage := range []string{"queued", "before run", "before update", "retry", "legacy"} {
		t.Run(stage, func(t *testing.T) {
			f, db, _ := chatFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx, closeReads := beginMetadataOutputReads(ctx)
			defer closeReads()
			owner := store.ContextWithActor(ctx, db.bootstrap(t).Viewer)
			key := db.key + "-target"
			link := func(name string) domain.Workspace {
				t.Helper()
				data, err := db.repo.CreateWorkspace(owner, name, key, "us")
				personalCheck(t, err)
				db.workspaces = append(db.workspaces, key)
				record := f.record
				record.WorkspaceKey = key
				record.ConnectionID += name
				record.AppID += name
				personalCheck(t, db.repo.PutChatIntegration(ctx, record))
				personalCheck(t, db.repo.PutChatIdentity(ctx, key, record.ConnectionID, f.identity))
				return data.Workspace
			}
			original := link("first")
			replace := func() {
				t.Helper()
				renamed := original
				renamed.URLKey = key + "-moved"
				write, scope := store.WithColdScope(ctx, "PATCH /api/workspaces/{workspaceKey}")
				defer scope.Close()
				_, err := db.repo.UpdateWorkspace(write, key, renamed)
				personalCheck(t, err)
				db.workspaces[len(db.workspaces)-1] = renamed.URLKey
				if link("second").ID == original.ID {
					t.Fatal("expected a new destination")
				}
			}

			command := chatInboundCommand{Kind: "dm_message", OpenID: f.identity.OpenID, ChatID: chatDMTestChat, MessageID: "request",
				Values: map[string]json.RawMessage{"messageType": json.RawMessage(`"text"`), "content": json.RawMessage(`"{\"text\":\"What changed?\"}"`)}}
			dm := chatDMRequest{record: f.record, identity: f.identity, command: command, job: domain.ChatJob{DedupKey: f.record.ConnectionID}}
			targets, err := f.s.chatDMTargets(ctx, f.record, f.identity)
			personalCheck(t, err)
			var found bool
			if dm.target, found = chatDMFindTarget(targets, key); !found {
				t.Fatal("missing destination")
			}
			if handled, err := f.s.chatDMAuthorize(ctx, &dm); handled || err != nil {
				t.Fatal("destination not authorized", err)
			}
			personalCheck(t, f.s.chatDMStartReply(ctx, dm, ""))
			jobs, err := db.repo.ClaimChatJobs(ctx, db.key, chatDMReplyJobKind, 1, time.Now())
			if err != nil || len(jobs) != 1 {
				t.Fatal("claim", len(jobs), err)
			}
			l := &chatDMReplyLease{s: f.s, ctx: ctx, cancel: cancel, job: jobs[0]}
			personalCheck(t, json.Unmarshal(l.job.Payload, &l.payload))
			if l.payload.Workspace != key {
				t.Fatal("unexpected reply destination", l.payload.Workspace)
			}
			if stage == "retry" {
				l.payload.Final = &chatDMReplyView{Status: "interrupted", Retry: "retry"}
				personalCheck(t, l.update(nil, "", nil))
				replace()
				click := chatInboundCommand{OpenID: command.OpenID, ChatID: command.ChatID, MessageID: "card", ActionID: "retry"}
				action := chatDMAction{Kind: "dm_retry", OpenID: click.OpenID, PersonalChatID: click.ChatID, PersonalMessage: click.MessageID, WorkspaceKey: key, ReplyJobID: l.job.ID}
				personalCheck(t, f.s.chatDMCardAction(ctx, f.record, dm.job, click, domain.ChatAction{UserID: f.identity.UserID}, action))
				jobs, err := db.repo.ClaimChatJobs(ctx, db.key, chatDMReplyJobKind, 1, time.Now())
				if err != nil || len(jobs) != 0 {
					t.Fatal("unexpected retry", len(jobs), err)
				}
				return
			}
			if stage == "legacy" {
				// A checkpoint written before replies carried the destination ID.
				l.payload = chatDMReplyJob{Command: command, UserID: f.identity.UserID, Workspace: key, Started: true,
					CardID: "card", Final: &chatDMReplyView{Status: "done", Text: "Saved answer"}}
				personalCheck(t, l.update(nil, "", nil))
				replace()
				personalCheck(t, f.s.processChatDMReplyJob(l))
				if len(f.patched) != 1 || !strings.Contains(f.patched[0]["content"].(string), "Saved answer") || strings.Contains(string(l.job.Payload), `"workspaceId"`) {
					t.Fatal("legacy delivery or checkpoint changed")
				}
				return
			}

			if stage == "queued" {
				replace()
			} else {
				transport := http.DefaultTransport
				mockChatTransport(t, func(r *http.Request) (*http.Response, error) {
					response, err := transport.RoundTrip(r)
					if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/reply") {
						replace()
					}
					return response, err
				})
			}
			if stage == "before update" {
				l.payload.Final = &chatDMReplyView{Status: "done", Text: "Answer"}
			}
			err = f.s.processChatDMReplyJob(l)
			if err != nil && !errors.Is(err, store.ErrAuthForbidden) {
				t.Fatal(err)
			}
			wantPosts := 1
			if stage == "queued" {
				wantPosts = 0
			}
			if l.payload.Started || len(f.sent) != wantPosts || len(f.patched) != 0 {
				t.Fatalf("started=%v posts=%d updates=%d", l.payload.Started, len(f.sent), len(f.patched))
			}
			var saved struct{ WorkspaceID string }
			personalCheck(t, json.Unmarshal(l.job.Payload, &saved))
			if saved.WorkspaceID != original.ID {
				t.Fatal("missing original destination ID")
			}
		})
	}
}
