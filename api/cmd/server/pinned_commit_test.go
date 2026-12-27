package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
	"flow/api/internal/store"
)

func TestPinnedCommitRaces(t *testing.T) {
	for _, kind := range []pinnedSaveKind{"text", "title", "both"} {
		t.Run(string(kind)+"_before_lock", func(t *testing.T) {
			for _, change := range []string{"logout", "suspend", "private", "team", "role", "mfa", "factor", "feature"} {
				t.Run(change, func(t *testing.T) {
					f := newPinnedRequestFixture(t, "redis")
					ws := f.data.Workspace.URLKey
					peer := openScaleServerTestStore(t, f.config)
					role := "member"
					if change == "role" {
						role = "admin"
					}
					client, member := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Editor", idgen.New("text-race-")+"@example.test", role, f.teamID)
					d := documentSaves{admin: f.admin, host: f.host, workspace: ws, path: "/api/documents/" + f.doc.ID}
					sign, token := d.session(client)
					if change == "factor" || change == "team" || change == "role" {
						if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "workspace.settings_updated", "", nil, func(data *domain.Bootstrap) error {
							if change == "role" {
								data.WorkspaceSettings.EmailAuthEnabled = false
								data.WorkspaceSettings.DisableAdminBypass = false
							} else if change == "factor" {
								data.WorkspaceSettings.RequireTwoFactor = true
							} else {
								for i := range data.Documents {
									if data.Documents[i].ID == f.doc.ID {
										data.Documents[i].Restricted = true
									}
								}
							}
							return nil
						}); err != nil {
							t.Fatal(err)
						}
						if change == "factor" || change == "role" {
							if err := f.repository.SetSessionAuthentication(t.Context(), token, "password", "", true); err != nil {
								t.Fatal(err)
							}
						}
					}
					if err := f.repository.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
						t.Fatal(err)
					}
					before := authRequest[domain.Document](t, client, http.MethodGet, f.host.URL+d.path, nil, ws, http.StatusOK)
					var changed, granted atomic.Bool
					ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
						if strings.Contains(q, "LEFT JOIN auth_sessions s ON s.token_hash=?") {
							granted.Store(true)
						}
					})
					restore := store.SetResidentWriteBeforeCommitForTesting(func() {
						if changed.Swap(true) {
							return
						}
						var err error
						switch change {
						case "logout":
							err = peer.Logout(t.Context(), token)
						case "role":
							err = peer.UpdateMemberRole(t.Context(), f.data.Workspace.ID, member.ID, "member")
						case "team":
							err = peer.SetTeamMembership(t.Context(), f.data.Workspace.ID, f.teamID, member.ID, "member", false)
						case "factor":
							err = peer.SetSessionAuthentication(t.Context(), token, "password", "", false)
						case "suspend":
							err = peer.SuspendMember(t.Context(), f.data.Workspace.ID, member.ID)
						case "private":
							err = peer.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "document.restricted", f.doc.ID, nil, func(data *domain.Bootstrap) error {
								for i := range data.Documents {
									if data.Documents[i].ID == f.doc.ID {
										data.Documents[i].Restricted = true
										data.Documents[i].Permissions = nil
									}
								}
								return nil
							})
						default:
							err = peer.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "workspace.settings_updated", "", nil, func(data *domain.Bootstrap) error {
								if change == "mfa" {
									data.WorkspaceSettings.RequireTwoFactor = true
								} else {
									data.WorkspaceSettings.FeatureFlags = map[string]bool{"documents": false}
								}
								return nil
							})
						}
						if err != nil {
							t.Error(err)
						}
					})
					w := d.save(ctx, sign, kind.body(t, "Must roll back"))
					restore()
					application := f.repository.RecordJournalCapture() == store.RecordJournalCaptureApplication
					want := http.StatusForbidden
					message := "You don't have permission to perform this action"
					var code string
					if change == "logout" {
						want = http.StatusUnauthorized
						message = "Your workspace session has expired"
					} else if application {
						// Retrying the pinned grant reruns admission and returns the sign-in policy's refusal.
						switch change {
						case "role":
							message, code = "Sign in using an authentication method allowed by this workspace", "authentication_method_required"
						case "mfa", "factor":
							message, code = "Verify a second authentication factor to access this workspace", "mfa_required"
						}
					}
					var answer struct{ Error, Code string }
					if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil || answer.Error != message {
						t.Errorf("got %q want %q", answer.Error, message)
					}
					if code != "" && answer.Code != code {
						t.Errorf("got code %q want %q", answer.Code, code)
					}
					if !changed.Load() || w.Code != want || granted.Load() != application {
						t.Fatalf("changed=%t grant=%t status=%d want %d (%s)", changed.Load(), granted.Load(), w.Code, want, w.Body.String())
					}
					db := (&scaleDatabase{config: f.config}).sqlDB(t)
					defer db.Close()
					var raw []byte
					if err := db.QueryRowContext(t.Context(), pinnedRequestRebind(f.config.Driver, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='documents' AND record_key=?`), ws, f.doc.ID).Scan(&raw); err != nil {
						t.Fatal(err)
					}
					var got struct{ Version int64 }
					if err := json.Unmarshal(raw, &got); err != nil || got.Version != before.Version {
						t.Fatalf("stored version %d want %d (%v)", got.Version, before.Version, err)
					}
				})
			}
		})

	}
	// a brand-new enabled webhook created by a peer between the
	// project edit's first read and checkRecipients must never be missed.
	t.Run("receiver_added_mid_edit", func(t *testing.T) {

		for _, mode := range []string{"solo", "redis"} {
			t.Run(mode, func(t *testing.T) {
				f := newPinnedRequestFixture(t, mode)
				ws, wsID := f.data.Workspace.URLKey, f.data.Workspace.ID
				// Keep the split webhooks collection present (_flowCollections.webhooks="array")
				// with a disabled hook so initial fencedWebhookNeeded decides false, and a
				// peer split-record insert moves webhooks without touching workspace_states.
				disabled := f.webhook
				disabled.Enabled = false
				if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "webhook.updated", disabled.ID, nil, func(data *domain.Bootstrap) error {
					data.Webhooks = []domain.Webhook{disabled}
					data.Loops = nil
					data.IntegrationConnections = nil
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if err := f.repository.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
					t.Fatal(err)
				}
				receiver := newWebhookReceiver(t, http.StatusOK)
				addedHook := domain.Webhook{
					ID:              idgen.New("wh-added-"),
					URL:             receiver.server.URL,
					Enabled:         true,
					PayloadVersion:  1,
					ResourceTypes:   []string{"projects"},
					TeamRestriction: "selected",
					TeamIDs:         []string{f.teamID},
				}
				addedRaw, err := json.Marshal(addedHook)
				if err != nil {
					t.Fatal(err)
				}
				afterSeq := f.maxEventSeq(t)
				var injected, locked atomic.Bool
				ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
					if strings.Contains(q, "FROM workspace_metadata_records WHERE workspace_key=? AND field IN ('integrationConnections','loops','webhooks')") {
						locked.Store(true)
						if f.config.Driver != "sqlite" && !strings.HasSuffix(q, "FOR SHARE NOWAIT") {
							t.Error("receiver locks must not wait")
						}
					}
					if strings.Contains(q, "LEFT JOIN metadata_field_versions u") && !injected.Swap(true) {
						db := (&scaleDatabase{config: f.config}).sqlDB(t)
						defer db.Close()
						rebind := func(s string) string { return pinnedRequestRebind(f.config.Driver, s) }
						ins := `INSERT INTO workspace_metadata_records(workspace_key,field,record_key,collection_order,data) VALUES(?,'webhooks',?,1,?)`
						if _, err := db.ExecContext(t.Context(), rebind(ins), ws, addedHook.ID, addedRaw); err != nil {
							t.Errorf("peer insert webhook row: %v", err)
						}
						// Clear any external-write dirty marker (tx_id='') so coverage stays clean while revision moves.
						if _, err := db.ExecContext(t.Context(), rebind(`DELETE FROM record_journal_dirty WHERE tx_id='' AND workspace_key=? AND field='webhooks' AND record_key=?`), ws, addedHook.ID); err != nil {
							t.Errorf("clear peer webhook dirty marker: %v", err)
						}
						bumpMetadataRevision(t, f.config, ws)
					}
				})
				w := f.patch(ctx, "/api/projects/"+f.project.ID, `{"summary":"Summary after peer webhook"}`)
				if !locked.Load() {
					t.Error("missing receiver check after revision change")
				}
				if !injected.Load() || w.Code != http.StatusOK {
					t.Fatalf("injected=%t status=%d body=%s", injected.Load(), w.Code, w.Body.String())
				}
				f.drainEvents(t)
				db := (&scaleDatabase{config: f.config}).sqlDB(t)
				defer db.Close()
				q := func(s string) string { return pinnedRequestRebind(f.config.Driver, s) }
				var prevRaw []byte
				if err := db.QueryRowContext(t.Context(), q(`SELECT COALESCE(previous_values,'') FROM domain_events WHERE workspace_id=? AND event_type='project.updated' AND aggregate_id=? AND seq>? ORDER BY seq DESC LIMIT 1`), wsID, f.project.ID, afterSeq).Scan(&prevRaw); err != nil {
					t.Fatalf("read project.updated previous_values: %v", err)
				}
				if len(prevRaw) == 0 {
					t.Fatal("project.updated missed previous_values after mid-edit webhook creation")
				}
				var deliveries int
				if err := db.QueryRowContext(t.Context(), q(`SELECT COUNT(*) FROM webhook_deliveries WHERE workspace_key=? AND webhook_id=? AND event_type='Project' AND action='update'`), ws, addedHook.ID).Scan(&deliveries); err != nil || deliveries == 0 {
					t.Fatalf("webhook delivery missing for mid-edit webhook: count=%d err=%v", deliveries, err)
				}
			})
		}
	})

	// session revoked or expired on the clock during a project summary
	// edit must still be refused without locking auth_sessions a second time.
	t.Run("session_revoked_and_expired_mid_edit", func(t *testing.T) {

		f := newPinnedRequestFixture(t, "solo")
		ws := f.data.Workspace.URLKey
		editorClient, editorUser := resourceAccessScaleJoin(t, f.scalePlatformFixture, "ProjEd", idgen.New("proj-ed-")+"@example.test", "admin", f.teamID)
		d := documentSaves{admin: f.admin, host: f.host, workspace: ws, path: "/api/projects/" + f.project.ID}
		editorSign, _ := d.session(editorClient)

		// (a) Cross session expiry between the actor lock and the commit check.
		withSessionClock(t, f.config, func(t *testing.T, handler http.Handler) {
			db := (&scaleDatabase{config: f.config}).sqlDB(t)
			defer db.Close()
			q := func(s string) string { return pinnedRequestRebind(f.config.Driver, s) }
			expires := time.Now().Add(900 * time.Millisecond)
			setFixtureSessionExpiry(t, db, f.config.Driver, ws, editorUser.ID, expires)
			var locks int
			var slept atomic.Bool
			var mu sync.Mutex
			expCtx := store.WithSQLStatementObserver(t.Context(), func(query string) {
				if strings.HasPrefix(query, "SELECT expires_at FROM auth_sessions WHERE token_hash=? AND user_id=?") {
					mu.Lock()
					locks++
					mu.Unlock()
				}
				if strings.Contains(query, "INSERT INTO domain_events") && !slept.Swap(true) {
					if !time.Now().Before(expires) {
						t.Error("session expired before the event insert")
					}
					time.Sleep(time.Until(expires) + 100*time.Millisecond)
				}
			})
			// respondMutation maps ErrAuthExpired from authority.CheckDeadline to 400
			// (and ErrAuthForbidden from check() to 403); both refuse the edit without writing.
			if w := d.saveThrough(handler, expCtx, editorSign, `{"summary":"Expired clock"}`); w.Code != http.StatusBadRequest && w.Code != http.StatusForbidden && w.Code != http.StatusUnauthorized {
				t.Fatalf("expired clock edit returned %d, want 400/401/403 (%s)", w.Code, w.Body.String())
			}
			if locks != 1 || !slept.Load() {
				t.Fatalf("locks=%d slept=%t, want 1/true", locks, slept.Load())
			}
			// Read the row directly since the other request has its own installed copy.
			var raw []byte
			if err := db.QueryRowContext(t.Context(), q(`SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?`), ws, f.project.ID).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var project domain.Project
			if err := json.Unmarshal(raw, &project); err != nil || project.Summary != f.project.Summary {
				t.Fatalf("summary after session expiry=%q err=%v", project.Summary, err)
			}
		})

		// (b) Session logged out between preparation and lockActor -> refused.
		editor2Client, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, "ProjEd2", idgen.New("proj-ed2-")+"@example.test", "admin", f.teamID)
		editor2Sign, editor2Token := d.session(editor2Client)
		var loggedOut atomic.Bool
		logoutCtx := store.WithSQLStatementObserver(t.Context(), func(query string) {
			if strings.Contains(query, "LEFT JOIN metadata_field_versions u") && !loggedOut.Swap(true) {
				if err := f.repository.Logout(t.Context(), editor2Token); err != nil {
					t.Errorf("logout mid-edit: %v", err)
				}
			}
		})
		if w := d.save(logoutCtx, editor2Sign, `{"summary":"Logged out"}`); !loggedOut.Load() || (w.Code != http.StatusForbidden && w.Code != http.StatusUnauthorized) {
			t.Fatalf("logout mid-edit: loggedOut=%t status=%d body=%s", loggedOut.Load(), w.Code, w.Body.String())
		}
		got := authRequest[domain.Project](t, f.admin, http.MethodGet, f.host.URL+"/api/projects/"+f.project.ID, nil, ws, http.StatusOK)
		if got.Summary != "" {
			t.Fatalf("refused project edits changed summary to %q", got.Summary)
		}
	})

	// pending checkpoint staged on a document still blocks/folds a
	// document save while an issue edit skips document_checkpoints completely.
	t.Run("checkpoint_mid_save_vs_issue", func(t *testing.T) {

		f := newCheckpointHTTPFixture(t)
		doc := f.create(t, "Doc")
		pending := f.patch(t, f.owner, doc, f.first, http.StatusAccepted)
		if pending.Receipt == "" {
			t.Fatal("expected staged pending checkpoint")
		}
		// (a) A document text save against the checkpointed document must STILL
		// run finishDocumentCheckpoint / checkEditorCheckpoint and refuse with 409
		// without consuming the checkpoint; GET folds it, after which PATCH succeeds.
		authRequest[any](t, f.owner, http.MethodPatch, f.path(doc.ID),
			map[string]any{"title": "Blocked Title"}, f.db.key, http.StatusConflict)
		if head, err := f.db.repo.DocumentCheckpoint(t.Context(), f.db.key, doc.ID); err != nil || head.Receipt != pending.Receipt {
			t.Fatalf("blocked document save altered pending checkpoint: head=%+v err=%v", head, err)
		}
		folded := authRequest[domain.Document](t, f.owner, http.MethodGet, f.path(doc.ID), nil, f.db.key, http.StatusOK)
		if folded.Content != checkpointHTTPBase+" first" {
			t.Fatalf("expected GET to fold pending checkpoint, got %+v", folded)
		}
		saved := authRequest[domain.Document](t, f.owner, http.MethodPatch, f.path(doc.ID),
			map[string]any{"title": "Folded Title"}, f.db.key, http.StatusOK)
		if saved.Title != "Folded Title" || saved.Content != checkpointHTTPBase+" first" {
			t.Fatalf("expected post-fold save to preserve checkpoint content, got %+v", saved)
		}

		// (b) Stage another pending checkpoint and run an issue edit: must run 0
		// document_checkpoints queries and leave the pending checkpoint intact.
		doc2 := f.create(t, "Doc2")
		pending2 := f.patch(t, f.owner, doc2, f.first, http.StatusAccepted)
		meta, ok := f.db.repo.WorkspaceMetadataFields(f.db.key, "teams")
		if !ok || len(meta.Teams) == 0 {
			t.Fatal("missing team in checkpoint fixture")
		}
		issue := authRequest[domain.Issue](t, f.owner, http.MethodPost, f.address+"/api/issue-records",
			map[string]any{"title": "issue", "teamId": meta.Teams[0].ID}, f.db.key, http.StatusCreated)
		cpQueries := 0
		obsCtx := store.WithSQLStatementObserver(t.Context(), func(query string) {
			if strings.Contains(query, "document_checkpoints") {
				cpQueries++
			}
		})
		handler := f.db.handler(t, false)
		ireq := httptest.NewRequestWithContext(obsCtx, http.MethodPatch, f.address+"/api/issue-records/"+issue.ID, strings.NewReader(`{"title":"issue edited"}`))
		ireq.Header.Set("X-Workspace-Key", f.db.key)
		ireq.Header.Set("Content-Type", "application/json")
		ireq.Header.Set("Origin", f.address)
		for _, cookie := range f.owner.Jar.Cookies(ireq.URL) {
			ireq.AddCookie(cookie)
		}
		iw := httptest.NewRecorder()
		handler.ServeHTTP(iw, ireq)
		if iw.Code != http.StatusOK || cpQueries != 0 {
			t.Fatalf("issue edit with pending doc checkpoint: status=%d cpQueries=%d body=%s",
				iw.Code, cpQueries, iw.Body.String())
		}
		if head, err := f.db.repo.DocumentCheckpoint(t.Context(), f.db.key, doc2.ID); err != nil || head.Receipt != pending2.Receipt {
			t.Fatalf("pending checkpoint altered by issue edit: head=%+v err=%v", head, err)
		}
	})

	// multi-family document save (documents + projects + activities +
	// notifications) drains cleanly in one round trip and leaves 0 dirty rows.
	t.Run("multi_family_save_drains_cleanly", func(t *testing.T) {

		f := newPinnedRequestFixture(t, "solo")
		w := f.patch(t.Context(), "/api/documents/"+f.doc.ID, `{"title":"multi","content":"Body 18"}`)
		if w.Code != http.StatusOK {
			t.Fatalf("save returned %d: %s", w.Code, w.Body.String())
		}
		db := (&scaleDatabase{config: f.config}).sqlDB(t)
		defer db.Close()
		var leftover int
		if err := db.QueryRowContext(t.Context(), pinnedRequestRebind(f.config.Driver, `SELECT COUNT(*) FROM record_journal_dirty WHERE workspace_key=?`), f.data.Workspace.URLKey).Scan(&leftover); err != nil || leftover != 0 {
			t.Fatalf("leftover dirty rows=%d err=%v", leftover, err)
		}
	})

	// document modified or member suspended between saveAccessStamp
	// and the single reader transaction falls back or refuses cleanly.
	t.Run("doc_changed_and_member_suspended_before_reader", func(t *testing.T) {

		f := newPinnedRequestFixture(t, "solo")
		ws, wsID := f.data.Workspace.URLKey, f.data.Workspace.ID
		peer := openScaleServerTestStore(t, f.config)

		// (a) Peer edits the document after saveAccessStamp and before reader opens:
		// readSaveDocument hits errMutationCopyStale and falls back to readSaveSnapshot.
		var peerEdited atomic.Bool
		ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "projects.live") && !peerEdited.Swap(true) {
				if err := peer.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "document.updated", f.doc.ID, nil, func(data *domain.Bootstrap) error {
					for i := range data.Documents {
						if data.Documents[i].ID == f.doc.ID {
							data.Documents[i].Content = "Peer body"
							data.Documents[i].Version++
						}
					}
					return nil
				}); err != nil {
					t.Errorf("peer edit doc: %v", err)
				}
			}
		})
		w := f.patch(ctx, "/api/documents/"+f.doc.ID, `{"title":"Title on peer body"}`)
		if !peerEdited.Load() || w.Code != http.StatusOK {
			t.Fatalf("peerEdited=%t status=%d body=%s", peerEdited.Load(), w.Code, w.Body.String())
		}
		var saved domain.Document
		if err := json.Unmarshal(w.Body.Bytes(), &saved); err != nil {
			t.Fatal(err)
		}
		if saved.Title != "Title on peer body" || saved.Content != "Peer body" {
			t.Fatalf("fallback lost peer body: %+v", saved)
		}

		// (b) Member suspended right after saveAccessStamp before readSavePrincipal -> 403.
		if err := f.repository.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
			t.Fatal(err)
		}
		editorClient, editorUser := resourceAccessScaleJoin(t, f.scalePlatformFixture, "SuspEd", idgen.New("susp-ed-")+"@example.test", "member", f.teamID)
		d := documentSaves{admin: f.admin, host: f.host, workspace: ws, path: "/api/documents/" + f.doc.ID}
		editorSign, _ := d.session(editorClient)
		var suspended atomic.Bool
		suspCtx := store.WithSQLStatementObserver(t.Context(), func(q string) {
			if strings.Contains(q, "projects.live") && !suspended.Swap(true) {
				if err := peer.SuspendMember(t.Context(), wsID, editorUser.ID); err != nil {
					t.Errorf("suspend member: %v", err)
				}
			}
		})
		if w := d.save(suspCtx, editorSign, `{"title":"Suspended save"}`); !suspended.Load() || w.Code != http.StatusForbidden {
			t.Fatalf("suspended=%t status=%d want 403 (%s)", suspended.Load(), w.Code, w.Body.String())
		}
	})

	// a peer links a second project to the document between prepare
	// and readSaveCheck; the save check must run the follow-up probes, detect
	// the new reverse link, retry, and update the newly linked project's resource.
	t.Run("reverse_project_link_added_before_read_save_check", func(t *testing.T) {

		f := newPinnedRequestFixture(t, "solo")
		ws := f.data.Workspace.URLKey
		proj2 := authRequest[domain.Project](t, f.admin, http.MethodPost, f.host.URL+"/api/projects",
			map[string]any{"name": "Second project", "teamIds": []string{f.teamID}}, ws, http.StatusCreated)
		if err := f.repository.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
			t.Fatal(err)
		}
		peer := openScaleServerTestStore(t, f.config)
		var linked atomic.Bool
		restore := store.SetResidentWriteBeforeCommitForTesting(func() {
			if linked.Swap(true) {
				return
			}
			if err := peer.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "project.resource_created", proj2.ID, nil, func(data *domain.Bootstrap) error {
				for i := range data.Projects {
					if data.Projects[i].ID == proj2.ID {
						data.Projects[i].Resources = append(data.Projects[i].Resources, domain.ProjectResource{
							ID: f.doc.ID, ProjectID: proj2.ID, Type: "document", Title: f.doc.Title, PinnedTeamIDs: []string{},
						})
					}
				}
				return nil
			}); err != nil {
				t.Errorf("peer add reverse link: %v", err)
			}
		})
		defer restore()

		w := f.patch(t.Context(), "/api/documents/"+f.doc.ID, `{"title":"Renamed With Reverse"}`)
		if !linked.Load() || w.Code != http.StatusOK {
			t.Fatalf("linked=%t status=%d body=%s", linked.Load(), w.Code, w.Body.String())
		}
		db := (&scaleDatabase{config: f.config}).sqlDB(t)
		defer db.Close()
		var proj2Raw []byte
		if err := db.QueryRowContext(t.Context(), pinnedRequestRebind(f.config.Driver, `SELECT data FROM workspace_metadata_records WHERE workspace_key=? AND field='projects' AND record_key=?`), ws, proj2.ID).Scan(&proj2Raw); err != nil {
			t.Fatal(err)
		}
		var storedProj2 domain.Project
		if err := json.Unmarshal(proj2Raw, &storedProj2); err != nil {
			t.Fatal(err)
		}
		for _, res := range storedProj2.Resources {
			if res.ID == f.doc.ID {
				t.Fatalf("orphan reverse-linked project resource was not cleaned up after the save check detected project version change: %+v", storedProj2.Resources)
			}
		}
	})

	// (a) sessionDurationDays shortened between saveAccessStamp and
	// lockEditorSave must refuse the save (401 + clear cookie, no commit);
	// (b) sessionDurationDays lengthened before lockEditorSave must fall back
	// to SQL before calling the session expired and succeed with 200.
	t.Run("session_duration_shortened_and_lengthened", func(t *testing.T) {

		f := newPinnedRequestFixture(t, "solo")
		ws := f.data.Workspace.URLKey
		peer := openScaleServerTestStore(t, f.config)

		// (a) Shortened from 30d to 1d on a 5-day-old session right before lockEditorSave -> 401.
		shortClient, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, "ShortDur", idgen.New("short-dur-")+"@example.test", "member", f.teamID)
		d := documentSaves{admin: f.admin, host: f.host, workspace: ws, path: "/api/documents/" + f.doc.ID}
		shortSign, shortToken := d.session(shortClient)
		if err := f.repository.BackdateSessionForTesting(t.Context(), shortToken, 5*24*time.Hour); err != nil {
			t.Fatal(err)
		}
		if err := f.repository.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
			t.Fatal(err)
		}
		var shortened atomic.Bool
		restoreShort := store.SetResidentWriteBeforeCommitForTesting(func() {
			if shortened.Swap(true) {
				return
			}
			if err := peer.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "workspace.settings_updated", "", nil, func(data *domain.Bootstrap) error {
				data.WorkspaceSettings.SessionDurationDays = 1
				return nil
			}); err != nil {
				t.Errorf("peer shorten sessionDurationDays: %v", err)
			}
		})
		w := d.save(t.Context(), shortSign, `{"title":"Must not commit"}`)
		restoreShort()
		if !shortened.Load() || w.Code != http.StatusUnauthorized || !strings.Contains(w.Header().Get("Set-Cookie"), sessionCookieName+"=;") {
			t.Fatalf("shortened=%t status=%d body=%s", shortened.Load(), w.Code, w.Body.String())
		}
		saved := authRequest[domain.Document](t, f.admin, http.MethodGet, f.host.URL+"/api/documents/"+f.doc.ID, nil, ws, http.StatusOK)
		if saved.Title != "Initial doc" {
			t.Fatalf("expired session committed title %q", saved.Title)
		}

		// (b) Lengthened from 3d to 30d right before lockEditorSave while session
		// becomes 5 days old: cached 3d computes expired, falls back to SQL (30d),
		// retries on settings version conflict, and succeeds with 200.
		if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "workspace.settings_updated", "", nil, func(data *domain.Bootstrap) error {
			data.WorkspaceSettings.SessionDurationDays = 3
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := f.repository.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
			t.Fatal(err)
		}
		longClient, _ := resourceAccessScaleJoin(t, f.scalePlatformFixture, "LongDur", idgen.New("long-dur-")+"@example.test", "member", f.teamID)
		longSign, longToken := d.session(longClient)
		var lengthened atomic.Bool
		restoreLong := store.SetResidentWriteBeforeCommitForTesting(func() {
			if lengthened.Swap(true) {
				return
			}
			if err := peer.BackdateSessionForTesting(t.Context(), longToken, 5*24*time.Hour); err != nil {
				t.Errorf("backdate session: %v", err)
			}
			if err := peer.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "workspace.settings_updated", "", nil, func(data *domain.Bootstrap) error {
				data.WorkspaceSettings.SessionDurationDays = 30
				return nil
			}); err != nil {
				t.Errorf("peer lengthen sessionDurationDays: %v", err)
			}
		})
		w2 := d.save(t.Context(), longSign, `{"title":"Lengthened succeeded"}`)
		restoreLong()
		if !lengthened.Load() || w2.Code != http.StatusOK {
			t.Fatalf("lengthened=%t status=%d body=%s", lengthened.Load(), w2.Code, w2.Body.String())
		}
	})
}

// TestFewerCommitStepsStatementCounts measures exact SQL statements per request

// Make the change after the browser check but before the writer's first
// stamp, so a retry at the final lock cannot hide a stale decision.
func TestPinnedSaveEpoch(t *testing.T) {
	for _, kind := range []pinnedSaveKind{"title", "text"} {
		t.Run(string(kind)+"/missing_after_commit", func(t *testing.T) {
			f := pinnedRequestWorkspace(t, "redis", false)
			var committed atomic.Bool
			f.repository.SetWriteCommitForTesting(t, true, nil, func(tx *sql.Tx) error {
				if err := tx.Commit(); err != nil {
					return err
				}
				committed.Store(true)
				return sql.ErrNoRows
			}, false)
			w := f.patch(t.Context(), "/api/documents/"+f.doc.ID, kind.body(t, "Committed"))
			if !committed.Load() || w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "write_unconfirmed") || strings.Contains(w.Body.String(), sql.ErrNoRows.Error()) || w.Header().Get("Retry-After") != "" {
				t.Fatalf("committed=%t response=%d %s", committed.Load(), w.Code, w.Body)
			}
		})
		for _, change := range []string{"duration", "clock", "expiry", "password_reset", "password_kept", "password_kept_with_other", "password_other", "method", "provider", "factor", "rename", "directory"} {
			t.Run(string(kind)+"/"+change, func(t *testing.T) {
				f := pinnedRequestWorkspace(t, "redis", false)
				ws, id := f.data.Workspace.URLKey, f.data.Workspace.ID
				peer := openScaleServerTestStore(t, f.config)
				stale := f.service.memberDirectoryForWorkspace(t.Context(), id, true)
				client, member := resourceAccessScaleJoin(t, f.scalePlatformFixture, "Editor", idgen.New("epoch-")+"@example.test", "member", f.teamID)
				d := documentSaves{admin: f.admin, host: f.host, workspace: ws, path: "/api/documents/" + f.doc.ID}
				sign, token := d.session(client)
				resetPassword := func(password string) error {
					reset, err := peer.RequestPasswordReset(t.Context(), member.Email)
					if err != nil {
						return err
					}
					return peer.ResetPassword(t.Context(), reset, password)
				}
				var password, kept string
				if change == "password_kept" || change == "password_kept_with_other" || change == "password_other" {
					password = idgen.New("initial-")
					if err := resetPassword(password); err != nil {
						t.Fatal(err)
					}
					login := func() string {
						_, session, err := peer.Login(t.Context(), member.Email, password)
						if err != nil {
							t.Fatal(err)
						}
						return session
					}
					token = login()
					kept = token
					wantSessions := 1
					if change != "password_kept" {
						other := login()
						wantSessions = 2
						if change == "password_other" {
							kept = other
						}
					}
					db := (&scaleDatabase{config: f.config}).sqlDB(t)
					defer db.Close()
					var sessions int
					if err := db.QueryRowContext(t.Context(), pinnedRequestRebind(f.config.Driver, "SELECT COUNT(*) FROM auth_sessions WHERE user_id=?"), member.ID).Scan(&sessions); err != nil || sessions != wantSessions {
						t.Fatalf("before password change: %d sessions, want %d: %v", sessions, wantSessions, err)
					}
					sign = func(r *http.Request) { r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: token}) }
				}
				if change == "factor" {
					if err := f.repository.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "workspace.settings_updated", "", nil, func(data *domain.Bootstrap) error {
						data.WorkspaceSettings.RequireTwoFactor = true
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
				if err := f.repository.SetSessionAuthentication(t.Context(), token, "password", "", true); err != nil {
					t.Fatal(err)
				}
				if err := f.repository.ReloadWorkspaceFromSQLForTesting(t.Context(), ws); err != nil {
					t.Fatal(err)
				}
				epoch, err := f.repository.AuthzEpoch(t.Context(), id)
				if err != nil || epoch == "" {
					t.Fatalf("missing epoch: %v", err)
				}
				key := directoryCacheKey(f.repository, id)
				if change == "directory" {
					if !stale.loaded || stale.epoch == epoch {
						t.Fatal("expected directory from before membership")
					}
					memberDirectories.Store(key, &cachedMemberDirectory{directory: stale, loadedAt: time.Now()})
				}
				var changed, observed, pinned atomic.Bool
				var evidence atomic.Int32
				ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
					if strings.HasPrefix(q, "SELECT provider,issuer,mfa_verified_at FROM auth_session_security") {
						evidence.Add(1)
					}
					if strings.Contains(q, "FROM auth_sessions CROSS JOIN workspace_states") && strings.Contains(q, "workspace_authz_epochs") {
						observed.Store(true)
					}
					if strings.HasPrefix(q, "SELECT created_at,expires_at,user_id FROM auth_sessions WHERE token_hash=?") {
						pinned.Store(true)
					}
					if !strings.Contains(q, "projects.live") || changed.Swap(true) {
						return
					}
					var err error
					switch change {
					case "duration":
						err = peer.BackdateSessionForTesting(t.Context(), token, 365*24*time.Hour)
					case "expiry":
						db := (&scaleDatabase{config: f.config}).sqlDB(t)
						defer db.Close()
						_, err = db.ExecContext(t.Context(), pinnedRequestRebind(f.config.Driver, "UPDATE auth_sessions SET expires_at=? WHERE user_id=?"), time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano), member.ID)
					case "password_reset":
						err = resetPassword(idgen.New("replacement-"))
					case "password_kept", "password_kept_with_other", "password_other":
						err = peer.ChangePassword(t.Context(), member.ID, kept, password, idgen.New("changed-"))
						if err == nil && observed.Load() {
							// Compare before the document save can advance the epoch.
							after, readErr := peer.AuthzEpoch(t.Context(), id)
							if readErr != nil || (after == epoch) != (change == "password_kept") {
								t.Errorf("password change: same epoch=%t: %v", after == epoch, readErr)
							}
						}
					case "method", "provider":
						err = peer.MutateWorkspace(workspaceFixtureContext(t.Context()), ws, "workspace.settings_updated", "", nil, func(data *domain.Bootstrap) error {
							if change == "method" {
								data.WorkspaceSettings.EmailAuthEnabled = false
							} else {
								data.IdentityProviders = []domain.IdentityProvider{{ID: "enforced", Issuer: "https://sso.example.test", Enabled: true, Enforced: true}}
							}
							return nil
						})
					case "factor":
						err = peer.SetSessionAuthentication(t.Context(), token, "password", "", false)
					case "rename":
						err = f.renameWorkspace(t, peer)
					}
					if err != nil {
						t.Error(err)
					}
				})
				if change == "clock" {
					created, err := peer.SessionCreatedAt(t.Context(), token)
					if err != nil {
						t.Fatal(err)
					}
					// Advance only this request's age check at the first writer
					// stamp. No session row or epoch changes between checks.
					end := created.Add(workspaceSessionDuration(f.data.WorkspaceSettings))
					ctx = store.WithSessionDurationClockForTesting(ctx, func() time.Time {
						if changed.Load() {
							return end.Add(time.Second)
						}
						return created
					})
				}
				w := d.save(ctx, sign, kind.body(t, "Check epoch"))
				trigger := f.config.Driver != "sqlite" && f.repository.RecordJournalCapture() == store.RecordJournalCaptureTriggers
				if trigger && pinned.Load() {
					t.Error("expected direct session check")
				}
				if !changed.Load() || observed.Load() != trigger {
					t.Fatalf("stamp=%t session epoch=%t status=%d", changed.Load(), observed.Load(), w.Code)
				}
				want, message := http.StatusForbidden, "You don't have permission to perform this action"
				switch change {
				case "password_kept", "password_kept_with_other":
					if trigger {
						wantReads := int32(2)
						if change == "password_kept" {
							wantReads = 1
						}
						if evidence.Load() != wantReads {
							t.Fatalf("evidence reads=%d want %d", evidence.Load(), wantReads)
						}
					}
					if got := decodeRecorder[domain.Document](t, w, http.StatusOK); got.ID != f.doc.ID || got.Version != f.doc.Version+1 {
						t.Fatalf("kept session saved version %d", got.Version)
					}
					return
				case "duration", "clock", "expiry", "password_reset", "password_other":
					if change == "clock" && f.repository.RecordJournalCapture() == store.RecordJournalCaptureTriggers {
						if _, err := peer.SessionCreatedAt(t.Context(), token); !errors.Is(err, sql.ErrNoRows) {
							t.Errorf("expired session still present: %v", err)
						}
					}
					want, message = http.StatusUnauthorized, "Your workspace session has expired"
				case "rename":
					want, message = http.StatusNotFound, "workspace not found"
				case "directory":
					cached, ok := memberDirectories.Load(key)
					if w.Code != http.StatusOK || !ok || cached.(*cachedMemberDirectory).directory.epoch != epoch || cached.(*cachedMemberDirectory).directory.users[member.ID].ID != member.ID {
						t.Fatalf("directory not refreshed, status=%d", w.Code)
					}
					return
				}
				var body struct{ Error string }
				if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != want || body.Error != message {
					t.Fatalf("got %d %q want %d %q", w.Code, body.Error, want, message)
				}
			})
		}
	}
}

func (f *pinnedRequestFixture) renameWorkspace(t *testing.T, peer *store.SQLiteStore) error {
	ws, next := f.data.Workspace.URLKey, f.data.Workspace
	next.URLKey = strings.ReplaceAll(idgen.New("moved-"), "_", "-")
	if _, err := peer.UpdateWorkspace(workspaceFixtureContext(t.Context()), ws, next); err != nil {
		return err
	}
	for i, old := range f.resources.workspaces {
		if old == ws {
			f.resources.workspaces[i] = next.URLKey
		}
	}
	return nil
}

func TestPinnedDocumentWorkspaceMissing(t *testing.T) {
	for _, tc := range []struct {
		method, change string
	}{
		{http.MethodPost, "rename_before_stamp"},
		{http.MethodPost, "rename_before_lock"},
		{http.MethodPatch, "rename_before_lock"},
		{http.MethodPost, "expire_before_lock"},
		{http.MethodPatch, "expire_before_lock"},
		{http.MethodPatch, "rename_and_expire_before_lock"},
	} {
		t.Run(tc.method+"/"+tc.change, func(t *testing.T) {
			f := pinnedRequestWorkspace(t, "redis", false)
			peer := openScaleServerTestStore(t, f.config)
			beforeStamp := tc.change == "rename_before_stamp"
			expire := strings.Contains(tc.change, "expire")
			var changed, checked atomic.Bool
			change := func() {
				if changed.Swap(true) || !strings.HasPrefix(tc.change, "rename") {
					return
				}
				if err := f.renameWorkspace(t, peer); err != nil {
					t.Error(err)
				}
			}
			ctx := store.WithSQLStatementObserver(t.Context(), func(q string) {
				if beforeStamp && strings.Contains(q, "FROM workspace_states") && strings.Contains(string(debug.Stack()), ").saveAccessStamp") {
					change()
				}
				if changed.Load() && strings.Contains(q, "r.record_key='sessionDurationDays'") {
					checked.Store(true)
				}
			})
			if !beforeStamp {
				restore := store.SetResidentWriteBeforeCommitForTesting(change)
				defer restore()
			}
			if expire {
				now := time.Now()
				ctx = store.WithSessionDurationClockForTesting(ctx, func() time.Time {
					if changed.Load() {
						return now.AddDate(2, 0, 0)
					}
					return now
				})
			}

			path, body := "/api/documents", `{"title":"Create"}`
			if tc.method == http.MethodPatch {
				// Include an icon so preparation reads SQL and the lock reads the duration.
				path, body = path+"/"+f.doc.ID, `{"title":"Update","icon":"book"}`
			}
			r := httptest.NewRequestWithContext(ctx, tc.method, f.host.URL+path, strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("X-Workspace-Key", f.data.Workspace.URLKey)
			r.Header.Set("Origin", f.host.URL)
			f.sign(r)
			w := httptest.NewRecorder()
			f.host.Config.Handler.ServeHTTP(w, r)
			if !changed.Load() || (!beforeStamp && !checked.Load()) {
				t.Fatalf("changed=%t duration read=%t status=%d", changed.Load(), checked.Load(), w.Code)
			}
			want, message := http.StatusNotFound, "workspace not found"
			if expire {
				want, message = http.StatusUnauthorized, "Your workspace session has expired"
			}
			var result struct{ Error string }
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != want || result.Error != message {
				t.Fatalf("got %d %q want %d %q", w.Code, result.Error, want, message)
			}
			cleared := false
			for _, cookie := range w.Result().Cookies() {
				if cookie.Name == sessionCookieName {
					if !expire {
						t.Fatal("rename changed the session cookie")
					}
					cleared = cookie.MaxAge < 0 && cookie.Value == ""
				}
			}
			if expire && !cleared {
				t.Fatal("expired session cookie retained")
			}
		})
	}
}
