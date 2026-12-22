package store

import (
	"context"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func init() {
	familyMember = func(t *testing.T, f scaleFixture) (domain.User, string) { return rotationMember(t, f, true) }
	familyAuthority = func(t *testing.T, view *SQLiteStore, workspace string, member domain.User, token string) context.Context {
		return WithWriteAuthority(ContextWithActor(t.Context(), member), admittedAuthority(t, view, workspace, member.ID, token, 30*24*time.Hour, nil))
	}
}
