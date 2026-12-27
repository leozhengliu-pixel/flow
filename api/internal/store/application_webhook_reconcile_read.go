package store

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"

	"flow/api/internal/domain"
)

// BeginApplicationWebhookReconcileRead owns the installed inputs of the
// application webhook reconcile: the workspace identity, every
// application-managed webhook whole and in order, and the live grants (not
// revoked, with a client) as client/user headers in order. The reconcile reads
// nothing else of them, so the selection keeps its decisions.
func (s *SQLiteStore) BeginApplicationWebhookReconcileRead(ctx context.Context, workspace string, hasConfiguredHooks bool) (_ *WebhookDeliveryRead, found bool, err error) {
	ctx = context.WithValue(metadataLogicalUnpinnedContext(ctx), metadataWorkLeaseKey{}, nil)
	read, found, err := s.BeginWebhookDeliveryRead(ctx, workspace, false)
	if err != nil || !found {
		return nil, found, err
	}
	defer func() {
		if err != nil {
			read.Close()
		}
	}()
	err = read.field("webhooks").Children(ctx, func(_ reflect.Value, record metadataLogicalNode) error {
		managed, err := issueHotField(ctx, record, "ManagedBy")
		if err != nil {
			return err
		}
		if match, err := managed.StringEqual(ctx, "application"); err != nil || !match {
			return err
		}
		cost, err := issueHotProjectionCost(ctx, record, nil)
		if err != nil {
			return err
		}
		if err := read.reserve(ctx, cost); err != nil {
			return err
		}
		value, err := record.Value(ctx, int(record.cost))
		if err != nil {
			return err
		}
		read.Data.Webhooks = append(read.Data.Webhooks, value.Interface().(domain.Webhook))
		return nil
	})
	if err != nil {
		return nil, true, err
	}
	if !hasConfiguredHooks && len(read.Data.Webhooks) == 0 {
		return read, true, ctx.Err()
	}
	// Headers of revoked or client-less grants are visited, never retained.
	texts := func(record metadataLogicalNode, names ...string) ([]string, error) {
		values := make([]string, len(names))
		cost := uint64(512)
		nodes := make([]metadataLogicalNode, len(names))
		for i, name := range names {
			node, err := issueHotField(ctx, record, name)
			if err != nil {
				return nil, err
			}
			if node.typ == nil || node.typ.Kind() != reflect.String || node.cost > uint64(metadataWorkBytes())/4 {
				return nil, ErrMetadataRecordQuery
			}
			nodes[i] = node
			cost += node.cost * 2
		}
		if err := read.reserve(ctx, cost); err != nil {
			return nil, err
		}
		for i, node := range nodes {
			value, err := node.Value(ctx, int(node.cost))
			if err != nil {
				return nil, err
			}
			values[i] = value.String()
		}
		return values, nil
	}
	absent := func(record metadataLogicalNode, name string) (bool, error) {
		node, err := issueHotField(ctx, record, name)
		if err != nil {
			return false, err
		}
		if node.typ == nil || node.typ.Kind() != reflect.Pointer {
			return false, ErrMetadataRecordQuery
		}
		return node.isNil(ctx)
	}
	err = read.field("oauthAuthorizations").Children(ctx, func(_ reflect.Value, record metadataLogicalNode) error {
		live, err := absent(record, "RevokedAt")
		if err != nil || !live {
			return err
		}
		client, err := issueHotField(ctx, record, "ClientID")
		if err != nil {
			return err
		}
		if empty, err := client.StringEqual(ctx, ""); err != nil || empty {
			return err
		}
		values, err := texts(record, "ClientID", "UserID")
		if err != nil {
			return err
		}
		read.Data.OAuthAuthorizations = append(read.Data.OAuthAuthorizations, domain.OAuthAuthorization{ClientID: values[0], UserID: values[1]})
		return nil
	})
	if err != nil {
		return nil, true, err
	}
	return read, true, ctx.Err()
}

// ApplicationGrantTeams names, for each of the people who can still sign in to
// the workspace, the public teams that person may read. An application they
// authorized for themselves gets webhook events of these teams. Development
// workspaces keep their members elsewhere, so there everyone reads them all.
func (s *SQLiteStore) ApplicationGrantTeams(ctx context.Context, workspace string, userIDs []string, development bool) (map[string][]string, error) {
	result := make(map[string][]string, len(userIDs))
	if len(userIDs) == 0 {
		return result, ctx.Err()
	}
	if s.metadataResidency != nil {
		ctx = trackMetadataWorkDemand(ctx)
		admitted, release, err := s.admitMetadataWork(ctx, visibilityPolicy)
		if err != nil {
			return nil, err
		}
		defer release()
		ctx = admitted
	}
	data, found, err := s.visibilityPolicy(workspace)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrAuthForbidden
	}
	scope, public := NewDocumentLinkScope(data.Teams, data.TeamSettings), []string{}
	for _, team := range data.Teams {
		if team.ArchivedAt == nil && team.RetiredAt == nil && !scope.TeamClosed(team.ID) {
			public = append(public, team.ID)
		}
	}
	slices.Sort(public)
	if development {
		for _, id := range userIDs {
			result[id] = public
		}
		return result, ctx.Err()
	}
	read := func(ids []string) error {
		people, args := bindList("m.user_id", ids)
		// Members read every public team, guests only those they were added to.
		rows, err := s.db.QueryContext(ctx, `SELECT m.user_id,m.role,t.team_id FROM workspace_memberships m JOIN auth_users u ON u.id=m.user_id
			LEFT JOIN team_memberships t ON t.workspace_id=m.workspace_id AND t.user_id=m.user_id AND m.role IN ('guest','app')
			WHERE m.workspace_id=? AND m.status='active' AND u.active=1 AND u.deleted_at IS NULL AND `+people, append([]any{data.Workspace.ID}, args...)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, role string
			var team sql.NullString
			if err := rows.Scan(&id, &role, &team); err != nil {
				return err
			}
			if role != "guest" && role != "app" {
				result[id] = public
				continue
			}
			teams := result[id]
			if _, readable := slices.BinarySearch(public, team.String); readable {
				teams = append(teams, team.String)
			}
			result[id] = teams
		}
		return rows.Err()
	}
	for start := 0; start < len(userIDs); start += 500 {
		if err := read(userIDs[start:min(start+500, len(userIDs))]); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// BeginApplicationWebhookInstallationsRead resolves only the active external
// installations relevant to the current reconcile. The caller already owns
// the global client registry. Only the installation's own team policy is read.
func (s *SQLiteStore) BeginApplicationWebhookInstallationsRead(ctx context.Context, workspace string, webhookClient func(string) bool) (*ApplicationListRead, error) {
	if webhookClient == nil {
		return nil, ErrMetadataRecordQuery
	}
	if s.BoundedMetadataEnabled() {
		return s.beginApplicationListRead(ctx, workspace, webhookClient)
	}
	items, err := s.listApplicationInstallations(ctx, workspace)
	if err != nil {
		return nil, err
	}
	items = slices.DeleteFunc(items, func(item domain.ApplicationInstallation) bool {
		return item.Builtin || !item.Active || !webhookClient(item.ClientID)
	})
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := range items {
		home := s.workspaces[items[i].WorkspaceKey]
		items[i].ResolveTeamAccess(home.Teams, home.TeamSettings)
	}
	return &ApplicationListRead{Applications: items}, ctx.Err()
}

func (s *SQLiteStore) readApplicationWebhookInstallation(ctx context.Context, tx *sqlTx, userID string, webhookClient func(string) bool) (*ApplicationAccessRead, error) {
	r := &ApplicationAccessRead{store: s}
	keep := false
	defer func() {
		if !keep {
			r.Close()
		}
	}()
	if err := r.charge(ctx, 256<<10); err != nil {
		return nil, err
	}
	input, size, err := s.applicationInstallationInput(ctx, tx, userID)
	if err != nil {
		return nil, err
	}
	if _, err := r.installation(ctx, input, size, applicationAccessWebhook); err != nil {
		return nil, err
	}
	a := &r.Installation
	if a.Builtin || !a.Active || !webhookClient(a.ClientID) {
		return nil, ctx.Err()
	}
	// Preserve the JSON workspace key, including an absent home. Use the
	// current installed generation independently of an enclosing context pin.
	var home *metadataLogicalSource
	if a.WorkspaceKey != "" {
		read, found, err := s.BeginInstalledMetadataRead(metadataLogicalUnpinnedContext(ctx), a.WorkspaceKey)
		if err != nil {
			return nil, err
		}
		if found {
			defer read.Close()
			home = read.source
		}
	}
	if err := r.teams(ctx, home); err != nil {
		return nil, err
	}
	keep = true
	return r, nil
}

// ApplicationWebhookClientsRead owns, by client ID, the webhook settings of
// every workspace's OAuth applications: ID, ClientID, Name, WebhookEnabled,
// WebhookURL and WebhookResourceTypes, the fields the reconcile reads.
type ApplicationWebhookClientsRead struct {
	Apps map[string]domain.OAuthApplication
	// Uncovered names the workspaces skipped because the store cannot serve
	// them (ErrBoundedMetadataCoverage), as the original index skips a
	// workspace it cannot read.
	Uncovered []string
	Missing   bool // A key disappeared after WorkspaceKeys returned.
	release   []func()
	once      sync.Once
}

func (r *ApplicationWebhookClientsRead) Close() {
	if r != nil {
		r.once.Do(func() {
			r.Apps = nil
			for _, release := range r.release {
				release()
			}
			r.release = nil
		})
	}
}

// BeginApplicationWebhookClientsRead indexes the installed OAuth applications
// of the workspaces in WorkspaceKeys order, each in collection order, so a
// client ID found in several workspaces maps to the last, as the original
// index does. A workspace no longer installed, or one the coverage check
// refused, is skipped.
func (s *SQLiteStore) BeginApplicationWebhookClientsRead(ctx context.Context) (_ *ApplicationWebhookClientsRead, err error) {
	if !s.BoundedMetadataEnabled() {
		return nil, ErrBoundedMetadataCoverage
	}
	ctx = context.WithValue(metadataLogicalUnpinnedContext(ctx), metadataWorkLeaseKey{}, nil)
	result := &ApplicationWebhookClientsRead{Apps: map[string]domain.OAuthApplication{}}
	defer func() {
		if err != nil {
			result.Close()
		}
	}()
	reserve := func(cost int) error {
		_, release, err := s.tryAdmitAdditionalMetadataWork(ctx, cost)
		if err == nil {
			result.release = append(result.release, release)
		}
		return err
	}
	if err := reserve(4096); err != nil {
		return nil, err
	}
	fields := strings.Fields("ID ClientID Name WebhookEnabled WebhookURL WebhookResourceTypes")
	for _, workspace := range s.WorkspaceKeys() {
		read, found, err := s.BeginWebhookDeliveryRead(ctx, workspace, false)
		if errors.Is(err, ErrBoundedMetadataCoverage) {
			result.Uncovered = append(result.Uncovered, workspace)
			continue
		}
		if err != nil {
			return nil, err
		}
		if !found {
			result.Missing = true
			continue
		}
		err = read.field("oauthApplications").Children(ctx, func(_ reflect.Value, record metadataLogicalNode) error {
			var app domain.OAuthApplication
			if err := read.project(ctx, record, reflect.ValueOf(&app).Elem(), fields); err != nil {
				return err
			}
			cost := 1024 + 2*(len(app.ID)+len(app.ClientID)+len(app.Name)+len(app.WebhookURL))
			for _, value := range app.WebhookResourceTypes {
				cost += 64 + 2*len(value)
			}
			if err := reserve(cost); err != nil {
				return err
			}
			result.Apps[app.ClientID] = app
			return nil
		})
		read.Close()
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}

// ConfirmWebhookClientRemoval checks clients missing from the installed index across all workspaces.
func (s *SQLiteStore) ConfirmWebhookClientRemoval(ctx context.Context, clientID string) error {
	table, match, args := s.oauthClientLookup(s.jsonText("data", "clientId"), clientID)
	var found bool
	if err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM "+table+" WHERE field='oauthApplications' AND "+match+")", args...).Scan(&found); err != nil {
		return err
	}
	if found {
		return ErrResourceAccessChanged
	}
	return nil
}
