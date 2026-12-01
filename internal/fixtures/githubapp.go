package fixtures

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The fake GitHub App of the Acme organisation. Its installation reads all
// GitHub repositories of the fixture.
const (
	GitHubAppClientID    = "Iv23liAcmeReader01"
	GitHubInstallationID = "4242"
	// GitHubAccount is the account that the app is installed on.
	GitHubAccount = "acme"
)

// githubAppKey is the private key of the fake app. It is made once for each
// process, so that no key is in the repository.
var githubAppKey = sync.OnceValue(func() *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return k
})

// GitHubAppKey returns the private key of the fake app as a PKCS#1 PEM
// file, the form that GitHub gives.
func GitHubAppKey() string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(githubAppKey())}))
}

// GitHubAppKeyPKCS8 returns the private key of the fake app as a PKCS#8 PEM
// file.
func GitHubAppKeyPKCS8() string {
	b, err := x509.MarshalPKCS8PrivateKey(githubAppKey())
	if err != nil {
		panic(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: b}))
}

// githubAppTTL is the lifetime of an installation token, as on GitHub.
const githubAppTTL = time.Hour

// githubTokenPath reports whether p is the installation token path of the
// fake app below the API prefix of GitHub or Enterprise Server, and returns
// the installation ID.
func githubTokenPath(p string) (string, bool) {
	for _, prefix := range []string{"/github", "/ghes/api/v3"} {
		rest, ok := strings.CutPrefix(p, prefix+"/app/installations/")
		if !ok {
			continue
		}
		id, ok := strings.CutSuffix(rest, "/access_tokens")
		if ok && id != "" && !strings.Contains(id, "/") {
			return id, true
		}
	}
	return "", false
}

// githubAppToken serves POST /app/installations/{id}/access_tokens. It
// checks the RS256 JWT of the app and gives an installation token that
// lives one hour.
func (s *Sources) githubAppToken(w http.ResponseWriter, r *http.Request, installation string) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
		return
	}
	s.mu.Lock()
	now := s.now()
	s.mu.Unlock()
	scheme, jwt, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "bearer") || !validAppJWT(jwt, now) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"message": "A JSON web token could not be decoded"})
		return
	}
	if installation != GitHubInstallationID {
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "Not Found"})
		return
	}
	tok := "ghs_" + randomToken()
	expiry := now.Add(githubAppTTL).UTC().Truncate(time.Second)
	s.mu.Lock()
	s.appTokens[tok] = expiry
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, map[string]any{"token": tok, "expires_at": expiry.Format(time.RFC3339),
		"permissions":          map[string]string{"contents": "read", "metadata": "read", "pull_requests": "read", "issues": "read"},
		"repository_selection": "all"})
}

// validAppJWT checks the signature with the public key of the fake app, the
// issuer and the times that GitHub checks: exp in the future and at most 10
// minutes after iat.
func validAppJWT(jwt string, now time.Time) bool {
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		return false
	}
	var head struct {
		Alg string `json:"alg"`
	}
	var claims struct {
		Iat int64  `json:"iat"`
		Exp int64  `json:"exp"`
		Iss string `json:"iss"`
	}
	hb, err1 := base64.RawURLEncoding.DecodeString(parts[0])
	cb, err2 := base64.RawURLEncoding.DecodeString(parts[1])
	sig, err3 := base64.RawURLEncoding.DecodeString(parts[2])
	if err1 != nil || err2 != nil || err3 != nil || json.Unmarshal(hb, &head) != nil || json.Unmarshal(cb, &claims) != nil || head.Alg != "RS256" {
		return false
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(&githubAppKey().PublicKey, crypto.SHA256, sum[:], sig) != nil {
		return false
	}
	iat, exp := time.Unix(claims.Iat, 0), time.Unix(claims.Exp, 0)
	return claims.Iss == GitHubAppClientID && exp.After(now) && exp.Sub(iat) <= 10*time.Minute+time.Minute && !iat.After(now.Add(time.Minute))
}

// installationToken reports whether tok is an installation token that the
// fixture gave, and whether it is still valid. The caller holds s.mu.
func (s *Sources) installationToken(tok string) (known, valid bool) {
	expiry, ok := s.appTokens[tok]
	return ok, ok && s.now().Before(expiry)
}

// SetClock sets the clock of the fake sources, such as the clock that
// installation tokens expire by.
func (s *Sources) SetClock(now func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.now = now
}

// githubInstallation serves the routes that differ for an installation
// token: /installation/repositories lists the repositories of the
// installation, and the user routes refuse it. It reports whether it
// served the request. The caller holds s.mu.
func (s *Sources) githubInstallation(w http.ResponseWriter, r *http.Request, p string, repoJSON func(*Repo) map[string]any) bool {
	known, _ := s.installationToken(token(r.Header.Get("Authorization")))
	switch {
	case p == "/installation/repositories" && !known:
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "You must authenticate with an installation access token in order to list repositories for an installation."})
	case p == "/installation/repositories":
		per, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
		if per <= 0 {
			per = 30
		}
		pg, _ := strconv.Atoi(r.URL.Query().Get("page"))
		all := s.reposOf("github")
		out := []map[string]any{}
		for _, rp := range window(all, (max(pg, 1)-1)*per, per) {
			out = append(out, repoJSON(rp))
		}
		writeJSON(w, http.StatusOK, map[string]any{"total_count": len(all), "repositories": out})
	case known && (p == "/user" || p == "/user/repos"):
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "Resource not accessible by integration"})
	default:
		return false
	}
	return true
}
