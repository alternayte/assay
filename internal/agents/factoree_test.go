package agents_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type contextItem struct {
	Ref           string `json:"ref"`
	SourceVersion string `json:"sourceVersion"`
	Title         string `json:"title"`
	Reason        string `json:"reason"`
	SizeBytes     int    `json:"sizeBytes"`
}

// discover calls factoree_discover and reads the items from the text of the
// answer, as Factoree does.
func discover(t *testing.T, s *mcp.ClientSession, args map[string]any) []contextItem {
	t.Helper()
	var out struct {
		Notice string        `json:"notice"`
		Items  []contextItem `json:"items"`
	}
	if err := json.Unmarshal([]byte(text(t, s, "factoree_discover", args)), &out); err != nil {
		t.Fatalf("factoree_discover: %v", err)
	}
	if out.Notice == "" {
		t.Fatal("factoree_discover: no notice")
	}
	return out.Items
}

// text calls a tool and returns the text content of the answer.
func text(t *testing.T, s *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()
	r, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if r.IsError || len(r.Content) != 1 {
		t.Fatalf("%s %v: %+v", name, args, r.Content)
	}
	return r.Content[0].(*mcp.TextContent).Text
}

func TestSCN_AGT_008_FactoreeDiscoverAndFetch(t *testing.T) {
	w := start(t)
	s := connect(t, w, token(t, w.member))

	goal := map[string]any{"goal": "Captures fail after a card network timeout. Retry captures with an idempotency key.",
		"topics": []string{"retry", "payments", "postgresql"}, "repository": "Acme/Payments-API"}
	items := discover(t, s, goal)
	if len(items) < 2 {
		t.Fatalf("discover: %+v", items)
	}
	// Items of the repository come first, and no ref appears twice.
	seen := map[string]bool{}
	inRepo := true
	for _, it := range items {
		if seen[it.Ref] {
			t.Fatalf("ref %s twice", it.Ref)
		}
		seen[it.Ref] = true
		id, _ := strconv.ParseInt(strings.TrimPrefix(it.Ref, "item:"), 10, 64)
		part := w.scalar(t, "SELECT part FROM source_items WHERE id = $1", id).(string)
		if (part == "acme/payments-api") != inRepo {
			if inRepo {
				inRepo = false
			} else {
				t.Fatalf("the repository item %s comes after another item: %+v", it.Ref, items)
			}
		}
		if (part == "acme/payments-api") != strings.Contains(it.Reason, "in the repository") {
			t.Errorf("reason of %s in %s: %q", it.Ref, part, it.Reason)
		}
		if it.Title == "" || it.SourceVersion == "" {
			t.Errorf("item %+v", it)
		}
	}
	if !strings.Contains(items[0].Reason, "Acme/Payments-API") {
		t.Fatalf("no item of the repository first: %+v", items)
	}

	// Each fetch gives the bytes that the version names, twice, uncut.
	for _, it := range items {
		body := text(t, s, "factoree_fetch", map[string]any{"ref": it.Ref})
		sum := sha256.Sum256([]byte(body))
		if hex.EncodeToString(sum[:]) != it.SourceVersion || len(body) != it.SizeBytes {
			t.Fatalf("fetch %s: %d bytes, version differs from %+v", it.Ref, len(body), it)
		}
		if again := text(t, s, "factoree_fetch", map[string]any{"ref": it.Ref}); again != body {
			t.Fatalf("fetch %s gave other bytes the second time", it.Ref)
		}
	}
	long := w.scalar(t, `SELECT i.id FROM source_items i JOIN source_versions v ON v.id = i.version_id
JOIN connections c ON c.id = i.connection_id WHERE c.name = 'acme-eng' ORDER BY length(v.body) DESC LIMIT 1`).(int64)
	stored := w.scalar(t, "SELECT v.body FROM source_items i JOIN source_versions v ON v.id = i.version_id WHERE i.id = $1", long).(string)
	if body := text(t, s, "factoree_fetch", map[string]any{"ref": "item:" + strconv.FormatInt(long, 10)}); !strings.Contains(body, strings.TrimSpace(stored)) {
		t.Fatalf("fetch cut the long item: %d of %d bytes", len(body), len(stored))
	}

	// A hidden item is never discovered, and fetch gives the error of a
	// missing item.
	hidden := w.scalar(t, `SELECT i.id FROM source_items i JOIN connections c ON c.id = i.connection_id
WHERE c.name = 'acme-restricted' AND i.title LIKE 'ADR-009%'`).(int64)
	for _, it := range discover(t, s, map[string]any{"goal": "Select Falcon Typesetting", "topics": []string{"falcon"}}) {
		if it.Ref == "item:"+strconv.FormatInt(hidden, 10) {
			t.Fatal("discover returned a hidden item")
		}
	}
	for _, ref := range []string{"item:" + strconv.FormatInt(hidden, 10), "item:99999999"} {
		if msg := callErr(t, s, "factoree_fetch", map[string]any{"ref": ref}); msg != "The object does not exist." {
			t.Errorf("fetch %s: %q", ref, msg)
		}
	}
	if msg := callErr(t, s, "factoree_fetch", map[string]any{"ref": "page:1"}); msg != "Give a ref such as item:1234." {
		t.Errorf("fetch page:1: %q", msg)
	}
	if msg := callErr(t, s, "factoree_discover", map[string]any{"goal": " "}); msg != "Give a goal or topics." {
		t.Errorf("discover with no goal: %q", msg)
	}

	// A superseded decision is not an item.
	adr := w.scalar(t, "SELECT id FROM source_items WHERE title LIKE 'ADR-001%'").(int64)
	adrRef := "item:" + strconv.FormatInt(adr, 10)
	pg := map[string]any{"goal": "Use PostgreSQL for job queues", "topics": []string{"postgresql", "queues"}}
	has := func() bool {
		for _, it := range discover(t, s, pg) {
			if it.Ref == adrRef {
				return true
			}
		}
		return false
	}
	if !has() {
		t.Fatal("discover misses the current decision ADR-001")
	}
	old := w.scalar(t, "SELECT e.key FROM entities e JOIN source_items i ON i.entity_id = e.id WHERE i.id = $1", adr).(string)
	newer := w.scalar(t, "SELECT e.key FROM entities e JOIN source_items i ON i.entity_id = e.id WHERE i.title LIKE 'Decision: retry%'").(string)
	if _, err := w.env.Server.Pool().Exec(context.Background(), `
WITH s AS (SELECT id FROM entities WHERE key = $1), o AS (SELECT id FROM entities WHERE key = $2),
     c AS (INSERT INTO claims (subject_id, predicate, object_entity_id) SELECT s.id, 'supersedes', o.id FROM s, o RETURNING id),
     p AS (SELECT p.item_id, p.hash, p.connection_id, p.norm FROM passages p JOIN source_items i ON i.id = p.item_id
           JOIN entities e ON e.id = i.entity_id WHERE e.key = $1 ORDER BY p.ordinal LIMIT 1)
INSERT INTO claim_evidence (claim_id, connection_id, item_id, passage_hash, kind, stance, quote, source_type)
SELECT c.id, p.connection_id, p.item_id, p.hash, 'passage', 'supports', left(p.norm, 40), 'confluence' FROM c, p`, newer, old); err != nil {
		t.Fatal(err)
	}
	if has() {
		t.Fatal("discover returns the superseded decision ADR-001")
	}
}
