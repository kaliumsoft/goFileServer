package web

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"kaliumstorage/internal/users"
)

// Saving the user form as rendered must not turn what the sign-in service gave into local rights.
func TestAdminUserFormKeepsSignInRightsTemporary(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	if err := e.users.Update(ctx, e.user.ID, "Alice", "", true, false, -1); err != nil {
		t.Fatal(err)
	}
	profile := users.OIDCProfile{Username: "bob"}
	bob, err := e.users.ProvisionOIDC(ctx, "idp", "bob", profile, []string{"finance"}, true)
	if err != nil {
		t.Fatal(err)
	}
	path := "/admin/users/" + strconv.FormatInt(bob.ID, 10)
	page := e.request("GET", "/admin?tab=users", nil, true).Body.String()
	_, rest, ok := strings.Cut(page, `action="`+path+`"`)
	if !ok {
		t.Fatal("no form for bob")
	}
	html, _, _ := strings.Cut(rest, "</form>")
	v := url.Values{"quota_gb": {"1"}}
	for _, m := range regexp.MustCompile(`type="checkbox" name="(\w+)"(?: value="(\d+)")? checked`).FindAllStringSubmatch(html, -1) {
		if m[2] == "" {
			m[2] = "on"
		}
		v.Add(m[1], m[2])
	}
	if w := e.request("POST", path, strings.NewReader(v.Encode()), true); w.Code != http.StatusSeeOther {
		t.Fatalf("save: %d", w.Code)
	}
	if !strings.Contains(page, `<span class="badge">finance</span>`) {
		t.Error("the user list does not show the group from the sign-in service")
	}
	bob, err = e.users.ProvisionOIDC(ctx, "idp", "bob", profile, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	groups, err := e.users.Memberships(ctx, bob.ID)
	if err != nil {
		t.Fatal(err)
	}
	if bob.IsAdmin || len(groups) != 0 {
		t.Fatalf("after the sign-in service took them away: admin=%v groups=%v", bob.IsAdmin, groups)
	}
}
