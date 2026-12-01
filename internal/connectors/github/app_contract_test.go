//go:build contract

package github_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alternayte/assay/internal/connectors"
	"github.com/alternayte/assay/internal/connectors/github"
	"github.com/alternayte/assay/internal/connectors/tree"
	"github.com/alternayte/assay/internal/fixtures"
	"github.com/alternayte/assay/internal/outbound"
	"github.com/alternayte/assay/internal/testkit"
)

// appConnector returns a connector that reads as the installation of the
// fake GitHub App, and its token source.
func appConnector(t *testing.T, base string, scope string) (*github.Connector, *github.AppTokenSource) {
	t.Helper()
	ts, err := github.NewAppTokenSource(outbound.Settings{}, base,
		github.App{ClientID: fixtures.GitHubAppClientID, InstallationID: fixtures.GitHubInstallationID}, fixtures.GitHubAppKey())
	if err != nil {
		t.Fatal(err)
	}
	c, err := connectors.NewClient(outbound.Settings{}, connectors.ClientOptions{BaseURL: base, Authorize: ts.Authorization,
		Concurrency: 4, PerSecond: 1000})
	if err != nil {
		t.Fatal(err)
	}
	k, err := github.New(c, []byte(scope), tree.Globs{Include: tree.DefaultGlobs},
		connectors.Limits{MaxItemBytes: 512 << 10, MaxFilesPerRepo: 2000}, connectors.History{}, true)
	if err != nil {
		t.Fatal(err)
	}
	return k, ts
}

// An app connection lists the repositories of the installation, shows the
// installation account and reads the files, on GitHub and on Enterprise
// Server. The one POST goes to the token URL.
func TestSCN_CON_025_GitHubAppReadsTheInstallationRepositories(t *testing.T) {
	src, base := testkit.FakeSources(t)
	for _, tc := range []struct{ name, path string }{
		{"cloud", "/github"},
		{"enterprise server", "/ghes/api/v3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			k, _ := appConnector(t, base+tc.path, `{}`)
			v, err := k.Validate(ctx)
			if err != nil || v.User != fixtures.GitHubAccount || v.Sample != len(fixtures.GitHubRepos)+1 {
				t.Fatalf("validation %+v %v", v, err)
			}
			scopes, err := k.Scopes(ctx)
			if err != nil || len(scopes) != len(fixtures.GitHubRepos)+1 || scopes[0].ID != "acme/checkout-web" {
				t.Fatalf("scopes %+v %v", scopes, err)
			}

			k, _ = appConnector(t, base+tc.path, `{"repositories":["acme/reminder-service"]}`)
			parts, err := k.Parts(ctx)
			if err != nil || len(parts) != 1 {
				t.Fatalf("parts %+v %v", parts, err)
			}
			var got []string
			if err := k.Changed(ctx, parts[0], time.Time{}, func(r connectors.Ref) error { got = append(got, r.ID); return nil }); err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(got, "acme/reminder-service:README.md") {
				t.Fatalf("files %v", got)
			}
			readme, err := k.Fetch(ctx, "acme/reminder-service:README.md")
			if err != nil || readme.Body == "" {
				t.Fatalf("readme %+v %v", readme, err)
			}
		})
	}
	for _, h := range src.Hits() {
		if h.Method == http.MethodGet && (h.Path == "/github/user" || strings.HasPrefix(h.Path, "/github/user/")) {
			t.Fatalf("the app connection called %s", h.Path)
		}
		if h.Method != http.MethodGet && !(h.Method == http.MethodPost && strings.HasSuffix(h.Path, "/app/installations/"+fixtures.GitHubInstallationID+"/access_tokens")) {
			t.Fatalf("the connector sent %s %s", h.Method, h.Path)
		}
	}
}

// An installation token that expires makes the connector get a new one
// before its next request, so no request fails.
func TestSCN_CON_025_GitHubAppRefreshesAnExpiringToken(t *testing.T) {
	src, base := testkit.FakeSources(t)
	k, ts := appConnector(t, base+"/github", `{"repositories":["acme/reminder-service"]}`)
	// The connector and the fixture share one clock.
	var at atomic.Int64
	at.Store(time.Now().UnixNano())
	clock := func() time.Time { return time.Unix(0, at.Load()) }
	advance := func(d time.Duration) { at.Add(int64(d)) }
	ts.Now = clock
	src.SetClock(clock)
	ctx := context.Background()
	posts := func() int {
		n := 0
		for _, h := range src.Hits() {
			if h.Method == http.MethodPost {
				n++
			}
		}
		return n
	}
	fetch := func(when string, wantPosts int) {
		t.Helper()
		if _, err := k.Fetch(ctx, "acme/reminder-service:README.md"); err != nil {
			t.Fatalf("fetch %s: %v", when, err)
		}
		if n := posts(); n != wantPosts {
			t.Fatalf("fetch %s: %d token requests, want %d", when, n, wantPosts)
		}
	}
	fetch("with a new token", 1)
	advance(30 * time.Minute)
	fetch("with the cached token", 1)

	// After 56 minutes the token has less than 5 minutes left. The
	// connector gets a new one before GitHub refuses the old one.
	advance(26 * time.Minute)
	fetch("before the expiry", 2)
	// After the hour the fixture refuses the first token with 401, which
	// the client does not send again. The fetch carries the second token.
	advance(5 * time.Minute)
	fetch("after the expiry of the first token", 2)
}
