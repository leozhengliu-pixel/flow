package store

import (
	"errors"
	"strings"
	"testing"

	"flow/api/internal/domain"
)

func TestProjectSummarySessionPreparation(t *testing.T) {
	f, _, ws := coldIncrementalFixture(t)
	ctx := t.Context()
	actor, token := rotationMember(t, f, true)
	view := coldIncrementalReloadedView(t, f, ws)
	for _, provider := range []string{"legacy", "sso"} {
		if provider == "legacy" {
			if _, err := f.db.ExecContext(ctx, "DELETE FROM auth_session_security WHERE token_hash=?", tokenHash(token)); err != nil {
				t.Fatal(err)
			}
		} else if err := f.SetSessionAuthentication(ctx, token, provider, "workspace", true); err != nil {
			t.Fatal(err)
		}
		var checked, called bool
		var reads int
		write := WithProjectResourceSession(summaryEditContext(ctx, actor), token, func(_ domain.Bootstrap, _ string, auth SessionAuthentication, _, _ bool) bool {
			checked = true
			if auth.Provider != provider || (auth.MFAVerifiedAt != nil) != (provider == "sso") || (auth.Issuer == "workspace") != (provider == "sso") {
				t.Errorf("incorrect session policy for %s", provider)
			}
			return true
		})
		write = WithSQLStatementObserver(write, func(q string) {
			if !called && (strings.Contains(q, "FROM auth_sessions ") || strings.Contains(q, "FROM auth_session_security ")) {
				reads++
			}
		})
		err := editSummary(write, view, ws, "edited "+provider, func(*domain.Bootstrap) error { called = true; return nil })
		if err != nil || !called || !checked || reads != 1 {
			t.Errorf("provider=%s prepared=%v checked=%v reads=%d err=%v", provider, called, checked, reads, err)
		}
	}
	if _, err := f.db.ExecContext(ctx, "UPDATE auth_sessions SET created_at=? WHERE token_hash=?", "invalid", tokenHash(token)); err != nil {
		t.Fatal(err)
	}
	for _, allow := range []bool{false, true} {
		write := WithProjectResourceSession(summaryEditContext(ctx, actor), token, func(domain.Bootstrap, string, SessionAuthentication, bool, bool) bool { return allow })
		err := editSummary(write, view, ws, "must not commit", func(*domain.Bootstrap) error { t.Fatal("invalid issue date reached callback"); return nil })
		if err == nil || errors.Is(err, ErrAuthForbidden) == allow {
			t.Fatalf("method allowed=%v, got %v", allow, err)
		}
	}
}
