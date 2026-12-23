package store

import (
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSummaryAccountCost(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		attempts, methods, calls, fences int
		want                             error
	}{
		{"retry", 2, 2, 2, 2, nil},
		{"profile", 1, 1, 0, 0, ErrResourceAccessChanged},
		{"method-before-profile", 1, 1, 0, 0, ErrAuthForbidden},
		{"expired-before-profile", 1, 0, 0, 0, ErrAuthForbidden},
		{"profile-at-fence", 1, 1, 1, 1, ErrResourceAccessChanged},
		{"profile-on-retry", 2, 2, 1, 0, ErrResourceAccessChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _, ws := coldIncrementalFixture(t)
			ctx := t.Context()
			member, token := rotationMember(t, f, true)
			view := coldIncrementalReloadedView(t, f, ws)
			changeProfile := func() error {
				_, err := f.db.ExecContext(ctx, "UPDATE auth_users SET display_name=? WHERE id=?", "updated member", member.ID)
				return err
			}
			if tc.calls == 0 {
				if err := changeProfile(); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "expired-before-profile" {
				if _, err := f.db.ExecContext(ctx, "UPDATE auth_sessions SET expires_at=? WHERE token_hash=?", "2000-01-01T00:00:00Z", tokenHash(token)); err != nil {
					t.Fatal(err)
				}
			}

			var attempts, methods, calls, fences, published int
			view.SetRealtimeSink(func(string, domain.RealtimeEvent) { published++ })
			write := WithProjectResourceSession(summaryEditContext(ctx, member), token, func(domain.Bootstrap, string, SessionAuthentication, bool, bool) bool {
				methods++
				return tc.name != "method-before-profile"
			})
			write = WithSQLStatementObserver(write, func(q string) {
				if strings.Contains(q, "FROM auth_sessions ") && strings.Contains(q, "LEFT JOIN auth_session_security p ") {
					attempts++
				}
				if strings.Contains(q, "FROM auth_users ") {
					// SQLite has no FOR SHARE. The callback boundary still
					// separates the snapshot from the live account check.
					if calls == 0 || attempts != calls || fences >= calls {
						t.Errorf("standalone account read during preparation, attempts=%d calls=%d", attempts, calls)
						return
					}
					if f.dialect != "sqlite" && !strings.Contains(q, " FOR SHARE") {
						t.Error("account check lost its shared lock")
					}
					fences++
				}
			})
			const summary = "account snapshot edit"
			err := editSummary(write, view, ws, summary, func(*domain.Bootstrap) error {
				calls++
				if calls != 1 {
					return nil
				}
				switch tc.name {
				case "retry":
					_, err := f.db.ExecContext(ctx, "UPDATE workspace_authz_epochs SET epoch=epoch+1 WHERE workspace_id=?", f.data.Workspace.ID)
					return err
				case "profile-at-fence":
					return changeProfile()
				case "profile-on-retry":
					// End this attempt before the fence. The next snapshot
					// must reject the new profile before a second callback.
					if err := changeProfile(); err != nil {
						return err
					}
					return ErrConcurrentWrite
				}
				return nil
			})
			if !errors.Is(err, tc.want) || attempts != tc.attempts || methods != tc.methods || calls != tc.calls || fences != tc.fences {
				t.Fatalf("err=%v attempts=%d methods=%d callbacks=%d fences=%d", err, attempts, methods, calls, fences)
			}
			committed := documentPointStoredProject(t, f, summaryProjectID).Summary == summary
			if tc.want == nil && (!committed || published != 1) || tc.want != nil && (committed || published != 0) {
				t.Fatalf("committed=%v published=%d", committed, published)
			}
		})
	}
}
