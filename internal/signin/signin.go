// Package signin makes the served MCP endpoint an OAuth 2.1 resource server
// (mcp-oauth) and holds each person's grant of marge's GitHub App. A call
// carries a token of the platform's identity provider, never a GitHub token.
// The tools act on GitHub with the grant the server holds for the caller, and
// a caller without one is asked for it with the server's connect URL.
package signin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/oauthconfig"
	"github.com/giantswarm/mcp-oauth/providers"
	"github.com/giantswarm/mcp-oauth/requeststate"
	"github.com/giantswarm/mcp-oauth/thirdparty"
	urlelicitationmcpgo "github.com/giantswarm/mcp-toolkit/urlelicitation/mcpgo"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"golang.org/x/oauth2"

	gh "github.com/giantswarm/marge/internal/github"
)

const (
	// resourceName names the server on the connect pages.
	resourceName = "marge"
	// registration is the client registration name of the GitHub App. It is
	// part of every stored grant's key and of the App's callback URL,
	// <issuer>/connect/github/callback.
	registration = "github"
	// connectInputKey is the inputRequests key of the elicitation that asks
	// for the grant.
	connectInputKey = "github-connect"
	// legacySessionIdleTimeout ends an idle MCP 2025-11-25 session.
	legacySessionIdleTimeout = time.Hour
)

// errDelegated refuses an agent acting for the person: the grant is the
// person's own and does not pass to an agent.
var errDelegated = errors.New("an agent acting for you does not receive your GitHub authorization: call the tool yourself")

// Config configures the sign-in.
type Config struct {
	// Settings is mcp-oauth's configuration. Its authorization server must be
	// on: the connect flow signs the person in there.
	Settings oauthconfig.Settings
	// MCPPath is the path of the MCP endpoint.
	MCPPath string
	// GitHubApp is the OAuth client of marge's GitHub App.
	GitHubApp oauthconfig.GitHubAppClientSettings
	// Sealer seals the state of an elicitation the caller answers.
	Sealer *requeststate.Sealer
	Logger *slog.Logger
}

// grantStore is what a call needs of the stored grants.
type grantStore interface {
	Token(context.Context, thirdparty.GrantKey) (*oauth2.Token, error)
	TokenRejected(ctx context.Context, key thirdparty.GrantKey, accessToken string) error
}

// SignIn is the sign-in of the served MCP endpoint.
type SignIn struct {
	runtime  *oauthconfig.Runtime
	routes   *http.ServeMux
	cleanup  func(context.Context) error
	elicitor *urlelicitationmcpgo.Elicitor[*providers.UserInfo]
	grantKey func(context.Context, string) (thirdparty.GrantKey, error)
	grants   grantStore
}

// New builds the resource server, its connect flow and the grant store.
func New(cfg Config) (_ *SignIn, err error) {
	if cfg.Settings.Server == nil || cfg.Settings.Server.DisableAuthorizationServer {
		return nil, errors.New("sign-in: the GitHub connect flow needs the authorization server (OAUTH_ENABLE_AUTHORIZATION_SERVER)")
	}
	if cfg.Sealer == nil {
		return nil, errors.New("sign-in: OAUTH_ENCRYPTION_KEY is required")
	}
	cfg.GitHubApp.Name = registration
	client, err := oauthconfig.NewGitHubAppClient(cfg.GitHubApp)
	if err != nil {
		return nil, fmt.Errorf("sign-in: GitHub App client: %w", err)
	}
	elicitor, err := urlelicitationmcpgo.New(cfg.Sealer, urlelicitationmcpgo.WithLogger(cfg.Logger))
	if err != nil {
		return nil, fmt.Errorf("sign-in: %w", err)
	}

	settings := cfg.Settings
	settings.Logger = cfg.Logger
	settings.ProtectedPaths = append(settings.ProtectedPaths, cfg.MCPPath)
	runtime, cleanup, err := oauthconfig.Setup(settings)
	if err != nil {
		return nil, fmt.Errorf("sign-in: %w", err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, cleanup(context.Background()))
		}
	}()

	routes := http.NewServeMux()
	runtime.Handler.RegisterOAuthRoutes(routes, handler.OAuthRoutesOptions{IncludeMetadata: true})
	grants, err := runtime.RegisterThirdPartyGrants(routes, oauthconfig.ThirdPartyGrantsSettings{
		ResourceName: resourceName,
		Clients:      []oauthconfig.ThirdPartyClient{client},
	})
	if err != nil {
		return nil, fmt.Errorf("sign-in: GitHub grants: %w", err)
	}
	return &SignIn{
		runtime: runtime, routes: routes, cleanup: cleanup, elicitor: elicitor,
		grantKey: runtime.UserGrantKey, grants: grants,
	}, nil
}

// Routes serves the OAuth metadata and endpoints and the connect flow.
func (s *SignIn) Routes() http.Handler { return s.routes }

// Protect admits a request only with a valid token of the identity provider,
// and takes the credential off the request the tools see.
func (s *SignIn) Protect(next http.Handler) http.Handler {
	return s.runtime.Handler.ValidateToken(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.Clone(r.Context())
		r.Header.Del("Authorization")
		next.ServeHTTP(w, r)
	}))
}

// SessionOptions keep an MCP 2025-11-25 session, which carries the client's
// URL mode elicitation capability, bound to the caller that opened it.
func (s *SignIn) SessionOptions() []server.StreamableHTTPOption {
	return urlelicitationmcpgo.CallerBoundLegacySessionOptions(handler.AuthorizationContextID, legacySessionIdleTimeout)
}

// WithCallerGrant runs a tool with the caller's GitHub token on its context
// (gh.NewCallerClient). A caller without a grant, or whose grant GitHub
// refused, is asked for one by URL mode elicitation; a client without that
// mode gets a tool error that leaves the URL out.
func (s *SignIn) WithCallerGrant() server.ToolHandlerMiddleware {
	ask := urlelicitationmcpgo.URLElicitationRequiredMiddleware(s.elicitor, connectInputKey, handler.UserInfoFromContext,
		func(err error) (message, url string, ok bool) {
			required, ok := errors.AsType[*thirdparty.AuthorizationRequiredError](err)
			if !ok {
				return "", "", false
			}
			return "Authorize marge's GitHub App to read and write pull requests as you.", required.ConnectURL, true
		})
	return func(next server.ToolHandlerFunc) server.ToolHandlerFunc {
		return ask(s.withGrant(next))
	}
}

// withGrant fails with *thirdparty.AuthorizationRequiredError when the caller
// has to authorize the App first.
func (s *SignIn) withGrant(next server.ToolHandlerFunc) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		key, err := s.grantKey(ctx, registration)
		if errors.Is(err, thirdparty.ErrDelegatedCaller) {
			err = errDelegated
		}
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		token, err := s.grants.Token(ctx, key)
		if err != nil {
			return grantError(err)
		}

		callCtx, refusal := gh.ContextWithTokenRefusal(gh.ContextWithCallerToken(ctx, token.AccessToken))
		result, err := next(callCtx, request)
		if !refusal.Refused() {
			return result, err
		}
		rejected := s.grants.TokenRejected(ctx, key, token.AccessToken)
		// A run that got through before GitHub refused the token reports what
		// it wrote; the next call asks for the grant.
		if err == nil && result != nil && !result.IsError {
			return result, nil
		}
		return grantError(rejected)
	}
}

// grantError passes on the request for a grant and answers any other failure
// as a tool error.
func grantError(err error) (*mcp.CallToolResult, error) {
	if _, ok := errors.AsType[*thirdparty.AuthorizationRequiredError](err); ok {
		return nil, err
	}
	return mcp.NewToolResultError(fmt.Sprintf("GitHub authorization is unavailable: %v", err)), nil
}

// Shutdown releases the grant and token storage.
func (s *SignIn) Shutdown(ctx context.Context) error { return s.cleanup(ctx) }
