package sync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/alternayte/assay/internal/api"
	"github.com/alternayte/assay/internal/audit"
	"github.com/alternayte/assay/internal/auth"
	"github.com/alternayte/assay/internal/connectors"
	"github.com/alternayte/assay/internal/connectors/chat"
	"github.com/alternayte/assay/internal/connectors/github"
	"github.com/alternayte/assay/internal/connectors/slack"
	"github.com/alternayte/assay/internal/connectors/teams"
	"github.com/alternayte/assay/internal/connectors/web"
	"github.com/alternayte/assay/internal/content"
	"github.com/alternayte/assay/internal/settings"
)

// GroupRef is a group that a connection is shared with.
type GroupRef struct {
	ID          int64     `json:"id"`
	Name        string    `json:"name"`
	Builtin     bool      `json:"builtin"`
	ConfirmedAt time.Time `json:"confirmedAt"`
}

// ConnectionRecord is a connection as admins see it: configuration and
// health. The token never leaves the server.
type ConnectionRecord struct {
	ID                   int64          `json:"id"`
	Kind                 string         `json:"kind" enum:"registry,confluence,jira,github,azdo,gitlab,bitbucket,backstage,web,teams,slack"`
	Name                 string         `json:"name"`
	BaseURL              string         `json:"baseUrl"`
	HasToken             bool           `json:"hasToken"`
	Scope                map[string]any `json:"scope"`
	Options              map[string]any `json:"options"`
	Deployment           string         `json:"deployment,omitempty" enum:"dc,cloud" doc:"Data Center or Cloud, for Jira and Confluence."`
	Switching            bool           `json:"switching" doc:"True from a switch to Cloud until a sync rewrote the keys."`
	IncludeGlobs         []string       `json:"includeGlobs"`
	ExcludeGlobs         []string       `json:"excludeGlobs"`
	CodeGlobs            []string       `json:"codeGlobs" doc:"Source files to index. Empty turns code indexing off."`
	SyncMinutes          int32          `json:"syncMinutes"`
	ReconcileHours       int32          `json:"reconcileHours"`
	RateConcurrency      int32          `json:"rateConcurrency"`
	RatePerSecond        float64        `json:"ratePerSecond"`
	ParallelParts        int32          `json:"parallelParts" doc:"The parts of a run, such as spaces or repositories, that run at once across all worker processes."`
	OwnerID              *string        `json:"ownerId"`
	OwnerEmail           string         `json:"ownerEmail"`
	Status               string         `json:"status" enum:"active,paused"`
	StatusReason         string         `json:"statusReason"`
	DefaultDomainID      *int64         `json:"defaultDomainId"`
	Visibility           []GroupRef     `json:"visibility"`
	Items                int64          `json:"items"`
	LastSyncAt           *time.Time     `json:"lastSyncAt"`
	NextSyncAt           *time.Time     `json:"nextSyncAt"`
	LastReconcileAt      *time.Time     `json:"lastReconcileAt"`
	PermissionsCheckedAt *time.Time     `json:"permissionsCheckedAt"`
	LastError            string         `json:"lastError"`
	CreatedAt            time.Time      `json:"createdAt"`
	Webhook              *WebhookRecord `json:"webhook,omitempty" doc:"The webhook of a GitHub, Azure DevOps, or Jira or Confluence Data Center connection. Other connections have none."`
}

// PartRecord is one part of a sync run: a space, a project, a repository
// or the catalog.
type PartRecord struct {
	Part       string     `json:"part"`
	Status     string     `json:"status" enum:"queued,running,succeeded,failed"`
	Host       string     `json:"host" doc:"The worker process that ran the part."`
	Seen       int32      `json:"seen"`
	Created    int32      `json:"created"`
	Updated    int32      `json:"updated"`
	Unchanged  int32      `json:"unchanged"`
	Deleted    int32      `json:"deleted"`
	Error      string     `json:"error"`
	StartedAt  *time.Time `json:"startedAt"`
	FinishedAt *time.Time `json:"finishedAt"`
}

// RunRecord is one sync run.
type RunRecord struct {
	ID         int64        `json:"id"`
	Kind       string       `json:"kind" enum:"sync,reconcile"`
	Trigger    string       `json:"trigger" enum:"schedule,manual"`
	Status     string       `json:"status" enum:"queued,running,succeeded,failed"`
	Seen       int32        `json:"seen"`
	Created    int32        `json:"created"`
	Updated    int32        `json:"updated"`
	Unchanged  int32        `json:"unchanged"`
	Deleted    int32        `json:"deleted"`
	Skipped    []Skip       `json:"skipped"`
	Error      string       `json:"error"`
	QueuedAt   time.Time    `json:"queuedAt"`
	StartedAt  *time.Time   `json:"startedAt"`
	FinishedAt *time.Time   `json:"finishedAt"`
	Parts      []PartRecord `json:"parts"`
	// Rewrite is set on the first sync after a switch to Cloud.
	Rewrite *Rewrite `json:"rewrite,omitempty" doc:"The key rewrite of the first sync after a switch to Cloud."`
}

// sourceBody is the source part of a connection: what the test and the
// scope pickers need.
type sourceBody struct {
	Kind         string         `json:"kind" enum:"confluence,jira,github,azdo,gitlab,bitbucket,backstage,web,teams,slack"`
	BaseURL      string         `json:"baseUrl" format:"uri" doc:"For Confluence and Jira, the URL before /rest, such as https://wiki.acme.test. For GitHub, https://api.github.com or https://<host>/api/v3. For Azure DevOps Server, the collection URL. For GitLab, https://gitlab.com or the GitLab URL. For Bitbucket Data Center, the Bitbucket URL before /rest. For a web site, the base URL of the site. For Teams, the Graph URL https://graph.microsoft.com/v1.0. For Slack, https://slack.com/api."`
	Token        string         `json:"token,omitempty" maxLength:"4096" doc:"A read-only personal access token, or an API token on Atlassian Cloud. For a web site, an optional auth header as Name: value. For a GitHub App, the PEM private key of the app. For Teams, the client secret of the Entra app. For Slack, the bot token of the internal app. Write-only. Empty keeps the stored token."`
	ConnectionID *int64         `json:"connectionId,omitempty" doc:"Use the stored token of this connection when token is empty."`
	Scope        map[string]any `json:"scope,omitempty"`
	Options      map[string]any `json:"options,omitempty" doc:"For Jira and Confluence: deployment (dc or cloud), and on Cloud the email of the token account and scoped for a scoped API token. A site URL that ends in .atlassian.net is cloud by default. For GitHub: auth, token by default or app, and for app the clientId and installationId of the GitHub App. For Teams: tenant and clientId of the Entra app."`
	IncludeGlobs []string       `json:"includeGlobs,omitempty" doc:"Repository files to read. Empty uses the default globs."`
	ExcludeGlobs []string       `json:"excludeGlobs,omitempty"`
	CodeGlobs    []string       `json:"codeGlobs,omitempty" doc:"Source files to index. Empty turns code indexing off."`
}

type connectionBody struct {
	Kind            string         `json:"kind" enum:"confluence,jira,github,azdo,gitlab,bitbucket,backstage,web,teams,slack"`
	BaseURL         string         `json:"baseUrl" format:"uri"`
	Token           string         `json:"token,omitempty" maxLength:"4096" doc:"A read-only personal access token, or an API token on Atlassian Cloud. For a web site, an optional auth header as Name: value. For a GitHub App, the PEM private key of the app. For Teams, the client secret of the Entra app. For Slack, the bot token of the internal app. Write-only. Empty keeps the stored token."`
	Scope           map[string]any `json:"scope,omitempty"`
	Options         map[string]any `json:"options,omitempty" doc:"Options of the kind. Jira and Confluence: deployment (dc or cloud), and on Cloud the email of the token account and scoped for a scoped API token; the deployment of a stored connection changes only with the switch to Cloud. Azure DevOps: apiVersion. Backstage: frontendUrl. GitHub and Azure DevOps: historyMonths, the months of pull requests, issues and work items to read (default 24, 0 turns history off), and pullRequests, issues and wiki (each true by default). GitHub: auth, token by default or app, and for app the clientId and installationId of the GitHub App. Teams: tenant and clientId of the Entra app. Teams and Slack: retainDays, the days to keep a thread after its newest message (default 0 keeps all threads)."`
	Name            string         `json:"name" minLength:"1" maxLength:"100"`
	IncludeGlobs    []string       `json:"includeGlobs,omitempty"`
	ExcludeGlobs    []string       `json:"excludeGlobs,omitempty"`
	CodeGlobs       *[]string      `json:"codeGlobs,omitempty" doc:"Source files to index. Leave it out to use the default code globs on create and to keep the globs on update. An empty list turns code indexing off."`
	SyncMinutes     int32          `json:"syncMinutes" minimum:"5" maximum:"10080" default:"30"`
	ReconcileHours  int32          `json:"reconcileHours" minimum:"1" maximum:"720" default:"24"`
	RateConcurrency int32          `json:"rateConcurrency,omitempty" minimum:"1" maximum:"32" doc:"Leave it out for the default: 4, or 2 for Slack."`
	RatePerSecond   float64        `json:"ratePerSecond,omitempty" minimum:"0.1" maximum:"100" doc:"Leave it out for the default: 5, 10 on Atlassian Cloud, or 0.8 for Slack."`
	ParallelParts   int32          `json:"parallelParts,omitempty" minimum:"1" maximum:"32" default:"4" doc:"The parts of a run, such as spaces or repositories, that run at once across all worker processes."`
	DefaultDomainID *int64         `json:"defaultDomainId,omitempty"`
}

// checkOptions validates the history options of a repository connection,
// and the options and the scope of a chat connection.
func checkOptions(kind string, options map[string]any) error {
	switch kind {
	case "teams":
		if _, err := teams.ParseOptions(rawJSON(options)); err != nil {
			return api.Problem(http.StatusUnprocessableEntity, "invalid_options", chatMessage(err, "teams: "))
		}
		return nil
	case "slack":
		if _, err := chat.ParseRetainDays(rawJSON(options)); err != nil {
			return api.Problem(http.StatusUnprocessableEntity, "invalid_options", chatMessage(err, "chat: "))
		}
		return nil
	}
	if kind != "github" && kind != "azdo" {
		return nil
	}
	if _, _, err := github.ParseApp(rawJSON(options)); kind == "github" && err != nil {
		return api.Problem(http.StatusUnprocessableEntity, "invalid_options", chatMessage(err, "github: "))
	}
	if _, err := connectors.ParseHistory(rawJSON(options)); err != nil {
		return api.Problem(http.StatusUnprocessableEntity, "invalid_options",
			"The history options are not valid. historyMonths is a whole number of 0 or more, and pullRequests, issues and wiki are true or false.")
	}
	return nil
}

// isGitHubApp reports whether the options of a connection select a GitHub
// App installation.
func isGitHubApp(kind string, options []byte) bool {
	_, app, _ := github.ParseApp(options)
	return kind == "github" && app
}

// checkSecret checks the secret of a connection: the private key of a
// GitHub App connection, when one is given.
func checkSecret(kind, token string, options map[string]any) error {
	if token == "" || !isGitHubApp(kind, rawJSON(options)) {
		return nil
	}
	if _, err := github.ParsePrivateKey(token); err != nil {
		return api.Problem(http.StatusUnprocessableEntity, "invalid_private_key", chatMessage(err, "github: "))
	}
	return nil
}

// tokenRequired is the problem of a connection without a secret.
func tokenRequired(kind string, options map[string]any) error {
	if isGitHubApp(kind, rawJSON(options)) {
		return api.Problem(http.StatusUnprocessableEntity, "token_required", "Enter the private key of the GitHub App.")
	}
	return api.Problem(http.StatusUnprocessableEntity, "token_required", "Enter a personal access token.")
}

// chatMessage is the message of an option or scope error for people.
func chatMessage(err error, prefix string) string {
	msg := strings.TrimPrefix(strings.TrimPrefix(err.Error(), prefix), "chat: ")
	if msg == "" {
		return msg
	}
	return strings.ToUpper(msg[:1]) + msg[1:] + "."
}

// checkScope validates the scope of a chat connection.
func checkScope(kind string, scope map[string]any) error {
	var err error
	switch kind {
	case "teams":
		_, err = teams.ParseScope(rawJSON(scope))
	case "slack":
		_, err = slack.ParseScope(rawJSON(scope))
	default:
		return nil
	}
	if err != nil {
		return api.Problem(http.StatusUnprocessableEntity, "invalid_scope", chatMessage(err, kind+": "))
	}
	return nil
}

func checkURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return api.Problem(http.StatusUnprocessableEntity, "invalid_url", "The base URL must be an http or https URL.")
	}
	return nil
}

func rawJSON(m map[string]any) []byte {
	if m == nil {
		return []byte("{}")
	}
	b, _ := json.Marshal(m)
	return b
}

func object(b []byte) map[string]any {
	m := map[string]any{}
	_ = json.Unmarshal(b, &m)
	return m
}

// codeGlobs is the stored value of the code globs of an update: nil keeps
// the stored globs.
func codeGlobs(p *[]string) []string {
	if p == nil {
		return nil
	}
	return orStrings(*p)
}

func orStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// resolve returns the source of a request body, with the stored token when
// the body has none and names the stored kind and base URL.
func (s *Service) resolve(ctx context.Context, b sourceBody) (source, error) {
	if err := checkURL(b.BaseURL); err != nil {
		return source{}, err
	}
	opts, err := s.atlassianOptions(ctx, b.Kind, strings.TrimRight(b.BaseURL, "/"), b.Options)
	if err != nil {
		return source{}, err
	}
	src := source{Kind: b.Kind, BaseURL: strings.TrimRight(b.BaseURL, "/"), Token: b.Token, Scope: rawJSON(b.Scope),
		Options: rawJSON(opts), Include: b.IncludeGlobs, Exclude: b.ExcludeGlobs, Code: b.CodeGlobs, Concurrency: int(rateConcurrency(0, b.Kind)),
		PerSecond: ratePerSecond(0, b.Kind, b.BaseURL, rawJSON(opts))}
	if src.Token == "" && b.ConnectionID != nil {
		c, err := New(s.Pool).GetConnection(ctx, *b.ConnectionID)
		if errors.Is(err, pgx.ErrNoRows) {
			return source{}, api.ErrNotFound
		}
		if err != nil {
			return source{}, err
		}
		stored, err := s.sourceOf(ctx, c)
		if err != nil {
			return source{}, err
		}
		// The stored token goes only to the host that it belongs to (SI-04).
		// The requests then share the rate of the stored connection.
		// A private key is no token, and a token is no private key.
		if stored.Kind == src.Kind && stored.BaseURL == src.BaseURL && isGitHubApp(stored.Kind, stored.Options) == isGitHubApp(src.Kind, src.Options) {
			src.Token, src.ConnectionID = stored.Token, stored.ConnectionID
			src.Concurrency, src.PerSecond = stored.Concurrency, stored.PerSecond
		}
	}
	if err := checkOptions(src.Kind, b.Options); err != nil {
		return source{}, err
	}
	if src.Token == "" && src.Kind != "web" {
		return source{}, tokenRequired(src.Kind, b.Options)
	}
	if err := checkWeb(src.Kind, src.Token, b.Scope); err != nil {
		return source{}, err
	}
	if err := checkSecret(src.Kind, src.Token, b.Options); err != nil {
		return source{}, err
	}
	if err := checkScope(src.Kind, b.Scope); err != nil {
		return source{}, err
	}
	return src, nil
}

// ratePerSecond is the rate of a connection: the given rate, or the
// default of its deployment.
func ratePerSecond(given float64, kind, baseURL string, options []byte) float64 {
	if given > 0 {
		return given
	}
	if kind == "slack" {
		return slack.DefaultPerSecond
	}
	if deploymentOf(kind, baseURL, options) == deployCloud {
		return defaultCloudPerSecond
	}
	return defaultPerSecond
}

// rateConcurrency is the concurrency of a connection: the given value, or
// the default of its kind.
func rateConcurrency(given int32, kind string) int32 {
	if given > 0 {
		return given
	}
	if kind == "slack" {
		return slack.DefaultConcurrency
	}
	return 4
}

// checkWeb checks the auth header and the scope of a web connection. The
// auth header is optional: a public site needs none.
func checkWeb(kind, token string, scope map[string]any) error {
	if kind != "web" {
		return nil
	}
	if _, _, err := web.ParseAuth(token); err != nil {
		return api.Problem(http.StatusUnprocessableEntity, "invalid_auth_header", "Write the auth header as a name and a value, such as X-Portal-Token: abc.")
	}
	if _, err := web.ParseScope(rawJSON(scope)); err != nil {
		return api.Problem(http.StatusUnprocessableEntity, "invalid_scope", strings.TrimPrefix(err.Error(), "web: ")+".")
	}
	return nil
}

func sourceProblem(err error) error {
	var e *api.Error
	if errors.As(err, &e) {
		return err
	}
	return api.Problem(http.StatusBadGateway, "source_error", sourceError(err))
}

// Register adds the connection routes.
func (s *Service) Register(a huma.API) {
	admins := huma.Middlewares{api.Require(auth.RoleAdmin)}
	tags := []string{"connections"}

	type listOut struct {
		Body struct {
			Connections  []ConnectionRecord `json:"connections"`
			Kinds        []string           `json:"kinds" doc:"The kinds that an admin can create."`
			DefaultGlobs []string           `json:"defaultGlobs" doc:"The include globs of a new repository connection."`
			DefaultCode  []string           `json:"defaultCodeGlobs" doc:"The code globs of a new repository connection."`
		}
	}
	huma.Register(a, huma.Operation{
		OperationID: "listConnections", Method: http.MethodGet, Path: "/api/v1/connections", Tags: tags,
		Summary: "List connections with their health", Middlewares: admins,
	}, func(ctx context.Context, _ *struct{}) (*listOut, error) {
		recs, err := s.records(ctx)
		if err != nil {
			return nil, api.Internal(err)
		}
		rules, err := settings.Read[RulesConfig](ctx, s.Pool, Rules)
		if err != nil {
			return nil, api.Internal(err)
		}
		out := &listOut{}
		out.Body.Connections = recs
		out.Body.Kinds = Kinds
		out.Body.DefaultGlobs = rules.DefaultGlobs
		out.Body.DefaultCode = orStrings(rules.DefaultCodeGlobs)
		return out, nil
	})

	type idIn struct {
		ID int64 `path:"id"`
	}
	type oneOut struct{ Body ConnectionRecord }
	huma.Register(a, huma.Operation{
		OperationID: "getConnection", Method: http.MethodGet, Path: "/api/v1/connections/{id}", Tags: tags,
		Summary: "Get a connection with its health", Middlewares: admins,
	}, func(ctx context.Context, in *idIn) (*oneOut, error) {
		rec, err := s.record(ctx, in.ID)
		if err != nil {
			return nil, err
		}
		return &oneOut{Body: *rec}, nil
	})

	type testOut struct{ Body connectors.Validation }
	huma.Register(a, huma.Operation{
		OperationID: "testConnection", Method: http.MethodPost, Path: "/api/v1/connections/test", Tags: tags,
		Summary: "Test a source", Description: "Shows the source user of the token and the number of items in scope.", Middlewares: admins,
	}, func(ctx context.Context, in *struct{ Body sourceBody }) (*testOut, error) {
		src, err := s.resolve(ctx, in.Body)
		if err != nil {
			return nil, err
		}
		k, err := s.open(ctx, src)
		if err != nil {
			return nil, sourceProblem(err)
		}
		v, err := k.Validate(ctx)
		if err != nil {
			return nil, sourceProblem(err)
		}
		return &testOut{Body: v}, nil
	})

	type scopesOut struct {
		Body struct {
			Scopes []connectors.Scope `json:"scopes"`
		}
	}
	huma.Register(a, huma.Operation{
		OperationID: "listConnectionScopes", Method: http.MethodPost, Path: "/api/v1/connections/scopes", Tags: tags,
		Summary: "List the scope options of a source", Description: "Spaces for Confluence, projects for Jira, repositories for GitHub and Azure DevOps Server. For Teams, the teams, or the channels of the teams that the scope names. For Slack, the public channels where the bot is a member.", Middlewares: admins,
	}, func(ctx context.Context, in *struct{ Body sourceBody }) (*scopesOut, error) {
		src, err := s.resolve(ctx, in.Body)
		if err != nil {
			return nil, err
		}
		k, err := s.open(ctx, src)
		if err != nil {
			return nil, sourceProblem(err)
		}
		scopes, err := k.Scopes(ctx)
		if err != nil {
			return nil, sourceProblem(err)
		}
		out := &scopesOut{}
		out.Body.Scopes = scopes
		return out, nil
	})

	type idOut struct {
		Body struct {
			ID int64 `json:"id"`
		}
	}
	huma.Register(a, huma.Operation{
		OperationID: "createConnection", Method: http.MethodPost, Path: "/api/v1/connections", Tags: tags,
		Summary: "Create a connection", Description: "A new connection is visible only to its owner, the admin who creates it.",
		DefaultStatus: http.StatusCreated, Middlewares: admins,
	}, func(ctx context.Context, in *struct{ Body connectionBody }) (*idOut, error) {
		b := in.Body
		if err := checkURL(b.BaseURL); err != nil {
			return nil, err
		}
		if err := checkOptions(b.Kind, b.Options); err != nil {
			return nil, err
		}
		if err := checkScope(b.Kind, b.Scope); err != nil {
			return nil, err
		}
		if b.Token == "" && b.Kind != "web" {
			return nil, tokenRequired(b.Kind, b.Options)
		}
		if err := checkWeb(b.Kind, b.Token, b.Scope); err != nil {
			return nil, err
		}
		if err := checkSecret(b.Kind, b.Token, b.Options); err != nil {
			return nil, err
		}
		opts, err := s.atlassianOptions(ctx, b.Kind, strings.TrimRight(b.BaseURL, "/"), b.Options)
		if err != nil {
			return nil, err
		}
		if atlassian(b.Kind) {
			b.Options = opts
		}
		out := &idOut{}
		id, err := s.create(ctx, api.Caller(ctx).User.ID, b)
		out.Body.ID = id
		return out, wrap(err)
	})

	type updateIn struct {
		ID   int64 `path:"id"`
		Body connectionBody
	}
	huma.Register(a, huma.Operation{
		OperationID: "updateConnection", Method: http.MethodPut, Path: "/api/v1/connections/{id}", Tags: tags,
		Summary: "Change a connection", Description: "The kind cannot change. An empty token keeps the stored token, and then the base URL cannot change.",
		DefaultStatus: http.StatusNoContent, Middlewares: admins,
	}, func(ctx context.Context, in *updateIn) (*struct{}, error) {
		b := in.Body
		if err := checkURL(b.BaseURL); err != nil {
			return nil, err
		}
		if err := checkOptions(b.Kind, b.Options); err != nil {
			return nil, err
		}
		if err := checkScope(b.Kind, b.Scope); err != nil {
			return nil, err
		}
		if err := checkWeb(b.Kind, b.Token, b.Scope); err != nil {
			return nil, err
		}
		if err := checkSecret(b.Kind, b.Token, b.Options); err != nil {
			return nil, err
		}
		if atlassian(b.Kind) {
			stored, err := New(s.Pool).GetConnection(ctx, in.ID)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, api.ErrNotFound
			}
			if err != nil {
				return nil, api.Internal(err)
			}
			if err := checkDeployment(stored, b); err != nil {
				return nil, err
			}
			opts, err := s.atlassianOptions(ctx, b.Kind, strings.TrimRight(b.BaseURL, "/"), b.Options)
			if err != nil {
				return nil, err
			}
			// The old host of a switch stays on record.
			if prev, ok := object(stored.Options)["previousHost"]; ok {
				opts["previousHost"] = prev
			}
			b.Options = opts
		}
		reconcile := false
		err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
			q := New(tx)
			cur, err := q.GetConnection(ctx, in.ID)
			if errors.Is(err, pgx.ErrNoRows) {
				return api.ErrNotFound
			}
			if err != nil {
				return err
			}
			if cur.Kind == "registry" {
				return registryProblem()
			}
			if cur.Kind != b.Kind {
				return api.Problem(http.StatusUnprocessableEntity, "kind_fixed", "The kind of a connection cannot change.")
			}
			if err := checkDeployment(cur, b); err != nil {
				return err
			}
			// The stored token goes only to the host that it belongs to (SI-04).
			if b.Token == "" && cur.SecretID != nil && cur.BaseUrl != strings.TrimRight(b.BaseURL, "/") {
				return api.Problem(http.StatusUnprocessableEntity, "token_required", "Enter the token again for the new URL.")
			}
			// A switch between a token and a GitHub App needs the new secret.
			if b.Token == "" && cur.SecretID != nil && isGitHubApp(cur.Kind, cur.Options) != isGitHubApp(b.Kind, rawJSON(b.Options)) {
				return tokenRequired(b.Kind, b.Options)
			}
			if _, err := q.UpdateConnection(ctx, UpdateConnectionParams{ID: in.ID, Name: strings.TrimSpace(b.Name),
				BaseUrl: strings.TrimRight(b.BaseURL, "/"), Scope: rawJSON(b.Scope), Options: rawJSON(b.Options),
				IncludeGlobs: orStrings(b.IncludeGlobs), ExcludeGlobs: orStrings(b.ExcludeGlobs), CodeGlobs: codeGlobs(b.CodeGlobs),
				SyncMinutes: b.SyncMinutes, ReconcileHours: b.ReconcileHours, RateConcurrency: rateConcurrency(b.RateConcurrency, b.Kind),
				RatePerSecond: ratePerSecond(b.RatePerSecond, b.Kind, b.BaseURL, rawJSON(b.Options)), ParallelParts: b.ParallelParts,
				DefaultDomainID: b.DefaultDomainID}); err != nil {
				return dbError(err)
			}
			if b.Token != "" {
				if err := s.setToken(ctx, tx, in.ID, b.Token); err != nil {
					return err
				}
			}
			// A reconciliation of the new source selection tombstones the
			// items that it no longer holds. The content stays visible.
			if cur.Status != "paused" && sourceChanged(cur, b) {
				reconcile = true
			}
			return audit.Write(ctx, tx, audit.Entry{Action: "connections.update", Target: fmt.Sprintf("connection:%d", in.ID),
				Details: map[string]any{"name": b.Name, "baseUrl": b.BaseURL, "scope": b.Scope, "tokenChanged": b.Token != ""}})
		})
		if err != nil {
			return nil, wrap(err)
		}
		if reconcile {
			if _, err := s.Queue(ctx, in.ID, "reconcile", "manual"); err != nil && !errors.Is(err, ErrRunActive) {
				return nil, api.Internal(err)
			}
		}
		return nil, nil
	})

	type visibilityIn struct {
		ID   int64 `path:"id"`
		Body struct {
			GroupIDs []int64 `json:"groupIds" doc:"The groups that can read the content, in addition to the owner."`
			Confirm  bool    `json:"confirm" doc:"Confirms that all members of the added groups can read this scope in the source system."`
		}
	}
	huma.Register(a, huma.Operation{
		OperationID: "setConnectionVisibility", Method: http.MethodPut, Path: "/api/v1/connections/{id}/visibility", Tags: tags,
		Summary: "Share a connection with groups", DefaultStatus: http.StatusNoContent, Middlewares: admins,
	}, func(ctx context.Context, in *visibilityIn) (*struct{}, error) {
		return nil, wrap(s.setVisibility(ctx, in.ID, in.Body.GroupIDs, in.Body.Confirm, api.Caller(ctx).User.ID))
	})

	type runOut struct {
		Body struct {
			RunID int64 `json:"runId"`
		}
	}
	for _, kind := range []string{"sync", "reconcile"} {
		summary := "Start a sync now"
		if kind == "reconcile" {
			summary = "Start a reconciliation now"
		}
		huma.Register(a, huma.Operation{
			OperationID: kind + "Connection", Method: http.MethodPost, Path: "/api/v1/connections/{id}/" + kind, Tags: tags,
			Summary: summary, DefaultStatus: http.StatusAccepted, Middlewares: admins,
		}, func(ctx context.Context, in *idIn) (*runOut, error) {
			c, err := New(s.Pool).GetConnection(ctx, in.ID)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, api.ErrNotFound
			}
			if err != nil {
				return nil, api.Internal(err)
			}
			if c.Kind == "registry" {
				return nil, registryProblem()
			}
			if c.Status == "paused" {
				return nil, api.Problem(http.StatusConflict, "paused", "The connection is paused. Resume it first.")
			}
			id, err := s.Queue(ctx, in.ID, kind, "manual")
			if errors.Is(err, ErrRunActive) {
				return nil, api.Problem(http.StatusConflict, "run_active", "A run of this kind is already queued or running.")
			}
			if err != nil {
				return nil, api.Internal(err)
			}
			out := &runOut{}
			out.Body.RunID = id
			return out, nil
		})
	}
	s.registerSwitch(a)
	s.registerWebhookAdmin(a, tags)

	type pauseIn struct {
		ID   int64 `path:"id"`
		Body struct {
			Paused bool `json:"paused" doc:"True pauses the connection: its sync and reconcile runs stop, and its content stays visible. False resumes it and queues a sync and a reconciliation."`
		}
	}
	huma.Register(a, huma.Operation{
		OperationID: "pauseConnection", Method: http.MethodPut, Path: "/api/v1/connections/{id}/paused", Tags: tags,
		Summary: "Pause or resume a connection", DefaultStatus: http.StatusNoContent, Middlewares: admins,
	}, func(ctx context.Context, in *pauseIn) (*struct{}, error) {
		var halted []int64
		err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
			halted = nil
			q := New(tx)
			c, err := q.GetConnection(ctx, in.ID)
			if errors.Is(err, pgx.ErrNoRows) {
				return api.ErrNotFound
			}
			if err != nil {
				return err
			}
			if c.Kind == "registry" {
				return registryProblem()
			}
			status, reason, action := "paused", pausedReason, "connections.pause"
			if !in.Body.Paused {
				if c.Status != "paused" {
					return nil
				}
				status, reason, action = "active", "", "connections.resume"
			} else {
				if err := q.FailQueuedRuns(ctx, FailQueuedRunsParams{ConnectionID: in.ID, Now: ptr(s.now()), Error: pausedReason}); err != nil {
					return err
				}
				// The parts that wait for a worker fail now. A running
				// part ends when the cancel of its job reaches it.
				if halted, err = q.FailQueuedParts(ctx, FailQueuedPartsParams{Error: pausedReason, Now: ptr(s.now()), ConnectionID: in.ID}); err != nil {
					return err
				}
			}
			if _, err := q.SetStatus(ctx, SetStatusParams{ID: in.ID, Status: status, Reason: reason}); err != nil {
				return err
			}
			return audit.Write(ctx, tx, audit.Entry{Action: action, Target: fmt.Sprintf("connection:%d", in.ID)})
		})
		if err != nil {
			return nil, wrap(err)
		}
		if in.Body.Paused {
			if err := s.cancelRuns(ctx, in.ID); err != nil {
				return nil, api.Internal(err)
			}
			if err := s.settleAll(ctx, halted); err != nil {
				return nil, api.Internal(err)
			}
			return nil, nil
		}
		for _, kind := range []string{"sync", "reconcile"} {
			if _, err := s.Queue(ctx, in.ID, kind, "manual"); err != nil && !errors.Is(err, ErrRunActive) {
				return nil, api.Internal(err)
			}
		}
		return nil, nil
	})

	huma.Register(a, huma.Operation{
		OperationID: "purgeConnection", Method: http.MethodDelete, Path: "/api/v1/connections/{id}", Tags: tags,
		Summary: "Purge a connection", Description: "Deletes the connection and all its data. The registry cannot be purged.",
		DefaultStatus: http.StatusNoContent, Middlewares: admins,
	}, func(ctx context.Context, in *idIn) (*struct{}, error) {
		return nil, wrap(s.Purge(ctx, in.ID))
	})

	type demoOut struct {
		Body struct {
			Connections []string `json:"connections" doc:"The names of the demo connections."`
		}
	}
	huma.Register(a, huma.Operation{
		OperationID: "getDemo", Method: http.MethodGet, Path: "/api/v1/demo", Tags: tags,
		Summary: "List the demo connections", Description: "The connections that setup created for the Acme demo.",
		Middlewares: admins,
	}, func(ctx context.Context, _ *struct{}) (*demoOut, error) {
		names, err := s.DemoNames(ctx)
		if err != nil {
			return nil, api.Internal(err)
		}
		out := &demoOut{}
		out.Body.Connections = orStrings(names)
		return out, nil
	})
	huma.Register(a, huma.Operation{
		OperationID: "removeDemo", Method: http.MethodPost, Path: "/api/v1/demo/remove", Tags: tags,
		Summary: "Remove the demo data",
		Description: "Purges the demo connections with their items, entities, claims, cards and pages. Data that people added, " +
			"such as registry records, stays. assay demo remove does the same.",
		Middlewares: admins,
	}, func(ctx context.Context, _ *struct{}) (*demoOut, error) {
		names, err := s.RemoveDemo(ctx)
		if err != nil {
			return nil, wrap(err)
		}
		out := &demoOut{}
		out.Body.Connections = names
		return out, nil
	})

	type runsOut struct {
		Body struct {
			Runs []RunRecord `json:"runs"`
		}
	}
	huma.Register(a, huma.Operation{
		OperationID: "listConnectionRuns", Method: http.MethodGet, Path: "/api/v1/connections/{id}/runs", Tags: tags,
		Summary: "List the sync runs of a connection", Middlewares: admins,
	}, func(ctx context.Context, in *idIn) (*runsOut, error) {
		q := New(s.Pool)
		rows, err := q.ListRuns(ctx, ListRunsParams{ConnectionID: in.ID, Lim: 50})
		if err != nil {
			return nil, api.Internal(err)
		}
		ids := make([]int64, 0, len(rows))
		for _, r := range rows {
			ids = append(ids, r.ID)
		}
		parts, err := q.ListRunParts(ctx, ids)
		if err != nil {
			return nil, api.Internal(err)
		}
		byRun := map[int64][]PartRecord{}
		for _, p := range parts {
			var c counts
			_ = json.Unmarshal(p.Stats, &c)
			byRun[p.RunID] = append(byRun[p.RunID], PartRecord{Part: p.Part, Status: p.Status, Host: p.Host, Seen: c.Seen,
				Created: c.Created, Updated: c.Updated, Unchanged: c.Unchanged, Deleted: c.Deleted, Error: p.Error,
				StartedAt: p.StartedAt, FinishedAt: p.FinishedAt})
		}
		out := &runsOut{}
		out.Body.Runs = []RunRecord{}
		for _, r := range rows {
			rec := RunRecord{ID: r.ID, Kind: r.Kind, Trigger: r.Trigger, Status: r.Status, Seen: r.Seen, Created: r.Created,
				Updated: r.Updated, Unchanged: r.Unchanged, Deleted: r.Deleted, Error: r.Error, QueuedAt: r.QueuedAt,
				StartedAt: r.StartedAt, FinishedAt: r.FinishedAt, Skipped: []Skip{}, Parts: orEmpty(byRun[r.ID]), Rewrite: rewriteOf(r.Rewrite)}
			_ = json.Unmarshal(r.Skipped, &rec.Skipped)
			out.Body.Runs = append(out.Body.Runs, rec)
		}
		return out, nil
	})
}

// sourceChanged reports whether a change selects other source content:
// another base URL, scope, options or globs.
func sourceChanged(cur Connection, b connectionBody) bool {
	same := func(stored []byte, m map[string]any) bool {
		var a, c any
		_ = json.Unmarshal(stored, &a)
		_ = json.Unmarshal(rawJSON(m), &c)
		return reflect.DeepEqual(a, c)
	}
	return cur.BaseUrl != strings.TrimRight(b.BaseURL, "/") || !same(cur.Scope, b.Scope) || !same(cur.Options, b.Options) ||
		!slices.Equal(orStrings(cur.IncludeGlobs), orStrings(b.IncludeGlobs)) || !slices.Equal(orStrings(cur.ExcludeGlobs), orStrings(b.ExcludeGlobs))
}

// checkDeployment refuses a change of the deployment of a stored Jira or
// Confluence connection. A Data Center connection moves to Cloud only with
// the switch, which rewrites its keys.
func checkDeployment(cur Connection, b connectionBody) error {
	if !atlassian(cur.Kind) {
		return nil
	}
	was, now := deploymentOf(cur.Kind, cur.BaseUrl, cur.Options), deploymentOf(b.Kind, strings.TrimRight(b.BaseURL, "/"), rawJSON(b.Options))
	if was == now {
		return nil
	}
	if was == deployDC {
		return api.Problem(http.StatusUnprocessableEntity, "deployment_fixed", "Use Switch to Cloud to move a Data Center connection to Cloud.")
	}
	return api.Problem(http.StatusUnprocessableEntity, "deployment_fixed", "A Cloud connection cannot change back to Data Center.")
}

func registryProblem() error {
	return api.Problem(http.StatusConflict, "registry", "The registry is built in. It cannot be changed, paused or purged.")
}

// repoKind reports whether a connection kind reads repositories.
func repoKind(kind string) bool {
	return kind == "github" || kind == "azdo" || kind == "gitlab" || kind == "bitbucket"
}

// create inserts a connection owned by owner, visible only to the owner.
func (s *Service) create(ctx context.Context, owner string, b connectionBody) (int64, error) {
	code := []string{}
	if b.CodeGlobs != nil {
		code = orStrings(*b.CodeGlobs)
	} else if repoKind(b.Kind) {
		rules, err := settings.Read[RulesConfig](ctx, s.Pool, Rules)
		if err != nil {
			return 0, err
		}
		code = orStrings(rules.DefaultCodeGlobs)
	}
	var id int64
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var err error
		id, err = New(tx).InsertConnection(ctx, InsertConnectionParams{Kind: b.Kind, Name: strings.TrimSpace(b.Name),
			BaseUrl: strings.TrimRight(b.BaseURL, "/"), Scope: rawJSON(b.Scope), Options: rawJSON(b.Options),
			IncludeGlobs: orStrings(b.IncludeGlobs), ExcludeGlobs: orStrings(b.ExcludeGlobs), CodeGlobs: code, SyncMinutes: b.SyncMinutes,
			ReconcileHours: b.ReconcileHours, RateConcurrency: rateConcurrency(b.RateConcurrency, b.Kind), RatePerSecond: ratePerSecond(b.RatePerSecond, b.Kind, b.BaseURL, rawJSON(b.Options)),
			ParallelParts: b.ParallelParts, OwnerID: &owner, DefaultDomainID: b.DefaultDomainID})
		if err != nil {
			return dbError(err)
		}
		if b.Token != "" {
			if err := s.setToken(ctx, tx, id, b.Token); err != nil {
				return err
			}
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "connections.create", Target: fmt.Sprintf("connection:%d", id),
			Details: map[string]any{"name": b.Name, "kind": b.Kind, "baseUrl": b.BaseURL, "scope": b.Scope}})
	})
	return id, err
}

func (s *Service) setToken(ctx context.Context, tx pgx.Tx, id int64, token string) error {
	sid, err := s.Secrets.Put(ctx, tx, secretName(id), []byte(token))
	if err != nil {
		return err
	}
	return New(tx).SetConnectionSecret(ctx, SetConnectionSecretParams{ID: id, SecretID: &sid})
}

// setVisibility sets the groups of a connection. Adding a group needs the
// confirmation of by (REQ-VIS-003).
func (s *Service) setVisibility(ctx context.Context, id int64, groupIDs []int64, confirm bool, by string) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		q := New(tx)
		c, err := q.GetConnection(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return api.ErrNotFound
		}
		if err != nil {
			return err
		}
		if c.Kind == "registry" {
			return registryProblem()
		}
		groupIDs = slices.Compact(slices.Sorted(slices.Values(groupIDs)))
		if n, err := q.GroupsExist(ctx, groupIDs); err != nil {
			return err
		} else if int(n) != len(groupIDs) {
			return api.Problem(http.StatusUnprocessableEntity, "unknown_group", "A group does not exist.")
		}
		vis, err := q.ListVisibility(ctx)
		if err != nil {
			return err
		}
		current := map[int64]bool{}
		for _, v := range vis {
			if v.ConnectionID == id {
				current[v.GroupID] = true
			}
		}
		var added []int64
		for _, g := range groupIDs {
			if !current[g] {
				added = append(added, g)
			}
		}
		// An admin shares a connection with a group of the admin only when
		// the admin reads it already (SI-01).
		if len(added) > 0 {
			reads, err := q.ReadsConnection(ctx, ReadsConnectionParams{ID: id, UserID: by})
			if err != nil {
				return err
			}
			if !reads {
				own, err := q.MemberGroups(ctx, MemberGroupsParams{Ids: added, UserID: by})
				if err != nil {
					return err
				}
				if len(own) > 0 {
					return api.Problem(http.StatusForbidden, "own_access",
						"You cannot share a connection that you cannot read with a group that you are in. Ask the owner.")
				}
			}
		}
		if len(added) > 0 && !confirm {
			return api.Problem(http.StatusUnprocessableEntity, "confirmation_required",
				"Confirm that all members of these groups can read this scope in the source system.")
		}
		removed, err := q.RemoveVisibility(ctx, RemoveVisibilityParams{ConnectionID: id, Keep: orEmptyIDs(groupIDs)})
		if err != nil {
			return err
		}
		now := s.now()
		for _, g := range added {
			if _, err := q.AddVisibility(ctx, AddVisibilityParams{ConnectionID: id, GroupID: g, ConfirmedBy: &by, ConfirmedAt: now}); err != nil {
				return err
			}
		}
		if len(added) == 0 && len(removed) == 0 {
			return nil
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "connections.visibility", Target: fmt.Sprintf("connection:%d", id),
			Details: map[string]any{"added": orEmptyIDs(added), "removed": orEmptyIDs(removed),
				"confirmation": "All members of these groups can read this scope in the source system."}})
	})
}

// Purge deletes a connection and all its data in one transaction, with the
// entities that have no other source, and writes an audit entry. The
// registry cannot be purged.
func (s *Service) Purge(ctx context.Context, id int64) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		q := New(tx)
		c, err := q.GetConnection(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return api.ErrNotFound
		}
		if err != nil {
			return err
		}
		if c.Kind == "registry" {
			return registryProblem()
		}
		ents, err := q.ConnectionEntities(ctx, id)
		if err != nil {
			return err
		}
		if _, err := q.DeleteConnection(ctx, id); err != nil {
			return err
		}
		if err := content.DeleteSourceless(ctx, tx, ents); err != nil {
			return err
		}
		if c.SecretID != nil {
			if err := s.Secrets.Delete(ctx, tx, secretName(id)); err != nil {
				return err
			}
		}
		if err := s.Secrets.Delete(ctx, tx, webhookSecretName(id)); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Entry{Action: "connections.purge", Target: fmt.Sprintf("connection:%d", id),
			Details: map[string]any{"name": c.Name, "kind": c.Kind}})
	})
}

func (s *Service) records(ctx context.Context) ([]ConnectionRecord, error) {
	q := New(s.Pool)
	rows, err := q.ListConnections(ctx)
	if err != nil {
		return nil, err
	}
	vis, err := q.ListVisibility(ctx)
	if err != nil {
		return nil, err
	}
	hooks, err := s.webhookRecords(ctx)
	if err != nil {
		return nil, err
	}
	out := []ConnectionRecord{}
	for _, r := range rows {
		rec := ConnectionRecord{ID: r.ID, Kind: r.Kind, Name: r.Name, BaseURL: r.BaseUrl, HasToken: r.SecretID != nil,
			Scope: object(r.Scope), Options: object(r.Options), IncludeGlobs: orStrings(r.IncludeGlobs), ExcludeGlobs: orStrings(r.ExcludeGlobs),
			Deployment: deploymentOf(r.Kind, r.BaseUrl, r.Options), Switching: r.RewriteFrom != "",
			CodeGlobs: orStrings(r.CodeGlobs), SyncMinutes: r.SyncMinutes, ReconcileHours: r.ReconcileHours, RateConcurrency: r.RateConcurrency, RatePerSecond: r.RatePerSecond, ParallelParts: r.ParallelParts,
			OwnerID: r.OwnerID, OwnerEmail: r.OwnerEmail, Status: r.Status, StatusReason: r.StatusReason, DefaultDomainID: r.DefaultDomainID,
			Items: r.Items, LastSyncAt: r.LastSyncAt, LastReconcileAt: r.LastReconcileAt, PermissionsCheckedAt: r.PermissionsCheckedAt,
			LastError: r.LastError, CreatedAt: r.CreatedAt, Visibility: []GroupRef{}, Webhook: s.webhookOf(r.Kind, r.BaseUrl, r.Options, hooks, r.ID)}
		if r.Kind != "registry" && r.Status != "paused" {
			next := s.now()
			if r.LastSyncAt != nil {
				next = r.LastSyncAt.Add(time.Duration(r.SyncMinutes) * time.Minute)
			}
			rec.NextSyncAt = &next
		}
		for _, v := range vis {
			if v.ConnectionID == r.ID {
				rec.Visibility = append(rec.Visibility, GroupRef{ID: v.GroupID, Name: v.Name, Builtin: v.Builtin, ConfirmedAt: v.ConfirmedAt})
			}
		}
		out = append(out, rec)
	}
	return out, nil
}

func (s *Service) record(ctx context.Context, id int64) (*ConnectionRecord, error) {
	recs, err := s.records(ctx)
	if err != nil {
		return nil, api.Internal(err)
	}
	for i := range recs {
		if recs[i].ID == id {
			return &recs[i], nil
		}
	}
	return nil, api.ErrNotFound
}

func orEmptyIDs(s []int64) []int64 {
	if s == nil {
		return []int64{}
	}
	return s
}

func dbError(err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		switch pe.Code {
		case "23505":
			return api.Problem(http.StatusConflict, "name_taken", "A connection with this name exists.")
		case "23503":
			return api.Problem(http.StatusUnprocessableEntity, "unknown_domain", "The domain does not exist.")
		}
	}
	return err
}

func wrap(err error) error {
	if err == nil {
		return nil
	}
	var e *api.Error
	if errors.As(err, &e) {
		return e
	}
	return api.Internal(err)
}
