package store

import (
	"context"

	"flow/api/internal/domain"
)

// SharedDashboardAccess returns what decides a shared dashboard link: the
// dashboards stored under settingsKey, the teams, and each project's teams.
// The link has no session and nothing compared the installed copy with SQL
// for it. The copy is used only at the exact version SQL has now; otherwise
// these fields are read from SQL. A missing workspace returns sql.ErrNoRows.
func (s *SQLiteStore) SharedDashboardAccess(ctx context.Context, workspace, settingsKey string) (domain.Bootstrap, error) {
	var data domain.Bootstrap
	err := s.withCurrentRecords(ctx, workspace, []string{"settings", "teams", "teamSettings", "projects"}, func(owner *ResourceRead) (err error) {
		data, err = owner.source.Select(ctx, MetadataRecordScope{Read: []RecordKey{{Kind: "settings", ID: settingsKey}}}, 2<<20)
		if err != nil {
			return err
		}
		if err := owner.directoryTeams(ctx, &data, nil); err != nil {
			return err
		}
		return owner.visitNative(ctx, "projects", func(_ int, node metadataLogicalNode) error {
			header, err := owner.projectNode(ctx, node, "ID", "TeamIDs")
			if err != nil {
				return err
			}
			data.Projects = append(data.Projects, exactCopyValue(header).Interface().(domain.Project))
			return nil
		})
	})
	if err != nil {
		return domain.Bootstrap{}, err
	}
	return data, nil
}
