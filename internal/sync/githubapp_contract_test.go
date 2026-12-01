//go:build contract

package sync_test

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/alternayte/assay/internal/fixtures"
	"github.com/alternayte/assay/internal/testkit"
)

// A GitHub connection with app credentials lists the installation
// repositories, syncs their files and never returns the private key. A key
// that the app does not have pauses the connection with a message that
// names the app credentials.
func TestSCN_CON_025_GitHubAppConnectionSyncs(t *testing.T) {
	env := testkit.Start(t)
	admin := env.Setup("owner@acme.test")
	src, base := testkit.FakeSources(t)
	appOptions := map[string]any{"auth": "app", "clientId": fixtures.GitHubAppClientID, "installationId": fixtures.GitHubInstallationID}
	source := map[string]any{"kind": "github", "baseUrl": base + "/github", "token": fixtures.GitHubAppKey(), "options": appOptions}

	var v struct {
		User   string `json:"user"`
		Sample int    `json:"sample"`
	}
	admin.Must(http.StatusOK, http.MethodPost, "/api/v1/connections/test", source).JSON(t, &v)
	if v.User != fixtures.GitHubAccount || v.Sample != len(fixtures.GitHubRepos)+1 {
		t.Fatalf("test %+v", v)
	}
	var sc scopeList
	admin.Must(http.StatusOK, http.MethodPost, "/api/v1/connections/scopes", source).JSON(t, &sc)
	if len(sc.Scopes) != len(fixtures.GitHubRepos)+1 {
		t.Fatalf("scopes %+v", sc)
	}

	// A key that is not a PEM file is refused before it is stored.
	bad := map[string]any{"name": "acme-app-bad-key", "kind": "github", "baseUrl": base + "/github", "token": "ghp_not_a_key",
		"options": appOptions, "scope": map[string]any{"repositories": []string{"acme/reminder-service"}}, "syncMinutes": 30, "reconcileHours": 24}
	if r := admin.Do(http.MethodPost, "/api/v1/connections", bad); r.Status != http.StatusUnprocessableEntity || r.Code() != "invalid_private_key" {
		t.Fatalf("create with a bad key: %d %s", r.Status, r.Body)
	}

	scope := map[string]any{"repositories": []string{"acme/reminder-service"}}
	conn := testkit.CreateConnection(t, admin, testkit.Connection{Name: "acme-github-app", Kind: "github", BaseURL: base,
		Token: fixtures.GitHubAppKey(), Options: appOptions, Scope: scope})
	run := env.RunNow(admin, conn, "sync")
	if want := src.RepoItems("github", "acme/reminder-service"); run.Status != "succeeded" || run.Created != want {
		t.Fatalf("sync %+v, want %d files", run, want)
	}
	rec := admin.Must(http.StatusOK, http.MethodGet, fmt.Sprintf("/api/v1/connections/%d", conn), nil)
	if strings.Contains(string(rec.Body), "PRIVATE KEY") || !strings.Contains(string(rec.Body), `"hasToken":true`) {
		t.Fatalf("the connection record: %s", rec.Body)
	}
	// The stored key is not a token: a switch to a token needs the token.
	if r := admin.Do(http.MethodPut, fmt.Sprintf("/api/v1/connections/%d", conn), map[string]any{"name": "acme-github-app", "kind": "github",
		"baseUrl": base + "/github", "scope": scope, "options": map[string]any{"auth": "token"}, "syncMinutes": 30, "reconcileHours": 24}); r.Status != http.StatusUnprocessableEntity || r.Code() != "token_required" {
		t.Fatalf("switch to a token without a token: %d %s", r.Status, r.Body)
	}

	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	wrong := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(other)}))
	refused := testkit.CreateConnection(t, admin, testkit.Connection{Name: "acme-github-app-wrong", Kind: "github", BaseURL: base,
		Token: wrong, Options: appOptions, Scope: scope})
	if r := env.RunNow(admin, refused, "sync"); r.Status != "failed" {
		t.Fatalf("sync with a wrong key %+v", r)
	}
	var paused struct {
		Status       string `json:"status"`
		StatusReason string `json:"statusReason"`
	}
	admin.Must(http.StatusOK, http.MethodGet, fmt.Sprintf("/api/v1/connections/%d", refused), nil).JSON(t, &paused)
	if paused.Status != "paused" || !strings.Contains(paused.StatusReason, "app credentials") {
		t.Fatalf("a refused key: %+v", paused)
	}

	// The one POST goes to the installation token URL. Every read is a GET.
	tokenPath := "/github/app/installations/" + fixtures.GitHubInstallationID + "/access_tokens"
	for _, h := range src.Hits() {
		switch {
		case h.Method == http.MethodPost && h.Path != tokenPath:
			t.Fatalf("the connector sent POST %s", h.Path)
		case h.Method != http.MethodPost && h.Method != http.MethodGet:
			t.Fatalf("the connector sent %s %s", h.Method, h.Path)
		case h.Path == "/github/user" || h.Path == "/github/user/repos":
			t.Fatalf("the app connection called %s", h.Path)
		}
	}
}
