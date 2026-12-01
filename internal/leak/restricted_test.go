package leak_test

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/alternayte/assay/internal/fixtures"
	"github.com/alternayte/assay/internal/testkit"
)

// restrictedCanary is in items that the source restricts below the scope
// of their connection.
const restrictedCanary = "canary-r5x1"

func TestSCN_VIS_016_RestrictedItemsAreNeverStored(t *testing.T) {
	env := testkit.Start(t)
	w := &world{env: env, owner: env.Setup("owner@acme.test"), tokens: map[*testkit.Client]string{}}
	w.member, _ = env.Invite(w.owner, "member@acme.test", "member", "member-password-1")
	src, base := testkit.FakeSources(t)
	// A page with a read restriction, its child without one, and an issue
	// with a security level.
	src.PutPage(fixtures.Page{ID: "1901", Space: "ENG", Title: "Board notes", Author: "alex.acme", Restricted: true,
		Body: "<p>CANARY-R5X1 board notes on the Payments API.</p>"})
	src.PutPage(fixtures.Page{ID: "1902", Space: "ENG", Title: "Board actions", Parent: "1901", Author: "alex.acme",
		Body: "<p>CANARY-R5X1 actions for the Payments API.</p>"})
	src.PutIssue(fixtures.Issue{Key: "PAY-90", Type: "Task", Summary: "CANARY-R5X1 incident review", Status: "Open",
		Reporter: "alex.acme", Security: "Leadership", Description: "CANARY-R5X1 details of the Payments API incident."})

	wiki := testkit.CreateConnection(t, w.owner, testkit.Connection{Name: "acme-eng", Kind: "confluence", BaseURL: base, Path: "/confluence",
		Scope: map[string]any{"spaces": []string{"ENG"}}})
	jira := testkit.CreateConnection(t, w.owner, testkit.Connection{Name: "acme-jira", Kind: "jira", BaseURL: base,
		Scope: map[string]any{"projects": []string{"PAY"}}})
	for conn, want := range map[int64][]string{wiki: {"1901", "1902"}, jira: {"PAY-90"}} {
		testkit.ShareWithEveryone(t, env, w.owner, conn)
		r := env.RunNow(w.owner, conn, "sync")
		if r.Status != "succeeded" {
			t.Fatalf("sync %+v", r)
		}
		for _, id := range want {
			if !slices.ContainsFunc(r.Skipped, func(s struct {
				ID     string `json:"id"`
				Reason string `json:"reason"`
			}) bool {
				return s.ID == id && s.Reason == "restricted"
			}) {
				t.Errorf("the run history has no restricted skip of %s: %+v", id, r.Skipped)
			}
		}
	}
	if n := env.Count("SELECT count(*) FROM source_items WHERE external_id IN ('1901', '1902', 'PAY-90')"); n != 0 {
		t.Fatalf("%d restricted items are stored", n)
	}

	// No reader sees the canary, not even the owner of the connections.
	var out struct {
		Value string `json:"value"`
	}
	w.owner.Must(http.StatusCreated, http.MethodPost, "/api/v1/tokens", map[string]any{"name": "leak"}).JSON(t, &out)
	w.tokens[w.owner] = out.Value
	values := w.ids(t)
	checked := 0
	check := func(where, body string) {
		checked++
		if strings.Contains(strings.ToLower(body), restrictedCanary) {
			t.Errorf("%s shows the canary", where)
		}
	}
	for _, p := range paths(t, values) {
		check("GET "+p, get(w.owner, http.MethodGet, p, nil))
	}
	check("search", get(w.owner, http.MethodGet, "/api/v1/search?q="+url.QueryEscape("CANARY-R5X1"), nil))
	for name, body := range posts(w.owner) {
		check("POST "+name, body)
	}
	for name, body := range mcpCalls(t, w.mcpSession(t, w.owner), values["key"]) {
		check("MCP "+name, body)
	}
	if checked < 100 {
		t.Fatalf("only %d responses checked", checked)
	}

	// A restriction without an edit removes the stored item at the next
	// reconciliation.
	src.RestrictPage("1003", true)
	src.SecureIssue("PAY-1", "Leadership")
	before := env.Count("SELECT count(*) FROM source_items WHERE external_id IN ('1003', 'PAY-1')")
	if before != 2 {
		t.Fatalf("%d of 1003 and PAY-1 are stored, want 2", before)
	}
	for _, conn := range []int64{wiki, jira} {
		if r := env.RunNow(w.owner, conn, "reconcile"); r.Status != "succeeded" {
			t.Fatalf("reconcile %+v", r)
		}
	}
	if n := env.Count("SELECT count(*) FROM source_items WHERE external_id IN ('1003', 'PAY-1')"); n != 0 {
		t.Fatalf("%d restricted items stay after the reconciliation", n)
	}
}
