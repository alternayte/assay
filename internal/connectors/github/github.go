// Package github reads repositories on GitHub and GitHub Enterprise Server
// through REST v3 with a personal access token or as a GitHub App
// installation: the files, and inside the history window the merged pull
// requests and the issues. The base URL is
// https://api.github.com for GitHub and https://<host>/api/v3 for
// Enterprise Server.
package github

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/alternayte/assay/internal/connectors"
	"github.com/alternayte/assay/internal/connectors/tree"
)

// Scope selects the repositories of a connection.
type Scope struct {
	Repositories []string `json:"repositories" doc:"Repositories as owner/name."`
}

// Host is the GitHub API of one connection.
type Host struct {
	c   *connectors.Client
	web string // host of the repository browse URLs
	// installation is true when the client reads with the installation
	// token of a GitHub App, which cannot call /user or /user/repos.
	installation bool
}

// New returns a connector. scope is the JSON scope of the connection, and
// hist selects the history that it reads besides the files. installation
// is true when c reads with the installation token of a GitHub App, see
// AppTokenSource.
func New(c *connectors.Client, scope json.RawMessage, g tree.Globs, limits connectors.Limits, hist connectors.History, installation bool) (*Connector, error) {
	var s Scope
	if len(scope) > 0 {
		if err := json.Unmarshal(scope, &s); err != nil {
			return nil, fmt.Errorf("github: the scope is not valid: %w", err)
		}
	}
	web := c.Host()
	if web == "api.github.com" {
		web = "github.com"
	}
	h := &Host{c: c, web: web, installation: installation}
	t := tree.New(h, s.Repositories, g, limits)
	t.LastChange = hist.ReadsLastChange()
	return &Connector{Connector: t, h: h, repos: s.Repositories, hist: hist}, nil
}

type repoJSON struct {
	FullName      string   `json:"full_name"`
	Name          string   `json:"name"`
	DefaultBranch string   `json:"default_branch"`
	HTMLURL       string   `json:"html_url"`
	Owner         userJSON `json:"owner"`
}

// installationRepos is the answer of GET /installation/repositories.
type installationRepos struct {
	TotalCount   int        `json:"total_count"`
	Repositories []repoJSON `json:"repositories"`
}

func (h *Host) repo(r repoJSON) tree.Repo {
	return tree.Repo{ID: r.FullName, Name: r.Name, Branch: r.DefaultBranch, Key: "github:" + h.web + ":" + strings.ToLower(r.FullName)}
}

// Provider is github.
func (h *Host) Provider() string { return "github" }

// WebHost is the host of the browse URLs.
func (h *Host) WebHost() string { return h.web }

// User returns the login of the token, or for an app installation the
// account that the app is installed on.
func (h *Host) User(ctx context.Context) (string, error) {
	if h.installation {
		var rs installationRepos
		if err := h.c.GetJSON(ctx, "/installation/repositories", url.Values{"per_page": {"1"}}, &rs); err != nil {
			return "", err
		}
		if len(rs.Repositories) == 0 {
			return "", errors.New("github: the app installation has access to no repository")
		}
		return rs.Repositories[0].Owner.Login, nil
	}
	var u struct {
		Login string `json:"login"`
		Name  string `json:"name"`
	}
	if err := h.c.GetJSON(ctx, "/user", nil, &u); err != nil {
		return "", err
	}
	if u.Name != "" {
		return u.Name + " (" + u.Login + ")", nil
	}
	return u.Login, nil
}

// Repos lists the repositories of the token user, or the repositories of
// the app installation.
func (h *Host) Repos(ctx context.Context) ([]tree.Repo, error) {
	const per = 100
	var out []tree.Repo
	if h.installation {
		for page := 1; ; page++ {
			var rs installationRepos
			q := url.Values{"per_page": {strconv.Itoa(per)}, "page": {strconv.Itoa(page)}}
			if err := h.c.GetJSON(ctx, "/installation/repositories", q, &rs); err != nil {
				return nil, err
			}
			for _, r := range rs.Repositories {
				out = append(out, h.repo(r))
			}
			if len(rs.Repositories) < per || len(out) >= rs.TotalCount {
				slices.SortFunc(out, func(a, b tree.Repo) int { return strings.Compare(strings.ToLower(a.ID), strings.ToLower(b.ID)) })
				return out, nil
			}
		}
	}
	for page := 1; ; page++ {
		var rs []repoJSON
		q := url.Values{"per_page": {strconv.Itoa(per)}, "page": {strconv.Itoa(page)}, "sort": {"full_name"}}
		if err := h.c.GetJSON(ctx, "/user/repos", q, &rs); err != nil {
			return nil, err
		}
		for _, r := range rs {
			out = append(out, h.repo(r))
		}
		if len(rs) < per {
			return out, nil
		}
	}
}

// Repo returns one repository.
func (h *Host) Repo(ctx context.Context, id string) (tree.Repo, error) {
	var r repoJSON
	if err := h.c.GetJSON(ctx, "/repos/"+id, nil, &r); err != nil {
		return tree.Repo{}, err
	}
	return h.repo(r), nil
}

// Tree lists the blobs of the default branch.
func (h *Host) Tree(ctx context.Context, r tree.Repo) ([]tree.Entry, error) {
	var t struct {
		Tree []struct {
			Path string `json:"path"`
			Type string `json:"type"`
			SHA  string `json:"sha"`
			Size int64  `json:"size"`
		} `json:"tree"`
		Truncated bool `json:"truncated"`
	}
	err := h.c.GetJSON(ctx, "/repos/"+r.ID+"/git/trees/"+url.PathEscape(r.Branch), url.Values{"recursive": {"1"}}, &t)
	// GitHub answers 409 for the tree of a repository without commits.
	if se := (*connectors.StatusError)(nil); errors.As(err, &se) && se.Status == http.StatusConflict {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if t.Truncated {
		return nil, fmt.Errorf("github: the tree of %s has more entries than GitHub lists in one answer", r.ID)
	}
	var out []tree.Entry
	for _, e := range t.Tree {
		if e.Type == "blob" {
			out = append(out, tree.Entry{Path: e.Path, Blob: e.SHA, Size: e.Size})
		}
	}
	return out, nil
}

// Blob returns the content of a blob.
func (h *Host) Blob(ctx context.Context, r tree.Repo, e tree.Entry) ([]byte, error) {
	var b struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
	}
	if err := h.c.GetJSON(ctx, "/repos/"+r.ID+"/git/blobs/"+e.Blob, nil, &b); err != nil {
		return nil, err
	}
	if b.Encoding != "base64" {
		return []byte(b.Content), nil
	}
	out, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(b.Content, "\n", ""))
	if err != nil {
		return nil, fmt.Errorf("github: blob %s of %s: %w", e.Blob, r.ID, err)
	}
	return out, nil
}

// Commit returns the commit ID of the head of the default branch.
func (h *Host) Commit(ctx context.Context, r tree.Repo) (string, error) {
	var b struct {
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	if err := h.c.GetJSON(ctx, "/repos/"+r.ID+"/branches/"+url.PathEscape(r.Branch), nil, &b); err != nil {
		return "", err
	}
	return b.Commit.SHA, nil
}

// FileURL is the browse URL of a file on the default branch.
func (h *Host) FileURL(r tree.Repo, file string) string { return h.fileURL(r, r.Branch, file) }

// CommitURL is the browse URL of a file at the listed commit, or on the
// default branch when the commit is not known.
func (h *Host) CommitURL(r tree.Repo, file string) string {
	if r.Commit == "" {
		return h.FileURL(r, file)
	}
	return h.fileURL(r, r.Commit, file)
}

func (h *Host) fileURL(r tree.Repo, ref, file string) string {
	u := url.URL{Scheme: "https", Host: h.web, Path: "/" + r.ID + "/blob/" + ref + "/" + file}
	if h.web != "github.com" {
		// Enterprise Server and the fixture serve the pages next to the API.
		base, _ := url.Parse(h.c.URL("", nil))
		u.Scheme = base.Scheme
		u.Path = strings.TrimSuffix(base.Path, "/api/v3") + u.Path
	}
	return u.String()
}
