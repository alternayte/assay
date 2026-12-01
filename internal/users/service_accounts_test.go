package users_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/alternayte/auth-all/plugins/admin"

	"github.com/alternayte/assay/internal/testkit"
)

// No path gives a service account a session: not a password, even one set
// behind the API, not a reset link, not a role change and not an invite to
// the reserved domain.
func TestSCN_USR_015_ServiceAccountCannotSignIn(t *testing.T) {
	env := testkit.Start(t)
	owner := env.Setup("owner@acme.test")
	var me user
	owner.Must(http.StatusOK, http.MethodGet, "/api/v1/me", nil).JSON(t, &me)
	var sa user
	owner.Must(http.StatusCreated, http.MethodPost, "/api/v1/service-accounts",
		map[string]string{"name": "Payments agent", "ownerId": me.ID}).JSON(t, &sa)
	if !strings.HasSuffix(sa.Email, "@service.invalid") {
		t.Fatalf("email %q", sa.Email)
	}

	if _, err := env.Server.Auth().Admin.ResetPassword(t.Context(), sa.ID, admin.ResetOptions{Password: "service-password-1"}); err != nil {
		t.Fatal(err)
	}
	r := env.Client().SignIn(sa.Email, "service-password-1")
	if r.Status != http.StatusForbidden || !strings.Contains(string(r.Body), "SERVICE_ACCOUNT") {
		t.Fatalf("sign-in of a service account: %d %s", r.Status, r.Body)
	}
	for _, r := range []*testkit.Response{
		owner.Do(http.MethodPost, "/api/v1/users/"+sa.ID+"/reset-link", nil),
		owner.Do(http.MethodPut, "/api/v1/users/"+sa.ID+"/role", map[string]string{"role": "admin"}),
		owner.Do(http.MethodPost, "/api/v1/invites", map[string]string{"email": "other@service.invalid", "role": "member"}),
	} {
		if r.Status < 400 {
			t.Fatalf("a sign-in path for a service account: %d %s", r.Status, r.Body)
		}
	}
}

func TestSCN_USR_016_OnlyAdminCreatesServiceAccount(t *testing.T) {
	env := testkit.Start(t)
	owner := env.Setup("owner@acme.test")
	member, memberID := env.Invite(owner, "member@acme.test", "member", "member-password-1")
	reviewer, _ := env.Invite(owner, "reviewer@acme.test", "reviewer", "reviewer-password-1")
	for _, c := range []*testkit.Client{member, reviewer} {
		c.Must(http.StatusForbidden, http.MethodPost, "/api/v1/service-accounts", map[string]string{"name": "Payments agent", "ownerId": memberID})
		c.Must(http.StatusForbidden, http.MethodGet, "/api/v1/service-accounts", nil)
	}
	if n := env.Count("SELECT count(*) FROM service_accounts"); n != 0 {
		t.Fatalf("%d service accounts", n)
	}
}
