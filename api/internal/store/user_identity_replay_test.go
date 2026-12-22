package store

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"flow/api/internal/domain"
	"flow/api/internal/idgen"
)

// The UPDATE observer fires after the journal has opened a transaction.
// Instead, arm on the SELECT and wait for the next snapshot check. For a
// registered person the next check is sqlDatabase.ExecContext entry, after
// Scan has closed the row and before any implicit write transaction.
type identityReplayContext struct {
	context.Context
	armed atomic.Bool
	erase func()
}

func (c *identityReplayContext) Value(key any) any {
	if _, ok := key.(workspaceReadKey); ok && c.armed.Swap(false) {
		c.erase()
	}
	return c.Context.Value(key)
}

func TestAccountIdentityReplay(t *testing.T) {
	f := journalScaleDatabase(t)
	for _, mode := range []string{"profile", "member"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			email := idgen.New("identity-") + "@example.test"
			u, _, err := f.Register(ctx, "Original name", email, "example-long-password")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := f.EraseAccount(context.Background(), u.ID); err != nil {
					t.Error(err)
				}
			})
			update := func(write context.Context, name string) (domain.User, error) {
				if mode == "profile" {
					return f.UpdateProfile(write, u.ID, name, u.Name, "avatar")
				}
				return f.UpdateMemberIdentity(write, u.ID, name, u.Name, email)
			}
			if got, err := update(ctx, "Live name"); err != nil || got.DisplayName != "Live name" {
				t.Fatalf("live edit: %v", err)
			}
			erased := false
			between := &identityReplayContext{erase: func() {
				if err := f.EraseAccount(ctx, u.ID); err != nil {
					t.Fatal(err)
				}
				erased = true
			}}
			between.Context = WithSQLStatementObserver(ctx, func(query string) {
				if strings.HasPrefix(query, "SELECT id,email,name,display_name,avatar_url,email_verified_at,active,deleted_at FROM auth_users WHERE id=") {
					between.armed.Store(true)
				}
				if strings.HasPrefix(query, "UPDATE auth_users SET ") && !erased {
					t.Fatal("missed the pre-write boundary")
				}
			})
			if _, err := update(between, "Delayed name"); !erased || !errors.Is(err, ErrAuthForbidden) {
				t.Errorf("delayed edit after erase=%v: %v", erased, err)
			}
			if _, err := update(ctx, "Another name"); !errors.Is(err, ErrAuthForbidden) {
				t.Errorf("already erased: %v", err)
			}
			want := domain.DeletedUserIdentity(u.ID)
			got, err := f.authUserByID(ctx, u.ID)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("erased account changed: %v", err)
			}
			if _, err := f.UpdateProfile(ctx, u.ID, want.DisplayName, want.Name, ""); !errors.Is(err, ErrAuthForbidden) {
				t.Errorf("anonymous profile no-op: %v", err)
			}
		})
	}
}
