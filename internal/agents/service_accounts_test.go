package agents_test

import (
	"fmt"
	"net/http"
	"testing"
)

// A service account in the group Payments reads the Payments items over MCP
// and REST, gets the hidden-item error for the items that Everyone reads,
// and keeps its token after its owner is deactivated.
func TestSCN_USR_017_ServiceAccountReadsThroughItsGroups(t *testing.T) {
	w := start(t)
	var users struct {
		Users []struct {
			ID    string `json:"id"`
			Email string `json:"email"`
		} `json:"users"`
	}
	w.owner.Must(http.StatusOK, http.MethodGet, "/api/v1/users", nil).JSON(t, &users)
	var ownerID string
	for _, u := range users.Users {
		if u.Email == "member@acme.test" {
			ownerID = u.ID
		}
	}
	var sa struct {
		ID string `json:"id"`
	}
	w.owner.Must(http.StatusCreated, http.MethodPost, "/api/v1/service-accounts",
		map[string]string{"name": "Payments agent", "ownerId": ownerID}).JSON(t, &sa)
	var g struct {
		ID int64 `json:"id"`
	}
	w.owner.Must(http.StatusCreated, http.MethodPost, "/api/v1/groups", map[string]string{"name": "Payments"}).JSON(t, &g)
	w.owner.Must(http.StatusNoContent, http.MethodPut, fmt.Sprintf("/api/v1/groups/%d/members/%s", g.ID, sa.ID), nil)
	restricted := w.scalar(t, "SELECT id FROM connections WHERE name = 'acme-restricted'").(int64)
	w.owner.Must(http.StatusNoContent, http.MethodPut, fmt.Sprintf("/api/v1/connections/%d/visibility", restricted),
		map[string]any{"groupIds": []int64{g.ID}, "confirm": true})

	var tok struct {
		Value string `json:"value"`
	}
	w.owner.Must(http.StatusCreated, http.MethodPost, "/api/v1/service-accounts/"+sa.ID+"/tokens",
		map[string]any{"name": "payments-bot", "scopes": []string{"read"}}).JSON(t, &tok)

	mine := w.scalar(t, "SELECT id FROM source_items WHERE connection_id = $1 ORDER BY id LIMIT 1", restricted).(int64)
	everyone := w.scalar(t, "SELECT id FROM source_items WHERE external_id = 'PAY-1'").(int64)
	check := func(when string) {
		t.Helper()
		s := connect(t, w, tok.Value)
		tools := toolsOf(t, s)
		if got := call(t, s, tools, "get_item", map[string]any{"item_id": mine}); got["item"].(map[string]any)["itemId"] != float64(mine) {
			t.Fatalf("%s: get_item of the group item: %v", when, got)
		}
		if msg := callErr(t, s, "get_item", map[string]any{"item_id": everyone}); msg != "The object does not exist." {
			t.Fatalf("%s: get_item of an item of Everyone: %q", when, msg)
		}
		if code, body := raw(t, w, http.MethodGet, fmt.Sprintf("/api/v1/items/%d", mine), tok.Value, ""); code != http.StatusOK {
			t.Fatalf("%s: REST read of the group item: %d %s", when, code, body)
		}
		if code, _ := raw(t, w, http.MethodGet, fmt.Sprintf("/api/v1/items/%d", everyone), tok.Value, ""); code != http.StatusNotFound {
			t.Fatalf("%s: REST read of an item of Everyone: %d", when, code)
		}
	}
	check("before")

	w.owner.Must(http.StatusOK, http.MethodPost, "/api/v1/users/"+ownerID+"/deactivate", nil)
	check("after the owner is deactivated")
	var list struct {
		ServiceAccounts []struct {
			Owner struct {
				Status string `json:"status"`
			} `json:"owner"`
		} `json:"serviceAccounts"`
	}
	w.owner.Must(http.StatusOK, http.MethodGet, "/api/v1/service-accounts", nil).JSON(t, &list)
	if len(list.ServiceAccounts) != 1 || list.ServiceAccounts[0].Owner.Status != "deactivated" {
		t.Fatalf("list after the owner is deactivated: %+v", list)
	}
}
