package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestChatDMReplyIndependentOutputLifetime(t *testing.T) {
	for _, mode := range []string{"completed", "caller-closed", "coordination-canceled", "platform-final", "account-unavailable"} {
		t.Run(mode, func(t *testing.T) {
			f, database, _ := chatFixture(t)
			view, err := database.repo.BoundedMetadataViewForWorkspacesForTesting(t.Context(), database.key)
			if err != nil {
				t.Fatal(err)
			}
			f.s.store = view
			outer, closeOuter := beginMetadataOutputReads(t.Context())
			defer closeOuter()
			outerScope := outer.Value(requestResourceReadsKey{}).(*requestResourceReads)
			var outerClosed atomic.Int32
			if !registerRequestReadClose(outer, func() { outerClosed.Add(1) }) {
				t.Fatal("missing caller control owner")
			}
			parent, cancelParent := context.WithCancel(outer)
			defer cancelParent()
			coordination, cancelCoordination := context.WithCancel(t.Context())
			defer cancelCoordination()
			f.s.coordinationContext = coordination
			var previous *requestResourceReads
			replies := 1
			if mode == "completed" {
				replies = 2
			}
			for index := range replies {
				payload, err := json.Marshal(chatDMReplyJob{
					Command: chatInboundCommand{OpenID: f.identity.OpenID, ChatID: chatDMTestChat, MessageID: idgen.New("sw171-message-")},
					UserID:  f.identity.UserID, Workspace: database.key, ThreadKey: idgen.New("sw171-thread-"),
					Final: &chatDMReplyView{Status: "done", Text: "Stored SW171 reply"},
				})
				if err != nil {
					t.Fatal(err)
				}
				job := domain.ChatJob{
					ID: idgen.New("sw171-job-"), WorkspaceKey: database.key, ConnectionID: f.record.ConnectionID,
					Kind: chatDMReplyJobKind, DedupKey: idgen.New("sw171-dedup-"), Payload: payload,
				}
				if added, err := database.repo.EnqueueChatJob(t.Context(), job); err != nil || !added {
					t.Fatal("enqueue reply", added, err)
				}
				reached, release := make(chan context.Context, 1), make(chan struct{})
				var releaseOnce, captureOnce sync.Once
				unblock := func() { releaseOnce.Do(func() { close(release) }) }
				// Cleanup must unblock a platform call before joining the actual
				// reply goroutine, including when a test assertion fails.
				t.Cleanup(func() {
					cancelCoordination()
					unblock()
					chatDMReplies.Wait()
				})
				var mu sync.Mutex
				var scope *requestResourceReads
				var closes atomic.Int32
				finishSQL, releaseSQL, healthSQL := 0, 0, 0
				transport := http.DefaultTransport
				http.DefaultTransport = chatWorkflowTransport(func(request *http.Request) (*http.Response, error) {
					message := strings.Contains(request.URL.Path, "/im/v1/messages") &&
						(request.Method == http.MethodPost || request.Method == http.MethodPatch)
					if !message {
						return transport.RoundTrip(request)
					}
					current, _ := request.Context().Value(requestResourceReadsKey{}).(*requestResourceReads)
					if current == nil || current == outerScope || current == previous {
						t.Error("async reply borrowed its caller or previous reply owner")
					}
					captureOnce.Do(func() {
						mu.Lock()
						scope = current
						mu.Unlock()
						if !registerRequestReadClose(request.Context(), func() {
							if request.Context().Err() == nil {
								t.Error("reply owner closed before its delivery context was canceled")
							}
							closes.Add(1)
						}) {
							t.Error("reply owner refused output during delivery")
						}
						reached <- request.Context()
						<-release
					})
					if current != nil {
						current.mu.Lock()
						closed := current.closed
						current.mu.Unlock()
						if closed || closes.Load() != 0 {
							t.Error("reply output closed while platform delivery was active")
						}
					}
					if mode == "coordination-canceled" {
						return nil, context.Canceled
					}
					if mode == "account-unavailable" {
						return chatTestResponse(http.StatusBadRequest, `{"code":230013}`), nil
					}
					if mode == "platform-final" {
						return chatTestResponse(http.StatusBadRequest, `{"code":230001}`), nil
					}
					return transport.RoundTrip(request)
				})
				t.Cleanup(func() { http.DefaultTransport = transport })
				observed := store.WithSQLStatementObserver(parent, func(query string) {
					mu.Lock()
					defer mu.Unlock()
					if scope == nil {
						return
					}
					finish := strings.HasPrefix(query, "UPDATE chat_jobs SET status=?")
					release := strings.HasPrefix(query, "DELETE FROM chat_reply_leases")
					health := strings.Contains(query, "FROM chat_integrations")
					if mode == "account-unavailable" {
						// This refusal belongs to the linked account alone.
						if health {
							t.Error("account refusal reached integration health")
						}
						health = strings.HasPrefix(query, "UPDATE chat_identities SET payload=?")
					}
					if !finish && !release && !health {
						return
					}
					if finish {
						finishSQL++
					}
					if release {
						releaseSQL++
					}
					if health {
						healthSQL++
					}
					scope.mu.Lock()
					closed := scope.closed
					scope.mu.Unlock()
					if closed || closes.Load() != 0 {
						t.Error("reply output closed before health/finish/release SQL", query)
					}
				})
				if err := f.s.startChatDMReplyJobs(observed, database.key); err != nil {
					unblock()
					chatDMReplies.Wait()
					t.Fatal("start async reply", err)
				}
				var delivery context.Context
				select {
				case delivery = <-reached:
				case <-time.After(10 * time.Second):
					t.Fatal("queued reply did not reach platform delivery")
				}
				if mode == "caller-closed" {
					cancelParent()
					closeOuter()
					if delivery.Err() != nil {
						t.Error("caller cancellation canceled the independent reply")
					}
				}
				if mode == "coordination-canceled" {
					cancelCoordination()
					select {
					case <-delivery.Done():
					case <-time.After(5 * time.Second):
						t.Error("server cancellation did not reach reply delivery")
					}
				}
				if closes.Load() != 0 {
					t.Error("reply owner closed before delivery returned")
				}
				unblock()
				chatDMReplies.Wait()
				http.DefaultTransport = transport
				mu.Lock()
				current, finished, released, health := scope, finishSQL, releaseSQL, healthSQL
				mu.Unlock()
				if current == nil {
					t.Fatal("reply had no independent output owner")
				}
				current.mu.Lock()
				closed := current.closed
				current.mu.Unlock()
				if !closed || closes.Load() != 1 || view.MetadataWorkUsedForTesting() != 0 {
					t.Fatal("reply goroutine retained output after cancellation and heartbeat join", index, closed, closes.Load(), view.MetadataWorkUsedForTesting())
				}
				if registerRequestReadClose(delivery, func() { t.Error("closed reply owner accepted another output") }) {
					t.Error("finished reply accepted another output")
				}
				if mode != "caller-closed" && outerClosed.Load() != 0 {
					t.Error("reply closed its caller owner")
				}
				rows := database.query(t, `SELECT status FROM chat_jobs WHERE id=?`, job.ID)
				var status string
				if !rows.Next() {
					rows.Close()
					t.Fatal("reply job disappeared")
				}
				if err := rows.Scan(&status); err != nil {
					rows.Close()
					t.Fatal(err)
				}
				rows.Close()
				want := "completed"
				if mode == "coordination-canceled" {
					want = "processing"
					if finished != 0 || released != 0 || health != 0 {
						t.Error("canceled reply acknowledged its job", finished, released, health)
					}
				} else {
					if mode == "platform-final" || mode == "account-unavailable" {
						want = "failed"
					}
					if mode == "account-unavailable" {
						identity, err := database.repo.ChatIdentityForUser(t.Context(), database.key, f.record.ConnectionID, f.identity.UserID)
						if err != nil || identity.PersonalDelivery != chatPersonalStateUnavailable {
							t.Errorf("personal delivery=%q err=%v", identity.PersonalDelivery, err)
						}
					}
					if finished != 1 || released != 1 || health == 0 {
						t.Errorf("reply lifecycle finish=%d release=%d health=%d", finished, released, health)
					}
				}
				if status != want {
					t.Error("reply completion status", status, "want", want)
				}
				previous = current
			}
		})
	}
}

func TestChatDMReplyUpdateAttempts(t *testing.T) {
	for _, tc := range []struct {
		name          string
		attempt, code int
		want          string
	}{
		{"temporary", 7, 503, "pending"},
		{"exhausted", 8, 503, "failed"},
		{"cancelled", 8, 503, "failed"},
		{"permanent", 1, 400, "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, db, _ := chatFixture(t)
			ctx := t.Context()
			raw, err := json.Marshal(chatDMReplyJob{
				Command: chatInboundCommand{OpenID: f.identity.OpenID, ChatID: chatDMTestChat, MessageID: "request"},
				UserID:  f.identity.UserID, Workspace: db.key, CardID: "saved-card", Started: true,
				Final: &chatDMReplyView{Status: "done", Text: "Saved answer"},
			})
			if err != nil {
				t.Fatal(err)
			}
			job := domain.ChatJob{ID: idgen.New("reply-"), WorkspaceKey: db.key, ConnectionID: f.record.ConnectionID, Kind: chatDMReplyJobKind, DedupKey: "update", Payload: raw}
			if ok, err := db.repo.EnqueueChatJob(ctx, job); err != nil || !ok {
				t.Fatal("enqueue", ok, err)
			}
			for i := 1; i < tc.attempt; i++ {
				jobs, err := db.repo.ClaimChatJobs(ctx, db.key, job.Kind, 1, time.Now())
				if err != nil || len(jobs) != 1 {
					t.Fatal("claim", i, err)
				}
				if err := db.repo.FinishChatJob(ctx, jobs[0], "pending", time.Now(), ""); err != nil {
					t.Fatal(err)
				}
			}
			transport := http.DefaultTransport
			defer func() { http.DefaultTransport = transport }()
			coordination, cancel := context.WithCancel(ctx)
			defer cancel()
			f.s.coordinationContext = coordination
			updates := 0
			http.DefaultTransport = chatWorkflowTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, "/saved-card") {
					updates++
					if tc.name == "cancelled" {
						cancel()
						<-r.Context().Done()
						return nil, r.Context().Err()
					}
					return chatTestResponse(tc.code, `{"code":230013}`), nil
				}
				return transport.RoundTrip(r)
			})
			err = f.s.startChatDMReplyJobs(ctx, db.key)
			chatDMReplies.Wait()
			if err != nil || updates != 1 {
				t.Fatalf("updates=%d err=%v", updates, err)
			}
			if tc.name == "cancelled" {
				if jobs, err := db.repo.ClaimChatJobs(ctx, db.key, job.Kind, 1, time.Now().Add(2*time.Minute)); err != nil || len(jobs) != 0 {
					t.Fatalf("expired final attempt: %d claims, %v", len(jobs), err)
				}
			}
			rows := db.query(t, "SELECT status,attempts FROM chat_jobs WHERE id=?", job.ID)
			defer rows.Close()
			var status string
			var attempts int
			if !rows.Next() || rows.Scan(&status, &attempts) != nil || status != tc.want || attempts != tc.attempt {
				t.Fatalf("reply status=%s attempts=%d, want %s at %d", status, attempts, tc.want, tc.attempt)
			}
		})
	}
}

func TestChatDMReplyTurnAfterExpiredAttempt(t *testing.T) {
	f, db, _ := chatFixture(t)
	ctx := t.Context()
	enqueue := func(at time.Time) string {
		t.Helper()
		id := idgen.New("reply-")
		raw, err := json.Marshal(chatDMReplyJob{
			Command: chatInboundCommand{OpenID: f.identity.OpenID, ChatID: chatDMTestChat, MessageID: id},
			UserID:  f.identity.UserID, Workspace: db.key, CardID: id, Started: true,
			Final: &chatDMReplyView{Status: "done", Text: "Saved answer"},
		})
		if err != nil {
			t.Fatal(err)
		}
		job := domain.ChatJob{ID: id, WorkspaceKey: db.key, ConnectionID: f.record.ConnectionID, Kind: chatDMReplyJobKind, DedupKey: id, Payload: raw, RunAt: at}
		if ok, err := db.repo.EnqueueChatJob(ctx, job); err != nil || !ok {
			t.Fatal("enqueue", ok, err)
		}
		return id
	}
	at := time.Now().Add(-20 * time.Minute)
	expired := enqueue(at)
	for i := range 8 {
		jobs, err := db.repo.ClaimChatJobs(ctx, db.key, chatDMReplyJobKind, 1, at.Add(time.Duration(i)*2*time.Minute))
		if err != nil || len(jobs) != 1 || jobs[0].Attempts != i+1 {
			t.Fatal("claim", i+1, err)
		}
	}
	ready := enqueue(time.Now().Add(-time.Minute))
	f.s.chatInterrupted.Store(db.key, 3)
	var order []string
	ctx = store.WithSQLStatementArgsObserverForTesting(ctx, func(q string, args []any) {
		if strings.HasPrefix(q, "UPDATE chat_jobs SET status='processing'") {
			order = append(order, args[1].(string))
		}
		if strings.HasPrefix(q, "SELECT id,connection_id,dedup_key,payload,status,attempts") && args[1] == "inbound" {
			order = append(order, "inbound")
		}
	})
	err := f.s.processChatJobs(ctx, db.key)
	chatDMReplies.Wait()
	if err != nil || len(order) != 2 || order[0] != ready || order[1] != "inbound" || len(f.patched) != 1 {
		t.Fatalf("expected reply %s before inbound, got %v, %d updates, error %v", ready, order, len(f.patched), err)
	}
	rows := db.query(t, "SELECT status,attempts FROM chat_jobs WHERE id=?", expired)
	defer rows.Close()
	var status string
	var attempts int
	if !rows.Next() || rows.Scan(&status, &attempts) != nil || status != "failed" || attempts != 8 {
		t.Fatalf("expired reply status=%s attempts=%d", status, attempts)
	}
}

func TestChatDMReplyStreamRefusal(t *testing.T) {
	f, db, _ := chatFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	job := domain.ChatJob{ID: idgen.New("reply-"), WorkspaceKey: db.key, ConnectionID: f.record.ConnectionID, Kind: chatDMReplyJobKind, DedupKey: "stream", Payload: []byte(`{}`)}
	if ok, err := db.repo.EnqueueChatJob(ctx, job); err != nil || !ok {
		t.Fatal("enqueue", ok, err)
	}
	jobs, err := db.repo.ClaimChatJobs(ctx, db.key, job.Kind, 1, time.Now())
	if err != nil || len(jobs) != 1 {
		t.Fatal("claim", err)
	}
	dm := chatDMRequest{record: f.record, identity: f.identity, target: chatDMTarget{Workspace: db.key}, command: chatInboundCommand{OpenID: f.identity.OpenID}, job: jobs[0]}
	lease := &chatDMReplyLease{s: f.s, ctx: ctx, cancel: cancel, job: jobs[0], payload: chatDMReplyJob{Started: true, CardID: "card"}}
	r := &chatDMReply{s: f.s, dm: dm, lease: lease, cardID: "card", text: "Working", wake: make(chan struct{}, 1)}
	transport := http.DefaultTransport
	defer func() { http.DefaultTransport = transport }()
	updates := 0
	http.DefaultTransport = chatWorkflowTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPatch {
			return transport.RoundTrip(req)
		}
		updates++
		r.mu.Lock()
		r.finished = true
		r.mu.Unlock()
		r.poke()
		return chatTestResponse(http.StatusBadRequest, `{"code":230013}`), nil
	})
	r.poke()
	r.follow(ctx, make(chan struct{}))
	if updates != 1 || !chatUnavailableToUser(r.deliveryErr) {
		t.Fatalf("updates=%d error=%v", updates, r.deliveryErr)
	}
}

func TestChatDMWorkerRefusalReleasesThread(t *testing.T) {
	f, db, session := savedWorkerCard(t)
	setStatus := func(status string) error {
		return db.repo.MutateAgentConversation(t.Context(), db.key, session.UserID, session.ID, "agent.message_updated", nil, false, func(current *domain.AgentSession) (*domain.AgentActivity, error) {
			current.Messages[1].Status = status
			return nil, nil
		})
	}
	personalCheck(t, setStatus(agentMessageStreaming))
	id := store.ChatRecordID(f.record.ConnectionID, "saved")
	reader := replayLimitDB(t, db)
	coordination, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	f.s.coordinationContext = coordination
	transport := http.DefaultTransport
	updates := 0
	mockChatTransport(t, func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPatch {
			return transport.RoundTrip(req)
		}
		updates++
		var held int
		if err := reader.QueryRow("SELECT COUNT(*) FROM chat_reply_leases WHERE job_id=?", id).Scan(&held); err != nil || held != 1 {
			t.Errorf("leases during delivery=%d err=%v", held, err)
		}
		// The worker settles after the first update began. No second send
		// should be needed to release the session.
		if err := setStatus(""); err != nil {
			t.Error(err)
			cancel()
		}
		return chatTestResponse(http.StatusBadRequest, `{"code":230001}`), nil
	})
	err := f.s.startChatDMReplyJobs(t.Context(), db.key)
	chatDMReplies.Wait()
	personalCheck(t, err)
	var status string
	var remaining int
	personalCheck(t, reader.QueryRow("SELECT status,(SELECT COUNT(*) FROM chat_reply_leases WHERE job_id=chat_jobs.id) FROM chat_jobs WHERE id=?", id).Scan(&status, &remaining))
	if updates != 1 || status != "failed" || remaining != 0 {
		t.Fatalf("updates=%d status=%s leases=%d", updates, status, remaining)
	}
}
