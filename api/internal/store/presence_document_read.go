package store

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync"

	"flow/api/internal/domain"
)

// DocumentPolicy supplies only the teams the document's grants may name.
func (r *PointAuthorization) DocumentPolicy(document domain.Document) domain.Bootstrap {
	teams, settings := authorizationTeamPolicy(r.source, documentPolicyTeamIDs(document))
	return domain.Bootstrap{Workspace: r.Workspace, Viewer: r.Viewer, ViewerRole: r.Role, Teams: teams, TeamSettings: settings, TeamMembers: r.members}
}

func documentPolicyTeamIDs(document domain.Document) []string {
	ids := append(slices.Clone(document.TeamIDs), document.InheritedTeamIDs...)
	for _, grant := range document.Permissions {
		if grant.SubjectType == "team" {
			ids = append(ids, grant.SubjectID)
		}
	}
	return ids
}

func (r *PointAuthorization) PresenceDocument(ctx context.Context, ref string) (document domain.Document, found bool, err error) {
	err = r.owner.visitNative(ctx, "documents", func(_ int, node metadataLogicalNode) error {
		matched := false
		if err := node.Children(ctx, func(key reflect.Value, field metadataLogicalNode) error {
			if key.String() != "ID" && key.String() != "SlugID" {
				return nil
			}
			match, err := field.StringEqual(ctx, ref)
			matched = matched || match
			return err
		}); err != nil || !matched {
			return err
		}
		value, err := r.owner.presenceDocumentFields(ctx, node)
		if err != nil {
			return err
		}
		document, found = value, true
		return ErrMetadataIterationDone
	})
	return document, found, err
}

// PresenceDocumentRead owns only literal documentRole inputs. It is a trusted
// installed lookup, not authorization or a complete document.
type PresenceDocumentRead struct {
	Found        bool
	Document     domain.Document
	documentNode metadataLogicalNode
	source       *InstalledMetadataRead
	owner        *ResourceRead
	once         sync.Once
}

func (r *PresenceDocumentRead) Close() {
	if r != nil {
		r.once.Do(func() {
			r.Found, r.Document = false, domain.Document{}
			r.documentNode = metadataLogicalNode{}
			if r.source != nil {
				r.source.Close()
				r.source = nil
			}
			if r.owner != nil {
				r.owner.Close()
				r.owner = nil
			}
		})
	}
}

// BeginPresenceDocumentRead preserves DocumentByID's first installed ID-or-
// current-slug match. Previous slugs are ignored. The returned bool describes
// workspace existence; Found separately describes the document match.
func (s *SQLiteStore) BeginPresenceDocumentRead(ctx context.Context, workspace, ref string) (_ *PresenceDocumentRead, found bool, err error) {
	if !s.BoundedMetadataEnabled() {
		return nil, false, ErrBoundedMetadataCoverage
	}
	// The literal accessor has no context and does not borrow a policy read's
	// installed generation. Each lookup observes the current registry source.
	ctx = context.WithValue(metadataLogicalUnpinnedContext(ctx), metadataWorkLeaseKey{}, nil)
	source, found, err := s.BeginInstalledMetadataRead(ctx, workspace)
	if err != nil || !found {
		return nil, found, err
	}
	read := &PresenceDocumentRead{source: source, owner: &ResourceRead{store: s}}
	defer func() {
		if err != nil {
			read.Close()
		}
	}()
	if err = read.owner.reserve(ctx, 64<<10); err != nil {
		return nil, true, err
	}
	err = source.source.VisitFields(ctx, func(name string, documents metadataLogicalNode) error {
		if name != "documents" {
			return nil
		}
		err := documents.Children(ctx, func(_ reflect.Value, document metadataLogicalNode) error {
			matched := false
			if err := document.Children(ctx, func(key reflect.Value, value metadataLogicalNode) error {
				if key.String() != "ID" && key.String() != "SlugID" {
					return nil
				}
				equal, err := value.StringEqual(ctx, ref)
				matched = matched || equal
				return err
			}); err != nil || !matched {
				return err
			}
			result, err := read.owner.presenceDocumentFields(ctx, document)
			if err != nil {
				return err
			}
			read.Document = result
			read.documentNode = document
			read.Found = true
			return ErrMetadataIterationDone
		})
		if errors.Is(err, ErrMetadataIterationDone) {
			err = nil
		}
		return err
	})
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return nil, true, err
	}
	return read, true, nil
}

func (r *ResourceRead) presenceDocumentFields(ctx context.Context, node metadataLogicalNode) (domain.Document, error) {
	value, err := r.projectNode(ctx, node, "ID", "SlugID", "TeamIDs", "InheritedTeamIDs", "Restricted")
	if err != nil {
		return domain.Document{}, err
	}
	document := value.Interface().(domain.Document)
	err = node.Children(ctx, func(key reflect.Value, field metadataLogicalNode) error {
		switch key.String() {
		case "Creator":
			value, err := r.projectNode(ctx, field, "ID")
			if err == nil {
				document.Creator = value.Interface().(domain.User)
			}
			return err
		case "Permissions":
			absent, err := field.isNil(ctx)
			if err != nil || absent {
				return err
			}
			document.Permissions = []domain.DocumentPermission{}
			return field.Children(ctx, func(_ reflect.Value, permission metadataLogicalNode) error {
				value, err := r.projectNode(ctx, permission, "SubjectType", "SubjectID", "Role")
				if err == nil {
					document.Permissions = append(document.Permissions, value.Interface().(domain.DocumentPermission))
				}
				return err
			})
		}
		return nil
	})
	return document, err
}
