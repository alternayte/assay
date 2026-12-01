package users

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	authall "github.com/alternayte/auth-all"
	"github.com/alternayte/auth-all/apierr"
	"github.com/alternayte/auth-all/hook"
	"github.com/danielgtaylor/huma/v2"
	"github.com/jackc/pgx/v5"

	"github.com/alternayte/assay/internal/api"
	"github.com/alternayte/assay/internal/audit"
	"github.com/alternayte/assay/internal/auth"
	"github.com/alternayte/assay/internal/tokens"
)

// serviceDomain is the reserved domain of the generated service account
// addresses (RFC 2606). No mail reaches it.
const serviceDomain = "service.invalid"

func serviceEmail(email string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(email)), "@"+serviceDomain)
}

// ErrServiceSignIn refuses a session for a service account.
var ErrServiceSignIn = apierr.New("SERVICE_ACCOUNT", http.StatusForbidden, "A service account cannot sign in. It uses access tokens.")

// Install registers the hooks that keep a service account from a session.
// Every sign-in path, OAuth for MCP included, creates a session first.
func (s *Service) Install(a *auth.Auth) {
	a.Hooks().OnBeforeOAuthSignIn(func(ctx context.Context, ev *hook.OAuthSignIn) error {
		if ev.User == nil {
			return nil
		}
		return s.refuseService(ctx, ev.User.ID)
	})
	a.Hooks().OnBeforeSessionCreate(func(ctx context.Context, ev *hook.SessionCreate) error {
		return s.refuseService(ctx, ev.User.ID)
	})
}

func (s *Service) refuseService(ctx context.Context, userID string) error {
	service, err := New(s.Pool).IsServiceAccount(ctx, userID)
	if err != nil {
		return err
	}
	if service {
		return ErrServiceSignIn
	}
	return nil
}

// ServiceAccount is a user that cannot sign in. It reads through the groups
// that an admin adds it to, with its own access tokens.
type ServiceAccount struct {
	ID        string                `json:"id"`
	Name      string                `json:"name"`
	Email     string                `json:"email" doc:"Generated in the domain service.invalid. No mail reaches it."`
	Status    string                `json:"status" enum:"active,deactivated"`
	Owner     ServiceAccountOwner   `json:"owner"`
	Groups    []ServiceAccountGroup `json:"groups"`
	Tokens    []tokens.Token        `json:"tokens"`
	CreatedAt time.Time             `json:"createdAt"`
}

// ServiceAccountOwner is the person who answers for a service account.
type ServiceAccountOwner struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Email  string `json:"email"`
	Status string `json:"status" enum:"active,deactivated" doc:"The tokens of the service account keep working when the owner is deactivated."`
}

// ServiceAccountGroup names a group.
type ServiceAccountGroup struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

func status(disabled *time.Time) string {
	if disabled != nil {
		return "deactivated"
	}
	return "active"
}

func toServiceAccount(r GetServiceAccountRow) ServiceAccount {
	return ServiceAccount{ID: r.ID, Name: r.DisplayName, Email: r.Email, Status: status(r.DisabledAt), CreatedAt: r.CreatedAt,
		Owner:  ServiceAccountOwner{ID: r.OwnerID, Name: r.OwnerName, Email: r.OwnerEmail, Status: status(r.OwnerDisabledAt)},
		Groups: []ServiceAccountGroup{}, Tokens: []tokens.Token{}}
}

// newServiceEmail makes an address from the name and a random suffix.
func newServiceEmail(name string) (string, error) {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
		if b.Len() >= 40 {
			break
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		slug = "service"
	}
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return "", err
	}
	return slug + "-" + hex.EncodeToString(suffix) + "@" + serviceDomain, nil
}

var (
	errOwnerInactive = api.Problem(http.StatusUnprocessableEntity, "owner_inactive", "The owner must be an active person.")
	errDeactivated   = api.Problem(http.StatusConflict, "deactivated", "The service account is deactivated.")
)

// owner checks that id is an active person.
func (s *Service) owner(ctx context.Context, id string) error {
	u, err := s.user(ctx, id)
	if errors.Is(err, api.ErrNotFound) {
		return errOwnerInactive
	}
	if err != nil {
		return err
	}
	if u.Kind == "service" || u.Status != "active" {
		return errOwnerInactive
	}
	return nil
}

func (s *Service) serviceAccount(ctx context.Context, id string) (ServiceAccount, error) {
	r, err := New(s.Pool).GetServiceAccount(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ServiceAccount{}, api.ErrNotFound
	}
	if err != nil {
		return ServiceAccount{}, api.Internal(err)
	}
	sa := toServiceAccount(r)
	if err := s.fill(ctx, []*ServiceAccount{&sa}); err != nil {
		return ServiceAccount{}, api.Internal(err)
	}
	return sa, nil
}

// fill adds the groups and the tokens.
func (s *Service) fill(ctx context.Context, sas []*ServiceAccount) error {
	groups, err := New(s.Pool).ServiceAccountGroups(ctx)
	if err != nil {
		return err
	}
	for _, sa := range sas {
		for _, g := range groups {
			if g.UserID == sa.ID {
				sa.Groups = append(sa.Groups, ServiceAccountGroup{ID: g.ID, Name: g.Name})
			}
		}
		ks, err := s.Auth.Keys.List(ctx, sa.ID)
		if err != nil {
			return err
		}
		for _, k := range ks {
			sa.Tokens = append(sa.Tokens, tokens.ToToken(k))
		}
	}
	return nil
}

func (s *Service) registerServiceAccounts(a huma.API) {
	admins := huma.Middlewares{api.Require(auth.RoleAdmin)}
	// A token never creates or revokes a token.
	tokenRoutes := huma.Middlewares{api.Require(auth.RoleAdmin), tokens.SessionOnly}
	tags := []string{"service accounts"}

	type listOutput struct {
		Body struct {
			ServiceAccounts []ServiceAccount `json:"serviceAccounts"`
		}
	}
	huma.Register(a, huma.Operation{
		OperationID: "listServiceAccounts", Method: http.MethodGet, Path: "/api/v1/service-accounts", Tags: tags,
		Summary: "List service accounts", Description: "Token values never show again after create.", Middlewares: admins,
	}, func(ctx context.Context, _ *struct{}) (*listOutput, error) {
		rows, err := New(s.Pool).ListServiceAccounts(ctx)
		if err != nil {
			return nil, api.Internal(err)
		}
		out := &listOutput{}
		out.Body.ServiceAccounts = make([]ServiceAccount, len(rows))
		ptrs := make([]*ServiceAccount, len(rows))
		for i, r := range rows {
			out.Body.ServiceAccounts[i] = toServiceAccount(GetServiceAccountRow(r))
			ptrs[i] = &out.Body.ServiceAccounts[i]
		}
		if err := s.fill(ctx, ptrs); err != nil {
			return nil, api.Internal(err)
		}
		return out, nil
	})

	type saOutput struct {
		Body ServiceAccount
	}
	type createInput struct {
		Body struct {
			Name    string `json:"name" minLength:"1" maxLength:"100"`
			OwnerID string `json:"ownerId" format:"uuid" doc:"An active person who answers for the service account."`
		}
	}
	huma.Register(a, huma.Operation{
		OperationID: "createServiceAccount", Method: http.MethodPost, Path: "/api/v1/service-accounts", Tags: tags,
		Summary:     "Create a service account",
		Description: "The service account has the member role, no password and no session. It is not in Everyone: add it to groups.",
		Middlewares: admins, DefaultStatus: http.StatusCreated,
	}, func(ctx context.Context, in *createInput) (*saOutput, error) {
		name := strings.TrimSpace(in.Body.Name)
		if name == "" {
			return nil, api.Problem(http.StatusUnprocessableEntity, "name", "Give a name.")
		}
		if err := s.owner(ctx, in.Body.OwnerID); err != nil {
			return nil, err
		}
		email, err := newServiceEmail(name)
		if err != nil {
			return nil, api.Internal(err)
		}
		// No password gives no password credential. The empty role is the
		// default role, member.
		u, err := s.Auth.CreateUser(ctx, authall.CreateUserInput{Email: email, DisplayName: name})
		if err != nil {
			return nil, api.FromAuth(err)
		}
		err = s.tx(ctx, func(q *Queries, tx pgx.Tx) error {
			if err := q.InsertServiceAccount(ctx, InsertServiceAccountParams{UserID: u.ID, OwnerID: in.Body.OwnerID}); err != nil {
				return err
			}
			return audit.Write(ctx, tx, audit.Entry{Action: "service_account.create", Target: "user:" + u.ID,
				Details: map[string]any{"name": name, "owner": in.Body.OwnerID}})
		})
		if err != nil {
			// The user without its row is a person with no credential.
			// Deactivate it so that it holds no access.
			_, derr := s.Auth.Admin.Disable(ctx, u.ID)
			return nil, api.Internal(errors.Join(err, derr))
		}
		sa, err := s.serviceAccount(ctx, u.ID)
		return &saOutput{Body: sa}, err
	})

	type ownerInput struct {
		ID   string `path:"id" format:"uuid"`
		Body struct {
			OwnerID string `json:"ownerId" format:"uuid"`
		}
	}
	huma.Register(a, huma.Operation{
		OperationID: "setServiceAccountOwner", Method: http.MethodPut, Path: "/api/v1/service-accounts/{id}/owner", Tags: tags,
		Summary: "Change the owner of a service account", Middlewares: admins,
	}, func(ctx context.Context, in *ownerInput) (*saOutput, error) {
		before, err := s.serviceAccount(ctx, in.ID)
		if err != nil {
			return nil, err
		}
		if err := s.owner(ctx, in.Body.OwnerID); err != nil {
			return nil, err
		}
		err = s.tx(ctx, func(q *Queries, tx pgx.Tx) error {
			if _, err := q.SetServiceAccountOwner(ctx, SetServiceAccountOwnerParams{UserID: in.ID, OwnerID: in.Body.OwnerID}); err != nil {
				return err
			}
			return audit.Write(ctx, tx, audit.Entry{Action: "service_account.owner", Target: "user:" + in.ID,
				Details: map[string]any{"old": before.Owner.ID, "new": in.Body.OwnerID}})
		})
		if err != nil {
			return nil, api.Internal(err)
		}
		sa, err := s.serviceAccount(ctx, in.ID)
		return &saOutput{Body: sa}, err
	})

	huma.Register(a, huma.Operation{
		OperationID: "deactivateServiceAccount", Method: http.MethodPost, Path: "/api/v1/service-accounts/{id}/deactivate", Tags: tags,
		Summary: "Deactivate a service account", Description: "Its access tokens stop working.", Middlewares: admins,
	}, func(ctx context.Context, in *userIDInput) (*saOutput, error) {
		if _, err := s.serviceAccount(ctx, in.ID); err != nil {
			return nil, err
		}
		if _, err := s.Auth.Admin.Disable(ctx, in.ID); err != nil {
			return nil, api.FromAuth(err)
		}
		if err := audit.Write(ctx, s.Pool, audit.Entry{Action: "service_account.deactivate", Target: "user:" + in.ID}); err != nil {
			return nil, api.Internal(err)
		}
		sa, err := s.serviceAccount(ctx, in.ID)
		return &saOutput{Body: sa}, err
	})

	type tokenInput struct {
		ID   string `path:"id" format:"uuid"`
		Body tokens.NewToken
	}
	type tokenOutput struct {
		Body tokens.CreatedToken
	}
	huma.Register(a, huma.Operation{
		OperationID: "createServiceAccountToken", Method: http.MethodPost, Path: "/api/v1/service-accounts/{id}/tokens", Tags: tags,
		Summary:     "Create an access token for a service account",
		Description: "The service account owns the token, so the token keeps working when the owner is deactivated.",
		Middlewares: tokenRoutes, DefaultStatus: http.StatusCreated,
	}, func(ctx context.Context, in *tokenInput) (*tokenOutput, error) {
		sa, err := s.serviceAccount(ctx, in.ID)
		if err != nil {
			return nil, err
		}
		if sa.Status != "active" {
			return nil, errDeactivated
		}
		u, err := s.Auth.GetUser(ctx, in.ID)
		if err != nil {
			return nil, api.FromAuth(err)
		}
		c, err := s.Tokens.Create(ctx, u, in.Body, map[string]any{"serviceAccount": in.ID})
		if err != nil {
			return nil, err
		}
		return &tokenOutput{Body: c}, nil
	})

	type revokeInput struct {
		ID      string `path:"id" format:"uuid"`
		TokenID string `path:"tokenId"`
	}
	huma.Register(a, huma.Operation{
		OperationID: "revokeServiceAccountToken", Method: http.MethodDelete, Path: "/api/v1/service-accounts/{id}/tokens/{tokenId}",
		Tags: tags, Summary: "Revoke an access token of a service account", Description: "The next request with the token gets 401.",
		Middlewares: tokenRoutes, DefaultStatus: http.StatusNoContent,
	}, func(ctx context.Context, in *revokeInput) (*struct{}, error) {
		sa, err := s.serviceAccount(ctx, in.ID)
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(sa.Tokens, func(t tokens.Token) bool { return t.ID == in.TokenID }) {
			return nil, api.ErrNotFound
		}
		err = s.Auth.Keys.Revoke(ctx, in.TokenID, api.Caller(ctx).User, true)
		switch {
		case errors.Is(err, apierr.ErrNotFound):
			return nil, api.ErrNotFound
		case err != nil:
			return nil, api.Internal(err)
		}
		if err := audit.Write(ctx, s.Pool, audit.Entry{Action: "token.revoke", Target: "token:" + in.TokenID,
			Details: map[string]any{"serviceAccount": in.ID}}); err != nil {
			return nil, api.Internal(err)
		}
		return nil, nil
	})
}
