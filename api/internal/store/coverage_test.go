package store

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

var scaleSnapshotMethods = strings.Fields(`WorkspaceMetadata WorkspaceMetadataForRead WorkspaceReadSnapshotReservation WorkspaceMetadataFields WorkspaceMetadataFieldsContext Bootstrap BootstrapFor BootstrapForContext BootstrapForUser PagedWorkspaceMetadata BeginWorkspaceRead MutateWorkspace MutateWorkspaceWithAggregate MutateWorkspaceAudited MutateWorkspaceMetadata workspaceData publicMetadata publicMetadataFrom legacyProjectConnectionMetadata mcpWorkspaceData mcpWorkspaceDataForTool chatAuthorizedMutation storedWorkspace loadWorkspaceState loadWorkspaceStamped decodeWorkspaceMetadata mutateFull mutateScoped mutateTeamMetadata WorkspaceMetadataScoped WorkspaceMetadataFieldsScoped MutateWorkspaceScoped MutateWorkspaceScopedWithFallback MutateWorkspaceScopedWithAggregate MutateWorkspaceAppending MutateWorkspaceAppendingWithAggregate MutateWorkspaceResolved MutateWorkspaceResolvedWithAggregate ProjectScopedMetadata workspaceDataScoped ScanMetadataRecords StreamMetadataRecords BeginMetadataCollectionRead BeginMetadataArrayRead StreamMetadataArray MetadataCollectionsInSnapshot metadataCollectionsInSnapshot metadataRootCursorInSnapshot readRawMetadataLogicalSource readRawMetadataLogicalSourceValidated readRawMetadataLogicalSourceRoot readRawMetadataLogicalSourcePart workerLoopDefinition BeginFormerMembersRead ViewerVisibilityKeys BeginViewerVisibilityKeysRead BeginInstalledWorkspaceIdentityRead BeginInstalledTeamsWireRead BeginProjectTemplatesRead BeginGitLabConnectionConfigsRead BeginDueNotificationDeliveryRead BeginInstalledMetadataRead DefaultViewer BeginAccountRead BeginResourceWindowRead BeginAccountCollectionRead requestAccountSettings captureLogicalTestView
BeginCycleScheduleRead MutateAgentSessionLifecycle CreateChatRequestAsk BeginLoopRunStartRead MutateLoopRunStart MutateLoopNextRun CreateTeamRecords BeginColdMetadataRead beginColdMetadataRead readMetadataLogicalWorkspaceAdmitted readLogicalWorkspaceWithFinish sweepAgentLiveWorkspace mutateBoundedScopedImage
UpdatePortfolioProject CreatePortfolioDocument DeletePortfolioDocument
BeginWorkflowRunPage WorkflowRetry BeginWorkflowScheduleRead MutateWorkflowRun BeginIntegrationDeliveryRead MutateIntegrationDelivery BeginAdvancedScheduleRead maintainAdvancedSchedulesAt MutateUserSettings
BeginSettingsDirectory BeginAPIKeySettingsRead BeginWebhookSettingsRead BeginApplicationWebhookSettingsRead ApplicationWebhookWorkspaceCount WebhookVisibleTeams beginSettingsReadSource AccountSettings BeginSavedSettingsRead BeginPinnedAccountRead
BeginPulseUnreadRead ReviewEditMetadata reviewActionData`)

func scaleRouteBinding(set *token.FileSet, call *ast.CallExpr) (string, error) {
	var handler bytes.Buffer
	if err := printer.Fprint(&handler, set, call.Args[1]); err != nil {
		return "", err
	}
	if literal, ok := call.Args[0].(*ast.BasicLit); ok && literal.Kind == token.STRING {
		pattern, err := strconv.Unquote(literal.Value)
		return pattern + "\t" + handler.String(), err
	}
	// Dynamic patterns still need an explicit review entry. Ignoring them
	// would let a new handler bypass coverage by assigning its path first.
	var pattern bytes.Buffer
	if err := printer.Fprint(&pattern, set, call.Args[0]); err != nil {
		return "", err
	}
	return "EXPR " + pattern.String() + "\t" + handler.String(), nil
}

func scaleSnapshotConsumer(node ast.Node) bool {
	found := false
	ast.Inspect(node, func(node ast.Node) bool {
		selector, ok := node.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if selector.Sel.Name == "workspaces" || selector.Sel.Name == "BeginProjectVisibilityRead" || selector.Sel.Name == "BeginRealtimeRecordRead" || selector.Sel.Name == "BeginProjectDirectoryQuery" || selector.Sel.Name == "BeginProjectDirectoryQueryWithAccess" || selector.Sel.Name == "ReadIssueCreateTemplate" {
			found = true
		}
		if slices.Contains([]string{"projectedWorkspace", "ProjectedWorkspaceWithScope", "TriageProjectedWorkspace", "ProjectionScope", "WithColdMetadataRead", "WithColdMetadataMutation", "withColdMetadataRequest", "workspaceDataWithError"}, selector.Sel.Name) {
			found = true
		}
		if selector.Sel.Name == "BeginDocumentDetailRead" || selector.Sel.Name == "BeginTeamSettingsRead" || selector.Sel.Name == "BeginLegacyLabelDirectoryRead" {
			found = true
		}
		if slices.Contains([]string{"sweepWorkerChatWorkspace", "BeginAskStatusRead", "BeginResourceRelationRead", "BeginSlackNotificationRead", "BeginMetadataJSONRead", "chatAuthorizedPointRead", "chatAuthorizedBootstrapHeaders", "chatAuthorizedWorkflowHeaders", "beginIssueRecordsBootstrapRead", "openIssueRecordsBootstrapRead", "BeginIssueWriteAuthorizationRead", "BeginCollaborationDocumentRead", "BeginCollaborationDocumentContentRead", "socketWorkspaceMetadata", "BeginPresenceDocumentRead", "BeginIssueBootstrapRead", "BeginGeneralBootstrapRead", "BeginRecurringNormalizationRead", "mutateBoundedScopedIssuePoint", "ReadCommentActions", "SnapshotCommentActions", "CommentActionExists", "LoadValidationHeaders", "LoadWorkflow", "ReadIssueSuggestions", "ViewerProjectionScope", "AuthorizationProjectionScope", "IssueAuthorizationReleaseVisible", "CycleVisibleInProjection", "ProjectVisibleInProjection", "ReadIssueSuggestion", "VisitIssueSuggestions", "LabelVisibleInProjection", "mutateBoundedIssueSuggestions", "ProjectedWorkspace", "mcpWorkspaceDataFrom", "TriageScoringInputs"}, selector.Sel.Name) || slices.Contains(scaleSnapshotMethods, selector.Sel.Name) ||
			slices.Contains([]string{"VisitOAuthApplicationLogos", "boundedOAuthAppIconAccess", "ownedImageAccess", "InstalledReviewReferenceVisible", "BeginResourceRead", "BeginInstalledResourcePointRead", "BeginProjectedInstalledResourcePointRead", "BeginTeamMaintenanceRead", "BeginPulseRead", "BeginPulseSourceRead", "BeginPulseScheduleRead", "BeginNotificationVisibilityRead", "BeginMemberDirectoryRead", "BeginNotificationDeliveryContextRead", "DueIntegrationDeliveryIDs", "BeginDocumentRead", "BeginDocumentDirectoryRead", "BeginTeamMemberRequestRead", "BeginWebhookDeliveryRead", "BeginWebhookAggregateRead", "BeginLoopScheduleRead", "BeginChatDisplayRead", "BeginChatEventPolicyRead", "BeginApplicationAccessRead", "BeginApplicationListRead", "BeginAgentSessionRead", "BeginApplicationWebhookSweepRead", "BeginApplicationSLAEventRead", "BeginApplicationTaskContextRead", "BeginResourceDirectoryRead", "BeginProjectConnectionRead", "BeginAuthorizedProjectConnectionRead", "BeginAttachmentVisibilityRead", "CommitPulseSummaries", "RecordWebhookDeliveryFailure", "MutateFailingWebhookDisable"}, selector.Sel.Name) {
			if qualifier, ok := selector.X.(*ast.Ident); !ok || qualifier.Name != "domain" {
				found = true
			}
		}
		return true
	})
	return found
}

func TestScaleFullWorkspaceConsumerInventory(t *testing.T) {
	actual, routes := map[string]bool{}, map[string]bool{}
	for prefix, dir := range map[string]string{"store": ".", "server": "../../cmd/server"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range files {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			set := token.NewFileSet()
			file, err := parser.ParseFile(set, path, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if group, ok := decl.(*ast.GenDecl); ok {
					for _, spec := range group.Specs {
						value, ok := spec.(*ast.ValueSpec)
						if !ok || !scaleSnapshotConsumer(value) {
							continue
						}
						for _, name := range value.Names {
							actual[prefix+"/"+filepath.Base(path)+":var:"+name.Name] = true
						}
					}
				}
				if ok && scaleSnapshotConsumer(fn) {
					actual[prefix+"/"+filepath.Base(path)+":"+fn.Name.Name] = true
				}
				if ok && prefix == "server" && strings.HasPrefix(filepath.Base(path), "mcp") {
					ast.Inspect(fn, func(node ast.Node) bool {
						statement, ok := node.(*ast.SwitchStmt)
						if !ok {
							return true
						}
						name, ok := statement.Tag.(*ast.Ident)
						if !ok || name.Name != "name" {
							return true
						}
						for _, item := range statement.Body.List {
							for _, expression := range item.(*ast.CaseClause).List {
								literal, ok := expression.(*ast.BasicLit)
								if !ok || literal.Kind != token.STRING {
									continue
								}
								tool, err := strconv.Unquote(literal.Value)
								if err != nil {
									t.Fatal(err)
								}
								routes["MCP "+filepath.Base(path)+":"+fn.Name.Name+"\t"+tool] = true
							}
						}
						return true
					})
				}
			}
			if prefix != "server" {
				continue
			}
			ast.Inspect(file, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok || len(call.Args) < 2 {
					return true
				}
				selector, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || selector.Sel.Name != "Handle" && selector.Sel.Name != "HandleFunc" {
					return true
				}
				binding, err := scaleRouteBinding(set, call)
				if err != nil {
					t.Fatal(err)
				}
				routes[binding] = true
				return true
			})
		}
	}
	// Optional machine-readable evidence for reviewing an inventory update.
	// Ordinary tests never update the checked-in inventory.
	if path := os.Getenv("FLOW_P21_INVENTORY_REPORT"); path != "" {
		report, err := json.MarshalIndent(map[string]any{"consumers": actual, "routes": routes}, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, report, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	expected := map[string]bool{}
	for name, review := range metadataFullWorkspaceConsumers() {
		if review.owner != "P16" && review.owner != "P17" && review.owner != "P18" && review.owner != "P21" {
			t.Errorf("missing removal owner: %s", name)
		}
		expected[name] = true
	}
	for name, reason := range scaleMigrateReviewedConsumers() {
		if expected[name] || strings.TrimSpace(reason) == "" {
			t.Errorf("duplicate or unexplained consumer review: %s", name)
		}
		expected[name] = true
	}
	for name := range actual {
		if !expected[name] {
			t.Errorf("unregistered workspace consumer: %s", name)
		}
	}
	for name := range expected {
		if !actual[name] {
			t.Errorf("stale workspace consumer registration: %s", name)
		}
	}
	expectedRoutes := map[string]bool{}
	for _, route := range scaleReviewedRoutes {
		expectedRoutes[route] = true
	}
	for route := range routes {
		if !expectedRoutes[route] {
			t.Errorf("unreviewed handler binding: %s", route)
		}
	}
	for route := range expectedRoutes {
		if !routes[route] {
			t.Errorf("stale handler binding: %s", route)
		}
	}
	t.Logf("registered snapshot consumers=%d; handler bindings=%d; activation blockers=%d", len(actual), len(routes), len(metadataFullWorkspaceConsumers()))
}

func TestScaleEveryMetadataFieldHasResidencyDecision(t *testing.T) {
	fields := map[string]bool{}
	kind := reflect.TypeFor[domain.Bootstrap]()
	for i := 0; i < kind.NumField(); i++ {
		field := kind.Field(i)
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if field.PkgPath != "" {
			continue
		}
		if name == "-" {
			if !slices.Contains(strings.Fields(scaleRuntimeMetadataFields), field.Name) {
				t.Errorf("unregistered runtime Bootstrap field: %s", field.Name)
			}
			continue
		}
		if name == "" {
			name = field.Name
		}
		if fields[name] {
			t.Errorf("duplicate Bootstrap JSON field: %s", name)
		}
		fields[name] = true
		mode := metadataResidencyFields()[name]
		if mode != "core" && mode != "policy" && mode != "records" && mode != "external" && mode != "derived" {
			t.Errorf("unregistered Bootstrap field: %s", name)
		}
	}
	for name := range metadataResidencyFields() {
		if !fields[name] {
			t.Errorf("stale field residency registration: %s", name)
		}
	}
	for _, name := range strings.Fields(scaleRuntimeMetadataFields) {
		field, ok := kind.FieldByName(name)
		if !ok || field.Tag.Get("json") != "-" {
			t.Errorf("stale runtime field residency registration: %s", name)
		}
	}
	t.Logf("explicit field decisions=%d", len(fields))
}

func TestScaleMCPToolInventory(t *testing.T) {
	raw, err := os.ReadFile("../../cmd/server/flow_mcp_tools.json")
	if err != nil {
		t.Fatal(err)
	}
	var tools []struct{ Name, Access string }
	if err := json.Unmarshal(raw, &tools); err != nil {
		t.Fatal(err)
	}
	expected := map[string]string{}
	for access, names := range scaleReviewedMCPTools {
		for _, name := range strings.Fields(names) {
			if expected[name] != "" {
				t.Errorf("duplicate MCP registration: %s", name)
			}
			expected[name] = access
		}
	}
	seen := map[string]bool{}
	for _, tool := range tools {
		name := strings.TrimPrefix(tool.Name, "mcp__flow.")
		if name == tool.Name || expected[name] == "" || expected[name] != tool.Access {
			t.Errorf("unreviewed MCP handler: %s (%s)", tool.Name, tool.Access)
		}
		if seen[name] {
			t.Errorf("duplicate MCP handler: %s", tool.Name)
		}
		seen[name] = true
	}
	for name := range expected {
		if !seen[name] {
			t.Errorf("stale MCP registration: %s", name)
		}
	}
	t.Logf("registered MCP tools=%d", len(tools))
}

// ActivityHistory* are transaction-scoped issue-edit inputs (a per-issue head
// loader and the heads it read); like FormerMembers they are never resident.
const scaleRuntimeMetadataFields = `NextIssueNumber ViewerTeamIDs ArchivedDocumentTeams DocumentRolesProjected TeamByID TeamByKey TeamChildren LabelIndex FormerMembers IssueReaders HasAudience ActiveDocumentSubscribers CollaborationUpdates ActivityHistoryLoader ActivityHistoryHeads ActivityHistoryError CollaborationWork`

func TestScaleInventoryRejectsNewHandlerOrMethodValue(t *testing.T) {
	for _, source := range []string{
		`package probe; func handler() { s.workspaceData(r) }`,
		`package probe; func handler() { callback := s.workspaceData; _ = callback }`,
		`package probe; func background() { _ = s.workspaces[key] }`,
		`package probe; var callback = s.workspaceData`,
		`package probe; func background() { read, _ := s.BeginMetadataCollectionRead(ctx, key, "users"); _ = read }`,
		`package probe; func background() { callback := s.MetadataCollectionsInSnapshot; _ = callback }`,
		`package probe; func background() { _ = s.BeginMetadataArrayRead(ctx, key, "users") }`,
		`package probe; var callback = s.StreamMetadataArray`,
		`package probe; func worker() { _ = s.workerLoopDefinition(ctx, key, id) }`,
		`package probe; func worker() { _ = s.sweepWorkerChatWorkspace(ctx, key, now) }`,
		`package probe; func worker() { _ = s.BeginAskStatusRead(ctx, key, id) }`,
		`package probe; func request() { _ = s.BeginResourceRelationRead(ctx, key, user, credential, kind) }`,
		`package probe; func worker() { _ = s.BeginSlackNotificationRead(ctx, key) }`,
		`package probe; func request() { _ = s.BeginMetadataJSONRead(ctx) }`,
		`package probe; var callback = s.BeginIssueWriteAuthorizationRead`,
		`package probe; var callback = s.BeginCollaborationDocumentRead`,
		`package probe; var callback = s.BeginCollaborationDocumentContentRead`,
		`package probe; var callback = s.socketWorkspaceMetadata`,
		`package probe; var callback = s.BeginPresenceDocumentRead`,
		`package probe; var callback = read.LoadWorkflow`,
		`package probe; var callback = s.chatAuthorizedPointRead`,
		`package probe; func request() { _ = s.BeginFormerMembersRead(ctx, key) }`,
		`package probe; var callback = s.BeginViewerVisibilityKeysRead`,
		`package probe; func background() { _ = s.ViewerVisibilityKeys(ctx, key) }`,
		`package probe; func request() { _ = s.BeginInstalledWorkspaceIdentityRead(ctx, key) }`,
		`package probe; func request() { _ = s.BeginInstalledTeamsWireRead(ctx, key) }`,
		`package probe; func request() { _ = s.BeginProjectTemplatesRead(ctx, key) }`,
		`package probe; func request() { _ = s.VisitOAuthApplicationLogos(ctx, logo, workspace, visit) }`,
		`package probe; func request() { _ = s.boundedOAuthAppIconAccess(ctx, name, owner, userID, true) }`,
		`package probe; func request() { _ = s.ownedImageAccess(ctx, name, userID, true) }`,
		`package probe; func request() { _ = s.InstalledReviewReferenceVisible(ctx, key, ref, query) }`,
		`package probe; func request() { _ = s.BeginResourceRead(ctx, access, kind, ref) }`,
		`package probe; func request() { _ = s.BeginIssueBootstrapRead(ctx, key, user, credential) }`,
		`package probe; func request() { _ = s.BeginGeneralBootstrapRead(ctx, key, user, credential) }`,
		`package probe; func request() { _ = s.mutateBoundedScopedIssuePoint(ctx, key, event, payload, profile, mutate) }`,
		`package probe; func request() { _ = s.ReadCommentActions(ctx, id) }`,
		`package probe; func request() { _ = s.SnapshotCommentActions(ctx, id) }`,
		`package probe; func request() { _ = s.CommentActionExists(ctx, id) }`,
		`package probe; func request() { _ = s.LoadValidationHeaders(ctx) }`,
		`package probe; func request() { _ = s.ReadIssueSuggestions(ctx, id) }`,
		`package probe; func request() { _ = s.ViewerProjectionScope(ctx, user) }`,
		`package probe; var callback = s.AuthorizationProjectionScope`,
		`package probe; var callback = s.IssueAuthorizationReleaseVisible`,
		`package probe; var callback = s.ReadIssueCreateTemplate`,
		`package probe; var callback = s.ProjectedWorkspaceWithScope`,
		`package probe; var callback = s.ProjectionScope`,
		`package probe; var callback = s.WithColdMetadataRead`,
		`package probe; var callback = s.WithColdMetadataMutation`,
		`package probe; var callback = s.withColdMetadataRequest`,
		`package probe; func request() { _ = s.CycleVisibleInProjection(ctx, scope, id, credential) }`,
		`package probe; var callback = s.WorkflowRetry`,
		`package probe; func request() { _ = s.ProjectVisibleInProjection(ctx, scope, id, credential) }`,
		`package probe; func request() { _ = s.ReadIssueSuggestion(ctx, id) }`,
		`package probe; func request() { _ = s.VisitIssueSuggestions(ctx, visit) }`,
		`package probe; func request() { _ = s.LabelVisibleInProjection(ctx, scope, id, credential) }`,
		`package probe; func request() { _ = s.ProjectedWorkspace(ctx, user) }`,
		`package probe; func request() { _ = s.mcpWorkspaceDataFrom(ctx, actor, paged) }`,
		`package probe; func request() { _ = s.TriageScoringInputs(ctx) }`,
		`package probe; func request() { _ = s.mutateBoundedIssueSuggestions(ctx, key, event, payload, mutate) }`,
		`package probe; func request() { _ = s.BeginRecurringNormalizationRead(ctx, key) }`,
		`package probe; func request() { _ = s.BeginInstalledResourcePointRead(ctx, key, kind, ref) }`,
		`package probe; func request() { _ = s.BeginProjectedInstalledResourcePointRead(ctx, access, kind, ref) }`,
		`package probe; func request() { _ = s.BeginTeamMaintenanceRead(ctx, key) }`,
		`package probe; func request() { _ = s.BeginPulseRead(ctx, key, true) }`,
		`package probe; func request() { _ = s.BeginPulseUnreadRead(ctx, key) }`,
		`package probe; func request() { _, _ = s.ReviewEditMetadata(ctx, key, ref, user, credential, false, false) }`,
		`package probe; func request() { _, _ = s.reviewActionData(w, r, false) }`,
		`package probe; func request() { _ = s.BeginPulseScheduleRead(ctx, key) }`,
		`package probe; func request() { _ = s.BeginNotificationVisibilityRead(ctx, access) }`,
		`package probe; func request() { _ = s.BeginMemberDirectoryRead(ctx, key, true) }`,
		`package probe; func tick() { _ = s.BeginNotificationDeliveryContextRead(ctx, key, statuses, now) }`,
		`package probe; func tick() { _ = s.DueIntegrationDeliveryIDs(ctx, key, now, visit) }`,
		`package probe; func request() { _ = s.BeginDocumentRead(ctx, key, user, credential, request) }`,
		`package probe; var callback = s.BeginDocumentDetailRead`,
		`package probe; var callback = s.BeginTeamSettingsRead`,
		`package probe; func request() { _ = s.BeginDocumentDirectoryRead(ctx, key, user, credential, request) }`,
		`package probe; func request() { _ = s.BeginTeamMemberRequestRead(ctx, key, user, credential, ref, false) }`,
		`package probe; func tick() { _ = s.BeginWebhookDeliveryRead(ctx, key, true) }`,
		`package probe; func tick() { _ = s.BeginWebhookAggregateRead(ctx, key) }`,
		`package probe; func tick() { _ = s.BeginLoopScheduleRead(ctx, key) }`,
		`package probe; func job() { _ = s.BeginChatDisplayRead(ctx, key, request) }`,
		`package probe; func job() { _ = s.BeginChatEventPolicyRead(ctx, key, request) }`,
		`package probe; func request() { _ = s.BeginApplicationAccessRead(ctx, id, projection) }`,
		`package probe; func request() { _ = s.BeginApplicationListRead(ctx, key) }`,
		`package probe; func request() { _ = s.BeginAgentSessionRead(ctx, key, match) }`,
		`package probe; func tick() { _ = s.BeginApplicationWebhookSweepRead(ctx, key) }`,
		`package probe; func tick() { _ = s.BeginApplicationSLAEventRead(ctx, key) }`,
		`package probe; func request() { _ = s.BeginApplicationTaskContextRead(ctx, key, user, request) }`,
		`package probe; func request() { _ = s.BeginResourceDirectoryRead(ctx, access, request) }`,
		`package probe; func request() { _, _ = s.BeginAuthorizedProjectConnectionRead(ctx, key, user, access) }`,
		`package probe; func tick() { _ = s.CommitPulseSummaries(ctx, key, candidates, prepare) }`,
		`package probe; func tick() { _ = s.RecordWebhookDeliveryFailure(ctx, key, failure) }`,
		`package probe; func tick() { _ = s.MutateFailingWebhookDisable(ctx, key, id, mutate) }`,
		`package probe; func job() { _ = s.BeginGitLabConnectionConfigsRead(ctx, key) }`,
		`package probe; func job() { _ = s.BeginDueNotificationDeliveryRead(ctx, key, statuses, now) }`,
	} {
		file, err := parser.ParseFile(token.NewFileSet(), "new.go", source, 0)
		if err != nil {
			t.Fatal(err)
		}
		if !scaleSnapshotConsumer(file) {
			t.Fatal("new full-workspace consumer escaped registration")
		}
	}
}

func TestScaleInventoryIncludesDynamicRouteBindings(t *testing.T) {
	fileSet := token.NewFileSet()
	file, err := parser.ParseFile(fileSet, "new.go", `package probe; func routes() { mux.HandleFunc(pattern, s.newHandler) }`, 0)
	if err != nil {
		t.Fatal(err)
	}
	bindings := []string{}
	ast.Inspect(file, func(node ast.Node) bool {
		if call, ok := node.(*ast.CallExpr); ok {
			binding, err := scaleRouteBinding(fileSet, call)
			if err != nil {
				t.Fatal(err)
			}
			bindings = append(bindings, binding)
		}
		return true
	})
	if !slices.Equal(bindings, []string{"EXPR pattern\ts.newHandler"}) {
		t.Fatalf("dynamic handler escaped registration: %q", bindings)
	}
}
