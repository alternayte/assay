package github

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alternayte/assay/internal/connectors"
	"github.com/alternayte/assay/internal/fixtures"
	"github.com/alternayte/assay/internal/outbound"
)

// The GitHub App token client is the second client that may POST to a
// source host. It must refuse every URL but the installation token URL, and
// every method but POST.
func TestSCN_CON_024_AppTokenClientSendsOnlyToTheTokenURL(t *testing.T) {
	src := fixtures.NewSources()
	srv := httptest.NewServer(src)
	defer srv.Close()
	base := srv.URL + "/github"
	app := App{ClientID: fixtures.GitHubAppClientID, InstallationID: fixtures.GitHubInstallationID}

	for _, key := range []string{fixtures.GitHubAppKey(), fixtures.GitHubAppKeyPKCS8()} {
		ts, err := NewAppTokenSource(outbound.Settings{}, base, app, key)
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		auth, err := ts.Authorization(ctx)
		if err != nil || !strings.HasPrefix(auth, "Bearer ghs_") {
			t.Fatalf("Authorization = %q, %v", auth, err)
		}
		if again, err := ts.Authorization(ctx); err != nil || again != auth {
			t.Fatalf("the cached token was not reused: %q, %v", again, err)
		}
	}
	tokenURL := TokenURL(base, fixtures.GitHubInstallationID)
	posts := 0
	for _, h := range src.Hits() {
		if h.Method != http.MethodPost || srv.URL+h.Path != tokenURL || h.Auth != "Bearer" {
			t.Fatalf("the token client sent %s %s with %q", h.Method, h.Path, h.Auth)
		}
		posts++
	}
	if posts != 2 {
		t.Fatalf("%d token requests, want one for each key", posts)
	}

	ts, err := NewAppTokenSource(outbound.Settings{}, base, app, fixtures.GitHubAppKey())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, tc := range []struct {
		method, url string
		want        error
	}{
		{http.MethodPost, base + "/app/installations/4243/access_tokens", outbound.ErrForeignURL},
		{http.MethodPost, base + "/app/installations", outbound.ErrForeignURL},
		{http.MethodPost, base + "/repos/acme/payments-api/issues", outbound.ErrForeignURL},
		{http.MethodPost, tokenURL + "/", outbound.ErrForeignURL},
		{http.MethodPost, tokenURL + "?x=1", outbound.ErrForeignURL},
		{http.MethodPost, strings.Replace(tokenURL, "127.0.0.1", "localhost", 1), outbound.ErrForeignURL},
		{http.MethodGet, tokenURL, outbound.ErrMethod},
		{http.MethodPatch, tokenURL, outbound.ErrMethod},
		{http.MethodDelete, tokenURL, outbound.ErrMethod},
	} {
		req, _ := http.NewRequestWithContext(ctx, tc.method, tc.url, strings.NewReader("{}"))
		resp, err := ts.http.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, tc.want) {
			t.Errorf("%s %s: error %v, want %v", tc.method, tc.url, err, tc.want)
		}
	}
	if n := len(src.Hits()); n != posts {
		t.Fatalf("a refused request reached the server: %d hits", n)
	}
}

// A key that the app does not have, and an installation that does not
// exist, are refusals that pause the connection.
func TestSCN_CON_024_AppTokenRefusalIsARefusedToken(t *testing.T) {
	src := fixtures.NewSources()
	srv := httptest.NewServer(src)
	defer srv.Close()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	other := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)}))
	for _, tc := range []struct {
		name string
		app  App
		key  string
	}{
		{"wrong key", App{ClientID: fixtures.GitHubAppClientID, InstallationID: fixtures.GitHubInstallationID}, other},
		{"wrong client ID", App{ClientID: "Iv23liOther", InstallationID: fixtures.GitHubInstallationID}, fixtures.GitHubAppKey()},
		{"wrong installation", App{ClientID: fixtures.GitHubAppClientID, InstallationID: "7"}, fixtures.GitHubAppKey()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, err := NewAppTokenSource(outbound.Settings{}, srv.URL+"/github", tc.app, tc.key)
			if err != nil {
				t.Fatal(err)
			}
			_, err = ts.Authorization(context.Background())
			var refused *AppRefusedError
			if !errors.Is(err, connectors.ErrUnauthorized) || !errors.As(err, &refused) {
				t.Fatalf("error %v, want a refused token", err)
			}
		})
	}
}

func TestParseApp(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		app     bool
		wantErr bool
	}{
		{``, false, false},
		{`{"historyMonths":24}`, false, false},
		{`{"auth":"token"}`, false, false},
		{`{"auth":"app","clientId":"Iv23li1","installationId":"4242"}`, true, false},
		{`{"auth":"app","clientId":"Iv23li1","installationId":4242}`, true, false},
		{`{"auth":"app","clientId":"Iv23li1"}`, true, true},
		{`{"auth":"app","clientId":"Iv23li1","installationId":"acme"}`, true, true},
		{`{"auth":"oauth"}`, false, true},
	} {
		a, ok, err := ParseApp([]byte(tc.raw))
		if ok != tc.app || (err != nil) != tc.wantErr {
			t.Errorf("%s: app %v, error %v", tc.raw, ok, err)
		}
		if ok && err == nil && a.InstallationID != "4242" {
			t.Errorf("%s: installation %q", tc.raw, a.InstallationID)
		}
	}
}
