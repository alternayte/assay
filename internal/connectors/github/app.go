package github

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alternayte/assay/internal/connectors"
	"github.com/alternayte/assay/internal/outbound"
)

// A GitHub App installation reads with an installation token. GitHub gives
// that token only for a POST to the token URL of the installation, so the
// token client is the second client that may POST to a source host. It
// sends only POST and only to that URL. Every read goes through the
// GET-only connector client with the installation token.

// App is the GitHub App of a connection that reads as an installation. The
// private key is the secret of the connection.
type App struct {
	ClientID       string
	InstallationID string
}

// ParseApp reads the authentication options of a GitHub connection. ok is
// false for a connection with a personal access token.
func ParseApp(raw json.RawMessage) (app App, ok bool, err error) {
	var v struct {
		Auth           string          `json:"auth"`
		ClientID       string          `json:"clientId"`
		InstallationID json.RawMessage `json:"installationId"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &v); err != nil {
			return app, false, fmt.Errorf("github: the options are not valid: %w", err)
		}
	}
	switch v.Auth {
	case "", "token":
		return app, false, nil
	case "app":
	default:
		return app, false, fmt.Errorf("github: the auth option %q is not token or app", v.Auth)
	}
	id := strings.TrimSpace(strings.Trim(string(v.InstallationID), `"`))
	app = App{ClientID: strings.TrimSpace(v.ClientID), InstallationID: id}
	if app.ClientID == "" || id == "" {
		return app, true, errors.New("github: enter the client ID and the installation ID of the app")
	}
	if n, err := strconv.ParseUint(id, 10, 64); err != nil || n == 0 {
		return app, true, errors.New("github: the installation ID is a number, such as 4242")
	}
	return app, true, nil
}

// ParsePrivateKey reads the PEM private key of a GitHub App, in PKCS#1 or
// PKCS#8 form.
func ParsePrivateKey(s string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(strings.TrimSpace(s)))
	if block == nil {
		return nil, errors.New("github: the private key is not a PEM file")
	}
	switch block.Type {
	case "RSA PRIVATE KEY":
		k, err := x509.ParsePKCS1PrivateKey(block.Bytes)
		if err != nil {
			return nil, errors.New("github: the private key is not a valid RSA key")
		}
		return k, nil
	case "PRIVATE KEY":
		k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, errors.New("github: the private key is not a valid PKCS#8 key")
		}
		rk, ok := k.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("github: the private key is not an RSA key")
		}
		return rk, nil
	}
	return nil, fmt.Errorf("github: a PEM block of type %q is not a private key", block.Type)
}

// TokenURL returns the installation token URL of an installation below the
// API base URL, such as https://api.github.com or https://<host>/api/v3.
func TokenURL(baseURL, installationID string) string {
	return strings.TrimRight(baseURL, "/") + "/app/installations/" + installationID + "/access_tokens"
}

// ErrAppRefused means that the token endpoint refused the app credentials,
// such as a wrong private key, client ID or installation ID. A retry cannot
// help.
var ErrAppRefused = errors.New("github: the token endpoint refused the app credentials")

// AppRefusedError is a refusal of the token endpoint. Its text is the answer of
// the endpoint.
type AppRefusedError struct{ Msg string }

func (e *AppRefusedError) Error() string        { return e.Msg }
func (e *AppRefusedError) Is(target error) bool { return target == ErrAppRefused }

// AppTokenSource gets and caches the installation token of a GitHub App. It
// is safe for concurrent use.
type AppTokenSource struct {
	http     *http.Client
	url      string
	clientID string
	key      *rsa.PrivateKey
	// Now is the clock. Tests set it.
	Now func() time.Time

	mu     sync.Mutex
	token  string
	expiry time.Time
}

// NewAppTokenSource returns a token source. Its HTTP client sends only POST
// and only to the token URL of the installation.
func NewAppTokenSource(s outbound.Settings, baseURL string, app App, privateKey string) (*AppTokenSource, error) {
	if app.ClientID == "" || app.InstallationID == "" {
		return nil, errors.New("github: the client ID and the installation ID are required")
	}
	key, err := ParsePrivateKey(privateKey)
	if err != nil {
		return nil, err
	}
	u := TokenURL(baseURL, app.InstallationID)
	h, err := outbound.New(s, outbound.Options{BaseURL: u, Methods: []string{http.MethodPost}, OnlyURL: true, Timeout: 30 * time.Second})
	if err != nil {
		return nil, err
	}
	return &AppTokenSource{http: h, url: u, clientID: app.ClientID, key: key, Now: time.Now}, nil
}

// refreshBefore is the time before expiry at which a cached installation
// token is replaced. An installation token lives one hour.
const refreshBefore = 5 * time.Minute

// Token returns a valid installation token. It requests a new one when the
// cached token expires within five minutes.
func (t *AppTokenSource) Token(ctx context.Context) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.Now()
	if t.token != "" && now.Add(refreshBefore).Before(t.expiry) {
		return t.token, nil
	}
	token, expiry, err := t.request(ctx, now)
	if err != nil {
		return "", err
	}
	t.token, t.expiry = token, expiry
	return token, nil
}

// Authorization returns the Authorization header value with a valid
// installation token. A refusal of the token endpoint is a refused token,
// which pauses the connection.
func (t *AppTokenSource) Authorization(ctx context.Context) (string, error) {
	token, err := t.Token(ctx)
	if errors.Is(err, ErrAppRefused) {
		return "", fmt.Errorf("%w: %w", connectors.ErrUnauthorized, err)
	}
	if err != nil {
		return "", err
	}
	return "Bearer " + token, nil
}

// jwtLife is the lifetime of the app JWT. GitHub takes at most 10 minutes.
const jwtLife = 9 * time.Minute

// jwt returns the RS256 JWT of the app: iat 60 seconds in the past against
// clock drift, exp at most 10 minutes ahead, iss the client ID.
func (t *AppTokenSource) jwt(now time.Time) (string, error) {
	header := b64url([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, err := json.Marshal(map[string]any{"iat": now.Add(-60 * time.Second).Unix(), "exp": now.Add(jwtLife).Unix(), "iss": t.clientID})
	if err != nil {
		return "", err
	}
	signed := header + "." + b64url(claims)
	sum := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, t.key, crypto.SHA256, sum[:])
	if err != nil {
		return "", fmt.Errorf("github: sign the app JWT: %w", err)
	}
	return signed + "." + b64url(sig), nil
}

func b64url(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func (t *AppTokenSource) request(ctx context.Context, now time.Time) (string, time.Time, error) {
	jwt, err := t.jwt(now)
	if err != nil {
		return "", time.Time{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url, nil)
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := t.http.Do(req)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("github: installation token request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var body struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
		Message   string    `json:"message"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return "", time.Time{}, fmt.Errorf("github: the token endpoint answered %d with no valid JSON", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK || body.Token == "" {
		msg := body.Message
		if msg == "" {
			msg = "no installation token"
		}
		err := fmt.Errorf("github: the token endpoint answered %d: %s", resp.StatusCode, msg)
		switch resp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
			// A wrong key or client ID gives 401, an unknown installation 404.
			return "", time.Time{}, &AppRefusedError{Msg: err.Error()}
		}
		return "", time.Time{}, err
	}
	expiry := body.ExpiresAt
	if expiry.IsZero() {
		expiry = now.Add(time.Hour)
	}
	return body.Token, expiry, nil
}

// AppTokens keeps one token source for each app installation in a process,
// so that the connectors of the parts of a run share one cached
// installation token. The zero value is ready to use.
type AppTokens struct {
	mu      sync.Mutex
	sources map[[sha256.Size]byte]*AppTokenSource
}

// Source returns the token source of an installation at a base URL with a
// private key, and makes it on the first call.
func (a *AppTokens) Source(s outbound.Settings, baseURL string, app App, privateKey string) (*AppTokenSource, error) {
	key := sha256.Sum256([]byte(strings.Join([]string{strings.TrimRight(baseURL, "/"), app.ClientID, app.InstallationID, privateKey}, "\x00")))
	a.mu.Lock()
	defer a.mu.Unlock()
	if ts, ok := a.sources[key]; ok {
		return ts, nil
	}
	ts, err := NewAppTokenSource(s, baseURL, app, privateKey)
	if err != nil {
		return nil, err
	}
	if a.sources == nil {
		a.sources = map[[sha256.Size]byte]*AppTokenSource{}
	}
	a.sources[key] = ts
	return ts, nil
}
