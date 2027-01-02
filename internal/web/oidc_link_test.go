package web

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"kaliumstorage/internal/auth"
	"kaliumstorage/internal/config"
	"kaliumstorage/internal/users"
)

func TestExplicitOIDCLink(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	e.web.OIDC = []config.OIDCProvider{{ID: "authentik", IssuerURL: "https://auth.example.test", ClientID: "files"}}
	e.web.reloadOIDC(ctx)
	if body := e.request("GET", "/account", nil, true).Body.String(); !strings.Contains(body, "Link authentik") {
		t.Fatal("missing link form")
	}
	for _, tc := range []struct {
		session bool
		status  int
	}{{false, 403}, {true, 400}} {
		if w := e.request("POST", "/account/oidc/authentik", form("current", "wrong"), tc.session); w.Code != tc.status {
			t.Fatalf("password gate: %d", w.Code)
		}
	}
	r := httptest.NewRequest("GET", "/login/oidc/authentik/callback", nil)
	r.AddCookie(e.cookie)
	hash := auth.SessionHash(r)
	if err := e.users.LinkOIDC(ctx, e.user.ID, "stale", "authentik", "first"); err == nil {
		t.Fatal("accepted a different session")
	}
	other, err := e.users.ProvisionOIDC(ctx, "authentik", "already-used", users.OIDCProfile{Username: "someone"}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.users.LinkOIDC(ctx, e.user.ID, hash, "authentik", "already-used"); err != users.ErrExists {
		t.Fatalf("claimed subject: %v", err)
	}
	if check, err := e.users.ProvisionOIDC(ctx, "authentik", "already-used", users.OIDCProfile{}, nil, false); err != nil || check.ID != other.ID {
		t.Fatal("owner changed")
	}
	if err := e.users.LinkOIDC(ctx, e.user.ID, hash, "authentik", "first"); err != nil {
		t.Fatal(err)
	}
	if err := e.users.LinkOIDC(ctx, e.user.ID, hash, "authentik", "second"); err != users.ErrExists {
		t.Fatalf("second subject: %v", err)
	}
	body := e.request("GET", "/account", nil, true).Body.String()
	if strings.Contains(body, "Link authentik") || !strings.Contains(body, "Linked</span>") {
		t.Fatal("linked login should replace the link form")
	}
	u, err := e.users.ProvisionOIDC(ctx, "authentik", "first", users.OIDCProfile{Username: "another", DisplayName: "Other"}, nil, false)
	if err != nil || u.ID != e.user.ID || u.DisplayName != "Alice" {
		t.Fatalf("linked identity: %v, %v", u, err)
	}
	unlink := func(password string) int {
		return e.request("POST", "/account/oidc/authentik/unlink", form("current", password), true).Code
	}
	if unlink("wrong") != http.StatusBadRequest || unlink("browser-password") != http.StatusOK {
		t.Fatal("unlink needs the password")
	}
	if linked, err := e.users.LinkedProviders(ctx, e.user.ID); err != nil || len(linked) != 0 {
		t.Fatal("still linked", err)
	}
	if err := e.users.UnlinkOIDC(ctx, other.ID, "authentik"); err == nil {
		t.Fatal("unlinked the only sign-in of an SSO account")
	}
	if err := e.users.LinkOIDC(ctx, e.user.ID, hash, "authentik", "first"); err != nil {
		t.Fatal(err)
	}
	if err := e.users.SaveOIDCProvider(ctx, config.OIDCProvider{ID: "authentik", IssuerURL: "https://auth.example.test", ClientID: "files", ClientSecret: "s"}); err != nil {
		t.Fatal(err)
	}
	if err := e.users.DeleteOIDCProvider(ctx, "authentik"); err != nil {
		t.Fatal(err)
	}
	if linked, err := e.users.LinkedProviders(ctx, 0); err != nil || len(linked[e.user.ID]) != 0 || len(linked[other.ID]) != 1 {
		t.Fatal("provider delete:", linked, err)
	}
}

func TestAdminMergeOIDC(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	target, err := e.users.Create(ctx, "local", "Local", "", "local-password", false)
	if err != nil {
		t.Fatal(err)
	}
	src, err := e.users.ProvisionOIDC(ctx, "authentik", "taken", users.OIDCProfile{Username: "local"}, []string{"source-only"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.files.Put(ctx, src.HomeStorageID, "note.txt", strings.NewReader("hello"), 5, time.Now().Unix(), ""); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/admin/users/%d/merge", src.ID)
	merge := func() int {
		return e.request("POST", path, form("destination", "local", "confirm", src.Username, "provider", "authentik"), true).Code
	}
	if merge() != http.StatusForbidden {
		t.Fatal("non-admin merge allowed")
	}
	if err := e.users.Update(ctx, e.user.ID, "Alice", "", true, false, -1); err != nil {
		t.Fatal(err)
	}
	if err := e.users.Update(ctx, target.ID, "Local", "", false, false, 1); err != nil {
		t.Fatal(err)
	}
	if merge() != http.StatusBadRequest {
		t.Fatal("over-quota merge should fail")
	}
	check, err := e.users.ByID(ctx, src.ID)
	if err != nil || check.Disabled {
		t.Fatal("failed merge disabled source")
	}
	if err := e.users.Update(ctx, target.ID, "Local", "", false, false, -1); err != nil {
		t.Fatal(err)
	}
	w := e.request("POST", path, form("destination", "local", "confirm", src.Username, "provider", "authentik"), true)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("merge: %d: %.300s", w.Code, w.Body.String())
	}
	for deadline := time.Now().Add(30 * time.Second); len(e.web.jobs.running()) > 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("merge job did not finish")
		}
	}
	if j := e.web.jobs.forUser(e.user.ID); len(j) != 1 || j[0].State != "done" {
		t.Fatalf("merge job: %+v", j)
	}
	if _, err := e.files.Get(ctx, target.HomeStorageID, "Files from "+src.Username+"/note.txt"); err != nil {
		t.Fatal(err)
	}
	check, err = e.users.ByID(ctx, src.ID)
	if err != nil || !check.Disabled {
		t.Fatal("duplicate still enabled")
	}
	if merge() == http.StatusSeeOther {
		t.Fatal("repeated merge succeeded")
	}
	linked, err := e.users.ByID(ctx, target.ID)
	if err != nil || linked.IsAdmin {
		t.Fatal("imported admin grant")
	}
	if gs, err := e.users.Memberships(ctx, target.ID); err != nil || len(gs) != 0 {
		t.Fatal("imported groups")
	}
	signed, err := e.users.ProvisionOIDC(ctx, "authentik", "taken", users.OIDCProfile{}, nil, false)
	if err != nil || signed.ID != target.ID {
		t.Fatalf("wrong destination: %v", err)
	}
}
