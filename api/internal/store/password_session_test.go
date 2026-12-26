package store

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Private until the corresponding account checks ship on main.
// Use separate pools even on SQLite. The driver callback runs after bcrypt
// and before the first statement of the write transaction.
func TestPrivatePasswordSessionOrder(t *testing.T) {
	config := scaleConfig(t)
	repo, _ := scaleStoreAt(t, config)
	peer, _ := scaleStoreAt(t, config)
	for _, order := range []string{"change first", "reset first", "login first"} {
		t.Run(order, func(t *testing.T) {
			ctx := t.Context()
			user := scaleUser(t, repo)
			kept := scaleSessionFor(t, repo, user)
			other := scaleSessionFor(t, repo, user)
			const next = "replacement-password"
			var reset string
			if order == "reset first" {
				var err error
				reset, err = peer.RequestPasswordReset(ctx, user.Email)
				if err != nil || reset == "" {
					t.Fatal("request reset", err)
				}
			}
			change := func(ctx context.Context) error {
				if reset != "" {
					return peer.ResetPassword(ctx, reset, next)
				}
				return peer.ChangePassword(ctx, user.ID, kept, "test-password", next)
			}
			var issued string
			login := func(ctx context.Context) error {
				checks := 0
				ctx = WithSQLStatementObserver(ctx, func(q string) {
					if strings.Contains(q, "FROM auth_users WHERE id=") && strings.Contains(q, "password_hash") &&
						(repo.dialect == "sqlite" || strings.HasSuffix(q, " FOR SHARE")) {
						checks++
					}
					if strings.HasPrefix(q, "INSERT INTO auth_sessions(") && checks != 1 {
						t.Errorf("account checks before session insert = %d, want 1", checks)
					}
				})
				var err error
				_, issued, err = repo.Login(ctx, user.Email, "test-password")
				return err
			}
			first, last := change, login
			if order == "login first" {
				first, last = login, change
			}
			ran := false
			paused := context.WithValue(ctx, beforeSessionBeginKey{}, sync.OnceValue(func() error {
				ran = true
				return first(ctx)
			}))
			err := last(paused)
			if !ran {
				t.Fatal("missed transaction boundary", err)
			}
			if order == "login first" {
				if err != nil || issued == "" {
					t.Fatal("login then change", err)
				}
			} else if !errors.Is(err, ErrAuthInvalid) || issued != "" {
				t.Fatal("expected a declined sign-in", err)
			}
			requirePasswordSessions(t, peer, user.ID, kept, reset == "")
			if valid, err := repo.SessionValid(ctx, other, user.ID); err != nil || valid {
				t.Fatal("other session", valid, err)
			}
			if _, token, err := repo.Login(ctx, user.Email, next); err != nil || token == "" {
				t.Fatal("new password", err)
			}
		})
	}
}

func requirePasswordSessions(t *testing.T, repo *SQLiteStore, userID, kept string, keep bool) {
	t.Helper()
	var count int
	if err := repo.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM auth_sessions WHERE user_id=?", userID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if valid, err := repo.SessionValid(t.Context(), kept, userID); err != nil || valid != keep || count != boolInt(keep) {
		t.Fatalf("sessions=%d current=%t want current=%t err=%v", count, valid, keep, err)
	}
}

func TestPrivatePasswordChangeRequiresLiveAccount(t *testing.T) {
	config := scaleConfig(t)
	repo, _ := scaleStoreAt(t, config)
	peer, _ := scaleStoreAt(t, config)
	for _, state := range []string{"deactivated", "deleted", "erased"} {
		t.Run(state, func(t *testing.T) {
			ctx := t.Context()
			user := scaleUser(t, repo)
			token := scaleSessionFor(t, repo, user)
			// Commit the account change after verification and before the password write.
			changed := false
			paused := context.WithValue(ctx, beforeSessionBeginKey{}, sync.OnceValue(func() error {
				var err error
				switch state {
				case "deactivated":
					_, err = peer.db.ExecContext(ctx, "UPDATE auth_users SET active=0 WHERE id=?", user.ID)
				case "deleted":
					_, err = peer.db.ExecContext(ctx, "UPDATE auth_users SET deleted_at=? WHERE id=?", formatStoredTime(time.Now()), user.ID)
				case "erased":
					err = peer.EraseAccount(ctx, user.ID)
				}
				changed = err == nil
				return err
			}))
			err := repo.ChangePassword(paused, user.ID, token, "test-password", "replacement-password")
			if !changed || !errors.Is(err, ErrAuthExpired) {
				t.Fatalf("account changed=%t, expected expired session, got %v", changed, err)
			}
		})
	}
}

func TestPrivateConcurrentPasswordChanges(t *testing.T) {
	config := scaleConfig(t)
	a, _ := scaleStoreAt(t, config)
	b, _ := scaleStoreAt(t, config)
	reader, _ := scaleStoreAt(t, config)
	user := scaleUser(t, a)
	current := "test-password"
	for range 4 {
		left := scaleSessionFor(t, a, user)
		right := scaleSessionFor(t, b, user)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		var ready atomic.Int32
		start := make(chan struct{})
		atBegin := func() context.Context {
			return context.WithValue(ctx, beforeSessionBeginKey{}, sync.OnceValue(func() error {
				if ready.Add(1) == 3 {
					close(start)
				}
				select {
				case <-start:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}))
		}
		type change struct {
			token, next string
			err         error
		}
		results := make(chan change, 2)
		login := make(chan error, 1)
		write := func(store *SQLiteStore, token, next string) {
			results <- change{token, next, store.ChangePassword(atBegin(), user.ID, token, current, next)}
		}
		go write(a, left, current+"-a")
		go write(b, right, current+"-b")
		go func() {
			_, _, err := reader.Login(atBegin(), user.Email, current)
			login <- err
		}()
		winner, other, loginErr := <-results, <-results, <-login
		cancel()
		if ready.Load() != 3 {
			t.Fatalf("only %d transactions reached the barrier", ready.Load())
		}
		if winner.err != nil {
			winner, other = other, winner
		}
		if winner.err != nil || !errors.Is(other.err, ErrAuthInvalid) {
			t.Fatalf("password changes: %v and %v", winner.err, other.err)
		}
		if loginErr != nil && !errors.Is(loginErr, ErrAuthInvalid) {
			t.Fatal("overlapping sign-in", loginErr)
		}
		requirePasswordSessions(t, reader, user.ID, winner.token, true)
		current = winner.next
		if _, token, err := reader.Login(t.Context(), user.Email, current); err != nil || token == "" {
			t.Fatal("committed password", err)
		}
	}
}

func TestPrivateSessionRequiresActiveAccount(t *testing.T) {
	config := scaleConfig(t)
	repo, _ := scaleStoreAt(t, config)
	peer, _ := scaleStoreAt(t, config)
	for _, kind := range []string{"password", "link", "external", "external email"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			user := scaleUser(t, repo)
			disabled := false
			paused := context.WithValue(ctx, beforeSessionBeginKey{}, sync.OnceValue(func() error {
				_, err := peer.db.ExecContext(ctx, "UPDATE auth_users SET active=0 WHERE id=?", user.ID)
				disabled = err == nil
				return err
			}))
			var issued string
			var err error
			switch kind {
			case "password":
				_, issued, err = repo.Login(paused, user.Email, "test-password")
			case "link":
				link, requestErr := repo.RequestLoginToken(ctx, user.Email)
				if requestErr != nil || link == "" {
					t.Fatal("request login link", requestErr)
				}
				_, issued, err = repo.LoginWithAuthToken(paused, user.Email, link, false)
			case "external":
				if err := repo.LinkExternalIdentity(ctx, user.ID, "oidc", "issuer", user.ID, "", "{}"); err != nil {
					t.Fatal(err)
				}
				_, issued, err = repo.LoginExternalIdentity(paused, "oidc", "issuer", user.ID, "", "", user.Name, "", "{}", false)
			case "external email":
				_, issued, err = repo.LoginExternal(paused, user.Email, user.Name, "", false)
			}
			if !disabled || !errors.Is(err, ErrAuthInvalid) || issued != "" {
				t.Fatalf("disabled=%t login error=%v", disabled, err)
			}
			requirePasswordSessions(t, peer, user.ID, "", false)
		})
	}
}
