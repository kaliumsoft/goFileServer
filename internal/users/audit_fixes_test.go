package users

import (
	"strings"
	"testing"
	"time"
)

// An IdP admin grant lapses when the identity does not log in again (removed or disabled at the IdP).
func TestIdPAdminGrantLapsesWithoutNewLogin(t *testing.T) {
	s, ctx := testService(t)
	u, err := s.ProvisionOIDC(ctx, "provider-a", "subject", OIDCProfile{Username: "bob"}, nil, true)
	if err != nil || !u.IsAdmin {
		t.Fatalf("grant not effective after login: %+v, %v", u, err)
	}
	if _, err := s.DB.Exec(ctx, `UPDATE identities SET admin_until = ? WHERE provider = ? AND subject = ?`,
		time.Now().Add(-time.Second).Unix(), "provider-a", "subject"); err != nil {
		t.Fatal(err)
	}
	if u, err := s.ByID(ctx, u.ID); err != nil || u.IsAdmin {
		t.Fatalf("expired IdP grant still admin: %+v, %v", u, err)
	}
}

// A self-service password change revokes app passwords, so a leaked password cannot keep a desktop client's access.
func TestChangePasswordRevokesAppPasswords(t *testing.T) {
	s, ctx := testService(t)
	u := mustCreate(t, s, ctx, "carol", false)
	app, err := s.NewAppPassword(ctx, u.ID, "desktop")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.CheckAppPassword(ctx, "carol", app); !ok {
		t.Fatal("new app password rejected")
	}
	if err := s.ChangePassword(ctx, u.ID, "another-password-456"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.CheckAppPassword(ctx, "carol", app); ok {
		t.Fatal("app password survived the account password change")
	}
	if _, ok, _ := s.CheckPassword(ctx, "carol", "another-password-456"); !ok {
		t.Fatal("new account password rejected")
	}
}

// An admin reset signs the account out everywhere in the same step as the password change.
func TestResetPasswordRevokesSessionsAndAppPasswords(t *testing.T) {
	s, ctx := testService(t)
	u := mustCreate(t, s, ctx, "erin", false)
	app, err := s.NewAppPassword(ctx, u.ID, "desktop")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO sessions (token_hash, user_id, created_at, ip, user_agent) VALUES ('h', ?, 0, '', '')`, u.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.ResetPassword(ctx, u.ID, "fresh-password-789"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.CheckAppPassword(ctx, "erin", app); ok {
		t.Fatal("app password survived the reset")
	}
	var n int
	if err := s.DB.QueryRow(ctx, `SELECT COUNT(*) FROM sessions WHERE user_id = ?`, u.ID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("sessions after reset: %d, %v", n, err)
	}
}

// IdP claims are stored without control characters and within length limits.
func TestOIDCClaimsAreCleaned(t *testing.T) {
	if got := claimText("  Ann\x00\n Lee  ", 100); got != "Ann Lee" && got != "AnnLee" {
		t.Fatalf("control characters kept: %q", got)
	}
	if got := claimText(strings.Repeat("é", 300), 100); len([]rune(got)) != 100 {
		t.Fatalf("length not capped: %d", len([]rune(got)))
	}
}
