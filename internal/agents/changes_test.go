package agents_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/alternayte/assay/internal/fixtures"
)

// changeID names a change of get_changes, such as item:42.
func changeID(c map[string]any) string {
	switch c["kind"] {
	case "item":
		return fmt.Sprintf("item:%v", c["item"].(map[string]any)["itemId"])
	case "term":
		return "term:" + c["term"].(map[string]any)["key"].(string)
	}
	return fmt.Sprintf("card:%v", c["card"].(map[string]any)["id"])
}

// allChanges calls get_changes from since with next and after until the
// output is not cut, and returns the changes and the number of calls.
func allChanges(t *testing.T, s *mcp.ClientSession, tools map[string]*mcp.Tool, since string) ([]string, int) {
	t.Helper()
	var got []string
	args := map[string]any{"since": since}
	for calls := 1; ; calls++ {
		out := call(t, s, tools, "get_changes", args)
		for _, c := range out["changes"].([]any) {
			got = append(got, changeID(c.(map[string]any)))
		}
		if out["truncated"] == false {
			return got, calls
		}
		if calls > 500 || out["next"] == nil {
			t.Fatalf("call %d: truncated without a way forward: %v", calls, out)
		}
		args = map[string]any{"since": out["next"], "after": out["after"]}
	}
}

func TestSCN_AGT_010_GetChangesPagesWithoutGapOrRepeat(t *testing.T) {
	w := start(t)
	member, owner := connect(t, w, token(t, w.member)), connect(t, w, token(t, w.owner))
	tools := toolsOf(t, member)
	ctx := context.Background()
	pool := w.env.Server.Pool()

	// Every version and every term gets one time, so that each page ends
	// inside a run of equal times.
	at := time.Now().Add(-30 * time.Minute).UTC()
	if _, err := pool.Exec(ctx, "UPDATE source_versions SET created_at = $1", at); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE entities SET created_at = $1 WHERE type = 'term'", at); err != nil {
		t.Fatal(err)
	}
	since := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)

	expect := func(conns string) []string {
		var ids []string
		rows, err := pool.Query(ctx, `SELECT 'item:' || i.id FROM source_items i JOIN connections c ON c.id = i.connection_id
WHERE c.name = ANY(string_to_array($1, ','))
UNION ALL
SELECT DISTINCT 'term:' || e.key FROM entities e JOIN entity_sources es ON es.entity_id = e.id JOIN connections c ON c.id = es.connection_id
WHERE e.type = 'term' AND e.merged_into IS NULL AND c.name = ANY(string_to_array($1, ','))`, conns)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		slices.Sort(ids)
		return ids
	}

	// Pages with since set to next and after set to after give each change
	// once.
	got, calls := allChanges(t, member, tools, since)
	if calls < 2 {
		t.Fatalf("%d calls: the output limit cut no page", calls)
	}
	sorted := slices.Sorted(slices.Values(got))
	if dup := slices.Compact(slices.Clone(sorted)); len(dup) != len(sorted) {
		t.Fatalf("%d changes, %d of them distinct", len(sorted), len(dup))
	}
	if want := expect("acme-github,acme-jira,acme-eng"); !slices.Equal(sorted, want) {
		t.Fatalf("the member got %d changes, want %d", len(sorted), len(want))
	}

	// The visible set: the owner also gets the restricted items; the member
	// gets the hidden-object error for the restricted connection.
	ownerGot, _ := allChanges(t, owner, tools, since)
	if want := expect("acme-github,acme-jira,acme-eng,acme-restricted"); !slices.Equal(slices.Sorted(slices.Values(ownerGot)), want) {
		t.Fatalf("the owner got %d changes, want %d", len(ownerGot), len(want))
	}
	restricted := w.scalar(t, "SELECT id FROM connections WHERE name = 'acme-restricted'").(int64)
	if msg := callErr(t, member, "get_changes", map[string]any{"since": since, "connection_id": restricted}); msg != "The object does not exist." {
		t.Fatalf("a hidden connection: %q", msg)
	}

	// since is at most 90 days back.
	old := time.Now().AddDate(0, 0, -91).UTC().Format(time.RFC3339)
	if msg := callErr(t, member, "get_changes", map[string]any{"since": old}); msg != "Give since at most 90 days back." {
		t.Fatalf("since 91 days back: %q", msg)
	}
}

// putPage adds or changes a public ENG page and syncs acme-eng.
func putPage(t *testing.T, w *world, body string) int64 {
	t.Helper()
	w.src.PutPage(fixtures.Page{ID: "1102", Space: "ENG", Title: "Acme release checklist", Author: "jo.acme", Body: body})
	eng := w.scalar(t, "SELECT id FROM connections WHERE name = 'acme-eng'").(int64)
	if r := w.env.RunNow(w.owner, eng, "sync"); r.Status != "succeeded" {
		t.Fatalf("sync: %+v", r)
	}
	return w.scalar(t, "SELECT id FROM source_items WHERE title = 'Acme release checklist'").(int64)
}

func dbNow(t *testing.T, w *world) string {
	t.Helper()
	return w.scalar(t, "SELECT clock_timestamp()").(time.Time).UTC().Format(time.RFC3339Nano)
}

func excerpts(out map[string]any) string {
	var b strings.Builder
	for _, p := range out["passages"].([]any) {
		b.WriteString(p.(map[string]any)["excerpt"].(string) + "\n")
	}
	return b.String()
}

func TestSCN_AGT_011_AsOfReadsThePast(t *testing.T) {
	w := start(t)
	s := connect(t, w, token(t, w.member))
	tools := toolsOf(t, s)

	created := dbNow(t, w)
	item := putPage(t, w, "<h1>Steps</h1><p>Tag the release in the payments-api repository.</p>")
	before := dbNow(t, w)
	putPage(t, w, "<h1>Steps</h1><p>Tag the release in the payments-api repository.</p><p>Ask the payments team to approve the tag.</p>")

	// get_item with as_of before the edit gives the old text.
	old := call(t, s, tools, "get_item", map[string]any{"item_id": item, "as_of": before})
	if txt := excerpts(old); !strings.Contains(txt, "Tag the release") || strings.Contains(txt, "approve the tag") {
		t.Fatalf("as_of before the edit: %q", txt)
	}
	if old["item"].(map[string]any)["versionAt"] == nil {
		t.Fatalf("as_of output without versionAt: %v", old["item"])
	}
	for _, args := range []map[string]any{{"item_id": item}, {"item_id": item, "as_of": dbNow(t, w)}} {
		if txt := excerpts(call(t, s, tools, "get_item", args)); !strings.Contains(txt, "approve the tag") {
			t.Fatalf("get_item %v: %q", args, txt)
		}
	}
	if msg := callErr(t, s, "get_item", map[string]any{"item_id": item, "as_of": created}); msg != "The item has no version at or before as_of." {
		t.Fatalf("as_of before the item: %q", msg)
	}
	hidden := w.scalar(t, `SELECT i.id FROM source_items i JOIN connections c ON c.id = i.connection_id
WHERE c.name = 'acme-restricted' ORDER BY i.id LIMIT 1`).(int64)
	if msg := callErr(t, s, "get_item", map[string]any{"item_id": hidden, "as_of": before}); msg != "The object does not exist." {
		t.Fatalf("a hidden item with as_of: %q", msg)
	}

	// get_changes lists the edited page, and a second call with since set
	// to next lists nothing.
	ch := call(t, s, tools, "get_changes", map[string]any{"since": before})
	if !slices.ContainsFunc(ch["changes"].([]any), func(c any) bool { return changeID(c.(map[string]any)) == fmt.Sprintf("item:%d", item) }) {
		t.Fatalf("get_changes since the edit: %v", ch["changes"])
	}
	if again := call(t, s, tools, "get_changes", map[string]any{"since": ch["next"]}); len(again["changes"].([]any)) != 0 {
		t.Fatalf("get_changes since next: %v", again["changes"])
	}

	// get_entity with as_of lists a claim only between its creation and its
	// retraction.
	claim := int64(call(t, s, tools, "get_entity", map[string]any{"key": paymentsAPI})["claims"].([]any)[0].(map[string]any)["id"].(float64))
	if _, err := w.env.Server.Pool().Exec(context.Background(),
		"UPDATE claims SET created_at = '2026-01-01T00:00:00Z', retracted_at = '2026-02-01T00:00:00Z' WHERE id = $1", claim); err != nil {
		t.Fatal(err)
	}
	lists := func(args map[string]any) bool {
		out := call(t, s, tools, "get_entity", args)
		return slices.ContainsFunc(out["claims"].([]any), func(c any) bool { return c.(map[string]any)["id"] == float64(claim) })
	}
	for _, c := range []struct {
		asOf string
		want bool
	}{{"", false}, {"2025-12-31T23:59:59Z", false}, {"2026-01-15T00:00:00Z", true}, {"2026-02-01T00:00:00Z", false}} {
		args := map[string]any{"key": paymentsAPI}
		if c.asOf != "" {
			args["as_of"] = c.asOf
		}
		if got := lists(args); got != c.want {
			t.Errorf("as_of %q lists the claim: %v, want %v", c.asOf, got, c.want)
		}
	}
}

func TestSCN_AGT_012_ReportProblemNeedsPropose(t *testing.T) {
	w := start(t)
	read := connect(t, w, token(t, w.member))
	tools := toolsOf(t, read)
	claim := call(t, read, tools, "get_entity", map[string]any{"key": paymentsAPI})["claims"].([]any)[0].(map[string]any)["id"]
	args := map[string]any{"claim_id": claim, "problem": "outdated", "reason": "The team moved the service in March."}

	if msg := callErr(t, read, "report_problem", args); msg != "The access token does not have the propose scope." {
		t.Fatalf("report_problem with a read token: %q", msg)
	}
	if n := w.env.Count("SELECT count(*) FROM proposals WHERE kind = 'correction'"); n != 0 {
		t.Fatalf("%d correction cards after a refused call", n)
	}

	out := call(t, connect(t, w, token(t, w.member, "propose")), tools, "report_problem", args)
	id := int64(out["proposal"].(float64))
	if via := w.scalar(t, "SELECT via FROM proposals WHERE id = $1 AND kind = 'correction'", id); via != "mcp" {
		t.Fatalf("the correction card came via %v", via)
	}
	if n := w.env.Count(fmt.Sprintf(`SELECT count(*) FROM audit_log WHERE action = 'review.report' AND details->>'via' = 'mcp'
AND (details->>'proposal')::bigint = %d`, id)); n != 1 {
		t.Fatalf("%d review.report audit rows with via mcp", n)
	}
	if msg := callErr(t, connect(t, w, token(t, w.member, "propose")), "report_problem",
		map[string]any{"claim_id": claim, "problem": "wrong", "reason": "x"}); msg != "Give problem as wrong_value, outdated or not_here." {
		t.Fatalf("an unknown problem: %q", msg)
	}
}
