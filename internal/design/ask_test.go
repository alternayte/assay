package design_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/alternayte/assay/internal/fixtures"
	"github.com/alternayte/assay/internal/testkit"
)

type deepAnswer struct {
	Depth    string   `json:"depth"`
	Markdown string   `json:"markdown"`
	Cited    []string `json:"cited"`
	Sources  []struct {
		ID            string   `json:"id"`
		PassageHashes []string `json:"passageHashes"`
	} `json:"sources"`
}

// askDepth posts a question with a depth, or without one when depth is "",
// and returns the answer event.
func askDepth(t *testing.T, c *testkit.Client, q, depth string) deepAnswer {
	t.Helper()
	body := map[string]any{"question": q}
	if depth != "" {
		body["depth"] = depth
	}
	r := c.Do(http.MethodPost, "/api/v1/ask", body)
	if r.Status != http.StatusOK {
		t.Fatalf("ask: %d %s", r.Status, r.Body)
	}
	var name string
	var a deepAnswer
	sc := bufio.NewScanner(bytes.NewReader(r.Body))
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		l := sc.Text()
		if strings.HasPrefix(l, "event:") {
			name = strings.TrimSpace(l[len("event:"):])
		}
		if strings.HasPrefix(l, "data:") && name == "answer" {
			if err := json.Unmarshal([]byte(strings.TrimSpace(l[len("data:"):])), &a); err != nil {
				t.Fatal(err)
			}
		}
	}
	return a
}

var sourceID = regexp.MustCompile(`<source id="(S\d+)"`)

// TestSCN_ASK_014_DeepAnswerReadsDesignPage checks that a how question
// gets a deep answer from a larger context with the design page and the
// passages that it cites, that other questions get a short answer, that an
// asked depth wins, and that a hidden design page never reaches the context.
func TestSCN_ASK_014_DeepAnswerReadsDesignPage(t *testing.T) {
	t.Parallel()
	w := start(t)
	fake, openai, _ := testkit.FakeModels(t)
	ep := testkit.CreateEndpoint(t, w.owner, "answer", "openai", openai, fixtures.FakeKey, nil)
	testkit.SetFunction(t, w.owner, "answer", testkit.Function{Endpoint: ep, Model: "fake-chat"})
	// The reply cites the first source, the last source and the design page.
	fake.OnChat(func(body map[string]any) string {
		user := body["messages"].([]any)[1].(map[string]any)["content"].(string)
		ids := sourceID.FindAllStringSubmatch(user, -1)
		if len(ids) == 0 {
			return "Unknown: all of it."
		}
		return "The service takes a payment [S1].\n\n### Store\n\nThe store keeps the payment [" + ids[len(ids)-1][1] + "][P2]."
	})
	type sent struct {
		system, user string
		tokens       float64
		sources      int
	}
	last := func() sent {
		reqs := fake.RequestsTo("/v1/chat/completions")
		b := reqs[len(reqs)-1].Body
		msgs := b["messages"].([]any)
		s := sent{system: msgs[0].(map[string]any)["content"].(string), user: msgs[1].(map[string]any)["content"].(string)}
		s.tokens, _ = b["max_tokens"].(float64)
		if v, ok := b["max_completion_tokens"].(float64); ok {
			s.tokens = v
		}
		s.sources = len(sourceID.FindAllString(s.user, -1))
		return s
	}

	key := repoKey(w.host, "acme/payments-api")
	designHashes := map[string]bool{}
	for _, sec := range get(t, w.member, key).Sections {
		for _, c := range sec.Cites {
			if c.Kind == "passage" && !c.Stale {
				designHashes[c.Hash] = true
			}
		}
	}

	how := "How does the payments service capture a payment?"
	a := askDepth(t, w.member, how, "")
	s := last()
	if a.Depth != "deep" || s.tokens != 2500 || !strings.Contains(s.system, `"### "`) {
		t.Fatalf("a how question is not deep: depth %q, tokens %v", a.Depth, s.tokens)
	}
	if !strings.Contains(s.user, `<design id="P2"`) || s.sources > 25+2*5+8 {
		t.Fatalf("the deep context has no design page or too many sources (%d):\n%s", s.sources, s.user)
	}
	lastID := a.Cited[len(a.Cited)-1]
	i := slices.IndexFunc(a.Sources, func(x struct {
		ID            string   `json:"id"`
		PassageHashes []string `json:"passageHashes"`
	}) bool {
		return x.ID == lastID
	})
	if i < 0 || !slices.ContainsFunc(a.Sources[i].PassageHashes, func(h string) bool { return designHashes[h] }) {
		t.Fatalf("the last source %s is not a passage that the design page cites: %+v", lastID, a.Sources)
	}
	if strings.Contains(a.Markdown, "P2") || slices.Contains(a.Cited, "P2") || !slices.Contains(a.Cited, "S1") {
		t.Fatalf("the design page citation stays, or a source citation goes: %q %v", a.Markdown, a.Cited)
	}

	who := askDepth(t, w.member, "Who owns the Payments API?", "")
	s = last()
	if who.Depth != "short" || s.tokens != 600 || strings.Contains(s.user, "<design") || s.sources > 10 {
		t.Fatalf("an owner question is not short: depth %q, tokens %v, sources %d", who.Depth, s.tokens, s.sources)
	}
	if a := askDepth(t, w.member, how, "short"); a.Depth != "short" || last().tokens != 600 {
		t.Fatalf("depth short on a how question gives %q", a.Depth)
	}
	if a := askDepth(t, w.member, "Who owns the Payments API?", "deep"); a.Depth != "deep" || last().tokens != 2500 {
		t.Fatalf("depth deep on an owner question gives %q", a.Depth)
	}

	// The payments worker is in a connection that the member cannot see.
	askDepth(t, w.member, "How does the payments worker process a job?", "deep")
	if s := last(); strings.Contains(strings.ToLower(s.user), "payments-worker") {
		t.Fatalf("a hidden design page reached the context:\n%s", s.user)
	}
}
