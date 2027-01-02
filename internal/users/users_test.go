package users

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"kaliumstorage/internal/dbtest"
	"kaliumstorage/internal/files"
)

func testService(t *testing.T) (*Service, context.Context) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	d := dbtest.Open(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	fs, err := files.New(ctx, d, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fs.Close)
	return &Service{DB: d, Files: fs}, ctx
}

func mustCreate(t *testing.T, s *Service, ctx context.Context, name string, admin bool) *User {
	t.Helper()
	u, err := s.Create(ctx, name, "", "", "test-password-123", admin)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestLastLocalAdministratorCannotBeDisabledOrDemoted(t *testing.T) {
	s, ctx := testService(t)
	admin := mustCreate(t, s, ctx, "admin", true)
	for _, change := range []struct{ admin, disabled bool }{{false, false}, {true, true}} {
		if err := s.Update(ctx, admin.ID, "Admin", "", change.admin, change.disabled, -1); !errors.Is(err, ErrLastAdmin) {
			t.Fatalf("last administrator update: %v", err)
		}
	}
	other := mustCreate(t, s, ctx, "other-admin", true)
	if err := s.Update(ctx, admin.ID, "Admin", "admin@example.test", false, true, 123); err != nil {
		t.Fatal(err)
	}
	got, err := s.ByID(ctx, admin.ID)
	if err != nil || got.IsAdmin || got.LocalAdmin || !got.Disabled || got.Quota != 123 {
		t.Fatalf("updated user: %+v, %v", got, err)
	}
	if _, ok, _ := s.CheckPassword(ctx, admin.Username, "test-password-123"); ok {
		t.Fatal("disabled account authenticated")
	}
	if err := s.Update(ctx, other.ID, "Other", "", true, false, -2); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid quota: %v", err)
	}
	if err := s.Update(ctx, 9999, "Missing", "", false, false, -1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown account update: %v", err)
	}
}

func TestOIDCIdentitiesDoNotLinkUsernameOrEmailCollisions(t *testing.T) {
	s, ctx := testService(t)
	local := mustCreate(t, s, ctx, "alice", false)
	profile := OIDCProfile{Username: "alice", DisplayName: "OIDC Alice", Email: "alice@example.test"}
	u, err := s.ProvisionOIDC(ctx, "authentik", "subject-one", profile, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if u.ID == local.ID || u.Username == local.Username {
		t.Fatal("OIDC subject linked to an unrelated local account")
	}
	profile.Username = "changed-name"
	profile.DisplayName = "New display name"
	again, err := s.ProvisionOIDC(ctx, "authentik", "subject-one", profile, nil, false)
	if err != nil || again.ID != u.ID || again.Username != u.Username || again.DisplayName != profile.DisplayName {
		t.Fatalf("stable identity: %+v, %v", again, err)
	}
	other, err := s.ProvisionOIDC(ctx, "second-provider", "subject-one", profile, nil, false)
	if err != nil || other.ID == u.ID {
		t.Fatalf("provider collision: %+v, %v", other, err)
	}
	invalid, err := s.ProvisionOIDC(ctx, "authentik", "unsafe-subject", OIDCProfile{Username: "../bad username"}, nil, false)
	if err != nil || !validName.MatchString(invalid.Username) {
		t.Fatalf("unsafe preferred username was not normalized: %+v, %v", invalid, err)
	}
}

func TestOIDCRevokesOnlyItsOwnGroupAndAdminGrants(t *testing.T) {
	s, ctx := testService(t)
	u, err := s.ProvisionOIDC(ctx, "provider-a", "subject", OIDCProfile{Username: "alice"}, []string{"engineering", "admins"}, true)
	if err != nil {
		t.Fatal(err)
	}
	localGroup, err := s.CreateGroup(ctx, "local-team")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetGroups(ctx, u.ID, []int64{localGroup.ID}); err != nil {
		t.Fatal(err)
	}
	if !u.IsAdmin || u.LocalAdmin {
		t.Fatalf("provider admin grant not effective: %+v", u)
	}
	u, err = s.ProvisionOIDC(ctx, "provider-a", "subject", OIDCProfile{Username: "alice"}, []string{"engineering"}, false)
	if err != nil || u.IsAdmin {
		t.Fatalf("provider admin not revoked: %+v, %v", u, err)
	}
	groups, err := s.Memberships(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 2 || groups[0].Name != "engineering" || groups[1].Name != "local-team" {
		t.Fatalf("provider/local group grants: %+v", groups)
	}
	if err := s.SetGroups(ctx, u.ID, nil); err != nil {
		t.Fatal(err)
	}
	groups, err = s.Memberships(ctx, u.ID)
	if err != nil || len(groups) != 1 || groups[0].Name != "engineering" {
		t.Fatalf("local update removed provider membership: %+v, %v", groups, err)
	}
}

func TestGroupChangesAreAtomicAndValidateRecipients(t *testing.T) {
	s, ctx := testService(t)
	u := mustCreate(t, s, ctx, "alice", false)
	g, err := s.CreateGroup(ctx, "team")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetGroups(ctx, u.ID, []int64{g.ID}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetGroups(ctx, u.ID, []int64{9999}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown group: %v", err)
	}
	groups, err := s.Memberships(ctx, u.ID)
	if err != nil || len(groups) != 1 || groups[0].ID != g.ID {
		t.Fatalf("failed update lost previous membership: %+v, %v", groups, err)
	}
	if err := s.SetGroups(ctx, 9999, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown user: %v", err)
	}
	if err := s.DeleteGroup(ctx, g.ID); err != nil {
		t.Fatal(err)
	}
	groups, err = s.Memberships(ctx, u.ID)
	if err != nil || len(groups) != 0 {
		t.Fatalf("group deletion left membership: %+v, %v", groups, err)
	}
}

func TestConcurrentAdminDemotionsLeaveOneLocalAdministrator(t *testing.T) {
	s, ctx := testService(t)
	a := mustCreate(t, s, ctx, "admin-a", true)
	b := mustCreate(t, s, ctx, "admin-b", true)
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, u := range []*User{a, b} {
		wg.Add(1)
		go func(u *User) {
			defer wg.Done()
			results <- s.Update(ctx, u.ID, u.DisplayName, "", false, false, -1)
		}(u)
	}
	wg.Wait()
	close(results)
	var changed, protected int
	for err := range results {
		switch {
		case err == nil:
			changed++
		case errors.Is(err, ErrLastAdmin):
			protected++
		default:
			t.Fatal(err)
		}
	}
	if changed != 1 || protected != 1 {
		t.Fatalf("concurrent demotions: changed=%d protected=%d", changed, protected)
	}
}

func TestLocalAccountNamesAndPasswordsRemainSafe(t *testing.T) {
	s, ctx := testService(t)
	u := mustCreate(t, s, ctx, "Alice", false)
	if u.Quota != -1 {
		t.Fatalf("default quota: %d", u.Quota)
	}
	if _, err := s.Create(ctx, "alice", "", "", "", false); !errors.Is(err, ErrExists) {
		t.Fatalf("case-folded home collision: %v", err)
	}
	if found, ok, _ := s.CheckPassword(ctx, "ALICE", "test-password-123"); !ok || found.ID != u.ID {
		t.Fatal("case-insensitive local login failed")
	}
	if err := s.SetPassword(ctx, u.ID, "short"); !errors.Is(err, ErrWeakPassword) {
		t.Fatalf("weak reset password: %v", err)
	}
	if err := s.SetPassword(ctx, 9999, "test-password-456"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("reset unknown account: %v", err)
	}
}

func TestAdminDeleteRevokeRename(t *testing.T) {
	s, ctx := testService(t)
	admin := mustCreate(t, s, ctx, "boss", true)
	bob := mustCreate(t, s, ctx, "bob", false)
	if err := s.Delete(ctx, admin.ID); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("delete last admin: %v", err)
	}
	if _, err := s.NewAppPassword(ctx, bob.ID, "phone"); err != nil {
		t.Fatal(err)
	}
	aps, err := s.AppPasswords(ctx)
	if err != nil || len(aps) != 1 || aps[0].UserID != bob.ID {
		t.Fatalf("app passwords: %v %v", aps, err)
	}
	if err := s.RevokeAppPassword(ctx, aps[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeAppPassword(ctx, aps[0].ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoke twice: %v", err)
	}
	a, _ := s.CreateGroup(ctx, "a")
	b, _ := s.CreateGroup(ctx, "b")
	if err := s.RenameGroup(ctx, a.ID, "b"); !errors.Is(err, ErrExists) {
		t.Fatalf("rename onto existing: %v", err)
	}
	if err := s.RenameGroup(ctx, b.ID, "c"); err != nil {
		t.Fatal(err)
	}
	if err := s.RenameGroup(ctx, 9999, "z"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("rename unknown: %v", err)
	}
	if err := s.Delete(ctx, bob.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ByID(ctx, bob.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted user still there: %v", err)
	}
}

func TestMain(m *testing.M) { dbtest.Main(m) }

// One unusable group name from the provider must not lock the user out, and must not be trimmed into another group.
func TestOIDCSkipsInvalidGroupNames(t *testing.T) {
	s, ctx := testService(t)
	if _, err := s.CreateGroup(ctx, "Finance"); err != nil {
		t.Fatal(err)
	}
	names := []string{"good", "Finance ", strings.Repeat("x", 129)}
	u, err := s.ProvisionOIDC(ctx, "provider-a", "subject", OIDCProfile{Username: "alice"}, names, false)
	if err != nil {
		t.Fatal(err)
	}
	if names[1] != "Finance " || len(names) != 3 {
		t.Fatalf("caller's slice changed: %q", names)
	}
	groups, err := s.Memberships(ctx, u.ID)
	if err != nil || len(groups) != 1 || groups[0].Name != "good" {
		t.Fatalf("memberships: %+v, %v", groups, err)
	}
	if _, err = s.ProvisionOIDC(ctx, "provider-a", "subject", OIDCProfile{Username: "alice"}, []string{"Finance "}, false); err != nil {
		t.Fatal(err)
	}
	groups, err = s.Memberships(ctx, u.ID)
	if err != nil || len(groups) != 0 {
		t.Fatalf("earlier grant kept: %+v, %v", groups, err)
	}
}
