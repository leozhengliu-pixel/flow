package store

import (
	"context"

	"flow/api/internal/domain"
)

// DocumentTrashRecipient reads one subscriber and their live team grants.
func (s *SQLiteStore) DocumentTrashRecipient(ctx context.Context, workspaceID, userID string) (domain.User, string, []string, error) {
	user, role, memberships, err := s.resourceAccessPrincipal(s.db.withCriticalReads(ctx), workspaceID, userID)
	if err != nil {
		return domain.User{}, "", nil, err
	}
	teams := make([]string, 0, len(memberships))
	for _, membership := range memberships {
		teams = append(teams, membership.TeamID)
	}
	return user, role, teams, nil
}
