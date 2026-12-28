package store

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// Writers that can change the epoch must lock it exclusively from the start.
func TestAuthzEpochLockSiteInventory(t *testing.T) {
	if authzEpochLockClause("sqlite", authzEpochShared) != "" || authzEpochLockClause("sqlite", authzEpochExclusive) != "" {
		t.Fatal("SQLite has no row locks")
	}
	for _, dialect := range []string{"postgres", "mysql"} {
		if authzEpochLockClause(dialect, authzEpochShared) != " FOR SHARE" || authzEpochLockClause(dialect, authzEpochExclusive) != " FOR UPDATE" {
			t.Fatalf("%s lock clauses changed", dialect)
		}
	}
	// Locked epoch reads and the clause each one must use.
	locked := map[string][]string{
		"lockDirectoryAccountEpochs": {"authzEpochLockClause(tx.dialect, authzEpochExclusive)"},
		// Issue PATCH: shared unless the input moves team or parent.
		"SQLiteStore.validateIssuePointWrite": {"authzEpochLockClause(s.dialect, mode)", "authzEpochShared", "authzEpochExclusive", "read.pointPolicyNeutral"},
		// The caller of lockWriteAuthority chooses. A foreign home is shared.
		"lockAuthzEpochRow": {"authzEpochLockClause(tx.dialect, mode)"},
		// Creation and directory insertion change policy. Other edits share
		// the local epoch. The helper orders it with the registration epoch.
		"projectCreateFence.lock":         {"f.auth.lockProjectEpochs(ctx, a, true)"},
		"projectResourceFence.lockPolicy": {"inserting := f.member != nil && f.member.insert", "f.lockProjectEpochs(ctx, a, inserting)"},
		// The caller chooses (authorizationEpochCallers).
		"smallRecordAttempt.authorizationEpoch": {"`+lock"},
		// Unverified packed rows and changes to stored policy require exclusive access.
		"residentDocumentEdit.lockEditorSaveEpoch": {"e.store.lockWriteAuthority(ctx, tx, authority, mode)", "authzEpochShared", "authzEpochExclusive", "e.writesPolicy"},
		// Membership was committed separately. Audit and event writes are policy neutral.
		"SQLiteStore.recordTeamMemberAuditAttempt": {"authzEpochLockClause(tx.dialect, authzEpochShared)"},
		// Checkpoints write only their own tables.
		"SQLiteStore.StageDocumentCheckpoint": {"authzEpochLockClause(s.dialect, authzEpochShared)"},
		// Body deltas are shared. Issue family deletion can require exclusive access.
		"SQLiteStore.lockBodyPolicy": {"` + lock", `exclusive := lock != "" && lock == a.lock`, "a.reserveAuthorizationEpoch(ctx, exclusive)"},
	}
	authorizationEpochCallers := map[string]string{
		// Preimages are unlocked. Each writer rechecks at its final lock mode.
		"smallRecordAttempt.beginAttachment": `a.authorizationEpoch(ctx, "")`,
		"SQLiteStore.beginDocumentDelete":    `a.authorizationEpoch(ctx, "")`,
		"SQLiteStore.beginDocumentRestore":   `a.authorizationEpoch(ctx, "")`,
		"workflowNotifyInputs.readRecipient": `a.authorizationEpoch(ctx, "")`,
		"projectResourceFence.authorize":     `foreign.authorizationEpoch(keyCtx, "")`,
		// Attachments persist synthesized grants exclusively. Registering a
		// member also changes policy. Neither path upgrades a shared holder.
		"smallRecordAttempt.lockAttachmentEpoch": `exclusive := lock != "" && lock == a.lock`,
		"projectResourceFence.lockProjectEpochs": `lock := a.shareLock
	if exclusive {
		lock = a.lock
	}
	epoch, err := a.authorizationEpoch(ctx, lock)`,
		"projectResourceFence.lockRegistration": "lock := a.shareLock",
		"projectArchiveFence.lock":              "a.authorizationEpoch(ctx, a.shareLock)",
		"workflowNotifyRecipient.stage":         "a.authorizationEpoch(ctx, a.shareLock)",
		// Attachment writes.
		"smallRecordAttempt.checkAuthorization": "authzEpochLockClause(a.tx.dialect, authzEpochShared)",
		// Point document create/delete/restore: their triggers bump the epoch.
		"smallRecordAttempt.lockAuthorizationEpoch": "authzEpochLockClause(a.tx.dialect, authzEpochExclusive)",
		// The unlocked preimage read of the same point writes.
		"SQLiteStore.mutateBoundedScopedImage": `point.authorizationEpoch(ctx, "")`,
	}
	lockedRead := regexp.MustCompile("FROM workspace_authz_epochs WHERE workspace_id=\\?`\\s*\\+")
	files, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	foundLocked, foundCallers := map[string]bool{}, map[string]bool{}
	fset := token.NewFileSet()
	for _, entry := range files {
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		source, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, name, source, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(node ast.Node) bool {
			if literal, ok := node.(*ast.BasicLit); ok && literal.Kind == token.STRING &&
				strings.Contains(literal.Value, "workspace_authz_epochs") && strings.Contains(literal.Value, "FOR UPDATE") {
				t.Errorf("%s: lock the epoch through authzEpochLockClause, not a literal FOR UPDATE", fset.Position(literal.Pos()))
			}
			return true
		})
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			key := fn.Name.Name
			if fn.Recv != nil && len(fn.Recv.List) == 1 {
				recv := fn.Recv.List[0].Type
				if star, ok := recv.(*ast.StarExpr); ok {
					recv = star.X
				}
				if ident, ok := recv.(*ast.Ident); ok {
					key = ident.Name + "." + key
				}
			}
			body := string(source[fset.Position(fn.Pos()).Offset:fset.Position(fn.End()).Offset])
			if key == "SQLiteStore.documentBodyReadLock" && strings.Contains(body, "FOR UPDATE") {
				t.Error("document body deltas hold the epoch shared")
			}
			if lockedRead.MatchString(body) || strings.Contains(body, ".lockProjectEpochs(") || key == "residentDocumentEdit.lockEditorSaveEpoch" {
				foundLocked[key] = true
				want, ok := locked[key]
				if !ok {
					t.Errorf("%s locks the authorization epoch: review its mode and add it here", key)
				}
				for _, clause := range want {
					if !strings.Contains(body, clause) {
						t.Errorf("%s: expected %q", key, clause)
					}
				}
			}
			if strings.Contains(body, ".authorizationEpoch(") {
				foundCallers[key] = true
				want, ok := authorizationEpochCallers[key]
				if !ok {
					t.Errorf("%s reads the authorization epoch: review its lock mode and add it here", key)
				} else if !strings.Contains(body, want) {
					t.Errorf("%s: expected %q", key, want)
				}
			}
		}
	}
	for key := range locked {
		if !foundLocked[key] {
			t.Errorf("%s no longer locks the epoch: update the inventory", key)
		}
	}
	for key := range authorizationEpochCallers {
		if !foundCallers[key] {
			t.Errorf("%s no longer reads the epoch: update the inventory", key)
		}
	}
}

// A field added to the issue PATCH input must be classified: neutral fields
// hold the authorization epoch shared, so they must not reach a statement that
// bumps it (an auth column of issue_records, a policy path of a metadata row).
func TestIssueUpdatePolicyFieldInventory(t *testing.T) {
	policy := []string{"TeamID", "ParentID"}
	neutral := []string{
		"ExpectedVersion", "Title", "Description", "DescriptionState", "DescriptionData", "ContentState",
		"ExpectedDocumentVersion", "DocumentUpdateIDs", "StateID", "Priority", "Estimate", "AssigneeID", "DelegateID",
		"ProjectID", "ProjectMilestoneID", "CycleID", "DueDate", "SLABreachesAt", "SLAType", "LabelIDs", "SubscriberIDs", "AddedLabelIDs", "RemovedLabelIDs", "AddedLabelsRaw", "RemovedLabelsRaw", "ClearLabels",
		"Archived", "SortOrder", "Icon", "Recurrence", "NextOccurrenceAt", "SnoozedUntil",
		"AddedSubscriberIDs", "RemovedSubscriberIDs", "AddedSubscribersRaw", "RemovedSubscribersRaw", "ClearSubscribers",
	}
	if !IssueUpdatePolicyNeutral(domain.IssueUpdateInput{}) {
		t.Fatal("an empty update changes no policy")
	}
	typ := reflect.TypeFor[domain.IssueUpdateInput]()
	for index := range typ.NumField() {
		field := typ.Field(index)
		isPolicy, isNeutral := slices.Contains(policy, field.Name), slices.Contains(neutral, field.Name)
		if isPolicy == isNeutral {
			t.Errorf("classify IssueUpdateInput.%s as policy or neutral", field.Name)
			continue
		}
		var input domain.IssueUpdateInput
		value := reflect.ValueOf(&input).Elem().Field(index)
		switch field.Type.Kind() {
		case reflect.Pointer:
			value.Set(reflect.New(field.Type.Elem()))
		case reflect.Map:
			value.Set(reflect.MakeMap(field.Type))
		case reflect.Slice:
			value.Set(reflect.MakeSlice(field.Type, 1, 1))
		default:
			t.Fatalf("unexpected field kind %s", field.Type)
		}
		if IssueUpdatePolicyNeutral(input) == isPolicy {
			t.Errorf("IssueUpdateInput.%s: neutral=%v", field.Name, !isPolicy)
		}
	}
}

type authzEpochLockFixture struct {
	writer *SQLiteStore
	// waiter opens every connection with a short database lock timeout, so a
	// blocked lock request fails (databaseLockWait) instead of waiting.
	waiter                 *SQLiteStore
	workspace, workspaceID string
	ownerID, ownerRole     string
	document               string
}

func newAuthzEpochLockFixture(t *testing.T) authzEpochLockFixture {
	t.Helper()
	config := journalScaleDatabaseConfig(t)
	if config.Driver == "sqlite" {
		t.Skip("SQLite has no row locks: its single writer transaction excludes the others")
	}
	f := openJournalScaleDatabase(t, config)
	// Create the checkpoint document before the waiter loads the workspace.
	document := idgen.New("epoch-lock-doc-")
	if err := f.MutateWorkspace(WithColdWork(t.Context(), "workspace fixture"), f.data.Workspace.URLKey, "checkpoint.test.seed", document, nil, func(data *domain.Bootstrap) error {
		data.Documents = append(data.Documents, domain.Document{ID: document, SlugID: document, Title: "Epoch lock test", Content: "original", Creator: data.Viewer})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	refusing := config
	parsed, err := url.Parse(config.URL)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	if config.Driver == "mysql" {
		query.Set("innodb_lock_wait_timeout", "1")
	} else {
		query.Set("lock_timeout", "200")
	}
	parsed.RawQuery = query.Encode()
	refusing.URL = parsed.String()
	waiter, err := OpenDatabaseContext(t.Context(), refusing)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = waiter.Close() })
	fixture := authzEpochLockFixture{writer: f.SQLiteStore, waiter: waiter, workspace: f.data.Workspace.URLKey, workspaceID: f.data.Workspace.ID, document: document}
	if err := f.db.QueryRowContext(t.Context(), `SELECT user_id,role FROM workspace_memberships WHERE workspace_id=? ORDER BY user_id LIMIT 1`, fixture.workspaceID).
		Scan(&fixture.ownerID, &fixture.ownerRole); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Leave the owner as found, whatever a failed step left behind.
		if _, err := f.db.ExecContext(context.Background(), `UPDATE workspace_memberships SET role=? WHERE workspace_id=? AND user_id=?`, fixture.ownerRole, fixture.workspaceID, fixture.ownerID); err != nil {
			t.Error(err)
		}
	})
	return fixture
}

func (f authzEpochLockFixture) begin(t *testing.T, repo *SQLiteStore) *sqlTx {
	t.Helper()
	tx, err := repo.db.BeginTx(t.Context(), repo.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	return tx
}

func (f authzEpochLockFixture) epoch(t *testing.T) string {
	t.Helper()
	epoch, err := readAuthzEpoch(t.Context(), f.writer.db, f.workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	return epoch
}

// issueCheck is the epoch check of an issue PATCH (validateIssuePointWrite).
func (f authzEpochLockFixture) issueCheck(ctx context.Context, repo *SQLiteStore, tx *sqlTx, neutral bool, epoch string) error {
	read := &IssueWriteAuthorizationRead{owner: &ResourceRead{store: repo}, query: IssueRecordQuery{Workspace: f.workspace},
		pointPolicy: true, pointPolicyNeutral: neutral, pointStamp: copyStamp{workspaceID: f.workspaceID}, pointEpoch: epoch}
	return repo.validateIssuePointWrite(context.WithValue(ctx, issuePointWritePolicyKey{}, read), tx, f.workspace, nil)
}

// editorCheck is the epoch check of an optimistic editor save.
func (f authzEpochLockFixture) editorCheck(ctx context.Context, repo *SQLiteStore, tx *sqlTx, epoch string) error {
	edit := &residentDocumentEdit{store: repo, workspace: f.workspace, authzEpoch: epoch,
		stored: &metadataLogicalSource{stamp: copyStamp{workspaceID: f.workspaceID}}}
	return edit.lockEditorSaveEpoch(ctx, tx)
}

// attachmentCheck is the epoch check of a document attachment write.
func (f authzEpochLockFixture) attachmentCheck(ctx context.Context, repo *SQLiteStore, tx *sqlTx) error {
	return newSmallRecordAttempt(repo, tx, nil, f.workspace, copyStamp{workspaceID: f.workspaceID}, nil).checkAuthorization(ctx)
}

// policyWrite changes the owner's role: the membership trigger bumps the epoch.
func (f authzEpochLockFixture) policyWrite(ctx context.Context, tx *sqlTx, role string) error {
	_, err := tx.ExecContext(ctx, `UPDATE workspace_memberships SET role=? WHERE workspace_id=? AND user_id=?`, role, f.workspaceID, f.ownerID)
	return err
}

func (f authzEpochLockFixture) otherRole() string {
	if f.ownerRole == "admin" {
		return "owner"
	}
	return "admin"
}

// checkpointRead authorizes a checkpoint of the fixture document on the
// waiter, as a replica does before StageDocumentCheckpoint.
func (f authzEpochLockFixture) checkpointRead(t *testing.T) (*DocumentRead, string) {
	t.Helper()
	if !f.waiter.DocumentCheckpointsAvailable() {
		t.Fatal("checkpoints unavailable")
	}
	read, err := f.waiter.BeginDocumentRead(t.Context(), f.workspace, "", nil, DocumentReadRequest{Ref: f.document, AuthorizationOnly: true, SkipProjects: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(read.Close)
	return read, f.document
}

// Writers that leave policy unchanged can check the epoch concurrently.
func TestAuthzEpochLockSharedWritersCheckTogether(t *testing.T) {
	f := newAuthzEpochLockFixture(t)
	ctx := t.Context()
	read, document := f.checkpointRead(t)
	epoch := f.epoch(t)
	parent := ""
	holders := []struct {
		name string
		hold func(*sqlTx) error
	}{
		{"issue update", func(tx *sqlTx) error { return f.issueCheck(ctx, f.writer, tx, true, epoch) }},
		{"editor save", func(tx *sqlTx) error { return f.editorCheck(ctx, f.writer, tx, epoch) }},
		{"attachment", func(tx *sqlTx) error { return f.attachmentCheck(ctx, f.writer, tx) }},
	}
	for _, holder := range holders {
		t.Run(holder.name, func(t *testing.T) {
			held := f.begin(t, f.writer)
			if err := holder.hold(held); err != nil {
				t.Fatal(err)
			}
			for name, check := range map[string]func(*sqlTx) error{
				"issue update": func(tx *sqlTx) error { return f.issueCheck(ctx, f.waiter, tx, true, epoch) },
				"editor save":  func(tx *sqlTx) error { return f.editorCheck(ctx, f.waiter, tx, epoch) },
				"attachment":   func(tx *sqlTx) error { return f.attachmentCheck(ctx, f.waiter, tx) },
			} {
				tx := f.begin(t, f.waiter)
				if err := check(tx); err != nil {
					t.Fatalf("%s beside a held %s: %v (lock wait: %v)", name, holder.name, err, databaseLockWait(err))
				}
				_ = tx.Rollback()
			}
			// The real checkpoint transaction commits beside the holder.
			checkpoint, err := f.waiter.StageDocumentCheckpoint(ctx, read, document, parent, []byte(`{"patch":"`+holder.name+`"}`),
				DocumentCollaborationUpdate{DocumentID: document, Data: []byte{0, 0}})
			if err != nil {
				t.Fatalf("checkpoint beside a held %s: %v (lock wait: %v)", holder.name, err, databaseLockWait(err))
			}
			parent = checkpoint.Receipt
			if err := held.Commit(); err != nil {
				t.Fatal(err)
			}
		})
	}
	if f.epoch(t) != epoch {
		t.Fatal("policy-neutral writers changed the epoch")
	}
}

// A policy change cannot commit between a shared writer's check and its
// commit, and a shared writer cannot pass its check while a policy change is
// pending.
func TestAuthzEpochLockPolicyWriterExcludesSharedWriters(t *testing.T) {
	f := newAuthzEpochLockFixture(t)
	ctx := t.Context()
	read, document := f.checkpointRead(t)
	epoch := f.epoch(t)

	held := f.begin(t, f.writer)
	if err := f.issueCheck(ctx, f.writer, held, true, epoch); err != nil {
		t.Fatal(err)
	}
	policy := f.begin(t, f.waiter)
	if err := f.policyWrite(ctx, policy, f.otherRole()); !databaseLockWait(err) {
		t.Fatalf("a policy change passed a held epoch check: %v", err)
	}
	_ = policy.Rollback()
	if err := held.Commit(); err != nil {
		t.Fatal(err)
	}
	policy = f.begin(t, f.waiter)
	if err := f.policyWrite(ctx, policy, f.otherRole()); err != nil {
		t.Fatal(err)
	}
	if err := policy.Commit(); err != nil {
		t.Fatal(err)
	}
	changed := f.epoch(t)
	if changed == epoch {
		t.Fatal("the membership change did not bump the epoch")
	}
	stale := f.begin(t, f.writer)
	if err := f.issueCheck(ctx, f.writer, stale, true, epoch); !errors.Is(err, ErrResourceAccessChanged) {
		t.Fatalf("a check against the old epoch passed: %v", err)
	}
	_ = stale.Rollback()

	// A pending policy change holds the row: shared checks cannot pass it.
	pending := f.begin(t, f.writer)
	if err := f.policyWrite(ctx, pending, f.ownerRole); err != nil {
		t.Fatal(err)
	}
	for name, check := range map[string]func(*sqlTx) error{
		"issue update": func(tx *sqlTx) error { return f.issueCheck(ctx, f.waiter, tx, true, changed) },
		"editor save":  func(tx *sqlTx) error { return f.editorCheck(ctx, f.waiter, tx, changed) },
		"attachment":   func(tx *sqlTx) error { return f.attachmentCheck(ctx, f.waiter, tx) },
	} {
		tx := f.begin(t, f.waiter)
		if err := check(tx); !databaseLockWait(err) {
			t.Fatalf("%s passed a pending policy change: %v", name, err)
		}
		_ = tx.Rollback()
	}
	if _, err := f.waiter.StageDocumentCheckpoint(ctx, read, document, "", []byte(`{"patch":"pending"}`),
		DocumentCollaborationUpdate{DocumentID: document, Data: []byte{0, 0}}); !databaseLockWait(err) {
		t.Fatalf("a checkpoint passed a pending policy change: %v", err)
	}
	if err := pending.Commit(); err != nil {
		t.Fatal(err)
	}
	after := f.begin(t, f.waiter)
	if err := f.issueCheck(ctx, f.waiter, after, true, changed); !errors.Is(err, ErrResourceAccessChanged) {
		t.Fatalf("a check against the replaced epoch passed: %v", err)
	}
}

// Writers whose own statements bump the epoch take it exclusively first, so
// two of them queue instead of deadlocking on a shared-to-exclusive upgrade;
// a policy writer behind a shared holder only waits.
func TestAuthzEpochLockPolicyWritersDoNotDeadlock(t *testing.T) {
	f := newAuthzEpochLockFixture(t)
	ctx := t.Context()
	run := func(step func() error) <-chan error {
		done := make(chan error, 1)
		go func() { done <- step() }()
		return done
	}

	t.Run("exclusive writers queue", func(t *testing.T) {
		epoch := f.epoch(t)
		first, second := f.begin(t, f.writer), f.begin(t, f.writer)
		if err := f.issueCheck(ctx, f.writer, first, false, epoch); err != nil {
			t.Fatal(err)
		}
		waiting := run(func() error { return f.issueCheck(ctx, f.writer, second, false, epoch) })
		if err := f.policyWrite(ctx, first, f.otherRole()); err != nil {
			t.Fatal(err)
		}
		if err := first.Commit(); err != nil {
			t.Fatal(err)
		}
		// The queued writer sees the new epoch and retries; no deadlock.
		if err := <-waiting; databaseDeadlock(err) || !errors.Is(err, ErrResourceAccessChanged) {
			t.Fatalf("queued policy writer: %v", err)
		}
		_ = second.Rollback()
		restore := f.begin(t, f.writer)
		if err := f.issueCheck(ctx, f.writer, restore, false, f.epoch(t)); err != nil {
			t.Fatal(err)
		}
		if err := f.policyWrite(ctx, restore, f.ownerRole); err != nil {
			t.Fatal(err)
		}
		if err := restore.Commit(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("policy writer waits for a shared holder", func(t *testing.T) {
		epoch := f.epoch(t)
		held, policy := f.begin(t, f.writer), f.begin(t, f.writer)
		if err := f.issueCheck(ctx, f.writer, held, true, epoch); err != nil {
			t.Fatal(err)
		}
		waiting := run(func() error { return f.policyWrite(ctx, policy, f.otherRole()) })
		if err := held.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-waiting; err != nil {
			t.Fatal(err)
		}
		if err := policy.Commit(); err != nil {
			t.Fatal(err)
		}
		if f.epoch(t) == epoch {
			t.Fatal("the membership change did not bump the epoch")
		}
	})

	// Why team and parent moves stay exclusive: two shared holders that then
	// bump the epoch form a lock cycle, and the database aborts one.
	t.Run("shared holders that bump deadlock", func(t *testing.T) {
		epoch := f.epoch(t)
		first, second := f.begin(t, f.writer), f.begin(t, f.writer)
		for _, tx := range []*sqlTx{first, second} {
			if err := f.issueCheck(ctx, f.writer, tx, true, epoch); err != nil {
				t.Fatal(err)
			}
		}
		bump := func(tx *sqlTx) func() error {
			return func() error {
				err := f.policyWrite(ctx, tx, f.ownerRole)
				if err != nil {
					// PostgreSQL keeps an aborted transaction's locks until rollback.
					_ = tx.Rollback()
				}
				return err
			}
		}
		one, two := run(bump(first)), run(bump(second))
		errs := []error{<-one, <-two}
		deadlocks := 0
		for _, err := range errs {
			if databaseDeadlock(err) {
				deadlocks++
			} else if err != nil {
				t.Fatal(err)
			}
		}
		if deadlocks != 1 {
			t.Fatalf("shared holders bumping the epoch: %v", errs)
		}
	})
}

func TestBodyPolicyExclusiveEpochInitialization(t *testing.T) {
	f := journalScaleDatabase(t)
	ctx := t.Context()
	ws := f.data.Workspace
	if _, err := f.db.ExecContext(ctx, "DELETE FROM workspace_authz_epochs WHERE workspace_id=?", ws.ID); err != nil {
		t.Fatal(err)
	}
	epoch, err := readAuthzEpoch(ctx, f.db, ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := f.db.BeginTx(ctx, f.recordTxOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	inserted, rechecked := false, false
	observe := WithSQLStatementObserver(ctx, func(q string) {
		switch {
		case strings.HasPrefix(q, "INSERT INTO workspace_authz_epochs"):
			if f.dialect != "sqlite" {
				// A peer wins initialization between the first read and insert.
				if _, err := f.db.ExecContext(ctx, "INSERT INTO workspace_authz_epochs(workspace_id,epoch) VALUES(?,0)", ws.ID); err != nil {
					t.Fatal(err)
				}
			}
			inserted = true
		case inserted && strings.HasPrefix(q, "SELECT epoch FROM workspace_authz_epochs"):
			// Check the lock held by the insert itself, before the next read.
			if f.dialect == "mysql" {
				probeAttachmentEpoch(t, f.SQLiteStore, ws.ID, true)
			}
			rechecked = true
		}
	})
	if err := f.lockBodyPolicy(observe, tx, ws.URLKey, epoch, authzEpochLockClause(tx.dialect, authzEpochExclusive)); err != nil {
		t.Fatal(err)
	}
	if !inserted || !rechecked {
		t.Fatalf("inserted %t, rechecked %t", inserted, rechecked)
	}
	if f.dialect != "sqlite" {
		probeAttachmentEpoch(t, f.SQLiteStore, ws.ID, true)
	}
}
