package oauthserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/oauthconfig"
	"github.com/giantswarm/mcp-oauth/oauthtest"
	"github.com/giantswarm/mcp-oauth/providers"
	"github.com/giantswarm/mcp-oauth/security"
	"github.com/giantswarm/mcp-oauth/thirdparty"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	gh "github.com/giantswarm/marge/internal/github"
)

const (
	testIssuer   = "https://marge.test"
	testAudience = "muster"
)

// newServer also takes the identity provider's ID tokens for testAudience, as a
// deployment does while its callers still forward them. extra overrides the
// environment.
func newServer(t *testing.T, idp *oauthtest.IdP, extra map[string]string) *Server {
	t.Helper()
	key, err := security.GenerateKey()
	require.NoError(t, err)
	encoded := base64.StdEncoding.EncodeToString(key)
	t.Setenv("OAUTH_ENCRYPTION_KEY", encoded)
	sealer, err := oauthconfig.NewRequestStateSealerFromEnv()
	require.NoError(t, err)

	env := idp.Env()
	env["OAUTH_ISSUER"] = testIssuer
	env["OAUTH_ENCRYPTION_KEY"] = encoded
	env["OAUTH_TRUSTED_ISSUERS"] = idp.TrustedIssuers(t, []string{testAudience}, map[string]any{
		"openIDProvider": true, "acceptedTypHeaders": []string{"", "JWT"}, "allowPrivateIPJWKSHosts": []string{oauthtest.IssuerHost},
	})
	maps.Copy(env, extra)
	secret := filepath.Join(t.TempDir(), "client-secret")
	require.NoError(t, os.WriteFile(secret, []byte("app-secret"), 0o600))

	s, err := New(Config{
		Settings:  oauthtest.Settings(t, env),
		MCPPath:   "/mcp",
		GitHubApp: oauthconfig.GitHubAppClientSettings{ClientID: "Iv1.app", ClientSecretFile: secret},
		Sealer:    sealer,
		Logger:    slog.New(slog.DiscardHandler),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Shutdown(context.WithoutCancel(t.Context())) })
	return s
}

func TestProtect(t *testing.T) {
	idp := oauthtest.New(t)
	s := newServer(t, idp, nil)
	for name, tc := range map[string]struct {
		bearer string
		status int
	}{
		"no token":                    {"", http.StatusUnauthorized},
		"a GitHub token":              {"Bearer ghu_token", http.StatusUnauthorized},
		"a token for another service": {"Bearer " + idp.IDToken(t, []string{"someone-else"}, nil), http.StatusUnauthorized},
		"the person's token":          {"Bearer " + idp.IDToken(t, []string{testAudience}, nil), http.StatusNoContent},
	} {
		t.Run(name, func(t *testing.T) {
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Empty(t, r.Header.Get("Authorization"))
				w.WriteHeader(http.StatusNoContent)
			})
			request := httptest.NewRequest(http.MethodPost, testIssuer+"/mcp", nil)
			if tc.bearer != "" {
				request.Header.Set("Authorization", tc.bearer)
			}
			recorder := httptest.NewRecorder()
			s.Protect(next).ServeHTTP(recorder, request)
			require.Equal(t, tc.status, recorder.Code)
			if tc.status == http.StatusUnauthorized {
				require.Contains(t, recorder.Header().Get("WWW-Authenticate"), testIssuer+"/.well-known/oauth-protected-resource/mcp")
			}
		})
	}
}

// TestProtect_requireResourceAccessTokens: MCP servers accept only tokens issued
// for them (MCP 2025-11-25, Authorization, Access Token Privilege Restriction).
// This is what the chart configures.
func TestProtect_requireResourceAccessTokens(t *testing.T) {
	idp := oauthtest.New(t)
	s := newServer(t, idp, map[string]string{"OAUTH_REQUIRE_RESOURCE_ACCESS_TOKENS": "true"})
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	request := httptest.NewRequest(http.MethodPost, testIssuer+"/mcp", nil)
	request.Header.Set("Authorization", "Bearer "+idp.IDToken(t, []string{testAudience}, nil))
	recorder := httptest.NewRecorder()
	s.Protect(next).ServeHTTP(recorder, request)
	require.Equal(t, http.StatusUnauthorized, recorder.Code, "an ID token for muster is not issued for marge")
}

func TestRoutes(t *testing.T) {
	idp := oauthtest.New(t)
	s := newServer(t, idp, nil)

	recorder := httptest.NewRecorder()
	s.Routes().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, testIssuer+"/.well-known/oauth-protected-resource/mcp", nil))
	require.Equal(t, http.StatusOK, recorder.Code)
	var metadata struct {
		Resource string `json:"resource"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &metadata))
	require.Equal(t, testIssuer+"/mcp", metadata.Resource)

	ctx := handler.ContextWithUserInfo(t.Context(), &providers.UserInfo{ID: oauthtest.Subject, Issuer: idp.Issuer})
	_, err := s.withGrant(toolMustNotRun(t))(ctx, mcp.CallToolRequest{})
	var required *thirdparty.AuthorizationRequiredError
	require.ErrorAs(t, err, &required)
	recorder = httptest.NewRecorder()
	s.Routes().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, required.ConnectURL, nil))
	require.Equal(t, http.StatusFound, recorder.Code, "the connect URL signs the person in: %s", recorder.Body)
	require.Contains(t, recorder.Header().Get("Location"), idp.Issuer+"/auth")
}

func TestNew_refusesAnIncompleteConfiguration(t *testing.T) {
	idp := oauthtest.New(t)
	env := idp.Env()
	env["OAUTH_ISSUER"] = testIssuer
	_, err := New(Config{Settings: oauthtest.Settings(t, env), MCPPath: "/mcp"})
	require.ErrorContains(t, err, "OAUTH_ENCRYPTION_KEY")
	_, err = New(Config{})
	require.ErrorContains(t, err, "OAUTH_ENABLE_AUTHORIZATION_SERVER")
}

type fakeGrant struct {
	token    string
	tokenErr error
	rejected []string
}

func (f *fakeGrant) Token(context.Context) (*oauth2.Token, error) {
	if f.tokenErr != nil {
		return nil, f.tokenErr
	}
	if f.token == "" {
		return nil, &thirdparty.AuthorizationRequiredError{ConnectURL: "https://marge.test/connect/github"}
	}
	return &oauth2.Token{AccessToken: f.token}, nil
}

func (f *fakeGrant) TokenRejected(_ context.Context, accessToken string) error {
	f.rejected = append(f.rejected, accessToken)
	return &thirdparty.AuthorizationRequiredError{ConnectURL: "https://marge.test/connect/github"}
}

func toolMustNotRun(t *testing.T) func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		t.Helper()
		t.Error("the tool ran without a grant")
		return nil, nil
	}
}

func TestWithGrant_runsTheToolAsTheCaller(t *testing.T) {
	grant := &fakeGrant{token: "ghu_person"}
	result, err := (&Server{grant: grant}).withGrant(func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText(gh.CallerToken(ctx)), nil
	})(t.Context(), mcp.CallToolRequest{})
	require.NoError(t, err)
	require.Equal(t, "ghu_person", result.Content[0].(mcp.TextContent).Text)
	require.Empty(t, grant.rejected)
}

// refusingGitHub makes GitHub's API answer every request with 401.
func refusingGitHub(t *testing.T) {
	t.Helper()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	pool := gh.APITransport()
	dial := pool.DialTLSContext
	pool.DialTLSContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, api.Listener.Addr().String())
	}
	t.Cleanup(func() {
		pool.DialTLSContext = dial
		pool.CloseIdleConnections()
		api.Close()
	})
}

func TestWithGrant_dropsAGrantGitHubRefuses(t *testing.T) {
	refusingGitHub(t)
	readUser := func(ctx context.Context) error {
		client, err := gh.NewCallerClient(ctx)
		require.NoError(t, err)
		_, err = gh.AuthenticatedLogin(ctx, client)
		return err
	}

	t.Run("a failed call asks for the grant", func(t *testing.T) {
		grant := &fakeGrant{token: "ghu_revoked"}
		_, err := (&Server{grant: grant}).withGrant(func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultError(readUser(ctx).Error()), nil
		})(t.Context(), mcp.CallToolRequest{})
		var required *thirdparty.AuthorizationRequiredError
		require.ErrorAs(t, err, &required)
		require.Equal(t, []string{"ghu_revoked"}, grant.rejected)
	})
	t.Run("a run that finished keeps its report", func(t *testing.T) {
		grant := &fakeGrant{token: "ghu_revoked"}
		result, err := (&Server{grant: grant}).withGrant(func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			require.Error(t, readUser(ctx))
			return mcp.NewToolResultText("report"), nil
		})(t.Context(), mcp.CallToolRequest{})
		require.NoError(t, err)
		require.False(t, result.IsError)
		require.Equal(t, []string{"ghu_revoked"}, grant.rejected)
	})
}

func TestWithGrant_asksForAMissingGrant(t *testing.T) {
	_, err := (&Server{grant: &fakeGrant{}}).withGrant(toolMustNotRun(t))(t.Context(), mcp.CallToolRequest{})
	var required *thirdparty.AuthorizationRequiredError
	require.ErrorAs(t, err, &required)
}

func TestWithGrant_refusesACallerWithoutAnIdentityOfTheirOwn(t *testing.T) {
	for _, tokenErr := range []error{thirdparty.ErrDelegatedCaller, thirdparty.ErrUnverifiedCaller} {
		result, err := (&Server{grant: &fakeGrant{tokenErr: tokenErr}}).withGrant(toolMustNotRun(t))(t.Context(), mcp.CallToolRequest{})
		require.NoError(t, err)
		require.True(t, result.IsError)
	}
}
